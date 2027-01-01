package store

// Sharing a module (65f2k; 521-architect docs/architecture/module-sharing.md):
//
//	MODULE#<id>      MEMBER#<sub> | INVITE#<sha256>
//	MEMBER#<sub>     MODULE#<id>       (pointer)
//	INVITE#<sha256>  INVITE            (found by the link's token)
//
// Invites carry `ttl`, so DynamoDB removes expired ones; it can be days late, so every
// read checks the date too.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

const (
	moduleSK = "MODULE#"
	memberSK = "MEMBER#"
	inviteSK = "INVITE#"
)

func memberPK(sub string) string { return memberSK + sub }
func invitePK(id string) string  { return inviteSK + id }

// sharingPointer is the item elsewhere that leads to a module's guest or invite.
func sharingPointer(moduleID, sk string) ([2]string, bool) {
	if sub, ok := strings.CutPrefix(sk, memberSK); ok {
		return [2]string{memberPK(sub), moduleSK + moduleID}, true
	}
	if id, ok := strings.CutPrefix(sk, inviteSK); ok {
		return [2]string{invitePK(id), "INVITE"}, true
	}
	return [2]string{}, false
}

func (s *Store) delTx(pk, sk string) types.TransactWriteItem {
	return types.TransactWriteItem{Delete: &types.Delete{TableName: aws.String(s.table), Key: key(pk, sk)}}
}

// exists is a transaction's condition that an item is there.
func (s *Store) exists(pk, sk string) types.TransactWriteItem {
	return types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{
		TableName: aws.String(s.table), Key: key(pk, sk), ConditionExpression: aws.String("attribute_exists(pk)"),
	}}
}

// notFoundIfCanceled is ErrNotFound for a transaction one of whose conditions failed.
func notFoundIfCanceled(err error) error {
	var tce *types.TransactionCanceledException
	if errors.As(err, &tce) {
		for _, r := range tce.CancellationReasons {
			if aws.ToString(r.Code) == "ConditionalCheckFailed" {
				return ErrNotFound
			}
		}
	}
	return err
}

// ModuleAccess is what sub may do with m as its owner or a guest; "" is nothing. It leaves
// out that m may be open to everyone, which an invite must still be able to improve on.
func (s *Store) ModuleAccess(ctx context.Context, m model.Module, sub string) (model.Access, error) {
	if sub == "" {
		return "", nil
	}
	if m.OwnerSub == sub {
		return model.AccessOwner, nil
	}
	mem, err := getItem[model.Member](ctx, s, modulePK(m.ID), memberSK+sub)
	if errors.Is(err, ErrNotFound) {
		return "", nil
	}
	return mem.Access, err
}

