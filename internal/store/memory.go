package store

import (
	"container/heap"
	"context"
	"fmt"
	"github.com/vibak-mutant/vedasila/internal/sectionmeta"
	"maps"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// MemoryStore is a thread-safe in-memory vector store with cosine similarity
// search. It mirrors PgvectorStore's chunk semantics — inserts are
// idempotent on (repo, path, hash, content hash), tracking is derived from
// the stored hashes plus empty-file markers — so indexer behaviour exercised
// against it matches production. The embedding cache and the heading index
// are no-ops.
type MemoryStore struct {
	mu             sync.RWMutex
	docs           []Document
	gitStage       map[string]map[gitFileKey]map[ContentHash]Document
	keys           map[memDocKey]struct{}       // uniqueness, mirrors idx_chunks_unique
	emptyFiles     map[string]map[string]string // repo -> path -> blob SHA
	sourcePolls    map[string]memorySourcePoll  // last successful snapshot by configured repo
	atlasDocuments map[string]atlasDocuments
	cleared        int64 // see ClearMarker
	rebuilt        int64
}

type memDocKey struct {
	repo, path, hash string
	contentHash      ContentHash
}

// NewMemoryStore creates a new empty MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		gitStage:       make(map[string]map[gitFileKey]map[ContentHash]Document),
		keys:           make(map[memDocKey]struct{}),
		emptyFiles:     make(map[string]map[string]string),
		sourcePolls:    make(map[string]memorySourcePoll),
		atlasDocuments: make(map[string]atlasDocuments),
	}
}

func (s *MemoryStore) Insert(_ context.Context, repo string, docs []Document) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.insertLocked(repo, docs)
	return nil
}

func (s *MemoryStore) insertLocked(repo string, docs []Document) {
	for _, d := range docs {
		d.Repo = repo
		k := memDocKey{repo, d.Path, d.Hash, d.ContentHash}
		if _, dup := s.keys[k]; dup {
			continue
		}
		s.keys[k] = struct{}{}
		s.docs = append(s.docs, d)
	}
}

// ReplaceAtlas swaps the repo in one critical section. Like SaveHeadings,
// the in-memory backend does not persist a separate heading index.
func (s *MemoryStore) ReplaceAtlas(ctx context.Context, repo string, docs []Document, _ []HeadingRow) error {
	return s.replaceAtlas(ctx, repo, docs, "", nil)
}

func (s *MemoryStore) replaceAtlas(ctx context.Context, repo string, docs []Document, source string, rendered map[string]string) error {
	if err := validateAtlasGeneration(docs); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	s.deleteWhere(func(d Document) bool { return d.Repo == repo })
	delete(s.emptyFiles, repo)
	s.insertLocked(repo, docs)
	delete(s.atlasDocuments, repo)
	if rendered != nil {
		s.atlasDocuments[repo] = atlasDocuments{source, docs[0].Hash, maps.Clone(rendered)}
	}
	return nil
}

// deleteWhere removes documents matching drop. Caller holds s.mu.
func (s *MemoryStore) deleteWhere(drop func(Document) bool) {
	filtered := make([]Document, 0, len(s.docs))
	for _, d := range s.docs {
		if drop(d) {
			delete(s.keys, memDocKey{d.Repo, d.Path, d.Hash, d.ContentHash})
			continue
		}
		filtered = append(filtered, d)
	}
	s.docs = filtered
}

func (s *MemoryStore) deleteEmptyMarker(repo, path string) {
	if t, ok := s.emptyFiles[repo]; ok {
		delete(t, path)
	}
}

func (s *MemoryStore) Delete(_ context.Context, repo string, path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteWhere(func(d Document) bool { return d.Repo == repo && d.Path == path })
	s.deleteEmptyMarker(repo, path)
	return nil
}

func (s *MemoryStore) DeleteGeneration(_ context.Context, repo, hash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteWhere(func(d Document) bool { return d.Repo == repo && d.Hash == hash })
	return nil
}

func (s *MemoryStore) DeleteExceptHash(_ context.Context, repo, keepHash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteWhere(func(d Document) bool { return d.Repo == repo && d.Hash != keepHash })
	return nil
}

func (s *MemoryStore) MarkFileEmpty(_ context.Context, repo, path, blobSHA string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteWhere(func(d Document) bool { return d.Repo == repo && d.Path == path })
	if s.emptyFiles[repo] == nil {
		s.emptyFiles[repo] = make(map[string]string)
	}
	s.emptyFiles[repo][path] = blobSHA
	return nil
}

func (s *MemoryStore) DeleteRepo(_ context.Context, repo string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteWhere(func(d Document) bool { return d.Repo == repo })
	delete(s.emptyFiles, repo)
	delete(s.atlasDocuments, repo)
	delete(s.gitStage, repo)
	return nil
}

