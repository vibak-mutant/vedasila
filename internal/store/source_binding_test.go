package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/vibak-mutant/vedasila/internal/testdb"
	"github.com/vibak-mutant/vedasila/migrations"
)

func clientBinding(workspace, root string) SourceBinding {
	return SourceBinding{Repo: "kb", Workspace: workspace, Kind: "git", Branch: "main", ClientRoot: root, RemoteURL: "git.example.org/clients"}
}

func seedBound(t *testing.T, s *PgvectorStore, repo, path string) {
	t.Helper()
	d := doc(path, GenerationHash("sha", "run"), "quartz "+path, 1)
	cacheDocs(t, s, d)
	mustInsert(t, s, repo, d)
	if err := s.SaveHeadings(t.Context(), repo, path, []HeadingRow{makeHeading(1, 2, 1, "Quartz", "# Quartz", vec(1))}); err != nil {
		t.Fatal(err)
	}
}

func mustClaim(t *testing.T, s *PgvectorStore, b SourceBinding, takeover, wantReset bool) {
	t.Helper()
	if reset, err := s.ClaimSource(t.Context(), b, takeover, time.Hour); err != nil || reset != wantReset {
		t.Fatalf("claim %+v: reset %v, want %v, %v", b, reset, wantReset, err)
	}
}

// visible counts what each way of reading the index shows of the source kb.
func visible(t *testing.T, s *PgvectorStore, ctx context.Context) map[string]int {
	t.Helper()
	seen := make(map[string]int)
	count := func(name string, n int, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		seen[name] = n
	}
	for name, filter := range map[string]SearchFilter{"any": {}, "scoped": {Scope: ScopeAll, Repos: []string{"kb"}}} {
		rows, err := s.Search(ctx, vec(1), 10, filter, "quartz")
		count("search "+name, len(rows), err)
		rows, err = s.SearchFullText(ctx, "quartz", 10, filter)
		count("full text "+name, len(rows), err)
		rows, err = s.RegexScan(ctx, "quartz", filter, 10)
		count("regex "+name, len(rows), err)
		headings, _, err := s.SearchHeadings(ctx, "quartz", vec(1), filter, 10)
		count("headings "+name, len(headings), err)
		headings, _, err = s.SearchHeadings(ctx, "quartz", nil, filter, 10)
		count("headings by text "+name, len(headings), err)
	}
	for _, repo := range []string{"", "kb"} {
		paths, err := s.ListPaths(ctx, repo)
		count("paths of "+repo, len(paths), err)
	}
	rows, err := s.ListHeadingsByPrefix(ctx, "kb", "", 0)
	count("contents", len(rows), err)
	rows, err = s.ListHeadingsByPrefix(ctx, "kb", "clients/", 0)
	count("contents by prefix", len(rows), err)
	rows, err = s.ListHeadingsForFile(ctx, "kb", "clients/beta/a.md", 0)
	count("contents of a file", len(rows), err)
	row, err := s.GetHeadingByPath(ctx, "kb", "clients/beta/a.md", "# Quartz")
	n := 0
	if row != nil {
		n = 1
	}
	count("heading", n, err)
	return seen
}

func requireVisible(t *testing.T, s *PgvectorStore, ctx context.Context, want int) {
	t.Helper()
	for name, n := range visible(t, s, ctx) {
		if n != want {
			t.Errorf("%s shows %d rows, want %d", name, n, want)
		}
	}
}

