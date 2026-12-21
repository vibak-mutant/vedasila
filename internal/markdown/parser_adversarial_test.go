package markdown

import (
	"strings"
	"testing"
)

// Adversarial tests aimed at breaking the assumption that heading_path is
// unambiguous as an opaque lookup key.
//
// The parser builds a Path by joining heading labels with the literal
// separator " / " (space-slash-space) and never escapes user input.
// The hypothesis under test: a heading title containing " / " (or other
// crafted strings) can produce a Path that collides with the Path of a
// genuinely-nested set of headings, breaking exact-match lookup
// (findHeading) and section-replace operations.

// ---------- Helpers ----------

// pathSet returns the set of heading paths produced by ParseHeadings.
func pathSet(t *testing.T, text string) []string {
	t.Helper()
	hs := ParseHeadings(text)
	out := make([]string, 0, len(hs))
	for _, h := range hs {
		out = append(out, h.Path)
	}
	return out
}

// firstHeadingMatching returns the first heading in `headings` whose Path
// equals `path`, or nil if none match.
func firstHeadingMatching(headings []Heading, path string) *Heading {
	for i := range headings {
		if headings[i].Path == path {
			return &headings[i]
		}
	}
	return nil
}

// ---------- Test 1: Title with literal " / " creates a path that mimics nesting ----------

// Hypothesis: A heading "## A / B" produces label "## A / B"; combined with a
// real parent it generates the same path string as a deeper hierarchy.
// Specifically, "# Root\n## A / B" produces path "# Root / ## A / B" — which
// is identical to what a 3-level hierarchy "# Root / ## A / ### B" would yield
// IF the deeper label were "## B"... it isn't (it would be "### B"). So the
// raw collision needs the slash-bearing title to mimic a full label including
// the "##" prefix. See Test 2 for that.
func TestAdversarial_SlashInTitleCreatesAmbiguousLookingPath(t *testing.T) {
	text := "# Root\n## A / B\n"
	headings := ParseHeadings(text)

	if len(headings) != 2 {
		t.Fatalf("got %d headings, want 2", len(headings))
	}
	got := headings[1].Path
	want := "# Root / ## A / B"
	if got != want {
		t.Errorf("path = %q, want %q", got, want)
	}
	// Important observation for downstream tests: this path "looks" like
	// 3 components when split by " / " ("# Root", "## A", "B"), but only 2
	// real headings exist. A naive consumer that splits the path by " / "
	// will be wrong about hierarchy depth.
	splitParts := strings.Split(got, " / ")
	if len(splitParts) != 3 {
		t.Errorf("split path has %d parts, want 3 (for the documented ambiguity)", len(splitParts))
	}
	t.Logf("OBSERVATION: heading_path %q splits into %d parts, but only 2 headings exist", got, len(splitParts))
}

// ---------- Test 2: True collision via crafted title containing full label syntax ----------

// Hypothesis: If a level-3 heading's title literally is "## B", the heading's
// own label becomes "### ## B". Combine with a level-1 parent, the path is
// "# Root / ### ## B". Compare to a 2-level hierarchy "# Root / ## B" with
// some other arrangement... Actually the simplest collision target is:
//
//	doc1: "# Root\n## A / ## B\n" produces "# Root / ## A / ## B"
//	doc2: "# Root\n## A\n## B\n"  produces "# Root / ## A" and "# Root / ## B"
//
// Those don't collide between docs (different lookups). The actual COLLISION
// scenario is when within ONE document the literal-text path equals a real
// hierarchy path. Try:
//
//	"# Root\n## A\n### B\n"        → paths: "# Root", "# Root / ## A",
//	                                 "# Root / ## A / ### B"
//	"# Root\n## A / ### B\n"       → paths: "# Root", "# Root / ## A / ### B"
//
// SAME final path for two SEMANTICALLY DIFFERENT structures across documents
// — meaning if a consumer cached the lookup key from doc1 and applied it to
// doc2, they'd hit a different heading.
//
// Cross-document collisions are out of scope. Disambiguation
// is per-document only. The Heading.Path doc-comment now explicitly forbids
// comparing paths across documents, so this test simply records the current
// behavior for future reference.
func TestAdversarial_CollisionAcrossDocuments(t *testing.T) {
	doc1 := "# Root\n## A\n### B\n"
	doc2 := "# Root\n## A / ### B\n"

	hs1 := ParseHeadings(doc1)
	hs2 := ParseHeadings(doc2)

	// Find the deepest/last heading path in each.
	last1 := hs1[len(hs1)-1].Path
	last2 := hs2[len(hs2)-1].Path

	t.Logf("doc1 last path: %q (level=%d, line=%d)", last1, hs1[len(hs1)-1].Level, hs1[len(hs1)-1].LineStart)
	t.Logf("doc2 last path: %q (level=%d, line=%d)", last2, hs2[len(hs2)-1].Level, hs2[len(hs2)-1].LineStart)

	if last1 == last2 {
		t.Logf("CROSS-DOC COLLISION (paths are scoped to one document): both documents produce path %q", last1)
	} else {
		t.Logf("No collision: %q vs %q", last1, last2)
	}
}

