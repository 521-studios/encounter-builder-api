package api

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/521studios/encounter-builder-api/internal/auth"
	"github.com/521studios/encounter-builder-api/internal/letsroll"
	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/521studios/encounter-builder-api/internal/store"
	"github.com/go-chi/chi/v5"
)

// Runs (oxgu.1): one GM's play-through of a module. /api/app/runs lists and
// creates the caller's own; /runs/{rid}/encounters serves the module's encounters
// merged with this run's play state, and writes play state only.

// requireRunGM gates /runs/{runID}/…: the caller must be the run's GM.
func (h *handler) requireRunGM(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		run, ok := h.loadRun(w, r)
		if !ok {
			return
		}
		h.serveRun(w, r, next, run)
	})
}

// letsRollRunScope resolves /runs/{runID}/… for lets-roll's server-to-server
// calls (oxgu.3: kill reports carry the run). There's no user, so it admits
// only a run linked to a lets-roll game: lets-roll knows a run only by
// having had it pushed. Unlinked or missing is a 404, as is one linked to
// another game than the path's {gameID} (the pull routes, we5k.2.2.1).
func (h *handler) letsRollRunScope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		run, err := h.cfg.Store.GetRun(r.Context(), chi.URLParam(r, "runID"))
		game := chi.URLParam(r, "gameID")
		if errors.Is(err, store.ErrNotFound) || (err == nil && (run.LetsRollGameID == "" || (game != "" && run.LetsRollGameID != game))) {
			writeJSON(w, http.StatusNotFound, errBody("run not found"))
			return
		}
		if err != nil {
			slog.ErrorContext(r.Context(), "load run", "run", chi.URLParam(r, "runID"), "error", err)
			writeJSON(w, http.StatusInternalServerError, errBody("could not load run"))
			return
		}
		h.serveRun(w, r, next, run)
	})
}

// serveRun serves next in run's scope.
func (h *handler) serveRun(w http.ResponseWriter, r *http.Request, next http.Handler, run model.Run) {
	main := false
	if run.LetsRollGameID != "" {
		def, err := h.cfg.Store.DefaultRun(r.Context(), run.LetsRollGameID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusInternalServerError, errBody("could not load run"))
			return
		}
		main = def == run.ID
	}
	next.ServeHTTP(w, withScope(r, scope{
		Scope:        store.Scope{Module: run.ModuleID, Run: run.ID, Mode: store.Progress},
		moduleID:     run.ModuleID,
		runID:        run.ID,
		letsRollGame: run.LetsRollGameID,
		party:        run.PartyID,
		mapPrefix:    run.ModuleID,
		mainRun:      main,
	}))
}

// loadRun fetches the path's run; one the caller doesn't run is a 404, as for a
// missing one, so ids don't leak.
func (h *handler) loadRun(w http.ResponseWriter, r *http.Request) (model.Run, bool) {
	run, err := h.cfg.Store.GetRun(r.Context(), chi.URLParam(r, "runID"))
	if errors.Is(err, store.ErrNotFound) || (err == nil && run.GMSub != auth.Subject(r.Context())) {
		writeJSON(w, http.StatusNotFound, errBody("run not found"))
		return model.Run{}, false
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "load run", "run", chi.URLParam(r, "runID"), "error", err)
		writeJSON(w, http.StatusInternalServerError, errBody("could not load run"))
		return model.Run{}, false
	}
	return run, true
}

func (h *handler) listRuns(w http.ResponseWriter, r *http.Request) {
	runs, err := h.cfg.Store.ListRuns(r.Context(), auth.Subject(r.Context()))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not list runs"))
		return
	}
	writeJSON(w, http.StatusOK, runs)
}

