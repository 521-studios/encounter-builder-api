// Package membership asks membership-service who GMs a lets-roll game and which games
// a person is in (6gju.14, 521-architect membership-service.md). It answers in
// letsroll's types and errors, so it stands in for letsroll.Client.
package membership

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/521studios/encounter-builder-api/internal/letsroll"
)

// Tokens hands out EB's mem:read service token.
type Tokens interface {
	Token(ctx context.Context) (string, error)
}

// Client talks to membership-service, whose routes sit on lets-roll's host.
type Client struct {
	baseURL string
	tokens  Tokens
	http    *http.Client
}

// New builds a client; baseURL is lets-roll's host. With nil tokens every call fails.
func New(baseURL string, tokens Tokens) *Client {
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), tokens: tokens, http: &http.Client{
		Timeout: 5 * time.Second,
		// Following one would send X-Service-Token to wherever it points.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// FetchGame answers the game if u is in it, else letsroll.ErrNotFound.
func (c *Client) FetchGame(ctx context.Context, u letsroll.User, gameID string) (letsroll.Game, error) {
	var g letsroll.Game
	if err := c.get(ctx, "/"+url.PathEscape(gameID), u, &g); err != nil {
		return letsroll.Game{}, err
	}
	if g.Key() != gameID {
		return letsroll.Game{}, fmt.Errorf("membership: asked for game %q, got %q", gameID, g.Key())
	}
	return g, nil
}

// ListGames answers u's unarchived games.
func (c *Client) ListGames(ctx context.Context, u letsroll.User) ([]letsroll.Game, error) {
	var gs []letsroll.Game
	err := c.get(ctx, "", u, &gs)
	return gs, err
}

func (c *Client) get(ctx context.Context, path string, u letsroll.User, out any) error {
	if u.Subject == "" {
		return fmt.Errorf("membership: no user to ask for")
	}
	if c.tokens == nil {
		return fmt.Errorf("membership: no service client credentials")
	}
	tok, err := c.tokens.Token(ctx)
	if err != nil {
		return fmt.Errorf("membership: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/membership/games"+path+"?on_behalf_of="+url.QueryEscape(u.Subject), nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Service-Token", tok)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("membership: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("membership: read answer: %w", err)
	}
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(body, out); err != nil {
			return fmt.Errorf("membership: decode answer: %w", err)
		}
		return nil
	}
	// Only this 404 means "not in the game". Any other, and a 401 or 403, is EB's own
	// URL, token or scope being wrong, which must not read as "no access".
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &e) // not JSON: not that 404
	if resp.StatusCode == http.StatusNotFound && e.Error == "game_not_found" {
		return letsroll.ErrNotFound
	}
	return fmt.Errorf("membership: status %d %s", resp.StatusCode, e.Error)
}
