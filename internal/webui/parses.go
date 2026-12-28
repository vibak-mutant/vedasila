package webui

import (
	"container/list"
	"context"
	"crypto/sha256"
	"runtime"
	"sync"
	"time"
)

// Parsing Markdown cannot be cancelled and the bounds of limits.go cover known
// costly constructs only. What keeps the server responsive whatever a document
// holds is here: few parses run at once, and the result of a content is kept, so
// that it is parsed once and not on every visit.

const (
	// maxParses is the most parses which run at once on any machine: each one
	// of a large file can take more than a hundred megabytes within the bounds
	// of limits.go.
	maxParses = 2
	// maxCachedBytes is the size of the kept results. The newest one stays even
	// if it alone is larger.
	maxCachedBytes = 32 << 20
	// parseWait is how long a page waits for its result before it answers that
	// the server is busy, and titleWait how long a tree waits for its names
	// before it shows file names, and for its nav before it shows folders. A
	// started parse goes on in all cases.
	parseWait = 30 * time.Second
	titleWait = 3 * time.Second
)

// parseSlots is the number of parses which may run at once: half of the
// processors, so that the others always serve the rest, at least one and at most
// maxParses.
func parseSlots() int { return min(maxParses, max(1, runtime.GOMAXPROCS(0)/2)) }

// parseKey names a result: links are resolved against the place of a document,
// so the same content parses differently elsewhere, and with other folders named
// like attachments. The result of a mkdocs.yml depends on its content alone,
// named by config. found marks the index which opens search results.
type parseKey struct {
	repo, path string
	content    [sha256.Size]byte
	folders    string // digest of folderNames
	config     string // identity of the content of a mkdocs.yml
	found      bool
}

// parsed is the outcome of one parse: a page, or why there is none, the nav
// of a mkdocs.yml or the index of a file for search results. It is shared
// between requests and never changed.
type parsed struct {
	nav      *navigation
	found    *foundIndex
	body     []byte
	title    string
	headings []heading
	diagrams bool
	err      error
}

func (p *parsed) size(key parseKey) int {
	size := 256 + len(key.repo) + len(key.path) + len(key.folders) + len(key.config) + len(p.body) + len(p.title) + p.nav.size() + p.found.size()
	for _, h := range p.headings {
		size += 64 + len(h.Text) + len(h.ID)
	}
	return size
}

// flight is a parse which is waiting or running.
type flight struct {
	done    chan struct{}
	result  *parsed
	waiters int
	started bool
	abandon context.CancelFunc
}

type cached struct {
	key    parseKey
	result *parsed
}

type parses struct {
	slots chan struct{}

	mu      sync.Mutex
	flights map[parseKey]*flight
	entries map[parseKey]*list.Element
	recent  list.List // of cached, the last used in front
	bytes   int
}

func newParses() *parses {
	return &parses{
		slots:   make(chan struct{}, parseSlots()),
		flights: make(map[parseKey]*flight),
		entries: make(map[parseKey]*list.Element),
	}
}

// lookup returns the kept result of key.
func (p *parses) lookup(key parseKey) (*parsed, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	element, ok := p.entries[key]
	if !ok {
		return nil, false
	}
	p.recent.MoveToFront(element)
	return element.Value.(cached).result, true
}

// get returns the kept result of key or that of work, which runs once however
// many requests ask for it. A request which ends stops waiting: a parse with no
// one left is dropped if it has not started, and otherwise kept when done.
func (p *parses) get(ctx context.Context, key parseKey, work func() *parsed) (*parsed, error) {
	if result, ok := p.lookup(key); ok {
		return result, nil
	}
	p.mu.Lock()
	if element, ok := p.entries[key]; ok { // kept since the lookup
		p.mu.Unlock()
		return element.Value.(cached).result, nil
	}
	f := p.flights[key]
	if f == nil {
		queued, abandon := context.WithCancel(context.Background())
		f = &flight{done: make(chan struct{}), abandon: abandon}
		p.flights[key] = f
		go p.run(queued, key, f, work)
	}
	f.waiters++
	p.mu.Unlock()

	select {
	case <-f.done:
		return f.result, nil
	case <-ctx.Done():
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if f.waiters--; f.waiters == 0 && !f.started && p.flights[key] == f {
		delete(p.flights, key)
		f.abandon()
	}
	return nil, ctx.Err()
}

func (p *parses) run(queued context.Context, key parseKey, f *flight, work func() *parsed) {
	defer f.abandon()
	select {
	case p.slots <- struct{}{}:
	case <-queued.Done():
		return
	}
	defer func() { <-p.slots }()
	p.mu.Lock()
	if queued.Err() != nil {
		p.mu.Unlock()
		return
	}
	f.started = true
	p.mu.Unlock()

	result := work()

	p.mu.Lock()
	defer p.mu.Unlock()
	p.keep(key, result)
	delete(p.flights, key)
	f.result = result
	close(f.done)
}

// keep adds a result and drops the least recently used ones past the size. The
// caller holds the lock.
func (p *parses) keep(key parseKey, result *parsed) {
	p.entries[key] = p.recent.PushFront(cached{key, result})
	p.bytes += result.size(key)
	for p.bytes > maxCachedBytes && p.recent.Len() > 1 {
		oldest := p.recent.Remove(p.recent.Back()).(cached)
		delete(p.entries, oldest.key)
		p.bytes -= oldest.result.size(oldest.key)
	}
}
