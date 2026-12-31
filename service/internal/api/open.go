package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/521studios/encounter-builder-api/internal/auth"
	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/521studios/encounter-builder-api/internal/store"
)

// Example modules, open to everyone (r8kxw; 521-architect docs/architecture/module-sharing.md
// section 11). Only an administrator opens one, and only their own.

func (h *handler) listExamples(w http.ResponseWriter, r *http.Request) {
	mods, err := h.cfg.Store.OpenModules(r.Context())
	for i := range mods {
		if err == nil {
			mods[i], err = h.withAccess(r.Context(), mods[i])
			mods[i] = moduleAnswer(mods[i])
		}
	}
	if err != nil {
		h.failed(w, r, "list the example modules", err)
		return
	}
	writeJSON(w, http.StatusOK, mods)
}

func (h *handler) openModule(w http.ResponseWriter, r *http.Request) {
	if !auth.Admin(r.Context()) {
		writeJSON(w, http.StatusForbidden, errBody("only an administrator, signed in as themselves, can open a module to everyone"))
		return
	}
	var in model.OpenInput
	if !decodeBody(w, r, &in) {
		return
	}
	if err := in.Clean(); err != nil {
		writeJSON(w, http.StatusBadRequest, errBody(err.Error()))
		return
	}
	if in.Terms != model.OpenTerms {
		writeJSON(w, http.StatusBadRequest, errBody("terms must be "+model.OpenTerms+", the text to agree to; reload the page to see it"))
		return
	}
	m, err := h.cfg.Store.OpenModule(r.Context(), scopeOf(r).moduleID, in, time.Now().UTC())
	h.edited(w, r, "open the module", m, err)
}

// closeModule needs no admin: an owner can always take their own module back.
func (h *handler) closeModule(w http.ResponseWriter, r *http.Request) {
	m, err := h.cfg.Store.CloseModule(r.Context(), scopeOf(r).moduleID)
	h.edited(w, r, "close the module", m, err)
}

// edited answers a change the owner made to the module itself.
func (h *handler) edited(w http.ResponseWriter, r *http.Request, what string, m model.Module, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, errBody("module not found"))
	case err != nil:
		h.failed(w, r, what, err)
	default:
		m.Access = model.AccessOwner
		writeJSON(w, http.StatusOK, m)
	}
}
