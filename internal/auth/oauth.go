// Package auth implements OAuth 2.1 Bearer JWT validation for the MCP server,
// per MCP spec 2025-06-18 and RFC 9728 (OAuth 2.0 Protected Resource Metadata).
package auth

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MicahParks/keyfunc/v3"
	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/sync/singleflight"

	"github.com/vibak-mutant/vedasila/internal/metrics"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
)

const (
	// ProtectedResourceMetadataPath is the well-known path defined by RFC 9728.
	ProtectedResourceMetadataPath = "/.well-known/oauth-protected-resource"

	// asMetaTTL is how long a fetched discovery document is served from cache.
	asMetaTTL = 10 * time.Minute

	// asMetaNegativeTTL is how long a failed fetch is remembered, so a dead
	// Keycloak is not hit by every incoming discovery request.
	asMetaNegativeTTL = 10 * time.Second

	// asMetaFetchTimeout bounds one discovery fetch including its retries.
	asMetaFetchTimeout = 10 * time.Second

	// asMetaMaxAttempts is the initial GET plus retries on transport errors,
	// 429 and 5xx.
	asMetaMaxAttempts = 3

	// asMetaRetryBase is the first backoff between discovery attempts.
	asMetaRetryBase = 200 * time.Millisecond

	// maxDiscoveryBytes caps the discovery document. Keycloak's is ~6 KB.
	maxDiscoveryBytes = 1 << 20
)

// Config controls OAuth behavior. If Enabled is false, the middleware falls
// back to x-api-key validation (legacy mode) so existing clients keep working
// during the migration window.
type Config struct {
	Enabled           bool
	Issuer            string   // e.g. https://id.example.org/realms/docs
	JWKSURL           string   // e.g. https://id.example.org/realms/docs/protocol/openid-connect/certs
	Audience          string   // canonical resource URL, e.g. https://kb.example.org/mcp
	RequiredScopes    []string // optional; empty means any authenticated user is allowed
	LegacyAPIKey      string   // fallback x-api-key; empty disables fallback
	ResourceURL       string   // canonical resource identifier for RFC 9728 metadata
	AuthorizationSrvs []string // authorization_servers list for RFC 9728
	// PersonalKeys checks the keys which readers made for themselves. It needs
	// Enabled. Nil gives such a key no meaning of its own.
	PersonalKeys PersonalKeys
}

// PersonalKeys accepts a personal key or returns an error of that package.
type PersonalKeys interface {
	Authenticate(ctx context.Context, token string) (*personalkey.Principal, error)
}

// Authenticator holds runtime state (JWKS cache + metadata proxy cache).
type Authenticator struct {
	cfg                 Config
	resourceMetadataURL string
	keyfunc             jwt.Keyfunc
	httpClient          *http.Client
	now                 func() time.Time
	retryBase           time.Duration

	// Discovery proxy cache. Reads take the read lock only; the upstream
	// fetch runs outside any lock, deduplicated by asMetaGroup.
	asMetaMu       sync.RWMutex
	asMetaCache    []byte
	asMetaExpires  time.Time
	asMetaErr      error
	asMetaErrUntil time.Time
	asMetaGroup    singleflight.Group
}

// New constructs an Authenticator, fetching JWKS immediately so misconfiguration
// fails fast at startup rather than at first request.
func New(ctx context.Context, cfg Config) (*Authenticator, error) {
	a := &Authenticator{
		cfg:        cfg,
		httpClient: &http.Client{Timeout: asMetaFetchTimeout},
		now:        time.Now,
		retryBase:  asMetaRetryBase,
	}

	if !cfg.Enabled {
		return a, nil
	}

	if cfg.Issuer == "" || cfg.JWKSURL == "" || cfg.Audience == "" {
		return nil, fmt.Errorf("auth: OAUTH_ENABLED=true but ISSUER/JWKS_URL/AUDIENCE are required")
	}

	a.resourceMetadataURL = protectedResourceMetadataURL(cfg.ResourceURL)
	if a.resourceMetadataURL == "" {
		slog.WarnContext(ctx, "oauth resource_metadata unavailable: check OAUTH_RESOURCE_URL or its OAUTH_AUDIENCE default")
	}

	kf, err := keyfunc.NewDefaultCtx(ctx, []string{cfg.JWKSURL})
	if err != nil {
		return nil, fmt.Errorf("auth: failed to fetch JWKS from %s: %w", cfg.JWKSURL, err)
	}
	a.keyfunc = kf.Keyfunc

	slog.InfoContext(ctx, "oauth enabled", "scopes", cfg.RequiredScopes)
	return a, nil
}

