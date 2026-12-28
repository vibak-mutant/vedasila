package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
	"github.com/vibak-mutant/vedasila/internal/store"
)

const (
	sharedURL = "https://git.example.org/docs/handbook.git"
	groupURL  = "https://git.example.org/teams/"
)

var editor = personalkey.Owner{Issuer: "https://id.example.org", Subject: "editor"}

// editors answers each check with the next error of the list, then with none.
type editors struct {
	mu     sync.Mutex
	errors []error
}

func (e *editors) CanEdit(owner personalkey.Owner) bool { return owner == editor }

func (e *editors) CheckEditor(_ context.Context, owner personalkey.Owner) error {
	if owner.Issuer != editor.Issuer {
		return personalkey.ErrDenied
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.errors) == 0 {
		return nil
	}
	err := e.errors[0]
	e.errors = e.errors[1:]
	return err
}

// world is one catalog with the processes which share it.
type world struct {
	t       *testing.T
	store   store.CatalogStore
	static  []indexer.RepoConfig
	editors *editors
	probed  atomic.Int64
	probe   error
}

func newWorld(t *testing.T, static []indexer.RepoConfig) *world {
	t.Helper()
	return &world{t: t, store: store.NewMemoryCatalog(), static: static, editors: &editors{}}
}

// start is a process which starts, or starts again, on the catalog.
func (w *world) start() *Service {
	w.t.Helper()
	s := New(Options{Store: w.store, Static: w.static, Editors: w.editors,
		ReservedNames: []string{"По умолчанию"},
		Probe: func(context.Context, indexer.RepoConfig) error {
			w.probed.Add(1)
			return w.probe
		}})
	if _, err := s.Start(w.t.Context()); err != nil {
		w.t.Fatal(err)
	}
	return s
}

func request(id, name, folder string) Request {
	return Request{ID: id, Name: name, URL: sharedURL, Branch: "main", Folder: folder}
}

func teamRequest(id, name, project string) Request {
	return Request{ID: id, Name: name, URL: groupURL + project + ".git", Branch: "main"}
}

func (w *world) create(s *Service, r Request) string {
	w.t.Helper()
	source, err := s.Create(w.t.Context(), editor, r)
	if err != nil {
		w.t.Fatalf("create %q: %v", r.Name, err)
	}
	return source
}

func refused(t *testing.T, err error, field, code string) {
	t.Helper()
	var got *FieldError
	if !errors.As(err, &got) || got.Field != field || got.Code != code {
		t.Errorf("got %v, want %s %s", err, field, code)
	}
}

// layout lists workspace id=name:sources in the order readers see.
func layout(repos []indexer.RepoConfig) string {
	sorted := slices.Clone(repos)
	slices.SortStableFunc(sorted, func(a, b indexer.RepoConfig) int {
		if a.WorkspaceOrder != b.WorkspaceOrder {
			return a.WorkspaceOrder - b.WorkspaceOrder
		}
		return a.SourceOrder - b.SourceOrder
	})
	var out []string
	last := ""
	for _, r := range sorted {
		if r.WorkspaceID != last {
			out = append(out, r.WorkspaceID+"="+r.WorkspaceName+":"+r.Name)
			last = r.WorkspaceID
			continue
		}
		out[len(out)-1] += "," + r.Name
	}
	return strings.Join(out, " ")
}

func gitSource(name, folder string) indexer.RepoConfig {
	return indexer.RepoConfig{Name: name, SourceType: "git", URL: sharedURL, Branch: "main",
		Path: folder, ClientRoot: folder, RemoteID: "handbook"}
}

func implicitSources(repos ...indexer.RepoConfig) []indexer.RepoConfig {
	for i := range repos {
		repos[i].WorkspaceID, repos[i].WorkspaceName = DefaultID, DefaultName
		repos[i].WorkspaceUnnamed, repos[i].SharedIndex, repos[i].SourceOrder = true, true, i
	}
	return repos
}

