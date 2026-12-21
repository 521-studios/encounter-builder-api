package model

import (
	"fmt"
	"slices"
	"strings"
)

// Encounter variants (gql1.4; 521-architect, encounter-lifecycle-bridge.md
// "Encounter variants"): one content list, filtered. A content item's OnlyIn
// names the variants it appears in (empty = all); a run picks one (Progress
// Variant, unset = the default). Gear (from_creature) follows its creature.

// VariantKind says what a variant scales for.
type VariantKind string

const (
	VariantSubtier   VariantKind = "subtier"
	VariantParty     VariantKind = "party"
	VariantCondition VariantKind = "condition"
)

// EncounterVariant is one printed scaling of an encounter, e.g. "Subtier 3-4".
type EncounterVariant struct {
	ID      string      `json:"id"`
	Name    string      `json:"name"`
	Kind    VariantKind `json:"kind"`
	Default bool        `json:"default,omitempty"`
}

// ValidateVariants checks an encounter's variants and every content item's
// only_in against them. Exactly one variant is the default when there are any.
func (e Encounter) ValidateVariants() error {
	ids := map[string]bool{}
	defaults := 0
	for i, v := range e.Variants {
		if v.ID == "" || strings.TrimSpace(v.Name) == "" {
			return fmt.Errorf("variants[%d] needs an id and a name", i)
		}
		if ids[v.ID] {
			return fmt.Errorf("variants[%d]: duplicate id %q", i, v.ID)
		}
		ids[v.ID] = true
		switch v.Kind {
		case VariantSubtier, VariantParty, VariantCondition:
		default:
			return fmt.Errorf("variants[%d].kind must be subtier, party or condition", i)
		}
		if v.Default {
			defaults++
		}
	}
	if len(e.Variants) > 0 && defaults != 1 {
		return fmt.Errorf("exactly one variant must be the default")
	}
	for i, c := range e.Content {
		if len(c.OnlyIn) > 0 && c.Treasure != nil && c.Treasure.FromCreature != "" {
			return fmt.Errorf("content[%d]: gear follows its creature's variants; it takes no only_in", i)
		}
		for _, id := range c.OnlyIn {
			if !ids[id] {
				return fmt.Errorf("content[%d].only_in: no variant %q", i, id)
			}
		}
	}
	return nil
}

// ActiveVariant is the variant a run plays: its pick if that still exists,
// else the default; "" when the encounter has no variants.
func (e Encounter) ActiveVariant() string {
	def := ""
	for _, v := range e.Variants {
		if v.ID == e.Variant {
			return v.ID
		}
		if v.Default {
			def = v.ID
		}
	}
	return def
}

// Active is the encounter as its active variant plays and its resolutions end
// it: its rolled results (gql1.5), that variant's content minus rewards not earned (n4ol), and kills only for
// its creatures (so an old variant's kill never releases gear). For reading
// (push, pull, release); never store it.
func (e Encounter) Active() Encounter { return e.WithRolls().inVariant().resolved() }

func (e Encounter) inVariant() Encounter {
	v := e.ActiveVariant()
	if v == "" {
		return e
	}
	in := func(c ContentItem) bool { return len(c.OnlyIn) == 0 || slices.Contains(c.OnlyIn, v) }
	byID := make(map[string]ContentItem, len(e.Content))
	for _, c := range e.Content {
		byID[c.ID] = c
	}
	out := e
	out.Content = nil
	for _, c := range e.Content {
		if c.Treasure != nil && c.Treasure.FromCreature != "" {
			// Gear is in when its carrier is; a dangling carrier keeps it.
			id := c.Treasure.FromCreature[:max(0, strings.LastIndex(c.Treasure.FromCreature, ":"))]
			if owner, ok := byID[id]; ok && !in(owner) {
				continue
			}
		} else if !in(c) {
			continue
		}
		out.Content = append(out.Content, c)
	}
	return out.withKills(e.Kills)
}

// withKills keeps only the kills of e's own creatures.
func (out Encounter) withKills(kills map[string]Kill) Encounter {
	out.Kills = nil
	for k, kill := range kills {
		if out.HasCreature(k) {
			if out.Kills == nil {
				out.Kills = map[string]Kill{}
			}
			out.Kills[k] = kill
		}
	}
	return out
}
