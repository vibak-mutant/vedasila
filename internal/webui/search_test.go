package webui

import (
	"bytes"
	"context"
	"errors"
	"html"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/metrics"
	"github.com/vibak-mutant/vedasila/internal/store"
)

type fakeSearcher struct {
	answer  SearchAnswer
	err     error
	queries []SearchQuery
	run     func(ctx context.Context)
}

func (f *fakeSearcher) Search(ctx context.Context, q SearchQuery) (SearchAnswer, error) {
	f.queries = append(f.queries, q)
	if f.run != nil {
		f.run(ctx)
	}
	return f.answer, f.err
}

var hitLink = regexp.MustCompile(`href="(/ui/found/[^"]+)"`)

func hitURLs(body string) []string {
	var out []string
	for _, match := range hitLink.FindAllStringSubmatch(body, -1) {
		out = append(out, html.UnescapeString(match[1]))
	}
	return out
}

func revisionOf(source *fakeSource, repo, file string) string {
	return indexer.GitBlobID([]byte(source.files[repo][file]), 40)
}

func TestSearchNeedsASession(t *testing.T) {
	searcher := &fakeSearcher{}
	b := visit(t, Options{Searcher: searcher})
	for _, target := range []string{"/ui/search?q=prism", "/ui/found/handbook/packing.md?rev=x&by=p&at=y"} {
		w := b.get(target)
		if w.Code != http.StatusSeeOther || !strings.HasPrefix(w.Header().Get("Location"), "/ui/login?next=") {
			t.Errorf("%s: %d %s", target, w.Code, w.Header().Get("Location"))
		}
		// The sign-in returns to the search.
		if next := safeNext(target); next != target {
			t.Errorf("return after sign-in: %q", next)
		}
	}
	if w := b.get("/ui/search/results?q=prism"); w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), "hits") {
		t.Errorf("fragment: %d %s", w.Code, w.Body.String())
	}
	if len(searcher.queries) != 0 {
		t.Fatalf("searched without a session: %v", searcher.queries)
	}
	lacks(t, b.get("/ui/login").Body.String(), `role="search"`)
}

