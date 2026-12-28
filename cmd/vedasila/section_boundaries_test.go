package main

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/vibak-mutant/vedasila/internal/markdown"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// newEditFixture serves doc.md, which editAtHeading replaces for every case.
func newEditFixture(t *testing.T) *pushFixture {
	t.Helper()
	return newDocFixture(t, map[string]string{"doc.md": "seed\n"})
}

// Exercise the tool handlers, including their validation and the commit to the
// remote. Background indexing is outside the scope of these edits.
func editAtHeading(t *testing.T, f *pushFixture, doc, target, op, content string, drop bool, refusal string) string {
	t.Helper()
	// Failures belong to the subtest that edits.
	defer func(outer *testing.T) { f.t = outer }(f.t)
	f.t = t
	f.sync()
	f.write("doc.md", doc)
	f.run(f.author, "add", "-A")
	f.run(f.author, "commit", "-q", "--allow-empty", "-m", "case")
	f.run(f.author, "push", "-q", "origin", "HEAD:main")
	head, pushes := f.head(), f.pushes()

	rx := &reindexer{}
	rx.close()
	args := map[string]any{
		"filename": "doc.md", "heading_path": target, "commit_message": "edit section",
		"content": content, "op": op, "drop_children": drop,
	}
	handle := patchSectionHandler(f.idx, rx)
	if op == "before" || op == "after" {
		handle = insertSectionHandler(f.idx, rx)
		args["position"] = op
	}
	failed, text := f.call(handle, args)
	if refusal != "" {
		f.refusedUnchanged(head, failed, text, refusal)
		if f.pushes() != pushes {
			t.Fatal("refused edit was sent to the remote")
		}
	} else if failed || f.run(f.remote, "rev-list", "--count", head+"..refs/heads/main") != "1" {
		t.Fatalf("want one successful commit, got error=%v %s", failed, text)
	}
	got, ok := f.remoteFile("doc.md")
	if !ok {
		t.Fatal("document is gone")
	}
	return got
}

func TestSectionHandlersBoundaries(t *testing.T) {
	f := newEditFixture(t)
	const (
		root      = "# Doc\r\n\r\n"
		intro     = "Use `<!--` as an example.\r\n\r\n"
		parent    = "##Parent\r\n\r\n"
		body      = "Old.\r\n\r\n"
		child     = "### Child\r\n\r\nFirst.\r\n\r\n"
		duplicate = "### Child\r\n\r\nSecond.\r\n\r\n"
		tail      = "## End\r\n\r\nLast."
		children  = child + duplicate
		prefix    = root + intro
		whole     = parent + body + children
		doc       = prefix + whole + tail
		target    = "# Doc / ## Parent"
		first     = target + " / ### Child"
		second    = first + " [2]"
		last      = "# Doc / ## End"
		added     = "## Extra\r\n\r\nOnce.\r\n\r\n"
		extra     = "# Doc / ## Extra"
	)
	full := []string{"# Doc", target, first, second, last}
	check := func(t *testing.T, text string, want []string) {
		t.Helper()
		var paths []string
		for _, h := range markdown.ParseHeadings(text) {
			paths = append(paths, h.Path)
		}
		if !slices.Equal(paths, want) {
			t.Errorf("paths = %q, want %q", paths, want)
		}
	}
	check(t, doc, full)
	for _, tc := range []struct {
		name, path, op, content string
		drop                    bool
		refusal, want           string
		paths                   []string
	}{
		{"first", "# Doc", "replace_body", "New.", false, "", root + "New.\r\n\r\n" + whole + tail, full},
		{"parent", target, "replace_body", "New `<!--`.", false, "", prefix + parent + "New `<!--`.\r\n\r\n" + children + tail, full},
		{"duplicate", second, "replace_body", "Changed.", false, "", prefix + parent + body + child + "### Child\r\n\r\nChanged.\r\n\r\n" + tail, full},
		{"last", last, "replace_body", "Changed.", false, "", prefix + whole + "## End\r\n\r\nChanged.", full},
		{"protect children", target, "replace", "## Parent\n\nNew.", false, "subsections", doc, full},
		{"quoted child cannot satisfy guard", target, "replace", "## Parent\n### Child\n> ### Child", false, second, doc, full},
		{"drop children", target, "replace", "## Parent\n\nNew.", true, "", prefix + "## Parent\r\n\r\nNew.\r\n\r\n" + tail, []string{"# Doc", target, last}},
		{"before parent", target, "before", "## Extra\n\nOnce.", false, "", prefix + added + whole + tail, []string{"# Doc", extra, target, first, second, last}},
		{"after descendants", target, "after", "## Extra\n\nOnce.", false, "", prefix + whole + added + tail, []string{"# Doc", target, first, second, extra, last}},
		{"invalid patch", "# Missing", "replace_body", "No.", false, "heading not found", doc, full},
		{"invalid insert", "# Missing", "after", "# No", false, "heading not found", doc, full},
		{"indented code is not a section", target, "before", "    ## No", false, "valid heading", doc, full},
		{"comment left open", target, "before", "## Extra\n`<!--` <!--", false, "unbalanced", doc, full},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := editAtHeading(t, f, doc, tc.path, tc.op, tc.content, tc.drop, tc.refusal)
			if got != tc.want {
				t.Errorf("wrong edit boundaries: got %q, want %q", got, tc.want)
			}
			check(t, got, tc.paths)
		})
	}
}

