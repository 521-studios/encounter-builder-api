package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/521studios/encounter-builder-api/internal/auth"
	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/go-chi/chi/v5"
)

// r8kxw, signed out: every route of the real router with no token. Only these answer, and the
// ones naming a module only for one that's open to everyone. A new route is refused until it's listed here.
func TestOnlyExamplesAnswerWithNoToken(t *testing.T) {
	public := []string{"GET /api/app/healthz", "GET /api/app/openapi.yaml", "GET /api/app/examples"}
	const mod = "/api/app/modules/{moduleID}"
	reads := []string{"GET " + mod, "GET " + mod + "/encounters", "GET " + mod + "/encounters/{encounterID}", "GET " + mod + "/chapters", "GET " + mod + "/settings"}

	keys := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"keys":[]}`)) }))
	defer keys.Close()
	v, err := auth.NewVerifier(context.Background(), auth.Config{Issuer: "https://issuer.test", JWKSURL: keys.URL})
	if err != nil {
		t.Fatal(err)
	}
	s, open := share(t), share(t)
	if _, err := open.h.cfg.Store.OpenModule(context.Background(), open.mod, model.OpenInput{Holder: "Dee"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	// with sends one request with these headers to x's table, through the real router.
	with := func(x shared, method, route string, headers ...string) *httptest.ResponseRecorder {
		cfg := x.h.cfg
		cfg.Auth = v
		path := strings.NewReplacer("{moduleID}", x.mod, "{encounterID}", x.room, "{chapterID}", x.chapter).Replace(route)
		req := httptest.NewRequest(method, path, strings.NewReader(`{"name":"changed"}`))
		for i := 0; i < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		rec := httptest.NewRecorder()
		NewRouter(cfg).ServeHTTP(rec, req)
		return rec
	}
	cfg := s.h.cfg
	cfg.Auth = v
	seen := 0
	_ = chi.Walk(NewRouter(cfg), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		route = strings.TrimSuffix(route, "/")
		op := method + " " + route
		shut, opened := with(s, method, route), with(open, method, route)
		switch {
		case slices.Contains(public, op):
			seen++
			if shut.Code != http.StatusOK {
				t.Errorf("%s = %d", op, shut.Code)
			}
		case slices.Contains(reads, op):
			seen++
			if shut.Code != http.StatusNotFound || !strings.Contains(shut.Body.String(), "module not found") {
				t.Errorf("%s of a module that isn't open = %d %s", op, shut.Code, shut.Body)
			}
			if opened.Code != http.StatusOK {
				t.Errorf("%s of an open module = %d %s", op, opened.Code, opened.Body)
			}
			// Nobody's id, nor the name typed for guests.
			if b := opened.Body.String(); strings.Contains(b, "u7") || strings.Contains(b, "owner_sub") {
				t.Errorf("%s says whose it is: %s", op, b)
			}
			// A token that's refused is refused, not a visit as nobody.
			if rec := with(open, method, route, "X-Access-Token", "not.a.token"); rec.Code != http.StatusUnauthorized {
				t.Errorf("%s with a bad token = %d", op, rec.Code)
			}
			// CloudFront signs every request in Authorization; that isn't a token.
			if rec := with(open, method, route, "Authorization", "AWS4-HMAC-SHA256 Credential=x"); rec.Code != http.StatusOK {
				t.Errorf("%s as CloudFront sends it = %d", op, rec.Code)
			}
		case strings.HasPrefix(route, "/api/app/lets-roll/"): // no service token set up here
			if opened.Code != http.StatusServiceUnavailable {
				t.Errorf("%s = %d", op, opened.Code)
			}
		default:
			if shut.Code != http.StatusUnauthorized || opened.Code != http.StatusUnauthorized {
				t.Errorf("%s with no token = %d, and %d on an open module; want 401", op, shut.Code, opened.Code)
			}
		}
		return nil
	})
	if want := len(public) + len(reads); seen != want {
		t.Errorf("%d of the %d routes that answer with no token exist", seen, want)
	}
	if b := with(open, http.MethodGet, mod).Body.String(); !strings.Contains(b, `"via":"open"`) || !strings.Contains(b, `"access":"read"`) {
		t.Errorf("an open module, signed out = %s", b)
	}
	if b := with(s, http.MethodGet, "/api/app/examples").Body.String(); strings.TrimSpace(b) != "[]" {
		t.Errorf("no examples = %s", b)
	}
	// Closed again, it's gone.
	if _, err := open.h.cfg.Store.CloseModule(context.Background(), open.mod); err != nil {
		t.Fatal(err)
	}
	if rec := with(open, http.MethodGet, mod+"/encounters"); rec.Code != http.StatusNotFound {
		t.Errorf("a closed module, signed out = %d", rec.Code)
	}
}
