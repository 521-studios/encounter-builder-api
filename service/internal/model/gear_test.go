package model

import (
	"fmt"
	"testing"
)

func gearEnc(count int, loadout ...LoadoutItem) Encounter {
	return Encounter{Content: []ContentItem{
		{ID: "m", Type: ContentMonster, Monster: &MonsterEntry{Ref: ContentRef{GameID: "Monsters:1"}, Count: count, Loadout: loadout}},
		{ID: "p", Type: ContentPool, Pool: &PoolHeader{Name: "Chest"}},
	}}
}

func gearLines(e Encounter) (out []string) {
	for _, c := range e.Content {
		if c.Treasure != nil {
			out = append(out, fmt.Sprintf("%s %s x%d", c.Treasure.FromCreature, c.Treasure.Ref.GameID, c.Treasure.Qty))
		}
	}
	return out
}

func TestAddGearLines(t *testing.T) {
	n := 0
	id := func() string { n++; return fmt.Sprint("g", n) }
	sword := LoadoutItem{Ref: ContentRef{GameID: "Weapons:1"}, Qty: 1}
	arrows := LoadoutItem{Ref: ContentRef{GameID: "Weapons:2"}, Qty: 20}

	// A new encounter: one line per creature per item, in the default pool (before the first header).
	e := gearEnc(2, sword)
	if !AddGearLines(&Encounter{}, &e, id) {
		t.Fatal("added nothing")
	}
	if got := fmt.Sprint(gearLines(e)); got != "[m:1 Weapons:1 x1 m:2 Weapons:1 x1]" {
		t.Fatalf("lines = %s", got)
	}
	if e.Content[len(e.Content)-1].Type != ContentPool || e.Content[1].Treasure.LineID != e.Content[1].ID {
		t.Fatalf("placement/ids: %+v", e.Content)
	}

	// Saving again with nothing changed adds nothing; neither does a GM-deleted line come back.
	prev := e
	e.Content = append([]ContentItem{e.Content[0]}, e.Content[2:]...) // GM deletes m:1's sword
	if AddGearLines(&prev, &e, id) {
		t.Fatalf("re-added: %v", gearLines(e))
	}

	// A grown count and a new loadout item add only what's new.
	prev = e
	next := e
	next.Content = append([]ContentItem(nil), e.Content...)
	m := *next.Content[0].Monster
	m.Count, m.Loadout = 3, []LoadoutItem{sword, arrows}
	next.Content[0].Monster = &m
	AddGearLines(&prev, &next, id)
	want := "[m:2 Weapons:1 x1 m:1 Weapons:2 x20 m:2 Weapons:2 x20 m:3 Weapons:1 x1 m:3 Weapons:2 x20]"
	if got := fmt.Sprint(gearLines(next)); got != want {
		t.Fatalf("lines = %s\nwant    %s", got, want)
	}
}
