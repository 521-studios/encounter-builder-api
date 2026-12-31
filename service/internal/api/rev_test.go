package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/model"
)

// 65f2k step 2: a save that sends the rev it started from can't write over someone else's.
func TestStaleSavesAreRefused(t *testing.T) {
	type answer struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Level   int    `json:"party_level"`
		Rev     string `json:"rev"`
		Error   string `json:"error"`
		Current *struct {
			Name  string `json:"name"`
			Level int    `json:"party_level"`
			Rev   string `json:"rev"`
		} `json:"current"`
	}
	h, _ := newHandler(t, true, 0)
	me := moduleRoutes(h, "u7")
	call := func(method, path, body string, want int) answer {
		t.Helper()
		rec := do(t, me, method, path, body)
		if rec.Code != want {
			t.Fatalf("%s %s %s = %d %s, want %d", method, path, body, rec.Code, rec.Body, want)
		}
		return decodeJSON[answer](t, rec)
	}
	made := call("POST", "/api/app/modules", `{"name":"AV"}`, 201)
	mod := "/api/app/modules/" + made.ID
	if got := call("GET", mod, "", 200); made.Rev == "" || got.Rev != made.Rev {
		t.Fatalf("made with rev %q, read with %q", made.Rev, got.Rev)
	}
	room := mod + "/encounters/" + call("POST", mod+"/encounters", `{"name":"R"}`, 201).ID
	chapter := mod + "/chapters/" + call("POST", mod+"/chapters", `{"name":"C"}`, 201).ID

	for _, path := range []string{mod, room, chapter, mod + "/settings"} {
		body := func(n, rev string) string {
			b := `{"name":"` + n + `"`
			if strings.HasSuffix(path, "/settings") {
				b = `{"party_level":` + n
			}
			if rev != "" {
				b += `,"rev":"` + rev + `"`
			}
			return b + "}"
		}
		is := func(a answer, n string) bool { return a.Name == n || string(rune('0'+a.Level)) == n }
		// A chapter has no GET of its own, so take the first rev from a save.
		var first string
		if path == chapter {
			first = call("PUT", path, body("1", ""), 200).Rev
		} else {
			first = call("GET", path, "", 200).Rev
		}
		second := call("PUT", path, body("2", first), 200)
		if first == "" || second.Rev == "" || second.Rev == first || !is(second, "2") {
			t.Fatalf("%s: revs %q then %+v", path, first, second)
		}
		no := call("PUT", path, body("3", first), http.StatusConflict)
		if no.Error == "" || no.Current == nil || no.Current.Rev != second.Rev || !is(answer{Name: no.Current.Name, Level: no.Current.Level}, "2") {
			t.Fatalf("%s: stale answer %+v, want what's there now (%s)", path, no, second.Rev)
		}
		if path != chapter {
			if got := call("GET", path, "", 200); got.Rev != second.Rev || !is(got, "2") {
				t.Fatalf("%s: after a refused save %+v", path, got)
			}
		}
		merged := call("PUT", path, body("4", no.Current.Rev), 200)
		if script := call("PUT", path, body("5", ""), 200); !is(script, "5") || script.Rev == merged.Rev {
			t.Fatalf("%s: a save with no rev = %+v", path, script)
		}
	}

	// Lists carry the same revs as the things themselves.
	one := call("GET", room, "", 200)
	if l := decodeJSON[[]model.Encounter](t, do(t, me, "GET", mod+"/encounters", "")); len(l) != 1 || l[0].Rev != one.Rev {
		t.Fatalf("list %+v, want rev %s", l, one.Rev)
	}
	if l := decodeJSON[[]model.Chapter](t, do(t, me, "GET", mod+"/chapters", "")); len(l) != 1 || l[0].Rev == "" {
		t.Fatalf("chapters %+v", l)
	}
	if l := decodeJSON[[]model.Module](t, do(t, me, "GET", "/api/app/modules", "")); len(l) != 1 || l[0].Rev != call("GET", mod, "", 200).Rev {
		t.Fatalf("modules %+v", l)
	}

	// A run has the module's room's rev, and playing doesn't change it.
	runID := decodeJSON[struct {
		ID string `json:"id"`
	}](t, do(t, me, "POST", "/api/app/runs", `{"name":"Fri","module_id":"`+strings.TrimPrefix(mod, "/api/app/modules/")+`"}`)).ID
	inRun := "/api/app/runs/" + runID + "/encounters/" + one.ID
	if got := call("GET", inRun, "", 200); got.Rev != one.Rev {
		t.Fatalf("run's rev %s, module's %s", got.Rev, one.Rev)
	}
	if got := call("PUT", inRun, `{"name":"5","status":"complete","rev":"`+one.Rev+`"}`, 200); got.Rev != one.Rev {
		t.Fatalf("playing changed the rev: %s, was %s", got.Rev, one.Rev)
	}
	if got := call("GET", room, "", 200); got.Rev != one.Rev {
		t.Fatalf("playing changed the module: %+v", got)
	}
}

