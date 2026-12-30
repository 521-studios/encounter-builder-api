package store

import (
	"context"
	"errors"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/model"
)

func TestModuleAndRunWritePointers(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	st := New(f, "t")
	if err := st.PutModule(ctx, model.Module{ID: "m1", OwnerSub: "u7", Name: "AV"}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutRun(ctx, model.Run{ID: "r1", ModuleID: "m1", GMSub: "u7", LetsRollGameID: "42"}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutRun(ctx, model.Run{ID: "r2", ModuleID: "m1", GMSub: "u7"}); err != nil { // unlinked
		t.Fatal(err)
	}
	for _, k := range []string{"OWNER#u7\x00MODULE#m1", "GM#u7\x00RUN#r1", "GM#u7\x00RUN#r2", "LRGAME#42\x00RUN#r1"} {
		if f.items[k] == nil {
			t.Errorf("missing pointer %q", k)
		}
	}
	if f.items["LRGAME#\x00RUN#r2"] != nil {
		t.Error("an unlinked run must not get a lets-roll pointer")
	}
	m, err := st.GetModule(ctx, "m1")
	if err != nil || m.OwnerSub != "u7" {
		t.Fatalf("GetModule = %+v, %v", m, err)
	}
	r, err := st.GetRun(ctx, "r1")
	if err != nil || r.ModuleID != "m1" {
		t.Fatalf("GetRun = %+v, %v", r, err)
	}
}

func TestSetDefaultRunFirstWins(t *testing.T) {
	ctx := context.Background()
	st := New(newFake(), "t")
	if _, err := st.DefaultRun(ctx, "42"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no default yet: err = %v", err)
	}
	got, err := st.SetDefaultRun(ctx, "42", "r1")
	if err != nil || got != "r1" {
		t.Fatalf("first set = %q, %v", got, err)
	}
	got, err = st.SetDefaultRun(ctx, "42", "r2")
	if err != nil || got != "r1" {
		t.Fatalf("second set must keep r1: got %q, %v", got, err)
	}
}

func TestProgressNeverUnreleases(t *testing.T) {
	ctx := context.Background()
	st := New(newFake(), "t")
	if err := st.PutProgress(ctx, "r1", model.Progress{EncounterID: "e1", Status: model.StatusReleased}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutProgress(ctx, "r1", model.Progress{EncounterID: "e1", Status: model.StatusComplete}); !errors.Is(err, ErrReleased) {
		t.Fatalf("stale write over a released progress: err = %v, want ErrReleased", err)
	}
	p, _ := st.GetProgress(ctx, "r1", "e1")
	if p.Status != model.StatusReleased {
		t.Fatalf("status = %q", p.Status)
	}
}

func TestModuleItemsScoped(t *testing.T) {
	ctx := context.Background()
	st := New(newFake(), "t")
	_ = st.PutModuleEncounter(ctx, "m1", model.Encounter{ID: "e1"})
	_ = st.PutModuleEncounter(ctx, "m2", model.Encounter{ID: "e2"})
	_ = st.PutModuleChapter(ctx, "m1", model.Chapter{ID: "c1"})
	_ = st.PutProgress(ctx, "r1", model.Progress{EncounterID: "e1", Status: model.StatusPrepared})
	encs, _ := st.ListModuleEncounters(ctx, "m1")
	chs, _ := st.ListModuleChapters(ctx, "m1")
	ps, _ := st.ListProgress(ctx, "r1")
	if len(encs) != 1 || encs[0].ID != "e1" || len(chs) != 1 || len(ps) != 1 {
		t.Fatalf("encs=%v chs=%v progress=%v", encs, chs, ps)
	}
	if _, err := st.GetModuleSettings(ctx, "m1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("settings: %v", err)
	}
}

func TestCreateRunNeedsItsModule(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	st := New(f, "t")
	if err := st.CreateRun(ctx, model.Run{ID: "r1", ModuleID: "gone", GMSub: "u7"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("run of a missing module: err = %v", err)
	}
	if f.items["RUN#r1\x00META"] != nil {
		t.Fatal("a refused create wrote the run")
	}
	_ = st.PutModule(ctx, model.Module{ID: "m1", OwnerSub: "u7"})
	if err := st.CreateRun(ctx, model.Run{ID: "r1", ModuleID: "m1", GMSub: "u7"}); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateRunMovesTheGamePointer(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	st := New(f, "t")
	old := model.Run{ID: "r1", ModuleID: "m1", GMSub: "u7", LetsRollGameID: "42"}
	_ = st.PutRun(ctx, old)
	moved := old
	moved.LetsRollGameID = "43"
	if err := st.UpdateRun(ctx, old, moved); err != nil {
		t.Fatal(err)
	}
	if f.items["LRGAME#42\x00RUN#r1"] != nil || f.items["LRGAME#43\x00RUN#r1"] == nil {
		t.Fatal("the game pointer didn't move with the link")
	}
}

// t72cl: a delete that dies midway, wherever that is, leaves no run to release from
// again, and what it leaves is still found as the GM's.
func TestDeleteRunThatDiesMidwayIsStillFound(t *testing.T) {
	ctx := context.Background()
	run := model.Run{ID: "r1", ModuleID: "m1", GMSub: "u7", LetsRollGameID: "42"}
	for fail := range 4 { // the sweep's list, either play state, or the GM's pointer
		f := &flakyDelete{fakeDynamo: newFake(), left: fail - 1}
		st := New(f, "t")
		_ = st.PutRun(ctx, run)
		_ = st.PutProgress(ctx, "r1", model.Progress{EncounterID: "e1", Status: model.StatusReleased})
		_ = st.PutProgress(ctx, "r1", model.Progress{EncounterID: "e2"})
		if fail == 0 {
			f.failQuery = true
		}
		if err := st.DeleteRun(ctx, run); err == nil {
			t.Fatalf("fail %d: a failed delete reported success", fail)
		}
		f.left, f.failQuery = -1, false
		if _, err := st.GetRun(ctx, "r1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("fail %d: the run is still there: %v", fail, err)
		}
		d, err := st.PersonData(ctx, "u7")
		if err != nil || len(d.Items) != len(f.items) {
			t.Fatalf("fail %d: found %d of the %d items left, err %v", fail, len(d.Items), len(f.items), err)
		}
	}
	f := &flakyDelete{fakeDynamo: newFake(), left: -1}
	st := New(f, "t")
	_ = st.PutRun(ctx, run)
	_ = st.PutProgress(ctx, "r1", model.Progress{EncounterID: "e1"})
	n := len(f.items)
	f.failTx = true
	if err := st.DeleteRun(ctx, run); err == nil || len(f.items) != n {
		t.Fatalf("the run wouldn't go: err %v, %d of %d items left, want them all", err, len(f.items), n)
	}
	f.failTx = false
	if err := st.DeleteRun(ctx, run); err != nil || len(f.items) != 0 {
		t.Fatalf("delete: %v, left %v", err, f.items)
	}
}
