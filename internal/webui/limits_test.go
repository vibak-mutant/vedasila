package webui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/parser"

	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/metrics"
)

// renderLimit is far above what a bounded render of the largest file needs,
// also under the race detector, and far below the unbounded cost.
const renderLimit = 20 * time.Second

// title is the name a document gets, as parse keeps it.
func (m markdownRenderer) title(source []byte) string {
	rc := &renderContext{}
	if _, err := m.render(source, rc); err != nil {
		return ""
	}
	return pageTitle(rc.headings)
}

// within fails the test if work does not end in time. The work cannot be
// interrupted, so a failure ends the whole run.
func within(t *testing.T, name string, work func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		work()
	}()
	select {
	case <-done:
	case <-time.After(renderLimit):
		t.Fatalf("%s: still running after %v", name, renderLimit)
	}
}

// fill repeats unit up to the largest file the interface reads.
func fill(prefix, unit string) string {
	return prefix + strings.Repeat(unit, (2<<20-len(prefix))/len(unit))
}

// linked documents make the end of a link walk the whole block: a delimiter
// open inside each link, or brackets around it all. The walks grow with the
// number of nodes, so a part of the largest file is enough to show them.
func linked() map[string]string {
	nodes := strings.Repeat("<b>", 100_000)
	return map[string]string{
		"links with an open delimiter": "a " + nodes + strings.Repeat("[*a](c)", 5700),
		"nested brackets":              "a " + strings.Repeat("[", 990) + nodes + strings.Repeat("]", 990),
	}
}

// hostile documents each make one part of an unbounded render expensive.
func hostile() map[string]string {
	const half = 1 << 20
	return map[string]string{
		"empty headings":        fill("", "#\n"),
		"nested quotes":         fill("", ">"),
		"quotes past the bound": strings.Repeat("> ", 200) + "deep\n",
		"lists past the bound":  strings.Repeat("- ", 200) + "deep\n",
		"mixed containers":      strings.Repeat("> - ", 100) + "deep\n",
		"table padding":         strings.Repeat("|a", half/8) + "|\n" + strings.Repeat("|-", half/8) + "|\n" + strings.Repeat("|\n", half/2),
		"escaped pipes":         fill("|a|\n|-|\n", "|`\\||`|\n"),
		"link definitions":      fill("", "[a]: b\n"),
		"open destinations":     fill("", "[a]("),
		"open titles":           fill("", "[a](b (\n"),
		"unmatched delimiters":  strings.Repeat("*a ", half/3) + strings.Repeat("a_ ", half/3),
		"nested emphasis":       strings.Repeat("**", half/2) + "a" + strings.Repeat("**", half/2),
		"expanded references":   "[a]: http://example.org/" + strings.Repeat("b", half) + "\n\n" + strings.Repeat("[a] ", half/4),
		"neutral delimiters":    strings.Repeat("* ", half/2) + strings.Repeat("a_ ", half/8),
		"escaped delimiter":     strings.Repeat("\\**a ", half/8) + strings.Repeat("a_ ", half/8),
		"run of tildes":         fill("a ", "~"),
		"lines in deep quotes":  fill("", strings.Repeat(">", 120)+"a\n"),
		"tags":                  fill("", "<a>"),
	}
}

// dense documents are the worst of the memory measurement: the parser takes
// hundreds of bytes for every byte of them.
func dense() map[string]string {
	return map[string]string{
		"brackets":       fill("a ", "["),
		"emphasis lines": fill("", "*a*\n"),
		"emphases":       fill("", "*a* "),
		"strikethroughs": fill("", "~a~ "),
		"code spans":     fill("", "`a` "),
		"addresses":      fill("", "a@b.cd "),
		"lines":          fill("", "a\n"),
		"lines of code":  fill("```\n", "\n"),
		// Few objects, but each byte is five or six of the page.
		"quotes": fill("", strings.Repeat(`"`, 1023)+"\n\n"),
	}
}

