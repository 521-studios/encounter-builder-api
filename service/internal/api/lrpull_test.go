package api

import (
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/combatpush"
	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/go-chi/chi/v5"
)

// we5k.2.2.1: lets-roll lists a game's encounters, pulls one (prepared →
// executing, #69's body) and posts back its receipt. Auth is letsRollCaller's,
// tested in router_test; this mounts the routes bare.
func TestLetsRollPull(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	me, m, id, run := newRun(t, h)
	lr := chi.NewRouter()
	lr.Get("/api/app/lets-roll/games/{gameID}/encounters", h.listGameEncounters)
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
	want := pullEncounter{ID: id, Name: "A1", Status: model.StatusPrepared, CreatureCount: 2, Chapter: "Act 1", ChapterOrder: 1}
	if len(got.Runs) != 1 || got.Runs[0].RunID != run.ID || got.Runs[0].MainRun || len(got.Runs[0].Encounters) != 1 || got.Runs[0].Encounters[0] != want {
		t.Fatalf("list = %+v (the complete encounter is left out)", got)
	}

	for range 2 { // a re-pull of an executing encounter is the same 200
		rec := do(t, lr, http.MethodPost, enc("g9")+"/pull", "")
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

	// Unlinked: the game has no run again.
	do(t, me, http.MethodPut, "/api/app/runs/"+run.ID, `{"lets_roll_game_id":""}`)
	if rec := do(t, lr, http.MethodGet, games+"g9/encounters", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("after unlink = %d, want 404", rec.Code)
	}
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

// A custom creature without HP isn't pushed, so lets-roll's listing doesn't count it.
func TestCreatureCount_LeavesCustomOut(t *testing.T) {
	e := model.Encounter{Content: []model.ContentItem{
		{ID: "a", Type: model.ContentMonster, Monster: &model.MonsterEntry{Ref: model.ContentRef{GameID: "gob"}, Count: 2}},
		{ID: "c", Type: model.ContentMonster, Monster: &model.MonsterEntry{Ref: model.ContentRef{JSON: []byte(`{"name":"Bog Thing"}`)}, Count: 3}},
		{ID: "d", Type: model.ContentMonster, Monster: &model.MonsterEntry{Ref: model.ContentRef{JSON: []byte(`{"name":"Mud Wight","stat_block":{"defense":{"hitpoints":[{"hp":30}]}}}`)}}},
	}}
	if got := creatureCount(e); got != 3 {
		t.Fatalf("creatureCount = %d, want 3", got)
	}
}
