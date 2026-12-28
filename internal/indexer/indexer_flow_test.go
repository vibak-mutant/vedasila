package indexer

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/vibak-mutant/vedasila/internal/atlas"
	"github.com/vibak-mutant/vedasila/internal/sourcetree"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// ---------------------------------------------------------------------------
// Fakes
// ---------------------------------------------------------------------------

type fakeFile struct {
	sha     string
	content string
}

// fakeTree is an in-memory file source: a set of files, optional gate that
// blocks the listing, fetch counters and a concurrency probe.
type fakeTree struct {
	mu    sync.Mutex
	files map[string]fakeFile

	gate       chan struct{} // when non-nil, list waits for it to be closed
	listCalls  atomic.Int32
	fetchCalls atomic.Int32
	fetchDelay time.Duration

	inflight       atomic.Int32
	maxInflight    atomic.Int32
	maxGoroutines  atomic.Int32
	trackGoroutine bool
}

func newFakeTree(files map[string]fakeFile) *fakeTree {
	return &fakeTree{files: files}
}

func (f *fakeTree) set(path, sha, content string) {
	f.mu.Lock()
	f.files[path] = fakeFile{sha: sha, content: content}
	f.mu.Unlock()
}

// list snapshots the tree first and only then waits on the gate, so a
// caller blocked on the gate returns the state from before later writes.
func (f *fakeTree) list(ctx context.Context, _ RepoConfig) ([]sourcetree.Entry, error) {
	f.mu.Lock()
	out := make([]sourcetree.Entry, 0, len(f.files))
	for p, ff := range f.files {
		out = append(out, sourcetree.Entry{ID: ff.sha, Path: p, Name: p})
	}
	f.mu.Unlock()
	f.listCalls.Add(1)
	if f.gate != nil {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return out, nil
}

var blobID = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// Fixtures using opaque version labels model a provider that returns a
// version with each read. Real Git identifiers must still match the bytes.
func (f *fakeTree) read(_ context.Context, _ RepoConfig, name, revision string) (Document, error) {
	data, err := f.fetch(name)
	if err != nil {
		return Document{}, err
	}
	f.mu.Lock()
	id := f.files[name].sha
	f.mu.Unlock()
	if blobID.MatchString(revision) || revision == "" {
		id = GitBlobID(data, len(revision))
	}
	return Document{Content: data, Revision: id}, nil
}

func (f *fakeTree) fetch(filePath string) ([]byte, error) {
	f.fetchCalls.Add(1)
	n := f.inflight.Add(1)
	defer f.inflight.Add(-1)
	for {
		m := f.maxInflight.Load()
		if n <= m || f.maxInflight.CompareAndSwap(m, n) {
			break
		}
	}
	if f.trackGoroutine {
		g := int32(runtime.NumGoroutine())
		for {
			m := f.maxGoroutines.Load()
			if g <= m || f.maxGoroutines.CompareAndSwap(m, g) {
				break
			}
		}
	}
	if f.fetchDelay > 0 {
		time.Sleep(f.fetchDelay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ff, ok := f.files[filePath]
	if !ok {
		return nil, fmt.Errorf("not found: %s", filePath)
	}
	return []byte(ff.content), nil
}

// fakeEmbedder returns a constant 4-dim vector per input.
type fakeEmbedder struct {
	calls atomic.Int32
	fail  atomic.Bool
}

func (e *fakeEmbedder) EmbedDocs(_ context.Context, texts []string) ([][]float32, error) {
	e.calls.Add(1)
	if e.fail.Load() {
		return nil, errors.New("embedder down")
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = []float32{1, 0, 0, 0}
	}
	return out, nil
}

// faultyStore wraps a VectorStore and injects failures.
type faultyStore struct {
	store.VectorStore
	insertCalls    atomic.Int32
	failInsertFrom int32 // 1-based StageGitBatch call from which staging fails; 0 = never
	failPublish    bool
	trackingErr    error
}

func (s *faultyStore) StageGitBatch(ctx context.Context, repo string, docs []store.Document) error {
	n := s.insertCalls.Add(1)
	if s.failInsertFrom > 0 && n >= s.failInsertFrom {
		return errors.New("injected insert failure")
	}
	return s.VectorStore.StageGitBatch(ctx, repo, docs)
}

func (s *faultyStore) GetTracking(ctx context.Context, repo string) (map[string]string, error) {
	if s.trackingErr != nil {
		return nil, s.trackingErr
	}
	return s.VectorStore.GetTracking(ctx, repo)
}

func (s *faultyStore) ReplaceAtlas(ctx context.Context, repo string, docs []store.Document, headings []store.HeadingRow) error {
	if s.failPublish {
		return errors.New("injected publication failure")
	}
	return s.VectorStore.ReplaceAtlas(ctx, repo, docs, headings)
}

// fileProvider is a source of listed files that are read one at a time.
type fileProvider interface {
	list(context.Context, RepoConfig) ([]sourcetree.Entry, error)
	read(context.Context, RepoConfig, string, string) (Document, error)
}

// memorySourceType names the source that serves the files of a test.
const memorySourceType = "memory"

func useFiles(idx *Indexer, files fileProvider) {
	idx.sources[memorySourceType] = sourceDefinition{open: func(*Indexer) sourceAdapter {
		return fileSource{list: files.list, documentReader: files.read}
	}}
}

func newTestIndexer(st store.VectorStore, files fileProvider, emb docEmbedder, repos ...RepoConfig) *Indexer {
	idx := &Indexer{
		embedder:     emb,
		store:        st,
		sources:      sourceRegistry(),
		repos:        repos,
		indexing:     make(map[string]bool),
		dirty:        make(map[string]bool),
		atlasClients: map[string]*atlas.Client{},
		atlasCache:   make(map[string]atlasDocCache),
	}
	if files != nil {
		useFiles(idx, files)
	}
	return idx
}

var testRepo = RepoConfig{Name: "r", SourceType: memorySourceType, Branch: "main"}

// varied returns n distinct lines; identical chunks would be collapsed by the
// (repo, path, hash, content hash) uniqueness key.
func varied(prefix string, n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "%s %d\n", prefix, i)
	}
	return b.String()
}

// pathsInStore returns path -> number of chunks for repo.
func chunkCounts(t *testing.T, st *store.MemoryStore, repo string) map[string]int {
	t.Helper()
	res, err := st.RegexScan(context.Background(), ".*", store.SearchFilter{Repos: []string{repo}}, 1<<20)
	if err != nil {
		t.Fatalf("RegexScan: %v", err)
	}
	out := map[string]int{}
	for _, r := range res {
		out[r.Path]++
	}
	return out
}

func trackingOf(t *testing.T, st store.VectorStore, repo string) map[string]string {
	t.Helper()
	tr, err := st.GetTracking(context.Background(), repo)
	if err != nil {
		t.Fatalf("GetTracking: %v", err)
	}
	return tr
}

// ---------------------------------------------------------------------------
// File source flow
// ---------------------------------------------------------------------------

func TestIncrementalIndexAndSwap(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	tree := newFakeTree(map[string]fakeFile{
		"a.md": {sha: "s1", content: "# A\n\nalpha body text"},
		"b.go": {sha: "s2", content: "package b\n\nfunc B() {}\n"},
	})
	idx := newTestIndexer(st, tree, &fakeEmbedder{}, testRepo)

	res := idx.IndexRepo(ctx, testRepo, false)
	if res.Err != nil || res.ProcessedFiles != 2 {
		t.Fatalf("first index: %+v", res)
	}
	if tr := trackingOf(t, st, "r"); tr["a.md"] != "s1" || tr["b.go"] != "s2" {
		t.Fatalf("tracking after first index: %v", tr)
	}

	// Change a.md, delete b.go.
	tree.set("a.md", "s3", "# A\n\nalpha body changed")
	tree.mu.Lock()
	delete(tree.files, "b.go")
	tree.mu.Unlock()

	res = idx.IndexRepo(ctx, testRepo, false)
	if res.Err != nil || res.ProcessedFiles != 1 {
		t.Fatalf("second index: %+v", res)
	}
	tr := trackingOf(t, st, "r")
	if len(tr) != 1 || tr["a.md"] != "s3" {
		t.Fatalf("tracking after swap: %v", tr)
	}
	if c := chunkCounts(t, st, "r"); c["b.go"] != 0 || c["a.md"] == 0 {
		t.Fatalf("chunks after swap: %v", c)
	}

	if res := idx.IndexRepo(ctx, testRepo, false); res.Message != "Already up to date" {
		t.Fatalf("third index: %+v", res)
	}
}

// A forced full reindex with unchanged blob SHAs must replace, not duplicate,
// and must not touch stored data when embedding fails.
func TestFullReindexKeepsOldDataOnFailure(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	tree := newFakeTree(map[string]fakeFile{
		"a.md": {sha: "s1", content: "# A\n\n" + varied("alpha line", 400)},
	})
	emb := &fakeEmbedder{}
	idx := newTestIndexer(st, tree, emb, testRepo)

	if res := idx.IndexRepo(ctx, testRepo, false); res.Err != nil {
		t.Fatalf("initial: %+v", res)
	}
	before := chunkCounts(t, st, "r")["a.md"]
	if before < 2 {
		t.Fatalf("want a multi-chunk file, got %d chunks", before)
	}

	// Successful force: same number of chunks, one generation.
	if res := idx.IndexRepo(ctx, testRepo, true); res.Err != nil {
		t.Fatalf("force: %+v", res)
	}
	if got := chunkCounts(t, st, "r")["a.md"]; got != before {
		t.Fatalf("force reindex changed chunk count %d -> %d", before, got)
	}
	if tr := trackingOf(t, st, "r"); tr["a.md"] != "s1" {
		t.Fatalf("tracking after force: %v", tr)
	}

	// Failing force: embedder down — old chunks must stay.
	emb.fail.Store(true)
	res := idx.IndexRepo(ctx, testRepo, true)
	if res.Err == nil {
		t.Fatalf("expected error result, got %+v", res)
	}
	if got := chunkCounts(t, st, "r")["a.md"]; got != before {
		t.Fatalf("failed force reindex lost data: %d -> %d chunks", before, got)
	}
}

// A partial insert failure must roll back only the new generation.
func TestFullReindexPartialInsertFailureKeepsOldData(t *testing.T) {
	ctx := context.Background()
	mem := store.NewMemoryStore()
	fs := &faultyStore{VectorStore: mem}
	tree := newFakeTree(map[string]fakeFile{
		"a.md": {sha: "s1", content: "# A\n\n" + varied("alpha line number", 3000)},
	})
	idx := newTestIndexer(fs, tree, &fakeEmbedder{}, testRepo)
	if res := idx.IndexRepo(ctx, testRepo, false); res.Err != nil {
		t.Fatalf("initial: %+v", res)
	}
	before := chunkCounts(t, mem, "r")["a.md"]
	if before <= batchSize {
		t.Fatalf("need more than one batch, got %d chunks", before)
	}

	fs.failInsertFrom = fs.insertCalls.Load() + 2 // first batch ok, the rest fail
	if res := idx.IndexRepo(ctx, testRepo, true); res.Err == nil {
		t.Fatalf("expected failure, got %+v", res)
	}
	if got := chunkCounts(t, mem, "r")["a.md"]; got != before {
		t.Fatalf("partial failure changed data: %d -> %d chunks", before, got)
	}
	if tr := trackingOf(t, mem, "r"); tr["a.md"] != "s1" {
		t.Fatalf("tracking after rollback: %v (want s1, single generation)", tr)
	}
}

func TestEmptyFileMarkedAndNotRefetched(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	tree := newFakeTree(map[string]fakeFile{
		"a.md": {sha: "s1", content: "# A\n\nsome content"},
		"b.go": {sha: "s2", content: string([]byte{0xff, 0xfe, 0x00})}, // not UTF-8
	})
	idx := newTestIndexer(st, tree, &fakeEmbedder{}, testRepo)
	if res := idx.IndexRepo(ctx, testRepo, false); res.Err != nil {
		t.Fatalf("initial: %+v", res)
	}
	if c := chunkCounts(t, st, "r"); c["a.md"] == 0 || c["b.go"] != 0 {
		t.Fatalf("chunks after initial: %v", c)
	}
	if tr := trackingOf(t, st, "r"); tr["b.go"] != "s2" {
		t.Fatalf("non-UTF-8 file must be tracked as empty: %v", tr)
	}

	// a.md becomes whitespace only.
	tree.set("a.md", "s3", "   \n\n  \n")
	if res := idx.IndexRepo(ctx, testRepo, false); res.Err != nil || res.ProcessedFiles != 1 {
		t.Fatalf("empty update: %+v", res)
	}
	if c := chunkCounts(t, st, "r"); c["a.md"] != 0 {
		t.Fatalf("stale chunks of emptied file remain: %v", c)
	}
	if tr := trackingOf(t, st, "r"); tr["a.md"] != "s3" {
		t.Fatalf("emptied file not tracked: %v", tr)
	}

	fetches := tree.fetchCalls.Load()
	if res := idx.IndexRepo(ctx, testRepo, false); res.Message != "Already up to date" {
		t.Fatalf("expected up to date, got %+v", res)
	}
	if tree.fetchCalls.Load() != fetches {
		t.Fatalf("empty files were fetched again")
	}

	// Content comes back: marker is replaced by chunks.
	tree.set("a.md", "s4", "# A\n\nback again")
	if res := idx.IndexRepo(ctx, testRepo, false); res.Err != nil {
		t.Fatalf("refill: %+v", res)
	}
	if tr := trackingOf(t, st, "r"); tr["a.md"] != "s4" {
		t.Fatalf("tracking after refill: %v", tr)
	}
}

func TestTrackingErrorSkipsCycle(t *testing.T) {
	ctx := context.Background()
	fs := &faultyStore{VectorStore: store.NewMemoryStore(), trackingErr: errors.New("db down")}
	tree := newFakeTree(map[string]fakeFile{"a.md": {sha: "s1", content: "# A\n\nx"}})
	idx := newTestIndexer(fs, tree, &fakeEmbedder{}, testRepo)

	res := idx.IndexRepo(ctx, testRepo, false)
	if res.Err == nil || !strings.Contains(res.Message, "tracking") {
		t.Fatalf("expected tracking error, got %+v", res)
	}
	if tree.fetchCalls.Load() != 0 {
		t.Fatalf("files fetched despite tracking error")
	}
}

// indexEntries must not start a goroutine per file nor fetch more than
// fetchConcurrency files at once.
func TestIndexEntriesBoundedConcurrency(t *testing.T) {
	ctx := context.Background()
	files := map[string]fakeFile{}
	for i := range 200 {
		files[fmt.Sprintf("f%03d.md", i)] = fakeFile{sha: fmt.Sprintf("s%d", i), content: fmt.Sprintf("# F%d\n\nbody %d", i, i)}
	}
	tree := newFakeTree(files)
	tree.fetchDelay = 2 * time.Millisecond
	tree.trackGoroutine = true
	idx := newTestIndexer(store.NewMemoryStore(), tree, &fakeEmbedder{}, testRepo)

	baseline := int32(runtime.NumGoroutine())
	res := idx.IndexRepo(ctx, testRepo, false)
	if res.Err != nil || res.ProcessedFiles != 200 {
		t.Fatalf("index: %+v", res)
	}
	if m := tree.maxInflight.Load(); m > fetchConcurrency {
		t.Fatalf("max parallel fetches %d > %d", m, fetchConcurrency)
	}
	// fetchers + embed workers + batcher, plus slack for runtime goroutines.
	limit := baseline + fetchConcurrency + embedConcurrency + 1 + 5
	if g := tree.maxGoroutines.Load(); g > limit {
		t.Fatalf("goroutines peaked at %d (baseline %d, limit %d): not bounded", g, baseline, limit)
	}
}

// ---------------------------------------------------------------------------
// RequestReindex
// ---------------------------------------------------------------------------

func TestRequestReindexIdleRunsImmediately(t *testing.T) {
	st := store.NewMemoryStore()
	tree := newFakeTree(map[string]fakeFile{"a.md": {sha: "s1", content: "# A\n\nx"}})
	idx := newTestIndexer(st, tree, &fakeEmbedder{}, testRepo)

	res := idx.RequestReindex(context.Background(), testRepo)
	if res.Locked || res.Err != nil || res.ProcessedFiles != 1 {
		t.Fatalf("RequestReindex on idle repo: %+v", res)
	}
	if idx.indexing["r"] || idx.dirty["r"] {
		t.Fatalf("lock state not released: indexing=%v dirty=%v", idx.indexing, idx.dirty)
	}
}

func TestRequestReindexQueuedWhileRunning(t *testing.T) {
	st := store.NewMemoryStore()
	tree := newFakeTree(map[string]fakeFile{"a.md": {sha: "s1", content: "# A\n\nold"}})
	tree.gate = make(chan struct{})
	idx := newTestIndexer(st, tree, &fakeEmbedder{}, testRepo)

	done := make(chan Result, 1)
	go func() { done <- idx.IndexRepo(context.Background(), testRepo, false) }()

	waitFor(t, func() bool { return tree.listCalls.Load() == 1 })

	// The holder already listed the tree (it is blocked inside ListTree);
	// a write lands now and asks for a reindex.
	tree.set("a.md", "s2", "# A\n\nnew")
	res := idx.RequestReindex(context.Background(), testRepo)
	if !res.Locked || res.Message != "queued" {
		t.Fatalf("expected queued, got %+v", res)
	}
	// A plain IndexRepo while busy is not queued.
	if r := idx.IndexRepo(context.Background(), testRepo, false); !r.Locked || r.Message == "queued" {
		t.Fatalf("IndexRepo while busy: %+v", r)
	}

	close(tree.gate)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("holder did not finish")
	}

	if n := tree.listCalls.Load(); n != 2 {
		t.Fatalf("expected the holder to run again (2 ListTree calls), got %d", n)
	}
	if tr := trackingOf(t, st, "r"); tr["a.md"] != "s2" {
		t.Fatalf("queued change not indexed: %v", tr)
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.indexing["r"] || idx.dirty["r"] {
		t.Fatalf("lock state not released: indexing=%v dirty=%v", idx.indexing, idx.dirty)
	}
}

// fakeLocker makes a MemoryStore look like a store with a cross-process lock
// held by "another instance" until released.
type fakeLocker struct {
	*store.MemoryStore
	held     atomic.Bool
	attempts atomic.Int32
}

func (f *fakeLocker) TryLockRepo(_ context.Context, _ string) (func(), bool, error) {
	f.attempts.Add(1)
	if f.held.Load() {
		return nil, false, nil
	}
	return func() {}, true, nil
}

func TestPeerLock(t *testing.T) {
	old := peerLockRetryInterval
	peerLockRetryInterval = 5 * time.Millisecond
	t.Cleanup(func() { peerLockRetryInterval = old })

	fl := &fakeLocker{MemoryStore: store.NewMemoryStore()}
	fl.held.Store(true)
	tree := newFakeTree(map[string]fakeFile{"a.md": {sha: "s1", content: "# A\n\nx"}})
	idx := newTestIndexer(fl, tree, &fakeEmbedder{}, testRepo)

	// IndexRepo does not wait for another instance.
	if res := idx.IndexRepo(context.Background(), testRepo, false); !res.Locked {
		t.Fatalf("IndexRepo with peer lock held: %+v", res)
	}
	if tree.listCalls.Load() != 0 {
		t.Fatal("indexed despite peer lock")
	}

	// RequestReindex waits until the peer releases.
	go func() {
		waitFor(t, func() bool { return fl.attempts.Load() >= 3 })
		fl.held.Store(false)
	}()
	res := idx.RequestReindex(context.Background(), testRepo)
	if res.Locked || res.Err != nil || res.ProcessedFiles != 1 {
		t.Fatalf("RequestReindex after peer released: %+v", res)
	}

	// Waiting gives up with ctx.
	fl.held.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if res := idx.RequestReindex(ctx, testRepo); res.Err == nil {
		t.Fatalf("expected ctx error, got %+v", res)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached within 5s")
		}
		time.Sleep(time.Millisecond)
	}
}

