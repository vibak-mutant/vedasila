package main

import (
	"context"
	"slices"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/vibak-mutant/vedasila/internal/catalog"
	"github.com/vibak-mutant/vedasila/internal/indexer"
)

// An installation without configured workspaces holds every source in the
// built-in one. Until it gets a second one, calls need not know about
// workspaces and are answered as by earlier releases.

// legacyRepo is the source of a call for one document which names none, while
// there is only one workspace.
const legacyRepo = "knowledge-base"

// offersWorkspaces reports whether the tools take a workspace. An installation
// which starts without any source has the built-in workspace, too.
func offersWorkspaces(repos []indexer.RepoConfig) bool {
	return len(repos) == 0 || hasWorkspaces(repos)
}

// soleWorkspace reports that only the built-in workspace of an installation
// without configured ones exists.
func soleWorkspace(repos []indexer.RepoConfig) bool {
	return !slices.ContainsFunc(repos, func(r indexer.RepoConfig) bool {
		return r.WorkspaceID != catalog.DefaultID || !r.SharedIndex
	})
}

// namesWorkspaces reports whether answers and requests tell workspaces apart.
func namesWorkspaces(repos []indexer.RepoConfig) bool {
	return hasWorkspaces(repos) && !soleWorkspace(repos)
}

// labelled reports whether the answers of this moment name the workspace.
func labelled(idx *indexer.Indexer) bool { return idx != nil && namesWorkspaces(idx.Repos()) }

// soleDocumentRepo resolves a call for one document while there is one
// workspace. The empty name is the former default, which no source then has.
func soleDocumentRepo(repos []indexer.RepoConfig, repo string, write bool) string {
	if repo != "" || slices.ContainsFunc(repos, func(r indexer.RepoConfig) bool { return r.Name == legacyRepo }) {
		return repo
	}
	var candidates []string
	for _, r := range repos {
		if !write || r.IsGit() {
			candidates = append(candidates, r.Name)
		}
	}
	if len(candidates) == 1 {
		return candidates[0]
	}
	return ""
}

// The instructions of a new session while there is one workspace.
const soleWorkspaceInstructions = `Documents belong to workspaces. There is one now, so no call needs the argument workspace. Once there are several, name a workspace or a repo in each call, ask the user if the request does not tell which one is meant, and set all_workspaces only when the question explicitly spans them. A change has exactly one target.`

// refreshUnknown reads the catalog once before a call which names a workspace
// or a repository which this process does not know: another replica may have
// added it a moment ago.
func refreshUnknown(idx *indexer.Indexer) server.ToolHandlerMiddleware {
	return func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
		return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if idx != nil && idx.RefreshSources != nil && namesUnknown(idx.Repos(), req) {
				idx.RefreshSources(ctx)
			}
			return next(ctx, req)
		}
	}
}

func namesUnknown(repos []indexer.RepoConfig, req mcp.CallToolRequest) bool {
	if repo, ok := req.GetArguments()["repo"].(string); ok && repo != "" &&
		!slices.ContainsFunc(repos, func(r indexer.RepoConfig) bool { return r.Name == repo }) {
		return true
	}
	workspace, _ := req.GetArguments()["workspace"].(string)
	for _, id := range []string{workspace, req.Header.Get(workspaceHeader)} {
		if id != "" && id != catalog.DefaultID &&
			!slices.ContainsFunc(repos, func(r indexer.RepoConfig) bool { return r.WorkspaceID == id }) {
			return true
		}
	}
	return false
}
