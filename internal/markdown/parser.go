package markdown

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ErrUnbalancedContent is returned by the write functions when the content to
// insert leaves a code fence or an HTML comment open: everything below the
// insertion point would turn into code or comment and its headings would
// disappear from the document.
var ErrUnbalancedContent = errors.New("unbalanced content")

// Heading represents a parsed heading in a Markdown document.
type Heading struct {
	Level int    // 1-6 (number of # characters)
	Title string // heading text without "# " prefix
	// Path is an opaque hierarchy key used for exact-match lookup.
	// Format is implementation-defined and MUST NOT be split, parsed,
	// or compared across documents. Within a single document, duplicates
	// are disambiguated with [N] suffix (e.g. "## A", "## A [2]").
	Path      string
	LineStart int // 0-based line index of the heading line
	LineEnd   int // 0-based, exclusive — first line of next same-or-higher-level section or total line count
}

// Section represents a heading plus its body content.
type Section struct {
	Heading
	Content string // full text of the section (heading line + body)
}

// ParseHeadings scans Markdown text and returns all headings with their
// hierarchical paths and line ranges. Code, comments and blockquotes are
// excluded: a quoted heading cannot safely address a document section.
func ParseHeadings(text string) []Heading {
	_, lines := normalizeAndSplit(text)
	return parseHeadingsFromLines(lines)
}

// BuildTOC returns headings filtered to level <= maxDepth.
func BuildTOC(text string, maxDepth int) []Heading {
	all := ParseHeadings(text)
	if maxDepth <= 0 || maxDepth >= 6 {
		return all
	}
	var filtered []Heading
	for _, h := range all {
		if h.Level <= maxDepth {
			filtered = append(filtered, h)
		}
	}
	return filtered
}

// FindSection finds a section by its heading path and returns its content.
// If includeChildren is false, only the body text before the first child heading is returned.
func FindSection(text string, headingPath string, includeChildren bool) (*Section, error) {
	_, lines := normalizeAndSplit(text)
	headings := parseHeadingsFromLines(lines)

	h, err := findHeading(headings, headingPath)
	if err != nil {
		return nil, err
	}

	end := h.LineEnd
	if !includeChildren {
		for _, other := range headings {
			if other.LineStart > h.LineStart && other.LineStart < h.LineEnd && other.Level > h.Level {
				end = other.LineStart
				break
			}
		}
	}

	content := strings.Join(lines[h.LineStart:end], "\n")
	if end < len(lines) {
		content += "\n"
	}

	return &Section{
		Heading: Heading{
			Level:     h.Level,
			Title:     h.Title,
			Path:      h.Path,
			LineStart: h.LineStart,
			LineEnd:   end,
		},
		Content: content,
	}, nil
}

// ReplaceSection replaces the content of a section identified by headingPath.
// newContent replaces lines [LineStart:LineEnd).
//
// All write functions (ReplaceSection, ReplaceSectionBody, AppendToSection,
// PrependToSection, DeleteSection, InsertAtSection) return the document in its
// original format — BOM, CRLF or LF line breaks, final line break — with
// inserted content converted to it, and refuse content that leaves a code
// fence or HTML comment open with ErrUnbalancedContent.
func ReplaceSection(text string, headingPath string, newContent string) (string, error) {
	format, lines := splitDocument(text)
	headings := parseHeadingsFromLines(lines)

	h, err := findHeading(headings, headingPath)
	if err != nil {
		return "", err
	}
	if err := checkRemoval(lines, h.LineStart, h.LineEnd); err != nil {
		return "", err
	}

	newLines, err := contentLines(newContent)
	if err != nil {
		return "", err
	}

	// Ensure blank line separator between replaced content and the next section.
	if h.LineEnd < len(lines) && strings.TrimSpace(lines[h.LineEnd]) != "" {
		if len(newLines) == 0 || strings.TrimSpace(newLines[len(newLines)-1]) != "" {
			newLines = append(newLines, "")
		}
	}

	result := make([]string, 0, len(lines))
	result = append(result, lines[:h.LineStart]...)
	result = append(result, newLines...)
	result = append(result, lines[h.LineEnd:]...)

	return format.render(result), nil
}