func listed(n int) []indexer.RepoConfig {
	var out []indexer.RepoConfig
	for i, id := range []string{"alpha", "beta", "gamma", "delta", "epsilon"}[:n] {
		r := gitSource(id+"-kb", "clients/"+id)
		r.WorkspaceID, r.WorkspaceName, r.WorkspaceOrder = id, strings.ToUpper(id[:1])+id[1:], i
		out = append(out, r)
	}
	return out
}

func TestEmptyInstallationIsFilledThenGrows(t *testing.T) {
	w := newWorld(t, nil)
	s := w.start()
	if got := s.Sources(); len(got) != 0 {
		t.Fatalf("sources of an empty installation: %v", got)
	}
	content, err := w.store.LoadCatalog(t.Context())
	if err != nil || len(content.Workspaces) != 1 || content.Workspaces[0].ID != DefaultID || !content.Workspaces[0].Unnamed {
		t.Fatalf("empty catalog: %+v %v", content.Workspaces, err)
	}

	w.create(s, teamRequest("one", "Handbook", "handbook"))
	if got, want := layout(s.Sources()), "default=Handbook:ui-default"; got != want {
		t.Fatalf("after the first source: %s, want %s", got, want)
	}
	// Filling the empty built-in workspace records who did it, restarts included.
	for range 2 {
		content, err = w.store.LoadCatalog(t.Context())
		if err != nil || content.Workspaces[0].AuthorIssuer != editor.Issuer || content.Workspaces[0].AuthorSubject != editor.Subject {
			t.Fatalf("author of the first workspace: %+v %v", content.Workspaces, err)
		}
		w.start()
	}
	w.create(s, teamRequest("two", "Склад Қойма", "stock"))
	want := "default=Handbook:ui-default sklad-qoyma=Склад Қойма:ui-sklad-qoyma"
	if got := layout(s.Sources()); got != want {
		t.Fatalf("after the second: %s, want %s", got, want)
	}
	if got := layout(w.start().Sources()); got != want {
		t.Errorf("after a restart: %s, want %s", got, want)
	}
}

func TestSourcesWithoutAListStayInDefault(t *testing.T) {
	w := newWorld(t, implicitSources(gitSource("knowledge-base", "docs"), gitSource("runbooks", "runbooks")))
	s := w.start()
	if got, want := layout(s.Sources()), "default=Default:knowledge-base,runbooks"; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	for _, name := range []string{"Default", "по умолчанию"} {
		_, err := s.Create(t.Context(), editor, teamRequest("taken-"+name, name, "stock"))
		refused(t, err, FieldName, CodeTaken)
	}
	w.create(s, request("one", "Stock", "stock"))
	want := "default=Default:knowledge-base,runbooks stock=Stock:ui-stock"
	if got := layout(s.Sources()); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	restarted := w.start().Sources()
	if got := layout(restarted); got != want {
		t.Errorf("after a restart: %s, want %s", got, want)
	}
	for _, r := range restarted {
		if !r.SharedIndex {
			t.Errorf("%s would bind its index and lose what an earlier release built", r.Name)
		}
	}
}

func TestConfiguredListIsKeptAsItIs(t *testing.T) {
	w := newWorld(t, listed(5))
	s := w.start()
	want := "alpha=Alpha:alpha-kb beta=Beta:beta-kb gamma=Gamma:gamma-kb delta=Delta:delta-kb epsilon=Epsilon:epsilon-kb"
	if got := layout(s.Sources()); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	// An ID and a name of the built-in workspace stay reserved for it.
	w.create(s, request("six", "Default", "clients/zeta"))
	want += " default-2=Default:ui-default-2"
	if got := layout(s.Sources()); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	if got := layout(w.start().Sources()); got != want {
		t.Errorf("after a restart: %s, want %s", got, want)
	}
}

