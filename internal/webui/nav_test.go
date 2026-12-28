package webui

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// readCounter counts what the menu reads from its source.
type readCounter struct {
	*fakeSource
	configs, heads int
	assetErr       error
}

func (c *readCounter) ReadAsset(ctx context.Context, repo, id string, size int64) ([]byte, error) {
	if c.assetErr != nil {
		return nil, c.assetErr
	}
	c.configs++
	return c.fakeSource.ReadAsset(ctx, repo, id, size)
}

func (c *readCounter) FileHeads(ctx context.Context, repo string, files []indexer.File, limit int) (map[string][]byte, error) {
	c.heads += len(files)
	return c.fakeSource.FileHeads(ctx, repo, files, limit)
}

const workshopNav = `site_name: Workshop
theme:
  name: material
  palette: !ENV [PALETTE, default]
plugins:
  - search
  - git-committers:
      enabled: !ENV [CI, false]
markdown_extensions:
  - pymdownx.emoji:
      emoji_index: !!python/name:material.extensions.emoji.twemoji
  - pymdownx.superfences:
      custom_fences:
        - name: mermaid
          format: !!python/name:pymdownx.superfences.fence_code_format
extra:
  shared: &shared [a, b]
  again: *shared
nav:
  - Start: index.md
  - Zulu section:
      - "Quality <b>& checks</b>": checks.md
      - guides/assembly.md
      - Deeper:
          - Gauge: ./guides//tools/gauge.md
  - Old things:
      - Retired: archive/old.md
  - Studies:
      - research/index.md
  - Project site: https://example.org/workshop?a=1&b=2
  - Plain: http://example.org/
  - https://example.org/bare
  - Script: "javascript:alert(1)"
  - Data: "data:text/html,x"
  - Local file: "file:///etc/passwd"
  - Mail: mailto:someone@example.org
  - Scheme relative: //example.org/x
  - No host: "https:/x"
  - Missing page: missing.md
  - Excluded page: private/secret.md
  - Climbing: ../outside.md
  - Climbing inside: guides/../packing.md
  - Absolute: /packing.md
  - Anchored: packing.md#top
  - Tagged: !ENV [PAGE, packing.md]
  - Number: 7
  - Nothing:
  - Empty section:
      - Gone: gone.md
`

// workshop is a source whose mkdocs.yml lies beside its folder of documents.
func workshop(config string) *fakeSource {
	return &fakeSource{
		repos: []indexer.RepoConfig{{Name: "handbook", Path: "docs",
			CorpusRoots: &store.CorpusRoots{Research: "docs/research/", Archive: "docs/archive/"}}},
		// BrowseFiles of a real source lists neither excluded files nor those
		// outside its path.
		files: map[string]map[string]string{"handbook": {
			"mkdocs.yml":                 config,
			"outside.md":                 "# Outside\n",
			"docs/index.md":              "# Workshop handbook\n",
			"docs/checks.md":             "# Checks\n",
			"docs/packing.md":            "# Packing\n",
			"docs/guides/assembly.md":    "# Assembly guide\n",
			"docs/guides/tools/gauge.md": "# Cobalt gauge\n",
			"docs/archive/old.md":        "# Old press\n",
			"docs/research/index.md":     "# Alloy study\n",
			"docs/research/notes.md":     "# Loose notes\n",
		}},
	}
}

// chevron is the arrow before the name of every folder of the tree.
const chevron = `<svg class="chevron" viewBox="0 0 16 16" aria-hidden="true"><path d="M6 4l4 4-4 4"/></svg>`

var (
	treeBlock = regexp.MustCompile(`(?s)<nav class="tree"[^>]*>(.*?)</nav>`)
	treeEntry = regexp.MustCompile(`(?s)<summary>` + regexp.QuoteMeta(chevron) + `(.*?)</summary>|<a [^>]*href="([^"]*)"[^>]*>(.*?)</a>`)
)

