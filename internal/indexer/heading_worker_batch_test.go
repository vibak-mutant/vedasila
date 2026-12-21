package indexer

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/embedder"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// headingStore serves a fixed set of claimed rows and records refunds and
// updates; everything else comes from MemoryStore.
type headingStore struct {
	*store.MemoryStore
	mu       sync.Mutex
	claim    []store.PendingHeading
	refunded []store.HeadingKey
	updated  []store.PendingHeading
}

func (s *headingStore) ClaimPendingHeadings(_ context.Context, _ int) ([]store.PendingHeading, error) {
	return s.claim, nil
}

func (s *headingStore) RefundHeadingAttempts(_ context.Context, keys []store.HeadingKey) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refunded = append(s.refunded, keys...)
	return nil
}

func (s *headingStore) UpdateHeadingEmbedding(_ context.Context, h store.PendingHeading, _ []float32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updated = append(s.updated, h)
	return nil
}

// scriptedEmbedder fails every request with backendErr when set; otherwise
// it rejects (non-backend error, like a 4xx) any request containing
// "POISON", and after downAfter successful single-row calls it starts
// failing with a backend error.
type scriptedEmbedder struct {
	mu         sync.Mutex
	backendErr error
	downAfter  int // 0 = never
	calls      int
}

func (e *scriptedEmbedder) EmbedDocs(_ context.Context, texts []string) ([][]float32, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls++
	if e.backendErr != nil {
		return nil, e.backendErr
	}
	if e.downAfter > 0 && len(texts) == 1 && e.calls > e.downAfter {
		return nil, fmt.Errorf("embed: %w", context.DeadlineExceeded)
	}
	for _, t := range texts {
		if strings.Contains(t, "POISON") {
			return nil, errors.New("tei embed returned 413: input too long")
		}
	}
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = []float32{1, 0, 0, 0}
	}
	return out, nil
}

func claimRows(paths ...string) []store.PendingHeading {
	rows := make([]store.PendingHeading, len(paths))
	for i, p := range paths {
		rows[i] = store.PendingHeading{
			HeadingKey:  store.HeadingKey{Repo: "r", Path: "doc.md", LineStart: i + 1},
			HeadingPath: p,
		}
	}
	return rows
}

func TestHeadingWorkerRedirectRefundsWithoutRetry(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	st := &headingStore{MemoryStore: store.NewMemoryStore(), claim: claimRows("# A", "# B", "# C")}
	emb := embedder.New(embedder.Options{BaseURL: srv.URL})
	w := NewHeadingWorker(st, newTestIndexer(st, nil, emb))
	n, err := w.processBatch(t.Context())
	if err == nil || n != 0 || calls.Load() != 1 || len(st.refunded) != len(st.claim) {
		t.Fatalf("written=%d err=%v requests=%d refunded=%d", n, err, calls.Load(), len(st.refunded))
	}
}

func TestHeadingWorkerBackendFailureRefunds(t *testing.T) {
	st := &headingStore{MemoryStore: store.NewMemoryStore(), claim: claimRows("# A", "# B", "# C")}
	emb := &scriptedEmbedder{backendErr: fmt.Errorf("wrapped: %w", context.DeadlineExceeded)}
	w := NewHeadingWorker(st, newTestIndexer(st, nil, emb))

	n, err := w.processBatch(context.Background())
	if err == nil || n != 0 {
		t.Fatalf("processBatch = %d, %v; want 0 and an error", n, err)
	}
	if len(st.refunded) != 3 || len(st.updated) != 0 {
		t.Fatalf("refunded=%d updated=%d, want 3 refunded, 0 updated", len(st.refunded), len(st.updated))
	}
}

func TestHeadingWorkerRejectedBatchSplitsToRows(t *testing.T) {
	st := &headingStore{MemoryStore: store.NewMemoryStore(), claim: claimRows("# A", "# POISON", "# C", "# D")}
	emb := &scriptedEmbedder{}
	w := NewHeadingWorker(st, newTestIndexer(st, nil, emb))

	n, err := w.processBatch(context.Background())
	if err != nil {
		t.Fatalf("rejected content must not fail the batch: %v", err)
	}
	if n != 3 || len(st.updated) != 3 {
		t.Fatalf("written %d (updates %d), want the 3 healthy rows", n, len(st.updated))
	}
	for _, u := range st.updated {
		if u.HeadingPath == "# POISON" {
			t.Fatal("rejected row was written")
		}
	}
	if len(st.refunded) != 0 {
		t.Fatalf("rejection must consume the attempt, got %d refunds", len(st.refunded))
	}
}

func TestHeadingWorkerBackendDownDuringSplit(t *testing.T) {
	st := &headingStore{MemoryStore: store.NewMemoryStore(), claim: claimRows("# POISON", "# B", "# C", "# D")}
	// Call 1: batch (rejected); call 2: POISON alone (rejected); call 3: B ok;
	// call 4 onwards: backend down.
	emb := &scriptedEmbedder{downAfter: 3}
	w := NewHeadingWorker(st, newTestIndexer(st, nil, emb))

	n, err := w.processBatch(context.Background())
	if err == nil || n != 1 {
		t.Fatalf("processBatch = %d, %v; want 1 (row B) and an error", n, err)
	}
	if len(st.updated) != 1 || st.updated[0].HeadingPath != "# B" {
		t.Fatalf("updated %+v, want only row B", st.updated)
	}
	if len(st.refunded) != 2 {
		t.Fatalf("refunded %d rows, want the 2 not embedded because the backend went down", len(st.refunded))
	}
	for _, k := range st.refunded {
		if k.LineStart < 3 {
			t.Fatalf("row line %d refunded but it was rejected or embedded", k.LineStart)
		}
	}
}
