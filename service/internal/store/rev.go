package store

// Two people saving one thing (65f2k; 521-architect docs/architecture/module-sharing.md §5).
// Every room, chapter, settings and module is read with its Rev, a hash of what is stored, so
// nothing more is kept and old items have one too. The Saves here take the rev the change
// started from: ErrConflict says someone has saved since. "" saves over whatever is there.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// RevNone is the rev of settings nobody has saved yet.
const RevNone = "none"

func revOf(stored []byte) string {
	sum := sha256.Sum256(stored)
	return hex.EncodeToString(sum[:16])
}

// Rev is the rev v has once stored.
func Rev(v any) (string, error) {
	b, err := marshal(v)
	return revOf(b), err
}

// marshal is v as it's stored.
func marshal(v any) (json.RawMessage, error) {
	if s, ok := v.(interface{ Stored() any }); ok {
		v = s.Stored()
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("store: marshal payload: %w", err)
	}
	return b, nil
}

// SaveEncounter writes a module's room and returns its new rev. ErrNotFound: deleted since rev.
func (c *Compat) SaveEncounter(ctx context.Context, sc Scope, enc model.Encounter, rev string) (string, error) {
	a, _ := model.SplitEncounter(enc)
	a.CampaignID = sc.Module
	return c.save(ctx, key(modulePK(sc.Module), encounterSK(a.ID)), a, rev)
}

func (c *Compat) SaveChapter(ctx context.Context, sc Scope, ch model.Chapter, rev string) (string, error) {
	ch.CampaignID = sc.Module
	return c.save(ctx, key(modulePK(sc.Module), chapterSKPrefix+ch.ID), ch, rev)
}

func (c *Compat) SaveSettings(ctx context.Context, sc Scope, cs model.CampaignSettings, rev string) (string, error) {
	cs.CampaignID = sc.Module
	return c.save(ctx, key(modulePK(sc.Module), settingsSK), cs, rev)
}

// EditModule changes the META of a module that exists, with any other writes in the same
// transaction, and returns it with its new rev. With a rev, ErrConflict says someone has saved
// since; without one the change goes on top of whatever is there. ErrNotFound: deleted. An error from
// change is returned as it is, and nothing is saved.
func (s *Store) EditModule(ctx context.Context, id, rev string, change func(*model.Module) error, with ...types.TransactWriteItem) (model.Module, error) {
	var m model.Module
	edit := s.edit
	if rev != "" {
		edit = s.editOnce
	}
	err := edit(ctx, key(modulePK(id), metaSK), func(was json.RawMessage) (json.RawMessage, error) {
		if rev != "" && revOf(was) != rev {
			return nil, ErrConflict
		}
		m = model.Module{}
		if err := json.Unmarshal(was, &m); err != nil {
			return nil, err
		}
		if err := change(&m); err != nil {
			return nil, err
		}
		b, err := marshal(m)
		m.Rev = revOf(b)
		return b, err
	}, with...)
	return m, err
}

func (s *Store) save(ctx context.Context, key map[string]types.AttributeValue, v any, rev string) (string, error) {
	b, err := marshal(v)
	if err != nil {
		return "", err
	}
	switch rev {
	case "":
		err = s.putPayload(ctx, key, b)
	case RevNone:
		if key["payload"], err = encodePayload(b); err != nil {
			return "", err
		}
		_, err = s.db.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String(s.table), Item: key, ConditionExpression: aws.String("attribute_not_exists(pk)")})
		var there *types.ConditionalCheckFailedException
		if errors.As(err, &there) {
			err = ErrConflict
		}
	default:
		err = s.editOnce(ctx, key, func(was json.RawMessage) (json.RawMessage, error) {
			if revOf(was) != rev {
				return nil, ErrConflict
			}
			return b, nil
		})
	}
	return revOf(b), err
}
