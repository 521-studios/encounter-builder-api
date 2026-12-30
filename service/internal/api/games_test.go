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