// Someone else's save lands after the handler has read the thing and before it writes.
func TestSavesRacingEachOther(t *testing.T) {
	h, mem := newHandler(t, true, 0)
	me := moduleRoutes(h, "u7")
	id := func(path, body string) string {
		return decodeJSON[model.Module](t, do(t, me, "POST", path, body)).ID
	}
	mod := "/api/app/modules/" + id("/api/app/modules", `{"name":"AV"}`)
	for sk, path := range map[string]string{
		"META":       mod,
		"ENCOUNTER#": mod + "/encounters/" + id(mod+"/encounters", `{"name":"R"}`),
		"CHAPTER#":   mod + "/chapters/" + id(mod+"/chapters", `{"name":"C"}`),
		"SETTINGS":   mod + "/settings",
	} {
		body := func(mine bool, rev string) string {
			b := `{"name":"theirs"`
			if mine {
				b = `{"name":"mine"`
			}
			if sk == "SETTINGS" {
				b = `{"party_level":5`
			}
			if rev != "" {
				b += `,"rev":"` + rev + `"`
			}
			return b + "}"
		}
		type answer struct {
			Rev     string
			Current struct{ Name, Rev string }
		}
		rev := decodeJSON[answer](t, do(t, me, "PUT", path, body(true, ""))).Rev
		var theirs string
		mem.onGet = func(got string) {
			if strings.HasPrefix(got, sk) {
				mem.onGet = nil
				theirs = decodeJSON[answer](t, do(t, me, "PUT", path, body(false, ""))).Rev
			}
		}
		rec := do(t, me, "PUT", path, body(true, rev))
		if got := decodeJSON[answer](t, rec).Current; rec.Code != http.StatusConflict || theirs == "" || got.Rev != theirs || (sk != "SETTINGS" && got.Name != "theirs") {
			t.Errorf("%s: %d %s, want a 409 with theirs (%s)", sk, rec.Code, rec.Body, theirs)
		}
	}
}

// A module deleted while it's being saved comes back whole, as before revs: still its owner's to see and delete.
func TestModuleSavedWhileDeletedStaysListed(t *testing.T) {
	h, mem := newHandler(t, true, 0)
	me := moduleRoutes(h, "u7")
	m := decodeJSON[model.Module](t, do(t, me, "POST", "/api/app/modules", `{"name":"AV"}`))
	path, deleted := "/api/app/modules/"+m.ID, 0
	mem.onGet = func(string) {
		mem.onGet = nil
		deleted = do(t, me, "DELETE", path, "").Code
	}
	rec := do(t, me, "PUT", path, `{"name":"AV2"}`)
	if l := decodeJSON[[]model.Module](t, do(t, me, "GET", "/api/app/modules", "")); deleted != 204 || (rec.Code == 200) != (len(l) == 1) {
		t.Fatalf("delete %d, save %d, listed %+v", deleted, rec.Code, l)
	}
}
