package webui

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vibak-mutant/vedasila/internal/indexer"
)

const (
	testKey    = "synthetic-reader-key-0123456789abcdef"
	testSecret = "synthetic-session-secret-0123456789abcdef"
)

// fakeSource serves documents from memory, by repository-relative path.
type fakeSource struct {
	repos     []indexer.RepoConfig
	files     map[string]map[string]string
	pending   bool
	listErr   error
	readErr   error
	truncated bool
}

func (f *fakeSource) Repos() []indexer.RepoConfig { return f.repos }

func (f *fakeSource) BrowseFiles(_ context.Context, repo string) ([]indexer.File, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []indexer.File
	for _, name := range slices.Sorted(maps.Keys(f.files[repo])) {
		out = append(out, indexer.File{Path: name, ID: indexer.GitBlobID([]byte(f.files[repo][name]), 40)})
	}
	return out, nil
}

func (f *fakeSource) FileHeads(_ context.Context, repo string, files []indexer.File, limit int) (map[string][]byte, error) {
	out := make(map[string][]byte)
	for _, file := range files {
		body := f.files[repo][file.Path]
		out[file.ID] = []byte(body[:min(len(body), limit)])
	}
	return out, nil
}

func (f *fakeSource) ReadDocument(_ context.Context, repo, name, revision string) (indexer.Document, error) {
	body, ok := f.files[repo][name]
	if f.readErr != nil || !ok {
		return indexer.Document{}, errors.Join(f.readErr, errors.New("not readable"))
	}
	// As the indexer: an incomplete preview verifies no revision.
	if f.truncated {
		if revision != "" {
			return indexer.Document{}, errors.New("cannot verify section")
		}
		return indexer.Document{Content: []byte(body), Truncated: true}, nil
	}
	// Hashing copies the body, which the tests of memory would count.
	id := ""
	if revision != "" || len(body) < 64<<10 {
		id = indexer.GitBlobID([]byte(body), 40)
	}
	if revision != "" && revision != id {
		return indexer.Document{}, indexer.ErrStaleRevision
	}
	return indexer.Document{Content: []byte(body), Revision: id}, nil
}

func (f *fakeSource) FirstPassPending(context.Context, string) bool { return f.pending }

// MkDocsFile looks for the configuration in the path of the source and above.
func (f *fakeSource) MkDocsFile(_ context.Context, repo string) (indexer.MkDocsFile, error) {
	for _, r := range f.repos {
		for dir := path.Clean(r.Path); r.Name == repo; dir = path.Dir(dir) {
			name := path.Join(dir, "mkdocs.yml")
			if body, ok := f.files[repo][name]; ok {
				return indexer.MkDocsFile{Path: name, ID: indexer.GitBlobID([]byte(body), 40), Size: int64(len(body))}, nil
			}
			if dir == "." {
				break
			}
		}
	}
	return indexer.MkDocsFile{}, indexer.ErrDocumentNotFound
}

// AssetSize names an asset by the content identity of a listed file.
func (f *fakeSource) AssetSize(_ context.Context, repo, name string) (string, int64, error) {
	if f.readErr != nil {
		return "", 0, f.readErr
	}
	body, ok := f.files[repo][name]
	if !ok {
		return "", 0, indexer.ErrDocumentNotFound
	}
	return indexer.GitBlobID([]byte(body), 40), int64(len(body)), nil
}

func (f *fakeSource) ReadAsset(_ context.Context, repo, id string, _ int64) ([]byte, error) {
	for _, body := range f.files[repo] {
		if indexer.GitBlobID([]byte(body), 40) == id {
			return []byte(body), nil
		}
	}
	return nil, indexer.ErrDocumentNotFound
}

