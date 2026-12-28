package indexer

import (
	"bufio"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vibak-mutant/vedasila/internal/store"
)

func TestBrowseListsWhatReadingAllows(t *testing.T) {
	g := newGitFixture(t)
	repo := RepoConfig{Name: "docs", URL: "ssh://git@fixture.example/repo", Branch: "main", Path: "docs",
		Extensions: []string{".md"}, Exclude: []string{"docs/private"}}
	long := "# Long\n\n" + strings.Repeat("a", 100_000)
	g.write("docs/index.md", "# Index\n")
	g.write("docs/long.md", long)
	g.write("docs/copy.md", "# Index\n")
	g.write("docs/private/secret.md", "# Secret\n")
	g.write("docs/notes.txt", "notes\n")
	g.write("outside.md", "# Outside\n")
	for name, target := range map[string]string{"docs/link.md": "../outside.md", "docs/linked": "private"} {
		if err := os.Symlink(target, filepath.Join(g.work, name)); err != nil {
			t.Fatal(err)
		}
	}
	g.git("add", "-A")
	g.git("commit", "-qm", "files")
	// A submodule is an entry which names a commit.
	g.git("update-index", "--add", "--cacheinfo", "160000,"+g.git("rev-parse", "HEAD")+",docs/module.md")
	g.git("commit", "-qm", "submodule")

	idx := newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, repo)
	// The first listing creates the clone, as on a replica which just started.
	files, err := idx.BrowseFiles(t.Context(), "docs")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range files {
		names = append(names, f.Path)
	}
	if want := []string{"docs/copy.md", "docs/index.md", "docs/long.md"}; !slices.Equal(names, want) {
		t.Fatalf("listed %v, want %v", names, want)
	}
	for _, name := range []string{"docs/private/secret.md", "docs/link.md", "docs/linked/secret.md", "docs/module.md", "outside.md", "docs/notes.txt"} {
		if doc, err := idx.ReadDocument(t.Context(), "docs", name, ""); err == nil {
			t.Errorf("%s was read: %q", name, doc.Content)
		}
	}

	calls := g.calls()
	heads, err := idx.FileHeads(t.Context(), "docs", append(files, File{Path: "gone.md", ID: strings.Repeat("0", 40)}), 16)
	if err != nil {
		t.Fatal(err)
	}
	if len(heads) != 2 || string(heads[blobOf("# Index\n")]) != "# Index\n" || string(heads[blobOf(long)]) != long[:16] {
		t.Errorf("heads: %q", heads)
	}
	if _, err := idx.BrowseFiles(t.Context(), "docs"); err != nil || g.calls() != calls {
		t.Errorf("listing an existing clone transferred: %v", err)
	}
	if _, err := idx.BrowseFiles(t.Context(), "unknown"); err == nil {
		t.Error("unknown repository listed")
	}
}

func TestFirstPassPending(t *testing.T) {
	g := newGitFixture(t)
	repo := RepoConfig{Name: "docs", URL: "ssh://git@fixture.example/repo", Branch: "main"}
	g.commit("a.md", "# A\n")
	st := store.NewMemoryStore()
	idx := newTestIndexer(st, nil, &fakeEmbedder{}, repo)
	if !idx.FirstPassPending(t.Context(), "docs") {
		t.Fatal("not pending before the first pass")
	}
	mustIndex(t, idx, repo)
	if idx.FirstPassPending(t.Context(), "docs") {
		t.Error("pending after a pass")
	}
	// Another instance, or this one after a restart, sees the shared history.
	if newTestIndexer(st, nil, &fakeEmbedder{}, repo).FirstPassPending(t.Context(), "docs") {
		t.Error("pending although the source was polled before")
	}
	// A failed first pass ends the wait and leaves the diagnosis to the listing.
	g.setOffline(true)
	broken := RepoConfig{Name: "other", URL: "ssh://git@fixture.example/other", Branch: "main"}
	failing := newTestIndexer(st, nil, &fakeEmbedder{}, broken)
	if res := failing.IndexRepo(t.Context(), broken, false); res.Err == nil {
		t.Fatal("poll of an unreachable source succeeded")
	}
	if failing.FirstPassPending(t.Context(), "other") {
		t.Error("pending after a failed pass")
	}
	if _, err := failing.BrowseFiles(t.Context(), "other"); err == nil {
		t.Error("listed a source which was never fetched")
	}
}