// menuLines lists the entries of the tree in their order: sections by their
// summary, pages and links by title and address.
func menuLines(body string) []string {
	if block := treeBlock.FindStringSubmatch(body); block != nil {
		body = block[1]
	}
	// The switcher of repositories and the sign-out are not entries.
	body = regexp.MustCompile(`(?s)<div class="drawer-only">.*?</div>`).ReplaceAllString(body, "")
	var out []string
	for _, m := range treeEntry.FindAllStringSubmatch(body, -1) {
		if m[2] == "" {
			out = append(out, "["+m[1]+"]")
		} else {
			out = append(out, m[3]+" "+strings.TrimPrefix(m[2], "/ui/r/handbook/"))
		}
	}
	return out
}

func wantLines(t *testing.T, body string, want ...string) {
	t.Helper()
	if got := menuLines(body); !slices.Equal(got, want) {
		t.Errorf("menu:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func fragments(body string) []string {
	var out []string
	for _, m := range regexp.MustCompile(`data-fragment="([^"]*)"`).FindAllStringSubmatch(body, -1) {
		out = append(out, strings.ReplaceAll(m[1], "&amp;", "&"))
	}
	return out
}

const (
	archived = ` <span class="corpus">Archive</span>`
	studied  = ` <span class="corpus">Research</span>`
)

func TestMenuFollowsTheNav(t *testing.T) {
	b := visit(t, Options{Source: workshop(workshopNav)}).signIn()
	code, body, _ := b.page("/ui/r/handbook/index.md")
	if code != http.StatusOK {
		t.Fatalf("page: %d %s", code, body)
	}
	// The order and the titles of the nav, what it does not name under Other.
	// Sections which hold nothing of the source are left out.
	wantLines(t, body,
		"Start index.md",
		"[Zulu section]",
		"[Old things"+archived+"]",
		"[Studies"+studied+"]",
		"Project site https://example.org/workshop?a=1&amp;b=2",
		"Plain http://example.org/",
		"https://example.org/bare https://example.org/bare",
		"[Other]",
	)
	contains(t, body, `<a class="external" href="https://example.org/bare" rel="noopener noreferrer">`)
	lacks(t, body, "javascript:", "data:text", "file:", "mailto:", "ZgotmplZ", "//example.org/x", "outside.md",
		"secret.md", "missing.md", "Empty section", "Tagged", "Climbing", "Absolute", "Anchored", "Nothing", "Number")

	// The sections and Other are loaded when they are opened.
	found := fragments(body)
	if len(found) != 4 {
		t.Fatalf("fragments: %v", found)
	}
	section := b.get(found[0]).Body.String()
	wantLines(t, section,
		"Quality &lt;b&gt;&amp; checks&lt;/b&gt; checks.md",
		"Assembly guide guides/assembly.md",
		"[Deeper]",
	)
	deeper := fragments(section)
	wantLines(t, b.get(deeper[0]).Body.String(), "Gauge guides/tools/gauge.md")
	wantLines(t, b.get(found[1]).Body.String(), "Retired"+archived+" archive/old.md")
	wantLines(t, b.get(found[2]).Body.String(), "Alloy study"+studied+" research/index.md")
	other := b.get(found[3]).Body.String()
	wantLines(t, other, "Packing packing.md", "[research"+studied+"]")
	folder := fragments(other)
	if len(folder) != 1 || !strings.HasPrefix(folder[0], "/ui/tree/handbook/research?other&nav=") {
		t.Fatalf("folder of Other: %v", folder)
	}
	// Only what the nav leaves out: not the index of the folder.
	wantLines(t, b.get(folder[0]).Body.String(), "Loose notes"+studied+" research/notes.md")
}

// The way to the shown page is open without a script.
func TestMenuOpensTheWayToThePage(t *testing.T) {
	b := visit(t, Options{Source: workshop(workshopNav)}).signIn()
	_, body, _ := b.page("/ui/r/handbook/guides/tools/gauge.md")
	contains(t, body, `<a href="/ui/r/handbook/guides/tools/gauge.md" aria-current="page">Gauge</a>`)
	wantLines(t, body,
		"Start index.md", "[Zulu section]",
		"Quality &lt;b&gt;&amp; checks&lt;/b&gt; checks.md", "Assembly guide guides/assembly.md", "[Deeper]",
		"Gauge guides/tools/gauge.md",
		"[Old things"+archived+"]", "[Studies"+studied+"]",
		"Project site https://example.org/workshop?a=1&amp;b=2", "Plain http://example.org/",
		"https://example.org/bare https://example.org/bare", "[Other]",
	)
	// A page which the nav leaves out opens Other and its folders.
	_, body, _ = b.page("/ui/r/handbook/research/notes.md")
	contains(t, body, `<a href="/ui/r/handbook/research/notes.md" aria-current="page">Loose notes`,
		`data-fragment="`+otherRoot(body)+`" open><summary>`+chevron+`Other</summary>`)
	// So does the listing of a folder which holds such a page.
	_, body, _ = b.page("/ui/r/handbook/research/index.md")
	lacks(t, body, `data-fragment="`+otherRoot(body)+`" open`)
}

// otherRoot is the address of the group of the other pages, as written.
func otherRoot(body string) string {
	return regexp.MustCompile(`/ui/tree/handbook/\?other[^"]*`).FindString(body)
}

func TestMenuFragmentsRefuseWhatTheyCannotName(t *testing.T) {
	source := workshop(workshopNav)
	b := visit(t, Options{Source: source}).signIn()
	_, body, _ := b.page("/ui/r/handbook/index.md")
	section := fragments(body)[0]
	id, _, _ := strings.Cut(strings.Split(section, "nav=")[1], "&")
	for target, code := range map[string]int{
		section: http.StatusOK,
		"/ui/tree/handbook/?nav=" + id + "&at=1.2":                                 http.StatusOK,
		"/ui/tree/handbook/?nav=" + id + "&at=0":                                   http.StatusNotFound, // a page
		"/ui/tree/handbook/?nav=" + id + "&at=99":                                  http.StatusNotFound,
		"/ui/tree/handbook/?nav=" + id + "&at=1.x":                                 http.StatusNotFound,
		"/ui/tree/handbook/?nav=" + id + "&at=":                                    http.StatusNotFound,
		"/ui/tree/handbook/?nav=" + id:                                             http.StatusNotFound,
		"/ui/tree/handbook/?nav=" + id + "&at=" + strings.Repeat("1.", 5000) + "1": http.StatusNotFound,
		"/ui/tree/handbook/?nav=0000&at=1":                                         http.StatusConflict,
		"/ui/tree/handbook/private?other":                                          http.StatusNotFound,
		"/ui/tree/handbook/guides?other":                                           http.StatusNotFound, // all of it is in the nav
	} {
		if w := b.get(target); w.Code != code {
			t.Errorf("%.80s: %d, want %d", target, w.Code, code)
		}
	}
	if w := visit(t, Options{Source: source}).get(section); w.Code != http.StatusUnauthorized {
		t.Errorf("without a session: %d", w.Code)
	}
	// The file changed after the page was made.
	source.files["handbook"]["mkdocs.yml"] = "nav:\n  - packing.md\n"
	if w := b.get(section); w.Code != http.StatusConflict {
		t.Errorf("changed nav: %d", w.Code)
	}
	delete(source.files["handbook"], "mkdocs.yml")
	for _, target := range []string{section, "/ui/tree/handbook/?other"} {
		if w := b.get(target); w.Code != http.StatusConflict {
			t.Errorf("removed nav, %s: %d", target, w.Code)
		}
	}
}

// Where MkDocs would find a page of the nav, the menu finds it.
func TestNavPathsAreRelativeToDocsDir(t *testing.T) {
	files := map[string]string{
		"index.md": "# Root\n", "content/a.md": "# A\n", "content/b.md": "# B\n",
		"site/pages/c.md": "# C\n", "site/pages/d.md": "# D\n",
	}
	for _, c := range []struct {
		name, path, config, at string
		want                   []string
	}{
		{"whole repository", "", "docs_dir: content\nnav: [{Bee: b.md}, {Aye: a.md}]\n", "mkdocs.yml",
			[]string{"Bee content/b.md", "Aye content/a.md", "[Other]"}},
		{"file above the path", "site/pages", "docs_dir: pages\nnav: [{Dee: d.md}]\n", "site/mkdocs.yml",
			[]string{"Dee d.md", "[Other]"}},
		{"file at the root", "site/pages", "docs_dir: site\nnav: [{Dee: pages/d.md}, {Root: ../index.md}]\n", "mkdocs.yml",
			[]string{"Dee d.md", "[Other]"}},
		{"path below docs_dir", "site/pages", "docs_dir: ./site/\nnav: [{Dee: pages/d.md}, {Cee: pages/c.md}]\n", "mkdocs.yml",
			[]string{"Dee d.md", "Cee c.md"}},
		{"docs_dir beside the file", "site/pages", "docs_dir: ../site/pages\nnav: [{Dee: d.md}]\n", "other/mkdocs.yml",
			[]string{"C c.md", "D d.md"}}, // not above the path
		{"default docs_dir", "", "nav: [{Aye: a.md}]\n", "mkdocs.yml",
			[]string{"[Other]"}}, // there is no docs folder
		{"docs_dir outside", "", "docs_dir: ../content\nnav: [{Aye: a.md}]\n", "mkdocs.yml",
			[]string{"[Other]"}},
	} {
		source := &fakeSource{repos: []indexer.RepoConfig{{Name: "handbook", Path: c.path}},
			files: map[string]map[string]string{"handbook": {c.at: c.config}}}
		for name, body := range files {
			source.files["handbook"][name] = body
		}
		_, body, _ := visit(t, Options{Source: source}).signIn().page("/ui/r/handbook/none.md")
		if got := menuLines(body); !slices.Equal(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// A repository opens on its index or README, else on the first page of the nav.
func TestStartPageFollowsTheNav(t *testing.T) {
	source := &fakeSource{repos: []indexer.RepoConfig{{Name: "handbook"}}, files: map[string]map[string]string{"handbook": {
		"mkdocs.yml": "nav:\n  - Site: https://example.org\n  - Part:\n      - z.md\n  - a.md\n",
		"docs/a.md":  "# A\n", "docs/z.md": "# Z\n",
	}}}
	b := visit(t, Options{Source: source}).signIn()
	if w := b.get("/ui/r/handbook/"); w.Header().Get("Location") != "/ui/r/handbook/docs/z.md" {
		t.Errorf("first page of the nav: %d %s", w.Code, w.Header().Get("Location"))
	}
	source.files["handbook"]["README.md"] = "# Read me\n"
	if w := b.get("/ui/r/handbook/"); w.Header().Get("Location") != "/ui/r/handbook/README.md" {
		t.Errorf("README: %d %s", w.Code, w.Header().Get("Location"))
	}
}

// A nav which cannot be used leaves the folders, and the pages work.
func TestUnusableNavLeavesTheFolders(t *testing.T) {
	folders := []string{"Workshop handbook index.md", "Checks checks.md", "Packing packing.md",
		"[archive" + archived + "]", "[guides]", "[research" + studied + "]"}
	named := "nav:\n  - Aye: index.md\n"
	for name, config := range map[string]string{
		"no nav":               "site_name: Workshop\n",
		"empty nav":            "nav:\n",
		"empty list":           "nav: []\n",
		"not YAML":             "nav: [\n  - index.md\n",
		"not a mapping":        "- index.md\n",
		"empty file":           "",
		"nav is a mapping":     "nav:\n  Start: index.md\n",
		"nav is text":          "nav: index.md\n",
		"tagged nav":           "nav: !ENV [NAV, x]\n",
		"nothing of a nav":     "nav:\n  - 7\n  - {}\n",
		"directive":            "%TAG !a! t:\n---\n" + named,
		"too large":            named + "# " + strings.Repeat("x", maxNavFile),
		"tagged docs_dir":      "docs_dir: !ENV [DOCS, docs]\n" + named,
		"docs_dir is root":     "docs_dir: .\n" + named,
		"docs_dir absolute":    "docs_dir: /docs\n" + named,
		"billion laughs":       laughs(),
		"alias of a section":   "x: &x [index.md]\nnav:\n  - Part: *x\n",
		"alias of an entry":    "x: &x index.md\nnav:\n  - *x\n",
		"alias of the nav":     "x: &x [index.md]\nnav: *x\n",
		"nav holds itself":     "nav: &n\n  - Start: index.md\n  - Again: *n\n",
		"unknown alias":        named + "  - *nowhere\n",
		"nested too deeply":    "nav:\n  - index.md\n" + nested(maxNavDepth+1),
		"nested without end":   "nav: " + strings.Repeat("[", 100_000),
		"too many entries":     "nav:\n" + strings.Repeat("- index.md\n", maxNavEntries+1),
		"too many of anything": "nav:\n  - index.md\n" + strings.Repeat("  - {}\n", maxNavEntries),
	} {
		b := visit(t, Options{Source: workshop(config)}).signIn()
		code, body, _ := b.page("/ui/r/handbook/index.md")
		if code != http.StatusOK {
			t.Errorf("%s: %d", name, code)
			continue
		}
		if got := menuLines(body); !slices.Equal(got, folders) {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// A nav without a page of the source keeps its links, and the documents are all
// under Other: the folders do not take its place.
func TestNavWithoutLocalPages(t *testing.T) {
	for name, c := range map[string]struct {
		config string
		links  []string
	}{
		"external links only": {"nav:\n  - Site: https://example.org\n  - More:\n      - Plain: http://example.org/\n",
			[]string{"Site https://example.org", "[More]"}},
		"missing pages only":  {"nav:\n  - Gone: gone.md\n  - Part:\n      - none.md\n", nil},
		"excluded pages only": {"nav:\n  - Secret: private/secret.md\n  - Above: ../outside.md\n", nil},
		"missing and a link":  {"nav:\n  - Gone: gone.md\n  - Site: https://example.org\n", []string{"Site https://example.org"}},
		"refused links only":  {"nav:\n  - Script: \"javascript:alert(1)\"\n", nil},
	} {
		source := &fakeSource{repos: []indexer.RepoConfig{{Name: "handbook", Path: "docs"}},
			files: map[string]map[string]string{"handbook": {
				"mkdocs.yml": c.config, "docs/guides/z.md": "# Zed\n", "docs/packing.md": "# Packing\n",
			}}}
		b := visit(t, Options{Source: source}).signIn()
		if w := b.get("/ui/r/handbook/"); w.Header().Get("Location") != "/ui/r/handbook/packing.md" {
			t.Errorf("%s: first page %d %q", name, w.Code, w.Header().Get("Location"))
		}
		_, body, _ := b.page("/ui/r/handbook/guides/z.md")
		want := append(slices.Clone(c.links), "[Other]", "Packing packing.md", "[guides]", "Zed guides/z.md")
		if got := menuLines(body); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}

// What the reader opens after its pages have gone loads the page again, as after
// a change of the menu, instead of showing an error.
func TestEmptiedGroupLoadsThePageAgain(t *testing.T) {
	const config = "nav:\n  - Start: index.md\n  - Part:\n      - checks.md\n"
	for name, c := range map[string]struct {
		change         func(files map[string]string)
		other, section int
	}{
		"nav names every document": {func(files map[string]string) {
			files["mkdocs.yml"] = config + "  - packing.md\n  - guides/a.md\n"
		}, http.StatusConflict, http.StatusConflict},
		"nav names all of a folder": {func(files map[string]string) {
			files["mkdocs.yml"] = config + "  - guides/a.md\n"
		}, http.StatusConflict, http.StatusConflict},
		"other documents removed": {func(files map[string]string) {
			delete(files, "docs/packing.md")
			delete(files, "docs/guides/a.md")
		}, http.StatusConflict, http.StatusOK},
		"documents of a section removed": {func(files map[string]string) {
			delete(files, "docs/checks.md")
		}, http.StatusOK, http.StatusConflict},
	} {
		source := &fakeSource{repos: []indexer.RepoConfig{{Name: "handbook", Path: "docs"}},
			files: map[string]map[string]string{"handbook": {
				"mkdocs.yml": config, "docs/index.md": "# Start\n", "docs/checks.md": "# Checks\n",
				"docs/packing.md": "# Packing\n", "docs/guides/a.md": "# A\n",
			}}}
		b := visit(t, Options{Source: source}).signIn()
		_, body, _ := b.page("/ui/r/handbook/index.md")
		made := fragments(body) // the section and Other
		folder := fragments(b.get(made[1]).Body.String())
		if len(made) != 2 || len(folder) != 1 {
			t.Fatalf("fragments: %v %v", made, folder)
		}
		c.change(source.files["handbook"])
		for target, code := range map[string]int{made[0]: c.section, made[1]: c.other, folder[0]: c.other} {
			if w := b.get(target); w.Code != code {
				t.Errorf("%s: %s: %d, want %d", name, target, w.Code, code)
			}
		}
	}
}

// amplified is YAML in which every node holds its own copy of the prefix of a
// %TAG directive: here some 100 MiB, and gigabytes within the size of a file.
func amplified(rest string) string {
	return "%TAG !a! " + strings.Repeat("t", 16<<10) + "\n--- \n" + rest + "x:\n" + strings.Repeat("- !a!b\n", 2000)
}

func utf16LE(s string) string {
	out := []byte{0xff, 0xfe}
	for _, u := range utf16.Encode([]rune(s)) {
		out = append(out, byte(u), byte(u>>8))
	}
	return string(out)
}

// A directive is refused before it can take memory, in every encoding and with
// every line break of the parser.
func TestNavDirectiveTakesNoMemory(t *testing.T) {
	config := amplified("nav: [index.md]\n")
	cases := map[string]string{"UTF-16": utf16LE(config), "byte order mark": "\ufeff" + config}
	for name, lineBreak := range map[string]string{"LF": "\n", "CR": "\r", "NEL": "\u0085", "LS": "\u2028", "PS": "\u2029"} {
		cases[name] = strings.ReplaceAll(config, "\n", lineBreak)
	}
	for name, content := range cases {
		var nav *navigation
		var err error
		used := allocated(func() { nav, err = parseNav([]byte(content)) })
		if nav != nil || err == nil || used > 8<<20 {
			t.Errorf("%s: navigation %v, error %v, %d KiB allocated", name, nav != nil, err, used>>10)
		}
	}
}

// Front matter is YAML of a writer too.
func TestFrontMatterDirectiveTakesNoMemory(t *testing.T) {
	block := amplified("")
	for name, content := range map[string]string{
		"document start": block,
		"CR":             strings.ReplaceAll(block, "\n", "\r"),
		"NEL":            strings.ReplaceAll(block, "\n", "\u0085"),
	} {
		source := []byte("---\n" + content + "\n---\n\n# Title\n")
		var lines int
		if used := allocated(func() { _, lines = stripFrontMatter(source) }); lines != 0 || used > 8<<20 {
			t.Errorf("%s: %d lines taken, %d KiB allocated", name, lines, used>>10)
		}
	}
	var metadata bool
	source := []byte(utf16LE(block))
	if used := allocated(func() { metadata = isMetadata(source) }); metadata || used > 8<<20 {
		t.Errorf("UTF-16: %v, %d KiB allocated", metadata, used>>10)
	}
}

// nested is a section within sections, depth lists deep counting the nav.
func nested(depth int) string {
	var b strings.Builder
	for i := 1; i < depth; i++ {
		b.WriteString(strings.Repeat("  ", i) + "- Level " + strconv.Itoa(i) + ":\n")
	}
	b.WriteString(strings.Repeat("  ", depth) + "- index.md\n")
	return b.String()
}

// laughs would be a billion entries if its aliases were expanded.
func laughs() string {
	var b strings.Builder
	b.WriteString("l0: &l0 [index.md, index.md, index.md, index.md, index.md, index.md, index.md, index.md, index.md, index.md]\n")
	for i := 1; i < 9; i++ {
		alias := "*l" + strconv.Itoa(i-1)
		b.WriteString("l" + strconv.Itoa(i) + ": &l" + strconv.Itoa(i) + " [" + strings.Repeat(alias+", ", 9) + alias + "]\n")
	}
	b.WriteString("nav: *l8\n")
	return b.String()
}

func TestNavBounds(t *testing.T) {
	for name, config := range map[string]string{
		"deepest": "nav:\n" + nested(maxNavDepth),
		"longest": "nav:\n" + strings.Repeat("- index.md\n", maxNavEntries),
	} {
		if nav, err := parseNav([]byte(config)); nav == nil || err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A title is cut like every other name.
	nav, err := parseNav([]byte("nav:\n  - " + strings.Repeat("a", 500) + ": index.md\n"))
	if err != nil || len([]rune(nav.items[0].title)) != maxTitleRunes+1 {
		t.Errorf("long title: %v", err)
	}
	// Files of the largest size which are costly to read.
	fill := func(prefix, unit string) []byte {
		return []byte(prefix + strings.Repeat(unit, (maxNavFile-len(prefix))/len(unit)))
	}
	// The largest peak measured is some 50 MiB, so none of them multiplies the
	// size of its file as a %TAG directive did.
	for name, config := range map[string][]byte{
		"short items":    fill("nav: [", "a,"),
		"open lists":     fill("nav: ", "["),
		"nulls":          fill("x:\n", "-\n"),
		"anchors":        fill("x: [", "&a a,"),
		"aliases":        fill("x: [&a a,", "*a,"),
		"long anchor":    fill("x: [&"+strings.Repeat("a", 100_000)+" a,", "*a,"),
		"merge keys":     fill("a: &a {k: v}\nx:\n", "- <<: *a\n"),
		"long tag":       fill("x: !", "t"),
		"verbatim tags":  fill("x: [", "!<"+strings.Repeat("t", 1000)+"> a,"),
		"core tags":      fill("x: [", "!!b a,"),
		"keys":           fill("", "a: 1\n"),
		"long keys":      fill("", strings.Repeat("k", 1000)+": 1\n"),
		"question keys":  fill("", "? a\n"),
		"comments":       fill("a:\n", "- b # c\n# d\n\n"),
		"item comments":  fill("a:\n", "- # c\n"),
		"key comments":   fill("", "? # c\n# d\n: # e\n"),
		"directives":     fill("", "%TAG !a! t:\n"),
		"nested to most": fill("x: "+strings.Repeat("[", 9998), "a,"),
	} {
		within(t, name, func() {
			if used := allocated(func() { _, _ = parseNav(config) }); used > 96<<20 {
				t.Errorf("%s: %d MiB allocated", name, used>>20)
			}
		})
	}
}

// The file is parsed once for each content, and a menu reads no document.
func TestNavIsParsedOnceForEachContent(t *testing.T) {
	for name, config := range map[string]string{"usable": workshopNav, "broken": "nav: [\n", "too large": strings.Repeat("#", maxNavFile+1)} {
		source := &readCounter{fakeSource: workshop(config)}
		b := visit(t, Options{Source: source}).signIn()
		b.page("/ui/r/handbook/index.md")
		reads, heads := source.configs, source.heads
		for range 3 {
			b.page("/ui/r/handbook/index.md")
		}
		if source.configs != reads || source.heads != heads {
			t.Errorf("%s: %d more reads of the file, %d of documents", name, source.configs-reads, source.heads-heads)
		}
		if want := map[string]int{"usable": 1, "broken": 1, "too large": 0}[name]; reads != want {
			t.Errorf("%s: %d reads of the file, want %d", name, reads, want)
		}
		// The titles of the nav need no document; only other pages are named by
		// theirs.
		if name == "usable" && heads != 0 {
			t.Errorf("%d documents read for a menu with titles", heads)
		}
		source.files["handbook"]["mkdocs.yml"] = "nav:\n  - Changed: packing.md\n"
		_, body, _ := b.page("/ui/r/handbook/index.md")
		contains(t, body, ">Changed</a>")
		if source.configs != reads+1 {
			t.Errorf("%s: changed file read %d times", name, source.configs-reads)
		}
	}
}

// A failed read is not kept as the answer for the file.
func TestNavReadFailureIsTriedAgain(t *testing.T) {
	source := &readCounter{fakeSource: workshop(workshopNav), assetErr: errors.New("synthetic")}
	b := visit(t, Options{Source: source}).signIn()
	_, body, _ := b.page("/ui/r/handbook/index.md")
	contains(t, body, "<summary>"+chevron+"guides</summary>")
	source.assetErr = nil
	_, body, _ = b.page("/ui/r/handbook/index.md")
	contains(t, body, "<summary>"+chevron+"Zulu section</summary>")
}

// Research and archive are marked by the rules of the search.
func TestCollectionsAreMarked(t *testing.T) {
	source := workshop("")
	delete(source.files["handbook"], "mkdocs.yml")
	source.files["handbook"]["docs/researching.md"] = "# Not a study\n"
	b := visit(t, Options{Source: source}).signIn()
	_, body, _ := b.page("/ui/r/handbook/archive/old.md")
	contains(t, body, `<p class="page-mark">`+strings.TrimSpace(archived)+`</p>`, `>Old press`+archived+`</a>`,
		`<summary>`+chevron+`research`+studied+`</summary>`)
	lacks(t, body, `Not a study <span`)
	_, body, _ = b.page("/ui/r/handbook/researching.md")
	lacks(t, body, `page-mark`)
	_, body, _ = b.page("/ui/r/handbook/archive/old.md", "Accept-Language", "ru")
	russian := b.handler.dictionaries["ru"]
	contains(t, body, `<span class="corpus">`+russian["corpus_archive"]+`</span>`,
		`<span class="corpus">`+russian["corpus_research"]+`</span>`)
	// The listing of a folder of a collection.
	source.files["handbook"]["docs/research/deep/one.md"] = "# One\n"
	_, body, _ = b.page("/ui/r/handbook/research/deep/")
	contains(t, body, `<p class="page-mark">`+strings.TrimSpace(studied)+`</p>`,
		`<li><a href="/ui/r/handbook/research/deep/one.md">One</a>`+studied+`</li>`)
	// Without corpus_roots nothing is marked.
	source.repos[0].CorpusRoots = nil
	_, body, _ = b.page("/ui/r/handbook/archive/old.md")
	lacks(t, body, `class="corpus"`, `page-mark`)
	// The group of the other pages has the language of the reader too.
	source = workshop(workshopNav)
	_, body, _ = visit(t, Options{Source: source}).signIn().page("/ui/r/handbook/index.md", "Accept-Language", "ru")
	contains(t, body, "<summary>"+chevron+russian["other"]+"</summary>")
}

// The arrow of a folder is decoration: the summary stays the native control, in
// opened, nested and loaded folders alike, and no other summary has one.
func TestTreeChevrons(t *testing.T) {
	b := visit(t, Options{}).signIn()
	_, page, _ := b.page("/ui/r/handbook/guides/assembly.md")
	contains(t, page,
		`<details data-fragment="/ui/tree/handbook/guides" open><summary>`+chevron+`guides</summary>`,
		`<details data-fragment="/ui/tree/handbook/guides/tools"><summary>`+chevron+`tools</summary>`)
	loaded := b.get("/ui/tree/handbook/guides").Body.String()
	contains(t, loaded, `<summary>`+chevron+`tools</summary>`)
	for _, body := range []string{page, loaded} {
		if arrows, folders := strings.Count(body, `class="chevron"`), len(fragments(body)); arrows != folders {
			t.Errorf("%d arrows for %d folders", arrows, folders)
		}
	}
}

func TestRepositorySwitcher(t *testing.T) {
	source := handbook()
	source.repos = append(source.repos, indexer.RepoConfig{Name: "manuals & more"})
	source.files["manuals & more"] = map[string]string{"a.md": "# A\n"}
	b := visit(t, Options{Source: source}).signIn()
	_, body, _ := b.page("/ui/r/handbook/index.md")
	// Once in the header and once in the menu of narrow screens.
	switcher := `<details class="repos"><summary><span class="label">Repository: </span><span class="name">handbook</span></summary>
<ul><li><a href="/ui/r/handbook/" aria-current="true">handbook</a></li><li><a href="/ui/r/manuals%20&amp;%20more/">manuals &amp; more</a></li></ul></details>`
	if n := strings.Count(body, switcher); n != 2 {
		t.Errorf("%d switchers in:\n%s", n, body)
	}
	contains(t, body, `<div class="drawer-only">`+switcher+`</div>`)
	// One repository needs none.
	_, body, _ = visit(t, Options{}).signIn().page("/ui/r/handbook/index.md")
	lacks(t, body, `class="repos"`)
}

func FuzzParseNav(f *testing.F) {
	for _, seed := range []string{workshopNav, laughs(), "nav: &n [*n]\n", "nav:\n  - ? [a]\n    : b\n", "nav: [{<<: {a: b}}]\n",
		"%TAG ! t:\n---\nnav: [!x a]\n", "docs_dir: [a]\nnav: [a]\n"} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, content []byte) {
		if len(content) > maxNavFile {
			return
		}
		nav, err := parseNav(content)
		if nav != nil && err != nil {
			t.Error("a navigation and an error")
		}
	})
}
