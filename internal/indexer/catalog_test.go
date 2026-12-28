package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vibak-mutant/vedasila/internal/store"
)

func TestProbeGit(t *testing.T) {
	g := newGitFixture(t)
	r := g.repo()
	probe := func(branch, folder string) error {
		candidate := r
		candidate.Branch, candidate.Path, candidate.ClientRoot = branch, folder, folder
		return ProbeGit(t.Context(), candidate)
	}
	if err := probe("main", ""); !errors.Is(err, ErrProbeEmpty) {
		t.Errorf("repository without commits: %v", err)
	}

	g.commit(gitDoc, gitFirst)
	g.commit("assets/code.txt", "text")
	g.git("tag", "release")
	g.git("branch", "team/next")
	for _, tc := range []struct {
		branch, folder string
		want           error
	}{
		{"main", "", nil},
		{"main", "docs", nil},
		{"main", "assets", nil}, // without documents it is an empty workspace
		{"team/next", "docs", nil},
		{"next", "docs", ErrProbeBranch}, // the end of another branch's name
		{"release", "", ErrProbeBranch},  // a tag is no branch
		{"absent", "", ErrProbeBranch},
		{"main", "absent", ErrProbeFolder},
		{"main", gitDoc, ErrProbeFolder}, // a file is no folder
		{"main", "doc", ErrProbeFolder},
	} {
		if err := probe(tc.branch, tc.folder); !errors.Is(err, tc.want) {
			t.Errorf("branch %q, folder %q: %v, want %v", tc.branch, tc.folder, err, tc.want)
		}
	}

	g.setOffline(true)
	if err := probe("main", "docs"); !errors.Is(err, ErrProbeUnreachable) {
		t.Errorf("unreachable repository: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := ProbeGit(ctx, r); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled check: %v", err)
	}
	left, err := filepath.Glob(filepath.Join(os.Getenv("GIT_CACHE_DIR"), "*"))
	if err != nil || len(left) != 0 {
		t.Errorf("the check left %v %v", left, err)
	}
}

func TestRemoveAbandonedProbes(t *testing.T) {
	root := t.TempDir()
	t.Setenv("GIT_CACHE_DIR", root)
	old, fresh, clone := filepath.Join(root, probePrefix+"old"), filepath.Join(root, probePrefix+"fresh"), filepath.Join(root, "clone")
	for _, dir := range []string{old, fresh, clone} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-2 * probeAbandoned)
	for _, dir := range []string{old, clone} {
		if err := os.Chtimes(dir, past, past); err != nil {
			t.Fatal(err)
		}
	}
	RemoveAbandonedProbes()
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("abandoned copy kept: %v", err)
	}
	for _, dir := range []string{fresh, clone} {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("%s removed: %v", dir, err)
		}
	}
}

func TestSourcesJoinWhilePolling(t *testing.T) {
	g := newGitFixture(t)
	g.commit(gitDoc, gitFirst)
	first := g.repo()
	first.Interval = "20ms"
	second := first
	second.Name = "second"
	missing := first
	missing.Name, missing.Path = "missing", "absent"

	idx := newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{})
	var mu sync.Mutex
	codes := map[string]string{}
	idx.PollObserver = func(_ context.Context, r RepoConfig, code string) {
		mu.Lock()
		defer mu.Unlock()
		codes[r.Name] = code
	}
	observed := func(repo, want string) func() bool {
		return func() bool {
			mu.Lock()
			defer mu.Unlock()
			code, ok := codes[repo]
			return ok && code == want
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var ready atomic.Bool
	wait := idx.StartPolling(ctx, &ready)

	// Readers run while the list grows.
	var readers sync.WaitGroup
	readers.Go(func() {
		for ctx.Err() == nil {
			for _, r := range idx.Repos() {
				idx.FindRepo(r.Name)
			}
			time.Sleep(time.Millisecond)
		}
	})
	var adds sync.WaitGroup
	var added atomic.Int64
	for range 4 {
		adds.Go(func() { added.Add(int64(idx.AddSources([]RepoConfig{first, second, missing}))) })
	}
	adds.Wait()
	if added.Load() != 3 || len(idx.Repos()) != 3 {
		t.Fatalf("added %d, sources %d", added.Load(), len(idx.Repos()))
	}
	eventually(t, 20*time.Second, "a pass of the first source", observed(first.Name, ""))
	eventually(t, 20*time.Second, "a pass of the second source", observed(second.Name, ""))
	eventually(t, 20*time.Second, "a failed pass", observed(missing.Name, FailureFolder))
	eventually(t, 20*time.Second, "readiness", ready.Load)

	cancel()
	readers.Wait()
	done := make(chan struct{})
	go func() { wait(); close(done) }()
	for i := range 20 {
		late := first
		late.Name = fmt.Sprintf("late-%d", i)
		idx.AddSources([]RepoConfig{late})
	}
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the shutdown did not end")
	}
}