func TestRefusedBeforeTheNetwork(t *testing.T) {
	static := listed(2)
	static[0].Exclude = []string{"clients/alpha-private"}
	for name, tc := range map[string]struct {
		change      func(*Request)
		field, code string
	}{
		"no name":          {func(r *Request) { r.Name = "" }, FieldName, CodeRequired},
		"long name":        {func(r *Request) { r.Name = strings.Repeat("я", MaxName+1) }, FieldName, CodeInvalid},
		"name of another":  {func(r *Request) { r.Name = "ALPHA" }, FieldName, CodeTaken},
		"no address":       {func(r *Request) { r.URL = "" }, FieldURL, CodeRequired},
		"no repository":    {func(r *Request) { r.URL = "https://git.example.org" }, FieldURL, CodeAddress},
		"no host":          {func(r *Request) { r.URL = "https:///a.git" }, FieldURL, CodeAddress},
		"dot segments":     {func(r *Request) { r.URL = groupURL + "../secret.git" }, FieldURL, CodeAddress},
		"encoded segment":  {func(r *Request) { r.URL = groupURL + "%2e%2e/secret.git" }, FieldURL, CodeAddress},
		"query":            {func(r *Request) { r.URL = groupURL + "a.git?token=x" }, FieldURL, CodeAddress},
		"bad port":         {func(r *Request) { r.URL = "https://git.example.org:99999/teams/a.git" }, FieldURL, CodeAddress},
		"with a password":  {func(r *Request) { r.URL = "https://u:p@git.example.org/teams/a.git" }, FieldURL, CodeAddress},
		"with a user":      {func(r *Request) { r.URL = "https://u@git.example.org/teams/a.git" }, FieldURL, CodeAddress},
		"ssh password":     {func(r *Request) { r.URL = "ssh://git:p@git.example.org/teams/a.git" }, FieldURL, CodeAddress},
		"ssh option":       {func(r *Request) { r.URL = "ssh://-oProxyCommand=x/a.git" }, FieldURL, CodeAddress},
		"short ssh form":   {func(r *Request) { r.URL = "git@git.example.org:teams/a.git" }, FieldURL, CodeAddress},
		"plain http":       {func(r *Request) { r.URL = "http://git.example.org/teams/a.git" }, FieldURL, CodeAddress},
		"a local path":     {func(r *Request) { r.URL = "file:///etc" }, FieldURL, CodeAddress},
		"a helper":         {func(r *Request) { r.URL = "ext::sh -c id" }, FieldURL, CodeAddress},
		"no branch":        {func(r *Request) { r.Branch = "" }, FieldBranch, CodeRequired},
		"option as branch": {func(r *Request) { r.Branch = "--upload-pack=x" }, FieldBranch, CodeInvalid},
		"folder upwards":   {func(r *Request) { r.Folder = "../secret" }, FieldFolder, CodeInvalid},
		"excluded folder":  {func(r *Request) { r.Folder = "clients/alpha-private/notes" }, FieldFolder, CodeExcluded},
		"overlap below":    {func(r *Request) { r.Folder = "clients/beta/inner" }, FieldFolder, CodeOverlap},
		"overlap above":    {func(r *Request) { r.Folder = "clients" }, FieldFolder, CodeOverlap},
		"whole repository": {func(r *Request) { r.Folder = "" }, FieldFolder, CodeOverlap},
	} {
		w := newWorld(t, static)
		r := request("id", "Zeta", "clients/zeta")
		tc.change(&r)
		_, err := w.start().Create(t.Context(), editor, r)
		var got *FieldError
		if !errors.As(err, &got) || got.Field != tc.field || got.Code != tc.code {
			t.Errorf("%s: got %v, want %s %s", name, err, tc.field, tc.code)
		}
		if n := w.probed.Load(); n != 0 {
			t.Errorf("%s: %d uses of the network", name, n)
		}
	}
}

func TestNothingIsRecordedWhenTheRepositoryIsRefused(t *testing.T) {
	for _, tc := range []struct {
		probe       error
		field, code string
	}{
		{indexer.ErrProbeUnreachable, FieldURL, CodeUnreachable},
		{indexer.ErrProbeEmpty, FieldURL, CodeEmpty},
		{indexer.ErrProbeBranch, FieldBranch, CodeBranchMissing},
		{indexer.ErrProbeFolder, FieldFolder, CodeFolderMissing},
		{context.DeadlineExceeded, FieldURL, CodeTimeout},
	} {
		w := newWorld(t, nil)
		w.probe = tc.probe
		s := w.start()
		_, err := s.Create(t.Context(), editor, teamRequest("id", "Zeta", "zeta"))
		refused(t, err, tc.field, tc.code)
		content, _ := w.store.LoadCatalog(t.Context())
		if len(content.Sources) != 0 || len(s.Sources()) != 0 {
			t.Errorf("%v: recorded %+v", tc.probe, content.Sources)
		}
		// The same form can be corrected and sent again.
		w.probe = nil
		w.create(s, teamRequest("id", "Zeta", "zeta"))
	}
}

