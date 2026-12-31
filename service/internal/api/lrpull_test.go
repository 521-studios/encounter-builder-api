package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/521studios/encounter-builder-api/internal/combatpush"
	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/521studios/encounter-builder-api/internal/store"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/go-chi/chi/v5"
)

// we5k.2.2.1: lets-roll lists a game's encounters, pulls one (prepared →
// executing, #69's body) and posts back its receipt. Auth is letsRollCaller's,
// tested in router_test; this mounts the routes bare.
func TestLetsRollPull(t *testing.T) {
	h, mem := newHandler(t, true, 0)
	me, m, id, run := newRun(t, h)
	lr := chi.NewRouter()
	lr.Get("/api/app/lets-roll/games/{gameID}/encounters", h.listGameEncounters)
	lr.With(h.letsRollRunScope).Get("/api/app/lets-roll/games/{gameID}/runs/{runID}/encounters/{encounterID}", h.readRoom)
	lr.With(h.letsRollRunScope).Post("/api/app/lets-roll/games/{gameID}/runs/{runID}/encounters/{encounterID}/pull", h.pullEncounter)
	lr.With(h.letsRollRunScope).Post("/api/app/lets-roll/games/{gameID}/runs/{runID}/encounters/{encounterID}/receipt", h.pullReceipt)
	const games = "/api/app/lets-roll/games/"
	enc := func(game string) string { return games + game + "/runs/" + run.ID + "/encounters/" + id }

	if rec := do(t, lr, http.MethodGet, games+"g9/encounters", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("no linked run = %d, want 404", rec.Code)
	}
	ch := decodeJSON[model.Chapter](t, do(t, me, http.MethodPost, "/api/app/modules/"+m.ID+"/chapters", `{"name":"Act 1"}`))
	do(t, me, http.MethodPut, "/api/app/modules/"+m.ID+"/encounters/"+id, `{"name":"A1","chapter_id":"`+ch.ID+`","content":`+goblinsContent+`}`)
	done := decodeJSON[model.Encounter](t, do(t, me, http.MethodPost, "/api/app/modules/"+m.ID+"/encounters", `{"name":"Done"}`))
	do(t, me, http.MethodPut, "/api/app/runs/"+run.ID, `{"lets_roll_game_id":"g9"}`)
	do(t, me, http.MethodPut, "/api/app/runs/"+run.ID+"/encounters/"+done.ID, `{"name":"Done","status":"complete"}`)

	// Before the pull: a receipt is refused, and the encounter isn't this game's.
	if rec := do(t, lr, http.MethodPost, enc("g9")+"/receipt", `{"lets_roll_encounter_id":5}`); rec.Code != http.StatusConflict {
		t.Fatalf("receipt while prepared = %d, want 409", rec.Code)
	}
	if rec := do(t, lr, http.MethodPost, enc("g8")+"/pull", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("pull under another game = %d, want 404", rec.Code)
	}

	got := decodeJSON[struct{ Runs []pullRun }](t, do(t, lr, http.MethodGet, games+"g9/encounters", ""))
	want := pullEncounter{ID: id, Name: "A1", Status: model.StatusPrepared, CreatureCount: 2, Chapter: "Act 1", ChapterOrder: 1,
		Monsters: []pullRow{{GameID: "gob", Adjustment: model.AdjustmentNone, Count: 2}}}
	if len(got.Runs) != 1 || got.Runs[0].RunID != run.ID || got.Runs[0].MainRun || len(got.Runs[0].Encounters) != 1 || !reflect.DeepEqual(got.Runs[0].Encounters[0], want) {
		t.Fatalf("list = %+v (the complete encounter is left out)", got)
	}

	// t0bu8: ?all=1 keeps the fought room, and reading a room changes nothing.
	all := decodeJSON[struct{ Runs []pullRun }](t, do(t, lr, http.MethodGet, games+"g9/encounters?all=1", ""))
	if e := all.Runs[0].Encounters; len(e) != 2 || e[1].ID != done.ID || e[1].Status != model.StatusComplete {
		t.Fatalf("list all = %+v, want the complete encounter too", e)
	}
	stored := do(t, me, http.MethodGet, "/api/app/runs/"+run.ID+"/encounters/"+id, "").Body.String()
	read := do(t, lr, http.MethodGet, enc("g9"), "")
	if in := decodeJSON[roomAnswer](t, read); in.Status != model.StatusPrepared || read.Code != http.StatusOK || in.EncounterID != id || len(in.Monsters) != 2 {
		t.Fatalf("read = %d %s", read.Code, read.Body)
	}
	if after := do(t, me, http.MethodGet, "/api/app/runs/"+run.ID+"/encounters/"+id, "").Body.String(); after != stored {
		t.Fatalf("a read changed the encounter:\n%s\n%s", stored, after)
	}
	if rec := do(t, lr, http.MethodGet, enc("g8"), ""); rec.Code != http.StatusNotFound {
		t.Fatalf("read under another game = %d, want 404", rec.Code)
	}
	if rec := do(t, lr, http.MethodGet, enc(""), ""); rec.Code != http.StatusNotFound {
		t.Fatalf("read under an empty game id = %d, want 404", rec.Code)
	}
	emptyDone := do(t, lr, http.MethodGet, games+"g9/runs/"+run.ID+"/encounters/"+done.ID, "")
	if emptyDone.Code != http.StatusOK || !strings.Contains(emptyDone.Body.String(), `"monsters":[]`) {
		t.Fatalf("read a complete room with no creatures = %d %s, want 200 and []", emptyDone.Code, emptyDone.Body)
	}
	readBody := strings.Replace(read.Body.String(), `"status":"prepared"`, `"status":"executing"`, 1)

	for range 2 { // a re-pull of an executing encounter is the same 200
		rec := do(t, lr, http.MethodPost, enc("g9")+"/pull", "")
		if rec.Body.String() != readBody {
			t.Fatalf("pull = %s, want the read's body, executing: %s", rec.Body, readBody)
		}
		in := decodeJSON[combatpush.Input](t, rec)
		if rec.Code != http.StatusOK || in.EncounterID != id || in.RunID != run.ID || len(in.Monsters) != 2 {
			t.Fatalf("pull = %d %s", rec.Code, rec.Body)
		}
	}
	base := "/api/app/runs/" + run.ID + "/encounters/" + id
	if e := decodeJSON[model.Encounter](t, do(t, me, http.MethodGet, base, "")); e.Status != model.StatusExecuting || e.CombatPush != nil {
		t.Fatalf("after pull = %s %+v, want executing with no receipt", e.Status, e.CombatPush)
	}

	if rec := do(t, lr, http.MethodPost, enc("g9")+"/receipt", `{}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("receipt without id = %d, want 400", rec.Code)
	}
	if rec := do(t, lr, http.MethodPost, enc("g9")+"/receipt", `{"lets_roll_encounter_id":5}`); rec.Code != http.StatusNoContent {
		t.Fatalf("receipt = %d %s", rec.Code, rec.Body)
	}
	if e := decodeJSON[model.Encounter](t, do(t, me, http.MethodGet, base, "")); e.Status != model.StatusExecuting || e.CombatPush == nil || e.CombatPush.LetsRollEncounterID != 5 {
		t.Fatalf("after receipt = %s %+v", e.Status, e.CombatPush)
	}

	// A closed-out room reopens with everyone alive, and takes a receipt again. A released
	// one doesn't: it still reads, and says so.
	key := decodeJSON[combatpush.Input](t, read).Monsters[0].Key
	kill := func() {
		t.Helper()
		if rec := do(t, me, http.MethodPost, base+"/kills", `{"eb_monster_key":"`+key+`","killed":true}`); rec.Code != http.StatusOK {
			t.Fatalf("mark a kill = %d %s", rec.Code, rec.Body)
		}
	}
	sc := store.Scope{Module: m.ID, Run: run.ID, Mode: store.Progress}
	setStatus := func(s model.Status) {
		t.Helper()
		e, err := h.cfg.Store.Get(t.Context(), sc, id)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		e.Status, e.CompletedAt = s, &now
		if err := h.cfg.Store.Put(t.Context(), sc, e); err != nil {
			t.Fatal(err)
		}
	}
	// Not closed out: a kill stays.
	kill()
	for _, s := range []model.Status{model.StatusExecuting, model.StatusPrepared} {
		setStatus(s)
		in := decodeJSON[roomAnswer](t, do(t, lr, http.MethodPost, enc("g9")+"/pull", ""))
		if e := decodeJSON[model.Encounter](t, do(t, me, http.MethodGet, base, "")); in.Reopened || !in.Monsters[0].Killed || !e.Kills[key].Killed {
			t.Fatalf("pull a room set %s = %+v, stored %+v, want its kill kept", s, in, e.Kills)
		}
	}
	for _, s := range []model.Status{model.StatusComplete, model.StatusSkipped} {
		kill()
		setStatus(s)
		rec := do(t, lr, http.MethodPost, enc("g9")+"/pull", "")
		if in := decodeJSON[roomAnswer](t, rec); rec.Code != http.StatusOK || in.Status != model.StatusExecuting || !in.Reopened || len(in.Monsters) != 2 || in.Monsters[0].Killed || in.Monsters[1].Killed {
			t.Fatalf("pull a %s room = %d %s", s, rec.Code, rec.Body)
		}
		if e := decodeJSON[model.Encounter](t, do(t, me, http.MethodGet, base, "")); e.Status != model.StatusExecuting || e.CompletedAt != nil || e.Kills[key].Killed || time.Since(e.Kills[key].At) > time.Minute {
			t.Fatalf("a %s room after a pull = %s %+v, want executing, not completed, its kill cleared now", s, e.Status, e.Kills)
		}
		if rec := do(t, lr, http.MethodPost, enc("g9")+"/receipt", `{"lets_roll_encounter_id":6}`); rec.Code != http.StatusNoContent {
			t.Fatalf("receipt after reopening = %d %s", rec.Code, rec.Body)
		}
	}
	// Released between the pull's read and its save: the same 409.
	setStatus(model.StatusComplete)
	whole := h.cfg.Store
	h.cfg.Store = store.NewCompat(releasedMeanwhile{mem}, "t")
	raced := do(t, lr, http.MethodPost, enc("g9")+"/pull", "")
	h.cfg.Store = whole
	if raced.Code != http.StatusConflict || !strings.Contains(raced.Body.String(), `"status":"released"`) {
		t.Fatalf("pull during a release = %d %s, want 409 with its status", raced.Code, raced.Body)
	}
	setStatus(model.StatusReleased)
	if rec := do(t, lr, http.MethodPost, enc("g9")+"/pull", ""); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"status":"released"`) {
		t.Fatalf("pull a released room = %d %s, want 409 with its status", rec.Code, rec.Body)
	}
	if in := decodeJSON[roomAnswer](t, do(t, lr, http.MethodGet, enc("g9"), "")); in.Status != model.StatusReleased || len(in.Monsters) != 2 {
		t.Fatalf("read a released room = %+v", in)
	}

	// Unlinked: the game has no run again.
	do(t, me, http.MethodPut, "/api/app/runs/"+run.ID, `{"lets_roll_game_id":""}`)
	if rec := do(t, lr, http.MethodGet, games+"g9/encounters", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("after unlink = %d, want 404", rec.Code)
	}
}

