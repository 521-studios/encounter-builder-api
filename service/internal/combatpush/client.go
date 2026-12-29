// Package combatpush pushes an encounter's combat into a lets-roll game
// (we5k.2.3): POST {lets-roll}/api/v1/games/{game}/eb_encounters, an idempotent
// upsert keyed on the EB encounter id (lets-roll-f6e).
//
// Auth is BOTH (Devon, 2026-11-13): the GM's lets-roll OIDC bearer, so lets-roll
// checks the caller is GM of the game, plus EB's service identity. lets-roll sits
// behind an ALB with no IAM authorizer, so it can't check SigV4 on the request
// itself; the client instead proves its IAM identity the Vault
// IAM-auth way: it presigns an sts:GetCallerIdentity request and sends it in
// X-EB-Identity. lets-roll replays that request to STS and checks the returned
// role ARN. The presigned request's SIGNED headers carry an audience and the
// SHA-256 of the push body, so the proof can't be reused for another service or
// another payload, and STS rejects it after ~15 minutes.
package combatpush

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

// Monster is one individual creature: EB expands a line's count, so each gets a
// stable key "<content item id>:<n>" that lets-roll syncs and reports kills by.
// Elite/weak travel inside Ref as template modifications. Nickname is used only
// when lets-roll creates the monster; a re-push never overwrites it.
type Monster struct {
	Key      string           `json:"eb_monster_key"`
	Ref      model.ContentRef `json:"content_ref"`
	Nickname string           `json:"nickname,omitempty"`
	// Killed: EB has this creature killed (we5k.2.4). lets-roll sets its health
	// to 0 and never deletes it on a re-push. Absent means no instruction, not
	// alive: un-killing in EB never revives a monster in lets-roll.
	Killed bool `json:"killed,omitempty"`
	// ImagePath is the row's picture, a path on EB's own host (evzz). lets-roll adds
	// the host, so a payload can't point a player's browser anywhere else. Absent
	// clears it.
	ImagePath string `json:"image_path,omitempty"`
}

// Input is the push body (lets-roll-dur's ImportFromEb payload).
type Input struct {
	EncounterID string `json:"eb_encounter_id"`
	// RunID is the EB run pushing (oxgu.3): lets-roll keys its copy on
	// (game, encounter, run), so two runs of one module don't collide.
	RunID string `json:"eb_run_id,omitempty"`
	// MainRun: the run is its lets-roll game's main run, so lets-roll may adopt
	// a copy pushed before runs were keyed (eb_run_id NULL). Only it may.
	MainRun  bool      `json:"eb_main_run,omitempty"`
	Name     string    `json:"name"`
	Monsters []Monster `json:"monsters"`
}

// Receipt is lets-roll's answer. Kept lists monsters a re-push would have
// removed but lets-roll kept because they were damaged or killed.
type Receipt struct {
	LetsRollEncounterID int           `json:"lets_roll_encounter_id"`
	Created             bool          `json:"created"`
	Kept                []KeptMonster `json:"kept,omitempty"`
}

type KeptMonster struct {
	Key    string `json:"eb_monster_key"`
	Reason string `json:"reason"`
}

// Elite and Weak template game_ids (Monster Core). pfsrd2-data-api swaps a template
// for the creature's own edition (resolveTemplateEntry), so a legacy creature gets
// the Bestiary one; these two are enough for both.
const (
	EliteTemplateID = "8eee65a0f6f8c10e3d45d51b8e1843a0"
	WeakTemplateID  = "1ac203c8b12b284e3082679d2a086dd0"
	eliteEntryID    = "a5a2a3d3-5a91-4fc2-9e03-44f2c03c80a4"
	weakEntryID     = "229915ec-26a8-4cd0-b5b1-950ed8d15996"
)

