package main

import (
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/vibak-mutant/vedasila/internal/config"
	glclient "github.com/vibak-mutant/vedasila/internal/gitlab"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/store"
)

const patchDoc = `# Monitoring

## Logs

Old table.

### Loki

Loki text.

### Retention

Retention text.

## Metrics

Metrics text.
`

func TestApplySectionPatch_ReplaceRefusesToDropSubsections(t *testing.T) {
	_, err := applySectionPatch(patchDoc, "replace", "# Monitoring / ## Logs", "## Logs\n\nNew table.\n", false)
	var lost *subsectionsLostError
	if !errors.As(err, &lost) {
		t.Fatalf("err = %v, want *subsectionsLostError", err)
	}
	msg := err.Error()
	for _, want := range []string{
		"# Monitoring / ## Logs / ### Loki",
		"# Monitoring / ## Logs / ### Retention",
		"replace_body",
		"drop_children=true",
		"Nothing was committed",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error message lacks %q:\n%s", want, msg)
		}
	}
}

func TestApplySectionPatch_ReplaceWithDropChildren(t *testing.T) {
	result, err := applySectionPatch(patchDoc, "replace", "# Monitoring / ## Logs", "## Logs\n\nNew table.\n", true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(result, "### Loki") || strings.Contains(result, "### Retention") {
		t.Errorf("subsections must be deleted with drop_children=true:\n%s", result)
	}
	if !strings.Contains(result, "New table.") || !strings.Contains(result, "## Metrics") {
		t.Errorf("unexpected result:\n%s", result)
	}
}

func TestApplySectionPatch_ReplaceKeepingSubsectionsPasses(t *testing.T) {
	content := "## Logs\n\nNew table.\n\n### Loki\n\nNew loki.\n\n### Retention\n\nRetention text.\n"
	result, err := applySectionPatch(patchDoc, "replace", "# Monitoring / ## Logs", content, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result, "New loki.") {
		t.Errorf("unexpected result:\n%s", result)
	}
}

func TestApplySectionPatch_ReplaceBodyKeepsSubsections(t *testing.T) {
	result, err := applySectionPatch(patchDoc, "replace_body", "# Monitoring / ## Logs", "New table.", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"## Logs\n\nNew table.\n\n### Loki", "Loki text.", "### Retention", "Retention text.", "## Metrics"} {
		if !strings.Contains(result, want) {
			t.Errorf("result lacks %q:\n%s", want, result)
		}
	}
	if strings.Contains(result, "Old table.") {
		t.Error("old body must be replaced")
	}
}

func TestApplySectionPatch_UnknownOp(t *testing.T) {
	if _, err := applySectionPatch(patchDoc, "upsert", "# Monitoring", "x", false); err == nil {
		t.Fatal("expected error for unknown op")
	}
}

func newPatchSectionMCP(t *testing.T, gl *glclient.Client) *client.Client {
	t.Helper()
	st := store.NewMemoryStore()
	idx := indexer.New(nil, st, gl, []indexer.RepoConfig{testRepo})
	rx := &reindexer{closing: true}
	mcpServer := newMCPServer(config.Config{EnableGitLabWrites: true}, &fusionSearcher{st: st}, gl, idx, rx)
	httpServer := httptest.NewServer(server.NewStreamableHTTPServer(mcpServer))
	t.Cleanup(httpServer.Close)
	c, err := connectSmokeMCP(t.Context(), httpServer.URL, "fixture", httpServer.Client())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func callPatchSection(t *testing.T, c *client.Client, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	result, err := c.CallTool(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "patch_section", Arguments: args}})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestPatchSectionMCPContract(t *testing.T) {
	var gitLabRequests atomic.Int32
	gitLab := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gitLabRequests.Add(1)
		http.Error(w, "unexpected GitLab request", http.StatusBadRequest)
	}))
	t.Cleanup(gitLab.Close)
	c := newPatchSectionMCP(t, glclient.New(gitLab.URL, "fixture"))

	tools, err := c.ListTools(t.Context(), mcp.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(tools.Tools, func(tool mcp.Tool) bool { return tool.Name == "patch_section" })
	if i < 0 {
		t.Fatal("tools/list did not advertise patch_section")
	}
	schema := tools.Tools[i].InputSchema
	op, ok := schema.Properties["op"].(map[string]any)
	if !ok || op["type"] != "string" || !slices.Contains(schema.Required, "op") {
		t.Fatalf("patch_section op must be a required string, got %+v", schema)
	}
	if got, want := op["enum"], []any{"replace_body", "replace", "append", "prepend", "delete"}; !reflect.DeepEqual(got, want) {
		t.Errorf("op enum = %v, want %v", got, want)
	}
	if _, ok := op["default"]; ok {
		t.Error("op must not have a default")
	}
	const operationHelp = "Required operation. One of: replace_body, replace, append, prepend, delete."
	if description, _ := op["description"].(string); !strings.Contains(description, operationHelp) {
		t.Errorf("op description = %q, want %q", description, operationHelp)
	}

	const privateValue = "private-fixture-value"
	valid := map[string]any{
		"filename": "doc.md", "heading_path": "# Monitoring / ## Logs", "commit_message": "Update logs",
		"op": "replace_body", "content": "New table.",
	}
	for _, tc := range []struct {
		name, field string
		op          string
		value       any
		omit        bool
	}{
		{name: "op missing", field: "op", omit: true},
		{name: "op null", field: "op", value: nil},
		{name: "op number", field: "op", value: 1},
		{name: "op wrong type", field: "op", value: map[string]any{"private": privateValue}},
		{name: "op empty", field: "op", value: ""},
		{name: "op unknown", field: "op", value: privateValue},
		{name: "filename missing", field: "filename", omit: true},
		{name: "heading path null", field: "heading_path", value: nil},
		{name: "commit message missing", field: "commit_message", omit: true},
		{name: "replace_body content missing", field: "content", omit: true},
		{name: "replace_body content empty", field: "content", value: ""},
		{name: "replace content missing", op: "replace", field: "content", omit: true},
		{name: "replace content empty", op: "replace", field: "content", value: ""},
		{name: "append content missing", op: "append", field: "content", omit: true},
		{name: "append content empty", op: "append", field: "content", value: ""},
		{name: "prepend content missing", op: "prepend", field: "content", omit: true},
		{name: "prepend content empty", op: "prepend", field: "content", value: ""},
		{name: "content wrong type", field: "content", value: []string{privateValue}},
		{name: "drop children wrong type", field: "drop_children", value: privateValue},
		{name: "repo null", field: "repo", value: nil},
		{name: "root wrong type", field: "root", value: privateValue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := maps.Clone(valid)
			if tc.op != "" {
				args["op"] = tc.op
			}
			if tc.omit {
				delete(args, tc.field)
			} else {
				args[tc.field] = tc.value
			}
			result := callPatchSection(t, c, args)
			if !result.IsError || len(result.Content) != 1 {
				t.Fatalf("expected an MCP tool error, got %+v", result)
			}
			message := result.Content[0].(mcp.TextContent).Text
			if !strings.Contains(message, "patch_section") || !strings.Contains(message, tc.field) || strings.Contains(message, privateValue) {
				t.Errorf("expected a safe error identifying patch_section and %s, got %q", tc.field, message)
			}
			if n := gitLabRequests.Load(); n != 0 {
				t.Fatalf("invalid request reached GitLab, total calls = %d", n)
			}
		})
	}
}