func TestSectionHandlersRejectOpenBoundaries(t *testing.T) {
	f := newEditFixture(t)
	for _, tc := range []struct{ name, doc, op, content string }{
		{"repeated heading would expose fence", "# A\n\nbody\n\n# B\n\nneighbor", "replace_body", "# A <!--\n~~~\n-->"},
		{"prepend would close comment early", "# A <!--\n~~~\n-->\n# B\nneighbor", "prepend", "-->"},
		{"append in comment", "# A\n<!-- open", "append", "text"},
		{"append in fence", "# A\n```go\nexample", "append", "text"},
		{"insert after open comment", "# A\n<!-- open", "after", "# New"},
		{"insert after open child fence", "# A\n## Child\n~~~~\n~~~", "after", "# New"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			editAtHeading(t, f, tc.doc, "# A", tc.op, tc.content, false, "unbalanced")
		})
	}
	// Only the insertion point matters, not an unrelated open block below.
	const doc = "# A\n\n## Child\n\n~~~"
	if got := editAtHeading(t, f, doc, "# A", "append", "text", false, ""); got != "# A\n\ntext\n\n## Child\n\n~~~" {
		t.Errorf("append before child: %q", got)
	}
	if got := editAtHeading(t, f, doc, "# A", "before", "# New", false, ""); got != "# New\n\n"+doc {
		t.Errorf("insert before parent: %q", got)
	}
}

func TestSectionHandlersPreservePossibleNeighbour(t *testing.T) {
	f := newEditFixture(t)
	const neighbour = "# B\ntail"
	for _, tc := range []struct{ name, body, suffix string }{
		{"quote ends paragraph", "Use `<!--\n> end`", ""},
		{"blank ends paragraph", "Use `<!--\n\nend`", ""},
		{"unmatched backtick", "Use `<!--\n    end", ""},
		{"unclosed comment", "<!--", ""},
		{"short fence", "````\n```", ""},
		{"false tilde close", "~~~\n~~~ info", ""},
		{"late close after quote", "Use `<!--\n> end`", "\n-->\n\n# C"},
		{"late close after blank", "Use `<!--\n\nend`", "\n-->\n\n# C"},
		{"late close after prose", "Use <!--", "\n-->\n\n# C"},
		{"real heading after indented example", "Text <!--\n    # Example", "\n-->\n\n# C"},
	} {
		for _, op := range []string{"replace_body", "replace", "delete"} {
			t.Run(tc.name+"/"+op, func(t *testing.T) {
				doc := "# A\n\n" + tc.body + "\n\n" + neighbour + tc.suffix
				// Even explicit removal of known children cannot authorize
				// removing a possible sibling hidden by an unterminated block.
				editAtHeading(t, f, doc, "# A", op, "new", true, "unbalanced")
			})
		}
	}

	for _, body := range []string{"Use `<!--\n    end`", "<!--\n# Example\n-->", "<!-- note --> <!--\n# Example\n-->", "```\n# Example\n```"} {
		doc := "# A\n\n" + body + "\n\n" + neighbour
		if got := editAtHeading(t, f, doc, "# A", "replace_body", "new", false, ""); got != "# A\n\nnew\n\n"+neighbour {
			t.Errorf("safe edit of %q changed its neighbour: %q", body, got)
		}
	}
	const brokenChild = "## Child\n\n<!--\n# B\ntail"
	if got := editAtHeading(t, f, "# A\n\nold\n\n"+brokenChild, "# A", "replace_body", "new", false, ""); got != "# A\n\nnew\n\n"+brokenChild {
		t.Errorf("unrelated child changed: %q", got)
	}
}