// allocated is what work takes from the heap, garbage included.
func allocated(work func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	work()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// A dense document is refused before the parser has allocated much for it, so
// that two parses at once fit the memory limit of the pod. Without a bound
// these take up to a gigabyte.
func TestDenseDocumentsAreRefusedCheaply(t *testing.T) {
	m := newMarkdown()
	for name, source := range dense() {
		data := []byte(source)
		within(t, name, func() {
			var err error
			if n := allocated(func() { _, err = m.render(data, &renderContext{}) }); n > 128<<20 {
				t.Errorf("%s: %d MiB allocated", name, n>>20)
			}
			if !errors.Is(err, errTooComplex) {
				t.Errorf("%s: %v", name, err)
			}
		})
	}
}

// The HTML of a page is collected in blocks without loss, up to its bound.
func TestPageWriterIsBounded(t *testing.T) {
	var w pageWriter
	var want []byte
	for i := 0; len(want) < 300<<10; i++ {
		p := []byte(strings.Repeat(string(rune('a'+i%26)), i*97%9000))
		want = append(want, p...)
		if n, err := w.Write(p); n != len(p) || err != nil {
			t.Fatal(n, err)
		}
	}
	if !bytes.Equal(w.page(), want) {
		t.Error("page differs from what was written")
	}
	if _, err := w.Write(make([]byte, maxPageBytes-len(want))); err != nil {
		t.Error(err)
	}
	if _, err := w.Write([]byte("a")); !errors.Is(err, errTooComplex) {
		t.Errorf("past the bound: %v", err)
	}
}

// A page lists its headings twice beside their text, so their number has a
// bound of its own.
func TestHeadingsAreBounded(t *testing.T) {
	m := newMarkdown()
	if _, err := m.render([]byte(strings.Repeat("# a\n", maxHeadings)), &renderContext{}); err != nil {
		t.Errorf("%d headings: %v", maxHeadings, err)
	}
	if _, err := m.render([]byte(strings.Repeat("a\n-\n", maxHeadings+1)), &renderContext{}); !errors.Is(err, errTooComplex) {
		t.Errorf("%d headings: %v", maxHeadings+1, err)
	}
}

// The outline cuts long names; the heading in the text stays whole.
func TestLongOutlineEntryIsCut(t *testing.T) {
	long := strings.Repeat("é", 300)
	b := visit(t, Options{Source: repository(map[string]string{"a.md": "# Top\n\n## " + long + "\n"})}).signIn()
	_, body, _ := b.page("/ui/r/r/a.md")
	cut := ">" + strings.Repeat("é", 200) + "…</a></li>"
	if n := strings.Count(body, cut); n != 2 {
		t.Errorf("%d cut entries of the two outlines", n)
	}
	contains(t, body, ">"+long+`<a class="headerlink"`)
}

// sink takes a response without holding it.
type sink struct {
	header http.Header
	bytes  int
}

func (s *sink) Header() http.Header { return s.header }
func (s *sink) WriteHeader(int)     {}
func (s *sink) Write(p []byte) (int, error) {
	s.bytes += len(p)
	return len(p), nil
}

// A page of the largest file is sent as it is made: a request holds neither the
// escaped source of a refused document nor another copy of a kept page.
func TestLargePagesAreSentWithoutCopies(t *testing.T) {
	paragraph := strings.Repeat(`"`, 1023) + "\n\n"
	quotes := strings.Repeat(paragraph, 2000)
	// Near the largest page which is formatted.
	formatted := strings.Repeat(paragraph, 1200)
	sources := map[string]string{
		"refused.md": strings.Repeat("> ", 200) + "bottom\n\n" + quotes,
		"large.md":   formatted,
		"large.txt":  quotes,
	}
	b := visit(t, Options{Source: repository(sources)}).signIn()
	for name, source := range sources {
		serve := func() *sink {
			r := httptest.NewRequest(http.MethodGet, "/ui/r/r/"+name, nil)
			r.AddCookie(b.cookie)
			w := &sink{header: http.Header{}}
			b.handler.ServeHTTP(w, r)
			return w
		}
		serve() // parses and names the files once
		var w *sink
		n := allocated(func() { w = serve() })
		// Every quote takes five or six bytes of the page.
		if w.bytes < 5*strings.Count(source, `"`) {
			t.Errorf("%s: %d bytes sent", name, w.bytes)
		}
		// The document itself is up to two megabytes.
		if n > 8<<20 {
			t.Errorf("%s: %d MiB allocated", name, n>>20)
		}
	}
}

func TestRenderCostIsBounded(t *testing.T) {
	m := newMarkdown()
	documents := hostile()
	maps.Copy(documents, linked())
	for name, source := range documents {
		within(t, name, func() {
			out, err := m.render([]byte(source), &renderContext{})
			if err == nil {
				t.Errorf("%s: rendered %d bytes instead of refusing", name, len(out))
			}
		})
	}
	// Front matter too large to check is ordinary text, not a long decoding.
	within(t, "front matter", func() {
		var b strings.Builder
		b.WriteString("---\n")
		for i := 0; b.Len() < 2<<20-32; i++ {
			fmt.Fprintf(&b, "k%d: 1\n", i)
		}
		b.WriteString("---\n")
		_, _ = m.render([]byte(b.String()), &renderContext{})
	})
	// Nor are many equal keys, which make no metadata.
	within(t, "repeated keys", func() {
		out, err := m.render([]byte("---\n"+strings.Repeat("a: 1\n", 12000)+"---\nBody\n"), &renderContext{})
		if err != nil || !strings.Contains(string(out), "a: 1") {
			t.Errorf("repeated keys: %d bytes, %v", len(out), err)
		}
	})
}

// The suffix of a repeated heading is found without trying every earlier one.
func TestRepeatedHeadingsAreLinear(t *testing.T) {
	const n = 1 << 18
	within(t, "repeated headings", func() {
		used, next := map[string]bool{}, map[string]int{}
		var last string
		for range n {
			last = uniqueID("a", func(id string) bool { return used[id] }, next)
			used[last] = true
		}
		if last != fmt.Sprintf("a-%d", n-1) {
			t.Errorf("last identifier %q", last)
		}
	})
	// So is one of MkDocs, also when the taken numbers lie ahead of it.
	within(t, "repeated MkDocs identifiers", func() {
		used, past := map[string]bool{}, map[suffix]int{}
		var last string
		for i := range n {
			id := "a"
			if i%2 == 1 {
				id = "a_1"
			}
			last = uniqueMkDocsID(id, used, past)
		}
		if last != fmt.Sprintf("a_%d", n-1) {
			t.Errorf("last MkDocs identifier %q", last)
		}
	})
	// The numbering still steps over identifiers taken otherwise.
	_, rc := renderPage(t, "# a-1\n\n# b {#a-2}\n\n# a\n\n# a\n\n# a\n\n# a-1\n")
	var ids []string
	for _, h := range rc.headings {
		ids = append(ids, h.ID)
	}
	if got, want := strings.Join(ids, " "), "a-1 a-2 a a-3 a-4 a-1-1"; got != want {
		t.Errorf("identifiers %q, want %q", got, want)
	}
}

// Recursion over a deeply nested tree would end the process: a stack overflow
// cannot be recovered. A small stack shows that none of it grows with nesting.
func TestDeepNestingDoesNotGrowTheStack(t *testing.T) {
	defer debug.SetMaxStack(debug.SetMaxStack(8 << 20))
	// Deep enough to overflow the stack, and within the bound on objects.
	const n = 1 << 17
	m := newMarkdown()
	for name, source := range map[string]string{
		"emphasis": strings.Repeat("**", n) + "a" + strings.Repeat("**", n),
		"images":   "x " + strings.Repeat("![", n/4) + "a" + strings.Repeat("](x)", n/4),
		"quotes":   strings.Repeat(">", 200000) + "a\n",
	} {
		within(t, name, func() {
			if _, err := m.render([]byte(source), &renderContext{}); err == nil && name != "images" {
				t.Errorf("%s: no bound", name)
			}
		})
	}
}

// The limits are far above real documents, also large and dense ones.
func TestLargeOrdinaryDocumentIsRendered(t *testing.T) {
	var b strings.Builder
	sections := 0
	for ; b.Len() < 1<<20-1024; sections++ {
		fmt.Fprintf(&b, "## Section %d\n\nThe *prism* sits in a **bracket**, see [the guide](guide.md#fit) and `gauge --all`.\n"+
			"Align the marks, then tighten both screws of the mount_point_a.\n\n"+
			"- [ ] first [step](a.md)\n- second step\n  - nested step\n\n"+
			"| Part | Size |\n|:--|--:|\n| screw | 4 \\| 5 |\n| nut | `a \\| b` |\n\n"+
			"```sh\necho \"<b>\"\n```\n\n> A note with <https://example.org/x>.\n\n", sections)
	}
	// Dense but ordinary text: much of one construct in a single block.
	var definitions, uses strings.Builder
	for i := range 3000 {
		fmt.Fprintf(&definitions, "[ref%d]: https://example.org/%d\n", i, i)
		fmt.Fprintf(&uses, "- see [ref%d] and [this][ref%d]\n", i, i)
	}
	// repeated is unit up to size.
	repeated := func(size int, unit string) string { return strings.Repeat(unit, size/len(unit)) }
	for name, source := range map[string]string{
		"emphases":          strings.Repeat("*term* ", 3000),
		"mixed emphases":    strings.Repeat("*a* **b** _c_ ***d*** ~~e~~ f_g_h ", 3000),
		"nested emphases":   strings.Repeat("*a **b** c* ", 3000),
		"links":             strings.Repeat("[step](a.md) ", 3000),
		"links and stress":  strings.Repeat("*see* [the **step**](a.md), ", 2000),
		"badges":            strings.Repeat("[![badge](a.png)](a.md) ", 500),
		"bracketed text":    strings.Repeat("[x] [[y]] ", 2000),
		"identifiers":       strings.Repeat("max_block_depth a * b ", 5000),
		"many definitions":  definitions.String() + "\n" + uses.String(),
		"code with symbols": strings.Repeat("`a[0]*b_c` ", 3000),
		"tilde separators":  strings.Repeat("a "+strings.Repeat("~", 80)+" b\n\n", 1000),
		"long table":        "|a|b|c|d|e|\n|-|-|-|-|-|\n" + repeated(400<<10, "| [a](b.md) | *c* | `d` | text text | 1234 |\n"),
		"big list":          repeated(500<<10, "- item with some words in it\n"),
		"list of links":     repeated(500<<10, "- [name of a page](dir/page.md): about it\n"),
		"list of addresses": repeated(500<<10, "- see https://example.org/some/path/here now\n"),
		"paragraphs":        repeated(500<<10, "Some *words* and **more words** of a paragraph here.\n\n"),
		"long code":         "```\n" + repeated(1<<20, "x := a[i] * b_c\n") + "```\n",
		"long prose":        repeated(2<<20-64, "The quick brown fox jumps over the lazy dog and runs away from the farmer.\n\n"),
	} {
		within(t, name, func() {
			if _, err := newMarkdown().render([]byte(source), &renderContext{}); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		})
	}
	within(t, "ordinary document", func() {
		rc := &renderContext{}
		out, err := newMarkdown().render([]byte(b.String()), rc)
		if err != nil || len(rc.headings) != sections || !strings.Contains(string(out), "<table>") {
			t.Errorf("%d of %d sections: %v", len(rc.headings), sections, err)
		}
	})
}

// The bound on runs of tildes leaves strikethrough and fenced code alone.
func TestTildesAreFormatted(t *testing.T) {
	code := strings.Repeat("~", 100_000)
	out, err := newMarkdown().render([]byte("~~old~~ ~gone~ a ~~~ b\n\n~~~sh\necho ~~kept~~\n"+code+"x\n~~~\n"), &renderContext{})
	if err != nil {
		t.Fatal(err)
	}
	contains(t, string(out), "<del>old</del>", "<del>gone</del> a ~~~ b", `<pre><code class="language-sh">echo ~~kept~~`, code+"x\n</code></pre>")
}

// A title is a name: a heading longer than 200 characters is cut between two of
// them, with an ellipsis.
func TestTitleIsCutBetweenCharacters(t *testing.T) {
	m := newMarkdown()
	whole := strings.Repeat("é", 200)
	for source, want := range map[string]string{
		"# " + whole:                             whole,
		"# " + whole + "é":                       strings.Repeat("é", 200) + "…",
		"# " + strings.Repeat("界", 500):          strings.Repeat("界", 200) + "…",
		"# " + strings.Repeat("a", 199) + " bcd": strings.Repeat("a", 199) + "…",
	} {
		if got := m.title([]byte(source)); got != want {
			t.Errorf("title of %d bytes: %d bytes %.20q, want %d bytes", len(source), len(got), got, len(want))
		}
	}
}

// Names which come from files and folders are cut like headings. Addresses and
// the heading of the page stay whole.
func TestLongFileNamesAreCut(t *testing.T) {
	whole := strings.Repeat("é", 200)
	folder, name, plain := whole+"folder", whole+"page", whole+"plain.yaml"
	source := repository(map[string]string{
		"index.md":                      "# Start\n",
		folder + "/" + name + ".md":     "No heading.\n",
		folder + "/" + plain:            "a: 1\n",
		folder + "/" + whole + ".md":    "Exactly at the limit.\n",
		folder + "/" + folder + "/a.md": "# A\n",
	})
	searcher := &fakeSearcher{answer: SearchAnswer{Hits: []SearchHit{
		{Repo: "r", Path: folder + "/" + name + ".md", File: folder + "/" + name + ".md", Passage: "No heading."},
		{Repo: "r", Path: "gone/" + name + ".md", File: "gone/" + name + ".md", Passage: "Gone."},
	}}}
	b := visit(t, Options{Source: source, Searcher: searcher}).signIn()
	cut := whole + "…"

	at := pageURL("r", folder)
	for file, heading := range map[string]string{name + ".md": name, plain: plain, whole + ".md": whole} {
		title := cut
		if heading == whole {
			title = whole
		}
		address := at + "/" + url.PathEscape(file)
		w := b.get(address)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d", file, w.Code)
		}
		contains(t, w.Body.String(), "<title>"+title+" · VedaSila</title>", "<h1>"+heading+"</h1>",
			`<li><a href="`+at+`/">`+cut+"</a></li>", `<li><a href="`+address+`">`+title+"</a></li></ol>",
			`aria-current="page">`+title+"</a>", "<summary>"+chevron+cut+"</summary>")
	}

	w := b.get(at + "/")
	if w.Code != http.StatusOK {
		t.Fatalf("folder: %d", w.Code)
	}
	contains(t, w.Body.String(), "<title>"+cut+" · VedaSila</title>", "<h1>"+folder+"</h1>", "<li>"+cut+"</li></ol>",
		`<li><a href="`+at+"/"+url.PathEscape(folder)+`/">`+cut+"/</a></li>",
		`<li><a href="`+at+"/"+url.PathEscape(name+".md")+`">`+cut+"</a></li>")

	level := b.get(treeURL("r", folder)).Body.String()
	contains(t, level, ">"+cut+"</a>", ">"+whole+"</a>", "<summary>"+chevron+cut+"</summary>", treeURL("r", folder+"/"+folder))
	lacks(t, level, ">"+name, ">"+plain, "<summary>"+chevron+folder)

	// The second file is gone, so that only its path names it.
	found := b.get("/ui/search?q=heading").Body.String()
	if n := strings.Count(found, `<span class="hit-title">`+cut+"</span>"); n != 2 {
		t.Errorf("%d of 2 results have a cut name", n)
	}
	contains(t, found, "r · "+folder+"/"+name+".md")
}

