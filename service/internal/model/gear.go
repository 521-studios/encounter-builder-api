package model

import "encoding/json"

// gql1.8 (contract: 521-architect encounter-lifecycle-bridge.md, "Creature gear in
// the package"): a creature's loadout reaches the outbound treasure as treasure
// lines, one per carrying creature, with from_creature set. The save adds them for
// what changed only (a loadout item added, a count grown), so a line the GM deleted
// stays deleted; after that the lines are the GM's.

type gearKey struct{ creature, ref, variant string }

func refKey(r ContentRef) string {
	b, _ := json.Marshal(r)
	return string(b)
}

// carried lists every (creature, item) pair e's monster loadouts imply.
func carried(e Encounter) map[gearKey]LoadoutItem {
	out := map[gearKey]LoadoutItem{}
	for _, c := range e.Content {
		if c.Type != ContentMonster || c.Monster == nil {
			continue
		}
		for _, li := range c.Monster.Loadout {
			if li.Ref.isEmpty() || li.Qty < 1 {
				continue
			}
			for n := 1; n <= max(1, c.Monster.Count); n++ {
				out[gearKey{MonsterKey(c.ID, n), refKey(li.Ref), li.Variant}] = li
			}
		}
	}
	return out
}

// AddGearLines adds a treasure line to next for each (creature, item) its loadouts
// carry that prev's didn't, unless next already has that exact line. New lines go
// before the first pool header, i.e. into the default pool. newID mints ids. It
// reports whether it added any.
func AddGearLines(prev, next *Encounter, newID func() string) bool {
	had := carried(*prev)
	have := map[gearKey]bool{}
	firstPool := len(next.Content)
	for i, c := range next.Content {
		if c.Type == ContentPool && firstPool == len(next.Content) {
			firstPool = i
		}
		if c.Type == ContentTreasure && c.Treasure != nil && c.Treasure.FromCreature != "" {
			have[gearKey{c.Treasure.FromCreature, refKey(c.Treasure.Ref), c.Treasure.Variant}] = true
		}
	}
	var add []ContentItem
	// Walk next's content (not the map) so lines come out in creature order.
	for _, c := range next.Content {
		if c.Type != ContentMonster || c.Monster == nil {
			continue
		}
		for n := 1; n <= max(1, c.Monster.Count); n++ {
			for _, li := range c.Monster.Loadout {
				k := gearKey{MonsterKey(c.ID, n), refKey(li.Ref), li.Variant}
				if li.Ref.isEmpty() || li.Qty < 1 || have[k] {
					continue
				}
				if _, ok := had[k]; ok {
					continue
				}
				have[k] = true
				id := newID()
				add = append(add, ContentItem{ID: id, Type: ContentTreasure, Treasure: &TreasureLine{
					LineID: id, Ref: li.Ref, Qty: li.Qty, Variant: li.Variant, FromCreature: k.creature,
					// The default a client's save gets (validateTreasurePayload); without it
					// the line a client sends back reads as an authored change in a run.
					SaleClass: SaleNormal,
				}})
			}
		}
	}
	if len(add) == 0 {
		return false
	}
	next.Content = append(next.Content[:firstPool:firstPool], append(add, next.Content[firstPool:]...)...)
	return true
}
