package webui

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
	"golang.org/x/text/unicode/norm"
	"gopkg.in/yaml.v3"

	"github.com/vibak-mutant/vedasila/internal/yamlsafe"
)

// Rendering is the boundary between repository content and the browser. Raw
// HTML is dropped by leaving goldmark in its safe mode, and every link and
// image destination is rewritten or removed by the transformer below. Extend
// the set of constructs in newMarkdown.

// heading is one entry of a page outline.
type heading struct {
	Level int
	Text  string
	ID    string
	// Line is the zero-based line of the heading in the source file.
	Line int
}

// linker turns references written in one document into interface URLs.
type linker struct {
	// dir is the repository-relative directory of the rendered document and
	// root the configured path of the source.
	dir, root string
	// client is the folder of the client in a shared repository, empty for the
	// whole of it. Its documents address each other as if it were a repository.
	client string
	// page addresses a document or directory by its path relative to root.
	page func(rel string, directory bool) string
	// image addresses a picture of the source. Nil for a source without files.
	image func(rel string) string
	// extensions are those of the documents which the source serves, all when
	// empty.
	extensions []string
	// folders are the folders below root which are named like an attachment.
	folders map[string]bool
}

type renderContext struct {
	links linker
	// anchorLabel names the permanent link of a section.
	anchorLabel string
	lineOffset  int
	headings    []heading
	// diagrams reports that the page holds a diagram to draw.
	diagrams bool
	// highlighted are the code blocks which carry highlighted HTML.
	highlighted []ast.Node
}

var renderContextKey = parser.NewContextKey()

type markdownRenderer struct{ md goldmark.Markdown }

// newMarkdown builds the parser from its parts, so that the costly ones run
// within the bounds of limits.go. Tables are what extension.Table registers.
func newMarkdown() markdownRenderer {
	p := parser.NewParser(
		parser.WithBlockParsers(append(parser.DefaultBlockParsers(),
			util.Prioritized(admonitionParser{}, 750), util.Prioritized(anchorParser{}, 850))...),
		parser.WithInlineParsers(append(parser.DefaultInlineParsers(), util.Prioritized(inlineMeter{}, 0))...),
		parser.WithParagraphTransformers(
			util.Prioritized(boundedDefinitions{parser.LinkReferenceParagraphTransformer}, 100),
			util.Prioritized(boundedTables{extension.NewTableParagraphTransformer()}, 200),
		),
		parser.WithASTTransformers(
			util.Prioritized(boundedDepth{}, -1),
			util.Prioritized(extension.NewTableASTTransformer(), 0),
			util.Prioritized(transformer{}, 500),
		),
	)
	md := goldmark.New(
		goldmark.WithParser(p),
		goldmark.WithExtensions(extension.Strikethrough, extension.TaskList, extension.Linkify),
		goldmark.WithRendererOptions(renderer.WithNodeRenderers(
			util.Prioritized(nodeRenderer{}, 100),
			// Alignment as an attribute: the content policy forbids inline styles.
			util.Prioritized(extension.NewTableHTMLRenderer(extension.WithTableCellAlignMethod(extension.TableCellAlignAttribute)), 500),
		)),
	)
	return markdownRenderer{md: md}
}

// parse builds the tree of a document within the bounds.
func (m markdownRenderer) parse(source []byte, rc *renderContext) (body []byte, node ast.Node, err error) {
	// A panic of the parser becomes an error, without the value, which can
	// quote the document.
	defer func() {
		switch recover() {
		case nil:
		case errTooComplex:
			err = errTooComplex
		default:
			err = errors.New("markdown parser panicked")
		}
	}()
	body, skipped := stripFrontMatter(source)
	rc.lineOffset = skipped
	spent := &budget{}
	spent.scan(body)
	bounds := &blockBounds{Reader: text.NewReader(body), Context: parser.NewContext(), budget: spent}
	bounds.Set(renderContextKey, rc)
	bounds.Set(budgetKey, bounds.budget)
	return body, m.md.Parser().Parse(bounds, parser.WithContext(bounds)), nil
}

