package indexer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vibak-mutant/vedasila/internal/metrics"
	"github.com/vibak-mutant/vedasila/internal/sourcetree"
)

// Signature is the identity recorded as author and committer of server commits.
type Signature struct{ Name, Email string }

// DefaultCommitAuthor signs commits unless another identity is configured.
var DefaultCommitAuthor = Signature{Name: "VedaSila", Email: "vedasila@localhost"}

// Writes to a Git source: three on a whole file and two on a section of
// it.
const (
	GitCreate = "create"
	GitUpdate = "update"
	GitDelete = "delete"
	GitPatch  = "patch"
	GitInsert = "insert"
)

// GitChange adds, replaces, edits or removes one file.
type GitChange struct {
	Op       string
	Path     string // repository-relative, as resolved for reads
	Content  string // create and update
	Revision string // blob ID the caller saw: update and delete
	Message  string
	// Edit makes a section edit: it returns the new content of the file as it
	// is now, and is called again when the branch moves. No revision is used.
	Edit func(current string) (string, error)
}

// GitWritten identifies what a confirmed write put into the branch.
type GitWritten struct {
	Commit   string // empty if only the content could be confirmed
	Revision string // blob ID of the file, empty after a delete
}

// ErrWriteUnknown reports a push that may or may not have reached the branch.
var ErrWriteUnknown = errors.New("write outcome unknown")

// ErrEditRefused marks an error returned by GitChange.Edit. Its text can quote
// the document.
var ErrEditRefused = errors.New("section edit refused")

// Outcomes of a write, as counted by mcp_kb_git_writes_total.
const (
	outcomeOK       = "ok"
	outcomeRefused  = "refused"  // the request itself cannot be carried out
	outcomeConflict = "conflict" // the branch does not hold what the caller expects
	outcomeRejected = "rejected" // the Git server did not accept the push
	outcomeUnknown  = "unknown"
	outcomeError    = "error"
)

type writeError struct {
	outcome, message string
	unverified       bool  // a failure after a push that the branch could not be read for
	edit             error // what GitChange.Edit returned
}

func (e *writeError) Error() string { return e.message }

func (e *writeError) Unwrap() error { return e.edit }

func (e *writeError) Is(target error) bool {
	return target == ErrWriteUnknown && e.outcome == outcomeUnknown || target == ErrEditRefused && e.edit != nil
}

func writeFailure(outcome, format string, args ...any) error {
	return &writeError{outcome: outcome, message: fmt.Sprintf(format, args...)}
}

// WriteOutcome names the result of WriteGit for logs and metrics.
func WriteOutcome(err error) string {
	var failure *writeError
	switch {
	case err == nil:
		return outcomeOK
	case errors.As(err, &failure):
		return failure.outcome
	}
	return outcomeError
}

// A write gives up after the branch moved ahead of pushAttempts pushes. With
// Workspaces, where clients share a branch, only moves which changed its file
// count, and maxPushes and the timeout bound the others.
const (
	pushAttempts = 3
	maxPushes    = 12
)

// A write, including the check of its outcome, ends within the timeout. The
// reserve is kept from the clone and push for that check.
var (
	gitWriteTimeout       = time.Minute
	gitWriteVerifyReserve = 20 * time.Second
)

