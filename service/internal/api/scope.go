package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/521studios/encounter-builder-api/internal/auth"
	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/521studios/encounter-builder-api/internal/store"
	"github.com/go-chi/chi/v5"
)

// scope is what a request's route resolved to (oxgu.1): the store scope plus
// everything the handlers used to take from a campaign id.
type scope struct {
	store.Scope
	module   model.Module // set on /modules/{moduleID} routes, with the caller's Access
	moduleID string       // set on /modules and /runs routes: answers carry module_id
	runID    string       // set on /runs routes: answers carry run_id
	// letsRollGame and party are where a push and a release go; "" = not linked.
	letsRollGame, party string
	mapPrefix           string // the id new map-image keys sit under
	// mainRun: the scope's run is its lets-roll game's DEFAULT. Its pushes say eb_main_run, so lets-roll may adopt the game's
	// pre-run copy of an encounter (oxgu.3), and its releases keep the bare
	// encounter id as party-treasure's idempotency key.
	mainRun bool
}

// releaseKey is the client_ulid a release of encounter id goes out under: the
// main run keeps the encounter id (so its past releases still replay); any other
// run's key includes the run, so two runs releasing the same encounter to one
// party are two releases, not a replay.
func (sc scope) releaseKey(id string) string {
	if sc.mainRun {
		return id
	}
	return sc.runID + ":" + id
}

type scopeKey struct{}

func withScope(r *http.Request, sc scope) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), scopeKey{}, sc))
}

func scopeOf(r *http.Request) scope { return r.Context().Value(scopeKey{}).(scope) }

// The answers name the scope the client addressed, never the storage ids.
func (sc scope) encounter(e model.Encounter) model.Encounter {
	if sc.Mode == store.Authored {
		e, _ = model.SplitEncounter(e) // a module has no play state
	}
	e = presentEncounter(e)
	e.CampaignID, e.ModuleID, e.RunID = "", sc.moduleID, sc.runID // stored items carry the module id there
	return e
}

func (sc scope) chapter(ch model.Chapter) model.Chapter {
	ch = presentChapter(ch)
	ch.CampaignID, ch.ModuleID = "", sc.moduleID
	return ch
}

func (sc scope) settings(cs model.CampaignSettings) model.CampaignSettings {
	cs.Content = presentContent(cs.Content)
	cs.CampaignID, cs.ModuleID = "", sc.moduleID
	return cs
}

// withAccess is m with what the caller may do with it, and whether that's only because it's open (r8kxw).
func (h *handler) withAccess(ctx context.Context, m model.Module) (model.Module, error) {
	var err error
	m.Access, err = h.cfg.Store.ModuleAccess(ctx, m, auth.Subject(ctx))
	if err == nil && m.Access == "" && m.Open != nil {
		m.Access, m.Via = model.AccessRead, model.ViaOpen
	}
	return m, err
}

// needs gates /modules/{moduleID}/… (65f2k): the caller must have at least this access.
// None at all is a 404, the same as a module that doesn't exist, so ids don't leak; not
// enough is a 403, as they know it's there.
func (h *handler) needs(need model.Access, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		m, err := h.cfg.Store.GetModule(r.Context(), chi.URLParam(r, "moduleID"))
		if err == nil {
			m, err = h.withAccess(r.Context(), m)
		}
		if errors.Is(err, store.ErrNotFound) || (err == nil && m.Access == "") {
			writeJSON(w, http.StatusNotFound, errBody("module not found"))
			return
		}
		if err != nil {
			slog.ErrorContext(r.Context(), "load module", "module", chi.URLParam(r, "moduleID"), "error", err)
			writeJSON(w, http.StatusInternalServerError, errBody("could not load module"))
			return
		}
		if !m.Access.Allows(need) {
			msg := "you can only read this module; make your own copy to change or run it"
			if m.Access == model.AccessWrite {
				msg = "only this module's owner can do that; you can change its chapters and rooms"
			}
			writeJSON(w, http.StatusForbidden, errBody(msg))
			return
		}
		next(w, withScope(r, scope{
			Scope:     store.Scope{Module: m.ID, Mode: store.Authored},
			module:    m,
			moduleID:  m.ID,
			mapPrefix: m.ID,
		}))
	}
}

// writeInUse answers a delete that ErrInUse refused (409, listing the runs).
func writeInUse(w http.ResponseWriter, err error, msg string) bool {
	var inUse *store.ErrInUse
	if !errors.As(err, &inUse) {
		return false
	}
	writeJSON(w, http.StatusConflict, map[string]any{"error": msg, "runs": inUse.Runs})
	return true
}