func TestSectionHandlersAllowIndentedExamples(t *testing.T) {
	f := newEditFixture(t)
	const neighbour = "# B\n\ntail"
	for _, body := range []string{
		"Text <!--\n    # Example\n-->",
		"Text <!--\n\t# Example\n-->",
		"Text <!--\n    # Example -->",
		"Use `code\n    end` <!--\n    # Example\n-->",
	} {
		doc := "# A\n\n" + body + "\n\n" + neighbour
		for _, tc := range []struct{ op, content, want string }{
			{"replace_body", "new", "# A\n\nnew\n\n" + neighbour},
			{"replace", "# New", "# New\n\n" + neighbour},
			{"delete", "", neighbour},
		} {
			if got := editAtHeading(t, f, doc, "# A", tc.op, tc.content, false, ""); got != tc.want {
				t.Errorf("%s with %q: got %q, want %q", tc.op, body, got, tc.want)
			}
		}
	}
}

func TestSectionHandlersProtectIndentedBlocks(t *testing.T) {
	f := newEditFixture(t)
	// In MkDocs the indentation belongs to a container. The heading
	// remains visible even if a later "-->" ends the scanner's comment.
	for _, tc := range []struct{ name, text string }{
		{"attribute and list", "<div title=\"<!--\">ok</div>\n\n- item\n\n    # B"},
		{"paragraph and list", "Text <!--\n\n- item\n\n    # B"},
		{"ordered list and tab", "Text <!--\n\n1. item\n\n\t# B"},
		{"admonition after blank", "Text <!--\n\n!!! note\n\n    # B"},
		{"admonition title", "!!! note \"Title <!--\"\n    # B"},
		{"tab title", "=== \"Title <!--\"\n    # B"},
	} {
		for _, op := range []string{"replace_body", "replace", "delete"} {
			t.Run(tc.name+"/"+op, func(t *testing.T) {
				doc := "# A\n\n" + tc.text + "\n\n<!-- end -->\n\n# C"
				editAtHeading(t, f, doc, "# A", op, "new", true, "unbalanced")
			})
		}
	}
}

func TestSectionHandlersAlternatingAttributeQuotes(t *testing.T) {
	f := newEditFixture(t)
	for _, quotes := range []string{"\"'", "'\"", "\"'\"", "'\"'", "\"'\"'", "'\"'\""} {
		body := "<div\n    class=\"box\"><span title=" + quotes[:1] + "\n<!--\n"
		for i := 1; i < len(quotes); i++ {
			body += quotes[i-1:i] + " data-note=" + quotes[i:i+1] + "x -->\n<!--\n"
		}
		body += quotes[len(quotes)-1:] + ">x</span></div>"
		for _, tc := range []struct{ name, heading string }{
			{"heading", "# B"},
			{"list", "- item\n\n    - # B"},
		} {
			doc := "# A\n\n" + body + "\n\n" + tc.heading + "\n\n<!-- end -->\n\n# C"
			for _, op := range []string{"replace_body", "replace", "delete"} {
				t.Run(quotes+"/"+tc.name+"/"+op, func(t *testing.T) {
					editAtHeading(t, f, doc, "# A", op, "new", true, "possible heading")
				})
			}
		}
	}
}

