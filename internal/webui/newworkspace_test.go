package webui

import (
	"context"
	"html"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/catalog"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/oidctest"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// growingSource is a fakeSource to which the catalog adds sources.
type growingSource struct {
	*fakeSource
	mu sync.Mutex
}

func (g *growingSource) Repos() []indexer.RepoConfig {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.repos)
}

func (g *growingSource) add(repos []indexer.RepoConfig) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	added := 0
	for _, r := range repos {
		if !slices.ContainsFunc(g.repos, func(have indexer.RepoConfig) bool { return have.Name == r.Name }) {
			g.repos = append(g.repos, r)
			added++
		}
	}
	return added
}

const projectURL = "https://git.example.org/teams/handbook.git"

// workspaceSite is an installation without repositories where the account of
// the provider may add them.
type workspaceSite struct {
	*site
	directory *fakeDirectory
	catalog   *catalog.Service
	content   *store.MemoryCatalog
	source    *growingSource
	probe     error
	probed    int
}

func newWorkspaceSite(t *testing.T, editor bool) *workspaceSite {
	t.Helper()
	s := &workspaceSite{site: newSite(t), directory: &fakeDirectory{}, content: store.NewMemoryCatalog(),
		source: &growingSource{fakeSource: &fakeSource{files: map[string]map[string]string{
			"ui-default": {"index.md": "# Workshop handbook\n"},
		}}}}
	var editors []string
	if editor {
		editors = []string{oidctest.Subject}
	}
	keys := personalkey.NewService(store.NewMemoryPersonalKeys(s.options.now), s.directory, s.provider.Issuer, editors...)
	s.catalog = catalog.New(catalog.Options{Store: s.content, Editors: keys,
		ReservedNames: DefaultWorkspaceNames(),
		Probe: func(context.Context, indexer.RepoConfig) error {
			s.probed++
			return s.probe
		}})
	if _, err := s.catalog.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.catalog.Bind(s.source.add)
	s.options.Keys, s.options.Source, s.options.Workspaces = keys, s.source, s.catalog
	s.restart(nil)
	return s
}

func (s *workspaceSite) recorded() int {
	s.t.Helper()
	content, err := s.content.LoadCatalog(s.t.Context())
	if err != nil {
		s.t.Fatal(err)
	}
	return len(content.Sources)
}

// workspaceForm fills the form as it is shown.
func (b *reader) workspaceForm() url.Values {
	b.t.Helper()
	res, body := b.get(newWorkspacePath)
	token := formField.FindStringSubmatch(body)
	if res.StatusCode != http.StatusOK || token == nil {
		b.t.Fatalf("form: %s", answered(res, body))
	}
	return url.Values{"form": {token[1]}, "name": {"Handbook"}, "url": {projectURL}, "branch": {"main"}, "folder": {""}}
}

// sendWorkspace submits the form and, when the server asks, confirms the
// session at the provider.
func (b *reader) sendWorkspace(form url.Values, headers ...string) (*http.Response, string) {
	b.t.Helper()
	res, body := b.post(workspaceFlowPath, form, headers...)
	link := continueLink.FindStringSubmatch(body)
	if res.StatusCode != http.StatusOK || link == nil {
		return res, body
	}
	return b.open(b.redirect(html.UnescapeString(link[1])), headers...)
}

func TestProfileIncludesWorkspaceManagementInEditing(t *testing.T) {
	for _, editor := range []bool{false, true} {
		s := newWorkspaceSite(t, editor)
		reader := s.reader().signIn()
		_, body := reader.get(profilePath)
		reader.offers(body, editor, personalkey.DefaultScopes()...)
		if editor {
			shows(t, body, "Editing also lets the client add and remove workspaces.")
			token, _, _ := reader.issue(personalkey.ScopeEdit)
			if token == "" {
				t.Fatal("editing key was not issued")
			}
		}
	}
}

