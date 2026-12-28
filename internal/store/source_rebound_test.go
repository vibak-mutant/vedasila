package store

import (
	"errors"
	"testing"
	"time"
)

func requireSearchable(t *testing.T, s *PgvectorStore, want bool) {
	t.Helper()
	if got, err := s.HasSearchableRows(t.Context()); err != nil || got != want {
		t.Errorf("searchable rows: %v, want %v, %v", got, want, err)
	}
}

// An instance which lost the session of its repo lock goes on with a former
// listing while another one publishes the source for the next client.
func TestPgFormerHolderCannotChangeReboundSource(t *testing.T) {
	old, ctx := newSchemaTestStore(t)
	beta, gamma := clientBinding("beta", "clients/beta"), clientBinding("gamma", "clients/gamma")
	old.PinSources([]SourceBinding{beta})
	mustClaim(t, old, beta, true, false)
	next := NewPgvectorStore(old.pool)
	next.PinSources([]SourceBinding{gamma})
	mustClaim(t, next, gamma, true, false)

	const page, blob = "clients/gamma/a.md", "sha"
	hash := GenerationHash(blob, "run")
	published, staged := doc(page, hash, "quartz", 1), doc("clients/gamma/b.md", hash, "staged", 1)
	pending := makeHeading(1, 2, 1, "Quartz", "# Quartz", nil)
	cacheDocs(t, next, published)
	for _, step := range []func() error{
		func() error { return next.StageGitBatch(ctx, "kb", []Document{published}) },
		func() error {
			return next.PublishGitFile(ctx, "kb", GitGeneration{Path: page, Hash: hash, Chunks: 1, ParserVersion: 1, Headings: []HeadingRow{pending}})
		},
		func() error { return next.StageGitBatch(ctx, "kb", []Document{staged}) },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}

	heading := PendingHeading{HeadingKey: HeadingKey{Repo: "kb", Path: page, LineStart: 1}, HeadingPath: "# Quartz"}
	for name, write := range map[string]func() error{
		"insert":           func() error { return old.Insert(ctx, "kb", []Document{doc("x.md", hash, "x", 1)}) },
		"stage":            func() error { return old.StageGitBatch(ctx, "kb", []Document{doc("x.md", hash, "x", 1)}) },
		"discard stage":    func() error { return old.DiscardGitStage(ctx, "kb", "") },
		"delete":           func() error { return old.Delete(ctx, "kb", page) },
		"delete hash":      func() error { return old.DeleteGeneration(ctx, "kb", hash) },
		"delete others":    func() error { return old.DeleteExceptHash(ctx, "kb", "x") },
		"delete source":    func() error { return old.DeleteRepo(ctx, "kb") },
		"mark empty":       func() error { return old.MarkFileEmpty(ctx, "kb", page, blob) },
		"save headings":    func() error { return old.SaveHeadings(ctx, "kb", page, []HeadingRow{pending}) },
		"save no headings": func() error { return old.SaveHeadings(ctx, "kb", page, nil) },
		"source headings":  func() error { return old.DeleteHeadingsForRepo(ctx, "kb") },
		"other headings":   func() error { return old.DeleteHeadingsExceptPaths(ctx, "kb", nil) },
		"sync headings":    func() error { return old.SyncHeadings(ctx, "kb", page, blob, 1, nil) },
		"embed heading":    func() error { return old.UpdateHeadingEmbedding(ctx, heading, vec(1)) },
		"heading versions": func() error { _, err := old.HeadingVersions(ctx, "kb", 1, []string{}); return err },
		"atlas documents": func() error {
			return old.EnsureAtlasDocuments(ctx, "kb", "x", blob, map[string]string{page: "x"})
		},
	} {
		if err := write(); !errors.Is(err, ErrSourceRebound) {
			t.Errorf("%s by the former holder: %v", name, err)
		}
	}
	if rows, err := old.ClaimPendingHeadings(ctx, 10); err != nil || len(rows) != 0 {
		t.Errorf("former holder claimed headings %v, %v", rows, err)
	}
	for table, want := range map[string]int{"chunks": 1, "git_chunk_stage": 1, "document_headings": 1, "heading_file_versions": 1, "indexed_empty_files": 0, "atlas_documents": 0} {
		if n := countRows(t, next, table); n != want {
			t.Errorf("%s holds %d rows, want %d", table, n, want)
		}
	}

	// The holder itself still works, and nobody else gives its attempts back.
	if rows, err := next.ClaimPendingHeadings(ctx, 10); err != nil || len(rows) != 1 {
		t.Fatalf("holder claimed headings %v, %v", rows, err)
	}
	for _, step := range []struct {
		s    *PgvectorStore
		want int
	}{{old, 1}, {next, 0}} {
		if err := step.s.RefundHeadingAttempts(ctx, []HeadingKey{heading.HeadingKey}); err != nil {
			t.Fatal(err)
		}
		if n := countRows(t, next, "document_headings WHERE attempts = 1"); n != step.want {
			t.Errorf("%d headings keep the attempt, want %d", n, step.want)
		}
	}
	if err := next.UpdateHeadingEmbedding(ctx, heading, vec(1)); err != nil {
		t.Error(err)
	}
	if err := next.DiscardGitStage(ctx, "kb", ""); err != nil || countRows(t, next, "git_chunk_stage") != 0 {
		t.Errorf("holder did not discard its batches: %v", err)
	}
}

// A write which waits for a claim must see the new binding, not its snapshot.
func TestPgWriteWaitsForClaim(t *testing.T) {
	old, ctx := newSchemaTestStore(t)
	beta := clientBinding("beta", "clients/beta")
	old.PinSources([]SourceBinding{beta})
	mustClaim(t, old, beta, true, false)
	seedBound(t, old, "kb", "clients/beta/a.md")

	tx, err := old.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "UPDATE source_bindings SET workspace = 'gamma', client_root = 'clients/gamma'"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- old.Delete(ctx, "kb", "clients/beta/a.md") }()
	select {
	case err := <-done:
		t.Fatalf("the write did not wait: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrSourceRebound) || countRows(t, old, "chunks") != 1 {
		t.Errorf("write after the claim: %v", err)
	}
}

// Rows which no search returns do not make an instance ready.
func TestPgHiddenRowsAreNotSearchable(t *testing.T) {
	s, _ := newSchemaTestStore(t)
	requireSearchable(t, s, false)
	seedBound(t, s, "removed", "a.md")
	requireSearchable(t, s, true) // without Workspaces every row counts

	beta, gamma := clientBinding("beta", "clients/beta"), clientBinding("gamma", "clients/gamma")
	s.PinSources([]SourceBinding{beta})
	requireSearchable(t, s, false)
	mustClaim(t, s, beta, true, false)
	requireSearchable(t, s, false)
	seedBound(t, s, "kb", "clients/beta/a.md")
	requireSearchable(t, s, true)

	next := NewPgvectorStore(s.pool)
	next.PinSources([]SourceBinding{gamma})
	requireSearchable(t, next, false)
	mustClaim(t, next, gamma, true, true)
	requireSearchable(t, next, false)
	requireSearchable(t, s, false)
}
