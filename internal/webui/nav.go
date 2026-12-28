package webui

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"path"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/yamlsafe"
)

// The menu of a source follows the nav of its mkdocs.yml. The file is written
// by whoever can write to the repository, so it is read as data only: it is
// parsed into YAML nodes, which run no tag and expand no alias, and everything
// taken from them is bounded here.
const (
	// The YAML nodes of a file take up to some two hundred times its size.
	maxNavFile    = 256 << 10
	maxNavDepth   = 16
	maxNavEntries = 4096
)

// navItem is one entry of a nav: a section, or a page or link by its target.
type navItem struct {
	title   string // empty: named by its page
	target  string
	section bool
	items   []navItem
}

// navigation is what a mkdocs.yml says about the menu. It depends on the
// content of the file alone and is never changed.
type navigation struct {
	docsDir string // relative to the folder of the file
	items   []navItem
}

func (n *navigation) size() int {
	if n == nil {
		return 0
	}
	return 64 + len(n.docsDir) + itemsSize(n.items)
}

func itemsSize(items []navItem) int {
	size := 0
	for _, item := range items {
		size += 96 + len(item.title) + len(item.target) + itemsSize(item.items)
	}
	return size
}

// navError says why a nav is not used. It never quotes the file.
type navError string

func (e navError) Error() string { return string(e) }

const (
	navInvalid = navError("not valid YAML")
	navShape   = navError("nav is not a list")
	navAlias   = navError("nav uses an alias")
	navDeep    = navError("nav is nested too deeply")
	navLong    = navError("nav has too many entries")
	navDocsDir = navError("docs_dir is not a folder below the file")
)

// Tags of scalars which plain YAML gives by itself. Any other tag, such as !ENV,
// asks for a value which only MkDocs could make.
var plainScalars = []string{"!!str", "!!int", "!!float", "!!bool", "!!null", "!!timestamp"}

// parseNav reads nav and docs_dir of a mkdocs.yml. Without a nav it returns
// neither a navigation nor an error.
func parseNav(content []byte) (result *navigation, err error) {
	document, err := yamlsafe.Parse(content)
	switch {
	case errors.Is(err, yamlsafe.ErrRefused):
		return nil, navError(err.Error())
	case err != nil:
		return nil, navInvalid
	}
	if len(document.Content) == 0 || document.Content[0].Kind != yaml.MappingNode {
		return nil, nil
	}
	var nav, docsDir *yaml.Node
	for root, i := document.Content[0], 0; i+1 < len(root.Content); i += 2 {
		// The last of repeated keys counts, as in MkDocs.
		switch root.Content[i].Value {
		case "nav":
			nav = root.Content[i+1]
		case "docs_dir":
			docsDir = root.Content[i+1]
		}
	}
	if nav == nil || nav.Kind == yaml.ScalarNode && nav.Tag == "!!null" {
		return nil, nil
	}
	if nav.Kind == yaml.AliasNode {
		return nil, navAlias
	}
	if nav.Kind != yaml.SequenceNode || nav.Tag != "!!seq" {
		return nil, navShape
	}
	result = &navigation{docsDir: "docs"}
	if docsDir != nil {
		if docsDir.Kind != yaml.ScalarNode || docsDir.Tag != "!!str" {
			return nil, navDocsDir
		}
		result.docsDir = path.Clean(docsDir.Value)
		// MkDocs refuses the folder of the file itself.
		if docsDir.Value == "" || result.docsDir == "." || path.IsAbs(result.docsDir) {
			return nil, navDocsDir
		}
	}
	p := navParser{}
	if result.items, err = p.list(nav, 1); err != nil {
		return nil, err
	}
	return result, nil
}

type navParser struct{ entries int }

