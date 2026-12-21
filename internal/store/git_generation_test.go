package store

import (
	"errors"
	"testing"
)

func TestGitGenerationCompleteness(t *testing.T) {
	for _, backend := range []string{"memory", "pgvector"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			var st VectorStore = NewMemoryStore()
			if backend == "pgvector" {
				st, _ = newSchemaTestStore(t)
			}
			a := doc("x.md", "version@run", "first", 1)
			b := doc("x.md", "version@run", "second", 0, 1)
			other := doc("x.md", "version@abandoned", "unrelated", 1)
			for _, repo := range []string{"r", "other"} {
				if err := st.StageGitBatch(ctx, repo, []Document{a, a, other}); err != nil {
					t.Fatal(err)
				}
			}
			file := GitGeneration{Path: a.Path, Hash: a.Hash, Chunks: 2, ParserVersion: 1}
			if err := st.PublishGitFile(ctx, "r", file); err == nil {
				t.Fatal("published incomplete generation")
			}
			if n, err := st.Len(ctx); err != nil || n != 0 {
				t.Fatalf("staged rows leaked: %d, %v", n, err)
			}
			if err := st.DiscardGitStage(ctx, "r", "abandoned"); err != nil {
				t.Fatal(err)
			}
			if err := st.StageGitBatch(ctx, "r", []Document{b}); err != nil {
				t.Fatal(err)
			}
			if err := st.PublishGitFile(ctx, "r", file); err != nil {
				t.Fatal(err)
			}
			if err := st.PublishGitFile(ctx, "r", file); err == nil {
				t.Fatal("missing stage replaced a published file")
			}
			file.Hash = other.Hash
			file.Chunks = 1
			if err := st.PublishGitFile(ctx, "r", file); err == nil {
				t.Fatal("discarded run was published")
			}
			if err := st.PublishGitFile(ctx, "other", file); err != nil {
				t.Fatal("cleanup affected another repo", err)
			}
			if n, err := st.Len(ctx); err != nil || n != 3 {
				t.Fatalf("published rows: %d, %v", n, err)
			}
		})
	}
}

func TestPgGitGenerationUpgradeAndModelGuard(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	if _, err := CheckAndResetCacheOnModelChange(ctx, s.pool, "first", testVectorDim); err != nil {
		t.Fatal(err)
	}
	s.PinEmbeddingModel("first", testVectorDim)
	x := doc("x.md", "v1@old", "shared", 1)
	y := doc("y.md", "v1@old", "shared", 1)
	z := doc("x.md", "v2@run", "shared", 1)
	newPassage := doc("x.md", "v2@run", "changed", 0, 1)
	cacheDocs(t, s, x, newPassage)
	mustInsert(t, s, "r", x, y)
	check := func(rev string, refs int) {
		t.Helper()
		got, err := s.FileRevision(ctx, "r", x.Path)
		if err != nil || got != rev || countRows(t, s, "chunks") != refs ||
			countRows(t, s, `chunk_embeddings e WHERE refcount <> (SELECT count(*) FROM chunks c WHERE c.content_hash=e.content_hash)`) != 0 {
			t.Fatalf("revision or cache references diverged: got %s, want %s, %v", got, rev, err)
		}
	}
	downgrade := func() {
		t.Helper()
		if _, err := s.pool.Exec(ctx, "DROP TABLE git_chunk_stage, vedasila_schema_migrations"); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := RunMigrations(ctx, s.pool, testVectorDim); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := s.StageGitBatch(ctx, "r", []Document{z}); err != nil {
		t.Fatal(err)
	}
	check("v1", 2)
	downgrade()
	check("v1", 2)
	file := GitGeneration{Path: x.Path, Hash: z.Hash, Chunks: 2, ParserVersion: 1}
	if err := s.PublishGitFile(ctx, "r", file); err == nil {
		t.Fatal("lost staging table accepted")
	}
	if err := s.StageGitBatch(ctx, "r", []Document{z, z, newPassage}); err != nil {
		t.Fatal(err)
	}
	check("v1", 2)
	if err := s.PublishGitFile(ctx, "r", file); err != nil {
		t.Fatal(err)
	}
	check("v2", 3)
	downgrade()
	check("v2", 3)
	if err := s.StageGitBatch(ctx, "r", []Document{x}); err != nil {
		t.Fatal(err)
	}
	if _, err := CheckAndResetCacheOnModelChange(ctx, s.pool, "second", testVectorDim); err != nil {
		t.Fatal(err)
	}
	if err := s.StageGitBatch(ctx, "r", []Document{x}); !errors.Is(err, ErrEmbeddingModelChanged) {
		t.Fatalf("stale stage: %v", err)
	}
	if err := s.PublishGitFile(ctx, "r", GitGeneration{Path: x.Path, Hash: x.Hash, Chunks: 1}); !errors.Is(err, ErrEmbeddingModelChanged) {
		t.Fatalf("stale publish: %v", err)
	}
	if countRows(t, s, "chunks") != 0 || countRows(t, s, "git_chunk_stage") != 0 {
		t.Fatal("model reset kept stale rows")
	}
}
