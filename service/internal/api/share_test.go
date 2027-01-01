package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/521studios/encounter-builder-api/internal/auth"
	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/521studios/encounter-builder-api/internal/store"
	"github.com/go-chi/chi/v5"
	"github.com/lestrrat-go/jwx/v2/jwt"
)

// shared is u7's module, read by guest u8, with one room, one chapter and one open invite.
type shared struct {
	h                   *handler
	mem                 *memDynamo
	owner, guest, other http.Handler
	mod, base           string
	room, chapter       string
}

func (s shared) invite(t *testing.T, name string) (id, token string) {
	t.Helper()
	rec := do(t, s.owner, http.MethodPost, s.base+"/invites", `{"name":"`+name+`","access":"read","owner_name":"Olive"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("invite = %d %s", rec.Code, rec.Body)
	}
	v := decodeJSON[struct{ ID, Token string }](t, rec)
	return v.ID, v.Token
}

func accept(t *testing.T, who http.Handler, token string) *httptest.ResponseRecorder {
	t.Helper()
	return do(t, who, http.MethodPost, "/api/app/invites/accept", `{"token":"`+token+`","name":"Gus"}`)
}

// level sets what the guest may do.
func (s shared) level(t *testing.T, access string) *httptest.ResponseRecorder {
	t.Helper()
	got := decodeJSON[struct{ Members []model.Member }](t, do(t, s.owner, http.MethodGet, s.base+"/sharing", ""))
	return do(t, s.owner, http.MethodPut, s.base+"/members/"+got.Members[0].ID, `{"access":"`+access+`"}`)
}

func share(t *testing.T) shared {
	t.Helper()
	h, mem := newHandler(t, true, 0)
	s := shared{h: h, mem: mem, owner: moduleRoutes(h, "u7"), guest: moduleRoutes(h, "u8"), other: moduleRoutes(h, "u9")}
	s.mod = decodeJSON[model.Module](t, do(t, s.owner, http.MethodPost, "/api/app/modules", `{"name":"AV"}`)).ID
	s.base = "/api/app/modules/" + s.mod
	s.room = decodeJSON[model.Encounter](t, do(t, s.owner, http.MethodPost, s.base+"/encounters", `{"name":"A1"}`)).ID
	s.chapter = decodeJSON[model.Chapter](t, do(t, s.owner, http.MethodPost, s.base+"/chapters", `{"name":"One"}`)).ID
	_, token := s.invite(t, "Gus")
	if rec := accept(t, s.guest, token); rec.Code != http.StatusOK {
		t.Fatalf("accept = %d %s", rec.Code, rec.Body)
	}
	return s
}

// Every route of a module, at every level. A new one that isn't in guestMay must be the owner's.
func TestModuleRoutesByAccess(t *testing.T) {
	guestMay := []string{"GET ", "GET /encounters", "GET /encounters/{encounterID}", "GET /chapters", "GET /settings", "POST /copy", "DELETE /members/me"}
	writerMay := append([]string{"POST /encounters", "PUT /encounters/{encounterID}", "DELETE /encounters/{encounterID}", "POST /encounters/{encounterID}/map-image/upload-url", "POST /encounters/{encounterID}/image-from-url",
		"POST /chapters", "PUT /chapters/{chapterID}", "DELETE /chapters/{chapterID}", "POST /chapters/{chapterID}/map-image/upload-url", "PUT /settings", "POST /settings/image/upload-url"}, guestMay...)
	const prefix = "/api/app/modules/{moduleID}"
	r := chi.NewRouter()
	(&handler{}).mountModules(r)
	seen, writes := 0, 0
	_ = chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		tail, ok := strings.CutPrefix(route, prefix)
		if !ok {
			return nil
		}
		op := method + " " + tail
		s := share(t)
		path := strings.NewReplacer("{encounterID}", s.room, "{chapterID}", s.chapter).Replace(s.base + tail)
		body := ""
		if method == http.MethodPost || method == http.MethodPut {
			body = `{"name":"changed"}`
		}
		before := len(s.mem.items)
		if rec := do(t, s.other, method, path, body); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "module not found") {
			t.Errorf("%s with no access = %d %s, want 404", op, rec.Code, rec.Body)
		}
		may := slices.Contains(guestMay, op)
		// Open to everyone (r8kxw) is what a reader may do, but there's nothing to leave.
		open := share(t)
		if _, err := open.h.cfg.Store.OpenModule(context.Background(), open.mod, model.OpenInput{Holder: "Dee", Reserved: []string{"Bell"}, Terms: model.OpenTerms}, time.Now()); err != nil {
			t.Fatal(err)
		}
		openPath := strings.NewReplacer("{encounterID}", open.room, "{chapterID}", open.chapter).Replace(open.base + tail)
		rec, want := do(t, open.other, method, openPath, body), http.StatusForbidden
		if op == "DELETE /members/me" {
			want = http.StatusBadRequest
		}
		if ok := may && op != "DELETE /members/me"; (ok && rec.Code >= 300) || (!ok && rec.Code != want) {
			t.Errorf("%s on an open module = %d %s", op, rec.Code, rec.Body)
		}
		if may {
			seen++
		} else if rec := do(t, s.guest, method, path, body); rec.Code != http.StatusForbidden {
			t.Errorf("%s by a reader = %d %s, want 403", op, rec.Code, rec.Body)
		}
		if len(s.mem.items) != before {
			t.Errorf("%s: a refused request changed the table", op)
		}
		if may {
			had := maps.Clone(s.mem.items)
			if rec := do(t, s.guest, method, path, body); rec.Code >= 300 {
				t.Errorf("%s by a reader = %d %s", op, rec.Code, rec.Body)
			}
			if method == http.MethodGet && !reflect.DeepEqual(had, s.mem.items) {
				t.Errorf("%s by a reader changed the table", op)
			}
		}
		wr := share(t)
		if rec := wr.level(t, "write"); rec.Code != http.StatusOK {
			t.Fatalf("level = %d %s", rec.Code, rec.Body)
		}
		wrPath, had := strings.NewReplacer("{encounterID}", wr.room, "{chapterID}", wr.chapter).Replace(wr.base+tail), maps.Clone(wr.mem.items)
		rec = do(t, wr.guest, method, wrPath, body)
		if slices.Contains(writerMay, op) {
			writes++
			if rec.Code == http.StatusForbidden || rec.Code == http.StatusNotFound {
				t.Errorf("%s by a writer = %d %s", op, rec.Code, rec.Body)
			}
		} else if rec.Code != http.StatusForbidden || !reflect.DeepEqual(had, wr.mem.items) {
			t.Errorf("%s by a writer = %d %s, want 403 and nothing changed", op, rec.Code, rec.Body)
		}
		if op == "PUT /open" { // an admin's: TestOnlyAnAdminOpensTheirOwn
			return nil
		}
		if rec := do(t, s.owner, method, path, body); rec.Code == http.StatusForbidden || strings.Contains(rec.Body.String(), "module not found") {
			t.Errorf("%s by the owner = %d %s", op, rec.Code, rec.Body)
		}
		return nil
	})
	if seen != len(guestMay) {
		t.Errorf("%d of the %d routes a reader may use exist", seen, len(guestMay))
	}
	if writes != len(writerMay) {
		t.Errorf("%d of the %d routes a writer may use exist", writes, len(writerMay))
	}
}

func TestWriteLevel(t *testing.T) {
	s := share(t)
	for _, bad := range []string{"owner", "comment", ""} {
		if rec := s.level(t, bad); rec.Code != http.StatusBadRequest {
			t.Errorf("level %q = %d", bad, rec.Code)
		}
		if rec := do(t, s.owner, http.MethodPost, s.base+"/invites", `{"name":"Sam","access":"`+bad+`"}`); rec.Code != http.StatusBadRequest {
			t.Errorf("invite to %q = %d", bad, rec.Code)
		}
	}
	rec := do(t, s.owner, http.MethodPost, s.base+"/invites", `{"name":"Sam","access":"write"}`)
	token := decodeJSON[struct{ Token string }](t, rec).Token
	if got := decodeJSON[model.Module](t, accept(t, s.other, token)); got.Access != model.AccessWrite || got.OwnerSub != "" || got.Rev != "" {
		t.Fatalf("accept a write link = %+v", got)
	}
	room := s.base + "/encounters/" + s.room
	if rec := do(t, s.other, http.MethodPut, room, `{"name":"Gate"}`); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "u7") {
		t.Fatalf("a writer's save = %d %s", rec.Code, rec.Body)
	}
	// A picture belongs on an image item, where its key is checked.
	rec = do(t, s.other, http.MethodPut, room, `{"name":"Gate","content":[{"type":"markdown","markdown":{"body":"hi"},"image":{"key":"/evil.example/p.png"}}]}`)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "evil") {
		t.Fatalf("a picture on a text item = %d %s", rec.Code, rec.Body)
	}
	// Someone else's rev is refused for a writer as for anyone.
	if rec := do(t, s.other, http.MethodPut, room, `{"name":"Door","rev":"old"}`); rec.Code != http.StatusConflict {
		t.Fatalf("a stale save = %d", rec.Code)
	}
	if rec := do(t, s.other, http.MethodPost, "/api/app/runs", `{"module_id":"`+s.mod+`"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("run by a writer = %d", rec.Code)
	}
	// Taking the level back works at once.
	s.level(t, "write")
	if rec := do(t, s.guest, http.MethodPut, room, `{"name":"Arch"}`); rec.Code != http.StatusOK {
		t.Fatalf("after write = %d", rec.Code)
	}
	s.level(t, "read")
	if rec := do(t, s.guest, http.MethodPut, room, `{"name":"Hole"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("after read = %d", rec.Code)
	}
	if rec := do(t, s.owner, http.MethodPut, s.base+"/members/nobody", `{"access":"write"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("level of nobody = %d", rec.Code)
	}
}

// A run's play state goes with its room, so a writer can't delete one the owner has started.
func TestWriterCantDeleteAStartedRoom(t *testing.T) {
	ctx := context.Background()
	s := share(t)
	s.level(t, "write")
	st := s.h.cfg.Store
	if err := st.PutRun(ctx, model.Run{ID: "r1", ModuleID: s.mod, GMSub: "u7", Name: "Tuesday"}); err != nil {
		t.Fatal(err)
	}
	room := s.base + "/encounters/" + s.room
	_ = st.PutProgress(ctx, "r1", model.Progress{EncounterID: s.room, Status: model.StatusExecuting})
	rec := do(t, s.guest, http.MethodDelete, room, "")
	if rec.Code != http.StatusConflict || strings.Contains(rec.Body.String(), "r1") {
		t.Fatalf("started = %d %s", rec.Code, rec.Body)
	}
	// Started while the delete was on its way.
	blank := model.Progress{EncounterID: s.room, Status: model.StatusPrepared, Outcomes: map[string]model.Outcome{"x": {State: model.TreasureIntact}}}
	for name, was := range map[string]func(){"no play state": func() { _ = st.DeleteProgress(ctx, "r1", s.room) }, "blank": func() { _ = st.PutProgress(ctx, "r1", blank) }} {
		was()
		s.mem.beforeTx = func() {
			_ = st.PutProgress(ctx, "r1", model.Progress{EncounterID: s.room, Status: model.StatusPrepared, Found: []string{"c1"}})
		}
		if rec := do(t, s.guest, http.MethodDelete, room, ""); rec.Code != http.StatusConflict {
			t.Fatalf("%s, started meanwhile = %d %s", name, rec.Code, rec.Body)
		}
	}
	if _, err := st.GetProgress(ctx, "r1", s.room); err != nil {
		t.Fatal("play state is gone: ", err)
	}
	_ = st.PutProgress(ctx, "r1", blank)
	s.mem.beforeTx = func() { // saved again meanwhile, still not started
		again := blank
		again.UpdatedAt = time.Now()
		_ = st.PutProgress(ctx, "r1", again)
	}
	if rec := do(t, s.guest, http.MethodDelete, room, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("not started = %d %s", rec.Code, rec.Body)
	}
	if _, err := st.GetProgress(ctx, "r1", s.room); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("its blank play state stayed: ", err)
	}
}

func TestReaderCantRunTheModule(t *testing.T) {
	s := share(t)
	if rec := do(t, s.guest, http.MethodPost, "/api/app/runs", `{"module_id":"`+s.mod+`"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("run by a reader = %d", rec.Code)
	}
}

func TestInvites(t *testing.T) {
	s := share(t)
	look := func(who http.Handler, token string) *httptest.ResponseRecorder {
		return do(t, who, http.MethodPost, "/api/app/invites/look", `{"token":"`+token+`"}`)
	}
	id, token := s.invite(t, "Sam")
	if len(token) != 43 {
		t.Fatalf("token %q isn't 32 bytes", token)
	}
	for k, it := range s.mem.items { // only its sha256 is kept
		if b, _ := json.Marshal(it); strings.Contains(k+string(b), token) {
			t.Fatalf("%q holds the token", k)
		}
	}

	rec := look(s.other, token)
	if got := decodeJSON[map[string]any](t, rec); rec.Code != 200 || got["module_name"] != "AV" || got["owner_name"] != "Olive" || got["name"] != "Sam" || got["module_id"] != nil {
		t.Fatalf("look = %d %v", rec.Code, got)
	}
	// The owner and someone who's already in don't use it up.
	for who, already := range map[http.Handler]string{s.owner: "owner", s.guest: "read"} {
		if got := decodeJSON[map[string]any](t, look(who, token)); got["already"] != already || got["module_id"] != s.mod {
			t.Fatalf("look by %s = %v", already, got)
		}
		if rec := accept(t, who, token); rec.Code != http.StatusConflict {
			t.Fatalf("accept by %s = %d", already, rec.Code)
		}
	}
	if rec := accept(t, s.other, token); rec.Code != 200 {
		t.Fatalf("accept = %d %s", rec.Code, rec.Body)
	}
	fourth := moduleRoutes(s.h, "u10")
	for name, tok := range map[string]string{"used": token, "made up": "nope", "blank": ""} {
		if rec := accept(t, fourth, tok); rec.Code != http.StatusNotFound {
			t.Errorf("accept a %s link = %d", name, rec.Code)
		}
		if rec := look(fourth, tok); rec.Code != http.StatusNotFound {
			t.Errorf("look at a %s link = %d", name, rec.Code)
		}
	}
	if rec := do(t, s.owner, http.MethodDelete, s.base+"/invites/"+id, ""); rec.Code != http.StatusNotFound {
		t.Errorf("cancel a used link = %d", rec.Code)
	}

	// Cancelled, expired.
	id, token = s.invite(t, "Kim")
	if rec := do(t, s.owner, http.MethodDelete, s.base+"/invites/"+id, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel = %d", rec.Code)
	}
	if rec := accept(t, fourth, token); rec.Code != http.StatusNotFound {
		t.Errorf("accept a cancelled link = %d", rec.Code)
	}
	m, _ := s.h.cfg.Store.GetModule(context.Background(), s.mod)
	old := model.Invite{ID: inviteID("old"), ModuleID: s.mod, Name: "Late", Access: "read", ExpiresAt: time.Now().Add(-time.Minute)}
	if err := s.h.cfg.Store.CreateInvite(context.Background(), m.ID, old, ""); err != nil {
		t.Fatal(err)
	}
	if rec := accept(t, fourth, "old"); rec.Code != http.StatusNotFound {
		t.Errorf("accept an expired link = %d", rec.Code)
	}

	// What the owner sees: two people, no open links, nobody's sub.
	rec = do(t, s.owner, http.MethodGet, s.base+"/sharing", "")
	got := decodeJSON[struct {
		OwnerName string `json:"owner_name"`
		Members   []model.Member
		Invites   []model.Invite
	}](t, rec)
	if got.OwnerName != "Olive" || len(got.Members) != 2 || len(got.Invites) != 0 || strings.Contains(rec.Body.String(), "u8") {
		t.Fatalf("sharing = %s", rec.Body)
	}
	for body, why := range map[string]string{
		`{"name":" ","access":"read"}`:                               "nobody named",
		`{"name":"` + strings.Repeat("é", 81) + `","access":"read"}`: "long name",
		`{"name":"X","access":"comment"}`:                            "a level that doesn't exist yet",
		`{"name":"X","access":"owner"}`:                              "owner",
		`{"name":"X"}`:                                               "no level",
	} {
		if rec := do(t, s.owner, http.MethodPost, s.base+"/invites", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d", why, rec.Code)
		}
	}
	for range maxPeople - 2 {
		s.invite(t, "X")
	}
	if rec := do(t, s.owner, http.MethodPost, s.base+"/invites", `{"name":"X","access":"read"}`); rec.Code != http.StatusConflict {
		t.Errorf("one too many = %d", rec.Code)
	}
}

// Whatever lands just before an accept or a cancel, only one of them wins.
func TestInviteRaces(t *testing.T) {
	for name, c := range map[string]struct {
		first      func(t *testing.T, s shared, id, token string)
		then       func(t *testing.T, s shared, id, token string) *httptest.ResponseRecorder
		otherReads int
	}{
		"used, then accepted": {
			func(t *testing.T, s shared, _, token string) { accept(t, moduleRoutes(s.h, "u5"), token) },
			func(t *testing.T, s shared, _, token string) *httptest.ResponseRecorder {
				return accept(t, s.other, token)
			},
			http.StatusNotFound,
		},
		"module gone, then accepted": {
			func(_ *testing.T, s shared, _, _ string) { delete(s.mem.items, "MODULE#"+s.mod+"\x00META") },
			func(t *testing.T, s shared, _, token string) *httptest.ResponseRecorder {
				return accept(t, s.other, token)
			},
			http.StatusNotFound,
		},
		"accepted, then cancelled": {
			func(t *testing.T, s shared, _, token string) { accept(t, s.other, token) },
			func(t *testing.T, s shared, id, _ string) *httptest.ResponseRecorder {
				return do(t, s.owner, http.MethodDelete, s.base+"/invites/"+id, "")
			},
			http.StatusOK,
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := share(t)
			id, token := s.invite(t, "Sam")
			s.mem.beforeTx = func() { c.first(t, s, id, token) }
			if rec := c.then(t, s, id, token); rec.Code != http.StatusNotFound {
				t.Errorf("the second = %d %s, want 404", rec.Code, rec.Body)
			}
			if rec := do(t, s.other, http.MethodGet, s.base+"/encounters", ""); rec.Code != c.otherReads {
				t.Errorf("then u9 reads = %d, want %d", rec.Code, c.otherReads)
			}
		})
	}
}

func TestActingAsSomeoneCantShare(t *testing.T) {
	s := share(t)
	tok, err := jwt.NewBuilder().Subject("u7").Claim("act", map[string]any{"sub": "1"}).Build()
	if err != nil {
		t.Fatal(err)
	}
	acting := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.owner.ServeHTTP(w, r.WithContext(auth.WithToken(r.Context(), tok)))
	})
	had := len(s.mem.items)
	rec := do(t, acting, http.MethodPost, s.base+"/invites", `{"name":"Me","access":"read","owner_name":"Olive"}`)
	if rec.Code != http.StatusForbidden || len(s.mem.items) != had {
		t.Errorf("invite while acting as the owner = %d %s", rec.Code, rec.Body)
	}
	rec = do(t, acting, http.MethodGet, s.base+"/sharing", "")
	if rec.Code != http.StatusOK {
		t.Errorf("look at the sharing = %d", rec.Code)
	}
	id := decodeJSON[struct{ Members []model.Member }](t, rec).Members[0].ID
	if rec := do(t, acting, http.MethodPut, s.base+"/members/"+id, `{"access":"write"}`); rec.Code != http.StatusForbidden {
		t.Errorf("change a level while acting as the owner = %d %s", rec.Code, rec.Body)
	}
	if m, _ := s.h.cfg.Store.ModuleAccess(context.Background(), model.Module{ID: s.mod, OwnerSub: "u7"}, "u8"); m != model.AccessRead {
		t.Errorf("their level = %q", m)
	}
}

// A second invite under the same name leaves a rename that landed meanwhile alone.
func TestInviteKeepsARename(t *testing.T) {
	s := share(t)
	s.mem.beforeTx = func() { do(t, s.owner, http.MethodPut, s.base, `{"name":"Renamed"}`) }
	s.invite(t, "Sam")
	if m, _ := s.h.cfg.Store.GetModule(context.Background(), s.mod); m.Name != "Renamed" || m.OwnerName != "Olive" {
		t.Errorf("module = %+v", m)
	}
}

// The first invite saves the owner's name; a rename at the same moment keeps both.
func TestFirstInviteKeepsARename(t *testing.T) {
	h, mem := newHandler(t, true, 0)
	me := moduleRoutes(h, "u7")
	m := decodeJSON[model.Module](t, do(t, me, http.MethodPost, "/api/app/modules", `{"name":"AV"}`))
	path := "/api/app/modules/" + m.ID
	reads := 0
	mem.onGet = func(sk string) { // after the access check, then between the name's read and write
		if sk != "META" {
			return
		}
		if reads++; reads <= 2 {
			hook := mem.onGet
			mem.onGet = nil
			do(t, me, http.MethodPut, path, fmt.Sprintf(`{"name":"Renamed %d"}`, reads))
			mem.onGet = hook
		}
	}
	if rec := do(t, me, http.MethodPost, path+"/invites", `{"name":"Sam","access":"read","owner_name":"Olive"}`); rec.Code != http.StatusCreated {
		t.Fatalf("invite = %d %s", rec.Code, rec.Body)
	}
	mem.onGet = nil
	if got, _ := h.cfg.Store.GetModule(context.Background(), m.ID); got.Name != "Renamed 2" || got.OwnerName != "Olive" {
		t.Errorf("module = %+v", got)
	}
}

func TestInviteNeedsTheOwnersName(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	me := moduleRoutes(h, "u7")
	m := decodeJSON[model.Module](t, do(t, me, http.MethodPost, "/api/app/modules", `{"name":"AV"}`))
	url := "/api/app/modules/" + m.ID
	if rec := do(t, me, http.MethodPost, url+"/invites", `{"name":"Sam","access":"read"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("no owner_name = %d", rec.Code)
	}
	do(t, me, http.MethodPost, url+"/invites", `{"name":"Sam","access":"read","owner_name":"Olive"}`)
	do(t, me, http.MethodPut, url, `{"name":"AV2"}`) // a rename keeps it
	if rec := do(t, me, http.MethodPost, url+"/invites", `{"name":"Kim","access":"read"}`); rec.Code != http.StatusCreated {
		t.Fatalf("second invite = %d %s", rec.Code, rec.Body)
	}
}

func TestSharedModuleInTheList(t *testing.T) {
	s := share(t)
	list := func(who http.Handler) (string, []model.Module) {
		rec := do(t, who, http.MethodGet, "/api/app/modules", "")
		return rec.Body.String(), decodeJSON[[]model.Module](t, rec)
	}
	if _, mods := list(s.owner); len(mods) != 1 || mods[0].Access != "owner" || mods[0].OwnerSub != "u7" {
		t.Fatalf("owner's = %+v", mods)
	}
	body, mods := list(s.guest)
	if len(mods) != 1 || mods[0].Access != "read" || mods[0].OwnerName != "Olive" || strings.Contains(body, "u7") {
		t.Fatalf("guest's = %s", body)
	}
	if rec := do(t, s.guest, http.MethodGet, s.base, ""); strings.Contains(rec.Body.String(), "u7") {
		t.Fatalf("the module names its owner's sub: %s", rec.Body)
	}

	member := decodeJSON[struct{ Members []model.Member }](t, do(t, s.owner, http.MethodGet, s.base+"/sharing", "")).Members[0].ID
	if rec := do(t, s.owner, http.MethodDelete, s.base+"/members/"+member, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("remove = %d", rec.Code)
	}
	if rec := do(t, s.guest, http.MethodGet, s.base+"/encounters", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("removed, and still reads: %d", rec.Code)
	}
	if _, mods := list(s.guest); len(mods) != 0 {
		t.Fatalf("removed, and still listed: %+v", mods)
	}
	if rec := do(t, s.owner, http.MethodDelete, s.base+"/members/"+member, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("remove again = %d", rec.Code)
	}
	if rec := do(t, s.owner, http.MethodDelete, s.base+"/members/me", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("owner leaves = %d", rec.Code)
	}
}

func TestDeletingASharedModuleRemovesItsPeople(t *testing.T) {
	s := share(t)
	s.invite(t, "Sam")
	if rec := do(t, s.owner, http.MethodDelete, s.base, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body)
	}
	for k := range s.mem.items {
		t.Errorf("left %q", k)
	}
}

// A copy under way must lose its access before the pictures start to go.
func TestDeletingASharedModuleTakesAccessBeforePictures(t *testing.T) {
	s := share(t)
	s.h.cfg.Maps = &fakeMaps{objects: map[string]string{"maps/" + s.mod + "/" + s.chapter + "/a.png": "image/png"}, delErr: errors.New("s3 down")}
	if rec := do(t, s.owner, http.MethodDelete, s.base, ""); rec.Code != http.StatusInternalServerError {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, s.guest, http.MethodGet, s.base+"/encounters", ""); rec.Code != http.StatusNotFound {
		t.Errorf("the guest still reads: %d", rec.Code)
	}
}

// copyFixture is share with pictures in every place one can be, a field the model
// doesn't know, and a run.
func copyFixture(t *testing.T) (shared, *fakeMaps) {
	s := share(t)
	fm := &fakeMaps{objects: map[string]string{}}
	s.h.cfg.Maps = fm
	key := func(k string) string { fm.objects[k] = "image/png"; return k }
	raw := func(sk string, edit func(map[string]any)) {
		id := strings.TrimPrefix(sk, "ENCOUNTER#")
		if err := s.h.cfg.Store.EditModuleEncounter(context.Background(), s.mod, id, func(b json.RawMessage) (json.RawMessage, error) {
			var v map[string]any
			if err := json.Unmarshal(b, &v); err != nil {
				return nil, err
			}
			edit(v)
			return json.Marshal(v)
		}); err != nil {
			t.Fatal(err)
		}
	}
	raw("ENCOUNTER#"+s.room, func(v map[string]any) {
		v["from_the_future"] = map[string]any{"n": 9007199254740993, "html": "<b>&"}
		v["map_image"] = map[string]any{"key": key("maps/172/encounters/" + s.room + "/old.png"), "width": 10, "height": 10} // a migrated game's
		v["content"] = []any{
			map[string]any{"id": "i1", "type": "image", "image": map[string]any{"key": key("maps/" + s.mod + "/encounters/" + s.room + "/item.png")}},
			map[string]any{"id": "i2", "type": "image", "image": map[string]any{"key": "maps/" + s.mod + "/encounters/" + s.room + "/lost.png"}},
			map[string]any{"id": "m1", "type": "monster", "monster": map[string]any{"ref": map[string]any{"name": "Wolf"}, "count": 1,
				"image": map[string]any{"key": key("maps/" + s.mod + "/encounters/" + s.room + "/wolf.png")}}},
		}
	})
	key("maps/" + s.mod + "/encounters/" + s.room + "/not-used.png")
	for path, k := range map[string]string{"/settings": "settings/cover.png", "/chapters/" + s.chapter: s.chapter + "/street.png"} { // qkv8e
		if rec := do(t, s.owner, http.MethodPut, s.base+path, storyBody(path, key("maps/"+s.mod+"/"+k))); rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", path, rec.Code, rec.Body)
		}
	}
	if rec := do(t, s.owner, http.MethodPost, "/api/app/runs", `{"module_id":"`+s.mod+`"}`); rec.Code != http.StatusCreated {
		t.Fatalf("run = %d %s", rec.Code, rec.Body)
	}
	return s, fm
}

