package config

import (
	"strings"
	"testing"
)

func loadWorkspaces(t *testing.T, repos, workspaces string) (Config, error) {
	t.Helper()
	isolateLoadEnv(t)
	t.Setenv("MCP_API_KEY", "fixture")
	t.Setenv("REPOS_CONFIG", repos)
	t.Setenv("WORKSPACES_CONFIG", workspaces)
	return Load()
}

const hybridRepos = `[
	{"name":"delta-ops","url":"https://git.example.org/operations.git","branch":"main","path":"handbook"},
	{"name":"gamma-kb","url":"ssh://git@git.example.org/clients","branch":"main","path":"clients/gamma/docs","client_root":"clients/gamma/"},
	{"name":"alpha-kb","url":"https://git.example.org/alpha.git","branch":"main","path":"docs"},
	{"name":"beta-kb","url":"https://git.example.org/clients.git","branch":"main","path":"clients/beta/docs","client_root":"clients/beta","remote_id":"clients"},
	{"name":"delta-infra","url":"https://git.example.org/infrastructure.git","branch":"main","path":"docs"},
	{"name":"delta-model","source_type":"atlas_api","api_url":"https://atlas.example.org"}
]`

const hybridWorkspaces = `[
	{"id":"alpha","name":"Альфа","sources":["alpha-kb"]},
	{"id":"beta","name":"Beta","sources":["beta-kb"]},
	{"id":"gamma","name":"Gamma","sources":["gamma-kb"]},
	{"id":"delta","name":"Delta","sources":["delta-infra","delta-ops","delta-model"]}
]`

func TestWorkspacesAssignEverySource(t *testing.T) {
	cfg, err := loadWorkspaces(t, hybridRepos, hybridWorkspaces)
	if err != nil {
		t.Fatal(err)
	}
	type place struct {
		repo, id, name string
		order, source  int
	}
	for i, want := range []place{
		{"delta-ops", "delta", "Delta", 3, 1}, {"gamma-kb", "gamma", "Gamma", 2, 0}, {"alpha-kb", "alpha", "Альфа", 0, 0},
		{"beta-kb", "beta", "Beta", 1, 0}, {"delta-infra", "delta", "Delta", 3, 0}, {"delta-model", "delta", "Delta", 3, 2},
	} {
		r := cfg.Repos[i]
		if got := (place{r.Name, r.WorkspaceID, r.WorkspaceName, r.WorkspaceOrder, r.SourceOrder}); got != want {
			t.Errorf("source %d: %+v, want %+v", i, got, want)
		}
	}
	// Two addresses of one repository get its one stable ID.
	if gamma := cfg.Repos[1]; gamma.RemoteID != "clients" || gamma.ClientRoot != "clients/gamma" {
		t.Errorf("shared repository: %q %q", gamma.RemoteID, gamma.ClientRoot)
	}
}

func TestWithoutAListEverySourceIsInTheDefaultWorkspace(t *testing.T) {
	// Overlapping sources were always allowed and still are.
	for _, list := range []string{" ", "[]", "null"} {
		cfg, err := loadWorkspaces(t, `[{"name":"a","url":"https://git.example.org/a.git","branch":"main"},
			{"name":"b","url":"https://git.example.org/a.git","branch":"main","path":"docs"}]`, list)
		if err != nil {
			t.Fatal(err)
		}
		for i, r := range cfg.Repos {
			if r.WorkspaceID != "default" || r.WorkspaceName != "Default" || !r.WorkspaceUnnamed ||
				r.SourceOrder != i || r.Isolated() || r.ClientRoot != "" || r.RemoteID != "" {
				t.Errorf("%q: %+v", list, r)
			}
		}
	}
}

func TestAnInstallationCanStartWithoutRepositories(t *testing.T) {
	for _, repos := range []string{"", "[]"} {
		if cfg, err := loadWorkspaces(t, repos, ""); err != nil || len(cfg.Repos) != 0 {
			t.Errorf("%q: %v", repos, err)
		}
	}
}