// SharedModules returns the modules shared with sub, by name, each with sub's access.
func (s *Store) SharedModules(ctx context.Context, sub string) ([]model.Module, error) {
	ids, err := s.listSKs(ctx, memberPK(sub), moduleSK)
	if err != nil {
		return nil, err
	}
	mods := make([]model.Module, 0, len(ids))
	for _, id := range ids {
		m, err := s.GetModule(ctx, id)
		if errors.Is(err, ErrNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		if m.Access, err = s.ModuleAccess(ctx, m, sub); err != nil {
			return nil, err
		}
		if m.Access != "" {
			mods = append(mods, m)
		}
	}
	sort.SliceStable(mods, func(i, j int) bool { return mods[i].Name < mods[j].Name })
	return mods, nil
}

// Sharing returns a module's guests and its open invites, oldest first.
func (s *Store) Sharing(ctx context.Context, moduleID string, now time.Time) ([]model.Member, []model.Invite, error) {
	members, err := listItems[model.Member](ctx, s, modulePK(moduleID), memberSK)
	if err != nil {
		return nil, nil, err
	}
	invites, err := listItems[model.Invite](ctx, s, modulePK(moduleID), inviteSK)
	if err != nil {
		return nil, nil, err
	}
	invites = slices.DeleteFunc(invites, func(i model.Invite) bool { return !now.Before(i.ExpiresAt) })
	sort.Slice(members, func(i, j int) bool { return members[i].JoinedAt.Before(members[j].JoinedAt) })
	sort.Slice(invites, func(i, j int) bool { return invites[i].CreatedAt.Before(invites[j].CreatedAt) })
	return members, invites, nil
}

// CreateInvite stores an invite to a module, and the module's ownerName first unless it's "".
// ErrNotFound: the module is gone.
func (s *Store) CreateInvite(ctx context.Context, moduleID string, inv model.Invite, ownerName string) error {
	if ownerName != "" {
		if _, err := s.EditModule(ctx, moduleID, "", func(m *model.Module) error { m.OwnerName = ownerName; return nil }); err != nil {
			return err
		}
	}
	tx := []types.TransactWriteItem{s.exists(modulePK(moduleID), metaSK)}
	for _, k := range [][2]string{{invitePK(inv.ID), "INVITE"}, {modulePK(moduleID), inviteSK + inv.ID}} {
		it, err := item(k[0], k[1], inv)
		if err != nil {
			return err
		}
		it["ttl"] = &types.AttributeValueMemberN{Value: strconv.FormatInt(inv.ExpiresAt.Unix(), 10)}
		tx = append(tx, put(s.table, it))
	}
	return notFoundIfCanceled(s.transact(ctx, tx...))
}

// GetInvite returns an open invite, or ErrNotFound: used, cancelled, expired or never made.
func (s *Store) GetInvite(ctx context.Context, id string, now time.Time) (model.Invite, error) {
	inv, err := getItem[model.Invite](ctx, s, invitePK(id), "INVITE")
	if err == nil && !now.Before(inv.ExpiresAt) {
		return model.Invite{}, ErrNotFound
	}
	return inv, err
}

// CancelInvite removes a module's invite. ErrNotFound: it isn't there, or was used meanwhile.
func (s *Store) CancelInvite(ctx context.Context, moduleID, id string) error {
	// Only through the module, so an owner can't cancel another module's.
	if _, err := getItem[model.Invite](ctx, s, modulePK(moduleID), inviteSK+id); err != nil {
		return err
	}
	open := s.delTx(invitePK(id), "INVITE")
	open.Delete.ConditionExpression = aws.String("attribute_exists(pk)")
	return notFoundIfCanceled(s.transact(ctx, open, s.delTx(modulePK(moduleID), inviteSK+id)))
}

// AcceptInvite turns an invite into sub's place on the module, in one transaction: a
// second accept, or one that races a cancel or the module's deletion, is ErrNotFound.
func (s *Store) AcceptInvite(ctx context.Context, inv model.Invite, sub string, mem model.Member) error {
	member, err := item(modulePK(inv.ModuleID), memberSK+sub, mem)
	if err != nil {
		return err
	}
	used := s.delTx(invitePK(inv.ID), "INVITE")
	used.Delete.ConditionExpression = aws.String("attribute_exists(pk)")
	return notFoundIfCanceled(s.transact(ctx, used,
		s.delTx(modulePK(inv.ModuleID), inviteSK+inv.ID),
		s.exists(modulePK(inv.ModuleID), metaSK),
		put(s.table, member),
		put(s.table, key(memberPK(sub), moduleSK+inv.ModuleID))))
}

// RemoveMember ends sub's access to a module.
func (s *Store) RemoveMember(ctx context.Context, moduleID, sub string) error {
	return s.transact(ctx, s.delTx(modulePK(moduleID), memberSK+sub), s.delTx(memberPK(sub), moduleSK+moduleID))
}

// SetMemberAccess changes what a guest may do. ErrNotFound: they've left, or were removed.
func (s *Store) SetMemberAccess(ctx context.Context, moduleID, sub string, access model.Access) (model.Member, error) {
	var mem model.Member
	err := s.edit(ctx, key(modulePK(moduleID), memberSK+sub), func(b json.RawMessage) (json.RawMessage, error) {
		if err := json.Unmarshal(b, &mem); err != nil {
			return nil, err
		}
		mem.Access = access
		return json.Marshal(mem)
	})
	return mem, err
}

// MemberSub finds a guest by the id the owner sees, or ErrNotFound.
func (s *Store) MemberSub(ctx context.Context, moduleID, memberID string) (string, error) {
	subs, err := s.listSKs(ctx, modulePK(moduleID), memberSK)
	if err != nil {
		return "", err
	}
	for _, sub := range subs {
		mem, err := getItem[model.Member](ctx, s, modulePK(moduleID), memberSK+sub)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return "", err
		}
		if err == nil && mem.ID == memberID {
			return sub, nil
		}
	}
	return "", ErrNotFound
}

