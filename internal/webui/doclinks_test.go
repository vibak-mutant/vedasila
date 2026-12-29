package webui

import (
	"bytes"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// TestDocumentationLinks also runs on its own in CI. Scope the source pages
// to the published guides and examples, away from renderer fixtures.
func TestDocumentationLinks(t *testing.T) {
	root, err := os.OpenRoot("../..")
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	files := root.FS()
	pages := []string{"README.md", "CHANGELOG.md", "charts/vedasila/README.md"}
	for _, dir := range []string{"docs", "examples"} {
		err := fs.WalkDir(files, dir, func(name string, entry fs.DirEntry, err error) error {
			if err == nil && !entry.IsDir() && isMarkdown(name) {
				pages = append(pages, name)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, problem := range documentationLinkProblems(files, pages) {
		t.Error(problem)
	}
}

type documentationLink struct {
	destination []byte
	line        int
}

type documentationPage struct {
	anchors map[string]bool
	links   []documentationLink
	err     error
}

// Collect the written paths before the application rewrites them into routes.
type documentationLinks struct {
	page    *documentationPage
	context *renderContext
}

func (c documentationLinks) Transform(tree *ast.Document, reader text.Reader, _ parser.Context) {
	_ = ast.Walk(tree, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		var destination []byte
		switch node := node.(type) {
		case *ast.Link:
			destination = node.Destination
		case *ast.Image:
			destination = node.Destination
		default:
			return ast.WalkContinue, nil
		}
		line := documentationLinkLine(node, reader.Source()) + c.context.lineOffset
		c.page.links = append(c.page.links, documentationLink{destination, line})
		return ast.WalkContinue, nil
	})
}

func readDocumentationPage(files fs.FS, name string) documentationPage {
	source, err := fs.ReadFile(files, name)
	if err != nil {
		return documentationPage{err: err}
	}
	context := &renderContext{}
	page := documentationPage{anchors: make(map[string]bool)}
	markdown := newMarkdown()
	markdown.md.Parser().AddOptions(parser.WithASTTransformers(
		util.Prioritized(documentationLinks{&page, context}, 450),
	))
	_, tree, err := markdown.parse(source, context)
	if err != nil {
		return documentationPage{err: err}
	}
	_ = ast.Walk(tree, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := node.(type) {
		case *ast.Heading:
			if id, ok := n.AttributeString("id"); ok {
				page.anchors[string(id.([]byte))] = true
			}
			if aliases, ok := n.AttributeString("data-alias"); ok {
				for _, alias := range strings.Fields(string(aliases.([]byte))) {
					page.anchors[alias] = true
				}
			}
		case *anchorMarker:
			if n.id != "" {
				page.anchors[n.id] = true
			}
		}
		return ast.WalkContinue, nil
	})
	return page
}

func documentationLinkLine(node ast.Node, body []byte) int {
	for ; node != nil; node = node.Parent() {
		if node.Type() == ast.TypeBlock && node.Lines().Len() > 0 {
			return 1 + bytes.Count(body[:node.Lines().At(0).Start], []byte("\n"))
		}
	}
	return 1
}

func documentationLinkProblems(files fs.FS, pages []string) []string {
	cache := make(map[string]documentationPage)
	page := func(name string) documentationPage {
		if p, ok := cache[name]; ok {
			return p
		}
		p := readDocumentationPage(files, name)
		cache[name] = p
		return p
	}
	var problems []string
	for _, name := range pages {
		doc := page(name)
		if doc.err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", name, doc.err))
			continue
		}
		for _, link := range doc.links {
			target, fragment, err := localDocumentationTarget(files, name, link.destination)
			if err == nil && target != "" && fragment != "" && isMarkdown(target) {
				destination := page(target)
				if destination.err != nil {
					err = destination.err
				} else if !destination.anchors[fragment] {
					err = fmt.Errorf("anchor %q is missing in %s", fragment, target)
				}
			}
			if err != nil {
				problems = append(problems, fmt.Sprintf("%s:%d: %q: %v", name, link.line, link.destination, err))
			}
		}
	}
	return problems
}

func localDocumentationTarget(files fs.FS, source string, destination []byte) (target, fragment string, err error) {
	address := string(util.URLEscape(destination, true))
	u, err := url.Parse(address)
	if err != nil {
		return "", "", err
	}
	if u.IsAbs() || u.Host != "" || strings.HasPrefix(address, "//") {
		return "", "", nil
	}
	switch {
	case u.Path == "":
		target = source
	case strings.HasPrefix(u.Path, "/"):
		target = path.Clean(strings.TrimLeft(u.Path, "/"))
	default:
		target = path.Join(path.Dir(source), u.Path)
	}
	if !fs.ValidPath(target) {
		return "", "", fmt.Errorf("target is outside the repository")
	}
	info, err := fs.Stat(files, target)
	if err != nil {
		return "", "", err
	}
	if info.IsDir() && u.Fragment != "" {
		entries, err := fs.ReadDir(files, target)
		if err != nil {
			return "", "", err
		}
		var indexes []document
		for _, entry := range entries {
			if entry.Type().IsRegular() && indexRank(entry.Name()) < 2 {
				indexes = append(indexes, document{rel: path.Join(target, entry.Name())})
			}
		}
		if index, ok := indexPage(indexes, target); ok {
			return index.rel, u.Fragment, nil
		}
		return "", "", fmt.Errorf("directory has no Markdown index for the anchor")
	}
	return target, u.Fragment, nil
}

func TestDocumentationLinkDiagnostics(t *testing.T) {
	files := fstest.MapFS{
		"docs/read.md": {Data: []byte("# Read\n\n[ref][ok] [duplicate](other%20page.md#step-1) [marker](other%20page.md#old-name) [directory](sub/#inside)\n\n" +
			"[broken](other%20page.md#missing) [absent](absent.md) [escape](../../outside.md) ![image](missing.svg)\n\n" +
			"[ok]: other%20page.md#step\n\n```md\n[ignored](ignored.md)\n```\n")},
		"docs/other page.md": {Data: []byte("# Steps\n\n## Step\n\n## Step\n\n<div id=\"old-name\"></div>\n")},
		"docs/sub/INDEX.md":  {Data: []byte("# Inside\n")},
	}
	problems := documentationLinkProblems(files, []string{"docs/read.md"})
	for _, want := range []string{"#missing", "absent.md", "../../outside.md", "missing.svg"} {
		if !strings.Contains(strings.Join(problems, "\n"), want) {
			t.Errorf("missing diagnostic for %q: %v", want, problems)
		}
	}
	if len(problems) != 4 {
		t.Errorf("expected four diagnostics: %v", problems)
	}
}
