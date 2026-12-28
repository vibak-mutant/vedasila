package indexer

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/sourcetree"
	"github.com/vibak-mutant/vedasila/internal/store"
	"github.com/vibak-mutant/vedasila/migrations"
)

func gitTestFile(content string) fakeFile {
	return fakeFile{
		sha:     fmt.Sprintf("%x", sha1.Sum([]byte(fmt.Sprintf("blob %d\x00%s", len(content), content)))),
		content: content,
	}
}

func TestHeadingSourceIdentity(t *testing.T) {
	if !matchesGitBlob(nil, "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391") ||
		!matchesGitBlob(nil, "473a0f4c3be8a93681a267e3b1e9a7dcda1185436fe141f7749120a303721813") ||
		matchesGitBlob([]byte("partial"), gitTestFile("partial content").sha) ||
		matchesGitBlob(nil, "") {
		t.Fatal("incorrect Git blob identity check")
	}
}

func TestPgHeadingUpgradeAndRollback(t *testing.T) {
	pg, count, exec := newPgIndexerFixture(t)
	ctx := t.Context()
	emb := &fakeEmbedder{}
	emb.fail.Store(true)
	doc := gitTestFile("# A\nintro\n##B\nchild\n## Next\ntail")
	plain := gitTestFile("no headings")
	empty := gitTestFile("")
	tree := newFakeTree(map[string]fakeFile{"a.md": doc, "plain.md": plain, "empty.md": empty})
	run := func() Result {
		// Each poll starts with a fresh Indexer, as on restart.
		return newTestIndexer(pg, tree, emb, testRepo).IndexRepo(ctx, testRepo, false)
	}

	// Simulate a populated pre-upgrade database, including pending claims,
	// an incorrect path, a stale row, no headings, and an empty-file marker.
	exec(fmt.Sprintf(`INSERT INTO chunks (repo,path,filename,hash,text,embedding) VALUES
		('r','a.md','a.md','%s@old','body','[1,0,0,0]'),
		('r','plain.md','plain.md','%s@old','plain','[1,0,0,0]');
		INSERT INTO indexed_empty_files (repo,path,blob_sha) VALUES ('r','empty.md','%s');
		INSERT INTO document_headings (repo,path,line_start,line_end,level,title,heading_path,embedding,attempts) VALUES
		('r','a.md',0,4,1,'A','# A','[1,0,0,0]',0),
		('r','a.md',2,4,2,'old','## old','[0,1,0,0]',4),
		('r','a.md',3,4,2,'stale','## stale',NULL,0),
		('r','a.md',4,6,2,'Next','# A / ## Next',NULL,3);
		UPDATE document_headings SET claimed_until=now()+interval '5 minutes' WHERE line_start=4;
		CREATE TABLE original_chunks AS TABLE chunks;
		CREATE TABLE original_empty AS TABLE indexed_empty_files;
		CREATE FUNCTION reject_change() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'CANARY'; END $$;
		CREATE TRIGGER protect_chunks BEFORE INSERT OR UPDATE OR DELETE ON chunks FOR EACH ROW EXECUTE FUNCTION reject_change();
		CREATE TRIGGER protect_cache BEFORE INSERT OR UPDATE OR DELETE ON chunk_embeddings FOR EACH ROW EXECUTE FUNCTION reject_change();
		CREATE TRIGGER reject_marker BEFORE INSERT ON heading_file_versions
			FOR EACH ROW WHEN (NEW.path='a.md') EXECUTE FUNCTION reject_change()`, doc.sha, plain.sha, empty.sha))
	before, err := pg.GetTracking(ctx, testRepo.Name)
	if err != nil || len(before) != 3 {
		t.Fatalf("tracking fixture: %v", err)
	}
	if r := run(); r.Err == nil || strings.Contains(r.Message, "CANARY") ||
		count("SELECT count(*) FROM document_headings WHERE title IN ('old','stale')") != 2 ||
		count("SELECT count(*) FROM heading_file_versions") != 2 {
		t.Fatalf("marker failure did not roll back just the affected file: %+v", r)
	}
	exec("DROP TRIGGER reject_marker ON heading_file_versions")
	fetches := tree.fetchCalls.Load()
	if r := run(); r.Err != nil || r.TotalChunks != 0 || tree.fetchCalls.Load() != fetches+1 {
		t.Fatalf("partial restart: %+v", r)
	}
	check := func() {
		t.Helper()
		after, err := pg.GetTracking(ctx, testRepo.Name)
		if err != nil || !maps.Equal(before, after) || emb.calls.Load() != 0 ||
			count("SELECT count(*) FROM (TABLE original_chunks EXCEPT ALL TABLE chunks) d") != 0 ||
			count("SELECT count(*) FROM (TABLE original_empty EXCEPT ALL TABLE indexed_empty_files) d") != 0 ||
			count("SELECT count(*) FROM document_headings") != 3 ||
			count("SELECT count(*) FROM document_headings WHERE line_start=0 AND line_end=6 AND embedding='[1,0,0,0]'") != 1 ||
			count("SELECT count(*) FROM document_headings WHERE line_start=2 AND line_end=4 AND heading_path='# A / ## B' AND embedding IS NULL AND attempts=0") != 1 ||
			count("SELECT count(*) FROM document_headings WHERE line_start=4 AND claimed_until IS NOT NULL AND attempts=3") != 1 {
			t.Fatal("incorrect document, vector, claim or heading after migration")
		}
	}
	check()
	fetches = tree.fetchCalls.Load()
	if r := run(); r.Err != nil || tree.fetchCalls.Load() != fetches {
		t.Fatalf("identical versions fetched again: %+v", r)
	}

	// Old releases read document_headings and ignore the additive table.
	// Simulate an older installation with no version markers.
	exec("DROP TRIGGER invalidate_heading_version ON document_headings; DROP FUNCTION invalidate_heading_version(); DROP TABLE heading_file_versions, vedasila_schema_migrations")
	check()
	sql, err := migrations.InitialUp(pgTestDim)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		exec(sql)
		check()
	}
	if r := run(); r.Err != nil || tree.fetchCalls.Load() != fetches+3 {
		t.Fatalf("upgrade after downgrade: %+v", r)
	}
	check()
}