// WriteGit commits one file change on the branch tip and pushes it, never by
// force. An update or delete is never made over a change of the same file since
// the caller read it; a section edit is applied to the file as it is, again
// after each move of the branch. Errors carry no diagnostics of the remote.
func (idx *Indexer) WriteGit(ctx context.Context, r RepoConfig, change GitChange) (written GitWritten, err error) {
	defer func() { metrics.GitWrites.WithLabelValues(r.Name, change.Op, WriteOutcome(err)).Inc() }()
	if err := r.checkChange(change); err != nil {
		return GitWritten{}, err
	}
	deadline := time.Now().Add(gitWriteTimeout)
	dir := r.gitDirectory()

	// One write at a time per clone directory and per branch of a repository,
	// in this process and in others that share the cache. Reads and polling are
	// not held up: a write works in a clone of its own.
	wait, stopWaiting := context.WithDeadline(ctx, deadline)
	defer stopWaiting()
	unlock, err := r.lockWrites(wait, dir)
	switch {
	case wait.Err() != nil:
		if err == nil {
			unlock()
		}
		return GitWritten{}, writeFailure(outcomeError, "the write did not start, another one was still running — nothing was committed")
	case err != nil:
		slog.Warn("Git write lock failed", "repo", r.Name, "error", err)
		return GitWritten{}, writeFailure(outcomeError, "cannot prepare the write — nothing was committed")
	}
	// A write that has started is finished and checked even if the client
	// that asked for it goes away.
	run, stop := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer stop()
	written, err = idx.writeLocked(run, r, change, deadline)
	unlock()

	// Let this instance read the branch as it is now: its own change, or the
	// one that made it fail. Every push without a reply ends in one of these.
	// A section edit is also refused on content this instance may not have
	// read yet, and a write that could not be verified is left to the caller
	// to check.
	var failure *writeError
	switch outcome := WriteOutcome(err); {
	case outcome != outcomeError && (outcome != outcomeRefused || change.Edit != nil),
		errors.As(err, &failure) && failure.unverified:
		if syncErr := syncWithin(run, r, dir); syncErr != nil {
			slog.Warn("Git clone refresh after a write failed", "repo", r.Name, "error", syncErr)
		}
	}
	return written, err
}

// lockWrites queues the writes of this source, and then those of every source
// on the same branch, which would otherwise race for the push. Replicas with
// caches of their own still do, and retry. Every source takes the locks in this
// order.
func (r RepoConfig) lockWrites(ctx context.Context, dir string) (unlock func(), err error) {
	source := dir + ".write"
	unlockSource, err := cloneAt(source).lock(ctx, source)
	if err != nil {
		return nil, err
	}
	hash := sha256.Sum256([]byte(r.gitKey() + "\xff" + r.Branch))
	branch := filepath.Join(filepath.Dir(dir), "branch-"+hex.EncodeToString(hash[:])+".write")
	unlockBranch, err := cloneAt(branch).lock(ctx, branch)
	if err != nil {
		unlockSource()
		return nil, err
	}
	return func() { unlockBranch(); unlockSource() }, nil
}

// syncWithin brings the clone that serves reads up to date before the deadline.
func syncWithin(ctx context.Context, r RepoConfig, dir string) error {
	clone := cloneAt(dir)
	unlock, err := clone.lock(ctx, dir)
	if err != nil {
		return err
	}
	defer unlock()
	return clone.sync(ctx, r, dir)
}

// checkChange refuses what reads would not serve afterwards.
func (r RepoConfig) checkChange(change GitChange) error {
	exclusions, err := sourcetree.NormalizeExclusions(r.Exclude)
	if err != nil || !writablePath(change.Path) || !r.selects(change.Path, exclusions) {
		return writeFailure(outcomeRefused, "path %q is outside the files this repository allows", change.Path)
	}
	if len(change.Content) > sourcetree.MaxFileSize {
		return writeFailure(outcomeRefused, "content exceeds the size limit of %d bytes", sourcetree.MaxFileSize)
	}
	if change.Edit == nil && change.Op != GitCreate && change.Revision == "" {
		return writeFailure(outcomeRefused, "expected_revision is required")
	}
	return nil
}

// writablePath accepts a clean repository-relative file path outside Git's own
// directory.
func writablePath(name string) bool {
	if name == "" || name == "." || path.Clean(name) != name || path.IsAbs(name) || strings.ContainsRune(name, 0) {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == ".." || strings.EqualFold(part, ".git") {
			return false
		}
	}
	return true
}

// gitWrite is the private clone of one write: depth one, without file contents
// where the server supports partial clones.
type gitWrite struct {
	r          RepoConfig
	tmp, clone string
}

