package indexer

import (
	"errors"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/store"
	"github.com/vibak-mutant/vedasila/internal/testdb"
)

func newBoundIndexer(st store.VectorStore, repos ...RepoConfig) *Indexer {
	idx := New(nil, st, repos)
	idx.embedder = &fakeEmbedder{}
	return idx
}

func requirePaths(t *testing.T, st *store.PgvectorStore, repo string, want ...string) {
	t.Helper()
	paths, err := st.ListPaths(t.Context(), repo)
	if err != nil || len(paths) != len(want) {
		t.Fatalf("%s holds %v, want %v, %v", repo, paths, want, err)
	}
	for i := range want {
		if paths[i] != want[i] {
			t.Fatalf("%s holds %v, want %v", repo, paths, want)
		}
	}
}

// One source name moves from beta to gamma while its Git server is down. The
// documents of beta must not appear as those of gamma in the meantime.
func TestPgReusedSourceNameWaitsForItsOwnIndex(t *testing.T) {
	pool := testdb.NewPool(t)
	if err := store.RunMigrations(t.Context(), pool, pgTestDim); err != nil {
		t.Fatal(err)
	}
	first, second := store.NewPgvectorStore(pool), store.NewPgvectorStore(pool)
	g, _, beta, gamma := newSharedFixture(t)
	page := func(r RepoConfig) string { return r.Path + "/" + sharedPage }

	// Indexed without Workspaces, then with them: nothing is embedded again.
	legacy := beta
	legacy.WorkspaceID, legacy.WorkspaceName = "", ""
	mustIndex(t, newBoundIndexer(first, legacy), legacy)
	old := newBoundIndexer(first, beta)
	if !old.FirstPassPending(t.Context(), beta.Name) {
		t.Fatal("an unclaimed index counts as ready")
	}
	if res := old.IndexRepo(t.Context(), beta, false); res.Err != nil || res.ProcessedFiles != 0 {
		t.Fatalf("switching Workspaces on: %+v", res)
	}
	requirePaths(t, first, beta.Name, page(beta))

	reused := gamma
	reused.Name = beta.Name
	next := newBoundIndexer(second, reused)
	requirePaths(t, second, reused.Name)
	g.setOffline(true)
	if res := next.IndexRepo(t.Context(), reused, false); res.Err == nil {
		t.Fatal("indexed without a server")
	}
	requirePaths(t, second, reused.Name)
	g.setOffline(false)
	mustIndex(t, next, reused)
	requirePaths(t, second, reused.Name, page(gamma))

	// The replica which still has the former configuration yields.
	requirePaths(t, first, beta.Name)
	if res := old.IndexRepo(t.Context(), beta, false); !errors.Is(res.Err, store.ErrSourceRebound) {
		t.Fatalf("former holder: %+v", res)
	}
	requirePaths(t, second, reused.Name, page(gamma))
}
