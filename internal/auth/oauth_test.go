package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	testKID      = "test-key-1"
	testAudience = "https://docs.example.test/mcp"
	testScope    = "kb:read"
	testAPIKey   = "legacy-test-key"
)

type jwtFixture struct {
	key    *rsa.PrivateKey
	issuer string
	auth   *Authenticator
}

// newJWTFixture serves a JWKS with a freshly generated RSA key and builds an
// OAuth-enabled Authenticator against it.
func newJWTFixture(t *testing.T) *jwtFixture {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	jwks := map[string]any{"keys": []map[string]string{{
		"kty": "RSA",
		"kid": testKID,
		"use": "sig",
		"alg": "RS256",
		"n":   base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(jwks)
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel) // stops keyfunc's background refresh
	issuer := srv.URL + "/realms/test"
	a, err := New(ctx, Config{
		Enabled:        true,
		Issuer:         issuer,
		JWKSURL:        srv.URL + "/certs",
		Audience:       testAudience,
		RequiredScopes: []string{testScope},
		LegacyAPIKey:   testAPIKey,
		ResourceURL:    "https://docs.example.test/",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &jwtFixture{key: key, issuer: issuer, auth: a}
}

func (f *jwtFixture) claims() jwt.MapClaims {
	now := time.Now()
	return jwt.MapClaims{
		"iss":                f.issuer,
		"aud":                []string{testAudience, "account"},
		"sub":                "user-uuid",
		"preferred_username": "demo-editor",
		"scope":              "openid " + testScope,
		"iat":                now.Unix(),
		"exp":                now.Add(5 * time.Minute).Unix(),
	}
}

func (f *jwtFixture) signRS256(t *testing.T, c jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	tok.Header["kid"] = testKID
	s, err := tok.SignedString(f.key)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return s
}

func TestMiddlewareOAuth(t *testing.T) {
	f := newJWTFixture(t)

	with := func(mut func(jwt.MapClaims)) jwt.MapClaims {
		c := f.claims()
		mut(c)
		return c
	}
	hs256 := func() string {
		tok := jwt.NewWithClaims(jwt.SigningMethodHS256, f.claims())
		tok.Header["kid"] = testKID
		s, err := tok.SignedString([]byte("shared-secret"))
		if err != nil {
			t.Fatalf("sign HS256: %v", err)
		}
		return s
	}
	algNone := func() string {
		tok := jwt.NewWithClaims(jwt.SigningMethodNone, f.claims())
		s, err := tok.SignedString(jwt.UnsafeAllowNoneSignatureType)
		if err != nil {
			t.Fatalf("sign none: %v", err)
		}
		return s
	}

	tests := []struct {
		name       string
		header     map[string]string
		wantStatus int
		wantActor  string
		// wantError is the expected error attribute in WWW-Authenticate;
		// "-" means the attribute must be absent.
		wantError string
	}{
		{
			name:       "valid token",
			header:     map[string]string{"Authorization": "Bearer " + f.signRS256(t, f.claims())},
			wantStatus: http.StatusOK,
			wantActor:  "demo-editor",
		},
		{
			name:       "expired token",
			header:     map[string]string{"Authorization": "Bearer " + f.signRS256(t, with(func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Hour).Unix() }))},
			wantStatus: http.StatusUnauthorized,
			wantError:  "invalid_token",
		},
		{
			name:       "missing exp",
			header:     map[string]string{"Authorization": "Bearer " + f.signRS256(t, with(func(c jwt.MapClaims) { delete(c, "exp") }))},
			wantStatus: http.StatusUnauthorized,
			wantError:  "invalid_token",
		},
		{
			name:       "foreign audience",
			header:     map[string]string{"Authorization": "Bearer " + f.signRS256(t, with(func(c jwt.MapClaims) { c["aud"] = []string{"https://other.test/mcp"} }))},
			wantStatus: http.StatusUnauthorized,
			wantError:  "invalid_token",
		},
		{
			name:       "foreign issuer",
			header:     map[string]string{"Authorization": "Bearer " + f.signRS256(t, with(func(c jwt.MapClaims) { c["iss"] = "https://evil.test/realms/test" }))},
			wantStatus: http.StatusUnauthorized,
			wantError:  "invalid_token",
		},
		{
			name:       "HS256 token",
			header:     map[string]string{"Authorization": "Bearer " + hs256()},
			wantStatus: http.StatusUnauthorized,
			wantError:  "invalid_token",
		},
		{
			name:       "alg none token",
			header:     map[string]string{"Authorization": "Bearer " + algNone()},
			wantStatus: http.StatusUnauthorized,
			wantError:  "invalid_token",
		},
		{
			name:       "missing required scope",
			header:     map[string]string{"Authorization": "Bearer " + f.signRS256(t, with(func(c jwt.MapClaims) { c["scope"] = "openid" }))},
			wantStatus: http.StatusForbidden,
			wantError:  "insufficient_scope",
		},
		{
			name:       "valid x-api-key",
			header:     map[string]string{"x-api-key": testAPIKey},
			wantStatus: http.StatusOK,
			wantActor:  ActorLegacyAPIKey,
		},
		{
			name:       "invalid x-api-key",
			header:     map[string]string{"x-api-key": "wrong"},
			wantStatus: http.StatusUnauthorized,
			wantError:  "invalid_token",
		},
		{
			name:       "invalid x-api-key does not fall through to a valid token",
			header:     map[string]string{"x-api-key": "wrong", "Authorization": "Bearer " + f.signRS256(t, f.claims())},
			wantStatus: http.StatusUnauthorized,
			wantError:  "invalid_token",
		},
		{
			name:       "no credentials",
			header:     nil,
			wantStatus: http.StatusUnauthorized,
			wantError:  "-",
		},
		{
			name:       "non-bearer scheme",
			header:     map[string]string{"Authorization": "Basic dXNlcjpwYXNz"},
			wantStatus: http.StatusUnauthorized,
			wantError:  "-",
		},
		{
			name:       "lower-case bearer scheme",
			header:     map[string]string{"Authorization": "bearer " + f.signRS256(t, f.claims())},
			wantStatus: http.StatusOK,
			wantActor:  "demo-editor",
		},
		{
			name:       "upper-case bearer scheme",
			header:     map[string]string{"Authorization": "BEARER " + f.signRS256(t, f.claims())},
			wantStatus: http.StatusOK,
			wantActor:  "demo-editor",
		},
		{
			name:       "bearer scheme without token",
			header:     map[string]string{"Authorization": "Bearer"},
			wantStatus: http.StatusUnauthorized,
			wantError:  "invalid_token",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotActor string
			h := f.auth.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotActor = ActorFromContext(r.Context())
				w.WriteHeader(http.StatusOK)
			}))
			req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
			for k, v := range tt.header {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tt.wantStatus)
			}
			if tt.wantActor != "" && gotActor != tt.wantActor {
				t.Errorf("actor = %q, want %q", gotActor, tt.wantActor)
			}
			challenge := rec.Header().Get("WWW-Authenticate")
			switch tt.wantError {
			case "":
				if challenge != "" {
					t.Errorf("unexpected WWW-Authenticate on success: %q", challenge)
				}
			case "-":
				if !strings.HasPrefix(challenge, `Bearer realm="vedasila"`) {
					t.Errorf("WWW-Authenticate = %q, want a Bearer challenge", challenge)
				}
				if strings.Contains(challenge, "error=") {
					t.Errorf("challenge without Bearer credentials must carry no error code (RFC 6750 §3.1): %q", challenge)
				}
				if !strings.Contains(challenge, `resource_metadata="https://docs.example.test/.well-known/oauth-protected-resource"`) {
					t.Errorf("challenge lacks resource_metadata: %q", challenge)
				}
			default:
				if !strings.Contains(challenge, `error="`+tt.wantError+`"`) {
					t.Errorf("WWW-Authenticate = %q, want error=%q", challenge, tt.wantError)
				}
			}
		})
	}
}

