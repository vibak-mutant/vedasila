package webui

import (
	"cmp"
	"context"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/sourcetree"
	"github.com/vibak-mutant/vedasila/internal/store"
)

const (
	// The kept names are bounded by their number and by their bytes.
	maxTitles     = 20000
	maxTitleBytes = 4 << 20
	// titleBatch is how many whole documents are held at once to name them.
	titleBatch = 8
)

// document is one listed file under the configured path of its source.
type document struct {
	rel  string // path relative to the configured path
	file indexer.File
}

// node is one entry of the page tree: a page, a link, or a folder or section
// which holds others.
type node struct {
	Title     string
	MenuTitle string // display label for a numbered folder
	URL       string
	Fragment  string // where the children of a folder or section are loaded from
	Folder    bool
	Current   bool
	Open      bool
	Source    bool // a source of a workspace, with its whole tree below
	External  bool
	Label     string // of its collection, if it is not operational
	Children  []*node

	doc document
}

func folderMenuTitle(name string) string {
	if len(name) > 3 && name[0] >= '0' && name[0] <= '9' &&
		name[1] >= '0' && name[1] <= '9' && name[2] == ' ' {
		if title := strings.TrimSpace(name[3:]); title != "" {
			return title
		}
	}
	return name
}

func isMarkdown(name string) bool {
	ext := strings.ToLower(path.Ext(name))
	return ext == ".md" || ext == ".markdown"
}

// fileTitle names a document without a level one heading, cut if long.
func fileTitle(name string) string { return shortTitle(fileHeading(name)) }

// fileHeading is the whole name, which heads the text of such a document.
func fileHeading(name string) string {
	base := path.Base(name)
	if isMarkdown(base) && len(path.Ext(base)) < len(base) {
		return strings.TrimSuffix(base, path.Ext(base))
	}
	return base
}

// indexRank orders the page which introduces a folder before the others.
func indexRank(name string) int {
	switch strings.ToLower(name) {
	case "index.md":
		return 0
	case "readme.md":
		return 1
	default:
		return 2
	}
}

func compareNames(a, b string) int {
	return cmp.Or(cmp.Compare(strings.ToLower(a), strings.ToLower(b)), cmp.Compare(a, b))
}

// level splits one folder into its pages and subfolders, in the order of the
// tree: index and README first, then pages, then folders.
func level(documents []document, dir string) (pages []document, folders []string) {
	prefix := ""
	if dir != "" {
		prefix = dir + "/"
	}
	seen := make(map[string]bool)
	for _, d := range documents {
		rest, ok := strings.CutPrefix(d.rel, prefix)
		if !ok {
			continue
		}
		if name, _, nested := strings.Cut(rest, "/"); !nested {
			pages = append(pages, d)
		} else if !seen[name] {
			seen[name] = true
			folders = append(folders, name)
		}
	}
	slices.SortFunc(pages, func(a, b document) int {
		x, y := path.Base(a.rel), path.Base(b.rel)
		return cmp.Or(cmp.Compare(indexRank(x), indexRank(y)), compareNames(x, y))
	})
	slices.SortFunc(folders, compareNames)
	return pages, folders
}

// indexPage is the page which opens a folder by itself.
func indexPage(documents []document, dir string) (document, bool) {
	pages, _ := level(documents, dir)
	if len(pages) > 0 && indexRank(path.Base(pages[0].rel)) < 2 {
		return pages[0], true
	}
	return document{}, false
}

// firstPage is the first page of the tree below dir.
func firstPage(documents []document, dir string) (document, bool) {
	pages, folders := level(documents, dir)
	if len(pages) > 0 {
		return pages[0], true
	}
	for _, name := range folders {
		if page, ok := firstPage(documents, path.Join(dir, name)); ok {
			return page, true
		}
	}
	return document{}, false
}

// titleCache keeps the heading of each content identity, which never changes.
type titleCache struct {
	mu     sync.Mutex
	titles map[string]string
	bytes  int // of the identities and names
}

