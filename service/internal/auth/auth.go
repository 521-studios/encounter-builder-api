// Package auth verifies the RS256 bearer access tokens minted by the lets-roll
// OIDC provider. It is app-level authorization on top of the Function URL's
// AWS_IAM/CloudFront-OAC network gate: the JWT proves *which user* is calling.
//
// The signing keys are fetched from the provider's JWKS (discovered from its
// issuer's /.well-known/openid-configuration) and cached with periodic refresh,
// so key rotation is picked up without a redeploy and verification is offline
// on the request path.
package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/lestrrat-go/jwx/v2/jwt"
)

type ctxKey string

const (
	subjectKey  ctxKey = "oidc.subject"
	tokenKey    ctxKey = "oidc.token"
	rawTokenKey ctxKey = "oidc.raw"
)

// Config configures a Verifier.
type Config struct {
	// Issuer is the OIDC issuer, e.g. https://auth.staging.521studios.com.
	// It is both the discovery base and the expected `iss` claim.
	Issuer string
	// Audience, when non-empty, is the required `aud` claim (the SPA client_id,
	// e.g. encounter-builder-web). Empty accepts any audience.
	Audience string
	// APIAudience, when non-empty, is also accepted as `aud`: a token minted
	// from a user's API token (PAT), e.g. encounter-builder-staging-api
	// (public-api.md). Such a token is scope-checked; see APIScope.
	APIAudience string
	// APIScope prefixes the scopes an APIAudience token must carry: GET and
	// HEAD need <APIScope>.read or <APIScope>.write, anything else
	// <APIScope>.write. SPA tokens (Audience) aren't scope-checked.
	APIScope string
	// JWKSURL overrides discovery (mainly for tests). Empty = discover from Issuer.
	JWKSURL string
	// HTTPClient is used for discovery + JWKS fetch. nil = a client with fetchTimeout.
	HTTPClient *http.Client
}

// fetchTimeout bounds every fetch from the provider. The cache's background refresh
// has no other deadline, and while it hangs, cache.Get waits for it whatever the
// request's ctx says (p21g).
const fetchTimeout = 3 * time.Second

// keysTimeout bounds a request's whole wait for the keys, discovery and retries included.
const keysTimeout = 5 * time.Second

// startupTimeout bounds NewVerifier's fetches together. Lambda kills an init at 10s, and
// api.BuildConfig makes up to two Verifiers in a row before its other startup work (fk0w).
const startupTimeout = 2 * time.Second

// Verifier validates bearer tokens against a cached JWKS. jwksURL is resolved
// via OIDC discovery and may be empty until the first authed request if the
// provider was unreachable at startup (see NewVerifier).
//
// sem is a 1-slot channel: holding the slot is what owns jwksURL and interim. A channel, not
// a Mutex, so a request queued behind a slow discovery gives up on its OWN ctx
// rather than waiting out the holder's fetch (and sync.Once can't retry).
type Verifier struct {
	issuer      string
	audience    string
	apiAudience string
	apiScope    string
	httpClient  *http.Client
	cache       *jwk.Cache
	sem         chan struct{}
	jwksURL     string
	interim     jwk.Set // held by sem; used while cache is empty (fetchKeys)
}

