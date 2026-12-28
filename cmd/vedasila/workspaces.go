package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/vibak-mutant/vedasila/internal/catalog"
	"github.com/vibak-mutant/vedasila/internal/config"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// A workspace is the context of a request, not a permission: every caller who
// may use a tool may use it in all of them. Without configured workspaces the
// tools, their arguments and answers are those of earlier releases.

const (
	listWorkspacesTool = "list_workspaces"
	// workspaceHeader lets the settings of a connection name the workspace of
	// the calls which name no context themselves.
	workspaceHeader = "X-VedaSila-Workspace"
	// workspaceChoices bounds how many names a refusal offers.
	workspaceChoices = 20
)

// hasWorkspaces reports whether the installation configures workspaces.
func hasWorkspaces(repos []indexer.RepoConfig) bool {
	return slices.ContainsFunc(repos, func(r indexer.RepoConfig) bool { return r.WorkspaceID != "" })
}

// orderedRepos returns the sources by workspace and by their order in it. The
// order of the configuration stays without workspaces.
func orderedRepos(idx *indexer.Indexer) []indexer.RepoConfig {
	if idx == nil {
		return nil
	}
	repos := idx.Repos()
	if hasWorkspaces(repos) {
		slices.SortStableFunc(repos, func(a, b indexer.RepoConfig) int {
			return cmp.Or(cmp.Compare(a.WorkspaceOrder, b.WorkspaceOrder), cmp.Compare(a.SourceOrder, b.SourceOrder))
		})
	}
	return repos
}

type workspaceRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// workspacesOf returns the workspaces of ordered sources, each once.
func workspacesOf(repos []indexer.RepoConfig) []workspaceRef {
	var refs []workspaceRef
	for _, repo := range repos {
		ref := workspaceRef{ID: repo.WorkspaceID, Name: repo.WorkspaceName}
		if ref.ID != "" && !slices.Contains(refs, ref) {
			refs = append(refs, ref)
		}
	}
	return refs
}

func workspaceLabel(id, name string) string {
	if name == "" || name == id {
		return id
	}
	return fmt.Sprintf("%s (%s)", name, id)
}

// choices lists names for a refusal, so that a caller can correct the request
// even where its key does not open the tool which lists workspaces.
func choices(names []string) string {
	if more := len(names) - workspaceChoices; more > 0 {
		return strings.Join(names[:workspaceChoices], ", ") + fmt.Sprintf(" and %d more", more)
	}
	return strings.Join(names, ", ")
}

func workspaceChoice(repos []indexer.RepoConfig) string {
	var names []string
	for _, ref := range workspacesOf(repos) {
		names = append(names, workspaceLabel(ref.ID, ref.Name))
	}
	return choices(names)
}

func repoChoice(repos []indexer.RepoConfig) string {
	names := make([]string, len(repos))
	for i, repo := range repos {
		names[i] = repo.Name
	}
	return choices(names)
}

// sourceSelection is the set of sources one request covers.
type sourceSelection struct {
	repo     string // the source which the caller named, if any
	sources  []indexer.RepoConfig
	explicit bool // the installation has workspaces
}

func (s sourceSelection) filter(scope store.SearchScope) store.SearchFilter {
	return sourcesFilter(s.sources, scope)
}

// describe adds the searched workspaces to a structured answer.
func (s sourceSelection) describe(meta map[string]any) {
	if s.explicit {
		meta["workspaces"] = workspacesOf(s.sources)
	}
}

