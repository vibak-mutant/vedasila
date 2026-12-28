package indexer

import (
	"maps"
	"strings"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/store"
)

// A configured path that the branch does not hold, for example a renamed
// directory, must not pass for a corpus of which every file was deleted.
func TestGitSourceMissingPath(t *testing.T) {
	g := newGitFixture(t)
	g.write("docs/guide.md", "# Guide\n\nPublished guidance")
	g.write("docs/second.md", "# Second\n\nMore guidance")
	g.commit("outside.md", "# Outside\n")
	repo := g.repo()
	repo.Name = t.Name()
	repo.Path = "docs"
	cleanSourceMetrics(t, repo.Name)
	st := store.NewMemoryStore()
	embedder := &fakeEmbedder{}
	idx := newTestIndexer(st, nil, embedder, repo)
	idx.initializeSourceMetrics()
	idx.ConfigurePublicSearch([]string{repo.Name})
	mustIndex(t, idx, repo)
	tracking := func() map[string]string {
		t.Helper()
		files, err := st.GetTracking(t.Context(), repo.Name)
		if err != nil {
			t.Fatal(err)
		}
		return files
	}
	indexed, embedded := tracking(), embedder.calls.Load()
	chunks, _ := st.Len(t.Context())
	success := sourceGauge(t, lastSuccessMetric, repo.Name)
	if len(indexed) != 2 || chunks == 0 || !idx.PublicSearchReady() {
		t.Fatalf("baseline: %v, %d chunks", indexed, chunks)
	}

	// failed polls, scheduled or forced, leave the source as it was.
	failures := 0.0
	failed := func() {
		t.Helper()
		for _, force := range []bool{false, true} {
			r := idx.IndexRepo(t.Context(), repo, force)
			failures++
			if r.Err == nil || !strings.Contains(r.Message, "configured path") {
				t.Fatalf("force=%v: want a missing path error, got %+v", force, r)
			}
			if n, _ := st.Len(t.Context()); n != chunks || !maps.Equal(tracking(), indexed) {
				t.Fatalf("force=%v: index changed: %d chunks, %v", force, n, tracking())
			}
		}
		if got := sourceSample(t, pollErrorsMetric, repo.Name, "", "").GetCounter().GetValue(); got != failures {
			t.Fatalf("%v poll errors counted, want %v", got, failures)
		}
		if sourceGauge(t, lastSuccessMetric, repo.Name) != success || sourceGauge(t, corpusMetric, repo.Name) != 2 {
			t.Fatal("failed poll changed the confirmed source state")
		}
		// The rows that are kept are not offered to anonymous callers, and the
		// process stays ready.
		if !idx.PublicSearchReady() || idx.PublicSearchView([]string{repo.Name}) != nil {
			t.Fatal("want readiness kept and anonymous search withdrawn")
		}
	}
	recovered := func() {
		t.Helper()
		mustIndex(t, idx, repo)
		if !maps.Equal(tracking(), indexed) || embedder.calls.Load() != embedded {
			t.Fatalf("after the path returned: %v, %d embedder calls", tracking(), embedder.calls.Load()-embedded)
		}
		if sourceGauge(t, lastSuccessMetric, repo.Name) <= success || idx.PublicSearchView([]string{repo.Name}) == nil {
			t.Fatal("poll of the returned path was not confirmed")
		}
		success = sourceGauge(t, lastSuccessMetric, repo.Name)
	}

	// The directory is renamed. A file of the old name is another path, too.
	g.git("mv", "docs", "handbook")
	g.git("commit", "-qm", "rename")
	failed()
	g.git("mv", "handbook", "docs")
	g.git("commit", "-qm", "restore")
	recovered()

	// Git keeps no empty directory: removing the last file removes the path.
	g.git("rm", "-qr", "docs")
	g.git("commit", "-qm", "remove all")
	failed()
	// Kept rows cannot be cited any more.
	_, err := idx.ReadDocument(t.Context(), repo.Name, "docs/guide.md", indexed["docs/guide.md"])
	if err == nil || !strings.Contains(err.Error(), "stale reference") {
		t.Fatalf("read of a kept row: %v", err)
	}
	g.git("revert", "--no-edit", "HEAD")
	recovered()

	// An existing directory without a file the source selects is not an error:
	// its deletions are confirmed.
	g.git("rm", "-q", "docs/guide.md", "docs/second.md")
	g.commit("docs/.gitkeep", "")
	mustIndex(t, idx, repo)
	if n, _ := st.Len(t.Context()); n != 0 || len(tracking()) != 0 || sourceGauge(t, corpusMetric, repo.Name) != 0 {
		t.Fatalf("directory without documents: %d chunks, %v", n, tracking())
	}
}

func TestGitSourcePathForms(t *testing.T) {
	for name, tc := range map[string]struct {
		path    string
		missing bool
		files   int
	}{
		"root":                    {path: "", files: 2},
		"dot":                     {path: ".", files: 2},
		"directory":               {path: "docs", files: 1},
		"single file":             {path: "docs/guide.md", files: 1},
		"file of another kind":    {path: "docs/logo.svg"},
		"excluded directory":      {path: "private"},
		"missing":                 {path: "manual", missing: true},
		"missing nested":          {path: "docs/manual", missing: true},
		"below a file":            {path: "docs/guide.md/more", missing: true},
		"prefix of a name":        {path: "doc", missing: true},
		"other letter case":       {path: "Docs", missing: true},
		"pattern is not expanded": {path: "do*", missing: true},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGitFixture(t)
			g.write("docs/guide.md", "# Guide\nbody")
			g.write("docs/logo.svg", "<svg/>")
			g.commit("private/plan.md", "# Plan\nbody")
			repo := g.repo()
			repo.Path, repo.Extensions, repo.Exclude = tc.path, []string{".md"}, []string{"private"}
			if tc.path == "" || tc.path == "." {
				repo.Exclude = nil
			}
			if err := repo.ValidateGit(); err != nil {
				t.Fatal(err)
			}
			entries, err := gitTree(t.Context(), repo)
			if tc.missing != (err != nil) || len(entries) != tc.files {
				t.Fatalf("listing = %v, %v", entries, err)
			}
		})
	}
}

// An empty root is a complete listing of an empty branch.
func TestGitSourceEmptyRoot(t *testing.T) {
	g := newGitFixture(t)
	g.commit("guide.md", "# Guide\nbody")
	repo := g.repo()
	repo.Path = ""
	st := store.NewMemoryStore()
	idx := newTestIndexer(st, nil, &fakeEmbedder{}, repo)
	mustIndex(t, idx, repo)
	g.git("rm", "-q", "guide.md")
	g.git("commit", "-qm", "empty")
	mustIndex(t, idx, repo)
	if n, _ := st.Len(t.Context()); n != 0 {
		t.Fatalf("%d chunks of a deleted file left", n)
	}
}
