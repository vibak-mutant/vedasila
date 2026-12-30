package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/server"

	"github.com/vibak-mutant/vedasila/internal/config"
	"github.com/vibak-mutant/vedasila/internal/oidctest"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
	"github.com/vibak-mutant/vedasila/internal/store"
)

var (
	keySearchTools      = []string{"search_all", "search_archive", "search_documents", "search_headings", "search_research"}
	keyReadTools        = []string{"browse_documents", "get_document", "get_toc", "list_documents", "read_section", "regex_scan"}
	keyEditTools        = []string{"create_document", "delete_document", "insert_section", "patch_section", "update_document"}
	keyMaintenanceTools = []string{"clear_index", "index_documents"}
)

func sortedKeyTools(sets ...[]string) []string {
	return slices.Sorted(slices.Values(slices.Concat(sets...)))
}

// personalEditFixture serves the MCP routes over a synthetic repository. Its failures
// name tools and outcomes only, never a credential or an answer.
type personalEditFixture struct {
	*pushFixture
	provider *oidctest.Provider
	keyStore personalkey.Store
	owner    personalkey.Owner
	issued   int
}

const editSharedKey = "synthetic-shared-key"

func newPersonalEditFixture(t *testing.T) *personalEditFixture {
	t.Helper()
	provider := oidctest.NewKeycloak(t)
	return &personalEditFixture{
		pushFixture: newKeyFixture(t), provider: provider, keyStore: store.NewMemoryPersonalKeys(time.Now),
		owner: personalkey.Owner{Issuer: provider.Issuer, Subject: oidctest.Subject},
	}
}

// configure adds the identity provider and the shared key to cfg.
func (f *personalEditFixture) configure(cfg config.Config) config.Config {
	cfg.APIKey = editSharedKey
	cfg.OAuthEnabled, cfg.OAuthIssuer, cfg.OAuthAudience = true, f.provider.Issuer, f.provider.Audience
	cfg.OAuthJWKSURL = f.provider.Issuer + oidctest.JWKSPath
	cfg.PersonalKeys = true
	cfg.PersonalKeysDirectory = personalkey.KeycloakOptions{
		Issuer: f.provider.Issuer, GroupPath: oidctest.GroupPath, ClientID: f.provider.StatusID, ClientSecret: f.provider.StatusSecret,
	}
	return cfg
}

func (f *personalEditFixture) service(editors ...string) *personalkey.Service {
	f.t.Helper()
	keys, err := newPersonalKeyService(f.configure(config.Config{PersonalKeyEditors: editors}), f.keyStore)
	if err != nil {
		f.t.Fatal(err)
	}
	return keys
}

func (f *personalEditFixture) request(scopes ...personalkey.Scope) personalkey.Request {
	f.issued++
	id := "form-" + strconv.Itoa(f.issued)
	return personalkey.Request{Name: id, Days: 1, Scopes: scopes, RequestID: id}
}

func (f *personalEditFixture) issue(keys *personalkey.Service, scopes ...personalkey.Scope) (editCaller, string) {
	f.t.Helper()
	token, key, err := keys.Issue(f.t.Context(), f.owner, f.request(scopes...))
	if err != nil {
		f.t.Fatalf("issue %v: %v", scopes, err)
	}
	return editCaller{header: "X-Api-Key", value: token}, key.ID
}

// serve starts a server over the common keys and repository, as a restart with
// another configuration would. It is wired by the functions which main calls.
func (f *personalEditFixture) serve(cfg config.Config) string {
	f.t.Helper()
	cfg = f.configure(cfg)
	keys, err := newPersonalKeyService(cfg, f.keyStore)
	if err != nil {
		f.t.Fatal(err)
	}
	mux := http.NewServeMux()
	if _, err := mountMCP(f.t.Context(), f.t.Context(), mux, cfg, keys, newSearcher(f.t, f.st, ""), f.idx, f.rx, nil); err != nil {
		f.t.Fatal(err)
	}
	httpServer := httptest.NewServer(mux)
	f.t.Cleanup(httpServer.Close)
	return httpServer.URL + "/mcp"
}

