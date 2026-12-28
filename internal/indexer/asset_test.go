package indexer

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/store"
)

// An asset obeys the path and the exclusions of its source, not its extensions,
// and is a regular file.
func TestAssetsFollowTheSelectionOfTheSource(t *testing.T) {
	g := newGitFixture(t)
	repo := RepoConfig{Name: "docs", URL: "ssh://git@fixture.example/repo", Branch: "main", Path: "docs",
		Extensions: []string{".md"}, Exclude: []string{"docs/private"}}
	picture := "\x89PNG\r\n\x1a\nsynthetic"
	g.write("docs/index.md", "# Index\n")
	g.write("docs/img/a b[1].png", picture)
	g.write("docs/private/secret.png", picture)
	g.write("outside.png", picture)
	for name, target := range map[string]string{
		"docs/link.png": "../outside.png", "docs/linked": "img", "docs/out": "..",
	} {
		if err := os.Symlink(target, filepath.Join(g.work, name)); err != nil {
			t.Fatal(err)
		}
	}
	g.git("add", "-A")
	g.git("commit", "-qm", "files")
	// A submodule is an entry which names a commit.
	g.git("update-index", "--add", "--cacheinfo", "160000,"+g.git("rev-parse", "HEAD")+",docs/module.png")
	g.git("commit", "-qm", "submodule")

	idx := newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, repo)
	// The first read creates the clone, as on a replica which just started.
	id, size, err := idx.AssetSize(t.Context(), "docs", "docs/img/a b[1].png")
	if err != nil || id != blobOf(picture) || size != int64(len(picture)) {
		t.Fatalf("size: %q %d %v", id, size, err)
	}
	data, err := idx.ReadAsset(t.Context(), "docs", id, size)
	if err != nil || string(data) != picture {
		t.Fatalf("read: %q %v", data, err)
	}
	for _, name := range []string{
		"docs/private/secret.png", "docs/link.png", "docs/linked/a b[1].png", "docs/out/outside.png",
		"docs/module.png", "outside.png", "docs/../outside.png", "../outside.png", "/docs/img/a b[1].png",
		"docs/img/../private/secret.png", "docs//img/a b[1].png", "docs/img", "docs/img/", "docs",
		"docs/img/*.png", ":(glob)docs/img/*", "docs/gone.png", "",
	} {
		if id, _, err := idx.AssetSize(t.Context(), "docs", name); !errors.Is(err, ErrDocumentNotFound) {
			t.Errorf("%q: %q, %v", name, id, err)
		}
	}
	// A read never returns more than it was asked for.
	if data, err := idx.ReadAsset(t.Context(), "docs", id, size-1); err == nil {
		t.Errorf("read past the size: %q", data)
	}
	if _, err := idx.ReadAsset(t.Context(), "docs", strings.Repeat("0", 40), 1); err == nil {
		t.Error("read a missing object")
	}
	if _, _, err := idx.AssetSize(t.Context(), "unknown", "docs/img/a b[1].png"); !errors.Is(err, ErrDocumentNotFound) {
		t.Errorf("unknown repository: %v", err)
	}
}
