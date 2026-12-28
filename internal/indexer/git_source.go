package indexer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/vibak-mutant/vedasila/internal/sourcetree"
)

// ErrStaleRevision refuses a citation whose file has since changed or gone.
var ErrStaleRevision = errors.New("stale reference: the document changed since it was cited")

var (
	errGitUnavailable = errors.New("Git source is not synchronized; retry after the next successful poll")
	errGitAbsent      = fmt.Errorf("%w in the Git source", ErrDocumentNotFound)
	errGitChanged     = errors.New("document differs from the requested revision")
	errGitPathAbsent  = errors.New("the configured path is not in the branch")
	errGitRemoteEmpty = fmt.Errorf("%w: the repository has no commits", errGitUnavailable)
)

// A read that finds the clone missing or behind the index waits this long for
// a transfer.
const gitReadRefreshTimeout = 30 * time.Second

// Reads which find no clone do not try again for this long after a failure, so
// that visits of a broken or empty source do not each reach its server. The
// poll keeps its own interval.
var gitFailureMemory = 15 * time.Second

// IsGit reports the Git source, which is also the type of an entry without one.
func (r RepoConfig) IsGit() bool { return r.sourceKey() == "git" }

// NormalizeExclusions canonicalizes source selection before it is applied.
func (r *RepoConfig) NormalizeExclusions() error {
	dirs, err := sourcetree.NormalizeExclusions(r.Exclude)
	if err == nil {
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
	if !r.inClient(path.Clean(r.Path)) {
		return errors.New("git source path must be inside client_root; both start at the repository root")
	}
	return nil
}

// selects applies the configured prefix, extensions and normalized exclusions
// to a repository-relative path. Listing and reading must agree.
func (r RepoConfig) selects(name string, exclusions []string) bool {
	if !r.inClient(name) {
		return false
	}
	if r.Path != "" && r.Path != "." && name != r.Path && !strings.HasPrefix(name, r.Path+"/") {
		return false
	}
	if len(r.Extensions) > 0 && !slices.Contains(r.Extensions, strings.ToLower(path.Ext(name))) {
		return false
	}
	return !sourcetree.IsExcluded(name, exclusions)
}

func (r RepoConfig) gitDirectory() string {
	root := os.Getenv("GIT_CACHE_DIR")
	if root == "" {
		root = "/var/cache/vedasila/git"
	}
	hash := sha256.Sum256([]byte(strings.Join([]string{r.Name, r.URL, r.Branch}, "\xff")))
	return filepath.Join(root, hex.EncodeToString(hash[:]))
}

func gitCommand(ctx context.Context, directory string, input []byte, args ...string) ([]byte, error) {
	var out bytes.Buffer
	if err := gitStream(ctx, directory, input, &out, args...); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func gitStream(ctx context.Context, directory string, input []byte, stdout io.Writer, args ...string) error {
	return gitRun(ctx, directory, nil, input, stdout, args...)
}

// gitRun is gitStream with additional environment variables.
func gitRun(ctx context.Context, directory string, env []string, input []byte, stdout io.Writer, args ...string) error {
	opts := []string{"-c", "core.hooksPath=/dev/null", "-c", "protocol.allow=never",
		"-c", "protocol.https.allow=always", "-c", "protocol.ssh.allow=always",
		"-c", "http.followRedirects=false", "-c", "gc.auto=0"}
	if directory != "" {
		opts = append(opts, "--git-dir", directory)
	}
	if args[0] == "clone" || args[0] == "fetch" || args[0] == "gc" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, "git", append(opts, args...)...)
	cmd.WaitDelay = 2 * time.Second
	configureGitCancellation(cmd)
	environment, cleanup, err := gitEnvironment(remoteOf(directory, args), "GIT_TERMINAL_PROMPT=0", "GIT_LITERAL_PATHSPECS=1",
		"GIT_ALLOW_PROTOCOL=https:ssh",
		"GIT_SSH_COMMAND=ssh -o BatchMode=yes -o StrictHostKeyChecking=yes -o ForwardAgent=no")
	if err != nil {
		return err
	}
	defer cleanup()
	cmd.Env = append(environment, env...)
	cmd.Stdin = bytes.NewReader(input)
	cmd.Stdout = stdout
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Remote diagnostics can include a credential or a private URL.
		return fmt.Errorf("git %s failed", args[0])
	}
	return nil
}

