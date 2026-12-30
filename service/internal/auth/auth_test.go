package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lestrrat-go/jwx/v2/jwa"
	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/lestrrat-go/jwx/v2/jwt"
)

// testProvider stands up a fake OIDC provider: a discovery endpoint and a JWKS
// endpoint serving the public half of a freshly generated RSA key, plus a
// signer for minting tokens against it.
type testProvider struct {
	server   *httptest.Server
	issuer   string
	signKey  jwk.Key // private, kid set
	audience string

	down        atomic.Bool   // discovery 503s while set
	stall       chan struct{} // if non-nil, discovery blocks until closed
	discoveries atomic.Int32  // discovery requests served
	refuseKeys  atomic.Int32  // this many key requests get a 429
}

func newTestProvider(t *testing.T) *testProvider {
	t.Helper()
	raw, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("gen key: %v", err)
	}
	priv, err := jwk.FromRaw(raw)
	if err != nil {
		t.Fatalf("jwk from raw: %v", err)
	}
	_ = priv.Set(jwk.KeyIDKey, "test-key-1")
	_ = priv.Set(jwk.AlgorithmKey, jwa.RS256)
	pub, err := priv.PublicKey()
	if err != nil {
		t.Fatalf("public key: %v", err)
	}
	pubSet := jwk.NewSet()
	_ = pubSet.AddKey(pub)

	tp := &testProvider{signKey: priv, audience: "encounter-builder-web"}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		tp.discoveries.Add(1)
		if tp.stall != nil {
			select {
			case <-tp.stall:
			case <-r.Context().Done():
				return
			}
		}
		if tp.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer":   tp.issuer,
			"jwks_uri": tp.issuer + "/oauth/discovery/keys",
		})
	})
	mux.HandleFunc("/oauth/discovery/keys", func(w http.ResponseWriter, r *http.Request) {
		if tp.refuseKeys.Add(-1) >= 0 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_ = json.NewEncoder(w).Encode(pubSet)
	})
	tp.server = httptest.NewServer(mux)
	tp.issuer = tp.server.URL
	return tp
}

func (tp *testProvider) close() { tp.server.Close() }

// mint builds and signs a token, applying any per-test overrides.
func (tp *testProvider) mint(t *testing.T, build func(b *jwt.Builder) *jwt.Builder) string {
	t.Helper()
	b := jwt.NewBuilder().
		Issuer(tp.issuer).
		Subject("42").
		Audience([]string{tp.audience}).
		IssuedAt(time.Now()).
		Expiration(time.Now().Add(15 * time.Minute))
	if build != nil {
		b = build(b)
	}
	tok, err := b.Build()
	if err != nil {
		t.Fatalf("build token: %v", err)
	}
	signed, err := jwt.Sign(tok, jwt.WithKey(jwa.RS256, tp.signKey))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return string(signed)
}

func (tp *testProvider) verifier(t *testing.T) *Verifier {
	t.Helper()
	v, err := NewVerifier(context.Background(), Config{
		Issuer:   tp.issuer,
		Audience: tp.audience,
	})
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	return v
}

func TestVerify_ValidTokenYieldsSubject(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t) // discovers JWKS from the fake issuer, no JWKSURL override

	tok, err := v.Verify(context.Background(), tp.mint(t, nil))
	if err != nil {
		t.Fatalf("expected valid token, got error: %v", err)
	}
	if tok.Subject() != "42" {
		t.Fatalf("subject = %q, want 42", tok.Subject())
	}
}

