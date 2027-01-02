package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/521studios/encounter-builder-api/internal/auth"
	"github.com/521studios/encounter-builder-api/internal/invited"
	"github.com/521studios/encounter-builder-api/internal/maps"
	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/521studios/encounter-builder-api/internal/store"
	"github.com/go-chi/chi/v5"
)

// Sharing a module (65f2k; 521-architect docs/architecture/module-sharing.md): the owner
// makes a link that works once, whoever accepts it may read the module, or change it too, and
// make their own copy. Tokens travel only in request bodies, never a path (requestLogger logs those), and
// no answer names another person by anything but the name someone typed.

const (
	inviteLife = 14 * 24 * time.Hour
	maxPeople  = 20 // guests and open invites, per module
	maxName    = 80
	// copyTime leaves room in the Lambda's 30 s to clean up after a copy that didn't finish.
	copyTime    = 22 * time.Second
	cleanupTime = 6 * time.Second
)

const inviteGone = "this link doesn't work any more: it was used or cancelled, or it's too old; ask for a new one"

// moduleAnswer is m as its Access lets the caller see it.
func moduleAnswer(m model.Module) model.Module {
	if m.Access != model.AccessOwner {
		m.OwnerSub, m.CopiedFrom, m.Rev = "", "", ""
	}
	if m.Via == model.ViaOpen { // the other name was typed for the people they invited
		m.OwnerName = m.Open.Holder
	}
	return m
}

func inviteID(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func typedName(s string) (string, bool) {
	s = strings.TrimSpace(s)
	return s, s != "" && utf8.RuneCountInString(s) <= maxName
}

func (h *handler) failed(w http.ResponseWriter, r *http.Request, what string, err error) {
	slog.ErrorContext(r.Context(), what, "module", chi.URLParam(r, "moduleID"), "error", err)
	writeJSON(w, http.StatusInternalServerError, errBody("could not "+what))
}

func (h *handler) getSharing(w http.ResponseWriter, r *http.Request) {
	m := scopeOf(r).module
	members, invites, err := h.cfg.Store.Sharing(r.Context(), m.ID, time.Now())
	if err != nil {
		h.failed(w, r, "load who this is shared with", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"owner_name": m.OwnerName, "members": members, "invites": invites})
}

// actingAsOwner refuses an administrator acting as the owner, who could let their own account in,
// and stay in.
func actingAsOwner(w http.ResponseWriter, r *http.Request) bool {
	acting := auth.Actor(auth.Token(r.Context())) != ""
	if acting {
		writeJSON(w, http.StatusForbidden, errBody("you can't share a module while acting as someone else"))
	}
	return acting
}

const badAccess = `access must be "read" or "write"`

func (h *handler) createInvite(w http.ResponseWriter, r *http.Request) {
	if actingAsOwner(w, r) {
		return
	}
	var in struct {
		Name      string       `json:"name"`
		Access    model.Access `json:"access"`
		OwnerName string       `json:"owner_name"` // blank keeps the one given before
	}
	if !decodeBody(w, r, &in) {
		return
	}
	name, ok := typedName(in.Name)
	if !ok {
		writeJSON(w, http.StatusBadRequest, errBody("say who it's for (at most 80 characters)"))
		return
	}
	if !in.Access.Shareable() {
		writeJSON(w, http.StatusBadRequest, errBody(badAccess))
		return
	}
	m := scopeOf(r).module
	had := m.OwnerName
	if strings.TrimSpace(in.OwnerName) != "" {
		m.OwnerName = in.OwnerName
	}
	if m.OwnerName, ok = typedName(m.OwnerName); !ok {
		writeJSON(w, http.StatusBadRequest, errBody("owner_name is required: the name the people you invite will see (at most 80 characters)"))
		return
	}
	now := time.Now().UTC()
	members, invites, err := h.cfg.Store.Sharing(r.Context(), m.ID, now)
	if err != nil {
		h.failed(w, r, "make the link", err)
		return
	}
	// ponytail: two invites made at the same moment can go one over. Only the owner makes them.
	if len(members)+len(invites) >= maxPeople {
		writeJSON(w, http.StatusConflict, errBody("a module can be shared with 20 people, counting open links; remove someone or cancel a link first"))
		return
	}
	var b [32]byte
	_, _ = rand.Read(b[:]) // as newID
	token := base64.RawURLEncoding.EncodeToString(b[:])
	inv := model.Invite{ID: inviteID(token), ModuleID: m.ID, Name: name, Access: in.Access, CreatedAt: now, ExpiresAt: now.Add(inviteLife)}
	newName := ""
	if m.OwnerName != had {
		newName = m.OwnerName
	}
	err = h.cfg.Store.CreateInvite(r.Context(), m.ID, inv, newName)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, errBody("module not found"))
		return
	}
	if err != nil {
		h.failed(w, r, "make the link", err)
		return
	}
	writeJSON(w, http.StatusCreated, struct {
		model.Invite
		Token string `json:"token"` // shown this once; only its sha256 is kept
	}{inv, token})
}

