package webui

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"

	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/metrics"
)

// gate counts the parses of a handler and holds those of a marked document
// until it is opened.
type gate struct {
	goldmark.Markdown
	open chan struct{}

	mu            sync.Mutex
	running, peak int
	counts        map[string]int // by the first line of the document
}

func gated(t *testing.T, h *Handler) *gate {
	g := &gate{Markdown: h.markdown.md, open: make(chan struct{}), counts: make(map[string]int)}
	h.markdown.md = g
	t.Cleanup(g.release)
	return g
}

func (g *gate) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	select {
	case <-g.open:
	default:
		close(g.open)
	}
}

func (g *gate) Parser() parser.Parser { return gateParser{g.Markdown.Parser(), g} }

func (g *gate) count(name string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.counts[name]
}

func (g *gate) load() (running, peak int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.running, g.peak
}

type gateParser struct {
	parser.Parser
	g *gate
}

func (p gateParser) Parse(reader text.Reader, opts ...parser.ParseOption) ast.Node {
	source := string(reader.Source())
	name, _, _ := strings.Cut(source, "\n")
	p.g.mu.Lock()
	p.g.counts[name]++
	p.g.running++
	p.g.peak = max(p.g.peak, p.g.running)
	p.g.mu.Unlock()
	defer func() {
		p.g.mu.Lock()
		p.g.running--
		p.g.mu.Unlock()
	}()
	if strings.Contains(source, "gate-marker") {
		<-p.g.open
	}
	return p.Parser.Parse(reader, opts...)
}

func repository(files map[string]string) *fakeSource {
	return &fakeSource{repos: []indexer.RepoConfig{{Name: "r"}}, files: map[string]map[string]string{"r": files}}
}

// request asks for a page on its own goroutine and gives up with ctx.
func (b *browser) request(ctx context.Context, target string) <-chan *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	r.AddCookie(b.cookie)
	out := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		b.handler.ServeHTTP(w, r)
		out <- w
	}()
	return out
}

func answer(t *testing.T, name string, from <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case w := <-from:
		return w
	case <-time.After(renderLimit):
		t.Fatalf("%s: no answer", name)
		return nil
	}
}

// waitFor polls until done, for a state which another goroutine reaches.
func waitFor(t *testing.T, name string, done func() bool) {
	t.Helper()
	for end := time.Now().Add(renderLimit); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%s: not reached", name)
		}
	}
}

// settle gives started requests the time to reach the parser.
func settle() { time.Sleep(200 * time.Millisecond) }

// Parses which do not end take a share of the processors only. Everything that
// needs no parse is served, and a page which does is told that the server is
// busy when its request ends.
func TestBusyParsingLeavesTheServerResponding(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(2))
	files := map[string]string{"index.md": "# Home\n", "cold/page.md": "# Cold\n"}
	for i := range 4 {
		files[fmt.Sprintf("heavy/%d.md", i)] = fmt.Sprintf("# Heavy %d\n\ngate-marker\n", i)
	}
	b := visit(t, Options{Source: repository(files)}).signIn()
	g := gated(t, b.handler)
	contains(t, b.get("/ui/r/r/index.md").Body.String(), ">Home</a>")

	var heavy []<-chan *httptest.ResponseRecorder
	for i := range 4 {
		heavy = append(heavy, b.request(t.Context(), fmt.Sprintf("/ui/r/r/heavy/%d.md", i)))
	}
	waitFor(t, "first parse", func() bool { running, _ := g.load(); return running > 0 })
	settle()
	if _, peak := g.load(); peak != 1 {
		t.Errorf("%d parses at once on two processors", peak)
	}

	within(t, "server while parsing is busy", func() {
		for _, target := range []string{"/ui/r/r/index.md", "/ui/static/ui.css"} {
			if w := b.get(target); w.Code != 200 {
				t.Errorf("%s: %d", target, w.Code)
			}
		}
		if w := visit(t, Options{}).get("/ui/login"); w.Code != 200 {
			t.Errorf("sign-in: %d", w.Code)
		}
		// Names which wait for the parser are left to the file names.
		w := b.get("/ui/tree/r/heavy")
		contains(t, w.Body.String(), `>0</a>`, `>3</a>`)
	})

	// A queued page answers when its request ends.
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	w := answer(t, "queued page", b.request(ctx, "/ui/r/r/cold/page.md"))
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Errorf("queued page: %d %q", w.Code, w.Header().Get("Retry-After"))
	}
	contains(t, w.Body.String(), "The page is not ready yet", `href="/ui/r/r/index.md"`)

	g.release()
	for i, response := range heavy {
		if w := answer(t, "heavy page", response); w.Code != 200 {
			t.Errorf("heavy %d: %d", i, w.Code)
		}
	}
	if _, peak := g.load(); peak != 1 {
		t.Errorf("%d parses at once on two processors", peak)
	}
	// The parse no one waited for was dropped.
	if n := g.count("# Cold"); n != 0 {
		t.Errorf("%d parses of an abandoned page", n)
	}
}