// render returns the HTML of a document and its outline.
func (m markdownRenderer) render(source []byte, rc *renderContext) (out []byte, err error) {
	body, node, err := m.parse(source, rc)
	if err != nil {
		return nil, err
	}
	defer func() {
		if recover() != nil {
			out, err = nil, errors.New("markdown renderer panicked")
		}
	}()
	var page pageWriter
	err = m.md.Renderer().Render(&page, body, node)
	if errors.Is(err, errTooComplex) && len(rc.highlighted) > 0 {
		// The markup of highlighting must not refuse a page which fits plain.
		for _, n := range rc.highlighted {
			n.SetAttributeString("data-highlight", nil)
		}
		page = pageWriter{}
		err = m.md.Renderer().Render(&page, body, node)
	}
	if err != nil {
		return nil, err
	}
	return page.page(), nil
}

// maxTitleRunes is the longest name of a page, in characters. A heading can be
// as long as its file, and the name of a page is kept and repeated in the tree,
// the breadcrumbs and the window title.
const maxTitleRunes = 200

// pageTitle is the name of a page: its first level one heading, cut if long.
// The heading in the text of the page stays whole.
func pageTitle(headings []heading) string {
	for _, h := range headings {
		if h.Level == 1 && h.Text != "" {
			return shortTitle(h.Text)
		}
	}
	return ""
}

func shortTitle(title string) string {
	runes := 0
	for i := range title {
		if runes == maxTitleRunes {
			return strings.TrimRightFunc(title[:i], unicode.IsSpace) + "…"
		}
		runes++
	}
	// A copy: the heading can be a part of a far larger text, which a kept name
	// would hold in memory.
	return strings.Clone(title)
}

// stripFrontMatter removes a leading YAML mapping, which is page metadata, and
// reports how many lines it took.
func stripFrontMatter(source []byte) ([]byte, int) {
	source = bytes.TrimPrefix(source, []byte("\ufeff"))
	first, rest, found := bytes.Cut(source, []byte("\n"))
	if !found || string(bytes.TrimRight(first, "\r")) != "---" {
		return source, 0
	}
	offset, lines := 0, 1
	for offset < len(rest) && offset <= maxFrontMatter {
		line, _, _ := bytes.Cut(rest[offset:], []byte("\n"))
		next := min(offset+len(line)+1, len(rest))
		lines++
		if marker := string(bytes.TrimRight(line, "\r")); marker == "---" || marker == "..." {
			if !isMetadata(rest[:offset]) {
				return source, 0
			}
			return rest[next:], lines
		}
		offset = next
	}
	return source, 0
}

// isMetadata reports an empty block or a YAML mapping without a repeated key.
// Only the nodes are parsed: decoding compares every key with every other one
// and collects an error for each equal pair.
func isMetadata(block []byte) bool {
	document, err := yamlsafe.Parse(block)
	if err != nil {
		return false
	}
	if len(document.Content) == 0 {
		return true
	}
	root := document.Content[0]
	if root.Kind != yaml.MappingNode {
		return root.ShortTag() == "!!null"
	}
	type key struct {
		kind  yaml.Kind
		value string
	}
	seen := make(map[key]bool, len(root.Content)/2)
	for i := 0; i < len(root.Content); i += 2 {
		k := key{root.Content[i].Kind, root.Content[i].Value}
		if seen[k] {
			return false
		}
		seen[k] = true
	}
	return true
}

type transformer struct{}

