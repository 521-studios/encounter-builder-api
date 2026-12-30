package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/combatpush"
	"github.com/521studios/encounter-builder-api/internal/letsroll"
	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/521studios/encounter-builder-api/internal/store"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

// newRun makes a module with one encounter (A1) as u7 and starts a run of it.
func newRun(t *testing.T, h *handler) (me http.Handler, m model.Module, encID string, run model.Run) {
	t.Helper()
	me = moduleRoutes(h, "u7")
	m = decodeJSON[model.Module](t, do(t, me, http.MethodPost, "/api/app/modules", `{"name":"AV"}`))
	encID = decodeJSON[model.Encounter](t, do(t, me, http.MethodPost, "/api/app/modules/"+m.ID+"/encounters", `{"name":"A1"}`)).ID
	rec := do(t, me, http.MethodPost, "/api/app/runs", `{"module_id":"`+m.ID+`"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create run = %d %s", rec.Code, rec.Body)
	}
	run = decodeJSON[model.Run](t, rec)
	return me, m, encID, run
}

func TestRuns_CreateListAndAccess(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	me, m, _, run := newRun(t, h)
	if run.ModuleID != m.ID || run.GMSub != "u7" || run.Name != "AV" || run.LetsRollGameID != "" || run.PartyID != "" {
		t.Fatalf("run = %+v (a new run starts unlinked, named after its module)", run)
	}
	if runs := decodeJSON[[]model.Run](t, do(t, me, http.MethodGet, "/api/app/runs", "")); len(runs) != 1 {
		t.Fatalf("my runs = %+v", runs)
	}
	other := moduleRoutes(h, "u8")
	if rec := do(t, other, http.MethodPost, "/api/app/runs", `{"module_id":"`+m.ID+`"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("run of someone else's module = %d", rec.Code)
	}
	for _, p := range []string{"/api/app/runs/" + run.ID, "/api/app/runs/" + run.ID + "/encounters"} {
		if rec := do(t, other, http.MethodGet, p, ""); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s by another user = %d, want 404", p, rec.Code)
		}
	}
	// A module with a run can't be deleted (runs hold play history).
	if rec := do(t, me, http.MethodDelete, "/api/app/modules/"+m.ID, ""); rec.Code != http.StatusConflict {
		t.Fatalf("delete a module with a run = %d", rec.Code)
	}
}

func TestRuns_EncountersMergeAndWritePlayStateOnly(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	me, m, id, run := newRun(t, h)
	base := "/api/app/runs/" + run.ID + "/encounters/" + id

	rec := do(t, me, http.MethodGet, base, "")
	var raw map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &raw)
	if raw["run_id"] != run.ID || raw["module_id"] != m.ID || raw["campaign_id"] != nil || raw["status"] != "prepared" {
		t.Fatalf("run answer = %v", raw)
	}
	rec = do(t, me, http.MethodPut, base, `{"name":"A1","status":"complete","closeout_notes":"they fled"}`)
	if got := decodeJSON[model.Encounter](t, rec); rec.Code != http.StatusOK || got.Status != model.StatusComplete || got.CloseoutNotes != "they fled" {
		t.Fatalf("play-state edit = %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, me, http.MethodPut, base, `{"name":"A1 renamed","status":"complete"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("authored edit through a run = %d, want 400", rec.Code)
	}
	// The module keeps its content and never sees the run's play state.
	mod := decodeJSON[model.Encounter](t, do(t, me, http.MethodGet, "/api/app/modules/"+m.ID+"/encounters/"+id, ""))
	if mod.Name != "A1" || mod.Status != "" || mod.CloseoutNotes != "" {
		t.Fatalf("module after a run edit = %+v", mod)
	}
	// A second run of the same module starts fresh.
	run2 := decodeJSON[model.Run](t, do(t, me, http.MethodPost, "/api/app/runs", `{"module_id":"`+m.ID+`","name":"Second table"}`))
	if got := decodeJSON[model.Encounter](t, do(t, me, http.MethodGet, "/api/app/runs/"+run2.ID+"/encounters/"+id, "")); got.Status != model.StatusPrepared {
		t.Fatalf("second run = %+v", got)
	}
}

