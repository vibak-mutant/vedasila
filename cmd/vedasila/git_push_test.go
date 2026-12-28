package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	dto "github.com/prometheus/client_model/go"

	"github.com/vibak-mutant/vedasila/internal/auth"
	"github.com/vibak-mutant/vedasila/internal/embedder"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/metrics"
	"github.com/vibak-mutant/vedasila/internal/sourcetree"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// pushFixture is a bare remote reached through a fake ssh that runs the real
// upload-pack and receive-pack. A second working tree makes foreign commits.
// Marker files in root inject them, or faults, into a push of the server.
type pushFixture struct {
	t                    *testing.T
	root, remote, author string
	repo                 indexer.RepoConfig
	st                   *store.MemoryStore
	idx                  *indexer.Indexer
	rx                   *reindexer
}

const fixtureURL = "ssh://git@fixture.example/repo"

const (
	guide      = "docs/guide.md"
	guideFirst = "# Guide\n\nSeven divisions.\n"
)

const fakeSSH = `#!/bin/sh
# Real ssh passes none of the client environment to the server.
unset GIT_CONFIG_PARAMETERS GIT_CONFIG_COUNT GIT_ALLOW_PROTOCOL GIT_LITERAL_PATHSPECS
[ ! -e "$PUSH_FIXTURE/offline" ] || exit 1
for command; do :; done
echo "$command" >>"$PUSH_FIXTURE/connects"
case "$command" in
git-receive-pack*)
	echo push >>"$PUSH_FIXTURE/pushes"
	if [ -e "$PUSH_FIXTURE/before-push" ]; then
		sh "$PUSH_FIXTURE/before-push" >>"$PUSH_FIXTURE/before-push.log" 2>&1 || exit 1
	fi
	exec git-receive-pack "$PUSH_FIXTURE/remote.git"
	;;
*) exec git-upload-pack "$PUSH_FIXTURE/remote.git" ;;
esac
`

// newPushFixture serves the docs directory of the remote as the source "docs".
func newPushFixture(t *testing.T, files map[string]string) *pushFixture {
	t.Helper()
	if files == nil {
		files = map[string]string{guide: guideFirst, "docs/other.md": "# Other\n", "outside.md": "# Outside\n"}
	}
	return newRepoFixture(t, indexer.RepoConfig{Name: "docs", SourceType: "git", URL: fixtureURL, Branch: "main",
		Path: "docs", Extensions: []string{".md"}, Exclude: []string{"docs/private"}}, files)
}

// newRepoFixture puts the files into the remote and configures one source on it.
// It sets the environment of the test, so only the latest fixture is usable.
func newRepoFixture(t *testing.T, repo indexer.RepoConfig, files map[string]string) *pushFixture {
	t.Helper()
	root := t.TempDir()
	f := &pushFixture{t: t, root: root, remote: filepath.Join(root, "remote.git"), author: filepath.Join(root, "author")}
	t.Setenv("HOME", root)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CACHE_DIR", filepath.Join(root, "clones"))
	t.Setenv("PUSH_FIXTURE", root)
	t.Setenv("GIT_SSH_VARIANT", "ssh")
	if err := os.WriteFile(filepath.Join(root, "ssh"), []byte(fakeSSH), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.run(root, "init", "-q", "--bare", "--initial-branch=main", f.remote)
	f.run(f.remote, "config", "uploadpack.allowFilter", "true")
	f.run(root, "init", "-q", "--initial-branch=main", f.author)
	f.run(f.author, "config", "user.name", "Foreign")
	f.run(f.author, "config", "user.email", "foreign@example.org")
	f.run(f.author, "remote", "add", "origin", f.remote)
	for name, body := range files {
		f.write(name, body)
	}
	f.run(f.author, "add", "-A")
	f.run(f.author, "commit", "-qm", "first")
	f.run(f.author, "push", "-q", "origin", "main")

	embedding := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Input []string `json:"inputs"`
		}
		if json.NewDecoder(r.Body).Decode(&request) != nil {
			http.Error(w, "invalid input", http.StatusBadRequest)
			return
		}
		vectors := make([][]float32, len(request.Input))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		_ = json.NewEncoder(w).Encode(vectors)
	}))
	t.Cleanup(embedding.Close)
	f.repo = repo
	if err := f.repo.NormalizeExclusions(); err != nil {
		t.Fatal(err)
	}
	f.st = store.NewMemoryStore()
	f.idx = indexer.New(embedder.New(embedder.Options{Backend: embedder.BackendTEI, BaseURL: embedding.URL}), f.st, []indexer.RepoConfig{f.repo})
	f.idx.CommitAuthor = indexer.Signature{Name: "Docs Bot", Email: "bot@example.org"}
	f.rx = &reindexer{ctx: t.Context(), idx: f.idx, ready: new(atomic.Bool)}
	// Reindexes started by writes must not outlive the fixture directory.
	t.Cleanup(f.rx.close)
	return f
}

func (f *pushFixture) run(dir string, args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %s: %v: %s", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *pushFixture) write(name, body string) {
	f.t.Helper()
	p := filepath.Join(f.author, name)
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0600); err != nil {
		f.t.Fatal(err)
	}
}

// sync brings the foreign working tree to the remote branch.
func (f *pushFixture) sync() {
	f.t.Helper()
	f.run(f.author, "fetch", "-q", "origin")
	f.run(f.author, "reset", "-q", "--hard", "origin/main")
}

