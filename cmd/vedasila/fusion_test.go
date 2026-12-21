package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/vibak-mutant/vedasila/internal/reranker"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// fakeStore lets each test dictate exactly what the two indexes return.
type fakeStore struct {
	store.VectorStore
	chunks         []store.SearchResult
	chunkErr       error
	headings       []store.HeadingResult
	headingErr     error
	headingDegrade bool
	lastChunkK     int
	lastHeadCap    int
}

func (f *fakeStore) Search(_ context.Context, _ []float32, k int, _ store.SearchFilter, _ string) ([]store.SearchResult, error) {
	f.lastChunkK = k
	return f.chunks, f.chunkErr
}

func (f *fakeStore) SearchHeadings(_ context.Context, _ string, _ []float32, filter store.SearchFilter, limit int) ([]store.HeadingResult, bool, error) {
	f.lastHeadCap = limit
	var hits []store.HeadingResult
	for _, h := range f.headings {
		if filter.Matches(h.Repo, h.Path) {
			hits = append(hits, h)
		}
	}
	return hits, f.headingDegrade, f.headingErr
}

func chunk(path, text string, score float32) store.SearchResult {
	return store.SearchResult{
		Document: store.Document{Repo: "handbook", Path: path, Text: text},
		Score:    score,
	}
}

// rerankServer returns a TEI-compatible stub that orders texts by the supplied
// index order. order[0] becomes the top hit.
func rerankServer(t *testing.T, order []int, status int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/info" {
			_ = json.NewEncoder(w).Encode(map[string]any{"model_id": "stub"})
			return
		}
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		out := make([]map[string]any, 0, len(order))
		for rank, idx := range order {
			out = append(out, map[string]any{"index": idx, "score": 1.0 - float64(rank)*0.1})
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
}

// newSearcher builds a searcher whose embedding step is bypassed: the fake
// store ignores the vector, so a nil embedder would panic — we use a stub that
// returns a fixed vector instead.
func newSearcher(t *testing.T, st store.VectorStore, rerankURL string) *fusionSearcher {
	t.Helper()
	return newSearcherFailover(t, st, rerankURL, "")
}

func newSearcherFailover(t *testing.T, st store.VectorStore, gpuURL, cpuURL string) *fusionSearcher {
	t.Helper()
	var gpu, cpu *reranker.Client
	if gpuURL != "" {
		gpu = reranker.New(reranker.Options{URL: gpuURL, Timeout: 2 * time.Second})
	}
	if cpuURL != "" {
		cpu = reranker.New(reranker.Options{URL: cpuURL, Timeout: 2 * time.Second})
	}
	var rr *reranker.Failover
	if gpu != nil || cpu != nil {
		rr = reranker.NewFailover(reranker.FailoverOptions{GPU: gpu, CPU: cpu, ProbeEvery: time.Hour})
	}
	return &fusionSearcher{
		emb:         nil, // never called: tests use searchWithVector
		st:          st,
		rr:          rr,
		pool:        50,
		headingPool: 20,
	}
}

func TestFusionFastModeSkipsExtraLegs(t *testing.T) {
	st := &fakeStore{
		chunks:   []store.SearchResult{chunk("docs/a.md", "alpha", 0.9)},
		headings: []store.HeadingResult{{Repo: "handbook", Path: "docs/b.md", HeadingPath: "# B"}},
	}
	srv := rerankServer(t, []int{0}, 0)
	defer srv.Close()
	f := newSearcher(t, st, srv.URL)

	res, stats, err := f.searchWithVector(context.Background(), "q", []float32{1}, 5, nil, modeFast)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if stats.Mode != modeFast {
		t.Errorf("mode = %q, want %q", stats.Mode, modeFast)
	}
	if stats.RerankOK {
		t.Error("fast mode must not call the reranker")
	}
	// Fast mode over-fetches fragments so that collapsing them to distinct
	// documents still yields k results.
	if st.lastChunkK != 5*fastOverfetch {
		t.Errorf("fast mode must over-fetch, got %d want %d", st.lastChunkK, 5*fastOverfetch)
	}
	if len(res) != 1 || res[0].Path != "docs/a.md" {
		t.Errorf("unexpected results: %+v", res)
	}
}