func TestRuns_UnlinkedRunCantPushOrRelease(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	h.cfg.CombatPush = &stubPusher{}
	h.cfg.PartyTreasure = &stubReleaser{}
	me, _, id, run := newRun(t, h)
	base := "/api/app/runs/" + run.ID + "/encounters/" + id
	rec := do(t, me, http.MethodPost, base+"/push-combat", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("push on an unlinked run = %d %s", rec.Code, rec.Body)
	}
	_ = do(t, me, http.MethodPut, base, `{"name":"A1","status":"complete"}`)
	if rec := do(t, me, http.MethodPost, base+"/release", ""); rec.Code != http.StatusConflict {
		t.Fatalf("release on a run with no party = %d %s", rec.Code, rec.Body)
	}
}

func TestRuns_LinkReleaseAndReceiptGuard(t *testing.T) {
	h, _ := newHandler(t, true, 0) // the lets-roll stub says the caller GMs any game
	rel := &stubReleaser{}
	h.cfg.PartyTreasure = rel
	me, m, id, run := newRun(t, h)

	rec := do(t, me, http.MethodPut, "/api/app/runs/"+run.ID, `{"lets_roll_game_id":"g9","party_id":"g9"}`)
	if linked := decodeJSON[model.Run](t, rec); rec.Code != http.StatusOK || linked.LetsRollGameID != "g9" || linked.PartyID != "g9" {
		t.Fatalf("link = %d %s", rec.Code, rec.Body)
	}
	base := "/api/app/runs/" + run.ID + "/encounters/" + id
	_ = do(t, me, http.MethodPut, base, `{"name":"A1","status":"complete"}`)
	if rec := do(t, me, http.MethodPost, base+"/release?force=true", ""); rec.Code != http.StatusOK {
		t.Fatalf("release = %d %s", rec.Code, rec.Body)
	}
	// The receipt keeps the encounter: the module can't delete it while this run
	// has released it.
	rec = do(t, me, http.MethodDelete, "/api/app/modules/"+m.ID+"/encounters/"+id, "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete a released encounter from the module = %d %s", rec.Code, rec.Body)
	}
	// Another run of the module can't delete it either.
	other := decodeJSON[model.Run](t, do(t, me, http.MethodPost, "/api/app/runs", `{"module_id":"`+m.ID+`"}`))
	if rec := do(t, me, http.MethodDelete, "/api/app/runs/"+other.ID+"/encounters/"+id, ""); rec.Code != http.StatusConflict {
		t.Fatalf("delete from another run = %d %s", rec.Code, rec.Body)
	}
	// The run that released it can: the encounter and its own receipt go together.
	if rec := do(t, me, http.MethodDelete, base, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete from the releasing run = %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, me, http.MethodGet, "/api/app/modules/"+m.ID+"/encounters/"+id, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("after delete, module get = %d", rec.Code)
	}
}

