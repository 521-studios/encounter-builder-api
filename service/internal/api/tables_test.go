package api

import (
	"net/http"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/model"
)

// gql1.5: a table is authored; a run rolls on it, and a rolled creature takes kills.
func TestTables(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	me, m, id, run := newRun(t, h)
	mod := "/api/app/modules/" + m.ID + "/encounters/" + id
	content := `[{"id":"t1","type":"table","table":{"name":"Wandering","die":"d6","rows":[` +
		`{"min":1,"max":3,"text":"nothing"},{"min":4,"max":6,"text":"goblins","monster":{"ref":{"game_id":"gob"},"count":2,"adjustment":"none"}}]}}]`
	if rec := do(t, me, http.MethodPut, mod, `{"name":"A1","content":[{"id":"t1","type":"table","table":{"name":"x","die":"d6","rows":[{"min":1,"max":4},{"min":3,"max":6}]}}]}`); rec.Code != http.StatusOK {
		t.Fatalf("overlapping rows = %d, want 200 (saved as typed)", rec.Code)
	}
	// A module stores no rolls, so it doesn't judge any it's sent.
	if rec := do(t, me, http.MethodPut, mod, `{"name":"A1","rolled":{"nope":[{"id":"r","value":1}]},"content":`+content+`}`); rec.Code != http.StatusOK {
		t.Fatalf("save = %d %s", rec.Code, rec.Body)
	}

	base := "/api/app/runs/" + run.ID + "/encounters/" + id
	if rec := do(t, me, http.MethodPut, base, `{"name":"A1","rolled":{"t1":[{"id":"r0","value":7}]},"content":`+content+`}`); rec.Code != http.StatusOK {
		t.Fatalf("roll no row covers = %d, want 200 (the GM rolled it)", rec.Code)
	}
	// Carrying the uncovered roll back keeps it stored.
	rec := do(t, me, http.MethodPut, base, `{"name":"A1","rolled":{"t1":[{"id":"r0","value":7},{"id":"r1","value":5}]},"content":`+content+`}`)
	if e := decodeJSON[model.Encounter](t, rec); rec.Code != http.StatusOK || len(e.Rolled["t1"]) != 2 {
		t.Fatalf("roll = %d %s", rec.Code, rec.Body)
	}
	// 6jz2: a roll's close-out choices are play state: a run stores them, and a bad one is a 400.
	roll := func(outcome string) string {
		return `{"name":"A1","rolled":{"t1":[{"id":"r1","value":5,"outcomes":{"gear2.0":` + outcome + `}}]},"content":` + content + `}`
	}
	if rec := do(t, me, http.MethodPut, base, roll(`{"value_degree":"great"}`)); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad outcome = %d, want 400", rec.Code)
	}
	if rec := do(t, me, http.MethodPut, base, roll(`{"qty_moving":0,"state":"destroyed","state_note":"x"}`)); rec.Code != http.StatusOK {
		t.Fatalf("outcome = %d %s", rec.Code, rec.Body)
	}
	if o := decodeJSON[model.Encounter](t, do(t, me, http.MethodGet, base, "")).Rolled["t1"][0].Outcomes["gear2.0"]; o.QtyMoving == nil || *o.QtyMoving != 0 || o.State != model.TreasureDestroyed || o.StateNote != "x" {
		t.Fatalf("stored outcome = %+v", o)
	}
	if e := decodeJSON[model.Encounter](t, do(t, me, http.MethodGet, mod, "")); e.Rolled != nil {
		t.Fatalf("module carries the run's rolls %v", e.Rolled)
	}
	if rec := do(t, me, http.MethodPost, base+"/kills", `{"eb_monster_key":"t1/r1:2","killed":true}`); rec.Code != http.StatusOK {
		t.Fatalf("kill of a rolled creature = %d %s", rec.Code, rec.Body)
	}
}
