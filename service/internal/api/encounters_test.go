package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lestrrat-go/jwx/v2/jwt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/521studios/encounter-builder-api/internal/auth"
	"github.com/521studios/encounter-builder-api/internal/letsroll"
	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/521studios/encounter-builder-api/internal/partytreasure"
	"github.com/521studios/encounter-builder-api/internal/store"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/go-chi/chi/v5"
)

// --- in-memory DynamoAPI (mirrors store's own test fake) ---

type memDynamo struct {
	items map[string]map[string]types.AttributeValue
	// afterGet, when set, runs once after the next GetItem: a write that lands
	// between a handler's load and its Put.
	afterGet func()
	// onGet, when set, runs after every GetItem with its sk.
	onGet    func(sk string)
	queryErr error
	// putErr, when set, can fail a PutItem (a module copy's).
	putErr func(k string) error
	// beforeTx, when set, runs once before the next transaction: one that lands first.
	beforeTx func()
	mu       sync.Mutex // a copy puts many at once
}

// maybeStale refuses a read of who may see a module, or of what a delete sweeps, that
// DynamoDB could answer from before the last write.
func maybeStale(pk string, consistent *bool) error {
	if !aws.ToBool(consistent) && (strings.HasPrefix(pk, "MODULE#") || strings.HasPrefix(pk, "MEMBER#") || strings.HasPrefix(pk, "INVITE#") || pk == "OPEN") {
		return errors.New("not a consistent read: " + pk)
	}
	return nil
}

func newMem() *memDynamo {
	return &memDynamo{items: map[string]map[string]types.AttributeValue{}}
}
func av(v types.AttributeValue) string            { return v.(*types.AttributeValueMemberS).Value }
func ck(k map[string]types.AttributeValue) string { return av(k["pk"]) + "\x00" + av(k["sk"]) }

func (m *memDynamo) PutItem(_ context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.putErr != nil {
		if err := m.putErr(ck(in.Item)); err != nil {
			return nil, err
		}
	}
	// Conditions: attribute_not_exists(#released) (the released guard),
	// attribute_not_exists(pk) (create-only) or payload = :was (an edit).
	if c := in.ConditionExpression; c != nil {
		cur := m.items[ck(in.Item)]
		if was, edit := in.ExpressionAttributeValues[":was"]; edit {
			if !reflect.DeepEqual(cur["payload"], was) {
				return nil, &types.ConditionalCheckFailedException{}
			}
		} else if (strings.Contains(*c, "(pk)") && cur != nil) || cur["released"] != nil {
			return nil, &types.ConditionalCheckFailedException{}
		}
	}
	m.items[ck(in.Item)] = in.Item
	return &dynamodb.PutItemOutput{}, nil
}
func (m *memDynamo) TransactWriteItems(_ context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if f := m.beforeTx; f != nil {
		m.beforeTx = nil
		f()
	}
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
			cur = m.items[ck(k)]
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
			m.items[ck(it.Put.Item)] = it.Put.Item
		case it.Delete != nil:
			delete(m.items, ck(it.Delete.Key))
		}
	}
	return &dynamodb.TransactWriteItemsOutput{}, nil
}
func (m *memDynamo) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if err := maybeStale(av(in.Key["pk"]), in.ConsistentRead); err != nil {
		return nil, err
	}
	out := &dynamodb.GetItemOutput{Item: maps.Clone(m.items[ck(in.Key)])}
	if f := m.afterGet; f != nil && strings.HasPrefix(av(in.Key["sk"]), "PROGRESS#") {
		m.afterGet = nil
		f()
	}
	if m.onGet != nil {
		m.onGet(av(in.Key["sk"]))
	}
	return out, nil
}
func (m *memDynamo) DeleteItem(_ context.Context, in *dynamodb.DeleteItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	delete(m.items, ck(in.Key))
	return &dynamodb.DeleteItemOutput{}, nil
}
func (m *memDynamo) Query(_ context.Context, in *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	if m.queryErr != nil {
		return nil, m.queryErr
	}
	pk := av(in.ExpressionAttributeValues[":pk"])
	if err := maybeStale(pk, in.ConsistentRead); err != nil {
		return nil, err
	}
	prefix := ""
	if v := in.ExpressionAttributeValues[":sk"]; v != nil {
		prefix = av(v)
	}
	var out []map[string]types.AttributeValue
	for _, it := range m.items {
		if av(it["pk"]) == pk && strings.HasPrefix(av(it["sk"]), prefix) {
			out = append(out, it)
		}
	}
	return &dynamodb.QueryOutput{Items: out}, nil
}

// game is a module u7 owns with a run of it linked to lets-roll game g1 (party
// g1) and made g1's default run, the way cmd/migrate leaves a migrated campaign.
// enc is the module's encounters (authored content); runEnc the run's (merged
// with play state, writes play state only).
type game struct {
	me            http.Handler
	modID, runID  string
	enc, runEnc   string
	chs, settings string
}

func newGame(t *testing.T, h *handler) game {
	t.Helper()
	me := moduleRoutes(h, "u7")
	m := decodeJSON[model.Module](t, do(t, me, http.MethodPost, "/api/app/modules", `{"name":"Test"}`))
	run := decodeJSON[model.Run](t, do(t, me, http.MethodPost, "/api/app/runs", `{"module_id":"`+m.ID+`"}`))
	if rec := do(t, me, http.MethodPut, "/api/app/runs/"+run.ID, `{"lets_roll_game_id":"g1","party_id":"g1"}`); rec.Code != http.StatusOK {
		t.Fatalf("link run to g1 = %d %s", rec.Code, rec.Body)
	}
	if _, err := h.cfg.Store.SetDefaultRun(context.Background(), "g1", run.ID); err != nil {
		t.Fatal(err)
	}
	mod := "/api/app/modules/" + m.ID
	return game{me: me, modID: m.ID, runID: run.ID, enc: mod + "/encounters", runEnc: "/api/app/runs/" + run.ID + "/encounters",
		chs: mod + "/chapters", settings: mod + "/settings"}
}

// g1 is the store scope of the test game "g1" (newGame must have run): both
// halves of its module and run, the way the store resolves a game.
func g1(t *testing.T, h *handler) store.Scope {
	t.Helper()
	ctx := context.Background()
	runID, err := h.cfg.Store.DefaultRun(ctx, "g1")
	if err != nil {
		t.Fatal(err)
	}
	run, err := h.cfg.Store.GetRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	return store.Scope{Module: run.ModuleID, Run: run.ID, Mode: store.Progress}
}

// seedEnc writes both halves of an encounter into g1: the module copy, then the run's progress.
func seedEnc(t *testing.T, h *handler, enc model.Encounter) error {
	t.Helper()
	sc := g1(t, h)
	if err := h.cfg.Store.Put(context.Background(), store.Scope{Module: sc.Module, Mode: store.Authored}, enc); err != nil {
		return err
	}
	return h.cfg.Store.Put(context.Background(), sc, enc)
}

// gmServer returns a lets-roll stub that reports the given GM status, or a raw
// status code when statusCode != 0.
func gmServer(t *testing.T, amGM bool, statusCode int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if statusCode != 0 {
			w.WriteHeader(statusCode)
			return
		}
		// lets-roll answers the game asked for (FetchGame refuses any other).
		id, _ := json.Marshal(strings.TrimPrefix(r.URL.Path, "/api/v1/games/"))
		_ = json.NewEncoder(w).Encode(letsroll.Game{ID: id, Name: "Camp", AmGM: amGM})
	}))
}

func newHandler(t *testing.T, amGM bool, status int) (*handler, *memDynamo) {
	t.Helper()
	srv := gmServer(t, amGM, status)
	t.Cleanup(srv.Close)
	mem := newMem()
	return &handler{cfg: Config{
		Env:   "test",
		Store: store.NewCompat(mem, "t"),
		Games: letsroll.New(srv.URL),
	}}, mem
}

// closeOut marks an encounter complete in the store: release requires a
// closed-out encounter (we5k.2.5), and a PUT would replace its content.
func closeOut(t *testing.T, h *handler, id string) {
	t.Helper()
	enc, err := h.cfg.Store.Get(context.Background(), g1(t, h), id)
	if err != nil {
		t.Fatalf("closeOut get: %v", err)
	}
	enc.Status = model.StatusComplete
	if err := seedEnc(t, h, enc); err != nil {
		t.Fatalf("closeOut put: %v", err)
	}
}

func do(t *testing.T, router http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, r)
	return rec
}

