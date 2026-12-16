package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/model"
)

func TestCompatWritesModuleAndRunNotCampaign(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	c := NewCompat(f, "t")
	if err := c.Put(ctx, model.Encounter{ID: "e1", CampaignID: "42"}); err == nil {
		t.Fatal("a write before Ensure must fail, not invent an owner")
	}
	if err := c.Ensure(ctx, "42", "u7", "AV"); err != nil {
		t.Fatal(err)
	}
	mod, run := DerivedIDs("42")
	enc := sampleEncounter()
	enc.CampaignID = "42"
	if err := c.Put(ctx, enc); err != nil {
		t.Fatal(err)
	}
	_ = c.PutChapter(ctx, model.Chapter{ID: "c1", CampaignID: "42", Name: "One"})
	for k := range f.items {
		if strings.HasPrefix(k, "CAMPAIGN#") {
			t.Fatalf("compat wrote a legacy item %q", k)
		}
	}
	if f.items["MODULE#"+mod+"\x00ENCOUNTER#"+enc.ID] == nil || f.items["RUN#"+run+"\x00PROGRESS#"+enc.ID] == nil {
		t.Fatal("encounter not split into module + run")
	}
	got, err := c.Get(ctx, "42", enc.ID)
	if err != nil || got.CampaignID != "42" || got.Status != enc.Status || got.Name != enc.Name {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	list, _ := c.List(ctx, "42")
	chs, _ := c.ListChapters(ctx, "42")
	if len(list) != 1 || len(chs) != 1 || chs[0].CampaignID != "42" {
		t.Fatalf("list=%v chapters=%v", list, chs)
	}
	if err := c.Delete(ctx, "42", enc.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, "42", enc.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
	if f.items["RUN#"+run+"\x00PROGRESS#"+enc.ID] != nil {
		t.Fatal("delete left the progress item")
	}
}

func TestCompatNeverUnreleases(t *testing.T) {
	ctx := context.Background()
	c := NewCompat(newFake(), "t")
	_ = c.Ensure(ctx, "42", "u7", "AV")
	enc := model.Encounter{ID: "e1", CampaignID: "42", Name: "A", Status: model.StatusReleased}
	if err := c.Put(ctx, enc); err != nil {
		t.Fatal(err)
	}
	enc.Status, enc.Name = model.StatusComplete, "stale"
	if err := c.Put(ctx, enc); !errors.Is(err, ErrReleased) {
		t.Fatalf("err = %v, want ErrReleased", err)
	}
	got, _ := c.Get(ctx, "42", "e1")
	if got.Status != model.StatusReleased || got.Name != "A" {
		t.Fatalf("a refused write changed the encounter: %+v", got)
	}
}

func TestCompatEnsureKeepsAnExistingDefault(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	st := New(f, "t")
	_ = st.PutModule(ctx, model.Module{ID: "m9", OwnerSub: "u7"})
	_ = st.PutRun(ctx, model.Run{ID: "r9", ModuleID: "m9", GMSub: "u7", LetsRollGameID: "42"})
	_, _ = st.SetDefaultRun(ctx, "42", "r9")
	c := NewCompat(f, "t")
	if err := c.Ensure(ctx, "42", "u7", "AV"); err != nil {
		t.Fatal(err)
	}
	_ = c.Put(ctx, model.Encounter{ID: "e1", CampaignID: "42"})
	if f.items["MODULE#m9\x00ENCOUNTER#e1"] == nil {
		t.Fatal("compat ignored the game's existing default run")
	}
	if mod, _ := DerivedIDs("42"); f.items["MODULE#"+mod+"\x00META"] != nil {
		t.Fatal("Ensure created a second module")
	}
}
