package migrate

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/521studios/encounter-builder-api/internal/store"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// mem is an in-memory DynamoDB with the conditions and transaction the store uses.
type mem struct {
	items map[string]map[string]types.AttributeValue
}

func str(av types.AttributeValue) string          { return av.(*types.AttributeValueMemberS).Value }
func ck(k map[string]types.AttributeValue) string { return str(k["pk"]) + "\x00" + str(k["sk"]) }

func (m *mem) PutItem(_ context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	if c := in.ConditionExpression; c != nil {
		cur := m.items[ck(in.Item)]
		if (strings.Contains(*c, "(pk)") && cur != nil) || cur["released"] != nil {
			return nil, &types.ConditionalCheckFailedException{}
		}
	}
	m.items[ck(in.Item)] = in.Item
	return &dynamodb.PutItemOutput{}, nil
}
func (m *mem) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return &dynamodb.GetItemOutput{Item: m.items[ck(in.Key)]}, nil
}
func (m *mem) DeleteItem(_ context.Context, in *dynamodb.DeleteItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	delete(m.items, ck(in.Key))
	return &dynamodb.DeleteItemOutput{}, nil
}
func (m *mem) Query(_ context.Context, in *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	pk, sk := str(in.ExpressionAttributeValues[":pk"]), str(in.ExpressionAttributeValues[":sk"])
	var out []map[string]types.AttributeValue
	for _, it := range m.items {
		if str(it["pk"]) == pk && strings.HasPrefix(str(it["sk"]), sk) {
			out = append(out, it)
		}
	}
	return &dynamodb.QueryOutput{Items: out}, nil
}
func (m *mem) TransactWriteItems(_ context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	for _, it := range in.TransactItems {
		m.items[ck(it.Put.Item)] = it.Put.Item
	}
	return &dynamodb.TransactWriteItemsOutput{}, nil
}

func (m *mem) count(prefix string) int {
	n := 0
	for k := range m.items {
		if strings.HasPrefix(k, prefix) {
			n++
		}
	}
	return n
}

