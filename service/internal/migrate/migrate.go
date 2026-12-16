// Package migrate copies CAMPAIGN#<game_id> partitions into the module/run layout
// (oxgu.1, docs/plans/oxgu1-module-run-split.md) and, for rollback, back again.
//
// Both directions are idempotent and non-destructive: nothing is deleted, and an
// item is written only when the target is missing or older (updated_at), so a rerun
// after the switch deploy picks up writes made on the old code without clobbering
// newer ones.
package migrate

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/521studios/encounter-builder-api/internal/store"
)

// Game is one lets-roll game: its id, its GM's sub (the lets-roll user id) and name.
type Game struct {
	ID    string
	GMSub string
	Name  string
}

// Report counts what one game's migration wrote (or, dry, would write).
type Report struct {
	Game                 string
	ModuleID, RunID      string
	Encounters, Progress int
	Chapters, Settings   int
	Created              bool     // module/run created this time
	ModuleOnly           []string // module items with no CAMPAIGN# counterpart
	Notes                []string
}

func (r Report) String() string {
	s := fmt.Sprintf("game %s → module %s run %s: encounters %d, progress %d, chapters %d, settings %d",
		r.Game, r.ModuleID, r.RunID, r.Encounters, r.Progress, r.Chapters, r.Settings)
	if r.Created {
		s += " (new module+run)"
	}
	if len(r.ModuleOnly) > 0 {
		s += fmt.Sprintf("\n  module-only (not in CAMPAIGN#, no action taken): %d", len(r.ModuleOnly))
		for _, m := range r.ModuleOnly {
			s += "\n    " + m
		}
	}
	for _, n := range r.Notes {
		s += "\n  note: " + n
	}
	return s
}

// IDs is store.DerivedIDs: the module and run a game's campaign migrates into.
func IDs(gameID string) (moduleID, runID string) { return store.DerivedIDs(gameID) }

func newer(src, dst time.Time) bool { return src.After(dst) }

// Forward copies one game's CAMPAIGN# items into its module and run. write=false
// only counts.
//
// Once a game has a DEFAULT run its API serves from the module/run layout, and a
// forward write would bring back, from the frozen CAMPAIGN# items, anything deleted
// through the app since. So writing to such a game needs force: only for the
// planned rerun right after the switch deploys.
func Forward(ctx context.Context, st *store.Store, g Game, write, force bool) (Report, error) {
	rep := Report{Game: g.ID}
	moduleID, runID := IDs(g.ID)
	if def, err := st.DefaultRun(ctx, g.ID); err == nil {
		if write && !force {
			return rep, fmt.Errorf("game %s is already migrated (run %s); a forward write would restore deleted encounters. Use -pointers, or -force for the rerun right after the switch", g.ID, def)
		}
		run, err := st.GetRun(ctx, def)
		if err != nil {
			return rep, fmt.Errorf("default run %s: %w", def, err)
		}
		runID, moduleID = run.ID, run.ModuleID
	} else if !errors.Is(err, store.ErrNotFound) {
		return rep, err
	}
	rep.ModuleID, rep.RunID = moduleID, runID

	now := time.Now().UTC()
	if _, err := st.GetModule(ctx, moduleID); errors.Is(err, store.ErrNotFound) {
		rep.Created = true
		if write {
			if err := st.PutModule(ctx, model.Module{ID: moduleID, OwnerSub: g.GMSub, Name: g.Name, CreatedAt: now, UpdatedAt: now}); err != nil {
				return rep, err
			}
		}
	} else if err != nil {
		return rep, err
	}
	if _, err := st.GetRun(ctx, runID); errors.Is(err, store.ErrNotFound) {
		rep.Created = true
		if write {
			// party_id = game id until party-treasure re-keys (oxgu.3 / 32oq.1).
			if err := st.PutRun(ctx, model.Run{ID: runID, ModuleID: moduleID, GMSub: g.GMSub, Name: g.Name,
				LetsRollGameID: g.ID, PartyID: g.ID, CreatedAt: now, UpdatedAt: now}); err != nil {
				return rep, err
			}
		}
	} else if err != nil {
		return rep, err
	}
	if write {
		if got, err := st.SetDefaultRun(ctx, g.ID, runID); err != nil {
			return rep, err
		} else if got != runID {
			return rep, fmt.Errorf("game %s already defaults to run %s", g.ID, got)
		}
	}

	encs, err := st.List(ctx, g.ID)
	if err != nil {
		return rep, err
	}
	inCampaign := map[string]bool{}
	for _, e := range encs {
		inCampaign[e.ID] = true
		a, p := model.SplitEncounter(e)
		a.CampaignID = moduleID
		cur, err := st.GetModuleEncounter(ctx, moduleID, e.ID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && newer(a.UpdatedAt, cur.UpdatedAt)) {
			rep.Encounters++
			if write {
				if err := st.PutModuleEncounter(ctx, moduleID, a); err != nil {
					return rep, err
				}
			}
		} else if err != nil {
			return rep, err
		}
		curP, err := st.GetProgress(ctx, runID, e.ID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && newer(p.UpdatedAt, curP.UpdatedAt)) {
			rep.Progress++
			if write {
				if err := st.PutProgress(ctx, runID, p); errors.Is(err, store.ErrReleased) {
					rep.Notes = append(rep.Notes, "encounter "+e.ID+": run copy is released; kept it")
				} else if err != nil {
					return rep, err
				}
			}
		} else if err != nil {
			return rep, err
		}
	}

	// The copy never deletes, so an item deleted from CAMPAIGN# after an earlier pass
	// survives in the module. List those (no action) so someone can delete them by hand;
	// after the switch, a GM's new items show here too.
	modEncs, err := st.ListModuleEncounters(ctx, moduleID)
	if err != nil {
		return rep, err
	}
	for _, a := range modEncs {
		if !inCampaign[a.ID] {
			rep.ModuleOnly = append(rep.ModuleOnly, "encounter "+a.ID+" ("+a.Name+")")
		}
	}

	chs, err := st.ListChapters(ctx, g.ID)
	if err != nil {
		return rep, err
	}
	have, err := st.ListModuleChapters(ctx, moduleID)
	if err != nil {
		return rep, err
	}
	at := map[string]time.Time{}
	for _, c := range have {
		at[c.ID] = c.UpdatedAt
	}
	chIn := map[string]bool{}
	for _, c := range chs {
		chIn[c.ID] = true
	}
	for _, c := range have {
		if !chIn[c.ID] {
			rep.ModuleOnly = append(rep.ModuleOnly, "chapter "+c.ID+" ("+c.Name+")")
		}
	}
	for _, c := range chs {
		if t, ok := at[c.ID]; ok && !newer(c.UpdatedAt, t) {
			continue
		}
		rep.Chapters++
		c.CampaignID = moduleID
		if write {
			if err := st.PutModuleChapter(ctx, moduleID, c); err != nil {
				return rep, err
			}
		}
	}

	cs, err := st.GetSettings(ctx, g.ID)
	if errors.Is(err, store.ErrNotFound) {
		return rep, nil
	} else if err != nil {
		return rep, err
	}
	cur, err := st.GetModuleSettings(ctx, moduleID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && newer(stamp(cs.UpdatedAt), stamp(cur.UpdatedAt))) {
		rep.Settings++
		cs.CampaignID = moduleID
		if write {
			if err := st.PutModuleSettings(ctx, moduleID, cs); err != nil {
				return rep, err
			}
		}
	} else if err != nil {
		return rep, err
	}
	return rep, nil
}

