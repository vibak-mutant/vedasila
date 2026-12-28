package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vibak-mutant/vedasila/internal/indexer"
)

var testRepo = indexer.RepoConfig{Name: "knowledge-base", SourceType: "git", URL: fixtureURL, Branch: "main"}

// newDocFixture serves files from the root of a remote as testRepo.
func newDocFixture(t *testing.T, files map[string]string) *pushFixture {
	t.Helper()
	return newRepoFixture(t, testRepo, files)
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
