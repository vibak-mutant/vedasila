package markdown

import (
	"strings"
	"testing"
)

func TestParseHeadings_Basic(t *testing.T) {
	text := `# Title

Some intro.

## Section One

Content one.

### Subsection A

Details A.

### Subsection B

Details B.

## Section Two

Content two.
`
	headings := ParseHeadings(text)

	want := []struct {
		level     int
		title     string
		path      string
		lineStart int
	}{
		{1, "Title", "# Title", 0},
		{2, "Section One", "# Title / ## Section One", 4},
		{3, "Subsection A", "# Title / ## Section One / ### Subsection A", 8},
		{3, "Subsection B", "# Title / ## Section One / ### Subsection B", 12},
		{2, "Section Two", "# Title / ## Section Two", 16},
	}

	if len(headings) != len(want) {
		t.Fatalf("got %d headings, want %d", len(headings), len(want))
	}

	for i, w := range want {
		h := headings[i]
		if h.Level != w.level {
			t.Errorf("headings[%d].Level = %d, want %d", i, h.Level, w.level)
		}
		if h.Title != w.title {
			t.Errorf("headings[%d].Title = %q, want %q", i, h.Title, w.title)
		}
		if h.Path != w.path {
			t.Errorf("headings[%d].Path = %q, want %q", i, h.Path, w.path)
		}
		if h.LineStart != w.lineStart {
			t.Errorf("headings[%d].LineStart = %d, want %d", i, h.LineStart, w.lineStart)
		}
	}
}

func TestParseHeadings_LineEnd(t *testing.T) {
	text := `# Root
## A
line a
## B
line b
### B1
line b1
## C
line c`

	headings := ParseHeadings(text)

	expected := []struct {
		path    string
		lineEnd int
	}{
		{"# Root", 9},
		{"# Root / ## A", 3},
		{"# Root / ## B", 7},
		{"# Root / ## B / ### B1", 7},
		{"# Root / ## C", 9},
	}
	if len(headings) != len(expected) {
		t.Fatalf("got %d headings, want %d", len(headings), len(expected))
	}

	for i, e := range expected {
		if headings[i].Path != e.path {
			t.Errorf("headings[%d].Path = %q, want %q", i, headings[i].Path, e.path)
		}
		if headings[i].LineEnd != e.lineEnd {
			t.Errorf("headings[%d].LineEnd = %d, want %d (path=%s)", i, headings[i].LineEnd, e.lineEnd, e.path)
		}
	}
}

func TestParseHeadings_CodeFence(t *testing.T) {
	text := "# Real Heading\n\nSome text.\n\n```\n# Not a heading\n## Also not\n```\n\n## Real Section\n\nMore text."

	headings := ParseHeadings(text)
	if len(headings) != 2 {
		t.Fatalf("got %d headings, want 2", len(headings))
	}
	if headings[0].Title != "Real Heading" {
		t.Errorf("headings[0].Title = %q, want %q", headings[0].Title, "Real Heading")
	}
	if headings[1].Title != "Real Section" {
		t.Errorf("headings[1].Title = %q, want %q", headings[1].Title, "Real Section")
	}
}

func TestParseHeadings_TildeFence(t *testing.T) {
	text := "# Title\n\n~~~\n## Inside fence\n~~~\n\n## Outside\n"

	headings := ParseHeadings(text)
	if len(headings) != 2 {
		t.Fatalf("got %d headings, want 2", len(headings))
	}
	if headings[1].Title != "Outside" {
		t.Errorf("headings[1].Title = %q, want %q", headings[1].Title, "Outside")
	}
}

func TestParseHeadings_MismatchedFences(t *testing.T) {
	// ~~~ inside a ``` block should NOT close the fence.
	text := "# Title\n\n```\n~~~\n## Not a heading\n~~~\n```\n\n## Real\n"

	headings := ParseHeadings(text)
	if len(headings) != 2 {
		t.Fatalf("got %d headings, want 2", len(headings))
	}
	if headings[0].Title != "Title" {
		t.Errorf("headings[0].Title = %q, want %q", headings[0].Title, "Title")
	}
	if headings[1].Title != "Real" {
		t.Errorf("headings[1].Title = %q, want %q", headings[1].Title, "Real")
	}
}

