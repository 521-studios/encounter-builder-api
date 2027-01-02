package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/521studios/encounter-builder-api/internal/partytreasure"
	"github.com/521studios/encounter-builder-api/internal/store"
	"github.com/go-chi/chi/v5"
)

func (h *handler) createEncounter(w http.ResponseWriter, r *http.Request) {
	var in model.EncounterInput
	if !decodeBody(w, r, &in) {
		return
	}
	if err := in.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, errBody(err.Error()))
		return
	}
	if err := in.LabAdjustment(); err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, errBody(err.Error()))
		return
	}
	now := time.Now().UTC()
	enc := model.Encounter{
		ID:              newID(),
		Name:            in.Name,
		Status:          model.StatusPrepared, // new encounters always start prepared
		ChapterID:       in.ChapterID,
		Description:     in.Description,
		TextBlocks:      in.TextBlocks,
		ChallengeBlocks: in.ChallengeBlocks,
		Notes:           in.Notes,
		Monsters:        in.Monsters,
		Hazards:         in.Hazards,
		Afflictions:     in.Afflictions,
		Treasure:        in.Treasure,
		TreasurePools:   in.TreasurePools,
		XPAwards:        in.XPAwards,
		RoomType:        in.RoomType,
		Rewards:         in.Rewards,
		SkillChecks:     in.SkillChecks,
		Challenges:      in.Challenges,
		Content:         in.Content,
		Exits:           in.Exits,
		Currency:        in.Currency,
		PartyLevel:      in.PartyLevel,
		PartySize:       in.PartySize,
		MapRegion:       in.MapRegion.Value,
		Source:          in.Source.Value,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if in.Preconditions != nil {
		enc.Preconditions = *in.Preconditions
	}
	if in.Repeats != nil {
		enc.Repeats = *in.Repeats
	}
	if in.PrintedThreat != nil {
		enc.PrintedThreat = *in.PrintedThreat
	}
	if in.Variants != nil {
		enc.Variants = *in.Variants
	}
	if in.TreasureBundles != nil {
		enc.TreasureBundles = *in.TreasureBundles
	}
	if err := enc.ValidateTags(); err != nil {
		writeJSON(w, http.StatusBadRequest, errBody(err.Error()))
		return
	}
	// An upload needs the encounter's ID, so a new encounter can't carry an image yet.
	if in.MapImage.Value != nil {
		writeJSON(w, http.StatusBadRequest, errBody("map_image can only be set on an existing encounter"))
		return
	}
	for _, c := range in.Content {
		if key, _ := contentImageKey(c); key != "" {
			writeJSON(w, http.StatusBadRequest, errBody("an image can only be uploaded to an existing encounter"))
			return
		}
	}
	sc := scopeOf(r)
	if sc.Mode == store.Authored {
		model.AddGearLines(&model.Encounter{}, &enc, newID) // gql1.8: creature gear is treasure
	}
	var err error
	if enc.Rev, err = h.cfg.Store.SaveEncounter(r.Context(), sc.Scope, enc, ""); err != nil {
		writeSaveError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, sc.encounter(enc))
}

func (h *handler) listEncounters(w http.ResponseWriter, r *http.Request) {
	sc := scopeOf(r)
	list, err := h.cfg.Store.List(r.Context(), sc.Scope)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not list encounters"))
		return
	}
	if list == nil {
		list = []model.Encounter{} // an empty module encodes as [] not null
	}
	for i := range list {
		list[i] = sc.encounter(list[i])
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *handler) getEncounter(w http.ResponseWriter, r *http.Request) {
	enc, ok := h.loadEncounter(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, scopeOf(r).encounter(enc))
}

