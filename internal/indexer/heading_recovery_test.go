package indexer

import (
	"fmt"
	"strings"
	"testing"
)

func TestPgHeadingAtomicRemovalAndLegacyOrphans(t *testing.T) {
	pg, count, exec := newPgIndexerFixture(t)
	ctx := t.Context()
	tree := newFakeTree(map[string]fakeFile{"remove.md": gitTestFile("# Gone\nbody"), "keep.md": gitTestFile("# Keep\nbody")})
	idx := newTestIndexer(pg, tree, &fakeEmbedder{}, testRepo)
	run := func() Result { return idx.IndexRepo(ctx, testRepo, false) }
	if r := run(); r.Err != nil {
		t.Fatal(r.Err)
	}
	delete(tree.files, "remove.md")
	exec(`CREATE FUNCTION reject_remove() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'CANARY'; END $$;
		CREATE TRIGGER reject_remove BEFORE DELETE ON document_headings
			FOR EACH ROW WHEN (OLD.path='remove.md') EXECUTE FUNCTION reject_remove()`)
	if r := run(); r.Err == nil || strings.Contains(r.Message, "CANARY") ||
		count("SELECT count(*) FROM chunks WHERE path='remove.md'") != 1 ||
		count("SELECT count(*) FROM heading_file_versions") != 2 ||
		count("SELECT count(*) FROM document_headings") != 2 {
		t.Fatalf("failed delete split the publication: %+v", r)
	}
	// An older pod crashed between removing chunks and headings. Another
	// pre-versioning path has no marker at all. Neither is in tracking.
	exec(`DROP TRIGGER reject_remove ON document_headings;
		DELETE FROM chunks WHERE path='remove.md';
		INSERT INTO document_headings (repo,path,line_start,line_end,level,title,heading_path) VALUES
		('r','ghost.md',0,1,1,'Ghost','# Ghost'),('other','remove.md',0,1,1,'Other','# Other')`)
	if r := run(); r.Err != nil || count("SELECT count(*) FROM heading_file_versions") != 1 ||
		count("SELECT count(*) FROM document_headings WHERE repo='r' AND path!='keep.md'") != 0 ||
		count("SELECT count(*) FROM document_headings WHERE repo='other'") != 1 {
		t.Fatalf("ordinary poll left orphans or removed unrelated headings: %+v", r)
	}
	// A missing tracking row alone cannot authorize removing the last
	// available heading when the tree still lists that source.
	exec("DELETE FROM chunks WHERE path='keep.md'")
	tree.set("keep.md", gitTestFile("# Keep\nbody").sha, "partial")
	if r := run(); r.Err == nil || count("SELECT count(*) FROM document_headings WHERE path='keep.md'") != 1 {
		t.Fatalf("failed fetch removed a live path: %+v", r)
	}
}

func TestPgHeadingInvalidUTF8AndUpperCase(t *testing.T) {
	pg, count, exec := newPgIndexerFixture(t)
	ctx := t.Context()
	bad, upper := gitTestFile("# bad\n\xff"), gitTestFile("# Heading\nbody")
	tree := newFakeTree(map[string]fakeFile{"bad.md": bad, "README.MD": upper})
	idx := newTestIndexer(pg, tree, &fakeEmbedder{}, testRepo)
	run := func() Result { return idx.IndexRepo(ctx, testRepo, false) }
	exec(fmt.Sprintf(`INSERT INTO indexed_empty_files (repo,path,blob_sha) VALUES ('r','bad.md','%s');
		INSERT INTO chunks(repo,path,filename,hash,text,embedding)
		VALUES ('r','README.MD','README.MD','%s@old','body','[1,0,0,0]');
		INSERT INTO document_headings(repo,path,line_start,line_end,level,title,heading_path)
		VALUES ('r','bad.md',0,1,1,'Stale','# Stale')`, bad.sha, upper.sha))
	if r := run(); r.Err != nil ||
		count("SELECT count(*) FROM heading_file_versions WHERE path='bad.md' AND heading_count=0") != 1 ||
		count("SELECT count(*) FROM document_headings WHERE path='bad.md'") != 0 ||
		count("SELECT count(*) FROM document_headings WHERE path='README.MD' AND title='Heading'") != 1 {
		t.Fatalf("legacy empty file or uppercase extension: %+v", r)
	}
	if r := run(); r.Err != nil || tree.fetchCalls.Load() != 2 {
		t.Fatalf("completed files refetched: %+v", r)
	}
	next := gitTestFile("# Next\nnew")
	tree.set("README.MD", next.sha, "# Not the same file")
	if r := run(); r.Err == nil || trackingOf(t, pg, "r")["README.MD"] != upper.sha {
		t.Fatalf("upper-case extension bypassed SHA check: %+v", r)
	}
	tree.set("README.MD", next.sha, next.content)
	if r := run(); r.Err != nil || count("SELECT count(*) FROM document_headings WHERE title='Next'") != 1 {
		t.Fatalf("full uppercase document was not published: %+v", r)
	}
	// Invalid bytes alone cannot authorize discarding headings on a path
	// whose published source still has chunks, even when the SHA matches.
	tree.set("README.MD", bad.sha, bad.content)
	exec(fmt.Sprintf("UPDATE chunks SET hash='%s@old' WHERE path='README.MD'", bad.sha))
	delete(tree.files, "bad.md")
	if r := run(); r.Err == nil || !strings.Contains(r.Message, "Removed 1") ||
		!strings.Contains(r.Message, "heading refresh deferred") ||
		count("SELECT count(*) FROM document_headings WHERE title='Next'") != 1 {
		t.Fatalf("unexpected deletion or lost diagnostic: %+v", r)
	}
}
