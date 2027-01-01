package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/521studios/encounter-builder-api/internal/auth"
	"github.com/521studios/encounter-builder-api/internal/letsroll"
	"github.com/521studios/encounter-builder-api/internal/lrident"
	"github.com/521studios/encounter-builder-api/internal/store"
	"github.com/go-chi/chi/v5"
)

// testDeps builds the non-Auth Config fields the router requires. The campaign
// routes are never reached without a token in these tests, so a store over a
// nil client is fine.
func testDeps() (*store.Compat, *letsroll.Client) {
	return store.NewCompat(nil, "test-table"), letsroll.New("http://127.0.0.1:1")
}

// TestRouter_ProtectedRoutesRequireToken guards the auth wiring structurally:
// /healthz is public, every other route 401s without a bearer token. A route
// added outside the auth group (a real risk as M2 adds handlers) would fail
// this. No token is sent, so the middleware rejects at the bearer-check before
// any JWKS use — the verifier just needs to exist (warm-up is best-effort, so
// NewVerifier succeeds against an unreachable JWKS).
func TestRouter_ProtectedRoutesRequireToken(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	v, err := auth.NewVerifier(ctx, auth.Config{
		Issuer:  "https://issuer.test",
		JWKSURL: "http://127.0.0.1:1/jwks", // unreachable; warm-up is best-effort
	})
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	st, lr := testDeps()
	r := NewRouter(Config{Auth: v, Env: "test", Store: st, Games: lr})

	cases := map[string]struct {
		method, path string
		want         int
	}{
		"health is public":    {http.MethodGet, "/api/app/healthz", http.StatusOK},
		"me requires a token": {http.MethodGet, "/api/app/me", http.StatusUnauthorized},
		// The map-image upload-url routes (uo69) must sit inside the auth group.
		"chapter map upload requires a token":   {http.MethodPost, "/api/app/modules/m1/chapters/ch1/map-image/upload-url", http.StatusUnauthorized},
		"encounter map upload requires a token": {http.MethodPost, "/api/app/modules/m1/encounters/e1/map-image/upload-url", http.StatusUnauthorized},
		// we5k.2.4: lets-roll's inbound route takes no user token; it's dark until
		// service tokens or LETS_ROLL_TASK_ROLE_ARN are configured, and the GM kill route still needs one.
		"kill reports are dark":      {http.MethodPost, "/api/app/lets-roll/games/g1/runs/r1/encounters/e1/kill-reports", http.StatusServiceUnavailable},
		"GM kills require a token":   {http.MethodPost, "/api/app/runs/r1/encounters/e1/kills", http.StatusUnauthorized},
		"run encounter protected":    {http.MethodGet, "/api/app/runs/r1/encounters/e1", http.StatusUnauthorized},
		"a slash at the end":         {http.MethodGet, "/api/app/modules/m1/encounters/", http.StatusUnauthorized},
		"module encounter protected": {http.MethodGet, "/api/app/modules/m1/encounters/e1", http.StatusUnauthorized},
	}
	for name, tc := range cases {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != tc.want {
			t.Errorf("%s: %s %s = %d, want %d", name, tc.method, tc.path, rec.Code, tc.want)
		}
	}
}

// TestNewRouter_PanicsWithoutVerifier: a nil Auth is a construction-time error,
// not a first-request nil panic.
func TestNewRouter_PanicsWithoutVerifier(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected NewRouter to panic on a nil Auth verifier")
		}
	}()
	NewRouter(Config{Env: "test"})
}

// TestNewRouter_PanicsWithoutStoreOrLetsRoll: with Auth present, a nil Store or
// LetsRoll is still a construction-time panic (the handlers deref them).
func TestNewRouter_PanicsWithoutStoreOrLetsRoll(t *testing.T) {
	v, err := auth.NewVerifier(context.Background(), auth.Config{
		Issuer:  "https://issuer.test",
		JWKSURL: "http://127.0.0.1:1/jwks",
	})
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	st, lr := testDeps()
	cases := map[string]Config{
		"nil store":    {Auth: v, Env: "test", Games: lr},
		"nil letsroll": {Auth: v, Env: "test", Store: st},
	}
	for name, cfg := range cases {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatalf("%s: expected NewRouter to panic", name)
				}
			}()
			NewRouter(cfg)
		}()
	}
}