func TestSectionHandlersHTMLBoundaries(t *testing.T) {
	f := newEditFixture(t)
	for _, tc := range []struct{ name, body string }{
		{"multiline attribute", "<div title=\"\n<!--\n\">x</div>\n\n# B"},
		{"attribute and list", "<div title=\"\n<!--\n\">x</div>\n\n- item\n\n    - # B"},
		{"attribute with angle bracket", "<div\n    title='text >\n\n<!--\n'>x</div>\n\n# B"},
		{"second tag on continuation", "<div\n    class=\"box\"><span title=\"\n<!--\n\">x</span></div>\n\n# B"},
		{"second tag before list", "<div\n    class=\"box\"><span title=\"\n<!--\n\">x</span></div>\n\n- item\n\n    - # B"},
		{"two markers inside attribute", "<div\n    class='box'><span title=\"\n<!-- a --> <!--\n\">x</span></div>\n\n# B"},
		{"false tag close between markers", "<div\n    class=\"box\"><span title=\"\n<!--\n\" data-note='x -->\n\">\n<!--\n'>x</span></div>\n\n# B"},
		{"apparent literal before attributes", "    <span title=\"\n\n<!--\n\" data-note='x -->\n<!--\n'>x</span>\n\n- # B"},
		{"third tag with quoted angle", "<div\n        class='>'><b></b><span title='a >\n<!--\n'>x</span></div>\n\n# B"},
		{"new tag on indented line", "<div\n    class='box'>\n    <span title=\"\n<!--\n\">x</span></div>\n\n# B"},
		{"new tag after empty line", "<div>\n\n\t<span title='\n<!--\n'>x</span></div>\n\n- # B"},
		{"pre in text", "Text <pre>\n\n- # B\n</pre>"},
		{"pre in inline code", "`<pre>`\n\n- # B\n</pre>"},
		{"pre in fence", "~~~\n\n<pre>\n~~~\n\n- # B\n</pre>"},
		{"pre in attribute", "<div title=\"\n\n<pre>\n\">x</div>\n\n- # B\n</pre>"},
		{"early pre closing tag", "<pre>\nsample</pre>\n\n- # B\n</pre>"},
		{"list after pre", "<pre>\n- # Example\n</pre>\n\n- # B"},
		{"unclosed pre", "<pre>\n- # B"},
	} {
		for _, op := range []string{"replace_body", "replace", "delete"} {
			t.Run(tc.name+"/"+op, func(t *testing.T) {
				doc := "# A\n\n" + tc.body + "\n\n<!-- end -->\n\n# C"
				editAtHeading(t, f, doc, "# A", op, "new", true, "possible heading")
			})
		}
	}

	for _, body := range []string{
		"<pre>\n- # Example\n</pre>",
		"\n<pre>\n- # Example\n</pre>",
		"\n<pre>\ntext\n\n1. # Example\n</pre>",
		"\n`<div title=\"`\n\n<!--\n# Example\n-->",
		"\n~~~\n<div title=\"\n~~~\n\n<!--\n- # Example\n-->",
		"\n<div title=\"ok\">\n</div>\n\n<!--\n# Example\n-->",
		"\n<div\n    class='box'><span title='>'>x</span></div>\n\n<!--\n# Example\n-->",
		"\n~~~html\n<div\n    class='box'><span title=\"\n~~~\n\n<!--\n- # Example\n-->",
		"\n<!--\n<div\n    class='box'><span title=\"\n# Example\n-->",
		"\n    <span title=\"\n\n<!--\n# Example\n-->",
		"\n\t<span title='\n\n<!--\n- # Example\n-->",
	} {
		doc := "# A\n" + body + "\n\n# C"
		for _, tc := range []struct{ op, content, want string }{
			{"replace_body", "new", "# A\n\nnew\n\n# C"},
			{"replace", "# New", "# New\n\n# C"},
			{"delete", "", "# C"},
		} {
			if got := editAtHeading(t, f, doc, "# A", tc.op, tc.content, false, ""); got != tc.want {
				t.Errorf("%s with %q: got %q, want %q", tc.op, body, got, tc.want)
			}
		}
	}
}