func TestParseHeadings_TrailingHash(t *testing.T) {
	text := "## Title ##\n### Sub ###\n"

	headings := ParseHeadings(text)
	if len(headings) != 2 {
		t.Fatalf("got %d headings, want 2", len(headings))
	}
	if headings[0].Title != "Title" {
		t.Errorf("headings[0].Title = %q, want %q", headings[0].Title, "Title")
	}
	if headings[1].Title != "Sub" {
		t.Errorf("headings[1].Title = %q, want %q", headings[1].Title, "Sub")
	}
}

func TestParseHeadings_Empty(t *testing.T) {
	if headings := ParseHeadings(""); headings != nil {
		t.Errorf("empty document: got %d headings, want nil", len(headings))
	}
}

func TestParseHeadings_NoHeadings(t *testing.T) {
	if headings := ParseHeadings("Just some text.\nNo headings here.\n"); headings != nil {
		t.Errorf("no headings: got %d headings, want nil", len(headings))
	}
}

func TestParseHeadings_WindowsLineEndings(t *testing.T) {
	text := "# Title\r\n\r\n## Section\r\nContent.\r\n"

	headings := ParseHeadings(text)
	if len(headings) != 2 {
		t.Fatalf("got %d headings, want 2", len(headings))
	}
	if headings[0].Title != "Title" {
		t.Errorf("headings[0].Title = %q", headings[0].Title)
	}
}

func TestParseHeadings_DuplicateTitles(t *testing.T) {
	text := `# Root
## Frontend
### Config
## Backend
### Config
`
	headings := ParseHeadings(text)
	if len(headings) != 5 {
		t.Fatalf("got %d headings, want 5", len(headings))
	}

	// The two "Config" headings should have different paths.
	config1 := headings[2]
	config2 := headings[4]
	if config1.Path == config2.Path {
		t.Errorf("duplicate heading paths: both are %q", config1.Path)
	}
	if config1.Path != "# Root / ## Frontend / ### Config" {
		t.Errorf("config1.Path = %q", config1.Path)
	}
	if config2.Path != "# Root / ## Backend / ### Config" {
		t.Errorf("config2.Path = %q", config2.Path)
	}
}

func TestParseHeadings_AllLevels(t *testing.T) {
	text := "# H1\n## H2\n### H3\n#### H4\n##### H5\n###### H6\n"

	headings := ParseHeadings(text)
	if len(headings) != 6 {
		t.Fatalf("got %d headings, want 6", len(headings))
	}
	for i, h := range headings {
		if h.Level != i+1 {
			t.Errorf("headings[%d].Level = %d, want %d", i, h.Level, i+1)
		}
	}
}

func TestParseHeadings_NotAHeading(t *testing.T) {
	// Too many hashes, an empty heading and escaped markers are not sections.
	text := "####### TooMany\n# \n\\# Escaped\n"

	headings := ParseHeadings(text)
	if len(headings) != 0 {
		t.Errorf("got %d headings, want 0: %+v", len(headings), headings)
	}
}

func TestBuildTOC_MaxDepth(t *testing.T) {
	text := "# Root\n## A\n### A1\n#### A1a\n## B\n### B1\n"

	toc := BuildTOC(text, 2)
	for _, h := range toc {
		if h.Level > 2 {
			t.Errorf("BuildTOC(maxDepth=2) returned heading with level %d: %s", h.Level, h.Path)
		}
	}
	if len(toc) != 3 { // Root, A, B
		t.Errorf("got %d headings, want 3", len(toc))
	}
}

func TestFindSection_WithChildren(t *testing.T) {
	text := `# Root

## Section A

Content A.

### Sub A1

Sub content.

## Section B

Content B.
`
	sec, err := FindSection(text, "# Root / ## Section A", true)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(sec.Content, "Content A.") {
		t.Error("section should contain 'Content A.'")
	}
	if !strings.Contains(sec.Content, "### Sub A1") {
		t.Error("section with children should contain '### Sub A1'")
	}
	if strings.Contains(sec.Content, "## Section B") {
		t.Error("section should NOT contain '## Section B'")
	}
}

func TestFindSection_WithoutChildren(t *testing.T) {
	text := `# Root

## Section A

Content A.

### Sub A1

Sub content.

## Section B

Content B.
`
	sec, err := FindSection(text, "# Root / ## Section A", false)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(sec.Content, "Content A.") {
		t.Error("section should contain 'Content A.'")
	}
	if strings.Contains(sec.Content, "### Sub A1") {
		t.Error("section without children should NOT contain '### Sub A1'")
	}
}