// A parse of a large file takes much memory, so their number has a low ceiling
// whatever the number of processors.
func TestParsesAtOnceHaveACeiling(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(0))
	for processors, want := range map[int]int{1: 1, 2: 1, 3: 1, 4: 2, 5: 2, 6: 2, 16: 2, 128: 2} {
		runtime.GOMAXPROCS(processors)
		if got := parseSlots(); got != want {
			t.Errorf("%d processors: %d parses at once, want %d", processors, got, want)
		}
	}

	runtime.GOMAXPROCS(16)
	files := map[string]string{}
	for i := range 6 {
		files[fmt.Sprintf("heavy/%d.md", i)] = fmt.Sprintf("# Heavy %d\n\ngate-marker\n", i)
	}
	b := visit(t, Options{Source: repository(files)}).signIn()
	g := gated(t, b.handler)
	var heavy []<-chan *httptest.ResponseRecorder
	for i := range 6 {
		heavy = append(heavy, b.request(t.Context(), fmt.Sprintf("/ui/r/r/heavy/%d.md", i)))
	}
	waitFor(t, "two parses", func() bool { running, _ := g.load(); return running >= 2 })
	settle()
	g.release()
	for i, response := range heavy {
		if w := answer(t, "heavy page", response); w.Code != 200 {
			t.Errorf("heavy %d: %d", i, w.Code)
		}
	}
	if _, peak := g.load(); peak != 2 {
		t.Errorf("%d parses at once on sixteen processors", peak)
	}
}

// Requests for one document share its parse, which goes on when the request
// that started it goes away.
func TestSharedParseSurvivesACancelledRequest(t *testing.T) {
	b := visit(t, Options{Source: repository(map[string]string{"heavy.md": "# Heavy\n\ngate-marker\n"})}).signIn()
	g := gated(t, b.handler)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := b.request(ctx, "/ui/r/r/heavy.md")
	waitFor(t, "parse", func() bool { return g.count("# Heavy") > 0 })
	second := b.request(t.Context(), "/ui/r/r/heavy.md")
	third := b.request(t.Context(), "/ui/r/r/heavy.md")
	settle()
	cancel()
	if w := answer(t, "cancelled request", first); w.Code != http.StatusServiceUnavailable {
		t.Errorf("cancelled request: %d", w.Code)
	}
	g.release()
	for _, response := range []<-chan *httptest.ResponseRecorder{second, third} {
		w := answer(t, "waiting request", response)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `<p>gate-marker</p>`) {
			t.Errorf("waiting request: %d", w.Code)
		}
	}
	if n := g.count("# Heavy"); n != 1 {
		t.Errorf("parsed %d times", n)
	}
}

// The page, its outline, its name in the tree or the refusal come from one
// parse, in either language.
func TestParseResultIsKept(t *testing.T) {
	refused := "# Refused\n\n" + strings.Repeat("> ", 200) + "bottom\n"
	b := visit(t, Options{Source: repository(map[string]string{"a.md": "# Plain\n\n## Part\n", "b.md": refused})}).signIn()
	g := gated(t, b.handler)
	before := count(t, metrics.UIRenderErrors.WithLabelValues("r"))
	contains(t, b.get("/ui/tree/r/").Body.String(), ">Plain</a>", ">b</a>")
	for range 3 {
		contains(t, b.get("/ui/r/r/a.md").Body.String(), ">Plain</a>", `href="#part" aria-label="Link to this section"`)
		contains(t, b.get("/ui/r/r/a.md", "Accept-Language", "ru").Body.String(), `href="#part" aria-label="Ссылка на этот раздел"`)
		contains(t, b.get("/ui/r/r/b.md").Body.String(), "shown as source text", "<pre><code># Refused")
	}
	for _, name := range []string{"# Plain", "# Refused"} {
		if n := g.count(name); n != 1 {
			t.Errorf("%s: parsed %d times", name, n)
		}
	}
	// Every view of a refused page is still counted.
	if got := count(t, metrics.UIRenderErrors.WithLabelValues("r")) - before; got != 3 {
		t.Errorf("counted %v failed views", got)
	}
}

// The kept results have a bound: the least recently used one goes first.
func TestKeptResultsAreBounded(t *testing.T) {
	// An escaped character takes six bytes, so each page is three megabytes.
	const documents = 14
	files := map[string]string{}
	for i := range documents {
		files[fmt.Sprintf("d%02d/page.md", i)] = fmt.Sprintf("Document %02d\n\n", i) + strings.Repeat(strings.Repeat(`"`, 1023)+"\n\n", 512)
	}
	b := visit(t, Options{Source: repository(files)}).signIn()
	g := gated(t, b.handler)
	open := func(i int) int {
		t.Helper()
		if w := b.get(fmt.Sprintf("/ui/r/r/d%02d/page.md", i)); w.Code != 200 {
			t.Fatalf("document %d: %d", i, w.Code)
		}
		return g.count(fmt.Sprintf("Document %02d", i))
	}
	for i := range documents {
		open(i)
	}
	if n := open(documents - 1); n != 1 {
		t.Errorf("the last document was parsed %d times", n)
	}
	if n := open(0); n != 2 {
		t.Errorf("the first document was parsed %d times", n)
	}
}
