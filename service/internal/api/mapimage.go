package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/521studios/encounter-builder-api/internal/imageclean"
	"github.com/521studios/encounter-builder-api/internal/imagefetch"
	"github.com/521studios/encounter-builder-api/internal/maps"
	"github.com/521studios/encounter-builder-api/internal/model"
)

// MapStore is the map image store (muz0.1). The handlers depend on this interface
// so tests can stub S3. maps.Store is the real one.
type MapStore interface {
	PresignUpload(ctx context.Context, key, contentType string) (url string, fields map[string]string, err error)
	Uploaded(ctx context.Context, key string) (contentType string, uncleaned bool, err error)
	Get(ctx context.Context, key string) ([]byte, error)
	Replace(ctx context.Context, key, contentType string, body []byte) error
	ClearPending(ctx context.Context, key string) error
	Put(ctx context.Context, key, contentType string, body []byte) error
	Copy(ctx context.Context, from, to string) error
	List(ctx context.Context, prefix string) ([]string, error)
	Delete(ctx context.Context, key string) error
}

var mapImageExt = map[string]string{"image/png": "png", "image/jpeg": "jpg", "image/webp": "webp"}

func mapKeyPrefix(campaignID, chapterID string) string {
	return "maps/" + campaignID + "/" + chapterID + "/"
}

// encounterMapKeyPrefix holds an encounter's own room image (muz0.7). Chapter ids are
// random hex, so a chapter can never be called "encounters".
func encounterMapKeyPrefix(campaignID, encounterID string) string {
	return "maps/" + campaignID + "/encounters/" + encounterID + "/"
}

// settingsImagePrefix holds the pictures in the module's own text (qkv8e), beside "encounters".
func settingsImagePrefix(moduleID string) string { return mapKeyPrefix(moduleID, "settings") }

// settingsImageUploadURL presigns a picture for the module's own text.
func (h *handler) settingsImageUploadURL(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Maps == nil {
		writeJSON(w, http.StatusServiceUnavailable, errBody("map uploads are not configured"))
		return
	}
	h.presignMapImage(w, r, settingsImagePrefix(scopeOf(r).mapPrefix))
}

// mapImageUploadURL presigns a browser POST of one map image for an existing chapter.
func (h *handler) mapImageUploadURL(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Maps == nil {
		writeJSON(w, http.StatusServiceUnavailable, errBody("map uploads are not configured"))
		return
	}
	ch, ok := h.loadChapter(w, r)
	if !ok {
		return
	}
	h.presignMapImage(w, r, mapKeyPrefix(scopeOf(r).mapPrefix, ch.ID))
}

// encounterMapImageUploadURL presigns an encounter's own room image (muz0.7).
func (h *handler) encounterMapImageUploadURL(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Maps == nil {
		writeJSON(w, http.StatusServiceUnavailable, errBody("map uploads are not configured"))
		return
	}
	enc, ok := h.loadEncounter(w, r)
	if !ok {
		return
	}
	h.presignMapImage(w, r, encounterMapKeyPrefix(scopeOf(r).mapPrefix, enc.ID))
}

// ImageFetcher downloads a pasted link (evzz). imagefetch.Fetcher is the real one.
type ImageFetcher interface {
	Fetch(ctx context.Context, link string) (body []byte, contentType string, err error)
}

