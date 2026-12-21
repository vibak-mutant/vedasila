package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/store"
)

func TestSmokeEmbeddingFallback(t *testing.T) {
	for _, tc := range []struct {
		name, reason, want string
		retry, recover     bool
		calls              int32
	}{
		{"timeout", "embedding_timeout", "embedding timeout", false, false, 1},
		{"recovery", "embedding_timeout", "", true, true, 2},
		{"failure", "embedding_error", "embedding unavailable", true, false, 1},
		{"unknown", "private-fixture", "embedding unavailable", true, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			s := server.NewMCPServer("fixture", "1")
			s.AddTool(mcp.NewTool("search_documents"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				text := "Repo: handbook | File: **docs/index.md**\n---\nText: fixture\n---\n"
				if attempts.Add(1) > 1 && tc.recover {
					return mcp.NewToolResultText(text), nil
				}
				r := mcp.NewToolResultText("Embedding unavailable. Showing full-text-only results.\n\n" + text)
				r.StructuredContent = map[string]any{"retrieval_mode": "fts_only", "degraded": true, "reason": tc.reason}
				return r, nil
			})
			srv := httptest.NewServer(server.NewStreamableHTTPServer(s))
			defer srv.Close()
			c, err := connectSmokeMCP(t.Context(), srv.URL, "fixture", srv.Client())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			p := extendedSmokeProfile(t)
			p.RetryEmbeddingTimeout = tc.retry
			p.AllowRerankFallback = true
			p.Canaries = p.Canaries[:1]
			for _, probe := range smokeMCPProbes(t.Context(), c, p)[:2] {
				t.Run(probe.name, func(t *testing.T) {
					attempts.Store(0)
					assertSmokeError(t, probe.run(), tc.want)
					if n := attempts.Load(); n != tc.calls {
						t.Fatalf("got %d calls, want %d", n, tc.calls)
					}
				})
			}
		})
	}
}

func TestSmokeSearchRetryBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		calls := 0
		err := smokeSearchProbe(t.Context(), true, func() error {
			calls++
			return errSmokeEmbeddingTimeout
		})
		if calls != 6 || time.Since(start) != 10*time.Second || err != errSmokeEmbeddingTimeout {
			t.Fatalf("calls=%d elapsed=%s err=%v", calls, time.Since(start), err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		err = smokeSearchProbe(ctx, true, func() error {
			cancel()
			return errSmokeEmbeddingTimeout
		})
		if err != context.Canceled {
			t.Fatalf("got %v, want cancellation", err)
		}
	})
}

func TestReadinessRequiresPublicVerification(t *testing.T) {
	var indexReady atomic.Bool
	var pool atomic.Pointer[pgxpool.Pool]
	verified := false
	probe := readinessHandler(&indexReady, &pool, func() bool { return verified })
	for _, step := range []struct {
		indexed, verified bool
		status            int
		message           string
	}{
		{false, false, http.StatusServiceUnavailable, "indexing"},
		{true, false, http.StatusServiceUnavailable, "pending verification"},
		{true, true, http.StatusOK, `"ok"`},
		{true, false, http.StatusServiceUnavailable, "pending verification"},
	} {
		indexReady.Store(step.indexed)
		verified = step.verified
		for _, path := range []string{"/ready", "/readyz"} {
			response := httptest.NewRecorder()
			probe.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
			if response.Code != step.status || !strings.Contains(response.Body.String(), step.message) {
				t.Fatalf("%s returned HTTP %d: %s", path, response.Code, response.Body.String())
			}
		}
	}
}