// DeleteSharing removes everyone's access to a module but its owner's, and its invites.
func (s *Store) DeleteSharing(ctx context.Context, moduleID string) error {
	_, err := s.CloseModule(ctx, moduleID)
	if errors.Is(err, ErrNotFound) { // its META is gone already; the list may still have it
		err = s.del(ctx, openPK, moduleSK+moduleID)
	}
	if err != nil {
		return err
	}
	// Invites first: once they're gone nobody new can join behind the sweep.
	for _, prefix := range []string{inviteSK, memberSK} {
		ids, err := s.listSKs(ctx, modulePK(moduleID), prefix)
		if err != nil {
			return err
		}
		for _, id := range ids {
			ptr, _ := sharingPointer(moduleID, prefix+id)
			if err := s.transact(ctx, s.delTx(modulePK(moduleID), prefix+id), s.delTx(ptr[0], ptr[1])); err != nil {
				return err
			}
		}
	}
	return nil
}

// CopyModule writes to, a copy of module from, for to.OwnerSub. Rooms and chapters are
// copied as stored JSON with their ids, so a field the model doesn't know is kept and
// exits still lead to the right rooms; only campaign_id and the picture keys change.
// copyImage(old, new) copies one picture.
//
// Everything is read before anything is written. to's OWNER# pointer goes first and its
// META last, so a half-made copy is never listed but PersonData finds it; the caller
// deletes it (DeleteModule). ErrNotFound: to.OwnerSub lost access meanwhile.
func (s *Store) CopyModule(ctx context.Context, from, to model.Module, copyImage func(ctx context.Context, old, new string) error) error {
	items, err := s.partition(ctx, modulePK(from.ID))
	if err != nil {
		return err
	}
	images := map[string]string{} // old key -> new
	var writes []func(context.Context) error
	for _, it := range items {
		if it.SK != settingsSK && !strings.HasPrefix(it.SK, skPrefix) && !strings.HasPrefix(it.SK, chapterSKPrefix) {
			continue // runs, guests, invites, META
		}
		payload, err := copyPayload(it.Payload, to.ID, images)
		if err != nil {
			return fmt.Errorf("copy %s: %w", it.SK, err)
		}
		// One partition takes about 1 MB of writes a second, and a module is one partition:
		// so gzipped, and trying again for longer than the client's three times.
		row := key(modulePK(to.ID), it.SK)
		if row["payload"], err = encodePayloadOver(payload, 1<<10); err != nil {
			return fmt.Errorf("copy %s: %w", it.SK, err)
		}
		writes = append(writes, func(ctx context.Context) error {
			_, err := s.db.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String(s.table), Item: row},
				func(o *dynamodb.Options) { o.RetryMaxAttempts = 10 })
			return err
		})
	}
	for old, new := range images {
		writes = append(writes, func(ctx context.Context) error { return copyImage(ctx, old, new) })
	}
	if _, err := s.db.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(s.table), Item: key(ownerPK(to.OwnerSub), moduleSK+to.ID)}); err != nil {
		return err
	}
	if err := together(ctx, 16, writes); err != nil {
		return err
	}
	meta, err := item(modulePK(to.ID), metaSK, to)
	if err != nil {
		return err
	}
	still := s.exists(modulePK(from.ID), metaSK)
	if from.Via == model.ViaOpen {
		still = s.exists(openPK, moduleSK+from.ID)
	} else if from.OwnerSub != to.OwnerSub {
		still = s.exists(modulePK(from.ID), memberSK+to.OwnerSub)
	}
	return notFoundIfCanceled(s.transact(ctx, put(s.table, meta), still))
}

// copyPayload is a stored room, chapter or settings as module to's, noting in images
// each picture it uses. Pictures are only where the API checks and serves a key: a
// room's or chapter's map_image, an image item, and a creature row (contentImageKey).
func copyPayload(b json.RawMessage, to string, images map[string]string) (map[string]any, error) {
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.UseNumber()
	var v map[string]any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	v["campaign_id"] = to
	move := func(holder any, field string) {
		h, _ := holder.(map[string]any)
		img, _ := h[field].(map[string]any)
		old, _ := img["key"].(string)
		// maps/<module or, in an old one, game id>/<the rest>
		parts := strings.SplitN(old, "/", 3)
		if len(parts) < 3 || parts[0] != "maps" {
			return
		}
		images[old] = "maps/" + to + "/" + parts[2]
		img["key"] = images[old]
	}
	move(v, "map_image")
	content, _ := v["content"].([]any)
	for _, c := range content {
		move(c, "image")
		if row, ok := c.(map[string]any); ok {
			move(row["monster"], "image")
		}
	}
	return v, nil
}

// together runs fns, at most n at once. After the first error it starts no more.
func together(ctx context.Context, n int, fns []func(context.Context) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	slots := make(chan struct{}, n)
	for _, f := range fns {
		slots <- struct{}{}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			if err := f(ctx); err != nil {
				cancel(err)
			}
		}()
	}
	wg.Wait()
	return context.Cause(ctx)
}
