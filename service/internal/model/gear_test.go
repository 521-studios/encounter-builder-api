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

// ambyr: a creature that prints the same item twice has two equal rows, each its own line.
func TestAddGearLinesIdenticalRows(t *testing.T) {
	n := 0
	id := func() string { n++; return fmt.Sprint("g", n) }
	dagger := LoadoutItem{Ref: ContentRef{GameID: "dagger"}, Qty: 1}
	line := func(id string) ContentItem {
		return ContentItem{ID: id, Type: ContentTreasure, Treasure: &TreasureLine{LineID: id, Ref: dagger.Ref, Qty: 1, FromCreature: "m:1"}}
	}
	for name, c := range map[string]struct {
		before, after int // dagger rows in the saved and the incoming loadout
		lines         int // dagger lines the incoming encounter already has
		want          int // lines after the save
	}{
		"new":                         {0, 2, 0, 2},
		"unchanged":                   {2, 2, 2, 2},
		"one line deleted":            {2, 2, 1, 1},
		"second row added":            {1, 2, 1, 2},
		"added after a deletion":      {1, 2, 0, 1},
		"client sent one line itself": {0, 2, 1, 2},
		"client sent both lines":      {0, 2, 2, 2},
		"row removed, lines are kept": {2, 1, 2, 2},
	} {
		rows := func(n int) (out []LoadoutItem) {
			for range n {
				out = append(out, dagger)
			}
			return out
		}
		prev, next := gearEnc(1, rows(c.before)...), gearEnc(1, rows(c.after)...)
		for i := range c.lines {
			next.Content = append(next.Content, line(fmt.Sprint("have", i)))
		}
		added := AddGearLines(&prev, &next, id)
		if got := len(gearLines(next)); got != c.want || added != (c.want > c.lines) {
			t.Errorf("%s: %d lines (added %v), want %d", name, got, added, c.want)
		}
	}
}

// ambyr: a temporary item never becomes treasure; clearing the mark makes it an ordinary row.
func TestAddGearLinesTemporary(t *testing.T) {
	id := func() string { return "g" }
	bow := LoadoutItem{Ref: ContentRef{GameID: "bow"}, Qty: 1, Temporary: true}
	e := gearEnc(1, bow)
	if AddGearLines(&Encounter{}, &e, id) {
		t.Fatalf("a temporary item became treasure: %v", gearLines(e))
	}
	bow.Temporary = false
	kept := gearEnc(1, bow)
	if !AddGearLines(&e, &kept, id) || fmt.Sprint(gearLines(kept)) != "[m:1 bow x1]" {
		t.Fatalf("lines = %v", gearLines(kept))
	}
	// A temporary row beside an equal permanent one isn't counted with it.
	both := gearEnc(1, LoadoutItem{Ref: bow.Ref, Qty: 1, Temporary: true}, bow)
	both.Content = append(both.Content, kept.Content[1])
	if AddGearLines(&kept, &both, id) {
		t.Fatalf("the temporary row counted: %v", gearLines(both))
	}
}
