package main

import (
	"bytes"
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/vibak-mutant/vedasila/internal/config"
	"github.com/vibak-mutant/vedasila/internal/embedder"
	glclient "github.com/vibak-mutant/vedasila/internal/gitlab"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/metrics"
	"github.com/vibak-mutant/vedasila/internal/store"
	"github.com/vibak-mutant/vedasila/internal/testdb"
)

type scopeSearchResponse struct {
	Results []struct {
		corpusEntry
		Filename string         `json:"filename"`
		File     string         `json:"file"`
		Source   string         `json:"source"`
		Read     map[string]any `json:"read_section"`
	} `json:"results"`
	Scope         store.SearchScope         `json:"scope"`
	RetrievalMode string                    `json:"retrieval_mode"`
	Degraded      bool                      `json:"degraded"`
	Reason        string                    `json:"reason"`
	Backfill      bool                      `json:"backfill_in_progress"`
	SourceStatus  map[string]snapshotStatus `json:"source_status"`
}

func scopeResponse(t *testing.T, result *mcp.CallToolResult, want store.SearchScope) scopeSearchResponse {
	t.Helper()
	wire, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var got scopeSearchResponse
	if err := json.Unmarshal(wire, &got); err != nil || got.Scope != want || got.Results == nil {
		t.Fatalf("scope response %s: %v", wire, err)
	}
	return got
}

func TestRegexFailureDoesNotLogPattern(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)
	st := store.NewMemoryStore()
	idx := indexer.New(nil, st, nil, []indexer.RepoConfig{{Name: "manual"}})
	req := mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: map[string]any{"pattern": "[private-regex"}}}
	res, err := regexScanHandler(st, idx)(t.Context(), req)
	if err != nil || !res.IsError || !strings.Contains(buf.String(), "regex scan failed") || strings.Contains(buf.String(), "private-regex") {
		t.Fatalf("unexpected regex failure diagnostic: %v, %s", err, buf.String())
	}
}

func TestMCPCorpusScopeContract(t *testing.T) {
	t.Run("memory", func(t *testing.T) { verifyMCPCorpusScope(t, store.NewMemoryStore(), false) })
	t.Run("pgvector", func(t *testing.T) {
		pool := testdb.NewPool(t)
		if err := store.RunMigrations(t.Context(), pool, 2); err != nil {
			t.Fatal(err)
		}
		verifyMCPCorpusScope(t, store.NewPgvectorStore(pool), true)
	})
}