func TestSearchLineAndResults(t *testing.T) {
	source := handbook()
	source.repos = append(source.repos, indexer.RepoConfig{Name: "notes"})
	source.files["notes"] = map[string]string{"a.md": "# A\n"}
	searcher := &fakeSearcher{answer: SearchAnswer{Hits: []SearchHit{
		{Repo: "handbook", Path: "guides/assembly.md", File: "docs/guides/assembly.md", Category: store.ScopeResearch,
			Revision: "abc", Passage: "## Inspection\n\nCheck the <script>alert(1)</script> bracket."},
		{Repo: "handbook", Path: "packing.md", File: "docs/packing.md", Category: store.ScopeOperational,
			Revision: "def", Heading: "# Packing <b> / ## Crate / box"},
		{Repo: "notes", Path: "gone.md", File: "gone.md", Passage: "gone"},
	}}}
	b := visit(t, Options{Source: source, Searcher: searcher}).signIn()

	// The search line is on every page of a signed-in reader, also the 404.
	for _, target := range []string{"/ui/r/handbook/index.md", "/ui/r/handbook/absent.md", "/ui/nowhere"} {
		body := b.get(target).Body.String()
		contains(t, body, `role="search"`, `action="/ui/search"`, `class="search-panel" hidden`,
			`value="operational" form="search-form" checked`, `value="research"`, `value="archive"`, `value="all"`, `value="notes"`)
	}

	// The page of results works without a script.
	w := b.get("/ui/search?q=%3Cbracket%3E&scope=all&repo=handbook")
	body := w.Body.String()
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Security-Policy") != contentPolicy {
		t.Fatalf("results: %d %v", w.Code, w.Header())
	}
	contains(t, body, `value="&lt;bracket&gt;"`, `value="all" form="search-form" checked`, `<option value="handbook" selected>`,
		"Assembly guide", `<span class="corpus">Research</span>`, "handbook · guides/assembly.md", "Inspection",
		"Check the &lt;script&gt;alert(1)&lt;/script&gt; bracket.", "Packing &lt;b&gt; / Crate / box", "notes · gone.md",
		`href="/ui/r/handbook/packing.md"`)
	lacks(t, body, "<script>alert", `class="search-panel"`)
	if strings.Count(body, `id="search-form"`) != 1 {
		t.Error("the page has more than one search form")
	}
	if got := searcher.queries[0]; got != (SearchQuery{Text: "<bracket>", Repo: "handbook", Scope: store.ScopeAll, Limit: maxSearchResults}) {
		t.Errorf("query: %+v", got)
	}
	// The address of a hit holds digests, never the text which was found.
	links := hitURLs(body)
	want := []string{
		"/ui/found/handbook/guides/assembly.md?at=" + digest(searcher.answer.Hits[0].Passage) + "&by=p&rev=abc&w=1-1",
		"/ui/found/handbook/packing.md?at=" + digest(searcher.answer.Hits[1].Heading) + "&by=h&rev=def",
		"/ui/found/notes/gone.md?at=" + digest("gone") + "&by=p",
	}
	if !slices.Equal(links, want) {
		t.Errorf("links %v", links)
	}

	fragment := b.get("/ui/search/results?q=bracket")
	if fragment.Code != 200 || !slices.Equal(hitURLs(fragment.Body.String()), want) {
		t.Fatalf("fragment: %d %s", fragment.Code, fragment.Body.String())
	}
	lacks(t, fragment.Body.String(), "<html", "<header", "<script>alert")
	if got := searcher.queries[1]; got.Scope != store.ScopeOperational || got.Repo != "" {
		t.Errorf("default query: %+v", got)
	}
	russian := b.get("/ui/search/results?q=bracket", "Accept-Language", "ru").Body.String()
	contains(t, russian, b.handler.dictionaries["ru"]["corpus_research"])

	// A form without a query searches nothing.
	before := len(searcher.queries)
	for _, target := range []string{"/ui/search", "/ui/search?q=%20%00%0A", "/ui/search/results?q="} {
		if w := b.get(target); w.Code != 200 || strings.Contains(w.Body.String(), `class="hits"`) {
			t.Errorf("%s: %d", target, w.Code)
		}
	}
	if len(searcher.queries) != before {
		t.Error("an empty query reached the index")
	}
}

func TestSearchNotices(t *testing.T) {
	last := time.Date(2030, 3, 4, 5, 6, 7, 0, time.UTC)
	searcher := &fakeSearcher{answer: SearchAnswer{FullTextOnly: true, RerankUnavailable: true,
		Sources: []SourceNote{{Repo: "handbook", LastSuccess: last}, {Repo: "notes"}}}}
	b := visit(t, Options{Searcher: searcher}).signIn()
	en := b.handler.dictionaries["en"]
	for _, target := range []string{"/ui/search?q=prism", "/ui/search/results?q=prism"} {
		contains(t, b.get(target).Body.String(), en["search_fts"], en["search_rerank"],
			"The index of handbook may be out of date: its last successful poll was 2030-03-04T05:06:07Z.",
			"It is not known how current the index of notes is.", en["search_none"])
	}
}

