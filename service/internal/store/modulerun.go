package store

// oxgu.1: module/run persistence (docs/plans/oxgu1-module-run-split.md). Same table:
//
//	MODULE#<id>  META | ENCOUNTER#<eid> | CHAPTER#<cid> | SETTINGS
//	RUN#<id>     META | PROGRESS#<eid>
//	OWNER#<sub>  MODULE#<id>       (pointer)
//	GM#<sub>     RUN#<id>          (pointer)
//	LRGAME#<gid> RUN#<id> | DEFAULT (pointers; DEFAULT holds the compat run)
//	(sharing: see share.go)

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

const (
	metaSK      = "META"
	progressSK  = "PROGRESS#"
	defaultSK   = "DEFAULT"
	runSKPrefix = "RUN#"
)

func modulePK(id string) string   { return "MODULE#" + id }
func runPK(id string) string      { return "RUN#" + id }
func ownerPK(sub string) string   { return "OWNER#" + sub }
func gmPK(sub string) string      { return "GM#" + sub }
func lrGamePK(game string) string { return "LRGAME#" + game }

// txWriter is the transactional write the module/run methods need. The real
// *dynamodb.Client has it; it isn't on DynamoAPI so older fakes needn't grow it.
type txWriter interface {
	TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error)
}

func key(pk, sk string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{
		"pk": &types.AttributeValueMemberS{Value: pk},
		"sk": &types.AttributeValueMemberS{Value: sk},
	}
}

// item is key(pk, sk) plus v as the payload attribute.
func item(pk, sk string, v any) (map[string]types.AttributeValue, error) {
	payload, err := encodePayload(v)
	if err != nil {
		return nil, err
	}
	it := key(pk, sk)
	it["payload"] = payload
	return it, nil
}

func getItem[T any](ctx context.Context, s *Store, pk, sk string) (T, error) {
	var zero T
	out, err := s.db.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: aws.String(s.table), Key: key(pk, sk),
		ConsistentRead: aws.Bool(true), // so taking someone's access away works at once (65f2k)
	})
	if err != nil {
		return zero, err
	}
	if out.Item == nil {
		return zero, ErrNotFound
	}
	return decodePayload[T](out.Item)
}

func listItems[T any](ctx context.Context, s *Store, pk, skPrefix string) ([]T, error) {
	res := make([]T, 0)
	var start map[string]types.AttributeValue
	for {
		out, err := s.db.Query(ctx, &dynamodb.QueryInput{
			TableName:              aws.String(s.table),
			ConsistentRead:         aws.Bool(true),
			KeyConditionExpression: aws.String("pk = :pk AND begins_with(sk, :sk)"),
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":pk": &types.AttributeValueMemberS{Value: pk},
				":sk": &types.AttributeValueMemberS{Value: skPrefix},
			},
			ExclusiveStartKey: start,
		})
		if err != nil {
			return nil, err
		}
		for _, it := range out.Items {
			v, err := decodePayload[T](it)
			if err != nil {
				return nil, err
			}
			res = append(res, v)
		}
		if len(out.LastEvaluatedKey) == 0 {
			return res, nil
		}
		start = out.LastEvaluatedKey
	}
}

func (s *Store) transact(ctx context.Context, items ...types.TransactWriteItem) error {
	tx, ok := s.db.(txWriter)
	if !ok {
		return errors.New("store: DynamoDB client has no TransactWriteItems")
	}
	_, err := tx.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: items})
	return err
}

func put(table string, it map[string]types.AttributeValue) types.TransactWriteItem {
	return types.TransactWriteItem{Put: &types.Put{TableName: aws.String(table), Item: it}}
}

// PutModule writes a module's META and its owner pointer together.
func (s *Store) PutModule(ctx context.Context, m model.Module) error {
	m.Access = ""
	meta, err := item(modulePK(m.ID), metaSK, m)
	if err != nil {
		return err
	}
	ptr := key(ownerPK(m.OwnerSub), "MODULE#"+m.ID)
	return s.transact(ctx, put(s.table, meta), put(s.table, ptr))
}

// GetModule returns a module's META, or ErrNotFound.
func (s *Store) GetModule(ctx context.Context, id string) (model.Module, error) {
	return getItem[model.Module](ctx, s, modulePK(id), metaSK)
}

// PutRun writes a run's META with its GM and module pointers and, when linked, its
// lets-roll game pointer, in one transaction. Idempotent: a rewrite of the same run
// re-puts the same pointers.
func (s *Store) PutRun(ctx context.Context, r model.Run) error {
	items, err := s.runItems(r)
	if err != nil {
		return err
	}
	return s.transact(ctx, items...)
}

