package indexer

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/store"
)

// The mkdocs.yml of a source is the nearest one in its path or above it, a
// regular file which is not excluded.
func TestMkDocsFileIsTheNearestOneAboveTheDocuments(t *testing.T) {
	g := newGitFixture(t)
	g.write("mkdocs.yml", "site_name: root\n")
	g.write("project/mkdocs.yaml", "site_name: project\n")
	g.write("project/docs/index.md", "# Index\n")
	g.write("both/mkdocs.yml", "site_name: first\n")
	g.write("both/mkdocs.yaml", "site_name: second\n")
	g.write("linked/docs/index.md", "# Index\n")
	g.write("folder/mkdocs.yml/page.md", "# Not a file\n")
	g.write("elsewhere/docs/mkdocs.yml", "site_name: below\n")
	if err := os.Symlink("../mkdocs.yml", filepath.Join(g.work, "linked", "mkdocs.yml")); err != nil {
		t.Fatal(err)
	}
	g.git("add", "-A")
	g.git("commit", "-qm", "configurations")

	for _, c := range []struct {
		path    string
		exclude []string
		want    string // empty: none
		content string
	}{
		{path: "", want: "mkdocs.yml", content: "site_name: root\n"},
		{path: ".", want: "mkdocs.yml", content: "site_name: root\n"},
		{path: "project/docs", want: "project/mkdocs.yaml", content: "site_name: project\n"},
		{path: "project", want: "project/mkdocs.yaml", content: "site_name: project\n"},
		{path: "both", want: "both/mkdocs.yml", content: "site_name: first\n"},
		// A symbolic link or a folder of that name is no configuration.
		{path: "linked/docs", want: "mkdocs.yml", content: "site_name: root\n"},
		{path: "folder", want: "mkdocs.yml", content: "site_name: root\n"},
		// Only upwards: a folder below the path is not searched.
		{path: "elsewhere", want: "mkdocs.yml", content: "site_name: root\n"},
		{path: "project/docs", exclude: []string{"project/mkdocs.yaml"}, want: "mkdocs.yml", content: "site_name: root\n"},
		{path: "project/docs", exclude: []string{"project/mkdocs.yaml", "mkdocs.yml"}},
		{path: "", exclude: []string{"mkdocs.yml"}},
	} {
		repo := RepoConfig{Name: "docs", URL: "ssh://git@fixture.example/repo", Branch: "main", Path: c.path,
			Extensions: []string{".md"}, Exclude: c.exclude}
		idx := newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, repo)
		file, err := idx.MkDocsFile(t.Context(), "docs")
		if c.want == "" {
			if !errors.Is(err, ErrDocumentNotFound) {
				t.Errorf("%q %v: %+v %v", c.path, c.exclude, file, err)
			}
			continue
		}
		if err != nil || file.Path != c.want || file.ID != blobOf(c.content) || file.Size != int64(len(c.content)) {
			t.Errorf("%q %v: %+v %v", c.path, c.exclude, file, err)
			continue
		}
		if data, err := idx.ReadAsset(t.Context(), "docs", file.ID, file.Size); err != nil || string(data) != c.content {
			t.Errorf("%q: read %q %v", c.path, data, err)
		}
	}
	idx := newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{})
	if _, err := idx.MkDocsFile(t.Context(), "unknown"); !errors.Is(err, ErrDocumentNotFound) {
		t.Errorf("unknown repository: %v", err)
	}
}
