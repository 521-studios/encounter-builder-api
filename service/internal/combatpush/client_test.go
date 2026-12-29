package combatpush

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

func TestMonstersFrom_ExpandsCountAndSkipsNonMonsters(t *testing.T) {
	enc := model.Encounter{Content: []model.ContentItem{
		{ID: "a", Type: model.ContentMonster, Monster: &model.MonsterEntry{Ref: model.ContentRef{GameID: "gob"}, Count: 2, Adjustment: "none", Nickname: "Boss"}},
		{ID: "old", Type: model.ContentMonster, Monster: &model.MonsterEntry{Ref: model.ContentRef{GameID: "ogre"}, Count: 1, Adjustment: "elite"}},
		{ID: "h", Type: model.ContentHazard, Monster: &model.MonsterEntry{Ref: model.ContentRef{GameID: "trap"}, Count: 1}},
		{ID: "b", Type: model.ContentMonster, Monster: &model.MonsterEntry{Ref: model.ContentRef{GameID: "wolf"}}}, // count 0 → 1
		{ID: "m", Type: model.ContentMarkdown},
		{ID: "c", Type: model.ContentMonster, Monster: &model.MonsterEntry{Ref: model.ContentRef{JSON: []byte(`{"name":"Bog Thing"}`)}}},                                                    // custom with no HP: lets-roll would refuse it
		{ID: "d", Type: model.ContentMonster, Monster: &model.MonsterEntry{Ref: model.ContentRef{JSON: []byte(`{"name":"Mud Wight","stat_block":{"defense":{"hitpoints":[{"hp":30}]}}}`)}}}, // complete custom: pushed
	}, Kills: map[string]model.Kill{"a:2": {Killed: true}, "b:1": {Killed: false}}}
	got := MonstersFrom(enc)
	keys := []string{}
	for _, m := range got {
		keys = append(keys, m.Key)
	}
	if strings.Join(keys, ",") != "a:1,a:2,old:1,b:1,d:1" {
		t.Fatalf("keys = %v", keys)
	}
	if got[0].Killed || !got[1].Killed || got[3].Killed {
		t.Fatalf("killed flags: %+v", got)
	}
	if got[0].Nickname != "Boss" || got[0].Ref.GameID != "gob" {
		t.Fatalf("fields: %+v", got[0])
	}
}

