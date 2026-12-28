package catalog

import (
	"encoding/json"
	"net/url"
	"slices"
	"strings"

	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/sourcetree"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// The reasons for which a source added in the web interface is not used. The
// configuration wins over it, and its entry and index stay.
const (
	SuspendedSourceName = "source_name"
	SuspendedID         = "id"
	SuspendedName       = "name"
	SuspendedOverlap    = "overlap"
	SuspendedAddress    = "address"
	SuspendedExcluded   = "excluded"
)

// Suspension is a source of the web interface which the configuration of this
// process rules out.
type Suspension struct {
	Source    string
	Workspace string // its name
	Reason    string
}

// view is what one process makes of the catalog.
type view struct {
	repos     []indexer.RepoConfig // configured first
	suspended []Suspension
}

// implicit reports an installation without a configured list of workspaces.
func implicit(static []indexer.RepoConfig) bool {
	return len(static) == 0 || static[0].SharedIndex
}

// configuredWorkspaces are the workspaces of the configuration, in its order.
func configuredWorkspaces(static []indexer.RepoConfig) []store.CatalogWorkspace {
	var out []store.CatalogWorkspace
	if len(static) == 0 {
		return []store.CatalogWorkspace{{ID: DefaultID, Name: DefaultName, Unnamed: true, Origin: store.CatalogConfig}}
	}
	for _, r := range static {
		if r.WorkspaceID == "" || slices.ContainsFunc(out, func(w store.CatalogWorkspace) bool { return w.ID == r.WorkspaceID }) {
			continue
		}
		out = append(out, store.CatalogWorkspace{ID: r.WorkspaceID, Name: r.WorkspaceName, Unnamed: r.WorkspaceUnnamed,
			Origin: store.CatalogConfig, Position: r.WorkspaceOrder})
	}
	slices.SortStableFunc(out, func(a, b store.CatalogWorkspace) int { return a.Position - b.Position })
	return out
}

// restrict applies to a new source what the configured sources of its
// repository keep out, so that no other workspace reads more of it.
func restrict(r *indexer.RepoConfig, static []indexer.RepoConfig) (excluded bool) {
	extensions := r.Extensions
	if len(extensions) == 0 {
		extensions = []string{".md"}
	}
	exclude := slices.Clone(r.Exclude)
	for _, other := range static {
		if !r.SameGit(other) {
			continue
		}
		exclude = append(exclude, other.Exclude...)
		if len(other.Extensions) > 0 {
			extensions = slices.DeleteFunc(slices.Clone(extensions), func(e string) bool {
				return !slices.Contains(other.Extensions, e)
			})
		}
		if r.Interval == "" {
			r.Interval = other.Interval
		}
	}
	slices.Sort(exclude)
	r.Exclude, r.Extensions = slices.Compact(exclude), extensions
	return len(extensions) == 0 || r.ClientRoot != "" && sourcetree.IsExcluded(r.ClientRoot, r.Exclude)
}

// merge combines the configured sources with those of the web interface.
func merge(static []indexer.RepoConfig, content store.Catalog) view {
	out := view{repos: slices.Clone(static)}
	configured := configuredWorkspaces(static)
	staticByID := make(map[string]store.CatalogWorkspace, len(configured))
	staticNames := make(map[string]string, len(configured))
	for _, w := range configured {
		staticByID[w.ID] = w
		if !w.Unnamed {
			staticNames[strings.ToLower(w.Name)] = w.ID
		}
	}
	workspaces := make(map[string]store.CatalogWorkspace, len(content.Workspaces))
	for _, w := range content.Workspaces {
		workspaces[w.ID] = w
	}
	// A name which the web interface gave to the built-in workspace.
	if w, ok := workspaces[DefaultID]; ok && implicit(static) && !w.Unnamed {
		for i := range out.repos {
			if out.repos[i].WorkspaceID == DefaultID {
				out.repos[i].WorkspaceName, out.repos[i].WorkspaceUnnamed = w.Name, false
			}
		}
	}
	nextOrder, orders := len(configured), make(map[string]int)
	sources := slices.Clone(content.Sources)
	slices.SortStableFunc(sources, func(a, b store.CatalogSource) int { return int(a.Seq - b.Seq) })
	for _, src := range sources {
		if src.Origin != store.CatalogUI || src.Retired {
			continue
		}
		w, known := workspaces[src.Workspace]
		if !known {
			continue
		}
		suspend := func(reason string) {
			out.suspended = append(out.suspended, Suspension{Source: src.Name, Workspace: w.Name, Reason: reason})
		}
		// Checked first: the index of a source with such a name is kept apart,
		// whatever else is wrong with the entry.
		if slices.ContainsFunc(static, func(s indexer.RepoConfig) bool { return s.Name == src.Name }) {
			suspend(SuspendedSourceName)
			continue
		}
		var r indexer.RepoConfig
		if err := json.Unmarshal(src.Definition, &r); err != nil {
			suspend(SuspendedAddress)
			continue
		}
		r.Name = src.Name
		// Without a configured list the configured sources join the built-in
		// workspace, also one which the web interface filled first.
		configuredWorkspace, shared := staticByID[w.ID]
		if shared && w.Origin == store.CatalogUI && !implicit(static) {
			suspend(SuspendedID)
			continue
		}
		if owner, taken := staticNames[strings.ToLower(w.Name)]; taken && owner != w.ID && !shared {
			suspend(SuspendedName)
			continue
		}
		remoteID, ok := repository(static, r.URL)
		if !ok {
			suspend(SuspendedAddress)
			continue
		}
		if remoteID != "" {
			r.RemoteID = remoteID
		}
		if r.NormalizeExclusions() != nil || r.NormalizeClientRoot() != nil || restrict(&r, static) {
			suspend(SuspendedExcluded)
			continue
		}
		r.WorkspaceID, r.WorkspaceName, r.WorkspaceUnnamed, r.SharedIndex = w.ID, w.Name, w.Unnamed, implicit(static)
		switch {
		case shared:
			r.WorkspaceOrder = configuredWorkspace.Position
			if !configuredWorkspace.Unnamed {
				r.WorkspaceName, r.WorkspaceUnnamed = configuredWorkspace.Name, false
			}
		default:
			if _, seen := orders[w.ID]; !seen {
				orders[w.ID] = nextOrder
				nextOrder++
			}
			r.WorkspaceOrder = orders[w.ID]
		}
		if slices.ContainsFunc(out.repos, func(other indexer.RepoConfig) bool {
			return other.WorkspaceID != r.WorkspaceID && Overlap(r, other)
		}) {
			suspend(SuspendedOverlap)
			continue
		}
		for _, other := range out.repos {
			if other.WorkspaceID == r.WorkspaceID {
				r.SourceOrder = max(r.SourceOrder, other.SourceOrder+1)
			}
		}
		out.repos = append(out.repos, r)
	}
	return out
}

// definition is what the catalog keeps of a source. It holds no secret: an
// address loses its user and query, and a key stays in its environment variable.
func definition(r indexer.RepoConfig) (json.RawMessage, error) {
	plain := func(raw string, keepUser bool) string {
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		if u.User != nil {
			if _, secret := u.User.Password(); secret || !keepUser {
				u.User = nil
			}
		}
		u.RawQuery, u.Fragment = "", ""
		return u.String()
	}
	if r.URL != "" {
		r.URL = plain(r.URL, strings.HasPrefix(r.URL, "ssh://"))
	}
	if r.APIURL != "" {
		r.APIURL = plain(r.APIURL, false)
	}
	return json.Marshal(r)
}