func TestFindSection_NotFound(t *testing.T) {
	text := "# Root\n## A\n## B\n"
	_, err := FindSection(text, "# Root / ## C", true)
	if err == nil {
		t.Fatal("expected error for missing heading")
	}
	if !strings.Contains(err.Error(), "heading not found") {
		t.Errorf("error should mention 'heading not found', got: %s", err)
	}
	if !strings.Contains(err.Error(), "## A") {
		t.Errorf("error should list available headings, got: %s", err)
	}
}

func TestFindSection_NoHeadings(t *testing.T) {
	_, err := FindSection("Just text.", "# Something", true)
	if err == nil {
		t.Fatal("expected error for document with no headings")
	}
}

func TestReplaceSection(t *testing.T) {
	text := `# Root

## A

Old content A.

## B

Content B.
`
	result, err := ReplaceSection(text, "# Root / ## A", "## A\n\nNew content A.\n")
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(result, "New content A.") {
		t.Error("result should contain new content")
	}
	if strings.Contains(result, "Old content A.") {
		t.Error("result should NOT contain old content")
	}
	if !strings.Contains(result, "## B") {
		t.Error("result should preserve ## B")
	}
	if !strings.Contains(result, "Content B.") {
		t.Error("result should preserve Content B.")
	}
}

func TestReplaceSection_BlankLineSeparator(t *testing.T) {
	// Replacing a section should leave a blank line before the next heading.
	text := "# Root\n\n## A\n\nOld A.\n\n## B\n\nContent B.\n"
	result, err := ReplaceSection(text, "# Root / ## A", "## A\n\nNew A.")
	if err != nil {
		t.Fatal(err)
	}

	// Find positions of "New A." and "## B".
	posNew := strings.Index(result, "New A.")
	posB := strings.Index(result, "## B")
	if posNew < 0 || posB < 0 {
		t.Fatal("result missing expected markers")
	}

	between := result[posNew+len("New A.") : posB]
	if !strings.Contains(between, "\n\n") {
		t.Errorf("expected blank line between replaced content and next heading, got: %q", between)
	}
}

func TestReplaceSection_Last(t *testing.T) {
	text := "# Root\n\n## A\n\nContent A.\n\n## B\n\nOld B.\n"
	result, err := ReplaceSection(text, "# Root / ## B", "## B\n\nNew B.\n")
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(result, "New B.") {
		t.Error("result should contain new content")
	}
	if strings.Contains(result, "Old B.") {
		t.Error("result should NOT contain old content")
	}
}

func TestDeleteSection(t *testing.T) {
	text := `# Root

## A

Content A.

## B

Content B.

## C

Content C.
`
	result, err := DeleteSection(text, "# Root / ## B")
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(result, "## B") {
		t.Error("result should NOT contain ## B")
	}
	if strings.Contains(result, "Content B.") {
		t.Error("result should NOT contain Content B.")
	}
	if !strings.Contains(result, "## A") {
		t.Error("result should preserve ## A")
	}
	if !strings.Contains(result, "## C") {
		t.Error("result should preserve ## C")
	}
}

func TestDeleteSection_Last(t *testing.T) {
	text := "# Root\n\n## A\n\nContent A.\n\n## B\n\nContent B.\n"
	result, err := DeleteSection(text, "# Root / ## B")
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(result, "## B") {
		t.Error("result should NOT contain ## B")
	}
	if !strings.Contains(result, "## A") {
		t.Error("result should preserve ## A")
	}
}

func TestAppendToSection_WithChildren(t *testing.T) {
	text := `# Root

## A

Body A.

### Sub A1

Sub content.

## B

Content B.
`
	result, err := AppendToSection(text, "# Root / ## A", "New paragraph.")
	if err != nil {
		t.Fatal(err)
	}

	// New content should appear before ### Sub A1.
	posNew := strings.Index(result, "New paragraph.")
	posSub := strings.Index(result, "### Sub A1")
	if posNew < 0 {
		t.Fatal("result should contain 'New paragraph.'")
	}
	if posSub < 0 {
		t.Fatal("result should still contain '### Sub A1'")
	}
	if posNew > posSub {
		t.Error("appended content should appear BEFORE first child heading")
	}
}

