// Package letsroll is a thin client for lets-roll's /api/v1, used to authorize
// campaign operations. encounter-builder-api owns no notion of who runs a game;
// it forwards the caller's bearer to lets-roll and trusts lets-roll's answer.
package letsroll

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	neturl "net/url"
	"strings"
	"time"
)

// ErrForbidden means lets-roll says the caller can't see this game — either
// they aren't a member or it doesn't exist. Either way, no access.
var ErrForbidden = fmt.Errorf("letsroll: caller has no access to this game")

// ErrNotFound is the 404 kind of ErrForbidden (errors.Is matches both): lets-roll
// doesn't know the id, or the caller isn't in that game (it answers both alike).
// A run's party link then asks party-treasure, whose stub parties lets-roll never sees.
var ErrNotFound = fmt.Errorf("%w (not found)", ErrForbidden)

// Client talks to a lets-roll instance. baseURL is its API host
// (LETS_ROLL_URL, e.g. https://lets-roll.staging.521studios.com).
type Client struct {
	baseURL string
	http    *http.Client
}

// New builds a client. baseURL trailing slash is trimmed.
func New(baseURL string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		http:    &http.Client{Timeout: 5 * time.Second},
	}
}

// User is who a game is asked about: their bearer, which lets-roll is sent, and their
// sub, which membership-service is asked on behalf of.
type User struct{ Bearer, Subject string }

// Game is the subset of lets-roll's /api/v1/games/:id we care about.
type Game struct {
	ID   json.RawMessage `json:"id"` // lets-roll sends an integer; FetchGame checks it is the id asked for
	Name string          `json:"name"`
	AmGM bool            `json:"am_gm"`
}

// Key is the id as text; lets-roll sends a number, membership-service a string.
func (g Game) Key() string { return strings.Trim(string(g.ID), `"`) }

// FetchGame calls GET /api/v1/games/:id as the user (forwarding their bearer).
// 401/403 are ErrForbidden and 404 is ErrNotFound (also ErrForbidden): either
// way the caller has no business with this game.
func (c *Client) FetchGame(ctx context.Context, u User, gameID string) (Game, error) {
	resp, err := c.get(ctx, u, "/"+neturl.PathEscape(gameID))
	if err != nil {
		return Game{}, fmt.Errorf("letsroll: fetch game: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		var g Game
		if err := json.NewDecoder(resp.Body).Decode(&g); err != nil {
			return Game{}, fmt.Errorf("letsroll: decode game: %w", err)
		}
		// Rails casts the path id to an integer, so "01MA3F…" (any ULID, i.e. a
		// party-treasure stub party) or "1abc" finds game 1. Only the game we
		// asked for counts; anything else is lets-roll not knowing the id.
		if g.Key() != gameID {
			return Game{}, ErrNotFound
		}
		return g, nil
	case http.StatusNotFound:
		return Game{}, ErrNotFound
	case http.StatusUnauthorized, http.StatusForbidden:
		// Our verifier already accepted this bearer, so a 401 here means
		// lets-roll itself rejected it — from the caller's view, no access.
		return Game{}, ErrForbidden
	default:
		return Game{}, fmt.Errorf("letsroll: unexpected status %d fetching game", resp.StatusCode)
	}
}

// ListGames calls GET /api/v1/games as the user: the games they are in.
func (c *Client) ListGames(ctx context.Context, u User) ([]Game, error) {
	resp, err := c.get(ctx, u, "")
	if err != nil {
		return nil, fmt.Errorf("letsroll: list games: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("letsroll: unexpected status %d listing games", resp.StatusCode)
	}
	var gs []Game
	if err := json.NewDecoder(resp.Body).Decode(&gs); err != nil {
		return nil, fmt.Errorf("letsroll: decode games: %w", err)
	}
	return gs, nil
}

func (c *Client) get(ctx context.Context, u User, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/v1/games"+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+u.Bearer)
	req.Header.Set("Accept", "application/json")
	return c.http.Do(req)
}