func (h *handler) updateEncounter(w http.ResponseWriter, r *http.Request) {
	existing, ok := h.loadEncounter(w, r)
	if !ok {
		return
	}
	if existing.Status == model.StatusReleased {
		writeJSON(w, http.StatusConflict, errBody("encounter is released and can no longer be edited"))
		return
	}
	orig := existing
	var in model.EncounterInput
	if !decodeBody(w, r, &in) {
		return
	}
	if err := in.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, errBody(err.Error()))
		return
	}
	// h1hn.36: only an authored write is judged; a run echoes the stored rows.
	if err := in.LabAdjustment(); err != nil && scopeOf(r).Mode == store.Authored {
		writeJSON(w, http.StatusUnprocessableEntity, errBody(err.Error()))
		return
	}
	// Update may move freely among prepared/executing/complete/skipped (latest change
	// wins), never to released (that's the /release endpoint). Empty = as-is.
	switch in.Status.Canonical() {
	case "", model.StatusPrepared, model.StatusExecuting, model.StatusComplete, model.StatusSkipped:
	default:
		writeJSON(w, http.StatusBadRequest, errBody("status must be prepared, executing, complete or skipped"))
		return
	}
	if in.Rev != "" && in.Rev != existing.Rev {
		writeStale(w, scopeOf(r).encounter(existing))
		return
	}
	existing.Name = in.Name
	existing.ChapterID = in.ChapterID
	existing.Description = in.Description
	existing.TextBlocks = in.TextBlocks
	existing.ChallengeBlocks = in.ChallengeBlocks
	existing.Notes = in.Notes
	if in.CloseoutNotes != nil {
		existing.CloseoutNotes = *in.CloseoutNotes
	}
	if in.Preconditions != nil {
		existing.Preconditions = *in.Preconditions
	}
	if in.Repeats != nil {
		existing.Repeats = *in.Repeats
	}
	if in.PrintedThreat != nil {
		existing.PrintedThreat = *in.PrintedThreat
	}
	if in.Variants != nil {
		existing.Variants = *in.Variants
	}
	if in.TreasureBundles != nil {
		existing.TreasureBundles = *in.TreasureBundles
	}
	if in.Variant != nil {
		existing.Variant = *in.Variant
	}
	if in.Resolutions != nil {
		existing.Resolutions = *in.Resolutions
	}
	if in.Found != nil {
		existing.Found = *in.Found
	}
	if in.Rolled != nil {
		existing.Rolled = *in.Rolled
	}
	if in.Points != nil {
		existing.Points = *in.Points
	}
	existing.Monsters = in.Monsters
	existing.Hazards = in.Hazards
	existing.Afflictions = in.Afflictions
	existing.Treasure = in.Treasure
	existing.TreasurePools = in.TreasurePools
	existing.XPAwards = in.XPAwards
	existing.RoomType = in.RoomType
	existing.Rewards = in.Rewards
	existing.SkillChecks = in.SkillChecks
	existing.Challenges = in.Challenges
	before := existing.Content
	existing.Content = in.Content
	existing.Exits = in.Exits
	existing.Currency = in.Currency
	existing.PartyLevel = in.PartyLevel
	existing.PartySize = in.PartySize
	now := time.Now().UTC()
	if in.Status != "" {
		was := existing.Status.Canonical()
		existing.Status = in.Status.Canonical()
		if !existing.Status.Done() {
			existing.CompletedAt = nil
		} else if !was.Done() {
			existing.CompletedAt = &now
		}
	}
	if in.MapRegion.Set {
		existing.MapRegion = in.MapRegion.Value
	}
	if in.Source.Set {
		existing.Source = in.Source.Value
	}
	sc := scopeOf(r)
	if !h.applyMapImage(w, r, &existing.MapImage, encounterMapKeyPrefix(sc.mapPrefix, existing.ID), in.MapImage) {
		return
	}
	if !h.keepContentImages(w, r, before, existing.Content, encounterMapKeyPrefix(sc.mapPrefix, existing.ID)) {
		return
	}
	if sc.Mode == store.Authored {
		// A module stores no picks (play state); a run's save passes through here
		// first, so don't judge picks the module would drop anyway.
		existing.Variant, existing.Resolutions, existing.Found, existing.Rolled, existing.Points = "", nil, nil, nil, nil
	}
	existing.PruneStalePicks(orig)
	if err := existing.ValidateTags(); err != nil {
		writeJSON(w, http.StatusBadRequest, errBody(err.Error()))
		return
	}
	existing.UpdatedAt = now
	if sc.Mode == store.Progress && authoredChanged(orig, existing) {
		// A run writes play state only; dropping the GM's content edit silently
		// would lose it.
		writeJSON(w, http.StatusBadRequest, errBody("a run changes play state only; edit the encounter's content on /api/app/modules/"+sc.moduleID+"/encounters/"+existing.ID))
		return
	}

	if sc.Mode == store.Authored {
		// gql1.8: gear for loadout items added or creatures added since the last save.
		// The answer carries the new lines; a full-replace client must send them back.
		model.AddGearLines(&orig, &existing, newID)
		model.DropStaleLabRecords(&orig, &existing)
	}
	var err error
	if sc.Mode == store.Authored {
		existing.Rev, err = h.cfg.Store.SaveEncounter(r.Context(), sc.Scope, existing, in.Rev)
	} else {
		err = h.cfg.Store.Put(r.Context(), sc.Scope, existing)
	}
	if staleRev(err) {
		if now, ok := h.loadEncounter(w, r); ok {
			writeStale(w, sc.encounter(now))
		}
		return
	}
	if err != nil {
		writeSaveError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sc.encounter(existing))
}