func TestAppendToSection_NoChildren(t *testing.T) {
	text := "# Root\n\n## A\n\nBody A.\n\n## B\n\nContent B.\n"
	result, err := AppendToSection(text, "# Root / ## A", "Appended.")
	if err != nil {
		t.Fatal(err)
	}

	posAppended := strings.Index(result, "Appended.")
	posB := strings.Index(result, "## B")
	if posAppended < 0 || posB < 0 {
		t.Fatal("result should contain both 'Appended.' and '## B'")
	}
	if posAppended > posB {
		t.Error("appended content should appear BEFORE ## B")
	}
}

func TestPrependToSection(t *testing.T) {
	text := "# Root\n\n## A\n\nExisting content.\n\n## B\n\nContent B.\n"
	result, err := PrependToSection(text, "# Root / ## A", "Prepended line.")
	if err != nil {
		t.Fatal(err)
	}

	posPrepended := strings.Index(result, "Prepended line.")
	posExisting := strings.Index(result, "Existing content.")
	posHeading := strings.Index(result, "## A")
	if posPrepended < 0 || posExisting < 0 || posHeading < 0 {
		t.Fatal("result should contain all parts")
	}
	if posPrepended < posHeading {
		t.Error("prepended content should appear AFTER the heading")
	}
	if posPrepended > posExisting {
		t.Error("prepended content should appear BEFORE existing content")
	}
}

func TestInsertAtSection_Before(t *testing.T) {
	text := "# Root\n\n## A\n\nContent A.\n\n## B\n\nContent B.\n"
	result, err := InsertAtSection(text, "# Root / ## B", "before", "## New\n\nNew content.")
	if err != nil {
		t.Fatal(err)
	}

	posNew := strings.Index(result, "## New")
	posB := strings.Index(result, "## B")
	if posNew < 0 || posB < 0 {
		t.Fatal("result should contain both sections")
	}
	if posNew > posB {
		t.Error("inserted section should appear BEFORE ## B")
	}
}

func TestInsertAtSection_After(t *testing.T) {
	text := "# Root\n\n## A\n\nContent A.\n\n## B\n\nContent B.\n"
	result, err := InsertAtSection(text, "# Root / ## A", "after", "## New\n\nNew content.")
	if err != nil {
		t.Fatal(err)
	}

	posA := strings.Index(result, "Content A.")
	posNew := strings.Index(result, "## New")
	posB := strings.Index(result, "## B")
	if posA < 0 || posNew < 0 || posB < 0 {
		t.Fatal("result should contain all sections")
	}
	if posNew < posA {
		t.Error("inserted section should appear AFTER ## A content")
	}
	if posNew > posB {
		t.Error("inserted section should appear BEFORE ## B")
	}
}

func TestInsertAtSection_AfterLast(t *testing.T) {
	text := "# Root\n\n## A\n\nContent A.\n"
	result, err := InsertAtSection(text, "# Root / ## A", "after", "## B\n\nContent B.")
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(result, "## B") {
		t.Error("result should contain new ## B")
	}
	posA := strings.Index(result, "Content A.")
	posB := strings.Index(result, "## B")
	if posB < posA {
		t.Error("## B should appear after Content A.")
	}
}

func TestInsertAtSection_InvalidPosition(t *testing.T) {
	text := "# Root\n## A\n"
	_, err := InsertAtSection(text, "# Root / ## A", "middle", "## X\n")
	if err == nil {
		t.Fatal("expected error for invalid position")
	}
}

// ---------- duplicate path disambiguation ----------

func TestParseHeadings_DuplicateSiblings_Disambiguated(t *testing.T) {
	text := "## A\nbody\n## A\nbody2\n## A\nbody3\n"
	hs := ParseHeadings(text)
	if len(hs) != 3 {
		t.Fatalf("got %d headings, want 3", len(hs))
	}
	want := []string{"## A", "## A [2]", "## A [3]"}
	for i, w := range want {
		if hs[i].Path != w {
			t.Errorf("hs[%d].Path = %q, want %q", i, hs[i].Path, w)
		}
		// Title must NOT carry the suffix — it's part of Path only.
		if hs[i].Title != "A" {
			t.Errorf("hs[%d].Title = %q, want %q (suffix belongs to Path, not Title)", i, hs[i].Title, "A")
		}
	}
}

func TestParseHeadings_DuplicateChildren_Disambiguated(t *testing.T) {
	text := "## P\n### C\n### C\n"
	hs := ParseHeadings(text)
	if len(hs) != 3 {
		t.Fatalf("got %d headings, want 3", len(hs))
	}
	want := []string{"## P", "## P / ### C", "## P / ### C [2]"}
	for i, w := range want {
		if hs[i].Path != w {
			t.Errorf("hs[%d].Path = %q, want %q", i, hs[i].Path, w)
		}
	}
}

