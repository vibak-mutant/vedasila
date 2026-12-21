//go:build integration

package main

// Benchmark a pre-indexed repository using BENCHMARK_DATABASE_URL and OLLAMA_URL.
// SEARCH_GOLDEN_FILE and SEARCH_GOLDEN_REPO select a different labelled corpus.
// Each gold label is relative to docs/ and omits the .md extension.
// The default corpus is examples/demo-repo, indexed under the name handbook.

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/vibak-mutant/vedasila/internal/embedder"
	"github.com/vibak-mutant/vedasila/internal/reranker"
	"github.com/vibak-mutant/vedasila/internal/store"
)

type qualityResult struct {
	top1, top5, count int
	mrr               float64
	latency           []time.Duration
}

func (r qualityResult) report(t *testing.T, label string) {
	t.Helper()
	if r.count == 0 {
		t.Fatalf("%s: no queries evaluated", label)
	}
	sort.Slice(r.latency, func(i, j int) bool { return r.latency[i] < r.latency[j] })
	median := r.latency[len(r.latency)/2]
	t.Logf("%-10s top-1 %5.1f%%  top-5 %5.1f%%  MRR %.3f  median %v",
		label,
		100*float64(r.top1)/float64(r.count),
		100*float64(r.top5)/float64(r.count),
		r.mrr/float64(r.count),
		median.Round(time.Millisecond))
}

func (r qualityResult) top1Pct() float64 {
	if r.count == 0 {
		return 0
	}
	return 100 * float64(r.top1) / float64(r.count)
}

func (r qualityResult) top5Pct() float64 {
	if r.count == 0 {
		return 0
	}
	return 100 * float64(r.top5) / float64(r.count)
}

func (r qualityResult) mrrAvg() float64 {
	if r.count == 0 {
		return 0
	}
	return r.mrr / float64(r.count)
}

// Use the search pool when configured. Prefixes are model-specific and an
// empty value must reach the embedder unchanged.
func benchmarkEmbeddingOptions(indexURL string) (embedder.Options, error) {
	backend := embedder.Backend(strings.ToLower(getenvOr("EMBEDDER_BACKEND", "ollama")))
	if backend != embedder.BackendOllama && backend != embedder.BackendTEI {
		return embedder.Options{}, fmt.Errorf("unsupported EMBEDDER_BACKEND %q", backend)
	}
	model := os.Getenv("OLLAMA_MODEL")
	if model == "" {
		return embedder.Options{}, fmt.Errorf("OLLAMA_MODEL is required")
	}
	dim, err := strconv.Atoi(getenvOr("EMBEDDING_DIM", "1024"))
	if err != nil || dim < 1 || dim > 65535 {
		return embedder.Options{}, fmt.Errorf("EMBEDDING_DIM must be 1..65535 for a pgvector index")
	}
	return embedder.Options{
		Backend: backend, Model: model, MaxDim: dim,
		BaseURL: getenvOr("OLLAMA_SEARCH_URL", indexURL), PoolLabel: "bench",
		QueryPrefix: os.Getenv("EMBED_QUERY_PREFIX"), DocPrefix: os.Getenv("EMBED_DOC_PREFIX"),
		APIKey: os.Getenv("OLLAMA_API_KEY"),
	}, nil
}

func TestBenchmarkEmbeddingOptions(t *testing.T) {
	for _, tc := range []struct {
		name, backend, model, dim, query, doc, search string
		wantDim                                       int
	}{
		{"default-dimension", "", "qwen3-embedding:0.6b", "", "", "", "", 1024},
		{"prefixed-TEI", "TEI", "fixture/e5", "768", "query: ", "passage: ", "http://search.example", 768},
		{"unprefixed-TEI", "tei", "fixture/plain", "384", "", "", "", 384},
		{"invalid-dimension", "ollama", "fixture", "oops", "", "", "", 0},
		{"missing-model", "ollama", "", "1024", "", "", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("EMBEDDER_BACKEND", tc.backend)
			t.Setenv("OLLAMA_MODEL", tc.model)
			t.Setenv("EMBEDDING_DIM", tc.dim)
			t.Setenv("EMBED_QUERY_PREFIX", tc.query)
			t.Setenv("EMBED_DOC_PREFIX", tc.doc)
			t.Setenv("OLLAMA_SEARCH_URL", tc.search)
			opts, err := benchmarkEmbeddingOptions("http://index.example")
			if tc.wantDim == 0 {
				if err == nil {
					t.Fatal("invalid settings accepted")
				}
				return
			}
			origin := tc.search
			if origin == "" {
				origin = "http://index.example"
			}
			backend := strings.ToLower(tc.backend)
			if backend == "" {
				backend = "ollama"
			}
			if err != nil || opts.Model != tc.model || opts.MaxDim != tc.wantDim || opts.QueryPrefix != tc.query || opts.DocPrefix != tc.doc || opts.BaseURL != origin || string(opts.Backend) != backend {
				t.Fatalf("embedding profile does not match the configured model, dimension, prefixes or endpoint: %v", err)
			}
		})
	}
}