func TestWhoMayAdd(t *testing.T) {
	for name, checks := range map[string][]error{
		"denied":                 {personalkey.ErrDenied},
		"directory down":         {personalkey.ErrUnavailable},
		"disabled while probing": {nil, personalkey.ErrDenied},
		"lost while probing":     {nil, personalkey.ErrUnavailable},
	} {
		w := newWorld(t, nil)
		w.editors.errors = slices.Clone(checks)
		_, err := w.start().Create(t.Context(), editor, teamRequest("id", "Zeta", "zeta"))
		if !errors.Is(err, checks[len(checks)-1]) {
			t.Errorf("%s: %v", name, err)
		}
		if content, _ := w.store.LoadCatalog(t.Context()); len(content.Sources) != 0 {
			t.Errorf("%s: recorded", name)
		}
	}
	w := newWorld(t, nil)
	s := New(Options{Store: w.store})
	if _, err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(t.Context(), editor, teamRequest("id", "Zeta", "zeta")); !errors.Is(err, personalkey.ErrDenied) {
		t.Errorf("without editors: %v", err)
	}
}

func TestOneFormAddsOnce(t *testing.T) {
	w := newWorld(t, nil)
	replicas := []*Service{w.start(), w.start()}
	sources := make([]string, 8)
	var wg sync.WaitGroup
	for i := range sources {
		wg.Go(func() {
			source, err := replicas[i%2].Create(t.Context(), editor, teamRequest("one", "Zeta", "zeta"))
			if err != nil {
				t.Error(err)
			}
			sources[i] = source
		})
	}
	wg.Wait()
	content, _ := w.store.LoadCatalog(t.Context())
	if len(content.Sources) != 1 || len(slices.Compact(sources)) != 1 {
		t.Errorf("sources %v, recorded %d", sources, len(content.Sources))
	}
	other := personalkey.Owner{Issuer: editor.Issuer, Subject: "another"}
	if _, err := replicas[0].Create(t.Context(), other, teamRequest("one", "Zeta", "zeta")); !errors.Is(err, personalkey.ErrDenied) {
		t.Errorf("form of another account: %v", err)
	}
}

