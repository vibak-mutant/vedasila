package catalog

import (
	"os"
	"reflect"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/gittest"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// A repository which lists its references but gives no content is not recorded.
func TestUnreadableContentLeavesTheCatalogUnchanged(t *testing.T) {
	server := gittest.New(t, "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_SSL_CAINFO", server.CA)
	t.Setenv("GIT_CACHE_DIR", t.TempDir())
	catalog := store.NewMemoryCatalog()
	// The probe is the real one.
	s := New(Options{Store: catalog, Editors: &editors{}})
	if _, err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	r := Request{ID: "one", Name: "Handbook", URL: server.URL, Branch: "main"}

	// The start has already recorded the built-in workspace.
	before, err := catalog.LoadCatalog(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	server.RefuseContent.Store(true)
	for _, folder := range []string{"", "docs"} {
		r.Folder = folder
		_, err := s.Create(t.Context(), editor, r)
		refused(t, err, FieldURL, CodeUnreachable)
		content, err := catalog.LoadCatalog(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(content, before) || len(s.Sources()) != 0 {
			t.Fatalf("folder %q: recorded %+v", folder, content)
		}
	}

	server.RefuseContent.Store(false)
	if _, err := s.Create(t.Context(), editor, r); err != nil {
		t.Fatalf("with content: %v", err)
	}
}