func (transformer) Transform(doc *ast.Document, reader text.Reader, pc parser.Context) {
	rc, ok := pc.Get(renderContextKey).(*renderContext)
	if !ok {
		return
	}
	source := reader.Source()
	spent := budgetOf(pc)
	var headings []*ast.Heading
	var markers []*anchorMarker
	var tables []ast.Node
	var fences []*ast.FencedCodeBlock
	_ = ast.Walk(doc, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := node.(type) {
		case *ast.Heading:
			headings = append(headings, n)
		case *anchorMarker:
			markers = append(markers, n)
		case *extast.Table:
			tables = append(tables, n)
		case *ast.FencedCodeBlock:
			fences = append(fences, n)
		case *ast.Link:
			written := len(n.Destination)
			spent.links += written + len(n.Title)
			exceed(spent.links, maxLinkBytes)
			if file := rc.links.attachment(n.Destination); file != "" {
				n.SetAttributeString("data-file", []byte(file))
				n.Destination = nil
				break
			}
			address := rc.links.resolve(n.Destination)
			spent.chargeAddress(address, written)
			n.Destination = []byte(address)
		case *ast.Image:
			written := len(n.Destination)
			spent.links += written + len(n.Title)
			exceed(spent.links, maxLinkBytes)
			address := rc.links.resolveImage(n.Destination)
			spent.chargeAddress(address, written)
			if address == "" {
				// Without a description the reference itself is shown.
				n.SetAttributeString("data-source", n.Destination)
			}
			n.Destination = []byte(address)
		}
		return ast.WalkContinue, nil
	})

	exceed(len(headings), maxHeadings)

	nameSections(headings, markers, source, rc)

	var highlight highlighter
	for _, n := range fences {
		language := string(fenceLanguage(n, source))
		if language == diagramLanguage {
			rc.diagrams = true
			continue
		}
		if out, ok := highlight.highlight(language, codeOf(n, source)); ok {
			n.SetAttributeString("data-highlight", out)
			rc.highlighted = append(rc.highlighted, n)
		}
	}

	for _, table := range tables {
		wrap := &tableWrap{}
		table.Parent().ReplaceChild(table.Parent(), table, wrap)
		wrap.AppendChild(wrap, table)
	}
}

// nameSections gives every heading its identifier and the further anchors it
// answers to, and collects the outline. Links written for MkDocs come first: the
// identifiers which MkDocs would give are settled for all headings before any
// other form, and no other form takes one of them from its heading. A marker
// takes no identifier and no MkDocs form from a heading, and of equal markers
// the first one counts.
func nameSections(headings []*ast.Heading, markers []*anchorMarker, source []byte, rc *renderContext) {
	used := make(map[string]bool) // the identifiers of the page
	explicit := make([]string, len(headings))
	// MkDocs reserves the identifiers which headings set before it makes any.
	mkdocs := make(map[string]bool)
	for i, n := range headings {
		if id := stripAttributes(n, source); id != "" {
			explicit[i], used[id], mkdocs[id] = id, true, true
		}
	}
	// names holds the MkDocs identifier of each heading which sets none, and
	// owner the heading of each such identifier.
	names := make([]string, len(headings))
	owner := make(map[string]int)
	numbers := make(map[suffix]int)
	for i, n := range headings {
		if explicit[i] == "" {
			// MkDocs keeps the description of a picture in an attribute, so
			// it is no part of the text which names the section.
			names[i] = uniqueMkDocsID(mkdocsSlug(strings.TrimSpace(plainText(n, source, false))), mkdocs, numbers)
			owner[names[i]] = i
		}
	}

	ids := make([]string, len(headings))
	suffixes := make(map[string]int)
	line, counted := rc.lineOffset, 0
	for i, n := range headings {
		title := strings.TrimSpace(plainText(n, source, true))
		id := explicit[i]
		if id == "" {
			id = uniqueID(slug(title), func(candidate string) bool {
				j, owned := owner[candidate]
				return used[candidate] || owned && j != i
			}, suffixes)
			used[id] = true
		}
		ids[i] = id
		n.SetAttributeString("id", []byte(id))
		if rc.anchorLabel != "" {
			n.SetAttributeString("data-label", []byte(rc.anchorLabel))
		}
		if lines := n.Lines(); lines.Len() > 0 {
			start := lines.At(0).Start
			line += bytes.Count(source[counted:start], []byte("\n"))
			counted = start
		}
		rc.headings = append(rc.headings, heading{Level: n.Level, Text: title, ID: id, Line: line})
	}

	for _, n := range markers {
		if _, owned := owner[n.id]; owned || used[n.id] {
			n.id = ""
			continue
		}
		used[n.id] = true
	}

	// Links written for MkDocs know other identifiers: it drops the letters
	// outside ASCII and collapses the dashes which Git hosts keep. Add the
	// collapsed form where no other heading claims it, and the MkDocs form.
	for i, n := range headings {
		if explicit[i] != "" {
			continue
		}
		var aliases []string
		add := func(alias string) {
			// A long anchor is not one which somebody wrote by hand.
			if alias != "" && len(alias) <= maxAliasBytes && !used[alias] {
				used[alias] = true
				aliases = append(aliases, alias)
			}
		}
		if short := collapsed(ids[i]); short != "" {
			if j, owned := owner[short]; !owned || j == i {
				add(short)
			}
		}
		add(names[i])
		if len(aliases) > 0 {
			n.SetAttributeString("data-alias", []byte(strings.Join(aliases, " ")))
		}
	}
}

