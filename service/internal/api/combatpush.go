package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/521studios/encounter-builder-api/internal/auth"
	"github.com/521studios/encounter-builder-api/internal/combatpush"
	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/521studios/encounter-builder-api/internal/store"
)

// pushCombat sends the encounter's monsters into the campaign's lets-roll game
// (we5k.2.3) and moves a prepared encounter to executing. lets-roll upserts on
// the encounter id, so a re-push syncs later EB edits instead of duplicating.
// Allowed only from prepared or executing (Devon, 2026-11-13).
func (h *handler) pushCombat(w http.ResponseWriter, r *http.Request) {
	if h.cfg.CombatPush == nil {
		writeJSON(w, http.StatusServiceUnavailable, errBody("lets-roll combat push is not configured"))
		return
	}
	if scopeOf(r).letsRollGame == "" {
		writeJSON(w, http.StatusConflict, errBody("link this run to a Let's Roll game first"))
		return
	}
	if !scopeOf(r).mainRun {
		writeJSON(w, http.StatusConflict, errBody("only this game's main run can push combat to Let's Roll until multi-run support lands (oxgu.3)"))
		return
	}
	enc, in, ok := h.combatInput(w, r)
	if !ok {
		return
	}

	// Like the release push: once lets-roll has accepted, a client hang-up must
	// not lose the receipt, so detach from the request but bound the whole thing.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 15*time.Second)
	defer cancel()
	sc := scopeOf(r)
	rcpt, err := h.cfg.CombatPush.Push(ctx, auth.RawToken(r.Context()), sc.letsRollGame, in)
	if err != nil {
		slog.WarnContext(ctx, "lets-roll combat push failed", "encounter", enc.ID, "game", sc.letsRollGame, "error", err)
		writeJSON(w, http.StatusBadGateway, errBody("lets-roll did not accept the push; try again"))
		return
	}

	// Save on a fresh budget, onto a fresh read: the GM may have autosaved during
	// the push, so apply only the status + receipt rather than writing back the
	// copy loaded before it. Released meanwhile stays released.
	saveCtx, cancelSave := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer cancelSave()
	encID := enc.ID
	enc, err = h.cfg.Store.Get(saveCtx, sc.Scope, encID)
	if err == nil {
		now := time.Now().UTC()
		push := model.CombatPush{At: now, LetsRollEncounterID: rcpt.LetsRollEncounterID}
		for _, k := range rcpt.Kept {
			push.Kept = append(push.Kept, model.KeptMonster{Key: k.Key, Reason: k.Reason})
		}
		enc.CombatPush = &push
		if enc.Status != model.StatusReleased {
			enc.Status = model.StatusExecuting
		}
		enc.UpdatedAt = now
		err = h.cfg.Store.Put(saveCtx, sc.Scope, enc)
	}
	if errors.Is(err, store.ErrReleased) {
		// Released mid-push: the receipt can't be recorded on a released encounter.
		writeJSON(w, http.StatusConflict, errBody("pushed to lets-roll, but the encounter was released meanwhile"))
		return
	}
	if err != nil {
		// lets-roll has the encounter; a retry replays it and saves the receipt.
		slog.ErrorContext(saveCtx, "could not save combat push result", "encounter", encID, "error", err)
		writeJSON(w, http.StatusInternalServerError, errBody("pushed to lets-roll, but could not save the result; push again"))
		return
	}
	writeJSON(w, http.StatusOK, sc.encounter(enc))
}

// combatInput builds the body a push sends, for the push and for lets-roll's
// pull (getCombat), so both expand monsters the same way. It answers the
// request itself when the encounter can't go to lets-roll.
func (h *handler) combatInput(w http.ResponseWriter, r *http.Request) (model.Encounter, combatpush.Input, bool) {
	enc, ok := h.loadEncounter(w, r)
	if !ok {
		return model.Encounter{}, combatpush.Input{}, false
	}
	switch enc.Status.Canonical() {
	case model.StatusPrepared, model.StatusExecuting:
	default:
		writeJSON(w, http.StatusConflict, errBody("only a prepared or executing encounter can be pushed to lets-roll"))
		return model.Encounter{}, combatpush.Input{}, false
	}
	monsters, legacy := combatpush.MonstersFrom(enc)
	if len(legacy) > 0 {
		// Pre-template elite/weak can't travel in content_ref; the GM re-applies it.
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":      "re-apply elite/weak as a template on these monsters before pushing",
			"incomplete": legacy,
		})
		return model.Encounter{}, combatpush.Input{}, false
	}
	if len(monsters) == 0 {
		writeJSON(w, http.StatusUnprocessableEntity, errBody("this encounter has no monsters to push"))
		return model.Encounter{}, combatpush.Input{}, false
	}

	sc := scopeOf(r)
	return enc, combatpush.Input{EncounterID: enc.ID, RunID: sc.Run, MainRun: sc.mainRun, Name: enc.Name, Monsters: monsters}, true
}

// getCombat is lets-roll's pull (we5k.2.2, oxgu.3): exactly what a push would
// send, so lets-roll imports it the same way. Same refusals as the push.
func (h *handler) getCombat(w http.ResponseWriter, r *http.Request) {
	if scopeOf(r).letsRollGame == "" {
		writeJSON(w, http.StatusConflict, errBody("link this run to a Let's Roll game first"))
		return
	}
	if _, in, ok := h.combatInput(w, r); ok {
		writeJSON(w, http.StatusOK, in)
	}
}
