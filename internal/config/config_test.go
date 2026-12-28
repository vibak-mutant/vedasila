package config

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vibak-mutant/vedasila/internal/personalkey"
)

func isolateLoadEnv(t *testing.T) {
	t.Helper()
	t.Setenv("DATABASE_URL", "")
	t.Setenv("OAUTH_ENABLED", "false")
	t.Setenv("MCP_HOST", "127.0.0.1")
	t.Setenv("WEB_SEARCH_ORIGIN", "")
	t.Setenv("MCP_PUBLIC_SEARCH_REPOS", "")
	t.Setenv("MCP_ENABLE_WRITES", "")
	t.Setenv("MCP_ENABLE_MAINTENANCE", "")
	t.Setenv("MCP_PORT", "8000")
	t.Setenv("PORT", "")
	t.Setenv("OLLAMA_URL", "http://ollama:11434")
	t.Setenv("OLLAMA_MODEL", "m")
	t.Setenv("MCP_AUTH_DISABLED", "")
	for _, k := range []string{"WORKSPACES_CONFIG", "EMBEDDER_BACKEND", "EMBEDDING_DIM", "RERANK_ENABLED", "RERANK_POOL",
		"RERANK_FALLBACK_POOL", "RERANK_HEADING_POOL", "RERANK_TIMEOUT", "CONTEXTUAL_ENRICHMENT", "MCP_INTERNAL_PORT",
		"VEDASILA_WEB", "VEDASILA_WEB_SESSION_KEY", "VEDASILA_WEB_SESSION_TTL",
		"VEDASILA_WEB_TRUSTED_PROXIES", "VEDASILA_WEB_OIDC_CLIENT_ID", "VEDASILA_WEB_OIDC_CLIENT_SECRET",
		"VEDASILA_WEB_OIDC_REDIRECT_URL", "VEDASILA_WEB_OIDC_GROUP", "VEDASILA_PERSONAL_KEYS", "VEDASILA_PERSONAL_KEYS_GROUP_PATH",
		"VEDASILA_PERSONAL_KEYS_STATUS_CLIENT_ID", "VEDASILA_PERSONAL_KEYS_STATUS_CLIENT_SECRET",
		"VEDASILA_PERSONAL_KEYS_STATUS_SCOPES", "VEDASILA_PERSONAL_KEYS_EDIT_SUBJECTS", "OAUTH_REQUIRED_SCOPES"} {
		t.Setenv(k, "")
	}
}