// foreignCommit commits and pushes as another writer. A push that loses to a
// concurrent one is made again on the new tip; any other failure is fatal.
func (f *pushFixture) foreignCommit(name, body string) {
	f.t.Helper()
	for attempt := 1; ; attempt++ {
		f.sync()
		f.write(name, body)
		f.run(f.author, "add", "-A")
		f.run(f.author, "commit", "-qm", "foreign "+name)
		cmd := exec.Command("git", "push", "-q", "origin", "HEAD:main")
		cmd.Dir = f.author
		out, err := cmd.CombinedOutput()
		if err == nil {
			return
		}
		// The client saw the branch move, or the server did.
		lost := strings.Contains(string(out), "[rejected]") || strings.Contains(string(out), "cannot lock ref")
		if !lost || attempt == 10 {
			f.t.Fatalf("git push: %v: %s", err, out)
		}
	}
}

// freshClone makes the next read clone the remote again, so that it serves the
// present branch without an indexing run.
func (f *pushFixture) freshClone() {
	f.t.Helper()
	f.t.Setenv("GIT_CACHE_DIR", f.t.TempDir())
}

// connects counts the connections of the server to the remote.
func (f *pushFixture) connects() int {
	data, err := os.ReadFile(filepath.Join(f.root, "connects"))
	if err != nil && !os.IsNotExist(err) {
		f.t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

func (f *pushFixture) script(name, body string) {
	f.t.Helper()
	if err := os.WriteFile(name, []byte("#!/bin/sh\n"+body), 0700); err != nil {
		f.t.Fatal(err)
	}
}

// beforePush runs a shell script when the server is about to push, before the
// remote advertises its branches: the push then meets a moved branch.
func (f *pushFixture) beforePush(body string) {
	f.t.Helper()
	f.script(filepath.Join(f.root, "before-push"), body)
}

// raceCommits makes a foreign commit ahead of each of the next n pushes. The
// change is a shell command run in the foreign working tree.
func (f *pushFixture) raceCommits(n int, change string) {
	f.t.Helper()
	f.beforePush(fmt.Sprintf(`
count=$(cat "$PUSH_FIXTURE/races" 2>/dev/null || echo 0)
[ "$count" -lt %d ] || exit 0
echo $((count+1)) >"$PUSH_FIXTURE/races"
cd "$PUSH_FIXTURE/author" && git fetch -q origin && git reset -q --hard origin/main || exit 1
%s
git add -A && git commit -qm "foreign race $count" && git push -q origin HEAD:main || exit 1
git rev-parse HEAD >>"$PUSH_FIXTURE/foreign"
`, n, change))
}

// hook installs a server-side hook of the remote repository.
func (f *pushFixture) hook(name, body string) {
	f.t.Helper()
	f.script(filepath.Join(f.remote, "hooks", name), body)
}

func (f *pushFixture) pushes() int {
	data, err := os.ReadFile(filepath.Join(f.root, "pushes"))
	if err != nil && !os.IsNotExist(err) {
		f.t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

func (f *pushFixture) head() string { return f.run(f.remote, "rev-parse", "refs/heads/main") }

func (f *pushFixture) remoteFile(name string) (string, bool) {
	f.t.Helper()
	if f.run(f.remote, "ls-tree", "--name-only", "refs/heads/main", "--", name) == "" {
		return "", false
	}
	cmd := exec.Command("git", "cat-file", "blob", "refs/heads/main:"+name)
	cmd.Dir = f.remote
	out, err := cmd.Output()
	if err != nil {
		f.t.Fatal(err)
	}
	return string(out), true
}

func (f *pushFixture) requireFile(name, want string) {
	f.t.Helper()
	if got, ok := f.remoteFile(name); !ok || got != want {
		f.t.Fatalf("remote %s = %q (present %v), want %q", name, got, ok, want)
	}
}

// requireForeignReachable checks that no commit of another writer was lost.
func (f *pushFixture) requireForeignReachable() {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, "foreign"))
	if err != nil {
		f.t.Fatalf("no foreign commit was made: %v %s", err, f.log())
	}
	for _, commit := range strings.Fields(string(data)) {
		f.run(f.remote, "merge-base", "--is-ancestor", commit, "refs/heads/main")
	}
}

func (f *pushFixture) log() string {
	data, _ := os.ReadFile(filepath.Join(f.root, "before-push.log"))
	return string(data)
}

func blob(body string) string { return indexer.GitBlobID([]byte(body), 40) }

func (f *pushFixture) call(handler server.ToolHandlerFunc, args map[string]any) (bool, string) {
	f.t.Helper()
	result, err := handler(f.t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: args}})
	if err != nil || len(result.Content) != 1 {
		f.t.Fatalf("handler: %v %v", result, err)
	}
	return result.IsError, result.Content[0].(mcp.TextContent).Text
}

func (f *pushFixture) create(path, content string) (bool, string) {
	f.t.Helper()
	return f.call(createDocumentHandler(f.idx, f.rx), map[string]any{"repo": "docs", "path": path, "content": content, "commit_message": "Add document"})
}

func (f *pushFixture) update(path, content, revision string) (bool, string) {
	f.t.Helper()
	return f.call(updateDocumentHandler(f.idx, f.rx), map[string]any{"repo": "docs", "path": path, "content": content, "commit_message": "Change document", "expected_revision": revision})
}

func (f *pushFixture) delete(path, revision string) (bool, string) {
	f.t.Helper()
	return f.call(deleteDocumentHandler(f.idx, f.rx), map[string]any{"repo": "docs", "path": path, "commit_message": "Remove document", "expected_revision": revision})
}

