package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/store"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func one(id string) answer             { return answer{EntryID: id} }
func several(cs ...candidate) answer   { return answer{Candidates: cs} }
func cand(typ string) candidate        { return candidate{"E-" + typ, typ, "X"} }
func encounter(content string) string  { return `{"content":[` + content + `],"name":"Room"}` }
func monster(typ, inner string) string { return `{"monster":{` + inner + `},"type":"` + typ + `"}` }

// all is an id that an entry of every type here shares, except where a test needs fewer.
var answers = map[string]answer{
	"a": one("E-a"), "gone": {Gone: true},
	"all":      several(cand("curses"), cand("hazards"), cand("monsters"), cand("monster_templates"), cand("spells"), cand("weapons")),
	"pair":     several(cand("equipment"), cand("weapons")),
	"trio":     several(cand("equipment"), cand("weapons"), cand("armor")),
	"people-1": several(cand("npcs"), cand("spells")),
	"people":   several(cand("monsters"), cand("npcs")),
	"plain":    several(cand("feats"), cand("spells")),
	"weather":  several(cand("weatherhazards"), cand("spells")), "storm": several(cand("weatherhazards"), cand("hazards")),
	"disease": several(cand("diseases"), cand("spells")), "poison": several(cand("equipment"), cand("spells")),
	"shield": several(cand("shields"), cand("spells")), "armor": several(cand("armor"), cand("spells")),
}

