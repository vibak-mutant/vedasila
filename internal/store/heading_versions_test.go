package store

import (
	"testing"
	"time"
)

func TestPgCurrentTOCRequiresCompletePublication(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	mustInsert(t, s, "r", doc("a.md", "sha@gen", "body", 1))
	old := []HeadingRow{
		makeHeading(0, 6, 1, "A", "# A", nil),
		makeHeading(1, 3, 2, "Plan", "# A / ## Plan", nil),
		makeHeading(3, 6, 2, "Plan", "# A / ## Plan [2]", nil),
	}
	current := []HeadingRow{old[0], makeHeading(3, 6, 2, "Plan", "# A / ## Plan", nil)}
	check := func(version, depth, count, start int) {
		t.Helper()
		rows, err := s.ListCurrentHeadingsForFile(ctx, "r", "a.md", depth, version)
		if err != nil || len(rows) != count || count > 0 && rows[count-1].LineStart != start {
			t.Fatalf("version %d depth %d: got %+v, %v", version, depth, rows, err)
		}
	}
	exec := func(sql string) {
		t.Helper()
		if _, err := s.pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SaveHeadings(ctx, "r", "a.md", old); err != nil {
		t.Fatal(err)
	}
	check(1, 2, 0, 0) // no marker
	check(0, 2, 0, 0)
	for _, version := range []int{0, 1, 0, 1} {
		headings := current
		if version == 0 {
			headings = old
		}
		if err := s.SyncHeadings(ctx, "r", "a.md", "sha", version, headings); err != nil {
			t.Fatal(err)
		}
		check(version, 2, len(headings), 3)
		check(version, 1, 1, 0)
		check(1-version, 2, 0, 0)
	}
	exec("UPDATE heading_file_versions SET heading_count=1")
	check(1, 1, 0, 0) // full count is checked even for a shallow request
	exec("UPDATE heading_file_versions SET heading_count=2; UPDATE chunks SET hash='new@gen'")
	check(1, 2, 0, 0)
	exec("UPDATE chunks SET hash='sha@gen'; INSERT INTO indexed_empty_files(repo,path,blob_sha) VALUES ('r','a.md','sha')")
	check(1, 2, 0, 0)
	exec("DELETE FROM indexed_empty_files")
	check(1, 2, 2, 3)
	mustInsert(t, s, "r", doc("a.md", "sha@other", "other", 2))
	check(1, 2, 0, 0)
	exec("DELETE FROM chunks")
	check(1, 2, 0, 0)
	exec("DROP TABLE heading_file_versions")
	if rows, err := s.ListHeadingsForFile(ctx, "r", "a.md", 2); err != nil || len(rows) != 2 {
		t.Fatalf("unversioned source lookup changed: %v, %v", rows, err)
	}
}

// Emulate a previous release whose one-shot backfill did not take the
// repo lock. Its transaction starts first, but its DELETE + INSERT are
// executed after publication. Both versions contain exactly one heading.
func TestPgLateLegacyHeadingCommit(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	mustInsert(t, s, "r", doc("a.md", "sha@gen", "body", 1))
	old, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Rollback(ctx)
	var started time.Time
	if err := old.QueryRow(ctx, "SELECT now()").Scan(&started); err != nil {
		t.Fatal(err)
	}
	current := []HeadingRow{makeHeading(0, 3, 1, "A", "# A", nil)}
	if err := s.SyncHeadings(ctx, "r", "a.md", "sha", 1, current); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		versions, err := s.HeadingVersions(ctx, "r", 1, []string{"a.md"})
		if err != nil || versions["a.md"] != want {
			t.Fatalf("versions = %v, err = %v, want %q", versions, err, want)
		}
	}
	check("sha")
	if _, err := old.Exec(ctx, `
		DELETE FROM document_headings WHERE repo='r' AND path='a.md';
		INSERT INTO document_headings (repo,path,line_start,line_end,level,title,heading_path)
		VALUES ('r','a.md',0,2,1,'stale','# stale')`); err != nil {
		t.Fatal(err)
	}
	if err := old.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	check("")
	if rows, err := s.ListCurrentHeadingsForFile(ctx, "r", "a.md", 6, 1); err != nil || len(rows) != 0 {
		t.Fatalf("late legacy commit exposed stale TOC: %+v, %v", rows, err)
	}
	if err := s.SyncHeadings(ctx, "r", "a.md", "sha", 1, current); err != nil {
		t.Fatal(err)
	}
	// The worker changes claims and vectors, never the structure.
	pending, err := s.ClaimPendingHeadings(ctx, 1)
	if err != nil || len(pending) != 1 {
		t.Fatalf("claim: %v", err)
	}
	if err := s.UpdateHeadingEmbedding(ctx, pending[0], vec(1)); err != nil {
		t.Fatal(err)
	}
	check("sha")
	if _, err := s.pool.Exec(ctx, "UPDATE document_headings SET line_end=4 WHERE repo='r'"); err != nil {
		t.Fatal(err)
	}
	check("")
}