func TestPersonalKeysSettings(t *testing.T) {
	const secret = "synthetic-status-secret"
	complete := map[string]string{
		"MCP_API_KEY": "", "REPOS_CONFIG": "[]", "DATABASE_URL": "postgres://db.example.org/vedasila", "VEDASILA_WEB": "true",
		"OAUTH_ENABLED": "true", "OAUTH_ISSUER": "https://id.example.org/realms/docs", "OAUTH_AUDIENCE": "https://kb.example.org/mcp",
		"VEDASILA_WEB_OIDC_CLIENT_ID": "vedasila-ui", "VEDASILA_WEB_OIDC_CLIENT_SECRET": "synthetic-client-secret",
		"VEDASILA_WEB_OIDC_REDIRECT_URL": "https://kb.example.org/ui/login/oidc/callback",
		"VEDASILA_PERSONAL_KEYS":         "true", "VEDASILA_PERSONAL_KEYS_GROUP_PATH": "/staff/kb-readers",
		"VEDASILA_PERSONAL_KEYS_STATUS_CLIENT_ID": "vedasila-status", "VEDASILA_PERSONAL_KEYS_STATUS_CLIENT_SECRET": secret,
	}
	load := func(changes ...string) (Config, error) {
		t.Helper()
		isolateLoadEnv(t)
		for key, value := range complete {
			t.Setenv(key, value)
		}
		for i := 0; i < len(changes); i += 2 {
			t.Setenv(changes[i], changes[i+1])
		}
		return Load()
	}
	cfg, err := load()
	d := cfg.PersonalKeysDirectory
	if err != nil || !cfg.PersonalKeys || d.Issuer != cfg.OAuthIssuer || d.GroupPath != "/staff/kb-readers" || d.ClientID != "vedasila-status" || d.ClientSecret != secret || len(d.Scopes) != 0 {
		t.Fatalf("complete settings: %v", err)
	}
	// The scopes are for the token of the service, not for the sign-in of readers.
	cfg, err = load("VEDASILA_PERSONAL_KEYS_STATUS_SCOPES", "kc-admin-api, other", "OAUTH_REQUIRED_SCOPES", "kb.read")
	if err != nil || !slices.Equal(cfg.PersonalKeysDirectory.Scopes, []string{"kc-admin-api", "other"}) || !slices.Equal(cfg.OAuthRequiredScopes, []string{"kb.read"}) {
		t.Errorf("scopes: %v %v %v", cfg.PersonalKeysDirectory.Scopes, cfg.OAuthRequiredScopes, err)
	}
	for name, changes := range map[string][]string{
		"a quoted scope":   {"VEDASILA_PERSONAL_KEYS_STATUS_SCOPES", `"kc-admin-api"`},
		"no database":      {"DATABASE_URL", ""},
		"no OAuth":         {"OAUTH_ENABLED", "false", "MCP_API_KEY", "fixture"},
		"no web interface": {"VEDASILA_WEB", ""},
		"no web sign-in":   {"VEDASILA_WEB_OIDC_CLIENT_ID", "", "VEDASILA_WEB_OIDC_CLIENT_SECRET", "", "VEDASILA_WEB_OIDC_REDIRECT_URL", ""},
		"no group":         {"VEDASILA_PERSONAL_KEYS_GROUP_PATH", ""},
		"group name":       {"VEDASILA_PERSONAL_KEYS_GROUP_PATH", "kb-readers"},
		"no client":        {"VEDASILA_PERSONAL_KEYS_STATUS_CLIENT_ID", ""},
		"no secret":        {"VEDASILA_PERSONAL_KEYS_STATUS_CLIENT_SECRET", ""},
		"the web client":   {"VEDASILA_PERSONAL_KEYS_STATUS_CLIENT_ID", "vedasila-ui"},
		"another provider": {"OAUTH_ISSUER", "https://id.example.org"},
		"the master realm": {"OAUTH_ISSUER", "https://id.example.org/realms/master"},
		"a lookalike key":  {"MCP_API_KEY", "vedasila_pat_shared"},
		"not a boolean":    {"VEDASILA_PERSONAL_KEYS", "yes please"},
	} {
		if _, err := load(changes...); err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A shared key from before personal keys may hold their prefix further in.
	const legacy = "synthetic-" + personalkey.Prefix + "shared"
	if cfg, err := load("MCP_API_KEY", legacy); err != nil || cfg.APIKey != legacy {
		t.Errorf("a shared key with the prefix inside: %v", err)
	}
	for name, key := range map[string]string{
		"after a space": " " + personalkey.Prefix + "shared", "after a comma": "synthetic," + personalkey.Prefix + "shared",
		"after a word": "synthetic " + personalkey.Prefix + "shared",
	} {
		if _, err := load("MCP_API_KEY", key); err == nil || strings.Contains(err.Error(), personalkey.Prefix) {
			t.Errorf("the prefix %s is accepted or quoted", name)
		}
		if cfg, err := load("MCP_API_KEY", key, "VEDASILA_PERSONAL_KEYS", ""); err != nil || cfg.APIKey != key {
			t.Errorf("switched off, the prefix %s: %v", name, err)
		}
	}
	// Switched off, the other settings mean nothing.
	if cfg, err := load("VEDASILA_PERSONAL_KEYS", "", "VEDASILA_PERSONAL_KEYS_GROUP_PATH", "x", "DATABASE_URL", "", "VEDASILA_WEB", "",
		"VEDASILA_PERSONAL_KEYS_EDIT_SUBJECTS", "synthetic-editor"); err != nil || cfg.PersonalKeys || cfg.PersonalKeysDirectory.ClientSecret != "" || len(cfg.PersonalKeyEditors) != 0 {
		t.Errorf("switched off: %v", err)
	}

	// Nobody edits with a personal key unless the operator names the account.
	const editors = "VEDASILA_PERSONAL_KEYS_EDIT_SUBJECTS"
	for value, want := range map[string][]string{
		"":                               nil,
		"synthetic-editor":               {"synthetic-editor"},
		" synthetic-editor , f:ldap:two": {"synthetic-editor", "f:ldap:two"},
	} {
		if cfg, err := load(editors, value); err != nil || !slices.Equal(cfg.PersonalKeyEditors, want) || cfg.EnableWrites {
			t.Errorf("editors %q: %q, writes %v, %v", value, cfg.PersonalKeyEditors, cfg.EnableWrites, err)
		}
	}
	for name, value := range map[string]string{
		"a wildcard": "*", "a wildcard among subjects": "synthetic-editor,*", "a pattern": "synthetic-*",
		"only a space": " ", "only a comma": ",", "an empty entry": "synthetic-editor,,other", "a trailing comma": "synthetic-editor,",
		"a repeated subject": "synthetic-editor, synthetic-editor", "a space inside": "synthetic-editor other",
		"a quoted subject": `"synthetic-editor"`, "a path": "..", "a letter outside ASCII": "synthetic-éditor",
		"a line break": "synthetic-editor\nother", "a long subject": strings.Repeat("a", 256),
	} {
		if _, err := load(editors, value); err == nil || !strings.Contains(err.Error(), editors) {
			t.Errorf("editors with %s: %v", name, err)
		} else if strings.Contains(err.Error(), "synthetic") {
			t.Errorf("editors with %s: the error quotes an account", name)
		}
	}
}

func TestWebOIDCSettings(t *testing.T) {
	const secret = "synthetic-client-secret"
	complete := map[string]string{
		"MCP_API_KEY": "", "REPOS_CONFIG": "[]", "OAUTH_ENABLED": "true",
		"OAUTH_ISSUER": "https://id.example.org/realms/docs", "OAUTH_AUDIENCE": "https://kb.example.org/mcp",
		"VEDASILA_WEB_OIDC_CLIENT_ID": "vedasila-ui", "VEDASILA_WEB_OIDC_CLIENT_SECRET": secret,
		"VEDASILA_WEB_OIDC_REDIRECT_URL": "https://kb.example.org/ui/login/oidc/callback", "VEDASILA_WEB_OIDC_GROUP": "readers",
	}
	load := func(t *testing.T, changes map[string]string) (Config, error) {
		t.Helper()
		isolateLoadEnv(t)
		for _, values := range []map[string]string{complete, changes} {
			for key, value := range values {
				t.Setenv(key, value)
			}
		}
		return Load()
	}
	cfg, err := load(t, nil)
	if err != nil || cfg.WebOIDCClientID != "vedasila-ui" || cfg.WebOIDCClientSecret != secret ||
		cfg.WebOIDCRedirectURL != complete["VEDASILA_WEB_OIDC_REDIRECT_URL"] || cfg.WebOIDCGroup != "readers" {
		t.Fatalf("complete settings: %v", err)
	}
	none := map[string]string{"VEDASILA_WEB_OIDC_CLIENT_ID": "", "VEDASILA_WEB_OIDC_CLIENT_SECRET": "",
		"VEDASILA_WEB_OIDC_REDIRECT_URL": "", "VEDASILA_WEB_OIDC_GROUP": ""}
	if cfg, err := load(t, none); err != nil || cfg.WebOIDCClientID != "" {
		t.Errorf("OAuth without the web sign-in: %v", err)
	}
	for name, tc := range map[string]struct {
		changes map[string]string
		want    string
	}{
		"no client":        {map[string]string{"VEDASILA_WEB_OIDC_CLIENT_ID": ""}, "VEDASILA_WEB_OIDC_CLIENT_ID"},
		"no secret":        {map[string]string{"VEDASILA_WEB_OIDC_CLIENT_SECRET": ""}, "VEDASILA_WEB_OIDC_CLIENT_SECRET"},
		"no redirect":      {map[string]string{"VEDASILA_WEB_OIDC_REDIRECT_URL": ""}, "VEDASILA_WEB_OIDC_REDIRECT_URL"},
		"OAuth off":        {map[string]string{"OAUTH_ENABLED": "false", "MCP_API_KEY": "fixture"}, "OAUTH_ENABLED"},
		"padded group":     {map[string]string{"VEDASILA_WEB_OIDC_GROUP": "readers "}, "VEDASILA_WEB_OIDC_GROUP"},
		"plain HTTP":       {map[string]string{"VEDASILA_WEB_OIDC_REDIRECT_URL": "http://kb.example.org/ui/login/oidc/callback"}, "VEDASILA_WEB_OIDC_REDIRECT_URL"},
		"another path":     {map[string]string{"VEDASILA_WEB_OIDC_REDIRECT_URL": "https://kb.example.org/callback"}, "VEDASILA_WEB_OIDC_REDIRECT_URL"},
		"a query":          {map[string]string{"VEDASILA_WEB_OIDC_REDIRECT_URL": "https://kb.example.org/ui/login/oidc/callback?x=1"}, "VEDASILA_WEB_OIDC_REDIRECT_URL"},
		"relative address": {map[string]string{"VEDASILA_WEB_OIDC_REDIRECT_URL": "/ui/login/oidc/callback"}, "VEDASILA_WEB_OIDC_REDIRECT_URL"},
		"group alone": {map[string]string{"VEDASILA_WEB_OIDC_CLIENT_ID": "", "VEDASILA_WEB_OIDC_CLIENT_SECRET": "",
			"VEDASILA_WEB_OIDC_REDIRECT_URL": ""}, "VEDASILA_WEB_OIDC_CLIENT_ID"},
	} {
		if _, err := load(t, tc.changes); err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, loopback := range []string{"http://localhost:8000", "http://127.0.0.1:8000", "http://[::1]:8000"} {
		if _, err := load(t, map[string]string{"VEDASILA_WEB_OIDC_REDIRECT_URL": loopback + "/ui/login/oidc/callback"}); err != nil {
			t.Errorf("%s: %v", loopback, err)
		}
	}
}

func TestAccessPolicyConfig(t *testing.T) {
	isolateLoadEnv(t)
	t.Setenv("MCP_API_KEY", "fixture")
	t.Setenv("REPOS_CONFIG", `[{"name":"a","url":"https://example.org/a.git","branch":"main"},{"name":"b","url":"https://example.org/b.git","branch":"main"}]`)
	cfg, err := Load()
	if err != nil || len(cfg.PublicSearchRepos) != 0 || cfg.EnableWrites || cfg.EnableMaintenance {
		t.Fatalf("unexpected access defaults: %v", err)
	}
	t.Setenv("MCP_ENABLE_WRITES", "true")
	t.Setenv("MCP_ENABLE_MAINTENANCE", "true")
	t.Setenv("MCP_PUBLIC_SEARCH_REPOS", "a, b")
	cfg, err = Load()
	if err != nil || strings.Join(cfg.PublicSearchRepos, ",") != "a,b" || !cfg.EnableMaintenance || !cfg.EnableWrites {
		t.Fatalf("explicit policy failed: %v", err)
	}
	for _, bad := range []string{"unknown", "a,", "a,a", "*", " "} {
		t.Setenv("MCP_PUBLIC_SEARCH_REPOS", bad)
		if _, err := Load(); err == nil {
			t.Errorf("accepted invalid repository list %q", bad)
		}
	}
}

func TestWebInterfaceSettings(t *testing.T) {
	isolateLoadEnv(t)
	t.Setenv("MCP_API_KEY", "fixture")
	t.Setenv("REPOS_CONFIG", "[]")
	cfg, err := Load()
	if err != nil || cfg.Web || cfg.WebSessionKey != "" || cfg.WebSessionTTL != 12*time.Hour {
		t.Fatalf("defaults: %v %v %v", err, cfg.Web, cfg.WebSessionTTL)
	}
	key := strings.Repeat("k", 32)
	t.Setenv("VEDASILA_WEB", "true")
	t.Setenv("VEDASILA_WEB_SESSION_KEY", key)
	t.Setenv("VEDASILA_WEB_SESSION_TTL", "30m")
	cfg, err = Load()
	if err != nil || !cfg.Web || cfg.WebSessionKey != key || cfg.WebSessionTTL != 30*time.Minute {
		t.Fatalf("settings: %v %v %v", err, cfg.Web, cfg.WebSessionTTL)
	}
	for name, value := range map[string]string{
		"VEDASILA_WEB": "yes please", "VEDASILA_WEB_SESSION_TTL": "-1h", "VEDASILA_WEB_SESSION_KEY": "short-secret-value",
	} {
		t.Setenv(name, value)
		_, err := Load()
		if err == nil || !strings.Contains(err.Error(), name) || name == "VEDASILA_WEB_SESSION_KEY" && strings.Contains(err.Error(), value) {
			t.Errorf("%s: %v", name, err)
		}
		t.Setenv(name, "")
	}
}

func TestWebSearchOrigin(t *testing.T) {
	isolateLoadEnv(t)
	t.Setenv("MCP_API_KEY", "fixture")
	t.Setenv("REPOS_CONFIG", "[]")
	for _, input := range []string{"", "https://docs.example.org", "http://localhost:8000"} {
		t.Setenv("WEB_SEARCH_ORIGIN", input)
		cfg, err := Load()
		if err != nil || cfg.WebSearchOrigin != input {
			t.Fatalf("origin %q: got %q, err %v", input, cfg.WebSearchOrigin, err)
		}
	}
	for _, input := range []string{"*", "https://docs.example.org/path", "https://user@example.org", "file:///tmp"} {
		t.Setenv("WEB_SEARCH_ORIGIN", input)
		if _, err := Load(); err == nil {
			t.Fatalf("accepted invalid origin %q", input)
		}
	}
}

func TestLoadRerankFallbackURL(t *testing.T) {
	isolateLoadEnv(t)
	t.Setenv("REPOS_CONFIG", `[{"name":"knowledge-base","url":"https://example.org/handbook.git","branch":"main"}]`)
	t.Setenv("MCP_API_KEY", "k")
	t.Setenv("RERANK_URL", "http://gpu:11437/")
	t.Setenv("RERANK_FALLBACK_URL", "http://reranker.example.org/")
	t.Setenv("RERANK_TIMEOUT", "5s")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RerankURL != "http://gpu:11437" {
		t.Errorf("RerankURL = %q", cfg.RerankURL)
	}
	if cfg.RerankFallbackURL != "http://reranker.example.org" {
		t.Errorf("RerankFallbackURL = %q (trailing slash must be stripped, no silent default)", cfg.RerankFallbackURL)
	}
	if cfg.RerankTimeout != 5*time.Second {
		t.Errorf("RerankTimeout = %v", cfg.RerankTimeout)
	}
	if cfg.RerankFallbackPool != 16 {
		t.Errorf("RerankFallbackPool default = %d, want 16", cfg.RerankFallbackPool)
	}
}

func TestLoadContextualEnrichmentDefaultOff(t *testing.T) {
	isolateLoadEnv(t)
	t.Setenv("REPOS_CONFIG", `[{"name":"knowledge-base","url":"https://example.org/handbook.git","branch":"main"}]`)
	t.Setenv("MCP_API_KEY", "k")
	t.Setenv("CONTEXTUAL_ENRICHMENT", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.ContextualEnrichment {
		t.Fatal("CONTEXTUAL_ENRICHMENT must default off")
	}
}

func TestLoadContextualEnrichmentTrue(t *testing.T) {
	isolateLoadEnv(t)
	t.Setenv("REPOS_CONFIG", `[{"name":"knowledge-base","url":"https://example.org/handbook.git","branch":"main"}]`)
	t.Setenv("MCP_API_KEY", "k")
	t.Setenv("CONTEXTUAL_ENRICHMENT", "true")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.ContextualEnrichment {
		t.Fatal("CONTEXTUAL_ENRICHMENT=true must enable enrichment")
	}
}

func TestLoadRerankFallbackEmptyHasNoDefault(t *testing.T) {
	isolateLoadEnv(t)
	t.Setenv("REPOS_CONFIG", `[{"name":"knowledge-base","url":"https://example.org/handbook.git","branch":"main"}]`)
	t.Setenv("MCP_API_KEY", "k")
	t.Setenv("RERANK_URL", "http://gpu:11437")
	t.Setenv("RERANK_FALLBACK_URL", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RerankFallbackURL != "" {
		t.Errorf("empty RERANK_FALLBACK_URL must stay empty, got %q", cfg.RerankFallbackURL)
	}
}

func TestLoadRejectsMalformedValues(t *testing.T) {
	for _, tc := range []struct {
		key, value, wantInErr string
	}{
		{"RERANK_ENABLED", "flase", "RERANK_ENABLED"},
		{"OAUTH_ENABLED", "yes", "OAUTH_ENABLED"},
		{"MCP_PORT", "80OO", "MCP_PORT"},
		{"RERANK_TIMEOUT", "5", "RERANK_TIMEOUT"},
		{"RERANK_POOL", "0", "RERANK_POOL"},
		{"EMBEDDER_BACKEND", "openai", "EMBEDDER_BACKEND"},
		{"EMBEDDING_DIM", "-1", "EMBEDDING_DIM"},
		{"OLLAMA_URL", "", "OLLAMA_URL"},
		{"OLLAMA_MODEL", "", "OLLAMA_MODEL"},
	} {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			isolateLoadEnv(t)
			t.Setenv("REPOS_CONFIG", `[{"name":"knowledge-base","url":"https://example.org/handbook.git","branch":"main"}]`)
			t.Setenv("MCP_API_KEY", "k")
			t.Setenv(tc.key, tc.value)

			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), tc.wantInErr) {
				t.Fatalf("err = %v, want error mentioning %s", err, tc.wantInErr)
			}
		})
	}
}

func TestLoadAuthFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		apiKey, oauth, authOff string
		host                   string
		wantErr                bool
	}{
		{"no auth on public bind", "", "false", "", "0.0.0.0", true},
		{"no auth on IPv6 any", "", "false", "", "::", true},
		{"no auth on loopback", "", "false", "", "127.0.0.1", true},
		{"explicit opt-out", "", "false", "true", "0.0.0.0", false},
		{"api key", "k", "false", "", "0.0.0.0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateLoadEnv(t)
			t.Setenv("REPOS_CONFIG", "")
			t.Setenv("MCP_API_KEY", tc.apiKey)
			t.Setenv("OAUTH_ENABLED", tc.oauth)
			t.Setenv("MCP_AUTH_DISABLED", tc.authOff)
			t.Setenv("MCP_HOST", tc.host)

			_, err := Load()
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestLoadRepoValidation(t *testing.T) {
	for _, tc := range []struct {
		name, repos, wantInErr string
	}{
		{"duplicate names across source types", `[{"name":"kb","url":"https://example.org/kb.git","branch":"main"},{"name":"kb","source_type":"git","url":"https://example.org/kb.git","branch":"main"}]`, "duplicate repository name"},
		{"empty repository name", `[{"url":"https://example.org/kb.git","branch":"main"}]`, "repository name is required"},
		{"overlap", `[{"name":"a","corpus_roots":{"research":"x","archive":"x/old"}}]`, "corpus_roots"},
		{"outside indexed tree", `[{"name":"a","path":"docs","corpus_roots":{"research":"docs-other/labs","archive":"docs/old"}}]`, "corpus_roots"},
		{"invalid path", `[{"name":"a","corpus_roots":{"research":"../x","archive":"old"}}]`, "corpus_roots"},
		{"missing archive", `[{"name":"a","corpus_roots":{"research":"x"}}]`, "corpus_roots"},
		{"atlas roots", `[{"name":"a","source_type":"atlas_api","api_url":"https://example.org","corpus_roots":{"research":"x","archive":"y"}}]`, "corpus_roots"},
		{"unknown source", `[{"name":"kb","source_type":"mistyped"}]`, "unsupported source_type"},
		{"removed source", `[{"name":"kb","source_type":"gitlab","project":"g/kb"}]`, `"kb": source_type gitlab was removed, use source_type git with url`},
		{"atlas key env unset", `[{"name":"atlas","source_type":"atlas_api","api_url":"http://a","api_key_env":"ATLAS_TEST_KEY_UNSET"}]`, "ATLAS_TEST_KEY_UNSET"},
		{"interval typo", `[{"name":"kb","url":"https://example.org/kb.git","branch":"main","interval":"60"}]`, "interval"},
		{"interval too short", `[{"name":"kb","url":"https://example.org/kb.git","branch":"main","interval":"1s"}]`, "interval"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateLoadEnv(t)
			t.Setenv("MCP_API_KEY", "k")
			t.Setenv("ATLAS_TEST_KEY_UNSET", "")
			t.Setenv("REPOS_CONFIG", tc.repos)

			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), tc.wantInErr) {
				t.Fatalf("err = %v, want error mentioning %s", err, tc.wantInErr)
			}
		})
	}
}