// ---------------------------------------------------------------------------
// Atlas
// ---------------------------------------------------------------------------

func atlasTestDocs(body string) []atlas.Document {
	return []atlas.Document{
		{Path: "overview.md", Filename: "overview.md", Text: "# Overview\n\n" + varied(body, 3000)},
		{Path: "elements/x.md", Filename: "x.md", Text: "# X\n\n" + body},
	}
}

func TestAtlasForceSameHashInsertFailureKeepsOldData(t *testing.T) {
	ctx := context.Background()
	mem := store.NewMemoryStore()
	fs := &faultyStore{VectorStore: mem}
	repo := RepoConfig{Name: "atlas", SourceType: "atlas_api"}
	idx := newTestIndexer(fs, nil, &fakeEmbedder{}, repo)

	docs := atlasTestDocs("element description line")
	if res := idx.indexAtlasDocuments(ctx, repo, "H1", docs, false); res.Err != nil {
		t.Fatalf("initial: %+v", res)
	}
	before := chunkCounts(t, mem, "atlas")
	if before["overview.md"] <= batchSize {
		t.Fatalf("need several batches, got %v", before)
	}
	if res := idx.indexAtlasDocuments(ctx, repo, "H1", docs, false); res.Message != "Already up to date" {
		t.Fatalf("expected up to date, got %+v", res)
	}

	// force=true with the same ContentHash, publication fails.
	fs.failPublish = true
	res := idx.indexAtlasDocuments(ctx, repo, "H1", docs, true)
	if res.Err == nil {
		t.Fatalf("expected insert failure, got %+v", res)
	}
	after := chunkCounts(t, mem, "atlas")
	for p, n := range before {
		if after[p] != n {
			t.Fatalf("rollback lost old data for %s: %d -> %d (all: %v)", p, n, after[p], after)
		}
	}
	fs.failPublish = false
	if res := idx.indexAtlasDocuments(ctx, repo, "H1", docs, false); res.Message != "Already up to date" {
		t.Fatalf("after rollback expected up to date, got %+v", res)
	}

	// A model change that drops a document removes its chunks.
	if res := idx.indexAtlasDocuments(ctx, repo, "H2", docs[:1], false); res.Err != nil {
		t.Fatalf("H2: %+v", res)
	}
	if c := chunkCounts(t, mem, "atlas"); c["elements/x.md"] != 0 || c["overview.md"] != before["overview.md"] {
		t.Fatalf("after H2: %v", c)
	}
}