func TestFill(t *testing.T) {
	for name, tc := range map[string]struct{ in, want, left string }{
		"a creature row":    {monster("monster", `"ref":{"game_id":"all"}`), monster("monster", `"ref":{"entry_id":"E-monsters","game_id":"all"}`), ""},
		"a hazard row":      {monster("hazard", `"ref":{"game_id":"all"}`), monster("hazard", `"ref":{"entry_id":"E-hazards","game_id":"all"}`), ""},
		"an affliction row": {monster("affliction", `"ref":{"game_id":"all"}`), monster("affliction", `"ref":{"entry_id":"E-curses","game_id":"all"}`), ""},
		"a weather hazard":  {monster("hazard", `"ref":{"game_id":"weather"}`), monster("hazard", `"ref":{"entry_id":"E-weatherhazards","game_id":"weather"}`), ""},
		"two hazards":       {monster("hazard", `"ref":{"game_id":"storm"}`), monster("hazard", `"ref":{"game_id":"storm"}`), "monster.ref.game_id:ambiguous"},
		"a disease row":     {monster("affliction", `"ref":{"game_id":"disease"}`), monster("affliction", `"ref":{"entry_id":"E-diseases","game_id":"disease"}`), ""},
		"a poison row":      {monster("affliction", `"ref":{"game_id":"poison"}`), monster("affliction", `"ref":{"entry_id":"E-equipment","game_id":"poison"}`), ""},
		"a shield, armor, and a scroll's spell": {
			`{"treasure":{"ref":{"game_id":"shield"}}},{"treasure":{"ref":{"game_id":"armor","modifications":[{"effect_game_id":"plain"}]}}}`,
			`{"treasure":{"ref":{"entry_id":"E-shields","game_id":"shield"}}},{"treasure":{"ref":{"entry_id":"E-armor","game_id":"armor","modifications":[{"effect_entry_id":"E-spells","effect_game_id":"plain"}]}}}`, ""},
		"what an add step borrows from": {
			monster("monster", `"ref":{"modifications":[{"kind":"add","params":{"from":{"game_id":"people-1"}}},{"kind":"add","params":{"from":{"game_id":"poison"}}}]}`),
			monster("monster", `"ref":{"modifications":[{"kind":"add","params":{"from":{"entry_id":"E-npcs","game_id":"people-1"}}},{"kind":"add","params":{"from":{"entry_id":"E-equipment","game_id":"poison"}}}]}`), ""},
		"a treasure row":      {`{"treasure":{"ref":{"game_id":"all"}},"type":"treasure"}`, `{"treasure":{"ref":{"entry_id":"E-weapons","game_id":"all"}},"type":"treasure"}`, ""},
		"equipment or weapon": {`{"treasure":{"ref":{"game_id":"pair"}}}`, `{"treasure":{"ref":{"entry_id":"E-weapons","game_id":"pair"}}}`, ""},
		"a hazard's loadout is still items": {
			monster("hazard", `"loadout":[{"ref":{"game_id":"all"}}]`), monster("hazard", `"loadout":[{"ref":{"entry_id":"E-weapons","game_id":"all"}}]`), ""},
		"table rows": {
			`{"table":{"rows":[{"monster":{"ref":{"game_id":"all"}}},{"treasure":{"ref":{"game_id":"all"}}}]},"type":"table"}`,
			`{"table":{"rows":[{"monster":{"ref":{"entry_id":"E-monsters","game_id":"all"}}},{"treasure":{"ref":{"entry_id":"E-weapons","game_id":"all"}}}]},"type":"table"}`, ""},
		"base and the older modification forms": {
			monster("monster", `"ref":{"base":{"game_id":"all"},"modifications":[{"template_game_id":"all"},{"effect_game_id":"pair"},{"replacement_game_id":"all"}]}`),
			monster("monster", `"ref":{"base":{"entry_id":"E-monsters","game_id":"all"},"modifications":[{"template_entry_id":"E-monster_templates","template_game_id":"all"},{"effect_entry_id":"E-weapons","effect_game_id":"pair"},{"replacement_entry_id":"E-spells","replacement_game_id":"all"}]}`), ""},
		"a Monster Lab record, its steps by kind": {
			monster("monster", `"lab_record":{"base":{"game_id":"all"},"steps":[`+
				`{"kind":"template","params":{"game_id":"all","selections":[{"replacement_game_id":"all"}]}},`+
				`{"kind":"equip","params":{"game_id":"all","replaced":{"game_id":"pair"},"worn":{"x":{"game_id":"all"}}}},`+
				`{"kind":"unequip","params":{"game_id":"all"}},{"kind":"item_effect","params":{"game_id":"plain"}},`+
				`{"kind":"add","params":{"from":{"game_id":"plain"}}},{"kind":"add","params":{"from":{"game_id":"a"}}},{"kind":"new","params":{"game_id":"all"}}]}`),
			monster("monster", `"lab_record":{"base":{"entry_id":"E-monsters","game_id":"all"},"steps":[`+
				`{"kind":"template","params":{"entry_id":"E-monster_templates","game_id":"all","selections":[{"replacement_entry_id":"E-spells","replacement_game_id":"all"}]}},`+
				`{"kind":"equip","params":{"entry_id":"E-weapons","game_id":"all","replaced":{"entry_id":"E-weapons","game_id":"pair"},"worn":{"x":{"entry_id":"E-weapons","game_id":"all"}}}},`+
				`{"kind":"unequip","params":{"entry_id":"E-weapons","game_id":"all"}},{"kind":"item_effect","params":{"entry_id":"E-spells","game_id":"plain"}},`+
				`{"kind":"add","params":{"from":{"game_id":"plain"}}},{"kind":"add","params":{"from":{"entry_id":"E-a","game_id":"a"}}},{"kind":"new","params":{"game_id":"all"}}]}`),
			"steps[4].params.from.game_id:ambiguous,steps[6].params.game_id:ambiguous"},
		"never guessed": {
			`{"treasure":{"ref":{"game_id":"trio"}}},{"treasure":{"ref":{"game_id":"plain"}}},{"treasure":{"ref":{"game_id":"gone"}}},{"treasure":{"ref":{"game_id":"nope"}}},` + monster("monster", `"ref":{"game_id":"people"}`),
			`{"treasure":{"ref":{"game_id":"trio"}}},{"treasure":{"ref":{"game_id":"plain"}}},{"treasure":{"ref":{"game_id":"gone"}}},{"treasure":{"ref":{"game_id":"nope"}}},` + monster("monster", `"ref":{"game_id":"people"}`),
			"content[0].treasure.ref.game_id:ambiguous,content[1].treasure.ref.game_id:ambiguous,content[2].treasure.ref.game_id:the entry is gone,content[3].treasure.ref.game_id:no match,content[4].monster.ref.game_id:ambiguous"},
		"a modification that doesn't say its type": {
			`{"treasure":{"ref":{"modifications":[{"game_id":"all"},{"other_game_id":"all"},{"other_game_id":"a"}]}}}`,
			`{"treasure":{"ref":{"modifications":[{"game_id":"all"},{"other_game_id":"all"},{"other_entry_id":"E-a","other_game_id":"a"}]}}}`,
			"modifications[0].game_id:ambiguous,modifications[1].other_game_id:ambiguous"},
		"already done, and a sibling that isn't": {
			`{"treasure":{"ref":{"entry_id":"kept","game_id":"a"}}},{"treasure":{"ref":{"game_id":"a"}}}`,
			`{"treasure":{"ref":{"entry_id":"kept","game_id":"a"}}},{"treasure":{"ref":{"entry_id":"E-a","game_id":"a"}}}`, ""},
		"snapshots, and keys that aren't ids": {
			`{"treasure":{"ref":{"game_id":"a","json":{"game_id":"a"},"modifications":[{"kind":"set","params":{"value":{"game_id":"a"}}},{"kind":"add","params":{"item":{"game_id":"a"}}}]}},"endgame_id":"a","n":1.50,"x_game_id":""}`,
			`{"endgame_id":"a","n":1.50,"treasure":{"ref":{"entry_id":"E-a","game_id":"a","json":{"game_id":"a"},"modifications":[{"kind":"set","params":{"value":{"game_id":"a"}}},{"kind":"add","params":{"item":{"game_id":"a"}}}]}},"x_game_id":""}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			got, res, err := fill(json.RawMessage(encounter(tc.in)), answers)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != encounter(tc.want) {
				t.Errorf("got  %s\nwant %s", got, encounter(tc.want))
			}
			var left []string
			for _, l := range res.left {
				left = append(left, l.path+":"+l.reason)
			}
			want := strings.Split(tc.left, ",")
			if tc.left == "" {
				want = nil
			}
			if len(left) != len(want) {
				t.Fatalf("left %v", left)
			}
			for i := range want {
				if !strings.HasSuffix(left[i], want[i]) {
					t.Errorf("left[%d] = %s, want %s", i, left[i], want[i])
				}
			}
			if _, again, _ := fill(got, answers); again.filled != 0 {
				t.Errorf("a second run filled %d more", again.filled)
			}
		})
	}
}

// Encounters from before the single content list keep their rows in these.
func TestFillOldLists(t *testing.T) {
	in := `{"afflictions":[{"ref":{"game_id":"all"}}],"challenges":[{"monster":{"ref":{"game_id":"all"}},"type":"hazard"}],"hazards":[{"ref":{"game_id":"all"}}],"monsters":[{"ref":{"game_id":"all"}}],"treasure":[{"ref":{"game_id":"all"}}]}`
	want := `{"afflictions":[{"ref":{"entry_id":"E-curses","game_id":"all"}}],"challenges":[{"monster":{"ref":{"entry_id":"E-hazards","game_id":"all"}},"type":"hazard"}],"hazards":[{"ref":{"entry_id":"E-hazards","game_id":"all"}}],"monsters":[{"ref":{"entry_id":"E-monsters","game_id":"all"}}],"treasure":[{"ref":{"entry_id":"E-weapons","game_id":"all"}}]}`
	if got, _, err := fill(json.RawMessage(in), answers); err != nil || string(got) != want {
		t.Errorf("got  %s, %v\nwant %s", got, err, want)
	}
}

func TestFillNothing(t *testing.T) {
	in := `{ "b": 1, "a": 2 }`
	if got, _, err := fill(json.RawMessage(in), answers); err != nil || string(got) != in {
		t.Errorf("got %s, %v", got, err)
	}
	if _, _, err := fill(json.RawMessage(`{`), answers); err == nil {
		t.Error("no error for unreadable JSON")
	}
}

type fakeEditor struct {
	now   map[string]string // each encounter as it is stored now
	errs  map[string]error
	calls int
}

func (f *fakeEditor) EditModuleEncounter(_ context.Context, moduleID, id string, edit func(json.RawMessage) (json.RawMessage, error)) error {
	f.calls++
	k := moduleID + "/" + id
	b, err := edit(json.RawMessage(f.now[k]))
	if f.errs[k] != nil { // like the real store, a save fails after edit has run
		return f.errs[k]
	}
	if err == nil {
		f.now[k] = string(b)
	}
	return err
}

func treasure(ref string) string { return encounter(`{"treasure":{"ref":` + ref + `}}`) }

func TestRun(t *testing.T) {
	setup := func() ([]row, *fakeEditor) {
		rows := []row{
			{moduleID: "m", id: "fill", payload: json.RawMessage(treasure(`{"game_id":"a"}`))},
			{moduleID: "m", id: "ambiguous", payload: json.RawMessage(treasure(`{"modifications":[{"effect_game_id":"trio","effect_name":"Runed"}]}`))},
			{moduleID: "m", id: "done", payload: json.RawMessage(treasure(`{"entry_id":"k","game_id":"a"}`))},
			{moduleID: "m", id: "again", payload: json.RawMessage(treasure(`{"game_id":"a"}`))},
		}
		f := &fakeEditor{now: map[string]string{}, errs: map[string]error{}}
		for _, r := range rows {
			f.now["m/"+r.id] = string(r.payload)
		}
		return rows, f
	}
	resolve := func(_ context.Context, ids []string) (map[string]answer, error) {
		if got := strings.Join(ids, ","); got != "a,trio" {
			t.Errorf("resolved %s", got)
		}
		return answers, nil
	}
	check := func(t *testing.T, out string, wants ...string) {
		t.Helper()
		for _, w := range wants {
			if !strings.Contains(out, w) {
				t.Errorf("missing %q in\n%s", w, out)
			}
		}
	}
	ctx := context.Background()

	t.Run("a dry run only reports", func(t *testing.T) {
		rows, st := setup()
		var out bytes.Buffer
		if err := run(ctx, &out, rows, resolve, st, false); err != nil || st.calls != 0 {
			t.Errorf("err %v, %d edits", err, st.calls)
		}
		check(t, out.String(),
			`LEFT module m encounter ambiguous "Room" content[0].treasure.ref.modifications[0].effect_game_id "Runed" trio: ambiguous; equipment "X" E-equipment; weapons "X" E-weapons; armor "X" E-armor`,
			"4 encounters, 2 distinct", "1 already done, 2 come to one entry, 0 written", "1 ambiguous, 0 gone, 0 no match")
	})
	t.Run("a write fills each encounter as it is now", func(t *testing.T) {
		rows, st := setup()
		st.now["m/fill"] = `{"content":[{"treasure":{"ref":{"game_id":"a"}}},{"treasure":{"ref":{"game_id":"a"}}}],"name":"Renamed"}`
		st.now["m/again"] = treasure(`{"entry_id":"theirs","game_id":"a"}`) // saved since the scan
		var out bytes.Buffer
		if err := run(ctx, &out, rows, resolve, st, true); err != nil {
			t.Fatal(err)
		}
		if got := st.now["m/fill"]; got != `{"content":[{"treasure":{"ref":{"entry_id":"E-a","game_id":"a"}}},{"treasure":{"ref":{"entry_id":"E-a","game_id":"a"}}}],"name":"Renamed"}` {
			t.Errorf("stored %s", got)
		}
		if got := st.now["m/again"]; st.calls != 2 || got != treasure(`{"entry_id":"theirs","game_id":"a"}`) {
			t.Errorf("%d edits, stored %s", st.calls, got)
		}
		check(t, out.String(), "2 written", "0 deleted since the scan, 0 failed")
	})
	t.Run("failures are listed and fail the run; a deleted encounter doesn't", func(t *testing.T) {
		rows, st := setup()
		rows = append(rows, row{moduleID: "m", id: "bad", err: errors.New("unreadable")}, row{moduleID: "m", id: "cut", payload: json.RawMessage(`{"name":`)})
		st.errs["m/fill"], st.errs["m/again"] = store.ErrNotFound, store.ErrConflict
		var out bytes.Buffer
		if err := run(ctx, &out, rows, resolve, st, true); err == nil {
			t.Error("no error")
		}
		check(t, out.String(), "FAILED module m encounter again: changed while saving", "FAILED module m encounter bad: unreadable", "FAILED module m encounter cut: unexpected EOF", "0 written", "1 deleted since the scan, 3 failed")
	})
	t.Run("nothing is written when the ids can't be resolved", func(t *testing.T) {
		rows, st := setup()
		down := errors.New("down")
		err := run(ctx, io.Discard, rows, func(context.Context, []string) (map[string]answer, error) { return nil, down }, st, true)
		if !errors.Is(err, down) || st.calls != 0 {
			t.Errorf("err %v, %d edits", err, st.calls)
		}
	})
}

func TestParseArgs(t *testing.T) {
	if env, write, err := parseArgs([]string{"-env", "staging"}); err != nil || env != "staging" || write {
		t.Errorf("%s %v %v", env, write, err)
	}
	if _, write, err := parseArgs([]string{"-env", "production", "-write"}); err != nil || !write {
		t.Errorf("%v %v", write, err)
	}
	for env, url := range resolveURLs { // a table is never filled from the other environment's index
		if strings.Contains(url, ".staging.") != (env == "staging") {
			t.Errorf("%s resolves at %s", env, url)
		}
	}
	for _, args := range [][]string{{}, {"-env", "dev"}, {"-env", "staging", "write"}, {"-bogus"}} {
		if _, _, err := parseArgs(args); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
}

func TestResolve(t *testing.T) {
	var sizes []int
	reply := func(refs []map[string]string) any { return refs }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if sum := sha256.Sum256(body); r.Header.Get("x-amz-content-sha256") != hex.EncodeToString(sum[:]) {
			http.Error(w, "bad hash", http.StatusForbidden)
			return
		}
		var in struct{ Refs []map[string]string }
		_ = json.Unmarshal(body, &in)
		sizes = append(sizes, len(in.Refs))
		for _, ref := range in.Refs {
			ref["entry_id"] = "E-" + ref["game_id"]
		}
		_ = json.NewEncoder(w).Encode(reply(in.Refs))
	}))
	defer srv.Close()
	res := &resolver{url: srv.URL, http: srv.Client()}
	var ids []string
	for i := range maxResolveRefs + 1 {
		ids = append(ids, fmt.Sprint(i))
	}
	got, err := res.resolve(context.Background(), ids)
	if err != nil || len(got) != len(ids) || got["500"].EntryID != "E-500" || fmt.Sprint(sizes) != "[500 1]" {
		t.Errorf("%d answers in calls of %v, err %v", len(got), sizes, err)
	}
	reply = func(refs []map[string]string) any { return refs[:1] }
	if _, err := res.resolve(context.Background(), ids[:2]); err == nil {
		t.Error("a short reply: no error")
	}
	reply = func(refs []map[string]string) any { refs[0]["game_id"] = "other"; return refs }
	if _, err := res.resolve(context.Background(), ids[:2]); err == nil {
		t.Error("an answer for another id: no error")
	}
	res.url += "/\x7f"
	if _, err := res.resolve(context.Background(), ids[:1]); err == nil {
		t.Error("a bad url: no error")
	}
}

func TestResolveUnreadable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>") }))
	res := &resolver{url: srv.URL, http: srv.Client()}
	if _, err := res.resolve(context.Background(), []string{"a"}); err == nil || !strings.Contains(err.Error(), "decode answers") {
		t.Errorf("a page, not JSON: err = %v", err)
	}
	srv.Close()
	if _, err := res.resolve(context.Background(), []string{"a"}); err == nil {
		t.Error("a server that's down: no error")
	}
}

func TestResolveRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no entry ids yet", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	_, err := (&resolver{url: srv.URL, http: srv.Client()}).resolve(context.Background(), []string{"a"})
	if err == nil || !strings.Contains(err.Error(), "no entry ids yet") {
		t.Errorf("err = %v", err)
	}
}

type fakeScan struct {
	pages []*dynamodb.ScanOutput
	in    []*dynamodb.ScanInput
}

func (f *fakeScan) Scan(_ context.Context, in *dynamodb.ScanInput, _ ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error) {
	f.in = append(f.in, in)
	if len(f.in) > len(f.pages) {
		return nil, errors.New("throttled")
	}
	return f.pages[len(f.in)-1], nil
}

func TestScan(t *testing.T) {
	s := func(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }
	f := &fakeScan{pages: []*dynamodb.ScanOutput{
		{Items: []map[string]types.AttributeValue{{"pk": s("MODULE#m"), "sk": s("ENCOUNTER#1"), "payload": s(`{"name":"Room"}`)}}, LastEvaluatedKey: map[string]types.AttributeValue{"pk": s("MODULE#m")}},
		{Items: []map[string]types.AttributeValue{{"pk": s("MODULE#m"), "sk": s("ENCOUNTER#2")}}},
	}}
	rows, err := scan(context.Background(), f, "t")
	if err != nil || len(rows) != 2 {
		t.Fatalf("%d rows, %v", len(rows), err)
	}
	if r := rows[0]; r.moduleID != "m" || r.id != "1" || r.name() != "Room" || r.err != nil {
		t.Errorf("%+v", r)
	}
	if rows[1].err == nil {
		t.Error("a row without a payload: no error")
	}
	v := f.in[0].ExpressionAttributeValues
	if v[":pk"].(*types.AttributeValueMemberS).Value != "MODULE#" || v[":sk"].(*types.AttributeValueMemberS).Value != "ENCOUNTER#" {
		t.Errorf("scanned %v", v)
	}
	if got := *f.in[0].FilterExpression; got != "begins_with(pk, :pk) AND begins_with(sk, :sk)" {
		t.Errorf("scanned for %s", got)
	}
	if c := f.in[0].ConsistentRead; c == nil || !*c {
		t.Error("the scan can miss a save made just before it")
	}
	short := &fakeScan{pages: f.pages[:1]} // its second page fails
	if _, err := scan(context.Background(), short, "t"); err == nil {
		t.Error("part of the table was taken for all of it")
	}
}
