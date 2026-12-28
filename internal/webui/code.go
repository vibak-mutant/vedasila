package webui

import (
	"bytes"
	"strings"
	"time"

	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/util"
)

// Fenced code is highlighted on the server with classes, which the content
// policy allows where it forbids inline styles. A lexer is a set of
// backtracking expressions whose cost can grow with the square of the input or
// worse, so only the listed languages are lexed, within the bounds of
// limits.go. A block past one is shown as it is written; no document is refused
// for its code.

// diagramLanguage is the fence which the reader's browser draws.
const diagramLanguage = "mermaid"

// highlightLanguages maps the name after a fence to a lexer.
var highlightLanguages = map[string]string{
	"bash": "bash", "sh": "bash", "shell": "bash", "zsh": "bash",
	"console": "console", "shell-session": "console", "shellsession": "console",
	"yaml": "yaml", "yml": "yaml", "json": "json", "toml": "toml", "ini": "ini", "cfg": "ini",
	"properties": "properties", "xml": "xml", "html": "html", "css": "css",
	"go": "go", "golang": "go", "python": "python", "py": "python", "rust": "rust", "rs": "rust",
	"c#": "csharp", "cs": "csharp", "csharp": "csharp", "java": "java", "kotlin": "kotlin",
	"javascript": "javascript", "js": "javascript", "typescript": "typescript", "ts": "typescript",
	"ruby": "ruby", "rb": "ruby", "lua": "lua", "swift": "swift",
	"sql": "sql", "promql": "promql", "hcl": "hcl", "terraform": "terraform", "tf": "terraform",
	"dockerfile": "dockerfile", "docker": "dockerfile", "nginx": "nginx",
	"powershell": "powershell", "ps1": "powershell", "diff": "diff", "patch": "diff",
	"protobuf": "protobuf", "proto": "protobuf",
}

// fenceLanguage is the language of a fence, also in the braced form of
// PyMdown such as { .yaml title="x" }.
func fenceLanguage(n *ast.FencedCodeBlock, source []byte) []byte {
	language := n.Language(source)
	if rest, braced := bytes.CutPrefix(language, []byte("{")); braced {
		if len(rest) == 0 && n.Info != nil {
			info := n.Info.Segment.Value(source)
			if fields := bytes.Fields(info[1:]); len(fields) > 0 {
				rest = fields[0]
			}
		}
		language = bytes.TrimPrefix(bytes.TrimSuffix(rest, []byte("}")), []byte("."))
	}
	return language
}

// highlighter is what one page has spent on highlighting.
type highlighter struct {
	bytes    int
	deadline time.Time
}

// tokenClass is the class of a token which the style sheet colours, if any.
func tokenClass(t chroma.TokenType) string {
	switch t {
	case chroma.OperatorWord:
		return "k"
	case chroma.NameFunction, chroma.NameClass, chroma.NameBuiltin, chroma.NameDecorator:
		return "nf"
	case chroma.NameTag, chroma.NameAttribute:
		return "nt"
	case chroma.NameVariable, chroma.NameConstant:
		return "nv"
	case chroma.GenericDeleted:
		return "gd"
	case chroma.GenericInserted:
		return "gi"
	case chroma.GenericPrompt, chroma.GenericHeading, chroma.GenericSubheading:
		return "gp"
	}
	switch {
	case t.InSubCategory(chroma.LiteralString):
		return "s"
	case t.InSubCategory(chroma.LiteralNumber):
		return "m"
	case t.InCategory(chroma.Keyword):
		return "k"
	case t.InCategory(chroma.Comment):
		return "c"
	case t.InCategory(chroma.Operator):
		return "o"
	default:
		return ""
	}
}

// highlight returns code as escaped HTML with token classes, or false if it is
// to be shown plain. The text of the result is always that of the code.
func (h *highlighter) highlight(language string, code []byte) (out []byte, ok bool) {
	name, known := highlightLanguages[strings.ToLower(language)]
	if !known || len(code) == 0 || len(code) > maxHighlightBlock || h.bytes+len(code) > maxHighlightPage {
		return nil, false
	}
	if h.deadline.IsZero() {
		h.deadline = time.Now().Add(highlightTime)
	} else if time.Now().After(h.deadline) {
		return nil, false
	}
	lexer := lexers.Get(name)
	if lexer == nil {
		return nil, false
	}
	h.bytes += len(code)
	// A lexer panics on a state it does not know.
	defer func() {
		if recover() != nil {
			out, ok = nil, false
		}
	}()
	source := strings.ReplaceAll(string(code), "\r\n", "\n")
	next, err := lexer.Tokenise(&chroma.TokeniseOptions{State: "root"}, source)
	if err != nil {
		return nil, false
	}
	var b bytes.Buffer
	open := ""
	rest := source
	for token := next(); token != chroma.EOF; token = next() {
		value := token.Value
		// Some lexers end the last line themselves. Compared without joining:
		// a copy of the rest for every token grows with the square of a block.
		if len(value) == len(rest)+1 && value[len(rest)] == '\n' && value[:len(rest)] == rest {
			value = rest
		}
		if !strings.HasPrefix(rest, value) || time.Now().After(h.deadline) {
			return nil, false
		}
		rest = rest[len(value):]
		if value == "" {
			continue
		}
		if class := tokenClass(token.Type); class != open {
			if open != "" {
				b.WriteString("</span>")
			}
			if class != "" {
				b.WriteString(`<span class="` + class + `">`)
			}
			open = class
		}
		b.Write(util.EscapeHTML([]byte(value)))
	}
	if open != "" {
		b.WriteString("</span>")
	}
	if rest != "" {
		return nil, false
	}
	return b.Bytes(), true
}

// codeOf is the content of a code block.
func codeOf(n ast.Node, source []byte) []byte {
	lines := n.Lines()
	size := 0
	for i := range lines.Len() {
		segment := lines.At(i)
		size += segment.Len()
	}
	if size > maxHighlightBlock {
		return nil
	}
	code := make([]byte, 0, size)
	for i := range lines.Len() {
		segment := lines.At(i)
		code = append(code, segment.Value(source)...)
	}
	return code
}

func renderFencedCode(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	n := node.(*ast.FencedCodeBlock)
	language := fenceLanguage(n, source)
	diagram := string(language) == diagramLanguage
	if !entering {
		_, _ = w.WriteString("</code></pre>\n")
		if diagram {
			_, _ = w.WriteString("</figure>\n")
		}
		return ast.WalkContinue, nil
	}
	if diagram {
		// The source stays on the page until the browser has drawn it.
		_, _ = w.WriteString("<figure class=\"diagram\">\n<pre class=\"diagram-source\"><code")
	} else {
		_, _ = w.WriteString("<pre><code")
	}
	if len(language) > 0 {
		_, _ = w.WriteString(` class="language-`)
		html.DefaultWriter.Write(w, language)
		_ = w.WriteByte('"')
	}
	_ = w.WriteByte('>')
	if highlighted := attribute(n, "data-highlight"); highlighted != nil {
		_, _ = w.Write(highlighted)
		return ast.WalkContinue, nil
	}
	lines := n.Lines()
	for i := range lines.Len() {
		segment := lines.At(i)
		html.DefaultWriter.RawWrite(w, segment.Value(source))
	}
	return ast.WalkContinue, nil
}
