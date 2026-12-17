package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/auth"
	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/521studios/encounter-builder-api/internal/store"
	"github.com/go-chi/chi/v5"
)

// moduleRoutes mounts the /modules routes (and the campaign routes, to cross-check)
// as caller sub, with the verified-token context the auth middleware would set.
func moduleRoutes(h *handler, sub string) http.Handler {
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := auth.WithSubject(auth.WithRawToken(req.Context(), "user-bearer"), sub)
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})
	h.mountModules(r)
	h.mountRuns(r)
	r.Mount("/", campaignRoutes(h))
	return r
}

func decodeJSON[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
	return v
}

func TestModules_CRUDAndOwnership(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	me, other := moduleRoutes(h, "u7"), moduleRoutes(h, "u8")

	if rec := do(t, me, http.MethodPost, "/api/app/modules", `{"name":"  "}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("blank name = %d", rec.Code)
	}
	rec := do(t, me, http.MethodPost, "/api/app/modules", `{"name":"Abomination Vaults"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	m := decodeJSON[model.Module](t, rec)
	if m.OwnerSub != "u7" || m.ID == "" {
		t.Fatalf("module = %+v", m)
	}
	base := "/api/app/modules/" + m.ID

	if mods := decodeJSON[[]model.Module](t, do(t, me, http.MethodGet, "/api/app/modules", "")); len(mods) != 1 {
		t.Fatalf("my modules = %+v", mods)
	}
	if mods := decodeJSON[[]model.Module](t, do(t, other, http.MethodGet, "/api/app/modules", "")); len(mods) != 0 {
		t.Fatalf("someone else's modules = %+v", mods)
	}
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, base, ""},
		{http.MethodPut, base, `{"name":"Mine now"}`},
		{http.MethodDelete, base, ""},
		{http.MethodGet, base + "/encounters", ""},
		{http.MethodPost, base + "/chapters", `{"name":"One"}`},
		{http.MethodGet, base + "/settings", ""},
	} {
		if rec := do(t, other, c.method, c.path, c.body); rec.Code != http.StatusNotFound {
			t.Errorf("%s %s by a non-owner = %d, want 404", c.method, c.path, rec.Code)
		}
	}
	if rec := do(t, me, http.MethodGet, "/api/app/modules/nope", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("missing module = %d", rec.Code)
	}
	if rec := do(t, me, http.MethodPut, base, `{"name":"AV"}`); rec.Code != http.StatusOK {
		t.Fatalf("rename = %d", rec.Code)
	}
	if rec := do(t, me, http.MethodDelete, base, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete an unused module = %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, me, http.MethodGet, base, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("after delete = %d", rec.Code)
	}
}