// editCaller is a credential. Only a caller without a personal key has a session.
type editCaller struct{ header, value, session string }

type editAnswer struct {
	status  int
	session string
	Error   json.RawMessage
	Result  *struct {
		IsError bool
		Content []struct{ Text string }
		Tools   []struct{ Name string }
	}
}

func (a editAnswer) served() bool {
	return a.status == http.StatusOK && a.Error == nil && a.Result != nil && !a.Result.IsError
}

// refused reports an answer which denies one tool to an accepted credential.
func (a editAnswer) refused() bool {
	return a.status == http.StatusOK && (a.Error != nil || a.Result != nil && a.Result.IsError)
}

func (a editAnswer) text() string {
	if a.Result == nil || len(a.Result.Content) != 1 {
		return ""
	}
	return a.Result.Content[0].Text
}

func (f *personalEditFixture) send(url string, caller editCaller, method string, params map[string]any) editAnswer {
	f.t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		f.t.Fatal(err)
	}
	r, err := http.NewRequestWithContext(f.t.Context(), http.MethodPost, url, strings.NewReader(string(body)))
	if err != nil {
		f.t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(caller.header, caller.value)
	if caller.session != "" {
		r.Header.Set(server.HeaderKeySessionID, caller.session)
	}
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	out, err := io.ReadAll(res.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	answer := editAnswer{status: res.StatusCode, session: res.Header.Get(server.HeaderKeySessionID)}
	if res.StatusCode == http.StatusOK && json.Unmarshal(out, &answer) != nil {
		f.t.Fatalf("%s: the answer is not JSON", method)
	}
	return answer
}

func (f *personalEditFixture) call(url string, caller editCaller, tool string, args map[string]any) editAnswer {
	f.t.Helper()
	return f.send(url, caller, "tools/call", map[string]any{"name": tool, "arguments": args})
}

func (f *personalEditFixture) list(url string, caller editCaller) []string {
	f.t.Helper()
	answer := f.send(url, caller, "tools/list", map[string]any{})
	if !answer.served() {
		f.t.Fatalf("tools/list: status %d", answer.status)
	}
	names := []string{}
	for _, tool := range answer.Result.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

// connect opens the session which the shared key and access tokens need.
func (f *personalEditFixture) connect(url, header, value string) editCaller {
	f.t.Helper()
	caller := editCaller{header: header, value: value}
	answer := f.send(url, caller, "initialize", map[string]any{
		"protocolVersion": "2025-03-26", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "t", "version": "1"},
	})
	if !answer.served() || answer.session == "" {
		f.t.Fatalf("initialize: status %d, session %v", answer.status, answer.session != "")
	}
	caller.session = answer.session
	return caller
}

// Every scope opens its own tools and no others. The global switch decides for
// the shared key and access tokens, and only for them.
func TestMCPPersonalEditTools(t *testing.T) {
	for _, writes := range []bool{false, true} {
		t.Run(fmt.Sprintf("global writes %v", writes), func(t *testing.T) {
			f := newPersonalEditFixture(t)
			url := f.serve(config.Config{EnableWrites: writes, EnableMaintenance: true, PersonalKeyEditors: []string{oidctest.Subject}})
			keys := f.service(oidctest.Subject)
			calls := keyToolCalls()
			all := sortedKeyTools(keySearchTools, keyReadTools, keyEditTools, keyMaintenanceTools)
			head := f.head()
			chunks, err := f.st.Len(t.Context())
			if err != nil || chunks == 0 {
				t.Fatalf("%d chunks: %v", chunks, err)
			}

			for _, tc := range []struct {
				scopes []personalkey.Scope
				want   []string
			}{
				{[]personalkey.Scope{personalkey.ScopeEdit}, keyEditTools},
				{[]personalkey.Scope{personalkey.ScopeSearch, personalkey.ScopeEdit}, sortedKeyTools(keySearchTools, keyEditTools)},
				{[]personalkey.Scope{personalkey.ScopeRead, personalkey.ScopeEdit}, sortedKeyTools(keyReadTools, keyEditTools)},
				{personalkey.Scopes(), sortedKeyTools(keySearchTools, keyReadTools, keyEditTools)},
				{personalkey.DefaultScopes(), sortedKeyTools(keySearchTools, keyReadTools)},
				{[]personalkey.Scope{personalkey.ScopeSearch}, keySearchTools},
				{[]personalkey.Scope{personalkey.ScopeRead}, keyReadTools},
			} {
				caller, _ := f.issue(keys, tc.scopes...)
				if got := f.list(url, caller); !slices.Equal(got, tc.want) {
					t.Errorf("%v lists %v, want %v", tc.scopes, got, tc.want)
				}
				for _, tool := range all {
					if !slices.Contains(tc.want, tool) && !f.call(url, caller, tool, calls[tool].args).refused() {
						t.Errorf("%v: %s is not refused", tc.scopes, tool)
					}
				}
			}

			want := sortedKeyTools(keySearchTools, keyReadTools, keyMaintenanceTools)
			if writes {
				want = all
			}
			for name, caller := range map[string]editCaller{
				"shared key":   f.connect(url, "X-Api-Key", editSharedKey),
				"access token": f.connect(url, "Authorization", "Bearer "+f.provider.AccessToken("")),
			} {
				if got := f.list(url, caller); !slices.Equal(got, want) {
					t.Errorf("%s lists %v, want %v", name, got, want)
				}
				if writes {
					continue
				}
				for _, tool := range keyEditTools {
					if !f.call(url, caller, tool, calls[tool].args).refused() {
						t.Errorf("%s: %s is not refused", name, tool)
					}
				}
			}
			if now, err := f.st.Len(t.Context()); err != nil || now != chunks || f.head() != head || f.pushes() != 0 {
				t.Errorf("refused calls left %d chunks of %d and made %d pushes: %v", now, chunks, f.pushes(), err)
			}
		})
	}
}

// The switch and the list each open real writes for their own callers only.
func TestMCPPersonalEditIndependence(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg             config.Config
		personal, other bool
	}{
		"list alone":   {config.Config{PersonalKeyEditors: []string{oidctest.Subject}}, true, false},
		"switch alone": {config.Config{EnableWrites: true}, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPersonalEditFixture(t)
			url := f.serve(tc.cfg)
			key, _ := f.issue(f.service(oidctest.Subject), personalkey.ScopeEdit)
			for i, step := range []struct {
				who    string
				caller editCaller
				want   bool
			}{
				{"personal key", key, tc.personal},
				{"shared key", f.connect(url, "X-Api-Key", editSharedKey), tc.other},
				{"access token", f.connect(url, "Authorization", "Bearer "+f.provider.AccessToken("")), tc.other},
			} {
				file, pushes := fmt.Sprintf("fresh-%d.md", i), f.pushes()
				answer := f.call(url, step.caller, "create_document", map[string]any{
					"repo": "docs", "path": file, "content": freshDoc, "commit_message": "Synthetic change",
				})
				got, present := f.remoteFile("docs/" + file)
				if answer.served() != step.want || present != step.want || step.want && got != freshDoc {
					t.Errorf("%s: served %v, written %v, want %v", step.who, answer.served(), present, step.want)
				}
				if pushed := f.pushes() != pushes; pushed != step.want {
					t.Errorf("%s: pushed %v, want %v", step.who, pushed, step.want)
				}
			}
		})
	}
}