func TestAtlasTrackingErrorSkipsCycle(t *testing.T) {
	fs := &faultyStore{VectorStore: store.NewMemoryStore(), trackingErr: errors.New("db down")}
	repo := RepoConfig{Name: "atlas", SourceType: "atlas_api"}
	emb := &fakeEmbedder{}
	idx := newTestIndexer(fs, nil, emb, repo)
	res := idx.indexAtlasDocuments(context.Background(), repo, "H1", atlasTestDocs("x"), false)
	if res.Err == nil || emb.calls.Load() != 0 {
		t.Fatalf("expected skipped cycle, got %+v (embed calls %d)", res, emb.calls.Load())
	}
}

// ---------------------------------------------------------------------------
// chunkText / flattenMap
// ---------------------------------------------------------------------------

func checkChunks(t *testing.T, text string, chunks []string) {
	t.Helper()
	runes := []rune(text)
	if len(chunks) == 0 {
		t.Fatal("no chunks")
	}
	if !strings.HasPrefix(text, chunks[0]) || !strings.HasSuffix(text, chunks[len(chunks)-1]) {
		t.Fatal("chunks do not cover text start/end")
	}
	for i, c := range chunks {
		if !utf8.ValidString(c) {
			t.Fatalf("chunk %d is not valid UTF-8", i)
		}
		if n := utf8.RuneCountInString(c); n > chunkSize {
			t.Fatalf("chunk %d has %d runes > %d", i, n, chunkSize)
		}
	}
	// Chunks advance through the text: total runes minus overlaps reach the end.
	if len(chunks) > (len(runes)/(chunkSize-chunkOverlap))+2 {
		t.Fatalf("too many chunks (%d) for %d runes: start does not advance properly", len(chunks), len(runes))
	}
}