func TestCreate_ThenGetAndList(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me

	rec := do(t, router, http.MethodPost, g.enc, `{"name":"Goblins","currency":{"gp":10}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var created model.Encounter
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if created.ID == "" || created.ModuleID != g.modID || created.CampaignID != "" || created.RunID != "" || created.Status != "" {
		t.Fatalf("server-owned fields wrong: %+v (a module answer has no play state)", created)
	}

	// The run reads the module's encounter merged with its play state: prepared.
	rec = do(t, router, http.MethodGet, g.runEnc+"/"+created.ID, "")
	if got := decodeJSON[model.Encounter](t, rec); rec.Code != http.StatusOK || got.Status != model.StatusPrepared || got.RunID != g.runID || got.ModuleID != g.modID || got.CampaignID != "" {
		t.Fatalf("run get = %d %+v, want 200, prepared", rec.Code, got)
	}
	for _, path := range []string{g.enc, g.runEnc} {
		rec = do(t, router, http.MethodGet, path, "")
		var list []model.Encounter
		_ = json.Unmarshal(rec.Body.Bytes(), &list)
		if len(list) != 1 {
			t.Fatalf("list %s len = %d, want 1", path, len(list))
		}
	}
}

func TestCreate_PersistsXPAwards(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me

	body := `{"name":"Visitor's Reading Room","xp_awards":[{"amount":30,"reason":"gained Augrael as an ally"}]}`
	rec := do(t, router, http.MethodPost, g.enc, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var created model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	rec = do(t, router, http.MethodGet, g.enc+"/"+created.ID, "")
	var got model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if len(got.XPAwards) != 1 || got.XPAwards[0].Amount != 30 || got.XPAwards[0].Reason != "gained Augrael as an ally" {
		t.Fatalf("xp_awards round-trip wrong: %+v", got.XPAwards)
	}

	// A routine edit (PUT) must carry xp_awards, not silently wipe them.
	rec = do(t, router, http.MethodPut, g.enc+"/"+created.ID,
		`{"name":"Visitor's Reading Room","xp_awards":[{"amount":45,"reason":"quest milestone"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	var updated model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if len(updated.XPAwards) != 1 || updated.XPAwards[0].Amount != 45 || updated.XPAwards[0].Reason != "quest milestone" {
		t.Fatalf("update wiped/dropped xp_awards: %+v", updated.XPAwards)
	}

	// amount < 1 is rejected
	rec = do(t, router, http.MethodPost, g.enc, `{"name":"x","xp_awards":[{"reason":"no amount"}]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("zero-amount award = %d, want 400", rec.Code)
	}
}

func TestCreate_PersistsTextBlocks(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me

	// text_blocks must pass the strict (DisallowUnknownFields) decoder and round-trip
	// verbatim. A migrated block is untitled (title omitted); a named block keeps its title.
	body := `{"name":"A2 Decrepit Drawbridge","text_blocks":[{"body":"The bridge sags over the moat."},{"title":"Tactics","body":"It collapses on the third crossing."}]}`
	rec := do(t, router, http.MethodPost, g.enc, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var created model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	rec = do(t, router, http.MethodGet, g.enc+"/"+created.ID, "")
	var got model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if len(got.TextBlocks) != 2 || got.TextBlocks[0].Title != "" || got.TextBlocks[0].Body != "The bridge sags over the moat." || got.TextBlocks[1].Title != "Tactics" {
		t.Fatalf("text_blocks round-trip wrong: %+v", got.TextBlocks)
	}

	// A routine edit (PUT) must carry text_blocks, not silently wipe them.
	rec = do(t, router, http.MethodPut, g.enc+"/"+created.ID,
		`{"name":"A2 Decrepit Drawbridge","text_blocks":[{"body":"Rebuilt sturdier."}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	var updated model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if len(updated.TextBlocks) != 1 || updated.TextBlocks[0].Body != "Rebuilt sturdier." {
		t.Fatalf("update wiped/dropped text_blocks: %+v", updated.TextBlocks)
	}
}

func TestCreate_PersistsChallengeBlocks(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me

	// challenge_blocks (the Challenges-tab markdown, separate from text_blocks) must pass
	// the strict decoder and round-trip, and survive a routine PUT.
	body := `{"name":"A1 Damp Entrance","challenge_blocks":[{"title":"Tactics","body":"Three mitflits lurk above the cobwebs."}]}`
	rec := do(t, router, http.MethodPost, g.enc, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var created model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	rec = do(t, router, http.MethodGet, g.enc+"/"+created.ID, "")
	var got model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if len(got.ChallengeBlocks) != 1 || got.ChallengeBlocks[0].Title != "Tactics" || got.ChallengeBlocks[0].Body != "Three mitflits lurk above the cobwebs." {
		t.Fatalf("challenge_blocks round-trip wrong: %+v", got.ChallengeBlocks)
	}

	rec = do(t, router, http.MethodPut, g.enc+"/"+created.ID,
		`{"name":"A1 Damp Entrance","challenge_blocks":[{"body":"They flee when bloodied."}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	var updated model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if len(updated.ChallengeBlocks) != 1 || updated.ChallengeBlocks[0].Body != "They flee when bloodied." {
		t.Fatalf("update wiped/dropped challenge_blocks: %+v", updated.ChallengeBlocks)
	}
}

func TestCreate_PersistsChallengesInOrder(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me

	// A mixed, interleaved challenges list must round-trip verbatim IN ORDER (monster,
	// markdown, skill_check) and survive a PUT.
	body := `{"name":"A1 Damp Entrance","challenges":[
		{"id":"c1","type":"monster","monster":{"ref":{"game_id":"Monsters:mitflit"},"count":3,"adjustment":"none"}},
		{"id":"c2","type":"markdown","markdown":{"title":"Tactics","body":"They lurk above the cobwebs."}},
		{"id":"c3","type":"skill_check","skill_check":{"skill":"Perception","dc":12}}
	]}`
	rec := do(t, router, http.MethodPost, g.enc, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var created model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	rec = do(t, router, http.MethodGet, g.enc+"/"+created.ID, "")
	var got model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if len(got.Challenges) != 3 {
		t.Fatalf("challenges round-trip wrong length: %+v", got.Challenges)
	}
	if got.Challenges[0].Type != model.ChallengeMonster || got.Challenges[0].Monster == nil || got.Challenges[0].Monster.Count != 3 {
		t.Fatalf("challenge[0] monster wrong: %+v", got.Challenges[0])
	}
	if got.Challenges[1].Type != model.ChallengeMarkdown || got.Challenges[1].Markdown == nil || got.Challenges[1].Markdown.Title != "Tactics" {
		t.Fatalf("challenge[1] markdown wrong: %+v", got.Challenges[1])
	}
	if got.Challenges[2].Type != model.ChallengeSkillCheck || got.Challenges[2].SkillCheck == nil || got.Challenges[2].SkillCheck.DC != 12 {
		t.Fatalf("challenge[2] skill_check wrong: %+v", got.Challenges[2])
	}

	rec = do(t, router, http.MethodPut, g.enc+"/"+created.ID,
		`{"name":"A1 Damp Entrance","challenges":[{"id":"c9","type":"markdown","markdown":{"body":"Rewritten."}}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	var updated model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if len(updated.Challenges) != 1 || updated.Challenges[0].Markdown == nil || updated.Challenges[0].Markdown.Body != "Rewritten." {
		t.Fatalf("update wiped/dropped challenges: %+v", updated.Challenges)
	}
}

func TestCreate_RejectsInvalidChallenge(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me

	// A monster challenge with no ref must be rejected (strict, like a legacy monster row).
	rec := do(t, router, http.MethodPost, g.enc,
		`{"name":"bad","challenges":[{"id":"c1","type":"monster","monster":{"count":1}}]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty-ref monster challenge: got %d, want 400; body=%s", rec.Code, rec.Body)
	}
	// An unknown challenge type must be rejected.
	rec = do(t, router, http.MethodPost, g.enc,
		`{"name":"bad","challenges":[{"id":"c1","type":"trap"}]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid challenge type: got %d, want 400; body=%s", rec.Code, rec.Body)
	}
	// A skill_check challenge missing its DC must be rejected (mirrors the legacy rule).
	rec = do(t, router, http.MethodPost, g.enc,
		`{"name":"bad","challenges":[{"id":"c1","type":"skill_check","skill_check":{"skill":"Perception"}}]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("skill_check missing dc: got %d, want 400; body=%s", rec.Code, rec.Body)
	}
	// A typed challenge with no matching payload must be rejected (e.g. markdown with none).
	rec = do(t, router, http.MethodPost, g.enc,
		`{"name":"bad","challenges":[{"id":"c1","type":"markdown"}]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("markdown with nil payload: got %d, want 400; body=%s", rec.Code, rec.Body)
	}
}

func TestCreate_PersistsContentInOrder(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me

	// The unified "Encounter" content list mixes every type and must round-trip IN ORDER.
	body := `{"name":"A1 Damp Entrance","content":[
		{"id":"c1","type":"box_text","markdown":{"body":"Swaths of mildew cover the walls."}},
		{"id":"c2","type":"monster","monster":{"ref":{"game_id":"Monsters:mitflit"},"count":3,"adjustment":"none"}},
		{"id":"c3","type":"skill_check","skill_check":{"skill":"Perception","dc":12}},
		{"id":"c4","type":"pool","pool":{"name":"Altar","gate":{"skill":"Perception","dc":18}}},
		{"id":"c5","type":"treasure","treasure":{"ref":{"game_id":"Weapons:1"},"qty":1}},
		{"id":"c6","type":"coin","coin":{"gp":12}},
		{"id":"c7","type":"xp_award","xp_award":{"amount":30,"reason":"ally"}},
		{"id":"c8","type":"reward","reward":{"kind":"information","label":"Belcorra's history"}}
	]}`
	rec := do(t, router, http.MethodPost, g.enc, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var created model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	rec = do(t, router, http.MethodGet, g.enc+"/"+created.ID, "")
	var got model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if len(got.Content) != 8 {
		t.Fatalf("content round-trip wrong length: %+v", got.Content)
	}
	types := make([]model.ContentType, len(got.Content))
	for i, c := range got.Content {
		types[i] = c.Type
	}
	want := []model.ContentType{"box_text", "monster", "skill_check", "pool", "treasure", "coin", "xp_award", "reward"}
	for i := range want {
		if types[i] != want[i] {
			t.Fatalf("content order wrong at %d: got %v want %v", i, types, want)
		}
	}
	if got.Content[3].Pool == nil || got.Content[3].Pool.Gate == nil || got.Content[3].Pool.Gate.DC != 18 {
		t.Fatalf("pool payload wrong: %+v", got.Content[3])
	}
	if got.Content[5].Coin == nil || got.Content[5].Coin.GP != 12 {
		t.Fatalf("coin payload wrong: %+v", got.Content[5])
	}

	rec = do(t, router, http.MethodPut, g.enc+"/"+created.ID,
		`{"name":"A1 Damp Entrance","content":[{"id":"c9","type":"markdown","markdown":{"body":"Rewritten."}}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	var updated model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if len(updated.Content) != 1 || updated.Content[0].Markdown == nil || updated.Content[0].Markdown.Body != "Rewritten." {
		t.Fatalf("update wiped/dropped content: %+v", updated.Content)
	}
}

func TestCreate_RejectsInvalidContent(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me
	// Content items save in-progress work: completeness (a ref, a skill, a label, a
	// DC) is NEVER required at save time. Only STRUCTURAL problems reject: unknown
	// type, missing payload, negative numbers, invalid enums. A completeness check is
	// planned for the release (draft→done) path — see bd rvd4 — not this save path.
	cases := []string{
		`{"name":"x","content":[{"id":"1","type":"bogus"}]}`,                                                                                                  // unknown type
		`{"name":"x","content":[{"id":"1","type":"coin","coin":{"gp":-1}}]}`,                                                                                  // negative coin
		`{"name":"x","content":[{"id":"1","type":"monster"}]}`,                                                                                                // missing payload
		`{"name":"x","content":[{"id":"1","type":"monster","monster":{"ref":{"game_id":"M:1"},"count":1,"adjustment":"huge"}}]}`,                              // invalid adjustment
		`{"name":"x","content":[{"id":"1","type":"monster","monster":{"ref":{"game_id":"M:1"},"count":-1}}]}`,                                                 // negative count
		`{"name":"x","content":[{"id":"1","type":"skill_check","skill_check":{"skill":"Perception","dc":-1}}]}`,                                               // negative dc
		`{"name":"x","content":[{"id":"1","type":"xp_award","xp_award":{"amount":-5}}]}`,                                                                      // negative xp
		`{"name":"x","content":[{"id":"1","type":"reward","reward":{"kind":"bogus","label":"x"}}]}`,                                                           // invalid reward kind
		`{"name":"x","content":[{"id":"1","type":"treasure","treasure":{"ref":{"game_id":"W:1"},"qty":-1}}]}`,                                                 // negative qty
		`{"name":"x","content":[{"id":"1","type":"pool","pool":{"gate":{"dc":-1}}}]}`,                                                                         // negative pool-gate dc
		`{"name":"x","content":[{"id":"1","type":"monster","monster":{"ref":{"game_id":"M:1"},"count":1,"loadout":[{"ref":{"game_id":"W:1"},"qty":-1}]}}]}`,   // negative loadout qty
		`{"name":"x","content":[{"id":"1","type":"skill_check","skill_check":{"skill":"Perception","dc":12,"alternatives":[{"skill":"Religion","dc":-1}]}}]}`, // negative alternative dc
		`{"name":"x","content":[{"id":"1","type":"treasure","treasure":{"ref":{"game_id":"W:1"},"qty":1,"value_tiers":{"success":-100}}}]}`,                   // negative value_tier
	}
	for _, body := range cases {
		rec := do(t, router, http.MethodPost, g.enc, body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s; got %d (%s)", body, rec.Code, rec.Body)
		}
	}
}

// Incomplete-but-structurally-valid content persists — a GM must never lose
// in-progress work because a row isn't finished. A completeness check is planned
// for the release (draft→done) path (bd rvd4), never on this save path.
func TestCreate_AcceptsIncompleteContent(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me
	cases := []string{
		`{"name":"x","content":[{"id":"1","type":"treasure","treasure":{"qty":1}}]}`,                                                       // treasure, no ref yet
		`{"name":"x","content":[{"id":"1","type":"reward","reward":{"kind":"information"}}]}`,                                              // reward, no label yet
		`{"name":"x","content":[{"id":"1","type":"pool","pool":{"gate":{"dc":5}}}]}`,                                                       // pool gate, no skill yet
		`{"name":"x","content":[{"id":"1","type":"skill_check","skill_check":{"skill":"Perception"}}]}`,                                    // check, no dc yet
		`{"name":"x","content":[{"id":"1","type":"skill_check","skill_check":{}}]}`,                                                        // check, nothing picked yet
		`{"name":"x","content":[{"id":"1","type":"monster","monster":{"count":0}}]}`,                                                       // monster, no ref yet
		`{"name":"x","content":[{"id":"1","type":"xp_award","xp_award":{"reason":"tbd"}}]}`,                                                // xp, no amount yet
		`{"name":"x","content":[{"id":"1","type":"skill_check","skill_check":{"skill":"Perception","dc":12,"alternatives":[{"dc":10}]}}]}`, // alt, no skill yet
		`{"name":"x","content":[{"id":"1","type":"treasure","treasure":{"ref":{"game_id":"W:1"},"qty":1,"value_tiers":{}}}]}`,              // empty value_tiers no longer required to set a tier
	}
	for _, body := range cases {
		rec := do(t, router, http.MethodPost, g.enc, body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("expected 201 for %s; got %d (%s)", body, rec.Code, rec.Body)
		}
	}
}

func TestCreate_PersistsRoomTypeAndRewards(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me

	body := `{"name":"Secure Collection","room_type":"knowledge",
		"rewards":[{"kind":"information","label":"Belcorra's history","description":"# lore"},
		           {"kind":"item","label":"The Whispering Reeds"}]}`
	rec := do(t, router, http.MethodPost, g.enc, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var created model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if created.RoomType != model.RoomKnowledge || len(created.Rewards) != 2 {
		t.Fatalf("room_type/rewards not stored: %+v", created)
	}

	// A default (no room_type) create normalizes to combat.
	rec = do(t, router, http.MethodPost, g.enc, `{"name":"Fight"}`)
	var plain model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &plain)
	if plain.RoomType != model.RoomCombat {
		t.Fatalf("default room_type = %q, want combat", plain.RoomType)
	}

	// A routine edit (PUT) must carry room_type + rewards, not wipe them.
	rec = do(t, router, http.MethodPut, g.enc+"/"+created.ID,
		`{"name":"Secure Collection","room_type":"social","rewards":[{"kind":"ally","label":"Augrael"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	var updated model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if updated.RoomType != model.RoomSocial || len(updated.Rewards) != 1 || updated.Rewards[0].Kind != model.RewardAlly {
		t.Fatalf("update wiped/dropped room_type/rewards: %+v", updated)
	}

	// A reward with no label is rejected.
	rec = do(t, router, http.MethodPost, g.enc, `{"name":"x","rewards":[{"kind":"information"}]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("labelless reward = %d, want 400", rec.Code)
	}
}

func TestCreate_PersistsSkillChecks(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me

	body := `{"name":"Planked floor","skill_checks":[{"skill":"Perception","dc":12,"description":"spot the loose planks"}]}`
	rec := do(t, router, http.MethodPost, g.enc, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var created model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if len(created.SkillChecks) != 1 || created.SkillChecks[0].Skill != "Perception" || created.SkillChecks[0].DC != 12 {
		t.Fatalf("skill_checks not stored: %+v", created.SkillChecks)
	}

	// A routine edit (PUT) must carry skill_checks, not wipe them.
	rec = do(t, router, http.MethodPut, g.enc+"/"+created.ID,
		`{"name":"Planked floor","skill_checks":[{"skill":"Nature","dc":15}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	var updated model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if len(updated.SkillChecks) != 1 || updated.SkillChecks[0].Skill != "Nature" || updated.SkillChecks[0].DC != 15 {
		t.Fatalf("update wiped/dropped skill_checks: %+v", updated.SkillChecks)
	}

	// A skill check with no skill / dc < 1 is rejected.
	rec = do(t, router, http.MethodPost, g.enc, `{"name":"x","skill_checks":[{"dc":10}]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("skill-less check = %d, want 400", rec.Code)
	}
}

// xhwl: the richer skill-check fields (successes, alternatives, per-degree
// outcomes) must be accepted (DisallowUnknownFields) and round-trip intact.
func TestCreate_PersistsRichSkillCheck(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me

	body := `{"name":"Locked hatch","skill_checks":[{"skill":"Thievery","dc":25,"successes":4,"description":"pick the vault lock","alternatives":[{"skill":"Religion","dc":20}],"outcomes":{"crit_success":"open + no alarm","failure":"the lock jams"}}]}`
	rec := do(t, router, http.MethodPost, g.enc, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var created model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	s := created.SkillChecks[0]
	if s.Successes != 4 {
		t.Fatalf("successes = %d, want 4", s.Successes)
	}
	if len(s.Alternatives) != 1 || s.Alternatives[0].Skill != "Religion" || s.Alternatives[0].DC != 20 {
		t.Fatalf("alternatives not stored: %+v", s.Alternatives)
	}
	if s.Outcomes == nil || s.Outcomes.CritSuccess != "open + no alarm" || s.Outcomes.Failure != "the lock jams" {
		t.Fatalf("outcomes not stored: %+v", s.Outcomes)
	}

	// An alternative with dc < 1 is rejected.
	rec = do(t, router, http.MethodPost, g.enc, `{"name":"x","skill_checks":[{"skill":"Thievery","dc":22,"alternatives":[{"skill":"Religion","dc":0}]}]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad alternative dc = %d, want 400", rec.Code)
	}
}

func TestCreate_PersistsExits(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me

	body := `{"name":"A1","exits":[{"to_encounter_id":"enc-a2","label":"north door"},{"label":"Exterior"},{"to_encounter_id":"enc-a3","secret":true,"skill":"Perception","dc":18}]}`
	rec := do(t, router, http.MethodPost, g.enc, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var created model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if len(created.Exits) != 3 || created.Exits[0].ToEncounterID != "enc-a2" || created.Exits[1].Label != "Exterior" {
		t.Fatalf("exits not stored: %+v", created.Exits)
	}
	// The secret door + its skill check round-trip.
	if !created.Exits[2].Secret || created.Exits[2].Skill != "Perception" || created.Exits[2].DC != 18 {
		t.Fatalf("secret/skill/dc not stored: %+v", created.Exits[2])
	}

	// A routine edit (PUT) must carry exits, not wipe them.
	rec = do(t, router, http.MethodPut, g.enc+"/"+created.ID, `{"name":"A1","exits":[{"to_encounter_id":"enc-a3"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	var updated model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if len(updated.Exits) != 1 || updated.Exits[0].ToEncounterID != "enc-a3" {
		t.Fatalf("update wiped/dropped exits: %+v", updated.Exits)
	}

	// An entirely-empty exit (no target, no label) is ACCEPTED + persisted — it's a
	// placeholder "+ exit" row the GM fills in later, so it must not be dropped.
	rec = do(t, router, http.MethodPost, g.enc, `{"name":"x","exits":[{}]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("empty exit = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var withBlank model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &withBlank)
	if len(withBlank.Exits) != 1 {
		t.Fatalf("blank exit not persisted: %+v", withBlank.Exits)
	}
}

func TestCreate_ValidationRejects(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	// missing name
	rec := do(t, g.me, http.MethodPost, g.enc, `{"currency":{"gp":1}}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("nameless create = %d, want 400", rec.Code)
	}
}

func TestRelease_LifecycleAndImmutability(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me

	rec := do(t, router, http.MethodPost, g.enc, `{"name":"Loot"}`)
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)
	base := g.runEnc + "/" + enc.ID

	closeOut(t, h, enc.ID)
	rec = do(t, router, http.MethodPost, base+"/release", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("release = %d, want 200", rec.Code)
	}
	var released model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &released)
	if released.Status != model.StatusReleased || released.ReleasedAt == nil {
		t.Fatalf("release did not set status/timestamp: %+v", released)
	}

	// second release is a conflict
	if rec = do(t, router, http.MethodPost, base+"/release", ""); rec.Code != http.StatusConflict {
		t.Fatalf("double release = %d, want 409", rec.Code)
	}
	// released encounters are immutable via update
	if rec = do(t, router, http.MethodPut, base, `{"name":"changed"}`); rec.Code != http.StatusConflict {
		t.Fatalf("edit-after-release = %d, want 409", rec.Code)
	}
	// The module's copy stays editable: other runs share it, and release is per run.
	if rec = do(t, router, http.MethodPut, g.enc+"/"+enc.ID, `{"name":"changed"}`); rec.Code != http.StatusOK {
		t.Fatalf("module edit after a run's release = %d %s, want 200", rec.Code, rec.Body)
	}
}

// we5k.2.5: release is the end of close-out, so only complete or skipped
// encounters can release.
func TestRelease_RequiresClosedOut(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me
	for status, want := range map[string]int{
		"prepared": http.StatusConflict, "executing": http.StatusConflict,
		"complete": http.StatusOK, "skipped": http.StatusOK,
	} {
		rec := do(t, router, http.MethodPost, g.enc, `{"name":"Loot"}`)
		var enc model.Encounter
		_ = json.Unmarshal(rec.Body.Bytes(), &enc)
		base := g.runEnc + "/" + enc.ID
		if rec = do(t, router, http.MethodPut, base, `{"name":"Loot","status":"`+status+`"}`); rec.Code != http.StatusOK {
			t.Fatalf("%s: put = %d %s", status, rec.Code, rec.Body)
		}
		if rec = do(t, router, http.MethodPost, base+"/release", ""); rec.Code != want {
			t.Errorf("release from %s = %d, want %d; body=%s", status, rec.Code, want, rec.Body)
		}
	}
}

func TestRelease_CompletenessGate(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me

	// An encounter with a half-filled row (a skill check with no DC) must NOT
	// release: 422 with the list of gaps so the client can point the GM at each.
	rec := do(t, router, http.MethodPost, g.enc,
		`{"name":"WIP","content":[{"id":"sc","type":"skill_check","skill_check":{"skill":"Perception"}}]}`)
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)
	base := g.runEnc + "/" + enc.ID

	closeOut(t, h, enc.ID)
	rec = do(t, router, http.MethodPost, base+"/release", "")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("release with gaps = %d, want 422; body=%s", rec.Code, rec.Body)
	}
	var gapBody struct {
		Incomplete []model.ContentGap `json:"incomplete"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &gapBody)
	if len(gapBody.Incomplete) != 1 || gapBody.Incomplete[0].ItemID != "sc" ||
		len(gapBody.Incomplete[0].Missing) != 1 || gapBody.Incomplete[0].Missing[0] != "DC" {
		t.Fatalf("gap payload wrong: %+v", gapBody.Incomplete)
	}

	// ?force=true releases anyway (an intentionally-sparse room).
	rec = do(t, router, http.MethodPost, base+"/release?force=true", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("forced release = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	var released model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &released)
	if released.Status != model.StatusReleased {
		t.Fatalf("forced release did not set status: %+v", released)
	}
}

func TestRelease_CompleteContentReleasesWithoutForce(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me
	// A room that's just a finished text block has no gaps → releases normally.
	rec := do(t, router, http.MethodPost, g.enc,
		`{"name":"Story","content":[{"id":"md","type":"markdown","markdown":{"body":"The reeds whisper."}}]}`)
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)
	closeOut(t, h, enc.ID)
	rec = do(t, router, http.MethodPost, g.runEnc+"/"+enc.ID+"/release", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("release of complete content = %d, want 200; body=%s", rec.Code, rec.Body)
	}
}

// stubReleaser records the ReleaseInput it was handed and answers with a receipt
// for it (ledger id = client_ulid, item count = len(items)); err makes it fail.
type stubReleaser struct {
	calls  int
	gameID string
	got    partytreasure.ReleaseInput
	err    error

	// PartyGM's answer, and what it was asked.
	gmAm, gmGame string // gmAm "true" = am_gm
	gmErr        error
	gmAsked      []string // "party sub"
}

func (s *stubReleaser) PartyGM(_ context.Context, partyID, sub string) (bool, string, error) {
	s.gmAsked = append(s.gmAsked, partyID+" "+sub)
	return s.gmAm == "true", s.gmGame, s.gmErr
}

func (s *stubReleaser) PushRelease(ctx context.Context, gameID string, in partytreasure.ReleaseInput) (partytreasure.Receipt, error) {
	s.calls++
	if err := ctx.Err(); err != nil {
		return partytreasure.Receipt{}, err // a real push on a dead ctx fails the same way
	}
	s.gameID = gameID
	s.got = in
	if s.err != nil {
		return partytreasure.Receipt{}, s.err
	}
	return partytreasure.Receipt{LedgerID: in.ClientULID, ItemCount: len(in.Items)}, nil
}

// getEnc reloads an encounter through the API, so assertions see what was stored.
func getEnc(t *testing.T, g game, id string) model.Encounter {
	t.Helper()
	rec := do(t, g.me, http.MethodGet, g.runEnc+"/"+id, "")
	var got model.Encounter
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("get %s: %d %s", id, rec.Code, rec.Body)
	}
	return got
}

const lootContent = `{"name":"Loot","content":[` +
	`{"id":"t1","type":"treasure","treasure":{"ref":{"game_id":"Weapons:1"},"qty":2}},` +
	`{"id":"c1","type":"coin","coin":{"gp":10,"sp":5}}]}`

// A successful release pushes the mapped loot to party-treasure, keyed by the
// encounter id (idempotency), and still returns 200.
func TestRelease_PushesLootToPartyTreasure(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	rel := &stubReleaser{}
	h.cfg.PartyTreasure = rel
	g := newGame(t, h)
	router := g.me

	rec := do(t, router, http.MethodPost, g.enc, lootContent)
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)

	closeOut(t, h, enc.ID)
	rec = do(t, router, http.MethodPost, g.runEnc+"/"+enc.ID+"/release", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("release = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	if rel.calls != 1 {
		t.Fatalf("PushRelease calls = %d, want 1", rel.calls)
	}
	if rel.gameID != "g1" {
		t.Fatalf("push gameID = %q, want g1", rel.gameID)
	}
	if rel.got.ClientULID != enc.ID {
		t.Fatalf("client_ulid = %q, want encounter id %q", rel.got.ClientULID, enc.ID)
	}
	if len(rel.got.Items) != 1 || rel.got.Items[0].Ref.GameID != "Weapons:1" || rel.got.Items[0].Qty != 2 {
		t.Fatalf("items not mapped: %+v", rel.got.Items)
	}
	if rel.got.Coins != (model.Currency{GP: 10, SP: 5}) {
		t.Fatalf("coins not mapped: %+v", rel.got.Coins)
	}
	// The receipt is stored on the encounter.
	p := getEnc(t, g, enc.ID).ReleasePush
	if p == nil || p.LedgerID != enc.ID || p.ItemCount != 1 || p.Error != "" {
		t.Fatalf("stored release_push = %+v, want receipt for %s with 1 item", p, enc.ID)
	}
}

// A push failure is best-effort: the release still succeeds (status released, 200).
func TestRelease_PushFailureStillSucceeds(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	h.cfg.PartyTreasure = &stubReleaser{err: errBoom}
	g := newGame(t, h)
	router := g.me

	rec := do(t, router, http.MethodPost, g.enc, lootContent)
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)

	closeOut(t, h, enc.ID)
	rec = do(t, router, http.MethodPost, g.runEnc+"/"+enc.ID+"/release", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("release with failing push = %d, want 200 (best-effort); body=%s", rec.Code, rec.Body)
	}
	var released model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &released)
	if released.Status != model.StatusReleased || released.ReleasedAt == nil {
		t.Fatalf("release did not commit despite push failure: %+v", released)
	}
	// The failure is stored so the GM sees it and can Retry.
	p := getEnc(t, g, enc.ID).ReleasePush
	if p == nil || p.Error == "" || p.LedgerID != "" {
		t.Fatalf("stored release_push = %+v, want an error and no receipt", p)
	}
}

// 1wp3x: whoever GMs the party now decides, not who did when the run was linked. The room
// is released, nothing is sent, and after linking a party of their own a retry sends it.
func TestRelease_ToAPartyHandedToAnotherGM(t *testing.T) {
	for name, c := range map[string]struct {
		games GameSource
		rel   stubReleaser
		says  string
	}{
		"another GM's game":       {games: &stubGames{games: []letsroll.Game{{ID: json.RawMessage(`"g1"`)}}}, says: "no longer GM"},
		"no longer in the game":   {games: &stubGames{}, says: "no longer GM"},
		"the check fails":         {games: letsroll.New("http://127.0.0.1:1"), says: "could not check"},
		"the party's check fails": {games: &stubGames{}, rel: stubReleaser{gmErr: errBoom}, says: "could not check"},
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := newHandler(t, true, 0)
			h.cfg.PartyTreasure = &c.rel
			g := newGame(t, h)
			rec := do(t, g.me, http.MethodPost, g.enc, lootContent)
			var enc model.Encounter
			_ = json.Unmarshal(rec.Body.Bytes(), &enc)
			closeOut(t, h, enc.ID)
			theirs := h.cfg.Games
			h.cfg.Games = c.games

			for _, path := range []string{"/release", "/release/retry"} {
				rec := do(t, g.me, http.MethodPost, g.runEnc+"/"+enc.ID+path, "")
				got := getEnc(t, g, enc.ID)
				if rec.Code != http.StatusOK || got.Status != model.StatusReleased {
					t.Fatalf("%s = %d %s, status %q", path, rec.Code, rec.Body, got.Status)
				}
				if p := got.ReleasePush; p == nil || p.LedgerID != "" || !strings.Contains(p.Error, c.says) {
					t.Fatalf("%s: release_push = %+v, want an error with %q", path, p, c.says)
				}
			}
			if c.rel.calls != 0 {
				t.Fatalf("sent %d times to a party they don't GM", c.rel.calls)
			}

			h.cfg.Games = theirs
			do(t, g.me, http.MethodPost, g.runEnc+"/"+enc.ID+"/release/retry", "")
			if p := getEnc(t, g, enc.ID).ReleasePush; c.rel.calls != 1 || p == nil || p.Error != "" || p.LedgerID == "" {
				t.Fatalf("retry as the GM: %d calls, release_push = %+v", c.rel.calls, p)
			}

			// It arrived. A stale tab's retry, even by a GM who has lost the party, keeps the receipt.
			h.cfg.Games = c.games
			do(t, g.me, http.MethodPost, g.runEnc+"/"+enc.ID+"/release/retry", "")
			if p := getEnc(t, g, enc.ID).ReleasePush; c.rel.calls != 1 || p == nil || p.LedgerID == "" || p.Error != "" {
				t.Fatalf("retry after it arrived: %d calls, release_push = %+v", c.rel.calls, p)
			}
		})
	}
}

// Parties lets-roll doesn't know as a game: party-treasure says who GMs them.
func TestRelease_ToAPartyTreasureParty(t *testing.T) {
	for name, rel := range map[string]*stubReleaser{
		"their own":               {gmAm: "true"},
		"adopted into their game": {gmGame: "g2"},
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := newHandler(t, true, 0)
			h.cfg.PartyTreasure = rel
			g := newGame(t, h)
			rec := do(t, g.me, http.MethodPost, g.enc, lootContent)
			var enc model.Encounter
			_ = json.Unmarshal(rec.Body.Bytes(), &enc)
			closeOut(t, h, enc.ID)
			h.cfg.Games = &stubGames{games: []letsroll.Game{{ID: json.RawMessage(`"g2"`), AmGM: true}}} // not g1
			do(t, g.me, http.MethodPost, g.runEnc+"/"+enc.ID+"/release", "")
			if p := getEnc(t, g, enc.ID).ReleasePush; rel.calls != 1 || p == nil || p.LedgerID == "" || p.Error != "" {
				t.Fatalf("%d calls, release_push = %+v", rel.calls, p)
			}
		})
	}
}

// slowReleaser answers only when the push has run out of time.
type slowReleaser struct{ stubReleaser }

func (s *slowReleaser) PushRelease(ctx context.Context, _ string, _ partytreasure.ReleaseInput) (partytreasure.Receipt, error) {
	<-ctx.Done()
	return partytreasure.Receipt{}, ctx.Err()
}

// ctxStore refuses a write on a dead ctx, as DynamoDB's client does.
type ctxStore struct{ *memDynamo }

func (s ctxStore) PutItem(ctx context.Context, in *dynamodb.PutItemInput, o ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.memDynamo.PutItem(ctx, in, o...)
}

func TestRelease_APushOutOfTimeSavesItsError(t *testing.T) {
	defer func(d time.Duration) { pushTimeout = d }(pushTimeout)
	pushTimeout = 20 * time.Millisecond
	h, mem := newHandler(t, true, 0)
	h.cfg.PartyTreasure = &slowReleaser{}
	g := newGame(t, h)
	rec := do(t, g.me, http.MethodPost, g.enc, lootContent)
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)
	closeOut(t, h, enc.ID)
	h.cfg.Store = store.NewCompat(ctxStore{mem}, "t")
	do(t, g.me, http.MethodPost, g.runEnc+"/"+enc.ID+"/release", "")
	if p := getEnc(t, g, enc.ID).ReleasePush; p == nil || p.Error == "" {
		t.Fatalf("release_push = %+v, want the timeout saved", p)
	}
}

// Retry after a failed push re-sends with the SAME client_ulid and replaces the
// stored error with the receipt.
func TestRetryReleasePush_ReplacesErrorWithReceipt(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	rel := &stubReleaser{err: errBoom}
	h.cfg.PartyTreasure = rel
	g := newGame(t, h)
	router := g.me

	rec := do(t, router, http.MethodPost, g.enc, lootContent)
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)
	closeOut(t, h, enc.ID)
	do(t, router, http.MethodPost, g.runEnc+"/"+enc.ID+"/release", "")

	// y95w: the module's loot goes meanwhile; the retry still sends what was released.
	if rec := do(t, router, http.MethodPut, g.enc+"/"+enc.ID, `{"name":"Emptied"}`); rec.Code != http.StatusOK {
		t.Fatalf("module edit = %d %s", rec.Code, rec.Body)
	}
	rel.err = nil
	rec = do(t, router, http.MethodPost, g.runEnc+"/"+enc.ID+"/release/retry", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("retry = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	if rel.calls != 2 || rel.got.ClientULID != enc.ID {
		t.Fatalf("retry pushed calls=%d client_ulid=%q, want 2 calls with %q", rel.calls, rel.got.ClientULID, enc.ID)
	}
	p := getEnc(t, g, enc.ID).ReleasePush
	if p == nil || p.Error != "" || p.LedgerID != enc.ID || p.ItemCount != 1 {
		t.Fatalf("stored release_push after retry = %+v, want receipt", p)
	}
}

// /me tells the SPA whether party-treasure is configured, so it can hide Release.
func TestMe_ReportsPartyTreasure(t *testing.T) {
	tok, err := jwt.NewBuilder().Subject("42").Build()
	if err != nil {
		t.Fatal(err)
	}
	for _, configured := range []bool{false, true} {
		h, _ := newHandler(t, true, 0)
		if configured {
			h.cfg.PartyTreasure = &stubReleaser{}
		}
		req := httptest.NewRequest(http.MethodGet, "/api/app/me", nil)
		rec := httptest.NewRecorder()
		h.me(rec, req.WithContext(auth.WithToken(req.Context(), tok)))
		var body struct {
			PartyTreasure *bool `json:"party_treasure"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != http.StatusOK || body.PartyTreasure == nil || *body.PartyTreasure != configured {
			t.Fatalf("configured=%v: /me = %d %s, want party_treasure=%v", configured, rec.Code, rec.Body, configured)
		}
	}
}

// routed builds a request for handlers called directly (no router), carrying the
// chi URL param for the encounter id and g's run scope, on ctx.
func routed(t *testing.T, ctx context.Context, g game, id string) *http.Request {
	t.Helper()
	rc := chi.NewRouteContext()
	rc.URLParams.Add("encounterID", id)
	req := httptest.NewRequest(http.MethodPost, g.runEnc+"/"+id+"/release/retry", nil)
	return withScope(req.WithContext(context.WithValue(ctx, chi.RouteCtxKey, rc)), scope{
		Scope:        store.Scope{Module: g.modID, Run: g.runID, Mode: store.Progress},
		moduleID:     g.modID,
		runID:        g.runID,
		letsRollGame: "g1",
		party:        "g1",
		mapPrefix:    g.modID,
		mainRun:      true,
	})
}

// A client that hangs up mid-retry still gets its push and receipt recorded:
// the push runs detached from the request context.
func TestRetryReleasePush_SurvivesCancelledRequest(t *testing.T) {
	h, mem := newHandler(t, true, 0)
	rel := &stubReleaser{err: errBoom}
	h.cfg.PartyTreasure = rel
	g := newGame(t, h)
	router := g.me

	rec := do(t, router, http.MethodPost, g.enc, lootContent)
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)
	closeOut(t, h, enc.ID)
	do(t, router, http.MethodPost, g.runEnc+"/"+enc.ID+"/release", "")

	rel.err = nil
	h.cfg.Store = store.NewCompat(ctxStore{mem}, "t")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h.retryReleasePush(httptest.NewRecorder(), routed(t, ctx, g, enc.ID))
	if p := getEnc(t, g, enc.ID).ReleasePush; p == nil || p.Error != "" || p.LedgerID != enc.ID {
		t.Fatalf("release_push after a cancelled-request retry = %+v, want the receipt", p)
	}
}

// Retry needs a released encounter and a configured party-treasure.
func TestRetryReleasePush_Guards(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me
	rec := do(t, router, http.MethodPost, g.enc, lootContent)
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)
	retry := g.runEnc + "/" + enc.ID + "/release/retry"

	if rec := do(t, router, http.MethodPost, retry, ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("retry with party-treasure unset = %d, want 503", rec.Code)
	}
	rel := &stubReleaser{}
	h.cfg.PartyTreasure = rel
	if rec := do(t, router, http.MethodPost, retry, ""); rec.Code != http.StatusConflict {
		t.Fatalf("retry of an unreleased encounter = %d, want 409", rec.Code)
	}
	if rel.calls != 0 {
		t.Fatalf("guarded retry pushed %d times, want 0", rel.calls)
	}
}

// tdqh: a package with nothing moving (no loot, or all of it excluded) releases
// without writing an empty ledger entry into party-treasure; the receipt says so.
func TestRelease_EmptyPackageSkipsPush(t *testing.T) {
	for name, body := range map[string]string{
		"no loot":      `{"name":"Monsters only"}`,
		"all excluded": `{"name":"Spent","content":[{"id":"c1","type":"coin","coin":{"gp":3,"state":"consumed","state_note":"bribe"}}]}`,
	} {
		h, _ := newHandler(t, true, 0)
		rel := &stubReleaser{}
		h.cfg.PartyTreasure = rel
		g := newGame(t, h)
		router := g.me
		rec := do(t, router, http.MethodPost, g.enc, body)
		var enc model.Encounter
		_ = json.Unmarshal(rec.Body.Bytes(), &enc)
		// A line's state is play state: the run records it (its authored part is unchanged).
		if rec = do(t, router, http.MethodPut, g.runEnc+"/"+enc.ID, body); rec.Code != http.StatusOK {
			t.Fatalf("%s: run put = %d %s", name, rec.Code, rec.Body)
		}
		closeOut(t, h, enc.ID)
		if rec = do(t, router, http.MethodPost, g.runEnc+"/"+enc.ID+"/release", ""); rec.Code != http.StatusOK {
			t.Fatalf("%s: release = %d %s", name, rec.Code, rec.Body)
		}
		if rel.calls != 0 {
			t.Errorf("%s: pushed %d times, want 0", name, rel.calls)
		}
		if p := getEnc(t, g, enc.ID).ReleasePush; p == nil || !p.Empty || p.Error != "" {
			t.Errorf("%s: release_push = %+v, want empty receipt", name, p)
		}
	}
}

// With no PartyTreasure configured (nil), release works and nothing is pushed.
func TestRelease_PushDisabledWhenNil(t *testing.T) {
	h, _ := newHandler(t, true, 0) // newHandler leaves PartyTreasure nil
	g := newGame(t, h)
	router := g.me

	rec := do(t, router, http.MethodPost, g.enc, lootContent)
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)

	closeOut(t, h, enc.ID)
	rec = do(t, router, http.MethodPost, g.runEnc+"/"+enc.ID+"/release", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("release with push disabled = %d, want 200; body=%s", rec.Code, rec.Body)
	}
}

func TestUpdate_HappyPathAndStatusTransition(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me
	rec := do(t, router, http.MethodPost, g.enc, `{"name":"orig","currency":{"gp":1}}`)
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)
	base := g.enc + "/" + enc.ID

	// The module takes the authored edit.
	rec = do(t, router, http.MethodPut, base, `{"name":"renamed","currency":{"gp":5}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	var updated model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if updated.Name != "renamed" || updated.Currency.GP != 5 {
		t.Fatalf("update did not apply fields: %+v", updated)
	}
	if updated.ID != enc.ID || !updated.CreatedAt.Equal(enc.CreatedAt) {
		t.Fatalf("update mutated server-owned id/created_at: %+v", updated)
	}

	// The run takes the status: legacy "run" is accepted and stored as executing.
	run := g.runEnc + "/" + enc.ID
	rec = do(t, router, http.MethodPut, run, `{"name":"renamed","currency":{"gp":5},"status":"run"}`)
	var played model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &played)
	if rec.Code != http.StatusOK || played.Status != model.StatusExecuting || played.Name != "renamed" {
		t.Fatalf("status update = %d %+v", rec.Code, played)
	}

	// update may not jump straight to released
	if rec = do(t, router, http.MethodPut, run, `{"name":"renamed","currency":{"gp":5},"status":"released"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("update->released = %d, want 400", rec.Code)
	}
}

// 554x: a /release that commits between an autosave's load and its Put must not
// be reverted: the Put is refused with 409 and the encounter stays released.
func TestUpdate_ConcurrentReleaseIsNotReverted(t *testing.T) {
	h, mem := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me
	rec := do(t, router, http.MethodPost, g.enc, `{"name":"orig"}`)
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)
	closeOut(t, h, enc.ID)

	// Fire once the handler has loaded the run's play state (not the gate's loads):
	// the release lands between that load and the handler's Put.
	mem.afterGet = func() {
		got, _ := h.cfg.Store.Get(context.Background(), g1(t, h), enc.ID)
		got.Status = model.StatusReleased
		if err := seedEnc(t, h, got); err != nil {
			t.Errorf("release put: %v", err)
		}
	}
	if rec = do(t, router, http.MethodPut, g.runEnc+"/"+enc.ID, `{"name":"orig","status":"complete"}`); rec.Code != http.StatusConflict {
		t.Fatalf("autosave over a concurrent release = %d, want 409; body=%s", rec.Code, rec.Body)
	}
	got, err := h.cfg.Store.Get(context.Background(), g1(t, h), enc.ID)
	if err != nil || got.Status != model.StatusReleased || got.Name != "orig" {
		t.Fatalf("encounter after the race = %+v (err %v), want released and unchanged", got, err)
	}
}

// d886: preconditions/repeats are set on create, kept when an update omits them
// (an SPA tab cached from before them), and cleared by an explicit empty value.
func TestPreconditionsAndRepeats(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me
	rec := do(t, router, http.MethodPost, g.enc,
		`{"name":"A25","preconditions":[{"after_encounter_id":"a11","note":"after A11 is destroyed"},{}],"repeats":"once per night"}`)
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)
	if rec.Code != http.StatusCreated || len(enc.Preconditions) != 2 || enc.Preconditions[0].AfterEncounterID != "a11" || enc.Repeats != "once per night" {
		t.Fatalf("create = %d %+v, want both preconditions (blank row kept) and repeats", rec.Code, enc)
	}
	base := g.enc + "/" + enc.ID

	rec = do(t, router, http.MethodPut, base, `{"name":"A25 renamed"}`)
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)
	if len(enc.Preconditions) != 2 || enc.Repeats != "once per night" {
		t.Fatalf("update without the fields wiped them: %+v", enc)
	}

	rec = do(t, router, http.MethodPut, base, `{"name":"A25","preconditions":[],"repeats":""}`)
	var cleared model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &cleared)
	if len(cleared.Preconditions) != 0 || cleared.Repeats != "" {
		t.Fatalf("explicit empty values didn't clear: %+v", cleared)
	}
}

func TestUpdate_MissingIs404(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	rec := do(t, g.me, http.MethodPut, g.enc+"/nope", `{"name":"x"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("update missing = %d, want 404", rec.Code)
	}
}

func TestCreate_RejectsEmptyRef(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	// monster line references no content -> Validate rejects
	rec := do(t, g.me, http.MethodPost, g.enc, `{"name":"x","monsters":[{"count":1}]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty-ref create = %d, want 400", rec.Code)
	}
}

func TestCreate_DefaultsTreasureEnums(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	body := `{"name":"x","treasure":[{"qty":1,"ref":{"game_id":"g"}}]}`
	rec := do(t, g.me, http.MethodPost, g.enc, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)
	if enc.Treasure[0].SaleClass != model.SaleNormal {
		t.Fatalf("unset sale class not defaulted: %+v", enc.Treasure[0])
	}
}

func TestCreate_PreservesTreasurePoolsAndValueTiers(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	body := `{"name":"x",
		"treasure_pools":[{"id":"p1","name":"altar","description":"# hidden","gate":{"skill":"Perception","dc":18}}],
		"treasure":[{"qty":1,"ref":{"game_id":"g"},"pool_id":"p1","value_tiers":{"success":4000,"failure":2000,"crit_failure":0}}]}`
	rec := do(t, g.me, http.MethodPost, g.enc, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)
	if len(enc.TreasurePools) != 1 || enc.TreasurePools[0].ID != "p1" ||
		enc.TreasurePools[0].Description != "# hidden" ||
		enc.TreasurePools[0].Gate == nil || enc.TreasurePools[0].Gate.DC != 18 {
		t.Fatalf("treasure pool not preserved: %+v", enc.TreasurePools)
	}
	tl := enc.Treasure[0]
	if tl.PoolID != "p1" || tl.ValueTiers == nil ||
		tl.ValueTiers.Success == nil || *tl.ValueTiers.Success != 4000 ||
		tl.ValueTiers.CritFailure == nil || *tl.ValueTiers.CritFailure != 0 {
		t.Fatalf("treasure pool_id/value_tiers not preserved: %+v", tl)
	}
}

func TestUpdate_PreservesTreasurePoolsAndValueTiers(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me

	rec := do(t, router, http.MethodPost, g.enc, `{"name":"x"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var created model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	// A routine edit (PUT) must carry treasure_pools + per-line value_tiers, not
	// silently wipe them.
	body := `{"name":"x",
		"treasure_pools":[{"id":"p1","name":"altar","description":"# hidden","gate":{"skill":"Perception","dc":18}}],
		"treasure":[{"qty":1,"ref":{"game_id":"g"},"pool_id":"p1","value_tiers":{"success":4000,"crit_failure":0}}]}`
	rec = do(t, router, http.MethodPut, g.enc+"/"+created.ID, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("update = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)
	if len(enc.TreasurePools) != 1 || enc.TreasurePools[0].ID != "p1" ||
		enc.TreasurePools[0].Description != "# hidden" {
		t.Fatalf("update wiped treasure pools: %+v", enc.TreasurePools)
	}
	tl := enc.Treasure[0]
	if tl.PoolID != "p1" || tl.ValueTiers == nil ||
		tl.ValueTiers.Success == nil || *tl.ValueTiers.Success != 4000 {
		t.Fatalf("update wiped pool_id/value_tiers: %+v", tl)
	}
}

func TestDecodeBody_Rejects400(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me
	for name, body := range map[string]string{
		"malformed json": `{`,
		"unknown field":  `{"name":"x","bogus":1}`,
	} {
		if rec := do(t, router, http.MethodPost, g.enc, body); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: = %d, want 400", name, rec.Code)
		}
	}
}

// TestCreate_V2FieldsAndTemplatedMonster covers the v2 additions: chapter_id +
// A composed (runed) treasure item carries a computed copper total in ref.price_cp.
// The request decoder is strict (DisallowUnknownFields), so ContentRef must declare
// price_cp or the whole save 400s — and the value must round-trip for the budget.
func TestCreate_ComposedTreasureCarriesPriceCp(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me
	body := `{
		"name":"Loot",
		"treasure":[{
			"qty":1,
			"ref":{
				"base":{"game_id":"Weapons:1"},
				"modifications":[{"effect_game_id":"Rune:striking","effect_name":"Striking","grade":4,"price_cp":6500}],
				"json":{"name":"Striking Longsword"},
				"price_cp":6600
			}
		}]
	}`
	rec := do(t, router, http.MethodPost, g.enc, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create with a priced composed treasure ref = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)
	if len(enc.Treasure) != 1 || enc.Treasure[0].Ref.PriceCp == nil || *enc.Treasure[0].Ref.PriceCp != 6600 {
		t.Fatalf("composed ref price_cp not round-tripped: %+v", enc.Treasure)
	}
}

// markdown description round-trip, and a *templated* monster stored as a derived
// ContentRef ({base, modifications, json}) — which needs no new model field and
// must pass validation via the recursive isEmpty (base references content).
// 0o77: a monster's equipment loadout (catalog + composed item refs, qty) must be
// accepted (DisallowUnknownFields) and round-trip intact.
func TestCreate_PersistsMonsterLoadout(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me

	body := `{"name":"Armed mitflit","monsters":[{"count":3,"ref":{"game_id":"Monsters:mitflit"},"loadout":[
		{"qty":3,"temporary":true,"ref":{"game_id":"Weapons:shortsword"}},
		{"qty":1,"variant":"+1","ref":{"base":{"game_id":"Weapons:rapier"},"modifications":[{"effect_game_id":"Runes:potency"}],"price_cp":3500}}
	]}]}`
	rec := do(t, router, http.MethodPost, g.enc, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)
	lo := enc.Monsters[0].Loadout
	if len(lo) != 2 {
		t.Fatalf("loadout not round-tripped: %+v", lo)
	}
	if lo[0].Qty != 3 || lo[0].Ref.GameID != "Weapons:shortsword" {
		t.Fatalf("loadout[0] wrong: %+v", lo[0])
	}
	if n := strings.Count(rec.Body.String(), `"temporary"`); n != 1 || !lo[0].Temporary { // ambyr: absent when false
		t.Fatalf("temporary on %d rows, want 1: %+v", n, lo)
	}
	if lo[1].Variant != "+1" || lo[1].Ref.Base == nil || lo[1].Ref.Base.GameID != "Weapons:rapier" {
		t.Fatalf("composed loadout item not preserved: %+v", lo[1])
	}

	// qty < 1 is rejected.
	rec = do(t, router, http.MethodPost, g.enc, `{"name":"x","monsters":[{"count":1,"ref":{"game_id":"g"},"loadout":[{"qty":0,"ref":{"game_id":"w"}}]}]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("loadout qty 0 = %d, want 400", rec.Code)
	}
}

// 5aq5: loadout_seeded round-trips through the content[] path and is absent when false.
func TestPut_LoadoutSeededRoundTrips(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	rec := do(t, g.me, http.MethodPost, g.enc, `{"name":"Gauntlight"}`)
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)
	put := `{"name":"Gauntlight","content":[{"id":"a","type":"monster","monster":{"count":1,"ref":{"game_id":"m:boggard"},"loadout_seeded":true}},
		{"id":"b","type":"monster","monster":{"count":1,"ref":{"game_id":"m:wisp"}}}]}`
	if rec = do(t, g.me, http.MethodPut, g.enc+"/"+enc.ID, put); rec.Code != http.StatusOK {
		t.Fatalf("put = %d; body=%s", rec.Code, rec.Body)
	}
	rec = do(t, g.me, http.MethodGet, g.enc+"/"+enc.ID, "")
	if n := strings.Count(rec.Body.String(), `"loadout_seeded":true`); n != 1 || strings.Contains(rec.Body.String(), `"loadout_seeded":false`) {
		t.Fatalf("want exactly one loadout_seeded:true and no false, body=%s", rec.Body)
	}
}

// 3qik: a hazard row keeps the GM's complexity, a bad value is a 400, and other rows drop it.
func TestPut_HazardComplexity(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	rec := do(t, g.me, http.MethodPost, g.enc, `{"name":"Frozen Den","hazards":[{"count":1,"ref":{"game_id":"h:ice"},"complexity":"complex"}],
		"monsters":[{"count":1,"ref":{"game_id":"m:wyrm"},"complexity":"simple"}]}`)
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)
	if rec.Code != http.StatusCreated || enc.Hazards[0].Complexity != "complex" || enc.Monsters[0].Complexity != "" {
		t.Fatalf("create = %d; body=%s", rec.Code, rec.Body)
	}
	row := `{"name":"Frozen Den","content":[{"id":"h","type":"hazard","monster":{"count":2,"ref":{"game_id":"h:ice"},"complexity":"%s"}},
		{"id":"a","type":"affliction","monster":{"count":1,"ref":{"game_id":"a:rot"},"complexity":"simple"}}]}`
	if rec = do(t, g.me, http.MethodPut, g.enc+"/"+enc.ID, fmt.Sprintf(row, "tricky")); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad complexity = %d, want 400", rec.Code)
	}
	if rec = do(t, g.me, http.MethodPut, g.enc+"/"+enc.ID, fmt.Sprintf(row, "simple")); rec.Code != http.StatusOK {
		t.Fatalf("put = %d; body=%s", rec.Code, rec.Body)
	}
	rec = do(t, g.me, http.MethodGet, g.enc+"/"+enc.ID, "")
	var got model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if c := got.Content; len(c) != 2 || c[0].Monster.Complexity != "simple" || c[1].Monster.Complexity != "" {
		t.Fatalf("complexity not kept on the hazard only: %s", rec.Body)
	}
}

// f3vv: a monster, hazard or affliction row can be left out of XP; the flag
// round-trips and is absent when false.
func TestCreate_NoXPRoundTrips(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	body := `{"name":"Otari's Doom","monsters":[{"count":1,"ref":{"game_id":"m:ghost"},"no_xp":true},{"count":2,"ref":{"game_id":"m:wisp"}}],
		"hazards":[{"count":1,"ref":{"game_id":"h:pit"},"no_xp":true}],"afflictions":[{"count":1,"ref":{"game_id":"a:tetanus"},"no_xp":true}]}`
	rec := do(t, g.me, http.MethodPost, g.enc, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)
	if !enc.Monsters[0].NoXP || enc.Monsters[1].NoXP || !enc.Hazards[0].NoXP || !enc.Afflictions[0].NoXP {
		t.Fatalf("no_xp not round-tripped: %+v %+v %+v", enc.Monsters, enc.Hazards, enc.Afflictions)
	}
	if n := strings.Count(rec.Body.String(), `"no_xp":true`); n != 3 || strings.Contains(rec.Body.String(), `"no_xp":false`) {
		t.Fatalf("want exactly 3 no_xp:true and no no_xp:false, body=%s", rec.Body)
	}
	// The live content[] path, through a PUT, keeps it too.
	put := `{"name":"Otari's Doom","content":[{"id":"o","type":"monster","monster":{"count":1,"ref":{"game_id":"m:ghost"},"no_xp":true}},
		{"id":"t","type":"affliction","monster":{"count":1,"ref":{"game_id":"a:tetanus"},"no_xp":true}}]}`
	rec = do(t, g.me, http.MethodPut, g.enc+"/"+enc.ID, put)
	if rec.Code != http.StatusOK {
		t.Fatalf("put = %d; body=%s", rec.Code, rec.Body)
	}
	rec = do(t, g.me, http.MethodGet, g.enc+"/"+enc.ID, "")
	var got model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if c := got.Content; len(c) != 2 || !c[0].Monster.NoXP || !c[1].Monster.NoXP {
		t.Fatalf("content no_xp not kept: %s", rec.Body)
	}
}

func TestCreate_V2FieldsAndTemplatedMonster(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me

	body := `{
		"name":"Boss fight",
		"chapter_id":"ch-abc",
		"description":"# The Vault\n\nA **giant** guards the door.",
		"monsters":[{
			"count":1,
			"adjustment":"elite",
			"ref":{
				"base":{"game_id":"Monsters:2382"},
				"modifications":[{"template_game_id":"Templates:fire","selections":{"element":"fire"}}],
				"json":{"name":"Fire-touched Giant (elite)"}
			}
		}]
	}`
	rec := do(t, router, http.MethodPost, g.enc, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)
	if enc.ChapterID != "ch-abc" || enc.Description == "" {
		t.Fatalf("v2 fields not persisted: chapter=%q desc=%q", enc.ChapterID, enc.Description)
	}
	if len(enc.Monsters) != 1 || enc.Monsters[0].Ref.Base == nil || enc.Monsters[0].Ref.Base.GameID != "Monsters:2382" {
		t.Fatalf("derived monster ref not round-tripped: %+v", enc.Monsters)
	}
	ref := enc.Monsters[0].Ref
	// Assert the modification's *content* round-tripped, not just its presence —
	// otherwise a serialization drop of template_game_id/selections would pass.
	if len(ref.Modifications) != 1 {
		t.Fatalf("template modifications dropped: %+v", ref)
	}
	var mod struct {
		TemplateGameID string            `json:"template_game_id"`
		Selections     map[string]string `json:"selections"`
	}
	if err := json.Unmarshal(ref.Modifications[0], &mod); err != nil {
		t.Fatalf("modification is not the shape we stored: %v", err)
	}
	if mod.TemplateGameID != "Templates:fire" || mod.Selections["element"] != "fire" {
		t.Fatalf("modification content not preserved: %+v", mod)
	}
	// And the resolved-creature snapshot (the display payload) survived.
	if len(ref.JSON) == 0 || !strings.Contains(string(ref.JSON), "Fire-touched Giant") {
		t.Fatalf("resolved json snapshot not preserved: %s", ref.JSON)
	}

	// Update can move it to a different chapter and edit the description.
	base := g.enc + "/" + enc.ID
	rec = do(t, router, http.MethodPut, base, `{"name":"Boss fight","chapter_id":"ch-xyz","description":"moved"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	var updated model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if updated.ChapterID != "ch-xyz" || updated.Description != "moved" {
		t.Fatalf("v2 fields not updated: %+v", updated)
	}
}

// errDynamo fails every operation, to exercise the handlers' 500 paths.
type errDynamo struct{}

func (errDynamo) PutItem(context.Context, *dynamodb.PutItemInput, ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	return nil, errBoom
}
func (errDynamo) GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return nil, errBoom
}
func (errDynamo) Query(context.Context, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	return nil, errBoom
}
func (errDynamo) DeleteItem(context.Context, *dynamodb.DeleteItemInput, ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	return nil, errBoom
}

var errBoom = errorString("dynamo down")

type errorString string

func (e errorString) Error() string { return string(e) }

// brokenContent serves only the module and run records (META) and the game's
// DEFAULT pointer, and fails every other read and write, so the route gates pass
// and the handlers' own 500 paths run. failDefault fails the pointer too.
type brokenContent struct {
	errDynamo
	mem         *memDynamo
	failDefault bool
}

func (b brokenContent) GetItem(ctx context.Context, in *dynamodb.GetItemInput, o ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if sk := av(in.Key["sk"]); sk != "META" && (sk != "DEFAULT" || b.failDefault) {
		return nil, errBoom
	}
	return b.mem.GetItem(ctx, in, o...)
}

// brokenGame is a newGame whose store fails everything but the module and run records.
func brokenGame(t *testing.T) game {
	t.Helper()
	h, mem := newHandler(t, true, 0)
	g := newGame(t, h)
	h.cfg.Store = store.NewCompat(brokenContent{mem: mem}, "t")
	return g
}

func TestHandlers_StoreErrorsAre500(t *testing.T) {
	g := brokenGame(t)
	cases := map[string]struct {
		method, path, body string
	}{
		"module create": {http.MethodPost, g.enc, `{"name":"x"}`},
		"module list":   {http.MethodGet, g.enc, ""},
		"module get":    {http.MethodGet, g.enc + "/id1", ""},
		"module delete": {http.MethodDelete, g.enc + "/id1", ""},
		"run list":      {http.MethodGet, g.runEnc, ""},
		"run get":       {http.MethodGet, g.runEnc + "/id1", ""},
		"run delete":    {http.MethodDelete, g.runEnc + "/id1", ""},
	}
	for name, tc := range cases {
		if rec := do(t, g.me, tc.method, tc.path, tc.body); rec.Code != http.StatusInternalServerError {
			t.Fatalf("%s under store error = %d, want 500", name, rec.Code)
		}
	}
}

// The run gate reads the game's DEFAULT to know the main run; failing that is a 500.
func TestRunGate_DefaultReadErrorIs500(t *testing.T) {
	h, mem := newHandler(t, true, 0)
	g := newGame(t, h)
	h.cfg.Store = store.NewCompat(brokenContent{mem: mem, failDefault: true}, "t")
	if rec := do(t, g.me, http.MethodGet, g.runEnc, ""); rec.Code != http.StatusInternalServerError {
		t.Fatalf("run list with DEFAULT unreadable = %d, want 500", rec.Code)
	}
}

func TestGet_NotFoundIs404(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	rec := do(t, g.me, http.MethodGet, g.enc+"/nope", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing get = %d, want 404", rec.Code)
	}
}

func TestDelete_IsNoContentAndRemoves(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me
	rec := do(t, router, http.MethodPost, g.enc, `{"name":"tmp"}`)
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)

	if rec = do(t, router, http.MethodDelete, g.enc+"/"+enc.ID, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d, want 204", rec.Code)
	}
	if rec = do(t, router, http.MethodGet, g.enc+"/"+enc.ID, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("get after delete = %d, want 404", rec.Code)
	}
}

func TestTreasureVariant_RoundTrips(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me
	// A treasure line carrying a chosen item variant (by name).
	body := `{"name":"loot","treasure":[{"qty":1,"ref":{"game_id":"Weapons:1"},"variant":"Striking (Greater)"}]}`
	rec := do(t, router, http.MethodPost, g.enc, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)
	if len(enc.Treasure) != 1 || enc.Treasure[0].Variant != "Striking (Greater)" {
		t.Fatalf("treasure variant not preserved: %+v", enc.Treasure)
	}
}

// we5k.2.1: prepared → executing → complete (or prepared → complete for non-combat),
// close-out notes, completed_at set on entering complete and cleared on reopen.
func TestUpdate_LifecycleAndCloseout(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me
	rec := do(t, router, http.MethodPost, g.enc, `{"name":"Hall"}`)
	var enc model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &enc)
	base := g.runEnc + "/" + enc.ID
	put := func(body string) model.Encounter {
		t.Helper()
		rec := do(t, router, http.MethodPut, base, body)
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT %s = %d; body=%s", body, rec.Code, rec.Body)
		}
		var out model.Encounter
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}

	// Non-combat: prepared → complete directly, with notes.
	done := put(`{"name":"Hall","status":"complete","closeout_notes":"party skipped the riddle"}`)
	if done.Status != model.StatusComplete || done.CompletedAt == nil || done.CloseoutNotes != "party skipped the riddle" {
		t.Fatalf("complete: %+v", done)
	}
	// Staying complete (e.g. editing notes) keeps the original completed_at.
	again := put(`{"name":"Hall","status":"complete","closeout_notes":"edited"}`)
	if again.CompletedAt == nil || !again.CompletedAt.Equal(*done.CompletedAt) || again.CloseoutNotes != "edited" {
		t.Fatalf("re-save complete: %+v", again)
	}
	// Omitted status leaves it complete; omitted closeout_notes (an older client) keeps them.
	if kept := put(`{"name":"Hall"}`); kept.Status != model.StatusComplete || kept.CompletedAt == nil || kept.CloseoutNotes != "edited" {
		t.Fatalf("status omitted: %+v", kept)
	}
	// Reopen to executing clears completed_at (latest change wins; not forward-only).
	if open := put(`{"name":"Hall","status":"executing"}`); open.Status != model.StatusExecuting || open.CompletedAt != nil {
		t.Fatalf("reopen: %+v", open)
	}
	// Skipped is also "done": entering it stamps completed_at, and complete ↔ skipped
	// keeps the original close-out time.
	skipped := put(`{"name":"Hall","status":"skipped"}`)
	if skipped.Status != model.StatusSkipped || skipped.CompletedAt == nil {
		t.Fatalf("skipped: %+v", skipped)
	}
	if back := put(`{"name":"Hall","status":"complete"}`); back.CompletedAt == nil || !back.CompletedAt.Equal(*skipped.CompletedAt) {
		t.Fatalf("skipped→complete reset completed_at: %+v", back)
	}
	if rec := do(t, router, http.MethodPut, base, `{"name":"Hall","status":"bogus"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bogus status = %d, want 400", rec.Code)
	}
	// An explicit empty string clears the notes.
	if cleared := put(`{"name":"Hall","closeout_notes":""}`); cleared.CloseoutNotes != "" {
		t.Fatalf("clear notes: %+v", cleared)
	}
}

// Rows stored before we5k.2.1 say draft/run; reads present the new names.
func TestGet_PresentsLegacyStatus(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	now := time.Now().UTC()
	for legacy, want := range map[string]model.Status{"draft": model.StatusPrepared, "run": model.StatusExecuting} {
		id := "old-" + legacy
		if err := seedEnc(t, h, model.Encounter{ID: id, Name: "Old", Status: model.Status(legacy), CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
		rec := do(t, g.me, http.MethodGet, g.runEnc+"/"+id, "")
		var got model.Encounter
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		if got.Status != want {
			t.Fatalf("stored %q presented as %q, want %q", legacy, got.Status, want)
		}
	}
}

// h1hn.36: elite/weak on a Monster Lab creature is a 422. The Lab's block level already
// counts its templates, so XP would count them twice. A catalog row (even a derived one
// with EB's own Mods) and a Lab row with no adjustment still save.
func TestCreate_LabCreatureRefusesEliteWeak(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	row := func(ref, adj string) string {
		return `{"name":"x","content":[{"id":"1","type":"monster","monster":{"ref":` + ref + `,"count":1,"adjustment":"` + adj + `"}}]}`
	}
	labMods := `{"base":{"game_id":"M:1"},"modifications":[{"kind":"template","id":"01L","v":1,"params":{"game_id":"T:1"}}],"json":{"name":"Altered"}}`
	labJSON := `{"json":{"name":"Scratch","lab":{"id":"c1"}}}`
	ebMods := `{"base":{"game_id":"M:1"},"modifications":[{"template_game_id":"T:1"}],"json":{"name":"Elite M"}}`
	for _, c := range []struct {
		body string
		want int
	}{
		{row(labMods, "elite"), http.StatusUnprocessableEntity},
		{row(labJSON, "weak"), http.StatusUnprocessableEntity},
		{`{"name":"x","monsters":[{"ref":` + labMods + `,"count":1,"adjustment":"weak"}]}`, http.StatusUnprocessableEntity},
		{`{"name":"x","challenges":[{"id":"1","type":"monster","monster":{"ref":` + labMods + `,"count":1,"adjustment":"elite"}}]}`, http.StatusUnprocessableEntity},
		{row(labMods, "none"), http.StatusCreated},
		{row(ebMods, "elite"), http.StatusCreated},
		{row(`{"game_id":"M:1"}`, "elite"), http.StatusCreated},
	} {
		if rec := do(t, g.me, http.MethodPost, g.enc, c.body); rec.Code != c.want {
			t.Fatalf("%s: want %d, got %d (%s)", c.body, c.want, rec.Code, rec.Body)
		}
	}
}

// h1hn.36: a run's save echoes the stored authored rows, so a Lab row stored with
// elite (legal before the 422) never blocks play state. The module route still 422s it.
func TestUpdate_RunSaveNotBlockedByStoredLabEliteRow(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	lab := `{"base":{"game_id":"M:1"},"modifications":[{"kind":"bonus","id":"01B","v":1,"params":{}}],"json":{"name":"Altered"}}`
	body := func(adj, status string) string {
		return `{"name":"x","status":"` + status + `","content":[{"id":"1","type":"monster","monster":{"ref":` + lab + `,"count":1,"adjustment":"` + adj + `"}}]}`
	}
	enc := decodeJSON[model.Encounter](t, do(t, g.me, http.MethodPost, g.enc, body("none", "prepared")))
	stored := enc
	stored.Content[0].Monster.Adjustment = model.AdjustmentElite
	sc := g1(t, h)
	if err := h.cfg.Store.Put(context.Background(), store.Scope{Module: sc.Module, Mode: store.Authored}, stored); err != nil {
		t.Fatal(err)
	}
	if rec := do(t, g.me, http.MethodPut, g.runEnc+"/"+enc.ID, body("elite", "executing")); rec.Code != http.StatusOK {
		t.Fatalf("run save = %d (%s), want 200", rec.Code, rec.Body)
	}
	if rec := do(t, g.me, http.MethodPut, g.enc+"/"+enc.ID, body("elite", "prepared")); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("module save = %d (%s), want 422", rec.Code, rec.Body)
	}
}