func TestPatchSectionMCPOperations(t *testing.T) {
	for _, tc := range []struct {
		name, op  string
		content   string
		drop      bool
		competing bool
		wantError string
		want      string
	}{
		{name: "replace body", op: "replace_body", content: "New table.", want: strings.Replace(patchDoc, "Old table.", "New table.", 1)},
		{name: "replace keeps children", op: "replace", content: "## Logs\n\nChanged.\n\n### Loki\n\nLoki text.\n\n### Retention\n\nRetention text.", want: strings.Replace(patchDoc, "Old table.", "Changed.", 1)},
		{name: "replace refuses missing children", op: "replace", content: "## Logs\n\nChanged.", wantError: "drop_children=true", want: patchDoc},
		{name: "replace may explicitly drop children", op: "replace", content: "## Logs\n\nChanged.", drop: true, want: "# Monitoring\n\n## Logs\n\nChanged.\n\n## Metrics\n\nMetrics text.\n"},
		{name: "append", op: "append", content: "After.", want: strings.Replace(patchDoc, "Old table.", "Old table.\n\nAfter.", 1)},
		{name: "prepend", op: "prepend", content: "Before.", want: strings.Replace(patchDoc, "Old table.", "Before.\n\nOld table.", 1)},
		{name: "delete without content", op: "delete", want: "# Monitoring\n\n## Metrics\n\nMetrics text.\n"},
		{name: "delete ignores supplied content", op: "delete", content: "Ignored.", want: "# Monitoring\n\n## Metrics\n\nMetrics text.\n"},
		{name: "preserves concurrent changes", op: "replace_body", content: "New table.", competing: true, want: strings.NewReplacer("Old table.", "New table.", "Metrics text.", "Concurrent metrics edit.").Replace(patchDoc)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, gl := newFake(t, patchDoc)
			if tc.competing {
				fixture.beforeCommit = func(f *fakeGitLab) {
					f.content = strings.Replace(f.content, "Metrics text.", "Concurrent metrics edit.", 1)
					f.commit++
				}
			}
			c := newPatchSectionMCP(t, gl)
			args := map[string]any{
				"filename": "doc.md", "heading_path": "# Monitoring / ## Logs", "commit_message": "Update logs", "op": tc.op,
			}
			if tc.content != "" {
				args["content"] = tc.content
			}
			if tc.drop {
				args["drop_children"] = true
			}
			result := callPatchSection(t, c, args)
			wantCommits := 1
			if tc.wantError != "" {
				wantCommits = 0
				if !result.IsError || !strings.Contains(result.Content[0].(mcp.TextContent).Text, tc.wantError) {
					t.Fatalf("expected MCP tool error containing %q, got %+v", tc.wantError, result)
				}
			} else if result.IsError {
				t.Fatalf("expected successful edit, got %+v", result)
			}
			fixture.mu.Lock()
			defer fixture.mu.Unlock()
			if fixture.commits != wantCommits || fixture.content != tc.want {
				t.Errorf("commits = %d, want %d\ncontent = %q, want %q", fixture.commits, wantCommits, fixture.content, tc.want)
			}
		})
	}
}
