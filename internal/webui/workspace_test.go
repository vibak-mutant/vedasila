package webui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/oidctest"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// clients is an installation with four workspaces. Beta and Gamma share a
// repository, Delta has two sources, and all have pages of the same path. The
// sources are configured in another order than that of the workspaces.
func clients() *fakeSource {
	shared := func(name, id, title string, order int) indexer.RepoConfig {
		return indexer.RepoConfig{Name: name, Path: "clients/" + id + "/docs", ClientRoot: "clients/" + id, RemoteID: "clients",
			WorkspaceID: id, WorkspaceName: title, WorkspaceOrder: order}
	}
	delta := func(name, path string, order int) indexer.RepoConfig {
		return indexer.RepoConfig{Name: name, Path: path, WorkspaceID: "delta", WorkspaceName: "Delta <Group>", WorkspaceOrder: 3, SourceOrder: order}
	}
	page := func(name string) string {
		return "# " + name + " cluster\n\n[Start](../index.md) [root](/docs/index.md) [neighbour](../../../gamma/docs/index.md) [top](/kubernetes/index.md)\n"
	}
	return &fakeSource{
		repos: []indexer.RepoConfig{
			delta("delta-ops", "handbook", 1), shared("gamma-kb", "gamma", "Gamma", 2), delta("delta-infra", "docs", 0),
			shared("beta-kb", "beta", "Beta", 1), {Name: "alpha-kb", Path: "docs", WorkspaceID: "alpha", WorkspaceName: "Alpha"},
		},
		files: map[string]map[string]string{
			"alpha-kb": {"docs/index.md": "# Alpha home\n", "docs/kubernetes/index.md": page("Alpha")},
			"beta-kb": {"mkdocs.yml": "nav:\n  - Foreign menu: kubernetes/index.md\ndocs_dir: clients/beta/docs\n",
				"clients/beta/docs/index.md": "# Beta home\n", "clients/beta/docs/kubernetes/index.md": page("Beta")},
			"gamma-kb": {"clients/gamma/mkdocs.yml": "nav:\n  - Gamma menu: index.md\n",
				"clients/gamma/docs/index.md": "# Gamma home\n", "clients/gamma/docs/kubernetes/index.md": page("Gamma")},
			"delta-infra": {"docs/index.md": "# Infra home\n", "docs/kubernetes/index.md": page("Delta")},
			"delta-ops":   {"handbook/index.md": "# Ops home\n", "handbook/duty/rota.md": "# Rota\n"},
		},
	}
}

// only keeps the sources of one workspace.
func only(source *fakeSource, id string) *fakeSource {
	source.repos = slices.DeleteFunc(source.repos, func(r indexer.RepoConfig) bool { return r.WorkspaceID != id })
	return source
}

func TestWorkspaceCatalogue(t *testing.T) {
	b := visit(t, Options{Source: clients(), Searcher: &fakeSearcher{}})
	for _, target := range []string{"/ui/", "/ui/w/beta/"} {
		if w := b.get(target); w.Code != http.StatusSeeOther || !strings.HasPrefix(w.Header().Get("Location"), "/ui/login?next=") {
			t.Errorf("%s without a session: %d", target, w.Code)
		}
	}
	b.signIn()
	w := b.get("/ui/")
	body := w.Body.String()
	if w.Code != http.StatusOK || w.Header().Get("Content-Security-Policy") != contentPolicy {
		t.Fatalf("catalogue: %d %v", w.Code, w.Header())
	}
	contains(t, body, `<body class="catalogue"`, ` data-workspace=""`, "<h1>Workspaces</h1>", "Delta &lt;Group&gt;",
		`<a href="/ui/r/delta-infra/">delta-infra</a><span aria-hidden="true"> · </span><a href="/ui/r/delta-ops/">delta-ops</a>`,
		`<li data-find="beta beta-kb"><a class="client-name" href="/ui/w/beta/">Beta</a>`)
	lacks(t, body, `class="repos"`, `class="spaces`, `class="client"`, "style=", "<Group>")
	var order []string
	for _, m := range regexp.MustCompile(`class="client-name" href="([^"]+)"`).FindAllStringSubmatch(body, -1) {
		order = append(order, m[1])
	}
	if want := []string{"/ui/w/alpha/", "/ui/w/beta/", "/ui/w/gamma/", "/ui/w/delta/"}; !slices.Equal(order, want) {
		t.Errorf("order %v", order)
	}

	for target, want := range map[string]string{
		"/ui/w/alpha":  "/ui/r/alpha-kb/index.md",
		"/ui/w/beta/":  "/ui/r/beta-kb/index.md",
		"/ui/w/delta/": "/ui/r/delta-infra/index.md", // the first source, not the first configured
	} {
		if w := b.get(target); w.Code != http.StatusSeeOther || w.Header().Get("Location") != want {
			t.Errorf("%s: %d %q", target, w.Code, w.Header().Get("Location"))
		}
	}
	// Nothing is guessed for an unknown workspace.
	w = b.get("/ui/w/omega/")
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown workspace: %d", w.Code)
	}
	contains(t, w.Body.String(), `<p class="nav-title"><a href="/ui/">Workspaces</a></p>`, `<li><a href="/ui/w/gamma/">Gamma</a></li>`)
	lacks(t, w.Body.String(), "home")
}

