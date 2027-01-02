// Package api builds the HTTP surface shared by the Lambda and local
// entrypoints. Routes live under /api/app/* (the path CloudFront routes to this
// service). Health is public; everything else requires a verified bearer token.
package api

import (
	"compress/gzip"
	"context"
	_ "embed"
	"log/slog"
	"net/http"
	"time"

	"github.com/521studios/encounter-builder-api/internal/auth"
	"github.com/521studios/encounter-builder-api/internal/combatpush"
	"github.com/521studios/encounter-builder-api/internal/letsroll"
	"github.com/521studios/encounter-builder-api/internal/lrident"
	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/521studios/encounter-builder-api/internal/partytreasure"
	"github.com/521studios/encounter-builder-api/internal/store"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

// Config injects the service's dependencies into the router.
type Config struct {
	Auth  *auth.Verifier
	Env   string
	Store *store.Compat
	// Games says who GMs a lets-roll game: membership-service, or lets-roll itself
	// while MEMBERSHIP isn't "true" (6gju.14).
	Games GameSource
	// PartyTreasure, when non-nil, receives a released encounter's loot (best-effort,
	// §5b). Nil disables the push (no PARTY_TREASURE_URL — local/unconfigured).
	PartyTreasure partytreasure.Releaser
	// Maps, when non-nil, stores chapter map images (muz0.1). Nil (no MAPS_BUCKET)
	// makes the upload and new-key paths return 503.
	Maps MapStore
	// Images downloads pasted image links (evzz); set with Maps.
	Images ImageFetcher
	// CombatPush, when non-nil, pushes an encounter's monsters into lets-roll
	// (we5k.2.3). Nil (LETS_ROLL_COMBAT_PUSH unset) makes the route 503 and /me
	// report combat_push: false so the SPA hides the button.
	CombatPush CombatPusher
	// LetsRollIdentity, when non-nil, admits lets-roll's server-to-server calls
	// (kill reports, we5k.2.4). Nil (LETS_ROLL_TASK_ROLE_ARN unset) leaves only Service.
	LetsRollIdentity *lrident.Verifier
	// Service verifies service (client-credentials) tokens from X-Service-Token
	// against ServiceAudience (we5k.2.6). Nil disables that path.
	Service         *auth.Verifier
	ServiceAudience string
	// Invited lets people who accept an invite into the app while it isn't open to
	// everyone (04mpl.6). Nil, or unable to ask, makes their accept a 503.
	Invited Inviter
}

// Inviter is auth-service's invite call (internal/invited.Client).
type Inviter interface {
	LetIn(ctx context.Context, sub, invitedBy string) error
}

// GameSource is letsroll.Client or membership.Client. "Not in this game" is
// letsroll.ErrForbidden or ErrNotFound; any other error means it couldn't be asked.
type GameSource interface {
	FetchGame(ctx context.Context, u letsroll.User, gameID string) (letsroll.Game, error)
	ListGames(ctx context.Context, u letsroll.User) ([]letsroll.Game, error)
}

// CombatPusher is the lets-roll combat push (internal/combatpush.Client).
type CombatPusher interface {
	Push(ctx context.Context, bearer, gameID string, in combatpush.Input) (combatpush.Receipt, error)
	PushKills(ctx context.Context, bearer, gameID string, in combatpush.Kills) (map[string]string, error)
}

// NewRouter wires the routes. The same *chi.Mux is served by cmd/lambda (via the
// API-Gateway-v2 proxy adapter) and cmd/local (via net/http).
func NewRouter(cfg Config) *chi.Mux {
	if cfg.Auth == nil {
		// Fail fast at construction rather than nil-panic deep in the middleware
		// on the first request — every protected route depends on it.
		panic("api: NewRouter requires a non-nil Auth verifier")
	}
	if cfg.Store == nil || cfg.Games == nil {
		panic("api: NewRouter requires a non-nil Store and Games source")
	}
	h := &handler{cfg: cfg}

	r := chi.NewRouter()
	r.Use(requestLogger)
	r.Use(middleware.StripSlashes) // /encounters/ is /encounters
	// A Lambda answer is capped at 6 MB, and a list returns every encounter in full (hm8b).
	r.Use(middleware.Compress(gzip.DefaultCompression, "application/json"))

	// Public: liveness/readiness, no auth (also CloudFront/ALB health if wired).
	r.Get("/api/app/healthz", h.health)
	// The API's own contract (public-api.md), public like any API doc.
	r.Get("/api/app/openapi.yaml", serveOpenAPI)

	// lets-roll's server-to-server calls (we5k.2.4): its service identity, never
	// a user token, and only on these routes. It sends an auth-service service token
	// with the route's scope.
	// Its picker lists a game's encounters and pulls one (we5k.2.2.1); its fights
	// report kills. All keyed by game: a run linked to another game is a 404, so a
	// copy left in the old game can't change it (t0bu8).
	r.With(cfg.letsRollCaller("eb:pull")).Get("/api/app/lets-roll/games/{gameID}/encounters", h.listGameEncounters)
	r.Route("/api/app/lets-roll/games/{gameID}/runs/{runID}/encounters/{encounterID}", func(r chi.Router) {
		pull := r.With(cfg.letsRollCaller("eb:pull"), h.letsRollRunScope)
		pull.Get("/", h.readRoom)
		pull.Post("/pull", h.pullEncounter)
		pull.Post("/receipt", h.pullReceipt)
		pull.Post("/put-back", h.putBack)
		r.With(cfg.letsRollCaller("eb:kill-report"), h.letsRollRunScope).Post("/kill-reports", h.killReports)
	})

	// Everything below requires a valid lets-roll OIDC bearer token.
	r.Group(func(r chi.Router) {
		r.Use(cfg.Auth.Middleware, open)
		r.Get("/api/app/me", h.me)
		r.Get("/api/app/games", h.listGames)

		h.mountModules(r)
		h.mountRuns(r)
	})
	// An invite works for someone who doesn't have the app yet.
	r.Group(func(r chi.Router) {
		r.Use(cfg.Auth.Middleware)
		h.mountInvites(r)
	})
	r.Group(func(r chi.Router) {
		r.Use(cfg.Auth.Optional, open)
		h.mountExamples(r)
	})

	return r
}

// appName is what auth-service calls us.
const appName = "encounter-builder"

// open refuses someone signed in who can't see Encounter Builder (04mpl.6). A request
// with no token passes: it only gets what anyone may have.
func open(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tok := auth.Token(r.Context()); tok != nil && !auth.Sees(tok, appName) {
			notOpen(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func notOpen(w http.ResponseWriter) {
	writeJSON(w, http.StatusForbidden, map[string]string{"error": "not_open", "app": appName})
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
// X-LR-Identity STS proof (lrident, deleted at the cut-over). Where only service
// tokens are configured, a call without one is a 401; with neither, a 503.
func (cfg Config) letsRollCaller(scope string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		var svc http.Handler
		if cfg.Service != nil {
			svc = cfg.Service.ServiceMiddleware(cfg.ServiceAudience, scope)(next)
		}
		lr := http.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusServiceUnavailable, errBody("lets-roll server-to-server calls are not configured"))
		}))
		if cfg.LetsRollIdentity != nil {
			lr = cfg.LetsRollIdentity.Middleware(next)
		} else if svc != nil {
			return svc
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

// mountModules adds the /modules routes (oxgu.1): the caller's own authored content and
// what's shared with them, no lets-roll game needed. Same handlers as the run routes,
// authored fields only; play state (release, push, kills) belongs to a run.
func (h *handler) mountModules(r chi.Router) {
	r.Get("/api/app/modules", h.listModules)
	r.Post("/api/app/modules", h.createModule)

	// A module's own routes; reading it is in mountExamples. Each names who may use it; one that doesn't is the owner's.
	// TestModuleRoutesByAccess walks them all.
	on := func(method, path string, f http.HandlerFunc, access ...model.Access) {
		need := model.AccessOwner
		if len(access) > 0 {
			need = access[0]
		}
		r.Method(method, "/api/app/modules/{moduleID}"+path, h.needs(need, f))
	}
	on("PUT", "", h.updateModule)
	on("DELETE", "", h.deleteModule)

	on("POST", "/encounters", h.createEncounter, model.AccessWrite)
	on("PUT", "/encounters/{encounterID}", h.updateEncounter, model.AccessWrite)
	on("DELETE", "/encounters/{encounterID}", h.deleteEncounter, model.AccessWrite)
	on("POST", "/encounters/{encounterID}/map-image/upload-url", h.encounterMapImageUploadURL, model.AccessWrite)
	on("POST", "/encounters/{encounterID}/image-from-url", h.encounterImageFromURL, model.AccessWrite)

	on("POST", "/chapters", h.createChapter, model.AccessWrite)
	on("PUT", "/chapters/{chapterID}", h.updateChapter, model.AccessWrite)
	on("DELETE", "/chapters/{chapterID}", h.deleteChapter, model.AccessWrite)
	on("POST", "/chapters/{chapterID}/map-image/upload-url", h.mapImageUploadURL, model.AccessWrite)

	on("PUT", "/settings", h.putSettings, model.AccessWrite)
	on("POST", "/settings/image/upload-url", h.settingsImageUploadURL, model.AccessWrite)

	on("POST", "/copy", h.copyModule, model.AccessRead)
	on("DELETE", "/members/me", h.leaveModule, model.AccessRead)
	on("PUT", "/open", h.openModule)
	on("DELETE", "/open", h.closeModule)
	on("GET", "/sharing", h.getSharing)
	on("POST", "/invites", h.createInvite)
	on("DELETE", "/invites/{inviteID}", h.cancelInvite)
	on("PUT", "/members/{memberID}", h.updateMember)
	on("DELETE", "/members/{memberID}", h.removeMember)
}

// mountInvites adds the routes the app's closing doesn't touch (04mpl.6): accepting lets you in.
func (h *handler) mountInvites(r chi.Router) {
	r.Post("/api/app/invites/look", h.lookAtInvite)
	r.Post("/api/app/invites/accept", h.acceptInvite)
}

// mountExamples adds the only routes that answer with no token (r8kxw, signed out): the list of
// example modules and reading one. Anyone else's module is a 404 there, as it is for a stranger.
func (h *handler) mountExamples(r chi.Router) {
	r.Get("/api/app/examples", h.listExamples)
	for path, f := range map[string]http.HandlerFunc{
		"":                          h.getModule,
		"/encounters":               h.listEncounters,
		"/encounters/{encounterID}": h.getEncounter,
		"/chapters":                 h.listChapters,
		"/settings":                 h.getSettings,
	} {
		r.Get("/api/app/modules/{moduleID}"+path, h.needs(model.AccessRead, f))
	}
}

// mountRuns adds the /runs routes (oxgu.1): a GM's play-throughs of their modules.
// Encounters read merged with the run's play state and write play state only.
func (h *handler) mountRuns(r chi.Router) {
	r.Get("/api/app/runs", h.listRuns)
	r.Post("/api/app/runs", h.createRun)
	r.Get("/api/app/runs/{runID}", h.getRun)
	r.Put("/api/app/runs/{runID}", h.updateRun)
	r.Delete("/api/app/runs/{runID}", h.deleteRun)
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