// writeLocked runs under the write lock of the clone directory.
func (idx *Indexer) writeLocked(ctx context.Context, r RepoConfig, change GitChange, deadline time.Time) (GitWritten, error) {
	dir := r.gitDirectory()
	root, prefix := filepath.Dir(dir), ".write-"+filepath.Base(dir)+"-"
	// Only the lock holder has such a directory, so any found here belonged
	// to a killed process.
	abandoned, err := filepath.Glob(filepath.Join(root, prefix+"*"))
	if err != nil {
		return GitWritten{}, writeFailure(outcomeError, "cannot prepare the write — nothing was committed")
	}
	for _, tmp := range abandoned {
		if err := os.RemoveAll(tmp); err != nil {
			slog.Warn("abandoned Git write directory kept", "repo", r.Name, "error", err)
		}
	}
	tmp, err := os.MkdirTemp(root, prefix)
	if err != nil {
		return GitWritten{}, writeFailure(outcomeError, "cannot prepare the write — nothing was committed")
	}
	defer os.RemoveAll(tmp)
	w := gitWrite{r: r, tmp: tmp, clone: filepath.Join(tmp, "repo")}
	partialRemotes.Store(w.clone, r.URL)
	defer partialRemotes.Delete(w.clone)

	// Clone and push share what the deadline leaves after the check.
	phase, stop := context.WithDeadline(ctx, deadline.Add(-gitWriteVerifyReserve))
	defer stop()
	if _, err := gitCommand(phase, "", nil, "clone", "--bare", "--depth=1", "--no-tags", "--single-branch", "--filter=blob:none",
		"--branch", r.Branch, "--", r.URL, w.clone); err != nil {
		return GitWritten{}, writeFailure(outcomeError, "cannot read the branch from the Git server — nothing was committed")
	}
	author := idx.CommitAuthor
	if author == (Signature{}) {
		author = DefaultCommitAuthor
	}
	return w.apply(phase, ctx, change, author)
}

// apply commits and pushes, again on a newer tip while the server refuses the
// push only because other files changed.
func (w gitWrite) apply(phase, verify context.Context, change GitChange, author Signature) (GitWritten, error) {
	unprepared := writeFailure(outcomeError, "cannot prepare the commit — nothing was committed")
	tip, err := w.tip(phase)
	if err != nil {
		return GitWritten{}, unprepared
	}
	mode, revision, err := w.prepare(phase, tip, change)
	if err != nil {
		return GitWritten{}, err
	}
	if change.Op == GitUpdate {
		if err := w.checkUpdate(phase, change, revision); err != nil {
			return GitWritten{}, err
		}
	}
	contested := 0 // lost pushes that count, see pushAttempts
	for attempt := 1; ; attempt++ {
		commit, err := w.commit(phase, tip, mode, revision, change, author)
		if err != nil {
			return GitWritten{}, unprepared
		}
		if phase.Err() != nil {
			return GitWritten{}, writeFailure(outcomeError, "the write ran out of time before the push — nothing was committed")
		}
		result := w.push(phase, commit)
		if result == pushAccepted {
			return GitWritten{Commit: commit, Revision: revision}, nil
		}
		// Whatever was reported, the branch itself tells what happened.
		if result == pushUnanswered {
			now, readErr := w.fetch(verify, false)
			switch {
			case readErr != nil:
				return GitWritten{}, writeFailure(outcomeUnknown, "write outcome unknown: the push of %s was not confirmed and the branch cannot be read — check the document before retrying", change.Path)
			case now == commit:
				return GitWritten{Commit: commit, Revision: revision}, nil
			case w.holds(verify, now, change.Path, revision):
				return GitWritten{Revision: revision}, nil
			case phase.Err() != nil:
				return GitWritten{}, writeFailure(outcomeUnknown, "write outcome unknown: the push did not finish in time and %s is not changed yet, but the server may still apply it — check the document before retrying", change.Path)
			case now != tip:
				// The commit may have landed and been overwritten since.
				return GitWritten{}, writeFailure(outcomeUnknown, "write outcome unknown: the push of %s was not confirmed and the branch has moved without holding the change — check the document and the branch history before retrying", change.Path)
			}
			return GitWritten{}, writeFailure(outcomeRejected, "the push failed and the change is not in the branch — check that the key or token has write access, then read the document again before retrying")
		}
		// Asking where the branch is transfers nothing: after a fetch of the
		// tip alone, its history could not be fetched any more.
		now, readErr := w.remoteTip(verify)
		switch {
		case readErr != nil && change.Edit != nil:
			return GitWritten{}, writeFailure(outcomeUnknown, "write outcome unknown: the push of %s was reported as rejected and the branch cannot be read — check the document and the branch history before retrying", change.Path)
		case readErr != nil:
			// The push may have been applied all the same, but a file write
			// that is repeated cannot add text twice: it has failed.
			return GitWritten{}, &writeError{outcome: outcomeError, unverified: true,
				message: fmt.Sprintf("the write failed: the push of %s was reported as rejected and the branch cannot be read — check the document before retrying", change.Path)}
		case now == tip:
			return GitWritten{}, writeFailure(outcomeRejected, "the Git server refused the push — check write access of the key or token, branch protection and server hooks; nothing was committed")
		}
		// The server may have applied the push it reported as rejected. Judged
		// by the files alone, the write would be refused as a conflict, or an
		// edit made a second time.
		unsearched := writeFailure(outcomeUnknown, "write outcome unknown: the push of %s was reported as rejected and the branch history cannot be searched for it — check the document and the branch history before retrying", change.Path)
		// Replicas that keep meeting on the branch must not stay in step.
		if attempt > 1 {
			pause(phase, rand.N(time.Duration(attempt)*50*time.Millisecond))
		}
		if now, err = w.fetch(verify, true); err != nil {
			return GitWritten{}, unsearched
		}
		switch applied, err := w.contains(verify, now, commit); {
		case err != nil:
			return GitWritten{}, unsearched
		case applied:
			return GitWritten{Commit: commit, Revision: revision}, nil
		}
		slog.Info("branch moved during a Git write", "repo", w.r.Name, "path", change.Path, "attempt", attempt)
		if !w.r.Isolated() || w.fileChanged(phase, tip, now, change.Path) {
			contested++
		}
		tip = now
		if mode, revision, err = w.prepare(phase, tip, change); err != nil {
			return GitWritten{}, err
		}
		if contested == pushAttempts || attempt == maxPushes {
			return GitWritten{}, writeFailure(outcomeConflict, "the branch kept moving, gave up after %d attempts — nothing was committed", attempt)
		}
	}
}

