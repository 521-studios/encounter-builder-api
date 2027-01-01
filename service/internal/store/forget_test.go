package store

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

// seedPerson gives sub two modules, a migrated game's main run and an unlinked run, through
// the store's own writers.
func seedPerson(t *testing.T, st *Store, sub, game string) {
	t.Helper()
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	mod, main, second := "m-"+sub, "main-"+sub, "r-"+sub
	must(st.PutModule(ctx, model.Module{ID: mod, OwnerSub: sub}))
	must(st.PutModule(ctx, model.Module{ID: "empty-" + sub, OwnerSub: sub}))
	must(st.PutModuleEncounter(ctx, mod, model.Encounter{ID: "e1"}))
	must(st.PutModuleChapter(ctx, mod, model.Chapter{ID: "c1"}))
	must(st.PutModuleSettings(ctx, mod, model.CampaignSettings{}))
	must(st.PutRun(ctx, model.Run{ID: main, ModuleID: mod, GMSub: sub, LetsRollGameID: game}))
	must(st.PutRun(ctx, model.Run{ID: second, ModuleID: mod, GMSub: sub}))
	must(st.PutProgress(ctx, main, model.Progress{EncounterID: "e1", Status: model.StatusReleased}))
	must(st.PutProgress(ctx, second, model.Progress{EncounterID: "e1"}))
	_, err := st.SetDefaultRun(ctx, game, main)
	must(err)
	// Shared with a guest, and an open invite; and they're a guest on the other person's module.
	other := map[string]string{"4": "42", "42": "4"}[sub]
	inv := model.Invite{ID: "used-" + sub, ModuleID: mod, ExpiresAt: time.Now().Add(time.Hour)}
	open := model.Invite{ID: "open-" + sub, ModuleID: mod, Name: "Sam", ExpiresAt: time.Now().Add(time.Hour)}
	must(st.CreateInvite(ctx, mod, inv, "Owner "+sub))
	must(st.AcceptInvite(ctx, inv, "guest-"+sub, model.Member{ID: "g", Name: "Guest of " + sub}))
	must(st.CreateInvite(ctx, mod, open, "Owner "+sub))
	mem, err := item(modulePK("m-"+other), memberSK+sub, model.Member{ID: "me", Name: "Me " + sub, Access: model.AccessRead})
	must(err)
	must(st.transact(ctx, put("t", mem), put("t", key(memberPK(sub), moduleSK+"m-"+other))))
	_, err = st.OpenModule(ctx, mod, model.OpenInput{Holder: "Owner " + sub, Reserved: []string{"Bell"}, Terms: model.OpenTerms}, time.Now())
	must(err)
	must(st.putPayload(ctx, st.key(game, "e1"), model.Encounter{ID: "e1"}))
	must(st.putPayload(ctx, st.chapterKey(game, "c1"), model.Chapter{ID: "c1"}))
	must(st.putPayload(ctx, key(campaignPK(game), settingsSK), model.CampaignSettings{}))
}

// flakyDelete fails one delete, after left have gone through, so a swallowed error shows.
type flakyDelete struct {
	*fakeDynamo
	left      int
	failQuery bool
	failTx    bool
}

func (f *flakyDelete) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, o ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if f.failTx {
		return nil, errors.New("throttled")
	}
	return f.fakeDynamo.TransactWriteItems(ctx, in, o...)
}

func (f *flakyDelete) Query(ctx context.Context, in *dynamodb.QueryInput, o ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	if f.failQuery {
		return nil, errors.New("throttled")
	}
	return f.fakeDynamo.Query(ctx, in, o...)
}

func (f *flakyDelete) DeleteItem(ctx context.Context, in *dynamodb.DeleteItemInput, o ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	if f.left == 0 {
		f.left = -1
		return nil, errors.New("throttled")
	}
	f.left--
	return f.fakeDynamo.DeleteItem(ctx, in, o...)
}

