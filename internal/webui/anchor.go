package webui

import (
	"bytes"
	"fmt"
	"strings"
	"unicode"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// anchorMarker is the line <div id="name"></div>, with which authors keep an old
// address of a section. Only the checked name is taken from the document, the
// element is written anew. Every other raw HTML stays out of the page.
type anchorMarker struct {
	ast.BaseBlock
	// id is empty when something else on the page has the name.
	id string
}

var kindAnchorMarker = ast.NewNodeKind("AnchorMarker")

func (n *anchorMarker) Kind() ast.NodeKind { return kindAnchorMarker }

func (n *anchorMarker) Dump(source []byte, level int) { ast.DumpHelper(n, source, level, nil, nil) }

// markerID returns the name which a whole line sets, if it does nothing else.
func markerID(line []byte) (string, bool) {
	name, ok := bytes.CutPrefix(bytes.TrimRight(line, " \t\r\n"), []byte(`<div id="`))
	if !ok {
		return "", false
	}
	name, ok = bytes.CutSuffix(name, []byte(`"></div>`))
	if !ok || len(name) == 0 || len(name) > maxAliasBytes {
		return "", false
	}
	id := string(name)
	return id, !strings.ContainsFunc(id, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsNumber(r) && !strings.ContainsRune("-_.:", r)
	})
}

// anchorParser runs before the parser of raw HTML, which would take the lines up
// to the next blank one along.
type anchorParser struct{}

func (anchorParser) Trigger() []byte { return []byte{'<'} }

func (anchorParser) Open(_ ast.Node, reader text.Reader, pc parser.Context) (ast.Node, parser.State) {
	line, _ := reader.PeekLine()
	pos := pc.BlockOffset()
	if pos < 0 {
		return nil, parser.NoChildren
	}
	id, ok := markerID(line[pos:])
	if !ok {
		return nil, parser.NoChildren
	}
	// The name and its entry among those of the page.
	budgetOf(pc).charge(2)
	reader.AdvanceToEOL()
	return &anchorMarker{id: id}, parser.NoChildren
}

func (anchorParser) Continue(ast.Node, text.Reader, parser.Context) parser.State {
	return parser.Close
}

func (anchorParser) Close(ast.Node, text.Reader, parser.Context) {}

func (anchorParser) CanInterruptParagraph() bool { return true }

func (anchorParser) CanAcceptIndentedLine() bool { return false }

func renderAnchorMarker(w util.BufWriter, _ []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if id := node.(*anchorMarker).id; entering && id != "" {
		fmt.Fprintf(w, "<div class=\"alias\" id=\"%s\"></div>\n", escape([]byte(id)))
	}
	return ast.WalkContinue, nil
}
