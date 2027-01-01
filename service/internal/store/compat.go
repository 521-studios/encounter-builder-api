package store

// oxgu.1: the API's encounters, chapters and settings live in the module/run
// layout. Every read and write names a Scope: the module (authored content) and,
// for play state, the run. The route decides the scope:
//
//	/modules/{mid}        authored only
//	/runs/{rid}           the module's authored content merged with the run;
//	                      writes are progress only
//
// The CAMPAIGN# methods stay on Store for cmd/migrate and its -reverse rollback.

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"strings"

	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// Mode is which half of an encounter a scope reads and writes.
type Mode int

const (
	Authored Mode = iota // a module: authored only
	Progress             // a run: reads merged, writes progress only
)

// Scope is the module (and run) a request reads and writes.
type Scope struct {
	Module, Run string
	Mode        Mode
}

// Compat serves the API's scoped reads and writes.
type Compat struct{ *Store }

func NewCompat(db DynamoAPI, table string) *Compat { return &Compat{Store: New(db, table)} }

// ErrInUse refuses a delete that would orphan play history: a module that runs
// still point at, or a module encounter that another run has released.
type ErrInUse struct{ Runs []string }

func (e *ErrInUse) Error() string { return "in use by runs " + strings.Join(e.Runs, ", ") }

// Put writes an encounter as the scope allows. Authored: the module copy only.
// Progress: the run's progress only. Released stays one-way on the progress item
// (ErrReleased), and takes a copy of the authored part it was released with (y95w).
func (c *Compat) Put(ctx context.Context, sc Scope, enc model.Encounter) error {
	if sc.Mode == Authored {
		_, err := c.SaveEncounter(ctx, sc, enc, "")
		return err
	}
	a, p := model.SplitEncounter(enc)
	a.CampaignID, a.Rev = sc.Module, ""
	if p.Status != model.StatusReleased {
		return c.PutProgress(ctx, sc.Run, p)
	}
	p.ReleasedAs = &a
	err := c.PutProgress(ctx, sc.Run, p)
	if !errors.Is(err, ErrTooLarge) {
		return err
	}
	// ponytail: an encounter that fills an item leaves no room for its copy; it still
	// releases, but follows module edits. Give the copy its own item if that happens.
	p.ReleasedAs = nil
	if err := c.PutProgress(ctx, sc.Run, p); err != nil {
		return err // ErrReleased: a later save (the push receipt) can't drop a stored copy
	}
	slog.WarnContext(ctx, "released without a copy: too large", "run", sc.Run, "encounter", enc.ID)
	return nil
}

func merged(sc Scope, a model.Encounter, p model.Progress, ok bool) model.Encounter {
	if !ok {
		p = model.Progress{EncounterID: a.ID, Status: model.StatusPrepared}
	}
	return model.MergeEncounter(a, p)
}

// Get returns one encounter as the scope sees it, or ErrNotFound.
func (c *Compat) Get(ctx context.Context, sc Scope, id string) (model.Encounter, error) {
	a, err := c.GetModuleEncounter(ctx, sc.Module, id)
	if err != nil || sc.Mode == Authored {
		return a, err
	}
	p, err := c.GetProgress(ctx, sc.Run, id)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return model.Encounter{}, err
	}
	return merged(sc, a, p, err == nil), nil
}

// List returns every encounter in the scope's module, merged with its run.
func (c *Compat) List(ctx context.Context, sc Scope) ([]model.Encounter, error) {
	authored, err := c.ListModuleEncounters(ctx, sc.Module)
	if err != nil || sc.Mode == Authored {
		return authored, err
	}
	progress, err := c.ListProgress(ctx, sc.Run)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]model.Progress, len(progress))
	for _, p := range progress {
		byID[p.EncounterID] = p
	}
	for i, a := range authored {
		p, ok := byID[a.ID]
		authored[i] = merged(sc, a, p, ok)
	}
	return authored, nil
}