func handbook() *fakeSource {
	return &fakeSource{
		repos: []indexer.RepoConfig{{Name: "handbook", Path: "docs"}},
		files: map[string]map[string]string{"handbook": {
			"docs/index.md":              "# Workshop handbook\n\nStart [here](guides/assembly.md#inspection).\n",
			"docs/packing.md":            "Pack each prism separately.\n",
			"docs/guides/assembly.md":    "# Assembly guide\n\n## Inspection\n\nCheck the bracket.\n\n### Marks\n\nAlign them.\n",
			"docs/guides/tools/gauge.md": "# Cobalt gauge\n",
		}},
	}
}

type browser struct {
	t       *testing.T
	handler *Handler
	cookie  *http.Cookie
	header  http.Header
	remote  string // peer address, when the default of httptest will not do
}

func newHandler(t *testing.T, o Options) *Handler {
	t.Helper()
	if o.Source == nil {
		o.Source = handbook()
	}
	if o.APIKey == "" && !o.Open {
		o.APIKey = testKey
	}
	if o.SessionKey == "" {
		o.SessionKey = testSecret
	}
	h, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func visit(t *testing.T, o Options) *browser {
	t.Helper()
	return &browser{t: t, handler: newHandler(t, o), header: http.Header{}}
}

func (b *browser) do(method, target string, form url.Values, headers ...string) *httptest.ResponseRecorder {
	b.t.Helper()
	var body *strings.Reader = strings.NewReader(form.Encode())
	r := httptest.NewRequest(method, target, body)
	r.Host = "127.0.0.1:8000"
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	maps.Copy(r.Header, b.header.Clone())
	if b.remote != "" {
		r.RemoteAddr = b.remote
	}
	for i := 0; i+1 < len(headers); i += 2 {
		if headers[i] == "Host" {
			r.Host = headers[i+1]
		} else {
			r.Header.Set(headers[i], headers[i+1])
		}
	}
	if b.cookie != nil {
		r.AddCookie(b.cookie)
	}
	w := httptest.NewRecorder()
	b.handler.ServeHTTP(w, r)
	return w
}

func (b *browser) get(target string, headers ...string) *httptest.ResponseRecorder {
	b.t.Helper()
	return b.do(http.MethodGet, target, nil, headers...)
}

func (b *browser) signIn() *browser {
	b.t.Helper()
	w := b.do(http.MethodPost, "/ui/login", url.Values{"key": {testKey}})
	cookies := w.Result().Cookies()
	if w.Code != http.StatusSeeOther || len(cookies) != 1 {
		b.t.Fatalf("sign-in: %d %v", w.Code, cookies)
	}
	b.cookie = &http.Cookie{Name: cookies[0].Name, Value: cookies[0].Value}
	return b
}

// page follows the redirects of the interface to a rendered page.
func (b *browser) page(target string, headers ...string) (int, string, string) {
	b.t.Helper()
	for range 5 {
		w := b.get(target, headers...)
		if w.Code != http.StatusSeeOther {
			return w.Code, w.Body.String(), target
		}
		target = w.Header().Get("Location")
	}
	b.t.Fatalf("redirect loop at %s", target)
	return 0, "", ""
}

func contains(t *testing.T, body string, wanted ...string) {
	t.Helper()
	for _, s := range wanted {
		if !strings.Contains(body, s) {
			t.Errorf("missing %q in:\n%s", s, body)
		}
	}
}

func lacks(t *testing.T, body string, unwanted ...string) {
	t.Helper()
	for _, s := range unwanted {
		if strings.Contains(body, s) {
			t.Errorf("unexpected %q in:\n%s", s, body)
		}
	}
}

func TestNothingWithoutSession(t *testing.T) {
	b := visit(t, Options{})
	// Titles and text; a redirect may repeat the requested address.
	secret := []string{"Workshop", "Assembly", "bracket", "Cobalt", "Pack each", "<nav"}
	for target, next := range map[string]string{
		"/ui/":                              "/ui/",
		"/ui/r/handbook/":                   "/ui/r/handbook/",
		"/ui/r/handbook/index.md":           "/ui/r/handbook/index.md",
		"/ui/r/handbook/guides/":            "/ui/r/handbook/guides/",
		"/ui/r/handbook/missing.md?a=1&b=2": "/ui/r/handbook/missing.md?a=1&b=2",
		"/ui/r/unknown/x.md":                "/ui/r/unknown/x.md",
		"/ui/nothing":                       "/ui/nothing",
	} {
		w := b.get(target)
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/ui/login?next="+url.QueryEscape(next) {
			t.Errorf("%s: %d %q", target, w.Code, w.Header().Get("Location"))
		}
		lacks(t, w.Body.String(), secret...)
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: cacheable", target)
		}
	}
	for _, target := range []string{"/ui/tree/handbook/guides", "/ui/tree/handbook/", "/ui/tree/unknown/x"} {
		w := b.get(target)
		if w.Code != http.StatusUnauthorized || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d", target, w.Code)
		}
		lacks(t, w.Body.String(), secret...)
	}
	login := b.get("/ui/login")
	lacks(t, login.Body.String(), secret...)
	// Neither a forged cookie nor a key in a header opens the pages.
	b.cookie = &http.Cookie{Name: cookieName, Value: "forged"}
	if w := b.get("/ui/r/handbook/index.md", "X-Api-Key", testKey); w.Code != http.StatusSeeOther {
		t.Errorf("forged cookie: %d", w.Code)
	}
}

