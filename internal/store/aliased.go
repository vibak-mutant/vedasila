package store

import (
	"context"
	"strings"
	"sync/atomic"
	"time"
)

// Aliased keeps the index of a configured source apart from the one which a
// source of the web interface built under the same name. The configuration wins:
// its source is served under its name, and its rows are stored under another
// key. The rows of the other source stay as they are, for the day on which the
// conflict ends. Without aliases it changes nothing.
//
// Every method of PgvectorStore which names a source is repeated here.
type Aliased struct {
	*PgvectorStore
	names atomic.Pointer[map[string]bool]
}

// NewAliased wraps a store which has no aliases yet.
func NewAliased(s *PgvectorStore) *Aliased { return &Aliased{PgvectorStore: s} }

// ReservedNamePrefix starts the key of a configured source whose name is taken.
// The configuration refuses a source name which starts with it, so a key is
// never the name of a source.
const ReservedNamePrefix = "\x1fconfigured:"

// SetAliases names the configured sources whose names are taken. Call it before
// the first use of a source.
func (a *Aliased) SetAliases(names []string) {
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	a.names.Store(&set)
}

// swap exchanges the name of an aliased source with its key, in both
// directions. So the rows which keep the name itself show under the key, which
// no source has.
func (a *Aliased) swap(repo string) string {
	set := a.names.Load()
	if set == nil {
		return repo
	}
	if (*set)[repo] {
		return ReservedNamePrefix + repo
	}
	if name, ok := strings.CutPrefix(repo, ReservedNamePrefix); ok && (*set)[name] {
		return name
	}
	return repo
}

func swapKeys[V any](a *Aliased, byRepo map[string]V) map[string]V {
	if byRepo == nil {
		return nil
	}
	out := make(map[string]V, len(byRepo))
	for repo, value := range byRepo {
		out[a.swap(repo)] = value
	}
	return out
}

func (a *Aliased) filter(f SearchFilter) SearchFilter {
	if f.Repos != nil {
		repos := make([]string, len(f.Repos))
		for i, repo := range f.Repos {
			repos[i] = a.swap(repo)
		}
		f.Repos = repos
	}
	f.Roots, f.Versions = swapKeys(a, f.Roots), SearchVersions(swapKeys(a, f.Versions))
	f.Exclude, f.Prefixes = swapKeys(a, f.Exclude), swapKeys(a, f.Prefixes)
	return f
}

func (a *Aliased) results(found []SearchResult, err error) ([]SearchResult, error) {
	for i := range found {
		found[i].Repo = a.swap(found[i].Repo)
	}
	return found, err
}

func (a *Aliased) headings(found []HeadingRow, err error) ([]HeadingRow, error) {
	for i := range found {
		found[i].Repo = a.swap(found[i].Repo)
	}
	return found, err
}

func (a *Aliased) binding(b SourceBinding) SourceBinding {
	b.Repo = a.swap(b.Repo)
	return b
}

func (a *Aliased) PinSources(sources []SourceBinding) {
	pinned := make([]SourceBinding, len(sources))
	for i, b := range sources {
		pinned[i] = a.binding(b)
	}
	a.PgvectorStore.PinSources(pinned)
}

func (a *Aliased) ClaimSource(ctx context.Context, b SourceBinding, takeover bool, lease time.Duration) (bool, error) {
	return a.PgvectorStore.ClaimSource(ctx, a.binding(b), takeover, lease)
}

func (a *Aliased) ForgetSource(ctx context.Context, b SourceBinding) error {
	return a.PgvectorStore.ForgetSource(ctx, a.binding(b))
}

func (a *Aliased) ConfirmSource(ctx context.Context, b SourceBinding) error {
	return a.PgvectorStore.ConfirmSource(ctx, a.binding(b))
}

func (a *Aliased) TryLockRepo(ctx context.Context, repo string) (func(), bool, error) {
	return a.PgvectorStore.TryLockRepo(ctx, a.swap(repo))
}

func (a *Aliased) TryLockSourcePoll(ctx context.Context, repo string) (func(), SourcePollRecorder, bool, error) {
	return a.PgvectorStore.TryLockSourcePoll(ctx, a.swap(repo))
}

func (a *Aliased) ReadSourcePoll(ctx context.Context, repo string) (SourcePollState, error) {
	return a.PgvectorStore.ReadSourcePoll(ctx, a.swap(repo))
}

func (a *Aliased) Insert(ctx context.Context, repo string, docs []Document) error {
	return a.PgvectorStore.Insert(ctx, a.swap(repo), docs)
}