func TestAddWorkspaceFromAnEmptyInstallation(t *testing.T) {
	s := newWorkspaceSite(t, true)
	b := s.reader().signIn()

	res, page := b.get("/ui/")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("start: %d", res.StatusCode)
	}
	shows(t, page, "No repository is connected", `href="`+newWorkspacePath+`"`)

	_, page = b.get(newWorkspacePath)
	shows(t, page, "New workspace", `name="name"`, `name="url"`, `name="branch" value="main"`, `name="folder"`,
		"Every reader of this installation")
	hides(t, page, "<script>", ` style="`)

	form := b.workspaceForm()
	res, page = b.sendWorkspace(form)
	status := statusPrefix + "ui-default"
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != status || s.recorded() != 1 {
		t.Fatalf("add: %d %q, %d recorded", res.StatusCode, res.Header.Get("Location"), s.recorded())
	}
	res, page = b.get(status)
	if res.StatusCode != http.StatusOK || res.Header.Get("Refresh") == "" {
		t.Fatalf("status before the first pass: %d", res.StatusCode)
	}
	shows(t, page, "Handbook", "Indexing")

	s.catalog.Observe(t.Context(), s.source.Repos()[0], "")
	res, page = b.get(status)
	if res.Header.Get("Refresh") != "" {
		t.Error("a finished status keeps reloading")
	}
	shows(t, page, "Ready", `href="/ui/r/ui-default/"`)

	// The same form again leads to the same workspace.
	res, _ = b.sendWorkspace(form)
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != status || s.recorded() != 1 {
		t.Errorf("sent again: %d %q, %d recorded", res.StatusCode, res.Header.Get("Location"), s.recorded())
	}

	// One workspace needs no choice.
	res, _ = b.get("/ui/")
	at := res.Header.Get("Location")
	if !strings.HasPrefix(at, repoURL("ui-default")) {
		t.Fatalf("start with one source: %d %q", res.StatusCode, at)
	}
	res, page = b.get(at)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("documents: %d", res.StatusCode)
	}
	shows(t, page, "Workshop handbook", `href="`+newWorkspacePath+`"`)
	hides(t, page, "No repository is connected")
}

func TestWorkspaceStatusStates(t *testing.T) {
	s := newWorkspaceSite(t, true)
	b := s.reader().signIn()
	if res, _ := b.sendWorkspace(b.workspaceForm()); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("add: %d", res.StatusCode)
	}
	repo := s.source.Repos()[0]
	for _, tc := range []struct {
		code, text string
		reloads    bool
	}{
		{indexer.FailureFolder, "The folder is no longer in the branch.", true},
		{indexer.FailureGit, "The repository cannot be read. The server tries again.", true},
		{indexer.FailureIndex, "The documents could not be indexed.", true},
		{"", "Ready", false},
	} {
		s.catalog.Observe(t.Context(), repo, tc.code)
		res, page := b.get(statusPrefix + repo.Name)
		shows(t, page, tc.text)
		if (res.Header.Get("Refresh") != "") != tc.reloads {
			t.Errorf("%q: reload %q", tc.code, res.Header.Get("Refresh"))
		}
	}
	s.source.files = map[string]map[string]string{}
	_, page := b.get(statusPrefix + repo.Name)
	shows(t, page, "No suitable documents")
	if res, _ := b.get(statusPrefix + "ui-absent"); res.StatusCode != http.StatusNotFound {
		t.Errorf("unknown source: %d", res.StatusCode)
	}
}

func TestWorkspaceFormKeepsValuesAndNamesTheMistake(t *testing.T) {
	s := newWorkspaceSite(t, true)
	b := s.reader().signIn()
	for name, tc := range map[string]struct {
		field, value, message string
		probe                 error
		probed                int
	}{
		"no name":        {"name", "", "Fill in this field.", nil, 0},
		"plain http":     {"url", "http://git.example.org/a.git", "Give an HTTPS or SSH address", nil, 0},
		"bad branch":     {"branch", "-x", "This value cannot be used.", nil, 0},
		"missing branch": {"branch", "absent", "The repository has no such branch.", indexer.ErrProbeBranch, 1},
		"missing folder": {"folder", "absent", "The branch has no such folder.", indexer.ErrProbeFolder, 1},
		"unreachable":    {"folder", "docs", "The repository cannot be read. Check the address", indexer.ErrProbeUnreachable, 1},
	} {
		s.restart(nil) // each case has the limit of attempts to itself
		s.probe, s.probed = tc.probe, 0
		form := b.workspaceForm()
		form.Set("name", `Склад <b>`)
		form.Set(tc.field, tc.value)
		res, page := b.sendWorkspace(form)
		if res.StatusCode != http.StatusUnprocessableEntity || s.probed != tc.probed || s.recorded() != 0 {
			t.Errorf("%s: %d, %d checks, %d recorded", name, res.StatusCode, s.probed, s.recorded())
		}
		shows(t, page, tc.message, `name="return" value="/ui/new-workspace"`, `value="`+html.EscapeString(form.Get("url"))+`"`, `value="`+html.EscapeString(form.Get("name"))+`"`)
		hides(t, page, "<b>")
	}
}

