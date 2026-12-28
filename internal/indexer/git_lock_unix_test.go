//go:build unix

package indexer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/vibak-mutant/vedasila/internal/store"
)

// Another process sharing the clone directory holds the file lock while it
// works: its Git lock files are live and must survive.
func TestGitSourceForeignOperation(t *testing.T) {
	g := newGitFixture(t)
	g.commit(gitDoc, gitFirst)
	r := g.repo()
	idx := newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, r)
	mustIndex(t, idx, r)
	other, err := os.OpenFile(r.gitDirectory()+".flock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := syscall.Flock(int(other.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(r.gitDirectory(), "shallow.lock")
	if err := os.WriteFile(live, nil, 0600); err != nil {
		t.Fatal(err)
	}
	g.commit(gitDoc, gitSecond)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, err := gitTree(ctx, r); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("operation next to a running one: %v", err)
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatalf("live lock removed: %v", err)
	}
	mustRead(t, idx, blobOf(gitFirst), gitFirst)
	if err := syscall.Flock(int(other.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	mustIndex(t, idx, r)
	mustRead(t, idx, blobOf(gitSecond), gitSecond)
}
