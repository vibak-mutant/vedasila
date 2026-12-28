package indexer

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/atlas"
	"github.com/vibak-mutant/vedasila/internal/store"
	"github.com/vibak-mutant/vedasila/internal/testdb"
)

func TestSelectionFingerprint(t *testing.T) {
	base := RepoConfig{Path: "docs", Extensions: []string{".md", ".txt"}, Exclude: []string{"docs/a", "docs/b"}}
	want := base.selectionFingerprint()
	for name, change := range map[string]func(*RepoConfig){
		"order": func(r *RepoConfig) {
			r.Extensions = []string{".txt", ".md", ".md"}
			r.Exclude = []string{"docs/b", "docs/a"}
		},
		"spelling":   func(r *RepoConfig) { r.Exclude = []string{"docs/a/**", "docs/b/"}; r.Path = "docs/" },
		"workspace":  func(r *RepoConfig) { r.WorkspaceID, r.WorkspaceName, r.SourceOrder = "beta", "Beta", 3 },
		"unselected": func(r *RepoConfig) { r.Interval, r.URL = "1h", "https://git.example.org/kb.git" },
	} {
		r := base
		if change(&r); r.selectionFingerprint() != want {
			t.Errorf("%s changes the fingerprint", name)
		}
	}
	for name, change := range map[string]func(*RepoConfig){
		"path":             func(r *RepoConfig) { r.Path = "handbook" },
		"fewer extensions": func(r *RepoConfig) { r.Extensions = []string{".md"} },
		"any extension":    func(r *RepoConfig) { r.Extensions = nil },
		"exclusions":       func(r *RepoConfig) { r.Exclude = []string{"docs/a"} },
		"moved value":      func(r *RepoConfig) { r.Extensions = []string{".md", ".txt", "docs/a"}; r.Exclude = []string{"docs/b"} },
	} {
		r := base
		if change(&r); r.selectionFingerprint() == want {
			t.Errorf("%s keeps the fingerprint", name)
		}
	}
	if (RepoConfig{}).selectionFingerprint() != (RepoConfig{Path: ".", Extensions: []string{}, Exclude: []string{}}).selectionFingerprint() {
		t.Error("two spellings of the whole repository differ")
	}
}

func atlasBindingRepo(address string) RepoConfig {
	return RepoConfig{Name: "atlas", SourceType: "atlas_api", APIURL: address, APIKeyEnv: "BINDING_TEST_KEY", WorkspaceID: "beta", WorkspaceName: "Beta"}
}

// The binding follows the identity of the published documents and holds
// neither the address nor the credential.
func TestAtlasBindingUsesTheSnapshotSource(t *testing.T) {
	bind := func(address, key string) store.SourceBinding {
		t.Setenv("BINDING_TEST_KEY", key)
		r := atlasBindingRepo(address)
		b := New(nil, store.NewMemoryStore(), []RepoConfig{r}).binding(r)
		if b.RemoteID != atlas.New(address, key).SnapshotSource() {
			t.Errorf("remote %q is not the snapshot source", b.RemoteID)
		}
		if text := fmt.Sprintf("%+v", b); strings.Contains(text, "catalog") || strings.Contains(text, "CANARY") {
			t.Errorf("binding discloses its origin: %s", text)
		}
		return b
	}
	base := bind("https://catalog.example.org", "CANARY-1")
	if bind("https://catalog.example.org/", "CANARY-1") != base {
		t.Error("a closing slash changes the binding")
	}
	if bind("https://catalog.example.org", "CANARY-2") == base || bind("https://catalog2.example.org", "CANARY-1") == base {
		t.Error("another credential or address keeps the binding")
	}
}

func newBindingStores(t *testing.T) (first, second *store.PgvectorStore) {
	t.Helper()
	pool := testdb.NewPool(t)
	if err := store.RunMigrations(t.Context(), pool, pgTestDim); err != nil {
		t.Fatal(err)
	}
	return store.NewPgvectorStore(pool), store.NewPgvectorStore(pool)
}

