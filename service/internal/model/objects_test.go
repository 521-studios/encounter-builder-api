package model

import "testing"

// 28se: an object row saves its stats; negatives and a missing payload are refused,
// and an unnamed one is an unfinished row at release.
func TestObjects(t *testing.T) {
	obj := func(o Object) ContentItem { return ContentItem{ID: "o", Type: ContentObject, Object: &o} }

	throne := Object{Name: "Mudlicker throne", AC: 10, Hardness: 2, HP: 3, Text: "Collapses when broken."}
	if in := (EncounterInput{Name: "x", Content: []ContentItem{obj(throne)}}); in.Validate() != nil {
		t.Fatal(in.Validate())
	}
	for _, bad := range []Object{{Name: "a", AC: -1}, {Name: "a", Hardness: -1}, {Name: "a", HP: -1}, {Name: "a", BT: -1}} {
		if in := (EncounterInput{Name: "x", Content: []ContentItem{obj(bad)}}); in.Validate() == nil {
			t.Errorf("%+v passed", bad)
		}
	}
	if in := (EncounterInput{Name: "x", Content: []ContentItem{{ID: "o", Type: ContentObject}}}); in.Validate() == nil {
		t.Error("an object row with no payload passed")
	}
	if g := IncompleteContent([]ContentItem{obj(Object{HP: 3})}); len(g) != 1 || g[0].Missing[0] != "name" {
		t.Errorf("unnamed object gaps = %+v", g)
	}
	if g := IncompleteContent([]ContentItem{obj(throne)}); len(g) != 0 {
		t.Errorf("named object gaps = %+v", g)
	}
}
