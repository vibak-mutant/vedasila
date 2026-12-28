package indexer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vibak-mutant/vedasila/internal/store"
)

func newWriteFixture(t *testing.T) (*gitFixture, RepoConfig, *Indexer) {
	t.Helper()
	g := newGitFixture(t)
	// The fixture remote has a working tree; the test never looks at it.
	g.git("config", "receive.denyCurrentBranch", "ignore")
	g.commit(gitDoc, gitFirst)
	r := g.repo()
	return g, r, newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, r)
}

func (g *gitFixture) hook(name, body string) {
	g.t.Helper()
	if err := os.WriteFile(filepath.Join(g.work, ".git", "hooks", name), []byte("#!/bin/sh\n"+body), 0700); err != nil {
		g.t.Fatal(err)
	}
}

func (g *gitFixture) published() string { return g.git("rev-parse", "main:"+gitDoc) }

func secondVersion() GitChange {
	return GitChange{Op: GitUpdate, Path: gitDoc, Content: gitSecond, Revision: blobOf(gitFirst), Message: "change"}
}

func shortWrites(t *testing.T, total, reserve time.Duration) {
	t.Helper()
	oldTotal, oldReserve := gitWriteTimeout, gitWriteVerifyReserve
	gitWriteTimeout, gitWriteVerifyReserve = total, reserve
	t.Cleanup(func() { gitWriteTimeout, gitWriteVerifyReserve = oldTotal, oldReserve })
}

func noWriteDirectories(t *testing.T, r RepoConfig) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(filepath.Dir(r.gitDirectory()), ".write-*"))
	if err != nil || len(left) != 0 {
		t.Fatalf("write directories left: %v %v", left, err)
	}
}

// The clone that serves reads stays a single commit, and a write leaves no
// directory of its own behind. This remote does not filter partial clones.
func TestGitWriteKeepsCloneShallow(t *testing.T) {
	g, r, idx := newWriteFixture(t)
	mustIndex(t, idx, r)
	written, err := idx.WriteGit(t.Context(), r, secondVersion())
	if err != nil || written.Revision != blobOf(gitSecond) || written.Commit != g.git("rev-parse", "main") {
		t.Fatalf("write: %+v %v", written, err)
	}
	mustRead(t, idx, blobOf(gitSecond), gitSecond)
	mustIndex(t, idx, r)
	requireSingleCommit(t, r)
	noWriteDirectories(t, r)
}

// A killed process leaves its write directory; the next write removes it.
func TestGitWriteRemovesAbandonedDirectory(t *testing.T) {
	_, r, idx := newWriteFixture(t)
	dir := r.gitDirectory()
	abandoned := filepath.Join(filepath.Dir(dir), ".write-"+filepath.Base(dir)+"-1", "repo")
	if err := os.MkdirAll(abandoned, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := idx.WriteGit(t.Context(), r, secondVersion()); err != nil {
		t.Fatal(err)
	}
	noWriteDirectories(t, r)
}

// Another process on the same directory is writing: wait, and give up with the
// client if it goes away before the write has started.
func TestGitWriteWaitsForOtherProcess(t *testing.T) {
	g, r, idx := newWriteFixture(t)
	dir := r.gitDirectory()
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	release, err := lockCloneFile(t.Context(), dir+".write.flock")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, err := idx.WriteGit(ctx, r, secondVersion()); err == nil || !strings.Contains(err.Error(), "nothing was committed") {
		t.Fatalf("write while another process writes: %v", err)
	}
	if g.published() != blobOf(gitFirst) || g.calls() != 0 {
		t.Fatalf("the remote was reached %d times", g.calls())
	}
	release()
	if _, err := idx.WriteGit(t.Context(), r, secondVersion()); err != nil {
		t.Fatal(err)
	}
}

func TestGitWriteTimeout(t *testing.T) {
	t.Run("not applied", func(t *testing.T) {
		g, r, idx := newWriteFixture(t)
		g.hook("pre-receive", "exec sleep 30\n")
		shortWrites(t, 6*time.Second, 4*time.Second)
		start := time.Now()
		_, err := idx.WriteGit(t.Context(), r, secondVersion())
		if !errors.Is(err, ErrWriteUnknown) || !strings.Contains(err.Error(), "outcome unknown") {
			t.Fatalf("hung push: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 8*time.Second {
			t.Fatalf("write took %s with a 6s limit", elapsed)
		}
		if g.published() != blobOf(gitFirst) {
			t.Fatal("applied")
		}
	})
	t.Run("applied", func(t *testing.T) {
		g, r, idx := newWriteFixture(t)
		g.hook("reference-transaction", "[ \"$1\" != committed ] || exec sleep 30\n")
		shortWrites(t, 8*time.Second, 5*time.Second)
		written, err := idx.WriteGit(t.Context(), r, secondVersion())
		if err != nil || written.Revision != blobOf(gitSecond) {
			t.Fatalf("applied push that never answered: %+v %v", written, err)
		}
		if g.published() != blobOf(gitSecond) {
			t.Fatal("not applied")
		}
	})
}

// A section edit follows the same rules when its push gets no reply in time,
// and is never made a second time.
func TestGitSectionEditTimeout(t *testing.T) {
	edit := func() (GitChange, *int) {
		calls := 0
		return GitChange{Op: GitInsert, Path: gitDoc, Message: "insert", Edit: func(current string) (string, error) {
			calls++
			return current + "\nAdded line.\n", nil
		}}, &calls
	}
	added := blobOf(gitFirst + "\nAdded line.\n")
	t.Run("not applied", func(t *testing.T) {
		g, r, idx := newWriteFixture(t)
		g.hook("pre-receive", "exec sleep 30\n")
		shortWrites(t, 6*time.Second, 4*time.Second)
		change, calls := edit()
		_, err := idx.WriteGit(t.Context(), r, change)
		if !errors.Is(err, ErrWriteUnknown) || *calls != 1 {
			t.Fatalf("hung push: %d edits, %v", *calls, err)
		}
		if g.published() != blobOf(gitFirst) {
			t.Fatal("applied")
		}
	})
	t.Run("applied", func(t *testing.T) {
		g, r, idx := newWriteFixture(t)
		g.hook("reference-transaction", "[ \"$1\" != committed ] || exec sleep 30\n")
		shortWrites(t, 8*time.Second, 5*time.Second)
		change, calls := edit()
		written, err := idx.WriteGit(t.Context(), r, change)
		if err != nil || written.Revision != added || *calls != 1 {
			t.Fatalf("applied push that never answered: %d edits, %+v %v", *calls, written, err)
		}
		if g.published() != added {
			t.Fatal("not applied")
		}
	})
}
