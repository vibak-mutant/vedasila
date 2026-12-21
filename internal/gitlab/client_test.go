package gitlab

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestTreeExclusions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"type":"blob","path":"docs/private/a.md"},{"type":"blob","path":"docs/private-b/a.md"}]`))
	}))
	defer srv.Close()
	c := New(srv.URL, "tok")
	for _, suffix := range []string{"", "/", "/*", "/**"} {
		rows, err := c.ListTree(t.Context(), "p", "main", "docs", nil, []string{"docs/private" + suffix})
		if err != nil || len(rows) != 1 || rows[0].Path != "docs/private-b/a.md" {
			t.Errorf("suffix %q: %v %v", suffix, rows, err)
		}
	}
	for _, bad := range []string{"", "/", "../foo", "docs//x", "docs/*.md", "docs/private?", "./docs"} {
		if _, err := c.ListTree(t.Context(), "p", "main", "docs", nil, []string{bad}); err == nil {
			t.Errorf("accepted invalid exclude %q", bad)
		}
	}
	srv.Close()
	if err := c.CommitFiles(t.Context(), "CANARY", "main", "msg", nil); err == nil || strings.Contains(err.Error(), "CANARY") {
		t.Fatal("failed to redact transport error")
	}
}

func TestTreePagination(t *testing.T) {
	const link = `<https://example.org/tree?page_token=cursor>; rel="next"`
	const entry = `[{"type":"blob","path":"docs/a.md","id":"x"}]`
	for _, mode := range []string{"complete", "null", "tail", "invalid-link", "duplicate", "empty-page", "lost", "loop"} {
		t.Run(mode, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page_token") == "" {
					w.Header().Set("Link", link)
					w.Write([]byte(entry))
					return
				}
				switch mode {
				case "null":
					w.Write([]byte("null"))
					return
				case "tail":
					w.Write([]byte("[]{}"))
					return
				case "invalid-link":
					w.Header().Set("Link", `<https://example.org/tree>; rel="next"`)
				case "duplicate":
					w.Header().Set("Link", link+", "+link)
				case "empty-page":
					w.Header().Set("Link", strings.Replace(link, "cursor", "nextcursor", 1))
					w.Write([]byte("[]"))
					return
				case "lost":
					w.Header().Set("X-Next-Page", "3")
				case "loop":
					w.Header().Set("Link", link)
				case "complete":
					w.Header().Set("Link", `<https://example.org/next/tree>; rel="prev"`)
				}
				w.Write([]byte(strings.Replace(entry, "a.md", "b.md", 1)))
			}))
			defer srv.Close()
			rows, err := New(srv.URL, "fixture").ListTree(t.Context(), "p", "main", "docs", nil, nil)
			if mode == "complete" {
				if err != nil || len(rows) != 2 {
					t.Fatalf("lost page: %v %v", rows, err)
				}
			} else if err == nil || len(rows) != 0 {
				t.Fatalf("accepted partial tree: %v %v", rows, err)
			}
		})
	}
}

func TestRedirectPolicy(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("cross-origin request")
	}))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/moved":
			if r.Method != http.MethodGet || r.Header.Get("PRIVATE-TOKEN") != "tok" {
				t.Error("expected authenticated read only")
			}
			_, _ = w.Write([]byte("ok"))
		case r.URL.Query().Get("ref") == "local" || r.Method == http.MethodPost:
			http.Redirect(w, r, "/moved", http.StatusTemporaryRedirect)
		default:
			http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
		}
	}))
	defer srv.Close()
	c := New(srv.URL, "tok")
	ctx := context.Background()
	if b, err := c.GetFileRaw(ctx, "p", "x", "local"); err != nil || string(b) != "ok" {
		t.Fatalf("same-origin read failed: %v", err)
	}
	if _, err := c.GetFileRaw(ctx, "p", "x", "main"); err == nil || !strings.Contains(err.Error(), "307") {
		t.Fatalf("cross-origin redirect: %v", err)
	}
	if err := c.CommitFiles(ctx, "p", "main", "msg", nil); err == nil || !strings.Contains(err.Error(), "307") {
		t.Fatalf("write redirect: %v", err)
	}
}

func TestUpstreamErrorPrivacy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "private-marker", http.StatusBadRequest)
	}))
	defer srv.Close()
	c := New(srv.URL, "tok")
	ctx := context.Background()
	_, raw := c.GetFileRaw(ctx, "p", "x", "main")
	_, head := c.GetLatestCommitSHA(ctx, "p", "main")
	write := c.CommitFiles(ctx, "p", "main", "msg", nil)
	for _, err := range []error{raw, head, write} {
		if err == nil || strings.Contains(err.Error(), "private-marker") || !strings.Contains(err.Error(), "400") {
			t.Errorf("expected status only, got %v", err)
		}
	}
}