// A shared key from before personal keys may hold their prefix further in.
func TestMiddlewareLegacyKeyWithPersonalPrefixInside(t *testing.T) {
	const legacy = "synthetic-" + personalToken
	f := newJWTFixture(t)
	bearer := "Bearer " + f.signRS256(t, f.claims())
	cfg := f.auth.cfg
	defer func() { f.auth.cfg = cfg }()
	for name, tc := range map[string]struct {
		keys    []string
		bearer  string
		status  int
		actor   string
		checked bool
	}{
		"alone":                        {keys: []string{legacy}, status: 200, actor: ActorLegacyAPIKey},
		"beside a bearer":              {keys: []string{legacy}, bearer: bearer, status: 200, actor: ActorLegacyAPIKey},
		"another value":                {keys: []string{legacy + "x"}, status: 401},
		"before a personal key":        {keys: []string{legacy, personalToken}, status: 400},
		"after a personal key":         {keys: []string{personalToken, legacy}, status: 400},
		"before a padded personal key": {keys: []string{legacy, " " + personalToken}, status: 400},
		"joined by a comma":            {keys: []string{legacy + "," + personalToken}, status: 401, checked: true},
		"joined by a space":            {keys: []string{legacy + " " + personalToken}, status: 401, checked: true},
		"joined, beside a bearer":      {keys: []string{legacy + ", " + personalToken}, bearer: bearer, status: 400},
	} {
		t.Run(name, func(t *testing.T) {
			keys := &fakePersonalKeys{}
			f.auth.cfg.LegacyAPIKey, f.auth.cfg.PersonalKeys = legacy, keys
			actor := ""
			handler := f.auth.Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				actor = ActorFromContext(r.Context())
			}))
			r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
			for _, key := range tc.keys {
				r.Header.Add("X-Api-Key", key)
			}
			if tc.bearer != "" {
				r.Header.Set("Authorization", tc.bearer)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != tc.status || actor != tc.actor || (keys.calls == 1) != tc.checked {
				t.Errorf("status %d, actor %q, %d checks", w.Code, actor, keys.calls)
			}
		})
	}
}

