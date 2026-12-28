package main

import (
	"slices"
	"sync"

	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/metrics"
)

// headingBackfills names the Atlas sources which wait for the startup repair of
// their headings. The gauge only counts them, together with Git refreshes.
var headingBackfills pendingSources

type pendingSources struct{ names sync.Map }

func (p *pendingSources) add(repo string)  { p.names.Store(repo, true) }
func (p *pendingSources) done(repo string) { p.names.Delete(repo) }

func (p *pendingSources) anyOf(repos []string) bool {
	return slices.ContainsFunc(repos, func(repo string) bool {
		_, pending := p.names.Load(repo)
		return pending
	})
}

// backfillInProgress reports whether headings of the eligible sources can be
// missing. With workspaces, the repair of one client must not show in the
// answers for another. Without them the coarse status of earlier releases stays.
func backfillInProgress(selection sourceSelection, eligible []string) bool {
	if selection.explicit {
		return headingBackfills.anyOf(eligible)
	}
	return metrics.GetBackfillPendingRepos() > 0 && slices.ContainsFunc(selection.sources, func(source indexer.RepoConfig) bool {
		return source.UsesSnapshot() && slices.Contains(eligible, source.Name)
	})
}
