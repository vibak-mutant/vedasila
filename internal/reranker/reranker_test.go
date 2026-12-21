package reranker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRerankPrivacy(t *testing.T) {
	dst := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected redirected request") }))
	defer dst.Close()
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dst.URL, http.StatusTemporaryRedirect)
	}))
	defer src.Close()
	c := New(Options{URL: src.URL + "/CANARY", HTTPClient: src.Client()})
	check := func() {
		_, rankErr := c.Rank(t.Context(), "CANARY", []string{"CANARY"})
		for _, err := range []error{rankErr, c.Ready(t.Context())} {
			if err == nil || strings.Contains(err.Error(), "CANARY") {
				t.Fatal("request succeeded or exposed private data")
			}
		}
	}
	check()
	src.Close()
	check()
}

// scoreByPosition answers a /rerank request by scoring each text with a
// caller-supplied function of its position in the batch, sorted descending.
func scoreByPosition(t *testing.T, w http.ResponseWriter, r *http.Request, score func(i int, text string) float64) []string {
	t.Helper()
	var req rerankRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		t.Errorf("decode request: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return nil
	}
	out := make([]rerankResult, len(req.Texts))
	for i, txt := range req.Texts {
		out[i] = rerankResult{Index: i, Score: score(i, txt)}
	}
	// TEI answers sorted by descending score; emulate that.
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j].Score > out[i].Score {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
	return req.Texts
}

func TestHTTPErrorBodiesStayPrivate(t *testing.T) {
	for _, status := range []int{413, 422, 503} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "CANARY", status)
			}))
			defer srv.Close()
			c := New(Options{URL: srv.URL, HTTPClient: srv.Client(), Timeout: 5 * time.Second})
			_, rankErr := c.Rank(t.Context(), "query", []string{"text"})
			for _, err := range []error{rankErr, c.Ready(t.Context())} {
				if err == nil || !strings.Contains(err.Error(), strconv.Itoa(status)) || strings.Contains(err.Error(), "CANARY") {
					t.Errorf("expected status without backend body, got %v", err)
				}
			}
		})
	}
}

func TestRankSuccess(t *testing.T) {
	var gotQuery string
	var gotTexts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rerank" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if r.Method != http.MethodPost {
			t.Errorf("unexpected method %q", r.Method)
		}
		var req rerankRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode: %v", err)
			return
		}
		gotQuery = req.Query
		gotTexts = req.Texts
		if req.RawScores {
			t.Error("raw_scores must be false")
		}
		// Deliberately out of input order: text 2 wins, then 0, then 1.
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]rerankResult{
			{Index: 2, Score: 0.93},
			{Index: 0, Score: 0.41},
			{Index: 1, Score: 0.0000252},
		})
	}))
	defer srv.Close()

	c := New(Options{URL: srv.URL, HTTPClient: srv.Client()})
	got, err := c.Rank(context.Background(), "how to configure a tunnel", []string{"a", "b", "c"})
	if err != nil {
		t.Fatalf("Rank: %v", err)
	}
	if gotQuery != "how to configure a tunnel" {
		t.Errorf("query = %q", gotQuery)
	}
	if len(gotTexts) != 3 || gotTexts[0] != "a" || gotTexts[2] != "c" {
		t.Errorf("texts = %v", gotTexts)
	}
	want := []RankedIndex{{2, 0.93}, {0, 0.41}, {1, 0.0000252}}
	if len(got) != len(want) {
		t.Fatalf("got %d results, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("result[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestRankBatching(t *testing.T) {
	const total = 150
	const maxBatch = 64

	var mu sync.Mutex
	var batchSizes []int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		texts := scoreByPosition(t, w, r, func(i int, text string) float64 {
			// Score derived from the global text id so the merged order is known.
			id, err := strconv.Atoi(text)
			if err != nil {
				t.Errorf("unexpected text %q", text)
			}
			return float64(id) / 1000
		})
		mu.Lock()
		batchSizes = append(batchSizes, len(texts))
		mu.Unlock()
	}))
	defer srv.Close()

	texts := make([]string, total)
	for i := range texts {
		texts[i] = strconv.Itoa(i)
	}

	c := New(Options{URL: srv.URL, MaxBatch: maxBatch, HTTPClient: srv.Client()})
	got, err := c.Rank(context.Background(), "q", texts)
	if err != nil {
		t.Fatalf("Rank: %v", err)
	}

	mu.Lock()
	sizes := append([]int(nil), batchSizes...)
	mu.Unlock()
	if len(sizes) != 3 {
		t.Fatalf("expected 3 batches, got %d (%v)", len(sizes), sizes)
	}
	for _, s := range sizes {
		if s > maxBatch {
			t.Errorf("batch of %d exceeds MaxBatch %d", s, maxBatch)
		}
	}

	if len(got) != total {
		t.Fatalf("got %d results, want %d", len(got), total)
	}
	// Higher id => higher score, so the merged order must be 149..0 and the
	// indices must refer to the original slice, not to a batch.
	for i, r := range got {
		wantIdx := total - 1 - i
		if r.Index != wantIdx {
			t.Fatalf("result[%d].Index = %d, want %d", i, r.Index, wantIdx)
		}
		if i > 0 && got[i-1].Score < r.Score {
			t.Fatalf("results not sorted descending at %d", i)
		}
	}
}