func TestClaimsFromContext(t *testing.T) {
	f := newJWTFixture(t)
	var got *Claims
	h := f.auth.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = ClaimsFromContext(r.Context())
	}))
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+f.signRS256(t, f.claims()))
	h.ServeHTTP(httptest.NewRecorder(), req)
	if got == nil {
		t.Fatal("no claims in context")
	}
	if got.PreferredUsername != "demo-editor" || got.Subject != "user-uuid" {
		t.Errorf("claims = %+v", got)
	}
}

func TestMiddlewareLegacyMode(t *testing.T) {
	tests := []struct {
		name       string
		configured string
		provided   string
		wantStatus int
		wantActor  string
	}{
		{"valid key", testAPIKey, testAPIKey, http.StatusOK, ActorLegacyAPIKey},
		{"wrong key", testAPIKey, "wrong", http.StatusUnauthorized, ""},
		{"missing key", testAPIKey, "", http.StatusUnauthorized, ""},
		{"no key configured", "", "", http.StatusOK, ActorAnonymous},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, err := New(context.Background(), Config{LegacyAPIKey: tt.configured})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			var gotActor string
			h := a.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotActor = ActorFromContext(r.Context())
			}))
			req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
			if tt.provided != "" {
				req.Header.Set("x-api-key", tt.provided)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tt.wantStatus)
			}
			if tt.wantActor != "" && gotActor != tt.wantActor {
				t.Errorf("actor = %q, want %q", gotActor, tt.wantActor)
			}
		})
	}
}