func (a *Aliased) StageGitBatch(ctx context.Context, repo string, docs []Document) error {
	return a.PgvectorStore.StageGitBatch(ctx, a.swap(repo), docs)
}

func (a *Aliased) PublishGitFile(ctx context.Context, repo string, file GitGeneration) error {
	return a.PgvectorStore.PublishGitFile(ctx, a.swap(repo), file)
}

func (a *Aliased) DiscardGitStage(ctx context.Context, repo, run string) error {
	return a.PgvectorStore.DiscardGitStage(ctx, a.swap(repo), run)
}

func (a *Aliased) FileRevision(ctx context.Context, repo, path string) (string, error) {
	return a.PgvectorStore.FileRevision(ctx, a.swap(repo), path)
}

func (a *Aliased) ReplaceAtlas(ctx context.Context, repo string, docs []Document, headings []HeadingRow) error {
	return a.PgvectorStore.ReplaceAtlas(ctx, a.swap(repo), docs, headings)
}

func (a *Aliased) ReplaceAtlasDocuments(ctx context.Context, repo string, docs []Document, headings []HeadingRow, source string, rendered map[string]string) error {
	return a.PgvectorStore.ReplaceAtlasDocuments(ctx, a.swap(repo), docs, headings, source, rendered)
}

func (a *Aliased) EnsureAtlasDocuments(ctx context.Context, repo, source, revision string, rendered map[string]string) error {
	return a.PgvectorStore.EnsureAtlasDocuments(ctx, a.swap(repo), source, revision, rendered)
}

func (a *Aliased) LoadAtlasDocuments(ctx context.Context, repo, source string) (string, map[string]string, error) {
	return a.PgvectorStore.LoadAtlasDocuments(ctx, a.swap(repo), source)
}

func (a *Aliased) HeadingVersions(ctx context.Context, repo string, parserVersion int, treePaths []string) (map[string]string, error) {
	return a.PgvectorStore.HeadingVersions(ctx, a.swap(repo), parserVersion, treePaths)
}

func (a *Aliased) SyncHeadings(ctx context.Context, repo, path, blobSHA string, parserVersion int, headings []HeadingRow) error {
	return a.PgvectorStore.SyncHeadings(ctx, a.swap(repo), path, blobSHA, parserVersion, headings)
}

func (a *Aliased) SyncEmptyHeadings(ctx context.Context, repo, path, blobSHA string, parserVersion int) error {
	return a.PgvectorStore.SyncEmptyHeadings(ctx, a.swap(repo), path, blobSHA, parserVersion)
}

func (a *Aliased) Delete(ctx context.Context, repo, path string) error {
	return a.PgvectorStore.Delete(ctx, a.swap(repo), path)
}

func (a *Aliased) DeleteGeneration(ctx context.Context, repo, hash string) error {
	return a.PgvectorStore.DeleteGeneration(ctx, a.swap(repo), hash)
}

func (a *Aliased) DeleteExceptHash(ctx context.Context, repo, keepHash string) error {
	return a.PgvectorStore.DeleteExceptHash(ctx, a.swap(repo), keepHash)
}

func (a *Aliased) MarkFileEmpty(ctx context.Context, repo, path, blobSHA string) error {
	return a.PgvectorStore.MarkFileEmpty(ctx, a.swap(repo), path, blobSHA)
}

func (a *Aliased) DeleteRepo(ctx context.Context, repo string) error {
	return a.PgvectorStore.DeleteRepo(ctx, a.swap(repo))
}

func (a *Aliased) GetTracking(ctx context.Context, repo string) (map[string]string, error) {
	return a.PgvectorStore.GetTracking(ctx, a.swap(repo))
}

func (a *Aliased) ListPaths(ctx context.Context, repo string) ([]string, error) {
	return a.PgvectorStore.ListPaths(ctx, a.swap(repo))
}

func (a *Aliased) PendingSectionMetadata(ctx context.Context, repo string, limit int) (map[string]bool, error) {
	return a.PgvectorStore.PendingSectionMetadata(ctx, a.swap(repo), limit)
}

func (a *Aliased) Search(ctx context.Context, vec []float32, k int, filter SearchFilter, queryText string) ([]SearchResult, error) {
	return a.results(a.PgvectorStore.Search(ctx, vec, k, a.filter(filter), queryText))
}

