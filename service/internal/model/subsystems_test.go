package model

import (
	"reflect"
	"testing"
)

// gql1.6: a subsystem is recorded as printed; a run keeps a display-only tally.
func TestSubsystems(t *testing.T) {
	neg := -1
	sub := func(s Subsystem) ContentItem { return ContentItem{ID: "s", Type: ContentSubsystem, Subsystem: &s} }

	for i, bad := range []Subsystem{
		{Name: "Chase", Obstacles: []SubsystemObstacle{{Name: "Crowd", Checks: []SkillOption{{Skill: "Acrobatics", DC: -1}}}}},
	} {
		in := EncounterInput{Name: "x", Content: []ContentItem{sub(bad)}}
		if in.Validate() == nil {
			t.Errorf("bad subsystem %d passed", i)
		}
	}
	if in := (EncounterInput{Name: "x", Content: []ContentItem{{ID: "s", Type: ContentSubsystem}}}); in.Validate() == nil {
		t.Error("a subsystem row with no payload passed")
	}
	// Thresholds are stored as typed (unsorted, repeated); degrees may be negative.
	ok := Subsystem{Kind: "victory points", Name: "Phinick", Degrees: &DegreePoints{CritFailure: &neg},
		Obstacles:  []SubsystemObstacle{{Name: "Crowd", Points: 4, Checks: []SkillOption{{Skill: "Acrobatics", DC: 18}}}, {Name: "Odd", Points: -1}},
		Thresholds: []SubsystemThreshold{{Points: 6, Text: "caught"}, {Points: 3}, {Points: 3}}}
	if in := (EncounterInput{Name: "x", Content: []ContentItem{sub(ok)}}); in.Validate() != nil {
		t.Fatal(in.Validate())
	}

	e := Encounter{Content: []ContentItem{sub(ok)}, Points: map[string]int{"s": -1}}
	if err := e.ValidateTags(); err != nil {
		t.Fatalf("a negative tally: %v", err)
	}
	for _, id := range []string{"nope", ""} {
		b := e
		b.Points = map[string]int{id: 2}
		if b.ValidateTags() == nil {
			t.Errorf("points on %q passed", id)
		}
	}

	// A tally on a row the author has since deleted is dropped when the save only
	// carries it back; a changed one stays for ValidateTags to refuse.
	prev := Encounter{Points: map[string]int{"gone": 3, "s": 1}}
	now := Encounter{Content: []ContentItem{sub(ok)}, Points: map[string]int{"gone": 3, "s": 2}}
	now.PruneStalePicks(prev)
	if !reflect.DeepEqual(now.Points, map[string]int{"s": 2}) {
		t.Fatalf("pruned = %v", now.Points)
	}
	now.Points = map[string]int{"gone": 4}
	now.PruneStalePicks(prev)
	if now.ValidateTags() == nil {
		t.Fatal("a new tally on a deleted row passed")
	}

	// The release gate flags a started subsystem with no name.
	if g := IncompleteContent([]ContentItem{sub(Subsystem{Kind: "chase"}), sub(ok)}); len(g) != 1 || g[0].Missing[0] != "name" {
		t.Fatalf("gaps = %+v", g)
	}

	// Points are play state: a module keeps none, a run's Progress all.
	au, p := SplitEncounter(e)
	if au.Points != nil || !reflect.DeepEqual(p.Points, e.Points) || !reflect.DeepEqual(MergeEncounter(au, p).Points, e.Points) {
		t.Fatal("points aren't play state")
	}
	// Recorded, never run: nothing reaches the push or the release.
	if got := e.Active().Content; len(got) != 1 || got[0].Type != ContentSubsystem {
		t.Fatalf("active = %+v", got)
	}
}
