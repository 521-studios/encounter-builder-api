package store

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// fakeDynamo is an in-memory DynamoAPI keyed by "pk\x00sk".
type fakeDynamo struct {
	items      map[string]map[string]types.AttributeValue
	beforeEdit func()     // runs just before a conditional edit is checked, as another save would
	mu         sync.Mutex // CopyModule puts many at once
}

func newFake() *fakeDynamo {
	return &fakeDynamo{items: map[string]map[string]types.AttributeValue{}}
}

func s(av types.AttributeValue) string { return av.(*types.AttributeValueMemberS).Value }

func compositeKey(k map[string]types.AttributeValue) string {
	return s(k["pk"]) + "\x00" + s(k["sk"])
}

func (f *fakeDynamo) PutItem(_ context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Conditions: attribute_not_exists(#released) (the released guard) or
	// attribute_not_exists(pk) (create-only).
	if c := in.ConditionExpression; c != nil {
		cur := f.items[compositeKey(in.Item)]
		if *c == "payload = :was" { // EditModuleEncounter
			if f.beforeEdit != nil {
				f.beforeEdit()
				cur = f.items[compositeKey(in.Item)]
			}
			if cur == nil || !reflect.DeepEqual(cur["payload"], in.ExpressionAttributeValues[":was"]) {
				return nil, &types.ConditionalCheckFailedException{}
			}
		} else if name := in.ExpressionAttributeNames["#unless"]; name != "" {
			if cur[name] != nil {
				return nil, &types.ConditionalCheckFailedException{}
			}
		} else if (strings.Contains(*c, "(pk)") && cur != nil) || cur["released"] != nil {
			return nil, &types.ConditionalCheckFailedException{}
		}
	}
	f.items[compositeKey(in.Item)] = in.Item
	return &dynamodb.PutItemOutput{}, nil
}

// TransactWriteItems applies puts all-or-nothing; the only condition sent is the
// released guard.
func (f *fakeDynamo) TransactWriteItems(_ context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	// All-or-nothing: check every condition (the released guard, or attribute_exists(pk)) first.
	reasons := make([]types.CancellationReason, len(in.TransactItems))
	failed := false
	for i, it := range in.TransactItems {
		var k map[string]types.AttributeValue
		var cond *string
		switch {
		case it.Put != nil:
			k, cond = it.Put.Item, it.Put.ConditionExpression
		case it.ConditionCheck != nil:
			k, cond = it.ConditionCheck.Key, it.ConditionCheck.ConditionExpression
		case it.Delete != nil:
			k, cond = it.Delete.Key, it.Delete.ConditionExpression
		}
		code := "None"
		var cur map[string]types.AttributeValue
		if cond != nil {
			cur = f.items[compositeKey(k)]
		}
		if cond != nil && ((strings.Contains(*cond, "attribute_exists(pk)") && cur == nil) || (strings.Contains(*cond, "released") && cur["released"] != nil)) {
			code, failed = "ConditionalCheckFailed", true
		}
		var vals map[string]types.AttributeValue
		if it.Put != nil {
			vals = it.Put.ExpressionAttributeValues
		} else if it.Delete != nil {
			vals = it.Delete.ExpressionAttributeValues
		}
		if cond != nil && strings.Contains(*cond, "attribute_not_exists(pk)") && cur != nil {
			code, failed = "ConditionalCheckFailed", true
		}
		if vals[":was"] != nil && !reflect.DeepEqual(cur["payload"], vals[":was"]) {
			code, failed = "ConditionalCheckFailed", true
		}
		reasons[i] = types.CancellationReason{Code: aws.String(code)}
	}
	if failed {
		return nil, &types.TransactionCanceledException{CancellationReasons: reasons}
	}
	for _, it := range in.TransactItems {
		switch {
		case it.Put != nil:
			f.items[compositeKey(it.Put.Item)] = it.Put.Item
		case it.Delete != nil:
			delete(f.items, compositeKey(it.Delete.Key))
		}
	}
	return &dynamodb.TransactWriteItemsOutput{}, nil
}

func (f *fakeDynamo) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return &dynamodb.GetItemOutput{Item: maps.Clone(f.items[compositeKey(in.Key)])}, nil
}

