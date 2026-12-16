package store

// oxgu.1 PR B: the /campaigns/{game_id} routes keep their shape, but their data
// lives in the module/run layout. Compat has the campaign-keyed methods the
// handlers call and resolves each game id through LRGAME#<id>/DEFAULT to a
// (module, run): authored content goes to the module, play state to the run's
// Progress, and reads merge them back. The CAMPAIGN# methods stay on Store for
// the migration (and its -reverse rollback).

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// Compat serves the campaign-keyed API from modules and runs.
type Compat struct {
	*Store
	// resolved caches game id → binding; DEFAULT is write-once, so it's never stale.
	// Concurrent map: cmd/local serves the same router under net/http, whose
	// requests run concurrently (Lambda serves one invocation at a time).
	resolved sync.Map
}

type binding struct{ module, run string }

func NewCompat(db DynamoAPI, table string) *Compat { return &Compat{Store: New(db, table)} }

// errNoRun: a write to a campaign that has no module/run yet. Ensure (run by the
// GM gate before every campaign route) prevents it.
var errNoRun = errors.New("store: campaign has no module/run yet")

func (c *Compat) resolve(ctx context.Context, gameID string) (binding, error) {
	if b, ok := c.resolved.Load(gameID); ok {
		return b.(binding), nil
	}
	runID, err := c.DefaultRun(ctx, gameID)
	if err != nil {
		return binding{}, err
	}
	run, err := c.GetRun(ctx, runID)
	if err != nil {
		return binding{}, err
	}
	b := binding{module: run.ModuleID, run: run.ID}
	c.resolved.Store(gameID, b)
	return b, nil
}

// Ensure gives a lets-roll game its module and run (owned and run by gmSub) the
// first time its GM opens it. Idempotent; concurrent first visits converge on
// the DerivedIDs.
func (c *Compat) Ensure(ctx context.Context, gameID, gmSub, name string) error {
	if _, err := c.resolve(ctx, gameID); !errors.Is(err, ErrNotFound) {
		return err
	}
	moduleID, runID := DerivedIDs(gameID)
	now := time.Now().UTC()
	if err := c.PutModule(ctx, model.Module{ID: moduleID, OwnerSub: gmSub, Name: name, CreatedAt: now, UpdatedAt: now}); err != nil {
		return err
	}
	// party_id = game id until party-treasure re-keys (oxgu.3 / 32oq.1).
	if err := c.PutRun(ctx, model.Run{ID: runID, ModuleID: moduleID, GMSub: gmSub, Name: name,
		LetsRollGameID: gameID, PartyID: gameID, CreatedAt: now, UpdatedAt: now}); err != nil {
		return err
	}
	if _, err := c.SetDefaultRun(ctx, gameID, runID); err != nil {
		return err
	}
	_, err := c.resolve(ctx, gameID)
	return err
}

// Put writes an encounter's authored part to the module and its play state to
// the run, in one transaction. Released stays one-way (ErrReleased), as for Store.Put.
func (c *Compat) Put(ctx context.Context, enc model.Encounter) error {
	b, err := c.resolve(ctx, enc.CampaignID)
	if errors.Is(err, ErrNotFound) {
		return errNoRun
	} else if err != nil {
		return err
	}
	a, p := model.SplitEncounter(enc)
	a.CampaignID = b.module
	authored, err := item(modulePK(b.module), skPrefix+enc.ID, a)
	if err != nil {
		return err
	}
	prog, err := item(runPK(b.run), progressSK+enc.ID, p)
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

func (c *Compat) merged(gameID string, a model.Encounter, p model.Progress, ok bool) model.Encounter {
	if !ok {
		p = model.Progress{EncounterID: a.ID, Status: model.StatusPrepared}
	}
	e := model.MergeEncounter(a, p)
	e.CampaignID = gameID
	return e
}

// Get returns one encounter, or ErrNotFound.
func (c *Compat) Get(ctx context.Context, gameID, id string) (model.Encounter, error) {
	b, err := c.resolve(ctx, gameID)
	if err != nil {
		return model.Encounter{}, err
	}
	a, err := c.GetModuleEncounter(ctx, b.module, id)
	if err != nil {
		return model.Encounter{}, err
	}
	p, err := c.GetProgress(ctx, b.run, id)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return model.Encounter{}, err
	}
	return c.merged(gameID, a, p, err == nil), nil
}

