package markdown

import (
	"errors"
	"strings"
	"testing"
)

func TestHiddenBlockBudget(t *testing.T) {
	for _, body := range []string{
		strings.Repeat("> ", 300) + "quoted",
		strings.Repeat("- ", 300) + "list",
		strings.Repeat("text\n\n", 66000),
		strings.Repeat("\n", maxBlockLines) + "text",
		"- item\n  ~~~\n" + strings.Repeat("  # example\n", maxHiddenHeadings+1) + "  ~~~",
	} {
		doc := "# A\n\n" + body + "\n\n- item\n  ~~~\n  # literal\n  ~~~"
		if _, err := ReplaceSectionBody(doc, "# A", "replace"); !errors.Is(err, errBlockLimit) {
			t.Errorf("excessive structure must refuse the edit, got %v", err)
		}
	}
}

func TestLargeStandaloneExample(t *testing.T) {
	const tail = "\n\n# End\ntail"
	doc := "# A\n\n~~~\n" + strings.Repeat("# code\n", maxBlockLines+1) + "~~~" + tail
	if got, err := ReplaceSectionBody(doc, "# A", "new"); err != nil || got != "# A\n\nnew"+tail {
		t.Fatalf("standalone example unexpectedly requires structural verification: %v", err)
	}
}

// Check both sides of the edit. A body accepted on input must not make
// the next replacement erase a heading that the TOC cannot address.
func assertProtectedListBody(t *testing.T, body string) {
	t.Helper()
	const tail = "\n\n# End\ntail"
	doc := "# A\n\n" + body + tail
	if _, err := ReplaceSectionBody("# A\nold"+tail, "# A", body); err == nil {
		t.Fatalf("accepted unsafe body %q", body)
	}
	if _, err := ReplaceSectionBody(doc, "# A", "new"); err == nil {
		t.Fatalf("replace_body removed heading in %q", body)
	}
	if _, err := ReplaceSection(doc, "# A", "# A\nnew"); err == nil {
		t.Fatalf("replace removed heading in %q", body)
	}
	if _, err := DeleteSection(doc, "# A"); err == nil {
		t.Fatalf("delete removed heading in %q", body)
	}
}

func TestListFenceExits(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"lazy reference", "- item\n #123\n  ~~~\n # Section\ntext\n~~~md\nexample\n~~~"},
		{"sibling heading", "- item\n  ~~~\n- ## Decisions\n  ~~~md\n  example\n  ~~~"},
		{"lazy hash text", "+ item\n #ref\n ##compact\n  ~~~\n # B\n~~~"},
		{"lazy continuation after reference", "1) item\n  #123\nlazy\n   ~~~\n * 2. ## B\n~~~"},
		{"quote ends list", "- item\n  ~~~\n> quote\n - 1) ## B\n~~~"},
		{"nested sibling", "- item\n  ~~~\n- item\n    - item\n      ## B\n~~~"},
		{"mixed prefixes", "- item\n  ~~~\n+ 20) * - ## B\n~~~"},
		{"relative closing indent", "- item\n  ~~~\n    ~~~\n  ## B\n  ~~~go\n  code\n  ~~~"},
		{"relative close with tab", "1) item\n   ~~~\n\t~~~~\n   - ## B\n   ~~~go\n   code\n   ~~~"},
		{"second list fork", "- one\n  ~~~\n- two\n  ~~~md\n  code\n + ## B\n~~~"},
		{"fence parity changes", "- one\n  ~~~\nplain\n~~~\ncode\n~~~\n # B\n~~~"},
		{"unrelated closed block before sibling", "- one\n  ~~~\nplain\n```\ncode\n```\n1. # B\n~~~"},
		{"relative opening and closing", "- one\n  ~~~~\n- two\n    ~~~\n  ~~~\n  ## B\n  ~~~text\n  example\n  ~~~~"},
		{"comment belongs to sibling", "- one\n  ~~~\n- two\n  <!--\n # B\n  -->\n~~~md\nexample\n~~~"},
		{"MkDocs list indent", "- one\n  ~~~\noutside\n\n    # comment\n\n~~~md\nexample\n~~~"},
		{"HTML boundary", "- one\n  ~~~\noutside\n  <!--\n   -->\n    ## B\n~~~~md\nexample\n~~~~"},
		{"nested list across closers", "- one\n  ~~~\n\t- two\n   ~~~\n\n        # B\n  ~~~~\n~~~~~text\nexample\n~~~~~"},
		{"longer nested closer", "- item\n\n    ~~~\n    ~~~~\n    ## B\n    ~~~"},
		{"shifted nested closer", "- item\n\n    ~~~\n     ~~~\n    ## B\n    ~~~"},
		{"HTML list continuation after void element", "- item\n  ~~~\noutside\n <div />\n    # B\nkeep\n\n~~~md\nexample\n~~~"},
		{"HTML list continuation after single line", "- item\n  ~~~\noutside\n <div>text</div>\n\t# B\nkeep\n\n~~~md\nexample\n~~~"},
		{"heading on CommonMark closure", "- item\n  ~~~\n\n<pre />\n# B </pre>\nkeep\n\n~~~md\nexample\n~~~"},
	} {
		t.Run(tc.name, func(t *testing.T) { assertProtectedListBody(t, tc.body) })
	}
}

