package markdown

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
)

// Only the write guard needs CommonMark container semantics. In particular,
// leaving a list item ends its fence or HTML block. No renderer, extension
// or inline parser is involved, and this tree never supplies MCP paths.
var commonMarkBlocks = parser.NewParser(parser.WithBlockParsers(parser.DefaultBlockParsers()...))

var errBlockLimit = errors.New("refusing edit: Markdown block structure too complex to verify hidden headings")

type hiddenHeading struct {
	line   int
	mkdocs bool // possible ATX after removing the MkDocs list indent
}

// Keep a separate list context for the interpretation in which the
// apparent code block is interrupted. Its contents must not affect the
// normal removal guard after a genuinely closed example.
type hiddenHeadings struct {
	active        bool
	depth         int
	contentIndent int
	blank         bool
	htmlBoundary  bool
	candidates    []hiddenHeading
}

func (h *hiddenHeadings) observe(line, content string, markers, n int, inBlock bool) {
	if content == "" {
		h.blank = true
		return
	}
	columns := indentColumns(line)
	if (inBlock || markers > 0 || columns > 0) && strings.HasPrefix(content, "#") {
		// Python-Markdown removes four columns per container after a
		// blank. A list marker can itself have up to three extra spaces.
		// A parenthesized ordinal starts an item only in CommonMark.
		atStart := columns == 0 || columns == h.contentIndent || (h.blank || h.htmlBoundary) && columns%4 == 0
		if markers > 0 {
			atStart = !strings.Contains(line[:strings.IndexByte(line, '#')], ")")
		}
		mkdocs := columns/4 <= h.depth && atStart
		if len(h.candidates) <= maxHiddenHeadings {
			h.candidates = append(h.candidates, hiddenHeading{n, mkdocs})
		}
	}
	if h.blank || markers > 0 {
		h.contentIndent = min(h.depth, columns/4) * 4
		h.depth = h.contentIndent/4 + markers
	}
	h.blank = false
	// Python-Markdown isolates raw HTML before parsing lists. A single
	// line or void element can start a new paragraph without a blank.
	// Keep the list depth until we see an actual paragraph break.
	h.htmlBoundary = strings.Contains(content, "</") || strings.HasSuffix(content, "/>") ||
		strings.HasSuffix(content, ">") && literalTag(content) == ""
}