// list reads the entries of a nav or a section. MkDocs also accepts a mapping
// for a section, each pair of which is an entry.
func (p *navParser) list(node *yaml.Node, depth int) ([]navItem, error) {
	if depth > maxNavDepth {
		return nil, navDeep
	}
	var items []navItem
	add := func(item navItem, ok bool, err error) error {
		if ok {
			items = append(items, item)
		}
		return err
	}
	if node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(node.Content); i += 2 {
			if err := add(p.named(node.Content[i], node.Content[i+1], depth)); err != nil {
				return nil, err
			}
		}
		return items, nil
	}
	for _, entry := range node.Content {
		var err error
		switch {
		case entry.Kind == yaml.AliasNode:
			return nil, navAlias
		case entry.Kind == yaml.MappingNode && len(entry.Content) == 2:
			err = add(p.named(entry.Content[0], entry.Content[1], depth))
		default:
			if err = p.count(); err == nil && entry.Kind == yaml.ScalarNode && entry.Tag == "!!str" && entry.Value != "" {
				items = append(items, navItem{target: entry.Value})
			}
		}
		if err != nil {
			return nil, err
		}
	}
	return items, nil
}

func (p *navParser) count() error {
	if p.entries++; p.entries > maxNavEntries {
		return navLong
	}
	return nil
}

// named reads "title: target" or "title: entries". An entry of another shape is
// left out.
func (p *navParser) named(key, value *yaml.Node, depth int) (navItem, bool, error) {
	if err := p.count(); err != nil {
		return navItem{}, false, err
	}
	if key.Kind == yaml.AliasNode || value.Kind == yaml.AliasNode {
		return navItem{}, false, navAlias
	}
	if key.Kind != yaml.ScalarNode || !slices.Contains(plainScalars, key.Tag) {
		return navItem{}, false, nil
	}
	item := navItem{title: shortTitle(strings.TrimSpace(key.Value))}
	switch {
	case value.Kind == yaml.ScalarNode && value.Tag == "!!str" && value.Value != "":
		item.target = value.Value
	case value.Kind == yaml.SequenceNode && value.Tag == "!!seq", value.Kind == yaml.MappingNode && value.Tag == "!!map":
		items, err := p.list(value, depth+1)
		if err != nil {
			return navItem{}, false, err
		}
		item.section, item.items = true, items
	default:
		return navItem{}, false, nil
	}
	return item, true, nil
}

// navigation returns the nav of a mkdocs.yml, or nil if there is none to use.
// It is parsed once for each content, in the pool of all parses, and also the
// answer that a file cannot be used is kept.
func (h *Handler) navigation(ctx context.Context, repo string, file indexer.MkDocsFile) *navigation {
	key := parseKey{config: file.ID}
	if result, ok := h.parses.lookup(key); ok {
		return result.nav
	}
	var content []byte
	if file.Size <= maxNavFile {
		var err error
		if content, err = h.source.ReadAsset(ctx, repo, file.ID, file.Size); err != nil {
			h.warn(ctx, "web navigation unavailable", repo, file.Path)
			return nil
		}
	}
	wait, cancel := context.WithTimeout(ctx, titleWait)
	defer cancel()
	result, err := h.parses.get(wait, key, func() *parsed {
		nav, err := (*navigation)(nil), error(navError("file is too large"))
		if file.Size <= maxNavFile {
			nav, err = parseNav(content)
		}
		if err != nil {
			slog.Warn("web navigation not used", "repo", repo, "path", file.Path, "reason", err.Error())
		}
		return &parsed{nav: nav}
	})
	if err != nil {
		return nil
	}
	return result.nav
}

// menuEntry is an entry of a nav which leads somewhere in this source.
type menuEntry struct {
	at       int // its place in the list of the nav
	title    string
	page     document // of a page, which has a rel
	link     string   // of an external link
	section  bool
	children []*menuEntry
	corpus   string // of all pages at or below the entry
}

// holds reports whether rel is a page at or below the entry.
func (e *menuEntry) holds(rel string) bool {
	return e.page.rel == rel && rel != "" || slices.ContainsFunc(e.children, func(c *menuEntry) bool { return c.holds(rel) })
}

// menu is a nav applied to the documents of a source.
type menu struct {
	id      string    // of the content of the file
	items   []navItem // the nav itself
	entries []*menuEntry
	first   document   // the page which opens the menu
	rest    []document // the documents which the nav does not name
}

// section returns the entry at a place written as "2.0.1".
func (m *menu) section(at []int) (*menuEntry, bool) {
	entries := m.entries
	var found *menuEntry
	for _, index := range at {
		i := slices.IndexFunc(entries, func(e *menuEntry) bool { return e.at == index })
		if i < 0 || !entries[i].section {
			return nil, false
		}
		found, entries = entries[i], entries[i].children
	}
	return found, found != nil
}

