package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/model"
)

// quck: refs carry entry ids through a save, and a page opened before the module's refs
// gained them can still save play state in a run.
func TestEntryIDs_StoredAndNotAnAuthoredChange(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	me, m, id, run := newRun(t, h)
	module := "/api/app/modules/" + m.ID + "/encounters/" + id
	inRun := "/api/app/runs/" + run.ID + "/encounters/" + id
	body := func(ref, status string) string {
		return `{"name":"A1",` + status + `"content":[{"id":"m1","type":"monster","monster":{"ref":` + ref + `,"count":1,"adjustment":"none"}}]}`
	}
	const (
		withIDs = `{"base":{"entry_id":"e1","game_id":"g1"},"modifications":[{"template_entry_id":"e2","template_game_id":"g2"}],"json":{"name":"x"}}`
		older   = `{"base":{"game_id":"g1"},"modifications":[{"template_game_id":"g2"}],"json":{"name":"x"}}`
		another = `{"base":{"game_id":"g9"},"modifications":[{"template_game_id":"g2"}],"json":{"name":"x"}}`
	)
	if rec := do(t, me, http.MethodPut, module, body(withIDs, "")); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), withIDs) {
		t.Fatalf("module save = %d %s, want the ref as sent", rec.Code, rec.Body)
	}
	rec := do(t, me, http.MethodPut, inRun, body(older, `"status":"complete",`))
	if got := decodeJSON[model.Encounter](t, rec); rec.Code != http.StatusOK || got.Status != model.StatusComplete {
		t.Fatalf("run save from an older page = %d %s, want 200", rec.Code, rec.Body)
	}
	if rec := do(t, me, http.MethodGet, module, ""); !strings.Contains(rec.Body.String(), withIDs) {
		t.Errorf("the module lost its entry ids: %s", rec.Body)
	}
	if rec := do(t, me, http.MethodPut, inRun, body(another, `"status":"complete",`)); rec.Code != http.StatusBadRequest {
		t.Errorf("another creature through a run = %d, want 400", rec.Code)
	}
}
