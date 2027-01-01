package api

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/auth"
	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/lestrrat-go/jwx/v2/jwt"
)

const openBody = `{"holder":" Dee ","publisher":"521","reserved":["Olive Tower"],"others_work":[{"name":"GM Core","licence":"ORC","credit":"GM Core © 2023"}],"terms":"` + model.OpenTerms + `"}`

// as is sub with a token that carries these claims.
func as(t *testing.T, who http.Handler, sub string, claims map[string]any) http.Handler {
	t.Helper()
	b := jwt.NewBuilder().Subject(sub)
	for k, v := range claims {
		b = b.Claim(k, v)
	}
	tok, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		who.ServeHTTP(w, r.WithContext(auth.WithToken(r.Context(), tok)))
	})
}

var isAdmin = map[string]any{"roles": []any{"admin"}}

func opened(t *testing.T) (s shared, admin http.Handler) {
	t.Helper()
	s = share(t)
	admin = as(t, s.owner, "u7", isAdmin)
	if rec := do(t, admin, http.MethodPut, s.base+"/open", openBody); rec.Code != http.StatusOK {
		t.Fatalf("open = %d %s", rec.Code, rec.Body)
	}
	return s, admin
}

func TestOnlyAnAdminOpensTheirOwn(t *testing.T) {
	s := share(t)
	for name, c := range map[string]struct {
		who  http.Handler
		want int
	}{
		"an owner who isn't one":  {as(t, s.owner, "u7", nil), 403},
		"no token at all":         {s.owner, 403},
		"another role":            {as(t, s.owner, "u7", map[string]any{"roles": []any{"tester"}}), 403},
		"an admin acting as them": {as(t, s.owner, "u7", map[string]any{"roles": []any{"admin"}, "act": map[string]any{"sub": "1"}}), 403},
		"an admin who's a guest":  {as(t, s.guest, "u8", isAdmin), 403},
		"an admin with no access": {as(t, s.other, "u9", isAdmin), 404},
	} {
		if rec := do(t, c.who, http.MethodPut, s.base+"/open", openBody); rec.Code != c.want {
			t.Errorf("%s = %d %s, want %d", name, rec.Code, rec.Body, c.want)
		}
	}
	admin := as(t, s.owner, "u7", isAdmin)
	for _, bad := range []string{`"holder":" "`, `"reserved":[]`, `"reserved":[" "]`, `"terms":"2020-01-01"`, `"others_work":[{"name":"X","licence":"","credit":"c"}]`} {
		var body map[string]any
		_ = json.Unmarshal([]byte(openBody), &body)
		_ = json.Unmarshal([]byte("{"+bad+"}"), &body)
		b, _ := json.Marshal(body)
		if rec := do(t, admin, http.MethodPut, s.base+"/open", string(b)); rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d", bad, rec.Code)
		}
	}
	if s.mem.items["OPEN\x00MODULE#"+s.mod] != nil {
		t.Error("a refused open is on the list")
	}
}