// ---------- Test 3: WITHIN-document collision — two different headings, same path ----------

// Hypothesis: If a parent's title contains a child-mimicking suffix, two
// distinct headings in the same document can share a Path.
//
// Construct: "## A / ### B" as a single level-2 heading produces path
// "## A / ### B". Then add a real "### B" later under "## A"... but that
// "## A" doesn't exist (the slash version doesn't open a "## A" parent).
// Try:
//
//	# Root
//	## A
//	### B          ← path "# Root / ## A / ### B"
//	# Root / ## A / ### B    ← can't, that's invalid heading syntax
//
// Better attempt:
//
//	## A           ← path "## A"
//	### B          ← path "## A / ### B"
//	## A / ### B   ← path "## A / ### B"   ← COLLISION!
//
// Now two different headings have the same Path. findHeading returns the
// FIRST match, so the second is unreachable.
func TestAdversarial_WithinDocumentCollision(t *testing.T) {
	text := "## A\n\nbody A.\n\n### B\n\nbody B.\n\n## A / ### B\n\nbody collision.\n"
	headings := ParseHeadings(text)

	if len(headings) != 3 {
		t.Fatalf("got %d headings, want 3 — markdown:\n%s\nheadings:%+v", len(headings), text, headings)
	}

	// Index 1 is the real "### B" under "## A".
	// Index 2 is the title-with-slash heading "## A / ### B" (level 2).
	pathReal := headings[1].Path  // expected "## A / ### B"
	pathSpoof := headings[2].Path // expected "## A / ### B" (collision)

	t.Logf("heading[1]: level=%d line=%d title=%q path=%q", headings[1].Level, headings[1].LineStart, headings[1].Title, pathReal)
	t.Logf("heading[2]: level=%d line=%d title=%q path=%q", headings[2].Level, headings[2].LineStart, headings[2].Title, pathSpoof)

	if pathReal == pathSpoof {
		t.Errorf("WITHIN-DOCUMENT COLLISION: heading at line %d (level %d, title %q) and heading at line %d (level %d, title %q) share path %q",
			headings[1].LineStart, headings[1].Level, headings[1].Title,
			headings[2].LineStart, headings[2].Level, headings[2].Title,
			pathReal)
	}

	// Demonstrate that findHeading returns the FIRST one — second is unreachable.
	found, err := FindSection(text, pathReal, false)
	if err != nil {
		t.Fatalf("FindSection: %v", err)
	}
	if found.LineStart != headings[1].LineStart {
		t.Errorf("FindSection returned heading at line %d, expected first match at line %d",
			found.LineStart, headings[1].LineStart)
	}
	t.Logf("FindSection unambiguously matched FIRST occurrence at line %d; the level-2 heading at line %d is UNREACHABLE via this path",
		found.LineStart, headings[2].LineStart)
}

// ---------- Test 4: Duplicate sibling headings — disambiguated with [N] suffix ----------