func TestCopyModule(t *testing.T) {
	s, fm := copyFixture(t)
	rec := do(t, s.guest, http.MethodPost, s.base+"/copy", "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("copy = %d %s", rec.Code, rec.Body)
	}
	c := decodeJSON[model.Module](t, rec)
	if c.OwnerSub != "u8" || c.Access != "owner" || c.Name != "AV" || c.CopiedFrom != s.mod || c.OwnerName != "" || c.ID == s.mod {
		t.Fatalf("copy = %+v", c)
	}
	var sks []string
	for k := range s.mem.items {
		if sk, ok := strings.CutPrefix(k, "MODULE#"+c.ID+"\x00"); ok {
			sks = append(sks, sk)
		}
	}
	slices.Sort(sks)
	if want := []string{"CHAPTER#" + s.chapter, "ENCOUNTER#" + s.room, "META", "SETTINGS"}; !slices.Equal(sks, want) {
		t.Fatalf("copied %v, want %v", sks, want)
	}
	if m, _ := s.h.cfg.Store.GetModule(context.Background(), c.ID); c.Rev == "" || m.Rev != c.Rev {
		t.Fatalf("copied with rev %q, read with %q", c.Rev, m.Rev)
	}
	stored := av(s.mem.items["MODULE#"+c.ID+"\x00ENCOUNTER#"+s.room]["payload"])
	for _, want := range []string{"9007199254740993", `"campaign_id":"` + c.ID + `"`} {
		if !strings.Contains(stored, want) {
			t.Errorf("the copy lacks %s: %s", want, stored)
		}
	}
	if strings.Contains(stored, s.mod) || strings.Contains(stored, "maps/172/") {
		t.Errorf("the copy still points at the original: %s", stored)
	}
	var got []string
	for k := range fm.objects {
		if f, ok := strings.CutPrefix(k, "maps/"+c.ID+"/encounters/"+s.room+"/"); ok {
			got = append(got, f)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"item.png", "old.png", "wolf.png"}) {
		t.Errorf("pictures copied: %v", got)
	}

	for sk, k := range map[string]string{"SETTINGS": "settings/cover.png", "CHAPTER#" + s.chapter: s.chapter + "/street.png"} { // qkv8e
		if at := "maps/" + c.ID + "/" + k; fm.objects[at] == "" || !strings.Contains(av(s.mem.items["MODULE#"+c.ID+"\x00"+sk]["payload"]), at) {
			t.Errorf("%s: the copy's picture isn't at %s", sk, at)
		}
	}

	// It's theirs: it runs, it's edited, and it outlives the original's sharing.
	if rec := do(t, s.guest, http.MethodPost, "/api/app/runs", `{"module_id":"`+c.ID+`"}`); rec.Code != http.StatusCreated {
		t.Errorf("run the copy = %d", rec.Code)
	}
	if rec := do(t, s.owner, http.MethodGet, "/api/app/modules/"+c.ID, ""); rec.Code != http.StatusNotFound {
		t.Errorf("the original's owner sees the copy: %d", rec.Code)
	}
	do(t, s.guest, http.MethodDelete, s.base+"/members/me", "")
	if rec := do(t, s.guest, http.MethodGet, "/api/app/modules/"+c.ID+"/encounters/"+s.room, ""); rec.Code != http.StatusOK {
		t.Errorf("the copy after leaving = %d", rec.Code)
	}
}

