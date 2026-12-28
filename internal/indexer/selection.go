package indexer

import "github.com/vibak-mutant/vedasila/internal/sourcetree"

// Indexes reports whether the current settings select a repository-relative path
// for the index. Rows of a path which they no longer select can remain until
// the next pass and must not be served. Snapshots have no such settings.
func (r RepoConfig) Indexes(name string) bool {
	if r.UsesSnapshot() {
		return true
	}
	exclusions, err := sourcetree.NormalizeExclusions(r.Exclude)
	return err == nil && r.selects(name, exclusions)
}