// partialRemotes names the server of a clone which fetches missing files by
// itself, so that commands which name no address are still known to reach it.
var partialRemotes sync.Map // directory -> URL

// remoteOf is the server which a command can reach.
func remoteOf(directory string, args []string) string {
	for _, a := range args {
		if strings.HasPrefix(a, "https://") || strings.HasPrefix(a, "ssh://") {
			return a
		}
	}
	remote, _ := partialRemotes.Load(directory)
	s, _ := remote.(string)
	return s
}

// gitClone serializes access to one clone directory. The clone is bare, of
// depth one and disposable: it holds the branch tip only and is created again
// from the remote whenever it is lost or stops working.
type gitClone struct {
	update  chan struct{} // one clone, fetch or prune at a time
	objects sync.RWMutex  // readers against removal of objects
	pruned  string        // tip at the last prune, guarded by update
	synced  time.Time     // last successful sync, guarded by update
	failed  time.Time     // last read which could not create the clone, guarded by update
	failure error         // what it found, guarded by update
}

var gitClones sync.Map // directory -> *gitClone

func cloneAt(directory string) *gitClone {
	c, _ := gitClones.LoadOrStore(directory, &gitClone{update: make(chan struct{}, 1)})
	return c.(*gitClone)
}

// lock makes the caller the only one to change the clone: the channel excludes
// this process, the file lock other processes sharing the directory.
func (c *gitClone) lock(ctx context.Context, dir string) (unlock func(), err error) {
	select {
	case c.update <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	release := func() {}
	if err = os.MkdirAll(filepath.Dir(dir), 0700); err == nil {
		release, err = lockCloneFile(ctx, dir+".flock")
	}
	if err != nil {
		<-c.update
		return nil, err
	}
	return func() { release(); <-c.update }, nil
}

func (r RepoConfig) gitReadable(ctx context.Context, dir string) bool {
	_, err := gitCommand(ctx, dir, nil, "cat-file", "-e", "refs/heads/"+r.Branch+"^{tree}")
	return err == nil
}

// sync fetches the branch tip, or clones again if the local copy is missing,
// unreadable or refuses the fetch. A killed fetch leaves lock files behind that
// fail every later one. A failure keeps whatever can still be read. The caller
// holds the clone lock.
func (c *gitClone) sync(ctx context.Context, r RepoConfig, dir string) error {
	// A killed clone leaves its temporary directory behind.
	abandoned, err := filepath.Glob(filepath.Join(filepath.Dir(dir), ".clone-"+filepath.Base(dir)+"-*"))
	if err != nil {
		return err
	}
	for _, tmp := range abandoned {
		if err := os.RemoveAll(tmp); err != nil {
			slog.Warn("abandoned Git clone kept", "repo", r.Name, "error", err)
		}
	}
	var fetchErr error
	if r.gitReadable(ctx, dir) {
		ref := "refs/heads/" + r.Branch
		_, fetchErr = gitCommand(ctx, dir, nil, "fetch", "--depth=1", "--no-tags", "--no-recurse-submodules", "--", r.URL, "+"+ref+":"+ref)
		if fetchErr == nil {
			c.synced = time.Now()
			return nil
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.reclone(ctx, r, dir); err != nil {
		if fetchErr != nil {
			return fetchErr
		}
		return err
	}
	if fetchErr != nil {
		slog.Warn("Git clone replaced after a failed fetch", "repo", r.Name, "error", fetchErr)
	}
	c.synced = time.Now()
	return nil
}

// reclone builds a new clone beside the old one and swaps them. The caller
// holds the clone lock.
func (c *gitClone) reclone(ctx context.Context, r RepoConfig, dir string) error {
	tmp, err := os.MkdirTemp(filepath.Dir(dir), ".clone-"+filepath.Base(dir)+"-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	stage := filepath.Join(tmp, "repo")
	if _, err = gitCommand(ctx, "", nil, "clone", "--bare", "--depth=1", "--no-tags", "--single-branch", "--branch", r.Branch, "--", r.URL, stage); err != nil {
		return fmt.Errorf("%w (the server must support shallow clones over SSH or smart HTTP)", err)
	}
	c.objects.Lock()
	defer c.objects.Unlock()
	if err := os.RemoveAll(dir); err != nil {
		return errors.New("cannot replace the local Git clone")
	}
	if err := os.Rename(stage, dir); err != nil {
		return errors.New("cannot publish the local Git clone")
	}
	c.pruned = ""
	return nil
}

// prune drops superseded commits and files so that the clone keeps no
// history. It must not run while indexing still reads an earlier tip. A clone
// that cannot be pruned, for example after a killed prune, is replaced. The
// caller holds the clone lock.
func (c *gitClone) prune(ctx context.Context, r RepoConfig, dir string) {
	out, err := gitCommand(ctx, dir, nil, "rev-parse", "refs/heads/"+r.Branch)
	tip := strings.TrimSpace(string(out))
	if err != nil || tip == c.pruned {
		return
	}
	c.objects.Lock()
	_, err = gitCommand(ctx, dir, nil, "gc", "--quiet", "--prune=now")
	c.objects.Unlock()
	switch {
	case err == nil:
		c.pruned = tip
	case ctx.Err() == nil:
		slog.Warn("Git clone cleanup failed, cloning again", "repo", r.Name, "error", err)
		if err := c.reclone(ctx, r, dir); err != nil {
			slog.Warn("Git clone cleanup deferred", "repo", r.Name, "error", err)
		}
	}
}

// keepGitClone keeps this instance's clone within one interval of the remote,
// whoever holds the indexing lock and however long a pass takes: each replica
// serves reads from its own clone.
func (idx *Indexer) keepGitClone(ctx context.Context, r RepoConfig) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			timer.Reset(idx.refreshGitClone(ctx, r))
		}
	}
}

// refreshGitClone syncs unless another operation did so within the interval,
// and returns when the clone is next due.
func (idx *Indexer) refreshGitClone(ctx context.Context, r RepoConfig) time.Duration {
	interval := r.ParseInterval()
	dir := r.gitDirectory()
	clone := cloneAt(dir)
	unlock, err := clone.lock(ctx, dir)
	if err == nil {
		defer unlock()
		next := interval - time.Since(clone.synced)
		if next <= 0 || !r.gitReadable(ctx, dir) {
			next, err = interval, clone.sync(ctx, r, dir)
		}
		if err == nil {
			// A pass of this process may still read files of an earlier tip.
			// One starting now lists the tree only after this lock is free.
			if _, reading := idx.reading.Load(r.Name); !reading {
				clone.prune(ctx, r, dir)
			}
			return next
		}
	}
	if ctx.Err() == nil {
		slog.Warn("Git clone refresh failed", "repo", r.Name, "error", err)
	}
	return interval
}

func gitTree(ctx context.Context, r RepoConfig) ([]sourcetree.Entry, error) {
	exclusions, err := sourcetree.NormalizeExclusions(r.Exclude)
	if err != nil {
		return nil, err
	}
	dir := r.gitDirectory()
	clone := cloneAt(dir)
	unlock, err := clone.lock(ctx, dir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := clone.sync(ctx, r, dir); err != nil {
		return nil, err
	}
	clone.prune(ctx, r, dir)
	args := []string{"ls-tree", "-r", "-z", "refs/heads/" + r.Branch, "--"}
	if r.Path != "" && r.Path != "." {
		args = append(args, r.Path)
	}
	list, err := gitCommand(ctx, dir, nil, args...)
	if err != nil {
		return nil, err
	}
	// Git keeps no empty directory, so a configured path without a single
	// entry is not there. Such a listing must not confirm any deletion.
	if len(list) == 0 && r.Path != "" && r.Path != "." {
		return nil, errGitPathAbsent
	}
	entries, err := gitEntries(list)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(entries, func(e sourcetree.Entry) bool { return !r.selects(e.Path, exclusions) }), nil
}

// gitEntries parses ls-tree output and keeps regular files only: symlinks and
// submodules are never read.
func gitEntries(list []byte) ([]sourcetree.Entry, error) {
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
			continue
		}
		result = append(result, sourcetree.Entry{Path: name, Name: path.Base(name), Type: "blob", ID: fields[2], Mode: fields[0]})
	}
	return result, nil
}