func TestVerify_RejectsBadCases(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t)

	// A token signed by a DIFFERENT key must fail signature verification.
	other := newTestProvider(t)
	defer other.close()
	foreign := other.mint(t, func(b *jwt.Builder) *jwt.Builder { return b.Issuer(tp.issuer) })

	cases := map[string]string{
		"wrong signature": foreign,
		"wrong audience":  tp.mint(t, func(b *jwt.Builder) *jwt.Builder { return b.Audience([]string{"some-other-app"}) }),
		"wrong issuer":    tp.mint(t, func(b *jwt.Builder) *jwt.Builder { return b.Issuer("https://evil.example.com") }),
		"expired":         tp.mint(t, func(b *jwt.Builder) *jwt.Builder { return b.Expiration(time.Now().Add(-1 * time.Hour)) }),
		"ID token":        tp.mint(t, func(b *jwt.Builder) *jwt.Builder { return b.Claim("azp", tp.audience) }),
	}
	for name, raw := range cases {
		if _, err := v.Verify(context.Background(), raw); err == nil {
			t.Errorf("%s: expected rejection, got nil error", name)
		}
	}
}

func TestMiddleware_401WithoutValidToken(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t)

	protected := v.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(Subject(r.Context())))
	}))

	// No token -> 401.
	rec := httptest.NewRecorder()
	protected.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token: status = %d, want 401", rec.Code)
	}

	// An ID token, which differs from a good one only by azp -> 401 (29nkw).
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Access-Token", tp.mint(t, func(b *jwt.Builder) *jwt.Builder { return b.Claim("azp", tp.audience) }))
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("ID token: status = %d, want 401", rec.Code)
	}

	// Valid token -> 200 and the subject reaches the handler.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+tp.mint(t, nil))
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid token: status = %d, want 200", rec.Code)
	}
	if rec.Body.String() != "42" {
		t.Fatalf("handler saw subject %q, want 42", rec.Body.String())
	}
}

// TestMiddleware_PropagatesRawToken proves the verified bearer reaches the
// handler via RawToken — the forwarding path the campaign GM-check depends on.
func TestMiddleware_PropagatesRawToken(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t)

	protected := v.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(RawToken(r.Context())))
	}))

	raw := tp.mint(t, nil)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+raw)
	protected.ServeHTTP(rec, req)
	if rec.Body.String() != raw {
		t.Fatalf("handler saw raw token %q, want the verified bearer", rec.Body.String())
	}
}

// TestMiddleware_AcceptsForwardedBearerHeader proves the X-Access-Token
// fallback: behind CloudFront OAC the bearer arrives here (Authorization is
// consumed by SigV4), and the middleware must still authenticate.
func TestMiddleware_AcceptsForwardedBearerHeader(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t)

	protected := v.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(Subject(r.Context())))
	}))

	// No Authorization header — token only in X-Access-Token (raw JWT).
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Access-Token", tp.mint(t, nil))
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("forwarded bearer: status = %d, want 200", rec.Code)
	}
	if rec.Body.String() != "42" {
		t.Fatalf("handler saw subject %q, want 42", rec.Body.String())
	}
}

// TestMiddleware_RejectsInvalidToken guards the fail-open path: a present but
// invalid token must 401 AND must not reach the handler. (Without this, a
// regression that dropped the Verify-error early-return would go uncaught.)
func TestMiddleware_RejectsInvalidToken(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t)

	reached := false
	protected := v.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
	}))

	tokens := map[string]string{
		"garbage":        "not-a-jwt",
		"expired":        tp.mint(t, func(b *jwt.Builder) *jwt.Builder { return b.Expiration(time.Now().Add(-time.Hour)) }),
		"wrong audience": tp.mint(t, func(b *jwt.Builder) *jwt.Builder { return b.Audience([]string{"evil"}) }),
	}
	for name, token := range tokens {
		reached = false
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		protected.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", name, rec.Code)
		}
		if reached {
			t.Errorf("%s: handler was reached despite an invalid token (fail-open!)", name)
		}
	}
}

// TestVerify_RejectsAlgNone covers the classic alg=none JWT bypass vector.
func TestVerify_RejectsAlgNone(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t)

	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payload, _ := json.Marshal(map[string]any{
		"sub": "42", "iss": tp.issuer, "aud": tp.audience, "exp": time.Now().Add(time.Hour).Unix(),
	})
	none := header + "." + base64.RawURLEncoding.EncodeToString(payload) + "."
	if _, err := v.Verify(context.Background(), none); err == nil {
		t.Fatal("alg=none token was accepted")
	}
}