func (h *handler) cancelInvite(w http.ResponseWriter, r *http.Request) {
	err := h.cfg.Store.CancelInvite(r.Context(), scopeOf(r).moduleID, chi.URLParam(r, "inviteID"))
	h.gone(w, r, "cancel the link", "that link was already used or cancelled", err)
}

// updateMember changes what someone the module is shared with may do.
func (h *handler) updateMember(w http.ResponseWriter, r *http.Request) {
	if actingAsOwner(w, r) {
		return
	}
	var in struct {
		Access model.Access `json:"access"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if !in.Access.Shareable() {
		writeJSON(w, http.StatusBadRequest, errBody(badAccess))
		return
	}
	mod := scopeOf(r).moduleID
	var mem model.Member
	sub, err := h.cfg.Store.MemberSub(r.Context(), mod, chi.URLParam(r, "memberID"))
	if err == nil {
		mem, err = h.cfg.Store.SetMemberAccess(r.Context(), mod, sub, in.Access)
	}
	if err != nil {
		h.gone(w, r, "change what they can do", "they have no access to this module", err)
		return
	}
	writeJSON(w, http.StatusOK, mem)
}

func (h *handler) removeMember(w http.ResponseWriter, r *http.Request) {
	mod := scopeOf(r).moduleID
	sub, err := h.cfg.Store.MemberSub(r.Context(), mod, chi.URLParam(r, "memberID"))
	if err == nil {
		err = h.cfg.Store.RemoveMember(r.Context(), mod, sub)
	}
	h.gone(w, r, "remove them", "they have no access to this module", err)
}

// leaveModule ends the caller's own access.
func (h *handler) leaveModule(w http.ResponseWriter, r *http.Request) {
	sc := scopeOf(r)
	if sc.module.Access == model.AccessOwner {
		writeJSON(w, http.StatusBadRequest, errBody("this module is yours; delete it instead"))
		return
	}
	if sc.module.Via == model.ViaOpen {
		writeJSON(w, http.StatusBadRequest, errBody("this module is open to everyone; there's nothing to leave"))
		return
	}
	h.gone(w, r, "leave", "module not found", h.cfg.Store.RemoveMember(r.Context(), sc.moduleID, auth.Subject(r.Context())))
}

// gone answers a delete.
func (h *handler) gone(w http.ResponseWriter, r *http.Request, what, notFound string, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, errBody(notFound))
	case err != nil:
		h.failed(w, r, what, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// openInvite finds the invite a token belongs to, with its module and the access the
// caller already has. On failure it writes the answer and returns false.
func (h *handler) openInvite(w http.ResponseWriter, r *http.Request, token string) (inv model.Invite, m model.Module, ok bool) {
	inv, err := h.cfg.Store.GetInvite(r.Context(), inviteID(token), time.Now())
	if err == nil {
		m, err = h.cfg.Store.GetModule(r.Context(), inv.ModuleID)
	}
	if err == nil {
		m.Access, err = h.cfg.Store.ModuleAccess(r.Context(), m, auth.Subject(r.Context()))
	}
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, errBody(inviteGone))
		return inv, m, false
	}
	if err != nil {
		h.failed(w, r, "open the link", err)
		return inv, m, false
	}
	return inv, m, true
}

// lookAtInvite says what a link offers, and uses nothing up. A POST, so the token isn't in a path.
func (h *handler) lookAtInvite(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token string `json:"token"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	inv, m, ok := h.openInvite(w, r, in.Token)
	if !ok {
		return
	}
	out := map[string]any{"module_name": m.Name, "owner_name": m.OwnerName, "name": inv.Name, "access": inv.Access, "expires_at": inv.ExpiresAt}
	if m.Access != "" { // already in: the page can go straight there
		out["already"], out["module_id"] = m.Access, m.ID
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *handler) acceptInvite(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token string `json:"token"`
		Name  string `json:"name"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	name, ok := typedName(in.Name)
	if !ok {
		writeJSON(w, http.StatusBadRequest, errBody("name is required (at most 80 characters)"))
		return
	}
	inv, m, ok := h.openInvite(w, r, in.Token)
	if !ok {
		return
	}
	if m.Access != "" { // the link stays good for whoever it was meant for
		writeJSON(w, http.StatusConflict, map[string]any{"error": "you already have this module", "module_id": m.ID, "already": m.Access})
		return
	}
	if !h.letIn(w, r, m) { // before the link is used up, so it can be tried again
		return
	}
	err := h.cfg.Store.AcceptInvite(r.Context(), inv, auth.Subject(r.Context()),
		model.Member{ID: newID(), Name: name, Access: inv.Access, JoinedAt: time.Now().UTC()})
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, errBody(inviteGone))
		return
	}
	if err != nil {
		h.failed(w, r, "accept the link", err)
		return
	}
	m.Access = inv.Access
	writeJSON(w, http.StatusOK, moduleAnswer(m))
}

// letIn sees to it that whoever accepts an invite to m can see Encounter Builder (04mpl.6).
// On failure it writes the answer and returns false.
func (h *handler) letIn(w http.ResponseWriter, r *http.Request, m model.Module) bool {
	tok := auth.Token(r.Context())
	if auth.Sees(tok, appName) {
		return true
	}
	// Only the person themselves, in our own page, can be let in.
	if auth.Actor(tok) != "" || auth.FromScript(tok) {
		notOpen(w)
		return false
	}
	err := errors.New("not configured")
	if h.cfg.Invited != nil {
		err = h.cfg.Invited.LetIn(r.Context(), auth.Subject(r.Context()), m.OwnerSub)
	}
	var no invited.Refused
	switch {
	case err == nil:
		return true
	case errors.As(err, &no): // every reason reads the same to them
		slog.InfoContext(r.Context(), "an invite can't let someone in", "module", m.ID, "reason", string(no))
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "invite_refused", "error_description": "Encounter Builder can’t take new people by invite right now."})
	default:
		slog.ErrorContext(r.Context(), "let in by an invite", "module", m.ID, "error", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "invite_failed", "error_description": "Couldn’t let you in just now. Try again."})
	}
	return false
}

// copyModule makes the caller their own copy of a module they can read.
func (h *handler) copyModule(w http.ResponseWriter, r *http.Request) {
	from := scopeOf(r).module
	now := time.Now().UTC()
	to := model.Module{ID: newID(), OwnerSub: auth.Subject(r.Context()), Name: from.Name, Source: from.Source, CopiedFrom: from.ID, CreatedAt: now, UpdatedAt: now}
	to.OthersWork, to.Credits = from.OthersWork, from.CopyCredits(to.OwnerSub)
	ctx, cancel := context.WithTimeout(r.Context(), copyTime)
	defer cancel()
	err := h.cfg.Store.CopyModule(ctx, from, to, h.copyImage)
	if err == nil {
		if from.Open != nil { // so we can see how often it happens
			slog.InfoContext(r.Context(), "copied an open module", "module", from.ID, "copy", to.ID)
		}
		to.Access = model.AccessOwner
		to.Rev, _ = store.Rev(to) // it was just stored, so it marshals
		writeJSON(w, http.StatusCreated, moduleAnswer(to))
		return
	}
	// Nobody can see the half-made copy; what this misses, cmd/forget still finds.
	clean, cancelClean := context.WithTimeout(context.WithoutCancel(r.Context()), cleanupTime)
	defer cancelClean()
	cerr := h.deleteModuleImages(clean, to.ID)
	if cerr == nil {
		cerr = h.cfg.Store.DeleteModule(clean, to)
	}
	if cerr != nil {
		slog.ErrorContext(r.Context(), "clean up after a failed copy", "module", from.ID, "copy", to.ID, "error", cerr)
	}
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, errBody("module not found"))
		return
	}
	h.failed(w, r, "copy the module", err)
}

func (h *handler) copyImage(ctx context.Context, old, new string) error {
	if h.cfg.Maps == nil {
		return errors.New("map images are not configured")
	}
	err := h.cfg.Maps.Copy(ctx, old, new)
	if errors.Is(err, maps.ErrNotFound) { // missing from the original too: still a faithful copy
		slog.WarnContext(ctx, "a picture to copy is missing", "key", old)
		return nil
	}
	return err
}
