// Package store persists Encounter aggregates in a DynamoDB single table,
// keyed pk=CAMPAIGN#<game_id> / sk=ENCOUNTER#<id>. The whole aggregate is a
// JSON payload on the item — the service stores and passes contentRefs, it
// doesn't index into them. A payload too big for DynamoDB's 400 KB item limit is
// stored gzipped, as a binary attribute (hm8b).
package store

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"

	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// ErrNotFound is returned when an encounter doesn't exist.
var ErrNotFound = errors.New("encounter not found")

// ErrReleased is returned when a write would replace a released encounter with a
// non-released copy (554x): e.g. an autosave that loaded the row just before a
// concurrent /release committed.
var ErrReleased = errors.New("encounter is released")

// ErrTooLarge is returned for a payload over maxPayload even when gzipped.
var ErrTooLarge = errors.New("too large to save")

// maxPayload is DynamoDB's 400 KB item limit less room for the item's other attributes.
const maxPayload = 399 << 10

// maxDecoded bounds what a gzipped payload may expand to on read; a request body is at
// most 1 MiB, so nothing the API saved comes near it.
const maxDecoded = 16 << 20

// encodePayload is v's JSON as a payload attribute: plain when it fits, else gzipped.
func encodePayload(v any) (types.AttributeValue, error) { return encodePayloadOver(v, maxPayload) }

// encodePayloadOver gzips JSON of more than plain bytes.
func encodePayloadOver(v any, plain int) (types.AttributeValue, error) {
	b, err := marshal(v)
	if err != nil {
		return nil, err
	}
	if len(b) <= plain {
		return &types.AttributeValueMemberS{Value: string(b)}, nil
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		return nil, fmt.Errorf("store: gzip payload: %w", err)
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("store: gzip payload: %w", err)
	}
	if buf.Len() > maxPayload {
		return nil, ErrTooLarge
	}
	return &types.AttributeValueMemberB{Value: buf.Bytes()}, nil
}

// DynamoAPI is the subset of the DynamoDB client the store uses, so tests can
// inject a fake.
type DynamoAPI interface {
	PutItem(context.Context, *dynamodb.PutItemInput, ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error)
	GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	Query(context.Context, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error)
	DeleteItem(context.Context, *dynamodb.DeleteItemInput, ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error)
}

// Store is the encounter persistence layer.
type Store struct {
	db    DynamoAPI
	table string
}

// New wraps a DynamoDB API. The real *dynamodb.Client satisfies DynamoAPI.
func New(db DynamoAPI, table string) *Store {
	return &Store{db: db, table: table}
}

const skPrefix = "ENCOUNTER#"
const chapterSKPrefix = "CHAPTER#"
const settingsSK = "SETTINGS" // singleton per campaign; not a prefixed range

func campaignPK(campaignID string) string { return "CAMPAIGN#" + campaignID }
func encounterSK(id string) string        { return skPrefix + id }
func chapterSK(id string) string          { return chapterSKPrefix + id }

func (s *Store) key(campaignID, id string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{
		"pk": &types.AttributeValueMemberS{Value: campaignPK(campaignID)},
		"sk": &types.AttributeValueMemberS{Value: encounterSK(id)},
	}
}

func (s *Store) chapterKey(campaignID, id string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{
		"pk": &types.AttributeValueMemberS{Value: campaignPK(campaignID)},
		"sk": &types.AttributeValueMemberS{Value: chapterSK(id)},
	}
}

// putPayload writes v as the item's payload attribute.
// Shared by every aggregate on this table (encounters, chapters) — they differ
// only in their key, not in how the body is stored.
func (s *Store) putPayload(ctx context.Context, key map[string]types.AttributeValue, v any) error {
	payload, err := encodePayload(v)
	if err != nil {
		return err
	}
	key["payload"] = payload
	_, err = s.db.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(s.table),
		Item:      key,
	})
	return err
}