func TestLoadCorpusRoots(t *testing.T) {
	isolateLoadEnv(t)
	t.Setenv("MCP_API_KEY", "fixture")
	t.Setenv("REPOS_CONFIG", `[{"name":"a","source_type":"git","url":"https://example.org/manual.git","branch":"main","corpus_roots":{"research":"labs","archive":"old/"}},{"name":"b","url":"https://example.org/manual.git","branch":"main","corpus_roots":{"research":"docs/research/","archive":"docs/archive"}},{"name":"c","url":"https://example.org/help.git","branch":"main"}]`)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Repos[0].CorpusRoots.Research != "labs/" || cfg.Repos[0].CorpusRoots.Archive != "old/" || cfg.Repos[1].CorpusRoots.Archive != "docs/archive/" || cfg.Repos[2].CorpusRoots != nil {
		t.Fatal("incorrect root normalization")
	}
}

func TestSourceExclusions(t *testing.T) {
	isolateLoadEnv(t)
	t.Setenv("MCP_API_KEY", "fixture")
	t.Setenv("REPOS_CONFIG", `[{"name":"a","url":"https://example.org/a.git","branch":"main","exclude":["docs/private/**"]}]`)
	cfg, err := Load()
	if err != nil || len(cfg.Repos) != 1 || len(cfg.Repos[0].Exclude) != 1 || cfg.Repos[0].Exclude[0] != "docs/private" {
		t.Fatalf("expected canonical path, err=%v", err)
	}
	for _, raw := range []string{
		`[{"name":"a","url":"https://example.org/a.git","branch":"main","exclude":["**/secrets"]}]`,
		`[{"name":"a","source_type":"atlas_api","exclude":["private"]}]`,
	} {
		t.Setenv("REPOS_CONFIG", raw)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "exclude") {
			t.Fatalf("missing exclusion error: %v", err)
		}
	}
}