// MissingSubsections reports the nested subsections of the section at
// headingPath that would be lost if the section were replaced with
// newContent: ReplaceSection swaps the whole range including children, so a
// child heading absent from newContent disappears from the document.
//
// A child counts as kept when newContent has a heading with the same title,
// at any level — demoting "### X" to "#### X" moves the text, it does not lose
// it. Duplicate titles are matched by count. A leading heading that repeats the
// section's own heading (same level and title) is the section itself, not a
// kept child. Headings inside code fences and HTML comments do not count,
// consistent with ParseHeadings; newContent is never treated as front matter,
// since ReplaceSection inserts it mid-document. Returned values are the heading
// paths of the missing children in document order; nil means nothing would be
// lost.
func MissingSubsections(text string, headingPath string, newContent string) ([]string, error) {
	_, lines := normalizeAndSplit(text)
	headings := parseHeadingsFromLines(lines)

	h, err := findHeading(headings, headingPath)
	if err != nil {
		return nil, err
	}

	_, newLines := normalizeAndSplit(newContent)
	// The leading empty line keeps content that opens with a "---" thematic
	// break from being mistaken for front matter, which would hide headings.
	found := parseHeadingsFromLines(append([]string{""}, newLines...))
	if len(found) > 0 && found[0].Level == h.Level && found[0].Title == h.Title {
		found = found[1:]
	}
	kept := make(map[string]int)
	for _, nh := range found {
		kept[nh.Title]++
	}

	var missing []string
	for _, other := range headings {
		if other.LineStart <= h.LineStart || other.LineStart >= h.LineEnd {
			continue
		}
		if kept[other.Title] > 0 {
			kept[other.Title]--
			continue
		}
		missing = append(missing, other.Path)
	}
	return missing, nil
}

// ReplaceSectionBody replaces only the section's own text: the lines between
// its heading and its first nested subsection (or the section end when it has
// none). The heading line and every subsection stay untouched.
//
// newBody is body text only. A leading line repeating the section's own
// heading (same level and title) is tolerated and dropped, since callers often
// copy the section from read_section. Any other heading in newBody is an
// error: it would silently become a new subsection or split the section.
func ReplaceSectionBody(text string, headingPath string, newBody string) (string, error) {
	format, lines := splitDocument(text)
	headings := parseHeadingsFromLines(lines)

	h, err := findHeading(headings, headingPath)
	if err != nil {
		return "", err
	}
	// The heading is retained, so an HTML comment crossing this boundary
	// would lose its closing marker and swallow the following sections.
	if err := checkBalanced(lines[:h.LineStart+1], h.LineStart); err != nil {
		return "", fmt.Errorf("cannot replace the body across a comment in the heading: %w", err)
	}

	bodyEnd := h.LineEnd
	for _, other := range headings {
		if other.LineStart > h.LineStart && other.LineStart < h.LineEnd && other.Level > h.Level {
			bodyEnd = other.LineStart
			break
		}
	}

	if err := checkRemoval(lines, h.LineStart, bodyEnd); err != nil {
		return "", err
	}

	_, bodyLines := normalizeAndSplit(newBody)
	bodyLines = trimBlankLines(bodyLines)
	if len(bodyLines) > 0 {
		var first blockScanner
		level, title := first.heading(bodyLines[:1], 0)
		if level == h.Level && title == h.Title {
			if err := first.unclosed(); err != nil {
				return "", fmt.Errorf("cannot remove a repeated heading that opens a comment: %w", err)
			}
			bodyLines = trimBlankLines(bodyLines[1:])
		}
	}
	// Check exactly what will be written. Stripping the repeated heading
	// can otherwise expose a fence previously hidden inside a comment.
	if err := checkBalanced(bodyLines, 0); err != nil {
		return "", err
	}
	// The leading empty line keeps a body that opens with a "---" thematic
	// break from being mistaken for front matter, which would hide headings.
	body := append([]string{""}, bodyLines...)
	if found := parseHeadingsFromLines(body); len(found) > 0 {
		return "", fmt.Errorf("replace_body content must not contain headings, found %q: pass only the text of the section without its heading and subsections", strings.Repeat("#", found[0].Level)+" "+found[0].Title)
	}
	// Reject ambiguous headings now, not on the next edit of this body.
	if err := checkRemoval(body, 0, len(body)); err != nil {
		return "", fmt.Errorf("unsafe replace_body content: %w", err)
	}

	result := make([]string, 0, len(lines)+len(bodyLines)+2)
	result = append(result, lines[:h.LineStart+1]...)
	if len(bodyLines) > 0 {
		result = append(result, "")
		result = append(result, bodyLines...)
	}
	if bodyEnd < len(lines) && strings.TrimSpace(lines[bodyEnd]) != "" {
		result = append(result, "")
	}
	result = append(result, lines[bodyEnd:]...)

	return format.render(result), nil
}

// AppendToSection appends content to the end of a section's body,
// before the first child heading (or at LineEnd if no children).
func AppendToSection(text string, headingPath string, content string) (string, error) {
	format, lines := splitDocument(text)
	headings := parseHeadingsFromLines(lines)

	h, err := findHeading(headings, headingPath)
	if err != nil {
		return "", err
	}

	// Find insertion point: before first child heading, or at LineEnd.
	insertAt := h.LineEnd
	for _, other := range headings {
		if other.LineStart > h.LineStart && other.LineStart < h.LineEnd && other.Level > h.Level {
			insertAt = other.LineStart
			break
		}
	}

	return insertLines(format, lines, h.LineStart, insertAt, content)
}