// The five tools change exactly the named file, one commit each, while the
// global switch is off.
func TestMCPPersonalEditWrites(t *testing.T) {
	const (
		file     = "docs/fresh.md"
		created  = "# Fresh\n\nFirst body.\n"
		updated  = "# Fresh\n\nSecond body.\n"
		patched  = "# Fresh\n\nSecond body.\n\nThird line.\n"
		inserted = patched + "\n# Next\n\nInserted.\n"
	)
	for name, scopes := range map[string][]personalkey.Scope{
		"edit alone": {personalkey.ScopeEdit},
		"every one":  personalkey.Scopes(),
	} {
		t.Run(name, func(t *testing.T) {
			f := newPersonalEditFixture(t)
			url := f.serve(config.Config{PersonalKeyEditors: []string{oidctest.Subject}})
			caller, id := f.issue(f.service(oidctest.Subject), scopes...)

			for _, step := range []struct {
				tool, status string
				args         map[string]any
				change, want string // an empty want means that the file is gone
			}{
				{"create_document", "created", map[string]any{"path": "fresh.md", "content": created}, "A", created},
				{"update_document", "updated", map[string]any{"path": "fresh.md", "content": updated, "expected_revision": blob(created)}, "M", updated},
				{"patch_section", "patched", map[string]any{"filename": "fresh.md", "heading_path": "# Fresh", "op": patchAppend, "content": "Third line."}, "M", patched},
				{"insert_section", "inserted", map[string]any{"filename": "fresh.md", "heading_path": "# Fresh", "position": "after", "content": "# Next\n\nInserted."}, "M", inserted},
				{"delete_document", "deleted", map[string]any{"path": "fresh.md", "expected_revision": blob(inserted)}, "D", ""},
			} {
				before := f.head()
				step.args["repo"], step.args["commit_message"] = "docs", "Synthetic "+step.status
				answer := f.call(url, caller, step.tool, step.args)
				var out map[string]string
				if !answer.served() || json.Unmarshal([]byte(answer.text()), &out) != nil || out["status"] != step.status {
					t.Fatalf("%s is not served: status %d", step.tool, answer.status)
				}
				after := f.head()
				if out["commit"] != after || f.run(f.remote, "rev-parse", after+"^") != before {
					t.Fatalf("%s: the branch did not advance by the reported commit", step.tool)
				}
				if got := f.run(f.remote, "diff", "--no-renames", "--name-status", before, after); got != step.change+"\t"+file {
					t.Fatalf("%s changed %q", step.tool, got)
				}
				if step.want != "" {
					f.requireFile(file, step.want)
				}
				facts := f.run(f.remote, "log", "-1", "--format=%s|%(trailers:key=mcp-actor,valueonly,separator=)", after)
				if facts != "Synthetic "+step.status+"|personal-key:"+id {
					t.Errorf("%s: the commit does not name its subject and key", step.tool)
				}
			}
			if f.pushes() != len(keyEditTools) {
				t.Errorf("%d pushes, want %d", f.pushes(), len(keyEditTools))
			}
		})
	}
}