func TestSecurityHeaders(t *testing.T) {
	b := visit(t, Options{}).signIn()
	for _, target := range []string{"/ui/r/handbook/index.md", "/ui/tree/handbook/guides", "/ui/login", "/ui/r/handbook/nope", "/ui/static/ui.css", "/ui/static/ui.js"} {
		h := b.get(target).Header()
		csp := h.Get("Content-Security-Policy")
		for _, directive := range []string{"default-src 'none'", "script-src 'self';", "style-src 'self';", "frame-ancestors 'none'", "base-uri 'none'", "form-action 'self'"} {
			if !strings.Contains(csp, directive) {
				t.Errorf("%s: policy without %q", target, directive)
			}
		}
		if strings.Contains(csp, "unsafe") || strings.Contains(csp, "http") || strings.Contains(csp, "*") {
			t.Errorf("%s: open policy %q", target, csp)
		}
		if h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: sniffing", target)
		}
		static := strings.HasPrefix(target, "/ui/static/")
		if cache := h.Get("Cache-Control"); static && cache != "no-cache" || !static && cache != "no-store" {
			t.Errorf("%s: Cache-Control %q", target, cache)
		}
	}
	// The pages have no inline script, style or handler for the policy to block.
	body := b.get("/ui/r/handbook/index.md").Body.String()
	lacks(t, strings.ReplaceAll(body, githubURL, ""), "<style", "style=", "onclick", "<script>", "//cdn", "https://")
	// Assets are public and revalidated.
	b.cookie = nil
	first := b.get("/ui/static/ui.js")
	if first.Code != http.StatusOK || !strings.HasPrefix(first.Header().Get("Content-Type"), "text/javascript") {
		t.Fatalf("script: %d %q", first.Code, first.Header().Get("Content-Type"))
	}
	if again := b.get("/ui/static/ui.js", "If-None-Match", first.Header().Get("ETag")); again.Code != http.StatusNotModified {
		t.Errorf("revalidation: %d", again.Code)
	}
}

