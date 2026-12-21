package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/vibak-mutant/vedasila/internal/indexer"
)

type Config struct {
	EmbedderBackend    string // "ollama" (default) or "tei"
	OllamaURL          string
	OllamaModel        string
	OllamaSearchURL    string // dedicated Ollama for search (optional)
	OllamaAPIKey       string // optional bearer token for the Ollama endpoint
	EmbeddingDim       int    // max embedding dimensions (0 = use model's native dim)
	EmbedQueryPrefix   string // prepended before search query (e5: "query: ")
	EmbedDocPrefix     string // prepended before each document chunk (e5: "passage: ")
	APIKey             string
	Host               string
	Port               int
	InternalPort       int
	BaseURL            string
	WebSearchOrigin    string
	PublicSearchRepos  []string
	EnableGitLabWrites bool
	EnableMaintenance  bool
	DatabaseURL        string
	OllamaHeadless     string
	GitLabURL          string
	GitLabToken        string
	Repos              []indexer.RepoConfig

	// Fusion search combines chunk, reranker and heading rankings using RRF.
	RerankURL          string        // GPU (or only) reranker; empty with no fallback disables reranking
	RerankFallbackURL  string        // CPU reranker used when GPU is down; empty = no failover
	RerankAPIKey       string        // Bearer token for RERANK_URL; empty = no Authorization header
	RerankEnabled      bool          // explicit kill switch, honoured only when a URL is set
	RerankPool         int           // candidates pulled from chunk search before fusion
	RerankFallbackPool int           // candidates sent to the CPU reranker; GPU still gets RerankPool
	RerankHeadingPool  int           // candidates pulled from the heading index
	RerankTimeout      time.Duration // budget for one rerank round-trip per backend

	// ContextualEnrichment prepends a document/section prefix before embedding
	// and FTS. Changing the setting affects rows written by the next reindex.
	ContextualEnrichment bool

	// OAuth 2.1 (MCP spec 2025-06-18).
	OAuthEnabled        bool
	OAuthIssuer         string   // e.g. https://id.example.org/realms/docs
	OAuthJWKSURL        string   // e.g. https://id.example.org/realms/docs/protocol/openid-connect/certs
	OAuthAudience       string   // canonical resource URL, must match aud claim
	OAuthRequiredScopes []string // space/comma separated in env
	OAuthResourceURL    string   // public URL of this MCP server (for RFC 9728 metadata)
	OAuthAuthServerURLs []string // authorization_servers list for metadata

	// AuthDisabled is the explicit MCP_AUTH_DISABLED=true opt-out for local
	// development; without it Load refuses to start with no auth configured.
	AuthDisabled bool
}