func (s *Store) runItems(r model.Run) ([]types.TransactWriteItem, error) {
	meta, err := item(runPK(r.ID), metaSK, r)
	if err != nil {
		return nil, err
	}
	items := []types.TransactWriteItem{put(s.table, meta), put(s.table, key(gmPK(r.GMSub), runSKPrefix+r.ID)),
		put(s.table, key(modulePK(r.ModuleID), runSKPrefix+r.ID))} // the module's runs (ListModuleRuns)
	if r.LetsRollGameID != "" {
		items = append(items, put(s.table, key(lrGamePK(r.LetsRollGameID), runSKPrefix+r.ID)))
	}
	return items, nil
}

// CreateRun writes a new run only if its module still exists, in the same
// transaction, so a racing module delete refuses the create rather than leaving
// an orphan run (ErrNotFound).
func (s *Store) CreateRun(ctx context.Context, r model.Run) error {
	items, err := s.runItems(r)
	if err != nil {
		return err
	}
	items = append(items, types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{
		TableName:           aws.String(s.table),
		Key:                 key(modulePK(r.ModuleID), metaSK),
		ConditionExpression: aws.String("attribute_exists(pk)"),
	}})
	err = s.transact(ctx, items...)
	var tce *types.TransactionCanceledException
	if errors.As(err, &tce) {
		return ErrNotFound
	}
	return err
}

// UpdateRun rewrites a run; when its lets-roll link changed, the old game's
// pointer goes in the same transaction.
func (s *Store) UpdateRun(ctx context.Context, old, r model.Run) error {
	items, err := s.runItems(r)
	if err != nil {
		return err
	}
	if old.LetsRollGameID != "" && old.LetsRollGameID != r.LetsRollGameID {
		items = append(items, types.TransactWriteItem{Delete: &types.Delete{
			TableName: aws.String(s.table), Key: key(lrGamePK(old.LetsRollGameID), runSKPrefix+r.ID)}})
	}
	return s.transact(ctx, items...)
}

// DeleteRun removes a run. Its META and its module's and lets-roll game's pointers
// go in one transaction, so it vanishes at once and can't release again with its
// receipts gone; then its play state (PROGRESS#, release receipts included) is
// swept. The GM's pointer goes last: if the sweep dies midway no route reaches what
// is left, but PersonData still finds it (t72cl). Loot already released stays in
// party-treasure, and encounters already pushed stay in lets-roll.
func (s *Store) DeleteRun(ctx context.Context, r model.Run) error {
	del := func(pk, sk string) types.TransactWriteItem {
		return types.TransactWriteItem{Delete: &types.Delete{TableName: aws.String(s.table), Key: key(pk, sk)}}
	}
	tx := []types.TransactWriteItem{del(runPK(r.ID), metaSK), del(modulePK(r.ModuleID), runSKPrefix+r.ID)}
	if r.LetsRollGameID != "" {
		tx = append(tx, del(lrGamePK(r.LetsRollGameID), runSKPrefix+r.ID))
	}
	if err := s.transact(ctx, tx...); err != nil {
		return err
	}
	ids, err := s.listSKs(ctx, runPK(r.ID), progressSK)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.del(ctx, runPK(r.ID), progressSK+id); err != nil {
			return err
		}
	}
	return s.del(ctx, gmPK(r.GMSub), runSKPrefix+r.ID)
}

// GetRun returns a run's META, or ErrNotFound.
func (s *Store) GetRun(ctx context.Context, id string) (model.Run, error) {
	return getItem[model.Run](ctx, s, runPK(id), metaSK)
}

type defaultRun struct {
	RunID string `json:"run_id"`
}

// SetDefaultRun points a lets-roll game's compat routes at runID, only if the game
// has no default yet. It returns the default in force afterwards.
func (s *Store) SetDefaultRun(ctx context.Context, gameID, runID string) (string, error) {
	it, err := item(lrGamePK(gameID), defaultSK, defaultRun{RunID: runID})
	if err != nil {
		return "", err
	}
	_, err = s.db.PutItem(ctx, &dynamodb.PutItemInput{
		TableName:           aws.String(s.table),
		Item:                it,
		ConditionExpression: aws.String("attribute_not_exists(pk)"),
	})
	var ccf *types.ConditionalCheckFailedException
	if errors.As(err, &ccf) {
		return s.DefaultRun(ctx, gameID)
	}
	if err != nil {
		return "", err
	}
	return runID, nil
}

// DefaultRun returns the run a lets-roll game's compat routes resolve to, or ErrNotFound.
func (s *Store) DefaultRun(ctx context.Context, gameID string) (string, error) {
	d, err := getItem[defaultRun](ctx, s, lrGamePK(gameID), defaultSK)
	return d.RunID, err
}