func TestSearchBounds(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)

	searcher := &fakeSearcher{}
	b := visit(t, Options{Searcher: searcher}).signIn()
	en := b.handler.dictionaries["en"]
	searches := func(scope, outcome string) float64 {
		return count(t, metrics.UISearches.WithLabelValues(scope, outcome))
	}
	requests := func(route, code string) float64 {
		return count(t, metrics.UIRequests.WithLabelValues(route, code))
	}

	longest := strings.Repeat("é", maxQueryRunes)
	if w := b.get("/ui/search/results?q=" + longest); w.Code != 200 || len(searcher.queries) != 1 {
		t.Fatalf("longest query: %d", w.Code)
	}
	long := searches("operational", "too_long")
	for _, target := range []string{"/ui/search?q=private-words" + longest, "/ui/search/results?q=private-words" + longest} {
		w := b.get(target)
		if w.Code != http.StatusBadRequest || len(searcher.queries) != 1 {
			t.Errorf("long query: %d", w.Code)
		}
		contains(t, w.Body.String(), "Use at most 200 characters.")
	}
	if got := searches("operational", "too_long") - long; got != 2 {
		t.Errorf("too long counted %v times", got)
	}
	for _, target := range []string{"/ui/search?q=prism&scope=everything", "/ui/search/results?q=prism&scope=everything"} {
		if w := b.get(target); w.Code != http.StatusBadRequest || len(searcher.queries) != 1 {
			t.Errorf("unknown area: %d", w.Code)
		}
	}

	// The number of results is bounded also when the search returns more.
	for range maxSearchResults + 5 {
		searcher.answer.Hits = append(searcher.answer.Hits, SearchHit{Repo: "handbook", Path: "packing.md", Passage: "private-text"})
	}
	ok, counted := searches("all", "ok"), requests("results", "200")
	if got := hitURLs(b.get("/ui/search/results?q=private-words&scope=all").Body.String()); len(got) != maxSearchResults {
		t.Errorf("%d results", len(got))
	}
	if searches("all", "ok") != ok+1 || requests("results", "200") != counted+1 {
		t.Error("a search was not counted")
	}

	// A failure says nothing about its cause, neither to the reader nor the log.
	searcher.err = errors.New("private-cause private-words")
	failed := searches("operational", "failed")
	for _, target := range []string{"/ui/search?q=private-words", "/ui/search/results?q=private-words"} {
		w := b.get(target)
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("failure: %d", w.Code)
		}
		contains(t, w.Body.String(), en["search_failed"])
		lacks(t, w.Body.String(), "private-cause")
	}
	if searches("operational", "failed") != failed+2 {
		t.Error("a failure was not counted")
	}
	searcher.err, searcher.answer = nil, SearchAnswer{FullTextOnly: true}
	fullText := searches("operational", "full_text")
	b.get("/ui/search/results?q=private-words")
	if searches("operational", "full_text") != fullText+1 {
		t.Error("a full-text answer was not counted")
	}
	contains(t, logs.String(), "web search unavailable")
	lacks(t, logs.String(), "private-words", "private-text", "private-cause")
}

// A reader who types on drops the former request, which ends its search.
func TestSearchIsDroppedWithItsRequest(t *testing.T) {
	entered := make(chan struct{})
	ended := make(chan error, 1)
	searcher := &fakeSearcher{run: func(ctx context.Context) {
		close(entered)
		select {
		case <-ctx.Done():
			ended <- ctx.Err()
		case <-time.After(10 * time.Second):
			ended <- nil
		}
	}}
	b := visit(t, Options{Searcher: searcher}).signIn()
	dropped := count(t, metrics.UISearches.WithLabelValues("operational", "cancelled"))
	ctx, cancel := context.WithCancel(t.Context())
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/ui/search/results?q=prism", nil)
	r.AddCookie(b.cookie)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.handler.ServeHTTP(w, r)
	}()
	<-entered
	cancel()
	if err := <-ended; !errors.Is(err, context.Canceled) {
		t.Fatalf("the search went on: %v", err)
	}
	<-done
	if w.Code != statusClientClosed || w.Body.Len() != 0 {
		t.Errorf("dropped request: %d %q", w.Code, w.Body.String())
	}
	if count(t, metrics.UISearches.WithLabelValues("operational", "cancelled")) != dropped+1 {
		t.Error("not counted")
	}
}

