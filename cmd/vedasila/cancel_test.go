package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/vibak-mutant/vedasila/internal/config"
	"github.com/vibak-mutant/vedasila/internal/embedder"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/metrics"
	"github.com/vibak-mutant/vedasila/internal/reranker"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// stalledStore answers a search with one passage and one heading. Its heading
// search can stall until the request ends.
type stalledStore struct {
	store.VectorStore
	stall   bool
	reached chan struct{}
}

func (s *stalledStore) rows() []store.SearchResult {
	return []store.SearchResult{{Document: store.Document{Repo: "manual", Path: "docs/a.md", Text: "quartz"}, Score: 1}}
}

func (s *stalledStore) Search(context.Context, []float32, int, store.SearchFilter, string) ([]store.SearchResult, error) {
	return s.rows(), nil
}

func (s *stalledStore) SearchFullText(context.Context, string, int, store.SearchFilter) ([]store.SearchResult, error) {
	return s.rows(), nil
}

func (s *stalledStore) SearchHeadings(ctx context.Context, _ string, _ []float32, _ store.SearchFilter, _ int) ([]store.HeadingResult, bool, error) {
	if !s.stall {
		return nil, false, nil
	}
	s.reached <- struct{}{}
	<-ctx.Done()
	return nil, false, ctx.Err()
}