func TestRankRetriesOn5xx(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "model is warming up", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]rerankResult{
			{Index: 1, Score: 0.8},
			{Index: 0, Score: 0.2},
		})
	}))
	defer srv.Close()

	c := New(Options{URL: srv.URL, Timeout: 3 * time.Second, HTTPClient: srv.Client()})
	got, err := c.Rank(context.Background(), "q", []string{"a", "b"})
	if err != nil {
		t.Fatalf("Rank: %v", err)
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("server calls = %d, want 2", n)
	}
	if len(got) != 2 || got[0].Index != 1 {
		t.Errorf("unexpected result %+v", got)
	}
}

func TestRankGivesUpAfterRetries(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := New(Options{URL: srv.URL, Timeout: 3 * time.Second, HTTPClient: srv.Client()})
	if _, err := c.Rank(context.Background(), "q", []string{"a"}); err == nil {
		t.Fatal("expected an error")
	}
	if n := calls.Load(); n != maxAttempts {
		t.Errorf("server calls = %d, want %d", n, maxAttempts)
	}
}

func TestRankContextCancelled(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	c := New(Options{URL: srv.URL, Timeout: 10 * time.Second, HTTPClient: srv.Client()})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	if _, err := c.Rank(ctx, "q", []string{"a"}); err == nil {
		t.Fatal("expected an error")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("Rank blocked for %v after cancellation", elapsed)
	}
}

func TestRankRespectsTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	c := New(Options{URL: srv.URL, Timeout: 150 * time.Millisecond, HTTPClient: srv.Client()})
	start := time.Now()
	if _, err := c.Rank(context.Background(), "q", []string{"a"}); err == nil {
		t.Fatal("expected an error")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("Rank took %v, expected it to stop near the timeout", elapsed)
	}
}

func TestRankEmptyInput(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
	}))
	defer srv.Close()

	c := New(Options{URL: srv.URL, HTTPClient: srv.Client()})
	got, err := c.Rank(context.Background(), "q", nil)
	if err != nil {
		t.Fatalf("Rank: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %d results, want 0", len(got))
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("server was called %d times for an empty input", n)
	}
}

