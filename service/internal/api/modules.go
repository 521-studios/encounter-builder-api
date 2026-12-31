package api

import (
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/521studios/encounter-builder-api/internal/auth"
	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/521studios/encounter-builder-api/internal/store"
)

// Modules (oxgu.1): a GM's authored content, owned by their sub, with no lets-roll
// game needed. /api/app/modules creates the caller's own, and lists those and what's
// shared with them (share.go).

type moduleInput struct {
	Rev    string                    `json:"rev"`
	Name   string                    `json:"name"`
	Source model.Patch[model.Source] `json:"source"` // the book (gql1.1); omit keeps, null clears
}

// name also validates the source, so every caller checks both.
func (in moduleInput) name(w http.ResponseWriter) (string, bool) {
	name := strings.TrimSpace(in.Name)
	if name == "" || len(name) > 200 {
		writeJSON(w, http.StatusBadRequest, errBody("name is required (at most 200 characters)"))
		return "", false
	}
	if err := in.Source.Value.Validate(""); err != nil {
		writeJSON(w, http.StatusBadRequest, errBody(err.Error()))
		return "", false
	}
	return name, true
}

func (h *handler) listModules(w http.ResponseWriter, r *http.Request) {
	mods, err := h.cfg.Store.ListModules(r.Context(), auth.Subject(r.Context()))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not list modules"))
		return
	}
	for i := range mods {
		mods[i].Access = model.AccessOwner
	}
	shared, err := h.cfg.Store.SharedModules(r.Context(), auth.Subject(r.Context()))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not list modules"))
		return
	}
	for _, m := range shared {
		mods = append(mods, moduleAnswer(m))
	}
	writeJSON(w, http.StatusOK, mods)
}

func (h *handler) createModule(w http.ResponseWriter, r *http.Request) {
	var in moduleInput
	if !decodeBody(w, r, &in) {
		return
	}
	name, ok := in.name(w)
	if !ok {
		return
	}
	now := time.Now().UTC()
	m := model.Module{ID: newID(), OwnerSub: auth.Subject(r.Context()), Name: name, Source: in.Source.Value, CreatedAt: now, UpdatedAt: now}
	if err := h.cfg.Store.PutModule(r.Context(), m); err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not save module"))
		return
	}
	m.Access = model.AccessOwner
	m.Rev, _ = store.Rev(m) // it was just stored, so it marshals
	writeJSON(w, http.StatusCreated, m)
}

func (h *handler) getModule(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, moduleAnswer(scopeOf(r).module))
}

func (h *handler) updateModule(w http.ResponseWriter, r *http.Request) {
	m := scopeOf(r).module
	var in moduleInput
	if !decodeBody(w, r, &in) {
		return
	}
	var ok bool
	if m.Name, ok = in.name(w); !ok {
		return
	}
	if in.Source.Set {
		m.Source = in.Source.Value
	}
	m.UpdatedAt = time.Now().UTC()
	var err error
	m.Rev, err = h.cfg.Store.SaveModule(r.Context(), m, in.Rev)
	if staleRev(err) {
		if now, err := h.cfg.Store.GetModule(r.Context(), m.ID); err == nil {
			now.Access = m.Access
			writeStale(w, moduleAnswer(now))
			return
		}
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not save module"))
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (h *handler) deleteModule(w http.ResponseWriter, r *http.Request) {
	m := scopeOf(r).module
	// Images go before the module, which is all that says whose they are, so a failure
	// can be tried again; but not while a run still shows them.
	runs, err := h.cfg.Store.ListModuleRuns(r.Context(), m.ID)
	if err == nil && len(runs) > 0 {
		err = &store.ErrInUse{Runs: runs}
	}
	if err == nil {
		// Guests before images, so a copy being made of a module that's going can't
		// finish without its pictures: its last write needs the access.
		err = h.cfg.Store.DeleteSharing(r.Context(), m.ID)
	}
	if err == nil {
		err = h.deleteModuleImages(r.Context(), m.ID)
	}
	if err == nil {
		err = h.cfg.Store.DeleteModule(r.Context(), m)
	}
	if writeInUse(w, err, "runs still use this module; their play history keeps it") {
		return
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "delete module", "module", m.ID, "error", err)
		writeJSON(w, http.StatusInternalServerError, errBody("could not delete module"))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
