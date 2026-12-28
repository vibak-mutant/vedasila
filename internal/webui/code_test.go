package webui

import (
	"html"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The race detector slows the lexers several times over, so the tests of what
// is highlighted do without the bound on time.
func init() { highlightTime = time.Minute }

// Code which takes too long to highlight is shown plain.
func TestSlowHighlightingIsGivenUp(t *testing.T) {
	old := highlightTime
	defer func() { highlightTime = old }()
	highlightTime = -time.Second
	got, _ := renderPage(t, "```sh\necho a\n```\n")
	if got != "<pre><code class=\"language-sh\">echo a\n</code></pre>\n" {
		t.Errorf("%q", got)
	}
}

var markup = regexp.MustCompile(`<[^>]*>`)

// Highlighting adds elements and never changes the text of the code.
func TestHighlightingKeepsTheText(t *testing.T) {
	sample := "# c <b> & \"q\" 'r'\n\tkey: value\r\n$(x) ${y} `z` /* open\nSELECT 1; func f() { return \"\\\"\" }\n" +
		"<a href=\"x\">&amp;</a>\n+added\n-removed\nFROM a\nRUN echo é 界 \x00\n\nlast without a newline"
	for language := range highlightLanguages {
		code := []byte(sample)
		out, ok := (&highlighter{}).highlight(language, code)
		if !ok {
			// A lexer may lose the text of a sample; it is then shown plain.
			if language == "yaml" || language == "bash" || language == "go" {
				t.Errorf("%s: not highlighted", language)
			}
			continue
		}
		if got, want := html.UnescapeString(markup.ReplaceAllString(string(out), "")), strings.ReplaceAll(sample, "\r\n", "\n"); got != strings.ReplaceAll(want, "\x00", "\ufffd") && got != want {
			t.Errorf("%s:\n got %q\nwant %q", language, got, want)
		}
		if rest := regexp.MustCompile(`<span class="[a-z]{1,2}">|</span>`).ReplaceAllString(string(out), ""); strings.Contains(rest, "<") {
			t.Errorf("%s: other markup in %q", language, out)
		}
	}
}

// A block or a page past the bounds of highlighting is shown plain, and no
// document is refused for its code.
func TestHighlightingIsBounded(t *testing.T) {
	block := "```sh\n" + strings.Repeat("echo a\n", maxHighlightBlock/7) + "```\n\n"
	large := "```sh\n" + strings.Repeat("echo a\n", maxHighlightBlock/7+1) + "```\n\n"
	got, _ := renderPage(t, large+block)
	before, after, _ := strings.Cut(got, "</pre>")
	if strings.Contains(before, "<span") || !strings.Contains(after, "<span") {
		t.Error("a block past its bound is highlighted, or one within it is not")
	}
	got, _ = renderPage(t, strings.Repeat(block, maxHighlightPage/maxHighlightBlock+3))
	blocks := strings.Split(got, "</pre>")
	highlighted := 0
	for _, b := range blocks {
		if strings.Contains(b, "<span") {
			highlighted++
		}
	}
	if highlighted != maxHighlightPage/maxHighlightBlock {
		t.Errorf("%d highlighted blocks of %d", highlighted, len(blocks)-1)
	}
}

// The markup of highlighting does not count against the bound of a page: one
// which fits plain is shown plain.
func TestHighlightingDoesNotRefuseAPage(t *testing.T) {
	// Every quote of the prose is six bytes of the page.
	prose := strings.Repeat(strings.Repeat(`"`, 1023)+"\n\n", (maxPageBytes-64<<10)/(1023*6+8))
	code := strings.Repeat("```json\n"+strings.Repeat("[1,", maxHighlightBlock/3)+"\n```\n\n", 4)
	got, rc := renderPage(t, code+prose)
	if len(got) > maxPageBytes || len(rc.highlighted) != 4 {
		t.Fatalf("%d bytes, %d blocks", len(got), len(rc.highlighted))
	}
	if strings.Contains(got, "<span") {
		t.Error("the page holds highlighting although it did not fit with it")
	}
	got, _ = renderPage(t, code)
	if !strings.Contains(got, "<span") {
		t.Error("nothing was highlighted")
	}
}

func TestBracedFenceNamesItsLanguage(t *testing.T) {
	for info, want := range map[string]string{
		"{.yaml}": "yaml", "{ .yaml title=\"a\" }": "yaml", "{yaml}": "yaml", "yaml title=\"a\"": "yaml",
	} {
		got, _ := renderPage(t, "```"+info+"\na: 1\n```\n")
		contains(t, got, `<code class="language-`+want+`"><span class="nt">a</span>`)
	}
	got, _ := renderPage(t, "```{ .mermaid }\nflowchart LR\n```\n")
	contains(t, got, `<figure class="diagram">`)
}
