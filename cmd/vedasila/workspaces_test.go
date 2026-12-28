package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/vibak-mutant/vedasila/internal/config"
	"github.com/vibak-mutant/vedasila/internal/embedder"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
	"github.com/vibak-mutant/vedasila/internal/store"
	"github.com/vibak-mutant/vedasila/internal/webui"
)

const clusterFile = "kubernetes/index.md"

// clusterDoc is the same document of every source but for one line.
func clusterDoc(source string) string {
	return "# Cluster\n\n## Access\n\nQuartz access of " + source + ".\n"
}

// workspaceRepos lists the sources in another order than the workspaces do.
func workspaceRepos() []indexer.RepoConfig {
	git := func(name, dir, root, workspace, title string, order, source int) indexer.RepoConfig {
		return indexer.RepoConfig{Name: name, SourceType: "git", URL: fixtureURL, Branch: "main", Path: dir, ClientRoot: root,
			Extensions: []string{".md"}, RemoteID: "clients", WorkspaceID: workspace, WorkspaceName: title, WorkspaceOrder: order, SourceOrder: source}
	}
	return []indexer.RepoConfig{
		git("delta-ops", "clients/delta/handbook", "clients/delta/handbook", "delta", "Delta", 2, 1),
		git("gamma-kb", "clients/gamma/docs", "clients/gamma", "gamma", "Gamma", 1, 0),
		git("delta-infra", "clients/delta/docs", "clients/delta/docs", "delta", "Delta", 2, 0),
		{Name: "gamma-catalog", SourceType: "atlas_api", APIURL: "https://catalog.example.org", WorkspaceID: "gamma", WorkspaceName: "Gamma", WorkspaceOrder: 1, SourceOrder: 1},
		git("beta-kb", "clients/beta/docs", "clients/beta", "beta", "Beta", 0, 0),
	}
}

// useSources replaces the only source of the fixture.
func (f *pushFixture) useSources(repos []indexer.RepoConfig) *embedder.Embedder {
	f.t.Helper()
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
	f.t.Cleanup(embedding.Close)
	emb := embedder.New(embedder.Options{Backend: embedder.BackendTEI, BaseURL: embedding.URL})
	f.idx = indexer.New(emb, f.st, repos)
	f.idx.CommitAuthor = indexer.Signature{Name: "Docs Bot", Email: "bot@example.org"}
	f.rx = &reindexer{ctx: f.t.Context(), idx: f.idx, ready: new(atomic.Bool)}
	f.t.Cleanup(f.rx.close)
	return emb
}

type workspaceFixture struct {
	*pushFixture
	searcher *fusionSearcher
	mcp      *client.Client
}

func newWorkspaceFixture(t *testing.T, repos []indexer.RepoConfig) *workspaceFixture {
	t.Helper()
	files := map[string]string{}
	for _, repo := range workspaceRepos() {
		if repo.IsGit() {
			files[repo.Path+"/"+clusterFile] = clusterDoc(repo.Name)
		}
	}
	f := &workspaceFixture{pushFixture: newRepoFixture(t, workspaceRepos()[0], files)}
	emb := f.useSources(repos)
	for _, repo := range repos {
		if !repo.IsGit() {
			continue
		}
		if result := f.idx.IndexRepo(t.Context(), repo, false); result.Err != nil {
			t.Fatalf("index %s: %v", repo.Name, result.Err)
		}
	}
	f.searcher = &fusionSearcher{emb: emb, st: f.st, pool: 50, headingPool: 20}
	c, err := client.NewInProcessClient(newMCPServer(config.Config{EnableWrites: true, EnableMaintenance: true}, f.searcher, f.idx, f.rx))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Initialize(t.Context(), mcp.InitializeRequest{}); err != nil {
		t.Fatal(err)
	}
	f.mcp = c
	return f
}

func (f *workspaceFixture) tool(name string, args map[string]any) (*mcp.CallToolResult, string) {
	f.t.Helper()
	result, err := f.mcp.CallTool(f.t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Name: name, Arguments: args}})
	if err != nil || len(result.Content) != 1 {
		f.t.Fatalf("%s %v: %v %v", name, args, result, err)
	}
	return result, result.Content[0].(mcp.TextContent).Text
}

