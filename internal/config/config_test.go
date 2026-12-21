package config

import (
	"strings"
	"testing"
	"time"
)

func isolateLoadEnv(t *testing.T) {
	t.Helper()
	t.Setenv("DATABASE_URL", "")
	t.Setenv("OAUTH_ENABLED", "false")
	t.Setenv("MCP_HOST", "127.0.0.1")
	t.Setenv("WEB_SEARCH_ORIGIN", "")
	t.Setenv("MCP_PUBLIC_SEARCH_REPOS", "")
	t.Setenv("MCP_ENABLE_GITLAB_WRITES", "")
	t.Setenv("MCP_ENABLE_MAINTENANCE", "")
	t.Setenv("MCP_PORT", "8000")
	t.Setenv("PORT", "")
	t.Setenv("GITLAB_URL", "https://gitlab.example")
	t.Setenv("OLLAMA_URL", "http://ollama:11434")
	t.Setenv("OLLAMA_MODEL", "m")
	t.Setenv("MCP_AUTH_DISABLED", "")
	for _, k := range []string{"EMBEDDER_BACKEND", "EMBEDDING_DIM", "RERANK_ENABLED", "RERANK_POOL",
		"RERANK_FALLBACK_POOL", "RERANK_HEADING_POOL", "RERANK_TIMEOUT", "CONTEXTUAL_ENRICHMENT", "MCP_INTERNAL_PORT"} {
		t.Setenv(k, "")
	}
}

func TestAccessPolicyConfig(t *testing.T) {
	isolateLoadEnv(t)
	t.Setenv("MCP_API_KEY", "fixture")
	t.Setenv("GITLAB_TOKEN", "fixture")
	t.Setenv("REPOS_CONFIG", `[{"name":"a","project":"example/a"},{"name":"b","project":"example/b"}]`)
	cfg, err := Load()
	if err != nil || len(cfg.PublicSearchRepos) != 0 || cfg.EnableGitLabWrites || cfg.EnableMaintenance {
		t.Fatalf("unexpected access defaults: %v", err)
	}
	t.Setenv("MCP_ENABLE_GITLAB_WRITES", "true")
	t.Setenv("MCP_ENABLE_MAINTENANCE", "true")
	t.Setenv("MCP_PUBLIC_SEARCH_REPOS", "a, b")
	cfg, err = Load()
	if err != nil || strings.Join(cfg.PublicSearchRepos, ",") != "a,b" || !cfg.EnableMaintenance || !cfg.EnableGitLabWrites {
		t.Fatalf("explicit policy failed: %v", err)
	}
	for _, bad := range []string{"unknown", "a,", "a,a", "*", " "} {
		t.Setenv("MCP_PUBLIC_SEARCH_REPOS", bad)
		if _, err := Load(); err == nil {
			t.Errorf("accepted invalid repository list %q", bad)
		}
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
	t.Setenv("GITLAB_TOKEN", "x")
	t.Setenv("REPOS_CONFIG", `[{"name":"knowledge-base","project":"example/handbook"}]`)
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
	t.Setenv("GITLAB_TOKEN", "x")
	t.Setenv("REPOS_CONFIG", `[{"name":"knowledge-base","project":"example/handbook"}]`)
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
	t.Setenv("GITLAB_TOKEN", "x")
	t.Setenv("REPOS_CONFIG", `[{"name":"knowledge-base","project":"example/handbook"}]`)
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
	t.Setenv("GITLAB_TOKEN", "x")
	t.Setenv("REPOS_CONFIG", `[{"name":"knowledge-base","project":"example/handbook"}]`)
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
		{"GITLAB_URL", "", "GITLAB_URL"},
	} {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			isolateLoadEnv(t)
			t.Setenv("GITLAB_TOKEN", "x")
			t.Setenv("REPOS_CONFIG", `[{"name":"knowledge-base","project":"example/handbook"}]`)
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
		{"duplicate names across source types", `[{"name":"kb","project":"g/kb"},{"name":"kb","source_type":"git","url":"https://example.org/kb.git","branch":"main"}]`, "duplicate repository name"},
		{"empty repository name", `[{"project":"g/kb"}]`, "repository name is required"},
		{"overlap", `[{"name":"a","corpus_roots":{"research":"x","archive":"x/old"}}]`, "corpus_roots"},
		{"outside indexed tree", `[{"name":"a","path":"docs","corpus_roots":{"research":"docs-other/labs","archive":"docs/old"}}]`, "corpus_roots"},
		{"invalid path", `[{"name":"a","corpus_roots":{"research":"../x","archive":"old"}}]`, "corpus_roots"},
		{"missing archive", `[{"name":"a","corpus_roots":{"research":"x"}}]`, "corpus_roots"},
		{"atlas roots", `[{"name":"a","source_type":"atlas_api","api_url":"https://example.org","corpus_roots":{"research":"x","archive":"y"}}]`, "corpus_roots"},
		{"unknown source", `[{"name":"kb","source_type":"mistyped"}]`, "unsupported source_type"},
		{"atlas key env unset", `[{"name":"atlas","source_type":"atlas_api","api_url":"http://a","api_key_env":"ATLAS_TEST_KEY_UNSET"}]`, "ATLAS_TEST_KEY_UNSET"},
		{"interval typo", `[{"name":"kb","project":"g/kb","interval":"60"}]`, "interval"},
		{"interval too short", `[{"name":"kb","project":"g/kb","interval":"1s"}]`, "interval"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateLoadEnv(t)
			t.Setenv("GITLAB_TOKEN", "x")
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
	t.Setenv("GITLAB_TOKEN", "fixture")
	t.Setenv("REPOS_CONFIG", `[{"name":"a","source_type":"git","url":"https://example.org/manual.git","branch":"main","corpus_roots":{"research":"labs","archive":"old/"}},{"name":"b","project":"example/manual","corpus_roots":{"research":"docs/research/","archive":"docs/archive"}},{"name":"c","project":"example/help"}]`)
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
	t.Setenv("GITLAB_TOKEN", "fixture")
	t.Setenv("REPOS_CONFIG", `[{"name":"a","project":"example/a","exclude":["docs/private/**"]}]`)
	cfg, err := Load()
	if err != nil || len(cfg.Repos) != 1 || len(cfg.Repos[0].Exclude) != 1 || cfg.Repos[0].Exclude[0] != "docs/private" {
		t.Fatalf("expected canonical path, err=%v", err)
	}
	for _, raw := range []string{
		`[{"name":"a","project":"example/a","exclude":["**/secrets"]}]`,
		`[{"name":"a","source_type":"atlas_api","exclude":["private"]}]`,
	} {
		t.Setenv("REPOS_CONFIG", raw)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "exclude") {
			t.Fatalf("missing exclusion error: %v", err)
		}
	}
}