func (c *titleCache) get(id string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	title, ok := c.titles[id]
	return title, ok
}

func (c *titleCache) put(id, title string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.titles == nil {
		c.titles = make(map[string]string)
	}
	if old, known := c.titles[id]; known {
		c.bytes -= len(id) + len(old)
		delete(c.titles, id)
	}
	size := len(id) + len(title)
	// Any entries make room: map iteration starts at a random place.
	for old, name := range c.titles {
		if len(c.titles) < maxTitles && c.bytes+size <= maxTitleBytes {
			break
		}
		delete(c.titles, old)
		c.bytes -= len(old) + len(name)
	}
	c.titles[id] = title
	c.bytes += size
}

// corpusOf names the collection of a file by the rules of the search: "research"
// or "archive", and empty for operational documents.
func corpusOf(repo indexer.RepoConfig, file string) string {
	if repo.CorpusRoots == nil {
		return ""
	}
	filter := store.SearchFilter{Roots: map[string]store.CorpusRoots{repo.Name: *repo.CorpusRoots}}
	switch category := filter.Category(repo.Name, file); category {
	case store.ScopeResearch, store.ScopeArchive:
		return string(category)
	}
	return ""
}

// corpusLabel is the mark of a collection in the language of the reader.
func corpusLabel(t dictionary, corpus string) string {
	switch store.SearchScope(corpus) {
	case store.ScopeResearch:
		return t["corpus_research"]
	case store.ScopeArchive:
		return t["corpus_archive"]
	}
	return ""
}

type treeBuilder struct {
	h         *Handler
	t         dictionary
	repo      indexer.RepoConfig
	documents []document
	current   string // relative path of the shown page or folder
	// other marks the addresses of the folders of the documents which a nav does
	// not name.
	other string
	// menu is the nav of the source, or nil for a tree of folders.
	menu  *menu
	pages []*node // those still to be named
}

func (b *treeBuilder) page(d document) *node {
	return &node{URL: pageURL(b.repo.Name, d.rel), Current: d.rel == b.current, doc: d,
		Label: corpusLabel(b.t, corpusOf(b.repo, d.file.Path))}
}

// folderLabel marks a folder which lies in a collection as a whole.
func (b *treeBuilder) folderLabel(dir string) string {
	return corpusLabel(b.t, corpusOf(b.repo, path.Join(rootOf(b.repo), dir)+"/"))
}

// root returns the top of the tree: the nav of the source followed by the
// documents it does not name, or else the folders.
func (b *treeBuilder) root() []*node {
	if b.menu == nil {
		return b.build("")
	}
	nodes := b.entries(b.menu.entries, "")
	if len(b.menu.rest) == 0 {
		return nodes
	}
	other := &node{Title: b.t["other"], Folder: true, Fragment: treeURL(b.repo.Name, "") + b.otherQuery()}
	// The group opens on the way to a page or folder which the nav leaves out.
	if slices.ContainsFunc(b.menu.rest, func(d document) bool {
		return d.rel == b.current || b.current != "" && strings.HasPrefix(d.rel, b.current+"/")
	}) {
		other.Open = true
		other.Children = b.others("")
	}
	return append(nodes, other)
}

// otherQuery asks for a folder of the documents which the nav does not name.
// With the identity of the nav a page of a former menu loads itself again.
func (b *treeBuilder) otherQuery() string { return "?other&nav=" + b.menu.id }

// others returns the folders of dir among the documents which the nav does not
// name.
func (b *treeBuilder) others(dir string) []*node {
	rest := *b
	rest.documents, rest.other = b.menu.rest, b.otherQuery()
	nodes := rest.build(dir)
	b.pages = rest.pages
	return nodes
}

