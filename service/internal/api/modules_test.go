package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/auth"
	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/521studios/encounter-builder-api/internal/store"
	"github.com/go-chi/chi/v5"
	"github.com/lestrrat-go/jwx/v2/jwt"
)

// moduleRoutes mounts the /modules and /runs routes as caller sub, with the verified-token context the auth middleware would set.
func moduleRoutes(h *handler, sub string) http.Handler {
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := auth.WithSubject(auth.WithRawToken(req.Context(), "user-bearer"), sub)
			if auth.Token(ctx) == nil {
				tok, _ := jwt.NewBuilder().Subject(sub).Claim("apps", []any{appName}).Build()
				ctx = auth.WithToken(ctx, tok)
			}
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})
	h.mountModules(r)
	h.mountInvites(r)
	h.mountExamples(r)
	h.mountRuns(r)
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
	// fe1z: a module's edition round-trips; anything but legacy/remastered is a 400.
	sp := "/api/app/modules/" + m.ID + "/settings"
	do(t, me, http.MethodPut, sp, `{"party_level":3,"edition":"legacy"}`)
	if cs := decodeJSON[model.CampaignSettings](t, do(t, me, http.MethodGet, sp, "")); cs.Edition == nil || *cs.Edition != "legacy" || *cs.PartyLevel != 3 {
		t.Fatalf("settings with edition = %+v", cs)
	}
	if rec := do(t, me, http.MethodPut, sp, `{"edition":"pf1"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad edition = %d", rec.Code)
	}
	if rec := do(t, me, http.MethodDelete, base+"/"+id, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d", rec.Code)
	}
}

// A lets-roll game's campaign is a module with a run: its owner sees it under
// /modules, edits made there show on the run, and the module can't be deleted
// while the run holds its play history.
func TestModules_CampaignIsAModule(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	me := g.me
	enc := decodeJSON[model.Encounter](t, do(t, me, http.MethodPost, g.enc, `{"name":"Hall"}`))
	mods := decodeJSON[[]model.Module](t, do(t, me, http.MethodGet, "/api/app/modules", ""))
	if len(mods) != 1 || mods[0].ID != g.modID {
		t.Fatalf("modules = %+v", mods)
	}
	got := decodeJSON[[]model.Encounter](t, do(t, me, http.MethodGet, g.runEnc, ""))
	if len(got) != 1 || got[0].ModuleID != g.modID || got[0].RunID != g.runID || got[0].CampaignID != "" {
		t.Fatalf("run answer = %+v", got)
	}
	if rec := do(t, me, http.MethodPut, g.enc+"/"+enc.ID, `{"name":"Hall of Bones"}`); rec.Code != http.StatusOK {
		t.Fatalf("module edit = %d %s", rec.Code, rec.Body)
	}
	if got := decodeJSON[model.Encounter](t, do(t, me, http.MethodGet, g.runEnc+"/"+enc.ID, "")); got.Name != "Hall of Bones" || got.Status != model.StatusPrepared {
		t.Fatalf("run after module edit = %+v", got)
	}
	rec := do(t, me, http.MethodDelete, "/api/app/modules/"+g.modID, "")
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
	if _, err := h.cfg.Store.SaveChapter(context.Background(), store.Scope{Module: m.ID, Mode: store.Authored},
		model.Chapter{ID: "c1", Name: "One", MapImage: &model.MapImage{Key: old, Width: 10, Height: 10, Scale: 1}}, ""); err != nil {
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

// gql1.1: module, chapter and encounter carry a printed source; omitting it keeps
// it (an older client's rename must not wipe it), null clears it. A content row's
// source rides the full-replace content list.
func TestModules_SourceCitations(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	me := moduleRoutes(h, "u7")
	m := decodeJSON[model.Module](t, do(t, me, http.MethodPost, "/api/app/modules", `{"name":"AV","source":{"name":"Abomination Vaults","page":4}}`))
	if m.Source == nil || m.Source.Name != "Abomination Vaults" || m.Source.Page != 4 {
		t.Fatalf("module source = %+v", m.Source)
	}
	mod := "/api/app/modules/" + m.ID
	if got := decodeJSON[model.Module](t, do(t, me, http.MethodPut, mod, `{"name":"AV1"}`)); got.Source == nil || got.Source.Page != 4 {
		t.Fatalf("rename dropped the source: %+v", got.Source)
	}
	if got := decodeJSON[model.Module](t, do(t, me, http.MethodPut, mod, `{"name":"AV1","source":null}`)); got.Source != nil {
		t.Fatalf("null left the source: %+v", got.Source)
	}
	if rec := do(t, me, http.MethodPut, mod, `{"name":"AV1","source":{"page":-1}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("negative page = %d", rec.Code)
	}

	ch := decodeJSON[model.Chapter](t, do(t, me, http.MethodPost, mod+"/chapters", `{"name":"One","source":{"page":10}}`))
	if got := decodeJSON[model.Chapter](t, do(t, me, http.MethodPut, mod+"/chapters/"+ch.ID, `{"name":"Uno"}`)); got.Source == nil || got.Source.Page != 10 {
		t.Fatalf("chapter rename dropped the source: %+v", got.Source)
	}

	encs := mod + "/encounters"
	e := decodeJSON[model.Encounter](t, do(t, me, http.MethodPost, encs, `{"name":"A1","source":{"page":12},
		"content":[{"id":"t1","type":"xp_award","xp_award":{"amount":30},"source":{"page":13}}]}`))
	if e.Source == nil || e.Source.Page != 12 || e.Content[0].Source == nil || e.Content[0].Source.Page != 13 {
		t.Fatalf("encounter sources = %+v / %+v", e.Source, e.Content)
	}
	got := decodeJSON[model.Encounter](t, do(t, me, http.MethodPut, encs+"/"+e.ID, `{"name":"A1","content":[{"id":"t1","type":"xp_award","xp_award":{"amount":30}}]}`))
	if got.Source == nil || got.Source.Page != 12 || got.Content[0].Source != nil {
		t.Fatalf("after PUT without sources: encounter %+v (kept), row %+v (replaced)", got.Source, got.Content[0].Source)
	}
	if rec := do(t, me, http.MethodPut, encs+"/"+e.ID, `{"name":"A1","content":[{"id":"t1","type":"xp_award","xp_award":{"amount":30},"source":{"page":-2}}]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("negative row page = %d", rec.Code)
	}
}

// gql1.8: a module write that adds loadout adds a gear line per creature, and the
// answer carries them; an unchanged loadout on the next PUT adds nothing.
func TestModules_GearLinesOnSave(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	me := moduleRoutes(h, "u7")
	m := decodeJSON[model.Module](t, do(t, me, http.MethodPost, "/api/app/modules", `{"name":"AV"}`))
	encs := "/api/app/modules/" + m.ID + "/encounters"
	body := `{"name":"A1","content":[{"id":"mon","type":"monster","monster":{"ref":{"game_id":"Monsters:1"},"count":2,"adjustment":"none",
		"loadout":[{"ref":{"game_id":"Weapons:1"},"qty":1}]}}]}`
	e := decodeJSON[model.Encounter](t, do(t, me, http.MethodPost, encs, body))
	if len(e.Content) != 3 || e.Content[1].Treasure == nil || e.Content[1].Treasure.FromCreature != "mon:1" || e.Content[2].Treasure.FromCreature != "mon:2" {
		t.Fatalf("content = %+v", e.Content)
	}
	got := decodeJSON[model.Encounter](t, do(t, me, http.MethodPut, encs+"/"+e.ID, body)) // the lines not sent back
	if len(got.Content) != 1 {
		t.Fatalf("unchanged loadout re-added gear: %+v", got.Content)
	}
}

// gql1.3: an encounter carries the book's printed threat; omit keeps, "" clears,
// anything else is a 400.
func TestModules_PrintedThreat(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	me := moduleRoutes(h, "u7")
	m := decodeJSON[model.Module](t, do(t, me, http.MethodPost, "/api/app/modules", `{"name":"AV"}`))
	encs := "/api/app/modules/" + m.ID + "/encounters"
	e := decodeJSON[model.Encounter](t, do(t, me, http.MethodPost, encs, `{"name":"Chasing Phinick","room_type":"social","printed_threat":"severe"}`))
	if e.PrintedThreat != "severe" {
		t.Fatalf("printed_threat = %q", e.PrintedThreat)
	}
	if got := decodeJSON[model.Encounter](t, do(t, me, http.MethodPut, encs+"/"+e.ID, `{"name":"Chase"}`)); got.PrintedThreat != "severe" {
		t.Fatalf("omit dropped it: %q", got.PrintedThreat)
	}
	if got := decodeJSON[model.Encounter](t, do(t, me, http.MethodPut, encs+"/"+e.ID, `{"name":"Chase","printed_threat":""}`)); got.PrintedThreat != "" {
		t.Fatalf("empty kept it: %q", got.PrintedThreat)
	}
	if rec := do(t, me, http.MethodPut, encs+"/"+e.ID, `{"name":"Chase","printed_threat":"deadly"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad threat = %d", rec.Code)
	}
}

// t72cl: a module's images go with it, nobody else's do, and a delete S3 fails keeps the
// module so it can be tried again.
func TestModules_DeleteTakesItsImages(t *testing.T) {
	h, mem := newHandler(t, true, 0)
	fm := &fakeMaps{objects: map[string]string{}}
	h.cfg.Maps = fm
	me, m, _, run := newRun(t, h)
	path := "/api/app/modules/" + m.ID
	mine := []string{"maps/" + m.ID + "/c1/a.png", "maps/" + m.ID + "/encounters/e1/b.png"}
	other := "maps/" + m.ID + "0/c1/a.png"
	for _, k := range append(mine, other) {
		fm.objects[k] = "image/png"
	}
	if rec := do(t, me, http.MethodDelete, path, ""); rec.Code != http.StatusConflict || len(fm.objects) != 3 {
		t.Fatalf("with a run: %d, %d images left, want 409 and all 3", rec.Code, len(fm.objects))
	}
	if rec := do(t, me, http.MethodDelete, "/api/app/runs/"+run.ID, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete run = %d", rec.Code)
	}
	for _, f := range []*error{&mem.queryErr, &fm.listErr, &fm.delErr} {
		*f = errors.New("down")
		if rec := do(t, me, http.MethodDelete, path, ""); rec.Code != http.StatusInternalServerError {
			t.Fatalf("a failing call = %d, want 500", rec.Code)
		}
		if len(fm.objects) != 3 {
			t.Fatalf("a failed delete took images: %v", fm.objects)
		}
		*f = nil
		if rec := do(t, me, http.MethodGet, path, ""); rec.Code != http.StatusOK {
			t.Fatalf("module after a failed delete = %d, want it kept", rec.Code)
		}
	}
	if rec := do(t, me, http.MethodDelete, path, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body)
	}
	if len(fm.objects) != 1 || fm.objects[other] == "" {
		t.Fatalf("images left = %v, want only %s", fm.objects, other)
	}
}
