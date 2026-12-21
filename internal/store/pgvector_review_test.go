package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	pgvector "github.com/pgvector/pgvector-go"
)

// Integration tests for generations, empty-file tracking, model reset, Clear,
// heading claims, cache GC, repo locks and concurrent migrations.

func newSchemaTestStore(t *testing.T) (*PgvectorStore, context.Context) {
	t.Helper()
	return newHeadingsTestStore(t)
}

func countRows(t *testing.T, s *PgvectorStore, table string) int {
	t.Helper()
	var n int
	if err := s.pool.QueryRow(context.Background(), "SELECT count(*) FROM "+table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func doc(path, hash, text string, v ...float32) Document {
	return Document{
		Vector:      vec(v...),
		Text:        text,
		Filename:    path,
		Path:        path,
		Hash:        hash,
		ContentHash: sha256.Sum256([]byte(text)),
	}
}

func mustInsert(t *testing.T, s *PgvectorStore, repo string, docs ...Document) {
	t.Helper()
	if err := s.Insert(context.Background(), repo, docs); err != nil {
		t.Fatalf("Insert: %v", err)
	}
}

func cacheDocs(t *testing.T, s *PgvectorStore, docs ...Document) {
	t.Helper()
	entries := make([]CachedEmbedding, len(docs))
	for i, d := range docs {
		entries[i] = CachedEmbedding{ContentHash: d.ContentHash, Vector: d.Vector}
	}
	if err := s.PutCachedEmbeddings(context.Background(), entries); err != nil {
		t.Fatalf("PutCachedEmbeddings: %v", err)
	}
}

func TestPg_ModelChangeTruncatesVectorTables(t *testing.T) {
	s, ctx := newSchemaTestStore(t)

	reset, err := CheckAndResetCacheOnModelChange(ctx, s.pool, "model-a", testVectorDim)
	if err != nil || !reset {
		t.Fatalf("first check: reset=%v err=%v (fresh schema has no meta)", reset, err)
	}
	d := doc("a.md", GenerationHash("s1", "g1"), "alpha", 1)
	cacheDocs(t, s, d)
	mustInsert(t, s, "r", d)
	if err := s.SaveHeadings(ctx, "r", "a.md", []HeadingRow{makeHeading(1, 3, 1, "A", "# A", nil)}); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkFileEmpty(ctx, "r", "e.md", "s9"); err != nil {
		t.Fatal(err)
	}

	reset, err = CheckAndResetCacheOnModelChange(ctx, s.pool, "model-a", testVectorDim)
	if err != nil || reset {
		t.Fatalf("same model: reset=%v err=%v", reset, err)
	}
	if countRows(t, s, "chunks") != 1 {
		t.Fatal("same model must keep chunks")
	}

	reset, err = CheckAndResetCacheOnModelChange(ctx, s.pool, "model-b", testVectorDim)
	if err != nil || !reset {
		t.Fatalf("model change: reset=%v err=%v", reset, err)
	}
	for _, table := range []string{"chunks", "document_headings", "chunk_embeddings", "indexed_empty_files"} {
		if n := countRows(t, s, table); n != 0 {
			t.Errorf("%s has %d rows after model change, want 0", table, n)
		}
	}
	tr, err := s.GetTracking(ctx, "r")
	if err != nil || len(tr) != 0 {
		t.Fatalf("tracking after reset: %v %v (must be empty so the next cycle re-embeds everything)", tr, err)
	}
}

func TestPg_GenerationsAndEmptyFiles(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	g1, g2 := GenerationHash("s1", "g1"), GenerationHash("s2", "g2")

	mustInsert(t, s, "r", doc("a.md", g1, "one", 1), doc("a.md", g1, "two", 0, 1))
	if tr, _ := s.GetTracking(ctx, "r"); tr["a.md"] != "s1" {
		t.Fatalf("single generation: %v", tr)
	}

	// Simulate an unfinished legacy swap. Repair by staging a fresh copy.
	mustInsert(t, s, "r", doc("a.md", g2, "three", 0, 0, 1))
	if tr, _ := s.GetTracking(ctx, "r"); tr["a.md"] != "" {
		t.Fatalf("two generations must map to empty version, got %q", tr["a.md"])
	}
	publish := func(d Document) {
		t.Helper()
		if err := s.StageGitBatch(ctx, "r", []Document{d}); err != nil {
			t.Fatal(err)
		}
		if err := s.PublishGitFile(ctx, "r", GitGeneration{Path: d.Path, Hash: d.Hash, Chunks: 1, ParserVersion: 1}); err != nil {
			t.Fatal(err)
		}
	}
	publish(doc("a.md", "s2@repair", "three", 0, 0, 1))
	if tr, _ := s.GetTracking(ctx, "r"); tr["a.md"] != "s2" {
		t.Fatalf("after promote: %v", tr)
	}
	if n := countRows(t, s, "chunks"); n != 1 {
		t.Fatalf("after promote %d chunks, want 1", n)
	}

	// File becomes empty: chunks and headings go, SHA is tracked.
	if err := s.SaveHeadings(ctx, "r", "a.md", []HeadingRow{makeHeading(1, 3, 1, "A", "# A", nil)}); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkFileEmpty(ctx, "r", "a.md", "s3"); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, "chunks") != 0 || countRows(t, s, "document_headings") != 0 {
		t.Fatal("MarkFileEmpty must remove chunks and headings")
	}
	if tr, _ := s.GetTracking(ctx, "r"); tr["a.md"] != "s3" {
		t.Fatalf("empty file tracking: %v", tr)
	}

	// Legacy interruption while refilling an empty file.
	g4 := GenerationHash("s4", "g4")
	mustInsert(t, s, "r", doc("a.md", g4, "four", 1, 1))
	if tr, _ := s.GetTracking(ctx, "r"); tr["a.md"] != "" {
		t.Fatalf("chunks + marker must map to empty version, got %q", tr["a.md"])
	}
	publish(doc("a.md", "s4@repair", "four", 1, 1))
	if tr, _ := s.GetTracking(ctx, "r"); tr["a.md"] != "s4" || countRows(t, s, "indexed_empty_files") != 0 {
		t.Fatalf("after refill: %v, markers=%d", tr, countRows(t, s, "indexed_empty_files"))
	}

	// Delete and DeleteRepo clear markers too.
	if err := s.MarkFileEmpty(ctx, "r", "b.md", "s5"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "r", "b.md"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkFileEmpty(ctx, "r", "c.md", "s6"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRepo(ctx, "r"); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, "indexed_empty_files") != 0 || countRows(t, s, "chunks") != 0 {
		t.Fatal("Delete/DeleteRepo must clear chunks and markers")
	}
}

// Atlas scenario at the store level: a re-index with the same ContentHash
// uses a new generation, so rolling it back cannot touch the old rows.
func TestPg_GenerationRollbackKeepsOldRows(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	old := GenerationHash("H", "run1")
	mustInsert(t, s, "atlas", doc("x.md", old, "x body", 1), doc("y.md", old, "y body", 0, 1))

	fresh := GenerationHash("H", "run2")
	mustInsert(t, s, "atlas", doc("x.md", fresh, "x body", 1)) // same content: must not collide
	if n := countRows(t, s, "chunks"); n != 3 {
		t.Fatalf("new generation collided with old rows: %d chunks, want 3", n)
	}
	if err := s.DeleteGeneration(ctx, "atlas", fresh); err != nil {
		t.Fatal(err)
	}
	tr, _ := s.GetTracking(ctx, "atlas")
	if countRows(t, s, "chunks") != 2 || tr["x.md"] != "H" || tr["y.md"] != "H" {
		t.Fatalf("rollback damaged old generation: chunks=%d tracking=%v", countRows(t, s, "chunks"), tr)
	}
}

func TestPg_DeleteHeadingsExceptPaths(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	for _, p := range []string{"a.md", "b.md", "c.md"} {
		if err := s.SaveHeadings(ctx, "r", p, []HeadingRow{makeHeading(1, 3, 1, p, "# "+p, nil)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SaveHeadings(ctx, "other", "a.md", []HeadingRow{makeHeading(1, 3, 1, "a", "# a", nil)}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteHeadingsExceptPaths(ctx, "r", []string{"b.md"}); err != nil {
		t.Fatal(err)
	}
	rows, _ := s.ListHeadingsByPrefix(ctx, "r", "", 0)
	if len(rows) != 1 || rows[0].Path != "b.md" {
		t.Fatalf("remaining headings of r: %+v", rows)
	}
	if other, _ := s.ListHeadingsByPrefix(ctx, "other", "", 0); len(other) != 1 {
		t.Fatal("other repo must be untouched")
	}
}

func TestPg_ClearResetsRefcount(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	d := doc("a.md", "h", "alpha", 1)
	cacheDocs(t, s, d)
	mustInsert(t, s, "r", d)
	if err := s.SaveHeadings(ctx, "r", "a.md", []HeadingRow{makeHeading(1, 3, 1, "A", "# A", nil)}); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkFileEmpty(ctx, "r", "e.md", "s"); err != nil {
		t.Fatal(err)
	}
	var rc int
	_ = s.pool.QueryRow(ctx, "SELECT refcount FROM chunk_embeddings").Scan(&rc)
	if rc != 1 {
		t.Fatalf("refcount before Clear = %d, want 1", rc)
	}

	if err := s.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"chunks", "document_headings", "indexed_empty_files"} {
		if n := countRows(t, s, table); n != 0 {
			t.Errorf("%s has %d rows after Clear", table, n)
		}
	}
	if err := s.pool.QueryRow(ctx, "SELECT refcount FROM chunk_embeddings").Scan(&rc); err != nil {
		t.Fatal(err)
	}
	if rc != 0 {
		t.Fatalf("refcount after Clear = %d, want 0", rc)
	}
}

func TestPg_GCRecountsRefcount(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	orphan := doc("x.md", "h", "orphan", 1)
	used := doc("y.md", "h", "used", 0, 1)
	cacheDocs(t, s, orphan, used)
	mustInsert(t, s, "r", used, doc("z.md", "h", "used", 0, 1)) // two refs to the same content
	// Drift: orphan claims references, used claims none; both idle.
	if _, err := s.pool.Exec(ctx, `UPDATE chunk_embeddings SET refcount = CASE WHEN content_hash = $1 THEN 5 ELSE 0 END,
	    last_used_at = now() - interval '30 days'`, orphan.ContentHash[:]); err != nil {
		t.Fatal(err)
	}
	n, err := s.GCCacheExpired(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("GC deleted %d rows, want 1 (the orphan)", n)
	}
	var rc int
	if err := s.pool.QueryRow(ctx, "SELECT refcount FROM chunk_embeddings WHERE content_hash = $1", used.ContentHash[:]).Scan(&rc); err != nil {
		t.Fatal(err)
	}
	if rc != 2 {
		t.Fatalf("recounted refcount = %d, want 2", rc)
	}
}

func TestPg_GetCachedEmbeddingsTouchesLastUsed(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	d := doc("x.md", "h", "x", 1)
	cacheDocs(t, s, d)
	if _, err := s.pool.Exec(ctx, "UPDATE chunk_embeddings SET last_used_at = now() - interval '30 days'"); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetCachedEmbeddings(ctx, []ContentHash{d.ContentHash})
	if err != nil || len(got) != 1 {
		t.Fatalf("GetCachedEmbeddings: %v %v", got, err)
	}
	if n, _ := s.GCCacheExpired(ctx, 24*3600*1e9); n != 0 {
		t.Fatalf("row hit a moment ago was collected (%d)", n)
	}
}

func TestPg_ClaimPendingHeadings(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	var rows []HeadingRow
	for i := range 40 {
		rows = append(rows, makeHeading(i*10+1, i*10+5, 2, fmt.Sprintf("H%d", i), fmt.Sprintf("# T / ## H%d", i), nil))
	}
	if err := s.SaveHeadings(ctx, "r", "doc.md", rows); err != nil {
		t.Fatal(err)
	}

	// Concurrent claimers never get the same row.
	var mu sync.Mutex
	seen := map[int]int{}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			got, err := s.ClaimPendingHeadings(ctx, 15)
			if err != nil {
				t.Errorf("claim: %v", err)
				return
			}
			mu.Lock()
			for _, p := range got {
				seen[p.LineStart]++
			}
			mu.Unlock()
		})
	}
	wg.Wait()
	if len(seen) != 40 {
		t.Fatalf("claimed %d distinct rows, want 40", len(seen))
	}
	for line, n := range seen {
		if n != 1 {
			t.Fatalf("row line_start=%d claimed %d times", line, n)
		}
	}
	// Claims hold: nothing left to claim right now.
	if got, _ := s.ClaimPendingHeadings(ctx, 100); len(got) != 0 {
		t.Fatalf("claimed %d rows that are already claimed", len(got))
	}

	expire := func() {
		if _, err := s.pool.Exec(ctx, "UPDATE document_headings SET claimed_until = now() - interval '1 second'"); err != nil {
			t.Fatal(err)
		}
	}

	// Refund gives the attempt back.
	key := HeadingKey{Repo: "r", Path: "doc.md", LineStart: 1}
	if err := s.RefundHeadingAttempts(ctx, []HeadingKey{key}); err != nil {
		t.Fatal(err)
	}
	var attempts int
	_ = s.pool.QueryRow(ctx, "SELECT attempts FROM document_headings WHERE line_start = 1").Scan(&attempts)
	if attempts != 0 {
		t.Fatalf("attempts after refund = %d, want 0", attempts)
	}

	// Exhaust: rows stop being handed out after HeadingMaxEmbedAttempts claims.
	for range HeadingMaxEmbedAttempts {
		expire()
		if got, _ := s.ClaimPendingHeadings(ctx, 100); len(got) == 0 {
			t.Fatal("rows below the attempt limit were not claimed")
		}
	}
	expire()
	if got, _ := s.ClaimPendingHeadings(ctx, 100); len(got) != 0 {
		t.Fatalf("exhausted rows claimed again: %d", len(got))
	}
	stats, err := s.HeadingIndexStats(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	if stats.Exhausted != 40 || stats.Pending != 0 || stats.OldestPendingAge != 0 {
		t.Fatalf("stats: %+v, want 40 exhausted, 0 pending, no lag", stats)
	}

	// A successful update clears claim and attempts.
	if err := s.UpdateHeadingEmbedding(ctx, PendingHeading{HeadingKey: key, HeadingPath: "# T / ## H0"}, vec(1)); err != nil {
		t.Fatal(err)
	}
	var claimedNull bool
	_ = s.pool.QueryRow(ctx, "SELECT attempts, claimed_until IS NULL FROM document_headings WHERE line_start = 1").Scan(&attempts, &claimedNull)
	if attempts != 0 || !claimedNull {
		t.Fatalf("after update attempts=%d claimed_until IS NULL=%v", attempts, claimedNull)
	}
}

func TestPg_TryLockRepo(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	release, ok, err := s.TryLockRepo(ctx, "repo-lock-test")
	if err != nil || !ok {
		t.Fatalf("first lock: ok=%v err=%v", ok, err)
	}
	t.Cleanup(release)
	other := NewPgvectorStore(s.pool)
	if _, ok, err := other.TryLockRepo(ctx, "repo-lock-test"); err != nil || ok {
		t.Fatalf("second lock while held: ok=%v err=%v", ok, err)
	}
	if r2, ok, err := other.TryLockRepo(ctx, "repo-lock-test-other"); err != nil || !ok {
		t.Fatalf("lock of another repo: ok=%v err=%v", ok, err)
	} else {
		r2()
	}
	release()
	release() // idempotent
	r3, ok, err := other.TryLockRepo(ctx, "repo-lock-test")
	if err != nil || !ok {
		t.Fatalf("lock after release: ok=%v err=%v", ok, err)
	}
	r3()

	// Pinned model differing from the database refuses the lock.
	if _, err := CheckAndResetCacheOnModelChange(ctx, s.pool, "model-a", testVectorDim); err != nil {
		t.Fatal(err)
	}
	stale := NewPgvectorStore(s.pool)
	stale.PinEmbeddingModel("model-old", testVectorDim)
	if _, ok, err := stale.TryLockRepo(ctx, "repo-lock-test"); ok || !errors.Is(err, ErrEmbeddingModelChanged) {
		t.Fatalf("stale pinned model: ok=%v err=%v", ok, err)
	}
	current := NewPgvectorStore(s.pool)
	current.PinEmbeddingModel("model-a", testVectorDim)
	if r, ok, err := current.TryLockRepo(ctx, "repo-lock-test"); err != nil || !ok {
		t.Fatalf("current pinned model: ok=%v err=%v", ok, err)
	} else {
		r()
	}
}

func TestPg_RunMigrationsConcurrent(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Go(func() { errs <- RunMigrations(ctx, s.pool, testVectorDim) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent RunMigrations: %v", err)
		}
	}
}

// Search with k above poolEfSearch/5 runs the ef_search override and still
// returns k rows; FTS candidates get the +0.5 bonus.
func TestPg_SearchLargeKAndFTSBonus(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	var docs []Document
	for i := range 300 {
		docs = append(docs, doc(fmt.Sprintf("d%03d.md", i), "h", fmt.Sprintf("generic text number %d", i),
			1, float32(i)/300, float32(i%7)/7, float32(i%13)/13))
	}
	docs = append(docs, doc("special.md", "h", "contains zxqvspecialtoken here", 1, 0, 0, 0))
	mustInsert(t, s, "r", docs...)

	res, err := s.Search(ctx, vec(1, 0, 0, 0), 60, SearchFilter{Repos: []string{"r"}}, "zxqvspecialtoken")
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 60 {
		t.Fatalf("Search returned %d rows, want 60", len(res))
	}
	if res[0].Path != "special.md" || res[0].Score < 1.4 {
		t.Fatalf("FTS match must rank first with bonus, got %s score %.3f", res[0].Path, res[0].Score)
	}
	if res, err := s.Search(ctx, vec(1), 0, SearchFilter{}, "x"); err != nil || res != nil {
		t.Fatalf("k=0: %v %v", res, err)
	}
}

// FTS reads the stored generated column. The plan must not recompute
// to_tsvector per row, and the migration upgrades an old-style table.
func TestPg_FTSStoredColumn(t *testing.T) {
	s, ctx := newSchemaTestStore(t)

	// Simulate an unversioned schema: no fts column, expression index.
	if _, err := s.pool.Exec(ctx, `DROP TABLE vedasila_schema_migrations; DROP INDEX IF EXISTS idx_chunks_fts;
		ALTER TABLE chunks DROP COLUMN fts;
		CREATE INDEX idx_chunks_fts_embed ON chunks USING gin ((to_tsvector('english', coalesce(embed_text, text)) || to_tsvector('russian', coalesce(embed_text, text))))`); err != nil {
		t.Fatal(err)
	}
	mustInsert(t, s, "r", doc("a.md", "h", "kubernetes cluster on servers", 1))
	if err := RunMigrations(ctx, s.pool, testVectorDim); err != nil {
		t.Fatalf("migration over old schema: %v", err)
	}
	if err := RunMigrations(ctx, s.pool, testVectorDim); err != nil {
		t.Fatalf("migration rerun: %v", err)
	}
	var hasNew, hasOld bool
	_ = s.pool.QueryRow(ctx, "SELECT to_regclass('idx_chunks_fts') IS NOT NULL, to_regclass('idx_chunks_fts_embed') IS NOT NULL").Scan(&hasNew, &hasOld)
	if !hasNew || hasOld {
		t.Fatalf("indexes: idx_chunks_fts=%v idx_chunks_fts_embed=%v", hasNew, hasOld)
	}
	var matches int
	if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM chunks WHERE fts @@ plainto_tsquery('russian', 'servers') OR fts @@ plainto_tsquery('english', 'servers')").Scan(&matches); err != nil || matches != 1 {
		t.Fatalf("existing row not backfilled into fts: %d %v", matches, err)
	}

	filter := SearchFilter{}
	nearest := filter.nearestCTEs("chunks", "id", "", "", "$3 * 5")
	rows, err := s.pool.Query(ctx, "EXPLAIN (VERBOSE, COSTS OFF) "+fmt.Sprintf(searchSQL, nearest, ""), pgvector.NewVector(vec(1)), "kubernetes", 5)
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	for rows.Next() {
		var line string
		_ = rows.Scan(&line)
		plan.WriteString(line + "\n")
	}
	rows.Close()
	if strings.Contains(plan.String(), "to_tsvector") {
		t.Fatalf("search plan recomputes to_tsvector:\n%s", plan.String())
	}
}

// A vector computed for a heading that SaveHeadings has since replaced
// must not be written, nor overwrite an existing embedding.
func TestPg_UpdateHeadingEmbeddingRejectsStaleClaim(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	if err := s.SaveHeadings(ctx, "r", "doc.md", []HeadingRow{makeHeading(1, 5, 1, "Old", "# Old", nil)}); err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimPendingHeadings(ctx, 10)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	// The file is rewritten while the vector is being computed.
	if err := s.SaveHeadings(ctx, "r", "doc.md", []HeadingRow{makeHeading(1, 5, 1, "New", "# New", nil)}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateHeadingEmbedding(ctx, claimed[0], vec(1)); err != nil {
		t.Fatal(err)
	}
	var embedded bool
	_ = s.pool.QueryRow(ctx, "SELECT embedding IS NOT NULL FROM document_headings WHERE line_start = 1").Scan(&embedded)
	if embedded {
		t.Fatal("vector of the old heading landed on the new heading")
	}

	fresh := PendingHeading{HeadingKey: claimed[0].HeadingKey, HeadingPath: "# New"}
	if err := s.UpdateHeadingEmbedding(ctx, fresh, vec(0, 1)); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateHeadingEmbedding(ctx, fresh, vec(0, 0, 1)); err != nil {
		t.Fatal(err)
	}
	var v string
	_ = s.pool.QueryRow(ctx, "SELECT embedding::text FROM document_headings WHERE line_start = 1").Scan(&v)
	if v != "[0,1,0,0]" {
		t.Fatalf("existing embedding overwritten: %s", v)
	}
}

// Cache hits require the current model and dimension. A pinned instance whose
// model is no longer the database's cannot write or claim.
func TestPg_ModelGuards(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	if _, err := CheckAndResetCacheOnModelChange(ctx, s.pool, "model-a", testVectorDim); err != nil {
		t.Fatal(err)
	}
	cur := NewPgvectorStore(s.pool)
	cur.PinEmbeddingModel("model-a", testVectorDim)
	d := doc("a.md", "h", "alpha", 1)
	if err := cur.PutCachedEmbeddings(ctx, []CachedEmbedding{{ContentHash: d.ContentHash, Vector: d.Vector}}); err != nil {
		t.Fatal(err)
	}
	if got, err := cur.GetCachedEmbeddings(ctx, []ContentHash{d.ContentHash}); err != nil || len(got) != 1 {
		t.Fatalf("hit for current model: %v %v", got, err)
	}

	// A row tagged with another model is a miss, and a Put replaces it.
	if _, err := s.pool.Exec(ctx, "UPDATE chunk_embeddings SET model = 'model-old', embedding = '[0,0,0,1]'"); err != nil {
		t.Fatal(err)
	}
	if got, _ := cur.GetCachedEmbeddings(ctx, []ContentHash{d.ContentHash}); len(got) != 0 {
		t.Fatal("vector of another model served from cache")
	}
	if err := cur.PutCachedEmbeddings(ctx, []CachedEmbedding{{ContentHash: d.ContentHash, Vector: d.Vector}}); err != nil {
		t.Fatal(err)
	}
	var model, emb string
	_ = s.pool.QueryRow(ctx, "SELECT model, embedding::text FROM chunk_embeddings").Scan(&model, &emb)
	if model != "model-a" || emb != "[1,0,0,0]" {
		t.Fatalf("foreign-model row not replaced: %s %s", model, emb)
	}

	// Stale instance: every write path refuses.
	stale := NewPgvectorStore(s.pool)
	stale.PinEmbeddingModel("model-old", testVectorDim)
	if err := stale.Insert(ctx, "r", []Document{d}); !errors.Is(err, ErrEmbeddingModelChanged) {
		t.Fatalf("Insert by stale instance: %v", err)
	}
	if err := stale.PutCachedEmbeddings(ctx, []CachedEmbedding{{ContentHash: d.ContentHash, Vector: vec(0, 1)}}); !errors.Is(err, ErrEmbeddingModelChanged) {
		t.Fatalf("Put by stale instance: %v", err)
	}
	if err := s.SaveHeadings(ctx, "r", "doc.md", []HeadingRow{makeHeading(1, 3, 1, "A", "# A", nil)}); err != nil {
		t.Fatal(err)
	}
	if _, err := stale.ClaimPendingHeadings(ctx, 10); !errors.Is(err, ErrEmbeddingModelChanged) {
		t.Fatalf("Claim by stale instance: %v", err)
	}
	if countRows(t, s, "chunks") != 0 {
		t.Fatal("stale instance wrote chunks")
	}
	if got, err := cur.ClaimPendingHeadings(ctx, 10); err != nil || len(got) != 1 {
		t.Fatalf("Claim by current instance: %v %v", got, err)
	}
}

func TestPg_AtlasAndGitWaitForModelReset(t *testing.T) {
	s, _ := newSchemaTestStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if _, err := CheckAndResetCacheOnModelChange(ctx, s.pool, "model-a", testVectorDim); err != nil {
		t.Fatal(err)
	}
	cfg := s.pool.Config()
	cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	stale := NewPgvectorStore(pool)
	stale.PinEmbeddingModel("model-a", testVectorDim)
	d := doc("overview.md", "rev@run", "# Atlas", 1)
	docs := []Document{d}
	render := map[string]string{d.Path: d.Text}
	file := GitGeneration{Path: d.Path, Hash: d.Hash, Chunks: 1}
	if err := stale.StageGitBatch(ctx, "git", docs); err != nil {
		t.Fatal(err)
	}
	if err := stale.ReplaceAtlasDocuments(ctx, "atlas", docs, nil, "source", render); err != nil {
		t.Fatal(err)
	}

	// The reset truncates the index before updating the model metadata. Hold
	// this last statement so concurrent writers can start during the reset.
	blocker, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(t.Context())
	if _, err := blocker.Exec(ctx, "LOCK TABLE embedding_cache_meta IN SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	reset := make(chan error, 1)
	go func() {
		_, err := CheckAndResetCacheOnModelChange(ctx, s.pool, "model-b", testVectorDim)
		reset <- err
	}()
	waitForLocks := func(query string, want int, args ...any) {
		t.Helper()
		limit, stop := context.WithTimeout(ctx, 5*time.Second)
		defer stop()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		var count int
		for {
			if err := s.pool.QueryRow(limit, query, args...).Scan(&count); err != nil {
				t.Fatalf("lock count: %v", err)
			}
			if count == want {
				return
			}
			select {
			case <-ticker.C:
			case <-limit.Done():
				t.Fatalf("observed %d waiting locks, want %d", count, want)
			}
		}
	}
	waitForLocks(`SELECT count(*) FROM pg_locks
		WHERE relation='embedding_cache_meta'::regclass AND mode='RowExclusiveLock' AND NOT granted
		AND database=(SELECT oid FROM pg_database WHERE datname=current_database())`, 1)
	results := make(chan error, 3)
	go func() { results <- stale.ReplaceAtlasDocuments(ctx, "atlas", docs, nil, "source", render) }()
	go func() { results <- stale.StageGitBatch(ctx, "other", docs) }()
	go func() { results <- stale.PublishGitFile(ctx, "git", file) }()
	waitForLocks(`SELECT count(*) FROM pg_locks
		WHERE locktype='advisory' AND classid=$1::int4::oid AND objid=hashtext('migrations')::oid
		AND objsubid=2 AND mode='ShareLock' AND NOT granted
		AND database=(SELECT oid FROM pg_database WHERE datname=current_database())`, 3, advisoryLockNamespace)
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-reset; err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := <-results; !errors.Is(err, ErrEmbeddingModelChanged) {
			t.Errorf("stale writer after reset: %v", err)
		}
	}
	for _, table := range []string{"chunks", "atlas_documents", "git_chunk_stage"} {
		if countRows(t, s, table) != 0 {
			t.Errorf("stale model wrote %s during reset", table)
		}
	}
}

// The repo lock must not occupy a pool connection. With MaxConns=1
// the pool still serves queries while the lock is held.
func TestPg_TryLockRepoOutsidePool(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	cfg := s.pool.Config()
	cfg.MaxConns = 1
	small, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer small.Close()
	ls := NewPgvectorStore(small)

	releases := make([]func(), 0, 3)
	for _, repo := range []string{"r1", "r2", "r3"} {
		rel, ok, err := ls.TryLockRepo(ctx, repo)
		if err != nil || !ok {
			t.Fatalf("lock %s: ok=%v err=%v", repo, ok, err)
		}
		t.Cleanup(rel)
		releases = append(releases, rel)
	}
	if n := small.Stat().AcquiredConns(); n != 0 {
		t.Fatalf("repo locks hold %d pool connections", n)
	}
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := ls.Len(qctx); err != nil {
		t.Fatalf("pool unusable while locks are held: %v", err)
	}
	for _, rel := range releases {
		rel()
	}
	release, ok, err := s.TryLockRepo(ctx, "r1")
	if err != nil || !ok {
		t.Fatalf("lock not released: ok=%v err=%v", ok, err)
	}
	release()
}

// Concurrent Insert/delete batches over overlapping content hashes
// in different orders must not deadlock (SQLSTATE 40P01).
func TestPg_CacheRefcountNoDeadlock(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	var pool []Document
	for i := range 20 {
		pool = append(pool, doc("p.md", "", fmt.Sprintf("shared text %d", i), float32(i)))
	}
	cacheDocs(t, s, pool...)

	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for w := range 8 {
		wg.Go(func() {
			for it := range 15 {
				repo := fmt.Sprintf("r%d", w)
				hash := fmt.Sprintf("g%d", it)
				docs := make([]Document, len(pool))
				for i := range pool {
					// Each worker walks the shared hashes in its own order.
					d := pool[(i*(w+3)+it)%len(pool)]
					d.Path = fmt.Sprintf("f%d.md", i)
					d.Hash = hash
					docs[i] = d
				}
				if err := s.Insert(ctx, repo, docs); err != nil {
					errs <- err
					return
				}
				if err := s.DeleteGeneration(ctx, repo, hash); err != nil {
					errs <- err
					return
				}
			}
		})
	}
	wg.Go(func() {
		for range 5 {
			if _, err := s.GCCacheExpired(ctx, time.Hour); err != nil {
				errs <- err
				return
			}
		}
	})
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent refcount updates failed: %v", err)
	}
	var bad int
	_ = s.pool.QueryRow(ctx, "SELECT count(*) FROM chunk_embeddings WHERE refcount <> 0").Scan(&bad)
	if bad != 0 {
		t.Fatalf("%d cache rows with non-zero refcount after all chunks were deleted", bad)
	}
}

// The migration's lock_timeout must not leak into pooled sessions.
func TestPg_MigrationResetsLockTimeout(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	cfg := s.pool.Config()
	cfg.MaxConns = 1
	small, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer small.Close()
	if err := RunMigrations(ctx, small, testVectorDim); err != nil {
		t.Fatal(err)
	}
	var lt string
	if err := small.QueryRow(ctx, "SHOW lock_timeout").Scan(&lt); err != nil {
		t.Fatal(err)
	}
	if lt != "0" {
		t.Fatalf("lock_timeout leaked into the pool: %s", lt)
	}
}

func TestPgReadOnlyBenchmark(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	u, err := url.Parse(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal("invalid fixture URL")
	}
	u.Path = "/" + s.pool.Config().ConnConfig.Database
	q := u.Query()
	q.Del("dbname")
	q.Set("search_path", "fixture")
	u.RawQuery = q.Encode()
	pool, err := NewReadOnlyVectorPool(ctx, u.String())
	if err != nil {
		t.Fatal("benchmark pool setup failed")
	}
	defer pool.Close()
	var mode string
	if err := pool.QueryRow(ctx, "SHOW transaction_read_only").Scan(&mode); err != nil || mode != "on" {
		t.Fatal("benchmark connection is not read-only")
	}
	if _, err := pool.Exec(ctx, "CREATE TABLE benchmark_write_probe (id integer)"); err == nil {
		t.Fatal("benchmark connection permitted DDL")
	}
}