// two siblings with identical title now receive distinct paths
// via the [N] suffix scheme ("## A", "## A [2]"). ReplaceSection on each path
// modifies only the corresponding occurrence.
func TestAdversarial_DuplicateSiblings(t *testing.T) {
	text := "## A\n\nfirst body.\n\n## A\n\nsecond body.\n"
	headings := ParseHeadings(text)

	if len(headings) != 2 {
		t.Fatalf("got %d headings, want 2", len(headings))
	}
	if headings[0].Path == headings[1].Path {
		t.Fatalf("BUG: duplicate sibling paths NOT disambiguated, both are %q", headings[0].Path)
	}
	if headings[0].Path != "## A" {
		t.Errorf("first occurrence should keep base path '## A', got %q", headings[0].Path)
	}
	if headings[1].Path != "## A [2]" {
		t.Errorf("second occurrence should be disambiguated to '## A [2]', got %q", headings[1].Path)
	}

	// Replacing the first path leaves the second body intact.
	result, err := ReplaceSection(text, "## A", "## A\n\nreplaced first.\n")
	if err != nil {
		t.Fatalf("ReplaceSection first: %v", err)
	}
	if !strings.Contains(result, "replaced first.") {
		t.Errorf("first occurrence should have been replaced. Result:\n%s", result)
	}
	if !strings.Contains(result, "second body.") {
		t.Errorf("second occurrence should remain. Result:\n%s", result)
	}
	if strings.Contains(result, "first body.") {
		t.Errorf("first body should have been replaced. Result:\n%s", result)
	}

	// Replacing the second path via its disambiguated key leaves the first body intact.
	result2, err := ReplaceSection(text, "## A [2]", "## A\n\nreplaced second.\n")
	if err != nil {
		t.Fatalf("ReplaceSection second: %v", err)
	}
	if !strings.Contains(result2, "replaced second.") {
		t.Errorf("second occurrence should have been replaced via '## A [2]'. Result:\n%s", result2)
	}
	if !strings.Contains(result2, "first body.") {
		t.Errorf("first occurrence should remain. Result:\n%s", result2)
	}
	if strings.Contains(result2, "second body.") {
		t.Errorf("second body should have been replaced. Result:\n%s", result2)
	}
}

// ---------- Test 5: Duplicate H1 — second occurrence disambiguated ----------

// after "# A → ## B → # A", the second "# A" gets the suffix
// "[2]". Each H1 is uniquely addressable.
func TestAdversarial_DuplicateH1(t *testing.T) {
	text := "# A\n\nfirst.\n\n## B\n\nbody.\n\n# A\n\nsecond.\n"
	headings := ParseHeadings(text)

	t.Logf("headings: %+v", headings)
	paths := pathSet(t, text)
	t.Logf("paths: %v", paths)

	// Each H1 should be addressable.
	if c := countOccurrences(paths, "# A"); c != 1 {
		t.Errorf("expected exactly 1 heading with path '# A' after disambiguation, got %d", c)
	}
	if c := countOccurrences(paths, "# A [2]"); c != 1 {
		t.Errorf("expected exactly 1 heading with disambiguated path '# A [2]', got %d", c)
	}
}

func countOccurrences(paths []string, target string) int {
	n := 0
	for _, p := range paths {
		if p == target {
			n++
		}
	}
	return n
}

// ---------- Test 6: Sibling mimicking child path — disambiguated ----------

// "## A", "### B", "## A / ### B" used to all share path
// "## A / ### B" for hs[1] and hs[2]. Now the third heading (slash-laden
// title) gets "[2]" suffix to make it distinct.
func TestAdversarial_SiblingsWithChildPathMimicry(t *testing.T) {
	text := "## A\n### B\n## A / ### B\n"
	hs := ParseHeadings(text)

	if len(hs) != 3 {
		t.Fatalf("expected 3 headings, got %d: %+v", len(hs), hs)
	}
	t.Logf("paths: 0=%q  1=%q  2=%q", hs[0].Path, hs[1].Path, hs[2].Path)
	if hs[1].Path == hs[2].Path {
		t.Fatalf("BUG: paths still collide, both are %q", hs[1].Path)
	}
	if hs[1].Path != "## A / ### B" {
		t.Errorf("first occurrence (real child) should keep base path, got %q", hs[1].Path)
	}
	if hs[2].Path != "## A / ### B [2]" {
		t.Errorf("second occurrence (slash-mimic) should be '## A / ### B [2]', got %q", hs[2].Path)
	}
}

// ---------- Test 7: Multiple consecutive " / " in title ----------

func TestAdversarial_MultipleSlashesInTitle(t *testing.T) {
	text := "## A / / B\n"
	hs := ParseHeadings(text)
	if len(hs) != 1 {
		t.Fatalf("got %d headings, want 1", len(hs))
	}
	t.Logf("title=%q  path=%q", hs[0].Title, hs[0].Path)
	// Path becomes "## A / / B"; splitting by " / " yields ["## A", "", "B"]
	// — i.e. an empty-string component, which a naive consumer cannot
	// reconstruct.
	parts := strings.Split(hs[0].Path, " / ")
	hasEmpty := false
	for _, p := range parts {
		if p == "" {
			hasEmpty = true
		}
	}
	if !hasEmpty {
		t.Logf("no empty component (path=%q parts=%v)", hs[0].Path, parts)
	} else {
		t.Logf("path splits into a sequence containing an empty-string component: %v", parts)
	}
}