// PrependToSection inserts content right after the heading line.
func PrependToSection(text string, headingPath string, content string) (string, error) {
	format, lines := splitDocument(text)
	headings := parseHeadingsFromLines(lines)

	h, err := findHeading(headings, headingPath)
	if err != nil {
		return "", err
	}

	return insertLines(format, lines, h.LineStart, h.LineStart+1, content)
}

// DeleteSection removes the section identified by headingPath.
func DeleteSection(text string, headingPath string) (string, error) {
	format, lines := splitDocument(text)
	headings := parseHeadingsFromLines(lines)

	h, err := findHeading(headings, headingPath)
	if err != nil {
		return "", err
	}
	if err := checkRemoval(lines, h.LineStart, h.LineEnd); err != nil {
		return "", err
	}

	result := make([]string, 0, len(lines))
	result = append(result, lines[:h.LineStart]...)
	result = append(result, lines[h.LineEnd:]...)

	return format.render(result), nil
}

// InsertAtSection inserts content before or after the section identified by headingPath.
// position must be "before" or "after".
func InsertAtSection(text string, headingPath string, position string, content string) (string, error) {
	if position != "before" && position != "after" {
		return "", fmt.Errorf("invalid position %q: must be \"before\" or \"after\"", position)
	}

	format, lines := splitDocument(text)
	headings := parseHeadingsFromLines(lines)

	h, err := findHeading(headings, headingPath)
	if err != nil {
		return "", err
	}

	var insertAt int
	if position == "before" {
		insertAt = h.LineStart
	} else {
		insertAt = h.LineEnd
	}

	return insertLines(format, lines, h.LineStart, insertAt, content)
}

// --- internal helpers ---

// normalizeAndSplit normalizes line endings and splits text into lines.
// Strips a leading UTF-8 BOM (Windows-edited Markdown files sometimes carry one,
// which would otherwise break front-matter detection on line 0). Then folds
// CRLF and lone CR into LF — order matters: CRLF first, otherwise the lone-CR
// pass would split each "\r\n" into two empty lines.
func normalizeAndSplit(text string) (string, []string) {
	text = strings.TrimPrefix(text, "\xef\xbb\xbf") // UTF-8 BOM
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	return text, strings.Split(text, "\n")
}

// docFormat records the byte-level traits of a document that normalizeAndSplit
// drops, so the write functions can hand back a file that differs from the
// original only in the edited lines.
type docFormat struct {
	bom             bool   // document started with a UTF-8 BOM
	eol             string // "\r\n" when CRLF dominates, otherwise "\n"
	trailingNewline bool   // document ended with a line break
}

// splitDocument is normalizeAndSplit for the write functions: it also returns
// the document's format. CRLF is kept when CRLF line breaks outnumber bare LF
// ones; lone CR (classic Mac) is not reproduced and comes back as LF.
func splitDocument(text string) (docFormat, []string) {
	format := docFormat{bom: strings.HasPrefix(text, "\xef\xbb\xbf"), eol: "\n"}
	crlf := strings.Count(text, "\r\n")
	if crlf > strings.Count(text, "\n")-crlf {
		format.eol = "\r\n"
	}
	normalized, lines := normalizeAndSplit(text)
	format.trailingNewline = strings.HasSuffix(normalized, "\n")
	return format, lines
}

// render joins edited lines back into a document in the original format.
// A document that ended with a line break keeps it even when the edit touched
// the last section, whose range swallows the final empty line; one that did
// not end with a line break does not gain one from an exposed blank separator.
func (f docFormat) render(lines []string) string {
	out := strings.Join(lines, "\n")
	switch {
	case !f.trailingNewline:
		out = strings.TrimRight(out, "\n")
	case out != "" && !strings.HasSuffix(out, "\n"):
		out += "\n"
	}
	if f.eol != "\n" {
		out = strings.ReplaceAll(out, "\n", f.eol)
	}
	if f.bom {
		out = "\xef\xbb\xbf" + out
	}
	return out
}

