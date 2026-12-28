package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/vibak-mutant/vedasila/internal/embedder"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/sourcetree"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// The MCP handlers over a real clone: a stale pin is refused without any
// document text, and an oversized file is returned truncated and marked.
func TestGitReadHandlers(t *testing.T) {
	tmp := t.TempDir()
	work := filepath.Join(tmp, "work")
	t.Setenv("HOME", tmp)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CACHE_DIR", filepath.Join(tmp, "clones"))
	t.Setenv("GIT_FIXTURE", work)
	t.Setenv("GIT_SSH_VARIANT", "ssh")
	if err := os.WriteFile(filepath.Join(tmp, "ssh"), []byte("#!/bin/sh\nexec git-upload-pack \"$GIT_FIXTURE\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tmp+string(os.PathListSeparator)+os.Getenv("PATH"))
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = work
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", args[0], err, out)
		}
	}
	commit := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		git("add", "-A")
		git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.org", "commit", "-qm", "change")
	}
	if err := os.Mkdir(work, 0700); err != nil {
		t.Fatal(err)
	}
	git("init", "-q", "--initial-branch=main")
	const first = "# Manual\n\n## Gauge\n\nSeven divisions.\n"
	const second = "# Manual\n\n## Gauge\n\nNine divisions.\n"
	commit("manual.md", first)

	large := strings.Repeat("a", sourcetree.MaxFileSize+1)
	commit("large.txt", large)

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
	defer embedding.Close()
	repo := indexer.RepoConfig{Name: "docs", SourceType: "git", URL: "ssh://git@fixture.example/repo", Branch: "main"}
	st := store.NewMemoryStore()
	idx := indexer.New(embedder.New(embedder.Options{Backend: embedder.BackendTEI, BaseURL: embedding.URL}), st, []indexer.RepoConfig{repo})
	// The oversized file is not indexed, so the pass reports it as failed.
	sync := func() {
		t.Helper()
		if res := idx.IndexRepo(t.Context(), repo, false); res.Err != nil && res.Message != "1 file(s) failed to index" {
			t.Fatalf("index: %+v", res)
		}
	}
	call := func(handler server.ToolHandlerFunc, args map[string]any) (bool, string) {
		t.Helper()
		result, err := handler(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: args}})
		if err != nil || len(result.Content) != 1 {
			t.Fatalf("handler: %v %v", result, err)
		}
		return result.IsError, result.Content[0].(mcp.TextContent).Text
	}
	get, read := getDocumentHandler(idx), readSectionHandler(st, idx)
	sync()

	cited := map[string]any{"repo": "docs", "filename": "manual.md", "heading_path": "# Manual / ## Gauge", "expected_revision": indexer.GitBlobID([]byte(first), 40)}
	if failed, text := call(read, cited); failed || !strings.Contains(text, "Seven divisions.") {
		t.Fatalf("cited read: %v %q", failed, text)
	}
	commit("manual.md", second)
	sync()
	failed, text := call(read, cited)
	if !failed || !strings.Contains(text, "stale reference") || strings.Contains(text, "divisions") {
		t.Fatalf("stale read: %v %q", failed, text)
	}

	failed, text = call(get, map[string]any{"repo": "docs", "filename": "large.txt"})
	header, body, _ := strings.Cut(text, "\n---\n")
	if failed || !strings.Contains(header, "TRUNCATED to the first 2097152 bytes") || body != large[:sourcetree.MaxFileSize] {
		t.Fatalf("large document: %v %q, %d bytes", failed, header, len(body))
	}
}
