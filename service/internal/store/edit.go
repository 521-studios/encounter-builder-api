package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// ErrConflict is returned when an item kept changing while it was being edited.
var ErrConflict = errors.New("changed while saving")

const editTries = 3

// PayloadJSON is an item's payload as it is stored, unzipped.
func PayloadJSON(item map[string]types.AttributeValue) (json.RawMessage, error) {
	return decodePayload[json.RawMessage](item)
}

// EditModuleEncounter runs edit on a module encounter's stored JSON and saves the result
// only if no one has saved the encounter since it was read; else it reads and edits again.
// Unlike a Get and Put, it keeps fields that model.Encounter doesn't know.
func (s *Store) EditModuleEncounter(ctx context.Context, moduleID, id string, edit func(json.RawMessage) (json.RawMessage, error)) error {
	return s.edit(ctx, key(modulePK(moduleID), encounterSK(id)), edit)
}

// EditProgress changes a run's play state of one encounter, reading and editing again if
// someone saved in between, so edit's checks hold when it's written. An error from edit
// stops it. ErrNotFound: never played.
func (s *Store) EditProgress(ctx context.Context, runID, encounterID string, edit func(*model.Progress) error) error {
	return s.edit(ctx, key(runPK(runID), progressSK+encounterID), func(b json.RawMessage) (json.RawMessage, error) {
		var p model.Progress
		if err := json.Unmarshal(b, &p); err != nil {
			return nil, err
		}
		if err := edit(&p); err != nil {
			return nil, err
		}
		return json.Marshal(p)
	})
}

func (s *Store) edit(ctx context.Context, key map[string]types.AttributeValue, edit func(json.RawMessage) (json.RawMessage, error), with ...types.TransactWriteItem) error {
	err := ErrConflict
	for i := 0; i < editTries && errors.Is(err, ErrConflict); i++ {
		err = s.editOnce(ctx, key, edit, with...)
	}
	return err
}

// editOnce is one read, edit and save, with any other writes in the same transaction.
// ErrConflict says someone saved in between.
func (s *Store) editOnce(ctx context.Context, key map[string]types.AttributeValue, edit func(json.RawMessage) (json.RawMessage, error), with ...types.TransactWriteItem) error {
	out, err := s.db.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.table), Key: key, ConsistentRead: aws.Bool(true)})
	if err != nil {
		return err
	}
	if out.Item == nil {
		return ErrNotFound
	}
	b, err := PayloadJSON(out.Item)
	if err != nil {
		return err
	}
	if b, err = edit(b); err != nil {
		return err
	}
	was := out.Item["payload"]
	if out.Item["payload"], err = encodePayload(b); err != nil {
		return err
	}
	still, vals := aws.String("payload = :was"), map[string]types.AttributeValue{":was": was}
	if len(with) > 0 {
		row := put(s.table, out.Item)
		row.Put.ConditionExpression, row.Put.ExpressionAttributeValues = still, vals
		err = s.transact(ctx, append([]types.TransactWriteItem{row}, with...)...)
		var tce *types.TransactionCanceledException
		if errors.As(err, &tce) && slices.ContainsFunc(tce.CancellationReasons, func(r types.CancellationReason) bool {
			return aws.ToString(r.Code) == "ConditionalCheckFailed" || aws.ToString(r.Code) == "TransactionConflict"
		}) {
			return ErrConflict
		}
		return err
	}
	_, err = s.db.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(s.table), Item: out.Item, ConditionExpression: still, ExpressionAttributeValues: vals,
	})
	var changed *types.ConditionalCheckFailedException
	if errors.As(err, &changed) {
		return ErrConflict
	}
	return err
}
