package indexer

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vibak-mutant/vedasila/internal/sourcetree"
	"github.com/vibak-mutant/vedasila/internal/store"
)

func TestColdStartRetriesPrivatePeerLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &fakeLocker{MemoryStore: store.NewMemoryStore()}
		repo := RepoConfig{Name: "docs", SourceType: memorySourceType, Interval: "5m"}
		tree := newFakeTree(map[string]fakeFile{"guide.md": gitTestFile("# Guide\nPublished guidance")})
		idx := newTestIndexer(st, tree, &fakeEmbedder{}, repo)
		st.held.Store(true)
		ctx, cancel := context.WithCancel(t.Context())
		var ready atomic.Bool
		wait := idx.StartPolling(ctx, &ready)
		defer wait()
		defer cancel()
		synctest.Wait()
		if ready.Load() {
			t.Fatal("empty index marked ready")
		}
		peer := newTestIndexer(st.MemoryStore, tree, &fakeEmbedder{}, repo)
		if r := peer.IndexRepo(ctx, repo, false); r.Err != nil {
			t.Fatal(r.Err)
		}
		st.held.Store(false)
		time.Sleep(peerLockRetryInterval)
		synctest.Wait()
		if !ready.Load() {
			t.Fatal("private replica waited for the next regular poll")
		}
	})
}

func TestPublicSearchReplicaHandover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &fakeLocker{MemoryStore: store.NewMemoryStore()}
		const path = "docs/guide.txt"
		const content = "published handbook"
		sha := GitBlobID([]byte(content), 40)
		repo := RepoConfig{Name: "docs", SourceType: memorySourceType, Path: "docs", Interval: "5m"}
		names := []string{repo.Name}
		tree := newFakeTree(map[string]fakeFile{path: {sha, content}})
		old := newTestIndexer(st, tree, &fakeEmbedder{}, repo)
		old.ConfigurePublicSearch(names)
		if r := old.IndexRepo(t.Context(), repo, false); r.Err != nil {
			t.Fatal(r.Err)
		}

		incoming := newTestIndexer(st, tree, &fakeEmbedder{}, repo)
		incoming.ConfigurePublicSearch(names)
		st.held.Store(true)
		ctx, cancel := context.WithCancel(t.Context())
		var ready atomic.Bool
		wait := incoming.StartPolling(ctx, &ready)
		defer wait()
		defer cancel()
		synctest.Wait()
		if !ready.Load() {
			t.Fatal("existing chunks should satisfy index readiness")
		}
		if incoming.PublicSearchReady() || incoming.PublicSearchView(names) != nil {
			t.Fatal("incoming replica admitted an unverified index")
		}
		if view := old.PublicSearchView(names); !old.PublicSearchReady() || view == nil || !view(repo.Name, path, sha) {
			t.Fatal("outgoing replica stopped serving its verified snapshot")
		}

		st.held.Store(false)
		time.Sleep(peerLockRetryInterval)
		synctest.Wait()
		if view := incoming.PublicSearchView(names); !incoming.PublicSearchReady() || view == nil || !view(repo.Name, path, sha) {
			t.Fatal("incoming replica waited for the regular poll after the peer lock was released")
		}
	})
}

func TestPublicSearchReadinessIgnoresOptionalAtlas(t *testing.T) {
	repo := RepoConfig{Name: "atlas", SourceType: "atlas_api"}
	idx := newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, repo)
	idx.ConfigurePublicSearch([]string{repo.Name})
	if !idx.PublicSearchReady() {
		t.Fatal("unavailable Atlas blocked MCP readiness")
	}
	if idx.PublicSearchView([]string{repo.Name}) != nil {
		t.Fatal("unverified Atlas became available in public search")
	}
}

