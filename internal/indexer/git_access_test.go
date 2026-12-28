package indexer

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/gittest"
)

// isolatedGit leaves Git with a new home and nothing else of this machine.
func isolatedGit(t *testing.T) (home string) {
	t.Helper()
	home = t.TempDir()
	for name, value := range map[string]string{"HOME": home, "XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "", "GIT_CONFIG_COUNT": "", "GIT_CONFIG_PARAMETERS": "",
		"GIT_SSL_CAINFO": "", "GIT_SSL_NO_VERIFY": "", "GIT_ASKPASS": "", "SSH_ASKPASS": "",
		"GIT_CACHE_DIR": filepath.Join(home, "cache")} {
		t.Setenv(name, value)
		// An empty value of these differs from an unset one.
		if value == "" {
			if err := os.Unsetenv(name); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Cleanup(func() { credentialLimit.Store(nil) })
	return home
}

func write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func source(url, folder string) RepoConfig {
	return RepoConfig{Name: "docs", URL: url, Branch: "main", Path: folder, ClientRoot: folder}
}

func TestDefaultNetrcEntryStaysWithConfiguredServers(t *testing.T) {
	configured, chosen := gittest.New(t, "synthetic-netrc"), gittest.New(t, "synthetic-netrc")
	home := isolatedGit(t)
	// The settings of the real home still apply to every server.
	write(t, filepath.Join(home, ".gitconfig"), "[http]\n\tsslCAInfo = "+configured.CA+"\n", 0600)
	netrc := filepath.Join(home, ".netrc")
	write(t, netrc, "# a default for all\ndefault login reader password synthetic-netrc\n", 0600)
	if err := LimitCredentials([]RepoConfig{source(configured.URL, "")}); err != nil {
		t.Fatal(err)
	}
	if err := ProbeGit(t.Context(), source(configured.URL, "docs")); err != nil {
		t.Fatalf("a configured server: %v", err)
	}
	if err := ProbeGit(t.Context(), source(chosen.URL, "docs")); !errors.Is(err, ErrProbeUnreachable) {
		t.Errorf("another server: %v", err)
	}
	if chosen.Requests() == 0 || chosen.Received("synthetic-netrc") {
		t.Errorf("another server: %d requests, got the default: %t", chosen.Requests(), chosen.Received("synthetic-netrc"))
	}

	// An entry which names the host works as before.
	write(t, netrc, "machine 127.0.0.1 login reader password synthetic-netrc\ndefault login reader password synthetic-other\n", 0600)
	if err := ProbeGit(t.Context(), source(chosen.URL, "docs")); err != nil {
		t.Errorf("a server which an entry names: %v", err)
	}
	if chosen.Received("synthetic-other") {
		t.Error("another server got the default entry")
	}
}

func TestDefaultNetrcEntryIsFound(t *testing.T) {
	for content, want := range map[string]int{
		"": -1,
		"machine a.example.org login x password y\n":       -1,
		"# default\nmachine a.example.org login x\n":       -1,
		"machine default.example.org password mydefault\n": -1,
		"default login x password y\n":                     0,
		"machine a password b\n  DEFAULT login x\n":        23,
		"machine a password b default login x":             21,
		"machine a password b \"default\" login x\n":       22,
	} {
		if got := defaultEntry([]byte(content)); got != want {
			t.Errorf("%q: %d, want %d", content, got, want)
		}
	}
}

func TestSettingsOfParametersArePreserved(t *testing.T) {
	configured, chosen := gittest.New(t, "synthetic-helper"), gittest.New(t, "synthetic-helper")
	home := isolatedGit(t)
	helper := filepath.Join(home, "helper.sh")
	write(t, helper, "#!/bin/sh\ntest \"$1\" = get && printf 'username=reader\\npassword=synthetic-helper\\n'\n", 0700)
	// Certificates are verified, and only this setting names their authority.
	t.Setenv("GIT_CONFIG_PARAMETERS", "'http.sslCAInfo'='"+configured.CA+"' 'credential.helper'='"+helper+"'")
	if err := LimitCredentials([]RepoConfig{source(configured.URL, "")}); err != nil {
		t.Fatal(err)
	}
	if err := ProbeGit(t.Context(), source(configured.URL, "docs")); err != nil {
		t.Fatalf("a configured server: %v", err)
	}
	if err := ProbeGit(t.Context(), source(chosen.URL, "docs")); !errors.Is(err, ErrProbeUnreachable) {
		t.Errorf("another server: %v", err)
	}
	if chosen.Requests() == 0 {
		t.Error("the certificate setting is lost for another server")
	}
	if chosen.Received("synthetic-helper") {
		t.Error("another server got the unbound helper")
	}

	t.Setenv("GIT_CONFIG_PARAMETERS", "'credential.helper'='"+helper+"'")
	if err := LimitCredentials([]RepoConfig{source(configured.URL, "")}); err != nil {
		t.Fatal(err)
	}
	before := configured.Requests()
	if err := ProbeGit(t.Context(), source(configured.URL, "")); !errors.Is(err, ErrProbeUnreachable) || configured.Requests() != before {
		t.Errorf("a certificate of an unknown authority was accepted: %v", err)
	}
}

// A header which names another path of the configured host changes nothing for
// the configured source.
func TestHeaderOfAnotherPathKeepsTheConfiguredSource(t *testing.T) {
	configured, chosen := gittest.New(t, ""), gittest.New(t, "")
	home := isolatedGit(t)
	other := strings.TrimSuffix(configured.URL, "handbook.git") + "other/"
	write(t, filepath.Join(home, ".gitconfig"), "[http]\n\tsslCAInfo = "+configured.CA+"\n\textraHeader = X-Token: synthetic-global\n"+
		"[http \""+other+"\"]\n\textraHeader = X-Token: synthetic-other\n", 0600)
	if err := LimitCredentials([]RepoConfig{source(configured.URL, "")}); err != nil {
		t.Fatal(err)
	}
	for _, server := range []*gittest.Server{configured, chosen} {
		if err := ProbeGit(t.Context(), source(server.URL, "docs")); err != nil {
			t.Fatal(err)
		}
	}
	if !configured.Token("synthetic-global") || configured.Token("synthetic-other") {
		t.Error("the configured source no longer gets the header which it got")
	}
	if chosen.Token("synthetic-global") || chosen.Token("synthetic-other") {
		t.Error("another server got a header which does not name it")
	}
}

func TestClientCertificatesStayWithConfiguredServers(t *testing.T) {
	global, globalKey := gittest.ClientKeyPair(t, "synthetic-global")
	bound, boundKey := gittest.ClientKeyPair(t, "synthetic-bound")
	for _, way := range []string{"settings", "variables", "parameters"} {
		t.Run(way, func(t *testing.T) {
			configured, chosen, named := gittest.New(t, ""), gittest.New(t, ""), gittest.New(t, "")
			home := isolatedGit(t)
			for _, name := range []string{"GIT_SSL_CERT", "GIT_SSL_KEY", "GIT_SSL_CERT_PASSWORD_PROTECTED"} {
				t.Setenv(name, "")
				if err := os.Unsetenv(name); err != nil {
					t.Fatal(err)
				}
			}
			settings := "[http]\n\tsslCAInfo = " + configured.CA + "\n"
			switch way {
			case "settings":
				settings += "\tsslCert = " + global + "\n\tsslKey = " + globalKey + "\n"
			case "variables":
				t.Setenv("GIT_SSL_CERT", global)
				t.Setenv("GIT_SSL_KEY", globalKey)
			case "parameters":
				t.Setenv("GIT_CONFIG_PARAMETERS", "'http.sslCert'='"+global+"' 'http.sslKey'='"+globalKey+"'")
			}
			settings += "[http \"" + named.URL + "\"]\n\tsslCert = " + bound + "\n\tsslKey = " + boundKey + "\n"
			write(t, filepath.Join(home, ".gitconfig"), settings, 0600)
			if err := LimitCredentials([]RepoConfig{source(configured.URL, "")}); err != nil {
				t.Fatal(err)
			}
			for _, server := range []*gittest.Server{configured, chosen, named} {
				if err := ProbeGit(t.Context(), source(server.URL, "docs")); err != nil {
					t.Fatal(err)
				}
			}
			if !configured.ClientCertificate("synthetic-global") {
				t.Error("the configured source no longer gets the certificate which it got")
			}
			if chosen.ClientCertificate("synthetic-global") || chosen.ClientCertificate("synthetic-bound") {
				t.Error("another server got a certificate which does not name it")
			}
			// The variables of Git override what names an address, so they are
			// removed for other servers.
			if !named.ClientCertificate("synthetic-bound") || named.ClientCertificate("synthetic-global") {
				t.Error("a certificate which names its address is not used there")
			}
		})
	}
}

// Listing the references of a repository does not show that it can be read.
func TestProbeFetchesTheContent(t *testing.T) {
	server := gittest.New(t, "")
	isolatedGit(t)
	t.Setenv("GIT_SSL_CAINFO", server.CA)
	for _, folder := range []string{"", ".", "docs"} {
		server.RefuseContent.Store(false)
		if err := ProbeGit(t.Context(), source(server.URL, folder)); err != nil {
			t.Errorf("folder %q: %v", folder, err)
		}
		server.RefuseContent.Store(true)
		if _, err := gitCommand(t.Context(), "", nil, "ls-remote", "--", server.URL); err != nil {
			t.Fatalf("the references are not listed: %v", err)
		}
		if err := ProbeGit(t.Context(), source(server.URL, folder)); !errors.Is(err, ErrProbeUnreachable) {
			t.Errorf("folder %q without content: %v", folder, err)
		}
	}
}