// reference classifies a destination exactly as a browser would receive it,
// with character references and escapes resolved.
func reference(destination []byte) (u *url.URL, external, ok bool) {
	escaped := string(util.URLEscape(destination, true))
	u, err := url.Parse(escaped)
	if err != nil || escaped == "" {
		return nil, false, false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "mailto", "tel":
		return u, true, true
	case "":
		return u, u.Host != "" || strings.HasPrefix(escaped, "//"), true
	default:
		return nil, false, false
	}
}

// target is the repository-relative path of a relative reference.
func (l linker) target(u *url.URL) (rel string, ok bool) {
	var full string
	if strings.HasPrefix(u.Path, "/") {
		// Site-absolute, as MkDocs reads it, unless it repeats the source path.
		full = strings.TrimPrefix(path.Clean(u.Path), "/")
		if l.root != "" && full != l.root && !strings.HasPrefix(full, l.root+"/") {
			below, shared := strings.CutPrefix(l.root, l.client+"/")
			if shared && (full == below || strings.HasPrefix(full, below+"/")) {
				full = path.Join(l.client, full)
			} else {
				full = path.Join(l.root, full)
			}
		}
	} else {
		full = path.Join(l.dir, u.Path)
	}
	if full == ".." || strings.HasPrefix(full, "../") || strings.ContainsRune(full, 0) {
		return "", false
	}
	if full == "." {
		full = ""
	}
	switch {
	case l.root == "":
		return full, true
	case full == l.root:
		return "", true
	default:
		return strings.CutPrefix(full, l.root+"/")
	}
}

// attachmentName reports a name of an attachment.
func attachmentName(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".html", ".json", ".zip":
		return true
	}
	return false
}

// attachment names the file of a link which the interface cannot open for
// certain: an attachment of the repository in a format which the source does not
// serve. Links to other files stay as written, also when these are missing, and
// so do links to a folder of such a name.
func (l linker) attachment(destination []byte) string {
	u, external, ok := reference(destination)
	if !ok || external || strings.HasSuffix(u.Path, "/") || !attachmentName(u.Path) ||
		len(l.extensions) == 0 || slices.Contains(l.extensions, strings.ToLower(path.Ext(u.Path))) {
		return ""
	}
	// The configured path itself can have such a name too.
	if rel, ok := l.target(u); ok && (rel == "" || l.folders[rel]) {
		return ""
	}
	return path.Base(u.Path)
}

// resolve returns the address of a link, empty if it leads nowhere.
func (l linker) resolve(destination []byte) string {
	u, external, ok := reference(destination)
	switch {
	case !ok:
		return ""
	case external:
		return u.String()
	case u.Path == "":
		if u.Fragment == "" {
			return ""
		}
		return "#" + u.EscapedFragment()
	}
	rel, ok := l.target(u)
	if !ok {
		return ""
	}
	directory := rel == "" || strings.HasSuffix(u.Path, "/")
	var address string
	switch {
	case l.image != nil && !directory && isPicture(rel):
		address = l.image(rel)
	case l.page != nil:
		address = l.page(rel, directory)
	default:
		return ""
	}
	if u.Fragment != "" {
		address += "#" + u.EscapedFragment()
	}
	return address
}

