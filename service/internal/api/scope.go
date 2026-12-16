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
	gameID   string // set on /campaigns routes: answers carry campaign_id
	moduleID string // set on /modules and /runs routes: answers carry module_id
	runID    string // set on /runs routes: answers carry run_id
	// letsRollGame and party are where a push and a release go; "" = not linked.
	letsRollGame, party string
	mapPrefix           string // the id new map-image keys sit under
}

type scopeKey struct{}

func withScope(r *http.Request, sc scope) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), scopeKey{}, sc))
}

func scopeOf(r *http.Request) scope { return r.Context().Value(scopeKey{}).(scope) }

// gameScope is the scope of a lets-roll game's /campaigns routes.
func gameScope(gameID string, sc store.Scope) scope {
	return scope{Scope: sc, gameID: gameID, letsRollGame: gameID, party: gameID, mapPrefix: gameID}
}

// The answers name the scope the client addressed, never the storage ids.
func (sc scope) encounter(e model.Encounter) model.Encounter {
	if sc.Mode == store.Authored {
		e, _ = model.SplitEncounter(e) // a module has no play state
	}
	e = presentEncounter(e)
	e.CampaignID, e.ModuleID, e.RunID = sc.gameID, sc.moduleID, sc.runID
	return e
}

func (sc scope) chapter(ch model.Chapter) model.Chapter {
	ch = presentChapter(ch)
	ch.CampaignID, ch.ModuleID = sc.gameID, sc.moduleID
	return ch
}

func (sc scope) settings(cs model.CampaignSettings) model.CampaignSettings {
	cs.CampaignID, cs.ModuleID = sc.gameID, sc.moduleID
	return cs
}

// requireModuleOwner gates /modules/{moduleID}/…: the caller must own the module.
func (h *handler) requireModuleOwner(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m, ok := h.loadModule(w, r)
		if !ok {
			return
		}
		next.ServeHTTP(w, withScope(r, scope{
			Scope:     store.Scope{Module: m.ID, Mode: store.Authored},
			moduleID:  m.ID,
			mapPrefix: m.ID,
		}))
	})
}

// loadModule fetches the path's module, answering 404 when it doesn't exist and
// 403 when the caller doesn't own it.
func (h *handler) loadModule(w http.ResponseWriter, r *http.Request) (model.Module, bool) {
	m, err := h.cfg.Store.GetModule(r.Context(), chi.URLParam(r, "moduleID"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, errBody("module not found"))
		return m, false
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "load module", "module", chi.URLParam(r, "moduleID"), "error", err)
		writeJSON(w, http.StatusInternalServerError, errBody("could not load module"))
		return m, false
	}
	if m.OwnerSub != auth.Subject(r.Context()) {
		writeJSON(w, http.StatusForbidden, errBody("only the module's owner can change it"))
		return m, false
	}
	return m, true
}

// letsRollGameScope resolves /campaigns/{campaignID}/… for lets-roll's own calls
// (kill reports), which don't pass the GM gate: a game with no run yet is a 404.
func (h *handler) letsRollGameScope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gameID := chi.URLParam(r, "campaignID")
		sc, err := h.cfg.Store.GameScope(r.Context(), gameID)
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, errBody("encounter not found"))
			return
		}
		if err != nil {
			slog.ErrorContext(r.Context(), "resolve game", "campaign", gameID, "error", err)
			writeJSON(w, http.StatusInternalServerError, errBody("could not open campaign"))
			return
		}
		next.ServeHTTP(w, withScope(r, gameScope(gameID, sc)))
	})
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
