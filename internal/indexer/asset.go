package indexer

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/vibak-mutant/vedasila/internal/sourcetree"
)

// An asset is a file which documents show but which is none of them, such as a
// picture. The configured path and the exclusions of the source apply to it as
// to documents, the extensions do not. Symbolic links and submodules are not
// read.

// AssetSize returns the object of an asset and its size, so that a caller can
// bound what it holds before it reads. Only a Git source has assets.
func (idx *Indexer) AssetSize(ctx context.Context, repo, name string) (id string, size int64, err error) {
	r, ok := idx.FindRepo(repo)
	if !ok || !r.IsGit() {
		return "", 0, ErrDocumentNotFound
	}
	exclusions, err := sourcetree.NormalizeExclusions(r.Exclude)
	if err != nil {
		return "", 0, err
	}
	full, err := r.ResolvePath(name, true)
	selection := r
	selection.Extensions = nil
	if err != nil || full != name || !selection.selects(full, exclusions) {
		return "", 0, ErrDocumentNotFound
	}
	id, size, err = gitAssetSize(ctx, r, full)
	if errors.Is(err, errGitUnavailable) && refreshGit(ctx, r, true) == nil {
		id, size, err = gitAssetSize(ctx, r, full)
	}
	return id, size, err
}

func gitAssetSize(ctx context.Context, r RepoConfig, name string) (string, int64, error) {
	dir := r.gitDirectory()
	clone := cloneAt(dir)
	clone.objects.RLock()
	defer clone.objects.RUnlock()
	list, err := gitCommand(ctx, dir, nil, "ls-tree", "-l", "-z", "refs/heads/"+r.Branch, "--", name)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", 0, ctxErr
		}
		return "", 0, errGitUnavailable
	}
	// One record: mode, type, object and size, a tab and the name.
	header, found, ok := strings.Cut(strings.TrimSuffix(string(list), "\x00"), "\t")
	fields := strings.Fields(header)
	if !ok || found != name || len(fields) != 4 || fields[0] != "100644" && fields[0] != "100755" {
		return "", 0, errGitAbsent
	}
	size, err := strconv.ParseInt(fields[3], 10, 64)
	if err != nil || size < 0 {
		return "", 0, errGitAbsent
	}
	return fields[2], size, nil
}

// ReadAsset returns the content of an object which AssetSize named, of at most
// size bytes. It can be gone when the branch has moved in between.
func (idx *Indexer) ReadAsset(ctx context.Context, repo, id string, size int64) ([]byte, error) {
	r, ok := idx.FindRepo(repo)
	if !ok || !r.IsGit() || size < 0 {
		return nil, ErrDocumentNotFound
	}
	dir := r.gitDirectory()
	clone := cloneAt(dir)
	clone.objects.RLock()
	defer clone.objects.RUnlock()
	out := headBuffer{data: make([]byte, 0, size), limit: int(size)}
	if err := gitStream(ctx, dir, nil, &out, "cat-file", "blob", id); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, errGitUnavailable
	}
	if out.truncated || !matchesGitBlob(out.data, id) {
		return nil, errors.New("Git blob revision mismatch")
	}
	return out.data, nil
}