func TestRankRejectsBadResponses(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"index above range", `[{"index":7,"score":0.9},{"index":0,"score":0.1}]`},
		{"negative index", `[{"index":-1,"score":0.9},{"index":0,"score":0.1}]`},
		{"duplicate index", `[{"index":0,"score":0.9},{"index":0,"score":0.1}]`},
		{"length mismatch", `[{"index":0,"score":0.9}]`},
		{"broken json", `[{"index":0,"score":`},
		{"not an array", `{"index":0,"score":0.9}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c := New(Options{URL: srv.URL, Timeout: time.Second, HTTPClient: srv.Client()})
			got, err := c.Rank(context.Background(), "q", []string{"a", "b"})
			if err == nil {
				t.Fatalf("expected an error, got %+v", got)
			}
			// A malformed answer is not a transient failure — no retry storm.
			if n := calls.Load(); n != 1 {
				t.Errorf("server calls = %d, want 1", n)
			}
		})
	}
}

func TestRankSplitsOnPayloadTooLarge(t *testing.T) {
	var mu sync.Mutex
	var sizes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rerankRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode: %v", err)
		}
		mu.Lock()
		sizes = append(sizes, len(req.Texts))
		mu.Unlock()
		if len(req.Texts) > 2 {
			http.Error(w, "batch too large", http.StatusRequestEntityTooLarge)
			return
		}
		out := make([]rerankResult, len(req.Texts))
		for i := range req.Texts {
			out[i] = rerankResult{Index: i, Score: float64(len(req.Texts)-i) / 10}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()

	c := New(Options{URL: srv.URL, MaxBatch: 4, Timeout: 2 * time.Second, HTTPClient: srv.Client()})
	got, err := c.Rank(context.Background(), "q", []string{"a", "b", "c", "d"})
	if err != nil {
		t.Fatalf("Rank: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("got %d results, want 4", len(got))
	}
	seen := map[int]bool{}
	for _, r := range got {
		if r.Index < 0 || r.Index > 3 || seen[r.Index] {
			t.Fatalf("bad index set: %+v", got)
		}
		seen[r.Index] = true
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sizes) < 3 {
		t.Errorf("expected the batch to be split, calls = %v", sizes)
	}
}

func TestReady(t *testing.T) {
	t.Run("ok", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/info" {
				t.Errorf("path = %q", r.URL.Path)
			}
			_, _ = w.Write([]byte(`{"model_id":"BAAI/bge-reranker-v2-m3","max_batch_tokens":16384}`))
		}))
		defer srv.Close()
		c := New(Options{URL: srv.URL + "/", HTTPClient: srv.Client()})
		if err := c.Ready(context.Background()); err != nil {
			t.Fatalf("Ready: %v", err)
		}
	})

	t.Run("no model_id", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"version":"1.8.0"}`))
		}))
		defer srv.Close()
		c := New(Options{URL: srv.URL, HTTPClient: srv.Client()})
		if err := c.Ready(context.Background()); err == nil {
			t.Fatal("expected an error")
		}
	})

	t.Run("server down", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "nope", http.StatusInternalServerError)
		}))
		defer srv.Close()
		c := New(Options{URL: srv.URL, HTTPClient: srv.Client()})
		if err := c.Ready(context.Background()); err == nil {
			t.Fatal("expected an error")
		}
	})
}

func TestNewDefaults(t *testing.T) {
	c := New(Options{URL: "http://example.invalid:11437/"})
	if c.timeout != defaultTimeout {
		t.Errorf("timeout = %v, want %v", c.timeout, defaultTimeout)
	}
	if c.maxBatch != defaultMaxBatch {
		t.Errorf("maxBatch = %d, want %d", c.maxBatch, defaultMaxBatch)
	}
	if c.baseURL != "http://example.invalid:11437" {
		t.Errorf("baseURL = %q", c.baseURL)
	}
	if c.client == nil {
		t.Error("http client must not be nil")
	}
}

func TestRankNoURL(t *testing.T) {
	c := New(Options{})
	if _, err := c.Rank(context.Background(), "q", []string{"a"}); err == nil {
		t.Fatal("expected an error when URL is empty")
	}
	if err := c.Ready(context.Background()); err == nil {
		t.Fatal("expected an error when URL is empty")
	}
}