// ---------- Test 8: Title ending with " /" ----------

func TestAdversarial_TrailingSlashInTitle(t *testing.T) {
	text := "## A /\n"
	hs := ParseHeadings(text)
	if len(hs) != 1 {
		t.Fatalf("got %d headings, want 1", len(hs))
	}
	t.Logf("title=%q  path=%q", hs[0].Title, hs[0].Path)
	// Note: "## A /" — TrimRight strips only "#" then " \t". The slash stays.
	// Path = "## A /". Splitting by " / " yields ["## A /"] — single component.
	// No collision danger here in isolation, but combined with a parent,
	// the path "# Root / ## A /" looks like 3 components.
}

// Same idea but combined with parent — does final path " /" cause oddness?
func TestAdversarial_TrailingSlashUnderParent(t *testing.T) {
	text := "# Root\n## A /\n"
	hs := ParseHeadings(text)
	if len(hs) != 2 {
		t.Fatalf("got %d headings, want 2", len(hs))
	}
	t.Logf("paths: %q, %q", hs[0].Path, hs[1].Path)
	// Path = "# Root / ## A /" — splitting by " / " yields ["# Root", "## A", ""]
	parts := strings.Split(hs[1].Path, " / ")
	t.Logf("split: %v (len=%d)", parts, len(parts))
}

// ---------- Test 9: Title starting with " / " ----------

// "## / A" — title is "/ A". Path "## / A". Combined with parent: "# Root / ## / A"
// — splitting by " / " yields ["# Root", "##", "A"], looking like 3 levels
// where the middle is the bizarre token "##".
func TestAdversarial_LeadingSlashInTitle(t *testing.T) {
	text := "# Root\n## / A\n"
	hs := ParseHeadings(text)
	if len(hs) != 2 {
		t.Fatalf("got %d headings, want 2", len(hs))
	}
	t.Logf("titles: %q, %q", hs[0].Title, hs[1].Title)
	t.Logf("paths:  %q, %q", hs[0].Path, hs[1].Path)
}

// ---------- Test 10: Empty heading title — confirm parser invariant ----------

// Per parseHeadingLine: title == "" returns level=0. Verify both "## " and
// "## ##" produce no heading.
func TestAdversarial_EmptyTitleRejected(t *testing.T) {
	cases := []string{
		"## ",
		"##\t",
		"## ##",
		"### ###",
		"## #",
		"## ##\n",
	}
	for _, c := range cases {
		hs := ParseHeadings(c)
		if len(hs) != 0 {
			t.Errorf("input %q: expected 0 headings, got %d: %+v", c, len(hs), hs)
		}
	}
}

// ---------- Test 11: Newline in heading impossible — confirm invariant ----------

// Lines are split on "\n" before parsing, so a heading's title CANNOT
// contain a literal newline. Verified by construction of normalizeAndSplit.
// Test simply documents the invariant and asserts no panic on weird inputs.
func TestAdversarial_NoNewlineInTitle(t *testing.T) {
	// "## A\nB" splits into "## A" and "B" — only "## A" becomes a heading.
	text := "## A\nB\n"
	hs := ParseHeadings(text)
	if len(hs) != 1 || hs[0].Title != "A" {
		t.Errorf("invariant broken: got %+v", hs)
	}
}

// ---------- Test 12: Level skip — # then ### (skipping ##) ----------

// Hypothesis: "# Root" then "### Skipped" — what's the parent path of "### Skipped"?
// The parser uses pure level-based stack popping, so "###" at level 3 DOES NOT
// pop level 1 from stack (3 > 1). Path becomes "# Root / ### Skipped".
// This is fine — not a collision per se. But combined with another doc
// "# Root / ## X / ### Skipped", the paths differ. Still, level-skip
// produces an h3 whose direct parent is h1 — semantically broken hierarchy.
func TestAdversarial_LevelSkip(t *testing.T) {
	text := "# Root\n### Skipped h2\n"
	hs := ParseHeadings(text)
	if len(hs) != 2 {
		t.Fatalf("got %d headings, want 2", len(hs))
	}
	t.Logf("paths: %q, %q", hs[0].Path, hs[1].Path)
	want := "# Root / ### Skipped h2"
	if hs[1].Path != want {
		t.Errorf("path = %q, want %q", hs[1].Path, want)
	}
}