func TestParallelSearchesAreBounded(t *testing.T) {
	entered := make(chan struct{}, maxParallelSearches+1)
	release := make(chan struct{})
	searcher := &blockingSearcher{entered: entered, release: release}
	b := visit(t, Options{Searcher: searcher}).signIn()
	done := make(chan int, maxParallelSearches)
	for range maxParallelSearches {
		go func() { done <- b.get("/ui/search/results?q=prism").Code }()
		<-entered
	}
	busy := count(t, metrics.UISearches.WithLabelValues("operational", "busy"))
	started := time.Now()
	w := b.get("/ui/search/results?q=prism")
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || len(entered) != 0 {
		t.Errorf("one search too many: %d", w.Code)
	}
	if waited := time.Since(started); waited < searchSlotWait {
		t.Errorf("waited %s for a turn", waited)
	}
	if count(t, metrics.UISearches.WithLabelValues("operational", "busy")) != busy+1 {
		t.Error("not counted")
	}
	close(release)
	for range maxParallelSearches {
		if code := <-done; code != 200 {
			t.Errorf("search: %d", code)
		}
	}
	if w := b.get("/ui/search/results?q=prism"); w.Code != 200 {
		t.Errorf("after the others: %d", w.Code)
	}
}

type blockingSearcher struct {
	entered chan struct{}
	release chan struct{}
}

func (s *blockingSearcher) Search(context.Context, SearchQuery) (SearchAnswer, error) {
	s.entered <- struct{}{}
	<-s.release
	return SearchAnswer{}, nil
}

func TestWithoutSearcherThereIsNoSearch(t *testing.T) {
	b := visit(t, Options{}).signIn()
	lacks(t, b.get("/ui/r/handbook/index.md").Body.String(), `role="search"`)
	for _, target := range []string{"/ui/search?q=prism", "/ui/found/handbook/packing.md"} {
		if w := b.get(target); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d", target, w.Code)
		}
	}
}

