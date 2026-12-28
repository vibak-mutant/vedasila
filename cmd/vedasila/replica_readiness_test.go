package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vibak-mutant/vedasila/internal/catalog"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// lostMarkers is a database which no longer answers for the clear markers.
type lostMarkers struct{ *store.MemoryStore }

func (lostMarkers) ClearState(context.Context) (int64, int64, error) {
	return 0, 0, errors.New("database is gone")
}

func probeStatus(handler http.Handler) int {
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	return w.Code
}

// The source has no document, so only the shared markers can make a replica
// ready once the index was cleared.
func emptyFolderRepo(name, folder string) indexer.RepoConfig {
	return indexer.RepoConfig{Name: name, SourceType: "git", URL: fixtureURL, Branch: "main", Path: folder,
		ClientRoot: folder, Extensions: []string{".md"}}
}

func clearShared(t *testing.T, idx *indexer.Indexer, st store.VectorStore, ready *atomic.Bool) {
	t.Helper()
	err := idx.ClearIndex(t.Context(), func() error { return st.Clear(t.Context()) }, func() { ready.Store(false) })
	if err != nil {
		t.Fatal(err)
	}
}

func readRepo(t *testing.T, idx *indexer.Indexer, name string) {
	t.Helper()
	repo, ok := idx.FindRepo(name)
	if !ok {
		t.Fatalf("source %s is not known", name)
	}
	if result := idx.IndexRepo(t.Context(), repo, false); result.Err != nil || result.Locked {
		t.Fatalf("index %s: %+v", name, result)
	}
}

func TestReadinessProbeFollowsThePassOfAnotherReplica(t *testing.T) {
	repo := emptyFolderRepo("handbook", "assets")
	f := newRepoFixture(t, repo, map[string]string{"assets/code.txt": "text"})
	f.useSources([]indexer.RepoConfig{repo})
	a := f.idx
	f.useSources([]indexer.RepoConfig{repo})
	b := f.idx
	a.AllowEmptyIndex()
	b.AllowEmptyIndex()
	shared := f.st

	var ready, started, public atomic.Bool
	var index atomic.Pointer[store.MemoryStore]
	index.Store(shared)
	probe := readinessHandler(&ready, &index, public.Load, &started)
	public.Store(true)
	// A marker left by an earlier clear does not end the startup.
	clearShared(t, a, shared, &ready)
	readRepo(t, b, "handbook")
	if got := probeStatus(probe); got != http.StatusServiceUnavailable {
		t.Fatalf("during startup: %d", got)
	}
	started.Store(true)
	ready.Store(true)

	clearShared(t, a, shared, &ready)
	if got := probeStatus(probe); got != http.StatusServiceUnavailable {
		t.Fatalf("after the clear: %d", got)
	}
	readRepo(t, b, "handbook")
	if got := probeStatus(probe); got != http.StatusOK || ready.Load() {
		t.Fatalf("after the pass of the other replica: %d, own flag %v", got, ready.Load())
	}
	public.Store(false)
	if got := probeStatus(probe); got != http.StatusServiceUnavailable {
		t.Errorf("public sources pending: %d", got)
	}
	public.Store(true)

	var lost atomic.Pointer[lostMarkers]
	lost.Store(&lostMarkers{shared})
	if got := probeStatus(readinessHandler(&ready, &lost, public.Load, &started)); got != http.StatusServiceUnavailable {
		t.Errorf("database error: %d", got)
	}
	// With configured sources the process keeps deciding by itself.
	if got := probeStatus(readinessHandler(&ready, &index, public.Load)); got != http.StatusServiceUnavailable {
		t.Errorf("configured installation: %d", got)
	}
}

// After a restart in an interrupted clear_index the catalog decides: without
// any source the index is usable again, with one kept it waits for its pass.
func TestRestartAfterAnInterruptedClear(t *testing.T) {
	f := newRepoFixture(t, emptyFolderRepo("unused", "assets"), map[string]string{"assets/code.txt": "text"})
	shared := f.st
	records := store.NewMemoryCatalog()
	replica := func(ready bool) (*catalog.Service, func()) {
		service := catalog.New(catalog.Options{Store: records, Editors: anyEditor{}})
		sources, err := service.Start(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		f.useSources(sources)
		f.idx.AllowEmptyIndex()
		connectCatalog(service, f.idx)
		idx := f.idx
		return service, func() {
			ctx, cancel := context.WithCancel(t.Context())
			var flag atomic.Bool
			flag.Store(ready)
			wait := idx.StartPolling(ctx, &flag)
			t.Cleanup(func() { cancel(); wait() })
		}
	}
	usable := func() bool {
		ok, err := store.Usable(t.Context(), shared, true)
		return err == nil && ok
	}
	interrupted := func() {
		t.Helper()
		if err := shared.Clear(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	// The stale replica read the catalog while it was still empty.
	stale, startStale := replica(true)
	interrupted()
	_, restart := replica(true)
	restart()
	deadline := time.Now().Add(5 * time.Second)
	for !usable() {
		if time.Now().After(deadline) {
			t.Fatal("an empty installation stays unready")
		}
		time.Sleep(10 * time.Millisecond)
	}

	current, _ := replica(true)
	if _, err := current.Create(t.Context(), catalogEditor,
		catalog.Request{ID: "one", Name: "one", URL: fixtureURL, Branch: "main", Folder: "assets"}); err != nil {
		t.Fatal(err)
	}
	interrupted()
	if err := stale.Confirm(t.Context(), nil, 2, shared); err != nil || usable() {
		t.Fatalf("a kept source was confirmed by an empty list: %v", err)
	}
	startStale()
	time.Sleep(100 * time.Millisecond)
	if usable() {
		t.Error("usable before a pass of the kept source")
	}
}

func TestStaleReplicaDoesNotConfirmTheCatalog(t *testing.T) {
	f := newRepoFixture(t, emptyFolderRepo("unused", "assets"),
		map[string]string{"assets/code.txt": "text", "more/code.txt": "text"})
	shared := f.st
	records := store.NewMemoryCatalog()
	replica := func() (*indexer.Indexer, *catalog.Service) {
		service := catalog.New(catalog.Options{Store: records, Editors: anyEditor{}})
		sources, err := service.Start(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		f.useSources(sources)
		f.idx.AllowEmptyIndex()
		connectCatalog(service, f.idx)
		return f.idx, service
	}
	stale, staleCatalog := replica()
	current, currentCatalog := replica()
	add := func(id, folder string) string {
		t.Helper()
		name, err := currentCatalog.Create(t.Context(), catalogEditor,
			catalog.Request{ID: id, Name: id, URL: fixtureURL, Branch: "main", Folder: folder})
		if err != nil {
			t.Fatal(err)
		}
		return name
	}
	usable := func(want bool, when string) {
		t.Helper()
		if got, err := store.Usable(t.Context(), shared, true); err != nil || got != want {
			t.Fatalf("%s: usable %v %v", when, got, err)
		}
	}
	var ready atomic.Bool

	first := add("first", "assets")
	if len(stale.Repos()) != 0 {
		t.Fatalf("the other replica is not stale: %v", stale.Repos())
	}
	clearShared(t, stale, shared, &ready)
	usable(false, "cleared by a replica with an empty list")
	readRepo(t, current, first)
	usable(true, "read by the replica which knows the source")

	if err := staleCatalog.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	second := add("second", "more")
	clearShared(t, stale, shared, &ready)
	readRepo(t, stale, first)
	usable(false, "a list without the newest source")
	readRepo(t, current, first)
	usable(false, "one source still unread")
	readRepo(t, current, second)
	usable(true, "every source of the catalog read")
}