// Load reads the configuration from the environment. A malformed value is an
// error, not a silent fallback to the default: a typo such as
// RERANK_ENABLED=flase must stop the start instead of leaving the feature on.
// Configure external service addresses explicitly. PORT is a fallback for MCP_PORT.
func Load() (Config, error) {
	var e envReader

	port := e.int("MCP_PORT", 8000)
	if os.Getenv("MCP_PORT") == "" && os.Getenv("PORT") != "" {
		port = e.int("PORT", 8000)
	}
	internalPort := e.int("MCP_INTERNAL_PORT", 8001)

	apiKey := os.Getenv("MCP_API_KEY")

	var repos []indexer.RepoConfig
	if raw := os.Getenv("REPOS_CONFIG"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &repos); err != nil {
			return Config{}, fmt.Errorf("REPOS_CONFIG contains invalid JSON: %w", err)
		}
	}

	gitlabToken := os.Getenv("GITLAB_TOKEN")
	hasGitlab := false
	configured := make(map[string]int, len(repos))
	for i, r := range repos {
		configured[r.Name]++
		if strings.TrimSpace(r.Name) == "" {
			e.fail(errors.New("REPOS_CONFIG: repository name is required"))
		} else if configured[r.Name] > 1 {
			e.fail(fmt.Errorf("REPOS_CONFIG: duplicate repository name %q", r.Name))
		}
		if roots := r.CorpusRoots; roots != nil {
			if r.UsesSnapshot() {
				e.fail(fmt.Errorf("REPOS_CONFIG: repo %q: corpus_roots requires a Git source", r.Name))
			}
			for _, root := range []*string{&roots.Research, &roots.Archive} {
				dir := strings.TrimSuffix(*root, "/")
				if !fs.ValidPath(dir) || dir == "." || strings.ContainsAny(dir, "\\\x00") || dir != strings.TrimSpace(dir) {
					e.fail(fmt.Errorf("REPOS_CONFIG: repo %q: corpus_roots requires two valid relative directories", r.Name))
				}
				if base := strings.TrimSuffix(r.Path, "/"); base != "" && base != "." && !strings.HasPrefix(dir, base+"/") {
					e.fail(fmt.Errorf("REPOS_CONFIG: repo %q: corpus_roots must be under the indexed path", r.Name))
				}
				*root = dir + "/"
			}
			if strings.HasPrefix(roots.Research, roots.Archive) || strings.HasPrefix(roots.Archive, roots.Research) {
				e.fail(fmt.Errorf("REPOS_CONFIG: repo %q: corpus_roots must not overlap", r.Name))
			}
		}
		if r.UsesSnapshot() && len(r.Exclude) > 0 {
			e.fail(fmt.Errorf("REPOS_CONFIG: repo %q: exclude requires a Git source", r.Name))
		}
		if err := repos[i].NormalizeExclusions(); err != nil {
			e.fail(fmt.Errorf("REPOS_CONFIG: repo %q: %w", r.Name, err))
		}
		if r.IsGitLab() {
			hasGitlab = true
		} else if !r.SupportedSource() {
			e.fail(fmt.Errorf("REPOS_CONFIG: repo %q: unsupported source_type", r.Name))
		}
		if r.IsGit() {
			if err := r.ValidateGit(); err != nil {
				e.fail(fmt.Errorf("REPOS_CONFIG: repo %q: %w", r.Name, err))
			}
		}
		if r.IsAtlas() && r.APIURL == "" {
			e.fail(fmt.Errorf("REPOS_CONFIG: atlas repo %q requires api_url", r.Name))
		}
		if r.APIKeyEnv != "" && os.Getenv(r.APIKeyEnv) == "" {
			e.fail(fmt.Errorf("REPOS_CONFIG: repo %q reads its API key from %s, which is not set", r.Name, r.APIKeyEnv))
		}
		if r.Interval != "" {
			d, err := time.ParseDuration(r.Interval)
			if err != nil || d < minPollInterval {
				e.fail(fmt.Errorf("REPOS_CONFIG: repo %q interval %q must be a duration of at least %s", r.Name, r.Interval, minPollInterval))
			}
		}
	}
	gitlabURL := os.Getenv("GITLAB_URL")
	if hasGitlab {
		if gitlabToken == "" {
			e.fail(fmt.Errorf("GITLAB_TOKEN is required when REPOS_CONFIG contains GitLab repos"))
		}
		if gitlabURL == "" {
			e.fail(fmt.Errorf("GITLAB_URL is required when REPOS_CONFIG contains GitLab repos"))
		}
	}

	backend := strings.ToLower(e.str("EMBEDDER_BACKEND", "ollama"))
	if backend != "ollama" && backend != "tei" {
		e.fail(fmt.Errorf("EMBEDDER_BACKEND=%q: must be ollama or tei", backend))
	}
	ollamaURL := e.required("OLLAMA_URL")
	ollamaModel := e.required("OLLAMA_MODEL")
	embeddingDim := e.int("EMBEDDING_DIM", 1024)
	if embeddingDim < 0 {
		e.fail(fmt.Errorf("EMBEDDING_DIM=%d: must be >= 0", embeddingDim))
	}

	oauthEnabled := e.bool("OAUTH_ENABLED", false)
	authDisabled := e.bool("MCP_AUTH_DISABLED", false)
	// Fail closed: without OAuth or an API key every MCP tool, including
	// clear_index and commits to main, would be open to anyone who reaches
	// the port. Running without auth needs an explicit opt-out.
	if !oauthEnabled && apiKey == "" {
		if !authDisabled {
			e.fail(fmt.Errorf("no authentication configured: set OAUTH_ENABLED=true or MCP_API_KEY (MCP_AUTH_DISABLED=true for local development only)"))
		} else {
			slog.Warn("MCP_AUTH_DISABLED=true — MCP endpoints are unprotected")
		}
	}

	oauthIssuer := os.Getenv("OAUTH_ISSUER")
	oauthJWKS := os.Getenv("OAUTH_JWKS_URL")
	if oauthJWKS == "" && oauthIssuer != "" {
		oauthJWKS = strings.TrimRight(oauthIssuer, "/") + "/protocol/openid-connect/certs"
	}
	oauthAudience := os.Getenv("OAUTH_AUDIENCE")
	oauthResource := os.Getenv("OAUTH_RESOURCE_URL")
	if oauthResource == "" {
		oauthResource = oauthAudience
	}
	authServers := []string{}
	if v := os.Getenv("OAUTH_AUTH_SERVERS"); v != "" {
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				authServers = append(authServers, s)
			}
		}
	} else if oauthIssuer != "" {
		authServers = []string{oauthIssuer}
	}
	requiredScopes := []string{}
	if v := os.Getenv("OAUTH_REQUIRED_SCOPES"); v != "" {
		for _, s := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' }) {
			if s != "" {
				requiredScopes = append(requiredScopes, s)
			}
		}
	}

	if oauthEnabled && (oauthIssuer == "" || oauthAudience == "") {
		e.fail(fmt.Errorf("OAUTH_ENABLED=true requires OAUTH_ISSUER and OAUTH_AUDIENCE"))
	}

	webSearchOrigin := os.Getenv("WEB_SEARCH_ORIGIN")
	if webSearchOrigin != "" {
		u, err := url.Parse(webSearchOrigin)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || webSearchOrigin != u.Scheme+"://"+u.Host {
			e.fail(errors.New("WEB_SEARCH_ORIGIN must be one HTTP(S) origin without a path"))
		}
	}
	var publicRepos []string
	if raw := os.Getenv("MCP_PUBLIC_SEARCH_REPOS"); raw != "" {
		for _, value := range strings.Split(raw, ",") {
			name := strings.TrimSpace(value)
			if name == "" || name == "*" || configured[name] != 1 || slices.Contains(publicRepos, name) {
				e.fail(fmt.Errorf("MCP_PUBLIC_SEARCH_REPOS requires distinct, unambiguous configured repository names; invalid entry %q", name))
				continue
			}
			publicRepos = append(publicRepos, name)
		}
	}
	cfg := Config{
		EmbedderBackend:      backend,
		OllamaURL:            ollamaURL,
		OllamaModel:          ollamaModel,
		OllamaSearchURL:      os.Getenv("OLLAMA_SEARCH_URL"),
		OllamaAPIKey:         os.Getenv("OLLAMA_API_KEY"),
		EmbeddingDim:         embeddingDim,
		EmbedQueryPrefix:     os.Getenv("EMBED_QUERY_PREFIX"),
		EmbedDocPrefix:       os.Getenv("EMBED_DOC_PREFIX"),
		APIKey:               apiKey,
		Host:                 e.str("MCP_HOST", "0.0.0.0"),
		Port:                 port,
		InternalPort:         internalPort,
		BaseURL:              os.Getenv("MCP_BASE_URL"),
		WebSearchOrigin:      webSearchOrigin,
		PublicSearchRepos:    publicRepos,
		EnableGitLabWrites:   e.bool("MCP_ENABLE_GITLAB_WRITES", false),
		EnableMaintenance:    e.bool("MCP_ENABLE_MAINTENANCE", false),
		DatabaseURL:          os.Getenv("DATABASE_URL"),
		OllamaHeadless:       os.Getenv("OLLAMA_HEADLESS_SVC"),
		GitLabURL:            gitlabURL,
		GitLabToken:          gitlabToken,
		Repos:                repos,
		RerankURL:            strings.TrimRight(os.Getenv("RERANK_URL"), "/"),
		RerankFallbackURL:    strings.TrimRight(os.Getenv("RERANK_FALLBACK_URL"), "/"),
		RerankAPIKey:         os.Getenv("RERANK_API_KEY"),
		RerankEnabled:        e.bool("RERANK_ENABLED", true),
		RerankPool:           e.positiveInt("RERANK_POOL", 50),
		RerankFallbackPool:   e.positiveInt("RERANK_FALLBACK_POOL", 16),
		RerankHeadingPool:    e.positiveInt("RERANK_HEADING_POOL", 20),
		RerankTimeout:        e.duration("RERANK_TIMEOUT", 5*time.Second),
		ContextualEnrichment: e.bool("CONTEXTUAL_ENRICHMENT", false),
		OAuthEnabled:         oauthEnabled,
		OAuthIssuer:          oauthIssuer,
		OAuthJWKSURL:         oauthJWKS,
		OAuthAudience:        oauthAudience,
		OAuthRequiredScopes:  requiredScopes,
		OAuthResourceURL:     oauthResource,
		OAuthAuthServerURLs:  authServers,
		AuthDisabled:         authDisabled,
	}
	if err := errors.Join(e.errs...); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// minPollInterval matches the floor enforced by RepoConfig.ParseInterval.