func TestWriteConfig(t *testing.T) {
	isolateLoadEnv(t)
	t.Setenv("MCP_API_KEY", "fixture")
	t.Setenv("REPOS_CONFIG", "[]")
	t.Setenv("VEDASILA_COMMIT_AUTHOR_NAME", "")
	t.Setenv("VEDASILA_COMMIT_AUTHOR_EMAIL", "")
	// The former name no longer enables anything.
	t.Setenv("MCP_ENABLE_GITLAB_WRITES", "true")
	cfg, err := Load()
	if err != nil || cfg.EnableWrites || cfg.CommitAuthorName != "VedaSila" || cfg.CommitAuthorEmail != "vedasila@localhost" {
		t.Fatalf("defaults: %v %q <%q> %v", cfg.EnableWrites, cfg.CommitAuthorName, cfg.CommitAuthorEmail, err)
	}
	t.Setenv("VEDASILA_COMMIT_AUTHOR_NAME", "Docs Bot")
	t.Setenv("VEDASILA_COMMIT_AUTHOR_EMAIL", "bot@example.org")
	cfg, err = Load()
	if err != nil || cfg.CommitAuthorName != "Docs Bot" || cfg.CommitAuthorEmail != "bot@example.org" {
		t.Fatalf("configured author: %q <%q> %v", cfg.CommitAuthorName, cfg.CommitAuthorEmail, err)
	}
	for _, bad := range []struct{ key, value string }{
		{"VEDASILA_COMMIT_AUTHOR_NAME", "a <b>"}, {"VEDASILA_COMMIT_AUTHOR_NAME", "a\nb"}, {"VEDASILA_COMMIT_AUTHOR_NAME", "  "},
		{"VEDASILA_COMMIT_AUTHOR_EMAIL", "<bot@example.org>"}, {"VEDASILA_COMMIT_AUTHOR_EMAIL", "bot\n@example.org"},
	} {
		t.Setenv("VEDASILA_COMMIT_AUTHOR_NAME", "Docs Bot")
		t.Setenv("VEDASILA_COMMIT_AUTHOR_EMAIL", "bot@example.org")
		t.Setenv(bad.key, bad.value)
		if _, err := Load(); err == nil {
			t.Errorf("accepted %s=%q", bad.key, bad.value)
		}
	}
}

