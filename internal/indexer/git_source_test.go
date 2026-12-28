package indexer

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vibak-mutant/vedasila/internal/sourcetree"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// gitFixture serves a local working tree as an SSH remote. The fake ssh runs
// a real upload-pack without network access, keys or the user's SSH settings.
type gitFixture struct {
	t              *testing.T
	work, offline  string
	transportCalls string
	stall          string
}

func newGitFixture(t *testing.T) *gitFixture {
	t.Helper()
	tmp := t.TempDir()
	g := &gitFixture{t: t, work: filepath.Join(tmp, "work"), offline: filepath.Join(tmp, "offline"),
		transportCalls: filepath.Join(tmp, "calls")}
	t.Setenv("HOME", tmp)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CACHE_DIR", filepath.Join(tmp, "clones"))
	t.Setenv("GIT_FIXTURE", g.work)
	t.Setenv("GIT_FIXTURE_OFFLINE", g.offline)
	t.Setenv("GIT_FIXTURE_CALLS", g.transportCalls)
	g.stall = filepath.Join(tmp, "stall")
	t.Setenv("GIT_FIXTURE_STALL", g.stall)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_FIXTURE_HELPER_BINARY", binary)
	script := "#!/bin/sh\necho call >>\"$GIT_FIXTURE_CALLS\"\n[ ! -e \"$GIT_FIXTURE_OFFLINE\" ] || exit 1\n" +
		"[ ! -e \"$GIT_FIXTURE_STALL\" ] || GIT_FIXTURE_HELPER=1 exec \"$GIT_FIXTURE_HELPER_BINARY\" -test.run='^TestGitStallingTransport$'\n" +
		"for command; do :; done\ncase \"$command\" in git-receive-pack*) unset GIT_CONFIG_PARAMETERS GIT_ALLOW_PROTOCOL GIT_LITERAL_PATHSPECS; exec git-receive-pack \"$GIT_FIXTURE\" ;; esac\n" +
		"exec git-upload-pack \"$GIT_FIXTURE\"\n"
	if err := os.WriteFile(filepath.Join(tmp, "ssh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tmp+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GIT_SSH_VARIANT", "ssh")
	if err := os.Mkdir(g.work, 0700); err != nil {
		t.Fatal(err)
	}
	g.git("init", "--initial-branch=main")
	g.git("config", "user.name", "Fixture")
	g.git("config", "user.email", "fixture@example.org")
	return g
}

func (g *gitFixture) git(args ...string) string {
	g.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = g.work
	out, err := cmd.CombinedOutput()
	if err != nil {
		g.t.Fatalf("git %s: %v %s", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

func (g *gitFixture) write(name, body string) {
	g.t.Helper()
	p := filepath.Join(g.work, name)
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		g.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0600); err != nil {
		g.t.Fatal(err)
	}
}

func (g *gitFixture) commit(name, body string) {
	g.t.Helper()
	g.write(name, body)
	g.git("add", "-A")
	g.git("commit", "-qm", "change")
}

func (g *gitFixture) calls() int {
	data, err := os.ReadFile(g.transportCalls)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		g.t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

func (g *gitFixture) setOffline(offline bool) {
	g.t.Helper()
	var err error
	if offline {
		err = os.WriteFile(g.offline, nil, 0600)
	} else {
		err = os.Remove(g.offline)
	}
	if err != nil {
		g.t.Fatal(err)
	}
}

// TestGitStallingTransport is not a test: the fake ssh runs it as a transport
// that stops inside the pack until the stall file is removed.
func TestGitStallingTransport(t *testing.T) {
	if os.Getenv("GIT_FIXTURE_HELPER") == "" {
		return
	}
	stall := os.Getenv("GIT_FIXTURE_STALL")
	cmd := exec.Command("git-upload-pack", os.Getenv("GIT_FIXTURE"))
	cmd.Stdin = os.Stdin
	out, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		os.Exit(1)
	}
	var seen []byte
	buf := make([]byte, 4096)
	stalled := false
	for {
		n, err := out.Read(buf)
		data := buf[:n]
		if !stalled {
			seen = append(seen, data...)
			if i := bytes.Index(seen, []byte("PACK")); i >= 0 {
				cut := i + len("PACK") - (len(seen) - n)
				_, _ = os.Stdout.Write(data[:cut])
				data = data[cut:]
				stalled = true
				_ = os.WriteFile(stall+".reached", nil, 0600)
				for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
					if _, err := os.Stat(stall); errors.Is(err, os.ErrNotExist) {
						break
					}
				}
			}
		}
		_, _ = os.Stdout.Write(data)
		if err != nil {
			break
		}
	}
	if cmd.Wait() != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

// stallTransfers makes the next transfers stop inside the pack. The returned
// functions wait until one did and let it continue.
func (g *gitFixture) stallTransfers() (reached, release func()) {
	g.t.Helper()
	if err := os.WriteFile(g.stall, nil, 0600); err != nil {
		g.t.Fatal(err)
	}
	reached = func() {
		g.t.Helper()
		eventually(g.t, 10*time.Second, "a stalled transfer", func() bool {
			_, err := os.Stat(g.stall + ".reached")
			return err == nil
		})
	}
	release = func() {
		g.t.Helper()
		if err := os.Remove(g.stall); err != nil {
			g.t.Fatal(err)
		}
	}
	return reached, release
}

func eventually(t *testing.T, limit time.Duration, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(limit); !done(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no %s within %s", what, limit)
		}
	}
}

// cloneHolds inspects the clone directly, without a read that could restore it.
func cloneHolds(t *testing.T, r RepoConfig, body string) bool {
	t.Helper()
	out, err := gitCommand(t.Context(), r.gitDirectory(), nil, "rev-parse", "refs/heads/main:"+gitDoc)
	return err == nil && strings.TrimSpace(string(out)) == blobOf(body)
}

func leftoverLocks(t *testing.T, r RepoConfig) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(r.gitDirectory(), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && (strings.HasSuffix(p, ".lock") || d.Name() == "gc.pid") {
			found = append(found, strings.TrimPrefix(p, r.gitDirectory()+string(filepath.Separator)))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func (g *gitFixture) repo() RepoConfig {
	g.t.Helper()
	r := RepoConfig{Name: "docs", SourceType: "git", URL: "ssh://git@fixture.example/repo", Branch: "main", Path: "docs",
		Extensions: []string{".md"}, Exclude: []string{"docs/hidden/", "docs/internal/*", "docs/staff/**"}}
	if err := r.NormalizeExclusions(); err != nil {
		g.t.Fatal(err)
	}
	if err := r.ValidateGit(); err != nil {
		g.t.Fatal(err)
	}
	return r
}

const (
	gitDoc    = "docs/manual.md"
	gitFirst  = "# Manual\nInitial content"
	gitSecond = "# Manual\nUpdated content"
)

func blobOf(body string) string { return GitBlobID([]byte(body), 40) }

func mustIndex(t *testing.T, idx *Indexer, r RepoConfig) {
	t.Helper()
	if res := idx.IndexRepo(t.Context(), r, false); res.Err != nil {
		t.Fatalf("index: %+v", res)
	}
}

func mustRead(t *testing.T, idx *Indexer, revision, want string) {
	t.Helper()
	got, err := idx.ReadDocument(t.Context(), "docs", gitDoc, revision)
	if err != nil || string(got.Content) != want || got.Revision != blobOf(want) || got.Truncated {
		t.Fatalf("read at %q: got %q, %q, %v", revision, got.Content, got.Revision, err)
	}
}

func mustBeStale(t *testing.T, idx *Indexer, revision string) {
	t.Helper()
	got, err := idx.ReadDocument(t.Context(), "docs", gitDoc, revision)
	if !errors.Is(err, ErrStaleRevision) || len(got.Content) != 0 {
		t.Fatalf("read at %q: got %q, %v; want stale reference", revision, got.Content, err)
	}
}

// The clone holds nothing but the tip, on the first sync and after updates.
func requireSingleCommit(t *testing.T, r RepoConfig) {
	t.Helper()
	run := func(args ...string) string {
		out, err := gitCommand(t.Context(), r.gitDirectory(), nil, args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	if n := run("rev-list", "--count", "refs/heads/main"); n != "1" {
		t.Fatalf("branch history has %s commits", n)
	}
	if run("rev-parse", "--is-shallow-repository") != "true" {
		t.Fatal("clone is not shallow")
	}
	objects := run("cat-file", "--batch-all-objects", "--batch-check=%(objecttype)")
	if n := strings.Count(objects+"\n", "commit\n"); n != 1 {
		t.Fatalf("clone stores %d commits", n)
	}
}

func TestGitSourceShallowClone(t *testing.T) {
	g := newGitFixture(t)
	g.commit(gitDoc, "# Manual\nOlder content")
	g.commit(gitDoc, gitFirst)
	r := g.repo()
	idx := newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, r)
	mustIndex(t, idx, r)
	requireSingleCommit(t, r)
	mustRead(t, idx, "", gitFirst)
	for _, body := range []string{gitSecond, "# Manual\nThird content"} {
		g.commit(gitDoc, body)
		mustIndex(t, idx, r)
		requireSingleCommit(t, r)
		mustRead(t, idx, blobOf(body), body)
	}
}

func TestGitSourceStaleRevision(t *testing.T) {
	g := newGitFixture(t)
	g.commit(gitDoc, gitFirst)
	g.commit("docs/anchor.md", "# Anchor")
	r := g.repo()
	st := store.NewMemoryStore()
	idx := newTestIndexer(st, nil, &fakeEmbedder{}, r)
	mustIndex(t, idx, r)
	mustRead(t, idx, blobOf(gitFirst), gitFirst)

	// The clone advanced but the index did not.
	g.commit(gitDoc, gitSecond)
	if _, err := gitTree(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	mustBeStale(t, idx, blobOf(gitFirst))
	mustRead(t, idx, "", gitSecond)

	mustIndex(t, idx, r)
	mustBeStale(t, idx, blobOf(gitFirst))
	mustRead(t, idx, blobOf(gitSecond), gitSecond)

	g.git("rm", "-q", gitDoc)
	g.git("commit", "-qm", "remove")
	mustIndex(t, idx, r)
	mustBeStale(t, idx, blobOf(gitFirst))
	mustBeStale(t, idx, blobOf(gitSecond))
	if _, err := idx.ReadDocument(t.Context(), r.Name, gitDoc, ""); err == nil || errors.Is(err, ErrStaleRevision) {
		t.Fatalf("deleted document: %v", err)
	}
}

func TestGitSourceCloneRecovery(t *testing.T) {
	for name, damage := range map[string]func(RepoConfig) error{
		"clone removed": func(r RepoConfig) error { return os.RemoveAll(r.gitDirectory()) },
		"root removed":  func(r RepoConfig) error { return os.RemoveAll(filepath.Dir(r.gitDirectory())) },
		"objects lost": func(r RepoConfig) error {
			return os.RemoveAll(filepath.Join(r.gitDirectory(), "objects"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGitFixture(t)
			g.commit(gitDoc, gitFirst)
			r := g.repo()
			emb := &fakeEmbedder{}
			idx := newTestIndexer(store.NewMemoryStore(), nil, emb, r)
			mustIndex(t, idx, r)
			embedded := emb.calls.Load()
			if err := damage(r); err != nil {
				t.Fatal(err)
			}
			g.setOffline(true)
			if _, err := idx.ReadDocument(t.Context(), r.Name, gitDoc, ""); err == nil {
				t.Fatal("read succeeded without a clone or a remote")
			}
			g.setOffline(false)
			mustIndex(t, idx, r)
			mustRead(t, idx, blobOf(gitFirst), gitFirst)
			requireSingleCommit(t, r)
			if n := emb.calls.Load(); n != embedded {
				t.Fatalf("recovery embedded unchanged content again: %d calls, was %d", n, embedded)
			}
		})
	}
}

// The regular poll restores a removed clone within one interval. The clone is
// watched directly: a read would restore it by itself.
func TestGitSourcePollRestoresClone(t *testing.T) {
	g := newGitFixture(t)
	g.commit(gitDoc, gitFirst)
	r := g.repo()
	r.Interval = "10s"
	idx := newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, r)
	ctx, cancel := context.WithCancel(t.Context())
	var ready atomic.Bool
	wait := idx.StartPolling(ctx, &ready)
	defer func() { cancel(); wait() }()
	eventually(t, 5*time.Second, "initial index", ready.Load)
	if err := os.RemoveAll(r.gitDirectory()); err != nil {
		t.Fatal(err)
	}
	eventually(t, r.ParseInterval()+2*time.Second, "restored clone", func() bool { return cloneHolds(t, r, gitFirst) })
	mustRead(t, idx, "", gitFirst)
}

// Whatever an interrupted fetch or prune leaves behind, the next poll works
// again and the clone keeps no history.
func TestGitSourceLeftoverLocks(t *testing.T) {
	for _, name := range []string{"shallow.lock", "refs/heads/main.lock", "HEAD.lock", "packed-refs.lock", "config.lock", "gc.pid"} {
		t.Run(name, func(t *testing.T) {
			g := newGitFixture(t)
			g.commit(gitDoc, gitFirst)
			r := g.repo()
			idx := newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, r)
			mustIndex(t, idx, r)
			leftover := filepath.Join(r.gitDirectory(), name)
			if err := os.MkdirAll(filepath.Dir(leftover), 0700); err != nil {
				t.Fatal(err)
			}
			// gc trusts a pid file written by another host.
			if err := os.WriteFile(leftover, []byte("1 another-host"), 0600); err != nil {
				t.Fatal(err)
			}
			for _, body := range []string{gitSecond, "# Manual\nThird content"} {
				g.commit(gitDoc, body)
				mustIndex(t, idx, r)
				mustRead(t, idx, blobOf(body), body)
				requireSingleCommit(t, r)
			}
		})
	}
}

// A fetch killed inside the pack must not stop later polls.
func TestGitSourceKilledFetch(t *testing.T) {
	g := newGitFixture(t)
	g.commit(gitDoc, gitFirst)
	r := g.repo()
	idx := newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, r)
	mustIndex(t, idx, r)
	g.commit(gitDoc, gitSecond)
	reached, release := g.stallTransfers()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan Result, 1)
	go func() { done <- idx.IndexRepo(ctx, r, false) }()
	reached()
	cancel()
	if res := <-done; res.Err == nil {
		t.Fatalf("interrupted poll: %+v", res)
	}
	release()
	t.Logf("left by the killed fetch: %v", leftoverLocks(t, r))
	mustIndex(t, idx, r)
	mustRead(t, idx, blobOf(gitSecond), gitSecond)
	requireSingleCommit(t, r)
}

// An abandoned temporary clone would otherwise fill the volume.
func TestGitSourceAbandonedClone(t *testing.T) {
	g := newGitFixture(t)
	g.commit(gitDoc, gitFirst)
	r := g.repo()
	idx := newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, r)
	mustIndex(t, idx, r)
	root, base := filepath.Split(r.gitDirectory())
	abandoned := filepath.Join(root, ".clone-"+base+"-1", "repo")
	if err := os.MkdirAll(abandoned, 0700); err != nil {
		t.Fatal(err)
	}
	mustIndex(t, idx, r)
	if _, err := os.Stat(filepath.Dir(abandoned)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("abandoned temporary clone kept")
	}
}

// A client that goes away must not kill the fetch its read has started, and a
// running fetch is never disturbed by another operation.
func TestGitSourceReadFetchSurvivesDisconnect(t *testing.T) {
	g := newGitFixture(t)
	g.commit(gitDoc, gitFirst)
	r := g.repo()
	st := store.NewMemoryStore()
	writer, reader := t.TempDir(), t.TempDir()
	indexAt := func(dir string) *Indexer {
		t.Setenv("GIT_CACHE_DIR", dir)
		idx := newTestIndexer(st, nil, &fakeEmbedder{}, r)
		mustIndex(t, idx, r)
		return idx
	}
	indexAt(writer)
	idx := indexAt(reader)
	g.commit(gitDoc, gitSecond)
	indexAt(writer)
	t.Setenv("GIT_CACHE_DIR", reader)

	reached, release := g.stallTransfers()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = idx.ReadDocument(ctx, r.Name, gitDoc, blobOf(gitSecond))
	}()
	reached()
	cancel()

	impatient, stop := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer stop()
	if _, err := gitTree(impatient, r); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second operation during a fetch: %v", err)
	}
	release()
	<-done
	if !cloneHolds(t, r, gitSecond) {
		t.Fatal("the disconnect interrupted the fetch")
	}
	if left := leftoverLocks(t, r); len(left) != 0 {
		t.Fatalf("lock files left: %v", left)
	}
}