func (h *handler) deleteEncounter(w http.ResponseWriter, r *http.Request) {
	sc := scopeOf(r)
	if sc.module.Access == model.AccessWrite { // 65f2k: not the owner, whose run it would delete
		err := h.cfg.Store.DeleteUnstarted(r.Context(), sc.moduleID, chi.URLParam(r, "encounterID"))
		if inUse := new(store.ErrInUse); errors.As(err, &inUse) { // without the runs, which are the owner's
			writeJSON(w, http.StatusConflict, errBody("the owner has started playing this encounter, so only they can delete it"))
			return
		}
		h.gone(w, r, "delete encounter", "encounter not found", err)
		return
	}
	err := h.cfg.Store.Delete(r.Context(), sc.Scope, chi.URLParam(r, "encounterID"))
	msg := "a run has released this encounter; its receipt keeps it (delete it from that run to drop both)"
	if sc.Run != "" {
		msg = "another run has released this encounter; its receipt keeps it"
	}
	if writeInUse(w, err, msg) {
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not delete encounter"))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// releaseEncounter marks loot as handed to the party and, when party-treasure is
// configured, pushes it into the party pool.
func (h *handler) releaseEncounter(w http.ResponseWriter, r *http.Request) {
	if !requireParty(w, r) {
		return
	}
	enc, ok := h.loadEncounter(w, r)
	if !ok {
		return
	}
	if enc.Status == model.StatusReleased {
		writeJSON(w, http.StatusConflict, errBody("encounter already released"))
		return
	}
	// Release is the last step of close-out (we5k.2.5): only a complete or
	// skipped encounter has a settled treasure package.
	if !enc.Status.Canonical().Done() {
		writeJSON(w, http.StatusConflict, errBody("close the encounter out (complete or skipped) before releasing"))
		return
	}
	// Draft→done completeness gate (rvd4): releasing is where half-filled content
	// rows must be finished (save-time validation is only structural). Block the
	// release with the list of gaps so the client can point the GM at each, unless
	// ?force=true — an explicit "release anyway" for intentionally-sparse rooms.
	if r.URL.Query().Get("force") != "true" {
		if gaps := model.IncompleteContent(enc.Active().Content); len(gaps) > 0 {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
				"error":      "encounter has unfinished content; finish it or release with ?force=true",
				"incomplete": gaps,
			})
			return
		}
	}
	now := time.Now().UTC()
	enc.Status = model.StatusReleased
	enc.ReleasedAt = &now
	enc.UpdatedAt = now
	if err := h.cfg.Store.Put(r.Context(), scopeOf(r).Scope, enc); err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not release encounter"))
		return
	}
	// Release is committed. Best-effort push the loot to party-treasure (§5b) and
	// record the outcome on the encounter; a failed push does NOT fail the release —
	// the GM sees the error and can Retry.
	if h.cfg.PartyTreasure != nil {
		h.pushRelease(r, &enc)
	}
	writeJSON(w, http.StatusOK, scopeOf(r).encounter(enc))
}

// retryReleasePush re-pushes a released encounter's loot after a failed (or
// unknown) push. Same client_ulid (scope.releaseKey), so party-treasure replays
// rather than duplicates a push that actually landed.
func (h *handler) retryReleasePush(w http.ResponseWriter, r *http.Request) {
	if h.cfg.PartyTreasure == nil {
		writeJSON(w, http.StatusServiceUnavailable, errBody("party-treasure is not configured"))
		return
	}
	if !requireParty(w, r) {
		return
	}
	enc, ok := h.loadEncounter(w, r)
	if !ok {
		return
	}
	if enc.Status != model.StatusReleased {
		writeJSON(w, http.StatusConflict, errBody("encounter is not released"))
		return
	}
	// It arrived: a stale tab's retry mustn't replace the receipt with an error.
	if enc.ReleasePush == nil || enc.ReleasePush.LedgerID == "" {
		h.pushRelease(r, &enc)
	}
	writeJSON(w, http.StatusOK, scopeOf(r).encounter(enc))
}

// pushTimeout bounds a release's GM check and push together. A var for tests.
var pushTimeout = 15 * time.Second