// Delete removes a module encounter and every run's progress for it (raol: other
// runs' PROGRESS# items no longer pile up as orphans). Refused with ErrInUse while
// any other run of the module has released it, so a receipt never loses its
// encounter: the delete is one transaction, each other run's progress deleted only
// if unreleased, so a release racing it can't slip between the check and the delete.
func (c *Compat) Delete(ctx context.Context, sc Scope, id string) error {
	runs, err := c.ListModuleRuns(ctx, sc.Module)
	if err != nil {
		return err
	}
	tx := []types.TransactWriteItem{{Delete: &types.Delete{TableName: aws.String(c.table), Key: key(modulePK(sc.Module), skPrefix+id)}}}
	if sc.Run != "" {
		tx = append(tx, types.TransactWriteItem{Delete: &types.Delete{TableName: aws.String(c.table), Key: key(runPK(sc.Run), progressSK+id)}})
	}
	var others []string
	for _, run := range runs {
		if run == sc.Run {
			continue
		}
		others = append(others, run)
		tx = append(tx, types.TransactWriteItem{Delete: &types.Delete{
			TableName:                aws.String(c.table),
			Key:                      key(runPK(run), progressSK+id),
			ConditionExpression:      aws.String("attribute_not_exists(#released)"),
			ExpressionAttributeNames: map[string]string{"#released": "released"},
		}})
	}
	err = c.transact(ctx, tx...)
	var tce *types.TransactionCanceledException
	if !errors.As(err, &tce) {
		return err
	}
	var released []string
	for i, r := range tce.CancellationReasons {
		if j := i - (len(tx) - len(others)); j >= 0 && aws.ToString(r.Code) == "ConditionalCheckFailed" {
			released = append(released, others[j])
		}
	}
	if len(released) == 0 {
		return err
	}
	return &ErrInUse{Runs: released}
}

// DeleteUnstarted is Delete by someone the module is shared with: refused with ErrInUse once
// one of the owner's runs has started the encounter, as its play state would go too. A change
// to a run's play state meanwhile fails the delete, and it looks again. A run made meanwhile
// isn't seen: one that also starts the encounter in that moment leaves a stray progress item.
func (c *Compat) DeleteUnstarted(ctx context.Context, moduleID, id string) error {
	var err error
	for range 3 {
		err = c.deleteUnstarted(ctx, moduleID, id)
		var tce *types.TransactionCanceledException
		if !errors.As(err, &tce) {
			return err
		}
	}
	return err
}

func (c *Compat) deleteUnstarted(ctx context.Context, moduleID, id string) error {
	runs, err := c.ListModuleRuns(ctx, moduleID)
	if err != nil {
		return err
	}
	tx := make([]types.TransactWriteItem, 0, len(runs)+1)
	var started []string
	for _, run := range runs {
		k := key(runPK(run), progressSK+id)
		out, err := c.db.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(c.table), Key: k, ConsistentRead: aws.Bool(true)})
		if err != nil {
			return err
		}
		del := &types.Delete{TableName: aws.String(c.table), Key: k, ConditionExpression: aws.String("attribute_not_exists(pk)")}
		if out.Item != nil {
			p, err := decodePayload[model.Progress](out.Item)
			if err != nil {
				return err
			}
			if p.Started() {
				started = append(started, run)
				continue
			}
			del.ConditionExpression = aws.String("payload = :was")
			del.ExpressionAttributeValues = map[string]types.AttributeValue{":was": out.Item["payload"]}
		}
		tx = append(tx, types.TransactWriteItem{Delete: del})
	}
	if len(started) > 0 {
		return &ErrInUse{Runs: started}
	}
	return c.transact(ctx, append(tx, c.delTx(modulePK(moduleID), skPrefix+id))...)
}

func (c *Compat) GetChapter(ctx context.Context, sc Scope, id string) (model.Chapter, error) {
	return c.GetModuleChapter(ctx, sc.Module, id)
}

// ListChapters returns the module's chapters sorted by (Order, Name), as Store does.
func (c *Compat) ListChapters(ctx context.Context, sc Scope) ([]model.Chapter, error) {
	chs, err := c.ListModuleChapters(ctx, sc.Module)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(chs, func(i, j int) bool {
		if chs[i].Order != chs[j].Order {
			return chs[i].Order < chs[j].Order
		}
		return chs[i].Name < chs[j].Name
	})
	return chs, nil
}

func (c *Compat) DeleteChapter(ctx context.Context, sc Scope, id string) error {
	return c.DeleteModuleChapter(ctx, sc.Module, id)
}

func (c *Compat) GetSettings(ctx context.Context, sc Scope) (model.CampaignSettings, error) {
	return c.GetModuleSettings(ctx, sc.Module)
}