// parseHeadingsFromLines is the core parser operating on pre-split lines.
// Code fences and HTML comments are tracked by blockScanner; in addition the
// parser suppresses heading detection inside a YAML front-matter block at the
// very start of the document (--- ... ---).
func parseHeadingsFromLines(lines []string) []Heading {
	type rawHeading struct {
		level     int
		title     string
		lineStart int
	}

	var raw []rawHeading
	var scanner blockScanner

	// YAML front-matter detection: only triggers when line 0 is exactly "---"
	// (after trimming trailing whitespace). Everything up to and including the
	// closing "---" is skipped. If the closing fence is not found, treat the
	// rest of the document as front-matter (conservative — avoids polluting the
	// index with phantom headings from a malformed file).
	frontMatterEnd := -1
	if len(lines) > 0 && strings.TrimRight(lines[0], " \t") == "---" {
		frontMatterEnd = len(lines) - 1 // default: rest of doc treated as front-matter
		for j := 1; j < len(lines); j++ {
			if strings.TrimRight(lines[j], " \t") == "---" {
				frontMatterEnd = j
				break
			}
		}
	}

	for i := range lines {
		// Skip everything inside YAML front-matter (including the fences).
		if i <= frontMatterEnd {
			continue
		}

		level, title := scanner.heading(lines, i)
		if level > 0 {
			raw = append(raw, rawHeading{level: level, title: title, lineStart: i})
		}
	}

	if len(raw) == 0 {
		return nil
	}

	totalLines := len(lines)
	headings := make([]Heading, len(raw))

	for i, r := range raw {
		lineEnd := totalLines
		for j := i + 1; j < len(raw); j++ {
			if raw[j].level <= r.level {
				lineEnd = raw[j].lineStart
				break
			}
		}

		headings[i] = Heading{
			Level:     r.level,
			Title:     r.title,
			LineStart: r.lineStart,
			LineEnd:   lineEnd,
		}
	}

	// Build hierarchical paths and disambiguate duplicates in a single pass.
	//
	// For each heading, compute its provisional label ("## Title"), pop the
	// stack to its parent depth, then build a candidate path. If the same
	// candidate has been seen before, append "[N]" to the label (where N is
	// the occurrence index, starting at 2) and recompute. Push the
	// (possibly-disambiguated) label onto the stack so descendants inherit
	// the suffix in their own paths.
	//
	// Disambiguation key is the FULL candidate path, not just the label —
	// "# X / ## A" and "# Y / ## A" do NOT collide and neither gets a suffix.
	type stackEntry struct {
		level int
		label string
	}
	var stack []stackEntry
	seen := make(map[string]int)

	for i := range headings {
		h := &headings[i]
		label := strings.Repeat("#", h.Level) + " " + h.Title

		for len(stack) > 0 && stack[len(stack)-1].level >= h.Level {
			stack = stack[:len(stack)-1]
		}

		parts := make([]string, 0, len(stack)+1)
		for _, s := range stack {
			parts = append(parts, s.label)
		}
		parts = append(parts, label)
		candidate := strings.Join(parts, " / ")

		if n, ok := seen[candidate]; ok {
			// Keep incrementing N until the synthesized path is genuinely
			// unique. A literal heading whose path already ends in "[N]"
			// (e.g. "## A [2]") would otherwise collide with the first
			// synthetic suffix we'd pick. Both directions are protected:
			// literal-then-duplicates and interleaved orderings.
			base := candidate
			originalLabel := label
			for {
				n++
				suffixedLabel := originalLabel + " [" + strconv.Itoa(n) + "]"
				parts[len(parts)-1] = suffixedLabel
				synthesized := strings.Join(parts, " / ")
				if _, taken := seen[synthesized]; !taken {
					seen[base] = n
					seen[synthesized] = 1
					label = suffixedLabel
					candidate = synthesized
					break
				}
			}
		} else {
			seen[candidate] = 1
		}

		h.Path = candidate
		stack = append(stack, stackEntry{level: h.Level, label: label})
	}

	return headings
}

// blockScanner is the line-by-line state machine for code fences and HTML
// comments, shared by the heading parser and the balance check on content
// being inserted, so both agree on what is code and what is comment.
//
// Fences follow CommonMark §4.5: an opening run of at least three ` or ~
// (a backtick fence's info string must not contain backticks); the block is
// closed only by a run of the same character, at least as long as the opening
// one, with nothing after it. Code fences win over comments: "<!--" inside a
// fence is not a comment marker, and a fence inside a comment is not a fence.
type blockScanner struct {
	fenceChar   byte // '`' or '~' while inside a fence
	fenceLen    int  // length of the opening fence run; 0 = not in a fence
	fenceLine   int  // 0-based line that opened the current fence
	inComment   bool
	commentLine int  // 0-based line that opened the current comment
	afterText   bool // a multiline comment opener followed visible text
	inline      codeSpans
	tag         htmlTag
}

// Track unfinished start tags for the removal guard only. A standalone
// "<!--" can be an attribute value, even several lines after the tag name.
// A quoted '>' does not complete the tag.
type htmlTag struct {
	open      bool
	quote     byte
	ambiguous bool // an apparent comment may have hidden attribute or tag boundaries
}

func (t *htmlTag) consume(line string, i int) {
	ch := line[i]
	switch {
	case !t.open:
		if ch == '<' && i+1 < len(line) {
			next := line[i+1]
			t.open = next >= 'a' && next <= 'z' || next >= 'A' && next <= 'Z'
		}
	case t.quote != 0:
		if ch == t.quote {
			t.quote = 0
		}
	case ch == '"' || ch == '\'':
		t.quote = ch
	case ch == '>':
		t.open = false
	}
}