func TestPageTreeAndOutline(t *testing.T) {
	b := visit(t, Options{}).signIn()
	code, body, at := b.page("/ui/")
	if code != 200 || at != "/ui/r/handbook/index.md" {
		t.Fatalf("start: %d %s", code, at)
	}
	contains(t, body,
		`<title>Workshop handbook · VedaSila</title>`,
		`<a href="/ui/r/handbook/index.md" aria-current="page">Workshop handbook</a>`,
		// A page without a heading is named after its file.
		`<a href="/ui/r/handbook/packing.md">packing</a>`,
		// A folder is closed and loaded when opened.
		`<details data-fragment="/ui/tree/handbook/guides"><summary>`+chevron+`guides</summary><div></div></details>`,
		`href="/ui/r/handbook/guides/assembly.md#inspection"`,
	)
	lacks(t, body, "Assembly guide", "Cobalt gauge", `class="repos"`)

	fragment := b.get("/ui/tree/handbook/guides")
	if fragment.Code != 200 {
		t.Fatalf("fragment: %d", fragment.Code)
	}
	contains(t, fragment.Body.String(), `<a href="/ui/r/handbook/guides/assembly.md">Assembly guide</a>`,
		`data-fragment="/ui/tree/handbook/guides/tools"`)
	lacks(t, fragment.Body.String(), "Cobalt gauge", "<html", "Workshop")

	// The folders of the shown page come opened, with a permanent address.
	code, body, _ = b.page("/ui/r/handbook/guides/assembly.md")
	contains(t, body,
		`<details data-fragment="/ui/tree/handbook/guides" open>`,
		`<a href="/ui/r/handbook/guides/assembly.md" aria-current="page">Assembly guide</a>`,
		`<li><a href="/ui/r/handbook/">handbook</a></li><li><a href="/ui/r/handbook/guides/">guides</a></li><li><a href="/ui/r/handbook/guides/assembly.md">Assembly guide</a></li>`,
		`<h2 id="inspection">Inspection<a class="headerlink" href="#inspection" aria-label="Link to this section">¶</a></h2>`,
		`<li class="level-2"><a href="#inspection">Inspection</a></li><li class="level-3"><a href="#marks">Marks</a></li>`,
		"On this page",
	)
	if code != 200 || strings.Count(body, `class="level-2"`) != 2 {
		t.Errorf("outline beside and above the text: %d", code)
	}

	// A folder with no page of its own lists what it holds.
	code, body, at = b.page("/ui/r/handbook/guides")
	if code != 200 || at != "/ui/r/handbook/guides/" {
		t.Fatalf("folder: %d %s", code, at)
	}
	contains(t, body, `<ul class="listing"><li><a href="/ui/r/handbook/guides/assembly.md">Assembly guide</a></li><li><a href="/ui/r/handbook/guides/tools/">tools/</a></li></ul>`)
	if code, _, at := b.page("/ui/r/handbook"); code != 200 || at != "/ui/r/handbook/index.md" {
		t.Errorf("repository address: %d %s", code, at)
	}
}

func TestNumberedFolderMenu(t *testing.T) {
	source := handbook()
	for _, name := range []string{"01 Architecture", "02 Conflicts", "03 Conflicts", "24-7-support", "001 Lab"} {
		source.files["handbook"]["docs/"+name+"/index.md"] = "# Overview\n"
	}
	source.files["handbook"]["docs/01 Architecture/01 Subsystems/intro.md"] = "# Intro\n"
	b := visit(t, Options{Source: source}).signIn()
	_, body, _ := b.page("/ui/")
	for _, label := range []string{"Architecture", "02 Conflicts", "03 Conflicts", "24-7-support", "001 Lab"} {
		contains(t, body, "<summary>"+chevron+label+"</summary>")
	}
	lacks(t, body, "<summary>"+chevron+"01 Architecture</summary>")
	contains(t, body, `data-fragment="/ui/tree/handbook/01%20Architecture"`)

	fragment := b.get("/ui/tree/handbook/01%20Architecture")
	if fragment.Code != http.StatusOK {
		t.Fatalf("fragment: %d", fragment.Code)
	}
	contains(t, fragment.Body.String(), "<summary>"+chevron+"Subsystems</summary>",
		`href="/ui/r/handbook/01%20Architecture/index.md"`)
}

