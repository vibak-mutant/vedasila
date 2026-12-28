package webui

import (
	"errors"
	"regexp"
	"strings"
	"testing"
)

// renderPage renders a document at docs/guides/assembly.md of a source rooted
// at docs.
func renderPage(t *testing.T, source string) (string, *renderContext) {
	t.Helper()
	rc := &renderContext{anchorLabel: "Link", links: linker{
		dir: "docs/guides", root: "docs",
		image: func(rel string) string { return pictureURL("r", rel) },
		page: func(rel string, folder bool) string {
			if folder && rel != "" {
				return pageURL("r", rel) + "/"
			}
			return pageURL("r", rel)
		},
	}}
	out, err := newMarkdown().render([]byte(source), rc)
	if err != nil {
		t.Fatal(err)
	}
	return string(out), rc
}

func TestRenderedConstructs(t *testing.T) {
	for _, tc := range []struct{ name, source, want string }{
		{"table", "| A | B |\n|:--|--:|\n| 1 | 2 |\n",
			"<div class=\"table-wrap\">\n<table>\n<thead>\n<tr>\n<th align=\"left\">A</th>\n<th align=\"right\">B</th>\n</tr>\n</thead>\n<tbody>\n<tr>\n<td align=\"left\">1</td>\n<td align=\"right\">2</td>\n</tr>\n</tbody>\n</table>\n</div>\n"},
		{"code block", "```sh\necho \"<b>\" && x\n```\n",
			"<pre><code class=\"language-sh\"><span class=\"nf\">echo</span> <span class=\"s\">&quot;&lt;b&gt;&quot;</span> <span class=\"o\">&amp;&amp;</span> x\n</code></pre>\n"},
		{"task list", "- [x] done\n", "<ul>\n<li><input checked=\"\" disabled=\"\" type=\"checkbox\"> done</li>\n</ul>\n"},
		{"unsupported construct stays text", "=== \"Tab\"\n", "<p>=== &quot;Tab&quot;</p>\n"},
		{"front matter", "---\ntitle: Hidden\ntags: [a]\n---\nBody\n", "<p>Body</p>\n"},
		{"empty front matter", "---\n\n---\nBody\n", "<p>Body</p>\n"},
		{"null front matter", "---\n~\n---\nBody\n", "<p>Body</p>\n"},
		{"a list is not front matter", "---\n- a\n---\n", "<hr>\n<ul>\n<li>a</li>\n</ul>\n<hr>\n"},
		{"rule is not front matter", "---\nNot: [metadata\n---\n", "<hr>\n<h2 id=\"not-metadata\">Not: [metadata<a class=\"headerlink\" href=\"#not-metadata\" aria-label=\"Link\">¶</a></h2>\n"},
	} {
		if got, _ := renderPage(t, tc.source); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
}

func TestRelativeLinks(t *testing.T) {
	for destination, want := range map[string]string{
		"gauge.md":                  "/ui/r/r/guides/gauge.md",
		"./gauge.md#marks":          "/ui/r/r/guides/gauge.md#marks",
		"../index.md":               "/ui/r/r/index.md",
		"../packing.md?plain=1":     "/ui/r/r/packing.md",
		"tools/":                    "/ui/r/r/guides/tools/",
		"..":                        "/ui/r/r/",
		"/packing.md":               "/ui/r/r/packing.md",
		"/docs/packing.md":          "/ui/r/r/packing.md",
		"a%20b.md":                  "/ui/r/r/guides/a%20b.md",
		"<a b.md>":                  "/ui/r/r/guides/a%20b.md",
		"%D1%8F.md":                 "/ui/r/r/guides/%D1%8F.md",
		"#inspection":               "#inspection",
		"#Überblick":                "#%C3%9Cberblick",
		"https://example.org/x?a=1": "https://example.org/x?a=1",
		"mailto:team@example.org":   "mailto:team@example.org",
		"//example.org/x":           "//example.org/x",
		// Outside the configured path or the repository there is no page.
		"../../README.md":             "",
		"../../../etc/passwd":         "",
		"%2e%2e/%2e%2e/%2e%2e/secret": "",
		"":                            "",
	} {
		got, _ := renderPage(t, "[text]("+destination+")\n")
		if want == "" {
			if got != "<p><span class=\"dead-link\">text</span></p>\n" {
				t.Errorf("%q: %q", destination, got)
			}
		} else if !strings.Contains(got, `<a href="`+want+`"`) {
			t.Errorf("%q: %q, want %q", destination, got, want)
		}
	}
}

func TestPicturesLoadNothingExternal(t *testing.T) {
	for source, want := range map[string]string{
		"![Bracket](img/bracket.png)":                 `<p><span class="no-image">Bracket</span></p>`,
		"![Badge](https://example.org/b.svg)":         `<p><a href="https://example.org/b.svg" rel="noopener noreferrer">Badge</a></p>`,
		"[![Badge](https://example.org/b.svg)](x.md)": `<p><a href="/ui/r/r/guides/x.md"><span class="no-image">Badge</span></a></p>`,
		"![x](data:image/svg+xml;base64,PHN2Zz4=)":    `<p><span class="no-image">x</span></p>`,
		"![x](javascript:alert(1))":                   `<p><span class="no-image">x</span></p>`,
		`!["><script>](data:text/html,<b>)`:           `<p><span class="no-image">&quot;&gt;</span></p>`,
		"![x](mailto:a@example.org \"t\")":            `<p><span class="no-image">x</span></p>`,
	} {
		rc := &renderContext{links: linker{dir: "guides", page: func(rel string, _ bool) string { return pageURL("r", rel) }}}
		out, err := newMarkdown().render([]byte(source), rc)
		if got := string(out); err != nil || strings.TrimSpace(got) != want {
			t.Errorf("%q:\n got %q, %v\nwant %q", source, out, err, want)
		}
	}
}

func TestContentCannotRunInTheBrowser(t *testing.T) {
	hostile := []string{
		"<script>alert(1)</script>",
		"text <img src=x onerror=alert(1)> text",
		"<svg><script>alert(1)</script></svg>",
		"<iframe src=//evil.example></iframe>",
		"<a href=\"javascript:alert(1)\">x</a>",
		"[x](javascript:alert(1))",
		"[x](JavaScript:alert(1))",
		"[x](javascript&#58;alert(1))",
		"[x](&#x6A;avascript:alert(1))",
		"[x](javascript\\:alert(1))",
		"[x](<java\tscript:alert(1)>)",
		"[x](<\x01javascript:alert(1)>)",
		"[x](< javascript:alert(1)>)",
		"[x](vbscript:msgbox)",
		"[x](data:text/html;base64,PHNjcmlwdD4=)",
		"[x](file:///etc/passwd)",
		"[x][ref]\n\n[ref]: javascript:alert(1)",
		"<javascript:alert(1)>",
		"<data:text/html,x>",
		"## Title {#\"><script>alert(1)</script>}",
		"## Title {onclick=alert(1)}",
		"## Title {: #a onclick=\"alert(1)\" }",
		"# <script>alert(1)</script>",
		"[x](https://example.org/\"onmouseover=\"alert(1))",
		"[x](y.md \"\\\"onmouseover=alert(1)\")",
		"```\"><script>\ncode\n```",
		"| <script>x</script> |\n|--|\n| <b onclick=x>y</b> |",
		"<!-- --><script>x</script>",
		"!!! note \"<script>alert(1)</script>\"\n    <img src=x onerror=alert(1)>",
		"??? note \"x\\\" open onclick=alert(1)\"",
		"!!! note \"[x](javascript:alert(1))\"\n    [y](javascript:alert(1))",
		"???+ \"\"><script>alert(1)</script>\"",
		"```mermaid\n</code></pre><script>alert(1)</script>\n```",
		"```mermaid\nclick A \"javascript:alert(1)\"\n```",
		"```sh\n</span></code></pre><script>alert(1)</script>\n```",
		"```html\n<script>alert(1)</script>\n```",
		"``` {.\"><script>}\nx\n```",
		"![x\"onerror=\"alert(1)](a.png)",
		"![x](a.png\"onerror=alert(1))",
		"![x](a.png#\"><script>alert(1)</script>)",
		"![x](\"><script>.drawio)",
		"![](<javascript:alert(1)//.png>)",
	}
	// Elements and attributes which would run, as markup rather than as text.
	active := regexp.MustCompile(`(?i)<(script|iframe|svg|object|embed|style)\b|<[^>"]*(?:"[^"]*"[^>"]*)*\son[a-z]+\s*=|(href|src)="\s*(javascript|vbscript|data|file):`)
	// The only pictures are those of the sources.
	foreign := regexp.MustCompile(`<img (?:[^s]|s[^r])|<img src="(?:[^/]|/[^u])`)
	for _, source := range hostile {
		got, _ := renderPage(t, source+"\n")
		if active.MatchString(got) || foreign.MatchString(got) {
			t.Errorf("%q rendered %q", source, got)
		}
		for _, href := range regexp.MustCompile(`href="([^"]*)"`).FindAllStringSubmatch(got, -1) {
			u, external, ok := reference([]byte(href[1]))
			if !ok || !external && !strings.HasPrefix(href[1], "/ui/") && !strings.HasPrefix(href[1], "#") {
				t.Errorf("%q left the address %q (%v)", source, href[1], u)
			}
		}
	}
}

func TestSectionAnchors(t *testing.T) {
	got, rc := renderPage(t, strings.Join([]string{
		"# Assembly *guide*",
		"## Step 1: `torque` & more",
		"## Step 1: `torque` & more",
		"## Überprüfung Größe — 2030",
		"## Audit {: #audit-state }",
		"## Named {#named .wide}",
		"## A - B",
		"## !!!",
		"Setext title\n------------",
		"## Café `{x}`",
	}, "\n\n"))
	var ids, texts []string
	for _, h := range rc.headings {
		ids, texts = append(ids, h.ID), append(texts, h.Text)
	}
	wantIDs := "assembly-guide|step-1-torque--more|step-1-torque--more-1|überprüfung-größe--2030|audit-state|named|a---b|section|setext-title|café-x"
	if strings.Join(ids, "|") != wantIDs {
		t.Errorf("ids:\n got %s\nwant %s", strings.Join(ids, "|"), wantIDs)
	}
	wantTexts := "Assembly guide|Step 1: torque & more|Step 1: torque & more|Überprüfung Größe — 2030|Audit|Named|A - B|!!!|Setext title|Café {x}"
	if strings.Join(texts, "|") != wantTexts {
		t.Errorf("texts:\n got %s\nwant %s", strings.Join(texts, "|"), wantTexts)
	}
	contains(t, got,
		`<h2 id="a---b"><a class="alias" id="a-b"></a>A - B`,
		`<h2 id="audit-state">Audit<a`,
		`href="#%C3%BCberpr%C3%BCfung-gr%C3%B6%C3%9Fe--2030"`,
	)
	lacks(t, got, "{: #", "{#named")
	if rc.headings[0].Line != 0 || rc.headings[1].Line != 2 {
		t.Errorf("lines: %d %d", rc.headings[0].Line, rc.headings[1].Line)
	}
}

// Each anchor which MkDocs gives leads to its own heading, whatever the other
// forms of the other headings look like. The wanted anchors are those of
// Python-Markdown 3.11 with its toc and attr_list extensions.
func TestMkDocsAnchorsLeadToTheirHeadings(t *testing.T) {
	section := regexp.MustCompile(`<h2 id="[^"]*">(?:<a class="alias" id="[^"]*"></a>)*`)
	identifier := regexp.MustCompile(`id="([^"]*)"`)
	for _, tc := range []struct {
		headings []string
		want     string // one anchor for each heading
	}{
		{[]string{"A - B", "A - B", "A B -1"}, "a-b a-b_1 a-b-1"},
		{[]string{"A B -1", "A - B", "A - B"}, "a-b-1 a-b a-b_1"},
		{[]string{"A B", "A B", "A B 1"}, "a-b a-b_1 a-b-1"},
		{[]string{"A", "A", "A_1"}, "a a_1 a_2"},
		{[]string{"A_1", "A", "A"}, "a_1 a a_2"},
		{[]string{"A_1", "A_1", "A_2"}, "a_1 a_2 a_3"},
		{[]string{"A_01", "A_01"}, "a_01 a_2"},
		{[]string{"A_7", "A_7", "A", "A"}, "a_7 a_8 a a_1"},
		{[]string{"Ümlaut", "Umlaut"}, "umlaut umlaut_1"},
		{[]string{"Обзор", "Обзор", "_1"}, "_1 _2 _3"},
		{[]string{"!!!", "???", "_1"}, "_1 _2 _3"},
		{[]string{"A & B", "A\u00a0B"}, "a-b a-b_1"},
		// An identifier set by a heading is taken before any is made.
		{[]string{"A B", "Other {#a-b}"}, "a-b_1 a-b"},
		{[]string{"A", "A", "X {#a_1}"}, "a a_2 a_1"},
		// Nor does a collapsed form take the anchor of another heading.
		{[]string{"X -", "X"}, "x- x"},
		// The description of a picture names no section.
		{[]string{"![alt](p.png) q", "[![alt](p.png)](u.md) r"}, "q r"},
	} {
		source := "## " + strings.Join(tc.headings, "\n\n## ") + "\n"
		got, _ := renderPage(t, source)
		sections := section.FindAllString(got, -1)
		if len(sections) != len(tc.headings) {
			t.Fatalf("%q: %s", tc.headings, got)
		}
		at := map[string]int{}
		for i, s := range sections {
			for _, m := range identifier.FindAllStringSubmatch(s, -1) {
				if j, ok := at[m[1]]; ok {
					t.Errorf("%q: anchor %q of headings %d and %d", tc.headings, m[1], j, i)
				}
				at[m[1]] = i
			}
		}
		for i, anchor := range strings.Fields(tc.want) {
			if j, ok := at[anchor]; !ok || j != i {
				t.Errorf("%q: anchor %q leads to heading %d (%t), want %d", tc.headings, anchor, j, ok, i)
			}
		}
	}
}

func TestHeadingLinesCountFrontMatter(t *testing.T) {
	_, rc := renderPage(t, "---\ntitle: x\n---\n\n# One\n\ntext\n\n## Two\n")
	if len(rc.headings) != 2 || rc.headings[0].Line != 4 || rc.headings[1].Line != 8 {
		t.Errorf("headings: %+v", rc.headings)
	}
}

func TestTitle(t *testing.T) {
	md := newMarkdown()
	for source, want := range map[string]string{
		"# Gauge\n":                        "Gauge",
		"## Sub\n\n# Later {#x}\n":         "Later",
		"```\n# comment\n```\n":            "",
		"---\ntitle: meta\n---\n# Body\n":  "Body",
		"Name\n====\n":                     "Name",
		"# [Linked](x.md) &amp; \\*text\n": "Linked & *text",
		"#\n":                              "",
	} {
		if got := md.title([]byte(source)); got != want {
			t.Errorf("%q: %q", source, got)
		}
	}
}

func FuzzRender(f *testing.F) {
	for _, seed := range []string{"# a {#b}\n", "[x](y)\n![z](w)", "|a|\n|-|\n|[b](c)|", "---\n---\n", "a\nb {: #c }\n---"} {
		f.Add(seed)
	}
	f.Add(strings.Repeat(">", 129)) // past a bound, which is no failure
	md := newMarkdown()
	f.Fuzz(func(t *testing.T, source string) {
		rc := &renderContext{anchorLabel: "l", links: linker{page: func(rel string, _ bool) string { return pageURL("r", rel) }}}
		out, err := md.render([]byte(source), rc)
		if errors.Is(err, errTooComplex) {
			return
		}
		if err != nil {
			t.Fatal("renderer failed")
		}
		if strings.Contains(strings.ToLower(string(out)), "<script") {
			t.Fatalf("script element from %q", source)
		}
	})
}
