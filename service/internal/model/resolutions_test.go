package model

import "testing"

func TestResolutions(t *testing.T) {
	res := func(id string) ContentItem {
		return ContentItem{ID: id, Type: ContentResolution, Resolution: &Resolution{Name: id}}
	}
	coin := func(id string, on ...string) ContentItem {
		return ContentItem{ID: id, Type: ContentCoin, Coin: &CoinDrop{}, IfResolved: on}
	}
	e := Encounter{Content: []ContentItem{res("defeated"), res("pacified"), res("fled"), coin("always"), coin("won", "defeated", "pacified")}}
	if err := e.ValidateTags(); err != nil {
		t.Fatal(err)
	}
	ids := func(e Encounter) (s string) {
		for _, c := range e.Active().Content {
			if c.Type == ContentCoin {
				s += c.ID + " "
			}
		}
		return s
	}
	if got := ids(e); got != "always " { // nothing ticked: the tagged reward is pending
		t.Fatalf("unticked = %q", got)
	}
	e.Resolutions = []string{"fled"}
	if got := ids(e); got != "always " {
		t.Fatalf("fled = %q", got)
	}
	e.Resolutions = []string{"fled", "pacified"}
	if got := ids(e); got != "always won " {
		t.Fatalf("pacified = %q", got)
	}

	for i, bad := range []Encounter{
		{Content: []ContentItem{coin("c", "nope")}},
		{Content: []ContentItem{res("r"), {ID: "m", Type: ContentMonster, Monster: &MonsterEntry{}, IfResolved: []string{"r"}}}},
		{Content: []ContentItem{res("r")}, Resolutions: []string{"nope"}},
	} {
		if bad.ValidateTags() == nil {
			t.Errorf("bad[%d] passed", i)
		}
	}

	// A tick whose row the author deleted is pruned when the save only carries it
	// back; a new tick of a missing row stays for ValidateTags to refuse.
	now := Encounter{Content: []ContentItem{res("a")}, Resolutions: []string{"a", "gone", "new"}}
	now.PruneStalePicks(Encounter{Resolutions: []string{"a", "gone"}})
	if len(now.Resolutions) != 2 || now.Resolutions[1] != "new" {
		t.Fatalf("pruned = %v", now.Resolutions)
	}
	v := Encounter{Variant: "gone"} // gql1.4's pick, same rule
	v.PruneStalePicks(Encounter{Variant: "gone"})
	if v.Variant != "" {
		t.Fatalf("stale variant kept: %q", v.Variant)
	}
}

// Architect #48: the fight is the built-in outcome; none ticked earns its rewards.
func TestFought(t *testing.T) {
	coin := func(id string, on ...string) ContentItem {
		return ContentItem{ID: id, Type: ContentCoin, Coin: &CoinDrop{}, IfResolved: on}
	}
	talk := ContentItem{ID: "talk", Type: ContentResolution, Resolution: &Resolution{Name: "Talked down"}}
	e := Encounter{Content: []ContentItem{talk, coin("loot", Fought), coin("bribe", "talk")}}
	if err := e.ValidateTags(); err != nil {
		t.Fatal(err)
	}
	ids := func(ticks ...string) (s string) {
		e.Resolutions = ticks
		for _, c := range e.Active().Content {
			if c.Type == ContentCoin {
				s += c.ID + " "
			}
		}
		return s
	}
	for _, tc := range []struct {
		ticks []string
		want  string
	}{
		{nil, "loot "}, {[]string{"talk"}, "bribe "}, {[]string{Fought, "talk"}, "loot bribe "}, {[]string{Fought}, "loot "},
	} {
		if got := ids(tc.ticks...); got != tc.want {
			t.Errorf("ticks %v = %q, want %q", tc.ticks, got, tc.want)
		}
	}
	e.Resolutions = []string{Fought}
	if err := e.ValidateTags(); err != nil {
		t.Fatalf("fought tick: %v", err)
	}
	e.PruneStalePicks(e)
	if len(e.Resolutions) != 1 {
		t.Fatalf("fought pruned: %v", e.Resolutions)
	}
	e.Content = append(e.Content, ContentItem{ID: Fought, Type: ContentResolution, Resolution: &Resolution{Name: "x"}})
	if err := e.ValidateTags(); err == nil {
		t.Fatal("a row with the reserved id passed")
	}
}