// ---------- Test 13: Level-skip collision via crafted parent title ----------

// Cross-document collisions are out of scope. Within a
// single doc each path is unique, but across docs the same path string can
// refer to structurally different headings. Heading.Path doc-comment now
// explicitly forbids cross-document path comparison.
func TestAdversarial_LevelSkipCollisionAcrossDocs(t *testing.T) {
	doc1 := "# A\n### C\n"
	doc2 := "# A / ### C\n"

	hs1 := ParseHeadings(doc1)
	hs2 := ParseHeadings(doc2)

	last1 := hs1[len(hs1)-1].Path
	last2 := hs2[len(hs2)-1].Path

	t.Logf("doc1 last: %q (level %d)", last1, hs1[len(hs1)-1].Level)
	t.Logf("doc2 last: %q (level %d)", last2, hs2[len(hs2)-1].Level)

	if last1 == last2 {
		t.Logf("CROSS-DOC COLLISION (paths are scoped to one document): both produce %q", last1)
	}
}

// ---------- Test 14: Title containing "## " literal — does parser pick it up? ----------

// "## ## B" — parseHeadingLine sees prefix "## ", level=2, rest=" ## B",
// title after TrimSpace and TrimRight("#"+" \t") = "## B" → wait, TrimRight
// strips trailing # then trailing whitespace, but leading "##" stays.
// Actually after TrimSpace("## B") is "## B"; TrimRight("#") = "## B"
// (last char is "B", no change). So title is "## B".
//
// Then label is "## ## B" — combined with parent "# Root" → path
// "# Root / ## ## B". Split by " / " → 2 components, but the second
// is "## ## B" which looks malformed.
func TestAdversarial_TitleWithHashHashSpace(t *testing.T) {
	text := "# Root\n## ## B\n"
	hs := ParseHeadings(text)
	if len(hs) != 2 {
		t.Fatalf("got %d headings, want 2: %+v", len(hs), hs)
	}
	t.Logf("h2 title=%q  path=%q", hs[1].Title, hs[1].Path)
}

// ---------- Test 15: Title starting with "#" character ----------

// "## # B" — parseHeadingLine: prefix "## ", level=2, rest=" # B".
// After trimspace → "# B"; TrimRight("#") strips trailing # if any (none
// at end), then TrimRight(" \t"). Title becomes "# B".
// Label "## # B" combined with parent → ambiguous-looking path.
func TestAdversarial_TitleStartingWithHash(t *testing.T) {
	text := "# Root\n## # B\n"
	hs := ParseHeadings(text)
	if len(hs) != 2 {
		t.Fatalf("got %d headings, want 2: %+v", len(hs), hs)
	}
	t.Logf("h2 title=%q  path=%q", hs[1].Title, hs[1].Path)
}

// ---------- Test 16: HTML comment containing what looks like headings ----------

// parser tracks <!-- ... --> regions and suppresses heading
// detection inside. The comment-content "## Inside comment" must NOT appear
// in the parsed headings.
func TestAdversarial_HeadingsInHTMLComment(t *testing.T) {
	text := "# Real\n\n<!--\n## Inside comment\n-->\n\n## After\n"
	hs := ParseHeadings(text)
	t.Logf("got %d headings", len(hs))
	for _, h := range hs {
		t.Logf("  title=%q path=%q level=%d", h.Title, h.Path, h.Level)
	}
	if len(hs) != 2 {
		t.Fatalf("expected 2 headings (# Real, ## After), got %d", len(hs))
	}
	if hs[0].Title != "Real" {
		t.Errorf("hs[0].Title = %q, want %q", hs[0].Title, "Real")
	}
	if hs[1].Title != "After" {
		t.Errorf("hs[1].Title = %q, want %q", hs[1].Title, "After")
	}
	for _, h := range hs {
		if strings.Contains(h.Title, "Inside comment") {
			t.Errorf("BUG: '## Inside comment' parsed as heading: %+v", h)
		}
	}
}

// ---------- Test 17: YAML front-matter ----------