func TestListFenceExitCombinations(t *testing.T) {
	for _, item := range []struct{ marker, indent string }{
		{"- ", "  "}, {"+ ", "  "}, {"* ", "  "}, {"1. ", "   "},
		{"9) ", "   "}, {" - ", "   "}, {"-  ", "   "},
	} {
		for _, lazy := range []string{"", " #123\n", " #ref\ncontinued\n", " ####### title\n"} {
			for _, prefix := range []string{"", " ", "- ", " + ", "2. ", "1) ", "- 1. ", "* - 3) "} {
				for _, fence := range []string{"~~~", "````"} {
					body := item.marker + "item\n" + lazy + item.indent + fence + "go\n" + item.indent + "code\n" +
						prefix + "##\tB\ntext\n" + fence + "md\nexample\n" + fence
					assertProtectedListBody(t, body)
				}
			}
		}
	}
}

func TestHTMLAfterListFence(t *testing.T) {
	for _, html := range []string{
		"<div>\ntext\n</div>",
		"<section>text</section>",
		"<details open>\n</details>  ",
		"<custom-box />",
		"  <hr>",
		"<script />",
		"<pre/>",
		"<textarea>\ntext\n</textarea  >",
		"<hr title=\"x>\n<!--\n\">",
		"<div markdown>", // MkDocs can parse Markdown even inside the tag.
	} {
		for _, prefix := range []string{"- item\n  ~~~\n\n", "1. item\n   ~~~\noutside\n\n", "- one\n  ~~~\n- two\n\n"} {
			assertProtectedListBody(t, prefix+html+"\n# B\nkeep\n\n~~~md\nexample\n~~~")
		}
	}
}

func TestLiteralInsideHTMLAttribute(t *testing.T) {
	for _, literal := range []struct{ open, close string }{
		{"<pre>", "</pre>"}, {"<!--", "-->"}, {"<style>", "</style>"},
	} {
		for _, gap := range []string{"\n", "\n\n"} {
			body := "- item\n  ~~~\n\n<hr title=\"x>" + gap + literal.open + "\n\">\n# B\n" + literal.close + "\n~~~"
			assertProtectedListBody(t, body)
		}
	}
}

func TestLiteralMarkersDoNotOutliveTheirContext(t *testing.T) {
	for _, outer := range []struct{ open, close string }{
		{"<!--", "-->"}, {"<!--", "--!>"}, {"<![CDATA[", "]]>"}, {"<![CDATA[", "] ] >"},
		{"<?xml", "?>"}, {"<pre>", "</pre >"}, {"<style>", "</STYLE\t>"},
		{"<script title=\"a>b\">", "</script>"}, {"<script>\n</i>", "</script>"},
		{"<script type=x/>", "</script>"}, {"<![CDATA[", "]]\u00a0>"},
		{"<iframe>", "</iframe>"},
	} {
		for _, inner := range []struct{ open, close string }{
			{"<pre>", "</pre>"}, {"<style>", "</style>"}, {"<script>", "</script>"},
			{"<!--", "-->"}, {"<?", "?>"}, {"<![CDATA[", "]]>"},
		} {
			body := "- item\n  ~~~\n\n<div></div>\n" + outer.open + "\n" + inner.open + "\n" + outer.close +
				"\n# B\nkeep\n\n    " + inner.close + "\n\n~~~md\nexample\n~~~"
			assertProtectedListBody(t, body)
		}
	}
}

