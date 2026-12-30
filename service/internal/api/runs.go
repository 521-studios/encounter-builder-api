package api

import (
	"context"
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
		if errors.Is(err, store.ErrNotFound) || (err == nil && (game == "" || run.LetsRollGameID != game)) {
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
// the caller: they must GM that lets-roll game, or the party-treasure party
// (checkParty).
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
			def, err := h.cfg.Store.DefaultRun(r.Context(), run.LetsRollGameID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				slog.ErrorContext(r.Context(), "load main run", "run", run.ID, "game", run.LetsRollGameID, "error", err)
				writeJSON(w, http.StatusInternalServerError, errBody("could not save run"))
				return
			}
			if def == run.ID {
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
		party, ok := h.checkParty(w, r, *in.PartyID)
		if !ok {
			return
		}
		run.PartyID = party
	}
	run.UpdatedAt = time.Now().UTC()
	if err := h.cfg.Store.UpdateRun(r.Context(), old, run); err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not save run"))
		return
	}
	writeJSON(w, http.StatusOK, run)
}

// deleteRun deletes one of the caller's runs and its play state (b9wd). A
// migrated game's main run (its DEFAULT) is refused, as unlinking it is: the
// game's pushes, pulls and compat routes resolve to it.
func (h *handler) deleteRun(w http.ResponseWriter, r *http.Request) {
	run, ok := h.loadRun(w, r)
	if !ok {
		return
	}
	if run.LetsRollGameID != "" {
		def, err := h.cfg.Store.DefaultRun(r.Context(), run.LetsRollGameID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusInternalServerError, errBody("could not delete run"))
			return
		}
		if def == run.ID {
			writeJSON(w, http.StatusConflict, errBody("this run is its Let's Roll game's campaign; it can't be deleted"))
			return
		}
	}
	if err := h.cfg.Store.DeleteRun(r.Context(), run); err != nil {
		slog.ErrorContext(r.Context(), "delete run", "run", run.ID, "error", err)
		writeJSON(w, http.StatusInternalServerError, errBody("could not delete run"))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// checkParty answers the party id to store, or false (having written the
// response) unless the caller GMs the party partyID: a lets-roll game they GM
// (game-keyed parties), or, when lets-roll doesn't know the id, a party-treasure
// stub party that party-treasure says they GM (zgky). A stub adopted into a
// lets-roll game is checked as that game and stored as its id (party-treasure's
// release route follows it to the party). "" unlinks and needs no check.
func (h *handler) checkParty(w http.ResponseWriter, r *http.Request, partyID string) (string, bool) {
	party, refused := h.gmParty(r.Context(), partyID)
	if refused != nil {
		writeJSON(w, refused.status, errBody(refused.msg))
		return "", false
	}
	return party, true
}

// refusal is why a caller can't use a game or party: a 403 if they don't GM it, a 502 if
// it couldn't be checked.
type refusal struct {
	status int
	msg    string
}

// gmParty is checkParty's check. Party-treasure takes a release from us without asking who
// GMs the party, so this is the only guard against releasing into someone else's:
// pushRelease asks again, as the GM may have changed since the run was linked (1wp3x).
func (h *handler) gmParty(ctx context.Context, partyID string) (string, *refusal) {
	if partyID == "" {
		return "", nil
	}
	game, err := h.cfg.Games.FetchGame(ctx, caller(ctx), partyID)
	switch {
	case err == nil && game.AmGM:
		return partyID, nil
	case errors.Is(err, letsroll.ErrNotFound) && h.cfg.PartyTreasure != nil && auth.Subject(ctx) != "":
		am, gameID, err := h.cfg.PartyTreasure.PartyGM(ctx, partyID, auth.Subject(ctx))
		if err != nil {
			slog.ErrorContext(ctx, "party-treasure GM check failed", "party", partyID, "error", err)
			return "", &refusal{http.StatusBadGateway, "could not check the party"}
		}
		if gameID != "" {
			return gameID, h.gmGame(ctx, gameID)
		}
		if am {
			return partyID, nil
		}
	case err != nil && !errors.Is(err, letsroll.ErrForbidden):
		slog.ErrorContext(ctx, "party's game check failed", "party", partyID, "error", err)
		return "", &refusal{http.StatusBadGateway, "could not check the Let's Roll game"}
	}
	return "", &refusal{http.StatusForbidden, "you can only link a party you GM"}
}

// checkGM answers false (having written the response) unless the caller GMs the
// lets-roll game gameID. "" unlinks and needs no check.
func (h *handler) checkGM(w http.ResponseWriter, r *http.Request, gameID string) bool {
	if refused := h.gmGame(r.Context(), gameID); refused != nil {
		writeJSON(w, refused.status, errBody(refused.msg))
		return false
	}
	return true
}

func (h *handler) gmGame(ctx context.Context, gameID string) *refusal {
	if gameID == "" {
		return nil
	}
	game, err := h.cfg.Games.FetchGame(ctx, caller(ctx), gameID)
	if errors.Is(err, letsroll.ErrForbidden) || (err == nil && !game.AmGM) {
		return &refusal{http.StatusForbidden, "you can only link a Let's Roll game you GM"}
	}
	if err != nil {
		slog.ErrorContext(ctx, "game check failed", "game", gameID, "error", err)
		return &refusal{http.StatusBadGateway, "could not check the Let's Roll game"}
	}
	return nil
}
