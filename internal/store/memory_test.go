package store

import (
	"context"
	"math"
	"testing"
)

func newTestStore() *MemoryStore {
	return NewMemoryStore()
}

func TestInsertAndSearch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newTestStore()
	if err := s.Insert(ctx, "test", []Document{
		{Vector: []float32{1, 0, 0}, Text: "hello", Filename: "a.md", Path: "/a.md"},
		{Vector: []float32{0, 1, 0}, Text: "world", Filename: "b.md", Path: "/b.md"},
		{Vector: []float32{0, 0, 1}, Text: "test", Filename: "c.md", Path: "/c.md"},
	}); err != nil {
		t.Fatalf("insert failed: %v", err)
	}

	n, err := s.Len(ctx)
	if err != nil {
		t.Fatalf("len failed: %v", err)
	}
	if n != 3 {
		t.Fatalf("expected 3 docs, got %d", n)
	}

	results, err := s.Search(ctx, []float32{1, 0, 0}, 2, SearchFilter{}, "")
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(results))
	}
	if results[0].Text != "hello" {
		t.Errorf("expected first result 'hello', got '%s'", results[0].Text)
	}
	if math.Abs(float64(results[0].Score)-1.0) > 0.001 {
		t.Errorf("expected score ~1.0, got %f", results[0].Score)
	}
}

func TestSearchWithRepoFilter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newTestStore()
	if err := s.Insert(ctx, "repo-a", []Document{
		{Vector: []float32{1, 0}, Text: "from A", Filename: "a.md", Path: "/a.md"},
	}); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if err := s.Insert(ctx, "repo-b", []Document{
		{Vector: []float32{1, 0}, Text: "from B", Filename: "b.md", Path: "/b.md"},
	}); err != nil {
		t.Fatalf("insert failed: %v", err)
	}

	// Search all repos.
	results, err := s.Search(ctx, []float32{1, 0}, 10, SearchFilter{}, "")
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(results))
	}

	// Search filtered.
	results, err = s.Search(ctx, []float32{1, 0}, 10, SearchFilter{Repos: []string{"repo-a"}}, "")
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	if results[0].Text != "from A" {
		t.Errorf("expected 'from A', got '%s'", results[0].Text)
	}
}

func TestDelete(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newTestStore()
	if err := s.Insert(ctx, "r", []Document{
		{Vector: []float32{1, 0}, Text: "a", Filename: "a.md", Path: "/a.md"},
		{Vector: []float32{0, 1}, Text: "b", Filename: "b.md", Path: "/b.md"},
		{Vector: []float32{1, 1}, Text: "a2", Filename: "a.md", Path: "/a.md"},
	}); err != nil {
		t.Fatalf("insert failed: %v", err)
	}

	if err := s.Delete(ctx, "r", "/a.md"); err != nil {
		t.Fatalf("delete failed: %v", err)
	}
	n, err := s.Len(ctx)
	if err != nil {
		t.Fatalf("len failed: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected 1 doc after delete, got %d", n)
	}
}

func TestDeleteRepo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newTestStore()
	if err := s.Insert(ctx, "repo-a", []Document{
		{Vector: []float32{1, 0}, Text: "a1", Filename: "a.md", Path: "/a.md"},
	}); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if err := s.Insert(ctx, "repo-b", []Document{
		{Vector: []float32{0, 1}, Text: "b1", Filename: "b.md", Path: "/b.md"},
	}); err != nil {
		t.Fatalf("insert failed: %v", err)
	}

	if err := s.DeleteRepo(ctx, "repo-a"); err != nil {
		t.Fatalf("delete repo failed: %v", err)
	}
	n, err := s.Len(ctx)
	if err != nil {
		t.Fatalf("len failed: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected 1 doc, got %d", n)
	}
}

func TestClear(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newTestStore()
	if err := s.Insert(ctx, "r", []Document{
		{Vector: []float32{1}, Text: "x", Filename: "x.md", Path: "/x.md"},
	}); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if err := s.Clear(ctx); err != nil {
		t.Fatalf("clear failed: %v", err)
	}
	n, err := s.Len(ctx)
	if err != nil {
		t.Fatalf("len failed: %v", err)
	}
	if n != 0 {
		t.Fatalf("expected 0 after clear, got %d", n)
	}
}

func TestSearchEmpty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newTestStore()
	results, err := s.Search(ctx, []float32{1, 0}, 5, SearchFilter{}, "")
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("expected 0 results from empty store, got %d", len(results))
	}
}

