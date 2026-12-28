package indexer

import "github.com/vibak-mutant/vedasila/internal/store"

type publicConfirmation struct {
	// files is the last confirmed snapshot. It is nil until the first
	// confirmation and is never reset afterwards.
	files map[string]string
	// available is true while the last pass confirmed the source.
	available bool
}

// ConfigurePublicSearch is called at startup, before polling starts.
// Persistent index rows and old successful polls cannot identify what the
// current source URL, branch, prefix and exclusion rules permit.
func (idx *Indexer) ConfigurePublicSearch(names []string) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.publicFiles = make(map[string]publicConfirmation, len(names))
	for _, name := range names {
		idx.publicFiles[name] = publicConfirmation{}
	}
}

func (idx *Indexer) isPublicSource(name string) bool {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	_, ok := idx.publicFiles[name]
	return ok
}

// PublicSearchReady reports whether this process has confirmed every Git source
// of the browser endpoint at least once. It gates readiness: a later failed poll
// withdraws the source from anonymous search, not the pod from its Service.
// Optional Atlas sources must not prevent the pod from serving MCP.
func (idx *Indexer) PublicSearchReady() bool {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	for _, repo := range idx.list() {
		if confirmation, enabled := idx.publicFiles[repo.Name]; enabled && !repo.IsAtlas() && confirmation.files == nil {
			return false
		}
	}
	return true
}

func (idx *Indexer) publicVerificationPending(repo RepoConfig) bool {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	confirmation, enabled := idx.publicFiles[repo.Name]
	return enabled && !repo.IsAtlas() && !confirmation.available
}

// PublicSearchView returns a verifier for the selected, confirmed sources.
// A peer sharing the index may write rows using a different source
// configuration. Its rows must still match a verified path and content ID.
func (idx *Indexer) PublicSearchView(names []string) func(repo, path, revision string) bool {
	versions := idx.PublicSearchVersions(names)
	if versions == nil {
		return nil
	}
	return versions.Allows
}

// PublicSearchVersions returns the immutable verification snapshot used to
// filter index candidates. A multisource search can omit unconfirmed Atlas
// sources. A request for one source requires that source's confirmation.
func (idx *Indexer) PublicSearchVersions(names []string) store.SearchVersions {
	if len(names) == 0 {
		return nil
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	files := make(store.SearchVersions, len(names))
	for _, name := range names {
		confirmed := idx.publicFiles[name]
		if !confirmed.available {
			if repo, ok := idx.FindRepo(name); len(names) > 1 && ok && repo.IsAtlas() {
				continue
			}
			return nil
		}
		files[name] = confirmed.files
	}
	if len(files) == 0 {
		return nil
	}
	return files
}