// Middleware wraps an HTTP handler with authentication. When OAuth is disabled,
// only the legacy x-api-key path is used. When OAuth is enabled, the server
// accepts either a valid Bearer JWT OR a valid x-api-key — this hybrid mode
// lets non-interactive service accounts (that can't complete a browser OAuth
// flow) keep working while interactive clients are migrated to per-user JWTs.
func (a *Authenticator) Middleware(next http.Handler) http.Handler {
	if !a.cfg.Enabled {
		return legacyAPIKeyMiddleware(a.cfg.LegacyAPIKey, next)
	}

	apiKeyBytes := []byte(a.cfg.LegacyAPIKey)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.cfg.PersonalKeys != nil && personalkey.Claimed(r.Header.Values("X-Api-Key")...) {
			a.personalKey(w, r, next)
			return
		}

		// Service accounts can authenticate with the legacy API key.
		if provided := r.Header.Get("x-api-key"); provided != "" && len(apiKeyBytes) > 0 {
			if subtle.ConstantTimeCompare([]byte(provided), apiKeyBytes) == 1 {
				ctx := context.WithValue(r.Context(), actorContextKey{}, ActorLegacyAPIKey)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
			slog.Warn("legacy x-api-key rejected", "remote", r.RemoteAddr)
			a.unauthorized(w, r, "invalid api key", "invalid_token")
			return
		}

		// OAuth 2.1 Bearer JWT path.
		authHeader := r.Header.Get("Authorization")
		if authHeader == "" {
			// RFC 6750 §3.1: a request without credentials gets a bare
			// challenge, no error code — the client simply has to log in.
			a.unauthorized(w, r, reasonNoCredentials, "")
			return
		}
		// The auth scheme is case-insensitive (RFC 7235 §2.1). Another scheme
		// (Basic, ...) carries no Bearer credentials at all, so per RFC 6750
		// §3.1 it gets the same bare challenge as a missing header.
		scheme, raw, _ := strings.Cut(authHeader, " ")
		if !strings.EqualFold(scheme, "Bearer") {
			a.unauthorized(w, r, "authorization scheme is not Bearer", "")
			return
		}
		raw = strings.TrimSpace(raw)

		claims, err := a.Authorize(raw)
		if errors.Is(err, ErrInsufficientScope) {
			a.forbidden(w, r, "insufficient_scope")
			return
		}
		if err != nil {
			a.unauthorized(w, r, "invalid bearer token", "invalid_token")
			return
		}

		ctx := context.WithValue(r.Context(), claimsContextKey{}, claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// personalKey answers a request which carries a personal key. That key decides
// alone: no other credential widens it, and it never falls back to one.
func (a *Authenticator) personalKey(w http.ResponseWriter, r *http.Request, next http.Handler) {
	refuse := func(status int, code string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"error":%q}`, code)
	}
	keys := r.Header.Values("X-Api-Key")
	if len(keys) > 1 || len(r.Header.Values("Authorization")) > 0 {
		metrics.PersonalKeyChecks.WithLabelValues("conflict").Inc()
		slog.WarnContext(r.Context(), "personal key beside another credential refused")
		refuse(http.StatusBadRequest, "conflicting_credentials")
		return
	}
	principal, err := a.cfg.PersonalKeys.Authenticate(r.Context(), keys[0])
	if errors.Is(err, personalkey.ErrUnavailable) {
		w.Header().Set("Retry-After", "5")
		refuse(http.StatusServiceUnavailable, "unavailable")
		return
	}
	if err != nil {
		a.unauthorized(w, r, "personal key refused", "invalid_token")
		return
	}
	ctx := context.WithValue(personalkey.NewContext(r.Context(), principal), actorContextKey{}, "personal-key:"+principal.KeyID)
	next.ServeHTTP(w, r.WithContext(ctx))
}

// Claims are the JWT claims the middleware validates and attaches to the
// request context; read them with ClaimsFromContext.
type Claims struct {
	jwt.RegisteredClaims
	Scope             string   `json:"scope,omitempty"`
	PreferredUsername string   `json:"preferred_username,omitempty"`
	Email             string   `json:"email,omitempty"`
	Groups            []string `json:"groups,omitempty"`
}

// ErrInsufficientScope refuses a valid token which lacks a required scope.
var ErrInsufficientScope = errors.New("insufficient scope")

// Authorize applies the rules of the MCP endpoint to an access token: issuer,
// signature, audience, lifetime and required scopes. The sign-in of the web
// interface uses it too, so that it cannot admit anybody /mcp would refuse. An
// error can quote claims and must not be logged.
func (a *Authenticator) Authorize(raw string) (*Claims, error) {
	if !a.cfg.Enabled {
		return nil, errors.New("oauth is not enabled")
	}
	claims, err := a.validate(raw)
	if err != nil {
		return nil, err
	}
	if !hasAllScopes(claims, a.cfg.RequiredScopes) {
		return nil, ErrInsufficientScope
	}
	return claims, nil
}

func (a *Authenticator) validate(raw string) (*Claims, error) {
	token, err := jwt.ParseWithClaims(raw, &Claims{}, a.keyfunc,
		jwt.WithValidMethods([]string{"RS256", "RS384", "RS512"}),
		jwt.WithIssuer(a.cfg.Issuer),
		// RFC 8707 audience check — Keycloak ships aud via Audience Protocol Mapper.
		jwt.WithAudience(a.cfg.Audience),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(30*time.Second),
	)
	if err != nil {
		return nil, fmt.Errorf("jwt parse: %w", err)
	}
	claims, ok := token.Claims.(*Claims)
	if !ok || !token.Valid {
		return nil, errors.New("invalid claims")
	}
	return claims, nil
}

func hasAllScopes(claims *Claims, required []string) bool {
	present := strings.Fields(claims.Scope)
	lookup := make(map[string]struct{}, len(present))
	for _, s := range present {
		lookup[s] = struct{}{}
	}
	for _, r := range required {
		if _, ok := lookup[r]; !ok {
			return false
		}
	}
	return true
}

type claimsContextKey struct{}
type actorContextKey struct{}

// Sentinel actor labels for non-JWT auth paths.
const (
	ActorLegacyAPIKey = "legacy-api-key"
	ActorAnonymous    = "anonymous"
)

// ClaimsFromContext returns the JWT claims attached by the middleware, if any.
func ClaimsFromContext(ctx context.Context) (*Claims, bool) {
	c, ok := ctx.Value(claimsContextKey{}).(*Claims)
	return c, ok
}

// ActorFromContext returns a displayable identity string for the principal
// that made the current request. Priority:
//
//  1. preferred_username claim (e.g. "demo-editor") from OAuth JWT
//  2. email claim
//  3. sub claim
//  4. explicit actor string set by the x-api-key branch or a personal key
//  5. "anonymous" (auth disabled / no credentials)
//
// Used by write-path handlers to log and attribute mutations.
func ActorFromContext(ctx context.Context) string {
	if c, ok := ClaimsFromContext(ctx); ok && c != nil {
		switch {
		case c.PreferredUsername != "":
			return c.PreferredUsername
		case c.Email != "":
			return c.Email
		case c.Subject != "":
			return c.Subject
		}
	}
	if s, ok := ctx.Value(actorContextKey{}).(string); ok && s != "" {
		return s
	}
	return ActorAnonymous
}

// unauthorized answers 401. An empty errorCode omits the error attribute,
// as RFC 6750 §3.1 requires when the request carried no credentials.
//
// A request with no credentials at all is logged at Debug: it is the first
// step in OAuth resource discovery. Invalid credentials are logged at Warn.
func (a *Authenticator) unauthorized(w http.ResponseWriter, r *http.Request, reason, errorCode string) {
	level := slog.LevelWarn
	if reason == reasonNoCredentials {
		level = slog.LevelDebug
	}
	slog.Log(r.Context(), level, "auth rejected", "remote", r.RemoteAddr, "reason", reason, "path", r.URL.Path)
	w.Header().Set("WWW-Authenticate", a.challenge(errorCode))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
}

func (a *Authenticator) forbidden(w http.ResponseWriter, r *http.Request, errorCode string) {
	slog.Warn("auth forbidden", "remote", r.RemoteAddr, "error", errorCode, "path", r.URL.Path)
	w.Header().Set("WWW-Authenticate", a.challenge(errorCode))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte(`{"error":"forbidden"}`))
}

// challenge builds the WWW-Authenticate value; errorCode may be empty.
func (a *Authenticator) challenge(errorCode string) string {
	var b strings.Builder
	b.WriteString(`Bearer realm="vedasila"`)
	if errorCode != "" {
		fmt.Fprintf(&b, `, error="%s"`, errorCode)
	}
	if a.resourceMetadataURL != "" {
		fmt.Fprintf(&b, `, resource_metadata=%q`, a.resourceMetadataURL)
	}
	return b.String()
}

func protectedResourceMetadataURL(resource string) string {
	u, err := url.Parse(resource)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") ||
		u.User != nil || strings.Contains(resource, "#") || strings.HasSuffix(u.Host, ":") {
		return ""
	}
	// RFC 9728 §1.2 requires HTTPS. Plain HTTP is for local runs with a
	// literal loopback address, never a hostname that requires resolution.
	if u.Scheme == "http" && !net.ParseIP(u.Hostname()).IsLoopback() {
		return ""
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return ""
		}
	}
	// The public mux serves metadata at the root and for the /mcp route.
	switch u.Path {
	case "/":
		u.Path = ""
	case "", "/mcp":
	default:
		return ""
	}
	if !validResourceQuery(u.RawQuery) {
		return ""
	}

	// RFC 9728 §3.1 inserts the well-known path before the resource path
	// and query. Preserve the escaped path and raw query byte for byte.
	if u.RawPath != "" {
		u.RawPath = ProtectedResourceMetadataPath + u.RawPath
	}
	u.Path = ProtectedResourceMetadataPath + u.Path
	return u.String()
}

func validResourceQuery(raw string) bool {
	// net/url preserves RawQuery verbatim, so check percent escapes and the
	// RFC 3986 query alphabet before copying it into the challenge.
	if _, err := url.QueryUnescape(raw); err != nil {
		return false
	}
	return strings.IndexFunc(raw, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			strings.ContainsRune("-._~!$&'()*+,;=:@/?%", r))
	}) == -1
}

// reasonNoCredentials marks a request that carried neither a token nor a key.
const reasonNoCredentials = "no credentials"

// legacyAPIKeyMiddleware is the pre-OAuth x-api-key path kept for backward compat.
func legacyAPIKeyMiddleware(apiKey string, next http.Handler) http.Handler {
	if apiKey == "" {
		return next
	}
	apiKeyBytes := []byte(apiKey)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		provided := []byte(r.Header.Get("x-api-key"))
		if subtle.ConstantTimeCompare(provided, apiKeyBytes) != 1 {
			// Same split as Authenticator.unauthorized: absent key — Debug.
			if len(provided) == 0 {
				slog.Debug("unauthorized request", "remote", r.RemoteAddr, "reason", reasonNoCredentials)
			} else {
				slog.Warn("unauthorized request", "remote", r.RemoteAddr, "reason", "invalid api key")
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"Unauthorized"}`))
			return
		}
		ctx := context.WithValue(r.Context(), actorContextKey{}, ActorLegacyAPIKey)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// ProtectedResourceMetadata serves RFC 9728 discovery JSON at
// /.well-known/oauth-protected-resource so MCP clients can discover the
// authorization server. Always mounted, even when OAuth is disabled, so the
// endpoint is ready to use as soon as OAUTH_ENABLED is flipped on.
func (a *Authenticator) ProtectedResourceMetadata() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{
			"resource":                 a.cfg.ResourceURL,
			"authorization_servers":    a.cfg.AuthorizationSrvs,
			"bearer_methods_supported": []string{"header"},
			"scopes_supported":         a.cfg.RequiredScopes,
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	})
}

