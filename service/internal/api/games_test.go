package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/auth"
	"github.com/521studios/encounter-builder-api/internal/letsroll"
)

type stubGames struct {
	games []letsroll.Game
	err   error
	asked letsroll.User
}

func (s *stubGames) FetchGame(_ context.Context, u letsroll.User, id string) (letsroll.Game, error) {
	s.asked = u
	for _, g := range s.games {
		if g.Key() == id {
			return g, nil
		}
	}
	return letsroll.Game{}, letsroll.ErrNotFound
}

func (s *stubGames) ListGames(_ context.Context, u letsroll.User) ([]letsroll.Game, error) {
	s.asked = u
	return s.games, s.err
}

// 6gju.14: ids are text whether the source sends numbers (lets-roll) or strings (membership-service).
func TestListGames(t *testing.T) {
	src := &stubGames{games: []letsroll.Game{{ID: json.RawMessage(`3`), Name: "Vaults", AmGM: true}, {ID: json.RawMessage(`"4"`), Name: "Other"}}}
	h := &handler{cfg: Config{Games: src}}
	get := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		ctx := auth.WithSubject(auth.WithRawToken(context.Background(), "bearer"), "u7")
		h.listGames(rec, httptest.NewRequest(http.MethodGet, "/api/app/games", nil).WithContext(ctx))
		return rec
	}
	want := []gameSummary{{"3", "Vaults", true}, {"4", "Other", false}}
	if got := decodeJSON[[]gameSummary](t, get()); !slices.Equal(got, want) {
		t.Fatalf("games = %+v, want %+v", got, want)
	}
	if src.asked != (letsroll.User{Bearer: "bearer", Subject: "u7"}) {
		t.Fatalf("asked as %+v", src.asked)
	}
	src.games = nil
	if body := get().Body.String(); body != "[]\n" {
		t.Fatalf("no games = %q, want []", body)
	}
	src.err = errors.New("down")
	if rec := get(); rec.Code != http.StatusBadGateway {
		t.Fatalf("source down = %d, want 502", rec.Code)
	}
}

// Linking a run asks about the caller, by sub: membership-service has only that to go on.
func TestLinkRun_AsksAsTheCaller(t *testing.T) {
	for _, field := range []string{"lets_roll_game_id", "party_id"} {
		h, _ := newHandler(t, true, 0)
		src := &stubGames{games: []letsroll.Game{{ID: json.RawMessage(`"77"`), AmGM: true}, {ID: json.RawMessage(`"78"`)}}}
		h.cfg.Games = src
		me, _, _, run := newRun(t, h)
		for id, code := range map[string]int{"77": http.StatusOK, "78": http.StatusForbidden, "79": http.StatusForbidden} {
			src.asked = letsroll.User{}
			if rec := do(t, me, http.MethodPut, "/api/app/runs/"+run.ID, `{"`+field+`":"`+id+`"}`); rec.Code != code {
				t.Errorf("%s %s = %d %s, want %d", field, id, rec.Code, rec.Body, code)
			}
			if src.asked != (letsroll.User{Bearer: "user-bearer", Subject: "u7"}) {
				t.Errorf("%s %s asked as %+v", field, id, src.asked)
			}
		}
	}
}
