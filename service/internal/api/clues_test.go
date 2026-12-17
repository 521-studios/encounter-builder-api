package api

import (
	"net/http"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/model"
)

// gql1.10: clue rows are authored; a run ticks the ones found; stale ticks prune.
func TestClues(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	me, m, id, run := newRun(t, h)
	mod := "/api/app/modules/" + m.ID + "/encounters/" + id
	content := `[{"id":"c1","type":"clue","clue":{"name":"Ralso's journal","text":"names Pratchett","after":["e24"],"check":{"skill":"Perception","dc":18}}},` +
		`{"id":"c2","type":"clue","clue":{"name":"Ledger"}}]`
	if rec := do(t, me, http.MethodPut, mod, `{"name":"A1","content":[{"id":"c1","type":"clue"}]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("clue without payload = %d, want 400", rec.Code)
	}
	rec := do(t, me, http.MethodPut, mod, `{"name":"A1","content":`+content+`}`)
	if e := decodeJSON[model.Encounter](t, rec); rec.Code != http.StatusOK || e.Content[0].Clue.Check.DC != 18 || e.Content[0].Clue.After[0] != "e24" {
		t.Fatalf("save = %d %s", rec.Code, rec.Body)
	}

	base := "/api/app/runs/" + run.ID + "/encounters/" + id
	if rec := do(t, me, http.MethodPut, base, `{"name":"A1","found":["nope"],"content":`+content+`}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown clue found = %d, want 400", rec.Code)
	}
	if e := decodeJSON[model.Encounter](t, do(t, me, http.MethodPut, base, `{"name":"A1","found":["c1"],"content":`+content+`}`)); len(e.Found) != 1 {
		t.Fatalf("found = %v", e.Found)
	}
	if e := decodeJSON[model.Encounter](t, do(t, me, http.MethodGet, mod, "")); e.Found != nil {
		t.Fatalf("module carries the run's found %v", e.Found)
	}
	// The author deletes c1: the run's found tick is pruned, not refused.
	trimmed := `[{"id":"c2","type":"clue","clue":{"name":"Ledger"}}]`
	do(t, me, http.MethodPut, mod, `{"name":"A1","found":["c1"],"content":`+trimmed+`}`)
	rec = do(t, me, http.MethodPut, base, `{"name":"A1","found":["c1"],"content":`+trimmed+`}`)
	if e := decodeJSON[model.Encounter](t, rec); rec.Code != http.StatusOK || len(e.Found) != 0 {
		t.Fatalf("stale found = %d %s", rec.Code, rec.Body)
	}
}
