package indexer

import (
	"context"
	"errors"
	"maps"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vibak-mutant/vedasila/internal/atlas"
	"github.com/vibak-mutant/vedasila/internal/store"
	"github.com/vibak-mutant/vedasila/internal/testdb"
)

const pgTestDim = 4

func newPgIndexerStore(t *testing.T) (*store.PgvectorStore, func(sql string) int) {
	t.Helper()
	st, count, _ := newPgIndexerFixture(t)
	return st, count
}

func newPgIndexerFixture(t *testing.T) (*store.PgvectorStore, func(string) int, func(string)) {
	t.Helper()
	ctx := context.Background()
	pool := testdb.NewPool(t)
	if err := store.RunMigrations(ctx, pool, pgTestDim); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	count := func(sql string) int {
		var n int
		if err := pool.QueryRow(ctx, sql).Scan(&n); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return n
	}
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	return store.NewPgvectorStore(pool), count, exec
}

func TestPgAtlasLateFailure(t *testing.T) {
	pg, count, exec := newPgIndexerFixture(t)
	f := &atlasFixture{}
	f.revision.Store("old")
	srv := httptest.NewServer(f)
	defer srv.Close()
	repo := RepoConfig{Name: "atlas", SourceType: "atlas_api", APIURL: srv.URL}
	reader := func(apiKey string) *Indexer {
		idx := newTestIndexer(pg, nil, &fakeEmbedder{}, repo)
		idx.atlasClients[repo.Name] = atlas.New(repo.APIURL, apiKey)
		return idx
	}
	idx := reader("")
	if r := idx.IndexRepo(t.Context(), repo, false); r.Err != nil {
		t.Fatal(r.Err)
	}
	old := atlasSnapshot(t, pg, "old")
	// The first unchanged poll can persist the render of a legacy index
	// without replacing its chunks or requiring fresh embeddings.
	exec("DELETE FROM atlas_documents WHERE repo='atlas'")
	if r := idx.IndexRepo(t.Context(), repo, false); r.Err != nil || r.TotalChunks != 0 || count("SELECT count(*) FROM atlas_documents") != 1 {
		t.Fatalf("could not backfill render on an unchanged poll: %+v", r)
	}
	f.revision.Store("bad")
	checkAtlasRead(t, reader(""), "old")
	if _, err := reader("different-scope").ReadDocument(t.Context(), repo.Name, atlasCard, ""); err == nil {
		t.Fatal("cold reader disclosed a render from different Atlas credentials")
	}
	exec(`CREATE FUNCTION fail_publication() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'CANARY'; END $$;`)
	checkState := func(revision string) {
		t.Helper()
		if count("SELECT count(DISTINCT hash) FROM chunks WHERE repo='atlas'") != 1 ||
			count("SELECT count(*) FROM document_headings WHERE repo='atlas' AND path='elements/org.tasks.md' AND title='Tasks-"+revision+" (service)'") != 1 ||
			count(`SELECT count(*) FROM chunk_embeddings e FULL JOIN
				(SELECT content_hash, count(*) n FROM chunks GROUP BY content_hash) c USING(content_hash)
				WHERE e.refcount IS DISTINCT FROM COALESCE(c.n,0)`) != 0 {
			t.Fatal("inconsistent generations, headings or embedding reference counts")
		}
	}
	checkState("old")
	f.revision.Store("new")
	for _, tc := range []struct{ op, table string }{
		{"DELETE", "chunks"}, {"DELETE", "document_headings"}, {"INSERT", "document_headings"}, {"UPDATE", "atlas_documents"},
	} {
		exec("CREATE TRIGGER abort_publication BEFORE " + tc.op + " ON " + tc.table + " FOR EACH ROW EXECUTE FUNCTION fail_publication()")
		r := idx.IndexRepo(t.Context(), repo, false)
		if r.Err == nil || r.TotalChunks != 0 || !maps.Equal(old, atlasSnapshot(t, pg, "old")) {
			t.Fatalf("%s %s failure published a partial snapshot", tc.op, tc.table)
		}
		if !strings.Contains(r.Message, "SQLSTATE P0001") || strings.Contains(r.Message+r.Err.Error(), "CANARY") {
			t.Fatal("missing SQLSTATE or unsafe database error")
		}
		checkAtlasRead(t, idx, "old")
		checkAtlasRead(t, reader(""), "old")
		checkState("old")
		exec("DROP TRIGGER abort_publication ON " + tc.table)
	}
	if r := idx.IndexRepo(t.Context(), repo, false); r.Err != nil {
		t.Fatal(r.Err)
	}
	checkState("new")
	checkAtlasRead(t, idx, "new")
	checkAtlasRead(t, reader(""), "new")
	if maps.Equal(old, atlasSnapshot(t, pg, "new")) {
		t.Fatal("recovery did not replace the generation")
	}

	// A migration of missing headings must never rewrite published chunks.
	// The cluster-wide repo lock also guards this backfill against polling.
	exec(`DELETE FROM document_headings WHERE repo = 'atlas';
		CREATE TRIGGER prevent_rebuild BEFORE INSERT ON chunks FOR EACH ROW
		EXECUTE FUNCTION fail_publication()`)
	release, acquired, err := pg.TryLockRepo(t.Context(), repo.Name)
	if err != nil || !acquired {
		t.Fatalf("cannot acquire publication lock: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	err = idx.BackfillHeadings(ctx, repo)
	release()
	if !errors.Is(err, context.DeadlineExceeded) || count("SELECT count(*) FROM document_headings WHERE repo='atlas'") != 0 {
		t.Fatal("backfill did not respect the existing publication lock")
	}
	if err := idx.BackfillHeadings(t.Context(), repo); err != nil {
		t.Fatal(err)
	}
	checkState("new")
	if r := idx.IndexRepo(t.Context(), repo, false); r.Err != nil || r.TotalChunks != 0 || r.Locked {
		t.Fatalf("unchanged poll tried to rebuild chunks: %+v", r)
	}
}

// force=true re-index of Atlas with the same ContentHash plus a failing
// insert batch: every old row must still be there afterwards.
func TestPgAtlasForceSameHashInsertFailure(t *testing.T) {
	pg, count, exec := newPgIndexerFixture(t)
	ctx := context.Background()
	repo := RepoConfig{Name: "atlas", SourceType: "atlas_api"}
	idx := newTestIndexer(pg, nil, &fakeEmbedder{}, repo)

	docs := atlasTestDocs("element description line")
	if res := idx.indexAtlasDocuments(ctx, repo, "H1", docs, false); res.Err != nil {
		t.Fatalf("initial: %+v", res)
	}
	perPath := func() map[string]int {
		rows, err := pgxRows(t, pg, ctx)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	before := perPath()
	total := count("SELECT count(*) FROM chunks")
	if before["overview.md"] <= batchSize {
		t.Fatalf("need several batches, got %v", before)
	}

	// The final document fails after earlier rows were already inserted.
	exec(`CREATE FUNCTION fail_last_chunk() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'reject final document'; END $$;
		CREATE TRIGGER stop_insert BEFORE INSERT ON chunks FOR EACH ROW
		WHEN (NEW.path = 'elements/x.md') EXECUTE FUNCTION fail_last_chunk()`)
	if res := idx.indexAtlasDocuments(ctx, repo, "H1", docs, true); res.Err == nil {
		t.Fatalf("expected insert failure, got %+v", res)
	}
	after := perPath()
	if count("SELECT count(*) FROM chunks") != total {
		t.Fatalf("chunk count changed %d -> %d", total, count("SELECT count(*) FROM chunks"))
	}
	for p, n := range before {
		if after[p] != n {
			t.Fatalf("old rows lost for %s: %d -> %d", p, n, after[p])
		}
	}
	exec("DROP TRIGGER stop_insert ON chunks")
	if res := idx.indexAtlasDocuments(ctx, repo, "H1", docs, false); res.Message != "Already up to date" {
		t.Fatalf("expected up to date after rollback, got %+v", res)
	}

	// Successful forced re-index with the same hash replaces, not duplicates.
	if res := idx.indexAtlasDocuments(ctx, repo, "H1", docs, true); res.Err != nil {
		t.Fatalf("force: %+v", res)
	}
	if n := count("SELECT count(*) FROM chunks"); n != total {
		t.Fatalf("forced re-index changed chunk count %d -> %d", total, n)
	}
	if n := count("SELECT count(DISTINCT hash) FROM chunks"); n != 1 {
		t.Fatalf("%d generations left after successful re-index, want 1", n)
	}
}

func pgxRows(t *testing.T, pg *store.PgvectorStore, ctx context.Context) (map[string]int, error) {
	t.Helper()
	res, err := pg.RegexScan(ctx, ".", store.SearchFilter{Repos: []string{"atlas"}}, 1<<20)
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	for _, r := range res {
		out[r.Path]++
	}
	return out, nil
}

// A file that becomes empty: chunks and headings removed, SHA tracked,
// not fetched again.
func TestPgEmptyFile(t *testing.T) {
	pg, count := newPgIndexerStore(t)
	ctx := context.Background()
	tree := newFakeTree(map[string]fakeFile{"a.md": gitTestFile("# A\n\n## Part\n\nbody")})
	idx := newTestIndexer(pg, tree, &fakeEmbedder{}, testRepo)

	if res := idx.IndexRepo(ctx, testRepo, false); res.Err != nil {
		t.Fatalf("initial: %+v", res)
	}
	if count("SELECT count(*) FROM chunks") == 0 || count("SELECT count(*) FROM document_headings") == 0 {
		t.Fatal("initial index wrote no chunks/headings")
	}

	empty := gitTestFile("\n   \n")
	tree.set("a.md", empty.sha, empty.content)
	if res := idx.IndexRepo(ctx, testRepo, false); res.Err != nil {
		t.Fatalf("empty update: %+v", res)
	}
	if count("SELECT count(*) FROM chunks") != 0 || count("SELECT count(*) FROM document_headings") != 0 {
		t.Fatal("stale chunks/headings of the emptied file remain")
	}
	fetches := tree.fetchCalls.Load()
	if res := idx.IndexRepo(ctx, testRepo, false); res.Message != "Already up to date" || tree.fetchCalls.Load() != fetches {
		t.Fatalf("emptied file refetched: %+v", res)
	}
}

// Each replica keeps its own clone fresh, also while another one holds the
// repository's indexing lock.
func TestPgGitSourceReplicaWithoutIndexLock(t *testing.T) {
	pg, _ := newPgIndexerStore(t)
	g := newGitFixture(t)
	g.commit(gitDoc, gitFirst)
	r := g.repo()
	r.Interval = "10s"
	mustIndex(t, newTestIndexer(pg, nil, &fakeEmbedder{}, r), r)
	release, acquired, err := pg.TryLockRepo(t.Context(), r.Name)
	if err != nil || !acquired {
		t.Fatalf("lock: %v %v", acquired, err)
	}
	defer release()

	t.Run("first read", func(t *testing.T) {
		t.Setenv("GIT_CACHE_DIR", t.TempDir())
		mustRead(t, newTestIndexer(pg, nil, &fakeEmbedder{}, r), "", gitFirst)
	})
	t.Run("poll", func(t *testing.T) {
		t.Setenv("GIT_CACHE_DIR", t.TempDir())
		emb := &fakeEmbedder{}
		idx := newTestIndexer(pg, nil, emb, r)
		ctx, cancel := context.WithCancel(t.Context())
		var ready atomic.Bool
		wait := idx.StartPolling(ctx, &ready)
		defer func() { cancel(); wait() }()
		eventually(t, 5*time.Second, "clone of the new replica", func() bool { return cloneHolds(t, r, gitFirst) })
		mustRead(t, idx, blobOf(gitFirst), gitFirst)
		// A requested reindex waits for the lock without reading any file.
		queued := make(chan struct{})
		go func() {
			defer close(queued)
			idx.RequestReindex(ctx, r)
		}()
		defer func() { cancel(); <-queued }()
		eventually(t, time.Second, "waiting reindex", func() bool {
			idx.mu.Lock()
			defer idx.mu.Unlock()
			return idx.indexing[r.Name]
		})

		g.commit(gitDoc, gitSecond)
		eventually(t, r.ParseInterval()+2*time.Second, "new tip", func() bool { return cloneHolds(t, r, gitSecond) })
		mustRead(t, idx, "", gitSecond)
		eventually(t, 5*time.Second, "pruned history", func() bool {
			_, err := gitCommand(t.Context(), r.gitDirectory(), nil, "cat-file", "-e", blobOf(gitFirst))
			return err != nil
		})
		requireSingleCommit(t, r)

		if err := os.RemoveAll(r.gitDirectory()); err != nil {
			t.Fatal(err)
		}
		eventually(t, r.ParseInterval()+2*time.Second, "restored clone", func() bool { return cloneHolds(t, r, gitSecond) })
		if n := emb.calls.Load(); n != 0 {
			t.Fatalf("replica without the lock indexed: %d embedding calls", n)
		}
	})
}