// next consumes one line and returns its trimmed text outside code fences and
// HTML comments, or "" when nothing on the line is eligible for parsing.
func (s *blockScanner) next(lines []string, n int) string {
	line := lines[n]
	trimmed := strings.TrimSpace(line)

	// Indented text can continue a code span in a paragraph. Consume its
	// closing run without interpreting that line as a heading or fence.
	continued := s.inComment || s.inline.width > 0
	if !continued && (indentedCode(line) || strings.HasPrefix(trimmed, ">")) {
		// A continuation can close one tag and start another. A nested
		// tag can also start on its own indented line in the HTML block.
		if s.fenceLen == 0 && (s.tag.open || indentedCode(line) && strings.Contains(line, "<")) {
			for i := 0; i < len(line); i++ {
				s.tag.consume(line, i)
			}
		}
		return ""
	}
	if s.fenceLen > 0 {
		if ch, length, info := parseFence(trimmed); ch == s.fenceChar && length >= s.fenceLen && info == "" {
			s.fenceChar, s.fenceLen = 0, 0
		}
		return ""
	}
	if !continued {
		if ch, length, _ := parseFence(trimmed); length > 0 {
			s.fenceChar, s.fenceLen, s.fenceLine = ch, length, n
			return ""
		}
		if !s.tag.open && !strings.ContainsAny(line, "<`") {
			return trimmed
		}
	}

	// Keep inline code verbatim in heading paths. Inside a real comment
	// only --> has meaning; continue scanning for further openers after it.
	var out strings.Builder
	start := 0
	for i := 0; i < len(line); {
		switch {
		case s.inComment:
			end := strings.Index(line[i:], "-->")
			if end < 0 {
				i = len(line)
				continue
			}
			i += end + len("-->")
			start = i
			s.inComment = false
		case line[i] == '`':
			i = s.inline.consume(lines, n, i)
		case s.inline.width == 0 && strings.HasPrefix(line[i:], "<!--") && !escaped(line, i):
			// Once attribute text has been skipped as a comment, later
			// quotes and '>' cannot reliably restore the original context.
			s.tag.ambiguous = s.tag.ambiguous || s.tag.open
			out.WriteString(line[start:i])
			out.WriteByte(' ')
			s.inComment, s.commentLine = true, n
			i += len("<!--")
		default:
			if s.inline.width == 0 {
				s.tag.consume(line, i)
			}
			i++
		}
	}
	if s.inComment && s.commentLine == n {
		// Only visible text matters: consecutive block comments may share
		// a line, and backticks inside an earlier comment are inert.
		s.afterText = strings.TrimSpace(out.String()) != ""
	}
	// A continuation line belongs to the previous block. Replacing it
	// would leave the opener above the edit without its closing marker.
	if continued {
		return ""
	}
	if out.Len() == 0 {
		return trimmed
	}
	if !s.inComment {
		out.WriteString(line[start:])
	}
	return strings.TrimSpace(out.String())
}

// Python-Markdown's ATX marker starts in column zero. In particular, an
// indented issue number continuing a list is not a compact H1. Scan first:
// an indented continuation may close code or a comment.
func (s *blockScanner) heading(lines []string, n int) (int, string) {
	trimmed := s.next(lines, n)
	if strings.HasPrefix(lines[n], " ") || strings.HasPrefix(lines[n], "\t") {
		return 0, ""
	}
	return parseHeadingLine(trimmed)
}

func indentedCode(line string) bool {
	left := strings.TrimLeft(line, " ")
	return len(line)-len(left) >= 4 || strings.HasPrefix(left, "\t")
}

func escaped(line string, i int) bool {
	j := i
	for j > 0 && line[j-1] == '\\' {
		j--
	}
	return (i-j)%2 != 0
}

type tickPosition struct{ line, column int }

// A backtick run opens a code span only if a run of exactly that width
// follows in the same paragraph. Index the last run of each width once,
// rather than rescanning the suffix for every unmatched opener.
type codeSpans struct {
	width int // 0 outside code
	end   int // exclusive paragraph boundary
	last  map[int]tickPosition
}

func (c *codeSpans) consume(lines []string, n, i int) int {
	end := tickEnd(lines[n], i)
	width := end - i
	if c.width != 0 {
		if width == c.width {
			c.width = 0
		}
		return end
	}
	if escaped(lines[n], i) {
		return end
	}
	if n >= c.end {
		c.indexParagraph(lines, n)
	}
	if c.last[width] != (tickPosition{n, i}) {
		c.width = width
	}
	return end
}

func (c *codeSpans) indexParagraph(lines []string, start int) {
	c.last = make(map[int]tickPosition)
	c.end = start
	for c.end < len(lines) {
		line := lines[c.end]
		trimmed := strings.TrimSpace(line)
		// Four spaces or a tab cannot interrupt an existing paragraph.
		// Even an indented '#', '>' or fence can be part of the span.
		indented := indentedCode(line)
		heading := !indented && strings.HasPrefix(trimmed, "#")
		if trimmed == "" {
			break
		}
		if c.end > start && !indented {
			_, fence, _ := parseFence(trimmed)
			if heading || fence > 0 || strings.HasPrefix(trimmed, ">") {
				break
			}
		}
		for i := 0; i < len(line); {
			if line[i] != '`' {
				i++
				continue
			}
			end := tickEnd(line, i)
			c.last[end-i] = tickPosition{c.end, i}
			i = end
		}
		c.end++
		if heading {
			break
		}
	}
}