func TestClearIndexWithdrawsReadiness(t *testing.T) {
	st := store.NewMemoryStore()
	if err := st.Insert(t.Context(), "docs", []store.Document{{Path: "guide.md", Hash: "current", Text: "Guide", Vector: []float32{1}}}); err != nil {
		t.Fatal(err)
	}
	var indexReady atomic.Bool
	indexReady.Store(true)
	rx := &reindexer{ctx: t.Context(), idx: indexer.New(nil, st, nil, nil), ready: &indexReady}
	result, err := clearHandler(st, rx)(t.Context(), mcp.CallToolRequest{})
	if err != nil || result.IsError || indexReady.Load() {
		t.Fatalf("clear did not withdraw readiness: %+v, %v", result, err)
	}
	if n, err := st.Len(t.Context()); err != nil || n != 0 {
		t.Fatalf("clear left %d chunks: %v", n, err)
	}
}

func extendedSmokeProfile(t *testing.T) smokeProfile {
	t.Helper()
	p, err := loadSmokeProfile("testdata/smoke-profiles.json", "extended")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSmokeProfileChecksEverySource(t *testing.T) {
	mcpServer := server.NewMCPServer("smoke fixture", "1")
	profile := extendedSmokeProfile(t)
	var lock sync.Mutex
	var searchModes []string
	mcpServer.AddTool(mcp.NewTool("search_documents"), func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		repo, _ := req.RequireString("repo")
		query, _ := req.RequireString("query")
		mode, _ := req.RequireString("mode")
		lock.Lock()
		searchModes = append(searchModes, repo+" "+mode)
		lock.Unlock()
		for _, canary := range profile.Canaries {
			if repo == canary.Repo && query == canary.Query {
				return mcp.NewToolResultText(fmt.Sprintf("Repo: %s | File: **%s**\n---\nText: synthetic sensitive text\n---\n", repo, canary.Path)), nil
			}
		}
		return mcp.NewToolResultError("unknown canary"), nil
	})
	mcpServer.AddTool(mcp.NewTool("get_document"), func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if req.GetString("repo", "") != "catalog" || req.GetString("filename", "") != profile.Document.Path {
			return mcp.NewToolResultError("unexpected document request"), nil
		}
		return mcp.NewToolResultText("File: **" + profile.Document.Path + "**\n---\nSynthetic document"), nil
	})
	mcpServer.AddTool(mcp.NewTool("get_toc"), func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if req.GetString("repo", "") != "handbook" || req.GetString("filename", "") != profile.TOC.Path {
			return mcp.NewToolResultError("unexpected TOC request"), nil
		}
		return mcp.NewToolResultText("- # VedaSila / ## Assembly (lines 1–2)\n- # VedaSila / ## Inspection (lines 3–4)\n"), nil
	})
	handler := server.NewStreamableHTTPServer(mcpServer)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mcp":
			if r.Header.Get("X-Api-Key") != "fixture-key" {
				t.Error("missing fixture key on the MCP endpoint")
			}
			handler.ServeHTTP(w, r)
		case "/metrics":
			if r.Header.Get("X-Api-Key") != "" {
				t.Error("sent the MCP key to the metrics endpoint")
			}
			fmt.Fprintf(w, "# TYPE mcp_kb_source_last_success_timestamp_seconds gauge\nmcp_kb_source_last_success_timestamp_seconds{repo=\"catalog\"} %d\n", time.Now().Unix())
		default:
			t.Errorf("unexpected request outside test profile contract")
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var out bytes.Buffer
	profile.API, profile.Metrics = srv.URL, srv.URL+"/metrics"
	if code := smokeRun(context.Background(), "test", profile, "fixture-key", &out); code != 0 {
		t.Fatalf("smoke returned %d: %s", code, &out)
	}
	lock.Lock()
	defer lock.Unlock()
	want := []string{"handbook fast", "catalog fast", "handbook accurate"}
	if !slices.Equal(searchModes, want) {
		t.Fatalf("unexpected scoped searches: %v", searchModes)
	}
	for _, summary := range []string{
		"SKIP profile=test check=oauth-discovery reason=oauth-disabled",
		"SKIP profile=test check=publication reason=no-site",
		"SUMMARY profile=test failed=0 ran=6",
	} {
		if !strings.Contains(out.String(), summary) {
			t.Errorf("missing expected smoke log %q", summary)
		}
	}
	if strings.Contains(out.String(), "synthetic sensitive text") || strings.Contains(out.String(), "fixture-key") {
		t.Error("smoke log exposes MCP result text or credentials")
	}
}