// gatedEmbedder holds an indexing pass inside embedding until the gate opens.
type gatedEmbedder struct {
	fakeEmbedder
	entered, gate chan struct{}
}

func (e *gatedEmbedder) EmbedDocs(ctx context.Context, texts []string) ([][]float32, error) {
	select {
	case e.entered <- struct{}{}:
	default:
	}
	select {
	case <-e.gate:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return e.fakeEmbedder.EmbedDocs(ctx, texts)
}

// A long indexing pass does not stop the clone from following the branch, and
// the refresh keeps the files the pass may still read.
func TestGitSourceRefreshDuringIndexing(t *testing.T) {
	g := newGitFixture(t)
	g.commit(gitDoc, gitFirst)
	r := g.repo()
	r.Interval = "10s"
	emb := &gatedEmbedder{entered: make(chan struct{}, 1), gate: make(chan struct{})}
	idx := newTestIndexer(store.NewMemoryStore(), nil, emb, r)
	ctx, cancel := context.WithCancel(t.Context())
	var ready atomic.Bool
	wait := idx.StartPolling(ctx, &ready)
	defer func() { cancel(); wait() }()
	select {
	case <-emb.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("indexing did not reach embedding")
	}
	g.commit(gitDoc, gitSecond)
	eventually(t, r.ParseInterval()+2*time.Second, "new tip during indexing", func() bool { return cloneHolds(t, r, gitSecond) })
	mustRead(t, idx, "", gitSecond)
	if data, err := gitBlob(t.Context(), r.gitDirectory(), blobOf(gitFirst)); err != nil || string(data) != gitFirst {
		t.Fatalf("file of the running pass removed: %v", err)
	}
	close(emb.gate)
	eventually(t, 2*r.ParseInterval()+2*time.Second, "pruned history", func() bool {
		_, err := gitCommand(t.Context(), r.gitDirectory(), nil, "cat-file", "-e", blobOf(gitFirst))
		return err != nil
	})
	requireSingleCommit(t, r)
}

func TestGitSourceOffline(t *testing.T) {
	g := newGitFixture(t)
	g.commit(gitDoc, gitFirst)
	r := g.repo()
	idx := newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, r)
	g.setOffline(true)
	if res := idx.IndexRepo(t.Context(), r, false); res.Err == nil {
		t.Fatal("unreachable remote accepted")
	}
	for _, revision := range []string{"", blobOf(gitFirst)} {
		if _, err := idx.ReadDocument(t.Context(), r.Name, gitDoc, revision); err == nil || errors.Is(err, ErrStaleRevision) {
			t.Fatalf("read without a clone: %v", err)
		}
	}
	g.setOffline(false)
	mustIndex(t, idx, r)
	g.setOffline(true)
	if res := idx.IndexRepo(t.Context(), r, false); res.Err == nil {
		t.Fatal("unreachable remote accepted")
	}
	mustRead(t, idx, blobOf(gitFirst), gitFirst)
}