// resolveImage returns an external address as it is and a picture of the
// source only if the interface serves pictures.
func (l linker) resolveImage(destination []byte) string {
	u, external, ok := reference(destination)
	switch {
	case !ok:
		return ""
	case external:
		if scheme := strings.ToLower(u.Scheme); scheme == "mailto" || scheme == "tel" {
			return ""
		}
		return u.String()
	case l.image == nil:
		return ""
	}
	rel, ok := l.target(u)
	if !ok || !isPicture(rel) || strings.HasSuffix(u.Path, "/") {
		return ""
	}
	address := l.image(rel)
	if u.Fragment != "" {
		address += "#" + u.EscapedFragment()
	}
	return address
}

var attributeBlock = regexp.MustCompile(`[ \t]+\{:?[ \t]*([#.][^{}]*)\}[ \t]*$`)

// stripAttributes removes a trailing attribute list such as {#name} or
// {: #name } from a heading and returns the identifier it sets.
func stripAttributes(n *ast.Heading, source []byte) string {
	lines := n.Lines()
	if lines.Len() == 0 {
		return ""
	}
	last := lines.At(lines.Len() - 1)
	value := bytes.TrimRight(source[last.Start:last.Stop], "\r\n")
	match := attributeBlock.FindSubmatchIndex(value)
	if match == nil {
		return ""
	}
	cut := last.Start + match[0]
	var removed []ast.Node
	_ = ast.Walk(n, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if t, ok := node.(*ast.Text); ok && entering {
			switch {
			case t.Segment.Start >= cut:
				removed = append(removed, t)
			case t.Segment.Stop > cut:
				t.Segment = t.Segment.WithStop(cut)
			}
		}
		return ast.WalkContinue, nil
	})
	for _, node := range removed {
		node.Parent().RemoveChild(node.Parent(), node)
	}
	for _, field := range strings.Fields(string(value[match[2]:match[3]])) {
		if id, ok := strings.CutPrefix(field, "#"); ok && id != "" && !strings.ContainsAny(id, "\"'<>&") {
			return id
		}
	}
	return ""
}

// plainText is the visible text of inline content, with or without the
// descriptions of pictures.
func plainText(n ast.Node, source []byte, descriptions bool) string {
	var b strings.Builder
	var visit func(ast.Node, bool)
	visit = func(node ast.Node, code bool) {
		switch v := node.(type) {
		case *ast.Text:
			value := v.Segment.Value(source)
			if !code {
				value = util.ResolveEntityNames(util.ResolveNumericReferences(util.UnescapePunctuations(value)))
			}
			b.Write(value)
			if v.SoftLineBreak() || v.HardLineBreak() {
				b.WriteByte(' ')
			}
		case *ast.String:
			b.Write(v.Value)
		case *ast.AutoLink:
			b.Write(v.Label(source))
		case *ast.Image:
			if !descriptions {
				return
			}
		}
		_, isCode := node.(*ast.CodeSpan)
		for child := node.FirstChild(); child != nil; child = child.NextSibling() {
			visit(child, code || isCode)
		}
	}
	visit(n, false)
	return b.String()
}

// slug follows the anchors of Git hosts: lower case, spaces become dashes and
// punctuation is dropped. Letters of every alphabet are kept.
func slug(title string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(title) {
		switch {
		case unicode.IsLetter(r), unicode.IsNumber(r), unicode.IsMark(r), r == '_', r == '-':
			b.WriteRune(r)
		case unicode.IsSpace(r):
			b.WriteByte('-')
		}
	}
	if b.Len() == 0 {
		return "section"
	}
	return b.String()
}

// uniqueID numbers a taken identifier. next remembers for each one where to go
// on, as identifiers are only ever taken.
func uniqueID(id string, taken func(string) bool, next map[string]int) string {
	if !taken(id) {
		return id
	}
	for i := max(next[id], 1); ; i++ {
		if candidate := id + "-" + strconv.Itoa(i); !taken(candidate) {
			next[id] = i + 1
			return candidate
		}
	}
}

var dashes = regexp.MustCompile(`-{2,}`)

func collapsed(id string) string {
	return strings.Trim(dashes.ReplaceAllString(id, "-"), "-")
}

