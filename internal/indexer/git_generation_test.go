package indexer

import (
	"context"
	"maps"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vibak-mutant/vedasila/internal/store"
)

// Stop after one successful batch. All other workers wait before writing.
type pausedGitStore struct {
	store.VectorStore
	started atomic.Bool
	first   chan error
}

func (s *pausedGitStore) StageGitBatch(ctx context.Context, repo string, docs []store.Document) error {
	if s.started.CompareAndSwap(false, true) {
		err := s.VectorStore.StageGitBatch(ctx, repo, docs)
		s.first <- err
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestInterruptedGitGeneration(t *testing.T) {
	for _, backend := range []string{"memory", "pgvector"} {
		t.Run(backend, func(t *testing.T) {
			var st store.VectorStore = store.NewMemoryStore()
			if backend == "pgvector" {
				st, _ = newPgIndexerStore(t)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			tree := newFakeTree(map[string]fakeFile{})
			old := gitTestFile("# Baseline\n\noldmarker")
			next := gitTestFile("# Replacement\n\n" + varied("newmarker unique fragment", 3000))
			fresh := func() Result {
				return newTestIndexer(st, tree, &fakeEmbedder{}, testRepo).IndexRepo(ctx, testRepo, false)
			}
			for _, existing := range []bool{false, true} {
				want := map[string]string{}
				if existing {
					tree.set("x.md", old.sha, old.content)
					if r := fresh(); r.Err != nil {
						t.Fatal(r.Err)
					}
					want["x.md"] = old.sha
				}
				tree.set("x.md", next.sha, next.content)
				paused := &pausedGitStore{VectorStore: st, first: make(chan error, 1)}
				short, stop := context.WithCancel(ctx)
				done := make(chan Result, 1)
				go func() {
					done <- newTestIndexer(paused, tree, &fakeEmbedder{}, testRepo).IndexRepo(short, testRepo, false)
				}()
				select {
				case err := <-paused.first:
					if err != nil {
						stop()
						t.Fatal(err)
					}
				case <-ctx.Done():
					stop()
					t.Fatal("first batch did not finish")
				}
				check := func() {
					t.Helper()
					if got := trackingOf(t, st, "r"); !maps.Equal(got, want) {
						t.Errorf("unpublished revision in tracking: %v, want %v", got, want)
					}
					if pg, ok := st.(*store.PgvectorStore); ok {
						if rev, err := pg.FileRevision(ctx, "r", "x.md"); err != nil || rev != want["x.md"] {
							t.Errorf("unpublished revision on direct read: %q, %v", rev, err)
						}
						rows, err := pg.ListCurrentHeadingsForFile(ctx, "r", "x.md", 0, HeadingParserVersion)
						if err != nil || len(rows) != len(want) || existing && rows[0].Title != "Baseline" {
							t.Errorf("interrupted poll changed the current headings: %v, %v", rows, err)
						}
					}
					for q, n := range map[string]int{"oldmarker": len(want), "newmarker": 0} {
						rows, err := st.SearchFullText(ctx, q, 10, store.SearchFilter{})
						if err != nil || len(rows) != n {
							t.Errorf("%s got %d rows, want %d: %v", q, len(rows), n, err)
						}
					}
					if rows, err := st.RegexScan(ctx, "newmarker", store.SearchFilter{}, 10); err != nil || len(rows) != 0 {
						t.Errorf("unpublished regex hits: %d, %v", len(rows), err)
					}
					if rows, err := st.Search(ctx, []float32{1, 0, 0, 0}, 10, store.SearchFilter{}, ""); err != nil || len(rows) != len(want) {
						t.Errorf("unexpected vector results: %d, %v", len(rows), err)
					}
				}
				check()
				stop()
				if r := <-done; r.Err == nil || r.ProcessedFiles != 0 {
					t.Fatalf("interrupted poll succeeded: %+v", r)
				}
				check()
				if r := fresh(); r.Err != nil || r.ProcessedFiles != 1 || r.TotalChunks <= batchSize || trackingOf(t, st, "r")["x.md"] != next.sha {
					t.Fatalf("restart did not publish the full file: %+v", r)
				}
				if rows, err := st.SearchFullText(ctx, "newmarker", 10, store.SearchFilter{}); err != nil || len(rows) != 1 {
					t.Fatalf("retried generation not searchable: %d hits, %v", len(rows), err)
				}
			}
		})
	}
}

func TestPgGitGenerationHeadingRollback(t *testing.T) {
	pg, count, exec := newPgIndexerFixture(t)
	ctx := t.Context()
	original := gitTestFile("# Original\n\noldmarker")
	tree := newFakeTree(map[string]fakeFile{"x.md": original})
	run := func() Result {
		return newTestIndexer(pg, tree, &fakeEmbedder{}, testRepo).IndexRepo(ctx, testRepo, false)
	}
	if r := run(); r.Err != nil {
		t.Fatal(r.Err)
	}
	exec(`CREATE FUNCTION reject_git_heading() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'CANARY'; END $$;
		CREATE TRIGGER reject_git_heading BEFORE INSERT ON heading_file_versions FOR EACH ROW EXECUTE FUNCTION reject_git_heading()`)
	for _, changed := range []fakeFile{gitTestFile(""), gitTestFile("# New\n\nnewmarker")} {
		tree.set("x.md", changed.sha, changed.content)
		r := run()
		if r.Err == nil || r.ProcessedFiles != 0 || r.TotalChunks != 0 ||
			count("SELECT count(*) FROM git_chunk_stage") != 0 ||
			trackingOf(t, pg, "r")["x.md"] != original.sha ||
			count("SELECT count(*) FROM document_headings WHERE title='Original'") != 1 ||
			count("SELECT count(*) FROM chunks WHERE text LIKE '%oldmarker%'") != 1 ||
			count("SELECT count(*) FROM indexed_empty_files") != 0 ||
			count("SELECT count(*) FROM chunk_embeddings WHERE refcount!=0") != 1 {
			t.Errorf("failed marker write split the publication: %+v", r)
		}
	}
	exec("DROP TRIGGER reject_git_heading ON heading_file_versions")
	if r := run(); r.Err != nil || r.ProcessedFiles != 1 ||
		count("SELECT count(*) FROM document_headings WHERE title='New'") != 1 ||
		count("SELECT count(*) FROM chunks WHERE text LIKE '%newmarker%'") != 1 ||
		count("SELECT count(*) FROM chunk_embeddings WHERE refcount!=0") != 1 {
		t.Fatalf("retry did not replace document: %+v", r)
	}
	// A process died after staging a forced reindex. Even an unchanged
	// source must reclaim abandoned batches, without rewriting live rows.
	exec(`INSERT INTO git_chunk_stage(repo,path,filename,hash,text,embed_text,embedding,content_hash)
	      SELECT repo,path,filename,'orphan@run',text,embed_text,embedding,content_hash FROM chunks`)
	if r := run(); r.Err != nil || r.ProcessedFiles != 0 ||
		count("SELECT count(*) FROM git_chunk_stage") != 0 || count("SELECT count(*) FROM chunks") != 1 {
		t.Fatalf("unchanged poll did not reclaim abandoned staging: %+v", r)
	}
}