// List returns every encounter in the game's module, merged with its run.
func (c *Compat) List(ctx context.Context, gameID string) ([]model.Encounter, error) {
	b, err := c.resolve(ctx, gameID)
	if errors.Is(err, ErrNotFound) {
		return []model.Encounter{}, nil
	} else if err != nil {
		return nil, err
	}
	authored, err := c.ListModuleEncounters(ctx, b.module)
	if err != nil {
		return nil, err
	}
	progress, err := c.ListProgress(ctx, b.run)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]model.Progress, len(progress))
	for _, p := range progress {
		byID[p.EncounterID] = p
	}
	out := make([]model.Encounter, len(authored))
	for i, a := range authored {
		p, ok := byID[a.ID]
		out[i] = c.merged(gameID, a, p, ok)
	}
	return out, nil
}

// Delete removes an encounter and its play state (idempotent).
func (c *Compat) Delete(ctx context.Context, gameID, id string) error {
	b, err := c.resolve(ctx, gameID)
	if errors.Is(err, ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	if err := c.DeleteModuleEncounter(ctx, b.module, id); err != nil {
		return err
	}
	return c.DeleteProgress(ctx, b.run, id)
}

func (c *Compat) PutChapter(ctx context.Context, ch model.Chapter) error {
	b, err := c.resolve(ctx, ch.CampaignID)
	if errors.Is(err, ErrNotFound) {
		return errNoRun
	} else if err != nil {
		return err
	}
	ch.CampaignID = b.module
	return c.PutModuleChapter(ctx, b.module, ch)
}

func (c *Compat) GetChapter(ctx context.Context, gameID, id string) (model.Chapter, error) {
	b, err := c.resolve(ctx, gameID)
	if err != nil {
		return model.Chapter{}, err
	}
	ch, err := c.GetModuleChapter(ctx, b.module, id)
	ch.CampaignID = gameID
	return ch, err
}

// ListChapters returns the module's chapters sorted by (Order, Name), as Store does.
func (c *Compat) ListChapters(ctx context.Context, gameID string) ([]model.Chapter, error) {
	b, err := c.resolve(ctx, gameID)
	if errors.Is(err, ErrNotFound) {
		return []model.Chapter{}, nil
	} else if err != nil {
		return nil, err
	}
	chs, err := c.ListModuleChapters(ctx, b.module)
	if err != nil {
		return nil, err
	}
	for i := range chs {
		chs[i].CampaignID = gameID
	}
	sort.SliceStable(chs, func(i, j int) bool {
		if chs[i].Order != chs[j].Order {
			return chs[i].Order < chs[j].Order
		}
		return chs[i].Name < chs[j].Name
	})
	return chs, nil
}

func (c *Compat) DeleteChapter(ctx context.Context, gameID, id string) error {
	b, err := c.resolve(ctx, gameID)
	if errors.Is(err, ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	return c.DeleteModuleChapter(ctx, b.module, id)
}

func (c *Compat) GetSettings(ctx context.Context, gameID string) (model.CampaignSettings, error) {
	b, err := c.resolve(ctx, gameID)
	if err != nil {
		return model.CampaignSettings{}, err
	}
	cs, err := c.GetModuleSettings(ctx, b.module)
	cs.CampaignID = gameID
	return cs, err
}

func (c *Compat) PutSettings(ctx context.Context, cs model.CampaignSettings) error {
	b, err := c.resolve(ctx, cs.CampaignID)
	if errors.Is(err, ErrNotFound) {
		return errNoRun
	} else if err != nil {
		return err
	}
	cs.CampaignID = b.module
	return c.PutModuleSettings(ctx, b.module, cs)
}