func requireDocuments(t *testing.T, st *store.PgvectorStore, repo string, want int) {
	t.Helper()
	state, err := st.ReadSourcePoll(t.Context(), repo)
	if err != nil || state.Documents != want || state.LastSuccess.IsZero() != (want == 0) {
		t.Fatalf("poll state %+v, want %d documents, %v", state, want, err)
	}
}

func TestPgAtlasCredentialChangeHidesTheFormerModel(t *testing.T) {
	first, second := newBindingStores(t)
	f := &atlasFixture{}
	f.revision.Store("one")
	srv := httptest.NewServer(f)
	defer srv.Close()
	r := atlasBindingRepo(srv.URL)
	t.Setenv(r.APIKeyEnv, "first")
	mustIndex(t, newBoundIndexer(first, r), r)
	if paths, err := first.ListPaths(t.Context(), r.Name); err != nil || len(paths) == 0 {
		t.Fatalf("nothing indexed: %v %v", paths, err)
	}

	t.Setenv(r.APIKeyEnv, "second")
	next := newBoundIndexer(second, r)
	requirePaths(t, second, r.Name)
	requireDocuments(t, second, r.Name, 0)
	srv.Close()
	if res := next.IndexRepo(t.Context(), r, false); res.Err == nil {
		t.Fatal("indexed without a server")
	}
	requirePaths(t, second, r.Name)
	requireDocuments(t, second, r.Name, 0)
}

// The selection of a source shrinks, or its directory moves, while its Git
// server is down. Neither former documents nor their status may be shown.
func TestPgSelectionChangeWaitsForItsOwnIndex(t *testing.T) {
	for name, change := range map[string]func(*RepoConfig){
		"extensions":  func(r *RepoConfig) { r.Extensions = []string{".md"} },
		"exclusions":  func(r *RepoConfig) { r.Exclude = []string{r.Path + "/notes.txt"} },
		"client root": func(r *RepoConfig) { r.ClientRoot, r.Path = "clients/gamma", "clients/gamma/docs" },
	} {
		t.Run(name, func(t *testing.T) {
			first, second := newBindingStores(t)
			g, _, beta, _ := newSharedFixture(t)
			g.commit(beta.Path+"/notes.txt", "Quartz notes.\n")
			beta.Extensions = []string{".md", ".txt"}
			legacy := beta
			legacy.WorkspaceID, legacy.WorkspaceName, legacy.ClientRoot = "", "", ""
			mustIndex(t, newBoundIndexer(first, legacy), legacy)

			// The same selection stays indexed with Workspaces and under another
			// name of the client.
			for _, title := range []string{"Beta", "Renamed"} {
				beta.WorkspaceName = title
				if res := newBoundIndexer(first, beta).IndexRepo(t.Context(), beta, false); res.Err != nil || res.ProcessedFiles != 0 {
					t.Fatalf("%s: %+v", title, res)
				}
			}
			requirePaths(t, first, beta.Name, beta.Path+"/"+sharedPage, beta.Path+"/notes.txt")
			requireDocuments(t, first, beta.Name, 2)

			changed := beta
			change(&changed)
			next := newBoundIndexer(second, changed)
			g.setOffline(true)
			for range 2 {
				requirePaths(t, second, beta.Name)
				requireDocuments(t, second, beta.Name, 0)
				if rows, err := second.RegexScan(t.Context(), "(?i)quartz", store.SearchFilter{}, 10); err != nil || len(rows) != 0 {
					t.Fatalf("former text found: %+v %v", rows, err)
				}
				if res := next.IndexRepo(t.Context(), changed, false); res.Err == nil {
					t.Fatal("indexed without a server")
				}
			}
			g.setOffline(false)
			mustIndex(t, next, changed)
			requirePaths(t, second, beta.Name, changed.Path+"/"+sharedPage)
			requireDocuments(t, second, beta.Name, 1)
		})
	}
}