func TestHTMLMarkersOutsideRootBlock(t *testing.T) {
	const prefix = "- item\n  ~~~\n\n<div></div>\n"
	for _, marker := range []string{
		"> ~~~xml\n> <![CDATA[\n> ~~~", "> <![CDATA[", "    <![CDATA[",
		"Some example: `<![CDATA[`", "- example\n\n      <![CDATA[", "- <![CDATA[",
		"~~~xml\n<![CDATA[\n~~~",
	} {
		for _, tag := range []string{"pre", "script", "style", "textarea"} {
			html := "<!--\n]]>\n<" + tag + ">\n-->\n# B\nkeep\n\n    </" + tag + ">\n\n~~~md\nexample\n~~~"
			assertProtectedListBody(t, marker+"\n\n"+prefix+html)
		}
	}
}

func TestOverlappingHTMLContexts(t *testing.T) {
	const prefix = "- item\n  ~~~\n\n<div></div>\n"
	const after = "\n# B\nkeep\n\n    </pre>\n\n~~~md\nexample\n~~~"
	for _, mixed := range []string{
		"> <![CDATA[\n<!--\n]]>\n<pre>\n-->",
		"- item\n  <?\n<!--\n>\n<pre>\n-->",
		"<div></div><![CDATA[\n<pre>\n]]>",
		"<div title=\"<hr title=\"\"></div>\n<!--\n\">\n<pre>\n-->",
	} {
		assertProtectedListBody(t, prefix+mixed+after)
	}
	// MkDocs may leave a comment in paragraph text inside an inline
	// element or when an earlier marker owns its closing delimiter.
	const comment = "<!--\nx < y\n# B\n-->"
	const end = "\n\n~~~md\nexample\n~~~"
	assertProtectedListBody(t, prefix+"<span>\n"+comment+"\n</span>"+end)
	assertProtectedListBody(t, prefix+"text <kbd>\n"+comment+"\n</kbd>"+end)
	assertProtectedListBody(t, prefix+"<hr>\n<!--\n<pre>\n-->"+after)
	assertProtectedListBody(t, "> <!--\n\n"+prefix+comment+end)
}

func TestClosedHTMLBeforeComment(t *testing.T) {
	const start = "- item\n\n    ~~~text\n    example\n    ~~~\n\n"
	const tail = "\n\n# End\ntail"
	const sibling = "# B\nkeep\n\n    </pre>" + tail
	for _, markup := range []string{
		"<hr>", "<hr class=\"one\">", "<br>", "<BR/>", "<img src=\"a.jpg\">", "<input type=text>", "<hr class=one/>",
		"<source src=\"test\">", "<wbr>", "<a href=\"https://example.org\">URL</a>", "<span>x</span>",
		"Press <kbd>Enter</kbd>.", "a <kbd>ok</kbd> and <kbd>test</kbd>", "a <strong title=\"a>b\">text</STRONG>.",
	} {
		body := start + markup + "\n\n<!--\nx < y\n# B\n-->"
		got, err := ReplaceSectionBody("# A\nold"+tail, "# A", body)
		if err != nil || got != "# A\n\n"+body+tail {
			t.Errorf("failed to insert closed example after %q: %v", markup, err)
			continue
		}
		if next, err := ReplaceSectionBody(got, "# A", "new"); err != nil || next != "# A\n\nnew"+tail {
			t.Errorf("wrong body replacement after %q: %v", markup, err)
		}
		if next, err := ReplaceSection(got, "# A", "# New"); err != nil || next != "# New"+tail {
			t.Errorf("wrong section replacement after %q: %v", markup, err)
		}
		if next, err := DeleteSection(got, "# A"); err != nil || next != "# End\ntail" {
			t.Errorf("wrong deletion after %q: %v", markup, err)
		}
		doc := "# A\n\n" + start + markup + "\n\n<!--\n<pre>\n-->\n" + sibling
		if next, err := DeleteSection(doc, "# A"); err != nil || next != sibling {
			t.Errorf("sibling changed after %q: %v", markup, err)
		}
	}
}