func TestStartPage(t *testing.T) {
	for _, tc := range []struct {
		files map[string]string
		want  string
	}{
		{map[string]string{"a.md": "", "README.md": "", "index.md": ""}, "index.md"},
		{map[string]string{"a.md": "", "README.md": ""}, "README.md"},
		{map[string]string{"b.md": "", "a.md": "", "z/index.md": ""}, "a.md"},
		{map[string]string{"z/b.md": "", "c/d/e.md": ""}, "c/d/e.md"},
	} {
		source := &fakeSource{repos: []indexer.RepoConfig{{Name: "r"}}, files: map[string]map[string]string{"r": tc.files}}
		b := visit(t, Options{Source: source}).signIn()
		if code, _, at := b.page("/ui/"); code != 200 || at != "/ui/r/r/"+tc.want {
			t.Errorf("%v: %d %s", tc.files, code, at)
		}
	}
}

func TestRepositoryLinks(t *testing.T) {
	source := handbook()
	source.repos = append(source.repos, indexer.RepoConfig{Name: "field notes"}, indexer.RepoConfig{Name: "a/b"})
	source.files["field notes"] = map[string]string{"résumé #1?.md": "# Note\n"}
	source.files["a/b"] = map[string]string{"x.md": "# X\n"}
	b := visit(t, Options{Source: source}).signIn()
	code, body, at := b.page("/ui/")
	if code != 200 || at != "/ui/r/handbook/index.md" {
		t.Fatalf("first configured repository: %d %s", code, at)
	}
	contains(t, body, `<a href="/ui/r/handbook/" aria-current="true">handbook</a>`, `<a href="/ui/r/field%20notes/">field notes</a>`, `<a href="/ui/r/a%2Fb/">a/b</a>`)
	code, body, at = b.page("/ui/r/field%20notes/")
	if code != 200 || at != "/ui/r/field%20notes/r%C3%A9sum%C3%A9%20%231%3F.md" {
		t.Fatalf("escaped address: %d %s", code, at)
	}
	contains(t, body, "<h1 id=\"note\">")
	if code, _, at := b.page("/ui/r/a%2Fb/"); code != 200 || at != "/ui/r/a%2Fb/x.md" {
		t.Errorf("name with a slash: %d %s", code, at)
	}
}

func TestMissingPageKeepsNavigation(t *testing.T) {
	b := visit(t, Options{}).signIn()
	for _, target := range []string{
		"/ui/r/handbook/nope.md", "/ui/r/handbook/guides/nope/", "/ui/r/handbook/index.md/", "/ui/r/unknown/index.md",
		"/ui/nothing", "/ui/r/handbook/%2e%2e/index.md", "/ui/r/handbook/guides/%2e%2e/index.md", "/ui/r/handbook/docs/index.md",
	} {
		w := b.get(target)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s: %d %s", target, w.Code, w.Header().Get("Location"))
			continue
		}
		contains(t, w.Body.String(), "Page not found", `<a href="/ui/r/handbook/index.md">Workshop handbook</a>`)
		lacks(t, w.Body.String(), `type="search"`)
	}
	for _, target := range []string{"/ui/tree/handbook/nope", "/ui/tree/handbook/index.md", "/ui/tree/unknown/guides", "/ui/tree/handbook/%2e%2e"} {
		if w := b.get(target); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d", target, w.Code)
		}
	}
}

func TestSourceStates(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*fakeSource)
		code   int
		text   string
	}{
		{"first indexing", func(f *fakeSource) { f.pending = true }, 200, "Indexing is in progress"},
		{"empty", func(f *fakeSource) { f.files["handbook"] = nil }, 200, "The repository is empty"},
		{"nothing under the path", func(f *fakeSource) { f.files["handbook"] = map[string]string{"other/a.md": "secret"} }, 200, "The repository is empty"},
		{"unavailable", func(f *fakeSource) { f.listErr = errors.New("private remote detail") }, 503, "The repository is unavailable"},
		{"unreadable", func(f *fakeSource) { f.readErr = errors.New("private remote detail") }, 503, "The repository is unavailable"},
	} {
		source := handbook()
		tc.change(source)
		b := visit(t, Options{Source: source}).signIn()
		targets := []string{"/ui/", "/ui/r/handbook/index.md"}
		if tc.name == "unreadable" {
			targets = targets[1:]
		}
		for _, target := range targets {
			code, body, _ := b.page(target)
			if code != tc.code || !strings.Contains(body, tc.text) {
				t.Errorf("%s %s: %d\n%s", tc.name, target, code, body)
			}
			lacks(t, body, "private remote detail", "secret", `<a href="/ui/r/handbook/index.md">`)
		}
	}
}