func TestWorkspaceRefusals(t *testing.T) {
	s := newWorkspaceSite(t, true)
	b := s.reader().signIn()

	form := b.workspaceForm()
	for name, headers := range map[string][]string{
		"fetch metadata": {"Sec-Fetch-Site", "cross-site"}, "origin": {"Origin", "https://evil.example.org"},
	} {
		if res, _ := b.post(workspaceFlowPath, form, headers...); res.StatusCode != http.StatusForbidden {
			t.Errorf("%s: %d", name, res.StatusCode)
		}
	}
	for name, token := range map[string]string{"none": "", "forged": "AAAA", "of a session": b.cookies("/ui/")[0].Value} {
		sent := b.workspaceForm()
		sent.Set("form", token)
		if res, _ := b.sendWorkspace(sent); res.StatusCode != http.StatusForbidden {
			t.Errorf("token %s: %d", name, res.StatusCode)
		}
	}
	other := s.reader().signIn()
	s.restart(nil)
	if res, _ := other.sendWorkspace(b.workspaceForm()); res.StatusCode != http.StatusForbidden {
		t.Errorf("form of another session: %d", res.StatusCode)
	}

	for err, status := range map[error]int{
		personalkey.ErrDenied:      http.StatusForbidden,
		personalkey.ErrUnavailable: http.StatusServiceUnavailable,
	} {
		s.restart(nil)
		sent := b.workspaceForm()
		s.directory.err = err
		if res, _ := b.sendWorkspace(sent); res.StatusCode != status {
			t.Errorf("%v: %d, want %d", err, res.StatusCode, status)
		}
		s.directory.err = nil
	}

	// The provider confirms nothing any more: what was typed stays.
	s.restart(nil)
	res, page := b.post(workspaceFlowPath, b.workspaceForm())
	link := continueLink.FindStringSubmatch(page)
	if res.StatusCode != http.StatusOK || link == nil {
		t.Fatalf("confirmation: %d", res.StatusCode)
	}
	callback := mustParse(t, b.redirect(html.UnescapeString(link[1])))
	q := callback.Query()
	q.Del("code")
	q.Set("error", "login_required")
	callback.RawQuery = q.Encode()
	res, page = b.get(callback.String())
	if res.StatusCode != http.StatusOK {
		t.Errorf("login_required: %d", res.StatusCode)
	}
	shows(t, page, "your single sign-on session could not be confirmed", `value="Handbook"`, `id="sign-in-again"`)

	if s.recorded() != 0 || s.probed != 0 {
		t.Errorf("%d recorded, %d checks of the repository", s.recorded(), s.probed)
	}
}

func TestWorkspaceNeedsAnEditor(t *testing.T) {
	s := newWorkspaceSite(t, false)
	b := s.reader().signIn()
	_, page := b.get("/ui/")
	hides(t, page, newWorkspacePath)
	res, page := b.get(newWorkspacePath)
	if res.StatusCode != http.StatusForbidden || formField.MatchString(page) {
		t.Errorf("form for a reader: %d", res.StatusCode)
	}
	if res, _ := b.post(workspaceFlowPath, url.Values{"name": {"x"}}); res.StatusCode != http.StatusForbidden {
		t.Errorf("submitted by a reader: %d", res.StatusCode)
	}
	if res, _ := b.get(statusPrefix + "ui-default"); res.StatusCode != http.StatusNotFound {
		t.Errorf("status for a reader: %d", res.StatusCode)
	}

	// A sign-in with the shared key names no account.
	shared := s.reader()
	if res, _ := shared.post(loginPath, url.Values{"key": {testKey}}); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("key sign-in: %d", res.StatusCode)
	}
	res, page = shared.get(newWorkspacePath)
	if res.StatusCode != http.StatusForbidden || formField.MatchString(page) {
		t.Errorf("shared key: %d", res.StatusCode)
	}
	shows(t, page, "needs an account of single sign-on")
}

func TestWorkspaceFormInRussian(t *testing.T) {
	s := newWorkspaceSite(t, true)
	b := s.reader().signIn()
	res, page := b.open(s.server.URL+newWorkspacePath, "Accept-Language", "ru")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("form: %d", res.StatusCode)
	}
	russian := s.handler.Load().dictionaries["ru"]
	shows(t, page, russian["ws_title"], russian["ws_name"], russian["ws_folder_note"], russian["ws_visibility"])
	hides(t, page, "New workspace", "Fill in this field")
	_, page = b.open(s.server.URL+"/ui/", "Accept-Language", "ru")
	shows(t, page, russian["connect_title"], russian["ws_connect"])
}