// Huge headings are not kept or sent as names. The heading in the text of the
// page stays whole.
func TestLongTitlesStayBounded(t *testing.T) {
	const documents = 6
	// A heading is also its identifier and its link, so one the size of a file
	// makes a page past the bound.
	long := strings.Repeat("é", (1<<20-16)/2)
	files := map[string]string{}
	for i := range documents {
		files[fmt.Sprintf("d%02d.md", i)] = fmt.Sprintf("# %02d %s\n", i, long)
	}
	b := visit(t, Options{Source: repository(files)}).signIn()
	// A tree waits a short while for its names, so it takes several visits. Large
	// files take long to parse under the race detector.
	var tree string
	named := func() bool {
		tree = b.get("/ui/tree/r/").Body.String()
		for i := range documents {
			if !strings.Contains(tree, fmt.Sprintf(">%02d é", i)) {
				return false
			}
		}
		return true
	}
	for end := time.Now().Add(10 * renderLimit); !named(); {
		if time.Now().After(end) {
			t.Fatal("no names in the tree")
		}
	}
	if len(tree) > 16<<10 {
		t.Errorf("tree of %d bytes", len(tree))
	}
	b.handler.titles.mu.Lock()
	kept := 0
	for _, title := range b.handler.titles.titles {
		kept += len(title)
	}
	b.handler.titles.mu.Unlock()
	if kept > 16<<10 {
		t.Errorf("%d bytes of names kept", kept)
	}

	cut := "00 " + strings.Repeat("é", 197) + "…"
	code, body, _ := b.page("/ui/r/r/d00.md")
	if code != 200 {
		t.Fatalf("page: %d", code)
	}
	for name, part := range map[string]string{
		"window title": "<title>" + cut + " ·",
		"breadcrumb":   `<a href="/ui/r/r/d00.md">` + cut + "</a></li></ol>",
		"tree":         `aria-current="page">` + cut + "</a>",
		"heading":      "00 " + long + `<a class="headerlink"`,
	} {
		if !strings.Contains(body, part) {
			t.Errorf("no whole %s of %d bytes", name, len(part))
		}
	}
}

