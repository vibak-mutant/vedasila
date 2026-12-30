package personalkey_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vibak-mutant/vedasila/internal/oidctest"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
	"github.com/vibak-mutant/vedasila/internal/store"
)

func options(p *oidctest.Provider) personalkey.KeycloakOptions {
	return personalkey.KeycloakOptions{Issuer: p.Issuer, GroupPath: oidctest.GroupPath, ClientID: p.StatusID, ClientSecret: p.StatusSecret}
}

// directory is a new process: it remembers nothing.
func directory(t *testing.T, p *oidctest.Provider) *personalkey.Keycloak {
	t.Helper()
	k, err := personalkey.NewKeycloak(options(p))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

const usersPath = "/admin/realms/docs/users/" + oidctest.Subject

func TestKeycloakOptions(t *testing.T) {
	good := personalkey.KeycloakOptions{Issuer: "https://id.example.org/auth/realms/docs", GroupPath: "/staff/kb-readers", ClientID: "status", ClientSecret: "synthetic-secret"}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*personalkey.KeycloakOptions){
		"no issuer":      func(o *personalkey.KeycloakOptions) { o.Issuer = "" },
		"plain HTTP":     func(o *personalkey.KeycloakOptions) { o.Issuer = "http://id.example.org/realms/docs" },
		"no realm":       func(o *personalkey.KeycloakOptions) { o.Issuer = "https://id.example.org" },
		"empty realm":    func(o *personalkey.KeycloakOptions) { o.Issuer = "https://id.example.org/realms/" },
		"master":         func(o *personalkey.KeycloakOptions) { o.Issuer = "https://id.example.org/realms/master" },
		"trailing slash": func(o *personalkey.KeycloakOptions) { o.Issuer += "/" },
		"dots":           func(o *personalkey.KeycloakOptions) { o.Issuer = "https://id.example.org/realms/.." },
		"query":          func(o *personalkey.KeycloakOptions) { o.Issuer += "?a=b" },
		"credentials":    func(o *personalkey.KeycloakOptions) { o.Issuer = "https://a:b@id.example.org/realms/docs" },
		"no group":       func(o *personalkey.KeycloakOptions) { o.GroupPath = "" },
		"group name":     func(o *personalkey.KeycloakOptions) { o.GroupPath = "kb-readers" },
		"root group":     func(o *personalkey.KeycloakOptions) { o.GroupPath = "/" },
		"open group":     func(o *personalkey.KeycloakOptions) { o.GroupPath = "/staff/" },
		"padded group":   func(o *personalkey.KeycloakOptions) { o.GroupPath = "/staff " },
		"no client":      func(o *personalkey.KeycloakOptions) { o.ClientID = "" },
		"no secret":      func(o *personalkey.KeycloakOptions) { o.ClientSecret = "" },
		"empty scope":    func(o *personalkey.KeycloakOptions) { o.Scopes = []string{""} },
		"two in one":     func(o *personalkey.KeycloakOptions) { o.Scopes = []string{"a b"} },
	} {
		o := good
		change(&o)
		if err := o.Validate(); err == nil || strings.Contains(err.Error(), "synthetic-secret") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestKeycloakAccounts(t *testing.T) {
	p := oidctest.NewKeycloak(t)
	many := make([]string, 150)
	for i := range many {
		many[i] = "/other/" + strconv.Itoa(i)
	}
	member := []string{oidctest.GroupPath}
	for name, tc := range map[string]struct {
		account *oidctest.Account
		want    error
	}{
		"member":             {&oidctest.Account{Groups: member}, nil},
		"on the second page": {&oidctest.Account{Groups: append(many, member...)}, nil},
		"deleted":            {nil, personalkey.ErrDenied},
		"disabled":           {&oidctest.Account{Groups: member, Disabled: true}, personalkey.ErrDenied},
		"no group":           {&oidctest.Account{}, personalkey.ErrDenied},
		"other groups": {&oidctest.Account{Groups: []string{"/kb-readers", "/staff", "/staff/KB-readers", oidctest.GroupPath + "/sub", "/x" + oidctest.GroupPath}},
			personalkey.ErrDenied},
		"service account":         {&oidctest.Account{Groups: member, ServiceClient: "robot"}, personalkey.ErrDenied},
		"service account by name": {&oidctest.Account{Groups: member, Username: "service-account-robot"}, personalkey.ErrDenied},
	} {
		p.SetAccount(oidctest.Subject, tc.account)
		if err := directory(t, p).Check(t.Context(), oidctest.Subject); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	before := p.Calls(usersPath)
	if err := directory(t, p).Check(t.Context(), "../users"); !errors.Is(err, personalkey.ErrDenied) {
		t.Errorf("a path: %v", err)
	}
	if p.Calls(usersPath) != before {
		t.Error("asked about a path")
	}
}

// Only the token of the service is kept. An answer which allows is never reused.
func TestKeycloakKeepsNoPermission(t *testing.T) {
	p := oidctest.NewKeycloak(t)
	k := directory(t, p)
	for range 3 {
		if err := k.Check(t.Context(), oidctest.Subject); err != nil {
			t.Fatal(err)
		}
	}
	tokens := "/realms/docs/protocol/openid-connect/token"
	if p.Calls(usersPath) != 3 || p.Calls(tokens) != 1 {
		t.Errorf("%d lookups, %d tokens", p.Calls(usersPath), p.Calls(tokens))
	}
	p.DropServiceToken()
	if err := k.Check(t.Context(), oidctest.Subject); err != nil || p.Calls(tokens) != 2 {
		t.Errorf("an ended token: %v, %d tokens", err, p.Calls(tokens))
	}
	p.SetAccount(oidctest.Subject, &oidctest.Account{Groups: []string{oidctest.GroupPath}, Disabled: true})
	if err := k.Check(t.Context(), oidctest.Subject); !errors.Is(err, personalkey.ErrDenied) {
		t.Errorf("disabled: %v", err)
	}
	// The refusal is remembered for a moment and spares the directory.
	asked := p.Calls(usersPath)
	if err := k.Check(t.Context(), oidctest.Subject); !errors.Is(err, personalkey.ErrDenied) || p.Calls(usersPath) != asked {
		t.Errorf("refused again: %v, %d lookups", err, p.Calls(usersPath)-asked)
	}
}

func TestKeycloakFailuresRefuse(t *testing.T) {
	for name, intercept := range map[string]func(http.ResponseWriter, *http.Request) bool{
		"error": func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(http.StatusBadGateway); return true },
		"forbidden token": func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/token") {
				w.WriteHeader(http.StatusForbidden)
				return true
			}
			return false
		},
		"not JSON":   func(w http.ResponseWriter, _ *http.Request) bool { _, _ = w.Write([]byte("<html>")); return true },
		"empty JSON": func(w http.ResponseWriter, _ *http.Request) bool { _, _ = w.Write([]byte("{}")); return true },
		"redirect": func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == usersPath {
				http.Redirect(w, r, "/elsewhere", http.StatusFound)
				return true
			}
			if r.URL.Path == "/elsewhere" {
				t.Error("followed a redirect")
			}
			return false
		},
		"groups fail": func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/groups") {
				w.WriteHeader(http.StatusInternalServerError)
				return true
			}
			return false
		},
	} {
		p := oidctest.NewKeycloak(t)
		p.Intercept = intercept
		k := directory(t, p)
		if err := k.Check(t.Context(), oidctest.Subject); !errors.Is(err, personalkey.ErrUnavailable) {
			t.Errorf("%s: %v", name, err)
		}
		asked := p.Calls(usersPath)
		if err := k.Check(t.Context(), oidctest.Subject); !errors.Is(err, personalkey.ErrUnavailable) || p.Calls(usersPath) != asked {
			t.Errorf("%s: asked again at once: %v", name, err)
		}
	}
	// A wrong secret of the service is a failure of the check, not of the reader.
	p := oidctest.NewKeycloak(t)
	o := options(p)
	o.ClientSecret = "wrong"
	k, err := personalkey.NewKeycloak(o)
	if err != nil {
		t.Fatal(err)
	}
	if err := k.Check(t.Context(), oidctest.Subject); !errors.Is(err, personalkey.ErrUnavailable) {
		t.Errorf("wrong secret: %v", err)
	}
}