func pause(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// fileChanged compares the file in two commits. A failure counts as a change,
// which only makes the write give up earlier.
func (w gitWrite) fileChanged(ctx context.Context, before, after, name string) bool {
	oldMode, _, oldID, oldErr := w.entry(ctx, before, name)
	newMode, _, newID, newErr := w.entry(ctx, after, name)
	return oldErr != nil || newErr != nil || oldMode != newMode || oldID != newID
}

func (w gitWrite) tip(ctx context.Context) (string, error) {
	out, err := gitCommand(ctx, w.clone, nil, "rev-parse", "--verify", "refs/heads/"+w.r.Branch)
	return strings.TrimSpace(string(out)), err
}

// remoteTip returns the commit the branch is at on the server.
func (w gitWrite) remoteTip(ctx context.Context) (string, error) {
	ref := "refs/heads/" + w.r.Branch
	out, err := gitCommand(ctx, w.clone, nil, "ls-remote", "origin", ref)
	if err != nil {
		return "", err
	}
	// The pattern also matches longer names that end in it.
	for line := range strings.SplitSeq(string(out), "\n") {
		if id, name, _ := strings.Cut(line, "\t"); name == ref {
			return id, nil
		}
	}
	return "", errors.New("branch not found")
}

// fetch reads the branch tip again. With history it also brings every commit
// added since the earlier tip, instead of the tip alone.
func (w gitWrite) fetch(ctx context.Context, history bool) (string, error) {
	ref := "refs/heads/" + w.r.Branch
	args := []string{"fetch", "--no-tags", "--no-recurse-submodules", "--filter=blob:none"}
	if !history {
		args = append(args, "--depth=1")
	}
	if _, err := gitCommand(ctx, w.clone, nil, append(args, "origin", "+"+ref+":"+ref)...); err != nil {
		return "", err
	}
	return w.tip(ctx)
}

// contains reports whether commit is in the history of tip. An error means
// that the search failed, not that the commit is absent.
func (w gitWrite) contains(ctx context.Context, tip, commit string) (bool, error) {
	// Lists nothing when tip reaches the commit. Unlike merge-base
	// --is-ancestor, its exit status does not carry the answer.
	out, err := gitCommand(ctx, w.clone, nil, "rev-list", "--max-count=1", commit, "^"+tip)
	return err == nil && len(out) == 0, err
}

// entry returns the tree entry at name, of any type, or empty strings.
func (w gitWrite) entry(ctx context.Context, commit, name string) (mode, kind, id string, err error) {
	out, err := gitCommand(ctx, w.clone, nil, "ls-tree", "-z", commit, "--", name)
	if err != nil {
		return "", "", "", err
	}
	header, found, _ := strings.Cut(strings.TrimSuffix(string(out), "\x00"), "\t")
	if header == "" {
		return "", "", "", nil
	}
	fields := strings.Fields(header)
	if found != name || len(fields) != 3 {
		return "", "", "", errors.New("unexpected tree record")
	}
	return fields[0], fields[1], fields[2], nil
}

// prepare checks the change against the tip and returns the mode and blob ID
// the file gets. A section edit is made on the content found there.
func (w gitWrite) prepare(ctx context.Context, tip string, change GitChange) (mode, revision string, err error) {
	mode, id, err := w.check(ctx, tip, change)
	if err != nil || change.Op == GitDelete {
		return mode, "", err
	}
	content := change.Content
	if change.Edit != nil {
		if content, err = w.edit(ctx, id, change); err != nil {
			return "", "", err
		}
	}
	out, err := gitCommand(ctx, w.clone, []byte(content), "hash-object", "-w", "--stdin")
	if err != nil {
		return "", "", writeFailure(outcomeError, "cannot prepare the commit — nothing was committed")
	}
	if revision = strings.TrimSpace(string(out)); change.Edit != nil && revision == id {
		return "", "", writeFailure(outcomeRefused, "no changes made")
	}
	return mode, revision, nil
}

// edit returns what change.Edit makes of the blob id. A partial clone fetches
// this one file.
func (w gitWrite) edit(ctx context.Context, id string, change GitChange) (string, error) {
	current, err := gitBlob(ctx, w.clone, id)
	switch {
	case errors.Is(err, sourcetree.ErrFileTooLarge):
		return "", writeFailure(outcomeRefused, "%s exceeds the size limit of %d bytes: section edits need the whole file — nothing was committed", change.Path, sourcetree.MaxFileSize)
	case err != nil:
		return "", writeFailure(outcomeError, "cannot inspect the file — nothing was committed")
	}
	content, err := change.Edit(string(current))
	if err != nil {
		return "", &writeError{outcome: outcomeRefused, message: err.Error(), edit: err}
	}
	if len(content) > sourcetree.MaxFileSize {
		return "", writeFailure(outcomeRefused, "the edit would grow %s over the size limit of %d bytes — nothing was committed", change.Path, sourcetree.MaxFileSize)
	}
	return content, nil
}

// check decides whether the change applies to the tip and returns the mode the
// file gets and the blob ID it has. Symlinks and submodules are never written
// or written through.
func (w gitWrite) check(ctx context.Context, tip string, change GitChange) (string, string, error) {
	unreadable := writeFailure(outcomeError, "cannot inspect the branch — nothing was committed")
	for i, c := range change.Path {
		if c != '/' {
			continue
		}
		_, kind, _, err := w.entry(ctx, tip, change.Path[:i])
		if err != nil {
			return "", "", unreadable
		}
		if kind != "" && kind != "tree" {
			return "", "", writeFailure(outcomeRefused, "invalid path %q: %q is not a directory", change.Path, change.Path[:i])
		}
	}
	mode, _, id, err := w.entry(ctx, tip, change.Path)
	switch {
	case err != nil:
		return "", "", unreadable
	case change.Op == GitCreate && id != "":
		return "", "", writeFailure(outcomeConflict, "file already exists: %s — use update_document instead; nothing was committed", change.Path)
	case change.Op == GitCreate:
		return "100644", "", nil
	case id == "":
		return "", "", writeFailure(outcomeConflict, "file not found: %s — nothing was committed", change.Path)
	case mode != "100644" && mode != "100755":
		return "", "", writeFailure(outcomeRefused, "%s is not a regular file", change.Path)
	case change.Edit == nil && id != change.Revision:
		return "", "", writeFailure(outcomeConflict, "file %s changed since you read it (current revision is %s, you sent %s) — re-read it with get_document and reapply your change; nothing was committed", change.Path, id, change.Revision)
	}
	return mode, id, nil
}

// checkUpdate refuses an update that changes nothing, and that of a file that
// get_document can only show in part.
func (w gitWrite) checkUpdate(ctx context.Context, change GitChange, revision string) error {
	if revision == change.Revision {
		return writeFailure(outcomeRefused, "no changes made")
	}
	// A partial clone fetches this one file to learn its size.
	out, err := gitCommand(ctx, w.clone, nil, "cat-file", "-s", change.Revision)
	if err != nil {
		return writeFailure(outcomeError, "cannot inspect the file — nothing was committed")
	}
	if size, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64); err != nil || size > sourcetree.MaxFileSize {
		return writeFailure(outcomeRefused, "%s exceeds the size limit of %d bytes and cannot be edited", change.Path, sourcetree.MaxFileSize)
	}
	return nil
}