// A refresh that fails leaves the published version in place; a successful one
// replaces or removes it.
func TestGitSourceReadAndSync(t *testing.T) {
	g := newGitFixture(t)
	const name = "docs/manual.go"
	const first, second = "package first", "package second"
	g.commit(name, first)
	r := g.repo()
	r.Extensions = []string{".go"}
	idx := newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, r)
	published := func(want string) {
		t.Helper()
		if got := trackingOf(t, idx.store, r.Name)[name]; got != want {
			t.Fatalf("published version %q, want %q", got, want)
		}
	}
	read := func(revision string) (Document, error) { return idx.ReadDocument(t.Context(), r.Name, name, revision) }
	mustIndex(t, idx, r)
	published(blobOf(first))
	if doc, err := read(blobOf(first)); err != nil || string(doc.Content) != first || doc.Revision != blobOf(first) {
		t.Fatalf("read: %+v %v", doc, err)
	}

	g.setOffline(true)
	if res := idx.IndexRepo(t.Context(), r, false); res.Err == nil {
		t.Fatal("unreachable remote accepted")
	}
	published(blobOf(first))
	g.setOffline(false)

	g.commit(name, strings.Repeat("x", sourcetree.MaxFileSize+1))
	mustIndex(t, idx, r)
	published("")
	if _, err := read(blobOf(first)); err == nil {
		t.Fatal("stale read succeeded")
	}
	if preview, err := read(""); err != nil || !preview.Truncated || preview.Revision != "" {
		t.Fatalf("unsafe preview: %v", err)
	}

	g.commit(name, second)
	mustIndex(t, idx, r)
	published(blobOf(second))
	if _, err := read(blobOf(first)); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("old blob silently substituted: %v", err)
	}

	// Another file keeps the configured directory in the branch.
	g.git("rm", "-q", name)
	g.commit("docs/.gitkeep", "")
	mustIndex(t, idx, r)
	published("")
}