func tickEnd(line string, i int) int {
	for i < len(line) && line[i] == '`' {
		i++
	}
	return i
}

// unclosed reports a code fence or HTML comment still open after the last
// consumed line, wrapped in ErrUnbalancedContent; nil when balanced.
func (s *blockScanner) unclosed() error {
	switch {
	case s.fenceLen > 0:
		return fmt.Errorf("%w: code fence %q opened on line %d is not closed, everything after it would become code: add a closing %q line",
			ErrUnbalancedContent, strings.Repeat(string(s.fenceChar), s.fenceLen), s.fenceLine+1, strings.Repeat(string(s.fenceChar), s.fenceLen))
	case s.inComment:
		return fmt.Errorf("%w: html comment \"<!--\" opened on line %d is not closed, everything after it would become a comment: add \"-->\"",
			ErrUnbalancedContent, s.commentLine+1)
	}
	return nil
}

// parseFence recognizes a code fence line (already trimmed). Returns the fence
// character, the length of the run and the info string after it, or length 0
// when the line is not a fence.
func parseFence(trimmed string) (byte, int, string) {
	if len(trimmed) < 3 || (trimmed[0] != '`' && trimmed[0] != '~') {
		return 0, 0, ""
	}
	ch := trimmed[0]
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, ""
	}
	info := strings.TrimSpace(trimmed[n:])
	if ch == '`' && strings.Contains(info, "`") {
		return 0, 0, "" // "```code```" is inline code, not a fence
	}
	return ch, n, info
}

// checkBalanced scans from a known block boundary to the end of lines.
// A section start skips unrelated front matter and keeps document line numbers.
func checkBalanced(lines []string, start int) error {
	var s blockScanner
	for i := start; i < len(lines); i++ {
		s.next(lines, i)
	}
	return s.unclosed()
}

// Check the range being removed, including sections that end before EOF.
// MkDocs can render a heading between a mid-paragraph "<!--" and a later
// "-->" even though our conservative scanner considers it commented out.
// A real block comment or code example is safe once closed.
func checkRemoval(lines []string, start, end int) error {
	var s blockScanner
	var containers containerGuard
	var hidden hiddenHeadings
	var prose, ambiguousTag bool
	lastHidden := -1
	preEnd := -1
	lines = lines[:end]
	for i := start; i < end; i++ {
		// An indent can belong to a list, tab or admonition. Exempt only
		// the immediate continuation of plain prose, never a new block.
		indented := indentedCode(lines[i])
		example := s.inComment && s.afterText && !ambiguousTag && prose && i == s.commentLine+1 && indented
		text, markers := listContent(strings.TrimSpace(lines[i]))
		inBlock := s.inComment || s.fenceLen > 0
		// A CommonMark README may have ATX headings that MkDocs does not
		// address. Refuse to remove them, but allow compact issue references.
		// One to three spaces also dedent out of any four-column nested fence.
		if !inBlock && i > preEnd && indentedATX(lines[i]) {
			return fmt.Errorf("refusing to remove a possible indented heading on line %d", i+1)
		}
		// A nested list item can interrupt a multiline code span.
		sublist := markers > 0 && containers.depth > 0
		if hidden.active && i > preEnd && !example && (inBlock || s.inline.width == 0 || sublist) {
			hidden.observe(lines[i], text, markers, i-start, inBlock)
		}
		if inBlock && !example {
			if level, _ := parseHeadingLine(text); level > 0 {
				if s.inComment && (s.afterText || ambiguousTag) {
					return fmt.Errorf("%w: possible heading on line %d after an inline comment opener on line %d", ErrUnbalancedContent, i+1, s.commentLine+1)
				}
				lastHidden = i
			}
		} else if !inBlock && i > preEnd && (s.inline.width == 0 || containers.fenceLen > 0 || sublist) {
			if lines[i] == "<pre>" && !s.tag.open && !s.tag.ambiguous && s.inline.width == 0 && containers.fenceLen == 0 {
				if i == start+1 || i > start && strings.TrimSpace(lines[i-1]) == "" {
					preEnd = plainPreEnd(lines, i)
				}
			}
			if err := containers.check(lines[i], text, markers, i+1); err != nil {
				return err
			}
		}
		// Restrict the exception to prose starting with a letter in column
		// one. Carry it across indented lines only within a matched code span.
		if !indented || s.inline.width == 0 {
			first, _ := utf8.DecodeRuneInString(lines[i])
			prose = unicode.IsLetter(first)
		}
		s.next(lines, i)
		// Once a scoped delimiter can be interpreted differently, later
		// openers and closers may also be out of phase. A simple top-level
		// example alone does not require building a second syntax tree.
		if !inBlock && !hidden.active && (containers.fenceLen > 0 || s.fenceLen > 0 && indentColumns(lines[i]) > 0 ||
			containers.depth > 0 && (s.inComment || s.fenceLen > 0)) {
			hidden.active = true
			hidden.depth, hidden.blank = containers.depth, containers.blank
		}
		if s.inComment && s.commentLine == i {
			ambiguousTag = s.tag.ambiguous && !simpleCommentAfterLiteral(lines, start, i)
		}
	}
	if (s.inComment && lastHidden > s.commentLine) || (s.fenceLen > 0 && lastHidden > s.fenceLine) {
		return fmt.Errorf("refusing to remove a possible heading on line %d: %w", lastHidden+1, s.unclosed())
	}
	if err := containers.checkUnclosedFence(); err != nil {
		return err
	}
	return checkHiddenHeadings(lines[start:end], start, hidden.candidates)
}

