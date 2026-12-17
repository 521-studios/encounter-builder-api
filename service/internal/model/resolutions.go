package model

import (
	"fmt"
	"slices"
)

// Alternative resolutions (n4ol; 521-architect, encounter-lifecycle-bridge.md
// "Alternative resolutions"): an outcome is a `resolution` content row; a reward
// row's IfResolved names the outcomes it's earned under (XP is an ordinary
// xp_award row so tagged). The GM ticks any number at close-out (Progress
// Resolutions); none ticked = it was fought. "Defeated" is a row like any other.

// Resolution is the payload of a `resolution` content row.
type Resolution struct {
	Name string `json:"name"`
	Note string `json:"note,omitempty"`
	// ReplacesCombatXP: when ticked, the encounter's combat XP isn't awarded.
	ReplacesCombatXP bool `json:"replaces_combat_xp,omitempty"`
}

// rewardTypes are the rows IfResolved may sit on.
var rewardTypes = map[ContentType]bool{ContentTreasure: true, ContentCoin: true, ContentXPAward: true, ContentReward: true}

// ValidateTags checks the variant tags (gql1.4) and the resolution tags and ticks.
func (e Encounter) ValidateTags() error {
	if err := e.ValidateVariants(); err != nil {
		return err
	}
	res := map[string]bool{}
	for _, c := range e.Content {
		if c.Type == ContentResolution {
			res[c.ID] = true
		}
	}
	for i, c := range e.Content {
		if len(c.IfResolved) > 0 && !rewardTypes[c.Type] {
			return fmt.Errorf("content[%d]: only treasure, coin, xp_award and reward rows take if_resolved", i)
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
	if len(e.Resolutions) == 0 {
		return
	}
	res := map[string]bool{}
	for _, c := range e.Content {
		if c.Type == ContentResolution {
			res[c.ID] = true
		}
	}
	e.Resolutions = slices.DeleteFunc(slices.Clone(e.Resolutions), func(id string) bool {
		return !res[id] && slices.Contains(prev.Resolutions, id)
	})
}

// resolved drops the reward rows not earned under the ticked resolutions.
func (e Encounter) resolved() Encounter {
	out := e
	out.Content = nil
	for _, c := range e.Content {
		if len(c.IfResolved) == 0 || slices.ContainsFunc(c.IfResolved, func(id string) bool { return slices.Contains(e.Resolutions, id) }) {
			out.Content = append(out.Content, c)
		}
	}
	return out
}