func TestChunkTextMultibyte(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"emoji":            strings.Repeat("😀", 7000),
		"cjk":              strings.Repeat("漢字かな交じり文。", 900),
		"emoji_newlines":   strings.Repeat(strings.Repeat("🚀", 1100)+"\n", 6),
		"newline_dense_4b": strings.Repeat("😀\n", 4000),
		"cjk_paragraphs":   strings.Repeat(strings.Repeat("中", 1500)+"\n\n", 5),
	}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			checkChunks(t, text, chunkText(text))
		})
	}
}

func TestFlattenMapRedactsListsAndEnv(t *testing.T) {
	t.Parallel()
	var out []string
	flattenMap("", map[string]interface{}{
		"env": []interface{}{
			map[string]interface{}{"name": "DB_PASSWORD", "value": "hunter2"},
			map[string]interface{}{"name": "LOG_LEVEL", "value": "info"},
		},
		"apiKey": "abc",
		"hosts":  []interface{}{"a", "b"},
	}, &out)
	joined := strings.Join(out, ", ")
	for _, leaked := range []string{"hunter2", "abc"} {
		if strings.Contains(joined, leaked) {
			t.Fatalf("secret %q leaked: %s", leaked, joined)
		}
	}
	for _, want := range []string{"env[0].value=***", "env[1].value=info", "env[0].name=DB_PASSWORD", "hosts[1]=b", "apiKey=***"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %s", want, joined)
		}
	}
}
