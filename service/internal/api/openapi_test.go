package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/auth"
	"github.com/go-chi/chi/v5"
)

// internal reports routes that are served but never public API, so never in the
// spec: server-to-server routes (public-api.md §1), i.e. the kill reports and
// lets-roll's pull.
func internal(op string) bool {
	_, path, _ := strings.Cut(op, " ")
	return strings.HasSuffix(path, "/kill-reports") || strings.HasPrefix(path, "/api/app/lets-roll/")
}

// specOperations reads "METHOD /path" from openapi.yaml's paths section. A line
// scan, not a YAML parser: paths sit at two spaces, methods at four.
func specOperations(t *testing.T) map[string]bool {
	t.Helper()
	pathRe := regexp.MustCompile(`^  (/\S+):\s*$`)
	opRe := regexp.MustCompile(`^    (get|put|post|delete|patch|head|options):`)
	ops := map[string]bool{}
	path := ""
	for _, line := range strings.Split(string(openAPISpec), "\n") {
		if m := pathRe.FindStringSubmatch(line); m != nil {
			path = m[1]
		} else if line != "" && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "#") {
			path = "" // left the paths section
		} else if m := opRe.FindStringSubmatch(line); m != nil && path != "" {
			ops[strings.ToUpper(m[1])+" "+path] = true
		}
	}
	if len(ops) == 0 {
		t.Fatal("no operations read from openapi.yaml")
	}
	return ops
}

// TestOpenAPICoversEveryRoute is the spec's CI gate: every public route the router
// serves is in openapi.yaml, and the spec documents no route that doesn't exist.
func TestOpenAPICoversEveryRoute(t *testing.T) {
	v, err := auth.NewVerifier(context.Background(), auth.Config{Issuer: "https://issuer.test", JWKSURL: "http://127.0.0.1:1/jwks"})
	if err != nil {
		t.Fatal(err)
	}
	st, lr := testDeps()
	router := NewRouter(Config{Auth: v, Env: "test", Store: st, LetsRoll: lr})

	spec := specOperations(t)
	served := map[string]bool{}
	_ = chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		op := method + " " + strings.TrimSuffix(route, "/") // r.Route("/x") + r.Get("/") walks as /x/
		served[op] = true
		if !spec[op] && !internal(op) {
			t.Errorf("%s is served but not in openapi.yaml: document it (or mark it internal if it's server-to-server)", op)
		}
		return nil
	})
	for op := range spec {
		if !served[op] {
			t.Errorf("openapi.yaml documents %s, which the router doesn't serve", op)
		}
	}
	for op := range spec {
		if internal(op) {
			t.Errorf("%s is internal and must not be in the public spec", op)
		}
	}

	// Internal routes aren't in the spec, and their group's caller check answers even
	// for a path with no route, so name lets-roll's here (t0bu8).
	const room = "/api/app/lets-roll/games/{gameID}/runs/{runID}/encounters/{encounterID}"
	for _, op := range []string{"GET /api/app/lets-roll/games/{gameID}/encounters", "GET " + room, "POST " + room + "/pull", "POST " + room + "/receipt"} {
		if !served[op] {
			t.Errorf("%s isn't served", op)
		}
	}

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/app/openapi.yaml", nil))
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), "openapi: 3.1") {
		t.Fatalf("GET /api/app/openapi.yaml = %d", rec.Code)
	}
}