// AuthorizationServerMetadata proxies the Keycloak OpenID Connect discovery
// document at /.well-known/oauth-authorization-server. MCP clients (including
// Claude Code) fetch this path directly on the resource server instead of
// following the authorization_servers list from RFC 9728, so we have to host
// a copy. Response is cached for 10 minutes to avoid hammering Keycloak; while
// Keycloak is unreachable the last good copy keeps being served.
func (a *Authenticator) AuthorizationServerMetadata() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := a.fetchAuthServerMetadata(r.Context())
		if err != nil {
			slog.Error("failed to proxy auth server metadata")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"metadata unavailable"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=300")
		_, _ = w.Write(body)
	})
}

// fetchAuthServerMetadata returns the discovery document from cache, fetching
// it when expired. Concurrent misses share one upstream request; a failed
// fetch falls back to the stale copy (stale-while-error) and is remembered
// for asMetaNegativeTTL so callers do not queue up behind a dead Keycloak.
func (a *Authenticator) fetchAuthServerMetadata(ctx context.Context) ([]byte, error) {
	if body, ok, err := a.cachedAuthServerMetadata(); ok {
		return body, err
	}

	ch := a.asMetaGroup.DoChan("as-meta", func() (any, error) {
		// A flight that finished just before this one may have refreshed it.
		if body, ok, err := a.cachedAuthServerMetadata(); ok {
			return body, err
		}
		// The fetch is shared by every waiter, so it must not die with the
		// request that happened to start it.
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), asMetaFetchTimeout)
		defer cancel()
		body, err := a.fetchDiscovery(fctx)

		a.asMetaMu.Lock()
		defer a.asMetaMu.Unlock()
		if err != nil {
			a.asMetaErr = err
			a.asMetaErrUntil = a.now().Add(asMetaNegativeTTL)
			if len(a.asMetaCache) > 0 {
				slog.Warn("auth server metadata refresh failed, serving stale copy")
				return a.asMetaCache, nil
			}
			return nil, err
		}
		a.asMetaCache = body
		a.asMetaExpires = a.now().Add(asMetaTTL)
		a.asMetaErr = nil
		a.asMetaErrUntil = time.Time{}
		return body, nil
	})
	select {
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.([]byte), nil
	case <-ctx.Done():
		// This caller gave up; the shared fetch carries on for the others.
		return nil, fmt.Errorf("wait for oidc discovery: %w", ctx.Err())
	}
}

