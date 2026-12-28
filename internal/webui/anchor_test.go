package webui

import (
	"net/http"
	"strings"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/indexer"
)

func TestAnchorMarkers(t *testing.T) {
	const old = `<div class="alias" id="old"></div>` + "\n"
	for _, tc := range []struct{ name, source, want string }{
		{"latin", "<div id=\"old-setup.v1_2\"></div>\n", `<div class="alias" id="old-setup.v1_2"></div>` + "\n"},
		{"other alphabet", "<div id=\"старый-раздел-1\"></div>\n", `<div class="alias" id="старый-раздел-1"></div>` + "\n"},
		{"line ending and spaces", "  <div id=\"old\"></div> \t\r\n\r\ntext\r\n", old + "<p>text</p>\n"},
		{"end of file", "<div id=\"old\"></div>", old},
		{"after a paragraph", "text\n<div id=\"old\"></div>\n", "<p>text</p>\n" + old},
		{"before a paragraph", "<div id=\"old\"></div>\ntext\n", old + "<p>text</p>\n"},
		{"repeated", "<div id=\"old\"></div>\n<div id=\"old\"></div>\n\n<div id=\"new\"></div>\n",
			old + `<div class="alias" id="new"></div>` + "\n"},
		{"in a list", "- <div id=\"old\"></div>\n", "<ul>\n<li>\n" + old + "</li>\n</ul>\n"},
		{"then raw HTML", "<div id=\"old\"></div>\n<script>alert(1)</script>\n", old + "<!-- raw HTML omitted -->\n"},
		{"code", "```\n<div id=\"old\"></div>\n```\n", "<pre><code>&lt;div id=&quot;old&quot;&gt;&lt;/div&gt;\n</code></pre>\n"},
		{"indented code", "    <div id=\"old\"></div>\n", "<pre><code>&lt;div id=&quot;old&quot;&gt;&lt;/div&gt;\n</code></pre>\n"},
	} {
		if got, _ := renderPage(t, tc.source); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
}

// Anything but an empty division with one plain identifier is raw HTML.
func TestOtherDivisionsAreRawHTML(t *testing.T) {
	for _, source := range []string{
		`<div id="x">text</div>`,
		`<div id="x"> </div>`,
		`<div id="x">`,
		`<div id=""></div>`,
		`<div id="a b"></div>`,
		`<div id="x" onclick="alert(1)"></div>`,
		`<div class="c" id="x"></div>`,
		`<div id="x"></div><script>alert(1)</script>`,
		`<div id="x"></div> text`,
		`<div id="x&quot;onclick=alert(1)"></div>`,
		`<div id="x<b>"></div>`,
		"<div id=\"x\xff\"></div>",
		`<div id="` + strings.Repeat("x", maxAliasBytes+1) + `"></div>`,
		`<span id="x"></span>`,
		"<div>\n<div id=\"x\"></div>\n</div>",
		"<!--\n<div id=\"x\"></div>\n-->",
	} {
		got, _ := renderPage(t, source+"\n")
		if strings.Contains(got, "id=") || strings.Contains(got, "<div") {
			t.Errorf("%q rendered %q", source, got)
		}
	}
}

func TestAnchorMarkersYieldToHeadings(t *testing.T) {
	marker := func(id string) string { return `<div id="` + id + "\"></div>\n\n" }
	for _, tc := range []struct {
		name, source   string
		want, unwanted []string
	}{
		{"identifier set by a heading", marker("own") + "## Title {#own}\n",
			[]string{`<h2 id="own">`}, []string{"<div"}},
		{"form of MkDocs", marker("umlaut") + "## Ümlaut\n",
			[]string{`<h2 id="ümlaut"><a class="alias" id="umlaut">`}, []string{"<div"}},
		{"form of Git hosts", marker("обзор") + "## Обзор\n",
			[]string{`<h2 id="обзор">`}, []string{"<div"}},
		// The collapsed form is a guess, the marker was written by hand.
		{"collapsed form", marker("б-в") + "## Б - В\n",
			[]string{`<div class="alias" id="б-в"></div>`, `<h2 id="б---в">`}, []string{`<a class="alias" id="б-в">`}},
	} {
		got, _ := renderPage(t, tc.source)
		t.Run(tc.name, func(t *testing.T) {
			contains(t, got, tc.want...)
			lacks(t, got, tc.unwanted...)
		})
	}
}

// A folder may be named like an attachment and linked without the final slash.
// It can come and go while the page which links to it stays the same.
func TestFoldersNamedLikeAttachments(t *testing.T) {
	source := &fakeSource{
		repos: []indexer.RepoConfig{{Name: "handbook", Path: "docs", Extensions: []string{".md"}}},
		files: map[string]map[string]string{"handbook": {
			"docs/index.md": "[Folder](bundle.zip) [Section](/bundle.zip#part) [Inner](guides/v1.json) " +
				"[Other](guides/bundle.zip) [Case](Bundle.zip)\n",
			"docs/guides/up.md": "[Up](../bundle.zip)\n",
		}},
	}
	files := source.files["handbook"]
	b := visit(t, Options{Source: source}).signIn()
	const index, up = "/ui/r/handbook/index.md", "/ui/r/handbook/guides/up.md"
	text := func() {
		t.Helper()
		_, body, _ := b.page(index)
		contains(t, body, `>Folder (bundle.zip)</span>`, `>Section (bundle.zip)</span>`, `>Inner (v1.json)</span>`)
		_, body, _ = b.page(up)
		contains(t, body, `>Up (bundle.zip)</span>`)
	}
	text()

	files["docs/bundle.zip/index.md"] = "# Bundle\n"
	files["docs/guides/v1.json/deep/page.md"] = "# Deep\n"
	_, body, _ := b.page(index)
	contains(t, body,
		`<a href="/ui/r/handbook/bundle.zip">Folder</a>`,
		`<a href="/ui/r/handbook/bundle.zip#part">Section</a>`,
		`<a href="/ui/r/handbook/guides/v1.json">Inner</a>`,
		`>Other (bundle.zip)</span>`, `>Case (Bundle.zip)</span>`)
	_, body, _ = b.page(up)
	contains(t, body, `<a href="/ui/r/handbook/bundle.zip">Up</a>`)
	if code, _, at := b.page("/ui/r/handbook/bundle.zip"); code != http.StatusOK || at != "/ui/r/handbook/bundle.zip/index.md" {
		t.Errorf("folder: %d %s", code, at)
	}

	delete(files, "docs/bundle.zip/index.md")
	delete(files, "docs/guides/v1.json/deep/page.md")
	text()
}

func TestSourceFolderNamedLikeAttachment(t *testing.T) {
	source := &fakeSource{
		repos: []indexer.RepoConfig{{Name: "handbook", Path: "docs/bundle.zip", Extensions: []string{".md"}}},
		files: map[string]map[string]string{"handbook": {
			"docs/bundle.zip/index.md": "[Root](/docs/bundle.zip) [Up](../bundle.zip) [File](/other.zip)\n",
		}},
	}
	_, body, _ := visit(t, Options{Source: source}).signIn().page("/ui/r/handbook/index.md")
	contains(t, body, `<a href="/ui/r/handbook/">Root</a>`, `<a href="/ui/r/handbook/">Up</a>`, `>File (other.zip)</span>`)
}

func TestAttachmentFoldersOfUncleanPath(t *testing.T) {
	// It has to end, whatever a source lists.
	if got := attachmentFolders([]document{{rel: "/a/b.md"}, {rel: "/c.md"}, {rel: "x.zip/d.md"}}); len(got.names) != 1 || !got.names["x.zip"] {
		t.Errorf("folders: %v", got.names)
	}
}

func TestUnservedAttachmentsAreText(t *testing.T) {
	source := &fakeSource{
		repos: []indexer.RepoConfig{
			{Name: "handbook", Path: "docs", Extensions: []string{".md"}},
			{Name: "all", Path: "docs"},
			{Name: "data", Path: "docs", Extensions: []string{".md", ".json"}},
		},
		files: map[string]map[string]string{},
	}
	for _, repo := range source.repos {
		source.files[repo.Name] = map[string]string{"docs/index.md": strings.Join([]string{
			"[Report](files/report.html#top)",
			"[Export](/files/a%20b.ZIP?x=1)",
			"[data.json](files/data.json)",
			"[Shared][s] [again][s]",
			"[Odd](%3Cb%3E.zip)",
			"[Folder](bundle.zip/)",
			"[Broken](missing.md)",
			"[Drawing](plan.drawio)",
			"[Away](https://example.org/a.zip)",
			"",
			"[s]: files/shared.zip",
		}, "\n\n")}
	}
	b := visit(t, Options{Source: source}).signIn()

	code, body, _ := b.page("/ui/r/handbook/index.md")
	if code != http.StatusOK {
		t.Fatal(code)
	}
	contains(t, body,
		`<span class="dead-link">Report (report.html)</span>`,
		`<span class="dead-link">Export (a b.ZIP)</span>`,
		`<span class="dead-link">data.json</span>`,
		`<span class="dead-link">Shared (shared.zip)</span> <span class="dead-link">again (shared.zip)</span>`,
		`<span class="dead-link">Odd (&lt;b&gt;.zip)</span>`,
		`<a href="/ui/r/handbook/bundle.zip/">Folder</a>`,
		`<a href="/ui/r/handbook/missing.md">Broken</a>`,
		`<a href="/ui/r/handbook/plan.drawio">Drawing</a>`,
		`<a href="https://example.org/a.zip"`,
	)
	// A source which serves such files keeps the links to them.
	_, body, _ = b.page("/ui/r/all/index.md")
	contains(t, body, `<a href="/ui/r/all/files/report.html#top">Report</a>`, `<a href="/ui/r/all/files/data.json">data.json</a>`)
	_, body, _ = b.page("/ui/r/data/index.md")
	contains(t, body, `<a href="/ui/r/data/files/data.json">data.json</a>`, `Report (report.html)</span>`)
}
