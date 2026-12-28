package main

import (
	"context"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/vibak-mutant/vedasila/internal/catalog"
	"github.com/vibak-mutant/vedasila/internal/config"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
	"github.com/vibak-mutant/vedasila/internal/store"
)

type anyEditor struct{}

func (anyEditor) CanEdit(personalkey.Owner) bool                       { return true }
func (anyEditor) CheckEditor(context.Context, personalkey.Owner) error { return nil }

var catalogEditor = personalkey.Owner{Issuer: "https://id.example.org", Subject: "editor"}

// catalogFixture is an MCP server whose sources come from a catalog.
type catalogFixture struct {
	*workspaceFixture
	catalog *catalog.Service
}

func implicitRepo(name, folder string, order int) indexer.RepoConfig {
	return indexer.RepoConfig{Name: name, SourceType: "git", URL: fixtureURL, Branch: "main", Path: folder, ClientRoot: folder,
		Extensions: []string{".md"}, WorkspaceID: catalog.DefaultID, WorkspaceName: catalog.DefaultName,
		WorkspaceUnnamed: true, SharedIndex: true, SourceOrder: order}
}

func newCatalogFixture(t *testing.T, static []indexer.RepoConfig) *catalogFixture {
	t.Helper()
	files := map[string]string{}
	for _, folder := range []string{"docs", "runbooks", "added"} {
		files[folder+"/"+clusterFile] = clusterDoc(folder)
	}
	base := newRepoFixture(t, implicitRepo("knowledge-base", "docs", 0), files)

	service := catalog.New(catalog.Options{Store: store.NewMemoryCatalog(), Static: static, Editors: anyEditor{}})
	sources, err := service.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	emb := base.useSources(sources)
	connectCatalog(service, base.idx)
	f := &catalogFixture{workspaceFixture: &workspaceFixture{pushFixture: base}, catalog: service}
	f.searcher = &fusionSearcher{emb: emb, st: base.st, pool: 50, headingPool: 20}
	f.index()
	c, err := client.NewInProcessClient(newMCPServer(config.Config{EnableWrites: true}, f.searcher, base.idx, base.rx))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.mcp = c
	f.instructions() // a session starts with the initialization
	return f
}

func (f *catalogFixture) index() {
	f.t.Helper()
	for _, repo := range f.idx.Repos() {
		if result := f.idx.IndexRepo(f.t.Context(), repo, false); result.Err != nil {
			f.t.Fatalf("index %s: %v", repo.Name, result.Err)
		}
	}
}

func (f *catalogFixture) instructions() string {
	f.t.Helper()
	result, err := f.mcp.Initialize(f.t.Context(), mcp.InitializeRequest{})
	if err != nil {
		f.t.Fatal(err)
	}
	return result.Instructions
}

func (f *catalogFixture) answers(name string, args map[string]any, want ...string) string {
	f.t.Helper()
	result, text := f.tool(name, args)
	if result.IsError {
		f.t.Errorf("%s %v: %s", name, args, text)
	}
	for _, part := range want {
		if !strings.Contains(text, part) {
			f.t.Errorf("%s %v: missing %q in %q", name, args, part, text)
		}
	}
	return text
}

func TestSoleWorkspaceChecksTheArgumentsOfIndexing(t *testing.T) {
	static := []indexer.RepoConfig{implicitRepo("knowledge-base", "docs", 0), implicitRepo("runbooks", "runbooks", 1)}
	f := newCatalogFixture(t, static)
	maintenance, err := client.NewInProcessClient(newMCPServer(config.Config{EnableMaintenance: true}, f.searcher, f.idx, f.rx))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = maintenance.Close() })
	if err := maintenance.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.mcp = maintenance
	f.instructions()

	both := `"repos":["knowledge-base","runbooks"]`
	f.answers("index_documents", nil, both)
	f.answers("index_documents", map[string]any{"all_workspaces": true}, both)
	f.answers("index_documents", map[string]any{"all_workspaces": false}, both)
	f.answers("index_documents", map[string]any{"workspace": catalog.DefaultID}, both)
	f.answers("index_documents", map[string]any{"repo": "runbooks"}, `"repos":["runbooks"]`)
	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"all_workspaces": "true"}, "must be a boolean"},
		{map[string]any{"all_workspaces": nil}, "must be a boolean"},
		{map[string]any{"all_workspaces": true, "repo": "runbooks"}, "cannot be combined"},
		{map[string]any{"all_workspaces": true, "workspace": catalog.DefaultID}, "cannot be combined"},
		{map[string]any{"all_workspaces": false, "repo": "absent"}, "unknown repo"},
		{map[string]any{"workspace": catalog.DefaultID, "repo": "absent"}, "unknown repo"},
		{map[string]any{"repo": "absent"}, "unknown repo"},
		{map[string]any{"repo": 7}, "repo must be"},
		{map[string]any{"repo": nil}, "repo must be"},
		{map[string]any{"repo": []string{"runbooks"}, "force_reindex": true}, "repo must be"},
		{map[string]any{"force_reindex": "true"}, "force_reindex must be a boolean"},
		{map[string]any{"force_reindex": nil}, "force_reindex must be a boolean"},
		{map[string]any{"force_reindex": 1, "repo": "runbooks"}, "force_reindex must be a boolean"},
		{map[string]any{"force_reindex": "yes", "workspace": catalog.DefaultID}, "force_reindex must be a boolean"},
		{map[string]any{"repo": false, "all_workspaces": true}, "repo must be"},
		{map[string]any{"workspace": 1}, "workspace must be"},
	} {
		result, text := f.tool("index_documents", tc.args)
		if !result.IsError || !strings.Contains(text, tc.want) || strings.Contains(text, "accepted") {
			t.Errorf("%v: %s", tc.args, text)
		}
	}
}

