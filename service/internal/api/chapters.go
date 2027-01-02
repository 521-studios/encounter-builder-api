package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/521studios/encounter-builder-api/internal/store"
	"github.com/go-chi/chi/v5"
)

// Chapters are a module's subdivisions that group encounters in the GM sidebar.

func (h *handler) createChapter(w http.ResponseWriter, r *http.Request) {
	var in model.ChapterInput
	if !decodeBody(w, r, &in) {
		return
	}
	if err := in.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, errBody(err.Error()))
		return
	}
	now := time.Now().UTC()
	ch := model.Chapter{
		ID:        newID(),
		Name:      in.Name,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if in.Order != nil {
		ch.Order = *in.Order
	}
	ch.PartyLevel = in.PartyLevel
	ch.PartySize = in.PartySize
	ch.Source = in.Source.Value
	if in.MapPositions != nil {
		ch.MapPositions = *in.MapPositions
	}
	// An upload needs the chapter's ID, so a new chapter can't carry an image yet.
	if in.MapImage.Value != nil {
		writeJSON(w, http.StatusBadRequest, errBody("map_image can only be set on an existing chapter"))
		return
	}
	ch.Content = ch.Content.Patched(in.Content)
	sc := scopeOf(r)
	if !h.keepContentImages(w, r, nil, ch.Content, mapKeyPrefix(sc.mapPrefix, ch.ID)) { // as map_image: none can be there yet
		return
	}
	var err error
	if ch.Rev, err = h.cfg.Store.SaveChapter(r.Context(), sc.Scope, ch, ""); err != nil {
		writeStorySaveError(w, err, "chapter")
		return
	}
	writeJSON(w, http.StatusCreated, sc.chapter(ch))
}

func (h *handler) listChapters(w http.ResponseWriter, r *http.Request) {
	sc := scopeOf(r)
	list, err := h.cfg.Store.ListChapters(r.Context(), sc.Scope)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not list chapters"))
		return
	}
	for i := range list {
		list[i] = sc.chapter(list[i])
	}
	writeJSON(w, http.StatusOK, list)
}

// updateChapter renames and/or reorders a chapter (both drive the sidebar), and
// sets its expected-party defaults. Per-field update semantics differ by design:
// Order is touch-only-when-supplied (omit = unchanged) for rename back-compat,
// while PartyLevel/PartySize are full-replaced (omit = clear-to-inherit) to match
// the encounter + settings writes — so partial callers MUST round-trip the party
// fields (see the block comment below).
func (h *handler) updateChapter(w http.ResponseWriter, r *http.Request) {
	ch, ok := h.loadChapter(w, r)
	if !ok {
		return
	}
	var in model.ChapterInput
	if !decodeBody(w, r, &in) {
		return
	}
	if err := in.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, errBody(err.Error()))
		return
	}
	// With no rev this writes over what's there, but what it leaves out must be the newest:
	// if someone saves between our read and our write, go again.
	for try := 0; h.saveChapter(w, r, ch, in, in.Rev == "" && try < 4); try++ {
		if ch, ok = h.loadChapter(w, r); !ok {
			return
		}
	}
}

// saveChapter answers the save of in over ch, or says to go again (only when it may).
func (h *handler) saveChapter(w http.ResponseWriter, r *http.Request, ch model.Chapter, in model.ChapterInput, may bool) bool {
	if in.Rev != "" && in.Rev != ch.Rev {
		writeStale(w, scopeOf(r).chapter(ch))
		return false
	}
	rev := ch.Rev
	ch.Name = in.Name
	if in.Order != nil {
		ch.Order = *in.Order
	}
	// Party defaults are full-replaced (like the encounter's), so a nil field
	// clears the chapter's override back to inherit from campaign settings — the
	// clear-to-inherit path the detail page needs. Callers that send partial
	// updates (the sidebar rename) MUST round-trip party_level/party_size, or a
	// rename would wipe them. Order stays touch-only-when-supplied for back-compat
	// with the existing rename; the frontend round-trips both.
	ch.PartyLevel = in.PartyLevel
	ch.PartySize = in.PartySize
	// Touch-only-when-supplied (like Order): a rename/party edit omits map_positions and
	// must not wipe the GM's saved layout; only the map-drag save sends it.
	if in.MapPositions != nil {
		ch.MapPositions = *in.MapPositions
	}
	if in.Source.Set {
		ch.Source = in.Source.Value
	}
	// map_image: omit keeps, null removes, an object sets (see applyMapImage).
	sc := scopeOf(r)
	if !h.applyMapImage(w, r, &ch.MapImage, mapKeyPrefix(sc.mapPrefix, ch.ID), in.MapImage) {
		return false
	}
	before := ch.Content
	ch.Content = before.Patched(in.Content)
	if !h.keepContentImages(w, r, before, ch.Content, mapKeyPrefix(sc.mapPrefix, ch.ID)) {
		return false
	}
	ch.UpdatedAt = time.Now().UTC()
	var err error
	ch.Rev, err = h.cfg.Store.SaveChapter(r.Context(), sc.Scope, ch, rev)
	if staleRev(err) {
		if may {
			return true
		}
		if now, ok := h.loadChapter(w, r); ok {
			writeStale(w, sc.chapter(now))
		}
		return false
	}
	if err != nil {
		writeStorySaveError(w, err, "chapter")
		return false
	}
	writeJSON(w, http.StatusOK, sc.chapter(ch))
	return false
}

func (h *handler) deleteChapter(w http.ResponseWriter, r *http.Request) {
	if err := h.cfg.Store.DeleteChapter(r.Context(), scopeOf(r).Scope, chi.URLParam(r, "chapterID")); err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not delete chapter"))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// loadChapter fetches the path-addressed chapter, writing 404/500 and returning
// ok=false when it can't be served.
func (h *handler) loadChapter(w http.ResponseWriter, r *http.Request) (model.Chapter, bool) {
	ch, err := h.cfg.Store.GetChapter(r.Context(), scopeOf(r).Scope, chi.URLParam(r, "chapterID"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, errBody("chapter not found"))
		return model.Chapter{}, false
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not load chapter"))
		return model.Chapter{}, false
	}
	return ch, true
}