func TestCosineSimilarity(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		a, b     []float32
		expected float32
	}{
		{"identical", []float32{1, 0}, []float32{1, 0}, 1.0},
		{"orthogonal", []float32{1, 0}, []float32{0, 1}, 0.0},
		{"opposite", []float32{1, 0}, []float32{-1, 0}, -1.0},
		{"zero_vector", []float32{0, 0}, []float32{1, 0}, 0.0},
		{"different_length", []float32{1, 0, 0}, []float32{1, 0}, 0.0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := cosineSimilarity(tt.a, tt.b)
			if math.Abs(float64(got-tt.expected)) > 0.001 {
				t.Errorf("cosineSimilarity(%v, %v) = %f, want %f", tt.a, tt.b, got, tt.expected)
			}
		})
	}
}

func TestTracking(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newTestStore()

	if err := s.Insert(ctx, "repo-a", []Document{
		{Path: "/a.md", Hash: GenerationHash("hash1", "g1"), Text: "a", ContentHash: ContentHash{1}},
		{Path: "/b.md", Hash: "hash2", Text: "b", ContentHash: ContentHash{2}}, // legacy bare hash
	}); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if err := s.MarkFileEmpty(ctx, "repo-a", "/empty.md", "hash3"); err != nil {
		t.Fatalf("mark empty failed: %v", err)
	}

	tracking, err := s.GetTracking(ctx, "repo-a")
	if err != nil {
		t.Fatalf("get tracking failed: %v", err)
	}
	want := map[string]string{"/a.md": "hash1", "/b.md": "hash2", "/empty.md": "hash3"}
	if len(tracking) != len(want) {
		t.Fatalf("expected %d entries, got %v", len(want), tracking)
	}
	for p, v := range want {
		if tracking[p] != v {
			t.Errorf("tracking[%q] = %q, want %q", p, tracking[p], v)
		}
	}

	// Different repo should be empty.
	tracking2, err := s.GetTracking(ctx, "repo-b")
	if err != nil {
		t.Fatalf("get tracking failed: %v", err)
	}
	if len(tracking2) != 0 {
		t.Errorf("expected 0 entries for repo-b, got %d", len(tracking2))
	}
}

// An unfinished legacy swap must report "" so the next complete file
// publication repairs it, without trusting either partial generation.
func TestTrackingMultipleGenerations(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newTestStore()

	if err := s.Insert(ctx, "r", []Document{
		{Path: "/a.md", Hash: GenerationHash("old", "g1"), Text: "x", ContentHash: ContentHash{1}},
		{Path: "/a.md", Hash: GenerationHash("new", "g2"), Text: "y", ContentHash: ContentHash{2}},
	}); err != nil {
		t.Fatal(err)
	}
	tr, _ := s.GetTracking(ctx, "r")
	if v, ok := tr["/a.md"]; !ok || v != "" {
		t.Fatalf("expected empty version for multi-generation path, got %q (present=%v)", v, ok)
	}
	if err := s.StageGitBatch(ctx, "r", []Document{doc("/a.md", "new@g3", "y", 1)}); err != nil {
		t.Fatal(err)
	}
	if err := s.PublishGitFile(ctx, "r", GitGeneration{Path: "/a.md", Hash: "new@g3", Chunks: 1, ParserVersion: 1}); err != nil {
		t.Fatal(err)
	}
	tr, _ = s.GetTracking(ctx, "r")
	if tr["/a.md"] != "new" {
		t.Fatalf("after promote expected version new, got %q", tr["/a.md"])
	}
}

// Insert is idempotent on (repo, path, hash, content hash) like the PG unique index.
func TestInsertDeduplicates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newTestStore()
	d := Document{Path: "/a.md", Hash: "h", Text: "x", ContentHash: ContentHash{9}}
	_ = s.Insert(ctx, "r", []Document{d})
	_ = s.Insert(ctx, "r", []Document{d})
	if n, _ := s.Len(ctx); n != 1 {
		t.Fatalf("expected 1 doc after duplicate insert, got %d", n)
	}
}

func TestSearchNonPositiveK(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newTestStore()
	_ = s.Insert(ctx, "r", []Document{{Path: "/a.md", Text: "x", Vector: []float32{1, 0}}})
	for _, k := range []int{0, -1} {
		res, err := s.Search(ctx, []float32{1, 0}, k, SearchFilter{}, "")
		if err != nil || res != nil {
			t.Fatalf("Search(k=%d) = %v, %v; want nil, nil", k, res, err)
		}
	}
}
