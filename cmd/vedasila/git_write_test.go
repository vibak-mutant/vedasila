package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/vibak-mutant/vedasila/internal/gitlab"
	"github.com/vibak-mutant/vedasila/internal/indexer"
)

func TestUniversalGitRefusesEveryWrite(t *testing.T) {
	for _, source := range []string{"git", "atlas_api", "unknown"} {
		t.Run(source, func(t *testing.T) { testSourceRefusesWrites(t, source) })
	}
}

func testSourceRefusesWrites(t *testing.T, source string) {
	idx := indexer.New(nil, nil, nil, []indexer.RepoConfig{{Name: "docs", SourceType: source}})
	req := mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: map[string]any{
		"repo": "docs", "path": "manual.md", "filename": "manual.md", "heading_path": "# Manual",
		"op": "append", "position": "after", "content": "## Change", "commit_message": "edit",
	}}}
	for name, handler := range map[string]server.ToolHandlerFunc{
		"create": createDocumentHandler(nil, idx, nil), "update": updateDocumentHandler(nil, idx, nil),
		"delete": deleteDocumentHandler(nil, idx, nil), "patch": patchSectionHandler(nil, idx, nil),
		"insert": insertSectionHandler(nil, idx, nil),
	} {
		t.Run(name, func(t *testing.T) {
			result, err := handler(t.Context(), req)
			if err != nil || !result.IsError || !strings.Contains(result.Content[0].(mcp.TextContent).Text, "read-only") {
				t.Fatalf("write handler returned %v, %v", result, err)
			}
		})
	}
}

// Existing installations may omit source_type. Both GitLab forms must keep
// the same project, branch and document path for an explicitly enabled editor.
func TestConfiguredGitLabCreatesDocument(t *testing.T) {
	for _, typ := range []string{"", "gitlab"} {
		t.Run("source="+typ, func(t *testing.T) {
			committed := make(chan bool, 1)
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodHead:
					http.NotFound(w, r)
				case http.MethodPost:
					var body struct {
						Branch  string
						Actions []gitlab.CommitAction
					}
					if r.URL.Path != "/api/v4/projects/team/docs/repository/commits" {
						t.Errorf("unexpected GitLab endpoint: %s", r.URL.Path)
					}
					want := gitlab.CommitAction{Action: "create", FilePath: "docs/demo.md", Content: "# Demo"}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Branch != "main" || len(body.Actions) != 1 || body.Actions[0] != want {
						t.Errorf("unexpected GitLab commit: %+v, %v", body, err)
					}
					committed <- true
					w.WriteHeader(http.StatusCreated)
				default:
					http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
				}
			}))
			defer api.Close()
			gl := gitlab.New(api.URL, "fixture")
			idx := indexer.New(nil, nil, gl, []indexer.RepoConfig{{Name: "manual", SourceType: typ, Project: "team/docs", Branch: "main", Path: "docs"}})
			req := mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: map[string]any{"repo": "manual", "path": "demo.md", "content": "# Demo", "commit_message": "Add demo"}}}
			res, err := createDocumentHandler(gl, idx, &reindexer{closing: true})(t.Context(), req)
			if err != nil || res.IsError || len(committed) != 1 {
				t.Fatalf("GitLab create: %+v, %v", res, err)
			}
		})
	}
}