func TestRuns_LinkNeedsGMAndDefaultStaysPut(t *testing.T) {
	h, _ := newHandler(t, false, 0) // the lets-roll stub says the caller GMs nothing
	me, _, _, run := newRun(t, h)
	if rec := do(t, me, http.MethodPut, "/api/app/runs/"+run.ID, `{"lets_roll_game_id":"g9"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("link a game you don't GM = %d", rec.Code)
	}
	if rec := do(t, me, http.MethodPut, "/api/app/runs/"+run.ID, `{"name":"Renamed"}`); rec.Code != http.StatusOK {
		t.Fatalf("rename = %d", rec.Code)
	}

	// A game's own campaign run can't be moved to another game.
	h2, _ := newHandler(t, true, 0)
	g := newGame(t, h2)
	if rec := do(t, g.me, http.MethodPut, "/api/app/runs/"+g.runID, `{"lets_roll_game_id":"g9"}`); rec.Code != http.StatusConflict {
		t.Fatalf("relink a campaign's run = %d %s", rec.Code, rec.Body)
	}
}

// Linking a run asks lets-roll as the caller: a game they don't GM or aren't in is
// 403, and an outage is a 502, never a silent allow. The run stays unlinked.
func TestRuns_LinkChecksLetsRoll(t *testing.T) {
	for name, tc := range map[string]struct {
		amGM   bool
		status int
		want   int
	}{
		"not a GM":     {false, 0, http.StatusForbidden},
		"not a member": {false, http.StatusNotFound, http.StatusForbidden},
		"outage":       {true, http.StatusInternalServerError, http.StatusBadGateway},
	} {
		h, _ := newHandler(t, tc.amGM, tc.status)
		me, _, _, run := newRun(t, h)
		if rec := do(t, me, http.MethodPut, "/api/app/runs/"+run.ID, `{"lets_roll_game_id":"g9"}`); rec.Code != tc.want {
			t.Errorf("%s: link = %d %s, want %d", name, rec.Code, rec.Body, tc.want)
		}
		if got := decodeJSON[model.Run](t, do(t, me, http.MethodGet, "/api/app/runs/"+run.ID, "")); got.LetsRollGameID != "" {
			t.Errorf("%s: run linked to %q anyway", name, got.LetsRollGameID)
		}
	}
}

func TestRuns_AnyLinkedRunPushes(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	pusher := &stubPusher{}
	h.cfg.CombatPush = pusher
	me, m, id, run := newRun(t, h)
	do(t, me, http.MethodPut, "/api/app/modules/"+m.ID+"/encounters/"+id, `{"name":"A1","content":`+goblinsContent+`}`)
	if rec := do(t, me, http.MethodPost, "/api/app/runs/"+run.ID+"/encounters/"+id+"/push-combat", ""); rec.Code != http.StatusConflict {
		t.Fatalf("push from an unlinked run = %d %s", rec.Code, rec.Body)
	}
	_ = do(t, me, http.MethodPut, "/api/app/runs/"+run.ID, `{"lets_roll_game_id":"g1"}`)
	if rec := do(t, me, http.MethodPost, "/api/app/runs/"+run.ID+"/encounters/"+id+"/push-combat", ""); rec.Code != http.StatusOK || pusher.game != "g1" || pusher.in.RunID != run.ID || pusher.in.MainRun {
		t.Fatalf("push from a second run of g1 = %d %s (game %q, sent %+v)", rec.Code, rec.Body, pusher.game, pusher.in)
	}

	// g1's own (default) run pushes too.
	g := newGame(t, h)
	enc := decodeJSON[model.Encounter](t, do(t, g.me, http.MethodPost, g.enc, goblins))
	rec := do(t, g.me, http.MethodPost, g.runEnc+"/"+enc.ID+"/push-combat", "")
	if rec.Code != http.StatusOK || pusher.game != "g1" {
		t.Fatalf("push from the main run = %d %s (game %q)", rec.Code, rec.Body, pusher.game)
	}
}

func TestReleaseKeyIncludesTheRun(t *testing.T) {
	if k := (scope{mainRun: true, runID: "r1"}).releaseKey("e1"); k != "e1" {
		t.Errorf("main run key = %q, want the bare encounter id (past releases replay)", k)
	}
	if k := (scope{runID: "r2"}).releaseKey("e1"); k != "r2:e1" {
		t.Errorf("other run key = %q, want r2:e1", k)
	}
}

// oxgu.3: lets-roll's pull reads exactly what a push sends, run and all; only
// the game's main run says eb_main_run (lets-roll adopts pre-run copies by it).
func TestRuns_CombatPullMatchesThePush(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	pusher := &stubPusher{}
	h.cfg.CombatPush = pusher
	me, m, id, run := newRun(t, h)
	do(t, me, http.MethodPut, "/api/app/modules/"+m.ID+"/encounters/"+id, `{"name":"A1","content":`+goblinsContent+`}`)
	if rec := do(t, me, http.MethodGet, "/api/app/runs/"+run.ID+"/encounters/"+id+"/combat", ""); rec.Code != http.StatusConflict {
		t.Fatalf("pull from an unlinked run = %d %s", rec.Code, rec.Body)
	}
	_ = do(t, me, http.MethodPut, "/api/app/runs/"+run.ID, `{"lets_roll_game_id":"g1"}`)
	got := decodeJSON[combatpush.Input](t, do(t, me, http.MethodGet, "/api/app/runs/"+run.ID+"/encounters/"+id+"/combat", ""))
	if got.EncounterID != id || got.RunID != run.ID || got.MainRun || len(got.Monsters) != 2 {
		t.Fatalf("second run's pull = %+v", got)
	}
	sc := store.Scope{Module: m.ID, Run: run.ID, Mode: store.Progress}
	closed, err := h.cfg.Store.Get(t.Context(), sc, id)
	if err != nil {
		t.Fatal(err)
	}
	closed.Status = model.StatusComplete
	if err := h.cfg.Store.Put(t.Context(), sc, closed); err != nil {
		t.Fatal(err)
	}
	if rec := do(t, me, http.MethodGet, "/api/app/runs/"+run.ID+"/encounters/"+id+"/combat", ""); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"status":"complete"`) {
		t.Fatalf("a complete room's combat = %d %s, want 409 with its status", rec.Code, rec.Body)
	}

	g := newGame(t, h)
	enc := decodeJSON[model.Encounter](t, do(t, g.me, http.MethodPost, g.enc, goblins))
	main := decodeJSON[combatpush.Input](t, do(t, g.me, http.MethodGet, g.runEnc+"/"+enc.ID+"/combat", ""))
	if main.RunID != g.runID || !main.MainRun {
		t.Fatalf("main run's pull = %+v", main)
	}
	if rec := do(t, g.me, http.MethodPost, g.runEnc+"/"+enc.ID+"/push-combat", ""); rec.Code != http.StatusOK || pusher.in.RunID != main.RunID || !pusher.in.MainRun || len(pusher.in.Monsters) != len(main.Monsters) {
		t.Fatalf("push = %d, sent %+v, pull %+v", rec.Code, pusher.in, main)
	}
	// syys: the pull, like the push, sends a weak row as the Weak template Mod (was a 422).
	weak := decodeJSON[model.Encounter](t, do(t, g.me, http.MethodPost, g.enc, `{"name":"C23","content":[{"id":"f","type":"monster","monster":{"ref":{"game_id":"fungi"},"count":2,"adjustment":"weak"}}]}`))
	pulled := decodeJSON[combatpush.Input](t, do(t, g.me, http.MethodGet, g.runEnc+"/"+weak.ID+"/combat", ""))
	if len(pulled.Monsters) != 2 || pulled.Monsters[1].Ref.Base == nil || !strings.Contains(string(pulled.Monsters[1].Ref.Modifications[0]), combatpush.WeakTemplateID) {
		t.Fatalf("weak pull = %+v", pulled)
	}
}