// a document starting with "---" enters YAML front-matter mode
// until the next "---" line. Heading-like lines inside (e.g. YAML comments
// beginning with "#") are NOT parsed as headings.
func TestAdversarial_YAMLFrontMatter(t *testing.T) {
	text := "---\ntitle: My Doc\n# header inside frontmatter? no, it's a YAML comment\n---\n\n# Real\n"
	hs := ParseHeadings(text)
	t.Logf("got %d headings", len(hs))
	for _, h := range hs {
		t.Logf("  title=%q path=%q level=%d line=%d", h.Title, h.Path, h.Level, h.LineStart)
	}
	if len(hs) != 1 {
		t.Fatalf("expected 1 heading (# Real), got %d", len(hs))
	}
	if hs[0].Title != "Real" {
		t.Errorf("hs[0].Title = %q, want %q", hs[0].Title, "Real")
	}
}

// ---------- Test 18: Indented headings ----------

func TestAdversarial_IndentedHeading(t *testing.T) {
	text := "    # Indented\n\t## Also code\n    <!--\n    ```\n\n# Real\n"
	hs := ParseHeadings(text)
	if len(hs) != 1 || hs[0].Path != "# Real" {
		t.Errorf("indented code must not add headings or hide the next one: %+v", hs)
	}
}

// ---------- Test 19: Setext headings — supported? ----------

// CommonMark setext headings: text underlined by === or --- become h1/h2.
// This parser only handles ATX. Setext should be silently ignored.
func TestAdversarial_SetextHeadings(t *testing.T) {
	text := "Title\n=====\n\nSubtitle\n--------\n\n# ATX h1\n"
	hs := ParseHeadings(text)
	t.Logf("got %d headings", len(hs))
	for _, h := range hs {
		t.Logf("  title=%q path=%q level=%d line=%d", h.Title, h.Path, h.Level, h.LineStart)
	}
	if len(hs) != 1 {
		t.Errorf("expected only the ATX heading to be parsed (1), got %d", len(hs))
	}
}

// ---------- Test 20: Trailing whitespace after title ----------

// "## Title   " — TrimSpace handles it. Title should be "Title".
// "## Title###" — per CommonMark the closing sequence needs a space before it,
// so the "###" glued to the word is part of the title. Title and path must be
// consistent so get_toc and read_section round-trip.
func TestAdversarial_TrailingWhitespaceAndHashes(t *testing.T) {
	// Only one closing sequence is stripped: in "## Title # ##" the "##" is the
	// closing sequence and the inner "#" stays.
	cases := []struct {
		input string
		want  string
	}{
		{"## Title   \n", "Title"},
		{"## Title###\n", "Title###"},
		{"## Title ###\n", "Title"},
		{"## Title # ##\n", "Title #"},
	}
	for _, c := range cases {
		hs := ParseHeadings(c.input)
		if len(hs) != 1 {
			t.Errorf("input %q: got %d headings, want 1", c.input, len(hs))
			continue
		}
		if hs[0].Title != c.want {
			t.Errorf("input %q: title = %q, want %q", c.input, hs[0].Title, c.want)
		}
		expectedPath := "## " + c.want
		if hs[0].Path != expectedPath {
			t.Errorf("input %q: path = %q, want %q", c.input, hs[0].Path, expectedPath)
		}
	}
}

// ---------- Test 21: Same heading text under different parents (should be DIFFERENT paths) ----------

// Sanity check: this case should NOT collide.
func TestAdversarial_SameTitleDifferentParents(t *testing.T) {
	text := "# A\n## B\n# X\n## B\n"
	hs := ParseHeadings(text)
	if len(hs) != 4 {
		t.Fatalf("got %d headings, want 4: %+v", len(hs), hs)
	}
	if hs[1].Path == hs[3].Path {
		t.Errorf("BUG: same title under different parents collides — both have path %q", hs[1].Path)
	} else {
		t.Logf("OK: %q vs %q (different parents → different paths)", hs[1].Path, hs[3].Path)
	}
}

// ---------- Test 22: Round-trip get_toc → read_section after disambiguation ----------