// TestVerify_RejectsUnknownKid: a token whose kid isn't in the JWKS is rejected
// (key not found), distinct from the same-kid wrong-signature case.
func TestVerify_RejectsUnknownKid(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t)

	raw, _ := rsa.GenerateKey(rand.Reader, 2048)
	k, _ := jwk.FromRaw(raw)
	_ = k.Set(jwk.KeyIDKey, "unknown-kid")
	_ = k.Set(jwk.AlgorithmKey, jwa.RS256)
	tok, _ := jwt.NewBuilder().Issuer(tp.issuer).Subject("42").
		Audience([]string{tp.audience}).Expiration(time.Now().Add(time.Hour)).Build()
	signed, _ := jwt.Sign(tok, jwt.WithKey(jwa.RS256, k))
	if _, err := v.Verify(context.Background(), string(signed)); err == nil {
		t.Fatal("token with an unknown kid was accepted")
	}
}

// TestVerify_RejectsMissingAudience: when an audience is required, a token with
// no aud claim at all must be rejected (absence, not just mismatch).
func TestVerify_RejectsMissingAudience(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t) // audience = encounter-builder-web

	tok, _ := jwt.NewBuilder().Issuer(tp.issuer).Subject("42").
		Expiration(time.Now().Add(time.Hour)).Build() // no Audience()
	signed, _ := jwt.Sign(tok, jwt.WithKey(jwa.RS256, tp.signKey))
	if _, err := v.Verify(context.Background(), string(signed)); err == nil {
		t.Fatal("token with no audience claim was accepted despite a required audience")
	}
}

func TestNewVerifier_NonFatalWhenDiscoveryUnreachable(t *testing.T) {
	v, err := NewVerifier(context.Background(), Config{Issuer: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatalf("NewVerifier must tolerate an unreachable provider at startup: %v", err)
	}
	if _, err := v.Verify(context.Background(), "x.y.z"); err == nil {
		t.Fatal("Verify should error while the provider is unreachable")
	}
}

func TestNewVerifier_RecoversAfterStartupDiscoveryDown(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	tp.down.Store(true)
	v := tp.verifier(t)

	tp.down.Store(false)
	got, err := v.Verify(context.Background(), tp.mint(t, nil))
	if err != nil {
		t.Fatalf("Verify after provider recovery: %v", err)
	}
	if got.Subject() != "42" {
		t.Fatalf("subject = %q, want 42", got.Subject())
	}
}

// jwje: one refused key fetch at startup used to 401 every request after it.
func TestMiddleware_KeyFetchRefused(t *testing.T) {
	for _, c := range []struct {
		name   string
		refuse int32
		want   int
		body   string
	}{
		{"at startup and once more", 2, http.StatusOK, ""},
		{"every time", 1000, http.StatusServiceUnavailable, "temporarily_unavailable"},
	} {
		t.Run(c.name, func(t *testing.T) {
			tp := newTestProvider(t)
			defer tp.close()
			tp.refuseKeys.Store(c.refuse)
			h := tp.verifier(t).Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("X-Access-Token", tp.mint(t, nil))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != c.want || !strings.Contains(rec.Body.String(), c.body) {
				t.Fatalf("got %d %s, want %d %q", rec.Code, rec.Body, c.want, c.body)
			}
			// Once it has keys it keeps them.
			tp.refuseKeys.Store(1000)
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != c.want {
				t.Fatalf("second request: got %d, want %d", rec.Code, c.want)
			}
		})
	}
}

// p21g: a provider that accepts the connection and never answers. No caller here sets
// a deadline, as the cache's background refresh doesn't.
func TestHungProvider(t *testing.T) {
	t.Parallel()
	stall := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stall }))
	within := func(t *testing.T, limit time.Duration, f func()) {
		t.Helper()
		done := make(chan struct{})
		go func() { f(); close(done) }()
		select {
		case <-done:
		case <-time.After(limit + 2*time.Second):
			t.Errorf("still waiting after %v", limit+2*time.Second)
		}
	}
	t.Run("a key fetch times out by itself", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		v, err := NewVerifier(ctx, Config{Issuer: srv.URL, JWKSURL: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		within(t, fetchTimeout, func() {
			if _, err := v.cache.Refresh(context.Background(), srv.URL); err == nil {
				t.Error("Refresh got keys from a hung provider")
			}
		})
	})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/keys" {
			<-stall
			return
		}
		time.Sleep(startupTimeout * 3 / 4)
		_ = json.NewEncoder(w).Encode(map[string]string{"jwks_uri": "http://" + r.Host + "/keys"})
	}))
	t.Cleanup(func() { close(stall); srv.Close(); slow.Close() })
	for name, issuer := range map[string]string{
		"startup gives up on discovery":                srv.URL,
		"slow discovery and hung keys share one limit": slow.URL,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			if _, err := NewVerifier(context.Background(), Config{Issuer: issuer}); err != nil {
				t.Errorf("NewVerifier: %v", err)
			}
			if d := time.Since(start); d > startupTimeout+500*time.Millisecond {
				t.Errorf("startup waited %v, want at most %v", d, startupTimeout)
			}
		})
	}
	t.Run("a request's retries stop together", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		v, err := NewVerifier(ctx, Config{Issuer: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		within(t, keysTimeout, func() {
			if _, err := v.Verify(context.Background(), "x.y.z"); !errors.Is(err, errNoKeys) {
				t.Errorf("Verify err = %v, want errNoKeys", err)
			}
		})
	})
}