func (a *Aliased) SearchFullText(ctx context.Context, query string, k int, filter SearchFilter) ([]SearchResult, error) {
	return a.results(a.PgvectorStore.SearchFullText(ctx, query, k, a.filter(filter)))
}

func (a *Aliased) SearchFullTextSections(ctx context.Context, query string, k int, filter SearchFilter) ([]SearchResult, error) {
	return a.results(a.PgvectorStore.SearchFullTextSections(ctx, query, k, a.filter(filter)))
}

func (a *Aliased) RegexScan(ctx context.Context, pattern string, filter SearchFilter, limit int) ([]SearchResult, error) {
	return a.results(a.PgvectorStore.RegexScan(ctx, pattern, a.filter(filter), limit))
}

func (a *Aliased) SearchHeadings(ctx context.Context, query string, queryVec []float32, filter SearchFilter, limit int) ([]HeadingResult, bool, error) {
	found, degraded, err := a.PgvectorStore.SearchHeadings(ctx, query, queryVec, a.filter(filter), limit)
	for i := range found {
		found[i].Repo = a.swap(found[i].Repo)
	}
	return found, degraded, err
}

func (a *Aliased) SaveHeadings(ctx context.Context, repo, path string, headings []HeadingRow) error {
	return a.PgvectorStore.SaveHeadings(ctx, a.swap(repo), path, headings)
}

func (a *Aliased) DeleteHeadingsForPath(ctx context.Context, repo, path string) error {
	return a.PgvectorStore.DeleteHeadingsForPath(ctx, a.swap(repo), path)
}

func (a *Aliased) DeleteHeadingsForRepo(ctx context.Context, repo string) error {
	return a.PgvectorStore.DeleteHeadingsForRepo(ctx, a.swap(repo))
}

func (a *Aliased) DeleteHeadingsExceptPaths(ctx context.Context, repo string, keepPaths []string) error {
	return a.PgvectorStore.DeleteHeadingsExceptPaths(ctx, a.swap(repo), keepPaths)
}

func (a *Aliased) ListHeadingsForFile(ctx context.Context, repo, exactPath string, maxDepth int) ([]HeadingRow, error) {
	return a.headings(a.PgvectorStore.ListHeadingsForFile(ctx, a.swap(repo), exactPath, maxDepth))
}

func (a *Aliased) ListCurrentHeadingsForFile(ctx context.Context, repo, exactPath string, maxDepth, parserVersion int) ([]HeadingRow, error) {
	return a.headings(a.PgvectorStore.ListCurrentHeadingsForFile(ctx, a.swap(repo), exactPath, maxDepth, parserVersion))
}

func (a *Aliased) ListHeadingsByPrefix(ctx context.Context, repo, prefix string, maxDepth int) ([]HeadingRow, error) {
	return a.headings(a.PgvectorStore.ListHeadingsByPrefix(ctx, a.swap(repo), prefix, maxDepth))
}

func (a *Aliased) GetHeadingByPath(ctx context.Context, repo, path, headingPath string) (*HeadingRow, error) {
	found, err := a.PgvectorStore.GetHeadingByPath(ctx, a.swap(repo), path, headingPath)
	if found != nil {
		found.Repo = a.swap(found.Repo)
	}
	return found, err
}

func (a *Aliased) ClaimPendingHeadings(ctx context.Context, batch int) ([]PendingHeading, error) {
	pending, err := a.PgvectorStore.ClaimPendingHeadings(ctx, batch)
	for i := range pending {
		pending[i].Repo = a.swap(pending[i].Repo)
	}
	return pending, err
}

func (a *Aliased) RefundHeadingAttempts(ctx context.Context, keys []HeadingKey) error {
	swapped := make([]HeadingKey, len(keys))
	for i, key := range keys {
		key.Repo = a.swap(key.Repo)
		swapped[i] = key
	}
	return a.PgvectorStore.RefundHeadingAttempts(ctx, swapped)
}

func (a *Aliased) UpdateHeadingEmbedding(ctx context.Context, h PendingHeading, embedding []float32) error {
	h.Repo = a.swap(h.Repo)
	return a.PgvectorStore.UpdateHeadingEmbedding(ctx, h, embedding)
}

func (a *Aliased) CountHeadings(ctx context.Context, repo string) (int, int, error) {
	return a.PgvectorStore.CountHeadings(ctx, a.swap(repo))
}

func (a *Aliased) HeadingIndexStats(ctx context.Context, repo string) (HeadingIndexStats, error) {
	return a.PgvectorStore.HeadingIndexStats(ctx, a.swap(repo))
}