type cancelHeadingFetch struct {
	*fakeTree
	cancel context.CancelFunc
}

func (f cancelHeadingFetch) read(ctx context.Context, _ RepoConfig, _, _ string) (Document, error) {
	f.cancel()
	return Document{}, ctx.Err()
}
func TestPgHeadingRefreshSourceRace(t *testing.T) {
	pg, count, exec := newPgIndexerFixture(t)
	ctx := t.Context()
	old := gitTestFile("# A\n##B\nbody")
	tree := newFakeTree(map[string]fakeFile{"a.md": old})
	idx := newTestIndexer(pg, tree, &fakeEmbedder{}, testRepo)
	if r := idx.IndexRepo(ctx, testRepo, false); r.Err != nil {
		t.Fatal(r.Err)
	}
	// Publish a deliberately old structure. The structural trigger drops
	// the current marker, so finish the fixture like an older publisher.
	exec(fmt.Sprintf(`UPDATE document_headings SET title='previous';
		INSERT INTO heading_file_versions (repo,path,blob_sha,parser_version,heading_count)
		VALUES ('r','a.md','%s',0,2)`, old.sha))
	// Hold the real PG lock from a peer, then race a newer branch read
	// against the tree. Neither call may certify the previous snapshot.
	release, acquired, err := pg.TryLockRepo(ctx, testRepo.Name)
	if err != nil || !acquired {
		t.Fatalf("lock: %v", err)
	}
	r := idx.IndexRepo(ctx, testRepo, false)
	release()
	if !r.Locked {
		t.Fatal("peer did not block upgrade")
	}
	tree.set("a.md", old.sha, "# newer")
	if r := idx.IndexRepo(ctx, testRepo, false); r.Err == nil ||
		count("SELECT count(*) FROM document_headings WHERE title='previous'") != 2 ||
		count("SELECT count(*) FROM heading_file_versions WHERE parser_version=0") != 1 {
		t.Fatalf("mixed tree and blob accepted: %+v", r)
	}
	tree.set("a.md", old.sha, old.content)
	short, cancel := context.WithCancel(ctx)
	defer cancel()
	interrupted := newTestIndexer(pg, cancelHeadingFetch{tree, cancel}, &fakeEmbedder{}, testRepo)
	if r := interrupted.IndexRepo(short, testRepo, false); !errors.Is(r.Err, context.Canceled) {
		t.Fatalf("cancelled refresh: %+v", r)
	}
	newer := gitTestFile("# Edited\nbody")
	tree.set("a.md", newer.sha, newer.content)
	if r := idx.IndexRepo(ctx, testRepo, false); r.Err != nil {
		t.Fatal(r.Err)
	}
	if err := pg.SyncHeadings(ctx, testRepo.Name, "a.md", old.sha, HeadingParserVersion, nil); err == nil ||
		count("SELECT count(*) FROM document_headings WHERE title='Edited'") != 1 {
		t.Fatal("stale refresh overwrote a new generation")
	}
	// A previous release can overwrite a file with the same number of
	// headings. Its unversioned write must be detected on the next poll.
	if err := pg.SaveHeadings(ctx, "r", "a.md", []store.HeadingRow{{LineEnd: 2, Level: 1, Title: "legacy", HeadingPath: "# legacy"}}); err != nil {
		t.Fatal(err)
	}
	if r := idx.IndexRepo(ctx, testRepo, false); r.Err != nil || count("SELECT count(*) FROM document_headings WHERE title='Edited'") != 1 {
		t.Fatal("old binary's same-count replacement escaped detection")
	}
	delete(tree.files, "a.md")
	if r := idx.IndexRepo(ctx, testRepo, false); r.Err != nil || count("SELECT count(*) FROM heading_file_versions") != 0 ||
		count("SELECT count(*) FROM document_headings") != 0 || count("SELECT count(*) FROM chunks") != 0 {
		t.Fatal("deleted document left behind")
	}
	if err := pg.SyncHeadings(ctx, "r", "a.md", newer.sha, HeadingParserVersion, nil); err == nil {
		t.Fatal("deleted source resurrected")
	}
}