// TestRankDoesNotSplitOn422 pins down the fix for a real hazard: TEI answers
// 422 for any validation failure, not just an oversized payload. Splitting on
// it would turn one permanently invalid request into ~2N requests against a
// single GPU with no standby — exactly the load the best-effort design exists
// to avoid.
func TestRankDoesNotSplitOn422(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"error":"input validation failed"}`))
	}))
	defer srv.Close()

	c := New(Options{URL: srv.URL, Timeout: 5 * time.Second, MaxBatch: 64})
	texts := make([]string, 64)
	for i := range texts {
		texts[i] = "text"
	}
	if _, err := c.Rank(context.Background(), "q", texts); err == nil {
		t.Fatal("expected an error for a 422 response")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("422 must not trigger splitting: got %d requests, want exactly 1", got)
	}
}

// sizeLimitedRerankServer mimics a real payload limit: batches up to
// acceptAtMost are scored, larger ones are rejected with 413. This is the shape
// that makes splitting recurse down both halves — a server that rejects
// everything short-circuits on the first error and hides the fan-out.
func sizeLimitedRerankServer(t *testing.T, acceptAtMost int, calls *int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(calls, 1)
		var req struct {
			Texts []string `json:"texts"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.Texts) > acceptAtMost {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		out := make([]map[string]any, len(req.Texts))
		for i := range req.Texts {
			out[i] = map[string]any{"index": i, "score": 1.0 - float64(i)*0.01}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
}

// TestRankSplitDepthIsBounded pins the fan-out bound. The server accepts only
// batches of 4, so reaching an acceptable size from 64 needs four halvings —
// one more than maxSplitDepth allows. The call therefore gives up, and the
// point of the test is that it gives up *cheaply*: 4 requests instead of the 31
// an unbounded split would fire at a single GPU with no standby.
//
// Removing the depth check makes this test fail, which is what a regression
// test is for.
func TestRankSplitDepthIsBounded(t *testing.T) {
	var calls int32
	srv := sizeLimitedRerankServer(t, 4, &calls)
	defer srv.Close()

	c := New(Options{URL: srv.URL, Timeout: 30 * time.Second, MaxBatch: 64})
	texts := make([]string, 64)
	for i := range texts {
		texts[i] = "text"
	}
	_, err := c.Rank(context.Background(), "q", texts)

	if err == nil {
		t.Fatal("expected failure: the batch cannot be split small enough within the depth bound")
	}
	if got := atomic.LoadInt32(&calls); got > 10 {
		t.Errorf("split fan-out is unbounded: %d requests, want <= 10 (unbounded would be 31)", got)
	}
}

// TestRankSplitsUntilServerAccepts covers the useful half of the same
// mechanism: when the limit is reachable within the depth bound, every input is
// still scored exactly once and indices stay relative to the original slice.
func TestRankSplitsUntilServerAccepts(t *testing.T) {
	var calls int32
	srv := sizeLimitedRerankServer(t, 8, &calls)
	defer srv.Close()

	c := New(Options{URL: srv.URL, Timeout: 30 * time.Second, MaxBatch: 64})
	texts := make([]string, 64)
	for i := range texts {
		texts[i] = "text"
	}
	ranked, err := c.Rank(context.Background(), "q", texts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(ranked) != len(texts) {
		t.Fatalf("got %d ranked items, want %d", len(ranked), len(texts))
	}
	seen := make(map[int]bool, len(ranked))
	for _, r := range ranked {
		if r.Index < 0 || r.Index >= len(texts) {
			t.Fatalf("index %d out of range after splitting", r.Index)
		}
		if seen[r.Index] {
			t.Fatalf("index %d returned twice after splitting", r.Index)
		}
		seen[r.Index] = true
	}
}

// TestRankTimeoutCoversWholeCall verifies Timeout is the budget for the entire
// Rank, not for each batch: with three batches and a slow server the call must
// still return within roughly one Timeout, not three.
func TestRankTimeoutCoversWholeCall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write([]byte(`[{"index":0,"score":0.5}]`))
	}))
	defer srv.Close()

	c := New(Options{URL: srv.URL, Timeout: 400 * time.Millisecond, MaxBatch: 1})
	texts := []string{"a", "b", "c", "d", "e"}

	started := time.Now()
	_, err := c.Rank(context.Background(), "q", texts)
	elapsed := time.Since(started)

	if err == nil {
		t.Fatal("expected the call to run out of its budget")
	}
	if elapsed > time.Second {
		t.Errorf("timeout applied per batch instead of per call: took %v", elapsed)
	}
}

func TestAPIKeySentOnRankAndReady(t *testing.T) {
	var gotRank, gotInfo string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/info":
			gotInfo = r.Header.Get("Authorization")
			_, _ = w.Write([]byte(`{"model_id":"m"}`))
		case "/rerank":
			gotRank = r.Header.Get("Authorization")
			_, _ = w.Write([]byte(`[{"index":0,"score":0.9}]`))
		}
	}))
	defer srv.Close()

	c := New(Options{URL: srv.URL, APIKey: "secret"})
	if err := c.Ready(context.Background()); err != nil {
		t.Fatalf("Ready: %v", err)
	}
	if _, err := c.Rank(context.Background(), "q", []string{"a"}); err != nil {
		t.Fatalf("Rank: %v", err)
	}
	if gotInfo != "Bearer secret" || gotRank != "Bearer secret" {
		t.Fatalf("Authorization: info=%q rank=%q", gotInfo, gotRank)
	}
}

func TestNoAPIKeyNoAuthorizationHeader(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Values("Authorization")
		_, _ = w.Write([]byte(`[{"index":0,"score":0.9}]`))
	}))
	defer srv.Close()

	if _, err := New(Options{URL: srv.URL}).Rank(context.Background(), "q", []string{"a"}); err != nil {
		t.Fatalf("Rank: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("unexpected Authorization header: %q", got)
	}
}
