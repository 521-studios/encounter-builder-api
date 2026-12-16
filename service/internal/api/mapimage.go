package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/521studios/encounter-builder-api/internal/maps"
	"github.com/521studios/encounter-builder-api/internal/model"
)

// MapStore is the map image store (muz0.1). The handlers depend on this interface
// so tests can stub S3. maps.Store is the real one.
type MapStore interface {
	PresignUpload(ctx context.Context, key, contentType string) (url string, fields map[string]string, err error)
	ContentType(ctx context.Context, key string) (string, error)
	ClearPending(ctx context.Context, key string) error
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
	// does a deleted chapter's or encounter's). Add a DeleteObject here and in the
	// delete handlers if storage cost ever matters.
	*cur = &img
	return true
}

// keepUpload checks that a newly referenced upload exists with an image content type
// and clears its pending tag so lifecycle keeps it. field names the key in errors. On
// failure it writes the error response and returns false.
func (h *handler) keepUpload(w http.ResponseWriter, r *http.Request, key, field string) bool {
	if h.cfg.Maps == nil {
		writeJSON(w, http.StatusServiceUnavailable, errBody("map uploads are not configured"))
		return false
	}
	ct, err := h.cfg.Maps.ContentType(r.Context(), key)
	if errors.Is(err, maps.ErrNotFound) {
		writeJSON(w, http.StatusBadRequest, errBody(field+" has not been uploaded"))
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
	if err := h.cfg.Maps.ClearPending(r.Context(), key); err != nil {
		slog.Error("clear upload pending tag", "key", key, "err", err)
		writeJSON(w, http.StatusBadGateway, errBody("could not keep image"))
		return false
	}
	return true
}

// keepContentImages checks every image content item whose key wasn't already on the
// encounter (ugom.2): it must sit directly under the encounter's upload prefix (the
// same presigned upload the room image uses) and pass keepUpload. A blank key is an
// image not picked yet and is left for the completeness gate.
func (h *handler) keepContentImages(w http.ResponseWriter, r *http.Request, before, after []model.ContentItem, prefix string) bool {
	known := map[string]bool{}
	for _, c := range before {
		if c.Image != nil && c.Image.Key != "" {
			known[c.Image.Key] = true
		}
	}
	for i, c := range after {
		if c.Type != model.ContentImage || c.Image == nil || c.Image.Key == "" || known[c.Image.Key] {
			continue
		}
		field := fmt.Sprintf("content[%d].image.key", i)
		if name, ok := strings.CutPrefix(c.Image.Key, prefix); !ok || name == "" || strings.Contains(name, "/") {
			writeJSON(w, http.StatusBadRequest, errBody(field+" must be an object directly under "+prefix))
			return false
		}
		if !h.keepUpload(w, r, c.Image.Key, field) {
			return false
		}
		known[c.Image.Key] = true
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
	return ch
}

func presentEncounter(enc model.Encounter) model.Encounter {
	enc.MapImage = presentMapImage(enc.MapImage)
	if len(enc.Content) > 0 {
		// Copy before adding URLs: the slice is shared with the stored encounter.
		content := make([]model.ContentItem, len(enc.Content))
		copy(content, enc.Content)
		for i, c := range content {
			if c.Image != nil && c.Image.Key != "" {
				img := *c.Image
				img.URL = "/" + img.Key
				content[i].Image = &img
			}
		}
		enc.Content = content
	}
	enc.Status = enc.Status.Canonical() // stored rows may still say draft/run
	return enc
}

// Compile-time check that the real store satisfies the interface.
var _ MapStore = (*maps.Store)(nil)
