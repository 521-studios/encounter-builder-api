package api

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/521studios/encounter-builder-api/internal/store"
	"github.com/go-chi/chi/v5"
)

// lets-roll's pull (we5k.2.2.1): its picker lists a game's encounters, pulls
// one into initiative, then tells EB which lets-roll encounter it became.
// Server-to-server only (letsRollCaller "eb:pull"); the contract is on the bead.

type pullEncounter struct {
	ID            string       `json:"id"`
	Name          string       `json:"name"`
	Status        model.Status `json:"status"`
	CreatureCount int          `json:"creature_count"`
	Chapter       string       `json:"chapter"` // "" when unsorted
	PrintedThreat string       `json:"printed_threat,omitempty"`
}

type pullRun struct {
	RunID      string          `json:"run_id"`
	Name       string          `json:"name"`
	MainRun    bool            `json:"main_run"`
	Encounters []pullEncounter `json:"encounters"`
}

// listGameEncounters lists the prepared and executing encounters of every run
// linked to the game. No linked run is a 404.
func (h *handler) listGameEncounters(w http.ResponseWriter, r *http.Request) {
	ctx, gameID := r.Context(), chi.URLParam(r, "gameID")
	fail := func(err error) {
		slog.ErrorContext(ctx, "list game encounters", "game", gameID, "error", err)
		writeJSON(w, http.StatusInternalServerError, errBody("could not list encounters"))
	}
	st := h.cfg.Store
	ids, err := st.GameRuns(ctx, gameID)
	if err != nil {
		fail(err)
		return
	}
	def, err := st.DefaultRun(ctx, gameID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		fail(err)
		return
	}
	runs := make([]pullRun, 0, len(ids))
	for _, id := range ids {
		run, err := st.GetRun(ctx, id)
		if errors.Is(err, store.ErrNotFound) || (err == nil && run.LetsRollGameID != gameID) {
			continue // a stale pointer
		}
		if err != nil {
			fail(err)
			return
		}
		sc := store.Scope{Module: run.ModuleID, Run: run.ID, Mode: store.Progress}
		encs, err := st.List(ctx, sc)
		if err != nil {
			fail(err)
			return
		}
		chs, err := st.ListChapters(ctx, sc)
		if err != nil {
			fail(err)
			return
		}
		chapter := make(map[string]string, len(chs))
		for _, ch := range chs {
			chapter[ch.ID] = ch.Name
		}
		out := pullRun{RunID: run.ID, Name: run.Name, MainRun: run.ID == def, Encounters: []pullEncounter{}}
		for _, e := range encs {
			s := e.Status.Canonical()
			if s != model.StatusPrepared && s != model.StatusExecuting {
				continue
			}
			out.Encounters = append(out.Encounters, pullEncounter{ID: e.ID, Name: e.Name, Status: s,
				CreatureCount: creatureCount(e), Chapter: chapter[e.ChapterID], PrintedThreat: e.PrintedThreat})
		}
		runs = append(runs, out)
	}
	if len(runs) == 0 {
		writeJSON(w, http.StatusNotFound, errBody("no run is linked to this game"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

// creatureCount is how many creatures the encounter puts in initiative, counted
// as combatpush.MonstersFrom expands them (an incomplete custom creature stays out).
func creatureCount(e model.Encounter) int {
	n := 0
	for _, c := range e.Active().Content {
		if c.Type == model.ContentMonster && c.Monster != nil && !c.Monster.Ref.CustomIncomplete() {
			n += max(c.Monster.Count, 1)
		}
	}
	return n
}

// pullEncounter answers what a push would send (#69's body) and moves a
// prepared encounter to executing, as the push does. Re-pulling an executing
// one is the same 200.
func (h *handler) pullEncounter(w http.ResponseWriter, r *http.Request) {
	enc, in, ok := h.combatInput(w, r)
	if !ok {
		return
	}
	if enc.Status.Canonical() == model.StatusPrepared {
		enc.Status, enc.UpdatedAt = model.StatusExecuting, time.Now().UTC()
		if err := h.cfg.Store.Put(r.Context(), scopeOf(r).Scope, enc); err != nil {
			writeSaveError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, in)
}

// pullReceipt records which lets-roll encounter a pull became, as a push's
// receipt. It never moves state, and only an executing encounter takes one.
func (h *handler) pullReceipt(w http.ResponseWriter, r *http.Request) {
	var in struct {
		LetsRollEncounterID int `json:"lets_roll_encounter_id"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if in.LetsRollEncounterID < 1 {
		writeJSON(w, http.StatusBadRequest, errBody("lets_roll_encounter_id is required"))
		return
	}
	enc, ok := h.loadEncounter(w, r)
	if !ok {
		return
	}
	if enc.Status.Canonical() != model.StatusExecuting {
		writeJSON(w, http.StatusConflict, errBody("only an executing encounter takes a pull receipt"))
		return
	}
	now := time.Now().UTC()
	enc.CombatPush = &model.CombatPush{At: now, LetsRollEncounterID: in.LetsRollEncounterID}
	enc.UpdatedAt = now
	if err := h.cfg.Store.Put(r.Context(), scopeOf(r).Scope, enc); err != nil {
		writeSaveError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