// A key with this scope is held to the revision which its holder read. The same
// call with the current revision succeeds, so nothing else refuses the others.
func TestMCPPersonalEditStaleRevision(t *testing.T) {
	const (
		foreign = "# Guide\n\nForeign text.\n"
		agreed  = "# Guide\n\nAgreed.\n"
	)
	f := newPersonalEditFixture(t)
	url := f.serve(config.Config{PersonalKeyEditors: []string{oidctest.Subject}})
	caller, _ := f.issue(f.service(oidctest.Subject), personalkey.ScopeEdit)
	f.foreignCommit(guide, foreign)
	for _, step := range []struct {
		tool, op      string
		args          map[string]any
		before, after string // an empty after means that the file is gone
	}{
		{"update_document", "update", map[string]any{"content": agreed}, foreign, agreed},
		{"delete_document", "delete", map[string]any{}, agreed, ""},
	} {
		args := step.args
		args["repo"], args["path"], args["commit_message"] = "docs", "guide.md", "Synthetic change"
		head, pushes := f.head(), f.pushes()
		for _, tc := range []struct {
			name      string
			revision  any // nil leaves the argument out
			conflicts float64
		}{
			{"missing", nil, 0},
			{"empty", "", 0},
			{"stale", blob(guideFirst), 1},
		} {
			if tc.revision != nil {
				args["expected_revision"] = tc.revision
			}
			conflicts := writeCount(t, step.op, "conflict")
			answer := f.call(url, caller, step.tool, args)
			// A protocol error would mean that the key does not open the tool.
			if !answer.refused() || answer.Error != nil {
				t.Errorf("%s with a %s revision is not refused by the tool: status %d", step.tool, tc.name, answer.status)
			}
			if got := writeCount(t, step.op, "conflict") - conflicts; got != tc.conflicts {
				t.Errorf("%s with a %s revision counts %v conflicts, want %v", step.tool, tc.name, got, tc.conflicts)
			}
			// The holder needs the current revision to reapply the change.
			if tc.conflicts != 0 && !strings.Contains(answer.text(), blob(step.before)) {
				t.Errorf("%s with a %s revision does not name the current one", step.tool, tc.name)
			}
			if f.head() != head || f.pushes() != pushes {
				t.Fatalf("%s with a %s revision reached the remote", step.tool, tc.name)
			}
		}

		args["expected_revision"] = blob(step.before)
		if answer := f.call(url, caller, step.tool, args); !answer.served() {
			t.Fatalf("%s: the current revision is refused: status %d", step.tool, answer.status)
		}
		if got, present := f.remoteFile(guide); got != step.after || present != (step.after != "") {
			t.Fatalf("%s left %q (present %v)", step.tool, got, present)
		}
	}
}