// One trailing slash on a directory is accepted, as the former API source did.
// Any other non-canonical path is a configuration error, never a wider corpus.
func TestLoadGitPath(t *testing.T) {
	isolateLoadEnv(t)
	t.Setenv("MCP_API_KEY", "fixture")
	load := func(path string) (Config, error) {
		t.Setenv("REPOS_CONFIG", fmt.Sprintf(`[{"name":"manual","url":"https://example.org/manual.git","branch":"main","path":%q}]`, path))
		return Load()
	}
	for path, want := range map[string]string{"": "", ".": ".", "docs": "docs", "docs/": "docs", "docs/sub/": "docs/sub"} {
		if cfg, err := load(path); err != nil || cfg.Repos[0].Path != want {
			t.Errorf("path %q: want %q, got %+v, err %v", path, want, cfg.Repos, err)
		}
	}
	for _, path := range []string{"/", "//", "./", ".//", "docs//", "docs///", "docs/sub//", "docs//sub", "docs/./", "./docs", "./docs/", "/docs/", "../", "../docs/", "docs/../"} {
		cfg, err := load(path)
		if err == nil || !strings.Contains(err.Error(), `"manual": git source path must be repository-relative`) {
			t.Errorf("accepted path %q: %+v, err %v", path, cfg.Repos, err)
		}
	}
}

