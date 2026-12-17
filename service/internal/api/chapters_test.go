package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/model"
)

func TestChapter_CreateListUpdateDelete(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me

	rec := do(t, router, http.MethodPost, g.chs, `{"name":"Chapter 1","order":1}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var created model.Chapter
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if created.ID == "" || created.ModuleID != g.modID || created.CampaignID != "" || created.Order != 1 {
		t.Fatalf("server-owned fields wrong: %+v", created)
	}

	// rename + reorder
	rec = do(t, router, http.MethodPut, g.chs+"/"+created.ID, `{"name":"Prologue","order":0}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	var updated model.Chapter
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if updated.Name != "Prologue" || updated.Order != 0 || updated.ID != created.ID {
		t.Fatalf("update did not apply: %+v", updated)
	}

	rec = do(t, router, http.MethodGet, g.chs, "")
	var list []model.Chapter
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list) != 1 || list[0].Name != "Prologue" {
		t.Fatalf("list = %+v, want one Prologue", list)
	}

	if rec = do(t, router, http.MethodDelete, g.chs+"/"+created.ID, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d, want 204", rec.Code)
	}
	rec = do(t, router, http.MethodGet, g.chs, "")
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list) != 0 {
		t.Fatalf("after delete list = %+v, want empty", list)
	}
}

// order-only omission: a rename with no "order" must not reset the order.
func TestChapter_UpdateKeepsOrderWhenOmitted(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me
	rec := do(t, router, http.MethodPost, g.chs, `{"name":"C","order":7}`)
	var c model.Chapter
	_ = json.Unmarshal(rec.Body.Bytes(), &c)

	rec = do(t, router, http.MethodPut, g.chs+"/"+c.ID, `{"name":"C renamed"}`)
	var updated model.Chapter
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if updated.Order != 7 {
		t.Fatalf("omitted order was reset to %d, want 7", updated.Order)
	}
}

func TestChapter_MapPositionsRoundtripKeptWhenOmitted(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me
	// Create with a saved map layout.
	rec := do(t, router, http.MethodPost, g.chs, `{"name":"C","map_positions":{"e1":{"x":10,"y":20}}}`)
	var c model.Chapter
	_ = json.Unmarshal(rec.Body.Bytes(), &c)
	if string(c.MapPositions) != `{"e1":{"x":10,"y":20}}` {
		t.Fatalf("map_positions not stored on create: %s", c.MapPositions)
	}
	// A rename that omits map_positions must NOT wipe it (touch-only-when-supplied).
	rec = do(t, router, http.MethodPut, g.chs+"/"+c.ID, `{"name":"C renamed"}`)
	var renamed model.Chapter
	_ = json.Unmarshal(rec.Body.Bytes(), &renamed)
	if string(renamed.MapPositions) != `{"e1":{"x":10,"y":20}}` {
		t.Fatalf("omitted map_positions was wiped: %s", renamed.MapPositions)
	}
	// A drag-save that sends map_positions updates it.
	rec = do(t, router, http.MethodPut, g.chs+"/"+c.ID, `{"name":"C renamed","map_positions":{"e1":{"x":99,"y":5}}}`)
	var moved model.Chapter
	_ = json.Unmarshal(rec.Body.Bytes(), &moved)
	if string(moved.MapPositions) != `{"e1":{"x":99,"y":5}}` {
		t.Fatalf("map_positions not updated: %s", moved.MapPositions)
	}
}

func TestChapter_CreateValidationRejects(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	rec := do(t, g.me, http.MethodPost, g.chs, `{"order":1}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("nameless create = %d, want 400", rec.Code)
	}
}

func TestChapter_UpdateMissingIs404(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	rec := do(t, g.me, http.MethodPut, g.chs+"/nope", `{"name":"x"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("update missing = %d, want 404", rec.Code)
	}
}

// Mirror TestHandlers_StoreErrorsAre500 for chapters: every chapter handler must
// surface a store failure as 500, never a silent success or wrong status.
func TestChapterHandlers_StoreErrorsAre500(t *testing.T) {
	g := brokenGame(t)
	cases := map[string]struct{ method, path, body string }{
		"create": {http.MethodPost, g.chs, `{"name":"x"}`},
		"list":   {http.MethodGet, g.chs, ""},
		"update": {http.MethodPut, g.chs + "/id1", `{"name":"x"}`}, // loadChapter's non-NotFound path -> 500
		"delete": {http.MethodDelete, g.chs + "/id1", ""},
	}
	for name, tc := range cases {
		if rec := do(t, g.me, tc.method, tc.path, tc.body); rec.Code != http.StatusInternalServerError {
			t.Fatalf("%s under store error = %d, want 500", name, rec.Code)
		}
	}
}