func (s *MemoryStore) Search(_ context.Context, queryVec []float32, k int, filter SearchFilter, _ string) ([]SearchResult, error) {
	if k <= 0 {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	if len(s.docs) == 0 {
		return nil, nil
	}

	h := &minHeap{}
	heap.Init(h)

	for _, d := range s.docs {
		if !filter.matchesChunk(d.Repo, d.Path, d.Hash) {
			continue
		}
		score := cosineSimilarity(queryVec, d.Vector)
		if h.Len() < k {
			heap.Push(h, SearchResult{Document: d, Score: score})
		} else if score > (*h)[0].Score {
			(*h)[0] = SearchResult{Document: d, Score: score}
			heap.Fix(h, 0)
		}
	}

	results := make([]SearchResult, h.Len())
	for i := len(results) - 1; i >= 0; i-- {
		results[i] = heap.Pop(h).(SearchResult)
	}
	return results, nil
}

var lexicalWords = regexp.MustCompile(`[\pL\pN_]+`)

// The in-memory backend has no PostgreSQL dictionaries. Use whole words and
// the same per-document and repository boundaries as the persistent backend.
func (s *MemoryStore) SearchFullText(ctx context.Context, query string, k int, filter SearchFilter) ([]SearchResult, error) {
	return s.lexicalSearch(ctx, query, k, filter, false)
}
func (s *MemoryStore) SearchFullTextSections(ctx context.Context, query string, k int, filter SearchFilter) ([]SearchResult, error) {
	return s.lexicalSearch(ctx, query, k, filter, true)
}
func (s *MemoryStore) lexicalSearch(ctx context.Context, query string, k int, filter SearchFilter, sections bool) ([]SearchResult, error) {
	if k <= 0 {
		return nil, nil
	}
	terms := make(map[string]bool)
	for _, w := range lexicalWords.FindAllString(strings.ToLower(query), -1) {
		terms[w] = true
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	type scope struct {
		repo, path string
		meta       sectionmeta.Meta
	}
	best := make(map[scope]SearchResult)
	for _, d := range s.docs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !filter.matchesChunk(d.Repo, d.Path, d.Hash) {
			continue
		}
		matched := make(map[string]bool)
		body := d.EmbedText
		if body == "" {
			body = d.Text
		}
		for _, w := range lexicalWords.FindAllString(strings.ToLower(body), -1) {
			if terms[w] {
				matched[w] = true
			}
		}
		key := scope{repo: d.Repo, path: d.Path}
		if sections && d.SectionMeta != nil {
			key.meta = *d.SectionMeta
		}
		if score := float32(len(matched)); score > best[key].Score {
			best[key] = SearchResult{Document: d, Score: score}
		}
	}
	out := make([]SearchResult, 0, len(best))
	for _, r := range best {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		if a.Repo != b.Repo {
			return a.Repo < b.Repo
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		return a.Text < b.Text
	})
	return out[:min(k, len(out))], nil
}

func (s *MemoryStore) Clear(_ context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.docs = nil
	s.keys = make(map[memDocKey]struct{})
	s.emptyFiles = make(map[string]map[string]string)
	clear(s.atlasDocuments)
	clear(s.gitStage)
	s.cleared++
	return nil
}

func (s *MemoryStore) HasSearchableRows(ctx context.Context) (bool, error) {
	n, err := s.Len(ctx)
	return n > 0, err
}

func (s *MemoryStore) Len(_ context.Context) (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.docs), nil
}

// GetTracking mirrors PgvectorStore.GetTracking: version of the single
// generation per path, "" for a path with several generations or both chunks
// and an empty-file marker.
func (s *MemoryStore) GetTracking(_ context.Context, repo string) (map[string]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	hashes := make(map[string]map[string]struct{})
	for _, d := range s.docs {
		if d.Repo != repo || d.Hash == "" {
			continue
		}
		if hashes[d.Path] == nil {
			hashes[d.Path] = make(map[string]struct{})
		}
		hashes[d.Path][d.Hash] = struct{}{}
	}
	out := make(map[string]string, len(hashes))
	for path, set := range hashes {
		if len(set) != 1 {
			out[path] = ""
			continue
		}
		for h := range set {
			out[path] = TrackingVersion(h)
		}
	}
	for path, sha := range s.emptyFiles[repo] {
		if _, dup := out[path]; dup {
			out[path] = ""
			continue
		}
		out[path] = sha
	}
	return out, nil
}

func (s *MemoryStore) ListPaths(_ context.Context, repo string) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	seen := make(map[string]struct{})
	var paths []string
	for _, d := range s.docs {
		if repo != "" && d.Repo != repo {
			continue
		}
		if _, ok := seen[d.Path]; !ok {
			seen[d.Path] = struct{}{}
			paths = append(paths, d.Path)
		}
	}
	sort.Strings(paths)
	return paths, nil
}