func TestWorkspacePage(t *testing.T) {
	b := visit(t, Options{Source: clients(), Searcher: &fakeSearcher{}}).signIn()
	body := b.get("/ui/r/beta-kb/kubernetes/index.md").Body.String()
	contains(t, body, "<title>Beta cluster · Beta · VedaSila</title>", ` data-workspace="beta"`,
		`<a class="client" href="/ui/w/beta/" title="Workspace: Beta">`,
		`<span class="label">Workspace: </span><span class="name">Beta</span>`,
		`<a href="/ui/w/beta/" aria-current="true">Beta</a>`, `<a href="/ui/w/gamma/">Gamma</a>`,
		`<ol class="crumbs" aria-label="Breadcrumbs"><li><a href="/ui/w/beta/">Beta</a></li><li><a href="/ui/r/beta-kb/kubernetes/">`,
		"Favourites · Beta</h2>")
	// One source begins with its documents. The menu above the client is not
	// its own, and the tree of a neighbour does not show.
	contains(t, body, `<li><a href="/ui/r/beta-kb/index.md">Beta home</a></li>`)
	lacks(t, body, `class="repos"`, `class="source"`, "Foreign menu", "Gamma home", "/ui/r/gamma-kb/")
	// Links stay with the client, also those from the root of the client.
	contains(t, body, `<a href="/ui/r/beta-kb/index.md">Start</a>`, `<a href="/ui/r/beta-kb/index.md">root</a>`,
		`<a href="/ui/r/beta-kb/kubernetes/index.md">top</a>`)
	if regexp.MustCompile(`<a [^>]*>neighbour</a>`).MatchString(body) {
		t.Error("a relative link leaves the client")
	}
	// The own menu of a client is used.
	contains(t, b.get("/ui/r/gamma-kb/index.md").Body.String(), ">Gamma menu</a>")
	// The profile and other pages outside of all workspaces keep no shelf.
	contains(t, b.get("/ui/nowhere").Body.String(), ` data-workspace=""`)
}

