package catalog

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/vibak-mutant/vedasila/internal/indexer"
)

// A segment of an accepted address. Encoded and unusual characters are refused,
// so that the address which is compared is the one which the server resolves.
var segmentPattern = regexp.MustCompile(`^[A-Za-z0-9._~+-]+$`)

// canonicalAddress reports whether a string is a plain HTTPS or SSH address of
// a repository. It refuses every spelling which a server or Git could read in
// another way, and anything which carries a secret. Which server it names is
// the choice of the editor.
func canonicalAddress(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" ||
		u.Hostname() == "" || strings.ContainsAny(raw, "%#?\\") || strings.HasPrefix(u.Hostname(), "-") ||
		strings.HasSuffix(u.Host, ":") {
		return false
	}
	switch u.Scheme {
	case "https":
		if u.User != nil {
			return false
		}
	case "ssh":
		if u.User != nil {
			if _, password := u.User.Password(); password || strings.HasPrefix(u.User.Username(), "-") {
				return false
			}
		}
	default:
		return false
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || port != strconv.Itoa(n) {
			return false
		}
	}
	// The spelling of the whole address must survive parsing.
	if u.String() != raw {
		return false
	}
	// A closing slash is a common way to copy an address.
	rest := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), "/")
	for segment := range strings.SplitSeq(rest, "/") {
		if !segmentPattern.MatchString(segment) || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

// repository reports whether a new source can have an address, and the stable
// ID of the repository when the configuration knows it. It does not use the
// network.
func repository(configured []indexer.RepoConfig, raw string) (remoteID string, ok bool) {
	// The syntax is the same for an address of a configured source. The exact
	// spelling of one is preferred to another source of the same repository.
	if !canonicalAddress(raw) {
		return "", false
	}
	for _, r := range configured {
		if r.IsGit() && r.URL == raw {
			return r.RemoteID, true
		}
	}
	address := indexer.RepoConfig{URL: raw}.GitAddress()
	for _, r := range configured {
		if r.IsGit() && r.RemoteID != "" && r.GitAddress() == address {
			return r.RemoteID, true
		}
	}
	return "", true
}
