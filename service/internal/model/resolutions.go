package model

import (
	"fmt"
	"slices"
)

// Alternative resolutions (n4ol; 521-architect, encounter-lifecycle-bridge.md
// "Alternative resolutions"): an outcome is a `resolution` content row; a reward
// row's IfResolved names the outcomes it's earned under (XP is an ordinary
// xp_award row so tagged). The GM ticks any number at close-out (Progress
// Resolutions). The fight is the built-in outcome Fought (no row; architect #48):
// none ticked means [fought], so a reward tagged fought is earned by default.

// Resolution is the payload of a `resolution` content row.
type Resolution struct {
	Name string `json:"name"`
	Note string `json:"note,omitempty"`
	// ReplacesCombatXP: when ticked, the encounter's combat XP isn't awarded.
	ReplacesCombatXP bool `json:"replaces_combat_xp,omitempty"`
}

// Fought is the built-in resolution id for the fight; no content row may take it.
const Fought = "fought"

// rewardTypes are the rows IfResolved may sit on.
// A table's tags pass to its rolled items (gql1.5).
var rewardTypes = map[ContentType]bool{ContentTreasure: true, ContentCoin: true, ContentXPAward: true, ContentReward: true, ContentTable: true}

// ValidateTags checks the variant tags (gql1.4) and the resolution tags and ticks.
func (e Encounter) ValidateTags() error {
	if err := e.ValidateVariants(); err != nil {
		return err
	}
	res, clues := e.rowIDs(ContentResolution), e.rowIDs(ContentClue)
	res[Fought] = true
	for i, c := range e.Content {
		if c.ID == Fought {
			return fmt.Errorf("content[%d]: id %q is reserved for the fight", i, Fought)
		}
	}
	if err := e.validateRolls(); err != nil {
		return err
	}
	if err := e.validatePoints(); err != nil {
		return err
	}
	for _, id := range e.Found {
		if !clues[id] {
			return fmt.Errorf("found: no clue row %q", id)
		}
	}
	for i, c := range e.Content {
		if len(c.IfResolved) > 0 && !rewardTypes[c.Type] {
			return fmt.Errorf("content[%d]: only treasure, coin, xp_award, reward and table rows take if_resolved", i)
		}
		for _, id := range c.IfResolved {
			if !res[id] {
				return fmt.Errorf("content[%d].if_resolved: no resolution row %q", i, id)
			}
		}
	}
	for _, id := range e.Resolutions {
		if !res[id] {
			return fmt.Errorf("resolutions: no resolution row %q", id)
		}
	}
	if e.Variant != "" && e.ActiveVariant() != e.Variant {
		return fmt.Errorf("variant: no variant %q on this encounter", e.Variant)
	}
	return nil
}

// PruneStalePicks drops a run's picks whose variant or resolution row the author
// has since deleted, when the save only carries them back (prev had them too).
// A new pick of something missing is left for ValidateTags to refuse.
func (e *Encounter) PruneStalePicks(prev Encounter) {
	if e.Variant != "" && e.Variant == prev.Variant && e.ActiveVariant() != e.Variant {
		e.Variant = ""
	}
	res := e.rowIDs(ContentResolution)
	res[Fought] = true // never pruned
	e.Resolutions = prune(e.Resolutions, prev.Resolutions, res)
	e.Found = prune(e.Found, prev.Found, e.rowIDs(ContentClue))
	e.pruneRolls(prev)
	e.prunePoints(prev)
}

// prune drops the picks whose row is gone and that the save only carried back.
func prune(picks, prev []string, rows map[string]bool) []string {
	if len(picks) == 0 {
		return picks
	}
	return slices.DeleteFunc(slices.Clone(picks), func(id string) bool { return !rows[id] && slices.Contains(prev, id) })
}

// rowIDs is the set of e's content row ids of type t.
func (e Encounter) rowIDs(t ContentType) map[string]bool {
	ids := map[string]bool{}
	for _, c := range e.Content {
		if c.Type == t {
			ids[c.ID] = true
		}
	}
	return ids
}

// resolved drops the reward rows not earned under the ticked resolutions.
func (e Encounter) resolved() Encounter {
	ticks := e.Resolutions
	if len(ticks) == 0 {
		ticks = []string{Fought}
	}
	out := e
	out.Content = nil
	for _, c := range e.Content {
		if len(c.IfResolved) == 0 || slices.ContainsFunc(c.IfResolved, func(id string) bool { return slices.Contains(ticks, id) }) {
			out.Content = append(out.Content, c)
		}
	}
	return out
}