// decodePayload unmarshals an item's payload attribute into T.
func decodePayload[T any](item map[string]types.AttributeValue) (T, error) {
	var v T
	var b []byte
	switch payload := item["payload"].(type) {
	case *types.AttributeValueMemberS:
		b = []byte(payload.Value)
	case *types.AttributeValueMemberB:
		zr, err := gzip.NewReader(bytes.NewReader(payload.Value))
		if err != nil {
			return v, fmt.Errorf("store: gunzip payload: %w", err)
		}
		// Cut off at maxDecoded, the JSON no longer parses.
		if b, err = io.ReadAll(io.LimitReader(zr, maxDecoded)); err != nil {
			return v, fmt.Errorf("store: gunzip payload: %w", err)
		}
	default:
		return v, fmt.Errorf("store: item missing payload attribute")
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return v, fmt.Errorf("store: unmarshal payload: %w", err)
	}
	if r, ok := any(&v).(interface{ SetRev(string) }); ok {
		r.SetRev(revOf(b))
	}
	return v, nil
}

// Put creates or replaces an encounter. Released is one-way: a released item
// carries a top-level `released` attribute, and any non-released write is
// conditional on its absence, so a stale load-modify-Put can't un-release it
// (ErrReleased). Items released before this attribute existed aren't guarded,
// but they fail every handler's load-time status check, and the race only
// opens for a release that commits after deploy, which sets the attribute.
func (s *Store) Put(ctx context.Context, enc model.Encounter) error {
	payload, err := encodePayload(enc)
	if err != nil {
		return err
	}
	in := &dynamodb.PutItemInput{TableName: aws.String(s.table), Item: s.key(enc.CampaignID, enc.ID)}
	in.Item["payload"] = payload
	if enc.Status == model.StatusReleased {
		in.Item["released"] = &types.AttributeValueMemberBOOL{Value: true}
	} else {
		in.ConditionExpression = aws.String("attribute_not_exists(#released)")
		in.ExpressionAttributeNames = map[string]string{"#released": "released"} // reserved-word safe
	}
	_, err = s.db.PutItem(ctx, in)
	var ccf *types.ConditionalCheckFailedException
	if errors.As(err, &ccf) {
		return ErrReleased
	}
	return err
}

// Get returns one encounter, or ErrNotFound.
func (s *Store) Get(ctx context.Context, campaignID, id string) (model.Encounter, error) {
	out, err := s.db.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: aws.String(s.table),
		Key:       s.key(campaignID, id),
	})
	if err != nil {
		return model.Encounter{}, err
	}
	if out.Item == nil {
		return model.Encounter{}, ErrNotFound
	}
	return decode(out.Item)
}

// List returns all encounters for a campaign, following DynamoDB pagination —
// a single Query returns at most 1MB, so a campaign with many encounters spans
// pages. Looping on LastEvaluatedKey is required to avoid silently truncating.
func (s *Store) List(ctx context.Context, campaignID string) ([]model.Encounter, error) {
	encounters := make([]model.Encounter, 0) // non-nil so an empty campaign encodes as [] not null
	var startKey map[string]types.AttributeValue
	for {
		out, err := s.db.Query(ctx, &dynamodb.QueryInput{
			TableName:              aws.String(s.table),
			KeyConditionExpression: aws.String("pk = :pk AND begins_with(sk, :sk)"),
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":pk": &types.AttributeValueMemberS{Value: campaignPK(campaignID)},
				":sk": &types.AttributeValueMemberS{Value: skPrefix},
			},
			ExclusiveStartKey: startKey,
		})
		if err != nil {
			return nil, err
		}
		for _, it := range out.Items {
			enc, err := decode(it)
			if err != nil {
				return nil, err
			}
			encounters = append(encounters, enc)
		}
		if len(out.LastEvaluatedKey) == 0 {
			return encounters, nil
		}
		startKey = out.LastEvaluatedKey
	}
}

// Delete removes an encounter (idempotent — no error if it's already gone).
func (s *Store) Delete(ctx context.Context, campaignID, id string) error {
	_, err := s.db.DeleteItem(ctx, &dynamodb.DeleteItemInput{
		TableName: aws.String(s.table),
		Key:       s.key(campaignID, id),
	})
	return err
}

