package api

import (
	"net/http"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/combatpush"
	"github.com/521studios/encounter-builder-api/internal/model"
)

// gql1.4: an encounter's variants filter what a run pushes; the run picks one.
func TestEncounterVariants(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	me, m, id, run := newRun(t, h)
	mod := "/api/app/modules/" + m.ID + "/encounters/" + id
	variants := `"variants":[{"id":"lo","name":"Subtier 1-2","kind":"subtier","default":true},{"id":"hi","name":"Subtier 3-4","kind":"subtier"}]`
	content := `[{"id":"m1","type":"monster","only_in":["lo"],"monster":{"ref":{"game_id":"gob"},"count":2,"adjustment":"none"}},` +
		`{"id":"m2","type":"monster","only_in":["hi"],"monster":{"ref":{"game_id":"ogre"},"count":1,"adjustment":"none"}}]`

	if rec := do(t, me, http.MethodPut, mod, `{"name":"A1","content":`+content+`}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("only_in without variants = %d, want 400", rec.Code)
	}
	rec := do(t, me, http.MethodPut, mod, `{"name":"A1",`+variants+`,"treasure_bundles":2,"content":`+content+`}`)
	if e := decodeJSON[model.Encounter](t, rec); rec.Code != http.StatusOK || len(e.Variants) != 2 || e.TreasureBundles != 2 || len(e.Content[0].OnlyIn) != 1 {
		t.Fatalf("save = %d %s", rec.Code, rec.Body)
	}
	// An old client that omits variants keeps them.
	if e := decodeJSON[model.Encounter](t, do(t, me, http.MethodPut, mod, `{"name":"A1","content":`+content+`}`)); len(e.Variants) != 2 {
		t.Fatalf("omit dropped variants: %+v", e.Variants)
	}

	do(t, me, http.MethodPut, "/api/app/runs/"+run.ID, `{"lets_roll_game_id":"g9"}`)
	base := "/api/app/runs/" + run.ID + "/encounters/" + id
	combat := func() []combatpush.Monster {
		return decodeJSON[combatpush.Input](t, do(t, me, http.MethodGet, base+"/combat", "")).Monsters
	}
	if ms := combat(); len(ms) != 2 || ms[0].Ref.GameID != "gob" {
		t.Fatalf("default variant pushes %+v", ms)
	}
	if rec := do(t, me, http.MethodPut, base, `{"name":"A1","variant":"nope","content":`+content+`}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown variant = %d, want 400", rec.Code)
	}
	if e := decodeJSON[model.Encounter](t, do(t, me, http.MethodPut, base, `{"name":"A1","variant":"hi","content":`+content+`}`)); e.Variant != "hi" {
		t.Fatalf("run pick = %q", e.Variant)
	}
	if ms := combat(); len(ms) != 1 || ms[0].Ref.GameID != "ogre" {
		t.Fatalf("hi variant pushes %+v", ms)
	}
	// The pick is the run's: the module copy has none, and a run can't edit variants.
	if e := decodeJSON[model.Encounter](t, do(t, me, http.MethodGet, mod, "")); e.Variant != "" {
		t.Fatalf("module carries the run's pick %q", e.Variant)
	}
	if rec := do(t, me, http.MethodPut, base, `{"name":"A1","variants":[],"content":`+content+`}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("run edits variants = %d, want 400", rec.Code)
	}
	// Released: the package went out under this variant, so switching is a 409.
	do(t, me, http.MethodPut, "/api/app/runs/"+run.ID, `{"party_id":"p1"}`)
	do(t, me, http.MethodPut, base, `{"name":"A1","status":"complete","content":`+content+`}`)
	if rec := do(t, me, http.MethodPost, base+"/release?force=true", ""); rec.Code != http.StatusOK {
		t.Fatalf("release = %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, me, http.MethodPut, base, `{"name":"A1","variant":"lo","content":`+content+`}`); rec.Code != http.StatusConflict {
		t.Fatalf("switch after release = %d, want 409", rec.Code)
	}
}
