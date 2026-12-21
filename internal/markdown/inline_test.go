package markdown

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// Minimized from a KB article where the literal opener in the documentation
// of patch_section swallowed the next 25 headings, extending API to EOF.
func TestInlineCommentSectionRanges(t *testing.T) {
	doc := "# KB\r\n## API\r\n### MCP Tools\r\nReject `<!--` in edits.\r\n\r\n## Config\r\n### Keys\r\n## Last"
	want := []Heading{
		{1, "KB", "# KB", 0, 8},
		{2, "API", "# KB / ## API", 1, 5},
		{3, "MCP Tools", "# KB / ## API / ### MCP Tools", 2, 5},
		{2, "Config", "# KB / ## Config", 5, 7},
		{3, "Keys", "# KB / ## Config / ### Keys", 6, 7},
		{2, "Last", "# KB / ## Last", 7, 8},
	}
	if got := ParseHeadings(doc); !slices.Equal(got, want) {
		t.Fatalf("headings = %+v, want %+v", got, want)
	}
	section, err := FindSection(doc, "# KB / ## API", true)
	if err != nil || section.Content != "## API\n### MCP Tools\nReject `<!--` in edits.\n\n" {
		t.Errorf("API range: section = %+v, err = %v", section, err)
	}
}

func TestInlineCommentAndBlockBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		want       []string
	}{
		{"mkdocs compact headings", "#heading\n##child\n### spaced", []string{"# heading", "# heading / ## child", "# heading / ## child / ### spaced"}},
		{"indented references", "# A\n- issues\n  #123, #456\n #ref\n   ## note\n##B", []string{"# A", "# A / ## B"}},
		{"literal in title", "## A `<!--` <!-- hidden -->\n## B", []string{"## A `<!--`", "## B"}},
		{"different backtick widths", "`` a ` <!-- `` and ``` b `` <!-- ```\n## B", []string{"## B"}},
		{"multiline code span", "Use `` a `\n<!--\nend `` here\n## B", []string{"## B"}},
		{"inline and real", "`<!--` <!-- `\n## Hidden\n` -->\n## B", []string{"## B"}},
		{"marker after real", "<!-- x --> `<!--`\n## B", []string{"## B"}},
		{"two real comments", "<!--\n# Hidden\n--> <!-- more\n## Hidden\n-->\n## B", []string{"## B"}},
		{"do not split a closing line", "<!--\n--> ## Hidden <!-- more\n## Hidden\n-->\n## B", []string{"## B"}},
		{"real has priority", "<!-- `<!--`\n## Hidden\n-->\n## B", []string{"## B"}},
		{"escaped marker", "\\<!-- example\n## B", []string{"## B"}},
		{"even escape", "\\\\<!--\n## Hidden\n-->\n## B", []string{"## B"}},
		{"escaped tick", "\\` <!-- `\n## Hidden\n-->\n## B", []string{"## B"}},
		{"unmatched tick", "` unmatched\n## B\n`", []string{"## B"}},
		{"unmatched opener before valid pair", "`` unmatched `<!--`\n## B", []string{"## B"}},
		{"unequal ticks", "`` <!-- `\n## Hidden\n-->\n## B", []string{"## B"}},
		{"unclosed comment", "## A\n` unmatched <!--\n## Hidden", []string{"## A"}},
		{"unclosed fence", "## A\n~~~\n`<!--`\n## Hidden", []string{"## A"}},
		{"backtick fence", "````md\n`<!--`\n```\n## Hidden\n```` info\n## Hidden\n````\n## B", []string{"## B"}},
		{"tilde fence", "~~~~\n<!--\n~~~\n## Hidden\n~~~~ info\n## Hidden\n~~~~\n## B", []string{"## B"}},
		// MkDocs renders a heading inside a blockquote. It cannot be a
		// section target: an edit would also consume the surrounding quote.
		{"quote is not editable", "> ## Quoted\n> <!--\n> ```\n\n## B", []string{"## B"}},
		{"indented fence is code", "    ```\n    ## Hidden\n\n## B", []string{"## B"}},
		{"indented false close", "```\n    ```\n## Hidden\n```\n## B", []string{"## B"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, h := range ParseHeadings(tc.text) {
				got = append(got, h.Path)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("paths = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIndentedIssueIsNotASection(t *testing.T) {
	const doc = "# A\n## Notes\n- fixes\n  #123, #456\n## Next\ntail"
	sec, err := FindSection(doc, "# A / ## Notes", true)
	if err != nil || sec.LineStart != 1 || sec.LineEnd != 4 || sec.Content != "## Notes\n- fixes\n  #123, #456\n" {
		t.Fatalf("wrong list boundary: %+v, %v", sec, err)
	}
	if _, err := DeleteSection(doc, "# 123, #456"); err == nil {
		t.Fatal("issue reference accepted as a destructive edit target")
	}
	if got, err := ReplaceSectionBody("# 123\nold", "# 123", "  #123\nbody"); err != nil || got != "# 123\n\n  #123\nbody" {
		t.Fatalf("indented reference stripped as a repeated heading: %q, %v", got, err)
	}
	got, err := ReplaceSectionBody(doc, "# A / ## Next", "updated")
	if err != nil || got != "# A\n## Notes\n- fixes\n  #123, #456\n## Next\n\nupdated" {
		t.Fatalf("neighbor changed: %q, %v", got, err)
	}
}

func TestRemovalProtectsIndentedCommonMarkHeadings(t *testing.T) {
	// An unfinished nested example can end by dedent. The following
	// two-space heading must not be mistaken for part of that example.
	if _, err := ReplaceSectionBody("# A\n- item\n\n    ~~~\n    example\n  ## Plan\nkeep", "# A", "new"); err == nil {
		t.Error("dedented heading removed after a nested example")
	}
	for _, marker := range []string{" # Parent", "  ## Plan", "   ######\tChild", "  ###"} {
		doc := "# A\nintro\n" + marker + "\nkeep\n# Next\ntail"
		if _, err := ReplaceSectionBody(doc, "# A", "new"); err == nil {
			t.Errorf("replace_body would erase %q", marker)
		}
		if _, err := ReplaceSection(doc, "# A", "# A\nnew"); err == nil {
			t.Errorf("replace would erase %q", marker)
		}
		if _, err := DeleteSection(doc, "# A"); err == nil {
			t.Errorf("delete would erase %q", marker)
		}
		if got, err := ReplaceSectionBody(doc, "# Next", "new"); err != nil || got != strings.TrimSuffix(doc, "tail")+"\nnew" {
			t.Errorf("unrelated edit blocked: %q, %v", got, err)
		}
	}
	for _, body := range []string{"- list\n  #123, #456", "  #123", "    ## Example", "~~~\n  ## Example\n~~~", "<!--\n  ## Example\n-->"} {
		got, err := ReplaceSectionBody("# A\n"+body+"\n# B\ntail", "# A", "new")
		if err != nil || got != "# A\n\nnew\n\n# B\ntail" {
			t.Errorf("ordinary text or code blocked (%q): %q, %v", body, got, err)
		}
	}
}

func TestReplaceBodyRequiresReusableBody(t *testing.T) {
	const doc = "# A\nold\n# End\ntail"
	for _, body := range []string{
		" # Plan", "  ## Plan", "# A\n\n   ###\tPlan", "intro\n  ##",
		"- item\n\n  ~~~\n  example\n # B\nkeep\n\n~~~text\nother\n~~~",
		"1. item\n   ~~~\nplain\n  ## Plan\n~~~",
		"1) item\n   ~~~\n  ## Plan\n~~~",
		"- item\n  ~~~\n# B\n~~~",
		"- item\ncontinuation\n  ~~~\n # B\n~~~",
		" - item\n   ~~~\n  # B\n~~~",
		"-  item\n   ~~~\n  # B\n~~~",
		"- item\n  ```go\n # B\n```go\nnext\n```",
	} {
		if _, err := ReplaceSectionBody(doc, "# A", body); err == nil {
			t.Errorf("accepted ambiguous input %q", body)
		}
		original := "# A\n" + strings.TrimPrefix(body, "# A\n") + "\n# End\ntail"
		if _, err := ReplaceSectionBody(original, "# A", "safe"); err == nil {
			t.Errorf("removed possible heading in %q", body)
		}
	}
	for _, body := range []string{
		"  #123", "- item\n  #123", "    ## example",
		"- item\n\n  ~~~\n  # example\n  ~~~",
		"- item\n   ~~~\n  ## example\n   ~~~",
		"- item\n\nplain\n  ~~~\n # example\n  ~~~",
		"- item\n\n~~~\n # example\n~~~",
		"  ~~~\n # example\n  ~~~", "~~~\n  # example\n~~~",
		"<!--\n  ## hidden\n-->", "<pre>\n  ## hidden\n</pre>",
	} {
		next, err := ReplaceSectionBody(doc, "# A", body)
		if err != nil || next != "# A\n\n"+body+"\n\n# End\ntail" {
			t.Errorf("refused safe body %q: %q, %v", body, next, err)
			continue
		}
		if got, err := ReplaceSectionBody(next, "# A", "again"); err != nil || got != "# A\n\nagain\n\n# End\ntail" {
			t.Errorf("cannot update safe body %q: %q, %v", body, got, err)
		}
	}
}

func TestInlineCommentWriteSafety(t *testing.T) {
	const doc = "# A\n\nold\n\n# B\n\ntail"
	for _, body := range []string{"`<!--`", "`` ` <!-- ``", "\\<!--", "`span\n<!--`", "    # A"} {
		got, err := ReplaceSectionBody(doc, "# A", body)
		if err != nil || got != "# A\n\n"+body+"\n\n# B\n\ntail" {
			t.Errorf("body %q: got %q, err %v", body, got, err)
		}
	}
	for _, body := range []string{"`<!--` <!--", "`` <!-- `", "` <!--\n\n`", "<!--\n--> <!--"} {
		if _, err := ReplaceSectionBody(doc, "# A", body); !errors.Is(err, ErrUnbalancedContent) {
			t.Errorf("body %q: got %v, want ErrUnbalancedContent", body, err)
		}
	}
	// The opening marker would remain on the heading and the closing
	// marker would be removed with the old body, hiding the next section.
	if _, err := ReplaceSectionBody("# A <!--\nnotes\n-->\n# B", "# A", "new"); !errors.Is(err, ErrUnbalancedContent) {
		t.Errorf("cannot cut through a comment on the heading: %v", err)
	}
}

func TestReplaceBodyRepeatedHeadingCannotExposeFence(t *testing.T) {
	const doc = "# A\n\nbody\n\n# B\n\nneighbor\n"
	// The input is balanced only while the repeated heading is present.
	// Dropping it exposes a fence that would hide B from subsequent edits.
	if _, err := ReplaceSectionBody(doc, "# A", "# A <!--\n~~~\n-->"); !errors.Is(err, ErrUnbalancedContent) {
		t.Fatalf("expected refusal before hiding B, got %v", err)
	}
	got, err := ReplaceSectionBody(doc, "# A", "# A <!-- note -->\n\nplain")
	if err != nil || got != "# A\n\nplain\n\n# B\n\nneighbor\n" {
		t.Errorf("safe repeated heading: got %q, err %v", got, err)
	}
}

func TestIndentedInlineContinuation(t *testing.T) {
	for _, continuation := range []string{"    end`", "        end`", "\tend`", "    # text`", "    > text`", "    one\n    two`"} {
		doc := "# A\n\nUse `<!--\n" + continuation + "\n\n# B\ntail"
		hs := ParseHeadings(doc)
		if len(hs) != 2 || hs[0].Path != "# A" || hs[1].Path != "# B" || hs[0].LineEnd != hs[1].LineStart {
			t.Errorf("continuation %q: wrong boundaries %+v", continuation, hs)
		}
		got, err := ReplaceSectionBody(doc, "# A", "safe")
		if err != nil || got != "# A\n\nsafe\n\n# B\ntail" {
			t.Errorf("continuation %q: got %q, err %v", continuation, got, err)
		}
	}
	// The closing run on an indented line must be consumed. Otherwise
	// a real comment after it is misclassified as part of the code span.
	doc := "# A\nUse ``<!--\n    end`` <!--\n# Hidden\n-->\n# B"
	if hs := ParseHeadings(doc); len(hs) != 2 || hs[1].Path != "# B" {
		t.Errorf("comment after the span must hide its own contents: %+v", hs)
	}
}

func TestRemovalRefusesAmbiguousEnd(t *testing.T) {
	for _, opener := range []string{
		"Use `<!--\n> end`", "Use `<!--\n\nend`", "Use `<!--\n    unmatched",
		"<!-- unfinished", "````\n```", "~~~\n~~~ info", "~~~\n    ~~~",
	} {
		doc := "# A\n\n" + opener + "\n\n##Child\ntail"
		if _, err := ReplaceSectionBody(doc, "# A", "new"); !errors.Is(err, ErrUnbalancedContent) {
			t.Errorf("ambiguous opener %q: got %v, want ErrUnbalancedContent", opener, err)
		}
	}
}

func TestRemovalAllowsUnambiguousEnd(t *testing.T) {
	// Only heading candidates after the still-open marker are ambiguous.
	// A closed example earlier in the section must not prevent repair.
	for _, body := range []string{
		"<!--\n# Example\n-->", "~~~\n## Example\n~~~", "```\n# Example\n```\n\n<!-- unfinished",
	} {
		doc := "# A\n\n" + body
		got, err := ReplaceSectionBody(doc, "# A", "fixed")
		if err != nil || got != "# A\n\nfixed" {
			t.Errorf("body %q: got %q, err %v", body, got, err)
		}
	}
}

func TestRemovalLateCommentCloseBeforeNextSection(t *testing.T) {
	const first = "# A\n\nUse `<!--\n> end`\n\n# B\n\ntail\n-->\n\n"
	const doc = first + "# C\n\nold"
	if _, err := ReplaceSectionBody(doc, "# A", "new"); !errors.Is(err, ErrUnbalancedContent) {
		t.Errorf("a later closing marker must not authorize removal of B: %v", err)
	}
	got, err := ReplaceSectionBody(doc, "# C", "new")
	if err != nil || got != first+"# C\n\nnew" {
		t.Errorf("unrelated edit of C: got %q, err %v", got, err)
	}
}

func TestAdversarialInlineMarkers(t *testing.T) {
	// Rebuilding the entire line for each comment or rescanning the suffix
	// after each unmatched backtick run makes either of these quadratic.
	var b strings.Builder
	for i := 2; i <= 1024; i++ {
		b.WriteString(strings.Repeat("`", i))
		b.WriteByte(' ')
	}
	doc := "text " + b.String() + strings.Repeat("<!-- x --> `<!--` ", 24000) + "\n## End"
	if got := ParseHeadings(doc); len(got) != 1 || got[0].Path != "## End" {
		t.Errorf("unexpected headings after dense markers: %+v", got)
	}
}
