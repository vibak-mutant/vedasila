package main

import (
	"bytes"
	"encoding/json"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/vibak-mutant/vedasila/internal/auth"
	"github.com/vibak-mutant/vedasila/internal/config"
	"github.com/vibak-mutant/vedasila/internal/embedder"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/store"
	"github.com/vibak-mutant/vedasila/internal/testdb"
)

// The search of the web interface over a real clone and index, compared with
// the search of MCP.
func TestWebSearch(t *testing.T) {
	t.Run("memory", func(t *testing.T) { verifyWebSearch(t, store.NewMemoryStore()) })
	t.Run("pgvector", func(t *testing.T) {
		pool := testdb.NewPool(t)
		if err := store.RunMigrations(t.Context(), pool, 2); err != nil {
			t.Fatal(err)
		}
		verifyWebSearch(t, store.NewPgvectorStore(pool))
	})
}

var webHit = regexp.MustCompile(`href="(/ui/found/[^"]+)"`)

func verifyWebSearch(t *testing.T, st store.VectorStore) {
	t.Helper()
	ctx := t.Context()
	const gauge = "# Gauge\n\nHow it is kept.\n\n## Storage\n\nDry shelf.\n\n## Inspection\n\nquartz-bracket has seven divisions.\n"
	repo := indexer.RepoConfig{Name: "manual", SourceType: "git", URL: fixtureURL, Branch: "main", Path: "docs",
		Extensions: []string{".md"}, Exclude: []string{"docs/private"},
		CorpusRoots: &store.CorpusRoots{Research: "docs/research/", Archive: "docs/archive/"}}
	f := newRepoFixture(t, repo, map[string]string{
		"docs/index.md":          "# Manual\n\nWelcome.\n",
		"docs/guides/gauge.md":   gauge,
		"docs/research/study.md": "# Study\n\nquartz-bracket study\n",
		"docs/archive/old.md":    "# Old\n\nquartz-bracket before\n",
		"docs/private/hidden.md": "# Hidden\n\nquartz-bracket hidden-marker\n",
		"outside.md":             "# Outside\n\nquartz-bracket outside-marker\n",
	})

	var down atomic.Bool
	embedding := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Input []string `json:"inputs"`
		}
		if down.Load() || json.NewDecoder(r.Body).Decode(&request) != nil {
			http.Error(w, "unavailable", http.StatusBadRequest)
			return
		}
		vectors := make([][]float32, len(request.Input))
		// Only the passages about the bracket are near a query about it.
		for i, text := range request.Input {
			vectors[i] = []float32{0, 1}
			if strings.Contains(text, "quartz") || strings.Contains(text, "divisions") {
				vectors[i] = []float32{1, 0}
			}
		}
		_ = json.NewEncoder(w).Encode(vectors)
	}))
	defer embedding.Close()
	emb := embedder.New(embedder.Options{Backend: embedder.BackendTEI, BaseURL: embedding.URL})
	idx := indexer.New(emb, st, []indexer.RepoConfig{f.repo})
	idx.ConfigurePublicSearch([]string{"manual"})
	searcher := &fusionSearcher{emb: emb, st: st, pool: 50, headingPool: 20}
	index := func() {
		t.Helper()
		if result := idx.IndexRepo(ctx, f.repo, false); result.Err != nil {
			t.Fatalf("index: %v %s", result.Err, result.Message)
		}
	}
	index()

	mux := http.NewServeMux()
	authenticator, err := auth.New(ctx, auth.Config{LegacyAPIKey: webKey})
	if err != nil {
		t.Fatal(err)
	}
	var mcpCalls atomic.Int32
	registerMCPRoutes(mux, authenticator, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { mcpCalls.Add(1) }))
	cfg := config.Config{Web: true, APIKey: webKey, PublicSearchRepos: []string{"manual"}}
	if err := registerWeb(mux, cfg, nil, idx, webSearch{searcher: searcher, idx: idx}, nil); err != nil {
		t.Fatal(err)
	}
	registerPublicSearch(mux, cfg, searcher, idx.PublicSearchVersions)
	server := httptest.NewServer(mux)
	defer server.Close()

	var logs lockedBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(target string) (int, string, string) {
		t.Helper()
		res, err := client.Get(server.URL + target)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, string(body), res.Header.Get("Location")
	}
	if code, body, _ := get("/ui/search/results?q=quartz-bracket"); code != 401 || strings.Contains(body, "gauge") {
		t.Fatalf("without a session: %d %s", code, body)
	}
	res, err := client.PostForm(server.URL+"/ui/login", url.Values{"key": {webKey}})
	if err != nil || res.StatusCode != http.StatusSeeOther {
		t.Fatalf("sign-in: %v %v", res, err)
	}
	res.Body.Close()

	// The files and revisions of one search, by the interface and by MCP.
	uiSearch := func(scope, repoName string) (map[string]*url.URL, string) {
		t.Helper()
		code, body, _ := get("/ui/search/results?" + url.Values{"q": {"quartz-bracket"}, "scope": {scope}, "repo": {repoName}}.Encode())
		if code != 200 {
			t.Fatalf("%s: %d %s", scope, code, body)
		}
		hits := map[string]*url.URL{}
		for _, match := range webHit.FindAllStringSubmatch(body, -1) {
			u, err := url.Parse(html.UnescapeString(match[1]))
			if err != nil {
				t.Fatal(err)
			}
			hits[strings.TrimPrefix(u.Path, "/ui/found/manual/")] = u
		}
		return hits, body
	}
	mcpSearch := func(scope store.SearchScope, repoName string) scopeSearchResponse {
		t.Helper()
		args := map[string]any{"query": "quartz-bracket", "k": 10}
		if repoName != "" {
			args["repo"] = repoName
		}
		result, err := searchHandler(searcher, idx, scope)(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: args}})
		if err != nil || result.IsError {
			t.Fatalf("MCP search: %v %+v", err, result)
		}
		return scopeResponse(t, result, scope)
	}
	compare := func(scope store.SearchScope, repoName string) []string {
		t.Helper()
		ui, body := uiSearch(string(scope), repoName)
		reference := mcpSearch(scope, repoName)
		var files []string
		for _, r := range reference.Results {
			files = append(files, r.Filename)
			u := ui[r.Filename]
			if u == nil {
				t.Errorf("%s: MCP found %s, the interface did not", scope, r.Filename)
			} else if u.Query().Get("rev") != r.Read["expected_revision"] {
				t.Errorf("%s: %s: revision %q, MCP %v", scope, r.Filename, u.Query().Get("rev"), r.Read["expected_revision"])
			}
		}
		if len(ui) != len(files) {
			t.Errorf("%s: the interface found %d, MCP %v", scope, len(ui), files)
		}
		lacks := []string{"hidden-marker", "outside-marker", "private/", "outside.md"}
		for _, text := range lacks {
			if strings.Contains(body, text) {
				t.Errorf("%s shows %q", scope, text)
			}
		}
		for name, source := range reference.SourceStatus {
			if stale := source.Status != "fresh"; stale != strings.Contains(body, "index of "+name) {
				t.Errorf("%s: source %s is %s for MCP, the interface says otherwise", scope, name, source.Status)
			}
		}
		slices.Sort(files)
		return files
	}
	for scope, want := range map[store.SearchScope][]string{
		store.ScopeOperational: {"guides/gauge.md"},
		store.ScopeResearch:    {"research/study.md"},
		store.ScopeArchive:     {"archive/old.md"},
		store.ScopeAll:         {"archive/old.md", "guides/gauge.md", "research/study.md"},
	} {
		got := compare(scope, "")
		// The in-memory and vector legs rank every document, so the sets can
		// hold more than the matching ones, never less.
		for _, file := range want {
			if !slices.Contains(got, file) {
				t.Errorf("%s: %v lacks %s", scope, got, file)
			}
		}
		for _, file := range got {
			category := "operational"
			if strings.HasPrefix(file, "research/") {
				category = "research"
			} else if strings.HasPrefix(file, "archive/") {
				category = "archive"
			}
			if scope != store.ScopeAll && category != string(scope) {
				t.Errorf("%s holds %s", scope, file)
			}
		}
	}
	compare(store.ScopeAll, "manual")
	if got := compare(store.ScopeAll, "absent"); len(got) != 0 {
		t.Errorf("unknown repository: %v", got)
	}

	// The cookie of the interface changes nothing on /mcp and /api/search.
	sessionCookies := jar.Cookies(mustURL(t, server.URL+"/ui/"))
	if len(sessionCookies) != 1 {
		t.Fatalf("cookies: %v", sessionCookies)
	}
	public := func(path string, cookie bool) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if cookie {
			req.AddCookie(sessionCookies[0])
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(body)
	}
	if code, _ := public("/mcp", true); code != 401 || mcpCalls.Load() != 0 {
		t.Errorf("the cookie opened /mcp: %d", code)
	}
	if len(jar.Cookies(mustURL(t, server.URL+"/mcp"))) != 0 || len(jar.Cookies(mustURL(t, server.URL+"/api/search"))) != 0 {
		t.Error("a browser would send the cookie outside the interface")
	}
	plainCode, plain := public("/api/search?q=quartz-bracket", false)
	withCode, with := public("/api/search?q=quartz-bracket", true)
	if plainCode != withCode || plain != with {
		t.Errorf("the cookie changed /api/search: %d %s / %d %s", plainCode, plain, withCode, with)
	}

	// A hit opens the current page at its section.
	click := func(u *url.URL) (int, string, string) {
		t.Helper()
		return get(u.EscapedPath() + "?" + u.RawQuery)
	}
	hits, _ := uiSearch("operational", "")
	hit := hits["guides/gauge.md"]
	if hit == nil {
		t.Fatal("no hit")
	}
	code, _, location := click(hit)
	if code != http.StatusSeeOther || location != "/ui/r/manual/guides/gauge.md#inspection" {
		t.Fatalf("open %s: %d %q", hit, code, location)
	}
	code, body, _ := get("/ui/r/manual/guides/gauge.md")
	if code != 200 || !strings.Contains(body, `id="inspection"`) {
		t.Fatalf("page: %d", code)
	}

	// The clone moves on while the embedder is down: the index keeps the old
	// text, the search says that it ran without vectors and the page warns.
	f.write("docs/guides/gauge.md", "# Gauge\n\n## Inspection\n\nnine-divisions replaced it.\n")
	f.run(f.author, "commit", "-qam", "change")
	f.run(f.author, "push", "-q", "origin", "main")
	down.Store(true)
	idx.IndexRepo(ctx, f.repo, false)
	hits, body = uiSearch("operational", "")
	if reference := mcpSearch(store.ScopeOperational, ""); reference.RetrievalMode != "fts_only" || !strings.Contains(body, "full-text search only") {
		t.Errorf("degraded search: MCP %q, interface %s", reference.RetrievalMode, body)
	}
	if hit = hits["guides/gauge.md"]; hit == nil {
		t.Fatalf("no full-text hit: %s", body)
	}
	code, body, location = click(hit)
	if code != 200 || location != "" || !strings.Contains(body, "changed since it was indexed") || !strings.Contains(body, "nine-divisions") {
		t.Fatalf("stale hit: %d %q %s", code, location, body)
	}
	if strings.Contains(body, "seven divisions") {
		t.Error("the page shows the indexed text")
	}

	// Indexed again, the same search opens the new text without a warning.
	down.Store(false)
	index()
	code, body, _ = get("/ui/search/results?q=nine-divisions")
	match := webHit.FindStringSubmatch(body)
	if code != 200 || match == nil || strings.Contains(body, "full-text search only") {
		t.Fatalf("after indexing: %d %s", code, body)
	}
	code, _, location = get(html.UnescapeString(match[1]))
	if code != http.StatusSeeOther || !strings.HasPrefix(location, "/ui/r/manual/guides/gauge.md") {
		t.Errorf("open after indexing: %d %q", code, location)
	}

	// A deleted document is not found, whatever the index still holds.
	f.run(f.author, "rm", "-q", "docs/guides/gauge.md")
	f.run(f.author, "commit", "-qm", "delete")
	f.run(f.author, "push", "-q", "origin", "main")
	down.Store(true)
	idx.IndexRepo(ctx, f.repo, false)
	down.Store(false)
	if code, body, _ = get(html.UnescapeString(match[1])); code != 404 || !strings.Contains(body, `role="search"`) {
		t.Errorf("deleted: %d", code)
	}

	for _, text := range []string{"quartz-bracket", "nine-divisions", "seven divisions"} {
		if strings.Contains(logs.String(), text) {
			t.Errorf("the log holds %q: %s", text, logs.String())
		}
	}
}

// lockedBuffer collects the log of goroutines which may outlive the test.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