func TestPollingRestoresReadinessAfterClear(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		memory := store.NewMemoryStore()
		repo := RepoConfig{Name: "docs", SourceType: memorySourceType, Interval: "10s"}
		tree := newFakeTree(map[string]fakeFile{"guide.md": gitTestFile("# Guide\n\nPublished guidance")})
		embedder := &fakeEmbedder{}
		idx := newTestIndexer(memory, tree, embedder, repo)
		ctx, cancel := context.WithCancel(t.Context())
		var ready atomic.Bool
		wait := idx.StartPolling(ctx, &ready)
		defer wait()
		defer cancel()
		synctest.Wait()
		if !ready.Load() {
			t.Fatal("initial poll did not make the populated index ready")
		}

		if err := memory.Clear(ctx); err != nil {
			t.Fatal(err)
		}
		ready.Store(false)
		idx.UpdateReadiness(ctx, &ready, Result{Repo: repo.Name, TotalChunks: 1})
		if ready.Load() {
			t.Fatal("a result from before the clear made the empty index ready")
		}
		embedder.fail.Store(true)
		time.Sleep(repo.ParseInterval())
		synctest.Wait()
		if ready.Load() {
			t.Fatal("a failed rebuild left the empty index ready")
		}

		embedder.fail.Store(false)
		time.Sleep(repo.ParseInterval())
		synctest.Wait()
		if !ready.Load() {
			t.Fatal("periodic rebuild did not restore shared HTTP readiness")
		}
	})
}

// A held lock does not delay the return of a source to anonymous search until
// the next regular poll, although the process stays ready meanwhile.
func TestWithdrawnPublicSourceRetriesPeerLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &fakeLocker{MemoryStore: store.NewMemoryStore()}
		repo := RepoConfig{Name: "docs", SourceType: memorySourceType, Interval: "5m"}
		names := []string{repo.Name}
		tree := newFakeTree(map[string]fakeFile{"guide.md": gitTestFile("# Guide\nPublished guidance")})
		idx := newTestIndexer(st, tree, &fakeEmbedder{}, repo)
		idx.ConfigurePublicSearch(names)
		source := &switchedPublicSource{fakeTree: tree}
		useFiles(idx, source)
		ctx, cancel := context.WithCancel(t.Context())
		var ready atomic.Bool
		wait := idx.StartPolling(ctx, &ready)
		defer wait()
		defer cancel()
		synctest.Wait()
		source.offline.Store(true)
		time.Sleep(repo.ParseInterval())
		synctest.Wait()
		if !idx.PublicSearchReady() || idx.PublicSearchView(names) != nil {
			t.Fatal("failed poll must withdraw search and keep readiness")
		}
		source.offline.Store(false)
		st.held.Store(true)
		time.Sleep(repo.ParseInterval())
		synctest.Wait()
		st.held.Store(false)
		time.Sleep(peerLockRetryInterval)
		synctest.Wait()
		if idx.PublicSearchView(names) == nil {
			t.Fatal("withdrawn source waited for the next regular poll")
		}
	})
}

// switchedPublicSource can fail while the poller is running.
type switchedPublicSource struct {
	*fakeTree
	offline atomic.Bool
}

func (s *switchedPublicSource) list(ctx context.Context, repo RepoConfig) ([]sourcetree.Entry, error) {
	if s.offline.Load() {
		return nil, errors.New("source unavailable")
	}
	return s.fakeTree.list(ctx, repo)
}

type offlinePublicSource struct{ *fakeTree }

func (offlinePublicSource) list(context.Context, RepoConfig) ([]sourcetree.Entry, error) {
	return nil, errors.New("source unavailable")
}

type publicCleanupStore struct {
	store.VectorStore
	fail bool
}

func (s *publicCleanupStore) DeleteHeadingsExceptPaths(ctx context.Context, name string, paths []string) error {
	if s.fail {
		return errors.New("cleanup unavailable")
	}
	return s.VectorStore.DeleteHeadingsExceptPaths(ctx, name, paths)
}