// A folder without documents is an empty workspace, not a failed pass.
func TestFolderWithoutDocuments(t *testing.T) {
	g := newGitFixture(t)
	g.commit("assets/code.txt", "text")
	r := g.repo()
	r.Path, r.ClientRoot = "assets", "assets"
	idx := newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, r)
	code := "not observed"
	idx.PollObserver = func(_ context.Context, _ RepoConfig, got string) { code = got }
	mustIndex(t, idx, r)
	files, err := idx.BrowseFiles(t.Context(), r.Name)
	if err != nil || len(files) != 0 || code != "" || idx.FirstPassPending(t.Context(), r.Name) {
		t.Errorf("files %v %v, pass %q, pending %v", files, err, code, idx.FirstPassPending(t.Context(), r.Name))
	}
}

// An installation which starts without sources stays ready with a source that
// has no documents, also after the index was cleared.
func TestClearedEmptySourceIsReadyAfterItsPass(t *testing.T) {
	g := newGitFixture(t)
	g.commit("assets/code.txt", "text")
	empty := g.repo()
	empty.Path, empty.ClientRoot = "assets", "assets"
	broken := empty
	broken.Name, broken.Path, broken.ClientRoot = "broken", "absent", "absent"

	for _, allowed := range []bool{true, false} {
		st := store.NewMemoryStore()
		idx := newTestIndexer(st, nil, &fakeEmbedder{}, empty)
		if allowed {
			idx.AllowEmptyIndex()
		}
		var ready atomic.Bool
		pass := func(r RepoConfig) {
			idx.UpdateReadiness(t.Context(), &ready, idx.IndexRepo(t.Context(), r, false))
		}
		pass(empty)
		if ready.Load() != allowed {
			t.Fatalf("allowed %v: ready %v", allowed, ready.Load())
		}

		clearIndex := func() {
			t.Helper()
			var during Result
			err := idx.ClearIndex(t.Context(), func() error {
				// Neither does a pass which runs while the index is cleared.
				during = idx.IndexRepo(t.Context(), empty, false)
				return st.Clear(t.Context())
			}, func() { ready.Store(false) })
			if err != nil {
				t.Fatal(err)
			}
			idx.UpdateReadiness(t.Context(), &ready, during)
		}
		clearIndex()
		// A pass from before the clear does not count.
		idx.UpdateReadiness(t.Context(), &ready, Result{Repo: empty.Name})
		if ready.Load() {
			t.Fatalf("allowed %v: ready before a new pass", allowed)
		}
		pass(empty)
		if ready.Load() != allowed {
			t.Errorf("allowed %v: ready %v after the pass", allowed, ready.Load())
		}

		// A source which cannot be read keeps the earlier guarantee.
		clearIndex()
		idx.AddSources([]RepoConfig{broken})
		pass(broken)
		pass(empty)
		if ready.Load() {
			t.Errorf("allowed %v: ready with a failed source", allowed)
		}
	}
}

// slowAnswer holds the next answer about the index back until it is released.
type slowAnswer struct {
	*store.MemoryStore
	hold              atomic.Bool
	answered, release chan struct{}
}

func (s *slowAnswer) HasSearchableRows(ctx context.Context) (bool, error) {
	found, err := s.MemoryStore.HasSearchableRows(ctx)
	if s.hold.CompareAndSwap(true, false) {
		close(s.answered)
		<-s.release
	}
	return found, err
}

// What a pass saw before clear_index must not make the process ready after it.
func TestClearIsNotOvertakenByAnEarlierPass(t *testing.T) {
	g := newGitFixture(t)
	g.commit(gitDoc, gitFirst)
	r := g.repo()
	st := &slowAnswer{MemoryStore: store.NewMemoryStore(), answered: make(chan struct{}), release: make(chan struct{})}
	idx := newTestIndexer(st, nil, &fakeEmbedder{}, r)
	result := idx.IndexRepo(t.Context(), r, false)
	var ready atomic.Bool
	clearIndex := func() error {
		return idx.ClearIndex(t.Context(), func() error { return st.Clear(t.Context()) }, func() { ready.Store(false) })
	}
	if err := clearIndex(); err != nil {
		t.Fatal(err)
	}
	result = idx.IndexRepo(t.Context(), r, false)

	st.hold.Store(true)
	var passes sync.WaitGroup
	passes.Go(func() { idx.UpdateReadiness(t.Context(), &ready, result) })
	<-st.answered
	cleared := make(chan error, 1)
	go func() { cleared <- clearIndex() }()
	// The second clear has to wait. Give it the time to overtake if it does not.
	select {
	case err := <-cleared:
		cleared <- err
	case <-time.After(200 * time.Millisecond):
	}
	close(st.release)
	passes.Wait()
	if err := <-cleared; err != nil {
		t.Fatal(err)
	}
	if ready.Load() {
		t.Error("ready with the answer from before the clear")
	}
}

