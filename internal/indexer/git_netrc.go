package indexer

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"strings"
)

// defaultEntry is where the default entry of a netrc file begins, or -1.
// Anything which could be one counts, also a value of that name: cutting too
// much only withholds a credential.
func defaultEntry(data []byte) int {
	separator := func(c byte) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '"' }
	offset := 0
	for line := range bytes.Lines(data) {
		if !bytes.HasPrefix(bytes.TrimLeft(line, " \t"), []byte("#")) {
			for i := 0; i+len("default") <= len(line); i++ {
				end := i + len("default")
				if bytes.EqualFold(line[i:end], []byte("default")) &&
					(i == 0 || separator(line[i-1])) && (end == len(line) || separator(line[end])) {
					return offset + i
				}
			}
		}
		offset += len(line)
	}
	return -1
}

// isolatedHome gives a command for an HTTPS server which is not configured a
// home directory whose netrc has no default entry. Everything else of the real
// home stays reachable. Nothing changes where there is no such entry.
func isolatedHome(remote string) (env []string, cleanup func(), err error) {
	none := func() {}
	if !strings.HasPrefix(remote, "https://") {
		return nil, none, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		current, err := user.Current()
		if err != nil {
			return nil, none, errors.New("the home directory is unknown")
		}
		home = current.HomeDir
	}
	// What cannot be read here, Git cannot read either.
	data, err := os.ReadFile(filepath.Join(home, ".netrc"))
	if err != nil {
		return nil, none, nil
	}
	cut := defaultEntry(data)
	if cut < 0 {
		return nil, none, nil
	}
	failed := errors.New("cannot keep the default netrc entry from another server")
	dir, err := os.MkdirTemp("", ".vedasila-home-")
	if err != nil {
		return nil, none, failed
	}
	cleanup = func() {
		if err := os.RemoveAll(dir); err != nil {
			slog.Warn("temporary home directory kept", "error", err)
		}
	}
	entries, err := os.ReadDir(home)
	for _, e := range entries {
		if err == nil && e.Name() != ".netrc" {
			err = os.Symlink(filepath.Join(home, e.Name()), filepath.Join(dir, e.Name()))
		}
	}
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, ".netrc"), data[:cut], 0600)
	}
	if err != nil {
		cleanup()
		return nil, none, failed
	}
	return []string{"HOME=" + dir}, cleanup, nil
}