// Each replica has its own clone. One that lags behind the shared index
// fetches before judging a reference to the newer revision.
func TestGitSourceReplicaRefetch(t *testing.T) {
	g := newGitFixture(t)
	g.commit(gitDoc, gitFirst)
	r := g.repo()
	st := store.NewMemoryStore()
	writer, reader := t.TempDir(), t.TempDir()
	indexAt := func(dir string) *Indexer {
		t.Setenv("GIT_CACHE_DIR", dir)
		idx := newTestIndexer(st, nil, &fakeEmbedder{}, r)
		mustIndex(t, idx, r)
		return idx
	}
	indexAt(writer)
	idx := indexAt(reader)
	g.commit(gitDoc, gitSecond)
	indexAt(writer)

	t.Setenv("GIT_CACHE_DIR", reader)
	before := g.calls()
	mustRead(t, idx, blobOf(gitFirst), gitFirst) // still this replica's current file
	mustBeStale(t, idx, blobOf("never published"))
	if n := g.calls(); n != before {
		t.Fatalf("%d remote calls for references the index does not name", n-before)
	}
	mustRead(t, idx, blobOf(gitSecond), gitSecond)
	mustBeStale(t, idx, blobOf(gitFirst))

	t.Setenv("GIT_CACHE_DIR", t.TempDir()) // a replica that has not cloned yet
	mustRead(t, idx, blobOf(gitSecond), gitSecond)
}

