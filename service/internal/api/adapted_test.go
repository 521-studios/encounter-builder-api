package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/521studios/encounter-builder-api/internal/model"
)

// work is a row of a module's "adapted from" list (x7072); over replaces fields of it.
func work(id, licence string, over ...string) string {
	row := map[string]any{"id": id, "title": "The " + id, "authors": "Ann", "source_url": "https://example.org/" + id, "licence": licence, "notice": "© Ann. NOTICE", "changes": "Rewritten."}
	for _, o := range over {
		_ = json.Unmarshal([]byte(o), &row)
	}
	b, _ := json.Marshal(row)
	return string(b)
}

func adapted(rows ...string) string { return `{"adapted_from":[` + strings.Join(rows, ",") + `]}` }

const bySA = `{"holder":"Dee","licence":"CC-BY-SA-4.0","terms":"` + model.ShareAlikeOpenTerms + `"}`

func TestAdaptedFrom(t *testing.T) {
	s := share(t)
	admin := as(t, s.owner, "u7", isAdmin)
	put := func(who http.Handler, base, path, body string, want int, says string) model.Module {
		t.Helper()
		rec := do(t, who, http.MethodPut, base+path, body)
		if rec.Code != want || !strings.Contains(rec.Body.String(), says) {
			t.Fatalf("PUT %s %s = %d %s, want %d %q", path, body, rec.Code, rec.Body, want, says)
		}
		var m model.Module
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return m
	}
	const list, open = "/adapted-from", "/open"
	sa, by := work("Mill", "CC-BY-SA-3.0"), work("Inn", "CC-BY-4.0")

	for name, bad := range map[string]string{
		"NC": work("a", "CC-BY-NC-SA-4.0"), "ND": work("a", "CC-BY-ND-4.0"), "BY-SA 1.0": work("a", "CC-BY-SA-1.0"), "the OGL": work("a", "OGL-1.0a"), "none": work("a", ""),
		"a script": work("a", "CC-BY-4.0", `{"source_url":"javascript:alert(1)"}`), "a script with a host": work("a", "CC-BY-4.0", `{"source_url":"javascript://x/%0aalert(1)"}`), "a script licence": work("a", "CC-BY-4.0", `{"licence_url":"javascript:alert(1)"}`),
		"no authors": work("a", "CC-BY-4.0", `{"authors":" "}`), "no notice": work("a", "CC-BY-4.0", `{"notice":""}`), "no id": work("", "CC-BY-4.0"),
		"long": work("a", "CC-BY-4.0", `{"notice":"`+strings.Repeat("é", 5001)+`"}`), "twice": by + "," + by,
	} {
		if rec := do(t, s.owner, http.MethodPut, s.base+list, adapted(bad)); rec.Code != 400 {
			t.Errorf("%s = %d %s", name, rec.Code, rec.Body)
		}
	}
	for _, bad := range []string{`{}`, `{"adapted_from":null}`} {
		put(s.owner, s.base, list, bad, 400, "adapted_from is required")
	}
	rows20 := []string{}
	for i := range 21 {
		rows20 = append(rows20, work(strings.Repeat("y", i+1), "CC-BY-4.0"))
	}
	put(s.owner, s.base, list, adapted(rows20...), 400, "at most 20")
	many := []string{}
	for i := range 11 {
		many = append(many, work(strings.Repeat("x", i+1), "CC-BY-4.0", `{"notice":"`+strings.Repeat("n", 5000)+`"}`))
	}
	put(s.owner, s.base, list, adapted(many...), 400, "50000")
	// A list that only just fits is taken again as it was answered.
	many[10] = work("last", "CC-BY-4.0")
	many[9] = work("ten", "CC-BY-4.0", `{"notice":"`+strings.Repeat("n", 4400)+`"}`)
	full, _ := json.Marshal(put(s.owner, s.base, list, adapted(many...), 200, "").AdaptedFrom)
	put(s.owner, s.base, list, `{"adapted_from":`+string(full)+`}`, 200, "")

	// Any owner keeps the list; a guest reads it, and lists leave out the notice.
	m := put(s.owner, s.base, list, adapted(sa), 200, "NOTICE")
	if m.AdaptedFrom[0].LicenceURL != "https://creativecommons.org/licenses/by-sa/3.0/" || m.Rev == "" || m.Access != model.AccessOwner {
		t.Fatalf("saved %+v", m)
	}
	put(s.guest, s.base, list, adapted(), 403, "")
	put(s.owner, s.base, list, `{"rev":"old","adapted_from":[]}`, 409, "NOTICE")
	put(s.owner, s.base, "", `{"name":"AV"}`, 200, "NOTICE") // a rename keeps it
	if b := do(t, s.guest, http.MethodGet, s.base, "").Body.String(); !strings.Contains(b, "NOTICE") {
		t.Errorf("a guest's = %s", b)
	}
	for _, who := range []http.Handler{s.owner, s.guest} {
		if b := do(t, who, http.MethodGet, "/api/app/modules", "").Body.String(); strings.Contains(b, "NOTICE") || !strings.Contains(b, "The Mill") {
			t.Errorf("the list = %s", b)
		}
	}

	// The story of a BY-SA adaptation is BY-SA, under its own text.
	put(admin, s.base, open, openBody, 400, "must be under CC BY-SA 4.0")
	put(admin, s.base, open, strings.Replace(bySA, model.ShareAlikeOpenTerms, model.OpenTerms, 1), 400, "terms must be")
	put(admin, s.base, open, strings.Replace(bySA, "{", `{"others_work":[{"name":"Map","licence":"CC BY-NC 4.0","credit":"Bo"}],`, 1), 400, "“Map”")
	m = put(admin, s.base, open, strings.Replace(bySA, "{", `{"others_work":[{"name":"Map","licence":"CC BY-SA 3.0","credit":"Bo"}],`, 1), 200, "")
	if m.Open.Licence != "CC-BY-SA-4.0" || m.Open.Terms != model.ShareAlikeOpenTerms {
		t.Fatalf("open = %+v", m.Open)
	}
	if b := do(t, s.other, http.MethodGet, "/api/app/examples", "").Body.String(); strings.Contains(b, "NOTICE") || !strings.Contains(b, "The Mill") {
		t.Errorf("the examples = %s", b)
	}

	// While it's open: add and correct, not remove or relicense.
	if again := put(admin, s.base, open, strings.Replace(bySA, `"licence":"CC-BY-SA-4.0",`, "", 1), 200, ""); again.Open.Licence != "CC-BY-SA-4.0" { // left out, it stays
		t.Errorf("opened again = %+v", again.Open)
	}
	put(s.owner, s.base, list, adapted(by), 400, "can't be removed")
	put(s.owner, s.base, list, adapted(work("Mill", "CC-BY-SA-4.0")), 400, "can't be changed while")
	put(s.owner, s.base, list, adapted(work("Mill", "CC-BY-SA-3.0", `{"changes":"More."}`), by), 200, "More.")
	put(admin, s.base, open, strings.Replace(openBody, "{", `{"licence":"CC-BY-4.0",`, 1), 400, "can't be changed while")

	// Someone else's copy carries it, locked, and so does their copy of that.
	copied := func(who http.Handler, base string) (string, model.Module) {
		t.Helper()
		c := decodeJSON[model.Module](t, do(t, who, http.MethodPost, base+"/copy", ""))
		return "/api/app/modules/" + c.ID, c
	}
	base, c := copied(s.other, s.base)
	base, c = copied(s.other, base)
	if len(c.AdaptedFrom) != 2 || !c.AdaptedFrom[0].Locked || !c.AdaptedFrom[1].Locked || c.AdaptedFrom[0].Notice == "" || c.Credits[0].ModuleID != s.mod || c.Credits[0].Licence != "CC-BY-SA-4.0" || !strings.Contains(c.Credits[0].LicenceURL, "/by-sa/4.0/") {
		t.Fatalf("the copy = %+v", c)
	}
	asIs, _ := json.Marshal(c.AdaptedFrom)
	rows := strings.Trim(string(asIs), "[]")
	put(s.other, base, list, adapted(), 400, "can't be changed or removed")
	put(s.other, base, list, adapted(strings.Replace(rows, "Ann", "Me", 1)), 400, "can't be changed or removed")
	m = put(s.other, base, list, adapted(rows, work("Mine", "CC0-1.0", `{"notice":"","locked":true}`)), 200, "")
	if m.AdaptedFrom[2].Locked || !m.AdaptedFrom[0].Locked {
		t.Errorf("after adding to a copy = %+v", m.AdaptedFrom)
	}
	put(as(t, s.other, "u9", isAdmin), base, open, openBody, 400, "must be under CC BY-SA 4.0")

	// The owner's own copy stays theirs to change.
	base, c = copied(s.owner, s.base)
	if c.AdaptedFrom[0].Locked || len(c.Credits) != 0 {
		t.Errorf("the owner's copy = %+v", c)
	}
	put(s.owner, base, list, adapted(), 200, "")
	put(admin, base, open, bySA, 400, "Add that work")
	put(admin, base, open, `{"holder":"Dee","terms":"`+model.OpenTerms+`"}`, 400, "reserved")
	put(s.owner, base, list, adapted(by), 200, "")
	put(admin, base, open, bySA, 400, "Add that work") // a CC BY work doesn't require it
	put(s.owner, base, list, adapted(), 200, "")
	put(admin, base, open, openBody, 200, "CC-BY-4.0")
	put(s.owner, base, list, adapted(sa), 400, "Close it, then open it again.")
	put(s.owner, base, list, adapted(by), 200, "")
	put(admin, base, open, `{"holder":"Dee","terms":"`+model.OpenTerms+`"}`, 200, "CC-BY-4.0") // the names may all be the original's
}

// A copy whose only trace of BY-SA is its credit still has a BY-SA story.
func TestShareAlikeByCredit(t *testing.T) {
	m := model.Module{Credits: []model.Credit{{Licence: "CC-BY-SA-4.0"}}}
	in := model.OpenInput{Holder: "Dee", Reserved: []string{"Bell"}, Terms: model.OpenTerms}
	if err := m.Publish(in, time.Now()); err == nil || m.Open != nil {
		t.Errorf("opened under CC BY: %v %+v", err, m.Open)
	}
	in.Licence, in.Terms = model.ShareAlikeStory, model.ShareAlikeOpenTerms
	if err := m.Publish(in, time.Now()); err != nil {
		t.Error(err)
	}
}