func TestSoleWorkspaceNeedsNoChoiceUntilThereIsAnother(t *testing.T) {
	static := []indexer.RepoConfig{implicitRepo("knowledge-base", "docs", 0), implicitRepo("runbooks", "runbooks", 1)}
	f := newCatalogFixture(t, static)

	if got := f.instructions(); !strings.Contains(got, "There is one now") {
		t.Errorf("instructions of one workspace: %q", got)
	}
	f.answers("list_workspaces", nil, "default", "knowledge-base", "runbooks")
	// As earlier releases: the named default among several sources, no labels.
	document := map[string]any{"filename": clusterFile}
	f.answers("get_document", document, "Quartz access of docs.")
	for _, args := range []map[string]any{nil, {"workspace": catalog.DefaultID}, {"all_workspaces": true}} {
		text := f.answers("search_documents", merged(map[string]any{"query": "quartz access"}, args), "knowledge-base", "runbooks")
		if strings.Contains(text, "Workspace:") {
			t.Errorf("labelled: %s", text)
		}
	}
	if result, text := f.tool("search_documents", map[string]any{"query": "x", "workspace": "beta"}); !result.IsError {
		t.Errorf("unknown workspace: %s", text)
	}

	source, err := f.catalog.Create(t.Context(), catalogEditor, catalog.Request{ID: "one", Name: "Added", URL: fixtureURL, Branch: "main", Folder: "added"})
	if err != nil {
		t.Fatal(err)
	}
	f.index()

	if got := f.instructions(); strings.Contains(got, "There is one now") {
		t.Errorf("instructions of two workspaces: %q", got)
	}
	f.answers("list_workspaces", nil, "Added", "default", source)
	f.answers("search_documents", map[string]any{"query": "quartz access", "workspace": "added"}, source)
	f.answers("get_document", merged(document, map[string]any{"workspace": "added"}), "Quartz access of added.")
	for name, args := range map[string]map[string]any{
		"search_documents": {"query": "quartz access"},
		"get_document":     document,
	} {
		if result, text := f.tool(name, args); !result.IsError || !strings.Contains(text, "several workspaces") {
			t.Errorf("%s without a choice: %s", name, text)
		}
	}
	// An old source stays addressable by name.
	f.answers("get_document", merged(document, map[string]any{"repo": "runbooks"}), "Quartz access of runbooks.")

	// An edit reaches exactly its folder.
	f.answers("update_document", map[string]any{"workspace": "added", "path": clusterFile, "content": "# Changed\n",
		"expected_revision": blob(clusterDoc("added")), "commit_message": "Change document"})
	for folder, want := range map[string]string{"added": "# Changed\n", "docs": clusterDoc("docs"), "runbooks": clusterDoc("runbooks")} {
		if got := f.run(f.remote, "show", "main:"+folder+"/"+clusterFile); strings.TrimSpace(got) != strings.TrimSpace(want) {
			t.Errorf("%s holds %q", folder, got)
		}
	}
}

func TestEmptyInstallationOverMCP(t *testing.T) {
	f := newCatalogFixture(t, nil)
	f.answers("list_workspaces", nil, "default")
	f.answers("search_documents", map[string]any{"query": "quartz access"})
	f.answers("list_documents", nil)
	if result, text := f.tool("get_document", map[string]any{"filename": clusterFile}); !result.IsError {
		t.Errorf("document of nothing: %s", text)
	}

	source, err := f.catalog.Create(t.Context(), catalogEditor, catalog.Request{ID: "one", Name: "Handbook", URL: fixtureURL, Branch: "main", Folder: "docs"})
	if err != nil {
		t.Fatal(err)
	}
	f.index()
	f.answers("list_workspaces", nil, "Handbook", "default", source)
	f.answers("search_documents", map[string]any{"query": "quartz access"}, source)
	f.answers("get_document", map[string]any{"filename": clusterFile}, "Quartz access of docs.")
}