// syys: elite/weak on a pristine ref goes as the Elite/Weak template Mod (legacy
// shape, no json); a derived ref keeps its own Mods and ignores adjustment.
func TestMonstersFrom_AdjustmentBecomesTemplateMod(t *testing.T) {
	derived := model.ContentRef{Base: &model.ContentRef{GameID: "ogre"}, Modifications: []json.RawMessage{json.RawMessage(`{"template_game_id":"fire"}`)}, JSON: json.RawMessage(`{"name":"Fire Ogre"}`)}
	enc := model.Encounter{Content: []model.ContentItem{
		{ID: "e", Type: model.ContentMonster, Monster: &model.MonsterEntry{Ref: model.ContentRef{GameID: "ogre", Version: "1.4"}, Count: 1, Adjustment: model.AdjustmentElite}},
		{ID: "w", Type: model.ContentMonster, Monster: &model.MonsterEntry{Ref: model.ContentRef{GameID: "fungi"}, Count: 2, Adjustment: model.AdjustmentWeak}},
		{ID: "d", Type: model.ContentMonster, Monster: &model.MonsterEntry{Ref: derived, Count: 1, Adjustment: model.AdjustmentElite}},
		{ID: "n", Type: model.ContentMonster, Monster: &model.MonsterEntry{Ref: model.ContentRef{GameID: "gob"}, Count: 1, Adjustment: model.AdjustmentNone}},
		{ID: "j", Type: model.ContentMonster, Monster: &model.MonsterEntry{Ref: model.ContentRef{GameID: "ogre", JSON: json.RawMessage(`{"name":"Ogre"}`)}, Count: 1, Adjustment: model.AdjustmentElite}},
		{ID: "i", Type: model.ContentMonster, Monster: &model.MonsterEntry{Ref: model.ContentRef{EntryID: "e-ogre", GameID: "ogre"}, Count: 1, Adjustment: model.AdjustmentElite}},
		{ID: "o", Type: model.ContentMonster, Monster: &model.MonsterEntry{Ref: model.ContentRef{EntryID: "e-gob"}, Count: 1, Adjustment: model.AdjustmentWeak}},
	}}
	got := MonstersFrom(enc)
	js := func(r model.ContentRef) string { b, _ := json.Marshal(r); return string(b) }
	want := map[int]string{
		0: `{"base":{"game_id":"ogre","version":"1.4"},"modifications":[{"template_entry_id":"` + eliteEntryID + `","template_game_id":"` + EliteTemplateID + `","template_name":"Elite"}]}`,
		1: `{"base":{"game_id":"fungi"},"modifications":[{"template_entry_id":"` + weakEntryID + `","template_game_id":"` + WeakTemplateID + `","template_name":"Weak"}]}`,
		2: `{"base":{"game_id":"fungi"},"modifications":[{"template_entry_id":"` + weakEntryID + `","template_game_id":"` + WeakTemplateID + `","template_name":"Weak"}]}`,
		3: js(derived),
		4: `{"game_id":"gob"}`,
		5: `{"base":{"game_id":"ogre"},"modifications":[{"template_entry_id":"` + eliteEntryID + `","template_game_id":"` + EliteTemplateID + `","template_name":"Elite"}]}`, // stray json dropped
		6: `{"base":{"entry_id":"e-ogre","game_id":"ogre"},"modifications":[{"template_entry_id":"` + eliteEntryID + `","template_game_id":"` + EliteTemplateID + `","template_name":"Elite"}]}`,
		7: `{"base":{"entry_id":"e-gob"},"modifications":[{"template_entry_id":"` + weakEntryID + `","template_game_id":"` + WeakTemplateID + `","template_name":"Weak"}]}`,
	}
	if len(got) != len(want) {
		t.Fatalf("got %d monsters, want %d", len(got), len(want))
	}
	for i, w := range want {
		if g := js(got[i].Ref); g != w {
			t.Errorf("monster %d ref = %s, want %s", i, g, w)
		}
	}
}

// The push carries a decodable presigned STS GetCallerIdentity whose SIGNED
// headers bind the audience and the exact push body hash.
func TestPush_SendsBoundSTSIdentity(t *testing.T) {
	var gotBody []byte
	var ident identity
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/games/42/eb_encounters" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		gotBody, _ = io.ReadAll(r.Body)
		if r.Header.Get("Authorization") != "Bearer gm-token" {
			t.Errorf("GM bearer not forwarded: %q", r.Header.Get("Authorization"))
		}
		raw, err := base64.StdEncoding.DecodeString(r.Header.Get("X-EB-Identity"))
		if err != nil || json.Unmarshal(raw, &ident) != nil {
			t.Errorf("X-EB-Identity not base64 JSON: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"lets_roll_encounter_id":7,"created":true,"kept":[{"eb_monster_key":"a:2","reason":"damaged"}]}`))
	}))
	defer srv.Close()

	c := New(srv.URL+"/", "staging", credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""), "us-east-2")
	c.now = func() time.Time { return time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC) }
	rcpt, err := c.Push(context.Background(), "gm-token", "42", Input{EncounterID: "e1", Name: "Hall"})
	if err != nil {
		t.Fatal(err)
	}
	if rcpt.LetsRollEncounterID != 7 || !rcpt.Created || len(rcpt.Kept) != 1 || rcpt.Kept[0].Reason != "damaged" {
		t.Fatalf("receipt = %+v", rcpt)
	}

	if ident.URL != "https://sts.us-east-2.amazonaws.com/" || ident.Method != http.MethodPost {
		t.Fatalf("sts target = %s %s", ident.Method, ident.URL)
	}
	if b, _ := base64.StdEncoding.DecodeString(ident.Body); string(b) != stsBody {
		t.Fatalf("sts body = %q", b)
	}
	h := http.Header(ident.Headers)
	sum := sha256.Sum256(gotBody)
	if h.Get("X-Eb-Audience") != "lets-roll-staging" || h.Get("X-Eb-Body-Sha256") != hex.EncodeToString(sum[:]) {
		t.Fatalf("binding headers = %v", h)
	}
	if h.Get("Host") != "sts.us-east-2.amazonaws.com" || h.Get("Content-Length") != "43" {
		t.Fatalf("host/content-length must be sent for an exact replay: %v", h)
	}
	authz := h.Get("Authorization")
	if !strings.Contains(authz, "/us-east-2/sts/aws4_request") ||
		!strings.Contains(authz, "x-eb-audience") || !strings.Contains(authz, "x-eb-body-sha256") {
		t.Fatalf("audience/body hash must be SIGNED headers: %s", authz)
	}
}