// gql1.8: in a run the SPA saves the module, then the run with the module's content
// as saved. A gear line the module's save added must read the same when the client
// sends it back (sale_class defaulted), or the run sees an authored change and 400s.
func TestRuns_SaveAfterModuleAddsGear(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	me, m, id, run := newRun(t, h)
	body := `{"name":"A1","content":[{"id":"mon","type":"monster","monster":{"ref":{"game_id":"Monsters:1"},"count":1,"adjustment":"none","loadout":[{"ref":{"game_id":"Weapons:1"},"qty":1}]}}]}`
	mod := decodeJSON[model.Encounter](t, do(t, me, http.MethodPut, "/api/app/modules/"+m.ID+"/encounters/"+id, body))
	if len(mod.Content) != 2 || mod.Content[1].Treasure == nil || mod.Content[1].Treasure.SaleClass != model.SaleNormal {
		t.Fatalf("module content = %+v", mod.Content)
	}
	c, _ := json.Marshal(mod.Content)
	if rec := do(t, me, http.MethodPut, "/api/app/runs/"+run.ID+"/encounters/"+id, `{"name":"A1","content":`+string(c)+`}`); rec.Code != http.StatusOK {
		t.Fatalf("run save = %d %s", rec.Code, rec.Body)
	}
}

// zgky: a party lets-roll doesn't know is linked only when party-treasure says
// the caller GMs it. This is the only guard against releasing into someone
// else's party, so each refusal path is pinned here.
func TestRuns_LinkStubParty(t *testing.T) {
	// lets-roll 404s every id but game 77 (the caller GMs it) and 78 (they don't).
	lr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/games/77", "/api/v1/games/77ABC":
			_ = json.NewEncoder(w).Encode(letsroll.Game{ID: json.RawMessage("77"), AmGM: true})
		case "/api/v1/games/78":
			_ = json.NewEncoder(w).Encode(letsroll.Game{ID: json.RawMessage("78")})
		case "/api/v1/games/forbidden":
			w.WriteHeader(http.StatusForbidden)
		case "/api/v1/games/broken":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(lr.Close)
	for _, tc := range []struct {
		name, party string
		pt          *stubReleaser // nil = party-treasure off
		code        int
		stored      string
		asked       bool
	}{
		{"pt says gm", "P1", &stubReleaser{gmAm: "true"}, 200, "P1", true},
		{"pt says not gm", "P1", &stubReleaser{}, 403, "", true},
		{"pt unreachable", "P1", &stubReleaser{gmErr: errors.New("down")}, 502, "", true},
		{"pt off", "P1", nil, 403, "", false},
		{"adopted, caller gms the game", "P1", &stubReleaser{gmGame: "77"}, 200, "77", true},
		{"adopted, caller doesn't gm the game", "P1", &stubReleaser{gmGame: "78"}, 403, "", true},
		{"adopted into a game lets-roll hides", "P1", &stubReleaser{gmGame: "79"}, 403, "", true},
		// lets-roll knows the id: its answer stands and party-treasure isn't asked.
		{"lets-roll game not gm", "78", &stubReleaser{gmAm: "true"}, 403, "", false},
		{"lets-roll forbids", "forbidden", &stubReleaser{gmAm: "true"}, 403, "", false},
		{"lets-roll broken", "broken", &stubReleaser{gmAm: "true"}, 502, "", false},
		{"lets-roll game gm", "77", &stubReleaser{}, 200, "77", false},
		// Rails casts "77ABC" to game 77: that answer is for another id, so PT decides.
		{"id lets-roll casts to a game the caller gms", "77ABC", &stubReleaser{}, 403, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := newHandler(t, true, 0)
			h.cfg.Games = letsroll.New(lr.URL)
			if tc.pt != nil {
				h.cfg.PartyTreasure = tc.pt
			}
			me, _, _, run := newRun(t, h)
			rec := do(t, me, http.MethodPut, "/api/app/runs/"+run.ID, `{"party_id":"`+tc.party+`"}`)
			if rec.Code != tc.code {
				t.Fatalf("link = %d %s, want %d", rec.Code, rec.Body, tc.code)
			}
			got := decodeJSON[model.Run](t, do(t, me, http.MethodGet, "/api/app/runs/"+run.ID, ""))
			if got.PartyID != tc.stored {
				t.Fatalf("stored party_id = %q, want %q", got.PartyID, tc.stored)
			}
			if tc.pt != nil && (len(tc.pt.gmAsked) > 0) != tc.asked {
				t.Fatalf("party-treasure asked = %v, want %v", tc.pt.gmAsked, tc.asked)
			}
			if tc.asked && tc.pt.gmAsked[0] != tc.party+" u7" {
				t.Fatalf("asked party-treasure %q, want the party and the caller's sub", tc.pt.gmAsked[0])
			}
		})
	}
}