func verifyMCPCorpusScope(t *testing.T, st store.VectorStore, hasHeadings bool) {
	t.Helper()
	ctx := t.Context()
	const (
		mainRepo = "main-kb"
		ops      = "docs/docs/x.md"
		research = "docs/research/storage-design.md"
		archive  = "docs/archive/services/legacy-tracker.md"
		body     = "# Quartz\n\nquartz evidence"
	)
	rev := fmt.Sprintf("%x", sha1.Sum([]byte(fmt.Sprintf("blob %d\x00%s", len(body), body))))
	var changed atomic.Bool
	git := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, rawPath, ok := strings.Cut(r.URL.Path, "/files/")
		if !ok || !slices.Contains([]string{ops + "/raw", research + "/raw", archive + "/raw"}, rawPath) {
			http.NotFound(w, r)
			return
		}
		if changed.Load() {
			fmt.Fprint(w, body+" changed")
			return
		}
		fmt.Fprint(w, body)
	}))
	defer git.Close()
	gl := glclient.New(git.URL, "fixture")
	fixtures := []struct {
		repo, path string
		vec        []float32
	}{
		{mainRepo, "docs/blocked/old.md", []float32{1, 0}},
		{mainRepo, ops, []float32{0.6, 0.8}},
		{mainRepo, research, []float32{0.8, 0.6}},
		{mainRepo, archive, []float32{1, 0}},
		{"knowledge-base", research, []float32{1, 0}},
		{"retired-source", "docs/retired-only.md", []float32{1, 0}},
	}
	for _, f := range fixtures {
		if err := st.Insert(ctx, f.repo, []store.Document{{Path: f.path, Text: body, Vector: f.vec, Hash: rev}}); err != nil {
			t.Fatal(err)
		}
		if err := st.SaveHeadings(ctx, f.repo, f.path, []store.HeadingRow{
			{Path: f.path, LineStart: 1, LineEnd: 3, Level: 1, Title: "Quartz", HeadingPath: "# Quartz", Embedding: f.vec},
		}); err != nil {
			t.Fatal(err)
		}
	}
	idx := indexer.New(nil, st, gl, []indexer.RepoConfig{
		{Name: mainRepo, Project: "example/manual", CorpusRoots: &store.CorpusRoots{Research: "docs/research/", Archive: "docs/archive/"}, Path: "docs", Exclude: []string{"docs/blocked"}},
		{Name: "knowledge-base", Project: "example/help", Path: "docs"},
		{Name: "atlas", SourceType: "atlas_api"},
	})
	var degrade atomic.Bool
	var limited atomic.Bool
	var calls atomic.Int32
	tei := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if limited.Load() {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if degrade.Load() {
			fmt.Fprint(w, "[[1]]")
			return
		}
		fmt.Fprint(w, "[[1,0]]")
	}))
	defer tei.Close()
	rank := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct{ Texts []string }
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		results := make([]map[string]any, 0, len(input.Texts))
		for i, text := range input.Texts {
			if strings.Contains(text, "docs/blocked/") {
				t.Error("reranker received an excluded document")
			}
			results = append(results, map[string]any{"index": i, "score": 1.0 / float64(i+1)})
		}
		json.NewEncoder(w).Encode(results)
	}))
	defer rank.Close()
	searcher := newSearcher(t, st, rank.URL)
	searcher.emb = embedder.New(embedder.Options{BaseURL: tei.URL, Backend: embedder.BackendTEI, MaxDim: 2})
	mcpServer := httptest.NewServer(server.NewStreamableHTTPServer(newMCPServer(config.Config{}, searcher, gl, idx, nil)))
	defer mcpServer.Close()
	c, err := client.NewStreamableHttpClient(mcpServer.URL, transport.WithHTTPBasicClient(mcpServer.Client()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	init, err := c.Initialize(ctx, mcp.InitializeRequest{Params: mcp.InitializeParams{ClientInfo: mcp.Implementation{Name: "fixture", Version: "1"}}})
	if err != nil {
		t.Fatal(err)
	}
	tools, err := c.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	advertised := map[string]mcp.Tool{}
	for _, tool := range tools.Tools {
		advertised[tool.Name] = tool
	}
	call := func(name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		result, err := c.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: name, Arguments: args}})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return result
	}
	parse := func(name string, args map[string]any, scope store.SearchScope) (scopeSearchResponse, string) {
		t.Helper()
		result := call(name, args)
		if result.IsError || len(result.Content) == 0 {
			t.Fatalf("%s: %v", name, result)
		}
		return scopeResponse(t, result, scope), result.Content[0].(mcp.TextContent).Text
	}

	limited.Store(true)
	for _, name := range []string{"search_documents", "search_headings"} {
		before := calls.Load()
		got, text := parse(name, map[string]any{"repo": mainRepo, "query": "quartz"}, store.ScopeOperational)
		want := 1
		if name == "search_headings" && !hasHeadings {
			want = 0
		}
		if !got.Degraded || calls.Load()-before != 1 || len(got.Results) != want || (want == 1 && got.Results[0].Path != ops) {
			t.Fatalf("%s: calls=%d response=%+v", name, calls.Load()-before, got)
		}
		if name == "search_documents" && (got.Reason != "embedding_rate_limited" || got.RetrievalMode != "fts_only" || !strings.Contains(text, "full-text-only")) {
			t.Fatalf("missing fallback notice: %+v %s", got, text)
		}
	}
	limited.Store(false)

	for _, tc := range []struct {
		name, intent, path string
		scope              store.SearchScope
	}{
		{"search_documents", "runbooks", ops, store.ScopeOperational},
		{"search_research", "investigations", research, store.ScopeResearch},
		{"search_archive", "historical", archive, store.ScopeArchive},
		{"search_all", "explicitly", "", store.ScopeAll},
	} {
		tool := advertised[tc.name]
		if !strings.Contains(tool.Description, tc.intent) || !strings.Contains(init.Instructions, tc.name) ||
			len(tool.InputSchema.Properties) != 4 || !slices.Equal(tool.InputSchema.Required, []string{"query"}) {
			t.Fatalf("search tool contract for %s: %+v", tc.name, tool)
		}
		for _, mode := range []string{modeFast, modeAccurate} {
			for _, fallback := range []bool{false, true} {
				degrade.Store(fallback)
				limit := 1
				if tc.scope == store.ScopeAll {
					limit = 3
				}
				got, text := parse(tc.name, map[string]any{"repo": mainRepo, "query": "quartz", "mode": mode, "k": limit}, tc.scope)
				if len(got.Results) != limit || (got.RetrievalMode == "fts_only") != fallback ||
					strings.Contains(text, searchRerankUnavailable) {
					t.Fatalf("%s/%s fallback=%t: %+v", tc.name, mode, fallback, got)
				}
				for _, r := range got.Results {
					if r.Repo != mainRepo || r.Read["expected_revision"] != rev || r.Read["excerpt"] != body ||
						r.Read["root"] != true || r.Read["filename"] != r.Path || "docs/"+r.Filename != r.Path ||
						!strings.Contains(text, "File: **"+r.Filename+"**\nCategory: "+string(r.Category)) {
						t.Fatalf("%s/%s invalid citation: %+v", tc.name, mode, r)
					}
					if tc.scope != store.ScopeAll && (r.Category != tc.scope || r.Path != tc.path) {
						t.Fatalf("%s leaked a different scope: %+v", tc.name, r)
					}
					if r.Category != store.ScopeOperational && (r.Applicability == "" || !strings.Contains(text, r.Applicability)) {
						t.Fatalf("%s missing applicability warning", tc.name)
					}
				}
			}
		}
	}
	degrade.Store(false)

	for _, scope := range []store.SearchScope{store.ScopeOperational, store.ScopeResearch, store.ScopeArchive, store.ScopeAll} {
		for _, name := range []string{"search_headings", "regex_scan"} {
			var prop map[string]any
			raw, _ := json.Marshal(advertised[name].InputSchema.Properties["scope"])
			if err := json.Unmarshal(raw, &prop); err != nil || prop["default"] != "operational" || len(prop["enum"].([]any)) != 4 {
				t.Fatalf("%s scope schema: %s", name, raw)
			}
			args := map[string]any{"repo": mainRepo, "query": "quartz", "pattern": "quartz"}
			if scope != store.ScopeOperational {
				args["scope"] = scope
			}
			for _, fallback := range []bool{false, true} {
				degrade.Store(fallback)
				got, content := parse(name, args, scope)
				want := 1
				if scope == store.ScopeAll {
					want = 3
				}
				if name == "search_headings" && !hasHeadings {
					want = 0
				}
				if len(got.Results) != want || got.Degraded != (name == "search_headings" && fallback) {
					t.Fatalf("%s/%s: %+v", name, scope, got)
				}
				for _, result := range got.Results {
					if result.Repo != mainRepo || scope != store.ScopeAll && result.Category != scope ||
						"docs/"+result.Filename != result.Path || !strings.Contains(content, string(result.Category)) {
						t.Fatalf("%s produced out-of-scope hit: %+v", name, result)
					}
					if name == "search_headings" && (result.File != result.Filename || !strings.Contains(content, `"file":"`+result.Filename+`"`)) ||
						name == "regex_scan" && !strings.Contains(content, "File: **"+result.Filename+"**") {
						t.Fatalf("%s has inconsistent filenames: %s", name, content)
					}
				}
			}
		}
	}
	degrade.Store(false)
	for name, scope := range map[string]store.SearchScope{
		"search_documents": store.ScopeOperational, "search_research": store.ScopeResearch,
		"search_archive": store.ScopeArchive, "search_all": store.ScopeAll,
		"regex_scan": store.ScopeOperational, "search_headings": store.ScopeOperational,
	} {
		if name == "search_headings" && !hasHeadings {
			continue
		}
		query := map[string]any{"repo": mainRepo, "query": "quartz"}
		if name == "regex_scan" {
			query = map[string]any{"repo": mainRepo, "pattern": "quartz"}
		}
		hits, content := parse(name, query, scope)
		if len(hits.Results) == 0 || scope == store.ScopeOperational && hits.Results[0].Path != ops {
			t.Fatalf("%s: unexpected results %+v", name, hits)
		}
		hit := hits.Results[0]
		var textFilename string
		if name == "search_headings" {
			var wire scopeSearchResponse
			if err := json.Unmarshal([]byte(content), &wire); err != nil || len(wire.Results) != 1 {
				t.Fatalf("invalid headings text: %s", content)
			}
			textFilename = wire.Results[0].File
		} else {
			_, tail, _ := strings.Cut(content, " | File: **")
			textFilename, _, _ = strings.Cut(tail, "**\n")
		}
		for _, filename := range []string{textFilename, hit.Filename} {
			args := map[string]any{"repo": hit.Repo, "filename": filename}
			for _, tool := range []string{"get_document", "get_toc", "read_section"} {
				want := "quartz evidence"
				if tool == "get_toc" {
					want = "# Quartz"
				}
				if tool == "read_section" {
					args["heading_path"] = "# Quartz"
				}
				res := call(tool, args)
				if res.IsError || !strings.Contains(res.Content[0].(mcp.TextContent).Text, want) {
					t.Fatalf("%s → %s(%q): %+v", name, tool, filename, res)
				}
				if tool == "read_section" && res.StructuredContent.(map[string]any)["path"] != hit.Path {
					t.Fatalf("%s → %s(%q) opened a different file", name, tool, filename)
				}
			}
		}
	}
	metrics.HeadingBackfillPendingRepos.Set(1)
	defer metrics.HeadingBackfillPendingRepos.Set(0)
	opHeadings, _ := parse("search_headings", map[string]any{"query": "quartz", "scope": "operational"}, store.ScopeOperational)
	if !opHeadings.Backfill {
		t.Fatal("eligible Atlas backfill missing from operational headings")
	}
	researchHeadings, _ := parse("search_headings", map[string]any{"query": "quartz", "scope": "research"}, store.ScopeResearch)
	if researchHeadings.Backfill {
		t.Fatal("research headings inherited Atlas backfill status")
	}
	for _, name := range []string{"search_headings", "regex_scan"} {
		for _, invalid := range []any{"unknown", "", 42} {
			if !call(name, map[string]any{"query": "quartz", "pattern": "quartz", "scope": invalid}).IsError {
				t.Fatalf("%s accepted invalid scope %v", name, invalid)
			}
		}
	}
	for _, name := range []string{"list_documents", "browse_documents"} {
		for _, args := range []map[string]any{{}, {"repo": "retired-source", "heading_depth": 2}} {
			res := call(name, args)
			if strings.Contains(res.Content[0].(mcp.TextContent).Text, "retired-only") {
				t.Errorf("%s exposed a removed source", name)
			}
		}
		if !call(name, map[string]any{"repo": 123}).IsError {
			t.Errorf("%s broadened an invalid repository filter", name)
		}
		catalog := call(name, map[string]any{"repo": mainRepo})
		text := catalog.Content[0].(mcp.TextContent).Text
		if catalog.IsError || !strings.Contains(text, research) || !strings.Contains(text, archive) || strings.Contains(text, "docs/blocked") {
			t.Fatalf("%s hid specialized paths: %s", name, text)
		}
	}

	const unknown = "unconfigured-label-probe"
	call("search_headings", map[string]any{"repo": unknown, "query": "quartz"})
	if metrics.SearchHeadingsDuration.DeleteLabelValues(unknown) || metrics.SearchHeadingsTotal.DeleteLabelValues(unknown, "false") {
		t.Error("created a metric for an unconfigured repository")
	}
	support, _ := parse("search_documents", map[string]any{"repo": "knowledge-base", "query": "quartz"}, store.ScopeOperational)
	if len(support.Results) != 1 || support.Results[0].Path != research || support.Results[0].Category != store.ScopeOperational {
		t.Fatalf("support source was classified by display name: %+v", support)
	}
	for _, repo := range []string{"knowledge-base", "atlas", "retired-source"} {
		empty, _ := parse("search_archive", map[string]any{"repo": repo, "query": "quartz"}, store.ScopeArchive)
		if len(empty.Results) != 0 || len(empty.SourceStatus) != 0 {
			t.Fatalf("empty source intersection widened: %+v", empty)
		}
	}
	opsAll, text := parse("search_documents", map[string]any{"query": "quartz"}, store.ScopeOperational)
	if _, ok := opsAll.SourceStatus["atlas"]; !ok || len(opsAll.Results) != 2 || !strings.Contains(text, "Atlas snapshot") {
		t.Fatalf("operational sources/status missing: %+v", opsAll)
	}
	found, text := parse("search_research", map[string]any{"query": "quartz"}, store.ScopeResearch)
	if _, ok := found.SourceStatus["atlas"]; ok || len(found.Results) != 1 || strings.Contains(text, "Atlas snapshot") {
		t.Fatalf("research inherited operational sources/status: %+v", found)
	}
	args := found.Results[0].Read
	read := call("read_section", args)
	label, _ := read.StructuredContent.(map[string]any)
	warning, _ := label["applicability"].(string)
	if read.IsError || len(read.Content) != 1 || !strings.HasSuffix(read.Content[0].(mcp.TextContent).Text, body) ||
		label["category"] != "research" || label["path"] != research || warning == "" {
		t.Fatalf("read_section changed content or omitted category: %+v", read)
	}
	changed.Store(true)
	stale := call("read_section", args)
	if !stale.IsError || !strings.Contains(stale.Content[0].(mcp.TextContent).Text, "same tool and scope") {
		t.Fatalf("changed revision was accepted: %+v", stale)
	}

	mux := http.NewServeMux()
	registerPublicSearch(mux, config.Config{PublicSearchRepos: []string{mainRepo}}, searcher, func(_ []string) store.SearchVersions {
		return store.SearchVersions{mainRepo: {ops: rev, research: rev, archive: rev}}
	})
	out := httptest.NewRecorder()
	mux.ServeHTTP(out, httptest.NewRequest("GET", "/api/search?q=quartz&scope=operational", nil))
	if out.Code != 200 || !strings.Contains(out.Body.String(), "research/storage-design") ||
		!strings.Contains(out.Body.String(), "archive/services/legacy-tracker") || strings.Contains(out.Body.String(), "\"category\"") {
		t.Fatalf("public REST scope or shape changed: HTTP %d %s", out.Code, out.Body.String())
	}

	// Check retrieval using representative queries across all scopes.
	for _, tc := range []struct {
		tool, path, query string
		scope             store.SearchScope
	}{
		{"search_documents", "docs/infrastructure/storage.md", "storage connection timers", store.ScopeOperational},
		{"search_research", "docs/research/storage-protocol.md", "storage connection timers", store.ScopeResearch},
		{"search_archive", archive, "OldTracker", store.ScopeArchive},
	} {
		if tc.scope == store.ScopeArchive {
			if err := st.Delete(ctx, mainRepo, archive); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.Insert(ctx, mainRepo, []store.Document{
			{Path: tc.path, Text: tc.query, Vector: []float32{1, 0}, Hash: rev},
		}); err != nil {
			t.Fatal(err)
		}
		got, _ := parse(tc.tool, map[string]any{"repo": mainRepo, "query": tc.query, "mode": modeFast, "k": 1}, tc.scope)
		if len(got.Results) != 1 || got.Results[0].Path != tc.path {
			t.Fatalf("%s control %q: %+v", tc.tool, tc.query, got)
		}
	}
}