// ListModules returns the modules ownerSub owns, by name.
func (c *Compat) ListModules(ctx context.Context, ownerSub string) ([]model.Module, error) {
	ids, err := c.listSKs(ctx, ownerPK(ownerSub), "MODULE#")
	if err != nil {
		return nil, err
	}
	mods := make([]model.Module, 0, len(ids))
	for _, id := range ids {
		m, err := c.GetModule(ctx, id)
		if errors.Is(err, ErrNotFound) {
			continue // a pointer whose module is gone
		} else if err != nil {
			return nil, err
		}
		mods = append(mods, m)
	}
	sort.SliceStable(mods, func(i, j int) bool { return mods[i].Name < mods[j].Name })
	return mods, nil
}

// DeleteModule removes a module's META, owner pointer, authored content, and the
// people it's shared with. Refused with ErrInUse while runs point at it: runs hold play history and are
// never cascade-deleted.
func (c *Compat) DeleteModule(ctx context.Context, m model.Module) error {
	runs, err := c.ListModuleRuns(ctx, m.ID)
	if err != nil {
		return err
	}
	if len(runs) > 0 {
		return &ErrInUse{Runs: runs}
	}
	for _, prefix := range []string{skPrefix, chapterSKPrefix} {
		ids, err := c.listSKs(ctx, modulePK(m.ID), prefix)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := c.del(ctx, modulePK(m.ID), prefix+id); err != nil {
				return err
			}
		}
	}
	for _, sk := range []string{settingsSK, metaSK} {
		if err := c.del(ctx, modulePK(m.ID), sk); err != nil {
			return err
		}
	}
	// After META, without which nobody can be invited or accept.
	if err := c.DeleteSharing(ctx, m.ID); err != nil {
		return err
	}
	return c.del(ctx, ownerPK(m.OwnerSub), "MODULE#"+m.ID)
}

// ListRuns returns the runs gmSub runs, by name.
func (c *Compat) ListRuns(ctx context.Context, gmSub string) ([]model.Run, error) {
	ids, err := c.listSKs(ctx, gmPK(gmSub), runSKPrefix)
	if err != nil {
		return nil, err
	}
	runs := make([]model.Run, 0, len(ids))
	for _, id := range ids {
		r, err := c.GetRun(ctx, id)
		if errors.Is(err, ErrNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		runs = append(runs, r)
	}
	sort.SliceStable(runs, func(i, j int) bool { return runs[i].Name < runs[j].Name })
	return runs, nil
}

// ListModuleRuns returns the ids of a module's runs.
func (c *Compat) ListModuleRuns(ctx context.Context, moduleID string) ([]string, error) {
	return c.listSKs(ctx, modulePK(moduleID), runSKPrefix)
}

// GameRuns returns the ids of the runs linked to a lets-roll game (the
// LRGAME#<gid>/RUN#<rid> pointers PutRun and UpdateRun keep).
func (c *Compat) GameRuns(ctx context.Context, gameID string) ([]string, error) {
	return c.listSKs(ctx, lrGamePK(gameID), runSKPrefix)
}

// listSKs returns, for each item in pk whose sk starts with prefix, the rest of its sk.
func (s *Store) listSKs(ctx context.Context, pk, prefix string) ([]string, error) {
	var out []string
	var start map[string]types.AttributeValue
	for {
		res, err := s.db.Query(ctx, &dynamodb.QueryInput{
			TableName:              aws.String(s.table),
			ConsistentRead:         aws.Bool(true), // deletes sweep by it: a row just written must be in it
			KeyConditionExpression: aws.String("pk = :pk AND begins_with(sk, :sk)"),
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":pk": &types.AttributeValueMemberS{Value: pk},
				":sk": &types.AttributeValueMemberS{Value: prefix},
			},
			ExclusiveStartKey: start,
		})
		if err != nil {
			return nil, err
		}
		for _, it := range res.Items {
			if sk, ok := it["sk"].(*types.AttributeValueMemberS); ok {
				out = append(out, strings.TrimPrefix(sk.Value, prefix))
			}
		}
		if len(res.LastEvaluatedKey) == 0 {
			return out, nil
		}
		start = res.LastEvaluatedKey
	}
}
