package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/model"
)

// Two saves from one rev at once: the write is conditional, so only one gets in.
func TestSaveIsConditionalOnTheRev(t *testing.T) {
	ctx, db := context.Background(), newFake()
	c := NewCompat(db, "t")
	sc := Scope{Module: "m", Mode: Authored}
	rev, err := c.SaveEncounter(ctx, sc, model.Encounter{ID: "e", Name: "one"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := c.Get(ctx, sc, "e"); err != nil || got.Rev != rev {
		t.Fatalf("read rev %q, saved %q (%v)", got.Rev, rev, err)
	}
	db.beforeEdit = func() { // someone saves between our read and our write
		db.beforeEdit = nil
		it, _ := item(modulePK("m"), encounterSK("e"), model.Encounter{ID: "e", CampaignID: "m", Name: "theirs"})
		db.items[compositeKey(it)] = it
	}
	if _, err := c.SaveEncounter(ctx, sc, model.Encounter{ID: "e", Name: "mine"}, rev); !errors.Is(err, ErrConflict) {
		t.Fatalf("racing save = %v, want ErrConflict", err)
	}
	if got, _ := c.Get(ctx, sc, "e"); got.Name != "theirs" {
		t.Fatalf("theirs was lost: %q", got.Name)
	}
	if _, err := c.SaveEncounter(ctx, sc, model.Encounter{ID: "gone", Name: "x"}, rev); !errors.Is(err, ErrNotFound) {
		t.Fatalf("saving a deleted room = %v, want ErrNotFound: it must not come back", err)
	}
	// The rev isn't stored, nor the caller's access: old rows and new ones hash the same way.
	for k, it := range db.items {
		b, err := PayloadJSON(it)
		if err != nil || strings.Contains(string(b), `"rev":`) {
			t.Fatalf("%v stores its rev: %s %v", k, b, err)
		}
	}
	if _, err := c.SaveSettings(ctx, sc, model.CampaignSettings{}, RevNone); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SaveSettings(ctx, sc, model.CampaignSettings{}, RevNone); !errors.Is(err, ErrConflict) {
		t.Fatalf("second first save of settings = %v, want ErrConflict", err)
	}
}