func TestModules_EncountersAreAuthoredOnly(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	me := moduleRoutes(h, "u7")
	m := decodeJSON[model.Module](t, do(t, me, http.MethodPost, "/api/app/modules", `{"name":"AV"}`))
	base := "/api/app/modules/" + m.ID + "/encounters"

	rec := do(t, me, http.MethodPost, base, `{"name":"A1"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	var raw map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &raw)
	if raw["module_id"] != m.ID || raw["campaign_id"] != nil || raw["status"] != "" {
		t.Fatalf("module answer = %v", raw)
	}
	id := raw["id"].(string)
	// A status in the body has nowhere to go on a module.
	rec = do(t, me, http.MethodPut, base+"/"+id, `{"name":"A1 Gate","status":"complete"}`)
	got := decodeJSON[model.Encounter](t, rec)
	if rec.Code != http.StatusOK || got.Name != "A1 Gate" || got.Status != "" || got.CompletedAt != nil {
		t.Fatalf("update = %d %+v", rec.Code, got)
	}
	list := decodeJSON[[]model.Encounter](t, do(t, me, http.MethodGet, base, ""))
	if len(list) != 1 || list[0].ModuleID != m.ID {
		t.Fatalf("list = %+v", list)
	}
	// Lifecycle routes belong to a run, not a module.
	if rec := do(t, me, http.MethodPost, base+"/"+id+"/release", ""); rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("release on a module = %d", rec.Code)
	}
	chs := "/api/app/modules/" + m.ID + "/chapters"
	ch := decodeJSON[model.Chapter](t, do(t, me, http.MethodPost, chs, `{"name":"One"}`))
	if ch.ModuleID != m.ID || ch.CampaignID != "" {
		t.Fatalf("chapter = %+v", ch)
	}
	cs := decodeJSON[model.CampaignSettings](t, do(t, me, http.MethodPut, "/api/app/modules/"+m.ID+"/settings", `{"party_level":3,"party_size":4}`))
	if cs.ModuleID != m.ID || cs.PartyLevel == nil || *cs.PartyLevel != 3 {
		t.Fatalf("settings = %+v", cs)
	}
	if rec := do(t, me, http.MethodDelete, base+"/"+id, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d", rec.Code)
	}
}

// A lets-roll game's campaign is a module too: its owner sees it under /modules,
// edits made there show on the campaign, and the module can't be deleted while
// the game's run holds its play history.
func TestModules_CampaignIsAModule(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	me := moduleRoutes(h, "u7")
	_ = do(t, me, http.MethodPost, encPath, `{"name":"Hall"}`) // the GM's first visit makes the module
	mods := decodeJSON[[]model.Module](t, do(t, me, http.MethodGet, "/api/app/modules", ""))
	if len(mods) != 1 {
		t.Fatalf("modules = %+v", mods)
	}
	enc := decodeJSON[[]model.Encounter](t, do(t, me, http.MethodGet, encPath, ""))[0]
	if enc.CampaignID != "g1" || enc.ModuleID != "" {
		t.Fatalf("campaign answer = %+v", enc)
	}
	mpath := "/api/app/modules/" + mods[0].ID
	if rec := do(t, me, http.MethodPut, mpath+"/encounters/"+enc.ID, `{"name":"Hall of Bones"}`); rec.Code != http.StatusOK {
		t.Fatalf("module edit = %d %s", rec.Code, rec.Body)
	}
	if got := decodeJSON[model.Encounter](t, do(t, me, http.MethodGet, encPath+"/"+enc.ID, "")); got.Name != "Hall of Bones" || got.Status != model.StatusPrepared {
		t.Fatalf("campaign after module edit = %+v", got)
	}
	rec := do(t, me, http.MethodDelete, mpath, "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete a module with a run = %d %s", rec.Code, rec.Body)
	}
}

// A migrated module keeps its maps/<game_id>/ keys: the web app resends the stored
// key on every save, so it stays valid; only a new key must sit under the module.
func TestModules_KeepMigratedMapKeys(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	fm := &fakeMaps{objects: map[string]string{}}
	h.cfg.Maps = fm
	me := moduleRoutes(h, "u7")
	m := decodeJSON[model.Module](t, do(t, me, http.MethodPost, "/api/app/modules", `{"name":"AV"}`))
	old := "maps/42/c1/a.png"
	if err := h.cfg.Store.PutChapter(context.Background(), store.Scope{Module: m.ID, Mode: store.Authored},
		model.Chapter{ID: "c1", Name: "One", MapImage: &model.MapImage{Key: old, Width: 10, Height: 10, Scale: 1}}); err != nil {
		t.Fatal(err)
	}
	path := "/api/app/modules/" + m.ID + "/chapters/c1"
	rec := do(t, me, http.MethodPut, path, `{"name":"One","map_image":{"key":"`+old+`","width":10,"height":10,"rotation":90}}`)
	if ch := decodeJSON[model.Chapter](t, rec); rec.Code != http.StatusOK || ch.MapImage == nil || ch.MapImage.Rotation != 90 {
		t.Fatalf("resend stored key = %d %s", rec.Code, rec.Body)
	}
	fm.objects["maps/42/c1/b.png"] = "image/png"
	if rec := do(t, me, http.MethodPut, path, `{"name":"One","map_image":{"key":"maps/42/c1/b.png","width":10,"height":10}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("a new key under the old prefix = %d, want 400", rec.Code)
	}
	fresh := "maps/" + m.ID + "/c1/c.png"
	fm.objects[fresh] = "image/png"
	if rec := do(t, me, http.MethodPut, path, `{"name":"One","map_image":{"key":"`+fresh+`","width":10,"height":10}}`); rec.Code != http.StatusOK {
		t.Fatalf("a new key under the module = %d %s", rec.Code, rec.Body)
	}
}
