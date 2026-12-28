package indexer

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
)

// The web interface lets an editor name any repository server. A credential
// which the Git settings do not bind to an address would be handed to whichever
// server asks for one. A command for an HTTPS server of a configured source
// therefore runs with the settings as they are, and a command for any other
// HTTPS server without those which name no address: credential helpers, extra
// headers, client certificates, askpass programs and the default entry of
// ~/.netrc. Settings which name an address (credential.<url>.helper, http.<url>.*)
// apply as before, and so does every setting which is no credential, certificate
// authorities among them. SSH needs nothing of this: a server never learns the
// key, and unknown host keys are refused.

// limit is what a command for another server gets, and the origins of the
// configured sources.
type limit struct{ env, origins []string }

// credentialLimit is nil until LimitCredentials.
var credentialLimit atomic.Pointer[limit]

type setting struct{ key, value string }

// The variables of a client certificate apply to every server, and before what
// the settings say of an address.
var clientCertificateVariables = []string{"GIT_SSL_CERT", "GIT_SSL_KEY",
	"GIT_SSL_CERT_PASSWORD_PROTECTED", "GIT_SSL_CERT_TYPE", "GIT_SSL_KEY_TYPE"}

// LimitCredentials keeps the unbound credential settings of Git to the HTTPS
// servers of the configured sources. It reads the settings once; call it before
// the first use of a remote.
func LimitCredentials(configured []RepoConfig) error {
	settings, err := gitSettings()
	if err != nil {
		return err
	}
	credentialLimit.Store(&limit{limitedEnvironment(settings), trustedOrigins(configured)})
	return nil
}

// gitSettings lists what Git reads outside a repository, from its files and the
// environment, in the order in which it applies, with includes resolved.
func gitSettings() ([]setting, error) {
	cmd := exec.Command("git", "config", "--includes", "--list", "--show-scope", "-z")
	cmd.Dir = os.TempDir()
	out, err := cmd.Output()
	if err != nil {
		return nil, errors.New("the Git settings cannot be read")
	}
	var settings []setting
	fields := strings.Split(string(out), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		if scope := fields[i]; scope == "local" || scope == "worktree" {
			continue
		}
		key, value, valued := strings.Cut(fields[i+1], "\n")
		if !valued {
			value = "true"
		}
		settings = append(settings, setting{key, value})
	}
	return settings, nil
}

// unbound reports a setting which would give a secret to any server.
func unbound(s setting) bool {
	switch s.key {
	case "http.extraheader", "http.sslcert", "http.sslkey", "http.sslcertpasswordprotected", "core.askpass":
		return true
	case "credential.helper":
		// Git's own stores answer only for the server which an entry names.
		// An empty value clears the list and stays.
		name, _, _ := strings.Cut(s.value, " ")
		return name != "" && name != "store" && name != "cache"
	}
	return false
}

func trustedOrigins(configured []RepoConfig) []string {
	var origins []string
	for _, r := range configured {
		if !r.IsGit() {
			continue
		}
		if u, err := url.Parse(r.URL); err == nil && u.Scheme == "https" {
			origins = append(origins, "https://"+u.Host)
		}
	}
	slices.Sort(origins)
	return slices.Compact(origins)
}

// trusts reports a server which gets the settings as they are. A command which
// is not known to reach a server is limited.
func (l *limit) trusts(remote string) bool {
	u, err := url.Parse(remote)
	if err != nil || remote == "" {
		return false
	}
	return u.Scheme != "https" || slices.ContainsFunc(l.origins, func(origin string) bool {
		return strings.EqualFold(origin, "https://"+u.Host)
	})
}

// gitEnvironment is the environment of a command for a server.
func gitEnvironment(remote string, own ...string) (env []string, cleanup func(), err error) {
	l := credentialLimit.Load()
	if l == nil || l.trusts(remote) {
		return append(os.Environ(), own...), func() {}, nil
	}
	env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return slices.Contains(clientCertificateVariables, name)
	})
	home, cleanup, err := isolatedHome(remote)
	if err != nil {
		return nil, cleanup, err
	}
	return append(append(append(env, own...), l.env...), home...), cleanup, nil
}

// limitedEnvironment replaces every source of settings by those which may reach
// another server. Secrets of a header stay out of the arguments of the process.
func limitedEnvironment(settings []setting) []string {
	// An include is already resolved and would bring its settings back.
	kept := slices.DeleteFunc(slices.Clone(settings), func(s setting) bool {
		return unbound(s) || s.key == "include.path" || strings.HasPrefix(s.key, "includeif.")
	})
	env := []string{
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_PARAMETERS=",
		// A program which asks for a password cannot tell the servers apart.
		"GIT_ASKPASS=", "SSH_ASKPASS=",
		"GIT_CONFIG_COUNT=" + strconv.Itoa(len(kept)),
	}
	for i, s := range kept {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, s.key), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, s.value))
	}
	return env
}