// Sub 4 and game 1 are prefixes of the other person's 42 and 12.
func TestForgetLeavesOnlyTheOtherPerson(t *testing.T) {
	ctx := context.Background()
	other := newFake()
	seedPerson(t, New(other, "t"), "42", "12")
	// Their run linked to the forgotten person's game keeps its pointer.
	guest := model.Run{ID: "guest", ModuleID: "m-42", GMSub: "42", LetsRollGameID: "1"}
	if err := New(other, "t").PutRun(ctx, guest); err != nil {
		t.Fatal(err)
	}

	full := newFake()
	seedPerson(t, New(full, "t"), "4", "1")
	// Theirs, linked to the other person's game: that game's main run and old copy stay.
	if err := New(full, "t").PutRun(ctx, model.Run{ID: "visitor", ModuleID: "m-4", GMSub: "4", LetsRollGameID: "12"}); err != nil {
		t.Fatal(err)
	}
	// 42's place on 4's module goes with the module.
	for _, k := range []string{"MODULE#m-4\x00MEMBER#42", "MEMBER#42\x00MODULE#m-4"} {
		full.items[k] = other.items[k]
		delete(other.items, k)
	}
	n := len(full.items)
	maps.Copy(full.items, other.items)

	for fail := 0; fail <= n; fail++ { // dying after any delete, a second go finishes the job
		f := &flakyDelete{fakeDynamo: &fakeDynamo{items: maps.Clone(full.items)}, left: fail}
		st := New(f, "t")
		d, err := st.PersonData(ctx, "4")
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(d.ImageIDs)
		if len(d.Items) != n || !slices.Equal(d.ImageIDs, []string{"1", "empty-4", "m-4"}) {
			t.Fatalf("found %d items of %d, images %v", len(d.Items), n, d.ImageIDs)
		}
		for _, it := range d.Items { // their copy of their data names nobody else
			about := it.PK + it.SK + string(it.Payload)
			names := strings.Contains(about, "guest-4") || strings.Contains(about, "Guest of") || strings.Contains(about, "Sam") || strings.Contains(about, "open-4") || strings.Contains(about, "MEMBER#42")
			if names != it.Others {
				t.Errorf("%s %s: others = %v", it.PK, it.SK, it.Others)
			}
		}
		if err := st.DeletePersonItems(ctx, d); (err != nil) != (fail < n) {
			t.Fatalf("fail after %d: err = %v", fail, err)
		}
		f.left = -1
		if d, err = st.PersonData(ctx, "4"); err != nil {
			t.Fatal(err)
		}
		if err := st.DeletePersonItems(ctx, d); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(f.items, other.items) {
			for k := range f.items {
				if other.items[k] == nil {
					t.Errorf("fail after %d: left %q", fail, k)
				}
			}
			t.Fatalf("fail after %d: %d items left, want the other person's %d", fail, len(f.items), len(other.items))
		}
	}
}

func TestPersonDataRefusesSomeoneElses(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		sub  string
		run  model.Run
		want string
	}{
		"another GM's run in their module": {"4", model.Run{ID: "x", ModuleID: "m-4", GMSub: "42"}, "another person GMs"},
		"no sub":                           {"", model.Run{ID: "x", ModuleID: "m", GMSub: "42"}, "no sub"},
	} {
		st := New(newFake(), "t")
		seedPerson(t, st, "4", "1")
		if err := st.PutRun(ctx, c.run); err != nil {
			t.Fatal(err)
		}
		if _, err := st.PersonData(ctx, c.sub); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// A stale pointer to what is now someone else's.
	for _, ptr := range [][2]string{{gmPK("4"), "RUN#main-42"}, {ownerPK("4"), "MODULE#empty-42"}} {
		f := newFake()
		seedPerson(t, New(f, "t"), "42", "12")
		f.items[ptr[0]+"\x00"+ptr[1]] = key(ptr[0], ptr[1])
		if _, err := New(f, "t").PersonData(ctx, "4"); err == nil || !strings.Contains(err.Error(), "has another") {
			t.Errorf("%v: err = %v", ptr, err)
		}
	}
}
