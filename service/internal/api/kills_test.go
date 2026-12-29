package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/521studios/encounter-builder-api/internal/store"
	"github.com/go-chi/chi/v5"
)

func TestMarkKill(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h)
	router := g.me
	rec := do(t, router, http.MethodPost, g.enc, goblins)
	var e model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &e)
	base := g.runEnc + "/" + e.ID

	if rec := do(t, router, http.MethodPost, base+"/kills", `{"eb_monster_key":"m1:2","killed":true}`); rec.Code != http.StatusOK {
		t.Fatalf("kill = %d %s", rec.Code, rec.Body)
	}
	// A full-replace PUT (the GM's autosave) never touches kills.
	if rec := do(t, router, http.MethodPut, base, goblins); rec.Code != http.StatusOK {
		t.Fatalf("autosave = %d %s", rec.Code, rec.Body)
	}
	rec = do(t, router, http.MethodGet, base, "")
	var got model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if k := got.Kills["m1:2"]; !k.Killed || k.Source != model.KillSourceEB || k.At.IsZero() || len(got.Kills) != 1 {
		t.Fatalf("kills after PUT = %+v", got.Kills)
	}
	// Un-kill.
	do(t, router, http.MethodPost, base+"/kills", `{"eb_monster_key":"m1:2","killed":false}`)
	rec = do(t, router, http.MethodGet, base, "")
	got = model.Encounter{}
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got.Kills["m1:2"].Killed {
		t.Fatalf("un-kill didn't stick: %+v", got.Kills)
	}

	for _, body := range []string{
		`{"eb_monster_key":"m1:3","killed":true}`, // count is 2
		`{"eb_monster_key":"nope:1","killed":true}`,
	} {
		if rec := do(t, router, http.MethodPost, base+"/kills", body); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s = %d, want 422", body, rec.Code)
		}
	}
	if rec := do(t, router, http.MethodPost, base+"/kills", `{"eb_monster_key":"m1:1","killed":true,"x":1}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field = %d, want 400", rec.Code)
	}
	// Released: the package is gone, so kills are frozen.
	stored, _ := h.cfg.Store.Get(context.Background(), g1(t, h), e.ID)
	stored.Status = model.StatusReleased
	_ = seedEnc(t, h, stored)
	if rec := do(t, router, http.MethodPost, base+"/kills", `{"eb_monster_key":"m1:1","killed":true}`); rec.Code != http.StatusConflict {
		t.Fatalf("released = %d, want 409", rec.Code)
	}
}

// ribnv: a kill marked in EB goes to lets-roll while the linked room is executing,
// and is saved whatever lets-roll says. Its own reports never go back to it.
func TestMarkKill_PushesToLetsRoll(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	pusher := &stubPusher{killResults: map[string]string{"m1:2": "applied"}}
	h.cfg.CombatPush = pusher
	me, m, id, run := newRun(t, h)
	do(t, me, http.MethodPut, "/api/app/modules/"+m.ID+"/encounters/"+id, goblins)
	base := "/api/app/runs/" + run.ID + "/encounters/" + id
	kill := func(killed bool, want string) model.Kill {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"eb_monster_key": "m1:2", "killed": killed})
		rec := do(t, me, http.MethodPost, base+"/kills", string(body))
		if got := decodeJSON[killAnswer](t, rec); rec.Code != http.StatusOK || got.LetsRollKill != want || got.ID != id || got.Kills["m1:2"].Killed != killed {
			t.Fatalf("kill %v = %d %s, want lets_roll_kill %q", killed, rec.Code, rec.Body, want)
		}
		k := decodeJSON[model.Encounter](t, do(t, me, http.MethodGet, base, "")).Kills["m1:2"]
		if k.Killed != killed {
			t.Fatalf("stored kill = %+v, want %v", k, killed)
		}
		return k
	}
	sc := store.Scope{Module: m.ID, Run: run.ID, Mode: store.Progress}
	setStatus := func(s model.Status) {
		t.Helper()
		e, err := h.cfg.Store.Get(t.Context(), sc, id)
		if err != nil {
			t.Fatal(err)
		}
		e.Status = s
		if err := h.cfg.Store.Put(t.Context(), sc, e); err != nil {
			t.Fatal(err)
		}
	}

	setStatus(model.StatusExecuting)
	kill(true, "") // no linked game
	_ = do(t, me, http.MethodPut, "/api/app/runs/"+run.ID, `{"lets_roll_game_id":"g1"}`)
	for _, s := range []model.Status{model.StatusPrepared, model.StatusComplete} {
		setStatus(s)
		kill(true, "")
	}
	setStatus(model.StatusExecuting)
	h.cfg.CombatPush = nil
	kill(true, "") // push not configured
	h.cfg.CombatPush = pusher
	if len(pusher.kills) != 0 {
		t.Fatalf("pushed %+v, want nothing yet", pusher.kills)
	}

	for i, killed := range []bool{true, false} {
		k := kill(killed, "applied")
		if len(pusher.kills) != i+1 || pusher.game != "g1" {
			t.Fatalf("pushes = %+v to %q", pusher.kills, pusher.game)
		}
		if p := pusher.kills[i]; p.RunID != run.ID || p.EncounterID != id || len(p.Kills) != 1 || p.Kills[0].Key != "m1:2" || p.Kills[0].Killed != killed || !p.Kills[0].At.Equal(k.At) {
			t.Fatalf("push = %+v, want the saved kill %+v", p, k)
		}
	}
	pusher.killResults = map[string]string{}
	kill(true, "failed") // an answer without the creature
	pusher.killResults, pusher.err = map[string]string{"m1:2": "applied"}, errors.New("down")
	kill(false, "failed")

	// A closed tab doesn't stop the push, and an edit saved during it is in the answer.
	pusher.err = nil
	pusher.onKill = func(ctx context.Context) {
		if ctx.Err() != nil {
			t.Errorf("push context: %v", ctx.Err())
		}
		e, err := h.cfg.Store.Get(t.Context(), sc, id)
		if err != nil {
			t.Fatal(err)
		}
		e.CloseoutNotes = "edited meanwhile"
		if err := h.cfg.Store.Put(t.Context(), sc, e); err != nil {
			t.Fatal(err)
		}
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	rec := httptest.NewRecorder()
	me.ServeHTTP(rec, httptest.NewRequestWithContext(gone, http.MethodPost, base+"/kills", strings.NewReader(`{"eb_monster_key":"m1:2","killed":true}`)))
	if got := decodeJSON[killAnswer](t, rec); got.LetsRollKill != "applied" || got.CloseoutNotes != "edited meanwhile" {
		t.Fatalf("kill during an edit = %d %s", rec.Code, rec.Body)
	}
	pusher.onKill = nil

	sent := len(pusher.kills)
	lr := chi.NewRouter()
	lr.With(h.letsRollRunScope).Post("/api/app/lets-roll/games/{gameID}/runs/{runID}/encounters/{encounterID}/kill-reports", h.killReports)
	report := `{"kills":[{"eb_monster_key":"m1:2","killed":true,"at":"` + time.Now().UTC().Format(time.RFC3339Nano) + `"}]}`
	if rec := do(t, lr, http.MethodPost, "/api/app/lets-roll/games/g1/runs/"+run.ID+"/encounters/"+id+"/kill-reports", report); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "applied") {
		t.Fatalf("report = %d %s", rec.Code, rec.Body)
	}
	if len(pusher.kills) != sent {
		t.Fatal("a kill lets-roll reported was sent back to it")
	}
}

func TestMarkKill_LatestWins(t *testing.T) {
	var e model.Encounter
	t0 := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	if !e.MarkKill("a:1", model.Kill{Killed: true, At: t0}) {
		t.Fatal("first mark refused")
	}
	if e.MarkKill("a:1", model.Kill{Killed: false, At: t0.Add(-time.Second)}) || !e.Kills["a:1"].Killed {
		t.Fatal("older change applied")
	}
	if e.MarkKill("a:1", model.Kill{Killed: false, At: t0}) {
		t.Fatal("same-instant change applied")
	}
	if !e.MarkKill("a:1", model.Kill{Killed: false, At: t0.Add(time.Second)}) || e.Kills["a:1"].Killed {
		t.Fatal("newer change refused")
	}
}

func TestKillReports(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	g := newGame(t, h) // its run is linked to g1, so lets-roll can report against it
	gm := g.me
	lr := chi.NewRouter() // the lrident middleware is tested in its own package
	lr.With(h.letsRollRunScope).Post("/api/app/lets-roll/games/{gameID}/runs/{runID}/encounters/{encounterID}/kill-reports", h.killReports)

	rec := do(t, gm, http.MethodPost, g.enc, goblins)
	var e model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &e)
	base := g.runEnc + "/" + e.ID
	report := func(body string) (int, map[string]string) {
		rec := do(t, lr, http.MethodPost, strings.Replace(g.runEnc, "/api/app/", "/api/app/lets-roll/games/g1/", 1)+"/"+e.ID+"/kill-reports", body)
		var out struct{ Results map[string]string }
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out.Results
	}
	t1 := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)

	// Prepared: not in combat yet.
	if code, _ := report(`{"kills":[{"eb_monster_key":"m1:1","killed":true,"at":"` + t1 + `"}]}`); code != http.StatusConflict {
		t.Fatalf("prepared = %d, want 409", code)
	}
	do(t, gm, http.MethodPut, base, `{"name":"Goblins","status":"executing","content":`+goblinsContent+`}`)

	code, res := report(`{"kills":[{"eb_monster_key":"m1:1","killed":true,"at":"` + t1 + `"},{"eb_monster_key":"m9:1","killed":true,"at":"` + t1 + `"}]}`)
	if code != http.StatusOK || res["m1:1"] != "applied" || res["m9:1"] != "unknown" {
		t.Fatalf("report = %d %v", code, res)
	}
	// Equal at is stale; the GM's later mark in EB beats an older report.
	if _, res := report(`{"kills":[{"eb_monster_key":"m1:1","killed":false,"at":"` + t1 + `"}]}`); res["m1:1"] != "stale" {
		t.Fatalf("tie = %v, want stale", res)
	}
	do(t, gm, http.MethodPost, base+"/kills", `{"eb_monster_key":"m1:2","killed":true}`)
	if _, res := report(`{"kills":[{"eb_monster_key":"m1:2","killed":false,"at":"` + t1 + `"}]}`); res["m1:2"] != "stale" {
		t.Fatalf("older than GM mark = %v, want stale", res)
	}
	rec = do(t, gm, http.MethodGet, base, "")
	var got model.Encounter
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if k := got.Kills["m1:1"]; !k.Killed || k.Source != model.KillSourceLetsRoll || !got.Kills["m1:2"].Killed {
		t.Fatalf("kills = %+v", got.Kills)
	}

	if code, _ := report(`{"kills":[{"eb_monster_key":"m1:1","killed":true}]}`); code != http.StatusBadRequest {
		t.Fatalf("missing at = %d, want 400", code)
	}
	if code, _ := report(`{"kills":[{"eb_monster_key":"m1:1","killed":true,"at":"` + t1 + `"},{"eb_monster_key":"m1:1","killed":false,"at":"` + t1 + `"}]}`); code != http.StatusBadRequest {
		t.Fatalf("duplicate key = %d, want 400", code)
	}
	// A far-future at is clamped to now, so a later GM mark still wins.
	future := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339Nano)
	report(`{"kills":[{"eb_monster_key":"m1:2","killed":false,"at":"` + future + `"}]}`)
	do(t, gm, http.MethodPost, base+"/kills", `{"eb_monster_key":"m1:2","killed":true}`)
	rec = do(t, gm, http.MethodGet, base, "")
	got = model.Encounter{}
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if k := got.Kills["m1:2"]; !k.Killed || k.Source != model.KillSourceEB {
		t.Fatalf("GM mark after a future report = %+v, want killed by eb", k)
	}
	// Closed out: the package is built from the kills, so late reports are refused.
	do(t, gm, http.MethodPut, base, `{"name":"Goblins","status":"complete","content":`+goblinsContent+`}`)
	if code, _ := report(`{"kills":[{"eb_monster_key":"m1:1","killed":false,"at":"` + time.Now().UTC().Format(time.RFC3339Nano) + `"}]}`); code != http.StatusConflict {
		t.Fatalf("complete = %d, want 409", code)
	}
}

// oxgu.3: lets-roll reports kills against the run it was pushed from. Only a
// run linked to a lets-roll game is reachable, and the report lands in that
// run's play state, not the module's other runs.
func TestKillReports_RunKeyed(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	me, m, id, run := newRun(t, h)
	do(t, me, http.MethodPut, "/api/app/modules/"+m.ID+"/encounters/"+id, `{"name":"A1","content":`+goblinsContent+`}`)
	other := decodeJSON[model.Run](t, do(t, me, http.MethodPost, "/api/app/runs", `{"module_id":"`+m.ID+`"}`))
	lr := chi.NewRouter()
	lr.With(h.letsRollRunScope).Post("/api/app/lets-roll/games/{gameID}/runs/{runID}/encounters/{encounterID}/kill-reports", h.killReports)
	at := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	game := "g9"
	report := func(runID string) *httptest.ResponseRecorder {
		return do(t, lr, http.MethodPost, "/api/app/lets-roll/games/"+game+"/runs/"+runID+"/encounters/"+id+"/kill-reports",
			`{"kills":[{"eb_monster_key":"m1:1","killed":true,"at":"`+at+`"}]}`)
	}

	if rec := report(run.ID); rec.Code != http.StatusNotFound {
		t.Fatalf("unlinked run = %d, want 404", rec.Code)
	}
	if rec := report("nope"); rec.Code != http.StatusNotFound {
		t.Fatalf("missing run = %d, want 404", rec.Code)
	}
	do(t, me, http.MethodPut, "/api/app/runs/"+run.ID, `{"lets_roll_game_id":"g9"}`)
	base := "/api/app/runs/" + run.ID + "/encounters/" + id
	if rec := do(t, me, http.MethodPut, base, `{"name":"A1","status":"executing","content":`+goblinsContent+`}`); rec.Code != http.StatusOK {
		t.Fatalf("to executing = %d %s", rec.Code, rec.Body)
	}
	game = "g8" // the run was relinked: the old game's copy can't report into it
	if rec := report(run.ID); rec.Code != http.StatusNotFound {
		t.Fatalf("report from another game = %d, want 404", rec.Code)
	}
	game = "g9"
	rec := report(run.ID)
	var out struct{ Results map[string]string }
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != http.StatusOK || out.Results["m1:1"] != "applied" {
		t.Fatalf("report = %d %s", rec.Code, rec.Body)
	}
	if k := decodeJSON[model.Encounter](t, do(t, me, http.MethodGet, base, "")).Kills["m1:1"]; !k.Killed || k.Source != model.KillSourceLetsRoll {
		t.Fatalf("this run's kill = %+v", k)
	}
	if k, ok := decodeJSON[model.Encounter](t, do(t, me, http.MethodGet, "/api/app/runs/"+other.ID+"/encounters/"+id, "")).Kills["m1:1"]; ok {
		t.Fatalf("other run got the kill: %+v", k)
	}
}
