package main

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// corpusFilter covers one source, or all of them if repo is empty. Requests of
// callers go through selectSources, which knows about workspaces.
func corpusFilter(idx *indexer.Indexer, repo string, scope store.SearchScope) store.SearchFilter {
	var sources []indexer.RepoConfig
	if idx != nil {
		for _, source := range idx.Repos() {
			if repo == "" || source.Name == repo {
				sources = append(sources, source)
			}
		}
	}
	return sourcesFilter(sources, scope)
}

// sourcesFilter admits the given sources only. Without any it matches nothing.
func sourcesFilter(sources []indexer.RepoConfig, scope store.SearchScope) store.SearchFilter {
	filter := store.SearchFilter{Scope: scope, Repos: []string{}, Roots: make(map[string]store.CorpusRoots)}
	for _, source := range sources {
		filter.Repos = append(filter.Repos, source.Name)
		if prefix := path.Clean(source.Path); prefix != "." && !source.UsesSnapshot() {
			if filter.Prefixes == nil {
				filter.Prefixes = make(map[string]string)
			}
			filter.Prefixes[source.Name] = prefix
		}
		if len(source.Exclude) > 0 {
			if filter.Exclude == nil {
				filter.Exclude = make(map[string][]string)
			}
			filter.Exclude[source.Name] = source.Exclude
		}
		if !source.UsesSnapshot() && source.CorpusRoots != nil {
			filter.Roots[source.Name] = *source.CorpusRoots
		}
	}
	return filter
}

func scopeArgument() mcp.ToolOption {
	return mcp.WithString("scope",
		mcp.Description("Corpus category. Defaults to operational. Use research for investigations, archive for historical records, or all for an explicit cross-category search."),
		mcp.Enum(string(store.ScopeOperational), string(store.ScopeResearch), string(store.ScopeArchive), string(store.ScopeAll)),
		mcp.DefaultString(string(store.ScopeOperational)),
	)
}

func requestScope(req mcp.CallToolRequest) (store.SearchScope, error) {
	if _, exists := req.GetArguments()["scope"]; !exists {
		return store.ScopeOperational, nil
	}
	raw, err := req.RequireString("scope")
	scope := store.SearchScope(raw)
	if err != nil || !slices.Contains([]store.SearchScope{store.ScopeOperational, store.ScopeResearch, store.ScopeArchive, store.ScopeAll}, scope) {
		return "", fmt.Errorf("scope must be operational, research, archive, or all")
	}
	return scope, nil
}

func searchRepoArgument(req mcp.CallToolRequest) (string, error) {
	if _, exists := req.GetArguments()["repo"]; !exists {
		return "", nil
	}
	repo, err := req.RequireString("repo")
	if err != nil {
		return "", fmt.Errorf("repo must be a repository name")
	}
	return repo, nil
}

type corpusEntry struct {
	// Workspace and its name are empty in an installation without workspaces.
	Workspace     string            `json:"workspace,omitempty"`
	WorkspaceName string            `json:"workspace_name,omitempty"`
	Repo          string            `json:"repo"`
	Path          string            `json:"path"`
	Category      store.SearchScope `json:"category"`
	Applicability string            `json:"applicability,omitempty"`
}

func describeCorpusEntry(filter store.SearchFilter, repo, path string) corpusEntry {
	entry := corpusEntry{Repo: repo, Path: path, Category: filter.Category(repo, path)}
	switch entry.Category {
	case store.ScopeResearch:
		entry.Applicability = "Research material. Verify applicability against current operational documentation before acting."
	case store.ScopeArchive:
		entry.Applicability = "Historical material. Verify current operational guidance before acting."
	}
	return entry
}

type searchEntry struct {
	corpusEntry
	Filename string `json:"filename"`
}

// A search hit must resolve to the same index key when copied into a read
// without root=true. Strip just one configured directory, never a guessed one.
func describeSearchEntry(idx *indexer.Indexer, filter store.SearchFilter, repo, full string) (searchEntry, bool) {
	if idx == nil || !filter.Matches(repo, full) {
		return searchEntry{}, false
	}
	source, ok := idx.FindRepo(repo)
	if !ok {
		return searchEntry{}, false
	}
	filename := full
	if prefix := path.Clean(source.Path); prefix != "." && !source.UsesSnapshot() {
		filename, ok = strings.CutPrefix(full, prefix+"/")
		if !ok {
			return searchEntry{}, false
		}
	}
	resolved, err := source.ResolvePath(filename, false)
	if err != nil || resolved != full {
		return searchEntry{}, false
	}
	entry := searchEntry{corpusEntry: describeCorpusEntry(filter, repo, full), Filename: filename}
	if labelled(idx) {
		entry.Workspace, entry.WorkspaceName = source.WorkspaceID, source.WorkspaceName
	}
	return entry, true
}

func (e searchEntry) writeLabel(b *strings.Builder) {
	// Smoke checks, also those of earlier releases, expect this first line.
	fmt.Fprintf(b, "Repo: %s | File: **%s**\n", e.Repo, e.Filename)
	if e.Workspace != "" {
		fmt.Fprintf(b, "Workspace: %s\n", workspaceLabel(e.Workspace, e.WorkspaceName))
	}
	fmt.Fprintf(b, "Category: %s\n", e.Category)
	if e.Applicability != "" {
		fmt.Fprintln(b, e.Applicability)
	}
}

func labelReadSection(idx *indexer.Indexer, repo, path, content string) *mcp.CallToolResult {
	entry := describeCorpusEntry(corpusFilter(idx, repo, store.ScopeAll), repo, path)
	if source, ok := idx.FindRepo(repo); ok && labelled(idx) {
		entry.Workspace, entry.WorkspaceName = source.WorkspaceID, source.WorkspaceName
		content = sourceHeading(source, true) + "\n" + content
	}
	result := mcp.NewToolResultText(content)
	result.StructuredContent = entry
	return result
}
