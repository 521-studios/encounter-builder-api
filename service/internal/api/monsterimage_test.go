package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"net/http"
	"strings"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/combatpush"
	"github.com/521studios/encounter-builder-api/internal/imagefetch"
	"github.com/521studios/encounter-builder-api/internal/model"
)

type fakeImages struct {
	link string
	body []byte // nil is a small JPEG holding a secret
	err  error
}

func (f *fakeImages) Fetch(_ context.Context, link string) ([]byte, string, error) {
	f.link = link
	if f.body != nil {
		return f.body, "image/jpeg", f.err
	}
	return secretJPEG(), "image/jpeg", f.err
}

// secretJPEG is a small made-up picture with a comment.
func secretJPEG() []byte {
	var b bytes.Buffer
	_ = jpeg.Encode(&b, image.NewGray(image.Rect(0, 0, 8, 8)), nil)
	return append([]byte("\xff\xd8\xff\xfe\x00\x08SECRET"), b.Bytes()[2:]...)
}

// jzaga: the first save that uses an upload stores it without its hidden data, whatever
// kind of picture it is; one that can't be read is deleted.
func TestFirstSaveCleansAnUpload(t *testing.T) {
	g, fm, path, key := encMapFixture(t)
	dir := key[:strings.LastIndex(key, "/")+1]
	cg, cm, chPath, chKey := mapFixture(t)
	fm.raw, cm.raw = map[string][]byte{}, map[string][]byte{}
	saves := map[string]struct {
		fm   *fakeMaps
		key  string
		save func(key string) int
	}{
		"chapter map": {cm, chKey, func(k string) int {
			code, _ := putChapter(t, cg.me, chPath, `{"key":"`+k+`","width":1,"height":1}`)
			return code
		}},
		"room image": {fm, dir + "r.jpg", func(k string) int {
			code, _ := putEncounter(t, g.me, path, `,"map_image":{"key":"`+k+`","width":1,"height":1}`)
			return code
		}},
		"picture item": {fm, dir + "p.jpg", func(k string) int {
			code, _ := putEncounter(t, g.me, path, `,"content":[{"id":"i1","type":"image","image":{"key":"`+k+`"}}]`)
			return code
		}},
		"creature": {fm, dir + "c.jpg", func(k string) int {
			code, _ := putEncounter(t, g.me, path, `,"content":[{"id":"r1","type":"monster","monster":{"ref":{"game_id":"gob"},"count":1,"adjustment":"none","image":{"key":"`+k+`"}}}]`)
			return code
		}},
	}
	for name, s := range saves {
		s.fm.objects[s.key] = "image/jpeg"
		s.fm.raw[s.key] = []byte("\xff\xd8 not really")
		if code := s.save(s.key); code != http.StatusBadRequest || s.fm.objects[s.key] != "" {
			t.Errorf("%s unreadable = %d, kept %q; want 400 and deleted", name, code, s.fm.objects[s.key])
		}
		s.fm.objects[s.key], s.fm.raw[s.key] = "image/jpeg", secretJPEG()
		for what, fail := range map[string]*error{"read": &s.fm.getErr, "write": &s.fm.putErr} {
			*fail = errors.New("s3 down")
			if code := s.save(s.key); code != http.StatusBadGateway || s.fm.objects[s.key] == "" {
				t.Errorf("%s, %s failed = %d, want 502 and the upload kept", name, what, code)
			}
			*fail = nil
		}
		s.fm.stored = nil
		if code := s.save(s.key); code != http.StatusOK || len(s.fm.stored) == 0 || bytes.Contains(s.fm.stored, []byte("SECRET")) {
			t.Errorf("%s = %d, stored %q", name, code, s.fm.stored)
		}
		s.fm.stored = nil
		if code := s.save(s.key); code != http.StatusOK || s.fm.stored != nil {
			t.Errorf("%s saved again = %d, rewrote %t", name, code, s.fm.stored != nil)
		}
	}
}