func TestFailedCopyLeavesNothing(t *testing.T) {
	for name, breakIt := range map[string]func(s shared, fm *fakeMaps){
		"a picture": func(_ shared, fm *fakeMaps) { fm.copyErr = errors.New("s3 down") },
		"a room": func(s shared, _ *fakeMaps) {
			s.mem.putErr = func(k string) error {
				if strings.Contains(k, "\x00ENCOUNTER#") {
					return errors.New("throttled")
				}
				return nil
			}
		},
		"access taken midway": func(s shared, _ *fakeMaps) {
			s.mem.putErr = func(string) error { delete(s.mem.items, "MODULE#"+s.mod+"\x00MEMBER#u8"); return nil }
		},
	} {
		s, fm := copyFixture(t)
		had := map[string]bool{}
		for k := range s.mem.items {
			had[k] = true
		}
		pics := len(fm.objects)
		breakIt(s, fm)
		want := http.StatusInternalServerError
		if name == "access taken midway" {
			want = http.StatusNotFound
		}
		if rec := do(t, s.guest, http.MethodPost, s.base+"/copy", ""); rec.Code != want {
			t.Errorf("%s: copy = %d, want %d", name, rec.Code, want)
		}
		for k := range s.mem.items {
			if !had[k] {
				t.Errorf("%s: left %q", name, k)
			}
		}
		if len(fm.objects) != pics {
			t.Errorf("%s: %d pictures, had %d", name, len(fm.objects), pics)
		}
	}
}