func stamp(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

// Reverse copies a game's default run (merged with its module) back into
// CAMPAIGN#<game_id>, newest-wins: the rollback path after the switch.
// ponytail: an encounter or chapter deleted from the module after the switch stays
// in CAMPAIGN#; delete it by hand if a rollback ever needs that.
func Reverse(ctx context.Context, st *store.Store, gameID string, write bool) (Report, error) {
	rep := Report{Game: gameID}
	runID, err := st.DefaultRun(ctx, gameID)
	if errors.Is(err, store.ErrNotFound) {
		rep.Notes = append(rep.Notes, "no default run; nothing to reverse")
		return rep, nil
	} else if err != nil {
		return rep, err
	}
	run, err := st.GetRun(ctx, runID)
	if err != nil {
		return rep, err
	}
	rep.ModuleID, rep.RunID = run.ModuleID, run.ID

	encs, err := st.ListModuleEncounters(ctx, run.ModuleID)
	if err != nil {
		return rep, err
	}
	progress, err := st.ListProgress(ctx, run.ID)
	if err != nil {
		return rep, err
	}
	byID := map[string]model.Progress{}
	for _, p := range progress {
		byID[p.EncounterID] = p
	}
	for _, a := range encs {
		p, ok := byID[a.ID]
		if !ok {
			p = model.Progress{EncounterID: a.ID, Status: model.StatusPrepared}
		}
		e := model.MergeEncounter(a, p)
		e.CampaignID = gameID
		cur, err := st.Get(ctx, gameID, a.ID)
		if err == nil && !newer(e.UpdatedAt, cur.UpdatedAt) {
			continue
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			return rep, err
		}
		rep.Encounters++
		if write {
			if err := st.Put(ctx, e); errors.Is(err, store.ErrReleased) {
				rep.Notes = append(rep.Notes, "encounter "+a.ID+": campaign copy is released; kept it")
			} else if err != nil {
				return rep, err
			}
		}
	}

	chs, err := st.ListModuleChapters(ctx, run.ModuleID)
	if err != nil {
		return rep, err
	}
	for _, c := range chs {
		cur, err := st.GetChapter(ctx, gameID, c.ID)
		if err == nil && !newer(c.UpdatedAt, cur.UpdatedAt) {
			continue
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			return rep, err
		}
		rep.Chapters++
		c.CampaignID = gameID
		if write {
			if err := st.PutChapter(ctx, c); err != nil {
				return rep, err
			}
		}
	}

	cs, err := st.GetModuleSettings(ctx, run.ModuleID)
	if errors.Is(err, store.ErrNotFound) {
		return rep, nil
	} else if err != nil {
		return rep, err
	}
	cur, err := st.GetSettings(ctx, gameID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && newer(stamp(cs.UpdatedAt), stamp(cur.UpdatedAt))) {
		rep.Settings++
		cs.CampaignID = gameID
		if write {
			if err := st.PutSettings(ctx, cs); err != nil {
				return rep, err
			}
		}
	} else if err != nil {
		return rep, err
	}
	return rep, nil
}

// Pointers re-puts a game's default run so the pointers PutRun writes now exist
// for runs written before them (MODULE#<mid>/RUN#<rid>, oxgu.1 PR C). It touches
// nothing else. Unlike Forward it is safe after the switch: Forward would copy
// back anything deleted through the app since, from the frozen CAMPAIGN# items.
func Pointers(ctx context.Context, st *store.Store, gameID string, write bool) (string, error) {
	runID, err := st.DefaultRun(ctx, gameID)
	if errors.Is(err, store.ErrNotFound) {
		return "game " + gameID + ": no default run", nil
	} else if err != nil {
		return "", err
	}
	run, err := st.GetRun(ctx, runID)
	if err != nil {
		return "", err
	}
	if write {
		if err := st.PutRun(ctx, run); err != nil {
			return "", err
		}
	}
	return "game " + gameID + ": run " + run.ID + " of module " + run.ModuleID + " re-put", nil
}
