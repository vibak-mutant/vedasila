package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	dto "github.com/prometheus/client_model/go"
	"github.com/vibak-mutant/vedasila/internal/auth"
	"github.com/vibak-mutant/vedasila/internal/config"
	"github.com/vibak-mutant/vedasila/internal/embedder"
	"github.com/vibak-mutant/vedasila/internal/metrics"
	"github.com/vibak-mutant/vedasila/internal/reranker"
	"github.com/vibak-mutant/vedasila/internal/store"
	"github.com/vibak-mutant/vedasila/internal/testdb"
)

func TestMCPAccessProfiles(t *testing.T) {
	read := []string{"browse_documents", "get_document", "get_toc", "list_documents", "read_section", "regex_scan", "search_all", "search_archive", "search_documents", "search_headings", "search_research"}
	write := []string{"create_document", "update_document", "delete_document", "patch_section", "insert_section"}
	maintenance := []string{"index_documents", "clear_index"}
	for _, tc := range []struct {
		name               string
		write, maintenance bool
	}{{"read", false, false}, {"editor", true, false}, {"operator", false, true}, {"all", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{EnableWrites: tc.write, EnableMaintenance: tc.maintenance}
			service := newMCPServer(cfg, &fusionSearcher{st: store.NewMemoryStore()}, nil, nil)
			mux := http.NewServeMux()
			authn, err := auth.New(t.Context(), auth.Config{LegacyAPIKey: "unit-fixture"})
			if err != nil {
				t.Fatal(err)
			}
			registerMCPRoutes(mux, authn, server.NewStreamableHTTPServer(service))
			httpServer := httptest.NewServer(mux)
			defer httpServer.Close()
			if c, err := connectSmokeMCP(t.Context(), httpServer.URL+"/mcp", "incorrect", httpServer.Client()); err == nil {
				c.Close()
				t.Fatal("invalid key accepted")
			}
			client, err := connectSmokeMCP(t.Context(), httpServer.URL+"/mcp", "unit-fixture", httpServer.Client())
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			available, err := client.ListTools(t.Context(), mcp.ListToolsRequest{})
			if err != nil {
				t.Fatal(err)
			}
			names := make([]string, 0, len(available.Tools))
			for _, tool := range available.Tools {
				names = append(names, tool.Name)
			}
			want := slices.Clone(read)
			var disabled []string
			if tc.write {
				want = append(want, write...)
			} else {
				disabled = append(disabled, write...)
			}
			if tc.maintenance {
				want = append(want, maintenance...)
			} else {
				disabled = append(disabled, maintenance...)
			}
			for _, tool := range available.Tools {
				if tool.Name != "update_document" && tool.Name != "delete_document" {
					continue
				}
				if _, old := tool.InputSchema.Properties["expected_last_commit_id"]; old || !slices.Contains(tool.InputSchema.Required, "expected_revision") {
					t.Errorf("%s: required arguments %v", tool.Name, tool.InputSchema.Required)
				}
			}
			slices.Sort(names)
			slices.Sort(want)
			if !slices.Equal(names, want) {
				t.Fatalf("tools/list = %v, want %v", names, want)
			}
			for _, name := range disabled {
				_, err := client.CallTool(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Name: name}})
				if err == nil || !strings.Contains(err.Error(), "not found") {
					t.Errorf("disabled tool %s returned %v", name, err)
				}
			}
		})
	}
}

