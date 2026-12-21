package model

import (
	"reflect"
	"slices"
	"testing"
)

func TestTables(t *testing.T) {
	gob := &MonsterEntry{Count: 2}
	gem := &TreasureLine{Qty: 1}
	table := func(rows ...TableRow) ContentItem {
		return ContentItem{ID: "t", Type: ContentTable, Table: &Table{Name: "Wind", Die: "d6", Rows: rows}}
	}

	for i, bad := range []TableRow{
		{Min: 3, Max: 2},
		{Min: 2, Max: 4}, // overlaps 1–2
		{Min: 3, Max: 3, Monster: gob, Treasure: gem},
		{Min: 3, Max: 3, Treasure: &TreasureLine{Qty: 1, FromCreature: "m:1"}},
		{Min: 3, Max: 3, Monster: &MonsterEntry{Count: -1}},
		{Min: 3, Max: 3, Treasure: &TreasureLine{Qty: 1, State: "melted"}},
	} {
		in := EncounterInput{Name: "x", Content: []ContentItem{table(TableRow{Min: 1, Max: 2}, bad)}}
		if in.Validate() == nil {
			t.Errorf("bad row %d passed", i)
		}
	}
	ok := EncounterInput{Name: "x", Content: []ContentItem{table(TableRow{Min: 1, Max: 2}, TableRow{Min: 5, Max: 6})}} // a gap is fine
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}

	e := Encounter{
		Variants: []EncounterVariant{{ID: "lo", Name: "Lo", Kind: VariantSubtier, Default: true}, {ID: "hi", Name: "Hi", Kind: VariantSubtier}},
		Content: []ContentItem{
			{ID: "p", Type: ContentPool, Pool: &PoolHeader{Name: "Cache"}},
			table(TableRow{Min: 1, Max: 2, Text: "gusts"}, TableRow{Min: 3, Max: 4, Monster: gob}, TableRow{Min: 5, Max: 6, Treasure: gem}),
			{ID: "after", Type: ContentCoin, Coin: &CoinDrop{}},
		},
		Rolled: map[string][]Roll{"t": {{ID: "a", Value: 3}, {ID: "b", Value: 4}, {ID: "c", Value: 5}, {ID: "d", Value: 2}}},
	}
	e.Content[1].Source = &Source{Name: "PZO9555", Page: 31}
	if err := e.ValidateTags(); err != nil {
		t.Fatal(err)
	}
	ids := func(e Encounter) (s []string) {
		for _, c := range e.Active().Content {
			s = append(s, c.ID)
		}
		return s
	}
	// Two rolls of one row are two creatures; a text-only roll adds nothing; rolled
	// loot lands right after its table, so it stays in the table's pool.
	want := []string{"p", "t", "t/a", "t/b", "t/c", "after"}
	if got := ids(e); !reflect.DeepEqual(got, want) {
		t.Fatalf("active = %v", got)
	}
	a := e.Active()
	if a.Content[4].Treasure.LineID != "t/c" || a.Content[4].Source == nil || !a.HasCreature("t/b:2") {
		t.Fatalf("rolled items: %+v", a.Content[2:5])
	}
	a.Content[2].Monster.Count = 9
	if gob.Count != 2 {
		t.Fatal("rolled item aliases the table's payload")
	}

	// A table's only_in and if_resolved pass to its rolls.
	e.Content[1].OnlyIn = []string{"hi"}
	if got := ids(e); !reflect.DeepEqual(got, []string{"p", "after"}) {
		t.Fatalf("lo variant = %v", got)
	}
	e.Content[1].OnlyIn = nil
	e.Content = append(e.Content, ContentItem{ID: "r", Type: ContentResolution, Resolution: &Resolution{Name: "talked"}})
	e.Content[1].IfResolved = []string{"r"}
	if err := e.ValidateTags(); err != nil {
		t.Fatal(err)
	}
	if got := ids(e); !reflect.DeepEqual(got, []string{"p", "after", "r"}) {
		t.Fatalf("unearned = %v", got)
	}
	e.Content[1].IfResolved = nil

	for i, bad := range []map[string][]Roll{
		{"nope": {{ID: "a"}}},
		{"t": {{ID: "a", Value: 7}}},
		{"t": {{ID: "a", Value: 1}, {ID: "a", Value: 2}}},
		{"t": {{Value: 1}}},
		{"t": {{ID: "a", Value: -1}}},
		{"t": {{ID: "a/b", Value: 1}}},
		{"p": {{ID: "a"}}},           // not a table
		{"t": {{ID: "x", Value: 1}}}, // t/x is an authored row's id
	} {
		b := e
		b.Content = append(slices.Clone(e.Content), ContentItem{ID: "t/x", Type: ContentCoin, Coin: &CoinDrop{}})
		b.Rolled = bad
		if b.ValidateTags() == nil {
			t.Errorf("bad rolls %d passed", i)
		}
	}

	// A value in a gap between rows is no roll.
	gap := Encounter{Content: []ContentItem{table(TableRow{Min: 1, Max: 2}, TableRow{Min: 5, Max: 6, Monster: gob})}, Rolled: map[string][]Roll{"t": {{ID: "g", Value: 3}}}}
	if gap.ValidateTags() == nil || len(gap.WithRolls().Content) != 1 {
		t.Fatal("a gap value rolled a row")
	}
	gap.Rolled["t"][0].Value = 5
	if gap.ValidateTags() != nil || len(gap.WithRolls().Content) != 2 {
		t.Fatal("5 didn't roll its row")
	}

	// Deleting a row above a roll leaves the roll on its own row (521-architect #55).
	shifted := e
	shifted.Content = slices.Clone(e.Content)
	tb := *e.Content[1].Table
	tb.Rows = tb.Rows[1:] // drop 1–2
	shifted.Content[1].Table = &tb
	if got := shifted.Active(); got.Content[2].Monster == nil || got.Content[4].Treasure == nil {
		t.Fatalf("rows shifted the rolls: %+v", got.Content)
	}

	// A run's stored roll of a row the module has since dropped adds nothing.
	stale := e
	stale.Rolled = map[string][]Roll{"t": {{ID: "s", Value: 9}, {ID: "n", Value: -1}, {ID: "x", Value: 3}}}
	stale.Content = append(slices.Clone(e.Content), ContentItem{ID: "t/x", Type: ContentCoin, Coin: &CoinDrop{}}) // added after the roll
	if got := ids(stale); !reflect.DeepEqual(got, []string{"p", "t", "after", "r", "t/x"}) {
		t.Fatalf("stale rolls = %v", got)
	}

	// A roll the author has since deleted is pruned when the save only carries it
	// back; a new roll of a missing row stays for ValidateTags to refuse.
	prev := Encounter{Rolled: map[string][]Roll{"t": {{ID: "a", Value: 2}}, "gone": {{ID: "x"}}}}
	now := Encounter{Content: []ContentItem{table(TableRow{Min: 1, Max: 1})}, Rolled: map[string][]Roll{"t": {{ID: "a", Value: 2}, {ID: "n", Value: 5}}, "gone": {{ID: "x"}}}}
	now.PruneStalePicks(prev)
	if !reflect.DeepEqual(now.Rolled, map[string][]Roll{"t": {{ID: "n", Value: 5}}}) {
		t.Fatalf("pruned = %v", now.Rolled)
	}

	// Rolls are play state: a module keeps none, a run's Progress all.
	au, p := SplitEncounter(e)
	if au.Rolled != nil || !reflect.DeepEqual(p.Rolled, e.Rolled) || !reflect.DeepEqual(MergeEncounter(au, p).Rolled, e.Rolled) {
		t.Fatal("rolled isn't play state")
	}
}
