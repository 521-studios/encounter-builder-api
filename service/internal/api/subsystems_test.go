package api

import (
	"net/http"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/model"
)

// gql1.6: a subsystem is authored; a run keeps a display-only points tally.
func TestSubsystems(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	me, m, id, run := newRun(t, h)
	mod := "/api/app/modules/" + m.ID + "/encounters/" + id
	content := `[{"id":"s1","type":"subsystem","subsystem":{"kind":"chase","name":"Chasing Phinick","degrees":{"critical_success":2,"success":1,"critical_failure":-1},` +
		`"obstacles":[{"name":"Crowded market","checks":[{"skill":"Acrobatics","dc":18}],"points":4}],"thresholds":[{"points":8,"text":"caught"},{"points":4}]}}]`
	// A module stores no tally, so it doesn't judge one it's sent.
	if rec := do(t, me, http.MethodPut, mod, `{"name":"A1","points":{"nope":1},"content":`+content+`}`); rec.Code != http.StatusOK {
		t.Fatalf("save = %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, me, http.MethodPut, mod, `{"name":"A1","content":[{"id":"s1","type":"subsystem","subsystem":{"name":"x","obstacles":[{"name":"o","checks":[{"skill":"Acrobatics","dc":-2}]}]}}]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("negative dc = %d, want 400", rec.Code)
	}

	base := "/api/app/runs/" + run.ID + "/encounters/" + id
	if rec := do(t, me, http.MethodPut, base, `{"name":"A1","points":{"nope":1},"content":`+content+`}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("points on a missing row = %d, want 400", rec.Code)
	}
	rec := do(t, me, http.MethodPut, base, `{"name":"A1","points":{"s1":-1},"content":`+content+`}`)
	if e := decodeJSON[model.Encounter](t, rec); rec.Code != http.StatusOK || e.Points["s1"] != -1 {
		t.Fatalf("tally = %d %s", rec.Code, rec.Body)
	}
	// Omit keeps it.
	if e := decodeJSON[model.Encounter](t, do(t, me, http.MethodPut, base, `{"name":"A1","content":`+content+`}`)); e.Points["s1"] != -1 {
		t.Fatalf("omitted points dropped the tally: %v", e.Points)
	}
	if e := decodeJSON[model.Encounter](t, do(t, me, http.MethodGet, mod, "")); e.Points != nil || e.Content[0].Subsystem.Thresholds[0].Points != 8 {
		t.Fatalf("module = %+v", e)
	}
}