func (f *pushFixture) get(path string) (bool, string) {
	f.t.Helper()
	return f.call(getDocumentHandler(f.idx), map[string]any{"repo": "docs", "filename": path})
}

// refusedUnchanged checks that a call failed and that the branch did not move.
func (f *pushFixture) refusedUnchanged(head string, failed bool, text string, want ...string) {
	f.t.Helper()
	if !failed {
		f.t.Fatalf("write succeeded: %s", text)
	}
	for _, part := range want {
		if !strings.Contains(text, part) {
			f.t.Fatalf("refusal %q does not say %q", text, part)
		}
	}
	if now := f.head(); now != head {
		f.t.Fatalf("branch moved from %s to %s after %q", head, now, text)
	}
}

func writeCount(t *testing.T, op, outcome string) float64 {
	t.Helper()
	var m dto.Metric
	if err := metrics.GitWrites.WithLabelValues("docs", op, outcome).Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

func requireWritten(t *testing.T, failed bool, text, status string) map[string]string {
	t.Helper()
	var out map[string]string
	if failed || json.Unmarshal([]byte(text), &out) != nil || out["status"] != status {
		t.Fatalf("want %s, got error=%v %s", status, failed, text)
	}
	return out
}

func TestGitWriteCreateUpdateDelete(t *testing.T) {
	f := newPushFixture(t, nil)
	if res := f.idx.IndexRepo(t.Context(), f.repo, false); res.Err != nil {
		t.Fatal(res.Err)
	}
	created := writeCount(t, "create", "ok")
	updated := writeCount(t, "update", "ok")
	deleted := writeCount(t, "delete", "ok")
	commitFacts := func(out map[string]string, subject string) {
		t.Helper()
		if out["commit"] != f.head() {
			t.Fatalf("reported commit %s, branch at %s", out["commit"], f.head())
		}
		got := f.run(f.remote, "log", "-1", "--format=%an <%ae>|%cn <%ce>|%s|%(trailers:key=mcp-actor,valueonly,separator=)", "refs/heads/main")
		want := "Docs Bot <bot@example.org>|Docs Bot <bot@example.org>|" + subject + "|" + auth.ActorFromContext(t.Context())
		if got != want {
			t.Fatalf("commit = %q, want %q", got, want)
		}
	}

	const first = "# Added\r\n\r\nExact bytes, no final newline"
	failed, text := f.create("new/added.md", first)
	out := requireWritten(t, failed, text, "created")
	f.requireFile("docs/new/added.md", first)
	commitFacts(out, "Add document")
	if out["revision"] != blob(first) || out["path"] != "new/added.md" {
		t.Fatalf("result = %v", out)
	}
	// The instance that wrote serves the new file at once and indexes it.
	if failed, text = f.get("new/added.md"); failed || text != "File: **new/added.md** | revision: `"+blob(first)+"`\n---\n"+first {
		t.Fatalf("get_document: %v %q", failed, text)
	}
	f.rx.wg.Wait()
	tracking, err := f.st.GetTracking(t.Context(), "docs")
	if err != nil || tracking["docs/new/added.md"] != blob(first) {
		t.Fatalf("index after create: %v %v", tracking, err)
	}

	const second = "# Added\n\nSecond version.\n"
	failed, text = f.update("new/added.md", second, blob(first))
	out = requireWritten(t, failed, text, "updated")
	f.requireFile("docs/new/added.md", second)
	commitFacts(out, "Change document")
	if out["revision"] != blob(second) {
		t.Fatalf("result = %v", out)
	}
	if failed, text = f.get("new/added.md"); failed || !strings.Contains(text, blob(second)) {
		t.Fatalf("get_document: %v %q", failed, text)
	}

	failed, text = f.delete("new/added.md", blob(second))
	out = requireWritten(t, failed, text, "deleted")
	commitFacts(out, "Remove document")
	if _, ok := f.remoteFile("docs/new/added.md"); ok {
		t.Fatal("deleted file is still in the branch")
	}
	if failed, text = f.get("new/added.md"); !failed {
		t.Fatalf("deleted file served: %q", text)
	}
	f.rx.wg.Wait()
	if tracking, err = f.st.GetTracking(t.Context(), "docs"); err != nil || tracking["docs/new/added.md"] != "" || tracking[guide] == "" {
		t.Fatalf("index after delete: %v %v", tracking, err)
	}
	// Every commit of the server sits on the previous tip: nothing is rewritten.
	if n := f.run(f.remote, "rev-list", "--count", "refs/heads/main"); n != "4" {
		t.Fatalf("branch has %s commits, want 4", n)
	}
	for op, before := range map[string]float64{"create": created, "update": updated, "delete": deleted} {
		if got := writeCount(t, op, "ok"); got != before+1 {
			t.Errorf("mcp_kb_git_writes_total{op=%q,outcome=ok} grew by %v", op, got-before)
		}
	}
}

func TestGitWriteKeepsExecutableMode(t *testing.T) {
	f := newPushFixture(t, nil)
	f.run(f.author, "update-index", "--chmod=+x", guide)
	f.run(f.author, "commit", "-qm", "mode")
	f.run(f.author, "push", "-q", "origin", "main")
	failed, text := f.update("guide.md", "# Guide\n\nChanged.\n", blob(guideFirst))
	requireWritten(t, failed, text, "updated")
	if entry := f.run(f.remote, "ls-tree", "refs/heads/main", "--", guide); !strings.HasPrefix(entry, "100755 ") {
		t.Fatalf("mode lost: %q", entry)
	}
}

func TestGitWriteRefusals(t *testing.T) {
	large := strings.Repeat("a", sourcetree.MaxFileSize+1)
	f := newPushFixture(t, map[string]string{guide: guideFirst, "outside.md": "# Outside\n", "docs/private/secret.md": "# Secret\n",
		"docs/note.txt": "text", "docs/large.md": large, "docs/folder.md/inner.md": "# Inner\n", "docs/dir/a.md": "# A\n"})
	if err := os.Symlink("../outside.md", filepath.Join(f.author, "docs", "link.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("private", filepath.Join(f.author, "docs", "alias")); err != nil {
		t.Fatal(err)
	}
	f.run(f.author, "add", "-A")
	f.run(f.author, "commit", "-qm", "links")
	f.run(f.author, "update-index", "--add", "--cacheinfo", "160000,"+f.run(f.author, "rev-parse", "HEAD")+",docs/module.md")
	f.run(f.author, "commit", "-qm", "submodule")
	f.run(f.author, "push", "-q", "origin", "main")
	head := f.head()

	check := func(name string, failed bool, text string, want ...string) {
		t.Helper()
		t.Run(name, func(t *testing.T) { f.t = t; f.refusedUnchanged(head, failed, text, want...) })
		f.t = t
	}
	for name, args := range map[string]map[string]any{
		"update": {"repo": "docs", "path": "guide.md", "content": "x", "commit_message": "m"},
		"empty":  {"repo": "docs", "path": "guide.md", "content": "x", "commit_message": "m", "expected_revision": ""},
	} {
		failed, text := f.call(updateDocumentHandler(f.idx, f.rx), args)
		check("no revision "+name, failed, text, "expected_revision")
	}
	failed, text := f.call(deleteDocumentHandler(f.idx, f.rx), map[string]any{"repo": "docs", "path": "guide.md", "commit_message": "m"})
	check("no revision delete", failed, text, "expected_revision")

	failed, text = f.call(updateDocumentHandler(f.idx, f.rx), map[string]any{"repo": "docs", "path": "guide.md", "content": "x", "commit_message": " \n", "expected_revision": blob(guideFirst)})
	check("empty commit message", failed, text, "commit_message")

	stale := blob("never there")
	conflicts := writeCount(t, "update", "conflict")
	failed, text = f.update("guide.md", "x", stale)
	check("stale update", failed, text, blob(guideFirst), stale, "nothing was committed")
	if got := writeCount(t, "update", "conflict"); got != conflicts+1 {
		t.Errorf("conflict counted %v times", got-conflicts)
	}
	failed, text = f.delete("guide.md", stale)
	check("stale delete", failed, text, blob(guideFirst), "nothing was committed")
	failed, text = f.create("guide.md", "x")
	check("create existing", failed, text, "already exists")
	failed, text = f.create("folder.md", "x")
	check("create over a directory", failed, text, "already exists")
	failed, text = f.create("link.md", "x")
	check("create over a symlink", failed, text, "already exists")
	failed, text = f.update("missing.md", "x", blob(guideFirst))
	check("update missing", failed, text, "not found")
	failed, text = f.delete("missing.md", blob(guideFirst))
	check("delete missing", failed, text, "not found")
	failed, text = f.update("guide.md", guideFirst, blob(guideFirst))
	check("no change", failed, text, "no changes")
	failed, text = f.create("huge.md", large)
	check("create too large", failed, text, "size limit")
	failed, text = f.update("guide.md", large, blob(guideFirst))
	check("update too large", failed, text, "size limit")
	failed, text = f.update("large.md", "small", blob(large))
	check("edit of a large file", failed, text, "size limit")

	for name, path := range map[string]string{
		"excluded": "private/secret.md", "excluded new": "private/new.md", "parent directory": "../outside.md",
		"escape": "../../outside.md", "extension": "note.txt", "extension new": "new.txt", "git directory": ".git/hooks/x.md",
		"git directory case": "a/.GIT/x.md",
	} {
		failed, text = f.create(path, "x")
		check("create "+name, failed, text)
		failed, text = f.update(path, "x", blob("# Secret\n"))
		check("update "+name, failed, text)
		failed, text = f.delete(path, blob("# Secret\n"))
		check("delete "+name, failed, text)
	}
	// root=true skips the configured directory but not the selection.
	failed, text = f.call(updateDocumentHandler(f.idx, f.rx), map[string]any{"repo": "docs", "path": "outside.md", "root": true,
		"content": "x", "commit_message": "m", "expected_revision": blob("# Outside\n")})
	check("outside the indexed directory", failed, text)

	linkTarget := blob("../outside.md")
	for name, path := range map[string]string{"symlink": "link.md", "submodule": "module.md"} {
		failed, text = f.update(path, "x", linkTarget)
		check("update "+name, failed, text, "not a regular file")
		failed, text = f.delete(path, linkTarget)
		check("delete "+name, failed, text, "not a regular file")
	}
	// A new file must not replace what stands where a directory would be.
	for name, path := range map[string]string{"symlink": "alias/new.md", "file": "guide.md/new.md", "submodule": "module.md/new.md"} {
		failed, text = f.create(path, "x")
		check("create under a "+name, failed, text, "not a directory")
	}
	if n := f.pushes(); n != 0 {
		t.Fatalf("%d pushes for refused writes", n)
	}
}

// What mcp_kb_git_writes_total documents: the writer counts what the source
// does not serve, while an excluded or escaping path never reaches it.
func TestGitWriteCountedRefusals(t *testing.T) {
	f := newPushFixture(t, nil)
	counts := func() (refused, all float64) {
		for _, outcome := range []string{"ok", "refused", "conflict", "rejected", "unknown", "error"} {
			all += writeCount(t, "create", outcome)
		}
		return writeCount(t, "create", "refused"), all
	}
	for _, tc := range []struct {
		name, path string
		root       bool
		counted    float64
	}{
		{"extension", "new.txt", false, 1},
		{"outside the source path", "elsewhere/new.md", true, 1},
		{"excluded directory", "private/new.md", false, 0},
		{"path traversal", "../../new.md", false, 0},
	} {
		refused, all := counts()
		failed, text := f.call(createDocumentHandler(f.idx, f.rx), map[string]any{"repo": "docs", "path": tc.path,
			"root": tc.root, "content": "x", "commit_message": "m"})
		nowRefused, now := counts()
		if !failed || nowRefused-refused != tc.counted || now-all != tc.counted {
			t.Errorf("%s: failed %v %q, counted %v as refused and %v in all, want %v", tc.name, failed, text, nowRefused-refused, now-all, tc.counted)
		}
	}
}

// A refusal brings the clone up to date, so that the advised get_document
// shows the revision the write would now need.
func TestGitWriteConflictRefreshesReads(t *testing.T) {
	f := newPushFixture(t, nil)
	if failed, text := f.get("guide.md"); failed || !strings.Contains(text, blob(guideFirst)) {
		t.Fatalf("get_document: %v %q", failed, text)
	}
	const theirs = "# Guide\n\nTheir version.\n"
	f.foreignCommit(guide, theirs)
	head := f.head()
	failed, text := f.update("guide.md", "ours", blob(guideFirst))
	f.refusedUnchanged(head, failed, text, blob(theirs))
	if failed, text = f.get("guide.md"); failed || !strings.Contains(text, blob(theirs)) || !strings.HasSuffix(text, theirs) {
		t.Fatalf("get_document after a conflict: %v %q", failed, text)
	}
}

func TestGitWriteRaces(t *testing.T) {
	const ours = "# Guide\n\nOur version.\n"
	const theirs = "# Guide\n\nTheir version 0.\n"
	const otherFile = `echo "note $count" >>docs/other.md`
	const sameFile = `printf '# Guide\n\nTheir version %s.\n' "$count" >docs/guide.md`
	type op func(*pushFixture) (bool, string)
	update := func(f *pushFixture) (bool, string) { return f.update("guide.md", ours, blob(guideFirst)) }
	remove := func(f *pushFixture) (bool, string) { return f.delete("guide.md", blob(guideFirst)) }
	create := func(f *pushFixture) (bool, string) { return f.create("fresh.md", ours) }
	for _, tc := range []struct {
		name, change string
		races        int
		write        op
		status       string // success
		refusal      string // failure
		pushes       int
		check        func(*pushFixture)
	}{
		{"update, another file moved", otherFile, 1, update, "updated", "", 2, func(f *pushFixture) {
			f.requireFile(guide, ours)
			f.requireFile("docs/other.md", "# Other\nnote 0\n")
		}},
		{"update, two moves", otherFile, 2, update, "updated", "", 3, func(f *pushFixture) {
			f.requireFile(guide, ours)
			f.requireFile("docs/other.md", "# Other\nnote 0\nnote 1\n")
		}},
		{"update, same file moved", sameFile, 1, update, "", "changed since you read it", 1, func(f *pushFixture) {
			f.requireFile(guide, theirs)
		}},
		{"delete, another file moved", otherFile, 1, remove, "deleted", "", 2, func(f *pushFixture) {
			if _, ok := f.remoteFile(guide); ok {
				f.t.Fatal("not deleted")
			}
			f.requireFile("docs/other.md", "# Other\nnote 0\n")
		}},
		{"delete, same file moved", sameFile, 1, remove, "", "changed since you read it", 1, func(f *pushFixture) {
			f.requireFile(guide, theirs)
		}},
		{"delete, deleted by others", `rm docs/guide.md`, 1, remove, "", "not found", 1, func(*pushFixture) {}},
		{"create, another file moved", otherFile, 1, create, "created", "", 2, func(f *pushFixture) {
			f.requireFile("docs/fresh.md", ours)
			f.requireFile("docs/other.md", "# Other\nnote 0\n")
		}},
		{"create, same path taken", `echo theirs >docs/fresh.md`, 1, create, "", "already exists", 1, func(f *pushFixture) {
			f.requireFile("docs/fresh.md", "theirs\n")
		}},
		{"three rejections", otherFile, 5, update, "", "nothing was committed", 3, func(f *pushFixture) {
			f.requireFile(guide, guideFirst)
			f.requireFile("docs/other.md", "# Other\nnote 0\nnote 1\nnote 2\n")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPushFixture(t, nil)
			f.raceCommits(tc.races, tc.change)
			failed, text := tc.write(f)
			if tc.status != "" {
				requireWritten(t, failed, text, tc.status)
			} else if !failed || !strings.Contains(text, tc.refusal) {
				t.Fatalf("want refusal %q, got %v %q; %s", tc.refusal, failed, text, f.log())
			}
			if n := f.pushes(); n != tc.pushes {
				t.Fatalf("%d pushes, want %d; %s %s", n, tc.pushes, text, f.log())
			}
			tc.check(f)
			f.requireForeignReachable()
		})
	}
}

// A server without partial clone support sends whole files; the retry works
// the same.
func TestGitWriteWithoutPartialClone(t *testing.T) {
	f := newPushFixture(t, nil)
	f.run(f.remote, "config", "uploadpack.allowFilter", "false")
	f.raceCommits(1, `echo note >>docs/other.md`)
	failed, text := f.update("guide.md", "ours\n", blob(guideFirst))
	requireWritten(t, failed, text, "updated")
	f.requireFile(guide, "ours\n")
	f.requireFile("docs/other.md", "# Other\nnote\n")
	f.requireForeignReachable()
}

// The branch moves after the remote has advertised it: the server, not the
// client, rejects the update.
func TestGitWriteServerSideRace(t *testing.T) {
	f := newPushFixture(t, nil)
	f.sync()
	f.write("docs/other.md", "# Other\nmoved\n")
	f.run(f.author, "commit", "-qam", "foreign")
	f.run(f.author, "push", "-q", "origin", "HEAD:refs/heads/waiting")
	foreign := f.run(f.author, "rev-parse", "HEAD")
	f.hook("pre-receive", `
[ ! -e "$PUSH_FIXTURE/moved" ] || exit 0
touch "$PUSH_FIXTURE/moved"
env -u GIT_QUARANTINE_PATH git update-ref refs/heads/main refs/heads/waiting
`)
	failed, text := f.update("guide.md", "ours\n", blob(guideFirst))
	requireWritten(t, failed, text, "updated")
	f.requireFile(guide, "ours\n")
	f.requireFile("docs/other.md", "# Other\nmoved\n")
	f.run(f.remote, "merge-base", "--is-ancestor", foreign, "refs/heads/main")
	if n := f.pushes(); n != 2 {
		t.Fatalf("%d pushes, want 2", n)
	}
}

// A branch rewound between the read and the push stays rewound: the push is
// refused and the write is made again on the branch as it is.
func TestGitWriteRewoundBranch(t *testing.T) {
	f := newPushFixture(t, nil)
	f.foreignCommit("docs/dropped.md", "# Dropped\n")
	dropped := f.head()
	f.beforePush(`[ -e "$PUSH_FIXTURE/rewound" ] || { touch "$PUSH_FIXTURE/rewound"; git --git-dir="$PUSH_FIXTURE/remote.git" update-ref refs/heads/main main~1; }`)
	failed, text := f.update("guide.md", "ours\n", blob(guideFirst))
	requireWritten(t, failed, text, "updated")
	if _, ok := f.remoteFile("docs/dropped.md"); ok {
		t.Fatal("a removed commit came back")
	}
	if f.run(f.remote, "rev-parse", "refs/heads/main~1") == dropped {
		t.Fatal("written on top of the removed commit")
	}
}

func TestGitWriteFailures(t *testing.T) {
	const ours = "# Guide\n\nOur version.\n"
	requireNoDiagnostics := func(t *testing.T, text string) {
		t.Helper()
		for _, leak := range []string{"fixture.example", "ssh://", "secret-diagnostic", "remote:", "fatal:"} {
			if strings.Contains(text, leak) {
				t.Fatalf("diagnostics of the remote in the answer: %q", text)
			}
		}
	}
	for name, deny := range map[string]func(*pushFixture){
		"declined by a hook": func(f *pushFixture) { f.hook("pre-receive", "echo secret-diagnostic >&2\nexit 1\n") },
		"read-only key": func(f *pushFixture) {
			f.beforePush("echo 'ERROR: secret-diagnostic key is read only' >&2\nexit 1\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPushFixture(t, nil)
			deny(f)
			head := f.head()
			rejected := writeCount(t, "update", "rejected")
			failed, text := f.update("guide.md", ours, blob(guideFirst))
			f.refusedUnchanged(head, failed, text, "write access")
			requireNoDiagnostics(t, text)
			if n := f.pushes(); n != 1 {
				t.Fatalf("%d pushes, want no retry", n)
			}
			if got := writeCount(t, "update", "rejected"); got != rejected+1 {
				t.Fatalf("rejection counted %v times", got-rejected)
			}
		})
	}

	// The server applies the push and the connection drops before it answers.
	lostReply := func(f *pushFixture, then string) {
		f.hook("reference-transaction", `
[ "$1" = committed ] || exit 0
grep -q ' refs/heads/main$' || exit 0
`+then+`
kill -9 $PPID
`)
	}
	t.Run("lost reply", func(t *testing.T) {
		f := newPushFixture(t, nil)
		lostReply(f, "")
		failed, text := f.update("guide.md", ours, blob(guideFirst))
		requireWritten(t, failed, text, "updated")
		f.requireFile(guide, ours)
		if n := f.run(f.remote, "rev-list", "--count", "refs/heads/main"); n != "2" || f.pushes() != 1 {
			t.Fatalf("%s commits after %d pushes", n, f.pushes())
		}
	})
	t.Run("lost reply, then another commit", func(t *testing.T) {
		f := newPushFixture(t, nil)
		// Only the content can tell that the push arrived: the tip is newer.
		lostReply(f, `
[ ! -e "$PUSH_FIXTURE/landed" ] || exit 0
touch "$PUSH_FIXTURE/landed"
export GIT_AUTHOR_NAME=a GIT_AUTHOR_EMAIL=a@example.org GIT_COMMITTER_NAME=a GIT_COMMITTER_EMAIL=a@example.org
later=$(git commit-tree -p refs/heads/main -m later "refs/heads/main^{tree}") || exit 0
env -u GIT_QUARANTINE_PATH git update-ref refs/heads/main "$later"`)
		failed, text := f.update("guide.md", ours, blob(guideFirst))
		out := requireWritten(t, failed, text, "updated")
		if out["commit"] != "" || out["revision"] != blob(ours) || f.pushes() != 1 {
			t.Fatalf("result = %v after %d pushes", out, f.pushes())
		}
		if subject := f.run(f.remote, "log", "-1", "--format=%s", "refs/heads/main"); subject != "later" {
			t.Fatalf("tip = %q", subject)
		}
	})
	// The push arrives, the reply is lost and another author changes the file
	// before the check: the branch no longer tells whether the write applied.
	const later = "# Guide\n\nLater version.\n"
	replaced := `
[ ! -e "$PUSH_FIXTURE/replaced" ] || exit 0
touch "$PUSH_FIXTURE/replaced"
(
	unset $(git rev-parse --local-env-vars) GIT_QUARANTINE_PATH
	cd "$PUSH_FIXTURE/author" && git fetch -q origin && git reset -q --hard origin/main &&
	printf '# Guide\n\nLater version.\n' >docs/guide.md && git add -A &&
	git commit -qm later && git push -q origin HEAD:main && git rev-parse HEAD >>"$PUSH_FIXTURE/foreign"
)`
	for op, write := range map[string]func(*pushFixture) (bool, string){
		"update": func(f *pushFixture) (bool, string) { return f.update("guide.md", ours, blob(guideFirst)) },
		"delete": func(f *pushFixture) (bool, string) { return f.delete("guide.md", blob(guideFirst)) },
	} {
		t.Run("lost reply of "+op+", then the file changes", func(t *testing.T) {
			f := newPushFixture(t, nil)
			if failed, text := f.get("guide.md"); failed {
				t.Fatal(text)
			}
			lostReply(f, replaced)
			unknown := writeCount(t, op, "unknown")
			failed, text := write(f)
			if !failed || !strings.Contains(text, "outcome unknown") {
				t.Fatalf("want unknown outcome, got %v %q", failed, text)
			}
			requireNoDiagnostics(t, text)
			if n := f.pushes(); n != 1 {
				t.Fatalf("%d pushes, want 1", n)
			}
			if got := writeCount(t, op, "unknown"); got != unknown+1 {
				t.Errorf("unknown counted %v times", got-unknown)
			}
			if failed, text = f.get("guide.md"); failed || !strings.Contains(text, blob(later)) || !strings.HasSuffix(text, later) {
				t.Fatalf("get_document after an unknown outcome: %v %q", failed, text)
			}
			// Our commit is in the history below the other one.
			f.requireForeignReachable()
			if n := f.run(f.remote, "rev-list", "--count", "refs/heads/main"); n != "3" {
				t.Fatalf("%s commits in the branch, want 3", n)
			}
		})
	}
	// The branch is where the write found it, but not where this instance had
	// read it: reads must catch up even though the write is only rejected.
	t.Run("no reply and no change refreshes reads", func(t *testing.T) {
		f := newPushFixture(t, nil)
		if failed, text := f.get("guide.md"); failed {
			t.Fatal(text)
		}
		f.foreignCommit(guide, later)
		f.beforePush("exit 1\n")
		head := f.head()
		failed, text := f.update("guide.md", ours, blob(later))
		f.refusedUnchanged(head, failed, text, "write access")
		if failed, text = f.get("guide.md"); failed || !strings.Contains(text, blob(later)) {
			t.Fatalf("get_document after a failed push: %v %q", failed, text)
		}
	})
	t.Run("lost reply of a delete", func(t *testing.T) {
		f := newPushFixture(t, nil)
		lostReply(f, "")
		failed, text := f.delete("guide.md", blob(guideFirst))
		requireWritten(t, failed, text, "deleted")
	})
	t.Run("lost reply, then unreachable", func(t *testing.T) {
		f := newPushFixture(t, nil)
		lostReply(f, `touch "$PUSH_FIXTURE/offline"`)
		unknown := writeCount(t, "update", "unknown")
		failed, text := f.update("guide.md", ours, blob(guideFirst))
		if !failed || !strings.Contains(text, "outcome unknown") {
			t.Fatalf("want unknown outcome, got %v %q", failed, text)
		}
		requireNoDiagnostics(t, text)
		f.requireFile(guide, ours)
		if f.pushes() != 1 || writeCount(t, "update", "unknown") != unknown+1 {
			t.Fatalf("%d pushes", f.pushes())
		}
	})
	t.Run("unreachable during the push", func(t *testing.T) {
		f := newPushFixture(t, nil)
		f.beforePush(`touch "$PUSH_FIXTURE/offline"; exit 1`)
		head := f.head()
		failed, text := f.update("guide.md", ours, blob(guideFirst))
		f.refusedUnchanged(head, failed, text, "outcome unknown")
		if f.pushes() != 1 {
			t.Fatalf("%d pushes", f.pushes())
		}
	})
	t.Run("unreachable from the start", func(t *testing.T) {
		f := newPushFixture(t, nil)
		if err := os.WriteFile(filepath.Join(f.root, "offline"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		head := f.head()
		failed, text := f.update("guide.md", ours, blob(guideFirst))
		f.refusedUnchanged(head, failed, text, "nothing was committed")
		requireNoDiagnostics(t, text)
		if f.pushes() != 0 {
			t.Fatalf("%d pushes", f.pushes())
		}
	})
}

// A client that goes away does not cut a write that has started.
func TestGitWriteSurvivesDisconnect(t *testing.T) {
	f := newPushFixture(t, nil)
	f.beforePush(`touch "$PUSH_FIXTURE/pushing"; sleep 1`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan *mcp.CallToolResult, 1)
	go func() {
		res, _ := updateDocumentHandler(f.idx, f.rx)(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: map[string]any{
			"repo": "docs", "path": "guide.md", "content": "ours\n", "commit_message": "m", "expected_revision": blob(guideFirst)}}})
		done <- res
	}()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(f.root, "pushing")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no push")
		}
	}
	cancel()
	if res := <-done; res == nil || res.IsError {
		t.Fatalf("write after disconnect: %+v", res)
	}
	f.requireFile(guide, "ours\n")
}