// MonstersFrom expands an encounter's monster content items into individual
// creatures. Hazards and afflictions aren't initiative combatants in lets-roll
// and are left out, and so is a custom creature with no name or HP, which
// lets-roll would refuse (model.ContentRef.CustomIncomplete).
// A pristine ref with adjustment elite/weak goes as a derived ref carrying the
// Elite/Weak template Mod (content-ref.md, syys): lets-roll resolves it through
// the data API. A derived ref's own Mods win, so there adjustment is ignored.
func MonstersFrom(enc model.Encounter) (out []Monster) {
	for _, c := range enc.Content {
		if c.Type != model.ContentMonster || c.Monster == nil {
			continue
		}
		if c.Monster.Ref.CustomIncomplete() {
			continue
		}
		ref := withAdjustment(c.Monster.Ref, c.Monster.Adjustment)
		n := c.Monster.Count
		if n < 1 {
			n = 1
		}
		var image string
		if c.Monster.Image != nil && c.Monster.Image.Key != "" {
			image = "/" + c.Monster.Image.Key
		}
		for i := 1; i <= n; i++ {
			out = append(out, Monster{
				Key:       model.MonsterKey(c.ID, i),
				Ref:       ref,
				Nickname:  c.Monster.Nickname,
				Killed:    enc.Kills[model.MonsterKey(c.ID, i)].Killed,
				ImagePath: image,
			})
		}
	}
	return out
}

// withAdjustment turns a pristine ref plus elite/weak into {base, modifications}
// in lets-roll's legacy Mod shape. Anything else comes back unchanged.
func withAdjustment(ref model.ContentRef, a model.Adjustment) model.ContentRef {
	var mod string
	switch a {
	case model.AdjustmentElite:
		mod = `{"template_entry_id":"` + eliteEntryID + `","template_game_id":"` + EliteTemplateID + `","template_name":"Elite"}`
	case model.AdjustmentWeak:
		mod = `{"template_entry_id":"` + weakEntryID + `","template_game_id":"` + WeakTemplateID + `","template_name":"Weak"}`
	default:
		return ref
	}
	if ref.IsCustom() || ref.Base != nil || len(ref.Modifications) > 0 {
		return ref // derived or custom: its own Mods (or block) win
	}
	// A pristine ref is pristine even with a stray json snapshot: lets-roll reads
	// name and HP from the resolved creature, so the snapshot is dropped.
	return model.ContentRef{Base: &model.ContentRef{EntryID: ref.EntryID, GameID: ref.GameID, Version: ref.Version}, Modifications: []json.RawMessage{json.RawMessage(mod)}}
}

type httpDoer interface {
	Do(*http.Request) (*http.Response, error)
}

type signer interface {
	SignHTTP(ctx context.Context, credentials aws.Credentials, r *http.Request,
		payloadHash, service, region string, signingTime time.Time,
		optFns ...func(*v4.SignerOptions)) error
}

// Client is the real pusher.
type Client struct {
	baseURL  string
	audience string // "lets-roll-<env>"; lets-roll requires its own
	http     httpDoer
	signer   signer
	creds    aws.CredentialsProvider
	region   string
	now      func() time.Time
	// Tokens, when set, switches the push to the auth service's scheme
	// (we5k.2.6): EB's client-credentials token in X-Service-Token and the GM's
	// in X-Access-Token, with no STS identity. Nil keeps X-EB-Identity + Bearer.
	Tokens interface {
		Token(context.Context) (string, error)
	}
}

// New builds a Client. baseURL is lets-roll (LETS_ROLL_URL).
func New(baseURL, env string, creds aws.CredentialsProvider, region string) *Client {
	return &Client{
		baseURL:  strings.TrimRight(baseURL, "/"),
		audience: "lets-roll-" + env,
		http:     &http.Client{Timeout: 10 * time.Second},
		signer:   v4.NewSigner(),
		creds:    creds,
		region:   region,
		now:      time.Now,
	}
}

const stsBody = "Action=GetCallerIdentity&Version=2011-06-15"

// identity is the presigned STS request lets-roll replays, sent base64'd JSON.
type identity struct {
	URL     string              `json:"url"`
	Method  string              `json:"method"`
	Headers map[string][]string `json:"headers"`
	Body    string              `json:"body"` // base64
}