// encounterImageFromURL stores a copy of the image at a link the GM pasted, so
// nobody's browser ever contacts the other site. Like an upload, it's pending until
// a save references the key.
func (h *handler) encounterImageFromURL(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Maps == nil || h.cfg.Images == nil {
		writeJSON(w, http.StatusServiceUnavailable, errBody("image uploads are not configured"))
		return
	}
	enc, ok := h.loadEncounter(w, r)
	if !ok {
		return
	}
	var in struct {
		URL string `json:"url"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	body, ct, err := h.cfg.Images.Fetch(r.Context(), strings.TrimSpace(in.URL))
	if err != nil {
		slog.WarnContext(r.Context(), "fetch pasted image", "encounter", enc.ID, "err", err)
		msg := imagefetch.ErrFetch
		_ = errors.As(err, &msg)
		writeJSON(w, http.StatusUnprocessableEntity, errBody(msg.Error()))
		return
	}
	if body, err = imageclean.Clean(body); err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, errBody("Couldn't read that picture. Save it as PNG and choose the file instead."))
		return
	}
	key := encounterMapKeyPrefix(scopeOf(r).mapPrefix, enc.ID) + newID() + "." + mapImageExt[ct]
	if err := h.cfg.Maps.Put(r.Context(), key, ct, body); err != nil {
		slog.ErrorContext(r.Context(), "store pasted image", "key", key, "err", err)
		writeJSON(w, http.StatusBadGateway, errBody("could not store the image; try again"))
		return
	}
	writeJSON(w, http.StatusOK, model.MonsterImage{Key: key, URL: "/" + key})
}

func (h *handler) presignMapImage(w http.ResponseWriter, r *http.Request, prefix string) {
	var in struct {
		ContentType string `json:"content_type"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	ext, ok := mapImageExt[in.ContentType]
	if !ok {
		writeJSON(w, http.StatusBadRequest, errBody("content_type must be image/png, image/jpeg or image/webp"))
		return
	}
	key := prefix + newID() + "." + ext
	url, fields, err := h.cfg.Maps.PresignUpload(r.Context(), key, in.ContentType)
	if err != nil {
		slog.Error("presign map upload", "key", key, "err", err)
		writeJSON(w, http.StatusInternalServerError, errBody("could not create upload"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"key": key, "url": url, "fields": fields})
}

// applyMapImage applies a map_image patch to *cur: omit keeps it, null removes it, and
// an object sets it. Only a new key is checked against S3 (it must exist with an
// image content type) and has its pending tag cleared. A transform-only change is a
// plain write. On failure it writes the error response and returns false.
func (h *handler) applyMapImage(w http.ResponseWriter, r *http.Request, cur **model.MapImage, prefix string, patch model.MapImagePatch) bool {
	if !patch.Set {
		return true
	}
	if patch.Value == nil {
		*cur = nil
		return true
	}
	if *cur != nil && patch.Value.Key == (*cur).Key {
		// The stored key stays valid whatever its prefix (oxgu.1: a module keeps the
		// maps/<game_id>/ keys it migrated with); only a new key must sit under prefix.
		prefix = (*cur).Key[:strings.LastIndex((*cur).Key, "/")+1]
	}
	img, err := patch.Value.Resolve(prefix)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errBody(err.Error()))
		return false
	}
	if (*cur == nil || (*cur).Key != img.Key) && !h.keepUpload(w, r, img.Key, "map_image.key") {
		return false
	}
	// ponytail: a replaced or removed image's old object stays in the bucket (and so
	// does a deleted chapter's or encounter's) until its module is deleted. Delete it
	// here and in those handlers if storage cost ever matters.
	*cur = &img
	return true
}

// deleteModuleImages deletes every image under the module's prefix (t72cl).
// ponytail: one call each inside the Lambda's 30 s; a module with more than that
// takes a second try, which carries on where this one stopped.
func (h *handler) deleteModuleImages(ctx context.Context, moduleID string) error {
	if h.cfg.Maps == nil {
		return nil
	}
	keys, err := h.cfg.Maps.List(ctx, "maps/"+moduleID+"/")
	if err != nil {
		return fmt.Errorf("list images: %w", err)
	}
	for _, k := range keys {
		if err := h.cfg.Maps.Delete(ctx, k); err != nil {
			return fmt.Errorf("delete image %s: %w", k, err)
		}
	}
	return nil
}

// keepUpload checks that a newly referenced upload exists with an image content type
// and clears its pending tag so lifecycle keeps it. One still as the browser sent it is
// replaced by a copy without its hidden data first (jzaga), or deleted if it can't be
// read. field names the key for an API client. On failure it writes the error response and returns false.
func (h *handler) keepUpload(w http.ResponseWriter, r *http.Request, key, field string) bool {
	if h.cfg.Maps == nil {
		writeJSON(w, http.StatusServiceUnavailable, errBody("map uploads are not configured"))
		return false
	}
	ct, uncleaned, err := h.cfg.Maps.Uploaded(r.Context(), key)
	if errors.Is(err, maps.ErrNotFound) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a picture you added is missing; choose it again, saved as PNG if it was refused, or remove it", "field": field})
		return false
	}
	if err != nil {
		slog.Error("head uploaded image", "key", key, "err", err)
		writeJSON(w, http.StatusBadGateway, errBody("could not check image"))
		return false
	}
	if _, ok := mapImageExt[ct]; !ok {
		writeJSON(w, http.StatusBadRequest, errBody(field+" is not a png, jpeg or webp image"))
		return false
	}
	if uncleaned {
		return h.cleanUpload(w, r, key, ct, field)
	}
	if err := h.cfg.Maps.ClearPending(r.Context(), key); err != nil {
		slog.Error("clear upload pending tag", "key", key, "err", err)
		writeJSON(w, http.StatusBadGateway, errBody("could not keep image"))
		return false
	}
	return true
}