func TestOmittedSourceTypeIsGit(t *testing.T) {
	isolateLoadEnv(t)
	t.Setenv("MCP_API_KEY", "fixture")
	t.Setenv("REPOS_CONFIG", `[{"name":"manual","url":"https://example.org/manual.git","branch":"main","path":"docs/"}]`)
	cfg, err := Load()
	if err != nil || len(cfg.Repos) != 1 || !cfg.Repos[0].IsGit() || cfg.Repos[0].Path != "docs" {
		t.Fatalf("expected a Git source, got %+v, err %v", cfg.Repos, err)
	}
	// An entry written for the removed API source has no address to clone.
	t.Setenv("REPOS_CONFIG", `[{"name":"manual","project":"team/manual","branch":"main"}]`)
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), `"manual": git source requires an HTTPS or SSH repository URL`) {
		t.Fatalf("err = %v", err)
	}
}

// The settings of the environment which runs the tests do not reach them.
func TestLoadIsolation(t *testing.T) {
	t.Setenv("VEDASILA_WEB_TRUSTED_PROXIES", "not-an-address")
	isolateLoadEnv(t)
	t.Setenv("MCP_API_KEY", "fixture")
	t.Setenv("REPOS_CONFIG", `[{"name":"a","url":"https://example.org/a.git","branch":"main"}]`)
	if _, err := Load(); err != nil {
		t.Fatal(err)
	}
}