func TestFusionAccurateUsesPoolAndMergesThreeLegs(t *testing.T) {
	st := &fakeStore{
		chunks: []store.SearchResult{
			chunk("docs/a.md", "alpha", 0.9),
			chunk("docs/b.md", "beta", 0.8),
			chunk("docs/c.md", "gamma", 0.7),
		},
		headings: []store.HeadingResult{
			{Repo: "handbook", Path: "docs/c.md", HeadingPath: "# C"},
		},
	}
	// Reranker flips the order: c, b, a.
	srv := rerankServer(t, []int{2, 1, 0}, 0)
	defer srv.Close()
	f := newSearcher(t, st, srv.URL)

	res, stats, err := f.searchWithVector(context.Background(), "q", []float32{1}, 3, nil, modeAccurate)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if st.lastChunkK != 50 {
		t.Errorf("accurate mode must pull the configured pool, got %d", st.lastChunkK)
	}
	if st.lastHeadCap != 20 {
		t.Errorf("heading pool = %d, want 20", st.lastHeadCap)
	}
	if !stats.RerankOK || !stats.HeadingsOK {
		t.Errorf("both optional legs should have succeeded: %+v", stats)
	}
	// docs/c.md is first in the rerank leg AND present in the heading leg,
	// so fusion must lift it above docs/a.md which leads only one list.
	if len(res) == 0 || res[0].Path != "docs/c.md" {
		t.Errorf("expected docs/c.md to win the fusion, got %+v", res)
	}
}

func TestFusionDegradesWhenRerankerFails(t *testing.T) {
	st := &fakeStore{
		chunks: []store.SearchResult{
			chunk("docs/a.md", "alpha", 0.9),
			chunk("docs/b.md", "beta", 0.8),
		},
	}
	srv := rerankServer(t, nil, http.StatusInternalServerError)
	defer srv.Close()
	f := newSearcher(t, st, srv.URL)

	res, stats, err := f.searchWithVector(context.Background(), "q", []float32{1}, 5, nil, modeAccurate)
	if err != nil {
		t.Fatalf("a failing reranker must not fail the search: %v", err)
	}
	if stats.RerankOK {
		t.Error("stats must record that reranking did not happen")
	}
	if stats.RerankSkipped == "" {
		t.Error("stats must carry a reason for skipping")
	}
	if len(res) != 2 || res[0].Path != "docs/a.md" {
		t.Errorf("must fall back to base ordering, got %+v", res)
	}
}

func TestFusionDegradesWhenHeadingsFail(t *testing.T) {
	st := &fakeStore{
		chunks:     []store.SearchResult{chunk("docs/a.md", "alpha", 0.9)},
		headingErr: errors.New("heading index down"),
	}
	srv := rerankServer(t, []int{0}, 0)
	defer srv.Close()
	f := newSearcher(t, st, srv.URL)

	res, stats, err := f.searchWithVector(context.Background(), "q", []float32{1}, 5, nil, modeAccurate)
	if err != nil {
		t.Fatalf("a failing heading index must not fail the search: %v", err)
	}
	if stats.HeadingsOK {
		t.Error("stats must record the heading leg as failed")
	}
	if len(res) != 1 {
		t.Errorf("search must still return chunk results, got %+v", res)
	}
}

func TestFusionChunkFailureIsFatal(t *testing.T) {
	st := &fakeStore{chunkErr: errors.New("db down")}
	f := newSearcher(t, st, "")

	if _, _, err := f.searchWithVector(context.Background(), "q", []float32{1}, 5, nil, modeAccurate); err == nil {
		t.Fatal("chunk search is the mandatory leg — its failure must surface")
	}
}

func TestFusionWithoutRerankerFallsBackToFast(t *testing.T) {
	st := &fakeStore{chunks: []store.SearchResult{chunk("docs/a.md", "alpha", 0.9)}}
	f := newSearcher(t, st, "") // no reranker configured

	res, stats, err := f.searchWithVector(context.Background(), "q", []float32{1}, 5, nil, modeAccurate)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if stats.Mode != modeFast {
		t.Errorf("without a reranker the search must report fast mode, got %q", stats.Mode)
	}
	if len(res) != 1 {
		t.Errorf("unexpected results: %+v", res)
	}
}

func TestFusionHeadingOnlyDocumentSurfacesWithHeadingText(t *testing.T) {
	st := &fakeStore{
		chunks: []store.SearchResult{chunk("docs/a.md", "alpha", 0.9)},
		headings: []store.HeadingResult{
			{Repo: "handbook", Path: "docs/only-heading.md", HeadingPath: "# Only / ## Heading"},
		},
	}
	srv := rerankServer(t, []int{0}, 0)
	defer srv.Close()
	f := newSearcher(t, st, srv.URL)

	res, _, err := f.searchWithVector(context.Background(), "q", []float32{1}, 5, nil, modeAccurate)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var found *fusionResult
	for i := range res {
		if res[i].Path == "docs/only-heading.md" {
			found = &res[i]
		}
	}
	if found == nil {
		t.Fatalf("document found only by the heading leg must still be returned: %+v", res)
	}
	if found.Source != "heading" || found.Text != "# Only / ## Heading" {
		t.Errorf("heading-only hit must carry its heading path as text, got %+v", *found)
	}
}

