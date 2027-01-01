package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// PersonItem is one stored item. Payload is empty for a pointer.
type PersonItem struct {
	PK      string          `json:"pk"`
	SK      string          `json:"sk"`
	Payload json.RawMessage `json:"payload,omitempty"`
	// Others: it's about someone else (a guest, an invite), so it is deleted with the
	// rest but isn't part of the person's copy of their data.
	Others bool `json:"-"`
}

// PersonData is everything the table holds of one person (cmd/forget). Items are in the
// order to delete them: what leads to an item comes after it, so a delete that dies midway
// can be run again. ImageIDs are the ids their images sit under, maps/<id>/.
type PersonData struct {
	Items    []PersonItem
	ImageIDs []string
}

// PersonData finds the modules sub owns and the runs they GM, with all that hangs off them:
// authored content, play state, the lets-roll game pointers and, for a migrated game's main
// run, the game's frozen CAMPAIGN# copy. It refuses if any of it is someone else's.
func (s *Store) PersonData(ctx context.Context, sub string) (PersonData, error) {
	var d PersonData
	if sub == "" {
		return d, errors.New("store: no sub")
	}
	mods, err := s.partition(ctx, ownerPK(sub))
	if err != nil {
		return d, err
	}
	runs, err := s.partition(ctx, gmPK(sub))
	if err != nil {
		return d, err
	}
	// The modules shared with them: their name and access on each, then the pointer to it.
	shared, err := s.partition(ctx, memberPK(sub))
	if err != nil {
		return d, err
	}
	var guest []PersonItem
	for _, ptr := range shared {
		mod := modulePK(strings.TrimPrefix(ptr.SK, moduleSK))
		payload, err := getItem[json.RawMessage](ctx, s, mod, memberSK+sub)
		if errors.Is(err, ErrNotFound) {
			continue
		} else if err != nil {
			return d, err
		}
		guest = append(guest, PersonItem{PK: mod, SK: memberSK + sub, Payload: payload})
	}
	var contents, metas []PersonItem
	theirs := map[string]bool{} // run ids
	for _, ptr := range runs {
		id := strings.TrimPrefix(ptr.SK, runSKPrefix)
		theirs[id] = true
		items, err := s.partition(ctx, runPK(id))
		if err != nil {
			return d, err
		}
		for _, it := range items {
			if it.SK != metaSK {
				contents = append(contents, it)
				continue
			}
			metas = append(metas, it)
			var run model.Run
			if err := json.Unmarshal(it.Payload, &run); err != nil {
				return d, fmt.Errorf("run %s: %w", id, err)
			}
			if run.GMSub != sub {
				return d, fmt.Errorf("run %s is on this person's list but has another GM", id)
			}
			linked, games, err := s.runLinks(ctx, run)
			if err != nil {
				return d, err
			}
			contents = append(contents, linked...)
			d.ImageIDs = append(d.ImageIDs, games...)
		}
	}
	for _, ptr := range mods {
		id := strings.TrimPrefix(ptr.SK, "MODULE#")
		d.ImageIDs = append(d.ImageIDs, id)
		items, err := s.partition(ctx, modulePK(id))
		if err != nil {
			return d, err
		}
		for _, it := range items {
			if it.SK != metaSK {
				if run, ok := strings.CutPrefix(it.SK, runSKPrefix); ok && !theirs[run] {
					return d, fmt.Errorf("module %s has run %s, which another person GMs", id, run)
				}
				// What points at a guest or an invite goes before the item that names it.
				if ptr, ok := sharingPointer(id, it.SK); ok {
					contents = append(contents, PersonItem{PK: ptr[0], SK: ptr[1], Others: true})
					it.Others = true
				}
				contents = append(contents, it)
				continue
			}
			metas = append(metas, it)
			var m model.Module
			if err := json.Unmarshal(it.Payload, &m); err != nil {
				return d, fmt.Errorf("module %s: %w", id, err)
			}
			if m.OwnerSub != sub {
				return d, fmt.Errorf("module %s is on this person's list but has another owner", id)
			}
			if m.Open != nil {
				contents = append(contents, PersonItem{PK: openPK, SK: moduleSK + id})
			}
		}
	}
	for _, part := range [][]PersonItem{guest, shared, contents, metas, runs, mods} {
		d.Items = append(d.Items, part...)
	}
	return d, nil
}

// runLinks returns the lets-roll game's pointers to run. If it is the game's main run, they
// follow the CAMPAIGN# items it was migrated from, whose images sit under the game's id.
func (s *Store) runLinks(ctx context.Context, run model.Run) (items []PersonItem, games []string, err error) {
	game := run.LetsRollGameID
	if game == "" {
		return nil, nil, nil
	}
	ptrs, err := s.partition(ctx, lrGamePK(game))
	if err != nil {
		return nil, nil, err
	}
	for _, it := range ptrs {
		switch it.SK {
		case runSKPrefix + run.ID:
			items = append(items, it)
		case defaultSK:
			var def defaultRun
			if err := json.Unmarshal(it.Payload, &def); err != nil {
				return nil, nil, fmt.Errorf("game %s default: %w", game, err)
			}
			if def.RunID != run.ID {
				continue
			}
			old, err := s.partition(ctx, campaignPK(game))
			if err != nil {
				return nil, nil, err
			}
			items = append(append(items, old...), it)
			games = append(games, game)
		}
	}
	return items, games, nil
}

// DeletePersonItems deletes d's items in order.
func (s *Store) DeletePersonItems(ctx context.Context, d PersonData) error {
	for _, it := range d.Items {
		if err := s.del(ctx, it.PK, it.SK); err != nil {
			return fmt.Errorf("delete %s %s: %w", it.PK, it.SK, err)
		}
	}
	return nil
}

// partition returns every item under pk.
func (s *Store) partition(ctx context.Context, pk string) ([]PersonItem, error) {
	var res []PersonItem
	var start map[string]types.AttributeValue
	for {
		out, err := s.db.Query(ctx, &dynamodb.QueryInput{
			TableName:                 aws.String(s.table),
			KeyConditionExpression:    aws.String("pk = :pk"),
			ExpressionAttributeValues: map[string]types.AttributeValue{":pk": &types.AttributeValueMemberS{Value: pk}},
			ExclusiveStartKey:         start,
			ConsistentRead:            aws.Bool(true),
		})
		if err != nil {
			return nil, err
		}
		for _, it := range out.Items {
			sk, ok := it["sk"].(*types.AttributeValueMemberS)
			if !ok {
				return nil, fmt.Errorf("store: an item in %s has no sk", pk)
			}
			p := PersonItem{PK: pk, SK: sk.Value}
			if it["payload"] != nil {
				if p.Payload, err = decodePayload[json.RawMessage](it); err != nil {
					return nil, fmt.Errorf("%s %s: %w", pk, sk.Value, err)
				}
			}
			res = append(res, p)
		}
		if len(out.LastEvaluatedKey) == 0 {
			return res, nil
		}
		start = out.LastEvaluatedKey
	}
}