func decode(item map[string]types.AttributeValue) (model.Encounter, error) {
	return decodePayload[model.Encounter](item)
}

// PutChapter creates or replaces a chapter.
func (s *Store) PutChapter(ctx context.Context, ch model.Chapter) error {
	return s.putPayload(ctx, s.chapterKey(ch.CampaignID, ch.ID), ch)
}

// GetChapter returns one chapter, or ErrNotFound.
func (s *Store) GetChapter(ctx context.Context, campaignID, id string) (model.Chapter, error) {
	out, err := s.db.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: aws.String(s.table),
		Key:       s.chapterKey(campaignID, id),
	})
	if err != nil {
		return model.Chapter{}, err
	}
	if out.Item == nil {
		return model.Chapter{}, ErrNotFound
	}
	return decodePayload[model.Chapter](out.Item)
}

// ListChapters returns a campaign's chapters, sorted by (Order, Name) so the
// sidebar order is deterministic. Follows DynamoDB pagination like List.
func (s *Store) ListChapters(ctx context.Context, campaignID string) ([]model.Chapter, error) {
	chapters := make([]model.Chapter, 0) // non-nil so empty encodes as [] not null
	var startKey map[string]types.AttributeValue
	for {
		out, err := s.db.Query(ctx, &dynamodb.QueryInput{
			TableName:              aws.String(s.table),
			KeyConditionExpression: aws.String("pk = :pk AND begins_with(sk, :sk)"),
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":pk": &types.AttributeValueMemberS{Value: campaignPK(campaignID)},
				":sk": &types.AttributeValueMemberS{Value: chapterSKPrefix},
			},
			ExclusiveStartKey: startKey,
		})
		if err != nil {
			return nil, err
		}
		for _, it := range out.Items {
			ch, err := decodePayload[model.Chapter](it)
			if err != nil {
				return nil, err
			}
			chapters = append(chapters, ch)
		}
		if len(out.LastEvaluatedKey) == 0 {
			break
		}
		startKey = out.LastEvaluatedKey
	}
	sort.SliceStable(chapters, func(i, j int) bool {
		if chapters[i].Order != chapters[j].Order {
			return chapters[i].Order < chapters[j].Order
		}
		return chapters[i].Name < chapters[j].Name
	})
	return chapters, nil
}

// DeleteChapter removes a chapter (idempotent). No cascade: encounters that
// reference it keep their now-dangling ChapterID and fall back to the "Unsorted"
// group in the UI (the encounter->chapter link is soft by design), rather than
// being deleted along with the chapter.
func (s *Store) DeleteChapter(ctx context.Context, campaignID, id string) error {
	_, err := s.db.DeleteItem(ctx, &dynamodb.DeleteItemInput{
		TableName: aws.String(s.table),
		Key:       s.chapterKey(campaignID, id),
	})
	return err
}

func (s *Store) settingsKey(campaignID string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{
		"pk": &types.AttributeValueMemberS{Value: campaignPK(campaignID)},
		"sk": &types.AttributeValueMemberS{Value: settingsSK},
	}
}

// GetSettings returns a campaign's expected-party defaults, or ErrNotFound when
// none have been saved. Settings are a singleton item (one per campaign), not a
// prefixed range, so encounter/chapter list Queries never pick it up.
func (s *Store) GetSettings(ctx context.Context, campaignID string) (model.CampaignSettings, error) {
	out, err := s.db.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: aws.String(s.table),
		Key:       s.settingsKey(campaignID),
	})
	if err != nil {
		return model.CampaignSettings{}, err
	}
	if out.Item == nil {
		return model.CampaignSettings{}, ErrNotFound
	}
	return decodePayload[model.CampaignSettings](out.Item)
}

// PutSettings creates or replaces a campaign's settings singleton.
func (s *Store) PutSettings(ctx context.Context, cs model.CampaignSettings) error {
	return s.putPayload(ctx, s.settingsKey(cs.CampaignID), cs)
}
