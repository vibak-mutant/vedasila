package indexer

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/vibak-mutant/vedasila/internal/store"
)

func TestGitSourcePublishedHistory(t *testing.T) {
	work := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CACHE_DIR", t.TempDir())
	t.Setenv("GIT_FIXTURE", work)
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = work
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "--initial-branch=main")
	git("config", "user.name", "Fixture")
	git("config", "user.email", "fixture@example.org")
	sshDir := t.TempDir()
	// The SSH transport runs against a real local upload-pack process without
	// using network access, a key or the user's SSH configuration.
	if err := os.WriteFile(filepath.Join(sshDir, "ssh"), []byte("#!/bin/sh\nexec git-upload-pack \"$GIT_FIXTURE\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", sshDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GIT_SSH_VARIANT", "ssh")
	r := RepoConfig{Name: "docs", SourceType: "git", URL: "ssh://git@fixture.example/repo", Branch: "main", Path: "docs", Extensions: []string{".md"}, Exclude: []string{"docs/hidden/", "docs/internal/*", "docs/staff/**"}}
	if err := r.ValidateGit(); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		t.Helper()
		p := filepath.Join(work, name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const doc = "docs/manual.md"
	const first = "# Manual\nInitial content"
	const second = "# Manual\nUpdated content"
	write(doc, first)
	write("docs/hidden/other.md", "# Hidden\nHidden content")
	write("docs/internal/nested/other.md", "# Internal")
	write("docs/staff/notes.md", "# Staff")
	write("docs/extra.txt", "excluded extension")
	write("outside.md", "outside subtree")
	if err := os.Symlink("../outside.md", filepath.Join(work, "docs", "link.md")); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-m", "first")
	rev := git("rev-parse", "HEAD:"+doc)
	st := store.NewMemoryStore()
	idx := newTestIndexer(st, nil, &fakeEmbedder{}, r)
	sync := func() {
		t.Helper()
		if res := idx.IndexRepo(t.Context(), r, false); res.Err != nil {
			t.Fatalf("index: %+v", res)
		}
	}
	read := func(name, version, want string) {
		t.Helper()
		got, err := idx.ReadDocument(t.Context(), r.Name, name, version)
		b, v := got.Content, got.Revision
		if err != nil || string(b) != want || v != GitBlobID([]byte(want), 40) {
			t.Fatalf("read %q: got %q, %q, %v", name, b, v, err)
		}
	}
	sync()
	tracking, err := st.GetTracking(t.Context(), r.Name)
	if err != nil || len(tracking) != 1 || tracking[doc] != rev {
		t.Fatalf("unexpected indexed paths: %v %v", tracking, err)
	}
	// Simulate process loss between the DB promotion and historical ref
	// publication. Restart, then advance the remote before another poll.
	for _, args := range [][]string{
		{"update-ref", pendingRef(doc), rev},
		{"update-ref", "-d", fileRef(doc, rev)},
	} {
		if _, err := gitCommand(t.Context(), r.gitDirectory(), nil, args...); err != nil {
			t.Fatal(err)
		}
	}
	idx = newTestIndexer(st, nil, &fakeEmbedder{}, r)
	read(doc, rev, first)
	write(doc, second)
	git("add", ".")
	git("commit", "-m", "second")
	read(doc, "", first)
	sync()
	read(doc, "", second)
	read(doc, rev, first)
	idx = newTestIndexer(st, nil, &fakeEmbedder{}, r)
	read(doc, rev, first)
	for _, bad := range []struct{ path, id string }{
		{"docs/wrong.md", rev},
		{doc, git("rev-parse", "HEAD:docs/hidden/other.md")},
		{"docs/hidden/other.md", git("rev-parse", "HEAD:docs/hidden/other.md")},
		{doc, "HEAD:" + doc},
	} {
		if _, err := idx.ReadDocument(t.Context(), r.Name, bad.path, bad.id); err == nil {
			t.Fatalf("unexpected read of %s", bad.path)
		}
	}
	git("rm", doc)
	git("commit", "-m", "remove")
	sync()
	if _, err := idx.ReadDocument(t.Context(), r.Name, doc, ""); err == nil {
		t.Fatal("deleted document still has a current revision")
	}
	// Restart with the same configuration after upgrading to normalized exclusions.
	if err := r.NormalizeExclusions(); err != nil {
		t.Fatal(err)
	}
	idx = newTestIndexer(st, nil, &fakeEmbedder{}, r)
	read(doc, rev, first)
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