// createRun starts a run of a module the caller owns. It starts unlinked: no
// lets-roll game (no combat push) and no party (no release) until the GM links them.
func (h *handler) createRun(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ModuleID string `json:"module_id"`
		Name     string `json:"name"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	sub := auth.Subject(r.Context())
	m, err := h.cfg.Store.GetModule(r.Context(), in.ModuleID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && m.OwnerSub != sub) {
		writeJSON(w, http.StatusNotFound, errBody("module not found"))
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not load module"))
		return
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = m.Name
	}
	if len(name) > 200 {
		writeJSON(w, http.StatusBadRequest, errBody("name must be at most 200 characters"))
		return
	}
	now := time.Now().UTC()
	run := model.Run{ID: newID(), ModuleID: m.ID, GMSub: sub, Name: name, CreatedAt: now, UpdatedAt: now}
	err = h.cfg.Store.CreateRun(r.Context(), run)
	if errors.Is(err, store.ErrNotFound) { // the module was deleted meanwhile
		writeJSON(w, http.StatusNotFound, errBody("module not found"))
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not save run"))
		return
	}
	writeJSON(w, http.StatusCreated, run)
}

func (h *handler) getRun(w http.ResponseWriter, r *http.Request) {
	if run, ok := h.loadRun(w, r); ok {
		writeJSON(w, http.StatusOK, run)
	}
}

// updateRun renames a run and links it, opt-in, to a lets-roll game (where combat
// is pushed) and a party (where treasure is released). Each link is checked as
// the caller: they must GM that lets-roll game. While party-treasure parties are
// keyed by game, a party id is a game id (oxgu.3 / 32oq.1 re-key them).
func (h *handler) updateRun(w http.ResponseWriter, r *http.Request) {
	run, ok := h.loadRun(w, r)
	if !ok {
		return
	}
	var in struct {
		Name           *string `json:"name"`
		LetsRollGameID *string `json:"lets_roll_game_id"`
		PartyID        *string `json:"party_id"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	old := run
	if in.Name != nil {
		name := strings.TrimSpace(*in.Name)
		if name == "" || len(name) > 200 {
			writeJSON(w, http.StatusBadRequest, errBody("name is required (at most 200 characters)"))
			return
		}
		run.Name = name
	}
	if in.LetsRollGameID != nil && *in.LetsRollGameID != run.LetsRollGameID {
		if run.LetsRollGameID != "" {
			// A game's main run (its DEFAULT, from the CAMPAIGN# migration) can't be
			// moved off that game: its pushes and releases are keyed as the game's.
			if def, err := h.cfg.Store.DefaultRun(r.Context(), run.LetsRollGameID); err == nil && def == run.ID {
				writeJSON(w, http.StatusConflict, errBody("this run is its Let's Roll game's campaign; it stays linked to that game"))
				return
			}
		}
		if !h.checkGM(w, r, *in.LetsRollGameID) {
			return
		}
		run.LetsRollGameID = *in.LetsRollGameID
	}
	if in.PartyID != nil && *in.PartyID != run.PartyID {
		// ponytail: parties are keyed by lets-roll game until oxgu.3 / 32oq.1 re-key
		// them, so a party is checked as a game the caller GMs. Swap for a
		// party-treasure membership check then.
		if !h.checkGM(w, r, *in.PartyID) {
			return
		}
		run.PartyID = *in.PartyID
	}
	run.UpdatedAt = time.Now().UTC()
	if err := h.cfg.Store.UpdateRun(r.Context(), old, run); err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not save run"))
		return
	}
	writeJSON(w, http.StatusOK, run)
}

// checkGM answers false (having written the response) unless the caller GMs the
// lets-roll game gameID. "" unlinks and needs no check.
func (h *handler) checkGM(w http.ResponseWriter, r *http.Request, gameID string) bool {
	if gameID == "" {
		return true
	}
	game, err := h.cfg.LetsRoll.FetchGame(r.Context(), auth.RawToken(r.Context()), gameID)
	if errors.Is(err, letsroll.ErrForbidden) || (err == nil && !game.AmGM) {
		writeJSON(w, http.StatusForbidden, errBody("you can only link a Let's Roll game you GM"))
		return false
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "link run: lets-roll check failed", "game", gameID, "error", err)
		writeJSON(w, http.StatusBadGateway, errBody("could not check the Let's Roll game"))
		return false
	}
	return true
}