func TestDocumentKinds(t *testing.T) {
	source := &fakeSource{repos: []indexer.RepoConfig{{Name: "r"}}, files: map[string]map[string]string{"r": {
		"index.md": "# Index\n",
		"a.yaml":   "key: <script>alert(1)</script>\n",
		"b.bin":    "\x00\x01\x02",
		"c.md":     "no heading\n",
	}}}
	b := visit(t, Options{Source: source}).signIn()
	_, body, _ := b.page("/ui/r/r/a.yaml")
	contains(t, body, "<h1>a.yaml</h1>", "<pre><code>key: &lt;script&gt;alert(1)&lt;/script&gt;")
	_, body, _ = b.page("/ui/r/r/b.bin")
	contains(t, body, "This file is not a text document.")
	_, body, _ = b.page("/ui/r/r/c.md")
	contains(t, body, "<h1>c</h1>", "<p>no heading</p>")

	source.truncated = true
	_, body, _ = b.page("/ui/r/r/c.md")
	contains(t, body, "shown only in part", "<p>no heading</p>")
}

func TestInterfaceLanguage(t *testing.T) {
	b := visit(t, Options{}).signIn()
	for header, lang := range map[string]string{
		"": "en", "en-GB,en;q=0.9": "en", "ru": "ru", "ru-RU,ru;q=0.9,en;q=0.8": "ru", "de-DE,de;q=0.9": "de",
		"de,ru;q=0.5": "de", "es-MX": "es", "fr-CA": "fr", "en;q=0.3,ru;q=0.7": "ru", "ru;q=0": "en", "*": "en", "ru;q=x": "en",
	} {
		if got := language(header); got != lang {
			t.Errorf("%q: %q", header, got)
		}
	}
	translated, err := loadDictionaries()
	if err != nil {
		t.Fatal(err)
	}
	ru := translated["ru"]
	w := b.get("/ui/r/handbook/guides/assembly.md", "Accept-Language", "ru")
	contains(t, w.Body.String(), `<html lang="ru">`, ru["on_this_page"], ru["sign_out"], ru["section_link"], "Check the bracket.")
	if w.Header().Get("Content-Language") != "ru" {
		t.Error("Content-Language")
	}
	b.cookie = nil
	contains(t, b.get("/ui/login", "Accept-Language", "ru").Body.String(), ru["login_submit"], ru["login_key"])

	dictionaries, err := loadDictionaries()
	if err != nil {
		t.Fatal(err)
	}
	for lang, d := range dictionaries {
		if !slices.Equal(slices.Sorted(maps.Keys(d)), slices.Sorted(maps.Keys(dictionaries[defaultLanguage]))) {
			t.Errorf("%s: keys differ from %s", lang, defaultLanguage)
		}
		for key, value := range d {
			if value == "" {
				t.Errorf("%s.%s is empty", lang, key)
			}
		}
	}
}

