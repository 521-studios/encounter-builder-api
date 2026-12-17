package model

import "testing"

func TestActiveVariant(t *testing.T) {
	mon := func(id string, only ...string) ContentItem {
		return ContentItem{ID: id, Type: ContentMonster, Monster: &MonsterEntry{Count: 1}, OnlyIn: only}
	}
	gear := func(id, from string) ContentItem {
		return ContentItem{ID: id, Type: ContentTreasure, Treasure: &TreasureLine{FromCreature: from}}
	}
	e := Encounter{
		Variants: []EncounterVariant{{ID: "lo", Name: "1-2", Kind: VariantSubtier, Default: true}, {ID: "hi", Name: "3-4", Kind: VariantSubtier}},
		Content:  []ContentItem{mon("a", "lo"), mon("b", "hi"), mon("c"), gear("ga", "a:1"), gear("gb", "b:1"), gear("gx", "zz:1")},
		Kills:    map[string]Kill{"a:1": {Killed: true}, "b:1": {Killed: true}},
	}
	if err := e.ValidateVariants(); err != nil {
		t.Fatal(err)
	}
	ids := func(e Encounter) (s string) {
		for _, c := range e.Active().Content {
			s += c.ID + " "
		}
		return s
	}
	if got := ids(e); got != "a c ga gx " {
		t.Fatalf("default = %q", got)
	}
	e.Variant = "hi"
	if got, k := ids(e), e.Active().Kills; got != "b c gb gx " || len(k) != 1 || !k["b:1"].Killed {
		t.Fatalf("hi = %q kills %v", got, k)
	}
	e.Variant = "gone" // a deleted pick falls back to the default
	if got := ids(e); got != "a c ga gx " {
		t.Fatalf("dangling pick = %q", got)
	}

	bad := []Encounter{
		{Variants: []EncounterVariant{{ID: "x", Name: "X", Kind: VariantParty}}},                                                                               // no default
		{Variants: []EncounterVariant{{ID: "x", Name: "X", Kind: "odd", Default: true}}},                                                                       // kind
		{Variants: e.Variants, Content: []ContentItem{mon("a", "nope")}},                                                                                       // unknown id
		{Variants: e.Variants, Content: []ContentItem{{ID: "g", Type: ContentTreasure, Treasure: &TreasureLine{FromCreature: "a:1"}, OnlyIn: []string{"lo"}}}}, // gear tag
	}
	for i, b := range bad {
		if b.ValidateVariants() == nil {
			t.Errorf("bad[%d] passed", i)
		}
	}
}
