package indexer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vibak-mutant/vedasila/internal/sourcetree"
)

// The bare repository stores remote objects and private refs for published
// file versions, so a section citation survives branch updates and restarts.
func (r RepoConfig) IsGit() bool { return r.SourceType == "git" }

func (r RepoConfig) IsGitLab() bool { return r.SourceType == "" || r.SourceType == "gitlab" }

// NormalizeExclusions canonicalizes source selection before cache lookup.
func (r *RepoConfig) NormalizeExclusions() error {
	dirs, err := sourcetree.NormalizeExclusions(r.Exclude)
	if err == nil {
		if r.IsGit() && !slices.Equal(dirs, r.Exclude) {
			r.gitCacheExclusions = slices.Clone(r.Exclude)
		}
		r.Exclude = dirs
	}
	return err
}

func (r RepoConfig) ValidateGit() error {
	u, err := url.Parse(r.URL)
	if err != nil || u.Hostname() == "" || u.Path == "" || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme != "ssh" && u.Scheme != "https") || strings.HasPrefix(u.Hostname(), "-") {
		return errors.New("git source requires an HTTPS or SSH repository URL")
	}
	if u.User != nil {
		if _, password := u.User.Password(); password || u.Scheme == "https" || strings.HasPrefix(u.User.Username(), "-") {
			return errors.New("use an external Git credential helper or SSH identity")
		}
	}
	if r.Name == "" || r.Branch == "" || strings.HasPrefix(r.Branch, "-") {
		return errors.New("git source requires a name and branch")
	}
	if _, err := gitCommand(context.Background(), "", nil, "check-ref-format", "refs/heads/"+r.Branch); err != nil {
		return errors.New("invalid Git branch or git executable unavailable")
	}
	if r.Path != "" && (path.Clean(r.Path) != r.Path || path.IsAbs(r.Path) || r.Path == ".." || strings.HasPrefix(r.Path, "../")) {
		return errors.New("git source path must be repository-relative")
	}
	return nil
}

func (r RepoConfig) gitDirectory() string {
	root := os.Getenv("GIT_CACHE_DIR")
	if root == "" {
		root = "/var/cache/vedasila/git"
	}
	// Include the full selection in the cache identity. A new source or a
	// narrower selection must not inherit refs from an older configuration.
	exclude := r.Exclude
	if r.gitCacheExclusions != nil {
		// Keep previously pinned revisions only for the same selection.
		if dirs, err := sourcetree.NormalizeExclusions(r.gitCacheExclusions); err == nil && slices.Equal(dirs, exclude) {
			exclude = r.gitCacheExclusions
		}
	}
	hash := sha256.Sum256([]byte(strings.Join([]string{r.Name, r.URL, r.Branch, r.Path,
		strings.Join(r.Extensions, "\x00"), strings.Join(exclude, "\x00")}, "\xff")))
	return filepath.Join(root, hex.EncodeToString(hash[:]))
}

func gitCommand(ctx context.Context, directory string, input []byte, args ...string) ([]byte, error) {
	opts := []string{"-c", "core.hooksPath=/dev/null", "-c", "protocol.allow=never",
		"-c", "protocol.https.allow=always", "-c", "protocol.ssh.allow=always",
		"-c", "http.followRedirects=false", "-c", "gc.auto=0"}
	if directory != "" {
		opts = append(opts, "--git-dir", directory)
	}
	if args[0] == "clone" || args[0] == "fetch" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, "git", append(opts, args...)...)
	cmd.WaitDelay = 2 * time.Second
	configureGitCancellation(cmd)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_LITERAL_PATHSPECS=1",
		"GIT_ALLOW_PROTOCOL=https:ssh", "GIT_SSH_COMMAND=ssh -o BatchMode=yes -o StrictHostKeyChecking=yes")
	cmd.Stdin = bytes.NewReader(input)
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Remote diagnostics can include a credential or a private URL.
		return nil, fmt.Errorf("git %s failed", args[0])
	}
	return out, nil
}

func gitTree(ctx context.Context, r RepoConfig) ([]sourcetree.Entry, error) {
	exclusions, err := sourcetree.NormalizeExclusions(r.Exclude)
	if err != nil {
		return nil, err
	}
	dir := r.gitDirectory()
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
			return nil, err
		}
		tmp, err := os.MkdirTemp(filepath.Dir(dir), ".clone-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(tmp)
		stage := filepath.Join(tmp, "repo")
		if _, err = gitCommand(ctx, "", nil, "clone", "--bare", "--no-tags", "--single-branch", "--branch", r.Branch, "--", r.URL, stage); err != nil {
			return nil, err
		}
		if err = os.Rename(stage, dir); err != nil {
			return nil, errors.New("cannot publish local Git cache")
		}
	} else if err != nil {
		return nil, err
	} else {
		ref := "refs/heads/" + r.Branch
		if _, err := gitCommand(ctx, dir, nil, "fetch", "--no-tags", "--no-recurse-submodules", "--", r.URL, "+"+ref+":"+ref); err != nil {
			return nil, err
		}
	}
	args := []string{"ls-tree", "-r", "-z", "refs/heads/" + r.Branch, "--"}
	if r.Path != "" && r.Path != "." {
		args = append(args, r.Path)
	}
	list, err := gitCommand(ctx, dir, nil, args...)
	if err != nil {
		return nil, err
	}
	var result []sourcetree.Entry
	for _, raw := range bytes.Split(list, []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		header, name, ok := strings.Cut(string(raw), "\t")
		fields := strings.Fields(header)
		if !ok || len(fields) != 3 {
			return nil, errors.New("invalid git tree record")
		}
		if !utf8.ValidString(name) || fields[0] != "100644" && fields[0] != "100755" {
			continue // skip symlinks and submodules
		}
		if len(r.Extensions) > 0 && !slices.Contains(r.Extensions, strings.ToLower(path.Ext(name))) {
			continue
		}
		if sourcetree.IsExcluded(name, exclusions) {
			continue
		}
		result = append(result, sourcetree.Entry{Path: name, Name: path.Base(name), Type: "blob", ID: fields[2], Mode: fields[0]})
	}
	return result, nil
}