// A hit opens its section only in the revision it was taken from and only if
// the file still holds it.
func TestFoundOpensTheSection(t *testing.T) {
	const manual = "---\ntitle: meta\n---\n# Guide\n\nPreamble words.\n\n## Ümlaut & Co\n\nfirst body\n\n" +
		"## Fixed {#chosen/anchor}\n\nsecond body\n\n## Twice\n\nsame\n\n## Twice\n\nother\n"
	source := handbook()
	source.files["handbook"]["docs/manual.md"] = manual
	source.files["handbook"]["docs/windows.md"] = "# Win\r\n\r\ntext\r\n\r\n## Part\r\n\r\nbody\r\n"
	source.files["handbook"]["docs/tool.go"] = "package tool\n\n// Gauge measures.\nfunc Gauge() {}\n"
	source.files["handbook"]["docs/echo.md"] = "# Echo\n\n## One\n\nrepeated passage\n\n## One\n\nrepeated passage\n"
	b := visit(t, Options{Source: source, Searcher: &fakeSearcher{}}).signIn()
	en := b.handler.dictionaries["en"]

	passage := func(file, part string) string {
		t.Helper()
		for _, p := range indexer.SourcePassages(file, source.files["handbook"][file]) {
			if strings.Contains(p, part) {
				return p
			}
		}
		t.Fatalf("no passage with %q in %s", part, file)
		return ""
	}
	hit := func(file string, by SearchHit) string {
		by.Repo, by.Path = "handbook", strings.TrimPrefix(file, "docs/")
		if by.Revision == "" {
			by.Revision = revisionOf(source, "handbook", file)
		}
		return foundURL(by)
	}
	opens := func(target, location string) {
		t.Helper()
		w := b.get(target)
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != location {
			t.Errorf("%s: %d %q, want %q", target, w.Code, w.Header().Get("Location"), location)
		}
	}
	const page = "/ui/r/handbook/manual.md"
	opens(hit("docs/manual.md", SearchHit{Passage: passage("docs/manual.md", "first body")}), page+"#%C3%BCmlaut--co")
	opens(hit("docs/manual.md", SearchHit{Passage: passage("docs/manual.md", "second body")}), page+"#chosen/anchor")
	opens(hit("docs/manual.md", SearchHit{Passage: passage("docs/manual.md", "Preamble words")}), page)
	opens(hit("docs/manual.md", SearchHit{Heading: "# Guide / ## Twice [2]"}), page+"#twice-1")
	opens(hit("docs/windows.md", SearchHit{Passage: passage("docs/windows.md", "body")}), "/ui/r/handbook/windows.md#part")
	// A file without sections is opened at its top.
	opens(hit("docs/tool.go", SearchHit{Passage: passage("docs/tool.go", "Gauge measures")}), "/ui/r/handbook/tool.go")
	// The anchor is one which the page has.
	body := b.get(page).Body.String()
	contains(t, body, `id="ümlaut--co"`, `id="chosen/anchor"`, `id="twice-1"`)

	warns := func(target, notice string, holds ...string) {
		t.Helper()
		w := b.get(target)
		if w.Code != http.StatusOK || w.Header().Get("Location") != "" {
			t.Errorf("%s: %d %q", target, w.Code, w.Header().Get("Location"))
			return
		}
		contains(t, w.Body.String(), append(holds, `<p class="notice">`+html.EscapeString(en[notice])+`</p>`)...)
	}
	old := hit("docs/manual.md", SearchHit{Passage: passage("docs/manual.md", "first body")})
	source.files["handbook"]["docs/manual.md"] = strings.Replace(manual, "first body", "another body", 1)
	warns(old, "found_changed", "another body")
	source.files["handbook"]["docs/manual.md"] = manual
	// The same revision without the passage or heading of the index.
	warns(hit("docs/manual.md", SearchHit{Passage: "text of an older index"}), "found_unmatched", "first body")
	warns(hit("docs/manual.md", SearchHit{Heading: "# Guide / ## Gone"}), "found_unmatched")
	warns("/ui/found/handbook/manual.md?by=p&at="+digest(passage("docs/manual.md", "first body")), "found_unmatched")
	warns("/ui/found/handbook/manual.md", "found_unmatched")
	warns(hit("docs/echo.md", SearchHit{Passage: passage("docs/echo.md", "repeated passage")}), "found_unmatched")
	source.truncated = true
	warns(old, "found_unmatched")
	source.truncated = false

	// What is gone or not served is not found, with the search line.
	for _, target := range []string{
		"/ui/found/handbook/absent.md?rev=x&by=p&at=y", "/ui/found/handbook/guides", "/ui/found/handbook/%2e%2e%2fsecret.md",
		"/ui/found/other/manual.md",
	} {
		w := b.get(target)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s: %d", target, w.Code)
		}
		contains(t, w.Body.String(), `role="search"`)
	}
}

func TestSnippet(t *testing.T) {
	long := strings.Repeat("préfacé ", 100) + "Élément " + strings.Repeat("après ", 100)
	section, excerpt := snippet("## Détail\n\n"+long, "élément", true)
	if section != "Détail" || !strings.HasPrefix(excerpt, "…") || !strings.HasSuffix(excerpt, "…") ||
		!strings.Contains(excerpt, "Élément") || len([]rune(excerpt)) > snippetRunes+2 {
		t.Errorf("%q %q", section, excerpt)
	}
	if section, excerpt = snippet("# a comment\nx = 1", "x", false); section != "" || excerpt != "# a comment x = 1" {
		t.Errorf("code: %q %q", section, excerpt)
	}
	if _, excerpt = snippet("short", "absent", true); excerpt != "short" {
		t.Errorf("%q", excerpt)
	}
	if got := headingLabel("# A / ## C# notes / ### #tag"); got != "A / C# notes / #tag" {
		t.Errorf("%q", got)
	}
}