// entries returns the nodes of a list of the nav, whose place is at.
func (b *treeBuilder) entries(entries []*menuEntry, at string) []*node {
	nodes := make([]*node, 0, len(entries))
	for _, e := range entries {
		var n *node
		switch {
		case e.section:
			place := at + strconv.Itoa(e.at)
			n = &node{Title: cmp.Or(e.title, "…"), Folder: true, Label: corpusLabel(b.t, e.corpus),
				Fragment: treeURL(b.repo.Name, "") + "?nav=" + b.menu.id + "&at=" + place}
			if e.holds(b.current) {
				n.Open = true
				n.Children = b.entries(e.children, place+".")
			}
		case e.link != "":
			n = &node{Title: cmp.Or(e.title, shortTitle(e.link)), URL: e.link, External: true}
		default:
			n = b.page(e.page)
			if n.Title = e.title; n.Title == "" {
				b.pages = append(b.pages, n)
			}
		}
		nodes = append(nodes, n)
	}
	return nodes
}

// build returns the folders and pages of dir. Folders on the way to the current
// page come with their children, so the tree shows it without a script.
func (b *treeBuilder) build(dir string) []*node {
	pages, folders := level(b.documents, dir)
	nodes := make([]*node, 0, len(pages)+len(folders))
	for _, d := range pages {
		n := b.page(d)
		b.pages = append(b.pages, n)
		nodes = append(nodes, n)
	}
	menuTitles := make(map[string]int, len(folders))
	for _, name := range folders {
		menuTitles[folderMenuTitle(name)]++
	}
	for _, name := range folders {
		child := path.Join(dir, name)
		n := &node{Title: shortTitle(name), Folder: true, Fragment: treeURL(b.repo.Name, child) + b.other,
			URL: pageURL(b.repo.Name, child) + "/", Label: b.folderLabel(child)}
		if title := folderMenuTitle(name); title != name && menuTitles[title] == 1 {
			n.MenuTitle = shortTitle(title)
		}
		if b.current == child || strings.HasPrefix(b.current, child+"/") {
			n.Open = true
			n.Children = b.build(child)
		}
		nodes = append(nodes, n)
	}
	return nodes
}

// fillTitles names the built pages by their first heading, which may be
// anywhere in the document. Each content is read once and its name is kept as
// soon as it is known, also when the request ends before the others.
func (b *treeBuilder) fillTitles(ctx context.Context) {
	// Held here too: a full cache may drop a name before it is used.
	titles := make(map[string]string, len(b.pages))
	var missing []indexer.File
	queued := make(map[string]bool)
	for _, n := range b.pages {
		id := n.doc.file.ID
		if title, cached := b.h.titles.get(id); cached {
			titles[id] = title
		} else if isMarkdown(n.doc.rel) && !queued[id] {
			queued[id] = true
			missing = append(missing, n.doc.file)
		}
	}
	if len(missing) == 0 {
		b.nameNodes(titles)
		return
	}
	// The parses are kept for the pages, so they need the same key.
	folders := attachmentFolders(b.documents)
	// Names are optional: a tree does not wait long for a busy parser.
	wait, cancel := context.WithTimeout(ctx, titleWait)
	defer cancel()
	for batch := range slices.Chunk(missing, titleBatch) {
		if wait.Err() != nil {
			break
		}
		// The same size a page reads, so that both find the same heading.
		contents, err := b.h.source.FileHeads(ctx, b.repo.Name, batch, sourcetree.MaxFileSize)
		for _, file := range batch {
			content, read := contents[file.ID]
			if !read {
				continue
			}
			page, parseErr := b.h.parse(wait, b.repo, folders, file.Path, content)
			if parseErr != nil {
				break
			}
			titles[file.ID] = page.title
			b.h.titles.put(file.ID, page.title)
		}
		if err != nil {
			b.h.warn(ctx, "web page titles unavailable", b.repo.Name, "")
			break
		}
	}
	b.nameNodes(titles)
}

// nameNodes names the built pages by the known titles or else by their files.
func (b *treeBuilder) nameNodes(titles map[string]string) {
	for _, n := range b.pages {
		if n.Title = titles[n.doc.file.ID]; n.Title == "" {
			n.Title = fileTitle(n.doc.rel)
		}
	}
}