// Only the listed subjects get the scope, and nobody is listed by default.
func TestPersonalEditIssue(t *testing.T) {
	f := newPersonalEditFixture(t)
	for name, tc := range map[string]struct {
		editors []string
		want    bool
	}{
		"nobody":        {nil, false},
		"somebody else": {[]string{"reader-2"}, false},
		"other case":    {[]string{strings.ToUpper(oidctest.Subject)}, false},
		"longer":        {[]string{oidctest.Subject + "0"}, false},
		"the owner":     {[]string{"reader-2", oidctest.Subject}, true},
	} {
		keys := f.service(tc.editors...)
		if got := keys.CanEdit(f.owner); got != tc.want {
			t.Errorf("%s: may edit %v, want %v", name, got, tc.want)
		}
		if keys.CanEdit(personalkey.Owner{Issuer: "https://other.example.org", Subject: oidctest.Subject}) {
			t.Errorf("%s: the subject of another issuer may edit", name)
		}
		for _, scopes := range [][]personalkey.Scope{{personalkey.ScopeEdit}, personalkey.Scopes()} {
			token, _, err := keys.Issue(t.Context(), f.owner, f.request(scopes...))
			if (err == nil) != tc.want || (token != "") != tc.want {
				t.Errorf("%s: issue %v: %v", name, scopes, err)
			}
		}
		if _, _, err := keys.Issue(t.Context(), f.owner, f.request(personalkey.DefaultScopes()...)); err != nil {
			t.Errorf("%s: issue without edit: %v", name, err)
		}
	}
	for name, account := range map[string]*oidctest.Account{
		"outside the group": {Groups: []string{"/staff"}},
		"disabled":          {Disabled: true, Groups: []string{oidctest.GroupPath}},
		"deleted":           nil,
	} {
		// A service remembers a refusal for a few seconds, so each state gets its
		// own. That one accepts a member first: only the new state can refuse.
		keys := f.service(oidctest.Subject)
		f.provider.SetAccount(oidctest.Subject, &oidctest.Account{Groups: []string{oidctest.GroupPath}})
		if _, _, err := keys.Issue(t.Context(), f.owner, f.request(personalkey.ScopeEdit)); err != nil {
			t.Fatalf("%s: issue to a member before: %v", name, err)
		}
		f.provider.SetAccount(oidctest.Subject, account)
		token, _, err := keys.Issue(t.Context(), f.owner, f.request(personalkey.ScopeEdit))
		if !errors.Is(err, personalkey.ErrDenied) || token != "" {
			t.Errorf("%s: error %v, issued %v, want %v", name, err, token != "", personalkey.ErrDenied)
		}
	}
}