func TestSmokeRejectsStaleSourcePoll(t *testing.T) {
	now := time.Unix(10000, 0)
	const metric = `# TYPE mcp_kb_source_last_success_timestamp_seconds gauge
mcp_kb_source_last_success_timestamp_seconds{repo="handbook"} 9999
mcp_kb_source_last_success_timestamp_seconds{repo="catalog"} %d
`
	for _, tc := range []struct {
		name string
		poll int
		want string
	}{
		{"fresh", 9700, ""},
		{"stale even when Git source is fresh", 9099, "stale source poll"},
		{"not checked yet", 0, "no confirmed source poll"},
		{"clock ahead", 10600, "ahead of the smoke clock"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertSmokeError(t, checkSmokeSourceMetric([]byte(fmt.Sprintf(metric, tc.poll)), "catalog", now), tc.want)
		})
	}
}

func TestSmokeRejectsTruncatedTOC(t *testing.T) {
	const start = "- # VedaSila / ## Usage / ### Assembly (lines 20–30)\n"
	const tail = "- # VedaSila / ## Troubleshooting / ### Inspection (lines 31–40)\n"
	assertSmokeError(t, checkSmokeTOC(start+tail, []string{"Assembly", "Inspection"}), "")
	assertSmokeError(t, checkSmokeTOC(start, []string{"Assembly", "Inspection"}), "incomplete table of contents: 1/2")
	assertSmokeError(t, checkSmokeTOC(tail+start, []string{"Assembly", "Inspection"}), "incomplete table of contents: 1/2")
}

func TestSmokeSearchDetectsRerankFallback(t *testing.T) {
	for _, tc := range []struct {
		name          string
		rerankOK      bool
		allowFallback bool
		want          string
	}{
		{"accurate", true, false, ""},
		{"accurate degraded", false, false, "reranking unavailable"},
		{"optional reranker", false, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mcpServer := server.NewMCPServer("smoke fixture", "1")
			mcpServer.AddTool(mcp.NewTool("search_documents"), func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				repo, _ := req.RequireString("repo")
				mode, _ := req.RequireString("mode")
				if repo != "handbook" || mode != modeAccurate {
					t.Errorf("unexpected search scope or mode")
				}
				result := "Repo: handbook | File: **docs/index.md**\n---\nText: synthetic\n---\n"
				if !tc.rerankOK {
					result = searchRerankUnavailable + "\n\n" + result
				}
				return mcp.NewToolResultText(result), nil
			})
			handler := server.NewStreamableHTTPServer(mcpServer)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/mcp" || r.Header.Get("X-Api-Key") != "fixture-key" {
					t.Error("unexpected MCP request or authentication")
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				handler.ServeHTTP(w, r)
			}))
			defer srv.Close()
			ctx := context.Background()
			c, err := connectSmokeMCP(ctx, srv.URL+"/mcp", "fixture-key", newSmokeHTTPClient())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			assertSmokeError(t, checkSmokeSearch(ctx, c, extendedSmokeProfile(t).Canaries[0], modeAccurate, tc.allowFallback), tc.want)
			assertSmokeError(t, func() error {
				_, _, err := smokeTool(ctx, c, "clear_index", nil, time.Second)
				return err
			}(), "outside the smoke allowlist")
		})
	}
}

func TestSmokeMCPDoesNotFollowRedirects(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" {
			t.Error("followed MCP redirect")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	_, err := connectSmokeMCP(context.Background(), server.URL+"/mcp", "fixture-key", newSmokeHTTPClient())
	assertSmokeError(t, err, "HTTP 307")
}