// paths are now disambiguated. The slash-mimicking heading no
// longer collides with the real child — it gets a "[2]" suffix. Each path
// uniquely addresses one heading, so ReplaceSection by exact path edits only
// the intended occurrence.
func TestAdversarial_RoundTripFailsForCollisions(t *testing.T) {
	text := "## A\nfirst\n### B\nb-body\n## A / ### B\nspoof-body\n"
	hs := ParseHeadings(text)
	t.Logf("headings:")
	for i, h := range hs {
		t.Logf("  [%d] level=%d line=%d title=%q path=%q", i, h.Level, h.LineStart, h.Title, h.Path)
	}

	realChildPath := "## A / ### B"
	spoofPath := "## A / ### B [2]"

	if countOccurrences(pathSet(t, text), realChildPath) != 1 {
		t.Fatalf("expected exactly 1 heading at path %q after disambiguation", realChildPath)
	}
	if countOccurrences(pathSet(t, text), spoofPath) != 1 {
		t.Fatalf("expected exactly 1 heading at disambiguated path %q", spoofPath)
	}

	// Replacing the real child by its base path should NOT touch the spoof.
	res, err := ReplaceSection(text, realChildPath, "### B\n\nNEW B BODY\n")
	if err != nil {
		t.Fatalf("ReplaceSection: %v", err)
	}
	if !strings.Contains(res, "spoof-body") {
		t.Errorf("Replacing real child should leave spoof intact. Result:\n%s", res)
	}
	if strings.Contains(res, "b-body") {
		t.Errorf("Real child body should have been replaced. Result:\n%s", res)
	}

	// Replacing the spoof by its disambiguated path should NOT touch the real child.
	res2, err := ReplaceSection(text, spoofPath, "## A / ### B\n\nNEW SPOOF BODY\n")
	if err != nil {
		t.Fatalf("ReplaceSection spoof: %v", err)
	}
	if !strings.Contains(res2, "b-body") {
		t.Errorf("Real child body should remain when spoof is replaced. Result:\n%s", res2)
	}
	if strings.Contains(res2, "spoof-body") {
		t.Errorf("Spoof body should have been replaced. Result:\n%s", res2)
	}
}

// ---------- Test 23: Cross-document collision via siblings ----------

// Hypothesis: cross-document collisions are widespread. Confirm minimal example.
// doc1 has the literal-slash one-heading version; doc2 has the natural nested version.
func TestAdversarial_CrossDocCollisionMinimal(t *testing.T) {
	doc1 := "## A / ### B\n" // single h2 with weird title
	doc2 := "## A\n### B\n"  // real h2 + h3 nested

	hs1 := ParseHeadings(doc1)
	hs2 := ParseHeadings(doc2)

	if len(hs1) != 1 || len(hs2) != 2 {
		t.Fatalf("setup wrong: hs1=%+v hs2=%+v", hs1, hs2)
	}

	pathDoc1 := hs1[0].Path
	pathDoc2 := hs2[1].Path

	t.Logf("doc1 sole heading path: %q (level %d)", pathDoc1, hs1[0].Level)
	t.Logf("doc2 deepest heading path: %q (level %d)", pathDoc2, hs2[1].Level)

	if pathDoc1 == pathDoc2 {
		t.Logf("CONFIRMED CROSS-DOC COLLISION: both produce %q", pathDoc1)
	} else {
		t.Errorf("expected cross-doc collision, got %q vs %q", pathDoc1, pathDoc2)
	}
}

// ---------- Test 24: Three-level slash mimicry within one document (severe collision) ----------

// "# Root\n## A\n### B\n#### C\n" produces "# Root / ## A / ### B / ### C"... let me check.
// Stack at #### C with parents [Root, A, B] then push [C]; path = join all = "# Root / ## A / ### B / #### C".
// Build a single-line equivalent to collide:
//
//	"# Root / ## A / ### B / #### C"  as a SINGLE level-1 heading title.
//
// Heading is "# Root / ## A / ### B / #### C", path = "# Root / ## A / ### B / #### C".
// COLLISION with the 4-level real path.
func TestAdversarial_DeepHierarchyMimicry(t *testing.T) {
	deepDoc := "# Root\n## A\n### B\n#### C\n"
	flatDoc := "# Root / ## A / ### B / #### C\n"

	deepHs := ParseHeadings(deepDoc)
	flatHs := ParseHeadings(flatDoc)

	deepPath := deepHs[len(deepHs)-1].Path
	flatPath := flatHs[len(flatHs)-1].Path

	t.Logf("4-level real doc deepest path: %q", deepPath)
	t.Logf("1-line spoof doc sole path:    %q", flatPath)

	if deepPath != flatPath {
		t.Errorf("expected deep-mimicry collision, got %q vs %q", deepPath, flatPath)
	}
}