func TestGitCorpusRoots(t *testing.T) {
	idx := indexer.New(nil, nil, nil, []indexer.RepoConfig{
		{Name: "docs", SourceType: "git", URL: "https://example.org/docs.git", Branch: "main", CorpusRoots: &store.CorpusRoots{Research: "notes/", Archive: "old/"}},
		{Name: "other", SourceType: "git", URL: "https://example.org/other.git", Branch: "main"},
	})
	f := corpusFilter(idx, "", store.ScopeResearch)
	if !f.Matches("docs", "notes/one.md") || f.Matches("other", "notes/one.md") || f.Matches("docs", "docs/research/one.md") || f.Category("docs", "old/a.md") != store.ScopeArchive {
		t.Fatal("unexpected Git scope selection")
	}
}

func TestSearchFilenamesFollowEachSource(t *testing.T) {
	idx := indexer.New(nil, nil, nil, []indexer.RepoConfig{
		{Name: "manual", Path: "manual/v1/", Exclude: []string{"manual/v1/private"}},
		{Name: "plain", SourceType: "git", Path: "docs"},
		{Name: "root"},
		{Name: "model", SourceType: "atlas_api", Path: "docs"},
	})
	filter := corpusFilter(idx, "", store.ScopeAll)
	hits := []fusionResult{
		{Repo: "manual", Path: "manual/v10/x.md", Text: "wrong prefix"},
		{Repo: "manual", Path: "manual/v1/private/x.md", Text: "excluded"},
		{Repo: "manual", Path: "manual/v1/../x.md", Text: "escape"},
		{Repo: "manual", Path: "manual/v1//x.md", Text: "absolute"},
		{Repo: "manual", Path: "manual/v1/./x.md", Text: "alias"},
		{Repo: "manual", Path: "manual/v1", Text: "directory"},
		{Repo: "removed", Path: "x.md", Text: "unknown"},
	}
	res := formatSearchResults(t.Context(), idx, filter, hits, false)
	if len(scopeResponse(t, res, store.ScopeAll).Results) != 0 || !strings.HasPrefix(res.Content[0].(mcp.TextContent).Text, "No documents found") {
		t.Fatalf("exposed unresolved results: %+v", res)
	}
	hits = append(hits,
		fusionResult{Repo: "manual", Path: "manual/v1/basics/x.md", Source: "heading", Text: "# Guide", Revision: "current"},
		fusionResult{Repo: "plain", Path: "docs/docs/x.md", Text: "nested"},
		fusionResult{Repo: "root", Path: "docs/x.md", Text: "root"},
		fusionResult{Repo: "model", Path: "docs/x.md", Text: "snapshot"},
	)
	res = formatSearchResults(t.Context(), idx, filter, hits, false)
	got := scopeResponse(t, res, store.ScopeAll)
	text := res.Content[0].(mcp.TextContent).Text
	if len(got.Results) != 4 || !strings.HasPrefix(text, "Result 1 is a heading-only match") || strings.Count(text, " | File: **") != 4 {
		t.Fatalf("wrong labels after filtering: %s", text)
	}
	for i, filename := range []string{"basics/x.md", "docs/x.md", "docs/x.md", "docs/x.md"} {
		hit := got.Results[i]
		_, resolved, _, err := resolveDocPath(idx, hit.Repo, hit.Filename, false)
		if err != nil || resolved != hit.Path || hit.Filename != filename || !strings.Contains(text, "Repo: "+hit.Repo+" | File: **"+filename+"**") {
			t.Errorf("unusable search result: %+v, %v", hit, err)
		}
	}
}