func TestPgHeadingTruncatedBlobKeepsPublishedDocument(t *testing.T) {
	pg, count, _ := newPgIndexerFixture(t)
	ctx := t.Context()
	old := gitTestFile("# Published\nbody")
	tree := newFakeTree(map[string]fakeFile{"a.md": old})
	idx := newTestIndexer(pg, tree, &fakeEmbedder{}, testRepo)
	if r := idx.IndexRepo(ctx, testRepo, false); r.Err != nil {
		t.Fatal(r.Err)
	}
	partial := strings.Repeat("x", sourcetree.MaxFileSize)
	oversized := gitTestFile(partial + "tail")
	tree.set("a.md", oversized.sha, partial)
	other := gitTestFile("# Neighbor\ntext")
	tree.set("b.md", other.sha, other.content)
	code := gitTestFile("package example")
	tree.set("code.go", code.sha, code.content)
	if r := idx.IndexRepo(ctx, testRepo, false); r.Err == nil || r.ProcessedFiles != 2 {
		t.Fatalf("expected one deferred file and two successful neighbors: %+v", r)
	}
	want := map[string]string{"a.md": old.sha, "b.md": other.sha, "code.go": code.sha}
	if !maps.Equal(trackingOf(t, pg, "r"), want) ||
		count("SELECT count(*) FROM heading_file_versions") != 2 ||
		count("SELECT count(*) FROM document_headings WHERE title IN ('Published','Neighbor')") != 2 {
		t.Fatal("truncation damaged published content or blocked its neighbor")
	}
	full := gitTestFile("# Recovered\ncomplete")
	tree.set("a.md", full.sha, full.content)
	want["a.md"] = full.sha
	if r := idx.IndexRepo(ctx, testRepo, false); r.Err != nil || r.ProcessedFiles != 1 ||
		!maps.Equal(trackingOf(t, pg, "r"), want) ||
		count("SELECT count(*) FROM document_headings WHERE title IN ('Recovered','Neighbor')") != 2 {
		t.Fatalf("did not recover on the next complete response: %+v", r)
	}
}