// selectSources resolves the context of a request. A source determines its
// workspace. Several workspaces are covered only when the caller asks for all.
func selectSources(idx *indexer.Indexer, repo, workspace string, all bool) (sourceSelection, error) {
	repos := orderedRepos(idx)
	selection := sourceSelection{repo: repo, explicit: namesWorkspaces(repos)}
	if !selection.explicit {
		switch offered := idx != nil && offersWorkspaces(repos); {
		case !offered && workspace != "":
			return selection, errors.New("this installation has no workspaces: omit workspace")
		case workspace != "" && workspace != catalog.DefaultID:
			return selection, fmt.Errorf("unknown workspace: %s. Workspaces: %s", workspace, catalog.DefaultID)
		case offered && all && (repo != "" || workspace != ""):
			return selection, errors.New("all_workspaces cannot be combined with repo or workspace")
		}
		// An unknown repository selects nothing rather than everything.
		for _, source := range repos {
			if repo == "" || source.Name == repo {
				selection.sources = append(selection.sources, source)
			}
		}
		return selection, nil
	}
	if all && (repo != "" || workspace != "") {
		return selection, errors.New("all_workspaces cannot be combined with repo or workspace")
	}
	if repo != "" {
		i := slices.IndexFunc(repos, func(r indexer.RepoConfig) bool { return r.Name == repo })
		if i < 0 {
			return selection, fmt.Errorf("unknown repo: %s", repo)
		}
		if workspace != "" && repos[i].WorkspaceID != workspace {
			return selection, fmt.Errorf("repo %s does not belong to workspace %s: it is a source of %s",
				repo, workspace, workspaceLabel(repos[i].WorkspaceID, repos[i].WorkspaceName))
		}
		selection.sources = repos[i : i+1]
		return selection, nil
	}
	known := workspacesOf(repos)
	switch {
	case all:
		selection.sources = repos
		return selection, nil
	case workspace == "" && len(known) == 1:
		workspace = known[0].ID
	case workspace == "":
		return selection, fmt.Errorf("several workspaces are configured: name a workspace or a repo. Workspaces: %s", workspaceChoice(repos))
	}
	for _, source := range repos {
		if source.WorkspaceID == workspace {
			selection.sources = append(selection.sources, source)
		}
	}
	if len(selection.sources) == 0 {
		return selection, fmt.Errorf("unknown workspace: %s. Workspaces: %s", workspace, workspaceChoice(repos))
	}
	return selection, nil
}

func workspaceArgument(req mcp.CallToolRequest) (string, error) {
	if _, exists := req.GetArguments()["workspace"]; !exists {
		return "", nil
	}
	workspace, err := req.RequireString("workspace")
	if err != nil {
		return "", errors.New("workspace must be a workspace ID")
	}
	return workspace, nil
}

// allWorkspacesArgument accepts nothing but a JSON boolean: a value which was
// meant as a refusal must not widen a search.
func allWorkspacesArgument(req mcp.CallToolRequest) (bool, error) {
	return boolArgument(req, "all_workspaces")
}

// boolArgument is false without the argument and refuses any other type.
func boolArgument(req mcp.CallToolRequest, name string) (bool, error) {
	value, exists := req.GetArguments()[name]
	if !exists {
		return false, nil
	}
	given, ok := value.(bool)
	if !ok {
		return false, fmt.Errorf("%s must be a boolean", name)
	}
	return given, nil
}

// connectionWorkspace returns the workspace which the connection sets for calls
// without a context of their own. It is read from each request and neither
// grants nor limits anything. Callers use it only with configured workspaces.
func connectionWorkspace(repos []indexer.RepoConfig, req mcp.CallToolRequest) (string, error) {
	values := req.Header.Values(workspaceHeader)
	if len(values) > 1 {
		return "", fmt.Errorf("the header %s is given more than once: send one workspace ID", workspaceHeader)
	}
	if len(values) == 0 || values[0] == "" {
		return "", nil
	}
	if !slices.ContainsFunc(repos, func(r indexer.RepoConfig) bool { return r.WorkspaceID == values[0] }) {
		return "", fmt.Errorf("the header %s names an unknown workspace: %q. Workspaces: %s",
			workspaceHeader, truncate(values[0], 64), workspaceChoice(repos))
	}
	return values[0], nil
}

// requestSources resolves the context of a tool which covers several sources.
func requestSources(idx *indexer.Indexer, req mcp.CallToolRequest) (sourceSelection, error) {
	repo, err := searchRepoArgument(req)
	if err != nil {
		return sourceSelection{}, err
	}
	workspace, err := workspaceArgument(req)
	if err != nil {
		return sourceSelection{}, err
	}
	var all bool
	if repos := orderedRepos(idx); idx != nil && offersWorkspaces(repos) {
		if all, err = allWorkspacesArgument(req); err != nil {
			return sourceSelection{}, err
		}
		if namesWorkspaces(repos) && repo == "" && workspace == "" && !all {
			if workspace, err = connectionWorkspace(repos, req); err != nil {
				return sourceSelection{}, err
			}
		}
	}
	return selectSources(idx, repo, workspace, all)
}