func TestWorkspacesRejected(t *testing.T) {
	const one = `[{"name":"a","url":"https://git.example.org/a.git","branch":"main"}]`
	shared := func(first, second string) string {
		return `[{"name":"a","url":"https://git.example.org/shared.git","branch":"main"` + first + `},
			{"name":"b","url":"ssh://git@git.example.org:2222/Shared.git","branch":"main"` + second + `}]`
	}
	const two = `[{"id":"a","name":"A","sources":["a"]},{"id":"b","name":"B","sources":["b"]}]`
	for name, tc := range map[string]struct{ repos, workspaces, want string }{
		"not a list":                  {one, `{"id":"a"}`, "not a valid list"},
		"unknown field":               {one, `[{"id":"a","name":"A","source":["a"]}]`, "unknown field"},
		"trailing data":               {one, `[{"id":"a","name":"A","sources":["a"]}] []`, "data after"},
		"no id":                       {one, `[{"name":"A","sources":["a"]}]`, "id"},
		"reserved source name":        {`[{"name":"\u001fconfigured:a","url":"https://git.example.org/a.git","branch":"main"}]`, "", "reserved prefix"},
		"unsafe id":                   {one, `[{"id":"a/b","name":"A","sources":["a"]}]`, "id"},
		"upper case id":               {one, `[{"id":"A","name":"A","sources":["a"]}]`, "id"},
		"no name":                     {one, `[{"id":"a","sources":["a"]}]`, "name must"},
		"name with line break":        {one, `[{"id":"a","name":"A\nB","sources":["a"]}]`, "name must"},
		"no sources":                  {one, `[{"id":"a","name":"A","sources":["a"]},{"id":"b","name":"B","sources":[]}]`, `"b" has no sources`},
		"unknown source":              {one, `[{"id":"a","name":"A","sources":["a","c"]}]`, `"c" is not in REPOS_CONFIG`},
		"duplicate id":                {shared("", ""), `[{"id":"a","name":"A","sources":["a"]},{"id":"a","name":"B","sources":["b"]}]`, "duplicate workspace id"},
		"duplicate name":              {shared("", ""), `[{"id":"a","name":"Same","sources":["a"]},{"id":"b","name":"same","sources":["b"]}]`, "is taken"},
		"source used twice":           {one, `[{"id":"a","name":"A","sources":["a"]},{"id":"b","name":"B","sources":["a"]}]`, "already belongs"},
		"repeated source":             {one, `[{"id":"a","name":"A","sources":["a","a"]}]`, "already belongs"},
		"source without owner":        {shared("", ""), `[{"id":"a","name":"A","sources":["a"]}]`, `"b" belongs to no workspace`},
		"whole repository for both":   {shared("", ""), two, "overlap"},
		"one inside the other":        {shared(`,"client_root":"clients","path":"clients/docs"`, `,"client_root":"clients/b","path":"clients/b/docs"`), two, "overlap"},
		"other branch":                {shared("", `,"branch":"b"`), two, "overlap"},
		"path outside client":         {shared(`,"client_root":"clients/a","path":"clients/ab/docs"`, ""), two, "inside client_root"},
		"no path":                     {shared(`,"client_root":"clients/a"`, ""), two, "inside client_root"},
		"client above the repository": {shared(`,"client_root":"../a","path":"docs"`, ""), two, "client_root must"},
		"client in .git":              {shared(`,"client_root":"a/.GIT","path":"a/.GIT/x"`, ""), two, "client_root must"},
		"invalid remote ID":           {shared(`,"remote_id":"a b"`, ""), two, "remote_id"},
		"client root of Atlas":        {`[{"name":"a","source_type":"atlas_api","api_url":"https://atlas.example.org","client_root":"x"}]`, "", "client_root requires"},
		"remote ID of Atlas":          {`[{"name":"a","source_type":"atlas_api","api_url":"https://atlas.example.org","remote_id":"x"}]`, "", "remote_id requires"},
		"two IDs for one address": {`[{"name":"a","url":"https://git.example.org/a.git","branch":"main","remote_id":"x"},
			{"name":"b","url":"ssh://git@GIT.example.org/a/","branch":"main","remote_id":"y"}]`, "", "different remote_id"},
		"one ID for two addresses": {`[{"name":"a","url":"https://git.example.org/a.git","branch":"main","remote_id":"x"},
			{"name":"b","url":"https://mirror.example.org/z.git","branch":"main","remote_id":"x"}]`, two, "overlap"},
	} {
		if _, err := loadWorkspaces(t, tc.repos, tc.workspaces); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
	for name, repos := range map[string]string{
		// Whole segments decide, not the beginning of the text.
		"neighbors":        shared(`,"client_root":"clients/a","path":"clients/a"`, `,"client_root":"clients/a-2","path":"clients/a-2/docs"`),
		"distinct servers": shared(`,"remote_id":"one"`, `,"remote_id":"two"`),
	} {
		if _, err := loadWorkspaces(t, repos, two); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Sources of one client may share a directory.
	if _, err := loadWorkspaces(t, shared("", ""), `[{"id":"a","name":"A","sources":["b","a"]}]`); err != nil {
		t.Errorf("one workspace: %v", err)
	}
}