// The branch moves after the remote advertised it to the other writer of the
// fixture: its commit is made again on the new tip.
func TestPushFixtureForeignCommitOvertaken(t *testing.T) {
	f := newPushFixture(t, nil)
	f.script(filepath.Join(f.author, ".git", "hooks", "pre-push"), `
[ ! -e "$PUSH_FIXTURE/overtaken" ] || exit 0
remote="$PUSH_FIXTURE/remote.git"
tip=$(git --git-dir="$remote" -c user.name=a -c user.email=a@example.org commit-tree -p refs/heads/main -m overtaking "refs/heads/main^{tree}") &&
git --git-dir="$remote" update-ref refs/heads/main "$tip" && echo "$tip" >"$PUSH_FIXTURE/overtaken"
`)
	f.foreignCommit("docs/foreign.md", "# Foreign\n")
	overtaking, err := os.ReadFile(filepath.Join(f.root, "overtaken"))
	if err != nil {
		t.Fatal(err)
	}
	if parent := f.run(f.remote, "rev-parse", "refs/heads/main~1"); parent != strings.TrimSpace(string(overtaking)) {
		t.Fatalf("parent of the foreign commit = %s, want %s", parent, overtaking)
	}
	f.requireFile("docs/foreign.md", "# Foreign\n")
}