func TestWorkspaceWithSeveralSources(t *testing.T) {
	source := clients()
	b := visit(t, Options{Source: source, Searcher: &fakeSearcher{}}).signIn()
	body := b.get("/ui/r/delta-ops/duty/rota.md").Body.String()
	infra := `<details class="source" data-fragment="/ui/tree/delta-infra/?root"><summary>` + chevron + `delta-infra</summary>`
	ops := `<details class="source" data-fragment="/ui/tree/delta-ops/?root" open><summary>` + chevron + `delta-ops</summary>`
	contains(t, body, infra, ops, `<a href="/ui/r/delta-ops/duty/rota.md" aria-current="page">Rota</a>`,
		`<li><a href="/ui/w/delta/">Delta &lt;Group&gt;</a></li><li><a href="/ui/r/delta-ops/">delta-ops</a></li>`,
		`<option value="delta-infra">`, "All sources")
	if strings.Index(body, infra) > strings.Index(body, ops) {
		t.Error("the sources are not in their order")
	}
	lacks(t, body, "Infra home", `<option value="beta-kb">`)

	w := b.get("/ui/tree/delta-infra/?root")
	if w.Code != http.StatusOK {
		t.Fatalf("root: %d", w.Code)
	}
	contains(t, w.Body.String(), `<a href="/ui/r/delta-infra/index.md">Infra home</a>`, `data-fragment="/ui/tree/delta-infra/kubernetes"`)
	// The root of a source with a nav is its menu.
	contains(t, b.get("/ui/tree/gamma-kb/?root").Body.String(), "Gamma menu", "?other&amp;nav=")

	// A source without documents or before its first pass says so and leaves the
	// others in reach.
	source.files["delta-ops"] = nil
	contains(t, b.get("/ui/tree/delta-ops/?root").Body.String(), `<p class="tree-note">The repository is empty</p>`)
	contains(t, b.get("/ui/w/delta/").Header().Get("Location"), "delta-infra")
	contains(t, b.get("/ui/r/delta-ops/").Body.String(), infra)
	source.pending = true
	contains(t, b.get("/ui/tree/delta-ops/?root").Body.String(), `<p class="tree-note">Indexing is in progress</p>`)
	if code := b.get("/ui/tree/delta-ops/").Code; code != http.StatusNotFound {
		t.Errorf("folder before the first pass: %d", code)
	}
	source.pending, source.listErr = false, errors.New("synthetic")
	w = b.get("/ui/r/delta-infra/index.md")
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("unavailable: %d", w.Code)
	}
	contains(t, w.Body.String(), "/ui/tree/delta-ops/?root", `class="spaces findable"`)
}

// One workspace adds nothing to choose from: its pages, routes and forms are
// those of an installation without any.
func TestSingleWorkspaceLooksAsBefore(t *testing.T) {
	plain := func(source *fakeSource) *fakeSource {
		for i := range source.repos {
			r := &source.repos[i]
			r.WorkspaceID, r.WorkspaceName, r.WorkspaceOrder, r.SourceOrder = "", "", 0, 0
		}
		slices.Reverse(source.repos) // Delta is configured in the reverse order.
		return source
	}
	type page struct {
		target string
		code   int
		marks  []string
	}
	for _, tc := range []struct {
		id, start string
		hit, repo string // the source of the answer and the one the search names
		pages     []page // the last one searches
	}{
		{"alpha", "/ui/r/alpha-kb/index.md", "alpha-kb", "", []page{
			{"/ui/r/alpha-kb/kubernetes/index.md", http.StatusOK, []string{"<title>Alpha cluster · VedaSila</title>",
				`<a href="/ui/r/alpha-kb/index.md">Alpha home</a>`}},
			{"/ui/r/alpha-kb/nope.md", http.StatusNotFound, []string{`<a href="/ui/r/alpha-kb/index.md">Alpha home</a>`}},
			{"/ui/search?q=x", http.StatusOK, []string{`<a href="/ui/found/alpha-kb/kubernetes/index.md?`}},
		}},
		{"delta", "/ui/r/delta-infra/index.md", "delta-infra", "delta-ops", []page{
			{"/ui/r/delta-ops/duty/rota.md", http.StatusOK, []string{"<title>Rota · VedaSila</title>", `class="repos"`,
				`<a href="/ui/r/delta-infra/">delta-infra</a>`, `<a href="/ui/r/delta-ops/" aria-current="true">delta-ops</a>`}},
			{"/ui/r/delta-infra/index.md", http.StatusOK, []string{`<a href="/ui/r/delta-infra/" aria-current="true">delta-infra</a>`}},
			{"/ui/nowhere", http.StatusNotFound, nil},
			{"/ui/search?q=x&repo=delta-ops", http.StatusOK, []string{`<option value="delta-ops" selected>`,
				`<a href="/ui/found/delta-infra/kubernetes/index.md?`}},
		}},
	} {
		for _, workspace := range []string{tc.id, ""} {
			t.Run(tc.id+"/workspace="+workspace, func(t *testing.T) {
				source, shelf := only(clients(), tc.id), ` data-workspace="`+workspace+`"`
				if workspace == "" {
					source = plain(source)
				}
				searcher := &fakeSearcher{answer: SearchAnswer{Hits: []SearchHit{{Repo: tc.hit, Path: "kubernetes/index.md", Passage: "x"}}}}
				b := visit(t, Options{Source: source, Searcher: searcher}).signIn()
				if w := b.get("/ui/"); w.Code != http.StatusSeeOther || w.Header().Get("Location") != tc.start {
					t.Errorf("start: %d %q", w.Code, w.Header().Get("Location"))
				}
				for _, p := range tc.pages {
					w := b.get(p.target)
					if w.Code != p.code {
						t.Errorf("%s: %d", p.target, w.Code)
					}
					body := w.Body.String()
					contains(t, body, p.marks...)
					lacks(t, body, `class="client"`, `class="spaces`, `class="hit-client"`, `name="workspace"`, `name="all_workspaces"`, "/ui/w/")
					// Only the shelf in the browser knows the workspace.
					if workspace == "" {
						lacks(t, body, "data-workspace")
					} else {
						contains(t, body, shelf)
					}
				}
				want := SearchQuery{Text: "x", Repo: tc.repo, Workspace: workspace, Scope: store.ScopeOperational, Limit: maxSearchResults}
				if len(searcher.queries) != 1 || searcher.queries[0] != want {
					t.Errorf("queries %+v", searcher.queries)
				}
			})
		}
	}
}