func TestVerify_ConcurrentFirstUseDiscoversOnce(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	tp.down.Store(true)
	v := tp.verifier(t)
	tp.discoveries.Store(0)
	tp.down.Store(false)

	tok := tp.mint(t, nil)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := v.Verify(context.Background(), tok)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("Verify: %v", err)
		}
	}
	if n := tp.discoveries.Load(); n != 1 {
		t.Fatalf("discovery ran %d times, want 1", n)
	}
}

// A request queued behind a hung discovery must give up on its own deadline,
// not wait out the holder's fetch.
func TestVerify_WaiterHonoursOwnContext(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	tp.down.Store(true)
	v := tp.verifier(t)
	tp.discoveries.Store(0)
	tp.stall = make(chan struct{})
	defer close(tp.stall)

	go func() { _, _ = v.Verify(context.Background(), "x.y.z") }() // holds the slot
	for tp.discoveries.Load() == 0 {
		time.Sleep(time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := v.Verify(ctx, "x.y.z"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Verify err = %v, want context.DeadlineExceeded", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("waiter took %v; it should give up on its own 50ms ctx", d)
	}
}

func TestNewVerifier_JWKSURLSkipsDiscovery(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v, err := NewVerifier(context.Background(), Config{
		Issuer:   tp.issuer,
		Audience: tp.audience,
		JWKSURL:  tp.issuer + "/oauth/discovery/keys",
	})
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	if _, err := v.Verify(context.Background(), tp.mint(t, nil)); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if n := tp.discoveries.Load(); n != 0 {
		t.Fatalf("discovery ran %d times with JWKSURL set, want 0", n)
	}
}

// TestLiveProvider_JWKSLoads proves the seam against the REAL auth-service OIDC
// provider: discovery + JWKS actually fetch and parse. Opt-in (needs network)
// via OIDC_ISSUER, so CI stays hermetic; run locally with e.g.
//
//	OIDC_ISSUER=https://auth.staging.521studios.com go test ./internal/auth -run Live
func TestLiveProvider_JWKSLoads(t *testing.T) {
	issuer := os.Getenv("OIDC_ISSUER")
	if issuer == "" {
		t.Skip("set OIDC_ISSUER to run the live-provider check")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := NewVerifier(ctx, Config{Issuer: issuer, Audience: ""}); err != nil {
		t.Fatalf("live provider %s: %v", issuer, err)
	}
}

// we5k.2.6: service tokens (client credentials) from X-Service-Token only, with
// the service aud, the route's scope, and a <=5 min lifetime.
func TestServiceMiddleware(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t) // GM audience is tp.audience; the service one is passed per route
	const svcAud, scope = "encounter-builder-test-svc", "eb:kill-report"
	h := v.ServiceMiddleware(svcAud, scope)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if Token(r.Context()).Subject() != "lets-roll-test" {
			t.Errorf("subject = %q", Token(r.Context()).Subject())
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	svc := func(b *jwt.Builder) *jwt.Builder {
		return b.Subject("lets-roll-test").Audience([]string{svcAud}).Expiration(time.Now().Add(5*time.Minute)).
			Claim("scope", "eb:pull eb:kill-report")
	}
	cases := []struct {
		name   string
		header string
		token  string
		want   int
	}{
		{"valid", ServiceTokenHeader, tp.mint(t, svc), http.StatusNoContent},
		{"missing", "", "", http.StatusUnauthorized},
		{"service token in X-Access-Token", "X-Access-Token", tp.mint(t, svc), http.StatusUnauthorized},
		{"user (GM) audience", ServiceTokenHeader, tp.mint(t, func(b *jwt.Builder) *jwt.Builder {
			return svc(b).Audience([]string{tp.audience})
		}), http.StatusUnauthorized},
		{"other scope only", ServiceTokenHeader, tp.mint(t, func(b *jwt.Builder) *jwt.Builder {
			return svc(b).Claim("scope", "eb:pull")
		}), http.StatusUnauthorized},
		{"scope prefix is not the scope", ServiceTokenHeader, tp.mint(t, func(b *jwt.Builder) *jwt.Builder {
			return svc(b).Claim("scope", "eb:kill-reports")
		}), http.StatusUnauthorized},
		{"lives too long", ServiceTokenHeader, tp.mint(t, func(b *jwt.Builder) *jwt.Builder {
			return svc(b).Expiration(time.Now().Add(10 * time.Minute))
		}), http.StatusUnauthorized},
		{"no exp", ServiceTokenHeader, tp.mintNoExp(t, svcAud), http.StatusUnauthorized},
		{"expired", ServiceTokenHeader, tp.mint(t, func(b *jwt.Builder) *jwt.Builder {
			return svc(b).Expiration(time.Now().Add(-time.Minute))
		}), http.StatusUnauthorized},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/", nil)
			if c.header != "" {
				req.Header.Set(c.header, c.token)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != c.want {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, c.want, rec.Body)
			}
		})
	}

	// And the GM middleware never admits a service token, even in its own headers.
	gm := v.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Access-Token", tp.mint(t, svc))
	rec := httptest.NewRecorder()
	gm.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("GM middleware admitted a service token: %d", rec.Code)
	}
}