// cleanUpload replaces the upload at key with a copy without its hidden data. One that
// can't be read is deleted, as it can't be cleaned. On failure it writes the error
// response and returns false.
func (h *handler) cleanUpload(w http.ResponseWriter, r *http.Request, key, contentType, field string) bool {
	body, err := h.cfg.Maps.Get(r.Context(), key)
	if err == nil {
		clean, unreadable := imageclean.Clean(body)
		if unreadable != nil {
			if err := h.cfg.Maps.Delete(r.Context(), key); err != nil { // still pending, so it expires in a day
				slog.ErrorContext(r.Context(), "delete unreadable upload", "key", key, "err", err)
			}
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "couldn't read the picture you added; choose it again, saved as PNG, or remove it", "field": field})
			return false
		}
		err = h.cfg.Maps.Replace(r.Context(), key, contentType, clean)
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "clean upload", "key", key, "err", err)
		writeJSON(w, http.StatusBadGateway, errBody("could not keep image"))
		return false
	}
	return true
}

// contentImageKey is the upload a content item references: an image item's, or a
// creature row's picture (evzz). field is its JSON path in the item.
func contentImageKey(c model.ContentItem) (key, field string) {
	switch {
	case c.Type == model.ContentImage && c.Image != nil:
		return c.Image.Key, "image.key"
	case c.Monster != nil && c.Monster.Image != nil:
		return c.Monster.Image.Key, "monster.image.key"
	}
	return "", ""
}

// keepContentImages checks every image in the content whose key wasn't already on the
// encounter, chapter or module (ugom.2): it must sit directly under its upload prefix (the
// same presigned upload its map image uses) and pass keepUpload. A blank key is an
// image not picked yet and is left for the completeness gate.
func (h *handler) keepContentImages(w http.ResponseWriter, r *http.Request, before, after []model.ContentItem, prefix string) bool {
	known := map[string]bool{}
	for _, c := range before {
		if key, _ := contentImageKey(c); key != "" {
			known[key] = true
		}
	}
	for i, c := range after {
		key, path := contentImageKey(c)
		if key == "" || known[key] {
			continue
		}
		field := fmt.Sprintf("content[%d].%s", i, path)
		if name, ok := strings.CutPrefix(key, prefix); !ok || name == "" || strings.Contains(name, "/") {
			writeJSON(w, http.StatusBadRequest, errBody(field+" must be an object directly under "+prefix))
			return false
		}
		if !h.keepUpload(w, r, key, field) {
			return false
		}
		known[key] = true
	}
	return true
}

// presentMapImage adds the read-only URL. CloudFront serves /maps/* from the bucket
// on the SPA's own origin, so the URL is the key's path.
func presentMapImage(m *model.MapImage) *model.MapImage {
	if m == nil {
		return nil
	}
	img := *m
	img.URL = "/" + img.Key
	return &img
}

func presentChapter(ch model.Chapter) model.Chapter {
	ch.MapImage = presentMapImage(ch.MapImage)
	ch.Content = presentContent(ch.Content)
	return ch
}

// presentContent is content with its pictures' URLs, in a copy: the slice is shared with what's stored.
func presentContent(content []model.ContentItem) []model.ContentItem {
	content = slices.Clone(content)
	for i, c := range content {
		if c.Image != nil && c.Image.Key != "" {
			img := *c.Image
			img.URL = "/" + img.Key
			content[i].Image = &img
		}
		if c.Monster != nil && c.Monster.Image != nil {
			m := *c.Monster
			m.Image = &model.MonsterImage{Key: m.Image.Key, URL: "/" + m.Image.Key}
			content[i].Monster = &m
		}
	}
	return content
}

func presentEncounter(enc model.Encounter) model.Encounter {
	enc.MapImage = presentMapImage(enc.MapImage)
	enc.Content = presentContent(enc.Content)
	enc.Status = enc.Status.Canonical() // stored rows may still say draft/run
	return enc
}

// Compile-time check that the real store satisfies the interface.
var _ MapStore = (*maps.Store)(nil)