// The cache of names is bounded by their size too, not only by their number.
func TestTitleCacheIsBoundedInBytes(t *testing.T) {
	var c titleCache
	size := func() (n int) {
		for id, title := range c.titles {
			n += len(id) + len(title)
		}
		return n
	}
	name := strings.Repeat("é", 400)
	for i := range maxTitles {
		c.put(fmt.Sprintf("id-%d", i), name)
	}
	if n := size(); n > 8<<20 {
		t.Errorf("%d bytes kept", n)
	}
	// The newest name stays, and naming one content again takes no room.
	last := fmt.Sprintf("id-%d", maxTitles-1)
	if _, ok := c.get(last); !ok {
		t.Error("the newest name was dropped")
	}
	before := len(c.titles)
	for range 2 * maxTitles {
		c.put(last, name)
	}
	if len(c.titles) != before {
		t.Errorf("%d names, then %d", before, len(c.titles))
	}
}

type brokenMarkdown struct{ goldmark.Markdown }

func (brokenMarkdown) Parser() parser.Parser { panic("quartz-marker") }

// A page which cannot be formatted is shown as escaped source, with a warning
// and a count.
func TestRenderFailureShowsSource(t *testing.T) {
	for name, broken := range map[string]bool{"past the bounds": false, "parser panic": true} {
		source := &fakeSource{repos: []indexer.RepoConfig{{Name: "r"}}, files: map[string]map[string]string{"r": {
			"deep.md": "# Deep <b>\n\n<script>alert(1)</script>\n\n" + strings.Repeat("> ", 200) + "bottom\n",
		}}}
		b := visit(t, Options{Source: source}).signIn()
		if broken {
			b.handler.markdown.md = brokenMarkdown{b.handler.markdown.md}
		}
		before := count(t, metrics.UIRenderErrors.WithLabelValues("r"))
		var code int
		var body string
		within(t, name, func() { code, body, _ = b.page("/ui/r/r/deep.md") })
		if code != 200 || count(t, metrics.UIRenderErrors.WithLabelValues("r")) != before+1 {
			t.Errorf("%s: %d, counted %v", name, code, count(t, metrics.UIRenderErrors.WithLabelValues("r"))-before)
		}
		contains(t, body, "shown as source text", "<pre><code># Deep &lt;b&gt;", "&lt;script&gt;alert(1)&lt;/script&gt;",
			"<h1>deep</h1>", `<a href="/ui/r/r/deep.md" aria-current="page">deep</a>`)
		lacks(t, body, "<script>alert", "<blockquote>", "quartz-marker")
	}
}