// A repository without a single commit is empty, not unavailable.
func TestBrowseEmptyRepository(t *testing.T) {
	g := newGitFixture(t)
	bare := filepath.Join(t.TempDir(), "empty.git")
	g.git("init", "-q", "--bare", "--initial-branch=main", bare)
	t.Setenv("GIT_FIXTURE", bare)
	// Each listing here asks the server again.
	defer func(pause time.Duration) { gitFailureMemory = pause }(gitFailureMemory)
	gitFailureMemory = 0
	repo := RepoConfig{Name: "docs", URL: "ssh://git@fixture.example/repo", Branch: "main", Path: "docs"}
	idx := newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, repo)
	if files, err := idx.BrowseFiles(t.Context(), "docs"); err != nil || len(files) != 0 {
		t.Fatalf("empty repository: %v %v", files, err)
	}
	// An unreachable server says nothing about the content.
	g.setOffline(true)
	if _, err := idx.BrowseFiles(t.Context(), "docs"); err == nil {
		t.Error("unreachable repository listed")
	}
	g.setOffline(false)
	// A repository which has other branches only is not empty.
	g.commit("docs/a.md", "# A\n")
	g.git("push", "-q", bare, "main:other")
	if _, err := idx.BrowseFiles(t.Context(), "docs"); err == nil {
		t.Error("missing branch listed")
	}
	g.git("push", "-q", bare, "main:main")
	if files, err := idx.BrowseFiles(t.Context(), "docs"); err != nil || len(files) != 1 {
		t.Errorf("after the first commit: %v %v", files, err)
	}
}

// A configured path which the branch does not have is a fault of the source.
func TestBrowseAbsentPath(t *testing.T) {
	g := newGitFixture(t)
	g.commit("other/a.md", "# A\n")
	repo := RepoConfig{Name: "docs", URL: "ssh://git@fixture.example/repo", Branch: "main", Path: "docs"}
	idx := newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, repo)
	if files, err := idx.BrowseFiles(t.Context(), "docs"); err == nil {
		t.Errorf("listed %v", files)
	}
	// Files which the rules leave out do not make a path absent.
	g.commit("docs/private/a.md", "# A\n")
	repo.Exclude = []string{"docs/private"}
	mustIndex(t, newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, repo), repo)
	idx = newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, repo)
	if files, err := idx.BrowseFiles(t.Context(), "docs"); err != nil || len(files) != 0 {
		t.Errorf("excluded files only: %v %v", files, err)
	}
}

// Visits of a source without a clone do not each reach its server.
func TestBrowseRemembersAFailedClone(t *testing.T) {
	g := newGitFixture(t)
	bare := filepath.Join(t.TempDir(), "empty.git")
	g.git("init", "-q", "--bare", "--initial-branch=main", bare)
	// The server goes offline for the second case and stays so.
	for _, tc := range []struct{ name, remote string }{{"empty", bare}, {"unreachable", ""}} {
		name, remote := tc.name, tc.remote
		t.Run(name, func(t *testing.T) {
			if remote == "" {
				g.setOffline(true)
			}
			t.Setenv("GIT_FIXTURE", remote)
			repo := RepoConfig{Name: name, URL: "ssh://git@fixture.example/" + name, Branch: "main"}
			idx := newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, repo)
			check := func() {
				t.Helper()
				files, err := idx.BrowseFiles(t.Context(), name)
				if remote == "" && err == nil || remote != "" && (err != nil || len(files) != 0) {
					t.Fatalf("listed %v, %v", files, err)
				}
			}
			before := g.calls()
			check()
			first := g.calls()
			if first == before {
				t.Fatal("the first listing did not reach the server")
			}
			check()
			check()
			if _, err := idx.ReadDocument(t.Context(), name, "a.md", ""); err == nil {
				t.Error("read a source without a clone")
			}
			if n := g.calls(); n != first {
				t.Errorf("%d more connections within the pause", n-first)
			}
			// The pause ends.
			defer func(pause time.Duration) { gitFailureMemory = pause }(gitFailureMemory)
			gitFailureMemory = 0
			check()
			if g.calls() == first {
				t.Error("no new attempt after the pause")
			}
		})
	}
}

// Heads which arrived before a transfer broke off are still returned.
func TestReadBatchKeepsCompleteRecords(t *testing.T) {
	first, second := strings.Repeat("1", 40), strings.Repeat("2", 40)
	heads, err := readBatch(bufio.NewReader(strings.NewReader(first+" blob 3\nabc\n"+second+" blob 100\nabc")), 1<<10)
	if err == nil || len(heads) != 1 || string(heads[first]) != "abc" {
		t.Errorf("heads %q, error %v", heads, err)
	}
}