// The name of a source goes to another client. Its former index is never shown,
// neither before the first pass nor to an instance which was not restarted.
func TestPgReusedSourceNameShowsNoFormerIndex(t *testing.T) {
	old, ctx := newSchemaTestStore(t)
	beta, gamma := clientBinding("beta", "clients/beta"), clientBinding("gamma", "clients/gamma")
	old.PinSources([]SourceBinding{beta})
	mustClaim(t, old, beta, true, false)
	seedBound(t, old, "kb", "clients/beta/a.md")
	requireVisible(t, old, ctx, 1)
	if _, err := old.pool.Exec(ctx, "INSERT INTO source_poll_state VALUES ('kb', 'x', now(), NULL, 1)"); err != nil {
		t.Fatal(err)
	}

	next := NewPgvectorStore(old.pool)
	next.PinSources([]SourceBinding{gamma})
	requireVisible(t, next, ctx, 0) // not claimed yet
	mustClaim(t, next, gamma, true, true)
	for _, table := range []string{"chunks", "document_headings", "heading_file_versions", "source_poll_state"} {
		if n := countRows(t, next, table); n != 0 {
			t.Errorf("%s keeps %d rows", table, n)
		}
	}
	if countRows(t, next, "chunk_embeddings") != 1 {
		t.Error("the embedding cache did not survive")
	}

	seedBound(t, next, "kb", "clients/beta/a.md")
	requireVisible(t, next, ctx, 1)
	requireVisible(t, old, ctx, 0)
	// The former holder can neither publish nor take the source back while the
	// new one lives, and may do so when its lease is over.
	hash := GenerationHash("sha2", "run")
	if err := old.PublishGitFile(ctx, "kb", GitGeneration{Path: "clients/beta/b.md", Hash: hash}); !errors.Is(err, ErrSourceRebound) {
		t.Errorf("former holder published: %v", err)
	}
	if err := old.ReplaceAtlas(ctx, "kb", []Document{doc("x.md", hash, "x", 1)}, nil); !errors.Is(err, ErrSourceRebound) {
		t.Errorf("former holder published a snapshot: %v", err)
	}
	if err := next.PublishGitFile(ctx, "kb", GitGeneration{Path: "clients/gamma/b.md", Hash: hash}); err != nil {
		t.Errorf("holder: %v", err)
	}
	if _, err := old.ClaimSource(ctx, beta, false, time.Hour); !errors.Is(err, ErrSourceRebound) {
		t.Errorf("former holder claimed: %v", err)
	}
	if _, err := next.pool.Exec(ctx, "UPDATE source_bindings SET lease_until = now() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	mustClaim(t, old, beta, false, true)
}

// Workspaces are switched on for data which was indexed without them. The index
// stays, except for what lies outside the new directory of the client.
func TestPgClaimKeepsTheSameData(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	legacy := clientBinding("", "")
	if err := s.ConfirmSource(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	seedBound(t, s, "kb", "clients/beta/a.md")
	seedBound(t, s, "kb", "clients/beta-2/a.md")
	// Without Workspaces nothing is hidden.
	if paths, err := s.ListPaths(ctx, "kb"); err != nil || len(paths) != 2 {
		t.Fatalf("%v %v", paths, err)
	}
	beta := clientBinding("beta", "clients/beta")
	s.PinSources([]SourceBinding{beta})
	requireVisible(t, s, ctx, 0)
	mustClaim(t, s, beta, true, false)
	requireVisible(t, s, ctx, 1)
	if countRows(t, s, "chunks") != 1 || countRows(t, s, "document_headings") != 1 {
		t.Error("rows outside the client stayed")
	}

	// A stable ID joins the address and then survives another address.
	beta.RemoteID = "clients"
	s.PinSources([]SourceBinding{beta})
	requireVisible(t, s, ctx, 1)
	mustClaim(t, s, beta, false, false)
	beta.RemoteURL = "moved.example.org/clients"
	s.PinSources([]SourceBinding{beta})
	requireVisible(t, s, ctx, 1)
	mustClaim(t, s, beta, false, false)

	// Another branch or repository is other data.
	for _, change := range []func(*SourceBinding){
		func(b *SourceBinding) { b.Branch = "next" }, func(b *SourceBinding) { b.RemoteID = "other" }, func(b *SourceBinding) { b.Kind = "atlas_api" },
	} {
		change(&beta)
		s.PinSources([]SourceBinding{beta})
		requireVisible(t, s, ctx, 0)
		mustClaim(t, s, beta, true, true)
		seedBound(t, s, "kb", "clients/beta/a.md")
		requireVisible(t, s, ctx, 1)
	}
}

// A pass without Workspaces over other data takes the proof away before it
// changes the index, so that a later claim does not trust a half-replaced one.
func TestPgForgetSourceDropsOtherData(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	legacy := clientBinding("", "")
	for _, step := range []func() error{
		func() error { return s.ConfirmSource(ctx, legacy) },
		func() error { return s.ForgetSource(ctx, legacy) },
	} {
		if err := step(); err != nil || countRows(t, s, "source_bindings") != 1 {
			t.Fatalf("the binding of the same data is gone: %v", err)
		}
	}
	other := legacy
	other.RemoteURL = "git.example.org/other"
	if err := s.ForgetSource(ctx, other); err != nil || countRows(t, s, "source_bindings") != 0 {
		t.Fatalf("the binding of other data stayed: %v", err)
	}
}

// An index of unknown origin is not trusted, also when it was written by an
// earlier release which keeps no bindings.
func TestPgClaimRemovesUnknownIndex(t *testing.T) {
	s, _ := newSchemaTestStore(t)
	seedBound(t, s, "kb", "clients/beta/a.md")
	seedBound(t, s, "other", "a.md")
	mustClaim(t, s, clientBinding("beta", "clients/beta"), true, true)
	if countRows(t, s, "chunks") != 1 {
		t.Error("another source was touched, or this one kept")
	}
}

func TestPgSourceBindingsMigration(t *testing.T) {
	pool := testdb.NewPool(t)
	ctx := t.Context()
	if err := RunMigrations(ctx, pool, testVectorDim); err != nil {
		t.Fatal(err)
	}
	// A database of an earlier release has version 1 and no such table.
	if _, err := pool.Exec(ctx, migrations.SourceBindingsDown); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := RunMigrations(ctx, pool, testVectorDim); err != nil {
			t.Fatal(err)
		}
	}
	var version int
	if err := pool.QueryRow(ctx, "SELECT max(version) FROM vedasila_schema_migrations").Scan(&version); err != nil || version != 1 {
		t.Fatalf("version %d, %v: earlier releases would not start", version, err)
	}
	if countRows(t, NewPgvectorStore(pool), "source_bindings") != 0 {
		t.Fatal("unexpected bindings")
	}
}