func indentedATX(line string) bool {
	body := strings.TrimLeft(line, " ")
	n := len(line) - len(body)
	return n >= 1 && n <= 3 && commonMarkATX(body)
}

func commonMarkATX(body string) bool {
	rest := strings.TrimLeft(body, "#")
	n := len(body) - len(rest)
	return n >= 1 && n <= 6 && (rest == "" || rest[0] == ' ' || rest[0] == '\t')
}

// Exempt only an isolated, indented tag fragment followed by a plain,
// closed block comment. A quote, another marker or any tag inside the
// comment makes it unsafe to decide where an HTML attribute ended.
func simpleCommentAfterLiteral(lines []string, start, n int) bool {
	if n < start+4 || lines[n] != "<!--" || strings.TrimSpace(lines[n-1]) != "" ||
		!indentedCode(lines[n-2]) || strings.TrimSpace(lines[n-3]) != "" {
		return false
	}
	literal := strings.TrimSpace(lines[n-2])
	if !strings.HasPrefix(literal, "<") || !(strings.HasSuffix(literal, "=\"") || strings.HasSuffix(literal, "='")) ||
		strings.ContainsAny(literal[1:len(literal)-1], "<>\"'") {
		return false
	}
	for _, line := range lines[n+1:] {
		if line == "-->" {
			return true
		}
		if strings.ContainsAny(line, "<>\"'") {
			return false
		}
	}
	return false
}

// Only exempt list examples in a closed, plain HTML block. Stop at the
// first '<' so a nested tag or an earlier inline close cannot hide a heading.
func plainPreEnd(lines []string, start int) int {
	for i := start + 1; i < len(lines); i++ {
		if lines[i] == "</pre>" {
			return i
		}
		if strings.Contains(lines[i], "<") {
			break
		}
	}
	return -1
}

// listContent strips consecutive list markers ("- 1. # Title") only for
// removal checks. These nested headings are not addressable by heading_path.
func listContent(text string) (string, int) {
	count := 0
	for len(text) > 1 {
		end := 1
		switch text[0] {
		case '-', '*', '+':
		default:
			if text[0] < '0' || text[0] > '9' {
				return text, count
			}
			for end < len(text) && text[end] >= '0' && text[end] <= '9' {
				end++
			}
			if end == len(text) || text[end] != '.' && text[end] != ')' {
				return text, count
			}
			end++
		}
		if end == len(text) || (text[end] != ' ' && text[end] != '\t') {
			break
		}
		text = strings.TrimLeft(text[end:], " \t")
		count++
	}
	return text, count
}

// containerGuard tracks how many four-column indents can belong to lists,
// admonitions or tabs. Further indentation is a code example. This guard
// never adds a section or changes how the document is read.
type containerGuard struct {
	depth, fenceColumns int
	blank               bool
	fenceChar           byte
	fenceLen            int
	hiddenLine          int // 1-based heading candidate in an unclosed nested fence
}

func indentColumns(line string) int {
	columns := 0
	for i := 0; i < len(line); i++ {
		if line[i] == ' ' {
			columns++
		} else if line[i] == '\t' {
			columns += 4 - columns%4
		} else {
			break
		}
	}
	return columns
}

