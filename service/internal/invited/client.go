// Package invited asks auth-service to let someone who accepts an invite into Encounter
// Builder while it isn't open to everyone (04mpl.6, 521-architect admin-app.md 3.1).
package invited

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// Tokens hands out EB's apps:invite service token.
type Tokens interface {
	Token(ctx context.Context) (string, error)
	Forget(token string)
}

// Refused says they may not come in, and why. The reason is for our log, never for them.
type Refused string

func (r Refused) Error() string { return "invited: refused: " + string(r) }

// The reasons auth-service gives with a 403. Any other 403 isn't its answer about them.
var refusals = map[string]bool{"removed": true, "invites_off": true, "inviter_has_no_access": true, "limit": true}

// Client calls auth-service, at the issuer of the service tokens.
type Client struct {
	url    string
	tokens Tokens
	http   *http.Client
}

// New builds a client. With nil tokens every call fails.
func New(issuer string, tokens Tokens) *Client {
	return &Client{url: strings.TrimRight(issuer, "/") + "/apps/invited", tokens: tokens, http: &http.Client{
		Timeout: 5 * time.Second,
		// Following one would send our token to wherever it points.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// LetIn lets sub into Encounter Builder, invited by another account. Doing it twice
// changes nothing. An error that isn't Refused means it couldn't be asked.
func (c *Client) LetIn(ctx context.Context, sub, invitedBy string) error {
	if c.tokens == nil {
		return fmt.Errorf("invited: no service client credentials")
	}
	body, err := json.Marshal(map[string]string{"sub": sub, "invited_by": invitedBy})
	if err != nil {
		return err
	}
	status, code, err := c.post(ctx, body)
	if err == nil && status == http.StatusUnauthorized { // our token's fault, not theirs: once more with a new one
		status, code, err = c.post(ctx, body)
	}
	switch {
	case err != nil:
		return err
	case status == http.StatusOK:
		return nil
	case status == http.StatusForbidden && refusals[code], status == http.StatusNotFound && code == "no_such_account":
		return Refused(code)
	case status == http.StatusUnauthorized:
		slog.ErrorContext(ctx, "auth-service refuses our apps:invite token", "error", code)
	}
	return fmt.Errorf("invited: status %d %s", status, code)
}

func (c *Client) post(ctx context.Context, body []byte) (status int, code string, err error) {
	tok, err := c.tokens.Token(ctx)
	if err != nil {
		return 0, "", fmt.Errorf("invited: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("invited: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		c.tokens.Forget(tok)
	}
	var e struct {
		Error string `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&e) // not JSON: no reason given
	return resp.StatusCode, e.Error, nil
}