// Reading from the branch tip must not widen the configured selection.
func TestGitSourceSelection(t *testing.T) {
	g := newGitFixture(t)
	bodies := map[string]string{
		gitDoc:                        gitFirst,
		"docs/hidden/other.md":        "# Hidden",
		"docs/internal/nested/a.md":   "# Internal",
		"docs/staff/notes.md":         "# Staff",
		"docs/extra.txt":              "excluded extension",
		"outside.md":                  "outside subtree",
		"docs-other/neighbour.md":     "# Neighbour",
		"docs/folder.md/inner.secret": "directory with a document name",
	}
	for name, body := range bodies {
		g.write(name, body)
	}
	if err := os.Symlink("../outside.md", filepath.Join(g.work, "docs", "link.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("hidden", filepath.Join(g.work, "docs", "alias")); err != nil {
		t.Fatal(err)
	}
	g.git("add", "-A")
	g.git("commit", "-qm", "first")
	g.git("update-index", "--add", "--cacheinfo", "160000,"+g.git("rev-parse", "HEAD")+",docs/module.md")
	g.git("commit", "-qm", "submodule")
	r := g.repo()
	st := store.NewMemoryStore()
	idx := newTestIndexer(st, nil, &fakeEmbedder{}, r)
	mustIndex(t, idx, r)
	tracking, err := st.GetTracking(t.Context(), r.Name)
	if err != nil || len(tracking) != 1 || tracking[gitDoc] != blobOf(gitFirst) {
		t.Fatalf("unexpected indexed paths: %v %v", tracking, err)
	}
	for _, name := range []string{"docs/hidden/other.md", "docs/internal/nested/a.md", "docs/staff/notes.md", "docs/extra.txt",
		"outside.md", "docs-other/neighbour.md", "docs/folder.md", "docs/link.md", "docs/alias/other.md", "docs/module.md",
		"docs/missing.md", "docs", "docs/../outside.md", "HEAD:docs/manual.md"} {
		for _, revision := range []string{"", blobOf(bodies[name])} {
			if got, err := idx.ReadDocument(t.Context(), r.Name, name, revision); err == nil {
				t.Errorf("read %q at %q: %q", name, revision, got.Content)
			}
		}
	}
	for _, revision := range []string{"HEAD:" + gitDoc, "refs/heads/main", "--all"} {
		mustBeStale(t, idx, revision)
	}
}

func TestGitSourceLargeFile(t *testing.T) {
	g := newGitFixture(t)
	exact := strings.Repeat("a", sourcetree.MaxFileSize)
	large := exact + "b"
	g.commit(gitDoc, large)
	g.commit("docs/exact.md", exact)
	r := g.repo()
	idx := newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, r)
	mustIndex(t, idx, r)
	got, err := idx.ReadDocument(t.Context(), r.Name, gitDoc, "")
	if err != nil || !got.Truncated || got.Revision != "" || string(got.Content) != exact {
		t.Fatalf("large file: %d bytes, truncated=%v, %q, %v", len(got.Content), got.Truncated, got.Revision, err)
	}
	got, err = idx.ReadDocument(t.Context(), r.Name, "docs/exact.md", blobOf(exact))
	if err != nil || got.Truncated || len(got.Content) != sourcetree.MaxFileSize {
		t.Fatalf("file at the limit: %d bytes, %v", len(got.Content), err)
	}
	if got, err := idx.ReadDocument(t.Context(), r.Name, gitDoc, blobOf(large)); err == nil || errors.Is(err, ErrStaleRevision) || len(got.Content) != 0 {
		t.Fatalf("cited read of a large file: %v", err)
	}
	mustBeStale(t, idx, blobOf(gitFirst))
}