func TestWorkspaceSearch(t *testing.T) {
	hits := []SearchHit{
		{Repo: "beta-kb", Path: "kubernetes/index.md", File: "clients/beta/docs/kubernetes/index.md", Passage: "x"},
		{Repo: "gamma-kb", Path: "kubernetes/index.md", File: "clients/gamma/docs/kubernetes/index.md", Passage: "x"},
	}
	searcher := &fakeSearcher{answer: SearchAnswer{Hits: hits, Sources: []SourceNote{{Repo: "gamma-kb"}}}}
	b := visit(t, Options{Source: clients(), Searcher: searcher}).signIn()

	const operational = store.ScopeOperational
	for query, want := range map[string]SearchQuery{
		"workspace=beta":                                     {Workspace: "beta", Scope: operational},
		"workspace=beta&all_workspaces=":                     {Workspace: "beta", Scope: operational},
		"workspace=beta&scope=all":                           {Workspace: "beta", Scope: store.ScopeAll}, // of the client only
		"repo=delta-ops":                                     {Workspace: "delta", Repo: "delta-ops", Scope: operational},
		"workspace=delta&repo=delta-ops":                     {Workspace: "delta", Repo: "delta-ops", Scope: operational},
		"all_workspaces=true":                                {AllWorkspaces: true, Scope: operational},
		"workspace=delta&repo=delta-ops&all_workspaces=true": {AllWorkspaces: true, Scope: operational},
	} {
		want.Text, want.Limit = "x", maxSearchResults
		for _, route := range []string{"/ui/search?q=x&", "/ui/search/results?q=x&"} {
			searcher.queries = nil
			if w := b.get(route + query); w.Code != http.StatusOK || len(searcher.queries) != 1 || searcher.queries[0] != want {
				t.Errorf("%s%s: %d %+v", route, query, w.Code, searcher.queries)
			}
		}
	}

	// Without a choice nothing is searched, and nothing else is guessed.
	searcher.queries = nil
	for _, route := range []string{"/ui/search?q=x", "/ui/search/results?q=x", "/ui/search/results?q=x&workspace=&all_workspaces=1"} {
		w := b.get(route)
		if w.Code != http.StatusOK {
			t.Errorf("%s: %d", route, w.Code)
		}
		contains(t, w.Body.String(), "Choose a workspace to search in")
	}
	for _, query := range []string{"workspace=omega", "repo=omega-kb", "workspace=beta&repo=gamma-kb", "workspace=beta&scope=x"} {
		for _, route := range []string{"/ui/search?q=x&", "/ui/search/results?q=x&"} {
			if w := b.get(route + query); w.Code != http.StatusBadRequest {
				t.Errorf("%s%s: %d", route, query, w.Code)
			}
		}
	}
	if len(searcher.queries) != 0 {
		t.Errorf("searched %+v", searcher.queries)
	}

	body := b.get("/ui/search?q=x&workspace=beta&all_workspaces=true").Body.String()
	contains(t, body, `<b class="hit-client">Beta</b> · beta-kb · kubernetes/index.md`, `<b class="hit-client">Gamma</b> · gamma-kb · kubernetes/index.md`,
		"Beta cluster", "Gamma cluster", "how current the index of Gamma · gamma-kb is",
		// The page stays in its workspace while the search is wider.
		`<a class="client" href="/ui/w/beta/"`, `<input type="hidden" name="workspace" value="beta" form="search-form">`,
		`name="all_workspaces" value="true" form="search-form" checked`)
	// Outside of all workspaces the form asks for one.
	contains(t, b.get("/ui/").Body.String(), `<select name="workspace" form="search-form"><option value="">Choose a workspace</option><option value="alpha">Alpha</option>`)
}