func TestListFenceSafeBodies(t *testing.T) {
	const tail = "\n\n# End\ntail"
	for _, body := range []string{
		"- item\n #123\n  ~~~\n  # example\n  ~~~",
		"- item\n  ~~~\n #123\n~~~md\nexample\n~~~",
		"- item\n  ~~~\n> - ## quoted\n~~~md\nexample\n~~~",
		"- item\n  ~~~\n- > ## quoted\n  ~~~md\n  example\n  ~~~",
		"- item\n  ~~~\n  - # example\n  ~~~\n- next\n  ~~~\n  1. ## example\n  ~~~",
		"- item\n  ~~~\nplain\n~~~md\n # example\n- ## example\n~~~",
		"- item\n  ~~~\n- next\n  ~~~md\n  ## example\n  ~~~",
		"- item\n  ~~~\nplain\n<!--\n- ## hidden\n-->\n~~~",
		"- item\n  ~~~\n      ~~~\n  ## example\n  ~~~",
		"- one\n  ~~~\noutside\n\n     # comment\n\n~~~md\nexample\n~~~",
		"- one\n  ~~~\n\nplain\n\n    # comment\n\n~~~md\nexample\n~~~",
		"- item\n  ~~~\n  # example\n  ~~~\n\n- item `text\n    # Code\n    end`",
		"- item\n  ~~~\n  # example\n  ~~~\n\n  #123",
		"- item\n  ~~~\n\n<!--\n# hidden\n-->\n~~~",
		"- item\n  ~~~\n\n<pre>\n# literal\n</pre>\n~~~",
		"- item\n  ~~~\n\n<div></div>\n<!--\n# hidden\n-->\n~~~",
		"- item\n  ~~~\n\n<section></section>\n<!-- note\n# hidden\nend -->\n~~~",
		"- item\n  ~~~\n\n<hr />\n<pre class=\"sample\">\n# literal\n</pre>\n~~~",
		"- one\n  ~~~\n- two\n    <pre>\n    # B\n</pre>\n~~~txt\nx\n~~~",
		"- item\n  ~~~\n\n<pre>\n# literal </pre>\n~~~",
		"- item\n  ~~~\n\n<!--\n# hidden -->\n~~~",
		"- item\n  ~~~\nplain\n<!--\nx < y\n# B\n-->\n~~~md\nexample\n~~~",
		"Some example: `<![CDATA[`\n\n- item\n  ~~~\n\n<div></div>\n<!--\nx < y\n# B\n-->\n~~~md\nexample\n~~~",
		"~~~xml\n<!--\n~~~\n\n- item\n  ~~~\n\n<div></div>\n<pre>\n# B\n</pre>\n~~~md\nexample\n~~~",
		"- one\n  ~~~\n\n<div></div>\n<!--\n<pre>\n# B\n-->\n~~~md\nexample\n~~~",
		"- item\n  ~~~\nplain\n<!--\nfoo <!--\n- ## B\n-->\n~~~md\nexample\n~~~",
		"- item\n  ~~~\n\n<hr />\n> # quoted\n~~~",
		"- item\n  ~~~\n\n<div></div>\n```md\n# literal\n```\n~~~",
	} {
		got, err := ReplaceSectionBody("# A\nold"+tail, "# A", body)
		if err != nil || !strings.Contains(got, body) {
			t.Errorf("refused body %q: %v", body, err)
			continue
		}
		if again, err := ReplaceSectionBody(got, "# A", "again"); err != nil || again != "# A\n\nagain"+tail {
			t.Errorf("cannot replace body %q: %q, %v", body, again, err)
		}
		if replaced, err := ReplaceSection(got, "# A", "# New"); err != nil || replaced != "# New"+tail {
			t.Errorf("cannot replace section containing %q: %q, %v", body, replaced, err)
		}
		if deleted, err := DeleteSection(got, "# A"); err != nil || deleted != strings.TrimLeft(tail, "\n") {
			t.Errorf("cannot delete section containing %q: %q, %v", body, deleted, err)
		}
	}
}