// NewVerifier returns a Verifier for the issuer. With Config.JWKSURL set it
// registers that URL directly (tests); otherwise it discovers the JWKS from the
// issuer.
//
// OIDC discovery is NOT a fatal startup dependency: a transient provider outage
// (e.g. lets-roll staging's nightly scale-to-zero) would otherwise crash every
// Lambda cold start into a 502 at the edge. A startup discovery failure is
// logged and deferred to the first authed request, which retries; the public
// /healthz and the SigV4 service-release path never touch the provider. JWKS
// warming is likewise best-effort.
func NewVerifier(ctx context.Context, cfg Config) (*Verifier, error) {
	if cfg.Issuer == "" {
		return nil, errors.New("auth: Issuer is required")
	}
	if cfg.APIAudience != "" && cfg.APIScope == "" {
		return nil, errors.New("auth: APIAudience needs an APIScope")
	}
	if cfg.Audience == "" {
		slog.Warn("auth: no Audience configured — access tokens for any client will be accepted")
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: fetchTimeout}
	}
	// The JWKS cache's background refresh goroutine lives for the ctx passed to
	// NewCache. Callers hand us a short startup-timeout ctx, which would kill that
	// goroutine ~30s after boot and freeze key rotation — so detach it (keep
	// values, drop the deadline). The startup fetches keep a deadline (startupTimeout).
	v := &Verifier{
		issuer:      cfg.Issuer,
		audience:    cfg.Audience,
		apiAudience: cfg.APIAudience,
		apiScope:    cfg.APIScope,
		httpClient:  httpClient,
		cache:       jwk.NewCache(context.WithoutCancel(ctx)),
		sem:         make(chan struct{}, 1),
	}

	ctx, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()
	var err error
	jwksURL := cfg.JWKSURL
	if jwksURL != "" {
		if err := v.register(jwksURL); err != nil {
			return nil, err
		}
	} else if jwksURL, err = v.resolve(ctx); err != nil {
		slog.Warn("auth: OIDC discovery failed at startup; will retry on first authed request",
			"issuer", cfg.Issuer, "err", err)
	}

	// Best-effort warm when the jwks url is known, so a healthy boot serves the
	// first authed request without a fetch stall. A blip is fine — the first
	// authed request triggers the fetch; a persistent failure is a 503 there.
	if jwksURL != "" {
		if _, err := v.cache.Refresh(ctx, jwksURL); err != nil {
			slog.Warn("auth: initial JWKS fetch failed; will retry on first request",
				"jwks", jwksURL, "err", err)
		}
	}

	return v, nil
}

// register adds jwksURL to the cache and records it. The caller holds v.sem
// (resolve) or runs at init before the Verifier is shared.
func (v *Verifier) register(jwksURL string) error {
	if err := v.cache.Register(jwksURL,
		jwk.WithHTTPClient(v.httpClient),
		jwk.WithMinRefreshInterval(15*time.Minute),
	); err != nil {
		return fmt.Errorf("auth: register jwks: %w", err)
	}
	v.jwksURL = jwksURL
	return nil
}

