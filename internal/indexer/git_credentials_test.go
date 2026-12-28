package indexer

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

// gitServer asks for a password and records what it was sent.
type gitServer struct {
	*httptest.Server
	mu            sync.Mutex
	requests      int
	authorization map[string]bool
	token         map[string]bool
}

func newGitServer(t *testing.T) *gitServer {
	t.Helper()
	s := &gitServer{authorization: map[string]bool{}, token: map[string]bool{}}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.requests++
		s.authorization[r.Header.Get("Authorization")] = true
		s.token[r.Header.Get("X-Token")] = true
		w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(s.Close)
	return s
}

func basic(password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte("reader:"+password))
}

func helper(password string) string {
	return `!f() { test "$1" = get && printf 'username=reader\npassword=` + password + `\n'; }; f`
}

func TestCredentialsStayWithConfiguredServers(t *testing.T) {
	configured, chosen, bound := newGitServer(t), newGitServer(t), newGitServer(t)
	tmp := t.TempDir()
	askpass := filepath.Join(tmp, "askpass")
	if err := os.WriteFile(askpass, []byte("#!/bin/sh\necho synthetic-askpass\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", tmp)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	// The certificates of the test servers are their own. Test only.
	t.Setenv("GIT_SSL_NO_VERIFY", "true")
	t.Setenv("GIT_ASKPASS", askpass)
	settings := [][2]string{
		{"credential.helper", helper("synthetic-unbound")},
		{"http.extraHeader", "X-Token: synthetic-header"},
		{"credential." + bound.URL + ".helper", helper("synthetic-bound")},
	}
	t.Setenv("GIT_CONFIG_COUNT", strconv.Itoa(len(settings)))
	for i, s := range settings {
		t.Setenv("GIT_CONFIG_KEY_"+strconv.Itoa(i), s[0])
		t.Setenv("GIT_CONFIG_VALUE_"+strconv.Itoa(i), s[1])
	}
	t.Cleanup(func() { credentialLimit.Store(nil) })
	if err := LimitCredentials([]RepoConfig{{Name: "docs", URL: configured.URL + "/docs.git", Branch: "main"}}); err != nil {
		t.Fatal(err)
	}
	for _, server := range []*gitServer{configured, chosen, bound} {
		if err := ProbeGit(t.Context(), RepoConfig{Name: "new", URL: server.URL + "/team/docs.git", Branch: "main"}); err == nil {
			t.Fatal("a repository which refuses every request was read")
		}
		if server.requests == 0 {
			t.Fatal("the server was not asked")
		}
	}

	if !configured.authorization[basic("synthetic-unbound")] || !configured.token["synthetic-header"] {
		t.Error("a configured server no longer gets the credentials it got")
	}
	for name, server := range map[string]*gitServer{"chosen": chosen, "bound": bound} {
		if server.token["synthetic-header"] || server.authorization[basic("synthetic-unbound")] ||
			server.authorization[basic("synthetic-askpass")] {
			t.Errorf("the %s server got a credential which is not bound to it", name)
		}
	}
	if !bound.authorization[basic("synthetic-bound")] {
		t.Error("a credential bound to an address is not used")
	}
	if chosen.authorization[basic("synthetic-bound")] || configured.authorization[basic("synthetic-bound")] {
		t.Error("a bound credential reached another server")
	}
}