var t0 = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func seed(t *testing.T, st *store.Store) []model.Encounter {
	t.Helper()
	ctx := context.Background()
	q := 18
	encs := []model.Encounter{
		{ID: "a1", CampaignID: "42", Name: "A1", Status: model.StatusPrepared, ChapterID: "c1", UpdatedAt: t0},
		{ID: "a2", CampaignID: "42", Name: "A2", Status: model.StatusReleased, ChapterID: "c1", UpdatedAt: t0,
			Content: []model.ContentItem{{ID: "t1", Type: model.ContentTreasure, Treasure: &model.TreasureLine{LineID: "L", Qty: 30, State: model.TreasureDestroyed, QtyMoving: &q}}},
			Kills:   map[string]model.Kill{"m:0": {}}},
	}
	for _, e := range encs {
		if err := st.Put(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	lvl := 3
	_ = st.PutChapter(ctx, model.Chapter{ID: "c1", CampaignID: "42", Name: "One", UpdatedAt: t0})
	_ = st.PutSettings(ctx, model.CampaignSettings{CampaignID: "42", PartyLevel: &lvl, UpdatedAt: &t0})
	return encs
}

func TestForwardCopiesAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	db := &mem{items: map[string]map[string]types.AttributeValue{}}
	st := store.New(db, "t")
	orig := seed(t, st)
	g := Game{ID: "42", GMSub: "u7", Name: "Abomination Vaults"}

	dry, err := Forward(ctx, st, g, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if dry.Encounters != 2 || dry.Progress != 2 || dry.Chapters != 1 || dry.Settings != 1 || !dry.Created {
		t.Fatalf("dry run report: %+v", dry)
	}
	if db.count("MODULE#")+db.count("RUN#")+db.count("LRGAME#") != 0 {
		t.Fatal("dry run wrote items")
	}

	rep, err := Forward(ctx, st, g, true, false)
	if err != nil {
		t.Fatal(err)
	}
	mid, rid := IDs("42")
	if rep.ModuleID != mid || rep.RunID != rid {
		t.Fatalf("ids = %s/%s", rep.ModuleID, rep.RunID)
	}
	if def, _ := st.DefaultRun(ctx, "42"); def != rid {
		t.Fatalf("default run = %q", def)
	}
	run, _ := st.GetRun(ctx, rid)
	if run.GMSub != "u7" || run.LetsRollGameID != "42" || run.PartyID != "42" || run.ModuleID != mid {
		t.Fatalf("run = %+v", run)
	}
	for _, want := range orig {
		a, _ := st.GetModuleEncounter(ctx, mid, want.ID)
		p, _ := st.GetProgress(ctx, rid, want.ID)
		got := model.MergeEncounter(a, p)
		got.CampaignID, got.Rev = "42", ""
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("merged %s differs:\n got %+v\nwant %+v", want.ID, got, want)
		}
	}
	// After the switch the API reads through store.Compat: every migrated encounter
	// must come back exactly as the old store served it.
	compat := store.NewCompat(db, "t")
	game := store.Scope{Module: mid, Run: rid, Mode: store.Progress}
	for _, want := range orig {
		got, err := compat.Get(ctx, game, want.ID)
		got.CampaignID, got.Rev = "42", "" // the /campaigns presenter names the game
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("compat %s = %+v, %v\nwant %+v", want.ID, got, err, want)
		}
	}
	if runs, _ := compat.ListModuleRuns(ctx, mid); len(runs) != 1 || runs[0] != rid {
		t.Fatalf("module runs = %v", runs)
	}
	// A run written before the module pointer existed gets it from Pointers alone.
	_, _ = db.DeleteItem(ctx, &dynamodb.DeleteItemInput{Key: map[string]types.AttributeValue{
		"pk": &types.AttributeValueMemberS{Value: "MODULE#" + mid}, "sk": &types.AttributeValueMemberS{Value: "RUN#" + rid}}})
	before := len(db.items)
	if _, err := Pointers(ctx, st, "42", true); err != nil {
		t.Fatal(err)
	}
	if runs, _ := compat.ListModuleRuns(ctx, mid); len(runs) != 1 || len(db.items) != before+1 {
		t.Fatalf("Pointers: runs=%v items %d→%d", runs, before, len(db.items))
	}
	if chs, _ := compat.ListChapters(ctx, game); len(chs) != 1 {
		t.Fatalf("compat chapters = %+v", chs)
	}
	if db.count("CAMPAIGN#42\x00") != 4 { // 2 encounters, 1 chapter, settings: untouched
		t.Fatalf("campaign items = %d", db.count("CAMPAIGN#42\x00"))
	}

	if _, err := Forward(ctx, st, g, true, false); err == nil {
		t.Fatal("a forward write to a migrated game must need force")
	}
	again, err := Forward(ctx, st, g, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if again.Encounters+again.Progress+again.Chapters+again.Settings != 0 || again.Created {
		t.Fatalf("rerun should write nothing: %+v", again)
	}
	if len(again.ModuleOnly) != 0 {
		t.Fatalf("module-only after a clean copy: %v", again.ModuleOnly)
	}

	// Deleted from the campaign after the copy: the module keeps it, and the report lists it.
	_ = st.Delete(ctx, "42", "a2")
	gone, _ := Forward(ctx, st, g, false, false)
	if len(gone.ModuleOnly) != 1 || !strings.HasPrefix(gone.ModuleOnly[0], "encounter a2") {
		t.Fatalf("module-only = %v", gone.ModuleOnly)
	}
	_ = st.Put(ctx, orig[1]) // restore for the late-write check below

	// A write on the old code after the first pass is picked up by a rerun.
	upd := orig[0]
	upd.Name, upd.UpdatedAt = "A1 renamed", t0.Add(time.Hour)
	_ = st.Put(ctx, upd)
	late, _ := Forward(ctx, st, g, true, true)
	if late.Encounters != 1 || late.Progress != 1 {
		t.Fatalf("late write report: %+v", late)
	}
	if a, _ := st.GetModuleEncounter(ctx, mid, "a1"); a.Name != "A1 renamed" {
		t.Fatalf("module a1 name = %q", a.Name)
	}
}

func TestReverseWritesNewerModuleStateBack(t *testing.T) {
	ctx := context.Background()
	db := &mem{items: map[string]map[string]types.AttributeValue{}}
	st := store.New(db, "t")
	seed(t, st)
	if _, err := Forward(ctx, st, Game{ID: "42", GMSub: "u7"}, true, false); err != nil {
		t.Fatal(err)
	}
	mid, rid := IDs("42")

	// After the switch: the GM renames a1 and completes it; a new encounter a3 exists.
	a, _ := st.GetModuleEncounter(ctx, mid, "a1")
	a.Name, a.UpdatedAt = "A1 new", t0.Add(2*time.Hour)
	_ = st.PutModuleEncounter(ctx, mid, a)
	_ = st.PutProgress(ctx, rid, model.Progress{EncounterID: "a1", Status: model.StatusComplete, UpdatedAt: t0.Add(2 * time.Hour)})
	_ = st.PutModuleEncounter(ctx, mid, model.Encounter{ID: "a3", Name: "A3", UpdatedAt: t0.Add(3 * time.Hour)})

	rep, err := Reverse(ctx, st, "42", true)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Encounters != 2 { // a1 newer, a3 new; a2 unchanged
		t.Fatalf("reverse report: %+v", rep)
	}
	e, _ := st.Get(ctx, "42", "a1")
	if e.Name != "A1 new" || e.Status != model.StatusComplete || e.CampaignID != "42" {
		t.Fatalf("a1 back in campaign = %+v", e)
	}
	if e3, err := st.Get(ctx, "42", "a3"); err != nil || e3.Status != model.StatusPrepared {
		t.Fatalf("a3 = %+v, %v", e3, err)
	}
}
