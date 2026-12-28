package webui

import (
	"cmp"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/vibak-mutant/vedasila/internal/catalog"
	"github.com/vibak-mutant/vedasila/internal/indexer"
)

// A workspace is the context of work on one client: its tree, search,
// favourites and history. It grants and refuses nothing: every reader of the
// installation may open every workspace. The address of a page names its source
// and thereby its workspace, so that tabs do not depend on each other.
//
// Without configured workspaces, and with a single one, the interface looks as
// it does for a plain list of sources.
type workspace struct {
	ID, Name string
	Repos    []indexer.RepoConfig // in their order, the first opens the workspace
	order    int
	// unnamed marks the built-in workspace without a name of its own, and legacy
	// that of an installation without configured workspaces, whose browsers keep
	// favourites and history without the name of a workspace.
	unnamed, legacy bool
}

// localize gives the unnamed workspaces the name of the language of the reader.
func localize(list []workspace, t dictionary) []workspace {
	for i := range list {
		if list[i].unnamed {
			list[i].Name = t["workspace_default"]
		}
	}
	return list
}

func workspaceURL(id string) string { return "/ui/w/" + url.PathEscape(id) + "/" }

// URL opens the main page of the workspace.
func (ws workspace) URL() string { return workspaceURL(ws.ID) }

// Find is what the filter of a list looks at besides the shown name.
func (ws workspace) Find() string {
	words := []string{ws.ID}
	for _, repo := range ws.Repos {
		words = append(words, repo.Name)
	}
	return strings.Join(words, " ")
}

// Sources link the sources of the workspace.
func (ws workspace) Sources() []link {
	out := make([]link, 0, len(ws.Repos))
	for _, repo := range ws.Repos {
		out = append(out, link{Title: repo.Name, URL: repoURL(repo.Name)})
	}
	return out
}

// workspaces returns the configured workspaces in their order, none for an
// installation without them.
func (h *Handler) workspaces() []workspace {
	var out []workspace
	at := make(map[string]int)
	for _, repo := range h.source.Repos() {
		if repo.WorkspaceID == "" {
			continue
		}
		i, known := at[repo.WorkspaceID]
		if !known {
			i = len(out)
			at[repo.WorkspaceID] = i
			out = append(out, workspace{ID: repo.WorkspaceID, Name: cmp.Or(repo.WorkspaceName, repo.WorkspaceID), order: repo.WorkspaceOrder,
				unnamed: repo.WorkspaceUnnamed, legacy: repo.SharedIndex})
		}
		out[i].Repos = append(out[i].Repos, repo)
	}
	for _, ws := range out {
		slices.SortStableFunc(ws.Repos, func(a, b indexer.RepoConfig) int { return cmp.Compare(a.SourceOrder, b.SourceOrder) })
	}
	slices.SortStableFunc(out, func(a, b workspace) int { return cmp.Compare(a.order, b.order) })
	return out
}

// repos returns the sources in the order in which they are shown.
func (h *Handler) repos() []indexer.RepoConfig {
	list := h.workspaces()
	if len(list) == 0 {
		return h.source.Repos()
	}
	var out []indexer.RepoConfig
	for _, ws := range list {
		out = append(out, ws.Repos...)
	}
	return out
}

func workspaceByID(list []workspace, id string) *workspace {
	if i := slices.IndexFunc(list, func(ws workspace) bool { return ws.ID == id }); i >= 0 {
		return &list[i]
	}
	return nil
}

// workspaceOf returns the workspace which holds a source.
func workspaceOf(list []workspace, repo string) *workspace {
	if i := slices.IndexFunc(list, func(ws workspace) bool {
		return slices.ContainsFunc(ws.Repos, func(r indexer.RepoConfig) bool { return r.Name == repo })
	}); i >= 0 {
		return &list[i]
	}
	return nil
}

// enter puts a page into a workspace. Nil leaves it outside of all, where a
// reader has to choose one: the interface does not guess.
func (data *view) enter(list []workspace, ws *workspace) {
	if len(list) == 0 {
		return
	}
	// Without configured workspaces the built-in one keeps the lists of the
	// browser where they were, also once there are others.
	legacy := func(ws workspace) bool { return ws.legacy && ws.ID == catalog.DefaultID }
	if len(list) == 1 {
		// The only workspace needs no switcher and no name.
		if !legacy(list[0]) {
			data.Shelf = &list[0].ID
		}
		return
	}
	localize(list, data.T)
	if ws != nil && ws.unnamed {
		ws.Name = data.T["workspace_default"]
	}
	data.Workspaces, data.Workspace, data.Shelf = list, ws, new(string)
	switch {
	case ws == nil:
	case legacy(*ws):
		data.Shelf = nil
	default:
		*data.Shelf = ws.ID
	}
}

// openWorkspace leads to the main page of a workspace.
func (h *Handler) openWorkspace(w http.ResponseWriter, r *http.Request) {
	ws := workspaceByID(h.workspaces(), r.PathValue("workspace"))
	if ws == nil && h.manager != nil && h.manager.Refresh(r.Context()) == nil {
		ws = workspaceByID(h.workspaces(), r.PathValue("workspace"))
	}
	if ws == nil {
		h.missing(w, r)
		return
	}
	h.openRepository(w, r, ws.Repos[0])
}

// catalogue lists the workspaces.
func (h *Handler) catalogue(w http.ResponseWriter, r *http.Request) {
	data := h.shell(w, r, "")
	data.Title, data.Heading, data.Catalogue = data.T["workspaces"], data.T["workspaces"], true
	h.sideTree(r, &data, "")
	h.render(w, r, http.StatusOK, "page", data)
}

// roots are the sources of a workspace as the top of its tree. The children of
// the open one are known, the others load theirs when they are opened.
func roots(ws workspace, open string, children []*node) []*node {
	nodes := make([]*node, 0, len(ws.Repos))
	for _, repo := range ws.Repos {
		n := &node{Title: repo.Name, Folder: true, Source: true, Fragment: treeURL(repo.Name, "") + "?root"}
		if repo.Name == open {
			n.Open, n.Children = true, children
		}
		nodes = append(nodes, n)
	}
	return nodes
}

// rootsOf returns the roots of the workspace of a source, or nil where the tree
// begins with the documents: there is one source to show, or no choice of a
// workspace at all.
func (h *Handler) rootsOf(repo, open string, children []*node) []*node {
	list := h.workspaces()
	ws := workspaceOf(list, repo)
	if len(list) < 2 || ws == nil || len(ws.Repos) < 2 {
		return nil
	}
	return roots(*ws, open, children)
}

// withinClient reports whether a file of a shared repository belongs to the
// client of the source. An empty root is the whole repository.
func withinClient(repo indexer.RepoConfig, file string) bool {
	root := clientRoot(repo)
	return root == "" || strings.HasPrefix(path.Clean(file), root+"/")
}

func clientRoot(repo indexer.RepoConfig) string {
	root := strings.Trim(path.Clean("/"+repo.ClientRoot), "/")
	if repo.UsesSnapshot() {
		return ""
	}
	return root
}