func TestParseHeadings_DuplicateUnderNestedRoot_Disambiguated(t *testing.T) {
	text := "# Root\n## A\n# Root\n## A\n"
	hs := ParseHeadings(text)
	if len(hs) != 4 {
		t.Fatalf("got %d headings, want 4", len(hs))
	}
	want := []string{
		"# Root",
		"# Root / ## A",
		"# Root [2]",
		"# Root [2] / ## A",
	}
	for i, w := range want {
		if hs[i].Path != w {
			t.Errorf("hs[%d].Path = %q, want %q (child must inherit parent's [N] suffix)", i, hs[i].Path, w)
		}
	}
}

func TestParseHeadings_SameTitleDifferentParents_NoSuffix(t *testing.T) {
	// Same heading text under different parents must NOT be disambiguated —
	// their full paths are already distinct.
	text := "# X\n## A\n# Y\n## A\n"
	hs := ParseHeadings(text)
	if len(hs) != 4 {
		t.Fatalf("got %d headings, want 4", len(hs))
	}
	want := []string{"# X", "# X / ## A", "# Y", "# Y / ## A"}
	for i, w := range want {
		if hs[i].Path != w {
			t.Errorf("hs[%d].Path = %q, want %q", i, hs[i].Path, w)
		}
	}
}

// ---------- HTML comments suppress heading detection ----------

func TestParseHeadings_SkipHTMLComment(t *testing.T) {
	text := "# Real\n<!--\n## Hidden\n-->\n## After\n"
	hs := ParseHeadings(text)
	if len(hs) != 2 {
		t.Fatalf("got %d headings, want 2: %+v", len(hs), hs)
	}
	if hs[0].Title != "Real" || hs[1].Title != "After" {
		t.Errorf("got titles %q, %q; want %q, %q", hs[0].Title, hs[1].Title, "Real", "After")
	}
}

func TestParseHeadings_SkipHTMLCommentInline(t *testing.T) {
	// Single-line comment between two real headings — only real headings parsed.
	text := "# Before\n<!-- ## inside --> trailing text\n## After\n"
	hs := ParseHeadings(text)
	if len(hs) != 2 {
		t.Fatalf("got %d headings, want 2: %+v", len(hs), hs)
	}
	if hs[0].Title != "Before" || hs[1].Title != "After" {
		t.Errorf("got titles %q, %q; want %q, %q", hs[0].Title, hs[1].Title, "Before", "After")
	}
}

func TestParseHeadings_UnclosedHTMLComment(t *testing.T) {
	// Comment opens and never closes — rest of doc treated as commented.
	text := "# Real\n<!--\n## Hidden\n# AlsoHidden\n"
	hs := ParseHeadings(text)
	if len(hs) != 1 {
		t.Fatalf("got %d headings, want 1 (unclosed comment swallows rest of doc): %+v", len(hs), hs)
	}
	if hs[0].Title != "Real" {
		t.Errorf("got title %q, want %q", hs[0].Title, "Real")
	}
}

// ---------- YAML front-matter suppression ----------

func TestParseHeadings_SkipYAMLFrontMatter(t *testing.T) {
	text := "---\ntitle: x\n# meta comment\n---\n# Real\n"
	hs := ParseHeadings(text)
	if len(hs) != 1 {
		t.Fatalf("got %d headings, want 1: %+v", len(hs), hs)
	}
	if hs[0].Title != "Real" {
		t.Errorf("got title %q, want %q", hs[0].Title, "Real")
	}
}

func TestParseHeadings_NoFrontMatterIfFirstLineNotDash(t *testing.T) {
	// "---" appearing later in a doc is a thematic break, NOT front-matter.
	// Both heading lines should be parsed.
	text := "# Real\n---\n# AlsoReal\n"
	hs := ParseHeadings(text)
	if len(hs) != 2 {
		t.Fatalf("got %d headings, want 2: %+v", len(hs), hs)
	}
	if hs[0].Title != "Real" || hs[1].Title != "AlsoReal" {
		t.Errorf("got titles %q, %q", hs[0].Title, hs[1].Title)
	}
}