// releasedMeanwhile refuses every write as DynamoDB does once a room is released.
type releasedMeanwhile struct{ *memDynamo }

func (releasedMeanwhile) PutItem(context.Context, *dynamodb.PutItemInput, ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	return nil, &types.ConditionalCheckFailedException{}
}

// x2k8: a game's encounters come in module order, not storage order.
func TestLetsRollList_ModuleOrder(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	me, m, first, run := newRun(t, h)
	lr := chi.NewRouter()
	lr.Get("/api/app/lets-roll/games/{gameID}/encounters", h.listGameEncounters)
	base := "/api/app/modules/" + m.ID
	chapter := func(name string, order int) string {
		c := decodeJSON[model.Chapter](t, do(t, me, http.MethodPost, base+"/chapters", fmt.Sprintf(`{"name":%q,"order":%d}`, name, order)))
		return c.ID
	}
	ten, two := chapter("Chapter 10", 10), chapter("Chapter 2", 2)
	do(t, me, http.MethodPut, base+"/encounters/"+first, `{"name":"A loose one"}`)
	for _, e := range [][2]string{{"J10. Cells", ten}, {"j2. Poisoning Room", ten}, {"J10a. Alcove", ten}, {"B12. Vault", two}, {"B2. Office", two}} {
		do(t, me, http.MethodPost, base+"/encounters", fmt.Sprintf(`{"name":%q,"chapter_id":%q}`, e[0], e[1]))
	}
	do(t, me, http.MethodPut, "/api/app/runs/"+run.ID, `{"lets_roll_game_id":"g9"}`)

	got := decodeJSON[struct{ Runs []pullRun }](t, do(t, lr, http.MethodGet, "/api/app/lets-roll/games/g9/encounters", ""))
	var names []string
	for _, e := range got.Runs[0].Encounters {
		names = append(names, fmt.Sprintf("%d %s", e.ChapterOrder, e.Name))
	}
	want := []string{"1 B2. Office", "1 B12. Vault", "2 j2. Poisoning Room", "2 J10. Cells", "2 J10a. Alcove", "0 A loose one"}
	if !slices.Equal(names, want) {
		t.Fatalf("order = %q, want %q", names, want)
	}
}