// mintNoExp signs a service-shaped token with no exp claim at all (jwx would
// otherwise accept it as never expiring).
func (tp *testProvider) mintNoExp(t *testing.T, aud string) string {
	t.Helper()
	tok, err := jwt.NewBuilder().Issuer(tp.issuer).Subject("lets-roll-test").Audience([]string{aud}).
		IssuedAt(time.Now()).Claim("scope", "eb:kill-report").Build()
	if err != nil {
		t.Fatalf("build token: %v", err)
	}
	signed, err := jwt.Sign(tok, jwt.WithKey(jwa.RS256, tp.signKey))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return string(signed)
}

func TestMiddleware_APIAudienceIsScopeChecked(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	const apiAud = "encounter-builder-test-api"
	v, err := NewVerifier(context.Background(), Config{Issuer: tp.issuer, Audience: tp.audience, APIAudience: apiAud, APIScope: "eb"})
	if err != nil {
		t.Fatal(err)
	}
	h := v.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if Subject(r.Context()) != "42" {
			t.Errorf("subject = %q", Subject(r.Context()))
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	api := func(scope string) string {
		return tp.mint(t, func(b *jwt.Builder) *jwt.Builder {
			return b.Audience([]string{apiAud}).Claim("scope", scope)
		})
	}
	spa := tp.mint(t, nil)
	other := tp.mint(t, func(b *jwt.Builder) *jwt.Builder { return b.Audience([]string{"encounter-builder-test-svc"}) })
	cases := []struct {
		name, method, token string
		want                int
	}{
		{"SPA token reads", http.MethodGet, spa, http.StatusNoContent},
		{"SPA token writes, no scope check", http.MethodPut, spa, http.StatusNoContent},
		{"read token reads", http.MethodGet, api("eb.read"), http.StatusNoContent},
		{"read token can't write", http.MethodPost, api("eb.read"), http.StatusForbidden},
		{"write token reads", http.MethodGet, api("eb.write"), http.StatusNoContent},
		{"write token deletes", http.MethodDelete, api("eb.write"), http.StatusNoContent},
		{"no scope", http.MethodGet, api(""), http.StatusForbidden},
		{"another app's scope", http.MethodGet, api("pt.read pt.write"), http.StatusForbidden},
		{"scope prefix is not the scope", http.MethodGet, api("eb.reader"), http.StatusForbidden},
		{"service audience", http.MethodGet, other, http.StatusUnauthorized},
	}
	for _, c := range cases {
		req := httptest.NewRequest(c.method, "/x", nil)
		req.Header.Set("X-Access-Token", c.token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s: %d, want %d (%s)", c.name, rec.Code, c.want, rec.Body)
		}
		if c.want == http.StatusForbidden && !strings.Contains(rec.Header().Get("WWW-Authenticate"), "insufficient_scope") {
			t.Errorf("%s: WWW-Authenticate = %q", c.name, rec.Header().Get("WWW-Authenticate"))
		}
		// The body is the contract (zf78): the RFC 6750 code, and the scope on a 403.
		if c.want == http.StatusForbidden || c.want == http.StatusUnauthorized {
			var body map[string]string
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			code, scope := "invalid_token", ""
			if c.want == http.StatusForbidden {
				code, scope = "insufficient_scope", "eb.read"
				if c.method != http.MethodGet {
					scope = "eb.write"
				}
			}
			if body["error"] != code || body["error_description"] == "" || body["scope"] != scope {
				t.Errorf("%s: body = %v", c.name, body)
			}
		}
	}
	// No SPA audience configured (local dev): another app's API or service token
	// still doesn't pass as an unscoped user token.
	open, err := NewVerifier(context.Background(), Config{Issuer: tp.issuer, APIAudience: apiAud, APIScope: "eb"})
	if err != nil {
		t.Fatal(err)
	}
	oh := open.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	for tokName, c := range map[string]struct {
		token string
		want  int
	}{
		"any SPA aud":   {spa, http.StatusNoContent},
		"own API token": {api("eb.read"), http.StatusNoContent},
		"another app's API token": {tp.mint(t, func(b *jwt.Builder) *jwt.Builder {
			return b.Audience([]string{"party-treasure-test-api"}).Claim("scope", "pt.read")
		}), http.StatusUnauthorized},
		"a service token": {other, http.StatusUnauthorized},
	} {
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.Header.Set("X-Access-Token", c.token)
		rec := httptest.NewRecorder()
		oh.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("no SPA audience, %s: %d, want %d", tokName, rec.Code, c.want)
		}
	}
	if _, err := NewVerifier(context.Background(), Config{Issuer: tp.issuer, APIAudience: apiAud}); err == nil {
		t.Error("an API audience without a scope prefix must be refused")
	}
}

func TestActor(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t)
	for name, c := range map[string]struct {
		act  any
		want string
	}{"impersonated": {map[string]any{"sub": "7"}, "7"}, "own": {nil, ""}, "junk": {"7", ""}} {
		raw := tp.mint(t, func(b *jwt.Builder) *jwt.Builder {
			if c.act != nil {
				b = b.Claim("act", c.act)
			}
			return b
		})
		tok, err := v.Verify(context.Background(), raw)
		if err != nil {
			t.Fatalf("%s: verify: %v", name, err)
		}
		if got := Actor(tok); got != c.want {
			t.Errorf("%s: Actor = %q, want %q", name, got, c.want)
		}
	}
}