// ---------- Test 25: Disambiguated paths address each occurrence individually ----------

// duplicate sibling paths are disambiguated with [N] suffix.
// Each occurrence is now addressable; DeleteSection on "## A" removes only
// the first, DeleteSection on "## A [2]" removes only the second.
func TestAdversarial_FindHeadingReturnsFirstMatch(t *testing.T) {
	text := "## A\nfirst body\n\n## A\nsecond body\n"
	hs := ParseHeadings(text)
	if len(hs) != 2 {
		t.Fatalf("setup wrong: %+v", hs)
	}
	if hs[0].Path == hs[1].Path {
		t.Fatalf("BUG: paths still collide after disambiguation: %q, %q", hs[0].Path, hs[1].Path)
	}
	if hs[0].Path != "## A" || hs[1].Path != "## A [2]" {
		t.Fatalf("expected paths '## A' and '## A [2]', got %q and %q", hs[0].Path, hs[1].Path)
	}

	// Looking up "## A" returns the first occurrence.
	matched := firstHeadingMatching(hs, "## A")
	if matched == nil {
		t.Fatal("expected a match for '## A'")
	}
	if matched.LineStart != hs[0].LineStart {
		t.Errorf("'## A' should resolve to first occurrence (line %d), got line %d", hs[0].LineStart, matched.LineStart)
	}

	// Looking up "## A [2]" returns the second occurrence.
	matched2 := firstHeadingMatching(hs, "## A [2]")
	if matched2 == nil {
		t.Fatal("expected a match for '## A [2]'")
	}
	if matched2.LineStart != hs[1].LineStart {
		t.Errorf("'## A [2]' should resolve to second occurrence (line %d), got line %d", hs[1].LineStart, matched2.LineStart)
	}

	// DeleteSection on "## A" removes only the first.
	res, err := DeleteSection(text, "## A")
	if err != nil {
		t.Fatalf("DeleteSection '## A': %v", err)
	}
	t.Logf("after delete '## A', document is:\n%s", res)
	if strings.Contains(res, "first body") {
		t.Errorf("first body should have been deleted. Result:\n%s", res)
	}
	if !strings.Contains(res, "second body") {
		t.Errorf("second body should remain. Result:\n%s", res)
	}

	// DeleteSection on "## A [2]" removes only the second.
	res2, err := DeleteSection(text, "## A [2]")
	if err != nil {
		t.Fatalf("DeleteSection '## A [2]': %v", err)
	}
	t.Logf("after delete '## A [2]', document is:\n%s", res2)
	if !strings.Contains(res2, "first body") {
		t.Errorf("first body should remain. Result:\n%s", res2)
	}
	if strings.Contains(res2, "second body") {
		t.Errorf("second body should have been deleted. Result:\n%s", res2)
	}
}

// ---------- Test 26: Paths containing only-slashes look like an empty hierarchy ----------

// Unusual but legal heading title: " /  /  / "  → after TrimSpace becomes "/  /  /".
// Path with parent: "# Root / ## /  /  /". Splitting yields multiple empty
// strings. No actual collision but consumer-side surprises.
func TestAdversarial_PathologicalSlashTitle(t *testing.T) {
	text := "# Root\n## /  /  /\n"
	hs := ParseHeadings(text)
	if len(hs) != 2 {
		t.Fatalf("got %d headings, want 2", len(hs))
	}
	t.Logf("title=%q  path=%q", hs[1].Title, hs[1].Path)
}

// ---------- Test 27: Collision panic check ----------

// Stress tests: nothing should panic on weird input.
func TestAdversarial_NoPanicsOnCrazyInput(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("parser panicked: %v", r)
		}
	}()

	inputs := []string{
		"",
		"#",
		"##",
		"###",
		"#######", // 7 hashes — too many
		"# \n## \n### \n",
		"# /\n",
		"# / / / / / / / / / / / / / / / / /\n",
		"```\n# inside\n", // unclosed fence
		"```\n```\n```\n",
		"~~~\n# h\n```\n# h2\n```\n~~~\n",
		"\x00\x01\x02## maybe\n",
		"\xff\xfe# bom-like\n",
		strings.Repeat("# H\n", 5000), // many duplicate H1s
	}

	for _, inp := range inputs {
		_ = ParseHeadings(inp)
	}
}
