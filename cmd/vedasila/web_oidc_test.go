package main

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"github.com/vibak-mutant/vedasila/internal/auth"
	"github.com/vibak-mutant/vedasila/internal/config"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/oidctest"
	"github.com/vibak-mutant/vedasila/internal/store"
	"github.com/vibak-mutant/vedasila/internal/webui"
)

// The sign-in through a provider beside the real MCP routes, configured by the
// environment: both judge a token alike, and the session opens the interface only.
func TestWebInterfaceOIDC(t *testing.T) {
	provider := oidctest.New(t)
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	provider.RedirectURL = server.URL + webui.OIDCCallbackPath
	for key, value := range map[string]string{
		"MCP_API_KEY": "", "MCP_AUTH_DISABLED": "", "OLLAMA_URL": "http://embedder.example.org", "OLLAMA_MODEL": "model",
		"REPOS_CONFIG": "[]", "VEDASILA_WEB": "true", "VEDASILA_WEB_SESSION_KEY": strings.Repeat("synthetic-", 4),
		"OAUTH_ENABLED": "true", "OAUTH_ISSUER": provider.Issuer, "OAUTH_JWKS_URL": provider.Issuer + oidctest.JWKSPath,
		"OAUTH_AUDIENCE": provider.Audience, "OAUTH_REQUIRED_SCOPES": "kb.read",
		"VEDASILA_WEB_OIDC_CLIENT_ID": provider.ClientID, "VEDASILA_WEB_OIDC_CLIENT_SECRET": provider.ClientSecret,
		"VEDASILA_WEB_OIDC_REDIRECT_URL": provider.RedirectURL, "VEDASILA_WEB_OIDC_GROUP": "readers",
	} {
		t.Setenv(key, value)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	authenticator, err := auth.New(t.Context(), auth.Config{
		Enabled: cfg.OAuthEnabled, Issuer: cfg.OAuthIssuer, JWKSURL: cfg.OAuthJWKSURL,
		Audience: cfg.OAuthAudience, RequiredScopes: cfg.OAuthRequiredScopes, LegacyAPIKey: cfg.APIKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	mcpCalls := 0
	registerMCPRoutes(mux, authenticator, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { mcpCalls++ }))
	if err := registerWeb(mux, cfg, authenticator, indexer.New(nil, store.NewMemoryStore(), nil), nil, nil); err != nil {
		t.Fatal(err)
	}

	// visit follows a sign-in from the button to its end.
	visit := func() (jar *cookiejar.Jar, at string) {
		t.Helper()
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := (&http.Client{Jar: jar}).Get(server.URL + "/ui/login/oidc?next=%2Fui%2F")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if _, err := io.Copy(io.Discard, res.Body); err != nil {
			t.Fatal(err)
		}
		return jar, res.Request.URL.RequestURI()
	}
	mcp := func(method, bearer string, cookies []*http.Cookie) int {
		t.Helper()
		r, err := http.NewRequest(method, server.URL+"/mcp", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		for _, c := range cookies {
			r.AddCookie(c)
		}
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}

	member := func(change func(jwt.MapClaims)) {
		provider.EditAccessToken = func(c jwt.MapClaims) {
			c["groups"] = []string{"readers"}
			if change != nil {
				change(c)
			}
		}
	}
	member(nil)
	jar, at := visit()
	session := jar.Cookies(mustURL(t, server.URL+"/ui/"))
	if at != "/ui/" || len(session) != 1 {
		t.Fatalf("sign-in: %s with %d cookies", at, len(session))
	}
	if len(jar.Cookies(mustURL(t, server.URL+"/mcp"))) != 0 {
		t.Error("the browser sends the session to /mcp")
	}
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		if code := mcp(method, "", session); code != http.StatusUnauthorized {
			t.Errorf("%s /mcp with the session: %d", method, code)
		}
		if code := mcp(method, session[0].Value, nil); code != http.StatusUnauthorized {
			t.Errorf("%s /mcp with the session as token: %d", method, code)
		}
	}
	if mcpCalls != 0 {
		t.Fatalf("%d MCP requests passed", mcpCalls)
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		r, err := http.NewRequest(method, server.URL+"/ui/r/manual/index.md", strings.NewReader("content=changed"))
		if err != nil {
			t.Fatal(err)
		}
		r.AddCookie(session[0])
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusNotFound && res.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s of a page: %d", method, res.StatusCode)
		}
	}

	for name, tc := range map[string]struct {
		change func(jwt.MapClaims)
		mcp    int
		reason string
	}{
		"accepted":         {nil, http.StatusOK, ""},
		"another audience": {func(c jwt.MapClaims) { c["aud"] = provider.ClientID }, http.StatusUnauthorized, "oidc_access_token"},
		"another issuer":   {func(c jwt.MapClaims) { c["iss"] = "https://id.example.net" }, http.StatusUnauthorized, "oidc_access_token"},
		"no scopes":        {func(c jwt.MapClaims) { delete(c, "scope") }, http.StatusForbidden, "oidc_scope"},
		// The group restricts the interface, not /mcp.
		"no group": {func(c jwt.MapClaims) { delete(c, "groups") }, http.StatusOK, "oidc_group"},
	} {
		member(tc.change)
		if code := mcp(http.MethodPost, provider.AccessToken("kb.read"), nil); code != tc.mcp {
			t.Errorf("%s: /mcp answers %d", name, code)
		}
		jar, at := visit()
		started := len(jar.Cookies(mustURL(t, server.URL+"/ui/"))) == 1
		if tc.reason == "" && (at != "/ui/" || !started) || tc.reason != "" && (!strings.HasSuffix(at, "&refused="+tc.reason) || started) {
			t.Errorf("%s: the interface led to %s, session %v", name, at, started)
		}
	}
}