// hasSection reports whether the nav itself has a section at a place. The menu
// leaves it out while nothing below it leads anywhere.
func (m *menu) hasSection(at []int) bool {
	items := m.items
	for _, index := range at {
		if index < 0 || index >= len(items) || !items[index].section {
			return false
		}
		items = items[index].items
	}
	return len(at) > 0
}

// menuOf returns the menu of a source, or nil if its tree follows the folders:
// without a mkdocs.yml or without a usable nav. A nav which names none of the
// documents keeps its links, and all documents are the rest.
func (h *Handler) menuOf(ctx context.Context, repo indexer.RepoConfig, documents []document) *menu {
	if repo.UsesSnapshot() {
		return nil
	}
	file, err := h.source.MkDocsFile(ctx, repo.Name)
	if err != nil {
		if !errors.Is(err, indexer.ErrDocumentNotFound) {
			h.warn(ctx, "web navigation unavailable", repo.Name, "")
		}
		return nil
	}
	// The menu of a shared repository is not that of one client.
	if !withinClient(repo, file.Path) {
		return nil
	}
	nav := h.navigation(ctx, repo.Name, file)
	// As in MkDocs, an empty nav is none.
	if nav == nil || len(nav.items) == 0 {
		return nil
	}
	r := resolver{repo: repo, dir: path.Join(path.Dir(file.Path), nav.docsDir), byPath: make(map[string]document, len(documents)),
		named: make(map[string]bool)}
	for _, d := range documents {
		r.byPath[d.file.Path] = d
	}
	m := &menu{id: file.ID, items: nav.items}
	m.entries, _ = r.resolve(nav.items)
	m.first = r.first
	for _, d := range documents {
		if !r.named[d.rel] {
			m.rest = append(m.rest, d)
		}
	}
	if len(r.named) == 0 {
		m.first, _ = firstPage(m.rest, "")
	}
	return m
}

type resolver struct {
	repo   indexer.RepoConfig
	dir    string // docs_dir, from the repository root
	byPath map[string]document
	named  map[string]bool
	first  document
}

// mixedCorpus marks entries over pages of different collections.
const mixedCorpus = "mixed"

// resolve keeps the entries which lead to a listed document or an external
// address, and the sections which hold one. It also returns the collections of
// all their pages: "none" before the first page.
func (r *resolver) resolve(items []navItem) ([]*menuEntry, string) {
	var entries []*menuEntry
	all := "none"
	join := func(corpus string) {
		switch {
		case corpus == "none":
		case all == "none":
			all = corpus
		case all != corpus:
			all = mixedCorpus
		}
	}
	for at, item := range items {
		entry := &menuEntry{at: at, title: item.title, section: item.section}
		if item.section {
			var corpus string
			entry.children, corpus = r.resolve(item.items)
			if len(entry.children) == 0 {
				continue
			}
			join(corpus)
			if corpus != mixedCorpus && corpus != "none" {
				entry.corpus = corpus
			}
		} else if d, ok := r.document(item.target); ok {
			entry.page, entry.corpus = d, corpusOf(r.repo, d.file.Path)
			join(entry.corpus)
			if len(r.named) == 0 {
				r.first = d
			}
			r.named[d.rel] = true
		} else if entry.link = externalLink(item.target); entry.link == "" {
			continue
		}
		entries = append(entries, entry)
	}
	return entries, all
}

// document finds the file which a target names, as MkDocs does: the exact path
// below docs_dir, in which "." and repeated slashes mean nothing. Only listed
// documents are found, so the path, extensions and exclusions of the source
// hold, and nothing with ".." or from the root.
func (r *resolver) document(target string) (document, bool) {
	if strings.HasPrefix(target, "/") {
		return document{}, false
	}
	var segments []string
	for _, segment := range strings.Split(target, "/") {
		switch segment {
		case "..":
			return document{}, false
		case "", ".":
		default:
			segments = append(segments, segment)
		}
	}
	d, ok := r.byPath[path.Join(r.dir, strings.Join(segments, "/"))]
	return d, ok
}

// externalLink returns the target if it is an absolute http or https address.
func externalLink(target string) string {
	u, err := url.Parse(target)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return ""
	}
	return target
}
