package webui

import (
	"bytes"
	"errors"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// A document of a few hundred kilobytes can make the Markdown parser run for
// hours, allocate gigabytes or recurse once per level of nesting. These bounds
// are a coarse filter of the constructs known to do so; a document past one is
// shown as source text. All of them are far above what real pages need. They
// are estimates made from outside the parser and do not cover every costly
// input: what keeps the server responsive is parses.go, which runs few parses
// at once and keeps their results.
const (
	// The memory of a parse grows with what the parser allocates, up to some
	// hundreds of bytes for every byte of source. maxNodes counts those
	// objects, each charged before it is made; maxLines bounds the lines, which
	// cost memory in code too. With maxPageBytes they keep two parses at once
	// within the memory limit of the Helm chart.
	maxNodes = 3 << 17
	maxLines = 1 << 18
	// A heading costs far more than other blocks: it is listed twice in the
	// outline of its page.
	maxHeadings = 1 << 12
	// Containers: the depth of the write guard of the markdown package. Every
	// open one is visited, and recorded, on every continuation line.
	maxBlockDepth  = 128
	maxBlockVisits = 1 << 20
	// Nesting of the finished tree, inline content included. Everything after
	// the parser walks it recursively.
	maxTreeDepth = 256
	// Each escaped pipe of a table next to code is compared with every other.
	maxEscapedPipes = 1 << 13
	// Each link definition copies the rest of its paragraph. This is the sum
	// of the squared line counts of the paragraphs which hold definitions.
	maxDefinitionWork = 1 << 24
	// A run of emphasis delimiters which can close looks back through the
	// unmatched ones of its block for its partner. This is the sum of the runs
	// passed on the way; a pair next to each other costs next to nothing.
	maxDelimiterWork = 1 << 24
	// The end of a link may walk every node of its block, when brackets are
	// nested or a delimiter is open. This is the sum of the walked blocks.
	maxBracketWork = 1 << 24
	// The end of a link destination or of a code span is searched in the rest
	// of the block, and a run of tildes which is no strikethrough is read again
	// from each of its characters. This is the sum of the bytes so passed.
	maxSearchWork = 1 << 27
	// The addresses and titles of links are written into the page, those of a
	// definition again at every use and each several times as long once escaped.
	maxLinkBytes = 1 << 20
	// The HTML of a page, which text made of quotes or ampersands grows to
	// several times its source. Ordinary text does not reach this.
	maxPageBytes = 8 << 20
	// Front matter is read as YAML nodes, which take far more memory than text.
	maxFrontMatter = 64 << 10
	// Highlighting, which only changes how code looks: a block or a page past
	// these bounds shows the rest of its code plain. The sizes bound the memory
	// and the markup, the time what a lexer can backtrack on a hostile block.
	maxHighlightBlock = 16 << 10
	maxHighlightPage  = 64 << 10
)

// Opening a search result parses the file as indexing does. Indexing bounds none
// of this, so checkSource applies these bounds before anything is parsed.
const (
	// The indexer keeps a passage for every heading of Markdown and every
	// definition of code. Any line which can be a heading counts as one.
	maxSourceSections = 1 << 14
	// The path of a heading holds the titles above it, and is built for every
	// heading. This is the sum of the paths.
	maxHeadingPathBytes = 4 << 20
	// A section declaration is read again for every heading below it. This is
	// the longest one times the headings.
	maxDeclarationWork = 4 << 20
	// The indexer describes YAML from its parsed nodes, which take some two
	// hundred times its size, document by document.
	maxSourceYAML    = 512 << 10
	maxYAMLDocuments = 256
)

// highlightTime is the most one page is highlighted for. A variable, for tests
// which must not depend on the speed of their machine.
var highlightTime = time.Second

var errTooComplex = errors.New("document too complex to format")

// budget is what one parse has spent. A parser hook has no way to return an
// error, so a spent bound panics with errTooComplex, which parse recovers.
type budget struct {
	nodes, visits                   int
	pipes                           int
	definitions, delimiters, search int
	brackets, links                 int

	// The inline content of the block being parsed.
	block     ast.Node
	unmatched []delimiter
	open      int // brackets which are not closed
}

// delimiter is an unmatched run of emphasis characters.
type delimiter struct {
	char     byte
	opens    bool
	closes   bool
	original int
	left     int
}

// chargeAddress counts a resolved address as it is written into the page: the
// directory of the document and escapes make it far longer than what was
// written. Call it before the tree keeps the address.
func (b *budget) chargeAddress(address string, written int) {
	if len(address) > written {
		b.links += len(address) - written
		exceed(b.links, maxLinkBytes)
	}
}

func exceed(used, limit int) {
	if used > limit {
		panic(errTooComplex)
	}
}

// charge counts objects which the parser is about to allocate.
func (b *budget) charge(nodes int) {
	b.nodes += nodes
	exceed(b.nodes, maxNodes)
}

// addressMarks are found in every address which becomes a link by itself.
var addressMarks = [][]byte{[]byte("@"), []byte("www."), []byte("http:"), []byte("https:"), []byte("ftp:")}

// pageWriter collects the HTML of a page in blocks, so that no buffer is grown
// by copying, and refuses a page past maxPageBytes.
type pageWriter struct {
	blocks [][]byte
	size   int
}

func (w *pageWriter) Write(p []byte) (int, error) {
	if len(p) > maxPageBytes-w.size {
		return 0, errTooComplex
	}
	n := len(p)
	w.size += n
	for len(p) > 0 {
		last := len(w.blocks) - 1
		if last < 0 || len(w.blocks[last]) == cap(w.blocks[last]) {
			w.blocks = append(w.blocks, make([]byte, 0, 64<<10))
			last++
		}
		fits := min(len(p), cap(w.blocks[last])-len(w.blocks[last]))
		w.blocks[last] = append(w.blocks[last], p[:fits]...)
		p = p[fits:]
	}
	return n, nil
}

// page is the collected HTML, in a slice of its own size.
func (w *pageWriter) page() []byte { return bytes.Join(w.blocks, nil) }

// checkSource reports a file which would take time or memory out of proportion
// to its size to index. It only reads the file and keeps nothing.
func checkSource(file string, content []byte) error {
	var starts [][]byte // of the definitions of code
	switch strings.ToLower(path.Ext(file)) {
	case ".yml", ".yaml":
		if len(content) > maxSourceYAML || bytes.Count(content, []byte("\n---")) >= maxYAMLDocuments {
			return errTooComplex
		}
		starts = [][]byte{[]byte("- name:")}
	case ".go":
		starts = [][]byte{[]byte("func "), []byte("type ")}
	case ".py":
		starts = [][]byte{[]byte("def "), []byte("class "), []byte("async def ")}
	}
	lines, definitions := 0, 0
	for rest := content; len(rest) > 0; {
		var line []byte
		line, rest = cutLine(rest)
		lines++
		line = bytes.TrimSpace(line)
		if slices.ContainsFunc(starts, func(start []byte) bool { return bytes.HasPrefix(line, start) }) {
			definitions++
		}
		if lines > maxLines || definitions > maxSourceSections {
			return errTooComplex
		}
	}
	if isMarkdown(file) {
		return checkHeadings(content)
	}
	return nil
}

// cutLine splits off the first line, which ends as markdown.ParseHeadings ends
// lines.
func cutLine(content []byte) (line, rest []byte) {
	end := bytes.IndexAny(content, "\r\n")
	if end < 0 {
		return content, nil
	}
	line, rest = content[:end], content[end+1:]
	if content[end] == '\r' && len(rest) > 0 && rest[0] == '\n' {
		rest = rest[1:]
	}
	return line, rest
}

// headingPaths bounds what a parser builds for the headings of Markdown: the
// path of each one, which holds the titles above it. The titles above a heading
// are taken for the longest of their levels so far, so that the sum holds
// whichever lines a parser leaves out: those of code, comments or front matter.
type headingPaths struct {
	longest      [6]int
	count, bytes int
}

// add counts text if it starts as a heading does.
func (p *headingPaths) add(text []byte) {
	level := len(text) - len(bytes.TrimLeft(text, "#"))
	if level == 0 || level > len(p.longest) {
		return
	}
	p.count++
	p.longest[level-1] = max(p.longest[level-1], len(text))
	for _, title := range p.longest[:level] {
		p.bytes += title
	}
}

func (p *headingPaths) exceeded() bool {
	return p.count > maxSourceSections || p.bytes > maxHeadingPathBytes
}

// checkHeadings applies the bounds of Markdown. Indexing reads its headings in
// two ways, which both must hold: passages are cut at "\n" alone, so that a
// title runs over a bare "\r", while sections are also found after a byte order
// mark and after a comment.
func checkHeadings(content []byte) error {
	var passages headingPaths
	for rest := content; len(rest) > 0; {
		var line []byte
		line, rest, _ = bytes.Cut(rest, []byte("\n"))
		passages.add(bytes.TrimSpace(line))
		if passages.exceeded() {
			return errTooComplex
		}
	}
	var sections headingPaths
	declaration := 0
	for rest := bytes.TrimPrefix(content, []byte("\ufeff")); len(rest) > 0; {
		var line []byte
		line, rest = cutLine(rest)
		text := bytes.TrimSpace(line)
		if bytes.HasPrefix(text, []byte("<!-- kb-section")) {
			declaration = max(declaration, len(line))
		}
		for found := true; found; {
			sections.add(text)
			if sections.exceeded() {
				return errTooComplex
			}
			_, text, found = bytes.Cut(text, []byte("-->"))
			text = bytes.TrimSpace(text)
		}
	}
	if int64(declaration)*int64(sections.count) > maxDeclarationWork {
		return errTooComplex
	}
	return nil
}

// scan charges, before the parse, what no hook sees in time: the lines and the
// links made of bare addresses.
func (b *budget) scan(source []byte) {
	exceed(bytes.Count(source, []byte("\n")), maxLines)
	for _, mark := range addressMarks {
		b.charge(4 * bytes.Count(source, mark))
	}
}

var budgetKey = parser.NewContextKey()

func budgetOf(pc parser.Context) *budget {
	return pc.ComputeIfAbsent(budgetKey, func() any { return &budget{} }).(*budget)
}

// blockBounds is the reader and the context of the block parser, which report
// every new container and every line looked at.
type blockBounds struct {
	text.Reader
	parser.Context
	budget *budget
}

func (b *blockBounds) SetOpenedBlocks(blocks []parser.Block) {
	if len(blocks) > len(b.OpenedBlocks()) {
		b.budget.charge(2) // the block and its text
		exceed(len(blocks), maxBlockDepth)
	}
	b.Context.SetOpenedBlocks(blocks)
}

func (b *blockBounds) PeekLine() ([]byte, text.Segment) {
	// Deep containers are visited again on every continuation line.
	b.budget.visits++
	exceed(b.budget.visits, maxBlockVisits)
	return b.Reader.PeekLine()
}

// inlineMeter runs before the other inline parsers, charges what they are about
// to allocate, counts the work of those whose search for a partner grows with
// the block and parses nothing.
type inlineMeter struct{}

func (inlineMeter) Trigger() []byte { return []byte{'*', '_', '~', '`', '!', '[', ']', '<'} }

func (inlineMeter) Parse(parent ast.Node, block text.Reader, pc parser.Context) ast.Node {
	line, segment := block.PeekLine()
	if len(line) == 0 {
		return nil
	}
	b := budgetOf(pc)
	if b.block != parent {
		b.block, b.unmatched, b.open = parent, b.unmatched[:0], 0
	}
	switch line[0] {
	case '!', '[':
		// The link parser takes the bracket of an image with its mark.
		if line[0] == '[' || len(line) > 1 && line[1] == '[' {
			// The mark of the label, the node which replaces it and the text
			// before it.
			b.charge(3)
			b.open++
		}
	case '<':
		b.charge(3) // a link or raw HTML, its content and the text before it
	case ']':
		b.search += rest(parent, segment)
		exceed(b.search, maxSearchWork)
		if b.open > 0 {
			b.open--
			if b.open > 0 || pc.LastDelimiter() != nil {
				b.brackets += parent.ChildCount()
				exceed(b.brackets, maxBracketWork)
			}
		}
	case '`':
		b.charge(3) // a code span, its text and the text before it
		b.search += rest(parent, segment)
		exceed(b.search, maxSearchWork)
	default:
		b.delimiterRun(line, block.PrecendingCharacter())
	}
	return nil
}

// rest is how much of the block follows.
func rest(parent ast.Node, segment text.Segment) int {
	lines := parent.Lines()
	if lines.Len() == 0 {
		return 0
	}
	return lines.At(lines.Len()-1).Stop - segment.Start
}

// anyDelimiter lets the parser say what a run of characters can do.
type anyDelimiter struct{}

func (anyDelimiter) IsDelimiter(byte) bool                     { return true }
func (anyDelimiter) CanOpenCloser(_, _ *parser.Delimiter) bool { return true }
func (anyDelimiter) OnMatch(int) ast.Node                      { return nil }

// delimiterRun pairs a run with the unmatched ones as the parser will, which
// searches back through them one by one.
func (b *budget) delimiterRun(line []byte, before rune) {
	found := parser.ScanDelimiter(line, before, 1, anyDelimiter{})
	if found == nil {
		return
	}
	// Strikethrough takes a run of one or two tildes, from its start only. It
	// reads any other one to its end at every character, as does this meter.
	if found.Char == '~' && (found.OriginalLength > 2 || before == '~') {
		b.search += found.OriginalLength
		exceed(b.search, maxSearchWork)
		return
	}
	// The delimiter, its text, the text before it and an emphasis for every
	// two characters.
	b.charge(3 + found.OriginalLength/2)
	run := delimiter{char: found.Char, opens: found.CanOpen, closes: found.CanClose,
		original: found.OriginalLength, left: found.OriginalLength}
	for run.closes && run.left > 0 {
		i := len(b.unmatched) - 1
		for i >= 0 && !b.unmatched[i].pairs(run) {
			i--
		}
		b.delimiters += len(b.unmatched) - max(i, 0)
		exceed(b.delimiters, maxDelimiterWork)
		if i < 0 {
			break
		}
		use := 1
		if b.unmatched[i].left >= 2 && run.left >= 2 {
			use = 2
		}
		run.left -= use
		// What the pair encloses can no longer match.
		if b.unmatched[i].left -= use; b.unmatched[i].left > 0 {
			i++
		}
		b.unmatched = b.unmatched[:i]
	}
	// A run which can do neither stays in the way of the later ones too.
	if run.left > 0 && (run.opens || !run.closes) {
		b.unmatched = append(b.unmatched, run)
	}
}

// pairs is the matching rule of CommonMark.
func (d delimiter) pairs(closer delimiter) bool {
	if d.char != closer.char || !d.opens {
		return false
	}
	return !d.closes && !closer.opens ||
		(d.original+closer.original)%3 != 0 || closer.original%3 == 0
}

// boundedDefinitions guards the transformer of link reference definitions.
type boundedDefinitions struct{ parser.ParagraphTransformer }

// It is also the first to see the lines of a paragraph, each of which the inline
// parser makes a text of.
func (t boundedDefinitions) Transform(node *ast.Paragraph, reader text.Reader, pc parser.Context) {
	if lines := node.Lines(); lines.Len() > 0 {
		b := budgetOf(pc)
		b.charge(lines.Len())
		first := lines.At(0)
		if bytes.HasPrefix(util.TrimLeftSpace(first.Value(reader.Source())), []byte("[")) {
			// A definition is a node, a reference and an entry of their map.
			b.charge(2 * lines.Len())
			b.definitions += lines.Len() * lines.Len()
			exceed(b.definitions, maxDefinitionWork)
		}
	}
	t.ParagraphTransformer.Transform(node, reader, pc)
}

// boundedTables guards the transformer which makes tables of paragraphs.
type boundedTables struct{ parser.ParagraphTransformer }

func (t boundedTables) Transform(node *ast.Paragraph, reader text.Reader, pc parser.Context) {
	lines := node.Lines()
	columns, pipes := 0, 0
	for i := range lines.Len() {
		segment := lines.At(i)
		line := segment.Value(reader.Source())
		if bytes.IndexByte(line, '`') >= 0 {
			pipes += bytes.Count(line, []byte(`\|`))
		}
		if i > 0 && delimiterRow(line) {
			columns = max(columns, bytes.Count(line, []byte("|"))+1)
		}
	}
	if columns > 0 {
		b := budgetOf(pc)
		// A short row is filled up to the width of the header: each cell and
		// its text.
		b.charge(2 * columns * lines.Len())
		b.pipes += pipes
		exceed(b.pipes, maxEscapedPipes)
	}
	t.ParagraphTransformer.Transform(node, reader, pc)
}

// delimiterRow reports a line which can separate a table header from its rows.
func delimiterRow(line []byte) bool {
	return bytes.IndexByte(line, '-') >= 0 &&
		!slices.ContainsFunc(line, func(c byte) bool { return !util.IsSpace(c) && c != '-' && c != '|' && c != ':' })
}

// boundedDepth refuses a tree which is too deep to walk. It runs before every
// other transformer and does not recurse itself.
type boundedDepth struct{}

func (boundedDepth) Transform(doc *ast.Document, _ text.Reader, _ parser.Context) {
	depth := 1
	for node := doc.FirstChild(); node != nil; {
		exceed(depth, maxTreeDepth)
		if child := node.FirstChild(); child != nil {
			node, depth = child, depth+1
			continue
		}
		for node.NextSibling() == nil && depth > 1 {
			node, depth = node.Parent(), depth-1
		}
		node = node.NextSibling()
	}
}
