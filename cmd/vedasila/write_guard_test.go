package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	glclient "github.com/vibak-mutant/vedasila/internal/gitlab"
	"github.com/vibak-mutant/vedasila/internal/indexer"
)

// fakeGitLab is a single-file GitLab honouring last_commit_id the way the
// Commits API does: an update or delete carrying a stale id is refused.
type fakeGitLab struct {
	mu      sync.Mutex
	content string
	commit  int
	exists  bool
	commits int
	// beforeCommit runs once, just before the first commit is evaluated —
	// it simulates another agent committing in between.
	beforeCommit func(f *fakeGitLab)
	// lostReply applies the next commit but answers 502, as a proxy timing
	// out after GitLab has already written it.
	lostReply bool
}

func (f *fakeGitLab) lastCommit() string { return fmt.Sprintf("c%d", f.commit) }

func (f *fakeGitLab) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/raw"),
		r.Method == http.MethodHead:
		if !f.exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("X-Gitlab-Last-Commit-Id", f.lastCommit())
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(f.content))
		}
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/repository/commits"):
		if f.beforeCommit != nil {
			hook := f.beforeCommit
			f.beforeCommit = nil
			hook(f)
		}
		var body struct {
			Actions []glclient.CommitAction `json:"actions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		a := body.Actions[0]
		if a.LastCommitID != "" && a.LastCommitID != f.lastCommit() {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"message":"You are attempting to update a file that has changed since you started editing it."}`))
			return
		}
		switch a.Action {
		case "update":
			f.content = a.Content
		case "delete":
			f.exists = false
		}
		f.commit++
		f.commits++
		if f.lostReply {
			f.lostReply = false
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newFake(t *testing.T, content string) (*fakeGitLab, *glclient.Client) {
	t.Helper()
	f := &fakeGitLab{content: content, commit: 1, exists: true}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, glclient.New(srv.URL, "tok")
}

var testRepo = indexer.RepoConfig{Name: "knowledge-base", Project: "g/kb", Branch: "main"}

const guardDoc = "# Doc\n\n## A\n\nold A\n\n## B\n\nold B\n"

func TestCommitEdit_ConcurrentEditIsReappliedNotLost(t *testing.T) {
	f, gl := newFake(t, guardDoc)
	// Another agent rewrites section B after we read the file.
	f.beforeCommit = func(f *fakeGitLab) {
		f.content = strings.Replace(f.content, "old B", "B by someone else", 1)
		f.commit++
	}

	err := commitEdit(context.Background(), gl, testRepo, "doc.md", "msg", func(original string) (string, error) {
		return applySectionPatch(original, "replace_body", "# Doc / ## A", "new A", false)
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.content, "new A") || !strings.Contains(f.content, "B by someone else") {
		t.Errorf("both edits must survive, got:\n%s", f.content)
	}
}

func TestCommitEdit_GivesUpWhenFileKeepsChanging(t *testing.T) {
	f, gl := newFake(t, guardDoc)
	var hook func(f *fakeGitLab)
	hook = func(f *fakeGitLab) {
		f.commit++
		f.beforeCommit = hook
	}
	f.beforeCommit = hook

	err := commitEdit(context.Background(), gl, testRepo, "doc.md", "msg", func(original string) (string, error) {
		return strings.Replace(original, "old A", "new A", 1), nil
	})
	if err == nil || !strings.Contains(err.Error(), "kept changing") {
		t.Fatalf("err = %v, want give-up error", err)
	}
	if f.commits != 0 {
		t.Errorf("nothing must be committed, got %d commits", f.commits)
	}
}

func TestCommitEdit_NoChangesAndEditErrorsDoNotCommit(t *testing.T) {
	f, gl := newFake(t, guardDoc)
	err := commitEdit(context.Background(), gl, testRepo, "doc.md", "msg", func(original string) (string, error) {
		return original, nil
	})
	if !errors.Is(err, errNoChanges) {
		t.Errorf("err = %v, want errNoChanges", err)
	}
	err = commitEdit(context.Background(), gl, testRepo, "doc.md", "msg", func(original string) (string, error) {
		return applySectionPatch(original, "replace", "# Doc", "# Doc\n\nonly intro\n", false)
	})
	var lost *subsectionsLostError
	if !errors.As(err, &lost) {
		t.Errorf("err = %v, want subsectionsLostError", err)
	}
	if f.commits != 0 {
		t.Errorf("commits = %d, want 0", f.commits)
	}
}

func TestCommitEdit_RefusesOversizedFile(t *testing.T) {
	f, gl := newFake(t, strings.Repeat("x", glclient.MaxFileSize+1))
	err := commitEdit(context.Background(), gl, testRepo, "big.md", "msg", func(original string) (string, error) {
		return original + "tail", nil
	})
	if !errors.Is(err, glclient.ErrFileTooLarge) {
		t.Fatalf("err = %v, want ErrFileTooLarge", err)
	}
	if f.commits != 0 {
		t.Errorf("commits = %d, want 0", f.commits)
	}
}

func TestGuardedWrite(t *testing.T) {
	update := glclient.CommitAction{Action: "update", FilePath: "doc.md", Content: "new"}

	t.Run("stale expected id refused", func(t *testing.T) {
		f, gl := newFake(t, guardDoc)
		err := guardedWrite(context.Background(), gl, testRepo, "doc.md", "doc.md", "c0", "msg", update)
		if err == nil || !strings.Contains(err.Error(), "changed since you read it") {
			t.Fatalf("err = %v", err)
		}
		if f.commits != 0 {
			t.Errorf("commits = %d, want 0", f.commits)
		}
	})
	t.Run("matching expected id commits", func(t *testing.T) {
		f, gl := newFake(t, guardDoc)
		if err := guardedWrite(context.Background(), gl, testRepo, "doc.md", "doc.md", "c1", "msg", update); err != nil {
			t.Fatal(err)
		}
		if f.content != "new" {
			t.Errorf("content = %q", f.content)
		}
	})
	t.Run("change between check and commit refused", func(t *testing.T) {
		f, gl := newFake(t, guardDoc)
		f.beforeCommit = func(f *fakeGitLab) { f.content = "theirs"; f.commit++ }
		err := guardedWrite(context.Background(), gl, testRepo, "doc.md", "doc.md", "", "msg", update)
		if err == nil || !strings.Contains(err.Error(), "changed by someone else") {
			t.Fatalf("err = %v", err)
		}
		if f.content != "theirs" {
			t.Errorf("their change was overwritten: %q", f.content)
		}
	})
	t.Run("missing file", func(t *testing.T) {
		f, gl := newFake(t, guardDoc)
		f.exists = false
		err := guardedWrite(context.Background(), gl, testRepo, "doc.md", "doc.md", "", "msg", update)
		if err == nil || !strings.Contains(err.Error(), "file not found") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestCleanRepoPath(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		wantErr  bool
	}{
		{"services/x.md", "services/x.md", false},
		{"./services/../x.md", "x.md", false},
		{"..notes.md", "..notes.md", false},
		{"../etc/passwd", "", true},
		{"a/../../b", "", true},
		{"..", "", true},
		{"/etc/passwd", "", true},
	} {
		got, err := (indexer.RepoConfig{}).ResolvePath(tc.in, true)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("cleanRepoPath(%q) = %q, %v; want %q, err=%v", tc.in, got, err, tc.want, tc.wantErr)
		}
	}
}

func TestIsQueryTimeout(t *testing.T) {
	if !isQueryTimeout(fmt.Errorf("scan: %w", &pgconn.PgError{Code: "57014"})) {
		t.Error("57014 must be a timeout")
	}
	if !isQueryTimeout(fmt.Errorf("scan: %w", context.DeadlineExceeded)) {
		t.Error("deadline must be a timeout")
	}
	if isQueryTimeout(&pgconn.PgError{Code: "2201B"}) { // invalid_regular_expression
		t.Error("bad regex is not a timeout")
	}
}

func TestLookupFailureDropsCredentials(t *testing.T) {
	err := errors.New("http://user:pass@example.org/path?secret=value")
	if got := lookupFailure(err); got != "unknown" {
		t.Errorf("unexpected reason %q", got)
	}
}

func TestCommitEdit_LostReplyIsNotAppliedTwice(t *testing.T) {
	f, gl := newFake(t, guardDoc)
	f.lostReply = true

	err := commitEdit(context.Background(), gl, testRepo, "doc.md", "msg", func(original string) (string, error) {
		return applySectionPatch(original, "append", "# Doc / ## A", "appended once", false)
	})
	if err != nil {
		t.Fatalf("applied commit must count as success, got %v", err)
	}
	if n := strings.Count(f.content, "appended once"); n != 1 || f.commits != 1 {
		t.Errorf("edit applied %d times in %d commits:\n%s", n, f.commits, f.content)
	}
}

func TestGuardedWrite_LostReplyIsSuccess(t *testing.T) {
	t.Run("update", func(t *testing.T) {
		f, gl := newFake(t, guardDoc)
		f.lostReply = true
		err := guardedWrite(context.Background(), gl, testRepo, "doc.md", "doc.md", "", "msg",
			glclient.CommitAction{Action: "update", FilePath: "doc.md", Content: "new"})
		if err != nil || f.content != "new" {
			t.Fatalf("err = %v, content = %q", err, f.content)
		}
	})
	t.Run("delete", func(t *testing.T) {
		f, gl := newFake(t, guardDoc)
		f.lostReply = true
		err := guardedWrite(context.Background(), gl, testRepo, "doc.md", "doc.md", "", "msg",
			glclient.CommitAction{Action: "delete", FilePath: "doc.md"})
		if err != nil || f.exists {
			t.Fatalf("err = %v, exists = %v", err, f.exists)
		}
	})
}

func TestEndStreamsOnShutdown(t *testing.T) {
	streams, end := context.WithCancel(context.Background())
	got := make(chan string, 2)
	h := endStreamsOnShutdown(streams, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			<-r.Context().Done()
			got <- "get ended"
			return
		}
		got <- "post served"
	}))

	done := make(chan struct{})
	go func() {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/mcp", nil))
		close(done)
	}()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if v := <-got; v != "post served" {
		t.Fatalf("got %q", v)
	}
	end()
	<-done
	if v := <-got; v != "get ended" {
		t.Fatalf("got %q", v)
	}
}

func TestReindexerDropsWorkAfterClose(t *testing.T) {
	rx := &reindexer{ctx: context.Background()}
	rx.close()
	ran := false
	rx.spawn(func() { ran = true })
	rx.wg.Wait()
	if ran {
		t.Error("work spawned after close must not run")
	}
}
