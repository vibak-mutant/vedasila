package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vibak-mutant/vedasila/internal/embedder"
	"github.com/vibak-mutant/vedasila/internal/store"
	"github.com/vibak-mutant/vedasila/internal/testdb"
)

type lexicalFailure struct{ store.VectorStore }

func (lexicalFailure) SearchFullText(context.Context, string, int, store.SearchFilter) ([]store.SearchResult, error) {
	return nil, errors.New("private database detail")
}

func TestPublicSearchRateLimit(t *testing.T) {
	t.Run("memory", func(t *testing.T) { checkRateLimit(t, store.NewMemoryStore()) })
	t.Run("pgvector", func(t *testing.T) {
		pool := testdb.NewPool(t)
		if err := store.RunMigrations(t.Context(), pool, 2); err != nil {
			t.Fatal(err)
		}
		checkRateLimit(t, store.NewPgvectorStore(pool))
		pool.Close()
		// Verify that a real database outage cannot masquerade as zero hits.
		tei := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer tei.Close()
		f := fusionSearcher{emb: embedder.New(embedder.Options{BaseURL: tei.URL, Backend: embedder.BackendTEI}), st: store.NewPgvectorStore(pool)}
		handler := restSearchHandler(&f, []string{"blue"}, func([]string) store.SearchVersions {
			return store.SearchVersions{"blue": {"docs/blue.md": "current"}}
		})
		w := httptest.NewRecorder()
		start := time.Now()
		handler.ServeHTTP(w, httptest.NewRequest("GET", "/api/search?q=reserve", nil))
		t.Logf("closed pool status=%d duration=%s", w.Code, time.Since(start))
		if w.Code != 503 || w.Body.String() != `{"error":"search unavailable"}` {
			t.Fatalf("unexpected outage response: %d %s", w.Code, w.Body)
		}
	})
}

