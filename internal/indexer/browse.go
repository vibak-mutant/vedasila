package indexer

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/vibak-mutant/vedasila/internal/sourcetree"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// File is one document a reader can open: its path as ReadDocument accepts it
// and an identity of its content.
type File struct {
	Path string
	ID   string
}

// ErrDocumentNotFound reports a path at which a source has no document.
var ErrDocumentNotFound = errors.New("document not found")

// BrowseFiles lists the documents of a source in path order. A Git source is
// listed from this instance's clone, without a transfer unless the clone is
// missing, and under the same selection as reads and indexing: the configured
// path, extensions and exclusions, regular files only. A repository without a
// commit has no documents, while a configured path or a branch which is not
// there is an error.
func (idx *Indexer) BrowseFiles(ctx context.Context, repo string) ([]File, error) {
	r, ok := idx.FindRepo(repo)
	if !ok {
		return nil, fmt.Errorf("unknown repo: %s", repo)
	}
	if r.IsAtlas() {
		docs, err := idx.atlasDocuments(ctx, r, "")
		if err != nil {
			return nil, err
		}
		files := make([]File, 0, len(docs.docs))
		for _, name := range slices.Sorted(maps.Keys(docs.docs)) {
			files = append(files, File{Path: name, ID: GitBlobID([]byte(docs.docs[name]), 40)})
		}
		return files, nil
	}
	files, err := gitBrowse(ctx, r)
	if errors.Is(err, errGitUnavailable) {
		switch refreshed := refreshGit(ctx, r, true); {
		case refreshed == nil:
			files, err = gitBrowse(ctx, r)
		case errors.Is(refreshed, errGitRemoteEmpty):
			return []File{}, nil
		}
	}
	return files, err
}

// gitRemoteEmpty asks a remote which gives no clone whether it has any ref. A
// server which does not answer says nothing about its content.
func gitRemoteEmpty(ctx context.Context, r RepoConfig) bool {
	ctx, cancel := context.WithTimeout(ctx, gitReadRefreshTimeout)
	defer cancel()
	refs, err := gitCommand(ctx, "", nil, "ls-remote", "--", r.URL)
	return err == nil && len(bytes.TrimSpace(refs)) == 0
}

func gitBrowse(ctx context.Context, r RepoConfig) ([]File, error) {
	exclusions, err := sourcetree.NormalizeExclusions(r.Exclude)
	if err != nil {
		return nil, err
	}
	dir := r.gitDirectory()
	clone := cloneAt(dir)
	clone.objects.RLock()
	defer clone.objects.RUnlock()
	args := []string{"ls-tree", "-r", "-z", "refs/heads/" + r.Branch, "--"}
	if r.Path != "" && r.Path != "." {
		args = append(args, r.Path)
	}
	list, err := gitCommand(ctx, dir, nil, args...)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, errGitUnavailable
	}
	if len(list) == 0 && r.Path != "" && r.Path != "." {
		return nil, errGitPathAbsent
	}
	entries, err := gitEntries(list)
	if err != nil {
		return nil, err
	}
	files := make([]File, 0, len(entries))
	for _, e := range entries {
		if r.selects(e.Path, exclusions) {
			files = append(files, File{Path: e.Path, ID: e.ID})
		}
	}
	return files, nil
}

// FileHeads returns the first limit bytes of listed files, keyed by File.ID. A
// file that changed or went since the listing may be missing from the result.
// With an error the result holds the files which were read before it.
func (idx *Indexer) FileHeads(ctx context.Context, repo string, files []File, limit int) (map[string][]byte, error) {
	r, ok := idx.FindRepo(repo)
	if !ok {
		return nil, fmt.Errorf("unknown repo: %s", repo)
	}
	if len(files) == 0 {
		return map[string][]byte{}, nil
	}
	if r.IsAtlas() {
		docs, err := idx.atlasDocuments(ctx, r, "")
		if err != nil {
			return nil, err
		}
		heads := make(map[string][]byte, len(files))
		for _, f := range files {
			body, found := docs.docs[f.Path]
			if found && GitBlobID([]byte(body), 40) == f.ID {
				heads[f.ID] = []byte(body[:min(len(body), limit)])
			}
		}
		return heads, nil
	}
	ids := make([]string, len(files))
	for i, f := range files {
		ids[i] = f.ID
	}
	dir := r.gitDirectory()
	clone := cloneAt(dir)
	clone.objects.RLock()
	defer clone.objects.RUnlock()
	return gitHeads(ctx, dir, ids, limit)
}

// gitHeads streams the objects of one cat-file process and keeps their heads.
func gitHeads(ctx context.Context, dir string, ids []string, limit int) (map[string][]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reader, writer := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := gitStream(ctx, dir, []byte(strings.Join(ids, "\n")+"\n"), writer, "cat-file", "--batch")
		writer.CloseWithError(err)
		done <- err
	}()
	heads, parseErr := readBatch(bufio.NewReader(reader), limit)
	reader.CloseWithError(io.ErrClosedPipe)
	if parseErr != nil {
		cancel()
	}
	if err := <-done; err != nil || parseErr != nil {
		return heads, errGitUnavailable
	}
	return heads, nil
}

// readBatch parses the output of git cat-file --batch. With an error it returns
// the records which were complete.
func readBatch(r *bufio.Reader, limit int) (map[string][]byte, error) {
	heads := make(map[string][]byte)
	for {
		header, err := r.ReadString('\n')
		if err == io.EOF && header == "" {
			return heads, nil
		}
		if err != nil {
			return heads, err
		}
		fields := strings.Fields(header)
		if len(fields) == 2 && fields[1] == "missing" {
			continue
		}
		if len(fields) != 3 {
			return heads, errors.New("invalid git batch record")
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size < 0 {
			return heads, errors.New("invalid git batch size")
		}
		var head bytes.Buffer
		if _, err := io.CopyN(&head, r, min(size, int64(limit))); err != nil {
			return heads, err
		}
		// The rest of the object and the line break that ends the record.
		if _, err := io.CopyN(io.Discard, r, size-int64(head.Len())+1); err != nil {
			return heads, err
		}
		heads[fields[0]] = head.Bytes()
	}
}

// FirstPassPending reports a source that no instance has polled successfully
// and whose first pass in this process has not ended yet. A failed pass ends
// the wait too: a single bad file must not hide the rest of a source.
func (idx *Indexer) FirstPassPending(ctx context.Context, repo string) bool {
	if _, done := idx.passed.Load(repo); done {
		return false
	}
	// An earlier success may be that of another client under the same name.
	if r, ok := idx.FindRepo(repo); ok && idx.claimPending(r) {
		return true
	}
	if st, ok := idx.store.(store.SourcePollReader); ok {
		if state, err := st.ReadSourcePoll(ctx, repo); err == nil && !state.LastSuccess.IsZero() {
			idx.passed.Store(repo, true)
			return false
		}
	}
	return true
}