func TestHeadingSearchPinnedFilename(t *testing.T) {
	const body = "# Quartz\n\nExact detail."
	rev := indexer.GitBlobID([]byte(body), 40)
	_, gl := newFake(t, body)
	st := &fakeStore{VectorStore: store.NewMemoryStore(), headings: []store.HeadingResult{
		{Repo: "manual", Path: "docs/docs/x.md", Revision: rev, HeadingPath: "# Quartz", Level: 1},
	}}
	idx := indexer.New(nil, st, gl, []indexer.RepoConfig{{Name: "manual", Project: "example/manual", Path: "docs"}})
	tei := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "[[1,0]]")
	}))
	defer tei.Close()
	emb := embedder.New(embedder.Options{BaseURL: tei.URL, Backend: embedder.BackendTEI, MaxDim: 2})
	req := mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: map[string]any{"query": "Quartz"}}}
	res, err := searchHeadingsHandler(emb, st, idx)(t.Context(), req)
	if err != nil || res.IsError {
		t.Fatal(res, err)
	}
	got := scopeResponse(t, res, store.ScopeOperational)
	if len(got.Results) != 1 {
		t.Fatalf("unexpected hits: %+v", got)
	}
	hit := got.Results[0]
	if hit.File != "docs/x.md" || hit.Filename != hit.File || hit.Path != "docs/docs/x.md" ||
		hit.Read["root"] != true || hit.Read["filename"] != hit.Path || hit.Read["expected_revision"] != rev {
		t.Fatalf("unexpected heading reference: %+v", hit)
	}
	req.Params.Arguments = hit.Read
	read, err := readSectionHandler(st, idx)(t.Context(), req)
	if err != nil || read.IsError || !strings.Contains(read.Content[0].(mcp.TextContent).Text, body) {
		t.Fatal(read, err)
	}
}