func TestProfileWarnsAboutAllWorkspaces(t *testing.T) {
	const warning = "Editing covers the documents of all current and future workspaces."
	s, _, _ := newKeySite(t, oidctest.Subject)
	_, body := s.reader().signIn().get(profilePath)
	contains(t, body, `id="key-edit-note"`)
	lacks(t, body, warning)
	s.options.Source = clients()
	s.restart(nil)
	b := s.reader().signIn()
	_, body = b.get(profilePath)
	contains(t, body, warning, `<li><a href="/ui/w/beta/">Beta</a></li>`)
	contains(t, b.profileIn("ru"), "Редактирование документов всех текущих и будущих рабочих пространств.")
	// Only editors can choose it.
	s, _, _ = newKeySite(t)
	s.options.Source = clients()
	s.restart(nil)
	_, body = s.reader().signIn().get(profilePath)
	lacks(t, body, warning)
}

func TestClientBoundary(t *testing.T) {
	for _, tc := range []struct {
		root, file string
		within     bool
	}{
		{"", "mkdocs.yml", true}, {".", "mkdocs.yml", true}, {"clients/beta", "clients/beta/mkdocs.yml", true},
		{"clients/beta/", "clients/beta/docs/mkdocs.yml", true}, {"clients/beta", "clients/mkdocs.yml", false},
		{"clients/beta", "mkdocs.yml", false}, {"clients/beta", "clients/beta-2/mkdocs.yml", false},
		{"clients/beta", "clients/beta/../gamma/mkdocs.yml", false},
	} {
		if got := withinClient(indexer.RepoConfig{ClientRoot: tc.root}, tc.file); got != tc.within {
			t.Errorf("%q in %q: %v", tc.file, tc.root, got)
		}
	}
}