// commit builds the tip with the one change and returns the new commit.
func (w gitWrite) commit(ctx context.Context, tip, mode, revision string, change GitChange, author Signature) (string, error) {
	index := filepath.Join(w.tmp, "index")
	if err := os.RemoveAll(index); err != nil {
		return "", err
	}
	env := []string{"GIT_INDEX_FILE=" + index,
		"GIT_AUTHOR_NAME=" + author.Name, "GIT_AUTHOR_EMAIL=" + author.Email,
		"GIT_COMMITTER_NAME=" + author.Name, "GIT_COMMITTER_EMAIL=" + author.Email}
	run := func(input string, args ...string) (string, error) {
		var out bytes.Buffer
		err := gitRun(ctx, w.clone, env, []byte(input), &out, args...)
		return strings.TrimSpace(out.String()), err
	}
	record := mode + " " + revision + "\t" + change.Path + "\x00"
	if change.Op == GitDelete {
		record = "0 " + strings.Repeat("0", len(tip)) + "\t" + change.Path + "\x00"
	}
	if _, err := run("", "read-tree", tip); err != nil {
		return "", err
	}
	if _, err := run(record, "update-index", "-z", "--index-info"); err != nil {
		return "", err
	}
	// Unchanged files are not in a partial clone.
	tree, err := run("", "write-tree", "--missing-ok")
	if err != nil {
		return "", err
	}
	return run(change.Message+"\n", "commit-tree", tree, "-p", tip, "-F", "-")
}