// A search which its caller drops, as a reader who types on does, is not a
// failure of the embedder or of a ranking leg. One which runs out of time is.
func TestDroppedSearchIsNoFailure(t *testing.T) {
	repo := indexer.RepoConfig{Name: "manual", SourceType: "git", URL: fixtureURL, Branch: "main", Path: "docs",
		Extensions: []string{".md"}}
	f := newRepoFixture(t, repo, map[string]string{"docs/a.md": "# A\n\nquartz\n"})

	value := func(c prometheus.Collector) float64 {
		t.Helper()
		var m dto.Metric
		if err := c.(prometheus.Metric).Write(&m); err != nil {
			t.Fatal(err)
		}
		return m.GetCounter().GetValue() + float64(m.GetHistogram().GetSampleCount())
	}

	for _, stage := range []string{"embedding", "embedding answer", "headings", "reranking"} {
		for _, surface := range []string{"ui", "mcp"} {
			for _, end := range []string{"cancel", "timeout"} {
				t.Run(stage+" "+surface+" "+end, func(t *testing.T) {
					reached := make(chan struct{}, 16)
					stop := make(chan struct{})
					stall := func(w http.ResponseWriter, r *http.Request, begun string) {
						if begun != "" {
							_, _ = w.Write([]byte(begun))
							w.(http.Flusher).Flush()
						}
						reached <- struct{}{}
						select {
						case <-r.Context().Done():
						case <-stop:
						}
					}
					embedding := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						var request struct {
							Inputs []string `json:"inputs"`
						}
						_ = json.NewDecoder(r.Body).Decode(&request)
						switch stage {
						case "embedding":
							stall(w, r, "")
						case "embedding answer":
							stall(w, r, "[[1,")
						default:
							_, _ = w.Write([]byte("[[1,0]]"))
						}
					}))
					defer embedding.Close()
					ranking := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						var request struct {
							Texts []string `json:"texts"`
						}
						_ = json.NewDecoder(r.Body).Decode(&request)
						if stage == "reranking" {
							stall(w, r, "")
							return
						}
						_, _ = w.Write([]byte(`[{"index":0,"score":1}]`))
					}))
					defer ranking.Close()
					defer close(stop)

					pool := t.Name()
					emb := embedder.New(embedder.Options{Backend: embedder.BackendTEI, BaseURL: embedding.URL, PoolLabel: pool})
					st := &stalledStore{VectorStore: store.NewMemoryStore(), stall: stage == "headings", reached: reached}
					rr := reranker.NewFailover(reranker.FailoverOptions{
						GPU: reranker.New(reranker.Options{URL: ranking.URL, Timeout: time.Minute}), ProbeEvery: time.Hour})
					searcher := &fusionSearcher{emb: emb, st: st, rr: rr, pool: 10, headingPool: 10}
					idx := indexer.New(emb, st, []indexer.RepoConfig{f.repo})

					mux := http.NewServeMux()
					cfg := config.Config{Web: true, APIKey: webKey}
					if err := registerWeb(mux, cfg, nil, idx, webSearch{searcher: searcher, idx: idx}, nil); err != nil {
						t.Fatal(err)
					}
					login := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8000/ui/login",
						strings.NewReader(url.Values{"key": {webKey}}.Encode()))
					login.Header.Set("Content-Type", "application/x-www-form-urlencoded")
					signedIn := httptest.NewRecorder()
					mux.ServeHTTP(signedIn, login)
					if len(signedIn.Result().Cookies()) != 1 {
						t.Fatalf("sign-in: %d", signedIn.Code)
					}

					embedded := func(status string) float64 {
						return value(metrics.EmbedRequestDuration.WithLabelValues(pool, status).(prometheus.Histogram))
					}
					measure := func() map[string]float64 {
						return map[string]float64{
							"heading leg failures": value(metrics.FusionLegFailures.WithLabelValues("headings")),
							"rerank leg failures":  value(metrics.FusionLegFailures.WithLabelValues("rerank")),
							"rerank by gpu":        value(metrics.FusionRerankBackend.WithLabelValues(reranker.BackendGPU)),
							"rerank by none":       value(metrics.FusionRerankBackend.WithLabelValues(reranker.BackendNone)),
							"search failures":      value(metrics.FusionSearchFailures.WithLabelValues(modeAccurate)),
							"ui cancelled":         value(metrics.UISearches.WithLabelValues("operational", "cancelled")),
						}
					}
					before := measure()

					ctx, cancel := context.WithCancel(t.Context())
					if end == "timeout" {
						ctx, cancel = context.WithTimeout(t.Context(), time.Second)
					}
					defer cancel()
					done := make(chan struct{})
					go func() {
						defer close(done)
						if surface == "mcp" {
							request := mcp.CallToolRequest{}
							request.Params.Arguments = map[string]any{"query": "quartz"}
							_, _ = searchHandler(searcher, idx, store.ScopeOperational)(ctx, request)
							return
						}
						r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/ui/search/results?q=quartz", nil)
						r.AddCookie(signedIn.Result().Cookies()[0])
						mux.ServeHTTP(httptest.NewRecorder(), r)
					}()
					if end == "cancel" {
						select {
						case <-reached:
						case <-time.After(10 * time.Second):
							t.Fatal("the stage was not reached")
						}
						// Let the headers of a begun answer arrive.
						time.Sleep(100 * time.Millisecond)
						cancel()
					}
					select {
					case <-done:
					case <-time.After(20 * time.Second):
						t.Fatal("the search did not end")
					}

					after := measure()
					grew := func(name string, want float64) {
						t.Helper()
						if got := after[name] - before[name]; got != want {
							t.Errorf("%s grew by %v, want %v", name, got, want)
						}
					}
					status := "ok"
					if strings.HasPrefix(stage, "embedding") {
						status = map[string]string{"cancel": "cancelled", "timeout": "error"}[end]
					}
					for _, s := range []string{"ok", "cancelled", "error"} {
						want := 0.0
						if s == status {
							want = 1
						}
						if got := embedded(s); got != want {
							t.Errorf("embed requests with status %s: %v, want %v", s, got, want)
						}
					}
					headings, rerank := 0.0, 0.0
					if end == "timeout" && stage == "headings" {
						headings = 1
						// The time is gone for the reranker as well.
						rerank = 1
					}
					if end == "timeout" && stage == "reranking" {
						rerank = 1
					}
					grew("heading leg failures", headings)
					grew("rerank leg failures", rerank)
					if end == "cancel" {
						grew("rerank by gpu", 0)
						grew("rerank by none", 0)
						if surface == "ui" {
							grew("search failures", 0)
							grew("ui cancelled", 1)
						}
					}
				})
			}
		}
	}
}