const workspaceHarness = `<pre></pre><script>
const report = document.querySelector('pre');
const check = (name, ok) => { report.textContent += 'check ' + name + ' ' + Boolean(ok) + '\n'; };
const pause = (ms) => new Promise((done) => setTimeout(done, ms));
const open = (page, width = 1200) => new Promise((done) => {
  const frame = document.createElement('iframe');
  frame.src = '/page' + page;
  frame.width = width;
  frame.height = 800;
  frame.style.border = 0;
  frame.onload = () => done(frame.contentWindow);
  document.body.append(frame);
});
const shown = (element) => { const box = element.getBoundingClientRect(); return box.width > 0 && box.height > 0; };
const find = (win, box, text) => {
  const line = win.document.querySelector(box + ' .finder');
  line.value = text;
  line.dispatchEvent(new win.Event('input', { bubbles: true }));
  return [...win.document.querySelectorAll(box + ' li[data-find]')].filter(shown).map((row) => row.querySelector('a').textContent).join();
};
const count = (win) => win.document.querySelector('.shelf-open .count').textContent;
const recent = (win) => [...win.document.querySelectorAll('ul.recent a')].map((link) => link.textContent).join();
(async () => {
  try {
    // Two tabs: each keeps its workspace, its favourites and its history.
    localStorage.setItem('vedasila-reader:former:beta', '{}');
    const beta = await open('/ui/r/beta-kb/kubernetes/index.md');
    const gamma = await open('/ui/r/gamma-kb/kubernetes/index.md');
    beta.document.querySelector('.star').click();
    await pause(50);
    check('favourite', count(beta) === '1' && count(gamma) === '0');
    check('history', recent(beta) === 'Beta cluster' && recent(gamma) === 'Gamma cluster');
    check('again', count(await open('/ui/r/beta-kb/index.md')) === '1');
    check('former', localStorage.getItem('vedasila-reader:former:beta') === null);
    const outside = await open('/ui/');
    check('outside', !shown(outside.document.querySelector('.shelf-open')) &&
      Object.keys(localStorage).filter((name) => name.startsWith('vedasila-reader:')).length === 2);
    beta.vedasilaView.toggleTheme();
    check('theme', (await open('/ui/r/gamma-kb/index.md')).vedasilaView.theme() === beta.vedasilaView.theme());

    // The catalogue.
    check('catalogue-find', find(outside, '.catalogue', 'DELTA ops') === 'Delta <Group>');
    check('catalogue-none', find(outside, '.catalogue', 'nothing') === '' && shown(outside.document.querySelector('.find-none')));
    check('catalogue-all', find(outside, '.catalogue', '') === 'Alpha,Beta,Gamma,Delta <Group>');
    check('catalogue-wide', !shown(outside.document.querySelector('nav.tree')));
    check('catalogue-reader', outside.document.querySelector('.catalogue-add') === null);
    const catalogueAddFits = async (width) => {
      const doc = (await open('/editor', width)).document;
      const finder = doc.querySelector('.catalogue .finder');
      const add = doc.querySelector('.catalogue-add');
      if (!add || !finder) return false;
      const line = finder.getBoundingClientRect(), button = add.getBoundingClientRect();
      const cards = doc.querySelector('.clients').getBoundingClientRect();
      return add.pathname === '/ui/new-workspace' &&
        add.getAttribute('aria-label') === 'Add workspace' &&
        button.width >= 44 && button.left > line.right && button.left - line.right <= 16 &&
        Math.abs((line.top + line.bottom) - (button.top + button.bottom)) < 2 &&
        Math.abs(cards.right - button.right) < 2 && button.right <= width;
    };
    check('catalogue-add-1200', await catalogueAddFits(1200));
    check('catalogue-add-390', await catalogueAddFits(390));

    // The switcher. The panel of a closed details still has a size, so ask the
    // browser whether it is visible.
    const spaces = beta.document.querySelector('details.spaces');
    const panel = spaces.querySelector('.spaces-panel');
    check('switcher-closed', shown(spaces) && !spaces.open && !panel.checkVisibility());
    spaces.querySelector('summary').click();
    await pause(50);
    check('switcher-open', spaces.open && panel.checkVisibility());
    check('switcher-find', find(beta, '.spaces', 'gam') === 'Gamma');
    beta.document.body.click();
    await pause(50);
    check('switcher-leaves', !spaces.open && spaces.querySelector('.finder').value === '');

    // The search looks into the workspace until the reader widens it.
    const form = beta.document.getElementById('search-form');
    const query = () => { const data = new beta.FormData(form); return data.get('workspace') + ' ' + data.get('all_workspaces'); };
    check('search-here', query() === 'beta ');
    form.querySelector('.where input[value=true]').click();
    check('search-all', query() === 'beta true');

    // The roots of several sources.
    const delta = await open('/ui/r/delta-ops/duty/rota.md');
    const roots = [...delta.document.querySelectorAll('details.source')];
    check('roots', roots.length === 2 && !roots[0].open && roots[1].open);
    check('next', delta.document.querySelector('.end .next').hidden);

    // A phone names the client in the header and keeps the switcher in the menu.
    const phone = (await open('/ui/r/delta-ops/duty/rota.md', 390)).document;
    check('phone-header', shown(phone.querySelector('.client')) && shown(phone.querySelector('.search')));
    check('phone-menu', !shown(phone.querySelector('.spaces')));
    phone.querySelector('.burger').click();
    check('phone-drawer', shown(phone.querySelector('.spaces')));
    check('phone-catalogue', shown((await open('/ui/', 390)).document.querySelector('.clients')));
    report.textContent += 'finished\n';
  } catch (error) {
    report.textContent += 'stopped by ' + error + '\n';
  }
})();
</script>`