// headBuffer keeps the first limit bytes of a stream.
type headBuffer struct {
	data      []byte
	limit     int
	truncated bool
}

func (b *headBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if room := b.limit - len(b.data); n > room {
		p, b.truncated = p[:room], true
	}
	b.data = append(b.data, p...)
	return n, nil
}

// gitBlob reads a complete file and refuses one over the size limit.
func gitBlob(ctx context.Context, dir, object string) ([]byte, error) {
	size, err := gitCommand(ctx, dir, nil, "cat-file", "-s", object)
	if err != nil {
		return nil, err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(size)), 10, 64)
	if err != nil || n < 0 {
		return nil, errors.New("invalid Git object size")
	}
	if n > sourcetree.MaxFileSize {
		return nil, sourcetree.ErrFileTooLarge
	}
	return gitCommand(ctx, dir, nil, "cat-file", "blob", object)
}

// gitCurrent reads a file at the tip of this instance's clone. With a
// revision, the content is returned only if the file still has that blob ID.
func gitCurrent(ctx context.Context, r RepoConfig, name, revision string) (Document, error) {
	dir := r.gitDirectory()
	clone := cloneAt(dir)
	clone.objects.RLock()
	defer clone.objects.RUnlock()
	unavailable := func() (Document, error) {
		if err := ctx.Err(); err != nil {
			return Document{}, err
		}
		return Document{}, errGitUnavailable
	}
	list, err := gitCommand(ctx, dir, nil, "ls-tree", "-z", "refs/heads/"+r.Branch, "--", name)
	if err != nil {
		return unavailable()
	}
	entries, err := gitEntries(list)
	if err != nil {
		return Document{}, err
	}
	if len(entries) != 1 || entries[0].Path != name {
		return Document{}, errGitAbsent
	}
	id := entries[0].ID
	if revision != "" && revision != id {
		return Document{}, errGitChanged
	}
	head := headBuffer{limit: sourcetree.MaxFileSize}
	if err := gitStream(ctx, dir, nil, &head, "cat-file", "blob", id); err != nil {
		return unavailable()
	}
	if head.truncated {
		return Document{Content: head.data, Truncated: true}, nil
	}
	if !matchesGitBlob(head.data, id) {
		return Document{}, errors.New("Git blob revision mismatch")
	}
	return Document{Content: head.data, Revision: id, Pinned: true}, nil
}

