package letsroll

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFetchGame_ForwardsBearerAndParsesGM(t *testing.T) {
	var gotAuth, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		// lets-roll's /api/v1/games/:id serializes `id` as a NUMBER, not a string
		// (Rails integer PK). The Game struct must decode it as such.
		_, _ = w.Write([]byte(`{"id":3,"name":"Rise of the Runelords","gm_user_id":1,"am_gm":true}`))
	}))
	defer srv.Close()

	g, err := New(srv.URL).FetchGame(context.Background(), "tok-abc", "3")
	if err != nil {
		t.Fatalf("FetchGame: %v", err)
	}
	if gotAuth != "Bearer tok-abc" {
		t.Fatalf("Authorization = %q, want bearer forwarded", gotAuth)
	}
	if gotPath != "/api/v1/games/3" {
		t.Fatalf("path = %q", gotPath)
	}
	if string(g.ID) != "3" {
		t.Fatalf("ID = %s, want 3 (numeric id decoded)", g.ID)
	}
	if !g.AmGM {
		t.Fatalf("AmGM = false, want true")
	}
}

func TestFetchGame_ForbiddenAndNotFoundCollapse(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
		}))
		_, err := New(srv.URL).FetchGame(context.Background(), "t", "g1")
		if !errors.Is(err, ErrForbidden) || errors.Is(err, ErrNotFound) != (code == http.StatusNotFound) {
			t.Fatalf("status %d: err = %v, want ErrForbidden (ErrNotFound only for 404)", code, err)
		}
		srv.Close()
	}
}

func TestFetchGame_UnexpectedStatusErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	if _, err := New(srv.URL).FetchGame(context.Background(), "t", "g1"); err == nil || err == ErrForbidden {
		t.Fatalf("err = %v, want a non-forbidden error", err)
	}
}

// zgky: lets-roll (Rails) casts "01MA3F…" to game 1 and answers it; a game other
// than the one asked for is not found, so a stub party id never passes as game 1.
func TestFetchGame_AnotherGameIsNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":1,"name":"Camp","am_gm":true}`))
	}))
	defer srv.Close()
	for _, id := range []string{"01MA3F3A8ZSJMMQEZ95VK9XZZH", "1abc", "01", " 1"} {
		if _, err := New(srv.URL).FetchGame(context.Background(), "t", id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%q: err = %v, want ErrNotFound", id, err)
		}
	}
	if g, err := New(srv.URL).FetchGame(context.Background(), "t", "1"); err != nil || !g.AmGM {
		t.Fatalf("game 1 itself: %+v %v", g, err)
	}
}