// resolve returns the jwks url, discovering and registering it on first need.
func (v *Verifier) resolve(ctx context.Context) (string, error) {
	select {
	case v.sem <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	defer func() { <-v.sem }()
	if v.jwksURL != "" {
		return v.jwksURL, nil
	}
	jwksURL, err := discoverJWKS(ctx, v.httpClient, v.issuer)
	if err != nil {
		return "", err
	}
	if err := v.register(jwksURL); err != nil {
		return "", err
	}
	return v.jwksURL, nil
}

// discoverJWKS reads jwks_uri from the issuer's OIDC discovery document.
func discoverJWKS(ctx context.Context, client *http.Client, issuer string) (string, error) {
	url := strings.TrimRight(issuer, "/") + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("auth: discovery %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("auth: discovery %s: status %d", url, resp.StatusCode)
	}
	var doc struct {
		JWKSURI string `json:"jwks_uri"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return "", fmt.Errorf("auth: decode discovery: %w", err)
	}
	if doc.JWKSURI == "" {
		return "", fmt.Errorf("auth: discovery %s has no jwks_uri", url)
	}
	return doc.JWKSURI, nil
}

// errNoKeys: the provider's keys can't be had, so the token was never judged.
var errNoKeys = errors.New("auth: jwks unavailable")

// keys returns the provider's keys. It retries for about a second, because the
// auth service answers a burst with 429 (jwje).
func (v *Verifier) keys(ctx context.Context) (jwk.Set, error) {
	ctx, cancel := context.WithTimeout(ctx, keysTimeout)
	defer cancel()
	for wait := 100 * time.Millisecond; ; wait *= 3 {
		set, err := v.fetchKeys(ctx)
		if err == nil || wait > time.Second {
			return set, err
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, err
		}
	}
}

func (v *Verifier) fetchKeys(ctx context.Context) (jwk.Set, error) {
	jwksURL, err := v.resolve(ctx)
	if err != nil {
		return nil, err
	}
	if set, err := v.cache.Get(ctx, jwksURL); err == nil {
		return set, nil
	}
	// Get never fetches again after a failed first fetch; it stays empty until the
	// background refresh, at least 15 minutes later. Fetch our own set to use until
	// then. Not cache.Refresh: each failed one adds another background refresh for good.
	select {
	case v.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-v.sem }()
	if v.interim == nil {
		set, err := fetchJWKS(ctx, v.httpClient, jwksURL)
		if err != nil {
			return nil, err
		}
		v.interim = set
	}
	return v.interim, nil
}

func fetchJWKS(ctx context.Context, client *http.Client, url string) (jwk.Set, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("auth: jwks %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("auth: jwks %s: status %d", url, resp.StatusCode)
	}
	return jwk.ParseReader(resp.Body)
}

// Verify parses and validates a raw bearer token, enforcing signature (against
// the current JWKS), issuer, expiry, and — when configured — audience.
func (v *Verifier) Verify(ctx context.Context, raw string) (jwt.Token, error) {
	return v.verify(ctx, raw, v.audience)
}

// verify is Verify with the audience given per call, so one Verifier (one JWKS
// cache) serves both the GM audience and the service audience when they share
// an issuer.
func (v *Verifier) verify(ctx context.Context, raw, audience string) (jwt.Token, error) {
	set, err := v.keys(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errNoKeys, err)
	}
	opts := []jwt.ParseOption{
		jwt.WithKeySet(set),
		jwt.WithValidate(true),
		jwt.WithIssuer(v.issuer),
		jwt.WithAcceptableSkew(30 * time.Second),
	}
	if audience != "" {
		opts = append(opts, jwt.WithAudience(audience))
	}
	tok, err := jwt.ParseString(raw, opts...)
	if err != nil {
		return nil, err
	}
	// An ID token has the same iss, aud and key; only it has azp. It travels in the
	// sign-out URL (id_token_hint), so it must not work as a bearer (29nkw).
	if _, ok := tok.Get("azp"); ok {
		return nil, errors.New("auth: an ID token is not a bearer token")
	}
	return tok, nil
}

// ServiceTokenHeader carries a service (client-credentials) token. User tokens
// never ride here, and service tokens never ride in X-Access-Token or
// Authorization (auth-service.md, "Service tokens").
const ServiceTokenHeader = "X-Service-Token"

// maxServiceTTL caps a service token's remaining lifetime: issuers mint them
// with exp <= 5 min, and EB allows the same 30 s skew it allows on exp.
const maxServiceTTL = 5*time.Minute + 30*time.Second

// ServiceMiddleware admits only a service token from X-Service-Token whose aud is
// audience (encounter-builder-<env>-svc, never a SPA client id) and whose scope
// includes scope. A longer-lived token is refused, so a stolen one is good for
// one kind of call for at most a few minutes. Fails closed. The
// verified token is on the context (Token); its sub is a client id, not a user,
// so Subject() stays "" here: never read Token().Subject() as a GM on these routes.
func (v *Verifier) ServiceMiddleware(audience, scope string) func(http.Handler) http.Handler {
	if audience == "" || scope == "" {
		panic("auth: ServiceMiddleware needs an audience and a scope")
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw := strings.TrimSpace(r.Header.Get(ServiceTokenHeader))
			if raw == "" {
				writeUnauthorized(w, "missing service token")
				return
			}
			tok, err := v.verify(r.Context(), raw, audience)
			// jwx accepts a token with no exp at all; a service token must have one.
			if err == nil && tok.Expiration().IsZero() {
				err = errors.New("service token has no exp")
			}
			if err == nil && time.Until(tok.Expiration()) > maxServiceTTL {
				err = errors.New("service token lives longer than 5 minutes")
			}
			if err == nil && !hasScope(tok, scope) {
				err = fmt.Errorf("service token lacks scope %q", scope)
			}
			if err != nil {
				slog.Warn("auth: service token rejected", "err", err)
				writeRejected(w, err, "invalid service token")
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), tokenKey, tok)))
		})
	}
}

// hasScope reads the RFC 9068 space-delimited `scope` claim.
func hasScope(tok jwt.Token, want string) bool {
	s, _ := tok.PrivateClaims()["scope"].(string)
	return slices.Contains(strings.Fields(s), want)
}

// Middleware requires a valid bearer token on every wrapped request and stashes
// the verified subject + token on the request context. It fails closed: any
// missing/invalid token is a 401, and a 503 if the provider's keys can't be had.
func (v *Verifier) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := bearerToken(r)
		if raw == "" {
			writeUnauthorized(w, "missing bearer token")
			return
		}
		tok, err := v.verify(r.Context(), raw, "") // aud is checked below, against the allowlist
		if err == nil && !v.audienceOK(tok) {
			err = fmt.Errorf("aud %v not accepted", tok.Audience())
		}
		if err != nil {
			slog.Warn("auth: token rejected", "err", err)
			writeRejected(w, err, "invalid token")
			return
		}
		if need := v.missingScope(tok, r.Method); need != "" {
			// RFC 6750 §3.1: authenticated, but the token can't do this.
			w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="`+need+`"`)
			writeAuthError(w, http.StatusForbidden, "insufficient_scope", "this API token needs the "+need+" scope", need)
			return
		}
		if a := Actor(tok); a != "" && r.Method != http.MethodGet && r.Method != http.MethodHead {
			// impersonation.md: writes made while impersonating name the real actor.
			slog.Info("impersonated write", "act", a, "sub", tok.Subject(), "method", r.Method, "path", r.URL.Path)
		}
		ctx := context.WithValue(r.Context(), subjectKey, tok.Subject())
		ctx = context.WithValue(ctx, tokenKey, tok)
		ctx = WithRawToken(ctx, raw)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// audienceOK: the token is for the SPA (Audience) or, when configured, the user
// API audience. An empty Audience (local dev) accepts any aud except another
// app's API or service audience: those would otherwise pass here as unscoped,
// full-rights user tokens.
func (v *Verifier) audienceOK(tok jwt.Token) bool {
	aud := tok.Audience()
	if v.apiAudience != "" && slices.Contains(aud, v.apiAudience) {
		return true
	}
	if v.audience != "" {
		return slices.Contains(aud, v.audience)
	}
	return !slices.ContainsFunc(aud, func(a string) bool {
		return strings.HasSuffix(a, "-api") || strings.HasSuffix(a, "-svc")
	})
}

// missingScope returns the scope an API-audience token lacks for method, or ""
// when it may go ahead. Tokens for any other audience (the SPA's) aren't
// scope-checked: they carry the user's full rights (public-api.md, decision 3).
// Role checks (GM of the game, owner of the module) apply to both, unchanged.
func (v *Verifier) missingScope(tok jwt.Token, method string) string {
	if v.apiAudience == "" || !slices.Contains(tok.Audience(), v.apiAudience) {
		return ""
	}
	write := v.apiScope + ".write"
	if hasScope(tok, write) {
		return ""
	}
	if read := v.apiScope + ".read"; (method == http.MethodGet || method == http.MethodHead) && hasScope(tok, read) {
		return ""
	}
	if method == http.MethodGet || method == http.MethodHead {
		return v.apiScope + ".read"
	}
	return write
}

// Optional lets a request with no token through with no subject (r8kxw: reading an
// example module signed out). One with a token is Middleware's: a refused token is a
// 401, never a visit as nobody.
func (v *Verifier) Optional(next http.Handler) http.Handler {
	checked := v.Middleware(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if bearerToken(r) == "" {
			next.ServeHTTP(w, r)
			return
		}
		checked.ServeHTTP(w, r)
	})
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(h) > len(prefix) && strings.EqualFold(h[:len(prefix)], prefix) {
		return strings.TrimSpace(h[len(prefix):])
	}
	// Fallback: behind CloudFront Lambda OAC the viewer's Authorization header is
	// overwritten by the OAC SigV4 signature, so the bearer can't ride there. The
	// SPA forwards the raw OIDC JWT in X-Access-Token, which the CloudFront
	// origin-request-policy passes through untouched. The token is still fully
	// verified downstream, so this is transport only — no trust in the header.
	if t := strings.TrimSpace(r.Header.Get("X-Access-Token")); t != "" {
		return t
	}
	return ""
}

