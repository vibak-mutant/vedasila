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

	"github.com/vibak-mutant/vedasila/internal/indexer"
)

// Following results cuts files into passages in the pool of parses: no more at
// once than it allows, once for each content, and not for a reader who left.
func TestFoundParsesInThePool(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(16))
	files := map[string]string{"gone.go": "package gone\n"}
	for i := range 6 {
		files[fmt.Sprintf("%d.yaml", i)] = fmt.Sprintf("a: %d\n", i)
	}
	source := repository(files)
	b := visit(t, Options{Source: source, Searcher: &fakeSearcher{}}).signIn()
	var mu sync.Mutex
	running, peak := 0, 0
	calls := map[string]int{}
	open := make(chan struct{})
	release := sync.OnceFunc(func() { close(open) })
	t.Cleanup(release)
	b.handler.passages = func(path, content string) []string {
		mu.Lock()
		calls[path]++
		running++
		peak = max(peak, running)
		mu.Unlock()
		<-open
		defer func() {
			mu.Lock()
			running--
			mu.Unlock()
		}()
		return indexer.SourcePassages(path, content)
	}
	busy := func() int {
		mu.Lock()
		defer mu.Unlock()
		return running
	}
	target := func(file, at string) string {
		return foundURL(SearchHit{Repo: "r", Path: file, Revision: revisionOf(source, "r", file), Passage: at})
	}
	var responses []<-chan *httptest.ResponseRecorder
	for i := range 24 {
		// Addresses which differ share the parse of their file.
		responses = append(responses, b.request(t.Context(), target(fmt.Sprintf("%d.yaml", i%6), fmt.Sprint(i))))
	}
	waitFor(t, "two parses", func() bool { return busy() >= 2 })
	settle()
	ctx, cancel := context.WithCancel(t.Context())
	abandoned := b.request(ctx, target("gone.go", "x"))
	settle()
	cancel()
	if w := answer(t, "abandoned", abandoned); w.Code != http.StatusServiceUnavailable {
		t.Errorf("abandoned: %d", w.Code)
	}
	release()
	for i, response := range responses {
		if w := answer(t, "result", response); w.Code != http.StatusOK {
			t.Errorf("%d: %d", i, w.Code)
		}
	}
	for range 2 { // kept
		b.get(target("0.yaml", "again"))
	}
	mu.Lock()
	defer mu.Unlock()
	if peak != 2 {
		t.Errorf("%d parses at once", peak)
	}
	for file, n := range calls {
		if n != 1 || strings.HasPrefix(file, "gone") {
			t.Errorf("%s: parsed %d times", file, n)
		}
	}
	if len(calls) != 6 {
		t.Errorf("parsed %v", calls)
	}
}

// A panic of a parser is a result which cannot be told, not the end of the
// process.
func TestFoundParserPanic(t *testing.T) {
	source := repository(map[string]string{"a.go": "package a\n"})
	b := visit(t, Options{Source: source, Searcher: &fakeSearcher{}}).signIn()
	b.handler.passages = func(string, string) []string { panic("quartz-marker") }
	w := b.get(foundURL(SearchHit{Repo: "r", Path: "a.go", Revision: revisionOf(source, "r", "a.go"), Passage: "x"}))
	if w.Code != http.StatusOK {
		t.Fatalf("%d", w.Code)
	}
	contains(t, w.Body.String(), `<p class="notice">`)
	lacks(t, w.Body.String(), "quartz-marker")
}