var blobID = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

func fileRef(name, revision string) string {
	return fmt.Sprintf("refs/vedasila/files/%x/%s", sha256.Sum256([]byte(name)), revision)
}

func gitBlob(ctx context.Context, dir, object string) ([]byte, error) {
	size, err := gitCommand(ctx, dir, nil, "cat-file", "-s", object)
	if err != nil {
		return nil, err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(size)), 10, 64)
	if err != nil || n < 0 || n > sourcetree.MaxFileSize {
		return nil, sourcetree.ErrFileTooLarge
	}
	return gitCommand(ctx, dir, nil, "cat-file", "blob", object)
}

// Stage path-scoped refs before changing the database. If the process exits
// after a promotion, the next reader/poller can recover the matching blob
// even after a force push or deletion. Only a published database generation
// can turn a staged object into a historical citation.
func stageGitFiles(ctx context.Context, r RepoConfig, entries []sourcetree.Entry) error {
	if len(entries) == 0 {
		return nil
	}
	var refs bytes.Buffer
	for _, entry := range entries {
		fmt.Fprintln(&refs, fileRef(entry.Path, entry.ID))
	}
	dir := r.gitDirectory()
	data, err := gitCommand(ctx, dir, refs.Bytes(), "cat-file", "--batch-check=%(objectname)")
	if err != nil {
		return err
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != len(entries) {
		return errors.New("incomplete Git ref check")
	}
	var batch bytes.Buffer
	for i, line := range lines {
		entry := entries[i]
		if line != entry.ID {
			fmt.Fprintf(&batch, "update %s %s\n", pendingRef(entry.Path), entry.ID)
		}
	}
	if batch.Len() == 0 {
		return nil
	}
	_, err = gitCommand(ctx, dir, batch.Bytes(), "update-ref", "--stdin")
	return err
}

func pendingRef(name string) string {
	return fmt.Sprintf("refs/vedasila/pending/%x", sha256.Sum256([]byte(name)))
}

// Finish the cross-store publication before another indexing pass can
// replace a previously published version. The ref transaction atomically
// installs the historical refs and retires their pending entries.
func finishGitFiles(ctx context.Context, r RepoConfig, published map[string]string) error {
	dir := r.gitDirectory()
	data, err := gitCommand(ctx, dir, nil, "for-each-ref", "--format=%(refname) %(objectname)", "refs/vedasila/pending/")
	if err != nil || len(data) == 0 {
		return err
	}
	pending := make(map[string]string)
	var batch bytes.Buffer
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		ref, id, ok := strings.Cut(line, " ")
		if !ok || !blobID.MatchString(id) {
			return errors.New("invalid pending Git ref")
		}
		pending[ref] = id
		fmt.Fprintf(&batch, "delete %s %s\n", ref, id)
	}
	for name, id := range published {
		if id != "" && pending[pendingRef(name)] == id {
			fmt.Fprintf(&batch, "update %s %s\n", fileRef(name, id), id)
		}
	}
	_, err = gitCommand(ctx, dir, batch.Bytes(), "update-ref", "--stdin")
	return err
}

// readGitDocument resolves an omitted revision from the published index.
// Explicit citations only address file versions published under this path.
func (idx *Indexer) readGitDocument(ctx context.Context, r RepoConfig, name, revision string) ([]byte, string, error) {
	exclusions, err := sourcetree.NormalizeExclusions(r.Exclude)
	if err != nil || sourcetree.IsExcluded(name, exclusions) {
		return nil, "", errors.New("document outside the configured Git source")
	}
	var current string
	if revision == "" {
		current, err = idx.gitFileRevision(ctx, r.Name, name)
		if err != nil {
			return nil, "", err
		}
		revision = current
	}
	if !blobID.MatchString(revision) {
		return nil, "", errors.New("no published Git revision for this document")
	}
	dir := r.gitDirectory()
	ref := fileRef(name, revision)
	b, err := gitBlob(ctx, dir, ref)
	if err == nil {
		return b, revision, nil
	}
	if current == "" {
		current, err = idx.gitFileRevision(ctx, r.Name, name)
		if err != nil {
			return nil, "", err
		}
	}
	if current == revision {
		// The DB promotion committed before the historical ref transaction.
		// Only return the staged bytes if they match the caller's revision.
		b, err = gitBlob(ctx, dir, pendingRef(name))
		if err == nil && matchesGitBlob(b, revision) {
			return b, revision, nil
		}
	}
	// Publication can race both lookups.
	b, err = gitBlob(ctx, dir, ref)
	if err == nil {
		return b, revision, nil
	}
	return nil, "", errors.New("document revision unavailable in the Git cache")
}

func (idx *Indexer) gitFileRevision(ctx context.Context, repo, name string) (string, error) {
	if reader, ok := idx.store.(interface {
		FileRevision(context.Context, string, string) (string, error)
	}); ok {
		return reader.FileRevision(ctx, repo, name)
	}
	tracking, err := idx.store.GetTracking(ctx, repo)
	return tracking[name], err
}