// maxAliasBytes is the longest additional anchor of a heading.
const maxAliasBytes = 200

var spacesAndDashes = regexp.MustCompile(`[-\t\n\v\f\r ]+`)

// mkdocsSlug is the anchor which MkDocs makes by default: accents are removed
// and with them every letter outside ASCII, and a run of spaces and dashes
// becomes one dash. It can be empty.
func mkdocsSlug(title string) string {
	kept := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-', r == ' ', r >= '\t' && r <= '\r':
			return r
		case r >= 'A' && r <= 'Z':
			return r + 'a' - 'A'
		default:
			return -1
		}
	}, norm.NFKD.String(title))
	return spacesAndDashes.ReplaceAllString(strings.TrimSpace(kept), "-")
}

var numberedID = regexp.MustCompile(`^(.*)_([0-9]+)$`)

// suffix is the number n of a repeated identifier base_n.
type suffix struct {
	base string
	n    int
}

// uniqueMkDocsID numbers a repeated or empty identifier as Python-Markdown
// does: with the first free _n after the number it ends with, if any. past
// remembers where a run of taken numbers ends, so that no run is walked twice.
func uniqueMkDocsID(id string, used map[string]bool, past map[suffix]int) string {
	if id != "" && !used[id] {
		used[id] = true
		return id
	}
	base, n := id, 0
	if match := numberedID.FindStringSubmatch(id); match != nil {
		if number, err := strconv.Atoi(match[2]); err == nil && number < 1<<30 {
			base, n = match[1], number
		}
	}
	var walked []int
	for n++; ; {
		walked = append(walked, n)
		if end, ok := past[suffix{base, n}]; ok {
			n = end
			continue
		}
		if candidate := base + "_" + strconv.Itoa(n); !used[candidate] {
			used[candidate] = true
			for _, from := range walked {
				past[suffix{base, from}] = n + 1
			}
			return candidate
		}
		n++
	}
}

// tableWrap lets a wide table scroll inside its own block.
type tableWrap struct{ ast.BaseBlock }

var kindTableWrap = ast.NewNodeKind("TableWrap")

func (n *tableWrap) Kind() ast.NodeKind { return kindTableWrap }

func (n *tableWrap) Dump(source []byte, level int) { ast.DumpHelper(n, source, level, nil, nil) }

type nodeRenderer struct{}

func (r nodeRenderer) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	reg.Register(ast.KindHeading, renderHeading)
	reg.Register(ast.KindLink, renderLink)
	reg.Register(ast.KindAutoLink, renderAutoLink)
	reg.Register(ast.KindImage, renderImage)
	reg.Register(ast.KindFencedCodeBlock, renderFencedCode)
	reg.Register(kindAdmonition, renderAdmonition)
	reg.Register(kindAdmonitionTitle, renderAdmonitionTitle)
	reg.Register(kindAnchorMarker, renderAnchorMarker)
	reg.Register(kindTableWrap, renderTableWrap)
}

func escape(value []byte) []byte { return util.EscapeHTML(value) }

func attribute(n ast.Node, name string) []byte {
	value, ok := n.AttributeString(name)
	if !ok {
		return nil
	}
	b, _ := value.([]byte)
	return b
}

func renderHeading(w util.BufWriter, _ []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	n := node.(*ast.Heading)
	id := attribute(n, "id")
	if entering {
		fmt.Fprintf(w, "<h%d", n.Level)
		if id != nil {
			fmt.Fprintf(w, ` id="%s"`, escape(id))
		}
		_ = w.WriteByte('>')
		for _, alias := range bytes.Fields(attribute(n, "data-alias")) {
			fmt.Fprintf(w, `<a class="alias" id="%s"></a>`, escape(alias))
		}
		return ast.WalkContinue, nil
	}
	if label := attribute(n, "data-label"); label != nil && id != nil {
		fmt.Fprintf(w, `<a class="headerlink" href="#%s" aria-label="%s">¶</a>`,
			escape(util.URLEscape(id, false)), escape(label))
	}
	fmt.Fprintf(w, "</h%d>\n", n.Level)
	return ast.WalkContinue, nil
}