func TestGitSourceConfig(t *testing.T) {
	r := RepoConfig{Name: "docs", Branch: "main", SourceType: "git"}
	for _, remote := range []string{"https://example.org/repo", "ssh://git@example.org/repo"} {
		r.URL = remote
		if err := r.ValidateGit(); err != nil {
			t.Fatal(err)
		}
	}
	for _, remote := range []string{"file:///tmp/repo", "ext::program", "https://user:pass@example.org/repo", "https://example.org/repo?token=x", "ssh://git@-host/repo"} {
		r.URL = remote
		if err := r.ValidateGit(); err == nil {
			t.Fatal("invalid remote accepted")
		}
	}
}

func TestGitTransportCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX transport fixture")
	}
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_SSH_VARIANT", "ssh")
	t.Setenv("GIT_FIXTURE", tmp)
	t.Setenv("PATH", tmp+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := "#!/bin/sh\n(sleep 0.5; touch \"$GIT_FIXTURE/escaped\") &\ntouch \"$GIT_FIXTURE/started\"\nwait\n"
	if err := os.WriteFile(filepath.Join(tmp, "ssh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := gitCommand(ctx, "", nil, "clone", "--bare", "--", "ssh://git@fixture.example/repo", filepath.Join(tmp, "cache"))
		done <- err
	}()
	for {
		if _, err := os.Stat(filepath.Join(tmp, "started")); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("transport did not start: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("clone returned %v", err)
	}
	time.Sleep(600 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(tmp, "escaped")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("transport child survived cancellation")
	}
}
