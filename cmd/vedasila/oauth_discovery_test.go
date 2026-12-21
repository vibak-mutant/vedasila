package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/vibak-mutant/vedasila/internal/auth"
)

func TestOAuthResourceMetadataDiscovery(t *testing.T) {
	// This test exercises discovery without issuing a token.
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/certs":
			_, _ = w.Write([]byte(`{"keys":[]}`))
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": "http://" + r.Host})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(jwks.Close)

	const query = "?tenant=a%2Fb&view=one+two"
	tests := []struct {
		name           string
		resourceSuffix string
		requestPath    string
		metadataSuffix string
		resourceURL    string
		loopbackHTTP   bool
	}{
		{name: "MCP resource", resourceSuffix: "/mcp", requestPath: "/mcp?unconfigured=client-value", metadataSuffix: "/.well-known/oauth-protected-resource/mcp"},
		{name: "MCP resource with query", resourceSuffix: "/mcp" + query, requestPath: "/mcp" + query, metadataSuffix: "/.well-known/oauth-protected-resource/mcp" + query},
		{name: "MCP resource with an escaped path", resourceSuffix: "/%6dcp", requestPath: "/%6dcp", metadataSuffix: "/.well-known/oauth-protected-resource/%6dcp"},
		{name: "origin resource", requestPath: "/mcp", metadataSuffix: "/.well-known/oauth-protected-resource"},
		{name: "root resource", resourceSuffix: "/", requestPath: "/mcp", metadataSuffix: "/.well-known/oauth-protected-resource"},
		{name: "trailing slash does not identify a registered route", resourceSuffix: "/mcp/", requestPath: "/mcp"},
		{name: "other resource path does not identify a registered route", resourceSuffix: "/another/mcp", requestPath: "/mcp"},
		{name: "public HTTP resource", resourceURL: "http://kb.example/mcp", requestPath: "/mcp"},
		{name: "loopback HTTP resource", resourceSuffix: "/mcp", requestPath: "/mcp", metadataSuffix: "/.well-known/oauth-protected-resource/mcp", loopbackHTTP: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mux := http.NewServeMux()
			srv := httptest.NewUnstartedServer(mux)
			if tt.loopbackHTTP {
				srv.Start()
			} else {
				srv.StartTLS()
			}
			t.Cleanup(srv.Close)
			resource := srv.URL + tt.resourceSuffix
			if tt.resourceURL != "" {
				resource = tt.resourceURL
			}
			const legacyKey = "test-legacy-key"
			authenticator, err := auth.New(t.Context(), auth.Config{
				Enabled:           true,
				Issuer:            jwks.URL,
				JWKSURL:           jwks.URL + "/certs",
				Audience:          resource,
				ResourceURL:       resource,
				LegacyAPIKey:      legacyKey,
				AuthorizationSrvs: []string{jwks.URL},
			})
			if err != nil {
				t.Fatalf("init OAuth: %v", err)
			}
			registerMCPRoutes(mux, authenticator, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}))
			client := srv.Client()
			client.Timeout = 5 * time.Second
			client.CheckRedirect = func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			}

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+tt.requestPath, nil)
			if err != nil {
				t.Fatalf("make MCP request: %v", err)
			}
			req.Header.Set("X-Forwarded-Host", "example.invalid")
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("request MCP: %v", err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("MCP status = %d, want 401", resp.StatusCode)
			}
			challenge := resp.Header.Get("WWW-Authenticate")
			if tt.metadataSuffix == "" {
				if challenge != `Bearer realm="vedasila"` {
					t.Errorf("challenge for unsupported resource URL = %q, want plain Bearer", challenge)
				}
			} else {
				_, tail, ok := strings.Cut(challenge, `resource_metadata="`)
				metadataURL, _, closed := strings.Cut(tail, `"`)
				if !strings.HasPrefix(challenge, "Bearer ") || !ok || !closed {
					t.Fatalf("missing Bearer resource_metadata in %q", challenge)
				}
				if want := srv.URL + tt.metadataSuffix; metadataURL != want {
					t.Fatalf("resource_metadata = %q, want %q", metadataURL, want)
				}
				checkOAuthMetadata(t, client, metadataURL, "resource", resource)
			}

			for _, endpoint := range []string{
				srv.URL + "/.well-known/oauth-protected-resource",
				srv.URL + "/.well-known/oauth-protected-resource/mcp",
			} {
				checkOAuthMetadata(t, client, endpoint, "resource", resource)
			}
			for _, path := range []string{
				"/.well-known/oauth-authorization-server",
				"/.well-known/oauth-authorization-server/mcp",
				"/.well-known/openid-configuration",
				"/.well-known/openid-configuration/mcp",
			} {
				checkOAuthMetadata(t, client, srv.URL+path, "issuer", jwks.URL)
			}

			req, err = http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/mcp", nil)
			if err != nil {
				t.Fatalf("make legacy request: %v", err)
			}
			req.Header.Set("x-api-key", legacyKey)
			resp, err = client.Do(req)
			if err != nil {
				t.Fatalf("request MCP with legacy key: %v", err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				t.Errorf("MCP status with legacy key = %d, want 204 from handler", resp.StatusCode)
			}
		})
	}
}

func checkOAuthMetadata(t *testing.T, client *http.Client, endpoint, field, want string) {
	t.Helper()
	resp, err := client.Get(endpoint)
	if err != nil {
		t.Fatalf("GET metadata at %s: %v", endpoint, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET metadata at %s = %d, want 200", endpoint, resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("GET metadata at %s Content-Type = %q, want application/json", endpoint, got)
	}
	var metadata map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&metadata); err != nil {
		t.Fatalf("decode metadata at %s: %v", endpoint, err)
	}
	if metadata[field] != want {
		t.Errorf("GET metadata at %s %s = %v, want %q", endpoint, field, metadata[field], want)
	}
}
