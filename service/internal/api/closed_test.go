package api

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/521studios/encounter-builder-api/internal/auth"
	"github.com/521studios/encounter-builder-api/internal/invited"
	"github.com/521studios/encounter-builder-api/internal/model"
	"github.com/go-chi/chi/v5"
	"github.com/lestrrat-go/jwx/v2/jwa"
	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/lestrrat-go/jwx/v2/jwt"
)

// 04mpl.6: every route of the real router, for someone signed in who can't see the app. Only
// invites, what's public to anyone and lets-roll's own calls get past it; a new route is refused too.
func TestClosedToWhoCantSeeIt(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := jwk.FromRaw(priv)
	_ = key.Set(jwk.KeyIDKey, "k")
	_ = key.Set(jwk.AlgorithmKey, jwa.RS256)
	pub, _ := key.PublicKey()
	set := jwk.NewSet()
	_ = set.AddKey(pub)
	keys := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(set) }))
	defer keys.Close()
	v, err := auth.NewVerifier(context.Background(), auth.Config{Issuer: "https://issuer.test", JWKSURL: keys.URL, APIAudience: "encounter-builder-test-api", APIScope: "eb"})
	if err != nil {
		t.Fatal(err)
	}
	s := share(t)
	if _, err := s.h.cfg.Store.OpenModule(context.Background(), s.mod, model.OpenInput{Holder: "Dee"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	cfg := s.h.cfg
	cfg.Auth = v
	router := NewRouter(cfg)
	// ask sends it as the module's owner.
	ask := func(method, route, aud string, claims map[string]any) *httptest.ResponseRecorder {
		b := jwt.NewBuilder().Issuer("https://issuer.test").Subject("u7").Audience([]string{aud}).Expiration(time.Now().Add(time.Minute)).Claim("scope", "eb.write")
		for k, c := range claims {
			b = b.Claim(k, c)
		}
		tok, _ := b.Build()
		raw, err := jwt.Sign(tok, jwt.WithKey(jwa.RS256, key))
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(method, strings.NewReplacer("{moduleID}", s.mod, "{encounterID}", s.room, "{chapterID}", s.chapter).Replace(route), strings.NewReader(`{}`))
		req.Header.Set("X-Access-Token", string(raw))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	const spa, api, want = "encounter-builder-web", "encounter-builder-test-api", `{"app":"encounter-builder","error":"not_open"}`
	refused := 0
	_ = chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		route = strings.TrimSuffix(route, "/")
		rec := ask(method, route, spa, map[string]any{"apps": []string{"lets-roll", "encounter-builder/share"}})
		shut := rec.Code == http.StatusForbidden && strings.TrimSpace(rec.Body.String()) == want
		passes := strings.HasPrefix(route, "/api/app/invites/") || strings.HasPrefix(route, "/api/app/lets-roll/") || route == "/api/app/healthz" || route == "/api/app/openapi.yaml"
		if shut == passes {
			t.Errorf("%s %s = %d %s", method, route, rec.Code, rec.Body)
		}
		if shut {
			refused++
		}
		return nil
	})
	if refused < 40 {
		t.Errorf("only %d routes refused", refused)
	}
	const mine = "/api/app/modules/{moduleID}"
	for _, c := range []struct {
		name, aud string
		claims    map[string]any
		want      int
	}{
		{"who can see it", spa, map[string]any{"apps": []string{"encounter-builder"}}, 200},
		{"a token from before the list", spa, nil, 403},
		{"a list that isn't one", spa, map[string]any{"apps": "encounter-builder"}, 403},
		{"a script whose owner can't", api, map[string]any{"apps": []string{}}, 403},
		{"a script whose owner can", api, map[string]any{"apps": []string{"encounter-builder"}}, 200},
		{"acting as someone who can't", spa, map[string]any{"apps": []string{}, "act": map[string]any{"sub": "1"}}, 403},
	} {
		if rec := ask(http.MethodGet, mine, c.aud, c.claims); rec.Code != c.want {
			t.Errorf("%s = %d %s, want %d", c.name, rec.Code, rec.Body, c.want)
		}
	}
}

type inviter struct {
	err   error
	calls []string
}

func (i *inviter) LetIn(_ context.Context, sub, by string) error {
	i.calls = append(i.calls, sub+" by "+by)
	return i.err
}

// Accepting an invite lets someone in first, and leaves the link good when it can't.
func TestAnInviteLetsYouIn(t *testing.T) {
	s := share(t)
	has, hasnt := []any{appName}, []any{"lets-roll"}
	acting := map[string]any{"sub": "1"}
	script := []string{"encounter-builder-test-api"}
	for _, c := range []struct {
		name   string
		claims map[string]any
		err    error
		calls  int
		want   int
		says   string
	}{
		{"no answer", map[string]any{"apps": hasnt}, errors.New("down"), 1, 503, "Couldn’t let you in just now. Try again."},
		{"removed by an admin", map[string]any{"apps": hasnt}, invited.Refused("removed"), 1, 403, "can’t take new people"},
		{"acting as them", map[string]any{"apps": hasnt, "act": acting}, nil, 0, 403, "not_open"},
		{"a script", map[string]any{"apps": hasnt, "aud": script}, nil, 0, 403, "not_open"},
		{"let in", map[string]any{"apps": hasnt}, nil, 1, 200, ""},
		{"has the app", map[string]any{"apps": has}, errors.New("not asked"), 0, 200, ""},
		{"acting, and they have it", map[string]any{"apps": has, "act": acting}, nil, 0, 200, ""},
		{"a script, and they have it", map[string]any{"apps": has, "aud": script}, nil, 0, 200, ""},
	} {
		in := &inviter{err: c.err}
		s.h.cfg.Invited = in
		_, token := s.invite(t, "Ann")
		sub := "new " + c.name
		rec := accept(t, as(t, moduleRoutes(s.h, sub), sub, c.claims), token)
		if rec.Code != c.want || !strings.Contains(rec.Body.String(), c.says) || strings.Contains(rec.Body.String(), "removed") || len(in.calls) != c.calls {
			t.Errorf("%s = %d %s, calls %v", c.name, rec.Code, rec.Body, in.calls)
		}
		if c.calls == 1 && in.calls[0] != sub+" by u7" {
			t.Errorf("%s asked for %v", c.name, in.calls)
		}
		if c.want != 200 { // the link is still good
			if rec := accept(t, moduleRoutes(s.h, "after "+c.name), token); rec.Code != http.StatusOK {
				t.Errorf("%s used the link up: %d %s", c.name, rec.Code, rec.Body)
			}
		}
	}
	s.h.cfg.Invited = nil
	_, token := s.invite(t, "Ann")
	if rec := accept(t, as(t, moduleRoutes(s.h, "n"), "n", map[string]any{"apps": hasnt}), token); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("not configured = %d %s", rec.Code, rec.Body)
	}
	// Nothing is asked for a link that's gone, or a module they already have.
	in := &inviter{}
	s.h.cfg.Invited = in
	accept(t, as(t, moduleRoutes(s.h, "n"), "n", map[string]any{"apps": hasnt}), "nope")
	accept(t, as(t, s.guest, "u8", map[string]any{"apps": hasnt}), token)
	if len(in.calls) != 0 {
		t.Errorf("asked for nothing: %v", in.calls)
	}
}
