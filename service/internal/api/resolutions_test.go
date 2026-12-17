package api

import (
	"net/http"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/model"
)

// n4ol: resolution rows are authored; a run ticks them; stale ticks are pruned.
func TestResolutions(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	me, m, id, run := newRun(t, h)
	mod := "/api/app/modules/" + m.ID + "/encounters/" + id
	content := `[{"id":"r1","type":"resolution","resolution":{"name":"Defeated"}},` +
		`{"id":"r2","type":"resolution","resolution":{"name":"Talked down","replaces_combat_xp":true}},` +
		`{"id":"x1","type":"xp_award","if_resolved":["r2"],"xp_award":{"amount":50}}]`
	if rec := do(t, me, http.MethodPut, mod, `{"name":"A1","content":[{"id":"x1","type":"xp_award","if_resolved":["r9"],"xp_award":{"amount":50}}]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown if_resolved = %d, want 400", rec.Code)
	}
	rec := do(t, me, http.MethodPut, mod, `{"name":"A1","content":`+content+`}`)
	if e := decodeJSON[model.Encounter](t, rec); rec.Code != http.StatusOK || !e.Content[1].Resolution.ReplacesCombatXP || e.Content[2].IfResolved[0] != "r2" {
		t.Fatalf("save = %d %s", rec.Code, rec.Body)
	}

	base := "/api/app/runs/" + run.ID + "/encounters/" + id
	if rec := do(t, me, http.MethodPut, base, `{"name":"A1","resolutions":["r9"],"content":`+content+`}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown tick = %d, want 400", rec.Code)
	}
	if e := decodeJSON[model.Encounter](t, do(t, me, http.MethodPut, base, `{"name":"A1","resolutions":["r2"],"content":`+content+`}`)); len(e.Resolutions) != 1 {
		t.Fatalf("tick = %v", e.Resolutions)
	}
	if e := decodeJSON[model.Encounter](t, do(t, me, http.MethodGet, mod, "")); e.Resolutions != nil {
		t.Fatalf("module carries the run's ticks %v", e.Resolutions)
	}

	// The author deletes r2; the run's next save carries the stale tick back (through
	// the module first, as the SPA does) and it's pruned, not refused.
	trimmed := `[{"id":"r1","type":"resolution","resolution":{"name":"Defeated"}}]`
	if rec := do(t, me, http.MethodPut, mod, `{"name":"A1","resolutions":["r2"],"content":`+trimmed+`}`); rec.Code != http.StatusOK {
		t.Fatalf("module save with a stale tick = %d %s", rec.Code, rec.Body)
	}
	rec = do(t, me, http.MethodPut, base, `{"name":"A1","resolutions":["r2"],"content":`+trimmed+`}`)
	if e := decodeJSON[model.Encounter](t, rec); rec.Code != http.StatusOK || len(e.Resolutions) != 0 {
		t.Fatalf("run save with a stale tick = %d %s", rec.Code, rec.Body)
	}
}
