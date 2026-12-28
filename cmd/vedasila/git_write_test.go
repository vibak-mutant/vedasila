package main

import (
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/vibak-mutant/vedasila/internal/indexer"
)

// Sources without write support refuse every tool.
func TestSourcesRefuseUnsupportedWrites(t *testing.T) {
	for _, source := range []string{"atlas_api", "unknown"} {
		t.Run(source, func(t *testing.T) { testSourceRefusesWrites(t, source) })
	}
}

func testSourceRefusesWrites(t *testing.T, source string) {
	idx := indexer.New(nil, nil, []indexer.RepoConfig{{Name: "docs", SourceType: source}})
	req := mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: map[string]any{
		"repo": "docs", "path": "manual.md", "filename": "manual.md", "heading_path": "# Manual",
		"op": "append", "position": "after", "content": "## Change", "commit_message": "edit", "expected_revision": "0000",
	}}}
	for name, handler := range map[string]server.ToolHandlerFunc{
		"create": createDocumentHandler(idx, nil), "update": updateDocumentHandler(idx, nil),
		"delete": deleteDocumentHandler(idx, nil), "patch": patchSectionHandler(idx, nil),
		"insert": insertSectionHandler(idx, nil),
	} {
		t.Run(name, func(t *testing.T) {
			result, err := handler(t.Context(), req)
			if err != nil || !result.IsError || !strings.Contains(result.Content[0].(mcp.TextContent).Text, "read-only") {
				t.Fatalf("write handler returned %v, %v", result, err)
			}
		})
	}
}

// An actor name taken from a token must not add trailers of its own.
func TestCommitTrailerIsOneLine(t *testing.T) {
	got := annotateCommit("Change\n", "eve\r\nSigned-off-by: someone")
	if got != "Change\n\nmcp-actor: eve Signed-off-by: someone" {
		t.Fatalf("message = %q", got)
	}
}

// Existing installations may omit source_type, which means git.
func TestOmittedSourceTypeCreatesDocument(t *testing.T) {
	f := newRepoFixture(t, indexer.RepoConfig{Name: "manual", URL: fixtureURL, Branch: "main", Path: "docs"},
		map[string]string{"docs/first.md": "# First\n"})
	failed, text := f.call(createDocumentHandler(f.idx, &reindexer{closing: true}),
		map[string]any{"repo": "manual", "path": "demo.md", "content": "# Demo", "commit_message": "Add demo"})
	requireWritten(t, failed, text, "created")
	f.requireFile("docs/demo.md", "# Demo")
}

// Removing the last file of the configured directory removes the path. The
// poll then fails, and creating a document brings the path back.
func TestGitDeleteLastFileOfConfiguredPath(t *testing.T) {
	f := newPushFixture(t, map[string]string{guide: guideFirst, "outside.md": "# Outside\n"})
	if r := f.idx.IndexRepo(t.Context(), f.repo, false); r.Err != nil {
		t.Fatal(r.Err)
	}
	indexed := func() map[string]string {
		t.Helper()
		files, err := f.st.GetTracking(t.Context(), f.repo.Name)
		if err != nil {
			t.Fatal(err)
		}
		return files
	}
	name := strings.TrimPrefix(guide, "docs/")
	failed, text := f.delete(name, blob(guideFirst))
	requireWritten(t, failed, text, "deleted")
	f.rx.close()
	if r := f.idx.IndexRepo(t.Context(), f.repo, false); r.Err == nil || indexed()[guide] != blob(guideFirst) {
		t.Fatalf("poll without the path: %+v, index %v", r, indexed())
	}
	failed, text = f.create("fresh.md", freshDoc)
	requireWritten(t, failed, text, "created")
	if r := f.idx.IndexRepo(t.Context(), f.repo, false); r.Err != nil {
		t.Fatal(r.Err)
	}
	if got := indexed(); len(got) != 1 || got["docs/fresh.md"] != blob(freshDoc) {
		t.Fatalf("index after the path returned: %v", got)
	}
}