// identityHeader presigns sts:GetCallerIdentity bound to the audience and the
// push body's hash, and encodes it for X-EB-Identity.
func (c *Client) identityHeader(ctx context.Context, bodyHash string) (string, error) {
	stsURL := fmt.Sprintf("https://sts.%s.amazonaws.com/", c.region)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, stsURL, strings.NewReader(stsBody))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	req.Header.Set("X-EB-Audience", c.audience)
	req.Header.Set("X-EB-Body-SHA256", bodyHash)
	creds, err := c.creds.Retrieve(ctx)
	if err != nil {
		return "", fmt.Errorf("combatpush: retrieve creds: %w", err)
	}
	sum := sha256.Sum256([]byte(stsBody))
	if err := c.signer.SignHTTP(ctx, creds, req, hex.EncodeToString(sum[:]), "sts", c.region, c.now()); err != nil {
		return "", fmt.Errorf("combatpush: sign: %w", err)
	}
	// SignHTTP signs host and content-length without setting them as headers; send
	// them too, so lets-roll's replay to STS reproduces the signed request exactly.
	headers := req.Header.Clone()
	headers.Set("Host", req.URL.Host)
	headers.Set("Content-Length", strconv.Itoa(len(stsBody)))
	raw, err := json.Marshal(identity{
		URL:     stsURL,
		Method:  http.MethodPost,
		Headers: headers,
		Body:    base64.StdEncoding.EncodeToString([]byte(stsBody)),
	})
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

// Push upserts the encounter's combat into lets-roll game gameID. 201 (created)
// and 200 (replay or sync) are both success.
func (c *Client) Push(ctx context.Context, bearer, gameID string, in Input) (Receipt, error) {
	var out Receipt
	err := c.post(ctx, bearer, gameID, "eb_encounters", in, &out)
	return out, err
}

// Kill is one creature the GM marked killed or alive in EB.
type Kill struct {
	Key    string    `json:"eb_monster_key"`
	Killed bool      `json:"killed"`
	At     time.Time `json:"at"` // lets-roll applies it only if newer than what it has
}

// Kills is the eb_kills body.
type Kills struct {
	RunID       string `json:"eb_run_id"`
	EncounterID string `json:"eb_encounter_id"`
	Kills       []Kill `json:"kills"`
}

// PushKills tells lets-roll game gameID about kills marked in EB (ribnv): killed
// takes the monster out of the turn order, alive brings it back. The answer is
// applied, stale or unknown by eb_monster_key.
func (c *Client) PushKills(ctx context.Context, bearer, gameID string, in Kills) (map[string]string, error) {
	var out struct {
		Results map[string]string `json:"results"`
	}
	err := c.post(ctx, bearer, gameID, "eb_kills", in, &out)
	return out.Results, err
}

// post sends in to a lets-roll game's route as the GM (bearer) and as EB (the
// service token or the STS identity), and decodes the answer into out. Non-2xx is
// an error.
func (c *Client) post(ctx context.Context, bearer, gameID, route string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return fmt.Errorf("combatpush: marshal: %w", err)
	}
	target := fmt.Sprintf("%s/api/v1/games/%s/%s", c.baseURL, url.PathEscape(gameID), route)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if c.Tokens != nil {
		svc, err := c.Tokens.Token(ctx)
		if err != nil {
			return fmt.Errorf("combatpush: service token: %w", err)
		}
		req.Header.Set("X-Service-Token", svc)
		req.Header.Set("X-Access-Token", bearer)
	} else {
		sum := sha256.Sum256(body)
		ident, err := c.identityHeader(ctx, hex.EncodeToString(sum[:]))
		if err != nil {
			return err
		}
		req.Header.Set("X-EB-Identity", ident)
		req.Header.Set("Authorization", "Bearer "+bearer)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("combatpush: do: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("combatpush: lets-roll returned %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
		return fmt.Errorf("combatpush: decode answer: %w", err)
	}
	return nil
}
