package indexer

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	dto "github.com/prometheus/client_model/go"

	"github.com/vibak-mutant/vedasila/internal/metrics"
	"github.com/vibak-mutant/vedasila/internal/sourcetree"
)

// apiSource stands for the removed GitLab API source and leaves the same rows:
// it listed repository paths with their blob IDs and read one file at a time.
func apiSource(files map[string]string) sourceDefinition {
	return sourceDefinition{open: func(*Indexer) sourceAdapter {
		return fileSource{
			list: func(context.Context, RepoConfig) ([]sourcetree.Entry, error) {
				var entries []sourcetree.Entry
				for name, body := range files {
					entries = append(entries, sourcetree.Entry{Path: name, Name: filepath.Base(name), Type: "blob", ID: blobOf(body)})
				}
				return entries, nil
			},
			documentReader: func(_ context.Context, _ RepoConfig, name, _ string) (Document, error) {
				return Document{Content: []byte(files[name]), Revision: blobOf(files[name])}, nil
			},
		}
	}}
}

func cacheMisses(t *testing.T, repo string) float64 {
	t.Helper()
	var m dto.Metric
	if err := metrics.EmbeddingCacheMisses.WithLabelValues(repo).Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

// A source that changes from the GitLab API to Git under the same name, branch
// and path keeps its index: unchanged files are neither embedded nor published
// again. A symbolic link, which only the API source read, leaves the index.
func TestPgSwitchToGitKeepsIndex(t *testing.T) {
	for _, tc := range []struct {
		name, sourceType string
		link             bool
	}{
		{"git", "git", false},
		{"omitted type", "", false},
		{"symbolic link", "git", true},
	} {
		t.Run(tc.name, func(t *testing.T) { testSwitchToGit(t, tc.sourceType, tc.link) })
	}
}

func testSwitchToGit(t *testing.T, sourceType string, link bool) {
	ctx := t.Context()
	pg, count, exec := newPgIndexerFixture(t)
	g := newGitFixture(t)
	// The files of the configured selection: nested, empty, binary and code.
	files := map[string]string{
		gitDoc:                 "# Manual\n\n## Gauge\n\nSeven divisions.\n",
		"docs/nested/pack.md":  "# Packing\n\n## Sleeve\n\nAmber.\n",
		"docs/empty.md":        "",
		"docs/binary.md":       "\xff\xfe binary",
		"docs/tool.go":         "package tool\n\nfunc Calibrate() {}\n",
		"docs/nested/a b ü.md": "# Name with spaces\n\nText.\n",
	}
	for name, body := range files {
		g.write(name, body)
	}
	g.write("docs/hidden/secret.md", "# Hidden")
	g.write("outside.md", "# Outside")
	const linkPath, linkTarget = "docs/link.md", "nested/pack.md"
	if link {
		if err := os.Symlink(linkTarget, filepath.Join(g.work, linkPath)); err != nil {
			t.Fatal(err)
		}
		// The API source listed a link as a blob that holds its target.
		files[linkPath] = linkTarget
	}
	g.git("add", "-A")
	g.git("commit", "-qm", "first")

	r := g.repo()
	r.Extensions = []string{".md", ".go"}
	r.SourceType = sourceType
	former := r
	former.SourceType, former.URL = "former_api", ""

	emb := &fakeEmbedder{}
	start := func(repo RepoConfig) *Indexer {
		idx := New(nil, pg, []RepoConfig{repo})
		idx.embedder = emb
		return idx
	}
	// Index everything, including heading vectors, as the former source did.
	sync := func(idx *Indexer, repo RepoConfig) Result {
		t.Helper()
		res := idx.IndexRepo(ctx, repo, false)
		if res.Err != nil {
			t.Fatalf("index: %+v", res)
		}
		worker := NewHeadingWorker(pg, idx)
		for {
			n, err := worker.processBatch(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if n == 0 {
				return res
			}
		}
	}
	old := start(former)
	old.sources[former.SourceType] = apiSource(files)
	if res := sync(old, former); res.ProcessedFiles != len(files) || emb.calls.Load() == 0 {
		t.Fatalf("former source: %+v", res)
	}
	// Every table that keeps rows per file.
	linkRows := ""
	for _, table := range []string{"chunks", "document_headings", "heading_file_versions", "indexed_empty_files"} {
		linkRows += "(SELECT count(*) FROM " + table + " WHERE path = '" + linkPath + "') + "
	}
	linkRows = "SELECT " + linkRows + "0"
	if link && count(linkRows) == 0 {
		t.Fatal("the former source left no rows of the link")
	}
	// Row identities and physical versions show any write, even of equal data.
	// Only the rows of the link are expected to go.
	exec(`CREATE TABLE before_chunks AS SELECT id, xmin::text AS version FROM chunks WHERE path <> '` + linkPath + `';
		CREATE TABLE before_headings AS SELECT path, line_start, embedding::text, xmin::text AS version FROM document_headings WHERE path <> '` + linkPath + `';
		CREATE TABLE before_state AS SELECT fingerprint, last_change, documents FROM source_poll_state`)
	unchanged := `SELECT
		(SELECT count(*) FROM (SELECT id, xmin::text FROM chunks EXCEPT ALL SELECT * FROM before_chunks) a) +
		(SELECT count(*) FROM (SELECT * FROM before_chunks EXCEPT ALL SELECT id, xmin::text FROM chunks) b) +
		(SELECT count(*) FROM (SELECT path, line_start, embedding::text, xmin::text FROM document_headings EXCEPT ALL SELECT * FROM before_headings) c) +
		(SELECT count(*) FROM (SELECT * FROM before_headings EXCEPT ALL SELECT path, line_start, embedding::text, xmin::text FROM document_headings) d)`
	// The poll state describes the selection, so it changes when the link leaves.
	changedState := `SELECT count(*) FROM (SELECT fingerprint, last_change, documents FROM source_poll_state EXCEPT ALL SELECT * FROM before_state) e`
	if count("SELECT count(*) FROM before_chunks") == 0 || count("SELECT count(*) FROM before_headings WHERE embedding IS NOT NULL") == 0 ||
		count("SELECT count(*) FROM before_state") != 1 {
		t.Fatal("the former source left nothing to compare")
	}

	// A restarted server with no clone yet.
	t.Setenv("GIT_CACHE_DIR", t.TempDir())
	calls, misses := emb.calls.Load(), cacheMisses(t, r.Name)
	idx := start(r)
	res := sync(idx, r)
	if g.calls() == 0 {
		t.Fatal("the source was not read through Git")
	}
	if n := emb.calls.Load() - calls; n != 0 || cacheMisses(t, r.Name) != misses || res.ProcessedFiles != 0 {
		t.Fatalf("switch made %d embedder calls, %v cache misses: %+v", n, cacheMisses(t, r.Name)-misses, res)
	}
	if n := count(unchanged); n != 0 {
		t.Fatalf("switch rewrote %d rows", n)
	}
	if n := count(linkRows); n != 0 {
		t.Fatalf("switch left %d rows of the link", n)
	}
	if link {
		if n := count("SELECT documents FROM source_poll_state"); n != len(files)-1 {
			t.Fatalf("documents = %d, want %d", n, len(files)-1)
		}
	} else if n := count(changedState); n != 0 {
		t.Fatalf("switch changed the poll state")
	}
	mustRead(t, idx, blobOf(files[gitDoc]), files[gitDoc])

	// The same check does notice work: one changed file is embedded.
	g.commit("docs/nested/pack.md", "# Packing\n\n## Sleeve\n\nCobalt.\n")
	if res = sync(idx, r); res.ProcessedFiles != 1 || emb.calls.Load() == calls || count(unchanged) == 0 {
		t.Fatalf("changed file: %+v", res)
	}
	if _, err := os.Stat(r.gitDirectory()); err != nil {
		t.Fatal(err)
	}
}
