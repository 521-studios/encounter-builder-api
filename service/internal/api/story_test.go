package api

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"strings"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/model"
)

// storyBody is a save of a module's settings or a chapter with text and one picture (qkv8e).
func storyBody(path, key string) string {
	name := `"name":"Ch",`
	if strings.HasSuffix(path, "/settings") {
		name = ""
	}
	return `{` + name + `"content":[
		{"id":"t","type":"markdown","markdown":{"title":"Credits","body":"By *Ann*"},"source":{"page":3}},
		{"id":"b","type":"box_text","markdown":{"body":"Rain."}},
		{"id":"i","type":"image","image":{"key":"` + key + `","caption":"The inn","alt":"an inn","url":"/evil"},"monster":{"count":1}}]}`
}

// A module's settings and a chapter keep text and pictures alike.
func TestStory(t *testing.T) {
	type story struct {
		Rev     string
		Content []model.ContentItem
	}
	for _, what := range []string{"settings", "chapter"} {
		t.Run(what, func(t *testing.T) {
			g, fm, path, key := mapFixture(t)
			name := `"name":"Ch"`
			if what == "settings" {
				path, key, name = g.settings, "maps/"+g.modID+"/settings/a.png", `"party_level":2`
				fm.objects[key] = "image/png"
			}
			var pic bytes.Buffer
			if err := png.Encode(&pic, image.NewGray(image.Rect(0, 0, 1, 1))); err != nil {
				t.Fatal(err)
			}
			fm.raw = map[string][]byte{key: pic.Bytes()}
			put := func(body string) (int, story) {
				t.Helper()
				rec := do(t, g.me, http.MethodPut, path, body)
				var s story
				_ = json.Unmarshal(rec.Body.Bytes(), &s)
				return rec.Code, s
			}
			read := func() story {
				t.Helper()
				if what == "settings" {
					return decodeJSON[story](t, do(t, g.me, http.MethodGet, path, ""))
				}
				return decodeJSON[[]story](t, do(t, g.me, http.MethodGet, g.chs, ""))[0]
			}

			code, s := put(storyBody(path, key))
			if code != http.StatusOK || len(s.Content) != 3 {
				t.Fatalf("save = %d %+v", code, s)
			}
			if c := s.Content[0]; c.Markdown.Title != "Credits" || c.Markdown.Body != "By *Ann*" || c.Source.Page != 3 {
				t.Errorf("text = %+v", c)
			}
			if c := s.Content[2]; c.Image.URL != "/"+key || c.Image.Caption != "The inn" || c.Image.Alt != "an inn" || c.Monster != nil {
				t.Errorf("picture = %+v", c)
			}
			if _, raw := fm.raw[key]; raw || fm.stored == nil {
				t.Error("the picture was kept with its hidden data")
			}
			if got := read(); got.Rev != s.Rev || len(got.Content) != 3 || got.Content[2].Image.URL != "/"+key {
				t.Errorf("read = %+v", got)
			}

			// A save that doesn't know of it keeps it, and the picture isn't checked again.
			heads := len(fm.heads)
			if code, s = put(`{` + name + `}`); code != http.StatusOK || len(s.Content) != 3 || len(fm.heads) != heads {
				t.Fatalf("save without it = %d %+v", code, s)
			}
			// An old rev is refused, with the text there now, before any picture is touched.
			if rec := do(t, g.me, http.MethodPut, path, `{"rev":"old",`+storyBody(path, strings.Replace(key, "a.png", "new.png", 1))[1:]); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"/`+key+`"`) || len(fm.heads) != heads {
				t.Errorf("old rev = %d %s", rec.Code, rec.Body)
			}
			if code, _ := put(`{"rev":"` + s.Rev + `",` + name + `}`); code != http.StatusOK {
				t.Errorf("the rev just read = %d", code)
			}

			for why, rows := range map[string]string{
				"a monster":         `{"id":"m","type":"monster","monster":{"count":1}}`,
				"no id":             `{"type":"markdown","markdown":{"body":"x"}}`,
				"an id twice":       `{"id":"x","type":"markdown","markdown":{"body":"x"}},{"id":"x","type":"markdown","markdown":{"body":"y"}}`,
				"no text":           `{"id":"x","type":"box_text"}`,
				"no picture":        `{"id":"x","type":"image"}`,
				"a bad page":        `{"id":"x","type":"markdown","markdown":{"body":"x"},"source":{"page":-1}}`,
				"an unknown field":  `{"id":"x","type":"markdown","markdown":{"body":"x","html":"y"}}`,
				"another's picture": `{"id":"x","type":"image","image":{"key":"maps/other/settings/a.png"}}`,
				"a missing picture": `{"id":"x","type":"image","image":{"key":"` + strings.Replace(key, "a.png", "gone.png", 1) + `"}}`,
			} {
				if code, _ := put(`{` + name + `,"content":[` + rows + `]}`); code != http.StatusBadRequest {
					t.Errorf("%s = %d, want 400", why, code)
				}
			}
			if got := read(); len(got.Content) != 3 {
				t.Errorf("a refused save changed it: %+v", got)
			}
			// A picture not picked yet saves.
			if code, s = put(`{` + name + `,"content":[{"id":"x","type":"image","image":{}}]}`); code != http.StatusOK || len(s.Content) != 1 {
				t.Errorf("no picture picked = %d %+v", code, s)
			}
			for _, empty := range []string{"null", "[]"} {
				put(storyBody(path, key))
				if code, s = put(`{` + name + `,"content":` + empty + `}`); code != http.StatusOK || len(s.Content) != 0 {
					t.Errorf("content %s = %d %+v, want none", empty, code, s)
				}
			}
		})
	}
}

// A new chapter takes text, but no picture: an upload needs the chapter's id.
func TestStory_NewChapter(t *testing.T) {
	g, _, _, key := mapFixture(t)
	rec := do(t, g.me, http.MethodPost, g.chs, `{"name":"N","content":[{"id":"t","type":"markdown","markdown":{"body":"Hello"}}]}`)
	if ch := decodeJSON[model.Chapter](t, rec); rec.Code != http.StatusCreated || len(ch.Content) != 1 {
		t.Errorf("create = %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, g.me, http.MethodPost, g.chs, storyBody("", key)); rec.Code != http.StatusBadRequest {
		t.Errorf("create with a picture = %d, want 400", rec.Code)
	}
}

func TestStory_UploadURL(t *testing.T) {
	g, _, _, _ := mapFixture(t)
	rec := do(t, g.me, http.MethodPost, g.settings+"/image/upload-url", `{"content_type":"image/webp"}`)
	if got := decodeJSON[struct{ Key string }](t, rec); rec.Code != http.StatusOK || !strings.HasPrefix(got.Key, "maps/"+g.modID+"/settings/") || !strings.HasSuffix(got.Key, ".webp") {
		t.Errorf("upload url = %d %s", rec.Code, rec.Body)
	}
	h, _ := newHandler(t, true, 0)
	g = newGame(t, h)
	if rec := do(t, g.me, http.MethodPost, g.settings+"/image/upload-url", `{"content_type":"image/png"}`); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("no bucket = %d, want 503", rec.Code)
	}
}

// A save that knows nothing of the text, and sends no rev, can't put old text back over what
// someone saves while it's under way.
func TestStory_KeptTextIsTheNewest(t *testing.T) {
	h, mem := newHandler(t, true, 0)
	me := moduleRoutes(h, "u7")
	m := decodeJSON[model.Module](t, do(t, me, "POST", "/api/app/modules", `{"name":"AV"}`))
	path := "/api/app/modules/" + m.ID + "/settings"
	text := func(s string) string {
		return `{"content":[{"id":"t","type":"markdown","markdown":{"body":"` + s + `"}}]}`
	}
	for _, body := range []string{"first", "second"} { // no settings yet, then some
		theirs := 0
		mem.onGet = func(sk string) {
			if sk == "SETTINGS" {
				mem.onGet = nil
				theirs = do(t, me, "PUT", path, text(body)).Code
			}
		}
		rec := do(t, me, "PUT", path, `{"party_level":3}`)
		got := do(t, me, "GET", path, "").Body.String()
		if theirs != 200 || rec.Code != 200 || !strings.Contains(got, body) || !strings.Contains(got, `"party_level":3`) {
			t.Fatalf("%s: theirs %d, mine %d %s, then %s", body, theirs, rec.Code, rec.Body, got)
		}
	}
}

// Text over the item limit even when gzipped is a 413 that says what to do, and what was saved stays.
func TestStory_TooBig(t *testing.T) {
	g, _, chapter, _ := mapFixture(t)
	random := make([]byte, 450<<10) // random text barely compresses
	_, _ = rand.Read(random)
	body := func(name, text string) string {
		return `{` + name + `"content":[{"id":"t","type":"markdown","markdown":{"body":"` + text + `"}}]}`
	}
	for _, c := range []struct{ method, path, name string }{
		{http.MethodPut, g.settings, ""}, {http.MethodPut, chapter, `"name":"Ch",`}, {http.MethodPost, g.chs, `"name":"New",`},
	} {
		if c.method == http.MethodPut {
			if rec := do(t, g.me, c.method, c.path, body(c.name, "short")); rec.Code != http.StatusOK {
				t.Fatalf("%s = %d %s", c.path, rec.Code, rec.Body)
			}
		}
		rec := do(t, g.me, c.method, c.path, body(c.name, base64.StdEncoding.EncodeToString(random)))
		if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "too big to save") {
			t.Errorf("%s %s = %d %.200s, want 413", c.method, c.path, rec.Code, rec.Body)
		}
	}
	for _, path := range []string{g.settings, g.chs} {
		if got := do(t, g.me, http.MethodGet, path, "").Body.String(); !strings.Contains(got, "short") || strings.Contains(got, "New") {
			t.Errorf("%s after a refused save: %.200s", path, got)
		}
	}
}

// The same for a chapter: a rename that knows nothing of the text, and sends no rev.
func TestStory_ChapterKeepsTheNewestText(t *testing.T) {
	h, mem := newHandler(t, true, 0)
	me := moduleRoutes(h, "u7")
	m := decodeJSON[model.Module](t, do(t, me, "POST", "/api/app/modules", `{"name":"AV"}`))
	chapters := "/api/app/modules/" + m.ID + "/chapters"
	ch := decodeJSON[model.Chapter](t, do(t, me, "POST", chapters, `{"name":"Old"}`))
	theirs := 0
	during := func(f func()) {
		mem.onGet = func(sk string) {
			if sk == "CHAPTER#"+ch.ID {
				mem.onGet = nil
				f()
			}
		}
	}
	during(func() {
		theirs = do(t, me, "PUT", chapters+"/"+ch.ID, `{"name":"Old","content":[{"id":"t","type":"markdown","markdown":{"body":"theirs"}}]}`).Code
	})
	rec := do(t, me, "PUT", chapters+"/"+ch.ID, `{"name":"New"}`)
	got := do(t, me, "GET", chapters, "").Body.String()
	if theirs != 200 || rec.Code != 200 || !strings.Contains(got, `"theirs"`) || !strings.Contains(got, `"New"`) {
		t.Errorf("theirs %d, mine %d %s, then %s", theirs, rec.Code, rec.Body, got)
	}
	// One deleted meanwhile stays deleted.
	during(func() { do(t, me, "DELETE", chapters+"/"+ch.ID, "") })
	if rec := do(t, me, "PUT", chapters+"/"+ch.ID, `{"name":"Back"}`); rec.Code != http.StatusNotFound {
		t.Errorf("saved over a deleted chapter = %d %s, want 404", rec.Code, rec.Body)
	}
}