func TestFastModeCollapsesFragmentsToDocuments(t *testing.T) {
	// Three fragments of the same file plus one of another: a caller asking
	// for 2 results wants 2 documents, not 2 excerpts from the same page.
	st := &fakeStore{chunks: []store.SearchResult{
		chunk("docs/a.md", "first fragment", 0.9),
		chunk("docs/a.md", "second fragment", 0.88),
		chunk("docs/a.md", "third fragment", 0.87),
		chunk("docs/b.md", "other file", 0.5),
	}}
	f := newSearcher(t, st, "")

	res, _, err := f.searchWithVector(context.Background(), "q", []float32{1}, 2, nil, modeFast)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(res) != 2 {
		t.Fatalf("want 2 documents, got %d: %+v", len(res), res)
	}
	if res[0].Path != "docs/a.md" || res[1].Path != "docs/b.md" {
		t.Errorf("want one hit per document, got %s and %s", res[0].Path, res[1].Path)
	}
}

// TestEmptyChunksStillReturnsHeadings: the heading index is an independent
// signal, so an empty chunk result must not discard what it found.
func TestEmptyChunksStillReturnsHeadings(t *testing.T) {
	st := &fakeStore{
		headings: []store.HeadingResult{
			{Repo: "handbook", Path: "docs/found-by-heading.md", HeadingPath: "# Found", Score: 0.5},
		},
	}
	srv := rerankServer(t, nil, 0)
	defer srv.Close()
	f := newSearcher(t, st, srv.URL)

	res, _, err := f.searchWithVector(context.Background(), "q", []float32{1}, 5, nil, modeAccurate)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(res) != 1 || res[0].Path != "docs/found-by-heading.md" {
		t.Fatalf("heading-only hit must survive an empty chunk result, got %+v", res)
	}
	if res[0].Source != "heading" {
		t.Errorf("source = %q, want %q", res[0].Source, "heading")
	}
}

func TestFusionEmptyChunksReturnsNothing(t *testing.T) {
	st := &fakeStore{} // both legs empty
	srv := rerankServer(t, nil, 0)
	defer srv.Close()
	f := newSearcher(t, st, srv.URL)

	res, _, err := f.searchWithVector(context.Background(), "q", []float32{1}, 5, nil, modeAccurate)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(res) != 0 {
		t.Errorf("expected no results, got %+v", res)
	}
}

func TestFusionFailsOverToCPUWithoutDroppingTheLeg(t *testing.T) {
	st := &fakeStore{
		chunks: []store.SearchResult{
			chunk("docs/a.md", "alpha", 0.9),
			chunk("docs/b.md", "beta", 0.8),
			chunk("docs/c.md", "gamma", 0.7),
		},
		// Heading vote for c, same as the three-leg GPU test: otherwise
		// 1st+3rd vs 3rd+1st is a tie and hybrid order wins.
		headings: []store.HeadingResult{
			{Repo: "handbook", Path: "docs/c.md", HeadingPath: "# C"},
		},
	}
	gpu := rerankServer(t, nil, http.StatusInternalServerError)
	defer gpu.Close()
	cpu := rerankServer(t, []int{2, 1, 0}, 0)
	defer cpu.Close()
	f := newSearcherFailover(t, st, gpu.URL, cpu.URL)

	res, stats, err := f.searchWithVector(context.Background(), "q", []float32{1}, 3, nil, modeAccurate)
	if err != nil {
		t.Fatalf("CPU failover must not fail the search: %v", err)
	}
	if !stats.RerankOK {
		t.Error("CPU success is still a live rerank leg, not a drop")
	}
	if stats.RerankBackend != reranker.BackendCPU {
		t.Errorf("backend = %q, want cpu", stats.RerankBackend)
	}
	if stats.RerankSkipped != "" {
		t.Errorf("skipped = %q, want empty", stats.RerankSkipped)
	}
	if len(res) == 0 || res[0].Path != "docs/c.md" {
		t.Errorf("CPU ranking must enter the fusion, got %+v", res)
	}
}