// batchSource records how many documents each read of titles asks for and can
// cancel the request after a number of reads.
type batchSource struct {
	*fakeSource
	batches []int
	fail    int // the read which is cancelled, counted from one
}

func (s *batchSource) FileHeads(ctx context.Context, repo string, files []indexer.File, limit int) (map[string][]byte, error) {
	s.batches = append(s.batches, len(files))
	if len(s.batches) == s.fail {
		return nil, context.Canceled
	}
	return s.fakeSource.FileHeads(ctx, repo, files, limit)
}

func TestTitlesAreReadOnceAndKept(t *testing.T) {
	files := map[string]string{}
	for i := range 40 {
		files[fmt.Sprintf("p%02d.md", i)] = fmt.Sprintf("# Title %02d\n", i)
	}
	source := &batchSource{fakeSource: &fakeSource{repos: []indexer.RepoConfig{{Name: "r"}}, files: map[string]map[string]string{"r": files}}, fail: 3}
	b := visit(t, Options{Source: source}).signIn()
	asked := func() (n int) {
		t.Helper()
		for _, size := range source.batches {
			// Whole documents are read: a request holds only a few at a time.
			if size > 8 {
				t.Errorf("%d documents in one read", size)
			}
			n += size
		}
		source.batches = nil
		return n
	}
	if w := b.get("/ui/tree/r/"); w.Code != 200 || !strings.Contains(w.Body.String(), ">Title 00</a>") {
		t.Fatalf("interrupted: %d", w.Code)
	}
	asked()
	source.fail = 0
	w := b.get("/ui/tree/r/")
	contains(t, w.Body.String(), ">Title 00</a>", ">Title 39</a>")
	// The two batches before the interruption are not read again.
	if n := asked(); n != 40-16 {
		t.Errorf("%d documents read again", n)
	}
	b.get("/ui/tree/r/")
	if n := asked(); n != 0 {
		t.Errorf("%d documents read for cached titles", n)
	}
}

