package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/vibak-mutant/vedasila/internal/sourcetree"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// NormalizeClientRoot canonicalizes the directory of the client. Only a Git
// source has one.
func (r *RepoConfig) NormalizeClientRoot() error {
	root, err := sourcetree.NormalizeRoot(r.ClientRoot)
	if err != nil {
		return fmt.Errorf("client_root %w", err)
	}
	if root != "" && !r.IsGit() {
		return errors.New("client_root requires a Git source")
	}
	r.ClientRoot = root
	return nil
}

// inClient is the boundary which no path of a Git source passes, whatever the
// other settings select.
func (r RepoConfig) inClient(name string) bool { return sourcetree.Within(name, r.ClientRoot) }

// GitAddress normalizes the address of a repository: HTTPS and SSH on their
// usual ports, a user, a closing slash and ".git" make no difference.
func (r RepoConfig) GitAddress() string {
	host, port, name := splitAddress(r.URL)
	if port != "" {
		host += ":" + port
	}
	return host + name
}

func splitAddress(raw string) (host, port, name string) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", raw
	}
	port = u.Port()
	if u.Scheme == "https" && port == "443" || u.Scheme == "ssh" && port == "22" {
		port = ""
	}
	return strings.TrimSuffix(strings.ToLower(u.Hostname()), "."), port, strings.TrimSuffix(path.Clean("/"+u.Path), ".git")
}

// gitKey names the repository for the queue of its writes. Without a stable ID
// it ignores the port and letter case: servers often take SSH on another port
// than HTTPS. Two repositories which share a key by accident only wait for each
// other.
func (r RepoConfig) gitKey() string {
	if r.RemoteID != "" {
		return "id:" + r.RemoteID
	}
	host, _, name := splitAddress(r.URL)
	return "address:" + strings.ToLower(host+name)
}

// SameGit reports whether two sources read one repository, as far as their
// settings tell. Two stable IDs decide. Otherwise a doubt counts as the same.
func (r RepoConfig) SameGit(other RepoConfig) bool {
	if !r.IsGit() || !other.IsGit() {
		return false
	}
	if r.RemoteID != "" && other.RemoteID != "" {
		return r.RemoteID == other.RemoteID
	}
	r.RemoteID, other.RemoteID = "", ""
	return r.gitKey() == other.gitKey()
}

// binding identifies the data of the source in a persistent index.
func (idx *Indexer) binding(r RepoConfig) store.SourceBinding {
	b := store.SourceBinding{Repo: r.Name, Workspace: r.WorkspaceID, Kind: r.sourceKey()}
	if r.IsAtlas() {
		// The identity of the published documents: another credential can show
		// another model. It holds neither the address nor the credential.
		if client := idx.atlasClients[r.Name]; client != nil {
			b.RemoteID = client.SnapshotSource()
		}
		return b
	}
	b.Branch, b.ClientRoot, b.RemoteID, b.RemoteURL = r.Branch, r.ClientRoot, r.RemoteID, r.GitAddress()
	b.Selection = r.selectionFingerprint()
	return b
}

// selectionFingerprint names the documents which the settings select, as far
// as selects applies them. Order, repetition and spelling make no difference.
// client_root is part of the binding itself.
func (r RepoConfig) selectionFingerprint() string {
	set := func(values []string) []string {
		return slices.Compact(slices.Sorted(slices.Values(values)))
	}
	exclusions, err := sourcetree.NormalizeExclusions(r.Exclude)
	if err != nil {
		exclusions = r.Exclude // refused before any listing
	}
	hash := sha256.New()
	for _, values := range [][]string{{path.Clean(r.Path)}, set(r.Extensions), set(exclusions)} {
		fmt.Fprintf(hash, "%d:", len(values))
		for _, value := range values {
			fmt.Fprintf(hash, "%d:%s", len(value), value)
		}
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// pin makes a persistent store hide rows which belong to another client from
// the first request on. Without configured workspaces nothing changes.
func (idx *Indexer) pin(repos []RepoConfig) {
	binder, ok := idx.store.(store.SourceBinder)
	if !ok {
		return
	}
	var sources []store.SourceBinding
	for _, r := range repos {
		if r.Isolated() {
			sources = append(sources, idx.binding(r))
		}
	}
	if len(sources) > 0 {
		binder.PinSources(sources)
	}
}

// bindSource runs under the repo lock before a pass touches the index. The
// first claim of a process wins over another instance, as a rollout expects.
// Later ones yield to it, or two instances would remove each other's index for
// as long as both run. The lease ends that when the other instance is gone.
func (idx *Indexer) bindSource(ctx context.Context, r RepoConfig) error {
	binder, ok := idx.store.(store.SourceBinder)
	if !ok {
		return nil
	}
	if !r.Isolated() {
		return binder.ForgetSource(ctx, idx.binding(r))
	}
	_, claimed := idx.claimed.Load(r.Name)
	reset, err := binder.ClaimSource(ctx, idx.binding(r), !claimed, 2*r.ParseInterval()+time.Minute)
	if err != nil {
		return err
	}
	idx.claimed.Store(r.Name, true)
	if reset {
		slog.Warn("source index removed: it held data of another configuration or of unknown origin", "repo", r.Name, "workspace", r.WorkspaceID)
	}
	return nil
}

// confirmSource records what a complete pass has indexed without Workspaces.
func (idx *Indexer) confirmSource(ctx context.Context, r RepoConfig) {
	binder, ok := idx.store.(store.SourceBinder)
	if !ok || r.Isolated() {
		return
	}
	b := idx.binding(r)
	b.Workspace = "" // of no workspace in particular, see SharedIndex
	if err := binder.ConfirmSource(ctx, b); err != nil {
		slog.Warn("source binding not recorded", "repo", r.Name, "reason", safeFailureReason(err))
	}
}

// claimPending reports a source whose index this process does not show yet.
func (idx *Indexer) claimPending(r RepoConfig) bool {
	if _, ok := idx.store.(store.SourceBinder); !ok || !r.Isolated() {
		return false
	}
	_, claimed := idx.claimed.Load(r.Name)
	return !claimed
}