func TestSmokeOAuthFollowsAdvertisedResource(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
		want string
	}{
		{"valid", "/.well-known/oauth-protected-resource/mcp", ""},
		{"legacy malformed", "/mcp/.well-known/oauth-protected-resource", "advertised resource_metadata: HTTP 404"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const issuer = "https://issuer.example/realms/test"
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "" || r.Header.Get("X-Api-Key") != "" {
					t.Error("unexpected credential sent to discovery")
				}
				origin := "https://" + r.Host
				switch r.URL.Path {
				case "/mcp":
					w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s%s"`, origin, tc.path))
					w.WriteHeader(http.StatusUnauthorized)
				case "/.well-known/oauth-protected-resource/mcp":
					fmt.Fprintf(w, `{"resource":"%s/mcp","authorization_servers":["%s"],"scopes_supported":["tools"]}`, origin, issuer)
				case "/.well-known/oauth-authorization-server":
					fmt.Fprintf(w, `{"issuer":"%s","authorization_endpoint":"%s/auth","token_endpoint":"%s/token"}`, issuer, issuer, issuer)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			assertSmokeError(t, checkSmokeOAuth(context.Background(), srv.Client(), srv.URL, issuer, "tools"), tc.want)
		})
	}
}

func TestSmokePublishedLinkUsesReturnedPath(t *testing.T) {
	for _, tc := range []struct {
		name            string
		requireHomepage bool
		result          string
		visited         string
		status          int
		want            string
	}{
		{"home", true, ".", "/", 200, ""},
		{"legacy home", true, "index", "", 404, "homepage missing"},
		{"article not found", false, "guides/setup", "/guides/setup/", 404, "published search result: HTTP 404"},
		{"untrusted path", false, "//another.example/article", "", 404, "invalid publication path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var visited string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/search" {
					if r.URL.Query().Get("mode") != "fast" {
						t.Error("publication used expensive search")
					}
					fmt.Fprintf(w, `{"results":[{"path":%q}]}`, tc.result)
					return
				}
				mu.Lock()
				visited = r.URL.Path
				mu.Unlock()
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(tc.status)
				io.WriteString(w, `<!doctype html><div class="document"><h1>Fixture</h1></div>`)
			}))
			defer srv.Close()
			profile := smokeProfile{API: srv.URL, Site: srv.URL, PublicationQuery: "example", RequireHomepage: tc.requireHomepage}
			assertSmokeError(t, checkSmokePublication(context.Background(), newSmokeHTTPClient(), profile), tc.want)
			mu.Lock()
			defer mu.Unlock()
			if visited != tc.visited {
				t.Errorf("visited %q, want %q", visited, tc.visited)
			}
		})
	}
}

func assertSmokeError(t *testing.T, err error, want string) {
	t.Helper()
	if want == "" && err == nil {
		return
	}
	if want != "" && err != nil && strings.Contains(err.Error(), want) {
		return
	}
	t.Fatalf("got %v, want %q", err, want)
}

func TestSmokeDocumentHeaders(t *testing.T) {
	const path = "docs/guide.md"
	git := "File: **" + path + "** | last_commit_id: `" + strings.Repeat("ab", 20) + "`"
	for _, tc := range []struct {
		name, header, doc string
		ok                bool
	}{
		{"Git", git, "body", true},
		{"Atlas", "File: **" + path + "**", "body", true},
		{"wrong path", "File: **docs/other.md**", "body", false},
		{"missing SHA", "File: **" + path + "** | last_commit_id: ``", "body", false},
		{"invalid SHA", "File: **" + path + "** | last_commit_id: `test`", "body", false},
		{"truncated", "File: **" + path + "** | TRUNCATED", "body", false},
		{"empty", git, " \n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkSmokeDocument(tc.header+"\n---\n"+tc.doc, path)
			if (err == nil) != tc.ok {
				t.Fatalf("unexpected validation result: %v", err)
			}
		})
	}
}
