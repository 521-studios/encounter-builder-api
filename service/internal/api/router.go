// Package api builds the HTTP surface shared by the Lambda and local
// entrypoints. Routes live under /api/app/* (the path CloudFront routes to this
// service). Health is public; everything else requires a verified bearer token.
package api

import (
	"context"
	_ "embed"
	"log/slog"
	"net/http"
	"time"

	"github.com/521studios/encounter-builder-api/internal/auth"
	"github.com/521studios/encounter-builder-api/internal/combatpush"
	"github.com/521studios/encounter-builder-api/internal/letsroll"
	"github.com/521studios/encounter-builder-api/internal/lrident"
	"github.com/521studios/encounter-builder-api/internal/partytreasure"
	"github.com/521studios/encounter-builder-api/internal/store"
	"github.com/go-chi/chi/v5"
)

// Config injects the service's dependencies into the router.
type Config struct {
	Auth     *auth.Verifier
	Env      string
	Store    *store.Compat
	LetsRoll *letsroll.Client
	// PartyTreasure, when non-nil, receives a released encounter's loot (best-effort,
	// §5b). Nil disables the push (no PARTY_TREASURE_URL — local/unconfigured).
	PartyTreasure partytreasure.Releaser
	// Maps, when non-nil, stores chapter map images (muz0.1). Nil (no MAPS_BUCKET)
	// makes the upload and new-key paths return 503.
	Maps MapStore
	// CombatPush, when non-nil, pushes an encounter's monsters into lets-roll
	// (we5k.2.3). Nil (LETS_ROLL_COMBAT_PUSH unset) makes the route 503 and /me
	// report combat_push: false so the SPA hides the button.
	CombatPush CombatPusher
	// LetsRollIdentity, when non-nil, admits lets-roll's server-to-server calls
	// (kill reports, we5k.2.4). Nil (LETS_ROLL_TASK_ROLE_ARN unset) makes them 503.
	LetsRollIdentity *lrident.Verifier
	// Service verifies service (client-credentials) tokens from X-Service-Token
	// against ServiceAudience (we5k.2.6). Nil disables that path.
	Service         *auth.Verifier
	ServiceAudience string
}

// CombatPusher is the lets-roll combat push (internal/combatpush.Client).
type CombatPusher interface {
	Push(ctx context.Context, bearer, gameID string, in combatpush.Input) (combatpush.Receipt, error)
}

// NewRouter wires the routes. The same *chi.Mux is served by cmd/lambda (via the
// API-Gateway-v2 proxy adapter) and cmd/local (via net/http).
func NewRouter(cfg Config) *chi.Mux {
	if cfg.Auth == nil {
		// Fail fast at construction rather than nil-panic deep in the middleware
		// on the first request — every protected route depends on it.
		panic("api: NewRouter requires a non-nil Auth verifier")
	}
	if cfg.Store == nil || cfg.LetsRoll == nil {
		panic("api: NewRouter requires a non-nil Store and LetsRoll client")
	}
	h := &handler{cfg: cfg}

	r := chi.NewRouter()
	r.Use(requestLogger)

	// Public: liveness/readiness, no auth (also CloudFront/ALB health if wired).
	r.Get("/api/app/healthz", h.health)
	// The API's own contract (public-api.md), public like any API doc.
	r.Get("/api/app/openapi.yaml", serveOpenAPI)

	// lets-roll's server-to-server calls (we5k.2.4): its service identity, never
	// a user token, and only on these routes. Dark (503) until
	// LETS_ROLL_TASK_ROLE_ARN is set.
	r.Group(func(r chi.Router) {
		r.Use(cfg.letsRollCaller("eb:kill-report"))
		r.With(h.letsRollGameScope).Post("/api/app/campaigns/{campaignID}/encounters/{encounterID}/kill-reports", h.killReports)
		// oxgu.3: the run-keyed route lets-roll's kill sender uses; the
		// /campaigns one goes with the compat surface (ujm4).
		r.With(h.letsRollRunScope).Post("/api/app/runs/{runID}/encounters/{encounterID}/kill-reports", h.killReports)
	})

	// Everything below requires a valid lets-roll OIDC bearer token.
	r.Group(func(r chi.Router) {
		r.Use(cfg.Auth.Middleware)
		r.Get("/api/app/me", h.me)

		// Encounters are campaign-scoped and GM-only: requireGM asks lets-roll
		// (as the caller) whether they run this game before any handler runs.
		r.Route("/api/app/campaigns/{campaignID}/encounters", func(r chi.Router) {
			r.Use(h.requireGM)
			r.Post("/", h.createEncounter)
			r.Get("/", h.listEncounters)
			r.Get("/{encounterID}", h.getEncounter)
			r.Put("/{encounterID}", h.updateEncounter)
			r.Delete("/{encounterID}", h.deleteEncounter)
			r.Post("/{encounterID}/release", h.releaseEncounter)
			r.Post("/{encounterID}/release/retry", h.retryReleasePush)
			r.Post("/{encounterID}/push-combat", h.pushCombat)
			r.Post("/{encounterID}/kills", h.markKill)
			r.Post("/{encounterID}/map-image/upload-url", h.encounterMapImageUploadURL)
		})

		// Chapters: campaign subdivisions grouping encounters in the GM sidebar.
		r.Route("/api/app/campaigns/{campaignID}/chapters", func(r chi.Router) {
			r.Use(h.requireGM)
			r.Post("/", h.createChapter)
			r.Get("/", h.listChapters)
			r.Put("/{chapterID}", h.updateChapter)
			r.Delete("/{chapterID}", h.deleteChapter)
			r.Post("/{chapterID}/map-image/upload-url", h.mapImageUploadURL)
		})

		// Campaign settings: the base of the expected-party inheritance chain.
		r.Route("/api/app/campaigns/{campaignID}/settings", func(r chi.Router) {
			r.Use(h.requireGM)
			r.Get("/", h.getSettings)
			r.Put("/", h.putSettings)
		})

		h.mountModules(r)
		h.mountRuns(r)
	})

	return r
}