func (g *containerGuard) check(line, text string, markers, number int) error {
	if text == "" {
		g.blank = true
		return nil
	}
	columns := indentColumns(line)
	indent := columns / 4
	if g.fenceLen > 0 && columns < g.fenceColumns {
		if err := g.checkUnclosedFence(); err != nil {
			return err
		}
		g.fenceLen = 0
	}
	if g.fenceLen > 0 {
		ch, width, info := parseFence(text)
		if columns == g.fenceColumns && markers == 0 && ch == g.fenceChar && width == g.fenceLen && info == "" {
			g.fenceLen, g.hiddenLine = 0, 0
		} else if level, _ := parseHeadingLine(text); level > 0 {
			g.hiddenLine = number
		}
		return nil
	}
	if indent > g.depth {
		return nil
	}
	if g.blank || markers > 0 {
		g.depth = indent + markers
	}
	g.blank = false
	if strings.HasPrefix(text, "!!!") || strings.HasPrefix(text, "???") || strings.HasPrefix(text, "===") {
		g.depth = indent + markers + 1
	}
	if indent+markers > 0 {
		if level, _ := parseHeadingLine(text); level > 0 {
			return fmt.Errorf("refusing to remove a possible heading inside a Markdown container on line %d", number)
		}
		if ch, width, info := parseFence(text); width > 0 && simpleFenceInfo(info) {
			g.fenceChar, g.fenceLen, g.fenceColumns = ch, width, columns+4*markers
		}
	}
	return nil
}

// A nested fence with unrecognised options may render as ordinary text.
// Only exempt a plain or language-tagged example from the removal guard.
func simpleFenceInfo(info string) bool {
	for _, r := range info {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("_#.+-", r) {
			return false
		}
	}
	return true
}

func (g *containerGuard) checkUnclosedFence() error {
	if g.hiddenLine != 0 {
		return fmt.Errorf("%w: possible heading on line %d inside an unclosed nested code fence", ErrUnbalancedContent, g.hiddenLine)
	}
	return nil
}

// parseHeadingLine checks if a trimmed line is an ATX heading.
// Returns (level, title) or (0, "") if not a heading.
// Intentionally rejects empty headings like "# " (CommonMark allows them,
// but they are not useful for section addressing).
func parseHeadingLine(trimmed string) (int, string) {
	if !strings.HasPrefix(trimmed, "#") {
		return 0, ""
	}

	level := 0
	for _, ch := range trimmed {
		if ch == '#' {
			level++
		} else {
			break
		}
	}
	if level == 0 || level > 6 {
		return 0, ""
	}

	rest := trimmed[level:]
	if len(rest) == 0 {
		return 0, ""
	}
	// Python-Markdown (MkDocs) accepts both "# Title" and "#Title".
	title := strings.TrimSpace(rest)
	// Strip the optional ATX closing sequence. Per CommonMark it counts only
	// when preceded by a space or tab ("## C#" keeps its "#"), or when the
	// whole title is made of "#" — then the heading is empty.
	if i := strings.LastIndexFunc(title, func(r rune) bool { return r != '#' }); i < 0 {
		title = ""
	} else if i < len(title)-1 && (title[i] == ' ' || title[i] == '\t') {
		title = strings.TrimRight(title[:i], " \t")
	}

	if title == "" {
		return 0, ""
	}

	return level, title
}

// findHeading locates a heading by its path.
func findHeading(headings []Heading, headingPath string) (*Heading, error) {
	if len(headings) == 0 {
		return nil, fmt.Errorf("document has no headings")
	}

	for i := range headings {
		if headings[i].Path == headingPath {
			return &headings[i], nil
		}
	}

	var available []string
	for _, h := range headings {
		available = append(available, h.Path)
	}
	return nil, fmt.Errorf("heading not found: %q\navailable headings:\n  %s", headingPath, strings.Join(available, "\n  "))
}

// insertLines inserts content at a specific line position with blank line
// separators and renders the result in the document's format.
func insertLines(format docFormat, lines []string, sectionStart, insertAt int, content string) (string, error) {
	// Even balanced content can close an existing comment early or be
	// swallowed by an open fence. Check only the prefix up to the edit.
	if err := checkBalanced(lines[:insertAt], sectionStart); err != nil {
		return "", fmt.Errorf("cannot insert inside an open block: %w", err)
	}
	newLines, err := contentLines(content)
	if err != nil {
		return "", err
	}

	// Ensure blank line separator before inserted content.
	if insertAt > 0 && insertAt <= len(lines) && strings.TrimSpace(lines[insertAt-1]) != "" {
		newLines = append([]string{""}, newLines...)
	}
	// Ensure blank line after inserted content if followed by non-blank line.
	if insertAt < len(lines) && strings.TrimSpace(lines[insertAt]) != "" {
		newLines = append(newLines, "")
	}

	result := make([]string, 0, len(lines)+len(newLines))
	result = append(result, lines[:insertAt]...)
	result = append(result, newLines...)
	result = append(result, lines[insertAt:]...)

	return format.render(result), nil
}

// contentLines splits content to be inserted into normalized lines without
// trailing line breaks, rejecting content with an unclosed fence or comment.
func contentLines(content string) ([]string, error) {
	normalized, lines := normalizeAndSplit(content)
	if err := checkBalanced(lines, 0); err != nil {
		return nil, err
	}
	return strings.Split(strings.TrimRight(normalized, "\n"), "\n"), nil
}

// trimBlankLines drops leading and trailing whitespace-only lines.
func trimBlankLines(lines []string) []string {
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}