// RegexScan returns chunks matching a regex pattern, optionally filtered by repo.
// Docs are snapshotted under RLock and then scanned without holding the lock,
// so Write operations are not blocked during potentially slow regex matching.
func (s *MemoryStore) RegexScan(ctx context.Context, pattern string, filter SearchFilter, limit int) ([]SearchResult, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("invalid regex: %w", err)
	}

	// Snapshot docs under RLock, then release immediately.
	// This avoids holding the lock during regex scanning which can be slow,
	// and prevents blocking concurrent Write/Insert/Delete operations.
	s.mu.RLock()
	snapshot := make([]Document, len(s.docs))
	copy(snapshot, s.docs)
	s.mu.RUnlock()

	var matches []SearchResult
	for i, d := range snapshot {
		if i%100 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if !filter.matchesChunk(d.Repo, d.Path, d.Hash) {
			continue
		}
		if re.MatchString(d.Text) {
			matches = append(matches, SearchResult{
				Document: Document{Repo: d.Repo, Path: d.Path, Filename: d.Filename, Text: d.Text},
				Score:    1.0,
			})
			if len(matches) >= limit {
				break
			}
		}
	}
	return matches, nil
}

// MemoryStore's cache methods are true no-ops: every Get misses, every Put
// succeeds silently. This keeps unit tests that rely on MemoryStore working
// without pulling the cache layer into scope.

func (s *MemoryStore) GetCachedEmbeddings(_ context.Context, hashes []ContentHash) (map[ContentHash][]float32, error) {
	return map[ContentHash][]float32{}, nil
}

func (s *MemoryStore) PutCachedEmbeddings(_ context.Context, _ []CachedEmbedding) error {
	return nil
}

func (s *MemoryStore) GCCacheExpired(_ context.Context, _ time.Duration) (int, error) {
	return 0, nil
}

func (s *MemoryStore) CacheStats(_ context.Context) (int, int64, error) {
	return 0, 0, nil
}

// Heading-index stubs. MemoryStore is used by unit tests that do not exercise
// heading semantics; all methods return zero values without storing state.

func (s *MemoryStore) SaveHeadings(_ context.Context, _, _ string, _ []HeadingRow) error {
	return nil
}

func (s *MemoryStore) DeleteHeadingsForPath(_ context.Context, _, _ string) error {
	return nil
}

func (s *MemoryStore) DeleteHeadingsForRepo(_ context.Context, _ string) error {
	return nil
}

func (s *MemoryStore) DeleteHeadingsExceptPaths(_ context.Context, _ string, _ []string) error {
	return nil
}

func (s *MemoryStore) TruncateHeadings(_ context.Context) error {
	return nil
}

func (s *MemoryStore) SearchHeadings(_ context.Context, _ string, qv []float32, _ SearchFilter, _ int) ([]HeadingResult, bool, error) {
	// Honour the documented contract: degraded=true when queryVec is empty/nil.
	return nil, len(qv) == 0, nil
}

func (s *MemoryStore) ListHeadingsForFile(_ context.Context, _, _ string, _ int) ([]HeadingRow, error) {
	return nil, nil
}

func (s *MemoryStore) ListHeadingsByPrefix(_ context.Context, _, _ string, _ int) ([]HeadingRow, error) {
	return nil, nil
}

func (s *MemoryStore) GetHeadingByPath(_ context.Context, _, _, _ string) (*HeadingRow, error) {
	return nil, nil
}

func (s *MemoryStore) ClaimPendingHeadings(_ context.Context, _ int) ([]PendingHeading, error) {
	return nil, nil
}

func (s *MemoryStore) RefundHeadingAttempts(_ context.Context, _ []HeadingKey) error {
	return nil
}

func (s *MemoryStore) UpdateHeadingEmbedding(_ context.Context, _ PendingHeading, _ []float32) error {
	return nil
}

func (s *MemoryStore) CountHeadings(_ context.Context, _ string) (int, int, error) {
	return 0, 0, nil
}

func (s *MemoryStore) HeadingIndexStats(_ context.Context, _ string) (HeadingIndexStats, error) {
	return HeadingIndexStats{}, nil
}

// Compile-time interface check.
var _ VectorStore = (*MemoryStore)(nil)

// minHeap implements heap.Interface for top-k selection (min-heap by score).
type minHeap []SearchResult

func (h minHeap) Len() int           { return len(h) }
func (h minHeap) Less(i, j int) bool { return h[i].Score < h[j].Score }
func (h minHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *minHeap) Push(x any)        { *h = append(*h, x.(SearchResult)) }
func (h *minHeap) Pop() any {
	old := *h
	n := len(old)
	x := old[n-1]
	*h = old[:n-1]
	return x
}

func cosineSimilarity(a, b []float32) float32 {
	if len(a) != len(b) {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		ai, bi := float64(a[i]), float64(b[i])
		dot += ai * bi
		normA += ai * ai
		normB += bi * bi
	}
	denom := math.Sqrt(normA) * math.Sqrt(normB)
	if denom == 0 {
		return 0
	}
	return float32(dot / denom)
}