// A custom creature without HP isn't pushed, so lets-roll's listing leaves it out. Only
// a custom or changed creature has a name of its own; the rest go by their ids.
func TestPullRows(t *testing.T) {
	e := model.Encounter{Content: []model.ContentItem{
		{ID: "a", Type: model.ContentMonster, Monster: &model.MonsterEntry{Ref: model.ContentRef{GameID: "gob"}, Count: 2}},
		{ID: "c", Type: model.ContentMonster, Monster: &model.MonsterEntry{Ref: model.ContentRef{JSON: []byte(`{"name":"Bog Thing"}`)}, Count: 3}},
		{ID: "d", Type: model.ContentMonster, Monster: &model.MonsterEntry{Ref: model.ContentRef{JSON: []byte(`{"name":"Mud Wight","stat_block":{"defense":{"hitpoints":[{"hp":30}]}}}`)}}},
		{ID: "h", Type: model.ContentHazard, Monster: &model.MonsterEntry{Ref: model.ContentRef{GameID: "pit"}, Count: 1}},
		{ID: "f", Type: model.ContentMonster, Monster: &model.MonsterEntry{Nickname: "Cutter", Count: 4, Adjustment: model.AdjustmentElite,
			Ref: model.ContentRef{Base: &model.ContentRef{EntryID: "golem"}, JSON: []byte(`{"name":"Glass Cutter"}`)}}},
		{ID: "g", Type: model.ContentMonster, Monster: &model.MonsterEntry{Count: 1, LabRecord: []byte(`{}`), // ng97m: Elite is only in its Mods
			Ref: model.ContentRef{Base: &model.ContentRef{EntryID: "gob1"}, JSON: []byte(`{"name":"Goblin Warrior"}`),
				Modifications: []json.RawMessage{[]byte(`{"kind":"template","params":{"name":"Elite"}}`)}}}},
	}}
	want := []pullRow{{GameID: "gob", Count: 2}, {Name: "Mud Wight", Count: 1}, {Name: "Glass Cutter", EntryID: "golem", Nickname: "Cutter", Count: 4},
		{Name: "Elite Goblin Warrior", EntryID: "gob1", Count: 1}}
	if got, n := pullRows(e); n != 8 || !slices.Equal(got, want) {
		t.Fatalf("pullRows = %+v, %d; want %+v, 8", got, n, want)
	}
}