// pushRelease sends enc's loot to party-treasure and stores the receipt or error
// on enc.ReleasePush. A failure to persist that record is logged, not returned:
// the response still carries it, and a Retry rewrites it.
func (h *handler) pushRelease(r *http.Request, enc *model.Encounter) {
	// A client that hangs up mid-push must not lose the receipt of a push that
	// landed, so detach from the request, but still bound the push + Put.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), pushTimeout)
	defer cancel()
	sc := scopeOf(r)
	items, coins := partytreasure.ReleasePayloadFromEncounter(enc.Active())
	push := model.ReleasePush{At: time.Now().UTC()}
	if len(items) == 0 && coins == (model.Currency{}) {
		// Nothing moves (a monster-only room, or everything excluded): don't write an
		// empty ledger entry into party-treasure (tdqh).
		push.Empty = true
	} else if _, refused := h.gmParty(ctx, sc.party); refused != nil {
		push.Error = refused.msg
		if refused.status == http.StatusForbidden {
			push.Error = "you no longer GM the party this run releases to; link the run to a party you GM, then retry"
		}
	} else if rcpt, err := h.cfg.PartyTreasure.PushRelease(ctx, sc.party, partytreasure.ReleaseInput{
		ClientULID: sc.releaseKey(enc.ID),
		Items:      items,
		Coins:      coins,
	}); err != nil {
		slog.WarnContext(ctx, "party-treasure push failed",
			"encounter", enc.ID, "party", sc.party, "error", err)
		push.Error = err.Error()
	} else {
		push.LedgerID, push.ItemCount = rcpt.LedgerID, rcpt.ItemCount
	}
	enc.ReleasePush = &push
	// Its own time: a push that ran out of it still needs its error saved.
	saveCtx, cancelSave := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer cancelSave()
	if err := h.cfg.Store.Put(saveCtx, sc.Scope, *enc); err != nil {
		slog.ErrorContext(ctx, "could not save release push result",
			"encounter", enc.ID, "party", sc.party, "error", err)
	}
}

// writeSaveError answers a failed encounter Put: 409 when a concurrent /release
// committed after this request loaded the row (554x), 413 when it's too big, else 500.
func writeSaveError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrReleased) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "encounter was released meanwhile and can no longer be changed", "status": string(model.StatusReleased)})
		return
	}
	if errors.Is(err, store.ErrTooLarge) {
		writeJSON(w, http.StatusRequestEntityTooLarge, errBody("this encounter is too big to save; customised creatures take the most room, so remove one or move it to another encounter"))
		return
	}
	writeJSON(w, http.StatusInternalServerError, errBody("could not save encounter"))
}

// writeStorySaveError answers a failed save of settings or a chapter: 413 when its text is too big, else 500.
func writeStorySaveError(w http.ResponseWriter, err error, what string) {
	if errors.Is(err, store.ErrTooLarge) {
		writeJSON(w, http.StatusRequestEntityTooLarge, errBody("this text is too big to save; shorten it, or move some of it to a chapter or an encounter"))
		return
	}
	writeJSON(w, http.StatusInternalServerError, errBody("could not save "+what))
}

// loadEncounter fetches the path-addressed encounter, writing 404/500 and
// returning ok=false when it can't be served.
func (h *handler) loadEncounter(w http.ResponseWriter, r *http.Request) (model.Encounter, bool) {
	enc, err := h.cfg.Store.Get(r.Context(), scopeOf(r).Scope, chi.URLParam(r, "encounterID"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, errBody("encounter not found"))
		return model.Encounter{}, false
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not load encounter"))
		return model.Encounter{}, false
	}
	return enc, true
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)) // 1 MiB cap
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var over *http.MaxBytesError
		if errors.As(err, &over) {
			writeJSON(w, http.StatusRequestEntityTooLarge, errBody("this is too big to save; in an encounter, customised creatures take the most room, so remove one or move it to another encounter"))
			return false
		}
		writeJSON(w, http.StatusBadRequest, errBody("invalid JSON body: "+err.Error()))
		return false
	}
	return true
}

func errBody(msg string) map[string]string { return map[string]string{"error": msg} }

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand never fails on Linux; ignore per stdlib norm
	return hex.EncodeToString(b[:])
}

// authoredChanged reports whether an edit touched an encounter's authored part
// (anything but play state), ignoring the timestamp and entry ids: a page opened
// before the backfill (quck) sends refs without them.
func authoredChanged(before, after model.Encounter) bool {
	a, _ := model.SplitEncounter(before)
	b, _ := model.SplitEncounter(after)
	a.UpdatedAt, b.UpdatedAt = time.Time{}, time.Time{}
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return !bytes.Equal(ja, jb) && !model.SameJSON(ja, jb)
}

// requireParty answers 409 (returning false) on a run with no party to release to.
func requireParty(w http.ResponseWriter, r *http.Request) bool {
	if scopeOf(r).party == "" {
		writeJSON(w, http.StatusConflict, errBody("choose a party for this run's treasure first"))
		return false
	}
	return true
}
