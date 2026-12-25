package api

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/model"
)

// 94yz: a creature row keeps what reopens Monster Lab's editor on it.
func TestLabRecord(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	pusher := &stubPusher{}
	h.cfg.CombatPush = pusher
	g := newGame(t, h)
	body := func(name, ref, rec string) string {
		return fmt.Sprintf(`{"name":%q,"content":[{"id":"m","type":"monster","monster":{"count":1,"ref":{"game_id":%q}%s}}]}`, name, ref, rec)
	}
	const rec = `,"lab_record":{"name":"Grik","base":{"game_id":"goblin"},"steps":[{"id":"s1","on":false}]}`

	made := do(t, g.me, http.MethodPost, g.enc, body("Den", "goblin", rec))
	id := decodeJSON[model.Encounter](t, made).ID
	if made.Code != http.StatusCreated || id == "" {
		t.Fatalf("create = %d %s", made.Code, made.Body)
	}
	// The run shows the same creature, and pushing it leaves the record behind.
	for _, u := range []string{g.enc, g.runEnc} {
		if got := do(t, g.me, http.MethodGet, u+"/"+id, "").Body.String(); !strings.Contains(got, rec[1:]) {
			t.Fatalf("GET %s: record missing: %s", u, got)
		}
	}
	if r := do(t, g.me, http.MethodPost, g.runEnc+"/"+id+"/push-combat", ""); r.Code != http.StatusOK {
		t.Fatalf("push = %d %s", r.Code, r.Body)
	}
	if b, _ := json.Marshal(pusher.in); len(pusher.in.Monsters) != 1 || strings.Contains(string(b), "s1") {
		t.Fatalf("pushed %s", b)
	}

	put := func(b string) (int, string) {
		r := do(t, g.me, http.MethodPut, g.enc+"/"+id, b)
		return r.Code, r.Body.String()
	}
	if code, got := put(body("Den 2", "goblin", rec)); code != http.StatusOK || !strings.Contains(got, "lab_record") {
		t.Fatalf("unrelated edit = %d %s", code, got)
	}
	if code, got := put(body("Den 2", "goblin", `,"lab_record":[]`)); code != http.StatusBadRequest {
		t.Fatalf("bad record = %d %s", code, got)
	}

	// Too big to store: a 413 the GM can act on, and what was saved stays.
	// Random text barely compresses; "a"s do, so they are refused only by the 1 MiB request cap.
	random := make([]byte, 450<<10)
	_, _ = rand.Read(random)
	with := func(x string) string {
		return strings.Replace(body("Big", "goblin", rec), `"game_id":"goblin"}`, `"json":{"x":"`+x+`"}}`, 1)
	}
	big := with(base64.StdEncoding.EncodeToString(random))
	for _, b := range []string{big, with(strings.Repeat("a", 1<<20))} {
		if code, got := put(b); code != http.StatusRequestEntityTooLarge || !strings.Contains(got, "too big to save") {
			t.Fatalf("too big = %d %.200s", code, got)
		}
	}
	if r := do(t, g.me, http.MethodPost, g.enc, big); r.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("too big on create = %d %.200s", r.Code, r.Body)
	}
	if got := do(t, g.me, http.MethodGet, g.enc+"/"+id, "").Body.String(); !strings.Contains(got, "Den 2") {
		t.Fatalf("after a refused save: %.200s", got)
	}

	// Another creature under the old record: the record goes.
	if code, got := put(body("Den 2", "ogre", rec)); code != http.StatusOK || strings.Contains(got, "lab_record") {
		t.Fatalf("changed ref = %d %s", code, got)
	}

	// Over DynamoDB's 400 KB as plain JSON, but not gzipped (hm8b): saved, and listed whole.
	roomy := strings.Repeat("a", 900<<10)
	if code, got := put(with(roomy)); code != http.StatusOK || !strings.Contains(got, roomy) {
		t.Fatalf("roomy = %d %.200s", code, got)
	}
	if got := do(t, g.me, http.MethodGet, g.enc, "").Body.String(); !strings.Contains(got, roomy) {
		t.Fatalf("list after a roomy save: %.200s", got)
	}
}