func (f *fakeDynamo) DeleteItem(_ context.Context, in *dynamodb.DeleteItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	delete(f.items, compositeKey(in.Key))
	return &dynamodb.DeleteItemOutput{}, nil
}

func (f *fakeDynamo) Query(_ context.Context, in *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	pk := s(in.ExpressionAttributeValues[":pk"])
	skPrefix := ""
	if v := in.ExpressionAttributeValues[":sk"]; v != nil {
		skPrefix = s(v)
	}
	var out []map[string]types.AttributeValue
	for _, item := range f.items {
		if s(item["pk"]) == pk && strings.HasPrefix(s(item["sk"]), skPrefix) {
			out = append(out, item)
		}
	}
	// In sk order, two to a page, so a caller that reads only the first page is caught.
	slices.SortFunc(out, func(a, b map[string]types.AttributeValue) int { return strings.Compare(s(a["sk"]), s(b["sk"])) })
	if in.ExclusiveStartKey != nil {
		out = slices.DeleteFunc(out, func(it map[string]types.AttributeValue) bool { return s(it["sk"]) <= s(in.ExclusiveStartKey["sk"]) })
	}
	res := &dynamodb.QueryOutput{Items: out}
	if len(out) > 2 {
		res.Items, res.LastEvaluatedKey = out[:2], key(pk, s(out[1]["sk"]))
	}
	return res, nil
}

func sampleEncounter() model.Encounter {
	return model.Encounter{
		ID:         "enc-1",
		CampaignID: "game-42",
		Name:       "Goblin Ambush",
		Status:     model.StatusPrepared,
		Monsters: []model.MonsterEntry{{
			Ref:        model.ContentRef{GameID: "abc123"},
			Count:      3,
			Adjustment: model.AdjustmentWeak,
		}},
		Hazards: []model.MonsterEntry{{
			Ref:      model.ContentRef{GameID: "Hazards:42"},
			Count:    2,
			Nickname: "Web Lurker Noose",
		}},
		Afflictions: []model.MonsterEntry{{
			Ref:   model.ContentRef{GameID: "Diseases:18"},
			Count: 1,
		}},
		Treasure: []model.TreasureLine{{
			LineID:    "t1",
			Ref:       model.ContentRef{JSON: json.RawMessage(`{"name":"fireball scroll"}`)},
			Qty:       1,
			Masked:    true,
			MaskLabel: "unidentified scroll",
			SaleClass: model.SaleNormal,
			State:     model.TreasureIntact,
		}},
		Currency:  model.Currency{GP: 15},
		CreatedAt: time.Now().UTC().Truncate(time.Second),
		UpdatedAt: time.Now().UTC().Truncate(time.Second),
	}
}

