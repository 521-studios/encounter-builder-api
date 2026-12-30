package membership

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/letsroll"
)

type tokens struct{ err error }

func (t tokens) Token(context.Context) (string, error) { return "svc", t.err }

var gm = letsroll.User{Bearer: "user-token", Subject: "u 7"}

func serve(t *testing.T, status int, body string) (*Client, *http.Request) {
	t.Helper()
	got := new(http.Request)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*got = *r
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL+"/", tokens{}), got
}

func TestFetchGame(t *testing.T) {
	c, got := serve(t, 200, `{"id":"3","name":"Vaults","am_gm":true,"characters":[]}`)
	g, err := c.FetchGame(context.Background(), gm, "3")
	if err != nil || !g.AmGM || g.Key() != "3" || g.Name != "Vaults" {
		t.Fatalf("game = %+v, %v", g, err)
	}
	if got.URL.Path != "/api/membership/games/3" || got.URL.Query().Get("on_behalf_of") != "u 7" || got.Header.Get("X-Service-Token") != "svc" {
		t.Fatalf("asked %s %v", got.URL, got.Header)
	}
	if got.Header.Get("Authorization") != "" {
		t.Fatal("the user's token was sent")
	}
}

func TestListGames(t *testing.T) {
	c, got := serve(t, 200, `[{"id":"3","name":"Vaults","am_gm":true},{"id":"4","name":"Other","am_gm":false}]`)
	gs, err := c.ListGames(context.Background(), gm)
	if err != nil || len(gs) != 2 || gs[0].Key() != "3" || gs[1].AmGM {
		t.Fatalf("games = %+v, %v", gs, err)
	}
	if got.URL.Path != "/api/membership/games" || got.URL.Query().Get("on_behalf_of") != "u 7" {
		t.Fatalf("asked %s", got.URL)
	}
}

// Only game_not_found is "no access"; everything else is a failure the caller answers 502 for.
func TestFetchGame_Refusals(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		notFound   bool
	}{
		{"not in the game", `{"error":"game_not_found"}`, 404, true},
		{"unknown path", `404 page not found`, 404, false},
		{"other json 404", `{"error":"no_route"}`, 404, false},
		{"bad service token", `{"error":"invalid_token"}`, 401, false},
		{"missing scope", `{"error":"insufficient_scope"}`, 403, false},
		{"origin gate", `forbidden`, 403, false},
		{"down", `<html>`, 503, false},
		{"not json", `<html>`, 200, false},
		{"another game", `{"id":"4","am_gm":true}`, 200, false},
	} {
		c, _ := serve(t, tc.status, tc.body)
		_, err := c.FetchGame(context.Background(), gm, "3")
		if err == nil || errors.Is(err, letsroll.ErrForbidden) != tc.notFound || errors.Is(err, letsroll.ErrNotFound) != tc.notFound {
			t.Errorf("%s: err = %v, want not found %v", tc.name, err, tc.notFound)
		}
	}
}

func TestGet_NeverAsksWithoutAUserOrToken(t *testing.T) {
	c, got := serve(t, 200, `[]`)
	if _, err := c.ListGames(context.Background(), letsroll.User{Bearer: "t"}); err == nil {
		t.Fatal("no subject: want an error")
	}
	for _, src := range []Tokens{nil, tokens{err: errors.New("auth down")}} {
		c.tokens = src
		if _, err := c.ListGames(context.Background(), gm); err == nil {
			t.Fatalf("tokens %v: want an error", src)
		}
	}
	if got.URL != nil {
		t.Fatalf("asked %s", got.URL)
	}
}

// Unreachable, cut off mid-answer, or redirected: a failure, never "not in the game",
// and the token never follows a redirect.
func TestFetchGame_BrokenAnswers(t *testing.T) {
	leaked := false
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		leaked = true
		_, _ = w.Write([]byte(`{"id":"3","am_gm":true}`))
	}))
	defer elsewhere.Close()
	for name, answer := range map[string]http.HandlerFunc{
		"unreachable": nil,
		"cut off": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte(`{"id":"3"`))
		},
		"redirect": func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, elsewhere.URL, http.StatusFound) },
	} {
		srv := httptest.NewServer(answer)
		if answer == nil {
			srv.Close()
		}
		_, err := New(srv.URL, tokens{}).FetchGame(context.Background(), gm, "3")
		if err == nil || errors.Is(err, letsroll.ErrForbidden) {
			t.Errorf("%s: err = %v, want a failure", name, err)
		}
		srv.Close()
	}
	if leaked {
		t.Fatal("the service token followed a redirect")
	}
}
