package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/sourcetree"
)

const maxWorkspaceName = 100

var (
	remoteIDPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	workspaceIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
)

// workspace is one entry of WORKSPACES_CONFIG. The sources are names from
// REPOS_CONFIG, the main one first.
type workspace struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Sources []string `json:"sources"`
}

// remoteIDs gives the stable ID of a repository to every source which has the
// same address, and refuses two IDs for one address.
func (e *envReader) remoteIDs(repos []indexer.RepoConfig) {
	ids := make(map[string]string)
	for _, r := range repos {
		if !r.IsGit() || r.RemoteID == "" {
			continue
		}
		address := r.GitAddress()
		if known := ids[address]; known != "" && known != r.RemoteID {
			e.fail(fmt.Errorf("REPOS_CONFIG: repo %q: another source gives the same repository a different remote_id", r.Name))
			continue
		}
		ids[address] = r.RemoteID
	}
	for i, r := range repos {
		if r.IsGit() && r.RemoteID == "" {
			repos[i].RemoteID = ids[r.GitAddress()]
		}
	}
}

// workspaces assigns every source to its Workspace. Without the setting the
// sources stay as they are.
func (e *envReader) workspaces(raw string, repos []indexer.RepoConfig) {
	if strings.TrimSpace(raw) == "" {
		return
	}
	var list []workspace
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&list); err != nil {
		e.fail(fmt.Errorf("WORKSPACES_CONFIG is not a valid list of workspaces: %w", err))
		return
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		e.fail(errors.New("WORKSPACES_CONFIG has data after the list"))
		return
	}
	// An empty list could mean either mode. It is refused, so that a mistake
	// does not drop the borders between clients.
	if len(list) == 0 {
		e.fail(errors.New("WORKSPACES_CONFIG lists no workspace; leave it unset to run without workspaces"))
		return
	}
	positions := make(map[string]int, len(repos))
	for i, r := range repos {
		positions[r.Name] = i
	}
	ids, names := make(map[string]bool), make(map[string]bool)
	for order, w := range list {
		switch {
		case !workspaceIDPattern.MatchString(w.ID):
			e.fail(fmt.Errorf("WORKSPACES_CONFIG: workspace %d: id %q must have up to 64 lowercase letters, digits, hyphens and underscores", order+1, w.ID))
		case ids[w.ID]:
			e.fail(fmt.Errorf("WORKSPACES_CONFIG: duplicate workspace id %q", w.ID))
		}
		ids[w.ID] = true
		name := strings.ToLower(w.Name)
		switch {
		case w.Name == "" || w.Name != strings.TrimSpace(w.Name) || utf8.RuneCountInString(w.Name) > maxWorkspaceName ||
			strings.ContainsFunc(w.Name, func(r rune) bool { return !unicode.IsPrint(r) }):
			e.fail(fmt.Errorf("WORKSPACES_CONFIG: workspace %q: name must be one line of 1 to %d characters without outer spaces", w.ID, maxWorkspaceName))
		case names[name]:
			e.fail(fmt.Errorf("WORKSPACES_CONFIG: workspace %q: the name %q is taken, readers could not tell the two apart", w.ID, w.Name))
		}
		names[name] = true
		if len(w.Sources) == 0 {
			e.fail(fmt.Errorf("WORKSPACES_CONFIG: workspace %q has no sources", w.ID))
		}
		for sourceOrder, source := range w.Sources {
			i, ok := positions[source]
			if !ok {
				e.fail(fmt.Errorf("WORKSPACES_CONFIG: workspace %q: source %q is not in REPOS_CONFIG", w.ID, source))
				continue
			}
			if owner := repos[i].WorkspaceID; owner != "" {
				e.fail(fmt.Errorf("WORKSPACES_CONFIG: workspace %q: source %q already belongs to workspace %q", w.ID, source, owner))
				continue
			}
			repos[i].WorkspaceID, repos[i].WorkspaceName = w.ID, w.Name
			repos[i].WorkspaceOrder, repos[i].SourceOrder = order, sourceOrder
		}
	}
	for i, r := range repos {
		if r.WorkspaceID == "" {
			e.fail(fmt.Errorf("WORKSPACES_CONFIG: source %q belongs to no workspace", r.Name))
			continue
		}
		for _, other := range repos[:i] {
			if other.WorkspaceID == "" || other.WorkspaceID == r.WorkspaceID || !r.SameGit(other) {
				continue
			}
			if sourcetree.Within(r.ClientRoot, other.ClientRoot) || sourcetree.Within(other.ClientRoot, r.ClientRoot) {
				e.fail(fmt.Errorf("WORKSPACES_CONFIG: sources %q and %q of different workspaces overlap in one Git repository; "+
					"give each a client_root of its own, or a different remote_id if the repositories are not the same", other.Name, r.Name))
			}
		}
	}
}
