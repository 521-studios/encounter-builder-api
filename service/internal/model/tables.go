package model

import (
	"fmt"
	"slices"
	"strings"
)

// Rollable tables (gql1.5; 521-architect, encounter-lifecycle-bridge.md
// "Rollable tables"): a `table` content row holds a die and its printed rows. A
// run records rolls (Progress Rolled); each roll of a row with a monster or
// treasure becomes a synthetic content item inside Active(), so the push, the
// pull, kills and the release see rolled results with no per-reader code.

// Table is the payload of a `table` content row.
type Table struct {
	Name string     `json:"name"`
	Die  string     `json:"die"` // as printed: d4, d20, 2d6, d%
	Rows []TableRow `json:"rows"`
}

// TableRow is one printed row: the results Min..Max roll it. Monster or
// Treasure is set when a roll places a creature or releases loot.
type TableRow struct {
	Min      int           `json:"min"`
	Max      int           `json:"max"`
	Text     string        `json:"text,omitempty"`
	Monster  *MonsterEntry `json:"monster,omitempty"`
	Treasure *TreasureLine `json:"treasure,omitempty"`
}

// Roll is one roll on a table: Value is what the die showed (a marked roll stores
// its row's min), so editing other rows never retargets it. ID is client-minted, so
// two rolls of one row are two results.
type Roll struct {
	ID    string `json:"id"`
	Value int    `json:"value"`
	// Outcomes are the close-out choices for what the roll releases (6jz2), keyed by
	// line: RollLoot, or a rolled creature's gear (rolledGearKey). Undoing the roll drops them.
	Outcomes map[string]Outcome `json:"outcomes,omitempty"`
}

// RollLoot keys the outcome of a rolled treasure row.
const RollLoot = "loot"

// rolledGearKey names loadout item j of rolled creature n (1-based).
// ponytail: positional, so reordering a table creature's loadout after close-out
// moves its outcomes (as RollLoot follows the roll if its row's range changes); give
// rows and loadout items ids if that ever happens to someone.
func rolledGearKey(n, j int) string { return fmt.Sprintf("gear%d.%d", n, j) }

// RollSep joins a table row id and a roll id into the rolled item's id. Not ':',
// which kill keys and from_creature split on.
const RollSep = "/"