// documentRepo names the one source of a tool which takes one document. With
// workspaces it is either named or the only candidate, never a default: the
// primary source of a workspace is a start page, not a target. For a write the
// candidates are the sources which can be written to. The empty name stands for
// the default repository of an installation without workspaces.
func documentRepo(idx *indexer.Indexer, req mcp.CallToolRequest, write bool) (string, error) {
	workspace, err := workspaceArgument(req)
	if err != nil {
		return "", err
	}
	repos := orderedRepos(idx)
	if idx == nil || !offersWorkspaces(repos) {
		if workspace != "" {
			return "", errors.New("this installation has no workspaces: omit workspace")
		}
		repo, _ := req.RequireString("repo")
		return repo, nil
	}
	if all, err := allWorkspacesArgument(req); err != nil {
		return "", err
	} else if all {
		return "", errors.New("all_workspaces does not apply to one document: name its repo")
	}
	repo, err := searchRepoArgument(req)
	if err != nil {
		return "", err
	}
	if soleWorkspace(repos) {
		if workspace != "" && workspace != catalog.DefaultID {
			return "", fmt.Errorf("unknown workspace: %s. Workspaces: %s", workspace, catalog.DefaultID)
		}
		return soleDocumentRepo(repos, repo, write), nil
	}
	if repo == "" && workspace == "" {
		if workspace, err = connectionWorkspace(repos, req); err != nil {
			return "", err
		}
	}
	selection, err := selectSources(idx, repo, workspace, false)
	if err != nil {
		return "", err
	}
	if selection.repo != "" {
		return selection.repo, nil
	}
	first := selection.sources[0]
	label := workspaceLabel(first.WorkspaceID, first.WorkspaceName)
	candidates := selection.sources
	if write {
		candidates = slices.DeleteFunc(slices.Clone(candidates), func(r indexer.RepoConfig) bool { return !r.IsGit() })
	}
	switch len(candidates) {
	case 0:
		return "", fmt.Errorf("workspace %s has no source which can be changed", label)
	case 1:
		return candidates[0].Name, nil
	}
	return "", fmt.Errorf("workspace %s has several sources: name the repo. Repositories: %s", label, repoChoice(candidates))
}

// withSource names the source of a document answer in its metadata. The text
// keeps the format which clients and the smoke checks parse.
func withSource(idx *indexer.Indexer, repo, file string, result *mcp.CallToolResult) *mcp.CallToolResult {
	if source, ok := idx.FindRepo(repo); ok && labelled(idx) {
		result.Meta = mcp.NewMetaFromMap(map[string]any{"vedasila/source": map[string]any{
			"workspace": source.WorkspaceID, "workspace_name": source.WorkspaceName, "repo": repo, "path": file,
		}})
	}
	return result
}

// sourceHeading labels the documents of one source in a list.
func sourceHeading(source indexer.RepoConfig, named bool) string {
	if !named {
		return source.Name
	}
	return "Workspace: " + workspaceLabel(source.WorkspaceID, source.WorkspaceName) + " | Repo: " + source.Name
}

func listWorkspacesHandler(idx *indexer.Indexer) server.ToolHandlerFunc {
	type source struct {
		Repo string `json:"repo"`
		// Primary marks the source with the start page. Writes never default to it.
		Primary  bool   `json:"primary"`
		ReadOnly bool   `json:"read_only"`
		Root     string `json:"client_root,omitempty"`
		Path     string `json:"path,omitempty"`
	}
	type workspace struct {
		workspaceRef
		Sources []source `json:"sources"`
	}
	return func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		workspaces := []workspace{}
		repos := orderedRepos(idx)
		if len(repos) == 0 {
			workspaces = append(workspaces, workspace{
				workspaceRef: workspaceRef{ID: catalog.DefaultID, Name: catalog.DefaultName}, Sources: []source{}})
		}
		for _, repo := range repos {
			if n := len(workspaces); n == 0 || workspaces[n-1].ID != repo.WorkspaceID {
				workspaces = append(workspaces, workspace{workspaceRef: workspaceRef{ID: repo.WorkspaceID, Name: repo.WorkspaceName}})
			}
			last := &workspaces[len(workspaces)-1]
			entry := source{Repo: repo.Name, Primary: len(last.Sources) == 0, ReadOnly: !repo.IsGit(), Root: repo.ClientRoot}
			if !repo.UsesSnapshot() {
				if dir := path.Clean(repo.Path); dir != "." {
					entry.Path = dir
				}
			}
			last.Sources = append(last.Sources, entry)
		}
		answer := map[string]any{"workspaces": workspaces}
		body, err := json.Marshal(answer)
		if err != nil {
			return mcp.NewToolResultError("failed to encode response"), nil
		}
		result := mcp.NewToolResultText(string(body))
		result.StructuredContent = answer
		return result, nil
	}
}

