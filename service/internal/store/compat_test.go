package store

import (
	"context"
	"encoding/hex"
	"errors"
	"math/rand"
	"strings"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

// seedGame makes a game's module and run, linked and made the game's default,
// as cmd/migrate does, and returns the both-halves scope over them.
func seedGame(ctx context.Context, c *Compat, gameID, gmSub, name string) (Scope, error) {
	mod, run := DerivedIDs(gameID)
	if err := c.PutModule(ctx, model.Module{ID: mod, OwnerSub: gmSub, Name: name}); err != nil {
		return Scope{}, err
	}
	if err := c.PutRun(ctx, model.Run{ID: run, ModuleID: mod, GMSub: gmSub, Name: name, LetsRollGameID: gameID, PartyID: gameID}); err != nil {
		return Scope{}, err
	}
	if _, err := c.SetDefaultRun(ctx, gameID, run); err != nil {
		return Scope{}, err
	}
	return Scope{Module: mod, Run: run, Mode: Progress}, nil
}

// putBoth seeds both halves of an encounter: the module copy, then the run's progress.
func putBoth(ctx context.Context, c *Compat, sc Scope, enc model.Encounter) error {
	if err := c.Put(ctx, Scope{Module: sc.Module, Mode: Authored}, enc); err != nil {
		return err
	}
	return c.Put(ctx, sc, enc)
}

func TestCompatWritesModuleAndRunNotCampaign(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	c := NewCompat(f, "t")
	sc, err := seedGame(ctx, c, "42", "u7", "AV")
	if err != nil {
		t.Fatal(err)
	}
	mod, run := DerivedIDs("42")
	if sc != (Scope{Module: mod, Run: run, Mode: Progress}) {
		t.Fatalf("scope = %+v", sc)
	}
	enc := sampleEncounter()
	if err := putBoth(ctx, c, sc, enc); err != nil {
		t.Fatal(err)
	}
	_, _ = c.SaveChapter(ctx, sc, model.Chapter{ID: "c1", Name: "One"}, "")
	for k := range f.items {
		if strings.HasPrefix(k, "CAMPAIGN#") {
			t.Fatalf("compat wrote a legacy item %q", k)
		}
	}
	if f.items["MODULE#"+mod+"\x00ENCOUNTER#"+enc.ID] == nil || f.items["RUN#"+run+"\x00PROGRESS#"+enc.ID] == nil {
		t.Fatal("encounter not split into module + run")
	}
	got, err := c.Get(ctx, sc, enc.ID)
	if err != nil || got.Status != enc.Status || got.Name != enc.Name {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	list, _ := c.List(ctx, sc)
	chs, _ := c.ListChapters(ctx, sc)
	if len(list) != 1 || len(chs) != 1 {
		t.Fatalf("list=%v chapters=%v", list, chs)
	}
	if err := c.Delete(ctx, sc, enc.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, sc, enc.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
	if f.items["RUN#"+run+"\x00PROGRESS#"+enc.ID] != nil {
		t.Fatal("delete left the progress item")
	}
}

func TestCompatNeverUnreleases(t *testing.T) {
	ctx := context.Background()
	c := NewCompat(newFake(), "t")
	sc, _ := seedGame(ctx, c, "42", "u7", "AV")
	enc := model.Encounter{ID: "e1", Name: "A", Status: model.StatusReleased}
	if err := putBoth(ctx, c, sc, enc); err != nil {
		t.Fatal(err)
	}
	enc.Status, enc.Name = model.StatusComplete, "stale"
	if err := c.Put(ctx, sc, enc); !errors.Is(err, ErrReleased) {
		t.Fatalf("err = %v, want ErrReleased", err)
	}
	got, _ := c.Get(ctx, sc, "e1")
	if got.Status != model.StatusReleased || got.Name != "A" {
		t.Fatalf("a refused write changed the encounter: %+v", got)
	}
}

func TestCompatModuleScopeIsAuthoredOnly(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	c := NewCompat(f, "t")
	game, _ := seedGame(ctx, c, "42", "u7", "AV")
	_ = putBoth(ctx, c, game, model.Encounter{ID: "e1", Name: "A", Status: model.StatusComplete, CloseoutNotes: "fled"})

	mod := Scope{Module: game.Module, Mode: Authored}
	a, err := c.Get(ctx, mod, "e1")
	if err != nil || a.Status != "" || a.CloseoutNotes != "" {
		t.Fatalf("module view carried play state: %+v, %v", a, err)
	}
	a.Name, a.Status = "A renamed", model.StatusPrepared // a module write can't touch the run
	if err := c.Put(ctx, mod, a); err != nil {
		t.Fatal(err)
	}
	got, _ := c.Get(ctx, game, "e1")
	if got.Name != "A renamed" || got.Status != model.StatusComplete || got.CloseoutNotes != "fled" {
		t.Fatalf("run state after a module edit: %+v", got)
	}
}

func TestCompatDeleteGuards(t *testing.T) {
	ctx := context.Background()
	c := NewCompat(newFake(), "t")
	game, _ := seedGame(ctx, c, "42", "u7", "AV")
	_ = putBoth(ctx, c, game, model.Encounter{ID: "e1", Status: model.StatusReleased})
	m, _ := c.GetModule(ctx, game.Module)

	// The game's own run is in scope: the compat delete is allowed, as today.
	// From the module, the run's released receipt keeps the encounter.
	err := c.Delete(ctx, Scope{Module: game.Module, Mode: Authored}, "e1")
	var inUse *ErrInUse
	if !errors.As(err, &inUse) || len(inUse.Runs) != 1 || inUse.Runs[0] != game.Run {
		t.Fatalf("module delete of a released encounter: %v", err)
	}
	if err := c.DeleteModule(ctx, m); !errors.As(err, &inUse) {
		t.Fatalf("module delete with a run: %v", err)
	}
	if err := c.Delete(ctx, game, "e1"); err != nil {
		t.Fatalf("compat delete: %v", err)
	}

	// raol: an unreleased encounter's delete sweeps every run's progress for it,
	// not just the run in scope.
	_ = putBoth(ctx, c, game, model.Encounter{ID: "e2", Status: model.StatusComplete})
	other := Scope{Module: game.Module, Run: "r2"}
	_ = c.PutProgress(ctx, "r2", model.Progress{EncounterID: "e2", Status: model.StatusExecuting})
	_ = c.PutRun(ctx, model.Run{ID: "r2", ModuleID: game.Module, GMSub: "u7", Name: "Tuesday"})
	if err := c.Delete(ctx, Scope{Module: game.Module, Mode: Authored}, "e2"); err != nil {
		t.Fatalf("module delete of an unreleased encounter: %v", err)
	}
	for _, run := range []string{game.Run, other.Run} {
		if ps, _ := c.ListProgress(ctx, run); len(ps) != 0 {
			t.Fatalf("run %s kept progress for a deleted encounter: %+v", run, ps)
		}
	}

	// A module with no runs deletes cleanly, with its owner pointer.
	_ = c.PutModule(ctx, model.Module{ID: "solo", OwnerSub: "u7", Name: "Solo"})
	solo := Scope{Module: "solo", Mode: Authored}
	_ = c.Put(ctx, solo, model.Encounter{ID: "x"})
	if err := c.DeleteModule(ctx, model.Module{ID: "solo", OwnerSub: "u7"}); err != nil {
		t.Fatal(err)
	}
	mods, _ := c.ListModules(ctx, "u7")
	if len(mods) != 1 || mods[0].ID != game.Module {
		t.Fatalf("modules after delete = %+v", mods)
	}
	if left, _ := c.List(ctx, solo); len(left) != 0 {
		t.Fatalf("deleted module kept encounters: %+v", left)
	}
}

// y95w: a released encounter keeps what it was released with; only its place in the
// module follows later edits. A run that hasn't released it follows them all.
func TestCompatReleasedKeepsItsContent(t *testing.T) {
	ctx := context.Background()
	c := NewCompat(newFake(), "t")
	sc, _ := seedGame(ctx, c, "42", "u7", "AV")
	mod := Scope{Module: sc.Module, Mode: Authored}
	line := func(id string, qty int) model.ContentItem {
		return model.ContentItem{ID: id, Type: model.ContentTreasure, Treasure: &model.TreasureLine{LineID: id, Qty: qty}}
	}
	enc := model.Encounter{ID: "e1", Name: "Vault", ChapterID: "c1", Status: model.StatusReleased, Content: []model.ContentItem{line("t1", 3)}}
	enc.Content[0].Treasure.StateNote = "one burst"
	if err := putBoth(ctx, c, sc, enc); err != nil {
		t.Fatal(err)
	}
	edited := model.Encounter{ID: "e1", Name: "Crypt", ChapterID: "c2", Exits: []model.Exit{{}}, MapRegion: &model.MapRegion{},
		MapImage: &model.MapImage{Key: "maps/new.png"}, Content: []model.ContentItem{line("t1", 5), line("t2", 1)}}
	if err := c.Put(ctx, mod, edited); err != nil {
		t.Fatal(err)
	}
	check := func(when string, got model.Encounter) {
		t.Helper()
		if got.Name != "Vault" || len(got.Content) != 1 || got.Content[0].Treasure.Qty != 3 || got.Content[0].Treasure.StateNote != "one burst" {
			t.Fatalf("%s: released content changed: %+v", when, got)
		}
		if got.ChapterID != "c2" || len(got.Exits) != 1 || got.MapRegion == nil || got.MapImage == nil {
			t.Fatalf("%s: place in the module is stale: %+v", when, got)
		}
	}
	got, err := c.Get(ctx, sc, "e1")
	if err != nil {
		t.Fatal(err)
	}
	check("get", got)
	if err := c.Put(ctx, sc, got); err != nil { // the push receipt's save
		t.Fatal(err)
	}
	list, err := c.List(ctx, sc)
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	check("list after the receipt", list[0])

	other := Scope{Module: sc.Module, Run: "r2", Mode: Progress}
	if err := c.PutProgress(ctx, "r2", model.Progress{EncounterID: "e1", Status: model.StatusComplete}); err != nil {
		t.Fatal(err)
	}
	if got, _ := c.Get(ctx, other, "e1"); got.Name != "Crypt" || len(got.Content) != 2 {
		t.Fatalf("an unreleased run missed the module edit: %+v", got)
	}
}

// A release whose copy doesn't fit still goes through, without one.
func TestCompatReleaseTooLargeForACopy(t *testing.T) {
	ctx := context.Background()
	c := NewCompat(newFake(), "t")
	sc, _ := seedGame(ctx, c, "42", "u7", "AV")
	rnd := rand.New(rand.NewSource(1))
	noise := func() string { // gzip gets hex back to about 2/5 of an item: two fit, three don't
		b := make([]byte, maxPayload*2/5)
		rnd.Read(b)
		return hex.EncodeToString(b)
	}
	enc := model.Encounter{ID: "e1", Notes: noise(), Description: noise(), Status: model.StatusReleased, CloseoutNotes: noise()}
	fits := enc
	fits.ID, fits.CloseoutNotes = "e2", ""
	if err := c.Put(ctx, Scope{Module: sc.Module, Mode: Authored}, enc); err != nil {
		t.Fatal(err)
	}
	for _, when := range []string{"release", "its receipt"} {
		if err := c.Put(ctx, sc, enc); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
	}
	p, err := c.GetProgress(ctx, sc.Run, "e1")
	if err != nil || p.Status != model.StatusReleased || p.ReleasedAs != nil {
		t.Fatalf("progress: status %q, copy %v, err %v", p.Status, p.ReleasedAs != nil, err)
	}

	// One stored with its copy keeps it when a later save no longer fits.
	if err := c.Put(ctx, sc, fits); err != nil {
		t.Fatal(err)
	}
	fits.CloseoutNotes = enc.CloseoutNotes
	if err := c.Put(ctx, sc, fits); !errors.Is(err, ErrReleased) {
		t.Fatalf("a save that would drop the copy: err = %v, want ErrReleased", err)
	}
	if p, _ := c.GetProgress(ctx, sc.Run, "e2"); p.ReleasedAs == nil {
		t.Fatal("a later save dropped the released copy")
	}
}

type failOncePut struct {
	*fakeDynamo
	err error
}

func (f *failOncePut) PutItem(ctx context.Context, in *dynamodb.PutItemInput, o ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	if err := f.err; err != nil {
		f.err = nil
		return nil, err
	}
	return f.fakeDynamo.PutItem(ctx, in, o...)
}

// Only a copy that doesn't fit is given up; any other failure fails the release.
func TestCompatReleaseFailureIsNotRetriedWithoutTheCopy(t *testing.T) {
	ctx := context.Background()
	throttled := errors.New("throttled")
	c := NewCompat(&failOncePut{newFake(), throttled}, "t")
	err := c.Put(ctx, Scope{Module: "m", Run: "r", Mode: Progress}, model.Encounter{ID: "e1", Status: model.StatusReleased})
	if !errors.Is(err, throttled) {
		t.Fatalf("err = %v, want the store's", err)
	}
	if _, err := c.GetProgress(ctx, "r", "e1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a failed release was stored anyway: %v", err)
	}
}