// i8je: a rolled creature changed in Monster Lab's editor keeps its template words, which
// RowName knows from its lab_record.
func TestPullRows_RolledElite(t *testing.T) {
	m := &model.MonsterEntry{Count: 1, LabRecord: []byte(`{}`),
		Ref: model.ContentRef{Base: &model.ContentRef{EntryID: "gob1"}, JSON: []byte(`{"name":"Goblin Warrior"}`),
			Modifications: []json.RawMessage{[]byte(`{"kind":"template","params":{"name":"Elite"}}`)}}}
	e := model.Encounter{
		Content: []model.ContentItem{{ID: "t", Type: model.ContentTable, Table: &model.Table{Die: "d4", Rows: []model.TableRow{{Min: 1, Max: 4, Monster: m}}}}},
		Rolled:  map[string][]model.Roll{"t": {{ID: "r1", Value: 2}}},
	}
	want := []pullRow{{Name: "Elite Goblin Warrior", EntryID: "gob1", Count: 1}}
	if got, _ := pullRows(e.WithRolls()); !slices.Equal(got, want) {
		t.Fatalf("pullRows = %+v, want %+v", got, want)
	}
}

// z0t85: a room whose creatures were all taken out unhurt goes back to prepared,
// but not for a late call about another fight, or once a creature is down.
func TestLetsRollPutBack(t *testing.T) {
	h, mem := newHandler(t, true, 0)
	me, m, id, run := newRun(t, h)
	lr := chi.NewRouter()
	lr.Route("/api/app/lets-roll/games/{gameID}/runs/{runID}/encounters/{encounterID}", func(r chi.Router) {
		r.Use(h.letsRollRunScope)
		r.Post("/pull", h.pullEncounter)
		r.Post("/receipt", h.pullReceipt)
		r.Post("/put-back", h.putBack)
	})
	do(t, me, http.MethodPut, "/api/app/modules/"+m.ID+"/encounters/"+id, `{"name":"A1","content":`+goblinsContent+`}`)
	do(t, me, http.MethodPut, "/api/app/runs/"+run.ID, `{"lets_roll_game_id":"g9"}`)
	at := func(game string) string {
		return "/api/app/lets-roll/games/" + game + "/runs/" + run.ID + "/encounters/" + id
	}
	post := func(path, body string, want int) {
		t.Helper()
		if rec := do(t, lr, http.MethodPost, path, body); rec.Code != want {
			t.Fatalf("%s %s = %d %s, want %d", path, body, rec.Code, rec.Body, want)
		}
	}
	room := func() model.Encounter {
		return decodeJSON[model.Encounter](t, do(t, me, http.MethodGet, "/api/app/runs/"+run.ID+"/encounters/"+id, ""))
	}
	still := func(want model.Status) {
		t.Helper()
		if s := room().Status.Canonical(); s != want {
			t.Fatalf("status = %s, want %s", s, want)
		}
	}

	post(at("g9")+"/put-back", `{"lets_roll_encounter_id":5}`, http.StatusNoContent) // never played
	post(at("g9")+"/pull", "", http.StatusOK)
	post(at("g9")+"/put-back", `{"lets_roll_encounter_id":5}`, http.StatusConflict) // no receipt yet
	post(at("g9")+"/receipt", `{"lets_roll_encounter_id":5}`, http.StatusNoContent)
	post(at("g9")+"/put-back", `{}`, http.StatusBadRequest)
	post(at("g8")+"/put-back", `{"lets_roll_encounter_id":5}`, http.StatusNotFound)
	post(at("g9")+"/put-back", `{"lets_roll_encounter_id":4}`, http.StatusConflict)
	still(model.StatusExecuting)

	enc := room()
	enc.MarkKill("m1:1", model.Kill{Killed: true, At: time.Now().UTC(), Source: model.KillSourceLetsRoll})
	sc := store.Scope{Module: m.ID, Run: run.ID, Mode: store.Progress}
	if err := h.cfg.Store.Put(t.Context(), sc, enc); err != nil {
		t.Fatal(err)
	}
	post(at("g9")+"/put-back", `{"lets_roll_encounter_id":5}`, http.StatusConflict)
	still(model.StatusExecuting)

	enc.MarkKill("m1:1", model.Kill{At: time.Now().UTC().Add(time.Second), Source: model.KillSourceLetsRoll}) // it got back up
	if err := h.cfg.Store.Put(t.Context(), sc, enc); err != nil {
		t.Fatal(err)
	}
	for range 2 { // asking twice is the same answer
		post(at("g9")+"/put-back", `{"lets_roll_encounter_id":5}`, http.StatusNoContent)
		still(model.StatusPrepared)
	}
	if p := room().CombatPush; p != nil {
		t.Fatalf("combat push = %+v, want none", p)
	}

	// A closed-out room stays closed out, and pulling it again drops the old fight's receipt.
	post(at("g9")+"/pull", "", http.StatusOK)
	post(at("g9")+"/receipt", `{"lets_roll_encounter_id":5}`, http.StatusNoContent)
	enc = room()
	enc.Status = model.StatusComplete
	if err := h.cfg.Store.Put(t.Context(), sc, enc); err != nil {
		t.Fatal(err)
	}
	post(at("g9")+"/put-back", `{"lets_roll_encounter_id":5}`, http.StatusConflict)
	still(model.StatusComplete)
	post(at("g9")+"/pull", "", http.StatusOK)
	post(at("g9")+"/put-back", `{"lets_roll_encounter_id":5}`, http.StatusConflict)
	still(model.StatusExecuting)
	post(at("g9")+"/receipt", `{"lets_roll_encounter_id":5}`, http.StatusNoContent)

	// A kill saved while the put-back is under way wins, whichever read it lands after.
	alive := room()
	fired := 0
	for nth := 1; ; nth++ {
		if err := h.cfg.Store.Put(t.Context(), sc, alive); err != nil {
			t.Fatal(err)
		}
		landed, left := false, nth
		var hook func()
		hook = func() {
			if left--; left > 0 {
				mem.afterGet = hook
				return
			}
			landed = true
			dead := alive
			dead.Kills = map[string]model.Kill{"m1:1": {Killed: true, At: time.Now().UTC(), Source: model.KillSourceLetsRoll}}
			if err := h.cfg.Store.Put(t.Context(), sc, dead); err != nil {
				t.Fatal(err)
			}
		}
		mem.afterGet = hook
		rec := do(t, lr, http.MethodPost, at("g9")+"/put-back", `{"lets_roll_encounter_id":5}`)
		mem.afterGet = nil
		if !landed {
			break
		}
		fired++
		if e := room(); rec.Code != http.StatusConflict || e.Status != model.StatusExecuting || !e.Kills["m1:1"].Killed {
			t.Fatalf("kill after read %d: put-back = %d, room %s %+v", nth, rec.Code, e.Status, e.Kills)
		}
	}
	if fired < 2 {
		t.Fatalf("the kill landed during %d reads, want at least the load and the edit", fired)
	}
}