func TestFusionRespectsK(t *testing.T) {
	st := &fakeStore{chunks: []store.SearchResult{
		chunk("docs/a.md", "a", 0.9), chunk("docs/b.md", "b", 0.8),
		chunk("docs/c.md", "c", 0.7), chunk("docs/d.md", "d", 0.6),
	}}
	srv := rerankServer(t, []int{0, 1, 2, 3}, 0)
	defer srv.Close()
	f := newSearcher(t, st, srv.URL)

	res, _, err := f.searchWithVector(context.Background(), "q", []float32{1}, 2, nil, modeAccurate)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(res) != 2 {
		t.Errorf("k=2 must cap the result at 2, got %d", len(res))
	}
}

// TestHeadingLegRespectsMultipleRepos checks that heading-only results respect the same scope as chunks.
func TestHeadingLegRespectsMultipleRepos(t *testing.T) {
	st := &fakeStore{
		chunks: []store.SearchResult{chunk("docs/a.md", "alpha", 0.9)},
		headings: []store.HeadingResult{
			{Repo: "handbook", Path: "docs/wanted.md", HeadingPath: "# Wanted"},
			{Repo: "some-other-repo", Path: "docs/foreign.md", HeadingPath: "# Foreign"},
		},
	}
	srv := rerankServer(t, []int{0}, 0)
	defer srv.Close()
	f := newSearcher(t, st, srv.URL)

	res, _, err := f.searchWithVector(context.Background(), "q", []float32{1}, 5,
		[]string{"handbook", "catalog"}, modeAccurate)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, r := range res {
		if r.Path == "docs/foreign.md" {
			t.Errorf("document from an unrequested repo leaked into results: %+v", res)
		}
	}
}

// TestSearchErrorsAreTyped ensures callers can classify failures without
// matching on message text.
func TestSearchErrorsAreTyped(t *testing.T) {
	st := &fakeStore{chunkErr: errors.New("db down")}
	f := newSearcher(t, st, "")

	_, _, err := f.searchWithVector(context.Background(), "q", []float32{1}, 5, nil, modeAccurate)
	if err == nil {
		t.Fatal("expected an error")
	}
	if !errors.Is(err, ErrChunkSearch) {
		t.Errorf("chunk failure must wrap ErrChunkSearch, got %v", err)
	}
	if !errors.Is(err, st.chunkErr) {
		t.Error("chunk failure must preserve the original store error")
	}
}

// TestHeadingDegradedIsRecorded checks that a heading index answering without
// its vector half is visible in the stats rather than passing for healthy.
func TestHeadingDegradedIsRecorded(t *testing.T) {
	st := &fakeStore{
		chunks:         []store.SearchResult{chunk("docs/a.md", "alpha", 0.9)},
		headings:       []store.HeadingResult{{Repo: "handbook", Path: "docs/b.md", HeadingPath: "# B"}},
		headingDegrade: true,
	}
	srv := rerankServer(t, []int{0}, 0)
	defer srv.Close()
	f := newSearcher(t, st, srv.URL)

	_, stats, err := f.searchWithVector(context.Background(), "q", []float32{1}, 5, nil, modeAccurate)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !stats.HeadingsDegraded {
		t.Error("degraded heading search must be recorded in stats")
	}
	if !stats.HeadingsOK {
		t.Error("degraded is not the same as failed — the leg still returned data")
	}
}

func TestFusionSamePathInTwoReposStaysTwoDocuments(t *testing.T) {
	inRepo := func(repo, path, text string) store.SearchResult {
		return store.SearchResult{Document: store.Document{Repo: repo, Path: path, Text: text}, Score: 0.9}
	}
	for _, mode := range []string{modeFast, modeAccurate} {
		t.Run(mode, func(t *testing.T) {
			st := &fakeStore{
				chunks: []store.SearchResult{
					inRepo("handbook", "README.md", "kb readme"),
					inRepo("catalog", "README.md", "core readme"),
				},
				headings: []store.HeadingResult{{Repo: "workshop", Path: "README.md", HeadingPath: "# Infra"}},
			}
			srv := rerankServer(t, []int{1, 0}, 0)
			defer srv.Close()
			f := newSearcher(t, st, srv.URL)

			res, _, err := f.searchWithVector(context.Background(), "readme", []float32{1}, 5, nil, mode)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]string{}
			for _, r := range res {
				got[r.Repo] = r.Text
			}
			if got["handbook"] != "kb readme" || got["catalog"] != "core readme" {
				t.Errorf("documents from different repos collapsed: %+v", res)
			}
			if mode == modeAccurate && got["workshop"] != "# Infra" {
				t.Errorf("heading-only document lost or mislabelled: %+v", res)
			}
		})
	}
}