// The Admin API of Keycloak 26.8 answers 401 to a token without this scope.
func TestKeycloakScope(t *testing.T) {
	p := oidctest.NewKeycloak(t)
	p.StatusScope = "kc-admin-api"
	if err := directory(t, p).Check(t.Context(), oidctest.Subject); !errors.Is(err, personalkey.ErrUnavailable) {
		t.Errorf("without the scope: %v", err)
	}
	o := options(p)
	o.Scopes = []string{"kc-admin-api"}
	k, err := personalkey.NewKeycloak(o)
	if err != nil {
		t.Fatal(err)
	}
	if err := k.Check(t.Context(), oidctest.Subject); err != nil {
		t.Errorf("with the scope: %v", err)
	}
}

// A service which may view the members of the group only gets 403 for others.
// That refuses the owner and leaves the directory open for everybody else.
func TestKeycloakForbiddenAccountIsDenied(t *testing.T) {
	p := oidctest.NewKeycloak(t)
	p.MembersOnly = true
	p.SetAccount("reader-2", &oidctest.Account{Groups: []string{"/other"}})
	k := directory(t, p)
	if err := k.Check(t.Context(), "reader-2"); !errors.Is(err, personalkey.ErrDenied) {
		t.Errorf("not a member: %v", err)
	}
	if err := k.Check(t.Context(), oidctest.Subject); err != nil {
		t.Errorf("a member right after: %v", err)
	}
	p.SetAccount(oidctest.Subject, &oidctest.Account{})
	if err := k.Check(t.Context(), oidctest.Subject); !errors.Is(err, personalkey.ErrDenied) {
		t.Errorf("removed from the group: %v", err)
	}

	// The reader leaves the group between the two requests.
	p = oidctest.NewKeycloak(t)
	p.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == usersPath+"/groups" {
			w.WriteHeader(http.StatusForbidden)
			return true
		}
		return false
	}
	if err := directory(t, p).Check(t.Context(), oidctest.Subject); !errors.Is(err, personalkey.ErrDenied) {
		t.Errorf("forbidden groups: %v", err)
	}
}