func TestSectionHandlersProtectListHeadings(t *testing.T) {
	f := newEditFixture(t)
	for _, tc := range []struct{ name, text string }{
		{"attribute and nested list", "<div title=\"<!--\">ok</div>\n\n- item\n\n    - # B"},
		{"nested list", "- item\n\n    - # B"},
		{"bullet heading", "+ # B"},
		{"numbered heading", "12. # B"},
		{"mixed markers", "* 2. - # B"},
		{"compact heading", "1. ##B"},
		{"list continuation", "- item\n\n    # B"},
		{"numbered continuation", "3. item\n\n\t# B"},
		{"nested continuation", "- item\n\n    1. nested\n\n        # B"},
		{"lazy continuation", "- item\ncontinued\n\n    # B"},
		{"sublist interrupts code span", "- item `text\n    - # B\n    end`"},
		{"admonition body", "!!! note\n\n    # B"},
		{"tab body", "=== \"Title\"\n\n    - # B"},
		{"mismatched nested fence", "- item\n\n    ```\n    # B\n    ````"},
		{"misaligned nested fence", "- item\n\n    ```\n    # B\n     ```"},
		{"ambiguous fence options", "- item\n\n    ```bad attr\n    # B\n    ```"},
	} {
		for _, op := range []string{"replace_body", "replace", "delete"} {
			t.Run(tc.name+"/"+op, func(t *testing.T) {
				doc := "# A\n\n" + tc.text + "\n\n<!-- end -->\n\n# C"
				editAtHeading(t, f, doc, "# A", op, "new", true, "possible heading")
			})
		}
	}
	for _, body := range []string{
		"<!--\n\n- item\n\n    # Example\n\n-->",
		"<!--\n- # Example\n-->",
		"```md\n- # Example\n    # Code\n```",
		"    - # Example",
		"- item\n\n        # Code",
		"- item\n\n    ```md\n    # Code\n    - # Code\n    ```",
		"- item `text\n    # Code\n    end`",
		"- item\n\n    ~~~yaml\n    - # Code\n    ~~~",
		"- item\n\nplain\n\n    # Code",
		"- item with # tag\n- `# Code`",
		"> - # Quoted",
	} {
		doc := "# A\n\n" + body + "\n\n# C"
		if got := editAtHeading(t, f, doc, "# A", "replace_body", "new", false, ""); got != "# A\n\nnew\n\n# C" {
			t.Errorf("safe edit of %q changed the next section: %q", body, got)
		}
	}
}

type indexedParent struct {
	store.VectorStore
	end int
}

func (s indexedParent) GetHeadingByPath(context.Context, string, string, string) (*store.HeadingRow, error) {
	return &store.HeadingRow{HeadingPath: "# Doc", Title: "Doc", Level: 1, LineStart: 0, LineEnd: s.end}, nil
}

func TestReadSectionIndexedParent(t *testing.T) {
	const body = "# Doc\n```\n## Code\n```\n\nUse `<!--`.\n"
	const whole = body + "##Child\nPrivate.\n"
	idx := newDocFixture(t, map[string]string{"doc.md": whole + "# Next\nOther."}).idx
	for _, tc := range []struct {
		name            string
		end             int
		includeChildren bool
		want            string
	}{
		{"body includes fenced example", 8, false, body},
		{"current index", 8, true, whole},
		{"old index extends to EOF", 10, true, whole},
		{"old index cuts off child", 6, true, whole},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := mcp.CallToolRequest{}
			req.Params.Arguments = map[string]any{"filename": "doc.md", "heading_path": "# Doc", "include_children": tc.includeChildren}
			got, err := readSectionHandler(indexedParent{end: tc.end}, idx)(t.Context(), req)
			if err != nil || got.IsError {
				t.Fatalf("read_section: result %+v, err %v", got, err)
			}
			if text := got.Content[0].(mcp.TextContent).Text; !strings.HasSuffix(text, "---\n"+tc.want) {
				t.Errorf("expected section %q, got %q", tc.want, text)
			}
		})
	}
}