func anchorStart(w util.BufWriter, destination string, title []byte) {
	_, _ = w.WriteString(`<a href="`)
	_, _ = w.Write(escape([]byte(destination)))
	_ = w.WriteByte('"')
	if u, err := url.Parse(destination); err == nil && (u.Scheme != "" || u.Host != "") {
		_, _ = w.WriteString(` rel="noopener noreferrer"`)
	}
	writeTitle(w, title)
	_ = w.WriteByte('>')
}

// writeTitle writes the title of a link or a picture, if it has one, with its
// escapes and character references resolved.
func writeTitle(w util.BufWriter, title []byte) {
	if title == nil {
		return
	}
	_, _ = w.WriteString(` title="`)
	html.DefaultWriter.Write(w, title)
	_ = w.WriteByte('"')
}

// A link without a destination keeps its text only, with the name of the file if
// it led to an attachment.
func renderLink(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	n := node.(*ast.Link)
	switch {
	case len(n.Destination) == 0:
		if entering {
			_, _ = w.WriteString(`<span class="dead-link">`)
		} else {
			if file := attribute(n, "data-file"); file != nil && !strings.Contains(plainText(n, source, true), string(file)) {
				fmt.Fprintf(w, " (%s)", escape(file))
			}
			_, _ = w.WriteString("</span>")
		}
	case entering:
		anchorStart(w, string(n.Destination), n.Title)
	default:
		_, _ = w.WriteString("</a>")
	}
	return ast.WalkContinue, nil
}

func renderAutoLink(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkContinue, nil
	}
	n := node.(*ast.AutoLink)
	label := n.Label(source)
	destination := string(n.URL(source))
	if n.AutoLinkType == ast.AutoLinkEmail && !strings.HasPrefix(strings.ToLower(destination), "mailto:") {
		destination = "mailto:" + destination
	}
	if u, external, ok := reference([]byte(destination)); ok && external {
		anchorStart(w, u.String(), nil)
		_, _ = w.Write(escape(label))
		_, _ = w.WriteString("</a>")
	} else {
		_, _ = w.Write(escape(label))
	}
	return ast.WalkContinue, nil
}

// An external picture is offered as a link: the page loads nothing from other
// origins. A missing one shows its description.
func renderImage(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkContinue, nil
	}
	n := node.(*ast.Image)
	alt := []byte(plainText(n, source, true))
	if len(alt) == 0 {
		alt = attribute(n, "data-source")
	}
	destination := string(n.Destination)
	u, err := url.Parse(destination)
	external := err == nil && (u.Scheme != "" || u.Host != "")
	switch {
	case destination != "" && !external:
		_, _ = w.WriteString(`<img src="`)
		_, _ = w.Write(escape(n.Destination))
		_, _ = w.WriteString(`" alt="`)
		_, _ = w.Write(escape(alt))
		_ = w.WriteByte('"')
		writeTitle(w, n.Title)
		_, _ = w.WriteString(` loading="lazy">`)
	case external && !insideLink(n):
		if len(alt) == 0 {
			alt = []byte(destination)
		}
		anchorStart(w, destination, n.Title)
		_, _ = w.Write(escape(alt))
		_, _ = w.WriteString("</a>")
	default:
		_, _ = w.WriteString(`<span class="no-image">`)
		_, _ = w.Write(escape(alt))
		_, _ = w.WriteString("</span>")
	}
	return ast.WalkSkipChildren, nil
}

func insideLink(n ast.Node) bool {
	for parent := n.Parent(); parent != nil; parent = parent.Parent() {
		if _, ok := parent.(*ast.Link); ok {
			return true
		}
	}
	return false
}

func renderTableWrap(w util.BufWriter, _ []byte, _ ast.Node, entering bool) (ast.WalkStatus, error) {
	if entering {
		_, _ = w.WriteString("<div class=\"table-wrap\">\n")
	} else {
		_, _ = w.WriteString("</div>\n")
	}
	return ast.WalkContinue, nil
}
