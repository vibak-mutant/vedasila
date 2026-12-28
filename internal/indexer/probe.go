package indexer

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// What a check of a new source can find. Git output never leaves: it can hold
// addresses and credentials.
var (
	ErrProbeUnreachable = errors.New("the repository cannot be read")
	ErrProbeEmpty       = errors.New("the repository has no commits")
	ErrProbeBranch      = errors.New("the branch is not in the repository")
	ErrProbeFolder      = errors.New("the folder is not in the branch")
)

const (
	probePrefix = ".probe-"
	// A killed process leaves its probe directory behind. Older ones than this
	// belong to nobody.
	probeAbandoned = time.Hour
)

// ProbeGit checks that the content of the branch of a source can be fetched and
// holds its configured folder as a directory. A list of references alone does
// not show that. It writes nothing to the remote and keeps nothing: the copy
// which it reads is shallow and is removed before it returns. ctx bounds the
// whole check.
func ProbeGit(ctx context.Context, r RepoConfig) error {
	ref := "refs/heads/" + r.Branch
	// The pattern of ls-remote matches ends of names, so the answer is read for
	// the exact reference. A tag with the name of the branch does not count.
	out, err := gitCommand(ctx, "", nil, "ls-remote", "--", r.URL, ref)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrProbeUnreachable
	}
	if !hasReference(out, ref) {
		if gitRemoteEmpty(ctx, r) {
			return ErrProbeEmpty
		}
		return ErrProbeBranch
	}
	root := os.Getenv("GIT_CACHE_DIR")
	if root == "" {
		root = "/var/cache/vedasila/git"
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(root, probePrefix)
	if err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			slog.Warn("probe directory kept", "error", err)
		}
	}()
	if _, err := gitCommand(ctx, "", nil, "init", "--bare", "--quiet", "--", dir); err != nil {
		return err
	}
	if _, err := gitCommand(ctx, dir, nil, "fetch", "--depth=1", "--no-tags", "--no-recurse-submodules",
		"--", r.URL, "+"+ref+":"+ref); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrProbeUnreachable
	}
	if r.Path == "" || r.Path == "." {
		return ctx.Err()
	}
	list, err := gitCommand(ctx, dir, nil, "ls-tree", "-z", ref, "--", path.Clean(r.Path))
	if err != nil {
		return ErrProbeFolder
	}
	for record := range bytes.SplitSeq(list, []byte{0}) {
		header, name, ok := strings.Cut(string(record), "\t")
		fields := strings.Fields(header)
		if ok && name == path.Clean(r.Path) && len(fields) == 3 && fields[1] == "tree" {
			return nil
		}
	}
	return ErrProbeFolder
}

func hasReference(out []byte, ref string) bool {
	for line := range strings.SplitSeq(string(out), "\n") {
		if _, name, ok := strings.Cut(line, "\t"); ok && name == ref {
			return true
		}
	}
	return false
}

// RemoveAbandonedProbes drops the copies which a killed process left.
func RemoveAbandonedProbes() {
	root := os.Getenv("GIT_CACHE_DIR")
	if root == "" {
		root = "/var/cache/vedasila/git"
	}
	found, err := filepath.Glob(filepath.Join(root, probePrefix+"*"))
	if err != nil {
		return
	}
	for _, dir := range found {
		if info, err := os.Stat(dir); err == nil && time.Since(info.ModTime()) > probeAbandoned {
			if err := os.RemoveAll(dir); err != nil {
				slog.Warn("abandoned probe directory kept", "error", err)
			}
		}
	}
}