func checkRateLimit(t *testing.T, st store.VectorStore) {
	for _, repo := range []string{"blue", "orange", "private"} {
		if err := st.Insert(t.Context(), repo, []store.Document{
			{Path: "docs/old.md", Text: "reserve reserve reserve", Hash: "old", Vector: []float32{1, 0}},
			{Path: "docs/" + repo + ".md", Text: "reserve " + repo, Hash: store.GenerationHash("current", "fixture"), Vector: []float32{1, 0}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	var limited atomic.Bool
	limited.Store(true)
	var calls atomic.Int32
	tei := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if limited.Load() {
			http.Error(w, "private upstream detail", http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte("[[1,0]]"))
	}))
	defer tei.Close()
	f := fusionSearcher{emb: embedder.New(embedder.Options{BaseURL: tei.URL, Backend: embedder.BackendTEI}), st: st}
	verified := true
	revoke := false
	view := func(repos []string) store.SearchVersions {
		if !verified {
			return nil
		}
		if revoke {
			verified = false
		}
		v := make(store.SearchVersions)
		for _, repo := range repos {
			v[repo] = map[string]string{"docs/" + repo + ".md": "current", "docs/old.md": "current"}
		}
		return v
	}
	handler := restSearchHandler(&f, []string{"blue", "orange"}, view)
	request := func(query string, status int, attempts int32) string {
		t.Helper()
		before := calls.Load()
		w := httptest.NewRecorder()
		start := time.Now()
		handler.ServeHTTP(w, httptest.NewRequest("GET", "/api/search?"+query, nil))
		t.Logf("query=%s status=%d embedding_calls=%d duration=%s", query, w.Code, calls.Load()-before, time.Since(start))
		if w.Code != status || calls.Load()-before != attempts || strings.Contains(w.Body.String(), "private") {
			t.Fatalf("unexpected response: %d %s", w.Code, w.Body)
		}
		return w.Body.String()
	}
	for _, mode := range []string{modeFast, modeAccurate} {
		body := request("q=reserve&repo=orange&k=1&mode="+mode, 200, 1)
		var result struct {
			Results       []restSearchResult
			Degraded      bool
			Reason        string
			RetrievalMode string `json:"retrieval_mode"`
		}
		if json.Unmarshal([]byte(body), &result) != nil || !result.Degraded || result.RetrievalMode != "fts_only" || result.Reason != "embedding_rate_limited" || len(result.Results) != 1 || result.Results[0].Path != "orange" {
			t.Fatal(body)
		}
	}
	request("q=reserve&repo=private", 404, 0)
	request("q=reserve&repo=blue&repo=orange", 404, 0)
	revoke = true
	request("q=reserve", 503, 1)
	request("q=reserve", 503, 0)
	revoke = false
	verified = true
	if body := request("q=absent", 200, 1); !strings.Contains(body, `"results":[]`) {
		t.Fatal(body)
	}
	f.st = lexicalFailure{st}
	request("q=reserve", 503, 1)
	f.st = st
	before := calls.Load()
	rows, stats, err := f.searchDocuments(t.Context(), "reserve", 1, store.SearchFilter{Repos: []string{"orange"}}, modeFast)
	if err != nil || calls.Load()-before != 1 || len(rows) != 1 || rows[0].Repo != "orange" || stats.FTSReason != "embedding_rate_limited" {
		t.Fatalf("%+v %v", stats, err)
	}
	limited.Store(false)
	if body := request("q=reserve&repo=blue", 200, 1); strings.Contains(body, "fts_only") || !strings.Contains(body, "reserve blue") {
		t.Fatal(body)
	}
}

func TestDocumentSearchEmbeddingRecovery(t *testing.T) {
	var healthy atomic.Bool
	tei := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if healthy.Load() {
			_, _ = w.Write([]byte("[[1,0]]"))
			return
		}
		_, _ = w.Write([]byte("[[1]]"))
	}))
	defer tei.Close()
	st := store.NewMemoryStore()
	ctx := context.Background()
	for _, repo := range []string{"alpha", "beta"} {
		if err := st.Insert(ctx, repo, []store.Document{{Path: "a.md", Text: "reserve", Vector: []float32{1, 0}}}); err != nil {
			t.Fatal(err)
		}
	}
	f := fusionSearcher{emb: embedder.New(embedder.Options{BaseURL: tei.URL, Backend: embedder.BackendTEI, MaxDim: 2}), st: st}
	for _, mode := range []string{modeFast, modeAccurate} {
		found, stats, err := f.searchDocuments(ctx, "reserve", 5, store.SearchFilter{Repos: []string{"beta"}}, mode)
		if err != nil || stats.FTSReason != "embedding_error" || len(found) != 1 || found[0].Repo != "beta" {
			t.Fatalf("%s fallback found=%v stats=%+v error=%v", mode, found, stats, err)
		}
	}
	healthy.Store(true)
	found, stats, err := f.searchDocuments(ctx, "reserve", 5, store.SearchFilter{Repos: []string{"beta"}}, modeFast)
	if err != nil || stats.FTSReason != "" || len(found) != 1 {
		t.Fatalf("recovery found=%v stats=%+v error=%v", found, stats, err)
	}
}

func TestDocumentSearchReservesTimeForFTS(t *testing.T) {
	tei := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
		}
	}))
	defer tei.Close()
	f := fusionSearcher{emb: embedder.New(embedder.Options{BaseURL: tei.URL, Backend: embedder.BackendTEI}), st: store.NewMemoryStore()}
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	found, stats, err := f.searchDocuments(ctx, "absent", 5, store.SearchFilter{}, modeAccurate)
	if err != nil || stats.FTSReason != "embedding_timeout" || len(found) != 0 || ctx.Err() != nil {
		t.Fatalf("timeout found=%v stats=%+v err=%v", found, stats, err)
	}
	cancel()
	_, _, err = f.searchDocuments(ctx, "absent", 5, store.SearchFilter{}, modeFast)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled search error=%v", err)
	}
}
