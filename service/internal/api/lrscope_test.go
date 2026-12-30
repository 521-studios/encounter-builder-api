package api

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/521studios/encounter-builder-api/internal/auth"
	"github.com/lestrrat-go/jwx/v2/jwa"
	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/lestrrat-go/jwx/v2/jwt"
)

// t0bu8: each lets-roll route takes only its own scope, and judges the caller before
// it looks anything up. The run doesn't exist, so a 404 means the caller got through.
func TestRouter_LetsRollScopes(t *testing.T) {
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
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	v, err := auth.NewVerifier(ctx, auth.Config{Issuer: "https://issuer.test", JWKSURL: keys.URL})
	if err != nil {
		t.Fatal(err)
	}
	const aud = "encounter-builder-test-svc"
	token := func(scope string) string {
		tok, _ := jwt.NewBuilder().Issuer("https://issuer.test").Subject("lets-roll-test").Audience([]string{aud}).
			IssuedAt(time.Now()).Expiration(time.Now().Add(time.Minute)).Claim("scope", scope).Build()
		b, err := jwt.Sign(tok, jwt.WithKey(jwa.RS256, key))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	h, _ := newHandler(t, true, 0)
	cfg := h.cfg
	cfg.Auth, cfg.Service, cfg.ServiceAudience = v, v, aud
	r := NewRouter(cfg)

	const pull, kill = "eb:pull", "eb:kill-report"
	const game = "/api/app/lets-roll/games/g1"
	const room = game + "/runs/nope/encounters/e1"
	for _, c := range []struct{ method, path, scope, other string }{
		{http.MethodGet, game + "/encounters", pull, kill},
		{http.MethodGet, room, pull, kill},
		{http.MethodPost, room + "/pull", pull, kill},
		{http.MethodPost, room + "/receipt", pull, kill},
		{http.MethodPost, room + "/put-back", pull, kill},
		{http.MethodPost, room + "/kill-reports", kill, pull},
	} {
		for scope, want := range map[string]int{c.scope: http.StatusNotFound, c.other: http.StatusUnauthorized, "": http.StatusServiceUnavailable} {
			req := httptest.NewRequest(c.method, c.path, nil)
			if scope != "" {
				req.Header.Set(auth.ServiceTokenHeader, token(scope))
			}
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != want {
				t.Errorf("%s %s with scope %q = %d, want %d", c.method, c.path, scope, rec.Code, want)
			}
		}
	}
}