// readGitDocument serves the branch tip and creates a clone that is not there
// yet, as on a replica that has just started. A revision that the index
// publishes but this clone lacks means another instance indexed a newer commit,
// so the clone is fetched once before the reference is judged.
func (idx *Indexer) readGitDocument(ctx context.Context, r RepoConfig, name, revision string) (Document, error) {
	exclusions, err := sourcetree.NormalizeExclusions(r.Exclude)
	if err != nil || !r.selects(name, exclusions) {
		return Document{}, errors.New("document outside the configured Git source")
	}
	doc, err := gitCurrent(ctx, r, name, revision)
	if errors.Is(err, errGitUnavailable) && refreshGit(ctx, r, true) == nil {
		doc, err = gitCurrent(ctx, r, name, revision)
	}
	if err == nil || revision == "" {
		return doc, err
	}
	published, lookupErr := idx.gitFileRevision(ctx, r.Name, name)
	if lookupErr != nil {
		return Document{}, lookupErr
	}
	if published == revision {
		if err := refreshGit(ctx, r, false); err != nil {
			return Document{}, errGitUnavailable
		}
		doc, err = gitCurrent(ctx, r, name, revision)
	}
	if errors.Is(err, errGitAbsent) || errors.Is(err, errGitChanged) {
		return Document{}, ErrStaleRevision
	}
	return doc, err
}

// refreshGit syncs the clone for a read; with missingOnly a readable clone is
// left as it is, and a recent failure to create one is reported without another
// attempt. A client that goes away stops waiting for other operations but does
// not interrupt the transfer its read has started.
func refreshGit(ctx context.Context, r RepoConfig, missingOnly bool) error {
	wait, cancel := context.WithTimeout(ctx, gitReadRefreshTimeout)
	defer cancel()
	dir := r.gitDirectory()
	clone := cloneAt(dir)
	unlock, err := clone.lock(wait, dir)
	if err != nil {
		return err
	}
	defer unlock()
	if missingOnly {
		if r.gitReadable(wait, dir) {
			return nil
		}
		if time.Since(clone.failed) < gitFailureMemory {
			return clone.failure
		}
	}
	transfer, stop := context.WithTimeout(context.WithoutCancel(ctx), gitReadRefreshTimeout)
	defer stop()
	err = clone.sync(transfer, r, dir)
	if err != nil && missingOnly {
		if gitRemoteEmpty(context.WithoutCancel(ctx), r) {
			err = errGitRemoteEmpty
		}
		clone.failed, clone.failure = time.Now(), err
	}
	return err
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
