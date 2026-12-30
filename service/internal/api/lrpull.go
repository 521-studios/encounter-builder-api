package api

import (
	"cmp"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/521studios/encounter-builder-api/internal/combatpush"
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
	Chapter       string       `json:"chapter"`                 // "" when unsorted
	ChapterOrder  int          `json:"chapter_order,omitempty"` // 1 for the module's first chapter; absent when unsorted
	PrintedThreat string       `json:"printed_threat,omitempty"`
	Monsters      []pullRow    `json:"monsters"`
}

// pullRow is one creature row, enough to say "3 Mangy Wolf" (t0bu8). A catalog
// creature has ids and no name: EB stores no names, the data API has them.
type pullRow struct {
	Name       string           `json:"name,omitempty"` // a custom or changed creature's own
	EntryID    string           `json:"entry_id,omitempty"`
	GameID     string           `json:"game_id,omitempty"`
	Nickname   string           `json:"nickname,omitempty"`
	Adjustment model.Adjustment `json:"adjustment,omitempty"`
	Count      int              `json:"count"`
}

type pullRun struct {
	RunID      string          `json:"run_id"`
	Name       string          `json:"name"`
	MainRun    bool            `json:"main_run"`
	Encounters []pullEncounter `json:"encounters"`
}

// listGameEncounters lists the prepared and executing encounters of every run
// linked to the game, in module order: by chapter, then name as EB's sidebar
// sorts it (J2 before J10), unsorted last (x2k8). No linked run is a 404.
// ?all=1 lists rooms in every status, so a fought room keeps its place (t0bu8).
func (h *handler) listGameEncounters(w http.ResponseWriter, r *http.Request) {
	ctx, gameID := r.Context(), chi.URLParam(r, "gameID")
	fail := func(err error) {
		slog.ErrorContext(ctx, "list game encounters", "game", gameID, "error", err)
		writeJSON(w, http.StatusInternalServerError, errBody("could not list encounters"))
	}
	st, all := h.cfg.Store, r.URL.Query().Get("all") == "1"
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
		order := make(map[string]int, len(chs))
		for i, ch := range chs { // ListChapters answers them in order
			chapter[ch.ID], order[ch.ID] = ch.Name, i+1
		}
		out := pullRun{RunID: run.ID, Name: run.Name, MainRun: run.ID == def, Encounters: []pullEncounter{}}
		for _, e := range encs {
			s := e.Status.Canonical()
			if !all && s != model.StatusPrepared && s != model.StatusExecuting {
				continue
			}
			rows, n := pullRows(e)
			out.Encounters = append(out.Encounters, pullEncounter{ID: e.ID, Name: e.Name, Status: s,
				CreatureCount: n, Chapter: chapter[e.ChapterID], ChapterOrder: order[e.ChapterID], PrintedThreat: e.PrintedThreat, Monsters: rows})
		}
		slices.SortStableFunc(out.Encounters, func(a, b pullEncounter) int {
			// Unsorted is 0; as unsigned, 0-1 is the largest, so it goes last.
			return cmp.Or(cmp.Compare(uint(a.ChapterOrder)-1, uint(b.ChapterOrder)-1), naturalCompare(a.Name, b.Name))
		})
		runs = append(runs, out)
	}
	if len(runs) == 0 {
		writeJSON(w, http.StatusNotFound, errBody("no run is linked to this game"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

var digitRuns = regexp.MustCompile(`[0-9]+|[^0-9]+`)

// naturalCompare orders names ignoring case, with runs of digits by value.
func naturalCompare(a, b string) int {
	return slices.CompareFunc(digitRuns.FindAllString(strings.ToLower(a), -1), digitRuns.FindAllString(strings.ToLower(b), -1), func(x, y string) int {
		if isDigit(x[0]) && isDigit(y[0]) {
			x, y = strings.TrimLeft(x, "0"), strings.TrimLeft(y, "0")
			return cmp.Or(cmp.Compare(len(x), len(y)), cmp.Compare(x, y))
		}
		return cmp.Compare(x, y)
	})
}

func isDigit(c byte) bool { return '0' <= c && c <= '9' }

// pullRows lists the encounter's creature rows and how many creatures they put in
// initiative, counted as combatpush.MonstersFrom expands them (an incomplete custom
// creature stays out).
func pullRows(e model.Encounter) (rows []pullRow, n int) {
	rows = []pullRow{} // [] on the wire, not null
	for _, c := range e.Active().Content {
		if c.Type == model.ContentMonster && c.Monster != nil && !c.Monster.Ref.CustomIncomplete() {
			m, count := c.Monster, max(c.Monster.Count, 1)
			n += count
			row := pullRow{EntryID: m.Ref.EntryID, GameID: m.Ref.GameID, Nickname: m.Nickname, Adjustment: m.Adjustment, Count: count}
			if row.EntryID == "" && row.GameID == "" { // changed or custom: its own name, and what it's built from
				row.Name, row.Adjustment = m.RowName(), "" // a push ignores elite/weak on these
				if b := m.Ref.Base; b != nil {
					row.EntryID, row.GameID = b.EntryID, b.GameID
				}
			}
			rows = append(rows, row)
		}
	}
	return rows, n
}

// roomAnswer is a push's body plus the room's status, which lets-roll's list may
// have wrong by now.
type roomAnswer struct {
	combatpush.Input
	Status model.Status `json:"status"`
	// Reopened: this pull reopened a closed-out room, so lets-roll revives its own copy too.
	Reopened bool `json:"reopened,omitempty"`
}

// readRoom answers a room's creatures as a pull would, but never writes: looking
// at a room in lets-roll must not put it in play (t0bu8). Any status reads, and a
// room with no creatures is an empty list.
func (h *handler) readRoom(w http.ResponseWriter, r *http.Request) {
	if enc, ok := h.loadEncounter(w, r); ok {
		writeJSON(w, http.StatusOK, roomAnswer{Input: combatBody(enc, scopeOf(r)), Status: enc.Status.Canonical()})
	}
}

// pullEncounter answers what a push would send (#69's body) and puts the room in
// play. A complete or skipped room reopens for a fresh fight, every creature
// alive; a released one is a 409, and lets-roll fights it from readRoom instead (Devon, 2026-12-29).
// Re-pulling an executing one is the same 200.
func (h *handler) pullEncounter(w http.ResponseWriter, r *http.Request) {
	enc, in, ok := h.combatInput(w, r, model.StatusPrepared, model.StatusExecuting, model.StatusComplete, model.StatusSkipped)
	if !ok {
		return
	}
	reopened := enc.Status.Done()
	if enc.Status.Canonical() != model.StatusExecuting {
		now := time.Now().UTC()
		if reopened {
			// Marked alive now, not deleted: a late report from the last fight stays stale.
			for key := range enc.Kills {
				enc.MarkKill(key, model.Kill{At: now, Source: model.KillSourceEB})
			}
			in = combatBody(enc, scopeOf(r))
		}
		// The old fight's receipt goes: its put-back mustn't undo this one.
		enc.Status, enc.CompletedAt, enc.CombatPush, enc.UpdatedAt = model.StatusExecuting, nil, nil, now
		if err := h.cfg.Store.Put(r.Context(), scopeOf(r).Scope, enc); err != nil {
			writeSaveError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, roomAnswer{Input: in, Status: model.StatusExecuting, Reopened: reopened})
}

var errTouched = errors.New("touched")

// putBack undoes a pull whose creatures were all taken out of the fight unhurt
// (z0t85): the room goes back to prepared. lets-roll judges "unhurt"; EB refuses
// (409) once a creature is down, the room is closed out, or the body's encounter
// isn't its receipt's. lets-roll reuses its encounter for a room pulled again, so
// the id doesn't tell two fights of one room apart. Already prepared is a 204.
func (h *handler) putBack(w http.ResponseWriter, r *http.Request) {
	id, ok := lrEncounterID(w, r)
	if !ok {
		return
	}
	enc, ok := h.loadEncounter(w, r)
	if !ok {
		return
	}
	err := h.cfg.Store.EditProgress(r.Context(), scopeOf(r).Run, enc.ID, func(p *model.Progress) error {
		if p.Status.Canonical() == model.StatusPrepared {
			return nil
		}
		if p.Status.Canonical() != model.StatusExecuting || p.CombatPush == nil || p.CombatPush.LetsRollEncounterID != id {
			return errTouched
		}
		for _, k := range p.Kills {
			if k.Killed {
				return errTouched
			}
		}
		p.Status, p.CombatPush, p.UpdatedAt = model.StatusPrepared, nil, time.Now().UTC()
		return nil
	})
	switch {
	case errors.Is(err, errTouched), errors.Is(err, store.ErrConflict):
		writeJSON(w, http.StatusConflict, errBody("only an untouched room, still in play as that encounter, can be put back"))
	case err != nil && !errors.Is(err, store.ErrNotFound): // not found: never played
		writeSaveError(w, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// lrEncounterID reads the body's lets-roll encounter id, or answers 400.
func lrEncounterID(w http.ResponseWriter, r *http.Request) (int, bool) {
	var in struct {
		LetsRollEncounterID int `json:"lets_roll_encounter_id"`
	}
	if !decodeBody(w, r, &in) {
		return 0, false
	}
	if in.LetsRollEncounterID < 1 {
		writeJSON(w, http.StatusBadRequest, errBody("lets_roll_encounter_id is required"))
		return 0, false
	}
	return in.LetsRollEncounterID, true
}

// pullReceipt records which lets-roll encounter a pull became, as a push's
// receipt. It never moves state, and only an executing encounter takes one.
func (h *handler) pullReceipt(w http.ResponseWriter, r *http.Request) {
	id, ok := lrEncounterID(w, r)
	if !ok {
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
	enc.CombatPush = &model.CombatPush{At: now, LetsRollEncounterID: id}
	enc.UpdatedAt = now
	if err := h.cfg.Store.Put(r.Context(), scopeOf(r).Scope, enc); err != nil {
		writeSaveError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