func TestSessionLifetime(t *testing.T) {
	now := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	b := visit(t, Options{now: clock}).signIn()
	read := func(o Options) int {
		t.Helper()
		o.now = clock
		return (&browser{t: t, handler: newHandler(t, o), cookie: b.cookie}).get("/ui/r/handbook/index.md").Code
	}
	if code := read(Options{}); code != 200 {
		t.Fatalf("the same keys in another process: %d", code)
	}
	if code := read(Options{APIKey: "another-reader-key-0123456789abcdef"}); code != 303 {
		t.Errorf("changed API key: %d", code)
	}
	if code := read(Options{SessionKey: "another-session-secret-0123456789abcdef"}); code != 303 {
		t.Errorf("changed encryption key: %d", code)
	}
	tampered := []byte(b.cookie.Value)
	tampered[len(tampered)/2] ^= 1
	if w := (&browser{t: t, handler: b.handler, cookie: &http.Cookie{Name: cookieName, Value: string(tampered)}}).get("/ui/"); w.Header().Get("Location") != "/ui/login?next=%2Fui%2F" {
		t.Errorf("tampered cookie: %d", w.Code)
	}

	now = now.Add(DefaultSessionTTL - time.Minute)
	if code := read(Options{}); code != 200 {
		t.Errorf("within the lifetime: %d", code)
	}
	if code := read(Options{SessionTTL: time.Hour}); code != 303 {
		t.Errorf("shortened lifetime: %d", code)
	}
	now = now.Add(2 * time.Minute)
	if code := read(Options{SessionTTL: 24 * time.Hour}); code != 303 {
		t.Errorf("a longer setting does not extend an issued cookie: %d", code)
	}
	w := b.get("/ui/r/handbook/guides/assembly.md")
	if w.Code != 303 || w.Header().Get("Location") != "/ui/login?next=%2Fui%2Fr%2Fhandbook%2Fguides%2Fassembly.md" {
		t.Fatalf("expired: %d %s", w.Code, w.Header().Get("Location"))
	}
	contains(t, b.get(w.Header().Get("Location")).Body.String(), "Your session has ended.")
	// Signing in again returns to the page.
	again := b.do(http.MethodPost, w.Header().Get("Location"), url.Values{"key": {testKey}})
	if again.Header().Get("Location") != "/ui/r/handbook/guides/assembly.md" {
		t.Errorf("return: %d %s", again.Code, again.Header().Get("Location"))
	}
}

// A generated key ends the sessions with the process.
func TestGeneratedSessionKey(t *testing.T) {
	build := func() *Handler {
		h, err := New(Options{Source: handbook(), APIKey: testKey})
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	first := build()
	b := (&browser{t: t, handler: first}).signIn()
	if w := b.get("/ui/r/handbook/index.md"); w.Code != 200 {
		t.Fatalf("own session: %d", w.Code)
	}
	if w := (&browser{t: t, handler: build(), cookie: b.cookie}).get("/ui/r/handbook/index.md"); w.Code != 303 {
		t.Errorf("another process: %d", w.Code)
	}
	if _, err := New(Options{Source: handbook(), APIKey: testKey, SessionKey: "short"}); err == nil {
		t.Error("a short key was accepted")
	}
}

func TestOpenInstallation(t *testing.T) {
	b := visit(t, Options{Open: true})
	code, body, _ := b.page("/ui/")
	if code != 200 {
		t.Fatalf("open: %d", code)
	}
	lacks(t, body, "/ui/logout", "API key")
	if w := b.get("/ui/tree/handbook/guides"); w.Code != 200 {
		t.Errorf("fragment: %d", w.Code)
	}
	if w := b.get("/ui/login?next=%2Fui%2Fr%2Fhandbook%2Findex.md"); w.Header().Get("Location") != "/ui/r/handbook/index.md" {
		t.Errorf("login: %d", w.Code)
	}
}

// Without an API key there is nothing to sign in with, and nothing is shown.
func TestNoSignInMethod(t *testing.T) {
	h, err := New(Options{Source: handbook()})
	if err != nil {
		t.Fatal(err)
	}
	b := &browser{t: t, handler: h}
	contains(t, b.get("/ui/login").Body.String(), "No sign-in method is configured")
	for _, key := range []string{"", "anything"} {
		if w := b.do(http.MethodPost, "/ui/login", url.Values{"key": {key}}); w.Code != 401 || len(w.Result().Cookies()) != 0 {
			t.Errorf("sign-in with %q: %d", key, w.Code)
		}
	}
}