func TestStore_PutGetRoundTrip(t *testing.T) {
	st := New(newFake(), "test-table")
	ctx := context.Background()
	want := sampleEncounter()

	if err := st.Put(ctx, want); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, err := st.Get(ctx, want.CampaignID, want.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	got.Rev = "" // of the answer, not stored
	// Full-fidelity round trip through the JSON payload, incl. contentRefs.
	wantJSON, _ := json.Marshal(want)
	gotJSON, _ := json.Marshal(got)
	if string(wantJSON) != string(gotJSON) {
		t.Fatalf("round trip mismatch:\n want %s\n got  %s", wantJSON, gotJSON)
	}
}

// 554x: released is one-way at the store: a non-released Put over a released
// item is refused, while a released Put (the push receipt) still lands.
func TestStore_PutNeverUnreleases(t *testing.T) {
	st := New(newFake(), "test-table")
	ctx := context.Background()
	enc := sampleEncounter()
	enc.Status = model.StatusReleased
	if err := st.Put(ctx, enc); err != nil {
		t.Fatalf("release Put: %v", err)
	}
	if err := st.Put(ctx, enc); err != nil {
		t.Fatalf("re-Put released: %v", err)
	}
	stale := enc
	stale.Status = model.StatusComplete
	if err := st.Put(ctx, stale); !errors.Is(err, ErrReleased) {
		t.Fatalf("stale Put err = %v, want ErrReleased", err)
	}
	if got, _ := st.Get(ctx, enc.CampaignID, enc.ID); got.Status != model.StatusReleased {
		t.Fatalf("status after stale Put = %q, want released", got.Status)
	}
}

func TestStore_GetNotFound(t *testing.T) {
	st := New(newFake(), "test-table")
	if _, err := st.Get(context.Background(), "game-42", "missing"); err != ErrNotFound {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestStore_ListScopedToCampaign(t *testing.T) {
	st := New(newFake(), "test-table")
	ctx := context.Background()
	a := sampleEncounter()
	b := sampleEncounter()
	b.ID = "enc-2"
	other := sampleEncounter()
	other.ID = "enc-3"
	other.CampaignID = "game-99" // different campaign
	for _, e := range []model.Encounter{a, b, other} {
		if err := st.Put(ctx, e); err != nil {
			t.Fatalf("Put: %v", err)
		}
	}

	list, err := st.List(ctx, "game-42")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("List returned %d, want 2 (must not leak the other campaign)", len(list))
	}
	for _, e := range list {
		if e.CampaignID != "game-42" {
			t.Fatalf("List leaked campaign %s", e.CampaignID)
		}
	}
}

// pagingDynamo returns items one-per-page with a LastEvaluatedKey until the
// last, to exercise List's pagination loop.
type pagingDynamo struct {
	pages []map[string]types.AttributeValue
	calls int
}

func (p *pagingDynamo) PutItem(context.Context, *dynamodb.PutItemInput, ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	return &dynamodb.PutItemOutput{}, nil
}
func (p *pagingDynamo) GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return &dynamodb.GetItemOutput{}, nil
}
func (p *pagingDynamo) DeleteItem(context.Context, *dynamodb.DeleteItemInput, ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	return &dynamodb.DeleteItemOutput{}, nil
}
func (p *pagingDynamo) Query(_ context.Context, in *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	idx := 0
	if in.ExclusiveStartKey != nil {
		idx = int(in.ExclusiveStartKey["n"].(*types.AttributeValueMemberN).Value[0] - '0')
	}
	p.calls++
	out := &dynamodb.QueryOutput{Items: []map[string]types.AttributeValue{p.pages[idx]}}
	if idx+1 < len(p.pages) {
		out.LastEvaluatedKey = map[string]types.AttributeValue{
			"n": &types.AttributeValueMemberN{Value: string(rune('0' + idx + 1))},
		}
	}
	return out, nil
}

func TestStore_ListPaginates(t *testing.T) {
	mk := func(id string) map[string]types.AttributeValue {
		e := sampleEncounter()
		e.ID = id
		payload, _ := json.Marshal(e)
		return map[string]types.AttributeValue{
			"pk":      &types.AttributeValueMemberS{Value: campaignPK(e.CampaignID)},
			"sk":      &types.AttributeValueMemberS{Value: encounterSK(id)},
			"payload": &types.AttributeValueMemberS{Value: string(payload)},
		}
	}
	db := &pagingDynamo{pages: []map[string]types.AttributeValue{mk("a"), mk("b"), mk("c")}}
	got, err := New(db, "t").List(context.Background(), "game-42")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("List returned %d across pages, want 3", len(got))
	}
	if db.calls != 3 {
		t.Fatalf("issued %d queries, want 3 (one per page)", db.calls)
	}
}