// SuperFences needs equal delimiters at the same indentation. A nonblank
// dedent invalidates the entire example, including lines before the exit.
// Only exempt candidate lines once the matching closer has been seen.
func markMkDocsExamples(lines []string, hidden []hiddenHeading, fenced []bool) {
	var ch byte
	var width, columns, first, next, opener int
	for n, line := range lines {
		for next < len(hidden) && hidden[next].line < n {
			next++
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		indent := indentColumns(line)
		c, w, info := parseFence(trimmed)
		if width == 0 {
			if w > 0 && simpleFenceInfo(info) {
				ch, width, columns, first, opener = c, w, indent, next, n
			}
			continue
		}
		if indent < columns {
			width = 0
		} else if indent == columns && ch == c && width == w && info == "" {
			for i := opener; i <= n && i < len(fenced); i++ {
				fenced[i] = true
			}
			for i := first; i < next; i++ {
				hidden[i].mkdocs = false
			}
			width = 0
		}
	}
}

func htmlTagName(line string) string {
	if !strings.HasPrefix(line, "<") || !strings.HasSuffix(line, ">") {
		return ""
	}
	name := line[1 : len(line)-1]
	if i := strings.IndexAny(name, "/ \t\r\n\f"); i >= 0 {
		name = name[:i]
	}
	return name
}

func literalTag(line string) string {
	name := htmlTagName(line)
	switch strings.ToLower(name) {
	case "pre", "script", "style", "textarea", "iframe", "xmp", "noembed", "noframes":
		return name
	}
	return ""
}

// Python's CDATA pattern uses Unicode whitespace, including separators.
const htmlSpace = `[[:space:]\p{Z}\x{85}\x1c-\x1f]*`

// Python-Markdown stops at the first possible terminator, which can be
// earlier than Goldmark's. A different opener inside a literal has no
// effect. Consume the entire token before examining another opener.
var (
	htmlOpen   = regexp.MustCompile(`<!--|<!\[CDATA\[|<\?|<[A-Za-z]`)
	commentEnd = regexp.MustCompile(`--!?>`)
	cdataEnd   = regexp.MustCompile(`\]` + htmlSpace + `\]` + htmlSpace + `>`)
	rawEnd     = regexp.MustCompile(`^</([a-zA-Z]+)\s*>`)
)

// literalBounds returns the exclusive end and whether the token proves
// that Markdown is hidden. Zero means no safe boundary was found.
func literalBounds(src string) (int, bool) {
	switch {
	case strings.HasPrefix(src, "<!--"):
		if end := commentEnd.FindStringIndex(src[4:]); end != nil {
			return 4 + end[1], true
		}
	case strings.HasPrefix(src, "<![CDATA["):
		if end := cdataEnd.FindStringIndex(src[9:]); end != nil {
			return 9 + end[1], true
		}
	case strings.HasPrefix(src, "<?"):
		if end := strings.IndexByte(src, '>'); end >= 0 {
			return end + 1, true
		}
	default:
		tag := htmlTag{open: true}
		for i := 1; i < len(src); i++ {
			if src[i] == '<' {
				// A malformed or quoted attribute can hide a second
				// opener. Do not resume at a guessed end of this tag.
				return 0, false
			}
			tag.consume(src, i)
			if tag.open {
				continue
			}
			name := htmlTagName(src[:i+1])
			// Python-Markdown's void_tags do not open an inline scope,
			// even if a trailing slash is part of an unquoted value.
			switch strings.ToLower(name) {
			case "area", "base", "br", "col", "embed", "hr", "img", "input",
				"link", "meta", "param", "source", "track", "wbr":
				return i + 1, false
			}
			if src[i-1] == '/' {
				// In an unquoted attribute the slash can be part of
				// the value. Neither interpretation proves a literal.
				if i != len(name)+2 && !strings.ContainsRune(" \t\r\n\f\"'", rune(src[i-2])) {
					return 0, false
				}
				return i + 1, false
			}
			// Even an ordinary inline element can keep a comment in
			// paragraph text. Require a complete pair before trusting
			// a subsequent literal. Do not infer nested tag boundaries.
			at := strings.Index(src[i+1:], "</")
			if at < 0 {
				return 0, false
			}
			at += i + 1
			end := rawEnd.FindStringSubmatchIndex(src[at:])
			if end == nil || !strings.EqualFold(src[at+end[2]:at+end[3]], name) {
				// Once the context is ambiguous, apparent openers in
				// the remainder cannot safely authorize another edit.
				return 0, false
			}
			// Other elements never prove a literal themselves.
			switch strings.ToLower(name) {
			case "pre", "script", "style", "textarea":
				return at + end[1], true
			default:
				return at + end[1], false
			}
		}
	}
	return 0, false
}

type htmlLine uint8

const (
	outsideHTML htmlLine = iota
	rootHTML
	literalHTML
)

// Establish the block context before looking for a terminator. A marker
// in quoted code, a list or prose must not consume a later root opener.
// Both cursors move only forward.
func markHTMLLiterals(src string, limit int, offsets []int, roots []htmlLine, fenced []bool) {
	line := 0
	for pos := 0; pos < limit; {
		match := htmlOpen.FindStringIndex(src[pos:limit])
		if match == nil {
			break
		}
		pos += match[0]
		for line+1 < len(offsets) && offsets[line+1] <= pos {
			line++
		}
		if fenced[line] {
			if line+1 == len(offsets) {
				break
			}
			pos = offsets[line+1]
			continue
		}
		indent := pos - offsets[line]
		atStart := indent <= 3 && strings.Trim(src[offsets[line]:pos], " ") == ""
		end := len(src)
		if roots[line] != rootHTML || !atStart {
			// Inline declarations are text in Markdown but can start
			// a new raw block after an HTML element.
			if roots[line] == outsideHTML && !atStart &&
				(strings.HasPrefix(src[pos:], "<![CDATA[") || strings.HasPrefix(src[pos:], "<?")) {
				pos += match[1] - match[0]
				continue
			}
			if src[pos+1] == '!' || src[pos+1] == '?' {
				return
			}
			// A complete inline tag or pair cannot own a later
			// terminator. Never look past this physical line for it.
			end = limit
			if line+1 < len(offsets) {
				end = offsets[line+1] - 1
			}
		}
		length, literal := literalBounds(src[pos:end])
		if length == 0 {
			return
		}
		first := line + 1
		for line+1 < len(offsets) && offsets[line+1] < pos+length {
			line++
			if roots[line] == outsideHTML || fenced[line] {
				return
			}
		}
		if literal {
			for i := first; i <= line; i++ {
				roots[i] = literalHTML
			}
		}
		// A second opener crossed by this token cannot prove a
		// separate literal, even if a later closing tag matches it.
		if htmlOpen.MatchString(src[pos+1 : pos+length]) {
			return
		}
		pos += length
	}
}

// Refuse ambiguous edits if the secondary syntax tree becomes excessive.
// A small source can contain arbitrarily long chains of list/quote markers.
// Report EOF at the next block boundary and discard the incomplete tree.
const (
	maxHiddenHeadings = 1 << 16
	maxBlockLines     = 1 << 17
	maxBlockNodes     = 1 << 16
	maxBlockDepth     = 128
	maxBlockVisits    = 1 << 20
)

type blockScan struct {
	text.Reader
	parser.Context
	blocks  int
	visits  int
	limited bool
}

func (s *blockScan) SetOpenedBlocks(blocks []parser.Block) {
	if len(blocks) > len(s.OpenedBlocks()) {
		s.blocks++
		s.limited = s.limited || len(blocks) > maxBlockDepth || s.blocks > maxBlockNodes
	}
	s.Context.SetOpenedBlocks(blocks)
}

func (s *blockScan) PeekLine() ([]byte, text.Segment) {
	// Deep containers can be revisited on every continuation line.
	s.visits++
	if s.visits > maxBlockVisits {
		s.limited = true
	}
	if s.limited {
		return nil, text.Segment{}
	}
	return s.Reader.PeekLine()
}

func checkHiddenHeadings(lines []string, start int, hidden []hiddenHeading) error {
	if len(hidden) == 0 {
		return nil
	}
	if len(hidden) > maxHiddenHeadings || hidden[len(hidden)-1].line >= maxBlockLines {
		return errBlockLimit
	}
	// Keep the suffix for literal closers. CommonMark needs only the
	// prefix through the last possible ATX.
	prefix := lines[:hidden[len(hidden)-1].line+1]
	fenced := make([]bool, len(prefix))
	markMkDocsExamples(lines, hidden, fenced)
	source := strings.Join(lines, "\n")
	offsets := make([]int, len(prefix))
	for i := 1; i < len(prefix); i++ {
		offsets[i] = offsets[i-1] + len(prefix[i-1]) + 1
	}
	last := len(prefix) - 1
	src := []byte(source[:offsets[last]+len(prefix[last])])
	scan := &blockScan{Reader: text.NewReader(src), Context: parser.NewContext()}
	doc := commonMarkBlocks.Parse(scan, parser.WithContext(scan))
	if scan.limited {
		return errBlockLimit
	}

	// Map node positions to the original physical lines. Goldmark removes
	// indentation and list prefixes when recording block content.
	lineAt := func(pos int) int {
		return sort.Search(len(offsets), func(i int) bool { return offsets[i] > pos }) - 1
	}
	check := func(line int, heading bool) error {
		idx := sort.Search(len(hidden), func(i int) bool { return hidden[i].line >= line })
		if idx < len(hidden) && hidden[idx].line == line && (heading || hidden[idx].mkdocs) {
			return fmt.Errorf("refusing to remove a possible heading on line %d inside a Markdown container", start+line+1)
		}
		return nil
	}
	var roots []htmlLine
	err := ast.Walk(doc, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch node.Kind() {
		case ast.KindBlockquote:
			return ast.WalkSkipChildren, nil
		case ast.KindHTMLBlock:
			// MkDocs can resume Markdown immediately after an element
			// ends, even on the next line of a root CommonMark HTML block.
			// In a list, a blank can also end HTML in other CommonMark
			// implementations irrespective of MkDocs indentation.
			inList := node.Parent().Kind() == ast.KindListItem
			if !inList && roots == nil {
				roots = make([]htmlLine, len(prefix))
			}
			blank := false
			for i := 0; i < node.Lines().Len(); i++ {
				seg := node.Lines().At(i)
				line := lineAt(seg.Start)
				if !inList {
					roots[line] = rootHTML
					continue
				}
				if err := check(line, blank); err != nil {
					return ast.WalkStop, err
				}
				blank = blank || strings.TrimSpace(string(seg.Value(src))) == ""
			}
			// Goldmark stores the closing line separately. It can itself
			// start with an ATX after an earlier MkDocs close.
			if block := node.(*ast.HTMLBlock); block.HasClosure() {
				line := lineAt(block.ClosureLine.Start)
				if inList {
					return ast.WalkContinue, check(line, blank)
				}
				roots[line] = rootHTML
			}
		case ast.KindHeading:
			if err := check(lineAt(node.Pos()), true); err != nil {
				return ast.WalkStop, err
			}
		case ast.KindCodeBlock, ast.KindFencedCodeBlock, ast.KindTextBlock, ast.KindParagraph:
			// MkDocs can interpret exactly four spaces after a blank
			// line as list continuation where CommonMark sees code.
			for i := 0; i < node.Lines().Len(); i++ {
				if err := check(lineAt(node.Lines().At(i).Start), false); err != nil {
					return ast.WalkStop, err
				}
			}
		}
		return ast.WalkContinue, nil
	})
	if err != nil || roots == nil {
		return err
	}
	markHTMLLiterals(source, len(src), offsets, roots, fenced)
	for _, h := range hidden {
		if roots[h.line] == rootHTML && h.mkdocs {
			return check(h.line, false)
		}
	}
	return nil
}