func TestGetFileForEdit_ReturnsLastCommitID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "tok" {
			t.Errorf("missing token header")
		}
		w.Header().Set("X-Gitlab-Last-Commit-Id", "abc123")
		_, _ = w.Write([]byte("# Doc\n"))
	}))
	defer srv.Close()

	f, err := New(srv.URL, "tok").GetFileForEdit(context.Background(), "g/p", "docs/a.md", "main")
	if err != nil {
		t.Fatal(err)
	}
	if string(f.Content) != "# Doc\n" || f.LastCommitID != "abc123" {
		t.Errorf("got %q / %q", f.Content, f.LastCommitID)
	}
}

func TestGetFileForEdit_MissingLastCommitHeaderIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("x"))
	}))
	defer srv.Close()

	if _, err := New(srv.URL, "tok").GetFileForEdit(context.Background(), "g/p", "a.md", "main"); err == nil {
		t.Fatal("expected error without X-Gitlab-Last-Commit-Id")
	}
}

func TestSizeLimit_EditRefusesRawTruncates(t *testing.T) {
	for _, tc := range []struct {
		name     string
		size     int
		editErr  bool
		rawBytes int
	}{
		{"exactly limit", MaxFileSize, false, MaxFileSize},
		{"one over limit", MaxFileSize + 1, true, MaxFileSize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := strings.Repeat("a", tc.size)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Gitlab-Last-Commit-Id", "c1")
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()
			c := New(srv.URL, "tok")

			_, err := c.GetFileForEdit(context.Background(), "g/p", "big.md", "main")
			if got := errors.Is(err, ErrFileTooLarge); got != tc.editErr {
				t.Errorf("GetFileForEdit ErrFileTooLarge = %v, want %v (err=%v)", got, tc.editErr, err)
			}
			raw, err := c.GetFileRaw(context.Background(), "g/p", "big.md", "main")
			if err != nil {
				t.Fatalf("GetFileRaw: %v", err)
			}
			if len(raw) != tc.rawBytes {
				t.Errorf("GetFileRaw len = %d, want %d", len(raw), tc.rawBytes)
			}
		})
	}
}

func TestDoGet_RetriesServerErrorsNotClientErrors(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		wantCalls int32
	}{
		{"503 retried", http.StatusServiceUnavailable, getRetries},
		{"429 retried", http.StatusTooManyRequests, getRetries},
		{"404 not retried", http.StatusNotFound, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()

			_, _ = New(srv.URL, "tok").GetFileRaw(context.Background(), "g/p", "a.md", "main")
			if got := calls.Load(); got != tc.wantCalls {
				t.Errorf("calls = %d, want %d", got, tc.wantCalls)
			}
		})
	}
}

func TestDoGet_RecoversAfterTransientError(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	data, err := New(srv.URL, "tok").GetFileRaw(context.Background(), "g/p", "a.md", "main")
	if err != nil || string(data) != "ok" {
		t.Fatalf("got %q, %v", data, err)
	}
}

func TestCommitFiles_SendsLastCommitIDAndTypesErrors(t *testing.T) {
	var got struct {
		Actions []CommitAction `json:"actions"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"You are attempting to update a file that has changed since you started editing it."}`))
	}))
	defer srv.Close()

	err := New(srv.URL, "tok").CommitFiles(context.Background(), "g/p", "main", "msg", []CommitAction{
		{Action: "update", FilePath: "a.md", Content: "x", LastCommitID: "c1"},
	})
	var ce *CommitError
	if !errors.As(err, &ce) || ce.Status != http.StatusBadRequest {
		t.Fatalf("err = %v, want *CommitError 400", err)
	}
	if len(got.Actions) != 1 || got.Actions[0].LastCommitID != "c1" {
		t.Errorf("last_commit_id not sent: %+v", got.Actions)
	}
}

func TestFileLastCommit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			t.Errorf("method = %s, want HEAD", r.Method)
		}
		if strings.Contains(r.URL.EscapedPath(), "missing") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("X-Gitlab-Last-Commit-Id", "c9")
	}))
	defer srv.Close()
	c := New(srv.URL, "tok")

	id, ok, err := c.FileLastCommit(context.Background(), "g/p", "a.md", "main")
	if err != nil || !ok || id != "c9" {
		t.Errorf("existing: %q %v %v", id, ok, err)
	}
	_, ok, err = c.FileLastCommit(context.Background(), "g/p", "missing.md", "main")
	if err != nil || ok {
		t.Errorf("missing: %v %v", ok, err)
	}
}