// evzz: a creature row's picture, from a file or a link, stored like a room image.
func TestMonsterImage(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	fm, fi := &fakeMaps{objects: map[string]string{}}, &fakeImages{}
	h.cfg.Maps, h.cfg.Images = fm, fi
	me, m, id, run := newRun(t, h)
	enc := "/api/app/modules/" + m.ID + "/encounters/" + id
	row := func(typ, key string) string {
		return fmt.Sprintf(`{"name":"A1","content":[{"id":"r1","type":%q,"monster":{"ref":{"game_id":"gob"},"count":3,"adjustment":"none","image":{"key":%q,"url":"https://evil.test/x.png"}}}]}`, typ, key)
	}
	picture := func(rec string, code int, path, method, body string) *model.MonsterImage {
		t.Helper()
		r := do(t, me, method, path, body)
		if r.Code != code {
			t.Fatalf("%s = %d %s, want %d", rec, r.Code, r.Body, code)
		}
		if code != http.StatusOK {
			return nil
		}
		return decodeJSON[model.Encounter](t, r).Content[0].Monster.Image
	}

	rec := do(t, me, http.MethodPost, enc+"/image-from-url", `{"url":" https://example.com/Boss Name.jpg "}`)
	got := decodeJSON[model.MonsterImage](t, rec)
	prefix := "maps/" + m.ID + "/encounters/" + id + "/"
	if rec.Code != http.StatusOK || !strings.HasPrefix(got.Key, prefix) || !strings.HasSuffix(got.Key, ".jpg") || strings.Contains(got.Key, "Boss") || got.URL != "/"+got.Key {
		t.Fatalf("from url = %d %+v", rec.Code, got)
	}
	if len(fm.stored) == 0 || bytes.Contains(fm.stored, []byte("SECRET")) {
		t.Fatalf("stored with its hidden data: %q", fm.stored)
	}
	if fi.link != "https://example.com/Boss Name.jpg" || fm.objects[got.Key] != "image/jpeg" || len(fm.cleared) != 0 {
		t.Fatalf("fetched %q, stored %v, cleared %v (pending until saved)", fi.link, fm.objects, fm.cleared)
	}

	if img := picture("save", 200, enc, http.MethodPut, row("monster", got.Key)); img == nil || *img != got {
		t.Fatalf("saved image = %+v, want our own url only", img)
	}
	if len(fm.cleared) != 1 || fm.cleared[0] != got.Key {
		t.Fatalf("cleared = %v", fm.cleared)
	}
	// A run shows it, and echoing the row back (url included) isn't an authored edit.
	runEnc := "/api/app/runs/" + run.ID + "/encounters/" + id
	if img := picture("run get", 200, runEnc, http.MethodGet, ""); img == nil || img.URL != got.URL {
		t.Fatalf("run image = %+v", img)
	}
	if img := picture("run echo", 200, runEnc, http.MethodPut, row("monster", got.Key)); img == nil {
		t.Fatal("run echo lost the image")
	}
	if len(fm.cleared) != 1 {
		t.Fatalf("a known key was checked again: %v", fm.cleared)
	}

	// The push and lets-roll's pull carry a path, never a host.
	if ms := combatpush.MonstersFrom(decodeJSON[model.Encounter](t, do(t, me, http.MethodGet, runEnc, ""))); len(ms) != 3 || ms[0].ImagePath != "/"+got.Key || ms[2].ImagePath != "/"+got.Key {
		t.Fatalf("pushed monsters = %+v", ms)
	}

	for name, key := range map[string]string{"other encounter": "maps/" + m.ID + "/encounters/zz/a.jpg", "nested": prefix + "x/a.jpg", "not uploaded": prefix + "gone.jpg", "link": "https://evil.test/a.jpg"} {
		picture(name, 400, enc, http.MethodPut, row("monster", key))
	}
	if r := do(t, me, http.MethodPost, "/api/app/modules/"+m.ID+"/encounters", row("monster", got.Key)); r.Code != http.StatusBadRequest {
		t.Fatalf("create with an image = %d, want 400", r.Code)
	}
	if img := picture("hazard", 200, enc, http.MethodPut, row("hazard", got.Key)); img != nil {
		t.Fatalf("a hazard kept an image: %+v", img)
	}
	if img := picture("blank key", 200, enc, http.MethodPut, row("monster", "")); img != nil {
		t.Fatalf("blank image = %+v, want none", img)
	}
	if ms := combatpush.MonstersFrom(decodeJSON[model.Encounter](t, do(t, me, http.MethodGet, runEnc, ""))); len(ms) != 3 || ms[0].ImagePath != "" {
		t.Fatalf("no image must send no path: %+v", ms)
	}
}

func TestMonsterImage_FromURLFailures(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	fm, fi := &fakeMaps{objects: map[string]string{}}, &fakeImages{}
	me, m, id, _ := newRun(t, h)
	path := "/api/app/modules/" + m.ID + "/encounters/" + id + "/image-from-url"
	post := func(p string) (int, string) {
		r := do(t, me, http.MethodPost, p, `{"url":"https://example.com/x.png"}`)
		return r.Code, r.Body.String()
	}
	if c, _ := post(path); c != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured = %d, want 503", c)
	}
	h.cfg.Maps, h.cfg.Images = fm, fi
	if c, _ := post(strings.Replace(path, id, "nope", 1)); c != http.StatusNotFound || fi.link != "" {
		t.Fatalf("missing encounter = %d, fetched %q", c, fi.link)
	}
	fi.err = imagefetch.ErrType
	if c, b := post(path); c != http.StatusUnprocessableEntity || !strings.Contains(b, "PNG, JPEG or WebP") {
		t.Fatalf("not an image = %d %s", c, b)
	}
	fi.err = fmt.Errorf("%w: dial tcp 10.0.0.1: refused", imagefetch.ErrFetch)
	if c, b := post(path); c != http.StatusUnprocessableEntity || !strings.Contains(b, "Save the picture") || strings.Contains(b, "10.0.0.1") {
		t.Fatalf("unreachable = %d %s", c, b)
	}
	fi.err, fi.body = nil, []byte("\xff\xd8 not really")
	if c, b := post(path); c != http.StatusUnprocessableEntity || !strings.Contains(b, "as PNG") || len(fm.objects) != 0 {
		t.Fatalf("unreadable = %d %s, stored %v", c, b, fm.objects)
	}
	fi.body, fm.putErr = nil, errors.New("s3 down")
	if c, _ := post(path); c != http.StatusBadGateway {
		t.Fatalf("s3 down = %d, want 502", c)
	}
}