// cachedAuthServerMetadata answers from cache when it can: a fresh copy, or —
// inside the negative-TTL window after a failure — the stale copy or the
// remembered error. ok is false when an upstream fetch is needed.
func (a *Authenticator) cachedAuthServerMetadata() (body []byte, ok bool, err error) {
	a.asMetaMu.RLock()
	defer a.asMetaMu.RUnlock()
	now := a.now()
	if len(a.asMetaCache) > 0 && now.Before(a.asMetaExpires) {
		return a.asMetaCache, true, nil
	}
	if a.asMetaErr != nil && now.Before(a.asMetaErrUntil) {
		if len(a.asMetaCache) > 0 {
			return a.asMetaCache, true, nil
		}
		return nil, true, a.asMetaErr
	}
	return nil, false, nil
}

// fetchDiscovery GETs the issuer's OpenID configuration, retrying transport
// errors, 429 and 5xx.
func (a *Authenticator) fetchDiscovery(ctx context.Context) ([]byte, error) {
	if a.cfg.Issuer == "" {
		return nil, errors.New("fetch oidc discovery: issuer not configured")
	}
	discoveryURL := strings.TrimRight(a.cfg.Issuer, "/") + "/.well-known/openid-configuration"

	var lastErr error
	for attempt := range asMetaMaxAttempts {
		if attempt > 0 {
			timer := time.NewTimer(a.retryBase << (attempt - 1))
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return nil, fmt.Errorf("fetch oidc discovery %s: cancelled after %v: %w", discoveryURL, lastErr, ctx.Err())
			}
		}
		body, retry, err := a.getDiscovery(ctx, discoveryURL)
		if err == nil {
			return body, nil
		}
		lastErr = err
		if !retry {
			break
		}
	}
	return nil, fmt.Errorf("fetch oidc discovery %s: %w", discoveryURL, lastErr)
}

// getDiscovery performs one GET; retry reports whether the failure is worth
// another attempt.
func (a *Authenticator) getDiscovery(ctx context.Context, discoveryURL string) (body []byte, retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, discoveryURL, nil)
	if err != nil {
		return nil, false, fmt.Errorf("build request: %w", err)
	}
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return nil, ctx.Err() == nil, fmt.Errorf("request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		retry = resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		return nil, retry, fmt.Errorf("upstream status %d", resp.StatusCode)
	}
	// Read one byte past the cap to tell a full document from a cut-off one.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxDiscoveryBytes+1))
	if err != nil {
		return nil, true, fmt.Errorf("read body: %w", err)
	}
	if len(raw) > maxDiscoveryBytes {
		return nil, false, fmt.Errorf("discovery document exceeds %d bytes", maxDiscoveryBytes)
	}
	return raw, false, nil
}
