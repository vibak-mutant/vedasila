package store

import (
	"context"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/testdb"
)

const testVectorDim = 4 // tiny — real model dim does not matter for these tests

func newHeadingsTestStore(t *testing.T) (*PgvectorStore, context.Context) {
	t.Helper()
	ctx := context.Background()
	pool := testdb.NewPool(t)
	if err := RunMigrations(ctx, pool, testVectorDim); err != nil {
		t.Fatalf("run migrations: %v", err)
	}
	return NewPgvectorStore(pool), ctx
}

// makeHeading constructs a HeadingRow with sensible defaults for tests.
func makeHeading(lineStart, lineEnd, level int, title, headingPath string, embedding []float32) HeadingRow {
	return HeadingRow{
		LineStart:   lineStart,
		LineEnd:     lineEnd,
		Level:       level,
		Title:       title,
		HeadingPath: headingPath,
		Embedding:   embedding,
	}
}

// vec normalises the test vector dimension so SaveHeadings / RunMigrations agree.
func vec(values ...float32) []float32 {
	out := make([]float32, testVectorDim)
	for i := 0; i < len(values) && i < testVectorDim; i++ {
		out[i] = values[i]
	}
	return out
}

// ---------------------------------------------------------------------------
// 1. SaveHeadings — happy path: insert + readback via ListHeadingsForFile.
// ---------------------------------------------------------------------------
func TestHeadings_SaveHeadings_InsertAndReadback(t *testing.T) {
	s, ctx := newHeadingsTestStore(t)

	rows := []HeadingRow{
		makeHeading(1, 5, 1, "Top", "# Top", vec(1, 0, 0, 0)),
		makeHeading(6, 10, 2, "Sub", "# Top / ## Sub", nil), // pending
	}
	if err := s.SaveHeadings(ctx, "repo-a", "doc.md", rows); err != nil {
		t.Fatalf("SaveHeadings: %v", err)
	}

	got, err := s.ListHeadingsForFile(ctx, "repo-a", "doc.md", 0)
	if err != nil {
		t.Fatalf("ListHeadingsForFile: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(got))
	}
	if got[0].Title != "Top" || got[0].LineStart != 1 {
		t.Errorf("first row mismatch: %+v", got[0])
	}
	if got[1].HeadingPath != "# Top / ## Sub" {
		t.Errorf("second row heading_path mismatch: %q", got[1].HeadingPath)
	}
}

// ---------------------------------------------------------------------------
// 2. SaveHeadings — wholesale replace: second SaveHeadings drops earlier rows.
// ---------------------------------------------------------------------------
func TestHeadings_SaveHeadings_WholesaleReplace(t *testing.T) {
	s, ctx := newHeadingsTestStore(t)

	first := []HeadingRow{
		makeHeading(1, 5, 1, "Old", "# Old", vec(1, 0, 0, 0)),
		makeHeading(6, 10, 2, "OldSub", "# Old / ## OldSub", vec(0, 1, 0, 0)),
	}
	if err := s.SaveHeadings(ctx, "repo-a", "doc.md", first); err != nil {
		t.Fatalf("first SaveHeadings: %v", err)
	}

	second := []HeadingRow{
		makeHeading(1, 8, 1, "New", "# New", vec(0, 0, 1, 0)),
	}
	if err := s.SaveHeadings(ctx, "repo-a", "doc.md", second); err != nil {
		t.Fatalf("second SaveHeadings: %v", err)
	}

	got, err := s.ListHeadingsForFile(ctx, "repo-a", "doc.md", 0)
	if err != nil {
		t.Fatalf("ListHeadingsForFile: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 row after replace, got %d", len(got))
	}
	if got[0].Title != "New" {
		t.Errorf("expected Title 'New', got %q", got[0].Title)
	}
}

// ---------------------------------------------------------------------------
// 3. SaveHeadings — empty list = pure delete.
// ---------------------------------------------------------------------------
func TestHeadings_SaveHeadings_EmptyDeletesAll(t *testing.T) {
	s, ctx := newHeadingsTestStore(t)

	rows := []HeadingRow{makeHeading(1, 5, 1, "X", "# X", vec(1, 0, 0, 0))}
	if err := s.SaveHeadings(ctx, "repo-a", "doc.md", rows); err != nil {
		t.Fatalf("SaveHeadings: %v", err)
	}

	if err := s.SaveHeadings(ctx, "repo-a", "doc.md", nil); err != nil {
		t.Fatalf("SaveHeadings(empty): %v", err)
	}

	got, err := s.ListHeadingsForFile(ctx, "repo-a", "doc.md", 0)
	if err != nil {
		t.Fatalf("ListHeadingsForFile: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected 0 rows after empty SaveHeadings, got %d", len(got))
	}
}

// ---------------------------------------------------------------------------
// 4. DeleteHeadingsForPath — removes one file, leaves siblings.
// ---------------------------------------------------------------------------
func TestHeadings_DeleteHeadingsForPath(t *testing.T) {
	s, ctx := newHeadingsTestStore(t)

	if err := s.SaveHeadings(ctx, "repo-a", "a.md",
		[]HeadingRow{makeHeading(1, 3, 1, "A", "# A", vec(1, 0, 0, 0))},
	); err != nil {
		t.Fatalf("SaveHeadings a: %v", err)
	}
	if err := s.SaveHeadings(ctx, "repo-a", "b.md",
		[]HeadingRow{makeHeading(1, 3, 1, "B", "# B", vec(0, 1, 0, 0))},
	); err != nil {
		t.Fatalf("SaveHeadings b: %v", err)
	}

	if err := s.DeleteHeadingsForPath(ctx, "repo-a", "a.md"); err != nil {
		t.Fatalf("DeleteHeadingsForPath: %v", err)
	}

	gotA, err := s.ListHeadingsForFile(ctx, "repo-a", "a.md", 0)
	if err != nil {
		t.Fatalf("ListHeadingsForFile a.md: %v", err)
	}
	gotB, err := s.ListHeadingsForFile(ctx, "repo-a", "b.md", 0)
	if err != nil {
		t.Fatalf("ListHeadingsForFile b.md: %v", err)
	}
	if len(gotA) != 0 {
		t.Errorf("expected 0 rows for a.md, got %d", len(gotA))
	}
	if len(gotB) != 1 {
		t.Errorf("expected 1 row for b.md, got %d", len(gotB))
	}
}

// ---------------------------------------------------------------------------
// 5. DeleteHeadingsForRepo — removes all rows in a repo.
// ---------------------------------------------------------------------------
func TestHeadings_DeleteHeadingsForRepo(t *testing.T) {
	s, ctx := newHeadingsTestStore(t)

	for _, repo := range []string{"repo-a", "repo-b"} {
		if err := s.SaveHeadings(ctx, repo, "doc.md",
			[]HeadingRow{makeHeading(1, 3, 1, "X", "# X", vec(1, 0, 0, 0))},
		); err != nil {
			t.Fatalf("SaveHeadings %s: %v", repo, err)
		}
	}

	if err := s.DeleteHeadingsForRepo(ctx, "repo-a"); err != nil {
		t.Fatalf("DeleteHeadingsForRepo: %v", err)
	}

	totalA, _, err := s.CountHeadings(ctx, "repo-a")
	if err != nil {
		t.Fatalf("CountHeadings repo-a: %v", err)
	}
	totalB, _, err := s.CountHeadings(ctx, "repo-b")
	if err != nil {
		t.Fatalf("CountHeadings repo-b: %v", err)
	}
	if totalA != 0 {
		t.Errorf("expected 0 rows in repo-a, got %d", totalA)
	}
	if totalB != 1 {
		t.Errorf("expected 1 row in repo-b, got %d", totalB)
	}
}

// ---------------------------------------------------------------------------
// 6. TruncateHeadings — wipes everything.
// ---------------------------------------------------------------------------
func TestHeadings_TruncateHeadings(t *testing.T) {
	s, ctx := newHeadingsTestStore(t)

	if err := s.SaveHeadings(ctx, "repo-a", "doc.md",
		[]HeadingRow{makeHeading(1, 3, 1, "X", "# X", vec(1, 0, 0, 0))},
	); err != nil {
		t.Fatalf("SaveHeadings: %v", err)
	}
	if err := s.TruncateHeadings(ctx); err != nil {
		t.Fatalf("TruncateHeadings: %v", err)
	}
	total, _, _ := s.CountHeadings(ctx, "")
	if total != 0 {
		t.Errorf("expected 0 rows after truncate, got %d", total)
	}
}

// ---------------------------------------------------------------------------
// 7. CountHeadings — totals + pending bookkeeping.
// ---------------------------------------------------------------------------
func TestHeadings_CountHeadings(t *testing.T) {
	s, ctx := newHeadingsTestStore(t)

	rows := []HeadingRow{
		makeHeading(1, 3, 1, "A", "# A", vec(1, 0, 0, 0)), // embedded
		makeHeading(4, 6, 2, "B", "# A / ## B", nil),      // pending
		makeHeading(7, 10, 1, "C", "# C", nil),            // pending
	}
	if err := s.SaveHeadings(ctx, "repo-a", "doc.md", rows); err != nil {
		t.Fatalf("SaveHeadings: %v", err)
	}

	total, pending, err := s.CountHeadings(ctx, "repo-a")
	if err != nil {
		t.Fatalf("CountHeadings: %v", err)
	}
	if total != 3 {
		t.Errorf("expected total=3, got %d", total)
	}
	if pending != 2 {
		t.Errorf("expected pending=2, got %d", pending)
	}

	// Aggregate (empty repo) should return same numbers since only one repo.
	totalAll, pendingAll, _ := s.CountHeadings(ctx, "")
	if totalAll != 3 || pendingAll != 2 {
		t.Errorf("aggregate counts mismatch: total=%d pending=%d", totalAll, pendingAll)
	}
}

// ---------------------------------------------------------------------------
// 8. HeadingIndexStats — single-query snapshot.
// ---------------------------------------------------------------------------
func TestHeadings_HeadingIndexStats(t *testing.T) {
	s, ctx := newHeadingsTestStore(t)

	if err := s.SaveHeadings(ctx, "repo-a", "a.md",
		[]HeadingRow{
			makeHeading(1, 3, 1, "A1", "# A1", vec(1, 0, 0, 0)),
			makeHeading(4, 6, 2, "A2", "# A1 / ## A2", nil), // pending
		},
	); err != nil {
		t.Fatalf("SaveHeadings a: %v", err)
	}
	if err := s.SaveHeadings(ctx, "repo-a", "b.md",
		[]HeadingRow{makeHeading(1, 3, 1, "B1", "# B1", nil)}, // pending
	); err != nil {
		t.Fatalf("SaveHeadings b: %v", err)
	}

	stats, err := s.HeadingIndexStats(ctx, "repo-a")
	if err != nil {
		t.Fatalf("HeadingIndexStats: %v", err)
	}
	if stats.TotalRows != 3 {
		t.Errorf("expected TotalRows=3, got %d", stats.TotalRows)
	}
	if stats.DistinctFiles != 2 {
		t.Errorf("expected DistinctFiles=2, got %d", stats.DistinctFiles)
	}
	if stats.Pending != 2 {
		t.Errorf("expected Pending=2, got %d", stats.Pending)
	}
	if stats.OldestPendingAge <= 0 {
		t.Errorf("OldestPendingAge should be positive after pending insert, got %v", stats.OldestPendingAge)
	}

	// Aggregate stats (empty repo).
	statsAll, err := s.HeadingIndexStats(ctx, "")
	if err != nil {
		t.Fatalf("HeadingIndexStats(aggregate): %v", err)
	}
	if statsAll.TotalRows != 3 {
		t.Errorf("aggregate TotalRows expected 3, got %d", statsAll.TotalRows)
	}
}

// ---------------------------------------------------------------------------
// 9. GetHeadingByPath — found and not-found cases.
// ---------------------------------------------------------------------------
func TestHeadings_GetHeadingByPath(t *testing.T) {
	s, ctx := newHeadingsTestStore(t)

	rows := []HeadingRow{
		makeHeading(1, 5, 1, "Section A", "# Section A", vec(1, 0, 0, 0)),
		makeHeading(6, 10, 2, "Sub", "# Section A / ## Sub", vec(0, 1, 0, 0)),
	}
	if err := s.SaveHeadings(ctx, "repo-a", "doc.md", rows); err != nil {
		t.Fatalf("SaveHeadings: %v", err)
	}

	h, err := s.GetHeadingByPath(ctx, "repo-a", "doc.md", "# Section A / ## Sub")
	if err != nil {
		t.Fatalf("GetHeadingByPath: %v", err)
	}
	if h == nil {
		t.Fatal("expected heading, got nil")
	}
	if h.Title != "Sub" || h.LineStart != 6 {
		t.Errorf("heading mismatch: %+v", h)
	}
	if h.Embedding != nil {
		t.Errorf("Embedding should be nil from read API, got len=%d", len(h.Embedding))
	}

	missing, err := s.GetHeadingByPath(ctx, "repo-a", "doc.md", "# Nonexistent")
	if err != nil {
		t.Fatalf("GetHeadingByPath(missing): %v", err)
	}
	if missing != nil {
		t.Errorf("expected nil for missing heading, got %+v", missing)
	}
}

// ---------------------------------------------------------------------------
// 10. ListHeadingsForFile — maxDepth filter.
// ---------------------------------------------------------------------------
func TestHeadings_ListHeadingsForFile_MaxDepth(t *testing.T) {
	s, ctx := newHeadingsTestStore(t)

	rows := []HeadingRow{
		makeHeading(1, 3, 1, "L1", "# L1", vec(1, 0, 0, 0)),
		makeHeading(4, 6, 2, "L2", "# L1 / ## L2", vec(0, 1, 0, 0)),
		makeHeading(7, 9, 3, "L3", "# L1 / ## L2 / ### L3", vec(0, 0, 1, 0)),
	}
	if err := s.SaveHeadings(ctx, "repo-a", "doc.md", rows); err != nil {
		t.Fatalf("SaveHeadings: %v", err)
	}

	all, err := s.ListHeadingsForFile(ctx, "repo-a", "doc.md", 0)
	if err != nil {
		t.Fatalf("ListHeadingsForFile maxDepth=0: %v", err)
	}
	if len(all) != 3 {
		t.Errorf("maxDepth=0: expected 3 rows, got %d", len(all))
	}

	upTo2, err := s.ListHeadingsForFile(ctx, "repo-a", "doc.md", 2)
	if err != nil {
		t.Fatalf("ListHeadingsForFile maxDepth=2: %v", err)
	}
	if len(upTo2) != 2 {
		t.Errorf("maxDepth=2: expected 2 rows, got %d", len(upTo2))
	}

	upTo1, err := s.ListHeadingsForFile(ctx, "repo-a", "doc.md", 1)
	if err != nil {
		t.Fatalf("ListHeadingsForFile maxDepth=1: %v", err)
	}
	if len(upTo1) != 1 {
		t.Errorf("maxDepth=1: expected 1 row, got %d", len(upTo1))
	}
}

// ---------------------------------------------------------------------------
// 11. ListHeadingsByPrefix — empty prefix + nontrivial prefix + LIKE escape.
// ---------------------------------------------------------------------------
func TestHeadings_ListHeadingsByPrefix(t *testing.T) {
	s, ctx := newHeadingsTestStore(t)

	for _, p := range []string{"docs/a.md", "docs/b.md", "src/main.go.md", "docs_extra/x.md"} {
		if err := s.SaveHeadings(ctx, "repo-a", p,
			[]HeadingRow{makeHeading(1, 3, 1, "T", "# T", vec(1, 0, 0, 0))},
		); err != nil {
			t.Fatalf("SaveHeadings %s: %v", p, err)
		}
	}

	// Empty prefix → all four files.
	all, err := s.ListHeadingsByPrefix(ctx, "repo-a", "", 0)
	if err != nil {
		t.Fatalf("ListHeadingsByPrefix(\"\"): %v", err)
	}
	if len(all) != 4 {
		t.Errorf("empty prefix: expected 4 rows, got %d", len(all))
	}

	// Prefix `docs/` should match exactly two files (a.md, b.md), NOT docs_extra.
	docsOnly, err := s.ListHeadingsByPrefix(ctx, "repo-a", "docs/", 0)
	if err != nil {
		t.Fatalf("ListHeadingsByPrefix(\"docs/\"): %v", err)
	}
	if len(docsOnly) != 2 {
		t.Errorf("prefix 'docs/': expected 2 rows, got %d (LIKE escape failure?)", len(docsOnly))
	}

	// Underscore in prefix must be escaped — `docs_e` should match docs_extra/x.md only,
	// NOT docs/a.md (which would happen if `_` were treated as wildcard).
	docsUnderscore, err := s.ListHeadingsByPrefix(ctx, "repo-a", "docs_e", 0)
	if err != nil {
		t.Fatalf("ListHeadingsByPrefix(\"docs_e\"): %v", err)
	}
	if len(docsUnderscore) != 1 {
		t.Errorf("prefix 'docs_e': expected 1 row, got %d", len(docsUnderscore))
	}

	// `%` must also be escaped — `do%` is not present as a literal substring in
	// any seeded path, so it should match zero rows. Without escape it would
	// match every path starting with "do" (docs/*, docs_extra/*).
	percentResults, err := s.ListHeadingsByPrefix(ctx, "repo-a", "do%", 0)
	if err != nil {
		t.Fatalf("ListHeadingsByPrefix(\"do%%\"): %v", err)
	}
	if len(percentResults) != 0 {
		t.Errorf("prefix 'do%%': expected 0 rows (escaped), got %d", len(percentResults))
	}
}

// ---------------------------------------------------------------------------
// 12. UpdateHeadingEmbedding — happy path + missing-row no-op.
// ---------------------------------------------------------------------------
func TestHeadings_UpdateHeadingEmbedding(t *testing.T) {
	s, ctx := newHeadingsTestStore(t)

	rows := []HeadingRow{
		makeHeading(1, 5, 1, "X", "# X", nil), // pending
	}
	if err := s.SaveHeadings(ctx, "repo-a", "doc.md", rows); err != nil {
		t.Fatalf("SaveHeadings: %v", err)
	}

	key := PendingHeading{HeadingKey: HeadingKey{Repo: "repo-a", Path: "doc.md", LineStart: 1}, HeadingPath: "# X"}
	if err := s.UpdateHeadingEmbedding(ctx, key, vec(1, 0, 0, 0)); err != nil {
		t.Fatalf("UpdateHeadingEmbedding: %v", err)
	}

	_, pending, _ := s.CountHeadings(ctx, "repo-a")
	if pending != 0 {
		t.Errorf("expected pending=0 after embedding update, got %d", pending)
	}

	// Missing row → silent success (no error, 0 rows affected).
	missingKey := PendingHeading{HeadingKey: HeadingKey{Repo: "repo-a", Path: "doc.md", LineStart: 999}, HeadingPath: "# X"}
	if err := s.UpdateHeadingEmbedding(ctx, missingKey, vec(1, 0, 0, 0)); err != nil {
		t.Errorf("UpdateHeadingEmbedding(missing): expected nil error, got %v", err)
	}

	// Empty embedding → error.
	if err := s.UpdateHeadingEmbedding(ctx, key, nil); err == nil {
		t.Errorf("UpdateHeadingEmbedding(nil embedding): expected error, got nil")
	}
}

// ---------------------------------------------------------------------------
// 13. ClaimPendingHeadings — claims pending only, reserves them until expiry.
// ---------------------------------------------------------------------------
func TestHeadings_ClaimPendingHeadings(t *testing.T) {
	s, ctx := newHeadingsTestStore(t)

	// Two pending rows in order, plus one already-embedded row.
	if err := s.SaveHeadings(ctx, "repo-a", "doc.md",
		[]HeadingRow{
			makeHeading(1, 3, 1, "Old", "# Old", nil),
			makeHeading(4, 6, 2, "Older", "# Old / ## Older", nil),
			makeHeading(7, 9, 1, "Done", "# Done", vec(1, 0, 0, 0)),
		},
	); err != nil {
		t.Fatalf("SaveHeadings: %v", err)
	}

	pending, err := s.ClaimPendingHeadings(ctx, 10)
	if err != nil {
		t.Fatalf("ClaimPendingHeadings: %v", err)
	}
	if len(pending) != 2 {
		t.Fatalf("expected 2 pending rows, got %d", len(pending))
	}
	for _, p := range pending {
		if p.Repo != "repo-a" || p.Path != "doc.md" {
			t.Errorf("unexpected pending key: %+v", p)
		}
	}

	// The claim reserves the rows (claimed_until): a second claim gets
	// nothing until the claim expires, then the same rows again.
	pending2, err := s.ClaimPendingHeadings(ctx, 10)
	if err != nil {
		t.Fatalf("second ClaimPendingHeadings: %v", err)
	}
	if len(pending2) != 0 {
		t.Errorf("expected 0 rows on second claim (rows still claimed), got %d", len(pending2))
	}
	if _, err := s.pool.Exec(ctx, "UPDATE document_headings SET claimed_until = now() - interval '1 second'"); err != nil {
		t.Fatalf("expire claims: %v", err)
	}
	pending3, err := s.ClaimPendingHeadings(ctx, 10)
	if err != nil {
		t.Fatalf("third ClaimPendingHeadings: %v", err)
	}
	if len(pending3) != 2 {
		t.Errorf("expected 2 rows after claim expiry, got %d", len(pending3))
	}

	// Batch=0 → nil result, no error.
	zero, err := s.ClaimPendingHeadings(ctx, 0)
	if err != nil {
		t.Errorf("ClaimPendingHeadings(0): unexpected error %v", err)
	}
	if zero != nil {
		t.Errorf("ClaimPendingHeadings(0): expected nil, got %+v", zero)
	}
}

// ---------------------------------------------------------------------------
// 14. SearchHeadings — hybrid + degraded (FTS-only) + multi-repo isolation.
// ---------------------------------------------------------------------------
func TestHeadings_SearchHeadings(t *testing.T) {
	s, ctx := newHeadingsTestStore(t)

	// repo-a: two embedded headings.
	if err := s.SaveHeadings(ctx, "repo-a", "dns.md",
		[]HeadingRow{
			makeHeading(1, 5, 1, "DNS setup", "# DNS setup", vec(1, 0, 0, 0)),
			makeHeading(6, 10, 2, "Troubleshooting", "# DNS setup / ## Troubleshooting", vec(0, 1, 0, 0)),
		},
	); err != nil {
		t.Fatalf("SaveHeadings repo-a: %v", err)
	}
	// repo-b: one heading; should not appear when filtered to repo-a.
	if err := s.SaveHeadings(ctx, "repo-b", "other.md",
		[]HeadingRow{
			makeHeading(1, 5, 1, "DNS configuration", "# DNS configuration", vec(1, 0, 0, 0)),
		},
	); err != nil {
		t.Fatalf("SaveHeadings repo-b: %v", err)
	}

	// Hybrid search across all repos: 3 results expected.
	allResults, degraded, err := s.SearchHeadings(ctx, "DNS", vec(1, 0, 0, 0), SearchFilter{}, 10)
	if err != nil {
		t.Fatalf("SearchHeadings (all repos): %v", err)
	}
	if degraded {
		t.Errorf("expected degraded=false with non-nil queryVec")
	}
	if len(allResults) == 0 {
		t.Errorf("expected non-empty results across all repos for query 'DNS'")
	}
	// Top hit for query 'DNS' with vec(1,0,0,0) should be 'DNS setup' — it
	// matches both the FTS branch ('DNS' substring) and the vector branch
	// (embedding == vec(1,0,0,0)), so RRF should fuse and rank it first.
	if len(allResults) > 0 && allResults[0].Title != "DNS setup" {
		t.Errorf("expected top result Title=\"DNS setup\", got %q (score=%v)", allResults[0].Title, allResults[0].Score)
	}
	// All hits must have a positive RRF score (1/(60+rank) is strictly > 0).
	for i, r := range allResults {
		if r.Score <= 0 {
			t.Errorf("result[%d] score should be > 0, got %v", i, r.Score)
		}
	}

	// Repo filter to repo-a only.
	repoAResults, _, err := s.SearchHeadings(ctx, "DNS", vec(1, 0, 0, 0), SearchFilter{Repos: []string{"repo-a"}}, 10)
	if err != nil {
		t.Fatalf("SearchHeadings(repo-a): %v", err)
	}
	// repo-a has two embedded headings whose titles match 'DNS' (DNS setup) or
	// share an indexed prefix; the filter must produce at least one row, and
	// silently-empty results would mask a regression where the repo filter is
	// dropped from one of the branches.
	if len(repoAResults) == 0 {
		t.Error("repo filter returned 0 results — expected at least repo-a rows")
	}
	for _, r := range repoAResults {
		if r.Repo != "repo-a" {
			t.Errorf("expected only repo-a results, got %q", r.Repo)
		}
	}

	// Degraded path: nil queryVec → FTS-only.
	ftsOnly, degraded, err := s.SearchHeadings(ctx, "DNS", nil, SearchFilter{}, 10)
	if err != nil {
		t.Fatalf("SearchHeadings(nil vec): %v", err)
	}
	if !degraded {
		t.Errorf("expected degraded=true with nil queryVec")
	}
	if len(ftsOnly) == 0 {
		t.Errorf("expected non-empty FTS-only results for query 'DNS'")
	}
	for i, r := range ftsOnly {
		if r.Score <= 0 {
			t.Errorf("FTS-only result[%d] score should be > 0, got %v", i, r.Score)
		}
	}

	if err := s.SaveHeadings(ctx, "private", "notes.md", []HeadingRow{
		makeHeading(1, 3, 1, "DNS internal", "# DNS internal", vec(1, 0, 0, 0)),
	}); err != nil {
		t.Fatal(err)
	}
	for _, vector := range [][]float32{nil, vec(1, 0, 0, 0)} {
		hits, _, err := s.SearchHeadings(ctx, "DNS", vector, SearchFilter{Repos: []string{"repo-a", "repo-b"}}, 10)
		if err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		for _, h := range hits {
			seen[h.Repo] = true
		}
		if len(seen) != 2 || !seen["repo-a"] || !seen["repo-b"] {
			t.Errorf("unexpected repository set: %v", seen)
		}
		hits, _, err = s.SearchHeadings(ctx, "DNS", vector, SearchFilter{Repos: []string{}}, 10)
		if err != nil || len(hits) != 0 {
			t.Fatalf("empty repository set returned %d hits, err=%v", len(hits), err)
		}
	}
}