// writeRejected answers a token that failed verify: a 401, or a 503 when there
// were no keys to judge it by, as signing in again wouldn't help.
func writeRejected(w http.ResponseWriter, err error, msg string) {
	if errors.Is(err, errNoKeys) {
		writeAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "couldn't check your sign-in; try again in a moment", "")
		return
	}
	writeUnauthorized(w, msg)
}

func writeUnauthorized(w http.ResponseWriter, msg string) {
	writeAuthError(w, http.StatusUnauthorized, "invalid_token", msg, "")
}

// writeAuthError is the auth error contract (public-api.md §2, zf78): `error`
// is the RFC 6750 code, `error_description` the human text, `scope` only on
// insufficient_scope. Clients read the body, since the Function URL renames
// WWW-Authenticate to x-amzn-remapped-www-authenticate.
func writeAuthError(w http.ResponseWriter, status int, code, desc, scope string) {
	body := map[string]string{"error": code, "error_description": desc}
	if scope != "" {
		body["scope"] = scope
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// Subject returns the verified user id (`sub`) from a request context, or "".
func Subject(ctx context.Context) string {
	s, _ := ctx.Value(subjectKey).(string)
	return s
}

// Token returns the verified token from a request context, or nil.
func Token(ctx context.Context) jwt.Token {
	t, _ := ctx.Value(tokenKey).(jwt.Token)
	return t
}

// Sees reports whether the token's `apps` claim names app (04mpl.6, 521-architect
// admin-app.md): which apps auth-service shows this person. No claim is an empty list.
func Sees(tok jwt.Token, app string) bool {
	if tok == nil {
		return false
	}
	v, _ := tok.Get("apps")
	list, _ := v.([]interface{})
	return slices.Contains(list, any(app))
}

// FromScript reports whether the token was traded for a personal token rather than
// given to one of our pages: only those are for an app's API audience.
func FromScript(tok jwt.Token) bool {
	return tok != nil && slices.ContainsFunc(tok.Audience(), func(a string) bool { return strings.HasSuffix(a, "-api") })
}

// Actor returns act.sub (RFC 8693) for an impersonation token, or "".
func Actor(tok jwt.Token) string {
	if tok == nil {
		return ""
	}
	v, _ := tok.Get("act")
	m, _ := v.(map[string]interface{})
	s, _ := m["sub"].(string)
	return s
}

// Admin reports whether the request is an administrator's own: not a service's, and not one
// acting as someone else. Personal API tokens carry no roles. As in Monster Lab.
func Admin(ctx context.Context) bool {
	tok := Token(ctx)
	if tok == nil || Actor(tok) != "" || tok.Subject() != Subject(ctx) {
		return false
	}
	roles, _ := tok.PrivateClaims()["roles"].([]any)
	return slices.Contains(roles, any("admin"))
}

// RawToken returns the verified request's original bearer string, for
// forwarding to lets-roll's /api/v1 on the user's behalf (campaign authZ).
func RawToken(ctx context.Context) string {
	s, _ := ctx.Value(rawTokenKey).(string)
	return s
}

// WithToken seeds the verified token the middleware sets, for tests of
// handlers that read auth.Token.
func WithToken(ctx context.Context, tok jwt.Token) context.Context {
	return context.WithValue(ctx, tokenKey, tok)
}

// WithSubject seeds the verified subject the middleware sets, for tests of
// handlers that read auth.Subject.
func WithSubject(ctx context.Context, sub string) context.Context {
	return context.WithValue(ctx, subjectKey, sub)
}

// WithRawToken seeds the bearer string the middleware sets. Exported so
// downstream packages (and their tests) can construct an authorized context.
func WithRawToken(ctx context.Context, raw string) context.Context {
	return context.WithValue(ctx, rawTokenKey, raw)
}