func TestStore_ListEmptyIsNonNil(t *testing.T) {
	got, err := New(newFake(), "t").List(context.Background(), "no-such-campaign")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got == nil {
		t.Fatal("List returned nil for an empty campaign; must be non-nil so it encodes as [] not null")
	}
	if len(got) != 0 {
		t.Fatalf("List len = %d, want 0", len(got))
	}
}

// TestStore_DecodesLegacyEncounter proves back-compat: a payload written before
// the v2 fields existed (no chapter_id / description) still decodes, with those
// fields as their zero values — so old encounters keep working after the upgrade.
func TestStore_DecodesLegacyEncounter(t *testing.T) {
	fake := newFake()
	st := New(fake, "test-table")
	ctx := context.Background()

	// A legacy item: full encounter JSON minus the v2 fields.
	legacy := `{"id":"enc-old","campaign_id":"game-42","name":"Old Fight","status":"draft","monsters":[],"treasure":[],"currency":{"cp":0,"sp":0,"gp":5,"pp":0},"created_at":"2020-01-01T00:00:00Z","updated_at":"2020-01-01T00:00:00Z"}`
	fake.items[campaignPK("game-42")+"\x00"+encounterSK("enc-old")] = map[string]types.AttributeValue{
		"pk":      &types.AttributeValueMemberS{Value: campaignPK("game-42")},
		"sk":      &types.AttributeValueMemberS{Value: encounterSK("enc-old")},
		"payload": &types.AttributeValueMemberS{Value: legacy},
	}

	got, err := st.Get(ctx, "game-42", "enc-old")
	if err != nil {
		t.Fatalf("Get legacy: %v", err)
	}
	if got.Name != "Old Fight" || got.Currency.GP != 5 {
		t.Fatalf("legacy decode lost fields: %+v", got)
	}
	if got.ChapterID != "" || got.Description != "" {
		t.Fatalf("v2 fields should default to empty on a legacy row: chapter=%q desc=%q", got.ChapterID, got.Description)
	}
}

func TestStore_Delete(t *testing.T) {
	st := New(newFake(), "test-table")
	ctx := context.Background()
	e := sampleEncounter()
	_ = st.Put(ctx, e)
	if err := st.Delete(ctx, e.CampaignID, e.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := st.Get(ctx, e.CampaignID, e.ID); err != ErrNotFound {
		t.Fatalf("after delete, Get err = %v, want ErrNotFound", err)
	}
}

// Settings are a per-campaign singleton: PutSettings then GetSettings round-trips,
// GetSettings returns ErrNotFound when none saved, and the settings item does not
// leak into encounter/chapter list Queries (it isn't a prefixed range key).
func TestStore_SettingsRoundTripAndNotFound(t *testing.T) {
	fake := newFake()
	st := New(fake, "test-table")
	ctx := context.Background()

	if _, err := st.GetSettings(ctx, "g1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetSettings unset = %v, want ErrNotFound", err)
	}

	lvl, size := 7, 5
	if err := st.PutSettings(ctx, model.CampaignSettings{CampaignID: "g1", PartyLevel: &lvl, PartySize: &size}); err != nil {
		t.Fatalf("PutSettings: %v", err)
	}
	got, err := st.GetSettings(ctx, "g1")
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	if got.PartyLevel == nil || *got.PartyLevel != 7 || got.PartySize == nil || *got.PartySize != 5 {
		t.Fatalf("settings round-trip = %+v, want level 7 size 5", got)
	}

	// The singleton must not surface in encounter/chapter lists.
	encs, err := st.List(ctx, "g1")
	if err != nil || len(encs) != 0 {
		t.Fatalf("List picked up the settings item: len=%d err=%v", len(encs), err)
	}
	chs, err := st.ListChapters(ctx, "g1")
	if err != nil || len(chs) != 0 {
		t.Fatalf("ListChapters picked up the settings item: len=%d err=%v", len(chs), err)
	}
}