// accepted are the costliest files within the bounds of each kind.
func accepted() map[string]string {
	upTo := func(size int, prefix, unit string) string {
		return prefix + strings.Repeat(unit, (size-len(prefix))/len(unit))
	}
	const limit = maxSourceSections - 1
	return map[string]string{
		"functions.go":   upTo(2<<20, "", "func ordinary() {"+strings.Repeat(" ", 110)+"}\n"),
		"definitions.py": strings.Repeat("def \n", limit),
		"classes.cs":     fill("", "public class A("+strings.Repeat("x", 200)+"\n"),
		"paragraphs.txt": upTo(2<<20, "", strings.Repeat("a", 30)+"\n\n"),
		"one line.txt":   fill("", "a"),
		// The most nodes of one document which is still described.
		"dense.yaml": upTo(256<<10-1, "a: [", "a,") + "]",
		"workload.yaml": upTo(256<<10-3, "apiVersion: a\nkind: Deployment\nspec:\n template:\n  spec:\n   containers: [", "{},") +
			"{}]",
		"documents.yaml": strings.Repeat(upTo(maxSourceYAML/(maxYAMLDocuments-1), "apiVersion: a\nkind: b\ndata:\n", "  a: b\n")+"\n---\n", maxYAMLDocuments-1),
		"comments.yaml":  upTo(maxSourceYAML, "", "#\n"),
		"deep.yaml":      upTo(maxSourceYAML, "", "a: "+strings.Repeat("[", 9000)+strings.Repeat("]", 9000)+"\n---\n"),
		"sections.md":    "# A\n\n" + strings.Repeat("## Part\n\n"+strings.Repeat("words ", 80)+"\n\n", 4000),
		"deep titles.md": "# " + strings.Repeat("a", 1000) + "\n\n" + strings.Repeat("## b\n\n", 4000),
		"paragraphs.md":  fill("# A\n\n", strings.Repeat("a", 30)+"\n\n"),
		"headings.md":    strings.Repeat("## a\n", limit),
		"declaration.md": "# A\n<!-- kb-section " + strings.Repeat("kind=x ", 140) + "-->\n" +
			strings.Repeat("## b\n\n", 4000),
		"paragraphs.markdown": upTo(1<<20, "# A\n\n", "Ordinary words of a paragraph.\n\n"),
	}
}

// What indexing would read at a great cost is not parsed at all.
func TestFoundSourcesAreBounded(t *testing.T) {
	h := newHandler(t, Options{})
	parsed := 0
	h.passages = func(path, content string) []string {
		parsed++
		return indexer.SourcePassages(path, content)
	}
	for name, content := range costly() {
		if name == "nested quotes.md" {
			continue // refused by the formatting of the page
		}
		data := []byte(content)
		var err error
		if n := allocated(func() { _, err = h.index(name, data) }); n > 1<<20 || err == nil {
			t.Errorf("%s: %d KiB allocated, %v", name, n>>10, err)
		}
	}
	if parsed != 0 {
		t.Errorf("%d refused files were parsed", parsed)
	}
	most := uint64(192 << 20)
	if raceDetector {
		most = 1536 << 20
	}
	for name, content := range accepted() {
		data := []byte(content)
		within(t, name, func() {
			var err error
			started := time.Now()
			n := allocated(func() { _, err = h.index(name, data) })
			t.Logf("%s: %d KiB of source, %d MiB allocated in %v", name, len(data)>>10, n>>20, time.Since(started).Round(time.Millisecond))
			if n > most || err != nil {
				t.Errorf("%s: %d MiB allocated, %v", name, n>>20, err)
			}
		})
	}
}

// Old line ends and a document full of arrows are not taken for long titles.
func TestCheckSourceKeepsOrdinaryMarkdown(t *testing.T) {
	for name, content := range map[string]string{
		"returns":  "# A\r" + strings.Repeat("## Part\r\rwords\r", 1000),
		"arrows":   "# A\n\n" + strings.Repeat("a --> b\n<!-- note --> more\n", 20_000),
		"comments": "# A\n\n" + strings.Repeat("## Part\n\n```sh\n# explain the next command in a few words\nls\n```\n", 2000),
		"marked":   "\ufeff# A\r\n" + strings.Repeat("## Part\r\n\r\nwords\r\n", 1000),
	} {
		if err := checkSource("a.md", []byte(content)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A line of a Windows file is one line.
func TestCheckSourceCountsLines(t *testing.T) {
	for _, end := range []string{"\n", "\r\n", "\r"} {
		if err := checkSource("a.txt", []byte(strings.Repeat("a"+end, maxLines))); err != nil {
			t.Errorf("%q: %v", end, err)
		}
		if err := checkSource("a.txt", []byte(strings.Repeat("a"+end, maxLines+1))); err == nil {
			t.Errorf("%q: one line too many is taken", end)
		}
	}
}