// PutModuleEncounter writes a module's authored encounter (play state belongs on
// the run's Progress).
func (s *Store) PutModuleEncounter(ctx context.Context, moduleID string, e model.Encounter) error {
	return s.putPayload(ctx, key(modulePK(moduleID), skPrefix+e.ID), e)
}

func (s *Store) GetModuleEncounter(ctx context.Context, moduleID, id string) (model.Encounter, error) {
	return getItem[model.Encounter](ctx, s, modulePK(moduleID), skPrefix+id)
}

func (s *Store) ListModuleEncounters(ctx context.Context, moduleID string) ([]model.Encounter, error) {
	return listItems[model.Encounter](ctx, s, modulePK(moduleID), skPrefix)
}

func (s *Store) PutModuleChapter(ctx context.Context, moduleID string, ch model.Chapter) error {
	return s.putPayload(ctx, key(modulePK(moduleID), chapterSKPrefix+ch.ID), ch)
}

func (s *Store) ListModuleChapters(ctx context.Context, moduleID string) ([]model.Chapter, error) {
	return listItems[model.Chapter](ctx, s, modulePK(moduleID), chapterSKPrefix)
}

func (s *Store) PutModuleSettings(ctx context.Context, moduleID string, cs model.CampaignSettings) error {
	return s.putPayload(ctx, key(modulePK(moduleID), settingsSK), cs)
}

func (s *Store) GetModuleSettings(ctx context.Context, moduleID string) (model.CampaignSettings, error) {
	return getItem[model.CampaignSettings](ctx, s, modulePK(moduleID), settingsSK)
}

// PutProgress writes one encounter's play state in a run. Released is one-way, as
// for Put: a released progress item carries `released`, and any other write is
// conditional on its absence (ErrReleased). One stored with its copy (ReleasedAs)
// carries `released_as`, and a write without a copy is conditional on its absence.
func (s *Store) PutProgress(ctx context.Context, runID string, p model.Progress) error {
	it, err := item(runPK(runID), progressSK+p.EncounterID, p)
	if err != nil {
		return err
	}
	in := &dynamodb.PutItemInput{TableName: aws.String(s.table), Item: it}
	unless := "released"
	if p.Status == model.StatusReleased {
		in.Item["released"] = &types.AttributeValueMemberBOOL{Value: true}
		unless = "released_as"
	}
	if p.ReleasedAs != nil {
		in.Item["released_as"] = &types.AttributeValueMemberBOOL{Value: true}
	} else {
		in.ConditionExpression = aws.String("attribute_not_exists(#unless)")
		in.ExpressionAttributeNames = map[string]string{"#unless": unless}
	}
	_, err = s.db.PutItem(ctx, in)
	var ccf *types.ConditionalCheckFailedException
	if errors.As(err, &ccf) {
		return ErrReleased
	}
	return err
}

func (s *Store) GetProgress(ctx context.Context, runID, encounterID string) (model.Progress, error) {
	return getItem[model.Progress](ctx, s, runPK(runID), progressSK+encounterID)
}

func (s *Store) ListProgress(ctx context.Context, runID string) ([]model.Progress, error) {
	return listItems[model.Progress](ctx, s, runPK(runID), progressSK)
}

func (s *Store) del(ctx context.Context, pk, sk string) error {
	_, err := s.db.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String(s.table), Key: key(pk, sk)})
	return err
}

func (s *Store) GetModuleChapter(ctx context.Context, moduleID, id string) (model.Chapter, error) {
	return getItem[model.Chapter](ctx, s, modulePK(moduleID), chapterSKPrefix+id)
}

func (s *Store) DeleteModuleChapter(ctx context.Context, moduleID, id string) error {
	return s.del(ctx, modulePK(moduleID), chapterSKPrefix+id)
}

func (s *Store) DeleteModuleEncounter(ctx context.Context, moduleID, id string) error {
	return s.del(ctx, modulePK(moduleID), skPrefix+id)
}

func (s *Store) DeleteProgress(ctx context.Context, runID, encounterID string) error {
	return s.del(ctx, runPK(runID), progressSK+encounterID)
}

// DerivedIDs is the module and run a lets-roll game's campaign maps to when the
// migration or a first compat visit creates them. Deterministic, so both (and a
// rerun, or a run that died between writes) land on the same partitions.
func DerivedIDs(gameID string) (moduleID, runID string) {
	h := func(kind string) string {
		sum := sha256.Sum256([]byte("eb-" + kind + ":" + gameID))
		return hex.EncodeToString(sum[:16])
	}
	return h("module"), h("run")
}