type pushResult int

const (
	pushAccepted   pushResult = iota
	pushRejected              // reported as not applied, which a server can get wrong
	pushUnanswered            // no verdict on the branch: it may have been applied
)

// push offers the commit as a plain fast-forward and reads the verdict from the
// porcelain report. Everything else the remote says is dropped.
func (w gitWrite) push(ctx context.Context, commit string) pushResult {
	ref := "refs/heads/" + w.r.Branch
	var out bytes.Buffer
	err := gitStream(ctx, w.clone, nil, &out, "push", "--porcelain", "--no-verify", "--no-follow-tags", "--", w.r.URL, commit+":"+ref)
	for line := range strings.SplitSeq(out.String(), "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) < 3 || !strings.HasSuffix(fields[1], ":"+ref) {
			continue
		}
		switch {
		case fields[0] == " ":
			return pushAccepted
		case fields[0] == "!" && (strings.HasPrefix(fields[2], "[rejected]") || strings.HasPrefix(fields[2], "[remote rejected]")):
			return pushRejected
		}
	}
	if err != nil {
		slog.Warn("Git push got no verdict", "repo", w.r.Name, "error", err)
	}
	return pushUnanswered
}

// holds reports whether the branch already has the wanted state of the file.
func (w gitWrite) holds(ctx context.Context, commit, name, revision string) bool {
	_, _, id, err := w.entry(ctx, commit, name)
	return err == nil && id == revision
}