func TestNewRequiresIssuerJWKSAudience(t *testing.T) {
	if _, err := New(context.Background(), Config{Enabled: true, Issuer: "https://x"}); err == nil {
		t.Fatal("expected error for incomplete OAuth config")
	}
}

func TestInvalidResourceURLWarnsWithoutDisablingOAuth(t *testing.T) {
	f := newJWTFixture(t)
	cfg := f.auth.cfg
	const canary = "invalid-resource-canary"
	const issuerSecret = "issuer-private-canary"
	const jwksSecret = "jwks-private-canary"
	// With no explicit OAUTH_RESOURCE_URL, configuration copies OAUTH_AUDIENCE.
	cfg.Audience = "https://docs.example.test/%zz/" + canary
	cfg.ResourceURL = cfg.Audience
	cfg.Issuer += "?client_secret=" + issuerSecret
	cfg.JWKSURL = strings.Replace(cfg.JWKSURL, "://", "://test-user:"+jwksSecret+"@", 1)
	logs := captureLogs(t)

	a, err := New(t.Context(), cfg)
	if err != nil {
		t.Fatalf("New with an invalid ResourceURL: %v", err)
	}
	handler := a.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	for range 2 {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/mcp", nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("status without credentials = %d, want 401", rec.Code)
		}
		if got := rec.Header().Get("WWW-Authenticate"); got != `Bearer realm="vedasila"` {
			t.Errorf("challenge without usable ResourceURL = %q", got)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	claims := f.claims()
	claims["aud"] = cfg.Audience
	claims["iss"] = cfg.Issuer
	req.Header.Set("Authorization", "Bearer "+f.signRS256(t, claims))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Errorf("status with a valid token for the configured audience = %d, want 204", rec.Code)
	}

	if got := logs.String(); strings.Count(got, "level=WARN") != 1 ||
		!strings.Contains(got, "resource_metadata unavailable") || !strings.Contains(got, "OAUTH_RESOURCE_URL") {
		t.Error("want one startup warning about unavailable resource_metadata with OAUTH_RESOURCE_URL guidance")
	}
	if got := logs.String(); strings.Contains(got, canary) || strings.Contains(got, "%zz") {
		t.Error("logs expose the invalid resource URL or the URL parse error")
	}
	if got := logs.String(); strings.Contains(got, issuerSecret) || strings.Contains(got, jwksSecret) {
		t.Error("logs expose issuer or JWKS URL credentials")
	}
}