func TestPublicSearchConfirmsCurrentSourceBeforeServing(t *testing.T) {
	ctx := t.Context()
	st := &publicCleanupStore{VectorStore: store.NewMemoryStore()}
	const file = "docs/guide.txt"
	const oldText = "private internal draft"
	const newText = "published handbook"
	oldSHA := GitBlobID([]byte(oldText), 40)
	newSHA := GitBlobID([]byte(newText), 40)
	oldRepo := RepoConfig{Name: "docs", SourceType: memorySourceType, Path: "docs"}
	newRepo := RepoConfig{Name: "docs", SourceType: memorySourceType, Path: "docs", Exclude: []string{"private/*"}}
	names := []string{"docs"}
	oldTree := newFakeTree(map[string]fakeFile{file: {oldSHA, oldText}, "docs/private/notes.txt": {oldSHA, oldText}})
	idx := newTestIndexer(st, oldTree, &fakeEmbedder{}, oldRepo)
	idx.ConfigurePublicSearch(names)
	if r := idx.IndexRepo(ctx, oldRepo, false); r.Err != nil {
		t.Fatal(r.Err)
	}
	if view := idx.PublicSearchView(names); view == nil || !view("docs", file, oldSHA) {
		t.Fatal("first publication not visible")
	}
	// Restart on the same persistent rows and the same alias, with a new source.
	tree := newFakeTree(map[string]fakeFile{file: {newSHA, newText}})
	next := newTestIndexer(st, tree, &fakeEmbedder{}, newRepo)
	next.ConfigurePublicSearch(names)
	closed := func() {
		t.Helper()
		if next.PublicSearchView(names) != nil {
			t.Fatal("unverified public source admitted")
		}
	}
	closed()
	useFiles(next, offlinePublicSource{tree})
	if r := next.IndexRepo(ctx, newRepo, false); r.Err == nil {
		t.Fatal("offline source admitted")
	}
	closed()
	useFiles(next, tree)
	tree.set(file, newSHA, oldText)
	if r := next.IndexRepo(ctx, newRepo, false); r.Err == nil {
		t.Fatal("inconsistent blob accepted")
	}
	closed()
	tree.set(file, newSHA, newText)
	st.fail = true
	if r := next.IndexRepo(ctx, newRepo, false); r.Err == nil {
		t.Fatal("cleanup failure ignored")
	}
	closed()
	st.fail = false
	if r := next.IndexRepo(ctx, newRepo, false); r.Err != nil {
		t.Fatal(r.Err)
	}
	view := next.PublicSearchView(names)
	if view == nil || !view("docs", file, newSHA) || view("docs", file, oldSHA) || view("docs", "docs/private/notes.txt", oldSHA) || view("other", file, newSHA) {
		t.Fatal("incorrect publication boundary")
	}
	// An ordinary poll continues serving its last verified snapshot.
	before := tree.listCalls.Load()
	tree.gate = make(chan struct{})
	done := make(chan Result, 1)
	go func() { done <- next.IndexRepo(ctx, newRepo, false) }()
	waitFor(t, func() bool { return tree.listCalls.Load() > before })
	active := next.PublicSearchView(names)
	close(tree.gate)
	if r := <-done; r.Err != nil || active == nil || !active("docs", file, newSHA) {
		t.Fatalf("ordinary poll interrupted verified search: %v", r.Err)
	}
	// Even after a healthy poll, failure to fetch a changed file revokes admission.
	tree.set(file, oldSHA, newText)
	if r := next.IndexRepo(ctx, newRepo, false); r.Err == nil {
		t.Fatal("incomplete refresh accepted")
	}
	closed()
	tree.set(file, newSHA, newText)
	fetches := tree.fetchCalls.Load()
	if r := next.IndexRepo(ctx, newRepo, false); r.Err != nil || next.PublicSearchView(names) == nil || tree.fetchCalls.Load() != fetches {
		t.Fatalf("recovery did not reuse unchanged verified files: %v", r.Err)
	}
}