// oneDocumentTools take exactly one source, the others a set of them.
var oneDocumentTools = map[string]bool{
	"get_document": true, "get_toc": true, "read_section": true,
	"create_document": true, "update_document": true, "delete_document": true,
	"patch_section": true, "insert_section": true,
}

// workspaceTool describes the arguments of a tool for an installation with
// workspaces. Tools without a repo argument cover the whole installation.
func workspaceTool(tool mcp.Tool) mcp.Tool {
	if _, ok := tool.InputSchema.Properties["repo"]; !ok {
		return tool
	}
	// The map of patch_section is shared by all servers of the process.
	tool.InputSchema.Properties = maps.Clone(tool.InputSchema.Properties)
	if oneDocumentTools[tool.Name] {
		mcp.WithString("repo", mcp.Description("Repository name. Required unless the workspace has only one suitable source, or there is one workspace with a source knowledge-base. It determines the workspace."))(&tool)
		mcp.WithString("workspace", mcp.Description("Workspace ID. Must match repo when both are given. Optional when only one workspace is configured."))(&tool)
		if _, ok := tool.InputSchema.Properties["root"]; ok {
			mcp.WithBoolean("root", mcp.Description("If true, path is relative to the root of the Git repository instead of the configured path. It must stay inside the client directory of the source."), mcp.DefaultBool(false))(&tool)
		}
		return tool
	}
	mcp.WithString("repo", mcp.Description("Limit to one repository. It determines the workspace."))(&tool)
	mcp.WithString("workspace", mcp.Description("Workspace ID to cover. Required without repo or all_workspaces when several workspaces are configured."))(&tool)
	mcp.WithBoolean("all_workspaces", mcp.Description("Set to true to cover every workspace deliberately. Independent of the category or scope. Cannot be combined with repo or workspace."), mcp.DefaultBool(false))(&tool)
	return tool
}

// The parts of the instructions which hold only without workspaces.
const (
	sharedRepoDefaults   = "Omit repo for cross-repository search. The default repository for document reads is knowledge-base."
	personalSearchRepos  = "Omit repo to search all accessible repositories."
	personalDocumentRepo = "Tools which take one document use the repository knowledge-base unless repo names another."
)

// workspaceInstructions names no tool: a personal key can lack any of them.
const workspaceInstructions = `Documents belong to workspaces, one for each client. Choose the workspace of the client in question with the argument workspace, or name a repo, which determines its workspace. If several workspaces are configured and the request does not tell which one is meant, ask the user instead of guessing. The settings of the connection can name a default workspace for calls without workspace, repo or all_workspaces. Arguments always take precedence over it. Set all_workspaces to true only when the question explicitly spans clients. It is independent of the category or scope, and scope all does not cover other workspaces. Documents of different workspaces can have the same path and headings: always cite the workspace and the repo of a result, and pass the repo of a result to the next call. A change has exactly one target. Name its repo whenever the workspace has several sources.`

func instructionsFor(instructions string, repos []indexer.RepoConfig) string {
	switch {
	case !offersWorkspaces(repos):
		return instructions
	case soleWorkspace(repos):
		return instructions + "\n\n" + soleWorkspaceInstructions
	}
	return strings.NewReplacer(sharedRepoDefaults+" ", "", personalSearchRepos+" ", "", " "+personalDocumentRepo, "").Replace(instructions) +
		"\n\n" + workspaceInstructions
}

// logWorkspaces reports at startup how the sources are assigned and how far the
// right to edit reaches.
func logWorkspaces(cfg config.Config, idx *indexer.Indexer) {
	repos := orderedRepos(idx)
	if !hasWorkspaces(repos) {
		return
	}
	for _, repo := range repos {
		slog.Info("workspace source", "workspace", repo.WorkspaceID, "repo", repo.Name, "primary", repo.SourceOrder == 0, "read_only", !repo.IsGit())
	}
	if cfg.EnableWrites || len(cfg.PersonalKeyEditors) > 0 {
		slog.Warn("the right to edit covers all current and future workspaces, also for keys issued earlier",
			"workspaces", len(workspacesOf(repos)), "global_writes", cfg.EnableWrites, "personal_key_editors", len(cfg.PersonalKeyEditors))
	}
}