func TestParseHeadings_UnclosedFrontMatter(t *testing.T) {
	// Opening "---" with no closing fence — conservatively treat the rest as
	// front-matter (avoids polluting the index with phantom headings).
	text := "---\ntitle: malformed\n# header that should not be parsed\nmore yaml: true\n"
	hs := ParseHeadings(text)
	if len(hs) != 0 {
		t.Errorf("got %d headings, want 0 (malformed front-matter swallows rest of doc): %+v", len(hs), hs)
	}
}

// ---------- Disambiguation must not collide with literal "[N]" titles ----------

// Literal "## A [2]" appears BEFORE the duplicates. The disambiguator must
// skip the [2] suffix (already taken) and pick [3], [4], ... instead.
func TestParseHeadings_DisambiguationVsLiteralBracketsAfter(t *testing.T) {
	text := "## A [2]\n## A\n## A\n"
	hs := ParseHeadings(text)
	if len(hs) != 3 {
		t.Fatalf("got %d headings, want 3", len(hs))
	}
	seen := make(map[string]int)
	for _, h := range hs {
		seen[h.Path]++
	}
	for path, count := range seen {
		if count != 1 {
			t.Errorf("path %q appears %d times, want 1 (collision)", path, count)
		}
	}
}

// Same idea but interleaved: "## A", "## A [2]" (literal), "## A".
// The disambiguator for the third "## A" must skip [2] and pick [3].
func TestParseHeadings_DisambiguationVsLiteralBracketsInterleaved(t *testing.T) {
	text := "## A\n## A [2]\n## A\n"
	hs := ParseHeadings(text)
	if len(hs) != 3 {
		t.Fatalf("got %d headings, want 3", len(hs))
	}
	seen := make(map[string]int)
	for _, h := range hs {
		seen[h.Path]++
	}
	for path, count := range seen {
		if count != 1 {
			t.Errorf("path %q appears %d times, want 1 (collision)", path, count)
		}
	}
}

// ---------- HTML comment edge cases ----------

// Two inline comments on a single line surrounding a real heading.
func TestParseHeadings_MultipleInlineHTMLComments(t *testing.T) {
	text := "<!-- ## A --> ## Real <!-- ## C -->\n"
	hs := ParseHeadings(text)
	if len(hs) != 1 {
		t.Fatalf("got %d headings, want 1: %+v", len(hs), hs)
	}
	if hs[0].Title != "Real" {
		t.Errorf("got title %q, want %q", hs[0].Title, "Real")
	}
}

// Heading on the same line as an unclosed multi-line comment opener.
// "## Real <!-- multi" + closing "-->" + "## After" → both headings parsed.
func TestParseHeadings_HeadingThenUnclosedHTMLComment(t *testing.T) {
	text := "## Real <!-- multi\n-->\n## After\n"
	hs := ParseHeadings(text)
	if len(hs) != 2 {
		t.Fatalf("got %d headings, want 2: %+v", len(hs), hs)
	}
	if hs[0].Title != "Real" {
		t.Errorf("hs[0].Title = %q, want %q", hs[0].Title, "Real")
	}
	if hs[1].Title != "After" {
		t.Errorf("hs[1].Title = %q, want %q", hs[1].Title, "After")
	}
}

// ---------- normalizeAndSplit edge cases ----------

// UTF-8 BOM at start of file must not disable front-matter detection.
func TestParseHeadings_BOMHandling(t *testing.T) {
	text := "\xef\xbb\xbf---\ntitle: foo\n---\n# Real\n" // UTF-8 BOM + front-matter + heading
	hs := ParseHeadings(text)
	if len(hs) != 1 {
		t.Fatalf("got %d headings, want 1 (BOM should not break front-matter): %+v", len(hs), hs)
	}
	if hs[0].Title != "Real" {
		t.Errorf("got title %q, want %q", hs[0].Title, "Real")
	}
}

// Legacy Mac line endings (lone \r) must split into separate lines.
func TestParseHeadings_LoneCarriageReturnLineEndings(t *testing.T) {
	text := "# Title\r## Section\r"
	hs := ParseHeadings(text)
	if len(hs) != 2 {
		t.Fatalf("got %d headings, want 2 (lone CR should split): %+v", len(hs), hs)
	}
	if hs[0].Title != "Title" || hs[1].Title != "Section" {
		t.Errorf("got titles %q, %q; want %q, %q", hs[0].Title, hs[1].Title, "Title", "Section")
	}
}