func validateTablePayload(t *Table, at string) error {
	for i := range t.Rows {
		r := &t.Rows[i]
		rat := fmt.Sprintf("%s.table.rows[%d]", at, i)
		// Ranges are stored as typed (EB never refuses a GM's table): a roll takes the
		// first row that covers it, and a backwards row covers nothing. The SPA warns.
		if r.Monster != nil && r.Treasure != nil {
			return fmt.Errorf("%s: a row places a monster or releases treasure, not both", rat)
		}
		if r.Monster != nil {
			r.Monster.Complexity = "" // a hazard row's field
			if err := validateMonsterPayload(r.Monster, true, rat); err != nil {
				return err
			}
		}
		if r.Treasure != nil {
			if r.Treasure.FromCreature != "" {
				return fmt.Errorf("%s: a table's treasure takes no from_creature", rat)
			}
			if err := validateTreasurePayload(r.Treasure, rat); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateRolls checks every roll names a table row and a unique id, and that no
// rolled item's id is already a content row's. A value no row covers is kept: the
// GM rolled it, and readers skip it.
func (e Encounter) validateRolls() error {
	tables := e.tables()
	ids := map[string]bool{}
	for _, c := range e.Content {
		ids[c.ID] = true
	}
	for tid, rolls := range e.Rolled {
		if _, ok := tables[tid]; !ok {
			return fmt.Errorf("rolled: no table row %q", tid)
		}
		seen := map[string]bool{}
		for _, r := range rolls {
			if r.ID == "" || seen[r.ID] || strings.Contains(r.ID, RollSep) || ids[tid+RollSep+r.ID] {
				return fmt.Errorf("rolled[%q]: each roll needs a unique id without %q", tid, RollSep)
			}
			seen[r.ID] = true
			for k, o := range r.Outcomes {
				if err := o.validate(); err != nil {
					return fmt.Errorf("rolled[%q]: outcomes[%q]: %w", tid, k, err)
				}
			}
		}
	}
	return nil
}

// pruneRolls drops the rolls whose table the author has since deleted, when the
// save only carries them back.
func (e *Encounter) pruneRolls(prev Encounter) {
	if len(e.Rolled) == 0 {
		return
	}
	tables := e.tables()
	out := map[string][]Roll{}
	for tid, rolls := range e.Rolled {
		_, ok := tables[tid]
		kept := slices.DeleteFunc(slices.Clone(rolls), func(r Roll) bool {
			return !ok && slices.ContainsFunc(prev.Rolled[tid], func(p Roll) bool { return p.ID == r.ID })
		})
		if len(kept) > 0 {
			out[tid] = kept
		}
	}
	e.Rolled = out
	if len(out) == 0 {
		e.Rolled = nil
	}
}

// rowOf is the index of the first row whose range holds v, or -1.
func (t *Table) rowOf(v int) int {
	for i, r := range t.Rows {
		if v >= r.Min && v <= r.Max {
			return i
		}
	}
	return -1
}

func (e Encounter) tables() map[string]*Table {
	m := map[string]*Table{}
	for _, c := range e.Content {
		if c.Type == ContentTable && c.Table != nil {
			m[c.ID] = c.Table
		}
	}
	return m
}

// WithRolls adds, after each table row, an item per roll of a printed row that
// places a monster or releases treasure. It inherits the table's only_in and
// if_resolved. For reading only; never store it. Idempotent.
func (e Encounter) WithRolls() Encounter {
	if len(e.Rolled) == 0 {
		return e
	}
	taken := map[string]bool{}
	for _, c := range e.Content {
		taken[c.ID] = true
	}
	out := e
	out.Content = make([]ContentItem, 0, len(e.Content))
	var gear []ContentItem
	for _, c := range e.Content {
		out.Content = append(out.Content, c)
		if c.Type != ContentTable || c.Table == nil {
			continue
		}
		for _, r := range e.Rolled[c.ID] {
			// No row covers it, or a later module save gave its id to an authored row: skip.
			i := c.Table.rowOf(r.Value)
			if i < 0 || taken[c.ID+RollSep+r.ID] {
				continue
			}
			row := c.Table.Rows[i]
			item := ContentItem{ID: c.ID + RollSep + r.ID, OnlyIn: c.OnlyIn, IfResolved: c.IfResolved, Source: c.Source}
			switch {
			case row.Monster != nil:
				m := *row.Monster
				item.Type, item.Monster = ContentMonster, &m
			case row.Treasure != nil:
				t := *row.Treasure
				t.LineID = item.ID
				t.play(r.Outcomes[RollLoot])
				item.Type, item.Treasure = ContentTreasure, &t
			default:
				continue
			}
			out.Content = append(out.Content, item)
			if item.Monster != nil {
				gear = append(gear, rolledGear(item, r.Outcomes, taken)...)
			}
		}
	}
	// Like AddGearLines' lines, gear goes before the first pool header (the default
	// pool), so a pool not found at close-out can't drop a killed creature's gear.
	at := slices.IndexFunc(out.Content, func(c ContentItem) bool { return c.Type == ContentPool })
	if at < 0 {
		at = len(out.Content)
	}
	out.Content = slices.Insert(out.Content, at, gear...)
	return out
}

// rolledGear (o2ec): a rolled creature's loadout as gear lines, one per carrying
// creature, as AddGearLines makes for an authored one (WithRolls places them). Derived on read like the roll
// itself, so undoing the roll drops them. They follow the creature's if_resolved
// (variants follow the carrier already).
func rolledGear(item ContentItem, outcomes map[string]Outcome, taken map[string]bool) []ContentItem {
	var out []ContentItem
	for n := 1; n <= max(1, item.Monster.Count); n++ {
		for j, li := range item.Monster.Loadout {
			key := rolledGearKey(n, j)
			id := item.ID + RollSep + key
			if li.Ref.isEmpty() || li.Qty < 1 || taken[id] {
				continue
			}
			t := &TreasureLine{
				LineID: id, Ref: li.Ref, Qty: li.Qty, Variant: li.Variant, FromCreature: MonsterKey(item.ID, n), SaleClass: SaleNormal,
			}
			t.play(outcomes[key])
			out = append(out, ContentItem{ID: id, Type: ContentTreasure, IfResolved: item.IfResolved, Source: item.Source, Treasure: t})
		}
	}
	return out
}