func TestOpenModuleForAStranger(t *testing.T) {
	s, admin := opened(t)
	list := func(who http.Handler) []model.Module {
		return decodeJSON[[]model.Module](t, do(t, who, http.MethodGet, "/api/app/examples", ""))
	}
	rec := do(t, s.other, http.MethodGet, "/api/app/examples", "")
	if strings.Contains(rec.Body.String(), "u7") || strings.Contains(rec.Body.String(), "Olive\"") {
		t.Errorf("the list names the owner: %s", rec.Body)
	}
	got := list(s.other)
	if len(got) != 1 || got[0].Via != "open" || got[0].Access != "read" || got[0].OwnerName != "Dee" || got[0].Rev != "" || got[0].Open.Licence != "CC-BY-4.0" {
		t.Fatalf("examples = %+v", got)
	}
	if g := list(s.guest); g[0].Via != "" || g[0].OwnerName != "Olive" {
		t.Errorf("a guest's = %+v", g[0])
	}
	if o := list(s.owner); o[0].Access != "owner" || o[0].Rev == "" {
		t.Errorf("the owner's = %+v", o[0])
	}
	if mods := decodeJSON[[]model.Module](t, do(t, s.other, http.MethodGet, "/api/app/modules", "")); len(mods) != 0 {
		t.Errorf("it's among a stranger's own: %+v", mods)
	}
	for path, want := range map[string]int{"GET ": 200, "GET /encounters": 200, "GET /encounters/" + s.room: 200, "GET /chapters": 200, "GET /settings": 200,
		"PUT ": 403, "DELETE ": 403, "POST /encounters": 403, "GET /sharing": 403, "DELETE /open": 403, "DELETE /members/me": 400} {
		m, p, _ := strings.Cut(path, " ")
		if rec := do(t, s.other, m, s.base+p, `{"name":"x"}`); rec.Code != want || strings.Contains(rec.Body.String(), `"u7"`) {
			t.Errorf("%s = %d %s, want %d", path, rec.Code, rec.Body, want)
		}
	}
	// An invite still works, and lasts after it closes.
	_, token := s.invite(t, "Sam")
	if rec := accept(t, s.other, token); rec.Code != http.StatusOK {
		t.Fatalf("accept an invite to an open module = %d %s", rec.Code, rec.Body)
	}
	stranger := moduleRoutes(s.h, "u10")
	if rec := do(t, s.owner, http.MethodDelete, s.base+"/open", ""); rec.Code != http.StatusOK { // no admin needed
		t.Fatalf("close = %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, stranger, http.MethodGet, s.base, ""); rec.Code != http.StatusNotFound || len(list(stranger)) != 0 {
		t.Errorf("a stranger after closing = %d", rec.Code)
	}
	if rec := do(t, s.other, http.MethodGet, s.base, ""); rec.Code != http.StatusOK {
		t.Errorf("a guest after closing = %d", rec.Code)
	}
	_ = admin
}

func TestOpenKeepsItsDateAndTerms(t *testing.T) {
	s, admin := opened(t)
	ctx := context.Background()
	was, _ := s.h.cfg.Store.EditModule(ctx, s.mod, "", func(m *model.Module) error { m.Open.Terms = "older"; return nil })
	do(t, admin, http.MethodPut, s.base+"/open", strings.Replace(openBody, "Olive Tower", "Bell", 1))
	now, _ := s.h.cfg.Store.GetModule(ctx, s.mod)
	if now.Open.Reserved[0] != "Bell" || !now.Open.At.Equal(was.Open.At) || now.Open.Terms != "older" {
		t.Errorf("open = %+v, was %+v", now.Open, was.Open)
	}
}

// Each of two changes to the module at the same moment stays.
func TestOpenCloseAndRenameRace(t *testing.T) {
	s, admin := opened(t)
	during := func(f func()) { // after the access check, between the change's read and write
		reads := 0
		s.mem.onGet = func(sk string) {
			if sk == "META" {
				if reads++; reads == 2 {
					s.mem.onGet = nil
					f()
				}
			}
		}
	}
	during(func() { do(t, s.owner, http.MethodDelete, s.base+"/open", "") })
	if rec := do(t, s.owner, http.MethodPut, s.base, `{"name":"Renamed"}`); rec.Code != http.StatusOK {
		t.Fatalf("rename = %d %s", rec.Code, rec.Body)
	}
	m, _ := s.h.cfg.Store.GetModule(context.Background(), s.mod)
	if m.Name != "Renamed" || m.Open != nil {
		t.Errorf("a rename undid the closing: %+v", m)
	}
	during(func() { do(t, s.owner, http.MethodPut, s.base, `{"name":"Again"}`) })
	if rec := do(t, admin, http.MethodPut, s.base+"/open", openBody); rec.Code != http.StatusOK {
		t.Fatalf("open = %d %s", rec.Code, rec.Body)
	}
	if m, _ = s.h.cfg.Store.GetModule(context.Background(), s.mod); m.Name != "Again" || m.Open == nil || s.mem.items["OPEN\x00MODULE#"+s.mod] == nil {
		t.Errorf("opening undid the rename: %+v", m)
	}
	// Deleted meanwhile: it doesn't come back.
	during(func() { delete(s.mem.items, "MODULE#"+s.mod+"\x00META") })
	if rec := do(t, s.owner, http.MethodPut, s.base, `{"name":"Back"}`); rec.Code != http.StatusNotFound || s.mem.items["MODULE#"+s.mod+"\x00META"] != nil {
		t.Errorf("rename of a deleted module = %d", rec.Code)
	}
}

func TestCopyOfAnOpenModuleCarriesItsCredit(t *testing.T) {
	s, _ := opened(t)
	copyOf := func(who http.Handler, base string) model.Module {
		t.Helper()
		rec := do(t, who, http.MethodPost, base+"/copy", "")
		if rec.Code != http.StatusCreated {
			t.Fatalf("copy = %d %s", rec.Code, rec.Body)
		}
		return decodeJSON[model.Module](t, rec)
	}
	c := copyOf(s.other, s.base)
	orig, _ := s.h.cfg.Store.GetModule(context.Background(), s.mod)
	want := []model.Credit{{Module: "AV", ModuleID: s.mod, Holder: "Dee", Publisher: "521", Year: orig.Open.At.Year(), Licence: "CC-BY-4.0", LicenceURL: "https://creativecommons.org/licenses/by/4.0/",
		RulesLicence: "ORC", RulesLicenceURL: "https://azoralaw.com/orclicense/", Reserved: []string{"Olive Tower"}}}
	if c.Open != nil || c.OwnerSub != "u9" || !reflect.DeepEqual(c.Credits, want) || !slices.Equal(c.OthersWork, orig.OthersWork) {
		t.Fatalf("copy = %+v", c)
	}
	// Its owner can't drop it, and it goes along: opened by them, then copied, each author once.
	base := "/api/app/modules/" + c.ID
	do(t, s.other, http.MethodPut, base, `{"name":"Mine","credits":[]}`)
	do(t, s.other, http.MethodPut, base, `{"name":"Mine"}`)
	if rec := do(t, as(t, s.other, "u9", isAdmin), http.MethodPut, base+"/open", strings.Replace(openBody, " Dee ", "Kim", 1)); rec.Code != http.StatusOK {
		t.Fatalf("open the copy = %d %s", rec.Code, rec.Body)
	}
	cc := copyOf(s.owner, base)
	if len(cc.Credits) != 2 || cc.Credits[0].Holder != "Dee" || cc.Credits[1].Holder != "Kim" || cc.Credits[1].Module != "Mine" {
		t.Errorf("credits along the chain = %+v", cc.Credits)
	}
	same := orig
	same.Credits = want
	if got := same.CopyCredits("x"); len(got) != 1 {
		t.Errorf("an exact repeat stays: %+v", got)
	}
	if own := copyOf(s.owner, s.base); len(own.Credits) != 0 {
		t.Errorf("the owner's own copy credits them: %+v", own.Credits)
	}
}

// One that closes or goes while it's being copied leaves no copy behind.
func TestClosingStopsACopy(t *testing.T) {
	for name, end := range map[string]string{"closed": "/open", "deleted": ""} {
		s, _ := opened(t)
		s.mem.beforeTx = func() { do(t, s.owner, http.MethodDelete, s.base+end, "") }
		if rec := do(t, s.other, http.MethodPost, s.base+"/copy", ""); rec.Code != http.StatusNotFound {
			t.Errorf("%s: copy = %d %s", name, rec.Code, rec.Body)
		}
		if mods := decodeJSON[[]model.Module](t, do(t, s.other, http.MethodGet, "/api/app/modules", "")); len(mods) != 0 {
			t.Errorf("%s: left a copy %+v", name, mods)
		}
		if s.mem.items["OPEN\x00MODULE#"+s.mod] != nil {
			t.Errorf("%s: still on the list", name)
		}
	}
}
