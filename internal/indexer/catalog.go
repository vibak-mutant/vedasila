package indexer

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Readers take an immutable snapshot. Catalog changes publish a new snapshot
// without changing any source already in use.

// polling is what StartPolling started. It takes further sources until the
// process stops. catalogMu guards it.
type polling struct {
	ctx    context.Context
	ready  *atomic.Bool
	wg     sync.WaitGroup
	closed bool // no source joins once the shutdown waits
	cancel map[string]context.CancelFunc
}

// list returns the current snapshot. Callers must not change it.
func (idx *Indexer) list() []RepoConfig {
	if repos := idx.snapshot.Load(); repos != nil {
		return *repos
	}
	return nil
}

func (idx *Indexer) publish(repos []RepoConfig) {
	idx.snapshot.Store(&repos)
}

// AddSources adds the sources whose names the indexer does not have yet and
// reports how many. It pins the bindings of the complete new list before any
// reader can see a new source, so that no row of it can be shown unchecked.
// Only Git sources can be added: the clients of other sources are made by New.
func (idx *Indexer) AddSources(repos []RepoConfig) int {
	return idx.syncSources(repos, false)
}

// SyncCatalogSources installs new sources and stops polling retired ones.
func (idx *Indexer) SyncCatalogSources(repos []RepoConfig) int {
	return idx.syncSources(repos, true)
}

func (idx *Indexer) syncSources(repos []RepoConfig, retire bool) int {
	idx.catalogMu.Lock()
	defer idx.catalogMu.Unlock()
	current := idx.list()
	next := slices.Clone(current)
	if retire {
		next = slices.DeleteFunc(next, func(r RepoConfig) bool {
			if slices.ContainsFunc(repos, func(configured RepoConfig) bool { return r.Name == configured.Name }) {
				return false
			}
			if idx.polls != nil {
				if stop := idx.polls.cancel[r.Name]; stop != nil {
					stop()
					delete(idx.polls.cancel, r.Name)
				}
			}
			return true
		})
	}
	var added []RepoConfig
	for _, r := range repos {
		if !r.IsGit() || slices.ContainsFunc(next, func(have RepoConfig) bool { return have.Name == r.Name }) {
			continue
		}
		next = append(next, r)
		added = append(added, r)
	}
	if len(added) == 0 && len(next) == len(current) {
		return 0
	}
	idx.pin(next)
	idx.publish(next)
	for _, r := range added {
		initializeMetrics(r.Name)
		if idx.polls != nil && !idx.polls.closed {
			idx.startSource(r)
		}
	}
	return len(added)
}

// startSource runs the passes of one source until the context of the polling
// ends. The caller holds catalogMu.
func (idx *Indexer) startSource(repo RepoConfig) {
	p := idx.polls
	ctx, cancel := context.WithCancel(p.ctx)
	p.cancel[repo.Name] = cancel
	if repo.IsGit() {
		p.wg.Go(func() { idx.keepGitClone(ctx, repo) })
	}
	p.wg.Go(func() {
		slog.Info("starting initial index", "repo", repo.Name)
		result := idx.pollRepo(ctx, repo, p.ready)
		slog.Info("initial index done", "repo", repo.Name, "message", result.Message,
			"files", result.ProcessedFiles, "chunks", result.TotalChunks)
		idx.UpdateReadiness(ctx, p.ready, result)

		ticker := time.NewTicker(repo.ParseInterval())
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				res := idx.pollRepo(ctx, repo, p.ready)
				if res.TotalChunks > 0 || res.ProcessedFiles > 0 {
					slog.Info("poll index done", "repo", repo.Name, "message", res.Message,
						"files", res.ProcessedFiles, "chunks", res.TotalChunks)
				}
				idx.UpdateReadiness(ctx, p.ready, res)
			case <-ctx.Done():
				return
			}
		}
	})
}

// confirmEmptyIndex records the rebuild of an index without any source, at the
// start and then repeatedly: no pass would do it, and the process which cleared
// the index may have ended first. ConfirmCatalog refuses if the catalog holds a
// source which this process does not know.
func (idx *Indexer) confirmEmptyIndex(ctx context.Context) {
	ticker := time.NewTicker(cmp.Or(idx.emptyCheck, 10*time.Second))
	defer ticker.Stop()
	for {
		if len(idx.list()) == 0 {
			idx.confirmRebuilt(ctx, idx.lastClear(ctx))
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// StartPolling launches background goroutines that periodically index each
// source, also those which AddSources adds later. It updates the shared index
// readiness flag and returns a shutdown join.
func (idx *Indexer) StartPolling(ctx context.Context, ready *atomic.Bool) (wait func()) {
	// Check store once before spawning goroutines to avoid N redundant queries.
	searchable, err := idx.store.HasSearchableRows(ctx)
	switch {
	case err != nil:
		slog.Warn("index check failed, readiness waits for the first successful index", "error", err)
	case searchable:
		ready.Store(true)
		slog.Info("existing search index available")
	}

	idx.catalogMu.Lock()
	defer idx.catalogMu.Unlock()
	p := &polling{ctx: ctx, ready: ready, cancel: make(map[string]context.CancelFunc)}
	idx.polls = p
	for _, repo := range idx.list() {
		initializeMetrics(repo.Name)
		idx.startSource(repo)
	}
	p.wg.Go(func() { idx.runSourceMetricsUpdater(ctx) })
	if idx.emptyIsReady {
		p.wg.Go(func() { idx.confirmEmptyIndex(ctx) })
	}

	return func() {
		idx.catalogMu.Lock()
		p.closed = true
		idx.catalogMu.Unlock()
		p.wg.Wait()
	}
}