// b9wd: a GM deletes their own run; it vanishes with its pointers and play state
// (its release receipt too, so the module can then drop the encounter and itself).
func TestRuns_Delete(t *testing.T) {
	h, mem := newHandler(t, true, 0)
	h.cfg.PartyTreasure = &stubReleaser{}
	me, m, id, run := newRun(t, h)
	if rec := do(t, me, http.MethodPut, "/api/app/runs/"+run.ID, `{"lets_roll_game_id":"9","party_id":"9"}`); rec.Code != http.StatusOK {
		t.Fatalf("link = %d %s", rec.Code, rec.Body)
	}
	base := "/api/app/runs/" + run.ID + "/encounters/" + id
	_ = do(t, me, http.MethodPut, base, `{"name":"A1","status":"complete"}`)
	if rec := do(t, me, http.MethodPost, base+"/release?force=true", ""); rec.Code != http.StatusOK {
		t.Fatalf("release = %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, me, http.MethodDelete, "/api/app/modules/"+m.ID, ""); rec.Code != http.StatusConflict {
		t.Fatalf("module delete while a run exists = %d", rec.Code)
	}

	if rec := do(t, moduleRoutes(h, "u8"), http.MethodDelete, "/api/app/runs/"+run.ID, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("someone else deletes my run = %d", rec.Code)
	}
	if rec := do(t, me, http.MethodDelete, "/api/app/runs/"+run.ID, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, me, http.MethodGet, "/api/app/runs/"+run.ID, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("get after delete = %d", rec.Code)
	}
	if runs := decodeJSON[[]model.Run](t, do(t, me, http.MethodGet, "/api/app/runs", "")); len(runs) != 0 {
		t.Fatalf("runs after delete = %+v", runs)
	}
	for k := range mem.items {
		if strings.Contains(k, run.ID) {
			t.Fatalf("left behind %q", strings.ReplaceAll(k, "\x00", " | "))
		}
	}
	// The receipt went with the run, so the module can drop the encounter, then itself.
	if rec := do(t, me, http.MethodDelete, "/api/app/modules/"+m.ID+"/encounters/"+id, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("module encounter delete after the run's = %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, me, http.MethodDelete, "/api/app/modules/"+m.ID, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("module delete after its run's = %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, me, http.MethodDelete, "/api/app/runs/"+run.ID, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("delete twice = %d", rec.Code)
	}
}

// A migrated game's main run stays: the game's routes resolve to it.
func TestRuns_DeleteRefusesAGamesMainRun(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	if rec := do(t, g.me, http.MethodDelete, "/api/app/runs/"+g.runID, ""); rec.Code != http.StatusConflict {
		t.Fatalf("delete a game's main run = %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, g.me, http.MethodGet, "/api/app/runs/"+g.runID, ""); rec.Code != http.StatusOK {
		t.Fatalf("main run after refused delete = %d", rec.Code)
	}
}

// noDefault fails only the read of a game's DEFAULT.
type noDefault struct{ *memDynamo }

func (n noDefault) GetItem(ctx context.Context, in *dynamodb.GetItemInput, o ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if av(in.Key["sk"]) == "DEFAULT" {
		return nil, errBoom
	}
	return n.memDynamo.GetItem(ctx, in, o...)
}

func TestRuns_UnlinkNeedsToKnowTheMainRun(t *testing.T) {
	h, mem := newHandler(t, true, 0)
	g := newGame(t, h)
	h.cfg.Store = store.NewCompat(noDefault{mem}, "t")
	if rec := do(t, g.me, http.MethodPut, "/api/app/runs/"+g.runID, `{"lets_roll_game_id":""}`); rec.Code != http.StatusInternalServerError {
		t.Fatalf("unlink = %d %s, want 500", rec.Code, rec.Body)
	}
	if r, err := h.cfg.Store.GetRun(context.Background(), g.runID); err != nil || r.LetsRollGameID != "g1" {
		t.Fatalf("run = %+v, %v, want it still linked", r, err)
	}
}
