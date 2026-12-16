package store

// oxgu.1: the API's encounters, chapters and settings live in the module/run
// layout. Every read and write names a Scope: the module (authored content) and,
// for play state, the run. The route decides the scope:
//
//	/campaigns/{game_id}  both halves; the game resolves through LRGAME#/DEFAULT
//	/modules/{mid}        authored only
//	/runs/{rid}           the module's authored content merged with the run;
//	                      writes are progress only
//
// The CAMPAIGN# methods stay on Store for cmd/migrate and its -reverse rollback.

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// Mode is which half of an encounter a scope reads and writes.
type Mode int

const (
	Both     Mode = iota // compat: authored + progress, split on write and merged on read
	Authored             // a module: authored only
	Progress             // a run: reads merged, writes progress only
)

// Scope is the module (and run) a request reads and writes.
type Scope struct {
	Module, Run string
	Mode        Mode
}

// Compat serves the API's scoped reads and writes.
type Compat struct {
	*Store
	// resolved caches game id → Scope; DEFAULT is write-once, so it's never stale.
	// Concurrent map: cmd/local serves the same router under net/http, whose
	// requests run concurrently (Lambda serves one invocation at a time).
	resolved sync.Map
}

func NewCompat(db DynamoAPI, table string) *Compat { return &Compat{Store: New(db, table)} }

// ErrInUse refuses a delete that would orphan play history: a module that runs
// still point at, or a module encounter that another run has released.
type ErrInUse struct{ Runs []string }

func (e *ErrInUse) Error() string { return "in use by runs " + strings.Join(e.Runs, ", ") }

// GameScope resolves a lets-roll game to its default run (and that run's module),
// or ErrNotFound when the game has none yet.
func (c *Compat) GameScope(ctx context.Context, gameID string) (Scope, error) {
	if sc, ok := c.resolved.Load(gameID); ok {
		return sc.(Scope), nil
	}
	runID, err := c.DefaultRun(ctx, gameID)
	if err != nil {
		return Scope{}, err
	}
	run, err := c.GetRun(ctx, runID)
	if err != nil {
		return Scope{}, err
	}
	sc := Scope{Module: run.ModuleID, Run: run.ID, Mode: Both}
	c.resolved.Store(gameID, sc)
	return sc, nil
}

// Ensure gives a lets-roll game its module and run (owned and run by gmSub) the
// first time its GM opens it, and returns its scope. Idempotent; concurrent first
// visits converge on the DerivedIDs, and an existing DEFAULT always wins.
func (c *Compat) Ensure(ctx context.Context, gameID, gmSub, name string) (Scope, error) {
	if sc, err := c.GameScope(ctx, gameID); !errors.Is(err, ErrNotFound) {
		return sc, err
	}
	moduleID, runID := DerivedIDs(gameID)
	now := time.Now().UTC()
	if err := c.PutModule(ctx, model.Module{ID: moduleID, OwnerSub: gmSub, Name: name, CreatedAt: now, UpdatedAt: now}); err != nil {
		return Scope{}, err
	}
	// party_id = game id until party-treasure re-keys (oxgu.3 / 32oq.1).
	if err := c.PutRun(ctx, model.Run{ID: runID, ModuleID: moduleID, GMSub: gmSub, Name: name,
		LetsRollGameID: gameID, PartyID: gameID, CreatedAt: now, UpdatedAt: now}); err != nil {
		return Scope{}, err
	}
	if _, err := c.SetDefaultRun(ctx, gameID, runID); err != nil {
		return Scope{}, err
	}
	return c.GameScope(ctx, gameID)
}

// Put writes an encounter as the scope allows. Both: the authored part and the
// progress in one transaction. Authored: the module copy only. Progress: the run's
// progress only. Released stays one-way on the progress item (ErrReleased).
func (c *Compat) Put(ctx context.Context, sc Scope, enc model.Encounter) error {
	a, p := model.SplitEncounter(enc)
	a.CampaignID = sc.Module
	switch sc.Mode {
	case Authored:
		return c.PutModuleEncounter(ctx, sc.Module, a)
	case Progress:
		return c.PutProgress(ctx, sc.Run, p)
	}
	authored, err := item(modulePK(sc.Module), skPrefix+enc.ID, a)
	if err != nil {
		return err
	}
	prog, err := item(runPK(sc.Run), progressSK+enc.ID, p)
	if err != nil {
		return err
	}
	pp := &types.Put{TableName: aws.String(c.table), Item: prog}
	if p.Status == model.StatusReleased {
		prog["released"] = &types.AttributeValueMemberBOOL{Value: true}
	} else {
		pp.ConditionExpression = aws.String("attribute_not_exists(#released)")
		pp.ExpressionAttributeNames = map[string]string{"#released": "released"}
	}
	err = c.transact(ctx, put(c.table, authored), types.TransactWriteItem{Put: pp})
	var tce *types.TransactionCanceledException
	if errors.As(err, &tce) {
		for _, r := range tce.CancellationReasons {
			if aws.ToString(r.Code) == "ConditionalCheckFailed" {
				return ErrReleased
			}
		}
	}
	return err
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

// Delete removes a module encounter (and, with a run in scope, that run's progress
// for it). Refused with ErrInUse while any other run of the module has released it,
// so a receipt never loses its encounter: the delete is one transaction with a
// condition check on every other run's progress, so a release racing it can't slip
// between the check and the delete.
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
		tx = append(tx, types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{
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

func (c *Compat) PutChapter(ctx context.Context, sc Scope, ch model.Chapter) error {
	ch.CampaignID = sc.Module
	return c.PutModuleChapter(ctx, sc.Module, ch)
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

func (c *Compat) PutSettings(ctx context.Context, sc Scope, cs model.CampaignSettings) error {
	cs.CampaignID = sc.Module
	return c.PutModuleSettings(ctx, sc.Module, cs)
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

// DeleteModule removes a module's META, owner pointer and authored content.
// Refused with ErrInUse while runs point at it: runs hold play history and are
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

// listSKs returns, for each item in pk whose sk starts with prefix, the rest of its sk.
func (s *Store) listSKs(ctx context.Context, pk, prefix string) ([]string, error) {
	var out []string
	var start map[string]types.AttributeValue
	for {
		res, err := s.db.Query(ctx, &dynamodb.QueryInput{
			TableName:              aws.String(s.table),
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