// requestLogger logs one line per request with method, path, status, and
// duration. Hand-rolled to avoid a middleware dependency (matches the sibling
// pfsrd2-data-api pattern).
func requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		slog.Info("request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", sw.status,
			"bytes", sw.bytes,
			"dur_ms", time.Since(start).Milliseconds(),
		)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	w.bytes += n
	return n, err
}

// letsRollCaller admits lets-roll's server-to-server calls. A request carrying
// X-Service-Token is judged only as a service token with this route's scope
// (we5k.2.6, the auth-service cut-over); anything else falls back to the
// X-LR-Identity STS proof (lrident, deleted at the cut-over), or 503 when that
// isn't configured either.
func (cfg Config) letsRollCaller(scope string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		var svc http.Handler
		if cfg.Service != nil {
			svc = cfg.Service.ServiceMiddleware(cfg.ServiceAudience, scope)(next)
		}
		lr := http.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusServiceUnavailable, errBody("lets-roll kill reports are not configured"))
		}))
		if cfg.LetsRollIdentity != nil {
			lr = cfg.LetsRollIdentity.Middleware(next)
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if svc != nil && r.Header.Get(auth.ServiceTokenHeader) != "" {
				svc.ServeHTTP(w, r)
				return
			}
			lr.ServeHTTP(w, r)
		})
	}
}

// mountModules adds the /modules routes (oxgu.1): the caller's own authored
// content, no lets-roll game needed. Same handlers as the campaign routes,
// authored fields only; play state (release, push, kills) belongs to a run.
func (h *handler) mountModules(r chi.Router) {
	r.Get("/api/app/modules", h.listModules)
	r.Post("/api/app/modules", h.createModule)
	r.Get("/api/app/modules/{moduleID}", h.getModule)
	r.Put("/api/app/modules/{moduleID}", h.updateModule)
	r.Delete("/api/app/modules/{moduleID}", h.deleteModule)
	r.Route("/api/app/modules/{moduleID}/encounters", func(r chi.Router) {
		r.Use(h.requireModuleOwner)
		r.Post("/", h.createEncounter)
		r.Get("/", h.listEncounters)
		r.Get("/{encounterID}", h.getEncounter)
		r.Put("/{encounterID}", h.updateEncounter)
		r.Delete("/{encounterID}", h.deleteEncounter)
		r.Post("/{encounterID}/map-image/upload-url", h.encounterMapImageUploadURL)
	})
	r.Route("/api/app/modules/{moduleID}/chapters", func(r chi.Router) {
		r.Use(h.requireModuleOwner)
		r.Post("/", h.createChapter)
		r.Get("/", h.listChapters)
		r.Put("/{chapterID}", h.updateChapter)
		r.Delete("/{chapterID}", h.deleteChapter)
		r.Post("/{chapterID}/map-image/upload-url", h.mapImageUploadURL)
	})
	r.Route("/api/app/modules/{moduleID}/settings", func(r chi.Router) {
		r.Use(h.requireModuleOwner)
		r.Get("/", h.getSettings)
		r.Put("/", h.putSettings)
	})
}

// mountRuns adds the /runs routes (oxgu.1): a GM's play-throughs of their modules.
// Encounters read merged with the run's play state and write play state only.
func (h *handler) mountRuns(r chi.Router) {
	r.Get("/api/app/runs", h.listRuns)
	r.Post("/api/app/runs", h.createRun)
	r.Get("/api/app/runs/{runID}", h.getRun)
	r.Put("/api/app/runs/{runID}", h.updateRun)
	r.Route("/api/app/runs/{runID}/encounters", func(r chi.Router) {
		r.Use(h.requireRunGM)
		r.Get("/", h.listEncounters)
		r.Get("/{encounterID}", h.getEncounter)
		r.Put("/{encounterID}", h.updateEncounter)
		// Deletes the module's encounter with this run's play state; only another
		// run's release (its receipt) refuses it.
		r.Delete("/{encounterID}", h.deleteEncounter)
		r.Post("/{encounterID}/release", h.releaseEncounter)
		r.Post("/{encounterID}/release/retry", h.retryReleasePush)
		r.Post("/{encounterID}/push-combat", h.pushCombat)
		r.Get("/{encounterID}/combat", h.getCombat) // lets-roll's pull (oxgu.3)
		r.Post("/{encounterID}/kills", h.markKill)
	})
}

// openAPISpec is the API contract, also at the repo root as a symlink.
// TestOpenAPICoversEveryRoute fails when a route is missing from it.
//
//go:embed openapi.yaml
var openAPISpec []byte

func serveOpenAPI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/yaml")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_, _ = w.Write(openAPISpec)
}