func TestRetrievalQuality(t *testing.T) {
	dbURL := os.Getenv("BENCHMARK_DATABASE_URL")
	if dbURL == "" {
		t.Skip("BENCHMARK_DATABASE_URL not set")
	}
	embURL := os.Getenv("OLLAMA_URL")
	if embURL == "" {
		t.Skip("OLLAMA_URL not set")
	}

	queries := readGoldenSet(t, getenvOr("SEARCH_GOLDEN_FILE", "testdata/search_golden.json"))
	repo := getenvOr("SEARCH_GOLDEN_REPO", "handbook")

	ctx := context.Background()
	pool, err := store.NewReadOnlyVectorPool(ctx, dbURL)
	if err != nil {
		t.Fatal("cannot open benchmark database")
	}
	defer pool.Close()

	opts, err := benchmarkEmbeddingOptions(embURL)
	if err != nil {
		t.Fatal(err)
	}
	matches, err := store.HasSearchableIndex(ctx, pool, opts.Model, opts.MaxDim)
	if err != nil {
		t.Fatalf("read benchmark index metadata: %v", err)
	}
	if !matches {
		t.Fatalf("benchmark needs a populated index matching OLLAMA_MODEL=%q and EMBEDDING_DIM=%d", opts.Model, opts.MaxDim)
	}
	emb := embedder.New(opts)
	if err := emb.WaitReady(ctx, 2*time.Minute); err != nil {
		t.Fatalf("embedder not ready: %v", err)
	}

	var gpu, cpu *reranker.Client
	if u := os.Getenv("RERANK_URL"); u != "" {
		gpu = reranker.New(reranker.Options{URL: u, Timeout: 15 * time.Second})
	}
	if u := os.Getenv("RERANK_FALLBACK_URL"); u != "" {
		cpu = reranker.New(reranker.Options{URL: u, Timeout: 15 * time.Second})
	}
	var rr *reranker.Failover
	if gpu != nil || cpu != nil {
		rr = reranker.NewFailover(reranker.FailoverOptions{GPU: gpu, CPU: cpu})
		if err := rr.Ready(ctx); err != nil {
			t.Logf("reranker unreachable (%v) — accurate mode will degrade", err)
		}
	}

	searcher := &fusionSearcher{
		emb:         emb,
		st:          store.NewPgvectorStore(pool),
		rr:          rr,
		pool:        50,
		headingPool: 20,
	}

	byMode := map[string]*qualityResult{modeFast: {}, modeAccurate: {}}
	perType := map[string]map[string]*qualityResult{
		modeFast: {}, modeAccurate: {},
	}

	for _, mode := range []string{modeFast, modeAccurate} {
		for _, q := range queries {
			started := time.Now()
			res, stats, err := searcher.Search(ctx, q.Q, 5, store.SearchFilter{Repos: []string{repo}}, mode)
			if stats.FTSReason != "" {
				t.Fatalf("hybrid benchmark lost query embeddings: %s", stats.FTSReason)
			}
			if err != nil {
				t.Fatalf("search %q: %v", q.Q, err)
			}
			elapsed := time.Since(started)

			gold := make(map[string]bool, len(q.Gold))
			for _, g := range q.Gold {
				gold["docs/"+g+".md"] = true
			}
			rank := 0
			for i, r := range res {
				if gold[r.Path] {
					rank = i + 1
					break
				}
			}

			if perType[mode][q.Type] == nil {
				perType[mode][q.Type] = &qualityResult{}
			}
			tagg := perType[mode][q.Type]
			tagg.count++
			// Empty-gold control groups (junk/missing) stay in the per-type
			// report but do not enter the overall gate denominator.
			if len(q.Gold) == 0 {
				continue
			}
			agg := byMode[mode]
			agg.count++
			agg.latency = append(agg.latency, elapsed)
			if rank == 1 {
				agg.top1++
				tagg.top1++
			}
			if rank > 0 {
				agg.top5++
				tagg.top5++
				agg.mrr += 1.0 / float64(rank)
				tagg.mrr += 1.0 / float64(rank)
			}
		}
	}

	byMode[modeFast].report(t, modeFast)
	byMode[modeAccurate].report(t, modeAccurate)

	t.Log("per query type (fast -> accurate):")
	types := make([]string, 0, len(perType[modeFast]))
	for k := range perType[modeFast] {
		types = append(types, k)
	}
	sort.Strings(types)
	for _, ty := range types {
		f, a := perType[modeFast][ty], perType[modeAccurate][ty]
		t.Log(fmt.Sprintf("  %-12s n=%-3d  top-1 %5.1f%% -> %5.1f%%  top-5 %5.1f%% -> %5.1f%%  MRR %.3f -> %.3f",
			ty, f.count, f.top1Pct(), a.top1Pct(), f.top5Pct(), a.top5Pct(), f.mrrAvg(), a.mrrAvg()))
	}

	const gate = 66.0
	if got := byMode[modeAccurate].top1Pct(); got < gate {
		t.Errorf("accurate mode top-1 %.1f%% is below the %.1f%% gate", got, gate)
	}
	if fast, acc := byMode[modeFast].top1Pct(), byMode[modeAccurate].top1Pct(); acc < fast {
		t.Errorf("fusion made things worse: accurate %.1f%% < fast %.1f%%", acc, fast)
	}
}

func getenvOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
