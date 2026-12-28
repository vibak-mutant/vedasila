package indexer

import (
	"context"
	"errors"
	"path"
	"strconv"
	"strings"

	"github.com/vibak-mutant/vedasila/internal/sourcetree"
)

// MkDocsFile is the configuration file of MkDocs which belongs to the
// documents of a source. ReadAsset reads it by its identity and size.
type MkDocsFile struct {
	Path string // from the repository root
	ID   string
	Size int64
}

// The names MkDocs looks for by itself, in the order it does.
var mkdocsNames = []string{"mkdocs.yml", "mkdocs.yaml"}

// MkDocsFile finds the mkdocs.yml or mkdocs.yaml in the configured path of a
// Git source or the nearest folder above it, up to the directory of the client.
// The file of a shared repository or of another client does not apply. MkDocs
// keeps its file beside the folder of the documents, not in it. This is the one file which is read from
// outside the configured path. The exclusions apply to it, the extensions do
// not, and it has to be a regular file. ErrDocumentNotFound says that there is
// none.
func (idx *Indexer) MkDocsFile(ctx context.Context, repo string) (MkDocsFile, error) {
	r, ok := idx.FindRepo(repo)
	if !ok || !r.IsGit() {
		return MkDocsFile{}, ErrDocumentNotFound
	}
	exclusions, err := sourcetree.NormalizeExclusions(r.Exclude)
	if err != nil {
		return MkDocsFile{}, err
	}
	var candidates []string
	dir := path.Clean(r.Path) // "." for an unset path
	for {
		for _, name := range mkdocsNames {
			if candidate := path.Join(dir, name); !sourcetree.IsExcluded(candidate, exclusions) {
				candidates = append(candidates, candidate)
			}
		}
		if dir == "." || dir == "/" || dir == r.ClientRoot {
			break
		}
		dir = path.Dir(dir)
	}
	if len(candidates) == 0 {
		return MkDocsFile{}, ErrDocumentNotFound
	}
	file, err := gitFirstFile(ctx, r, candidates)
	if errors.Is(err, errGitUnavailable) && refreshGit(ctx, r, true) == nil {
		file, err = gitFirstFile(ctx, r, candidates)
	}
	return file, err
}

// gitFirstFile returns the first of the names which is a regular file.
func gitFirstFile(ctx context.Context, r RepoConfig, names []string) (MkDocsFile, error) {
	dir := r.gitDirectory()
	clone := cloneAt(dir)
	clone.objects.RLock()
	defer clone.objects.RUnlock()
	args := append([]string{"ls-tree", "-l", "-z", "refs/heads/" + r.Branch, "--"}, names...)
	list, err := gitCommand(ctx, dir, nil, args...)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return MkDocsFile{}, ctxErr
		}
		return MkDocsFile{}, errGitUnavailable
	}
	found := make(map[string]MkDocsFile, len(names))
	// Each record: mode, type, object and size, a tab and the name.
	for _, record := range strings.Split(string(list), "\x00") {
		header, name, ok := strings.Cut(record, "\t")
		fields := strings.Fields(header)
		if !ok || len(fields) != 4 || fields[0] != "100644" && fields[0] != "100755" {
			continue
		}
		size, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil || size < 0 {
			continue
		}
		found[name] = MkDocsFile{Path: name, ID: fields[2], Size: size}
	}
	for _, name := range names {
		if file, ok := found[name]; ok {
			return file, nil
		}
	}
	return MkDocsFile{}, ErrDocumentNotFound
}
