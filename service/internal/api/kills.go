package api

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/521studios/encounter-builder-api/internal/auth"
	"github.com/521studios/encounter-builder-api/internal/combatpush"
	"github.com/521studios/encounter-builder-api/internal/model"
)

// markKill is the GM marking one creature killed or alive in EB (we5k.2.4).
// The server stamps the change, so it wins over any older lets-roll report. In a
// room being fought in a linked game it then goes to lets-roll (ribnv); the kill
// is saved either way, and the answer's lets_roll_kill says how that went.
func (h *handler) markKill(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Key    string `json:"eb_monster_key"`
		Killed bool   `json:"killed"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	enc, ok := h.loadEncounter(w, r)
	if !ok {
		return
	}
	if enc.Status == model.StatusReleased {
		writeJSON(w, http.StatusConflict, errBody("this encounter's treasure is already released"))
		return
	}
	if !enc.HasCreature(in.Key) {
		writeJSON(w, http.StatusUnprocessableEntity, errBody("no such creature in this encounter"))
		return
	}
	now := time.Now().UTC()
	enc.MarkKill(in.Key, model.Kill{Killed: in.Killed, At: now, Source: model.KillSourceEB})
	enc.UpdatedAt = now
	if err := h.cfg.Store.Put(r.Context(), scopeOf(r).Scope, enc); err != nil {
		writeSaveError(w, err)
		return
	}
	sent := h.pushKill(r, enc, in.Key)
	if sent != "" {
		// The push takes a while, and clients keep the whole answer: an edit saved
		// meanwhile must be in it.
		if fresh, err := h.cfg.Store.Get(r.Context(), scopeOf(r).Scope, enc.ID); err == nil {
			enc = fresh
		} else {
			slog.WarnContext(r.Context(), "re-read after a kill push failed", "encounter", enc.ID, "error", err)
		}
	}
	writeJSON(w, http.StatusOK, killAnswer{scopeOf(r).encounter(enc), sent})
}

// killAnswer is the encounter plus lets-roll's answer to the kill: applied, stale,
// unknown (it doesn't have the creature) or failed; absent when nothing was sent.
type killAnswer struct {
	model.Encounter
	LetsRollKill string `json:"lets_roll_kill,omitempty"`
}

// pushKill sends one saved kill to lets-roll. Never called for a kill lets-roll
// reported, which would echo it back.
func (h *handler) pushKill(r *http.Request, enc model.Encounter, key string) string {
	sc := scopeOf(r)
	if h.cfg.CombatPush == nil || sc.letsRollGame == "" || enc.Status.Canonical() != model.StatusExecuting {
		return ""
	}
	// The kill is saved, so a client hang-up must not stop lets-roll hearing of it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer cancel()
	k := enc.Kills[key]
	results, err := h.cfg.CombatPush.PushKills(ctx, auth.RawToken(r.Context()), sc.letsRollGame, combatpush.Kills{
		RunID: sc.Run, EncounterID: enc.ID, Kills: []combatpush.Kill{{Key: key, Killed: k.Killed, At: k.At}},
	})
	if err != nil || results[key] == "" {
		slog.WarnContext(ctx, "lets-roll kill push failed", "encounter", enc.ID, "game", sc.letsRollGame, "results", results, "error", err)
		return "failed"
	}
	return results[key]
}

// killReport is one creature's change as lets-roll saw it: killed when the GM
// took it to 0 HP, alive again when it went back above 0.
type killReport struct {
	Key    string    `json:"eb_monster_key"`
	Killed bool      `json:"killed"`
	At     time.Time `json:"at"`
}

// killReports takes kills reported by lets-roll (we5k.2.4). Only lets-roll's
// service identity reaches it (lrident middleware), never a user token. Each
// report applies only if newer than what EB holds (an equal at is stale), and
// only while the encounter is executing: once it's closed out the treasure
// package is built from its kills, so a late report is a 409.
func (h *handler) killReports(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Kills []killReport `json:"kills"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	now := time.Now().UTC()
	seen := make(map[string]bool, len(in.Kills))
	for i, k := range in.Kills {
		if k.Key == "" || k.At.IsZero() {
			writeJSON(w, http.StatusBadRequest, errBody("each kill needs eb_monster_key and at"))
			return
		}
		if seen[k.Key] {
			writeJSON(w, http.StatusBadRequest, errBody("each eb_monster_key may appear once per report"))
			return
		}
		seen[k.Key] = true
		// A future at (clock skew, or a bug) would outrank every later change.
		if k.At.After(now) {
			in.Kills[i].At = now
		}
	}
	enc, ok := h.loadEncounter(w, r)
	if !ok {
		return
	}
	if enc.Status.Canonical() != model.StatusExecuting {
		writeJSON(w, http.StatusConflict, errBody("kills are reported only while the encounter is executing"))
		return
	}
	results := make(map[string]string, len(in.Kills))
	changed := false
	for _, k := range in.Kills {
		switch {
		case !enc.HasCreature(k.Key):
			results[k.Key] = "unknown"
		case enc.MarkKill(k.Key, model.Kill{Killed: k.Killed, At: k.At.UTC(), Source: model.KillSourceLetsRoll}):
			results[k.Key], changed = "applied", true
		default:
			results[k.Key] = "stale"
		}
	}
	if changed {
		enc.UpdatedAt = now
		if err := h.cfg.Store.Put(r.Context(), scopeOf(r).Scope, enc); err != nil {
			writeSaveError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}
