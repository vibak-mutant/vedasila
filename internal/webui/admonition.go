package webui

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// Admonitions as Python-Markdown and PyMdown write them: a line starting with
// "!!!", "???" or "???+" and, indented by four columns, their content. The
// question marks make a block which is collapsed, with a plus open at first.

var (
	kindAdmonition      = ast.NewNodeKind("Admonition")
	kindAdmonitionTitle = ast.NewNodeKind("AdmonitionTitle")
)

type admonition struct {
	ast.BaseBlock
	// kind is one of the known classes, never a word of the document.
	kind                  string
	collapsible, expanded bool
}

func (n *admonition) Kind() ast.NodeKind { return kindAdmonition }

func (n *admonition) Dump(source []byte, level int) { ast.DumpHelper(n, source, level, nil, nil) }

// admonitionTitle holds the title of the document, as inline Markdown in its
// lines, or the default one.
type admonitionTitle struct {
	ast.BaseBlock
	standard string
}

func (n *admonitionTitle) Kind() ast.NodeKind { return kindAdmonitionTitle }

func (n *admonitionTitle) Dump(source []byte, level int) { ast.DumpHelper(n, source, level, nil, nil) }

// admonitionKinds maps the types of MkDocs Material to the class of their
// style. Any other type looks like a note.
var admonitionKinds = map[string]string{
	"note": "note", "abstract": "abstract", "summary": "abstract", "tldr": "abstract",
	"info": "info", "todo": "info", "tip": "tip", "hint": "tip", "important": "tip",
	"success": "success", "check": "success", "done": "success",
	"question": "question", "help": "question", "faq": "question",
	"warning": "warning", "caution": "warning", "attention": "warning",
	"failure": "failure", "fail": "failure", "missing": "failure",
	"danger": "danger", "error": "danger", "bug": "bug", "example": "example",
	"quote": "quote", "cite": "quote",
}

// maxAdmonitionTypes is the longest list of types in a header.
const maxAdmonitionTypes = 64

// admonitionHeader is a header line taken apart. A regular expression would
// read every such line too, at many times the cost.
type admonitionHeader struct {
	marker, types []byte
	// titled reports a quoted title, at line[from:to].
	titled   bool
	from, to int
}

func typeByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-'
}

// readAdmonitionHeader reads a whole line: the marker, the types and the title
// in quotes, and nothing else.
func readAdmonitionHeader(line []byte) (h admonitionHeader, ok bool) {
	line = bytes.TrimRight(line, " \t\r\n")
	switch {
	case bytes.HasPrefix(line, []byte("???+")):
		h.marker = line[:4]
	case bytes.HasPrefix(line, []byte("???")), bytes.HasPrefix(line, []byte("!!!")):
		h.marker = line[:3]
	default:
		return h, false
	}
	i := len(h.marker)
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	start := i
	for i < len(line) && (typeByte(line[i]) || i > start && (line[i] == ' ' || line[i] == '\t')) {
		i++
	}
	h.types = bytes.TrimRight(line[start:i], " \t")
	if i == len(line) {
		return h, true
	}
	if line[i] != '"' || i == len(line)-1 || line[len(line)-1] != '"' {
		return h, false
	}
	h.titled, h.from, h.to = true, i+1, len(line)-1
	return h, true
}

type admonitionParser struct{}

func (admonitionParser) Trigger() []byte { return []byte{'!', '?'} }

func (admonitionParser) Open(_ ast.Node, reader text.Reader, pc parser.Context) (ast.Node, parser.State) {
	line, segment := reader.PeekLine()
	pos := pc.BlockOffset()
	if pos < 0 {
		return nil, parser.NoChildren
	}
	header, ok := readAdmonitionHeader(line[pos:])
	if !ok {
		return nil, parser.NoChildren
	}
	var types []string
	if len(header.types) <= maxAdmonitionTypes {
		types = strings.Fields(string(header.types))
	}
	collapsible := header.marker[0] == '?'
	// A type is needed, and only a collapsible block may have a title instead.
	if len(types) == 0 && (len(header.types) > 0 || !collapsible || !header.titled) {
		return nil, parser.NoChildren
	}
	n := &admonition{kind: "note", collapsible: collapsible, expanded: len(header.marker) == 4}
	name := "note"
	if len(types) > 0 {
		name = types[0]
		if kind, known := admonitionKinds[strings.ToLower(name)]; known {
			n.kind = kind
		}
	}
	// The title node, beside what every block is charged.
	budgetOf(pc).charge(2)
	switch {
	case header.titled && header.to > header.from:
		title := &admonitionTitle{}
		start := segment.Start - segment.Padding + pos
		title.Lines().Append(text.NewSegment(start+header.from, start+header.to))
		n.AppendChild(n, title)
	// An empty title removes the title of a block which cannot be collapsed.
	case !header.titled || collapsible:
		n.AppendChild(n, &admonitionTitle{standard: strings.ToUpper(name[:1]) + strings.ToLower(name[1:])})
	}
	reader.AdvanceToEOL()
	return n, parser.HasChildren
}

func (admonitionParser) Continue(_ ast.Node, reader text.Reader, _ parser.Context) parser.State {
	line, _ := reader.PeekLine()
	if util.IsBlank(line) {
		return parser.Continue | parser.HasChildren
	}
	position, padding := util.IndentPosition(line, reader.LineOffset(), 4)
	if position < 0 {
		return parser.Close
	}
	reader.AdvanceAndSetPadding(position, padding)
	return parser.Continue | parser.HasChildren
}

func (admonitionParser) Close(ast.Node, text.Reader, parser.Context) {}

func (admonitionParser) CanInterruptParagraph() bool { return true }

func (admonitionParser) CanAcceptIndentedLine() bool { return false }

func renderAdmonition(w util.BufWriter, _ []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	n := node.(*admonition)
	tag := "div"
	if n.collapsible {
		tag = "details"
	}
	if !entering {
		fmt.Fprintf(w, "</%s>\n", tag)
		return ast.WalkContinue, nil
	}
	fmt.Fprintf(w, `<%s class="admonition %s"`, tag, n.kind)
	if n.expanded {
		_, _ = w.WriteString(" open")
	}
	_, _ = w.WriteString(">\n")
	return ast.WalkContinue, nil
}

func renderAdmonitionTitle(w util.BufWriter, _ []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	tag := "p"
	if parent, ok := node.Parent().(*admonition); ok && parent.collapsible {
		tag = "summary"
	}
	if entering {
		// A default title is made of the characters of a type only.
		fmt.Fprintf(w, `<%s class="admonition-title">%s`, tag, node.(*admonitionTitle).standard)
	} else {
		fmt.Fprintf(w, "</%s>\n", tag)
	}
	return ast.WalkContinue, nil
}