// hits returns workspace/repo of each result of a search tool.
func (f *workspaceFixture) hits(result *mcp.CallToolResult) []string {
	f.t.Helper()
	raw, err := json.Marshal(result.StructuredContent)
	if err != nil {
		f.t.Fatal(err)
	}
	var answer struct {
		Results []struct {
			Workspace     string `json:"workspace"`
			WorkspaceName string `json:"workspace_name"`
			Repo          string `json:"repo"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		f.t.Fatal(err)
	}
	var found []string
	for _, r := range answer.Results {
		if !strings.EqualFold(r.Workspace, r.WorkspaceName) {
			f.t.Errorf("workspace %q is named %q", r.Workspace, r.WorkspaceName)
		}
		found = append(found, r.Workspace+"/"+r.Repo)
	}
	slices.Sort(found)
	return slices.Compact(found)
}

func merged(sets ...map[string]any) map[string]any {
	all := map[string]any{}
	for _, set := range sets {
		for key, value := range set {
			all[key] = value
		}
	}
	return all
}

func TestWorkspaceSearch(t *testing.T) {
	f := newWorkspaceFixture(t, workspaceRepos())
	tools := map[string]map[string]any{
		"search_documents": {"query": "quartz access"},
		"search_all":       {"query": "quartz access"},
		"regex_scan":       {"pattern": "Quartz"},
		"list_documents":   {},
		"browse_documents": {"heading_depth": 1},
	}
	// The memory store keeps no headings: only the choice is checked for them.
	for name, base := range map[string]map[string]any{"search_headings": {"query": "access"}} {
		if result, text := f.tool(name, merged(base, map[string]any{"workspace": "beta"})); result.IsError {
			t.Errorf("%s: %s", name, text)
		}
		if result, text := f.tool(name, base); !result.IsError || !strings.Contains(text, "Beta (beta)") {
			t.Errorf("%s without a workspace: %s", name, text)
		}
	}
	all := []string{"beta/beta-kb", "delta/delta-infra", "delta/delta-ops", "gamma/gamma-kb"}
	for name, base := range tools {
		for _, tc := range []struct {
			label  string
			args   map[string]any
			want   []string
			refuse string
		}{
			{"workspace", map[string]any{"workspace": "beta"}, all[:1], ""},
			{"several sources", map[string]any{"workspace": "delta"}, all[1:3], ""},
			{"repo", map[string]any{"repo": "delta-ops"}, all[2:3], ""},
			{"matching pair", map[string]any{"repo": "gamma-kb", "workspace": "gamma"}, all[3:], ""},
			{"all", map[string]any{"all_workspaces": true}, all, ""},
			{"no context", nil, nil, "several workspaces"},
			{"explicit false", map[string]any{"all_workspaces": false}, nil, "several workspaces"},
			{"conflict", map[string]any{"repo": "gamma-kb", "workspace": "beta"}, nil, "does not belong"},
			{"repo and all", map[string]any{"repo": "gamma-kb", "all_workspaces": true}, nil, "cannot be combined"},
			{"workspace and all", map[string]any{"workspace": "beta", "all_workspaces": true}, nil, "cannot be combined"},
			{"unknown workspace", map[string]any{"workspace": "omega"}, nil, "unknown workspace"},
			{"display name", map[string]any{"workspace": "Beta"}, nil, "unknown workspace"},
			{"unknown repo", map[string]any{"repo": "omega-kb"}, nil, "unknown repo"},
			{"not a string", map[string]any{"workspace": 7}, nil, "workspace must be"},
			{"not a boolean", map[string]any{"all_workspaces": "false"}, nil, "must be a boolean"},
		} {
			result, text := f.tool(name, merged(base, tc.args))
			if tc.refuse != "" {
				if !result.IsError || !strings.Contains(text, tc.refuse) {
					t.Errorf("%s, %s: %q", name, tc.label, text)
				}
				continue
			}
			if result.IsError {
				t.Errorf("%s, %s: %s", name, tc.label, text)
				continue
			}
			if name != "list_documents" && name != "browse_documents" {
				if got := f.hits(result); !slices.Equal(got, tc.want) {
					t.Errorf("%s, %s: found %v, want %v", name, tc.label, got, tc.want)
				}
			}
			for _, source := range all {
				workspace, repo, _ := strings.Cut(source, "/")
				labelled := strings.Contains(text, "("+workspace+")") && strings.Contains(text, "Repo: "+repo)
				if want := slices.Contains(tc.want, source); labelled != want {
					t.Errorf("%s, %s: %s labelled %v, want %v in %q", name, tc.label, source, labelled, want, text)
				}
			}
		}
	}
	// Workspaces and their sources keep the configured order.
	_, text := f.tool("list_documents", map[string]any{"all_workspaces": true})
	at := -1
	for _, repo := range []string{"beta-kb", "gamma-kb", "delta-infra", "delta-ops"} {
		next := strings.Index(text, "Repo: "+repo)
		if next <= at {
			t.Fatalf("%s is out of order in %s", repo, text)
		}
		at = next
	}
}

// A small client is searched on its own, before the results are limited.
func TestWorkspaceFilterPrecedesLimit(t *testing.T) {
	f := newWorkspaceFixture(t, workspaceRepos())
	for i := range 200 {
		if err := f.st.Insert(t.Context(), "gamma-kb", []store.Document{{
			Path: fmt.Sprintf("clients/gamma/docs/quartz-%d.md", i), Text: "quartz access quartz access", Vector: []float32{1, 0}, Hash: blob("gamma"),
		}}); err != nil {
			t.Fatal(err)
		}
	}
	for name, args := range map[string]map[string]any{
		"search_documents": {"query": "quartz access", "k": 1, "workspace": "beta"},
		"regex_scan":       {"pattern": "(?i)quartz", "limit": 1, "workspace": "beta"},
	} {
		result, text := f.tool(name, args)
		if got := f.hits(result); !slices.Equal(got, []string{"beta/beta-kb"}) {
			t.Errorf("%s: %v %s", name, got, text)
		}
	}
}

func TestWorkspaceDocumentReads(t *testing.T) {
	f := newWorkspaceFixture(t, workspaceRepos())
	section := map[string]any{"heading_path": "# Cluster / ## Access"}
	for name, extra := range map[string]map[string]any{"get_document": nil, "get_toc": nil, "read_section": section} {
		base := merged(extra, map[string]any{"filename": clusterFile})
		for label, args := range map[string]map[string]any{
			"workspace": {"workspace": "beta"}, "repo": {"repo": "beta-kb"}, "both": {"repo": "beta-kb", "workspace": "beta"},
		} {
			result, text := f.tool(name, merged(base, args))
			if result.IsError || strings.Contains(text, "gamma") {
				t.Errorf("%s by %s: %s", name, label, text)
			}
			if name != "get_toc" && !strings.Contains(text, "Quartz access of beta-kb.") {
				t.Errorf("%s by %s: %s", name, label, text)
			}
			if name == "read_section" {
				if !strings.Contains(text, "Workspace: Beta (beta) | Repo: beta-kb") {
					t.Errorf("section is not cited: %s", text)
				}
				continue
			}
			if result.Meta == nil {
				t.Fatalf("%s by %s names no source", name, label)
			}
			source, _ := result.Meta.AdditionalFields["vedasila/source"].(map[string]any)
			if source["workspace"] != "beta" || source["repo"] != "beta-kb" || source["path"] != "clients/beta/docs/"+clusterFile {
				t.Errorf("%s by %s: source %v", name, label, source)
			}
		}
		for want, args := range map[string]map[string]any{
			"several workspaces":      nil,
			"delta-infra, delta-ops":  {"workspace": "delta"},
			"gamma-kb, gamma-catalog": {"workspace": "gamma"},
			"does not belong":         {"workspace": "beta", "repo": "gamma-kb"},
			"does not apply":          {"all_workspaces": true},
			"repo must be":            {"repo": 5, "workspace": "beta"},
		} {
			if result, text := f.tool(name, merged(base, args)); !result.IsError || !strings.Contains(text, want) {
				t.Errorf("%s %v: %s", name, args, text)
			}
		}
	}

	// The reference of a citation reads back from its own client.
	result, _ := f.tool("search_documents", map[string]any{"query": "quartz access", "all_workspaces": true})
	raw, _ := json.Marshal(result.StructuredContent)
	var answer struct {
		Workspaces []workspaceRef `json:"workspaces"`
		Results    []struct {
			Repo string         `json:"repo"`
			Read map[string]any `json:"read_section"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil || len(answer.Results) != 4 || len(answer.Workspaces) != 3 {
		t.Fatalf("%v: %s", err, raw)
	}
	for _, hit := range answer.Results {
		if result, text := f.tool("read_section", hit.Read); result.IsError || !strings.Contains(text, "Quartz access of "+hit.Repo+".") {
			t.Errorf("citation of %s: %s", hit.Repo, text)
		}
	}
}

// writeCalls are the arguments of every write tool but for the target.
func writeCalls(repo string) map[string]map[string]any {
	const heading = "# Cluster / ## Access"
	message := map[string]any{"commit_message": "Change document"}
	return map[string]map[string]any{
		"create_document": merged(message, map[string]any{"path": "new.md", "content": "# New\n"}),
		"update_document": merged(message, map[string]any{"path": clusterFile, "content": "# Changed\n", "expected_revision": blob(clusterDoc(repo))}),
		"delete_document": merged(message, map[string]any{"path": clusterFile, "expected_revision": blob(clusterDoc(repo))}),
		"patch_section":   merged(message, map[string]any{"filename": clusterFile, "heading_path": heading, "op": "append", "content": "More."}),
		"insert_section":  merged(message, map[string]any{"filename": clusterFile, "heading_path": heading, "position": "after", "content": "## New"}),
	}
}

func TestWorkspaceWriteNeedsOneTarget(t *testing.T) {
	f := newWorkspaceFixture(t, workspaceRepos())
	head := f.head()
	for name, base := range writeCalls("delta-infra") {
		for want, args := range map[string]map[string]any{
			"several workspaces":     nil,
			"delta-infra, delta-ops": {"workspace": "delta"},
			"does not belong":        {"workspace": "beta", "repo": "gamma-kb"},
			"unknown workspace":      {"workspace": "omega"},
			"unknown repo":           {"repo": "omega-kb"},
			"read-only":              {"repo": "gamma-catalog"},
			"does not apply":         {"all_workspaces": true, "repo": "beta-kb"},
			"must be a boolean":      {"all_workspaces": "yes", "repo": "beta-kb"},
			"workspace must be":      {"workspace": nil, "repo": "beta-kb"},
		} {
			result, text := f.tool(name, merged(base, args))
			f.refusedUnchanged(head, result.IsError, text, want)
		}
		// Neither a wrong type nor null may stand for a missing repo.
		for _, value := range []any{5, nil} {
			result, text := f.tool(name, merged(base, map[string]any{"workspace": "beta", "repo": value}))
			f.refusedUnchanged(head, result.IsError, text, "repo")
		}
		// A path of Gamma does not pass the client directory of Beta.
		field := "path"
		if _, ok := base["filename"]; ok {
			field = "filename"
		}
		for _, args := range []map[string]any{
			{"root": true, field: "clients/gamma/docs/" + clusterFile},
			{field: "../../gamma/docs/" + clusterFile},
		} {
			result, text := f.tool(name, merged(base, map[string]any{"repo": "beta-kb"}, args))
			f.refusedUnchanged(head, result.IsError, text, "path")
		}
	}
	if n := f.pushes(); n != 0 {
		t.Fatalf("%d pushes", n)
	}
}

func TestWorkspaceWriteTarget(t *testing.T) {
	f := newWorkspaceFixture(t, workspaceRepos())
	// The catalog of Gamma is read-only, so Gamma has one source to write to.
	for _, tc := range []struct {
		repo, workspace string
		target          map[string]any
	}{
		{"beta-kb", "beta", map[string]any{"repo": "beta-kb"}},
		{"gamma-kb", "gamma", map[string]any{"workspace": "gamma"}},
		{"delta-ops", "delta", map[string]any{"repo": "delta-ops", "workspace": "delta"}},
	} {
		repo, _ := f.idx.FindRepo(tc.repo)
		calls := writeCalls(tc.repo)
		for _, name := range []string{"create_document", "update_document", "delete_document"} {
			before := f.head()
			result, text := f.tool(name, merged(calls[name], tc.target))
			if name == "delete_document" {
				// The document has changed since: a stale revision is refused.
				f.refusedUnchanged(before, result.IsError, text)
				result, text = f.tool(name, merged(calls[name], tc.target, map[string]any{"expected_revision": blob("# Changed\n")}))
			}
			if result.IsError {
				t.Fatalf("%s in %s: %s", name, tc.repo, text)
			}
			file := repo.Path + "/" + calls[name]["path"].(string)
			var answer map[string]string
			if err := json.Unmarshal([]byte(text), &answer); err != nil {
				t.Fatal(err)
			}
			if answer["repo"] != tc.repo || answer["workspace"] != tc.workspace || !strings.EqualFold(answer["workspace_name"], tc.workspace) ||
				answer["path"] != calls[name]["path"] || answer["file"] != file {
				t.Errorf("%s in %s: %s", name, tc.repo, text)
			}
			if changed := f.run(f.remote, "diff", "--name-only", before, "refs/heads/main"); changed != file {
				t.Errorf("%s in %s changed %q, want %q", name, tc.repo, changed, file)
			}
		}
	}
	f.requireFile("clients/delta/docs/"+clusterFile, clusterDoc("delta-infra"))
}

// One key without a workspace of its own edits the same path of two clients.
func TestWorkspacePersonalKeyIsGlobal(t *testing.T) {
	f := newPersonalEditFixture(t)
	editors := []string{f.owner.Subject}
	editor, _ := f.issue(f.service(editors...), personalkey.ScopeEdit)
	reader, _ := f.issue(f.service(editors...), personalkey.DefaultScopes()...)
	repos := workspaceRepos()
	for _, repo := range repos {
		if repo.IsGit() {
			f.foreignCommit(repo.Path+"/"+clusterFile, clusterDoc(repo.Name))
		}
	}
	// Both keys were issued before the workspaces were configured.
	f.useSources(repos)
	url := f.serve(config.Config{PersonalKeyEditors: editors})
	for _, repo := range []string{"beta-kb", "gamma-kb"} {
		args := merged(writeCalls(repo)["update_document"], map[string]any{"repo": repo})
		if answer := f.call(url, reader, "update_document", args); !answer.refused() {
			t.Fatalf("a key without edit changed %s", repo)
		}
		if answer := f.call(url, editor, "update_document", args); !answer.served() {
			t.Fatalf("%s: %s", repo, answer.text())
		}
		source, _ := f.idx.FindRepo(repo)
		f.requireFile(source.Path+"/"+clusterFile, "# Changed\n")
	}
	head := f.head()
	answer := f.call(url, editor, "create_document", writeCalls("beta-kb")["create_document"])
	f.refusedUnchanged(head, answer.refused(), answer.text(), "several workspaces", "Beta (beta)")

	instructions := initializeInstructions(t, url, reader)
	if strings.Contains(instructions, "knowledge-base") || !strings.Contains(instructions, workspaceInstructions) {
		t.Error("the instructions describe an installation without workspaces")
	}
}

func TestSingleWorkspaceIsTheContext(t *testing.T) {
	var repos []indexer.RepoConfig
	for _, repo := range workspaceRepos() {
		if repo.WorkspaceID == "beta" {
			repos = append(repos, repo)
		}
	}
	f := newWorkspaceFixture(t, repos)
	result, text := f.tool("search_documents", map[string]any{"query": "quartz access"})
	if got := f.hits(result); !slices.Equal(got, []string{"beta/beta-kb"}) {
		t.Errorf("%v %s", got, text)
	}
	if result, text := f.tool("get_document", map[string]any{"filename": clusterFile}); result.IsError {
		t.Error(text)
	}
	if result, text := f.tool("create_document", writeCalls("beta-kb")["create_document"]); result.IsError {
		t.Error(text)
	}
	f.requireFile("clients/beta/docs/new.md", "# New\n")
}

func TestListWorkspaces(t *testing.T) {
	f := newWorkspaceFixture(t, workspaceRepos())
	_, text := f.tool(listWorkspacesTool, nil)
	want := `{"workspaces":[` +
		`{"id":"beta","name":"Beta","sources":[{"repo":"beta-kb","primary":true,"read_only":false,"client_root":"clients/beta","path":"clients/beta/docs"}]},` +
		`{"id":"gamma","name":"Gamma","sources":[{"repo":"gamma-kb","primary":true,"read_only":false,"client_root":"clients/gamma","path":"clients/gamma/docs"},` +
		`{"repo":"gamma-catalog","primary":false,"read_only":true}]},` +
		`{"id":"delta","name":"Delta","sources":[{"repo":"delta-infra","primary":true,"read_only":false,"client_root":"clients/delta/docs","path":"clients/delta/docs"},` +
		`{"repo":"delta-ops","primary":false,"read_only":false,"client_root":"clients/delta/handbook","path":"clients/delta/handbook"}]}]}`
	if text != want {
		t.Errorf("got  %s\nwant %s", text, want)
	}
}

// Maintenance of one client must not start for all of them by omission.
func TestWorkspaceIndexing(t *testing.T) {
	f := newWorkspaceFixture(t, workspaceRepos())
	if result, text := f.tool("index_documents", nil); !result.IsError || !strings.Contains(text, "several workspaces") {
		t.Errorf("without a target: %s", text)
	}
	if result, text := f.tool("index_documents", map[string]any{"workspace": "delta"}); result.IsError || !strings.Contains(text, `"repos":["delta-infra","delta-ops"]`) {
		t.Errorf("one workspace: %s", text)
	}
}

func TestWorkspaceToolSchemas(t *testing.T) {
	list := func(repos []indexer.RepoConfig) map[string]mcp.Tool {
		idx := indexer.New(nil, nil, repos)
		s := newMCPServer(config.Config{EnableWrites: true, EnableMaintenance: true}, &fusionSearcher{st: store.NewMemoryStore()}, idx, nil)
		tools := map[string]mcp.Tool{}
		for name, tool := range s.ListTools() {
			tools[name] = tool.Tool
		}
		return tools
	}
	plain := []indexer.RepoConfig{{Name: "knowledge-base", URL: fixtureURL}}
	before := list(plain)
	explicit := list(workspaceRepos())
	// Tools of an installation without workspaces stay as they are, even after
	// this process has described the shared ones for another.
	if after := list(plain); !reflect.DeepEqual(before, after) {
		t.Error("workspaces changed the tools of an installation without them")
	}
	if _, ok := before[listWorkspacesTool]; ok || len(explicit) != len(before)+1 {
		t.Errorf("%d tools without workspaces, %d with them", len(before), len(explicit))
	}
	for name, tool := range explicit {
		_, repo := tool.InputSchema.Properties["repo"]
		_, workspace := tool.InputSchema.Properties["workspace"]
		_, all := tool.InputSchema.Properties["all_workspaces"]
		if workspace != repo || all != (repo && !oneDocumentTools[name]) {
			t.Errorf("%s: repo %v, workspace %v, all_workspaces %v", name, repo, workspace, all)
		}
		if _, ok := before[name].InputSchema.Properties["workspace"]; ok {
			t.Errorf("%s takes a workspace without any", name)
		}
		raw, _ := json.Marshal(tool)
		if strings.Contains(string(raw), "default: 'knowledge-base'") {
			t.Errorf("%s promises a default repository", name)
		}
	}
}

func TestInstallationWithoutWorkspaces(t *testing.T) {
	repos := workspaceRepos()
	for i := range repos {
		repos[i].WorkspaceID, repos[i].WorkspaceName, repos[i].WorkspaceOrder, repos[i].SourceOrder = "", "", 0, 0
	}
	f := newWorkspaceFixture(t, repos)
	result, text := f.tool("search_documents", map[string]any{"query": "quartz access"})
	if got := f.hits(result); len(got) != 4 {
		t.Errorf("a search without context found %v", got)
	}
	raw, _ := json.Marshal(result.StructuredContent)
	if strings.Contains(strings.ToLower(text+string(raw)), "workspace") {
		t.Errorf("the answer names workspaces: %s %s", text, raw)
	}
	if result, text := f.tool("search_documents", map[string]any{"query": "quartz", "repo": "omega"}); result.IsError || !strings.Contains(text, "No documents found") {
		t.Errorf("unknown repo: %s", text)
	}
	if result, text := f.tool("get_document", map[string]any{"filename": clusterFile}); !result.IsError || !strings.Contains(text, "unknown repo: knowledge-base") {
		t.Errorf("default repo: %s", text)
	}
	if _, text := f.tool("list_documents", nil); strings.Contains(text, "**") || strings.Count(text, clusterFile) != 4 {
		t.Errorf("list: %s", text)
	}
	head := f.head()
	refused, text := f.call(createDocumentHandler(f.idx, f.rx), merged(writeCalls("beta-kb")["create_document"], map[string]any{"repo": "beta-kb", "workspace": "beta"}))
	f.refusedUnchanged(head, refused, text, "no workspaces")
	if instructionsFor(readInstructions, repos) != readInstructions {
		t.Error("the instructions changed")
	}
}

// The smoke checks, also those of earlier releases, accept labelled answers.
func TestWorkspaceSmoke(t *testing.T) {
	f := newWorkspaceFixture(t, workspaceRepos())
	file := "clients/beta/docs/" + clusterFile
	canary := smokeCanary{Repo: "beta-kb", Query: "quartz access", Path: file}
	if err := checkSmokeSearch(t.Context(), f.mcp, canary, modeFast, false); err != nil {
		t.Error(err)
	}
	_, body := f.tool("get_document", map[string]any{"repo": "beta-kb", "filename": clusterFile})
	if err := checkSmokeDocument(body, clusterFile); err != nil {
		t.Error(err)
	}
	_, body = f.tool("get_toc", map[string]any{"repo": "beta-kb", "filename": clusterFile})
	if err := checkSmokeTOC(body, []string{"Cluster", "Access"}); err != nil {
		t.Error(err)
	}
}

func TestWebWorkspaceSearch(t *testing.T) {
	f := newWorkspaceFixture(t, workspaceRepos())
	search := webSearch{searcher: f.searcher, idx: f.idx}
	for name, tc := range map[string]struct {
		query webui.SearchQuery
		want  []string // nil is refused
	}{
		"workspace":               {webui.SearchQuery{Workspace: "delta"}, []string{"delta-infra", "delta-ops"}},
		"source":                  {webui.SearchQuery{Workspace: "delta", Repo: "delta-ops"}, []string{"delta-ops"}},
		"all from a workspace":    {webui.SearchQuery{Workspace: "beta", AllWorkspaces: true}, []string{"beta-kb", "delta-infra", "delta-ops", "gamma-kb"}},
		"one source found in all": {webui.SearchQuery{Workspace: "beta", Repo: "gamma-kb", AllWorkspaces: true}, []string{"gamma-kb"}},
		"no context":              {webui.SearchQuery{}, nil},
		"foreign source":          {webui.SearchQuery{Workspace: "beta", Repo: "gamma-kb"}, nil},
	} {
		tc.query.Text, tc.query.Scope, tc.query.Limit = "quartz access", store.ScopeAll, 10
		answer, err := search.Search(t.Context(), tc.query)
		if (err != nil) != (tc.want == nil) {
			t.Errorf("%s: %v", name, err)
		}
		var got []string
		for _, hit := range answer.Hits {
			got = append(got, hit.Repo)
		}
		slices.Sort(got)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: found %v, want %v", name, got, tc.want)
		}
	}
}
