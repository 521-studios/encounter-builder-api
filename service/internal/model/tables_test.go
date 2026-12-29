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
	// Gaps, overlaps and backwards rows save as typed (EB never refuses a GM's table).
	for _, rows := range [][]TableRow{{{Min: 1, Max: 2}, {Min: 5, Max: 6}}, {{Min: 1, Max: 4}, {Min: 3, Max: 6}}, {{Min: 3, Max: 2}}} {
		ok := EncounterInput{Name: "x", Content: []ContentItem{table(rows...)}}
		if err := ok.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	// Overlap: a roll takes the first row that covers it; a backwards row covers nothing.
	over := Encounter{Content: []ContentItem{table(TableRow{Min: 1, Max: 4, Monster: gob}, TableRow{Min: 3, Max: 6, Treasure: gem}, TableRow{Min: 9, Max: 7, Treasure: gem})},
		Rolled: map[string][]Roll{"t": {{ID: "a", Value: 3}, {ID: "b", Value: 5}, {ID: "c", Value: 8}}}}
	if got := over.WithRolls().Content; len(got) != 3 || got[1].Monster == nil || got[2].Treasure == nil {
		t.Fatalf("overlap rolls = %+v", got)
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
		{"t": {{ID: "a", Value: 1}, {ID: "a", Value: 2}}},
		{"t": {{Value: 1}}},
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

	// A value no row covers is kept (the GM rolled it) and expands to nothing.
	gap := Encounter{Content: []ContentItem{table(TableRow{Min: 1, Max: 2}, TableRow{Min: 5, Max: 6, Monster: gob})}, Rolled: map[string][]Roll{"t": {{ID: "g", Value: 3}}}}
	if gap.ValidateTags() != nil || len(gap.WithRolls().Content) != 1 {
		t.Fatal("a gap value rolled a row, or was refused")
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

	// A roll on a table the author has since deleted is pruned when the save only
	// carries it back; one whose row is gone stays (the GM rolled it).
	prev := Encounter{Rolled: map[string][]Roll{"t": {{ID: "a", Value: 2}}, "gone": {{ID: "x"}}}}
	now := Encounter{Content: []ContentItem{table(TableRow{Min: 1, Max: 1})}, Rolled: map[string][]Roll{"t": {{ID: "a", Value: 2}, {ID: "n", Value: 5}}, "gone": {{ID: "x"}}}}
	now.PruneStalePicks(prev)
	if !reflect.DeepEqual(now.Rolled, map[string][]Roll{"t": {{ID: "a", Value: 2}, {ID: "n", Value: 5}}}) {
		t.Fatalf("pruned = %v", now.Rolled)
	}

	// Rolls are play state: a module keeps none, a run's Progress all.
	au, p := SplitEncounter(e)
	if au.Rolled != nil || !reflect.DeepEqual(p.Rolled, e.Rolled) || !reflect.DeepEqual(MergeEncounter(au, p).Rolled, e.Rolled) {
		t.Fatal("rolled isn't play state")
	}
}

// o2ec: a rolled creature's loadout becomes gear lines per carrying creature, right
// after it; they move only when that creature is killed, and undoing the roll drops them.
func TestRolledCreatureGear(t *testing.T) {
	club := LoadoutItem{Ref: ContentRef{GameID: "club"}, Qty: 1, Variant: "+1"}
	ogres := &MonsterEntry{Count: 2, Loadout: []LoadoutItem{club, {Qty: 1}, {Ref: ContentRef{GameID: "bow"}, Qty: 1, Temporary: true}}} // a blank or temporary loadout row adds nothing
	e := Encounter{
		Content: []ContentItem{{ID: "t", Type: ContentTable, Table: &Table{Name: "Ogres", Die: "d6", Rows: []TableRow{{Min: 1, Max: 6, Monster: ogres}}}}},
		Rolled:  map[string][]Roll{"t": {{ID: "a", Value: 2}}},
	}
	a := e.Active()
	var got []string
	for _, c := range a.Content {
		got = append(got, c.ID)
	}
	if want := []string{"t", "t/a", "t/a/gear1.0", "t/a/gear2.0"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("active = %v, want %v", got, want)
	}
	g := a.Content[3].Treasure
	if g.FromCreature != "t/a:2" || g.Ref.GameID != "club" || g.Variant != "+1" || g.LineID != "t/a/gear2.0" {
		t.Fatalf("gear line = %+v", g)
	}
	if a.Moving(*g) != 0 {
		t.Fatal("an unkilled ogre's club moved")
	}
	a.Kills = map[string]Kill{"t/a:2": {Killed: true}}
	if a.Moving(*g) != 1 {
		t.Fatal("a killed ogre's club stayed behind")
	}
	// A table inside a pool: its gear still goes to the default pool, as authored gear does.
	pooled := e
	pooled.Content = append([]ContentItem{{ID: "lead", Type: ContentCoin, Coin: &CoinDrop{}}, {ID: "p", Type: ContentPool, Pool: &PoolHeader{Name: "Cache"}}}, e.Content...)
	got = nil
	for _, c := range pooled.Active().Content {
		got = append(got, c.ID)
	}
	if want := []string{"lead", "t/a/gear1.0", "t/a/gear2.0", "p", "t", "t/a"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("pooled = %v, want %v", got, want)
	}
	e.Rolled = nil
	if n := len(e.Active().Content); n != 1 {
		t.Fatalf("undone roll left %d items", n)
	}
}

// 6jz2: a roll keeps the close-out choices for its loot and its creatures' gear.
func TestRollOutcomes(t *testing.T) {
	gem := &TreasureLine{Qty: 3, ValueTiers: &ValueTiers{Failure: intp(200)}}
	orc := &MonsterEntry{Count: 2, Loadout: []LoadoutItem{{Ref: ContentRef{GameID: "axe"}, Qty: 1}, {Ref: ContentRef{GameID: "bow"}, Qty: 2}}}
	e := Encounter{
		Content: []ContentItem{{ID: "t", Type: ContentTable, Table: &Table{Rows: []TableRow{{Min: 1, Max: 1, Treasure: gem}, {Min: 2, Max: 2, Monster: orc}}}}},
		Rolled: map[string][]Roll{"t": {
			{ID: "a", Value: 1, Outcomes: map[string]Outcome{RollLoot: {State: TreasureDestroyed, StateNote: "x", QtyMoving: intp(2), ValueDegree: DegreeFailure}}},
			{ID: "b", Value: 1},
			{ID: "o", Value: 2, Outcomes: map[string]Outcome{"gear2.1": {QtyMoving: intp(1)}}},
		}},
	}
	if err := e.ValidateTags(); err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, c := range e.WithRolls().Content {
		if c.Treasure != nil {
			got[c.ID] = e.WithRolls().Moving(*c.Treasure)
			if c.ID == "t/a" && (c.Treasure.State != TreasureDestroyed || c.Treasure.StateNote != "x") {
				t.Errorf("t/a = %+v", c.Treasure)
			}
			if v := c.Treasure.RealizedCp(); (c.ID == "t/a") != (v != nil && *v == 200) {
				t.Errorf("%s realized = %v", c.ID, v)
			}
		}
	}
	// Neither orc was killed, so only the bow the GM sent moves.
	want := map[string]int{"t/a": 2, "t/b": 3, "t/o/gear1.0": 0, "t/o/gear1.1": 0, "t/o/gear2.0": 0, "t/o/gear2.1": 1}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("moving = %v, want %v", got, want)
	}
	if gem.State != "" {
		t.Fatal("an outcome leaked into the table's row")
	}
	for i, bad := range []Outcome{{State: "melted"}, {QtyMoving: intp(-1)}, {ValueDegree: "great"}} {
		b := e
		b.Rolled = map[string][]Roll{"t": {{ID: "a", Value: 1, Outcomes: map[string]Outcome{RollLoot: bad}}}}
		if b.ValidateTags() == nil {
			t.Errorf("bad outcome %d passed", i)
		}
	}
	// A roll whose table is gone is pruned even if its outcomes changed in the same save.
	now := Encounter{Rolled: map[string][]Roll{"t": {{ID: "a", Value: 1}}}}
	now.PruneStalePicks(e)
	if now.Rolled != nil {
		t.Fatalf("pruned = %v", now.Rolled)
	}
}
