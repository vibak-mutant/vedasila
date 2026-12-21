package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/vibak-mutant/vedasila/internal/config"
	"github.com/vibak-mutant/vedasila/internal/embedder"
	glclient "github.com/vibak-mutant/vedasila/internal/gitlab"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/store"
)

func TestCorpusFilterCurrentDirectory(t *testing.T) {
	idx := indexer.New(nil, nil, nil, []indexer.RepoConfig{
		{Name: "manual", Path: "team/docs/", Exclude: []string{"team/docs/private"}},
		{Name: "root", Path: "."},
		{Name: "model", SourceType: "atlas_api", Path: "ignored"},
	})
	filter := corpusFilter(idx, "", store.ScopeAll)
	for _, tc := range []struct {
		repo, path string
		want       bool
	}{
		{"manual", "team/docs/docs/index.md", true},
		{"manual", "team/docs-old/index.md", false},
		{"manual", "team/docs", false},
		{"manual", "team/docs/private/index.md", false},
		{"manual", "previous/index.md", false},
		{"root", "previous/index.md", true},
		{"model", "services/api.md", true},
	} {
		if got := filter.Matches(tc.repo, tc.path); got != tc.want {
			t.Errorf("Matches(%q, %q) = %t, want %t", tc.repo, tc.path, got, tc.want)
		}
	}
}

// Both files are real. Guessing whether to strip a repeated directory could
// edit the wrong file even when the GitLab commit precondition succeeds.
func TestSearchToPatchNestedFiles(t *testing.T) {
	ctx := t.Context()
	repo := indexer.RepoConfig{Name: "manual", Project: "sample/manual", Branch: "main", Path: "docs"}
	files := map[string]string{
		"docs/x.md":      "# Guide\n\nouter",
		"docs/docs/x.md": "# Guide\n\ninner",
	}
	var mu sync.Mutex
	var commits []glclient.CommitAction
	git := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/raw"):
			_, path, _ := strings.Cut(r.URL.Path, "/files/")
			path = strings.TrimSuffix(path, "/raw")
			if body, ok := files[path]; ok {
				w.Header().Set("X-Gitlab-Last-Commit-Id", "version-"+path)
				fmt.Fprint(w, body)
				return
			}
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/repository/commits"):
			var payload struct {
				Actions []glclient.CommitAction `json:"actions"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			commits = append(commits, payload.Actions...)
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id":"updated"}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer git.Close()
	tei := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "[[1,0]]")
	}))
	defer tei.Close()
	st := store.NewMemoryStore()
	for path, body := range files {
		if err := st.Insert(ctx, repo.Name, []store.Document{{Path: path, Text: body, Vector: []float32{1, 0}, Hash: path}}); err != nil {
			t.Fatal(err)
		}
	}
	gl := glclient.New(git.URL, "fixture")
	idx := indexer.New(nil, st, gl, []indexer.RepoConfig{repo})
	searcher := newSearcher(t, st, "")
	searcher.emb = embedder.New(embedder.Options{BaseURL: tei.URL, Backend: embedder.BackendTEI, MaxDim: 2})
	s := newMCPServer(config.Config{EnableGitLabWrites: true}, searcher, gl, idx, &reindexer{closing: true})
	srv := httptest.NewServer(server.NewStreamableHTTPServer(s))
	defer srv.Close()
	c, err := connectSmokeMCP(ctx, srv.URL, "fixture", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	call := func(name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		result, err := c.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: name, Arguments: args}})
		if err != nil || result.IsError {
			t.Fatalf("%s failed: %v, %+v", name, err, result)
		}
		return result
	}
	hits := call("search_documents", map[string]any{"repo": repo.Name, "query": "Guide", "mode": "fast", "k": 2})
	var reply struct {
		Results []struct{ Repo, Path, Filename string }
	}
	raw, err := json.Marshal(hits.StructuredContent)
	if err != nil || json.Unmarshal(raw, &reply) != nil || len(reply.Results) != 2 {
		t.Fatalf("search results: %s", raw)
	}
	labels := strings.Split(hits.Content[0].(mcp.TextContent).Text, "Repo: "+repo.Name+" | File: **")
	if len(labels) != 3 {
		t.Fatalf("expected two file labels, got %d", len(labels)-1)
	}
	for i, hit := range reply.Results {
		if hit.Filename == "" || repo.Path+"/"+hit.Filename != hit.Path || hit.Repo != repo.Name {
			t.Fatalf("unexpected citation: %+v", hit)
		}
		label, _, ok := strings.Cut(labels[i+1], "**\n")
		if !ok || label != hit.Filename {
			t.Fatalf("file label %q does not match %+v", label, hit)
		}
		filename := hit.Filename
		if i == 0 {
			filename = label
		}
		call("patch_section", map[string]any{"repo": hit.Repo, "filename": filename, "heading_path": "# Guide", "op": "append", "content": "added", "commit_message": "Extend guide"})
		mu.Lock()
		saved := append([]glclient.CommitAction(nil), commits...)
		mu.Unlock()
		if len(saved) != i+1 {
			t.Fatalf("got %d commits after patch %d", len(saved), i+1)
		}
		edit := saved[i]
		if edit.FilePath != hit.Path || edit.Action != "update" || edit.LastCommitID != "version-"+hit.Path || edit.Content != files[hit.Path]+"\n\nadded" {
			t.Fatalf("wrong edit: %+v", edit)
		}
	}
	if reply.Results[0].Path == reply.Results[1].Path {
		t.Fatal("second file missing")
	}
}