// heldPass holds back the file listing of one pass until it is released.
type heldPass struct {
	*store.MemoryStore
	hold             atomic.Bool
	started, release chan struct{}
}

func (s *heldPass) GetTracking(ctx context.Context, repo string) (map[string]string, error) {
	if s.hold.CompareAndSwap(true, false) {
		close(s.started)
		<-s.release
	}
	return s.MemoryStore.GetTracking(ctx, repo)
}

// Replicas share the index: a clear by one counts for the other, and only a
// pass which started after the last clear confirms the empty index again.
func TestReplicasShareTheClearsOfTheIndex(t *testing.T) {
	g := newGitFixture(t)
	g.commit("assets/code.txt", "text")
	r := g.repo()
	r.Path, r.ClientRoot = "assets", "assets"
	shared := store.NewMemoryStore()
	slow := &heldPass{MemoryStore: shared, started: make(chan struct{}), release: make(chan struct{})}
	first := newTestIndexer(shared, nil, &fakeEmbedder{}, r)
	second := newTestIndexer(slow, nil, &fakeEmbedder{}, r)
	first.AllowEmptyIndex()
	second.AllowEmptyIndex()
	usable := func(want bool, when string) {
		t.Helper()
		// What the readiness probe of either replica asks.
		if got, err := store.Usable(t.Context(), shared, true); err != nil || got != want {
			t.Fatalf("%s: usable %v %v", when, got, err)
		}
	}
	clearIndex := func() {
		t.Helper()
		if err := first.ClearIndex(t.Context(), func() error { return shared.Clear(t.Context()) }, func() {}); err != nil {
			t.Fatal(err)
		}
	}
	usable(true, "never cleared")
	clearIndex()
	usable(false, "cleared by the other replica")

	slow.hold.Store(true)
	var passes sync.WaitGroup
	var late Result
	passes.Go(func() { late = second.IndexRepo(t.Context(), r, false) })
	<-slow.started
	clearIndex()
	close(slow.release)
	passes.Wait()
	if late.Err != nil {
		t.Fatal(late.Err)
	}
	var ready atomic.Bool
	second.UpdateReadiness(t.Context(), &ready, late)
	usable(false, "a pass which the second clear overtook")
	if ready.Load() {
		t.Fatal("ready with a late result")
	}

	mustIndex(t, second, r)
	usable(true, "a pass after the last clear")
	// The replica which cleared learns it without a pass of its own.
	first.UpdateReadiness(t.Context(), &ready, Result{Repo: r.Name})
	if !ready.Load() {
		t.Error("not ready after the other replica read everything")
	}

	// Without any source there is nothing to wait for.
	none := newTestIndexer(shared, nil, &fakeEmbedder{})
	none.AllowEmptyIndex()
	if err := none.ClearIndex(t.Context(), func() error { return shared.Clear(t.Context()) }, func() {}); err != nil {
		t.Fatal(err)
	}
	usable(true, "no source")
}

// A clear_index which ended before its record leaves cleared above rebuilt. A
// process without sources records it, at its start and while it runs.
func TestEmptyIndexIsConfirmedAfterAnInterruptedClear(t *testing.T) {
	st := store.NewMemoryStore()
	clearOnly := func() {
		t.Helper()
		if err := st.Clear(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	usable := func() bool {
		ok, err := store.Usable(t.Context(), st, true)
		return err == nil && ok
	}
	clearOnly()
	clearOnly()
	if usable() {
		t.Fatal("usable before any process looked")
	}
	idx := newTestIndexer(st, nil, &fakeEmbedder{})
	idx.AllowEmptyIndex()
	idx.emptyCheck = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	var ready atomic.Bool
	wait := idx.StartPolling(ctx, &ready)
	defer func() { cancel(); wait() }()
	eventually(t, 5*time.Second, "confirmation at the start", usable)
	clearOnly()
	eventually(t, 5*time.Second, "confirmation while running", usable)
}

func TestOnlyGitSourcesJoin(t *testing.T) {
	idx := newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{})
	if n := idx.AddSources([]RepoConfig{{Name: "catalog", SourceType: "atlas_api", APIURL: "https://catalog.example.org"}}); n != 0 {
		t.Errorf("added %d sources without a client", n)
	}
}
