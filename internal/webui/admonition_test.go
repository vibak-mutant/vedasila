package webui

import (
	"errors"
	"regexp"
	"strings"
	"testing"
)

// Only a whole header line starts an admonition; anything else stays text.
func TestNotAnAdmonition(t *testing.T) {
	for _, source := range []string{
		"!!!", "???", "!!! \"Title only\"", "!!! note: text", "!!! note \"open", "!!! <b>", "!!!! note",
		"a !!! note", "!! note", "??? note text \"x\" y",
		"!!! " + strings.Repeat("a", maxAdmonitionTypes+1),
	} {
		got, _ := renderPage(t, source+"\n")
		if strings.Contains(got, "admonition") || !strings.HasPrefix(got, "<p>") {
			t.Errorf("%q: %q", source, got)
		}
	}
	// Four columns of indentation are code.
	got, _ := renderPage(t, "    !!! note\n")
	contains(t, got, "<pre><code>!!! note\n</code></pre>")
}

// The class of a block is one of the known ones, never a word of the document,
// so that no document takes a style of the interface.
func TestAdmonitionClassesAreKnown(t *testing.T) {
	got, _ := renderPage(t, "!!! drawer-only burger\n\n??? TOC\n\n!!! WARNING\n")
	contains(t, got, `<div class="admonition note">`, `>Drawer-only</p>`, `<details class="admonition note">`,
		`<div class="admonition warning">`, `>Warning</p>`)
	for _, class := range regexp.MustCompile(`class="admonition ([^"]*)"`).FindAllStringSubmatch(got, -1) {
		if _, known := admonitionKinds[class[1]]; !known {
			t.Errorf("class %q", class[1])
		}
	}
}

// Headings and links inside a block are those of the page.
func TestAdmonitionContentBelongsToThePage(t *testing.T) {
	got, rc := renderPage(t, "# Top\n\n??? note \"See [this](gauge.md)\"\n    ## Inside\n\n    text\n\n## After\n")
	contains(t, got, `<summary class="admonition-title">See <a href="/ui/r/r/guides/gauge.md">this</a></summary>`,
		`<h2 id="inside">`)
	if len(rc.headings) != 3 || rc.headings[1].Line != 3 || rc.headings[2].Line != 7 {
		t.Errorf("headings: %+v", rc.headings)
	}
}

// Admonitions are containers within the bounds of all others.
func TestAdmonitionsAreBounded(t *testing.T) {
	var nested strings.Builder
	for i := range maxBlockDepth + 1 {
		nested.WriteString(strings.Repeat("    ", i) + "!!! note\n")
	}
	m := newMarkdown()
	for name, source := range map[string]string{
		"nesting":   nested.String(),
		"many":      fill("", "!!! a\n"),
		"collapsed": fill("", "??? a\n"),
		"titles":    fill("", "!!! a \"*b* [c]\"\n"),
		"diagrams":  fill("", "```mermaid\n```\n"),
		"fences":    fill("", "```go\nx\n```\n"),
	} {
		within(t, name, func() {
			var err error
			if n := allocated(func() { _, err = m.render([]byte(source), &renderContext{}) }); n > 256<<20 {
				t.Errorf("%s: %d MiB allocated", name, n>>20)
			}
			if !errors.Is(err, errTooComplex) {
				t.Errorf("%s: %v", name, err)
			}
		})
	}
	within(t, "ordinary admonitions", func() {
		source := strings.Repeat("!!! note \"Title\"\n    Some *text*.\n\n??? tip\n    ```sh\n    ls\n    ```\n\n", 3000)
		out, err := m.render([]byte(source), &renderContext{})
		if err != nil || strings.Count(string(out), `class="admonition `) != 6000 {
			t.Errorf("ordinary: %v", err)
		}
	})
}

// Addresses of pictures count as they are written, with the directory of the
// document, not as the document writes them.
func TestPictureAddressesAreBounded(t *testing.T) {
	render := func(source string) ([]byte, error) {
		return newMarkdown().render([]byte(source), &renderContext{links: linker{
			dir: strings.Repeat("d/", 2000), image: func(rel string) string { return pictureURL("r", rel) },
			page: func(rel string, _ bool) string { return pageURL("r", rel) },
		}})
	}
	for name, unit := range map[string]string{"pictures": "![](a.png)\n", "links to pictures": "[a](a.png)\n"} {
		out, err := render(strings.Repeat(unit, 1000))
		if !errors.Is(err, errTooComplex) {
			t.Errorf("%s: %d bytes, %v", name, len(out), err)
		}
		if _, err := render(strings.Repeat(unit, 100)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Addresses of pages count with the directory of the document too, before the
// tree keeps them: the parse is refused, not only the HTML made of it.
func TestPageAddressesAreBounded(t *testing.T) {
	parse := func(dir, source string) error {
		_, _, err := newMarkdown().parse([]byte(source), &renderContext{links: linker{
			dir: dir, page: func(rel string, _ bool) string { return pageURL("r", rel) },
		}})
		return err
	}
	deep := strings.Repeat("d/", 2000)
	for name, unit := range map[string]string{
		"pages":      "[a](b.md)\n",
		"sections":   "[a](b.md#c)\n",
		"folders":    "[a](b/)\n",
		"references": "[a]\n",
	} {
		source := "[a]: b.md\n\n" + strings.Repeat(unit, 1000)
		within(t, name, func() {
			var err error
			if n := allocated(func() { err = parse(deep, source) }); n > 128<<20 {
				t.Errorf("%s: %d MiB allocated", name, n>>20)
			}
			if !errors.Is(err, errTooComplex) {
				t.Errorf("%s: %v", name, err)
			}
		})
		if err := parse(deep, "[a]: b.md\n\n"+strings.Repeat(unit, 100)); err != nil {
			t.Errorf("%s, few: %v", name, err)
		}
		if err := parse("docs/guides", "[a]: b.md\n\n"+strings.Repeat(unit, 3000)); err != nil {
			t.Errorf("%s, ordinary directory: %v", name, err)
		}
	}
}