func TestPush_Non2xxIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "bad identity", http.StatusUnauthorized)
	}))
	defer srv.Close()
	c := New(srv.URL, "staging", aws.AnonymousCredentials{}, "us-east-2")
	c.creds = credentials.NewStaticCredentialsProvider("AKID", "SECRET", "")
	if _, err := c.Push(context.Background(), "gm-token", "42", Input{}); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("err = %v, want 401", err)
	}
}

type fixedTokens struct {
	tok string
	err error
}

func (f fixedTokens) Token(context.Context) (string, error) { return f.tok, f.err }

// we5k.2.6: with a token source the push carries EB's service token and the GM's
// token in their own headers, and no STS identity or Authorization at all.
func TestPush_ServiceTokenMode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Service-Token") != "svc-tok" || r.Header.Get("X-Access-Token") != "gm-token" {
			t.Errorf("headers: svc=%q access=%q", r.Header.Get("X-Service-Token"), r.Header.Get("X-Access-Token"))
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-EB-Identity") != "" {
			t.Error("old-scheme headers sent in service-token mode")
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "staging", aws.AnonymousCredentials{}, "us-east-2")
	c.Tokens = fixedTokens{tok: "svc-tok"}
	if _, err := c.Push(context.Background(), "gm-token", "42", Input{}); err != nil {
		t.Fatalf("Push: %v", err)
	}
	c.Tokens = fixedTokens{err: errors.New("auth down")}
	if _, err := c.Push(context.Background(), "gm-token", "42", Input{}); err == nil || !strings.Contains(err.Error(), "service token") {
		t.Fatalf("err = %v, want a service token error", err)
	}
}

// ribnv: the eb_kills route and body, as agreed with lets-roll.
func TestPushKills(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		want := `{"eb_run_id":"r1","eb_encounter_id":"e1","kills":[{"eb_monster_key":"m1:2","killed":false,"at":"2026-12-29T16:00:00.5Z"}]}`
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/games/42/eb_kills" || string(body) != want {
			t.Errorf("%s %s %s", r.Method, r.URL.Path, body)
		}
		if r.Header.Get("X-Service-Token") != "svc-tok" || r.Header.Get("X-Access-Token") != "gm-token" {
			t.Error("want the service token and the GM's")
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"results":{"m1:2":"stale"}}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "staging", aws.AnonymousCredentials{}, "us-east-2")
	c.Tokens = fixedTokens{tok: "svc-tok"}
	in := Kills{RunID: "r1", EncounterID: "e1", Kills: []Kill{{Key: "m1:2", At: time.Date(2026, 12, 29, 16, 0, 0, 5e8, time.UTC)}}}
	if got, err := c.PushKills(context.Background(), "gm-token", "42", in); err != nil || got["m1:2"] != "stale" {
		t.Fatalf("PushKills = %v %v", got, err)
	}
	status = http.StatusNotFound
	if _, err := c.PushKills(context.Background(), "gm-token", "42", in); err == nil {
		t.Fatal("a 404 must be an error")
	}
}