// workspaceChecks names every check of the harness.
var workspaceChecks = []string{
	"favourite", "history", "again", "former", "outside", "theme",
	"catalogue-find", "catalogue-none", "catalogue-all", "catalogue-wide",
	"catalogue-reader", "catalogue-add-1200", "catalogue-add-390",
	"switcher-closed", "switcher-open", "switcher-find", "switcher-leaves",
	"search-here", "search-all", "roots", "next",
	"phone-header", "phone-menu", "phone-drawer", "phone-catalogue",
}

var (
	checkLine   = regexp.MustCompile(`(?m)^(?:.*<pre>)?check ([\w-]+) (true|false)$`)
	stoppedLine = regexp.MustCompile(`(?m)^(?:.*<pre>)?stopped by .*$`)
)

// harnessFaults tells what is wrong with the report in a dumped page. Each
// wanted check has to be there once and to hold, and no other may appear.
func harnessFaults(dump string, wanted []string) []string {
	var faults []string
	results := map[string][]string{}
	for _, row := range checkLine.FindAllStringSubmatch(dump, -1) {
		if !slices.Contains(wanted, row[1]) {
			faults = append(faults, "unknown check "+row[1])
		}
		results[row[1]] = append(results[row[1]], row[2])
	}
	for _, name := range wanted {
		if got := results[name]; !slices.Equal(got, []string{"true"}) {
			faults = append(faults, fmt.Sprintf("check %s: %v", name, got))
		}
	}
	if !strings.Contains(dump, "\nfinished\n") {
		faults = append(faults, "not finished: "+stoppedLine.FindString(dump))
	}
	return faults
}

func TestWorkspaceHarnessFaults(t *testing.T) {
	for report, want := range map[string]int{
		"check a true\ncheck b true\nfinished\n":               0,
		"\nfinished\n":                                         2, // no check at all
		"check a true\nfinished\n":                             1,
		"check a true\ncheck b false\nfinished\n":              1,
		"check a true\ncheck a true\ncheck b true\nfinished\n": 1,
		"check a true\ncheck b true\ncheck c true\nfinished\n": 1,
		"check a true\ncheck b true\nstopped by Error\n":       1,
	} {
		if got := harnessFaults("<html><body><pre>"+report+"</pre>", []string{"a", "b"}); len(got) != want {
			t.Errorf("%q: %q", report, got)
		}
	}
	// The list and the harness name the same checks.
	var named []string
	for _, m := range regexp.MustCompile(`check\('([\w-]+)'`).FindAllStringSubmatch(workspaceHarness, -1) {
		named = append(named, m[1])
	}
	if !slices.Equal(named, workspaceChecks) {
		t.Errorf("the harness has the checks %v", named)
	}
}

// Only a browser can tell whether tabs keep apart and the lists work: set
// CHROME_PATH to Chrome or Chromium to run this test.
func TestWorkspacesInBrowser(t *testing.T) {
	chrome := os.Getenv("CHROME_PATH")
	if chrome == "" {
		t.Skip("CHROME_PATH is not set")
	}
	b := visit(t, Options{Source: clients(), Searcher: &fakeSearcher{}}).signIn()
	mux := http.NewServeMux()
	mux.Handle("GET /ui/static/", b.handler)
	editor := newWorkspaceSite(t, true)
	editor.options.Source = clients()
	editor.restart(nil)
	res, editorPage := editor.reader().signIn().get("/ui/")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("editor catalogue: %d", res.StatusCode)
	}
	mux.HandleFunc("GET /page/editor", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, editorPage)
	})
	// Only the markup is passed on: the policy of the real page forbids frames.
	mux.HandleFunc("GET /page/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, b.get(strings.TrimPrefix(r.URL.Path, "/page")).Body.String())
	})
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<!doctype html>\n", workspaceHarness)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, chrome, "--headless", "--disable-gpu", "--no-sandbox", "--no-first-run",
		"--user-data-dir="+t.TempDir(), "--virtual-time-budget=30000", "--dump-dom", server.URL+"/").Output()
	if err != nil {
		t.Fatalf("browser: %v", err)
	}
	for _, fault := range harnessFaults(string(out), workspaceChecks) {
		t.Error(fault)
	}
}