func TestParallelFormsDoNotOverlap(t *testing.T) {
	w := newWorld(t, nil)
	replicas := []*Service{w.start(), w.start()}
	var added atomic.Int64
	var wg sync.WaitGroup
	for i, id := range []string{"a", "b", "c", "d"} {
		wg.Go(func() {
			_, err := replicas[i%2].Create(t.Context(), editor, teamRequest(id, "Workspace "+id, "one"))
			var mistake *FieldError
			switch {
			case err == nil:
				added.Add(1)
			case !errors.As(err, &mistake) || mistake.Code != CodeOverlap:
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if added.Load() != 1 {
		t.Errorf("%d workspaces read the same files", added.Load())
	}
}

// More than the twenty which an earlier draft allowed.
func TestNumberOfWorkspacesHasNoLimit(t *testing.T) {
	const many = 25
	w := newWorld(t, nil)
	s := w.start()
	for i := range many {
		n := strconv.Itoa(i)
		w.create(s, teamRequest(n, "Workspace "+n, "project-"+n))
	}
	restarted := w.start().Sources()
	workspaces := map[string]bool{}
	for _, r := range restarted {
		workspaces[r.WorkspaceID] = true
	}
	if len(restarted) != many || len(workspaces) != many {
		t.Errorf("%d sources in %d workspaces", len(restarted), len(workspaces))
	}
}

// The editor chooses the server: no setting of the installation names it, also
// without any configured source.
func TestAnyRepositoryAddress(t *testing.T) {
	for _, address := range []string{
		"https://code.example.net/a.git",
		"https://git.example.com:8443/group/sub/project",
		"https://git.example.com/trailing/",
		"ssh://git@code.example.net/a.git",
		"ssh://git@code.example.net:2222/~reader/a.git",
		"ssh://code.example.net/srv/a.git",
	} {
		for _, static := range [][]indexer.RepoConfig{nil, listed(1)} {
			w := newWorld(t, static)
			source := w.create(w.start(), Request{ID: "id", Name: "Zeta", URL: address, Branch: "main"})
			served := w.start().Sources()
			if !slices.ContainsFunc(served, func(r indexer.RepoConfig) bool { return r.Name == source && r.URL == address }) {
				t.Errorf("%s: not served after a restart: %v", address, served)
			}
		}
	}
}

func TestConfigurationWinsOverAnAddedSource(t *testing.T) {
	taken := func(change func(*indexer.RepoConfig)) []indexer.RepoConfig {
		r := gitSource("static", "clients/other")
		r.WorkspaceID, r.WorkspaceName = "other", "Other"
		change(&r)
		return []indexer.RepoConfig{r}
	}
	for reason, static := range map[string][]indexer.RepoConfig{
		SuspendedSourceName: taken(func(r *indexer.RepoConfig) { r.Name = "ui-zeta" }),
		SuspendedID:         taken(func(r *indexer.RepoConfig) { r.WorkspaceID = "zeta" }),
		SuspendedName:       taken(func(r *indexer.RepoConfig) { r.WorkspaceName = "ZETA" }),
		SuspendedOverlap: taken(func(r *indexer.RepoConfig) {
			r.URL, r.Path, r.ClientRoot, r.RemoteID = groupURL+"zeta.git", "", "", ""
		}),
	} {
		w := newWorld(t, nil)
		w.create(w.start(), teamRequest("first", "First", "first"))
		w.create(w.start(), teamRequest("zeta", "Zeta", "zeta"))
		w.static = static
		s := w.start()
		var reasons []string
		for _, suspended := range s.Suspended() {
			reasons = append(reasons, suspended.Source+" "+suspended.Reason)
		}
		if !slices.Contains(reasons, "ui-zeta "+reason) {
			t.Errorf("%s: suspended %v", reason, reasons)
		}
		// Only a taken source name moves the index of the configured source.
		want := []string(nil)
		if reason == SuspendedSourceName {
			want = []string{"ui-zeta"}
		}
		if got := w.start().TakenNames(); !slices.Equal(got, want) {
			t.Errorf("%s: taken names %v", reason, got)
		}
		content, _ := w.store.LoadCatalog(t.Context())
		if !slices.ContainsFunc(content.Sources, func(src store.CatalogSource) bool { return src.Name == "ui-zeta" }) {
			t.Errorf("%s: the entry is gone", reason)
		}
		// Without the conflict it is served again.
		w.static = nil
		if got := layout(w.start().Sources()); !strings.Contains(got, "zeta=Zeta:ui-zeta") {
			t.Errorf("%s: not restored: %s", reason, got)
		}
	}
	// An entry whose stored address is no address of a repository.
	w := newWorld(t, nil)
	w.create(w.start(), teamRequest("zeta", "Zeta", "zeta"))
	err := w.store.UpdateCatalog(t.Context(), func(content store.Catalog, _ store.NameUsed) (store.Catalog, error) {
		broken := content.Sources[0]
		broken.Definition = json.RawMessage(`{"URL":"file:///srv/git","Branch":"main"}`)
		return store.Catalog{Sources: []store.CatalogSource{broken}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	s := w.start()
	if got := s.Suspended(); len(got) != 1 || got[0].Reason != SuspendedAddress || len(s.Sources()) != 0 {
		t.Errorf("unusable address: %v %v", got, s.Sources())
	}
}

// The first workspace of an empty installation is as much one of the web
// interface as any other.
func TestConfigurationWinsOverTheFirstAddedWorkspace(t *testing.T) {
	configured := func(id, name, source string) []indexer.RepoConfig {
		r := gitSource(source, "clients/other")
		r.WorkspaceID, r.WorkspaceName = id, name
		return []indexer.RepoConfig{r}
	}
	for name, c := range map[string]struct {
		static []indexer.RepoConfig
		reason string
	}{
		"id":          {configured(DefaultID, "Configured", "static"), SuspendedID},
		"name":        {configured("other", "FIRST", "static"), SuspendedName},
		"source name": {configured("other", "Other", "ui-default"), SuspendedSourceName},
		"both":        {configured(DefaultID, "First", "ui-default"), SuspendedSourceName},
	} {
		w := newWorld(t, nil)
		w.create(w.start(), teamRequest("first", "First", "first"))
		before, err := w.store.LoadCatalog(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		w.static = c.static
		for range 2 {
			s := w.start()
			if got := s.Suspended(); len(got) != 1 || got[0].Reason != c.reason || got[0].Workspace != "First" {
				t.Errorf("%s: suspended %v", name, got)
			}
			if got := s.Sources(); len(got) != 1 || got[0].Name != c.static[0].Name || got[0].WorkspaceName != c.static[0].WorkspaceName {
				t.Errorf("%s: served %s", name, layout(got))
			}
			content, err := w.store.LoadCatalog(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(content.Workspaces, func(ws store.CatalogWorkspace) bool { return ws.ID == DefaultID })
			if ws := content.Workspaces[i]; ws.Name != "First" || ws.Origin != store.CatalogUI || ws.Unnamed || ws.Retired {
				t.Errorf("%s: workspace became %+v", name, ws)
			}
			for _, src := range before.Sources {
				if !slices.ContainsFunc(content.Sources, func(now store.CatalogSource) bool {
					return now.Name == src.Name && now.Origin == store.CatalogUI && !now.Retired &&
						now.Workspace == src.Workspace && string(now.Definition) == string(src.Definition)
				}) {
					t.Errorf("%s: entry %s changed", name, src.Name)
				}
			}
		}
		w.static = nil
		if got, want := layout(w.start().Sources()), "default=First:ui-default"; got != want {
			t.Errorf("%s: restored %s, want %s", name, got, want)
		}
	}

	// Sources without a list join the built-in workspace: no conflict.
	w := newWorld(t, nil)
	w.create(w.start(), teamRequest("first", "First", "first"))
	w.static = implicitSources(gitSource("knowledge-base", "docs"))
	s := w.start()
	if got, want := layout(s.Sources()), "default=First:knowledge-base,ui-default"; got != want || len(s.Suspended()) != 0 {
		t.Errorf("without a list: %s %v", got, s.Suspended())
	}
}

// A suspended source keeps its directory: nothing added meanwhile may take it
// and be suspended in turn once it returns.
func TestSuspendedSourceKeepsItsDirectory(t *testing.T) {
	configured := func(id, name, source string) []indexer.RepoConfig {
		r := gitSource(source, "clients/other")
		r.WorkspaceID, r.WorkspaceName = id, name
		return []indexer.RepoConfig{r}
	}
	for reason, static := range map[string][]indexer.RepoConfig{
		SuspendedSourceName: configured("other", "Other", "ui-default"),
		SuspendedID:         configured(DefaultID, "Configured", "static"),
		SuspendedName:       configured("other", "FIRST", "static"),
	} {
		w := newWorld(t, nil)
		w.create(w.start(), teamRequest("first", "First", "first"))
		w.static = static
		s := w.start()
		if got := s.Suspended(); len(got) != 1 || got[0].Reason != reason {
			t.Fatalf("%s: suspended %v", reason, got)
		}
		_, err := s.Create(t.Context(), editor, teamRequest("second", "Second", "first"))
		refused(t, err, FieldFolder, CodeOverlap)
		w.create(s, teamRequest("third", "Third", "third"))
		w.static = nil
		restarted := w.start()
		if got := layout(restarted.Sources()); !strings.Contains(got, "default=First:ui-default") || len(restarted.Suspended()) != 0 {
			t.Errorf("%s: after the conflict: %s %v", reason, got, restarted.Suspended())
		}
	}
}

// A name which the configuration gave to default goes with the configuration.
func TestFormerConfiguredNameOfDefaultIsFree(t *testing.T) {
	for name, next := range map[string][]indexer.RepoConfig{
		"empty":   nil,
		"sources": implicitSources(gitSource("knowledge-base", "docs")),
	} {
		r := gitSource("static", "clients/other")
		r.WorkspaceID, r.WorkspaceName = DefaultID, "Legacy"
		w := newWorld(t, []indexer.RepoConfig{r})
		w.start()
		w.static = next
		s := w.start()
		content, err := w.store.LoadCatalog(t.Context())
		if err != nil || !content.Workspaces[0].Unnamed || content.Workspaces[0].Name != DefaultName {
			t.Fatalf("%s: default %+v %v", name, content.Workspaces, err)
		}
		if _, err := s.Create(t.Context(), editor, request("one", "Legacy", "stock")); err != nil {
			t.Errorf("%s: the former name is taken: %v", name, err)
		}
	}
}

func TestSharedRepositoryKeepsItsRestrictions(t *testing.T) {
	static := listed(1)
	static[0].Exclude = []string{"private"}
	static[0].Extensions = []string{".md"}
	w := newWorld(t, static)
	s := w.start()

	// Another way to the configured repository, not the configured address.
	mirror := Request{ID: "m", Name: "Mirror", URL: "ssh://git@git.example.org/docs/handbook.git", Branch: "main", Folder: "clients/alpha"}
	_, err := s.Create(t.Context(), editor, mirror)
	refused(t, err, FieldFolder, CodeOverlap)

	mirror.Folder = "clients/zeta"
	source := w.create(s, mirror)
	i := slices.IndexFunc(s.Sources(), func(r indexer.RepoConfig) bool { return r.Name == source })
	r := s.Sources()[i]
	if r.RemoteID != "handbook" || !slices.Contains(r.Exclude, "private") ||
		r.Path != "clients/zeta" || r.ClientRoot != "clients/zeta" {
		t.Errorf("added source: %+v", r)
	}
}

func TestCatalogHoldsNoSecret(t *testing.T) {
	raw, err := definition(indexer.RepoConfig{Name: "a", URL: "https://user:synthetic-token@git.example.org/a.git?key=synthetic-token",
		APIURL: "https://user:synthetic-token@catalog.example.org"})
	if err != nil || strings.Contains(string(raw), "synthetic-token") {
		t.Errorf("definition %s: %v", raw, err)
	}
	var back indexer.RepoConfig
	if err := json.Unmarshal(raw, &back); err != nil || back.URL != "https://git.example.org/a.git" {
		t.Errorf("address %q: %v", back.URL, err)
	}
}

func TestStatusAndSecondProcess(t *testing.T) {
	w := newWorld(t, nil)
	first, second := w.start(), w.start()
	var served []string
	second.Bind(func(repos []indexer.RepoConfig) int {
		served = nil
		for _, r := range repos {
			served = append(served, r.Name)
		}
		return 0
	})
	source := w.create(first, teamRequest("one", "Zeta", "zeta"))
	entry, ok, err := second.Status(t.Context(), source)
	if err != nil || !ok || entry.Polled || entry.Name != "Zeta" || entry.WorkspaceID != DefaultID {
		t.Fatalf("status before the first pass: %+v %v %v", entry, ok, err)
	}
	if !slices.Contains(served, source) {
		t.Errorf("the other process serves %v", served)
	}
	second.Observe(t.Context(), second.Sources()[0], indexer.FailureFolder)
	if entry, _, _ = first.Status(t.Context(), source); !entry.Polled || entry.PollCode != indexer.FailureFolder {
		t.Errorf("status after a failed pass: %+v", entry)
	}
	if _, ok, err := first.Status(t.Context(), "unknown"); ok || err != nil {
		t.Errorf("unknown source: %v %v", ok, err)
	}
}