// The tree and the page name a document alike, wherever its heading is.
func TestLateTitle(t *testing.T) {
	source := &fakeSource{repos: []indexer.RepoConfig{{Name: "r"}}, files: map[string]map[string]string{"r": {
		"long.md": strings.Repeat("Introduction.\n\n", 8000) + "# Late title\n",
	}}}
	b := visit(t, Options{Source: source}).signIn()
	contains(t, b.get("/ui/tree/r/").Body.String(), ">Late title</a>")
	_, body, _ := b.page("/ui/r/r/long.md")
	contains(t, body, "<title>Late title ·", `aria-current="page">Late title</a>`)
}

// A full cache drops single entries, so that the names of the request which
// fills it survive.
func TestTitleCacheOverflow(t *testing.T) {
	b := visit(t, Options{}).signIn()
	for i := range maxTitles - 1 {
		b.handler.titles.put(fmt.Sprintf("other-%d", i), "x")
	}
	w := b.get("/ui/r/handbook/guides/assembly.md")
	contains(t, w.Body.String(), ">Workshop handbook</a>", ">Assembly guide</a>")
	kept := 0
	for i := range maxTitles - 1 {
		if _, ok := b.handler.titles.get(fmt.Sprintf("other-%d", i)); ok {
			kept++
		}
	}
	if kept < maxTitles-10 {
		t.Errorf("%d of %d entries kept", kept, maxTitles-1)
	}
}

// Every interface string is used somewhere.
func TestDictionaryHasNoUnusedString(t *testing.T) {
	code, err := templateFiles.ReadFile("templates/layout.html")
	if err != nil {
		t.Fatal(err)
	}
	used := string(code) + sources(t)
	dictionaries, err := loadDictionaries()
	if err != nil {
		t.Fatal(err)
	}
	for key := range dictionaries[defaultLanguage] {
		name := key
		// A source state builds its two keys from its name.
		if state, ok := strings.CutSuffix(key, "_title"); ok && strings.Contains(used, `"`+state+`"`) {
			continue
		}
		if state, ok := strings.CutSuffix(key, "_text"); ok && strings.Contains(used, `"`+state+`"`) {
			continue
		}
		if !strings.Contains(used, ".T."+name) && !strings.Contains(used, `"`+name+`"`) {
			t.Errorf("unused string %q", key)
		}
	}
}

// sources is the code of this package without its tests.
func sources(t *testing.T) string {
	t.Helper()
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(data)
	}
	return b.String()
}