const minPollInterval = 10 * time.Second

// envReader parses env vars and collects every malformed value, so one start
// attempt reports all configuration mistakes at once.
type envReader struct {
	errs []error
}

func (e *envReader) fail(err error) { e.errs = append(e.errs, err) }

func (e *envReader) str(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func (e *envReader) required(key string) string {
	v := os.Getenv(key)
	if v == "" {
		e.fail(fmt.Errorf("%s is required", key))
	}
	return v
}

func (e *envReader) int(key string, fallback int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		e.fail(fmt.Errorf("%s=%q: not an integer", key, v))
		return fallback
	}
	return n
}

// positiveInt rejects zero and negatives: a pool size of 0 would make the
// accurate search mode return an empty result with nothing in the log.
func (e *envReader) positiveInt(key string, fallback int) int {
	n := e.int(key, fallback)
	if n <= 0 {
		e.fail(fmt.Errorf("%s=%d: must be positive", key, n))
		return fallback
	}
	return n
}

func (e *envReader) bool(key string, fallback bool) bool {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		e.fail(fmt.Errorf("%s=%q: not a boolean", key, v))
		return fallback
	}
	return b
}

func (e *envReader) duration(key string, fallback time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		e.fail(fmt.Errorf("%s=%q: not a positive duration (e.g. 5s)", key, v))
		return fallback
	}
	return d
}
