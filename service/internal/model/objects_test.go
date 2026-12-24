package model

import (
	"encoding/json"
	"testing"
)

// 28se: an object row saves its stats; negatives and a missing payload are refused,
// and an unnamed one is an unfinished row at release.
func TestObjects(t *testing.T) {
	obj := func(o Object) ContentItem { return ContentItem{ID: "o", Type: ContentObject, Object: &o} }
	n := func(v int) *int { return &v }

	throne := Object{Name: "Mudlicker throne", AC: n(10), Hardness: n(2), HP: n(3), Text: "Collapses when broken."}
	if in := (EncounterInput{Name: "x", Content: []ContentItem{obj(throne)}}); in.Validate() != nil {
		t.Fatal(in.Validate())
	}
	for _, bad := range []Object{{Name: "a", AC: n(-1)}, {Name: "a", Hardness: n(-1)}, {Name: "a", HP: n(-1)}, {Name: "a", BT: n(-1)}} {
		if in := (EncounterInput{Name: "x", Content: []ContentItem{obj(bad)}}); in.Validate() == nil {
			t.Errorf("%+v passed", bad)
		}
	}
	if in := (EncounterInput{Name: "x", Content: []ContentItem{{ID: "o", Type: ContentObject}}}); in.Validate() == nil {
		t.Error("an object row with no payload passed")
	}
	if g := IncompleteContent([]ContentItem{obj(Object{HP: n(3)})}); len(g) != 1 || g[0].Missing[0] != "name" {
		t.Errorf("unnamed object gaps = %+v", g)
	}
	if g := IncompleteContent([]ContentItem{obj(throne)}); len(g) != 0 {
		t.Errorf("named object gaps = %+v", g)
	}
}

// 6lh0: a stat of 0 is a printed value and round-trips; an omitted one stays unset.
func TestObjectZeroStat(t *testing.T) {
	var o Object
	if err := json.Unmarshal([]byte(`{"name":"vase","hardness":0,"hp":1}`), &o); err != nil {
		t.Fatal(err)
	}
	if o.Hardness == nil || *o.Hardness != 0 || o.AC != nil || o.BT != nil {
		t.Fatalf("decoded %+v", o)
	}
	b, _ := json.Marshal(o)
	if got := string(b); got != `{"name":"vase","hardness":0,"hp":1}` {
		t.Errorf("encoded %s", got)
	}
}