func TestPublicSearchScope(t *testing.T) {
	embedding := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("[[1,0]]")) }))
	defer embedding.Close()
	st := store.NewMemoryStore()
	for _, repo := range []string{"blue", "orange", "private"} {
		if err := st.Insert(t.Context(), repo, []store.Document{{Path: "docs/" + repo + ".md", Hash: "current", Text: "Fixture " + repo, Vector: []float32{1, 0}}}); err != nil {
			t.Fatal(err)
		}
	}
	ranked := make(chan []string, 1)
	reranker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Texts []string }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		ranked <- request.Texts
		w.Write([]byte(`[{"index":0,"score":1},{"index":1,"score":0.9}]`))
	}))
	defer reranker.Close()
	searcher := newSearcher(t, st, reranker.URL)
	searcher.emb = embedder.New(embedder.Options{Backend: embedder.BackendTEI, BaseURL: embedding.URL})
	closed := http.NewServeMux()
	registerPublicSearch(closed, config.Config{}, searcher, nil)
	for _, method := range []string{"GET", "OPTIONS"} {
		w := httptest.NewRecorder()
		closed.ServeHTTP(w, httptest.NewRequest(method, "/api/search?q=fixture", nil))
		if w.Code != 404 {
			t.Errorf("%s without public repositories returned %d", method, w.Code)
		}
	}
	open := http.NewServeMux()
	verified := true
	view := func(repos []string) store.SearchVersions {
		if !verified {
			return nil
		}
		versions := make(store.SearchVersions, len(repos))
		for _, repo := range repos {
			versions[repo] = map[string]string{"docs/" + repo + ".md": "current"}
		}
		return versions
	}
	registerPublicSearch(open, config.Config{PublicSearchRepos: []string{"blue", "orange"}}, searcher, view)
	// During rolling deployment a peer can still insert a previous source's
	// path or revision under the currently public repository name.
	if err := st.Insert(t.Context(), "blue", []store.Document{
		{Path: "old/secret.md", Hash: "current", Text: "private path", Vector: []float32{1, 0}},
		{Path: "docs/blue.md", Hash: "stale", Text: "private content", Vector: []float32{0, 1}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query  string
		status int
		paths  []string
	}{
		{"", 200, []string{"blue", "orange"}}, {"&repo=orange", 200, []string{"orange"}},
		{"&mode=accurate", 200, []string{"blue", "orange"}},
		{"&repo=private", 404, nil}, {"&repo=", 404, nil}, {"&repo=blue&repo=private", 404, nil},
	} {
		w := httptest.NewRecorder()
		open.ServeHTTP(w, httptest.NewRequest("GET", "/api/search?q=fixture"+tc.query, nil))
		if w.Code != tc.status {
			t.Fatalf("%s: status %d, want %d", tc.query, w.Code, tc.status)
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("cacheable public response")
		}
		if w.Code != 200 {
			continue
		}
		var body struct{ Results []restSearchResult }
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		var paths []string
		for _, result := range body.Results {
			if strings.Contains(result.Snippet, "private") {
				t.Fatal("returned stale private content")
			}
			paths = append(paths, result.Path)
		}
		slices.Sort(paths)
		if !slices.Equal(paths, tc.paths) {
			t.Errorf("%s: got paths %v, want %v", tc.query, paths, tc.paths)
		}
	}
	select {
	case texts := <-ranked:
		if len(texts) != 2 || strings.Contains(strings.Join(texts, " "), "private") {
			t.Fatalf("reranker received unverified candidates: %v", texts)
		}
	default:
		t.Fatal("accurate search did not reach reranker")
	}
	verified = false
	w := httptest.NewRecorder()
	open.ServeHTTP(w, httptest.NewRequest("GET", "/api/search?q=fixture", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("unverified snapshot returned %d", w.Code)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("cacheable verification failure")
	}
}

func TestPublicSearchFillsVerifiedResults(t *testing.T) {
	t.Run("memory", func(t *testing.T) { verifyPublicSearchFillsResults(t, store.NewMemoryStore()) })
	t.Run("pgvector", func(t *testing.T) {
		pool := testdb.NewPool(t)
		if err := store.RunMigrations(t.Context(), pool, 2); err != nil {
			t.Fatal(err)
		}
		verifyPublicSearchFillsResults(t, store.NewPgvectorStore(pool))
	})
}

type publicSearchHookStore struct {
	store.VectorStore
	afterSearch func()
}

func (s publicSearchHookStore) Search(ctx context.Context, vec []float32, k int, filter store.SearchFilter, query string) ([]store.SearchResult, error) {
	rows, err := s.VectorStore.Search(ctx, vec, k, filter, query)
	s.afterSearch()
	return rows, err
}

func verifyPublicSearchFillsResults(t *testing.T, st store.VectorStore) {
	t.Helper()
	const (
		repo         = "blue"
		verifiedPath = "docs/visible.md"
		verifiedText = "Verified passage"
	)
	var docs []store.Document
	for i := range 4 {
		docs = append(docs, store.Document{
			Path: fmt.Sprintf("docs/unverified-%d.md", i), Hash: "old",
			Text: "Unverified passage", Vector: []float32{1, 0},
		})
	}
	docs = append(docs, store.Document{
		Path: verifiedPath, Hash: store.GenerationHash("current", "fixture"),
		Text: verifiedText, Vector: []float32{0.8, 0.6},
	})
	if err := st.Insert(t.Context(), repo, docs); err != nil {
		t.Fatal(err)
	}
	embedding := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[[1,0]]`))
	}))
	t.Cleanup(embedding.Close)
	var rerankCalls atomic.Int32
	var revokeOnSearch, revokeOnRerank, revoked atomic.Bool
	ranker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Texts []string }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || !slices.Equal(request.Texts, []string{verifiedPath + "\n" + verifiedText}) {
			t.Errorf("reranker must only receive the verified passage, got %v (%v)", request.Texts, err)
		}
		rerankCalls.Add(1)
		if revokeOnRerank.Load() {
			revoked.Store(true)
		}
		_, _ = w.Write([]byte(`[{"index":0,"score":1}]`))
	}))
	t.Cleanup(ranker.Close)
	searcher := newSearcher(t, publicSearchHookStore{st, func() {
		if revokeOnSearch.Load() {
			revoked.Store(true)
		}
	}}, ranker.URL)
	searcher.pool = 4
	searcher.emb = embedder.New(embedder.Options{Backend: embedder.BackendTEI, BaseURL: embedding.URL})
	view := func(_ []string) store.SearchVersions {
		if revoked.Load() {
			return store.SearchVersions{repo: {}}
		}
		return store.SearchVersions{repo: {verifiedPath: "current"}}
	}
	server := http.NewServeMux()
	registerPublicSearch(server, config.Config{PublicSearchRepos: []string{repo}}, searcher, view)
	type testCase struct {
		name, params string
		wantResults  int
		wantRerank   int32
		beforeRank   bool
		duringRank   bool
	}
	run := func(tc testCase) {
		t.Run(tc.name, func(t *testing.T) {
			rerankCalls.Store(0)
			revoked.Store(false)
			revokeOnSearch.Store(tc.beforeRank)
			revokeOnRerank.Store(tc.duringRank)
			w := httptest.NewRecorder()
			server.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/search?q=quartz"+tc.params, nil))
			var body struct{ Results []restSearchResult }
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusOK || len(body.Results) != tc.wantResults {
				t.Fatalf("want %d results, got HTTP %d: %s (%v)", tc.wantResults, w.Code, w.Body, err)
			}
			for _, hit := range body.Results {
				if hit.Path != "visible" || hit.Snippet != verifiedText {
					t.Errorf("unexpected result %+v", hit)
				}
			}
			if calls := rerankCalls.Load(); calls != tc.wantRerank {
				t.Errorf("reranker calls = %d, want %d", calls, tc.wantRerank)
			}
		})
	}
	for _, tc := range []testCase{
		{"fast-k1", "&k=1", 1, 0, false, false},
		{"fast-k2", "&k=2", 1, 0, false, false},
		{"accurate", "&k=1&mode=accurate", 1, 1, false, false},
		{"revoke-before-rerank", "&k=1&mode=accurate", 0, 0, true, false},
		{"revoke-during-rerank", "&k=1&mode=accurate", 0, 1, false, true},
	} {
		run(tc)
	}
	var crowded []store.Document
	for i := range 128 {
		crowded = append(crowded, store.Document{
			Path: fmt.Sprintf("docs/crowded-%03d.md", i), Hash: "old",
			Text: "Unverified passage", Vector: []float32{1, 0},
		})
	}
	if err := st.Insert(t.Context(), repo, crowded); err != nil {
		t.Fatal(err)
	}
	run(testCase{name: "fast-crowded", params: "&k=1", wantResults: 1})
	run(testCase{name: "accurate-crowded", params: "&k=1&mode=accurate", wantResults: 1, wantRerank: 1})
}

func TestPublicSearchRerankStopsOnRevocation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		maxBatch int
	}{
		{"gpu-retry", http.StatusServiceUnavailable, 2},
		{"cpu-fallback", http.StatusBadRequest, 2},
		{"next-batch", http.StatusOK, 1},
		{"split-batch", http.StatusRequestEntityTooLarge, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const repo = "blue"
			st := store.NewMemoryStore()
			docs := []store.Document{
				{Path: "docs/one.md", Hash: "current", Text: "First verified passage", Vector: []float32{1, 0}},
				{Path: "docs/two.md", Hash: "current", Text: "Second verified passage", Vector: []float32{0.8, 0.6}},
			}
			if err := st.Insert(t.Context(), repo, docs); err != nil {
				t.Fatal(err)
			}
			embedding := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`[[1,0]]`))
			}))
			defer embedding.Close()

			var gpuCalls, cpuCalls atomic.Int32
			var revoked atomic.Bool
			gpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct{ Texts []string }
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					http.Error(w, "invalid request", http.StatusBadRequest)
					return
				}
				if gpuCalls.Add(1) == 1 {
					revoked.Store(true)
					if tc.status != http.StatusOK {
						w.WriteHeader(tc.status)
						return
					}
				}
				result := make([]reranker.RankedIndex, len(request.Texts))
				for i := range result {
					result[i] = reranker.RankedIndex{Index: i, Score: 1}
				}
				_ = json.NewEncoder(w).Encode(result)
			}))
			defer gpu.Close()
			cpu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				cpuCalls.Add(1)
				_, _ = w.Write([]byte(`[{"index":0,"score":1},{"index":1,"score":0.9}]`))
			}))
			defer cpu.Close()

			searcher := newSearcher(t, st, "")
			searcher.rr = reranker.NewFailover(reranker.FailoverOptions{
				GPU: reranker.New(reranker.Options{URL: gpu.URL, MaxBatch: tc.maxBatch}),
				CPU: reranker.New(reranker.Options{URL: cpu.URL}),
			})
			searcher.emb = embedder.New(embedder.Options{Backend: embedder.BackendTEI, BaseURL: embedding.URL})
			view := func(_ []string) store.SearchVersions {
				if revoked.Load() {
					return store.SearchVersions{repo: {}}
				}
				return store.SearchVersions{repo: {docs[0].Path: "current", docs[1].Path: "current"}}
			}
			handler := restSearchHandler(searcher, []string{repo}, view)
			failureCounter := metrics.FusionLegFailures.WithLabelValues("rerank")
			var before, after dto.Metric
			if err := failureCounter.Write(&before); err != nil {
				t.Fatal(err)
			}
			record := httptest.NewRecorder()
			handler.ServeHTTP(record, httptest.NewRequest(http.MethodGet, "/api/search?q=quartz&mode=accurate&k=2", nil))
			if record.Code != http.StatusOK || strings.TrimSpace(record.Body.String()) != `{"results":[]}` {
				t.Errorf("revoked search returned HTTP %d: %s", record.Code, record.Body)
			}
			if g, c := gpuCalls.Load(), cpuCalls.Load(); g != 1 || c != 0 {
				t.Errorf("requests after revocation: GPU total = %d, CPU = %d, want one initial GPU request", g, c)
			}
			if err := failureCounter.Write(&after); err != nil || after.GetCounter().GetValue() != before.GetCounter().GetValue() {
				t.Errorf("revocation changed the reranker failure counter: before %v, after %v, error %v", before.GetCounter(), after.GetCounter(), err)
			}
			revoked.Store(false)
			record = httptest.NewRecorder()
			handler.ServeHTTP(record, httptest.NewRequest(http.MethodGet, "/api/search?q=quartz&mode=accurate&k=2", nil))
			if g, c := gpuCalls.Load(), cpuCalls.Load(); g != 1+int32(2/tc.maxBatch) || c != 0 {
				t.Errorf("next verified search used the wrong backend: GPU total = %d, CPU = %d", g, c)
			}
		})
	}
}