// TestNewRouter_MountsMapImageUploadRoutes: the handler tests build their own
// route tables, and on staging auth 401s before routing, so only a walk of the real
// router proves both map-image upload-url routes are registered (uo69).
func TestNewRouter_MountsMapImageUploadRoutes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	v, err := auth.NewVerifier(ctx, auth.Config{Issuer: "https://issuer.test", JWKSURL: "http://127.0.0.1:1/jwks"})
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	st, lr := testDeps()
	got := map[string]bool{}
	err = chi.Walk(NewRouter(Config{Auth: v, Env: "test", Store: st, Games: lr}),
		func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			got[method+" "+route] = true
			return nil
		})
	if err != nil {
		t.Fatalf("chi.Walk: %v", err)
	}
	for _, want := range []string{
		"POST /api/app/modules/{moduleID}/chapters/{chapterID}/map-image/upload-url",     // muz0.1
		"POST /api/app/modules/{moduleID}/encounters/{encounterID}/map-image/upload-url", // muz0.7
		"POST /api/app/modules/{moduleID}/settings/image/upload-url",                     // qkv8e
	} {
		if !got[want] {
			t.Errorf("route not registered: %s", want)
		}
	}
}

// we5k.2.6: a kill report carrying X-Service-Token is judged only as a service
// token (a bad one is a 401, never a fall-through to lrident), and so is one
// without it while lrident is unset (9ccjc).
func TestRouter_KillReportsDispatchOnServiceToken(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// Reachable keys: without them a bad token is a 503 (jwje), like lrident's.
	keys := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"keys":[]}`))
	}))
	defer keys.Close()
	v, err := auth.NewVerifier(ctx, auth.Config{Issuer: "https://issuer.test", JWKSURL: keys.URL})
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	st, lr := testDeps()
	r := NewRouter(Config{Auth: v, Env: "test", Store: st, Games: lr, Service: v, ServiceAudience: "encounter-builder-test-svc"})
	const path = "/api/app/lets-roll/games/g1/runs/r1/encounters/e1/kill-reports"

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
	if rec.Code != http.StatusUnauthorized { // a 503 here would let anyone set off the 5xx alarm
		t.Fatalf("no service token: %d, want 401", rec.Code)
	}
	req := httptest.NewRequest(http.MethodPost, path, nil)
	req.Header.Set(auth.ServiceTokenHeader, "not-a-jwt")
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad service token: %d, want 401", rec.Code)
	}
}

func TestRouter_LetsRollCallerWithSTS(t *testing.T) {
	keys := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"keys":[]}`))
	}))
	defer keys.Close()
	v, err := auth.NewVerifier(context.Background(), auth.Config{Issuer: "https://issuer.test", JWKSURL: keys.URL})
	if err != nil {
		t.Fatal(err)
	}
	sts, err := lrident.New("arn:aws:iam::123456789012:role/lets-roll", "test", "us-east-2")
	if err != nil {
		t.Fatal(err)
	}
	const bySTS, byToken = `{"error":"unauthorized"}`, "invalid service token"
	for _, c := range []struct {
		name, token, want string
		service           *auth.Verifier
	}{
		{"both on, no token", "", bySTS, v},
		{"both on, bad token", "not-a-jwt", byToken, v},
		{"only STS, no token", "", bySTS, nil},
		{"only STS, bad token", "not-a-jwt", bySTS, nil},
	} {
		cfg := Config{LetsRollIdentity: sts, Service: c.service, ServiceAudience: "encounter-builder-test-svc"}
		h := cfg.letsRollCaller("eb:pull")(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Errorf("%s: admitted", c.name) }))
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		if c.token != "" {
			req.Header.Set(auth.ServiceTokenHeader, c.token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), c.want) {
			t.Errorf("%s: %d %s, want 401 %s", c.name, rec.Code, rec.Body, c.want)
		}
	}
}