func TestKeycloakIsAskedInParallelWithinBounds(t *testing.T) {
	p := oidctest.NewKeycloak(t)
	var running, most atomic.Int64
	p.Intercept = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == usersPath {
			now := running.Add(1)
			for seen := most.Load(); now > seen && !most.CompareAndSwap(seen, now); seen = most.Load() {
			}
			time.Sleep(20 * time.Millisecond)
			running.Add(-1)
		}
		return false
	}
	k := directory(t, p)
	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() {
			if err := k.Check(t.Context(), oidctest.Subject); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if most.Load() > 8 || most.Load() < 2 {
		t.Errorf("%d lookups at once", most.Load())
	}
	// Who leaves does not stop the others from asking.
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if err := k.Check(gone, oidctest.Subject); !errors.Is(err, personalkey.ErrUnavailable) {
		t.Errorf("cancelled: %v", err)
	}
	if err := k.Check(t.Context(), oidctest.Subject); err != nil {
		t.Errorf("after a cancelled request: %v", err)
	}
}

func TestServiceLifecycle(t *testing.T) {
	var log bytes.Buffer
	former := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(former)

	p := oidctest.NewKeycloak(t)
	now := time.Now()
	keys := store.NewMemoryPersonalKeys(func() time.Time { return now })
	owner := personalkey.Owner{Issuer: p.Issuer, Subject: oidctest.Subject}
	service := func() *personalkey.Service { return personalkey.NewService(keys, directory(t, p), p.Issuer) }
	s := service()
	request := func(id string) personalkey.Request {
		return personalkey.Request{Name: "laptop", Days: 1, Scopes: personalkey.DefaultScopes(), RequestID: id}
	}
	token, key, err := s.Issue(t.Context(), owner, request("one"))
	if err != nil || !strings.HasPrefix(token, personalkey.Prefix+key.ID+"_") || key.Expires.Sub(key.Created) != 24*time.Hour {
		t.Fatalf("issue: %+v %v", key, err)
	}
	if _, _, err := s.Issue(t.Context(), owner, request("one")); !errors.Is(err, personalkey.ErrRepeated) {
		t.Errorf("the same form: %v", err)
	}
	if _, _, err := s.Issue(t.Context(), personalkey.Owner{Issuer: "https://other.example.org", Subject: oidctest.Subject}, request("two")); !errors.Is(err, personalkey.ErrDenied) {
		t.Errorf("another issuer: %v", err)
	}
	principal, err := s.Authenticate(t.Context(), token)
	if err != nil || principal.KeyID != key.ID || !principal.Allows("get_document") || principal.Allows("update_document") {
		t.Fatalf("authenticate: %+v %v", principal, err)
	}
	if list, err := s.List(t.Context(), owner); err != nil || len(list) != 1 || list[0].LastUsed == nil || list[0].LastUsed.Second() != 0 {
		t.Errorf("list: %+v %v", list, err)
	}
	forged := token[:len(token)-1] + map[bool]string{true: "1", false: "0"}[strings.HasSuffix(token, "0")]
	for name, bad := range map[string]string{"another secret": forged, "malformed": "x", "unknown": personalkey.Prefix + strings.Repeat("0", 16) + "_" + strings.Repeat("0", 64)} {
		if _, err := s.Authenticate(t.Context(), bad); !errors.Is(err, personalkey.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := personalkey.NewService(keys, directory(t, p), "https://other.example.org").Authenticate(t.Context(), token); !errors.Is(err, personalkey.ErrInvalid) {
		t.Errorf("a key of a former issuer: %v", err)
	}
	stranger := personalkey.Owner{Issuer: p.Issuer, Subject: "reader-2"}
	if err := s.Revoke(t.Context(), stranger, key.ID); !errors.Is(err, personalkey.ErrNotFound) {
		t.Errorf("revoked by a stranger: %v", err)
	}
	if list, err := s.List(t.Context(), stranger); err != nil || len(list) != 0 {
		t.Errorf("a stranger sees %v %v", list, err)
	}

	now = now.Add(24 * time.Hour)
	if _, err := s.Authenticate(t.Context(), token); !errors.Is(err, personalkey.ErrInvalid) {
		t.Errorf("expired: %v", err)
	}
	now = now.Add(-time.Hour)

	// Who loses access loses it with the next request, and cannot get a new key.
	p.SetAccount(oidctest.Subject, &oidctest.Account{})
	if _, err := s.Authenticate(t.Context(), token); !errors.Is(err, personalkey.ErrDenied) {
		t.Errorf("outside the group: %v", err)
	}
	if _, _, err := s.Issue(t.Context(), owner, request("three")); !errors.Is(err, personalkey.ErrDenied) {
		t.Errorf("issue outside the group: %v", err)
	}
	// Giving up a key works also then.
	if err := s.Revoke(t.Context(), owner, key.ID); err != nil {
		t.Errorf("revoke: %v", err)
	}
	p.SetAccount(oidctest.Subject, &oidctest.Account{Groups: []string{oidctest.GroupPath}})
	if _, err := service().Authenticate(t.Context(), token); !errors.Is(err, personalkey.ErrInvalid) {
		t.Errorf("revoked: %v", err)
	}
	for _, secret := range append(p.Issued(), token, forged, token[len(token)-64:], p.StatusSecret, oidctest.Subject) {
		if strings.Contains(log.String(), secret) {
			t.Error("the log holds a secret or a subject")
		}
	}
	if !strings.Contains(log.String(), "key_id="+key.ID) {
		t.Error("the log does not name the key")
	}
}

func TestCanEdit(t *testing.T) {
	const issuer = "https://id.example.org/realms/docs"
	service := func(editors ...string) *personalkey.Service {
		return personalkey.NewService(store.NewMemoryPersonalKeys(time.Now), accounts{}, issuer, editors...)
	}
	for name, tc := range map[string]struct {
		editors []string
		owner   personalkey.Owner
		want    bool
	}{
		"listed":          {[]string{"writer-1", "writer-2"}, personalkey.Owner{Issuer: issuer, Subject: "writer-2"}, true},
		"no list":         {nil, personalkey.Owner{Issuer: issuer, Subject: "writer-1"}, false},
		"another subject": {[]string{"writer-1"}, personalkey.Owner{Issuer: issuer, Subject: "reader-1"}, false},
		"another case":    {[]string{"writer-1"}, personalkey.Owner{Issuer: issuer, Subject: "Writer-1"}, false},
		"shorter":         {[]string{"writer-1"}, personalkey.Owner{Issuer: issuer, Subject: "writer"}, false},
		"longer":          {[]string{"writer-1"}, personalkey.Owner{Issuer: issuer, Subject: "writer-10"}, false},
		"wildcard":        {[]string{"*"}, personalkey.Owner{Issuer: issuer, Subject: "writer-1"}, false},
		"another issuer":  {[]string{"writer-1"}, personalkey.Owner{Issuer: issuer + "/", Subject: "writer-1"}, false},
		"no issuer":       {[]string{"writer-1"}, personalkey.Owner{Subject: "writer-1"}, false},
		"empty subject":   {[]string{""}, personalkey.Owner{Issuer: issuer}, false},
		"invalid subject": {[]string{".."}, personalkey.Owner{Issuer: issuer, Subject: ".."}, false},
	} {
		if got := service(tc.editors...).CanEdit(tc.owner); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
	// The caller may reuse its list without changing who edits.
	editors := []string{"writer-1"}
	s := service(editors...)
	editors[0] = "reader-1"
	if !s.CanEdit(personalkey.Owner{Issuer: issuer, Subject: "writer-1"}) || s.CanEdit(personalkey.Owner{Issuer: issuer, Subject: "reader-1"}) {
		t.Error("the list is shared with the caller")
	}
}

// accounts is a directory which answers for the accounts it holds.
type accounts map[string]error

func (a accounts) Check(_ context.Context, subject string) error {
	if err, known := a[subject]; known {
		return err
	}
	return personalkey.ErrDenied
}

// Every combination of scopes is asked for by a reader and an editor, and used
// while the editor is listed and after the list has changed.
func TestEditNeedsAnEditor(t *testing.T) {
	var log bytes.Buffer
	former := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(former)

	const issuer = "https://id.example.org/realms/docs"
	editor := personalkey.Owner{Issuer: issuer, Subject: "synthetic-editor"}
	reader := personalkey.Owner{Issuer: issuer, Subject: "synthetic-reader"}
	keys := store.NewMemoryPersonalKeys(time.Now)
	directory := accounts{editor.Subject: nil, reader.Subject: nil}
	s := personalkey.NewService(keys, directory, issuer, editor.Subject)
	changed := map[string]*personalkey.Service{
		"no editors":     personalkey.NewService(keys, directory, issuer),
		"another editor": personalkey.NewService(keys, directory, issuer, reader.Subject),
	}
	tools := map[string]personalkey.Scope{
		"search_documents": personalkey.ScopeSearch, "get_document": personalkey.ScopeRead, "update_document": personalkey.ScopeEdit,
		"create_workspace": personalkey.ScopeCreateWorkspace, "delete_workspace": personalkey.ScopeDeleteWorkspace,
		"index_documents": "", "clear_index": "", "a_new_tool": "",
	}
	all := personalkey.Scopes()
	withoutEdit := 0
	for set := 1; set < 1<<len(all); set++ {
		var scopes []personalkey.Scope
		for i, scope := range all {
			if set&(1<<i) != 0 {
				scopes = append(scopes, scope)
			}
		}
		var refusal error
		if personalkey.RequiresEditor(scopes) {
			refusal = personalkey.ErrDenied
		} else {
			withoutEdit++
		}
		request := personalkey.Request{Name: "synthetic-laptop", Days: 1, Scopes: scopes, RequestID: strconv.Itoa(set)}
		if token, _, err := s.Issue(t.Context(), reader, request); !errors.Is(err, refusal) || (token == "") != (refusal != nil) {
			t.Errorf("%v for a reader: %v", scopes, err)
		}
		token, key, err := s.Issue(t.Context(), editor, request)
		if err != nil {
			t.Fatalf("%v for an editor: %v", scopes, err)
		}
		principal, err := s.Authenticate(t.Context(), token)
		if err != nil {
			t.Fatalf("%v: %v", scopes, err)
		}
		for tool, scope := range tools {
			if got := principal.Allows(tool); got != slices.Contains(scopes, scope) {
				t.Errorf("%v: %s allowed %v", scopes, tool, got)
			}
		}
		for name, s := range changed {
			if principal, err := s.Authenticate(t.Context(), token); !errors.Is(err, refusal) || (principal == nil) != (refusal != nil) {
				t.Errorf("%v with %s: %+v %v", scopes, name, principal, err)
			}
		}
		if err := s.Revoke(t.Context(), editor, key.ID); err != nil {
			t.Fatal(err)
		}
	}
	if list, err := s.List(t.Context(), reader); err != nil || len(list) != withoutEdit {
		t.Errorf("the reader has %d keys, want %d: %v", len(list), withoutEdit, err)
	}
	for _, private := range []string{editor.Subject, reader.Subject, issuer, "synthetic-laptop", personalkey.Prefix} {
		if strings.Contains(log.String(), private) {
			t.Errorf("the log holds %q", private)
		}
	}
}

// The list of editors adds to the check of the account and replaces none of it.
func TestEditorNeedsAnActiveAccount(t *testing.T) {
	p := oidctest.NewKeycloak(t)
	keys := store.NewMemoryPersonalKeys(time.Now)
	owner := personalkey.Owner{Issuer: p.Issuer, Subject: oidctest.Subject}
	service := func() *personalkey.Service {
		return personalkey.NewService(keys, directory(t, p), p.Issuer, owner.Subject)
	}
	request := personalkey.Request{Name: "a", Days: 1, Scopes: []personalkey.Scope{personalkey.ScopeEdit}, RequestID: "one"}
	token, key, err := service().Issue(t.Context(), owner, request)
	if err != nil {
		t.Fatal(err)
	}
	request.RequestID = "two"
	member := []string{oidctest.GroupPath}
	for name, account := range map[string]*oidctest.Account{
		"outside the group": {}, "disabled": {Groups: member, Disabled: true}, "deleted": nil,
	} {
		p.SetAccount(owner.Subject, account)
		if _, err := service().Authenticate(t.Context(), token); !errors.Is(err, personalkey.ErrDenied) {
			t.Errorf("%s: authenticate: %v", name, err)
		}
		if _, _, err := service().Issue(t.Context(), owner, request); !errors.Is(err, personalkey.ErrDenied) {
			t.Errorf("%s: issue: %v", name, err)
		}
	}
	p.SetAccount(owner.Subject, &oidctest.Account{Groups: member})
	if _, err := service().Authenticate(t.Context(), token); err != nil {
		t.Errorf("back in the group: %v", err)
	}

	unavailable := personalkey.NewService(keys, accounts{owner.Subject: personalkey.ErrUnavailable}, p.Issuer, owner.Subject)
	if _, err := unavailable.Authenticate(t.Context(), token); !errors.Is(err, personalkey.ErrUnavailable) {
		t.Errorf("authenticate without the directory: %v", err)
	}
	if _, _, err := unavailable.Issue(t.Context(), owner, request); !errors.Is(err, personalkey.ErrUnavailable) {
		t.Errorf("issue without the directory: %v", err)
	}

	// The same subject of another issuer is another account.
	const other = "https://other.example.org"
	if _, _, err := service().Issue(t.Context(), personalkey.Owner{Issuer: other, Subject: owner.Subject}, request); !errors.Is(err, personalkey.ErrDenied) {
		t.Errorf("issue for another issuer: %v", err)
	}
	if _, err := personalkey.NewService(keys, directory(t, p), other, owner.Subject).Authenticate(t.Context(), token); !errors.Is(err, personalkey.ErrInvalid) {
		t.Errorf("a key of another issuer: %v", err)
	}

	// Who no longer edits can still give up the key.
	if err := personalkey.NewService(keys, directory(t, p), p.Issuer).Revoke(t.Context(), owner, key.ID); err != nil {
		t.Errorf("revoke: %v", err)
	}
	if _, err := service().Authenticate(t.Context(), token); !errors.Is(err, personalkey.ErrInvalid) {
		t.Errorf("revoked: %v", err)
	}
}

// revokedDuringCheck revokes the key while the directory is being asked.
type revokedDuringCheck struct{ revoke func() }

func (d revokedDuringCheck) Check(context.Context, string) error { d.revoke(); return nil }

func TestRevocationDuringTheCheckWins(t *testing.T) {
	keys := store.NewMemoryPersonalKeys(time.Now)
	owner := personalkey.Owner{Issuer: "https://id.example.org/realms/docs", Subject: "reader-1"}
	token, key, err := personalkey.NewService(keys, revokedDuringCheck{func() {}}, owner.Issuer).
		Issue(t.Context(), owner, personalkey.Request{Name: "a", Days: 1, Scopes: personalkey.DefaultScopes(), RequestID: "f"})
	if err != nil {
		t.Fatal(err)
	}
	s := personalkey.NewService(keys, revokedDuringCheck{func() { _ = keys.Revoke(t.Context(), owner, key.ID) }}, owner.Issuer)
	if _, err := s.Authenticate(t.Context(), token); !errors.Is(err, personalkey.ErrInvalid) {
		t.Errorf("accepted: %v", err)
	}
}