func TestProtectedResourceMetadataURLRejectsInvalidResources(t *testing.T) {
	tests := []struct{ name, resource string }{
		{"missing hostname with port", "https://:443/mcp"},
		{"port out of range", "https://docs.example.test:65536/mcp"},
		{"zero port", "https://docs.example.test:0/mcp"},
		{"missing explicit port", "https://docs.example.test:/mcp"},
		{"missing scheme", "docs.example.test/mcp"},
		{"unsupported scheme", "ftp://docs.example.test/mcp"},
		{"public HTTP", "http://docs.example.test/mcp"},
		{"private non-loopback HTTP", "http://10.0.0.1/mcp"},
		{"non-loopback IPv6 HTTP", "http://[2001:db8::1]/mcp"},
		{"localhost name", "http://localhost/mcp"},
		{"loopback-looking name", "http://127.0.0.1.docs.example.test/mcp"},
		{"credentials", "https://user:password@docs.example.test/mcp"},
		{"fragment", "https://docs.example.test/mcp#fragment"},
		{"empty fragment", "https://docs.example.test/mcp#"},
		{"invalid query escape", "https://docs.example.test/mcp?tenant=%zz"},
		{"unescaped query quote", `https://docs.example.test/mcp?tenant="example"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := protectedResourceMetadataURL(tt.resource); got != "" {
				t.Error("unusable URL unexpectedly accepted for resource_metadata")
			}
		})
	}
}

func TestProtectedResourceMetadataURLAllowsIPv6LoopbackHTTP(t *testing.T) {
	const want = "http://[::1]:8000/.well-known/oauth-protected-resource/mcp"
	if got := protectedResourceMetadataURL("http://[::1]:8000/mcp"); got != want {
		t.Errorf("metadata URL = %q, want %q", got, want)
	}
}

// --- discovery proxy ---

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// discoveryFixture is a Keycloak stand-in whose status can be flipped.
type discoveryFixture struct {
	hits    atomic.Int32
	status  atomic.Int32
	gate    chan struct{} // when non-nil, each request blocks until it is closed
	arrived chan struct{} // signalled (non-blocking) when a request arrives
	clock   *fakeClock
	auth    *Authenticator
}

func newDiscoveryFixture(t *testing.T, gate chan struct{}) *discoveryFixture {
	t.Helper()
	f := &discoveryFixture{gate: gate, arrived: make(chan struct{}, 1), clock: &fakeClock{t: time.Unix(1_700_000_000, 0)}}
	f.status.Store(http.StatusOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		select {
		case f.arrived <- struct{}{}:
		default:
		}
		if f.gate != nil {
			<-f.gate
		}
		if r.URL.Path != "/realms/test/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		if st := int(f.status.Load()); st != http.StatusOK {
			http.Error(w, "down", st)
			return
		}
		_, _ = w.Write([]byte(`{"issuer":"x"}`))
	}))
	t.Cleanup(srv.Close)

	a, err := New(context.Background(), Config{Issuer: srv.URL + "/realms/test/"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.now = f.clock.Now
	a.retryBase = 0
	f.auth = a
	return f
}

func TestDiscoveryConcurrentMissesShareOneFetch(t *testing.T) {
	gate := make(chan struct{})
	f := newDiscoveryFixture(t, gate)

	const callers = 10
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.auth.fetchAuthServerMetadata(context.Background())
			errs <- err
		}()
	}
	// Let the single upstream request arrive before releasing it.
	<-f.arrived
	close(gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("fetch: %v", err)
		}
	}
	// Callers that arrive after the flight completed hit the fresh cache, so
	// exactly one upstream request is made either way.
	if got := f.hits.Load(); got != 1 {
		t.Errorf("upstream hits = %d, want 1", got)
	}
}

func TestDiscoveryStaleWhileErrorAndNegativeTTL(t *testing.T) {
	f := newDiscoveryFixture(t, nil)
	ctx := context.Background()

	body, err := f.auth.fetchAuthServerMetadata(ctx)
	if err != nil || string(body) != `{"issuer":"x"}` {
		t.Fatalf("first fetch = %q, %v", body, err)
	}

	// Cache expires, Keycloak goes down: the stale copy is served.
	f.status.Store(http.StatusServiceUnavailable)
	f.clock.Advance(asMetaTTL + time.Second)
	hitsBefore := f.hits.Load()
	body, err = f.auth.fetchAuthServerMetadata(ctx)
	if err != nil || string(body) != `{"issuer":"x"}` {
		t.Fatalf("stale fetch = %q, %v", body, err)
	}
	if got := f.hits.Load() - hitsBefore; got != asMetaMaxAttempts {
		t.Errorf("5xx attempts = %d, want %d", got, asMetaMaxAttempts)
	}

	// Within the negative TTL Keycloak is not asked again.
	hitsBefore = f.hits.Load()
	if _, err := f.auth.fetchAuthServerMetadata(ctx); err != nil {
		t.Fatalf("fetch within negative TTL: %v", err)
	}
	if got := f.hits.Load(); got != hitsBefore {
		t.Errorf("upstream hit within negative TTL: %d new requests", got-hitsBefore)
	}

	// After the negative TTL and recovery, a fresh copy is fetched.
	f.status.Store(http.StatusOK)
	f.clock.Advance(asMetaNegativeTTL + time.Second)
	if _, err := f.auth.fetchAuthServerMetadata(ctx); err != nil {
		t.Fatalf("fetch after recovery: %v", err)
	}
	if f.hits.Load() == hitsBefore {
		t.Error("no upstream fetch after negative TTL expired")
	}
}

func TestDiscoveryErrorWithoutCacheIsRememberedAndNamesURL(t *testing.T) {
	f := newDiscoveryFixture(t, nil)
	f.status.Store(http.StatusNotFound)

	_, err := f.auth.fetchAuthServerMetadata(context.Background())
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "/realms/test/.well-known/openid-configuration") {
		t.Errorf("error does not name the URL: %v", err)
	}
	if got := f.hits.Load(); got != 1 {
		t.Errorf("4xx attempts = %d, want 1 (no retry)", got)
	}
	if _, err := f.auth.fetchAuthServerMetadata(context.Background()); err == nil {
		t.Fatal("expected remembered error within negative TTL")
	}
	if got := f.hits.Load(); got != 1 {
		t.Errorf("upstream hits = %d, want 1 within negative TTL", got)
	}
}

func TestAuthorizationServerMetadataHandler(t *testing.T) {
	f := newDiscoveryFixture(t, nil)
	rec := httptest.NewRecorder()
	f.auth.AuthorizationServerMetadata().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != `{"issuer":"x"}` {
		t.Fatalf("handler = %d %q", rec.Code, rec.Body.String())
	}

	f2 := newDiscoveryFixture(t, nil)
	f2.status.Store(http.StatusBadGateway)
	rec = httptest.NewRecorder()
	f2.auth.AuthorizationServerMetadata().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	if rec.Code != http.StatusBadGateway {
		t.Errorf("status with Keycloak down and no cache = %d, want 502", rec.Code)
	}
}

// captureLogs routes the default slog logger into a buffer at Debug level for
// the duration of the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestDiscoveryFailureDoesNotLogIssuerURL(t *testing.T) {
	f := newDiscoveryFixture(t, nil)
	f.status.Store(http.StatusNotFound)
	buf := captureLogs(t)
	rec := httptest.NewRecorder()
	f.auth.AuthorizationServerMetadata().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	if rec.Code != http.StatusBadGateway || !strings.Contains(buf.String(), "failed to proxy") || strings.Contains(buf.String(), f.auth.cfg.Issuer) {
		t.Fatalf("unexpected metadata failure diagnostic: %d %s", rec.Code, buf.String())
	}
}

func TestRejectionLogLevel(t *testing.T) {
	f := newJWTFixture(t)
	legacy, err := New(context.Background(), Config{LegacyAPIKey: testAPIKey})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})

	tests := []struct {
		name   string
		auth   *Authenticator
		header map[string]string
		want   string
	}{
		{"oauth: no credentials", f.auth, nil, "level=DEBUG"},
		{"oauth: invalid token", f.auth, map[string]string{"Authorization": "Bearer garbage"}, "level=WARN"},
		{"oauth: non-bearer scheme", f.auth, map[string]string{"Authorization": "Basic dXNlcjpwYXNz"}, "level=WARN"},
		{"oauth: wrong api key", f.auth, map[string]string{"x-api-key": "wrong"}, "level=WARN"},
		{"legacy: missing key", legacy, nil, "level=DEBUG"},
		{"legacy: wrong key", legacy, map[string]string{"x-api-key": "wrong"}, "level=WARN"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buf := captureLogs(t)
			req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
			for k, v := range tt.header {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			tt.auth.Middleware(ok).ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", rec.Code)
			}
			logs := buf.String()
			if !strings.Contains(logs, tt.want) {
				t.Errorf("want a %s record, got:\n%s", tt.want, logs)
			}
			if tt.want == "level=DEBUG" && strings.Contains(logs, "level=WARN") {
				t.Errorf("missing credentials must not log at WARN:\n%s", logs)
			}
		})
	}
}