// Writes, polling and reads share the instance. No write is lost.
func TestGitWriteConcurrently(t *testing.T) {
	f := newPushFixture(t, nil)
	if res := f.idx.IndexRepo(t.Context(), f.repo, false); res.Err != nil {
		t.Fatal(res.Err)
	}
	stop := make(chan struct{})
	var background sync.WaitGroup
	background.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				if res := f.idx.IndexRepo(t.Context(), f.repo, false); res.Err != nil {
					t.Errorf("poll: %v", res.Err)
					return
				}
			}
		}
	})
	background.Go(func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
				if _, err := f.idx.ReadDocument(t.Context(), "docs", guide, ""); err != nil {
					t.Errorf("read: %v", err)
					return
				}
			}
		}
	})
	background.Go(func() {
		for i := range 5 {
			f.foreignCommit("docs/foreign.md", fmt.Sprintf("# Foreign %d\n", i))
		}
	})
	const writers = 6
	var writes sync.WaitGroup
	for i := range writers {
		writes.Go(func() {
			res, _ := createDocumentHandler(f.idx, f.rx)(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: map[string]any{
				"repo": "docs", "path": fmt.Sprintf("w%d.md", i), "content": fmt.Sprintf("# Writer %d\n", i), "commit_message": "m"}}})
			// Foreign commits may exhaust the three attempts; that is an
			// answer, a silent loss is not.
			text := res.Content[0].(mcp.TextContent).Text
			_, present := f.remoteFile(fmt.Sprintf("docs/w%d.md", i))
			if res.IsError == present {
				t.Errorf("writer %d: present=%v answer %s", i, present, text)
			}
			if res.IsError && !strings.Contains(text, "nothing was committed") {
				t.Errorf("writer %d: %s", i, text)
			}
		})
	}
	writes.Wait()
	close(stop)
	background.Wait()
	f.rx.wg.Wait()
	f.requireFile("docs/foreign.md", "# Foreign 4\n")
	if n := f.run(f.remote, "rev-list", "--count", "--grep=^foreign ", "refs/heads/main"); n != "5" {
		t.Fatalf("%s of 5 foreign commits in the branch", n)
	}
}

// A replica with a clone of its own writes with a revision another one made.
func TestGitWriteFromSecondReplica(t *testing.T) {
	f := newPushFixture(t, nil)
	first := os.Getenv("GIT_CACHE_DIR")
	second := t.TempDir()
	t.Setenv("GIT_CACHE_DIR", second)
	if failed, text := f.get("guide.md"); failed {
		t.Fatal(text)
	}
	t.Setenv("GIT_CACHE_DIR", first)
	failed, text := f.update("guide.md", "one\n", blob(guideFirst))
	requireWritten(t, failed, text, "updated")
	f.rx.wg.Wait()
	t.Setenv("GIT_CACHE_DIR", second)
	doc, err := f.idx.ReadDocument(t.Context(), "docs", guide, blob("one\n"))
	if err != nil || string(doc.Content) != "one\n" {
		t.Fatalf("second replica read: %q %v", doc.Content, err)
	}
	failed, text = f.update("guide.md", "two\n", blob("one\n"))
	requireWritten(t, failed, text, "updated")
	f.requireFile(guide, "two\n")
}