// Naming an editor adds nothing to earlier keys. Removing one refuses every key
// with the scope as a whole, and keys without it go on.
func TestMCPPersonalEditWithdrawn(t *testing.T) {
	f := newPersonalEditFixture(t)
	plain, _ := f.issue(f.service(), personalkey.DefaultScopes()...) // before there were editors
	listed := config.Config{PersonalKeyEditors: []string{oidctest.Subject}}
	allowed := f.serve(listed)
	editor := f.service(oidctest.Subject)
	editOnly, _ := f.issue(editor, personalkey.ScopeEdit)
	mixed, _ := f.issue(editor, personalkey.Scopes()...)
	withEdit := map[string]editCaller{"edit": editOnly, "every scope": mixed}
	plainTools := sortedKeyTools(keySearchTools, keyReadTools)
	status := func(url string, caller editCaller) int {
		t.Helper()
		return f.send(url, caller, "tools/list", map[string]any{}).status
	}

	if got := f.list(allowed, plain); !slices.Equal(got, plainTools) {
		t.Errorf("an earlier key lists %v", got)
	}
	head, calls := f.head(), keyToolCalls()
	for _, tool := range keyEditTools {
		if !f.call(allowed, plain, tool, calls[tool].args).refused() {
			t.Errorf("an earlier key opens %s", tool)
		}
	}
	for name, caller := range withEdit {
		if got := status(allowed, caller); got != http.StatusOK {
			t.Fatalf("%s: status %d for an editor", name, got)
		}
	}

	for name, editors := range map[string][]string{"nobody": nil, "somebody else": {"reader-2"}} {
		// The global switch does not bring the right back.
		url := f.serve(config.Config{EnableWrites: true, PersonalKeyEditors: editors})
		for key, caller := range withEdit {
			if got := status(url, caller); got != http.StatusUnauthorized {
				t.Errorf("%s may edit: a key with %s gets %d", name, key, got)
			}
			if got := f.call(url, caller, "create_document", calls["create_document"].args).status; got != http.StatusUnauthorized {
				t.Errorf("%s may edit: a write with %s gets %d", name, key, got)
			}
		}
		if got := f.list(url, plain); !slices.Equal(got, plainTools) {
			t.Errorf("%s may edit: a key without the scope lists %v", name, got)
		}
	}

	// The list does not replace the present state of the account. A server which
	// has just accepted a key refuses it at once. It remembers a refusal for a few
	// seconds, so the return is checked by another server over the same keys.
	for _, tc := range []struct {
		name    string
		account *oidctest.Account
		want    int
	}{
		{"outside the group", &oidctest.Account{Groups: []string{"/staff"}}, http.StatusUnauthorized},
		{"back in the group", &oidctest.Account{Groups: []string{oidctest.GroupPath}}, http.StatusOK},
		{"disabled", &oidctest.Account{Disabled: true, Groups: []string{oidctest.GroupPath}}, http.StatusUnauthorized},
	} {
		f.provider.SetAccount(oidctest.Subject, tc.account)
		if tc.want == http.StatusOK {
			allowed = f.serve(listed)
		}
		for key, caller := range withEdit {
			if got := status(allowed, caller); got != tc.want {
				t.Errorf("%s: a key with %s gets %d, want %d", tc.name, key, got, tc.want)
			}
		}
	}
	if f.head() != head || f.pushes() != 0 {
		t.Errorf("refused keys made %d pushes", f.pushes())
	}
}
