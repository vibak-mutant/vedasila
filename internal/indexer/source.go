package indexer

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/vibak-mutant/vedasila/internal/sourcetree"
)

// Document identifies the bytes actually read. Revision names the content and
// is the precondition of a file update or delete, whether it comes from a read
// or a search result. An incomplete preview carries none.
type Document struct {
	Content   []byte
	Revision  string
	Truncated bool
	Pinned    bool
}

type documentReader func(context.Context, RepoConfig, string, string) (Document, error)

type sourceAdapter interface {
	read(context.Context, RepoConfig, string, string) (Document, error)
	sync(context.Context, *Indexer, RepoConfig, bool) Result
}

// A listing is authoritative only when complete, including an empty tree.
// Readers must compute the revision from the bytes or an immutable snapshot.
type fileSource struct {
	list func(context.Context, RepoConfig) ([]sourcetree.Entry, error)
	documentReader
	// Set by sources that can read a listed object directly from a snapshot.
	blob func(context.Context, RepoConfig, string) ([]byte, error)
}

func (s fileSource) read(ctx context.Context, r RepoConfig, name, revision string) (Document, error) {
	return s.documentReader(ctx, r, name, revision)
}

func (s fileSource) sync(ctx context.Context, idx *Indexer, r RepoConfig, force bool) Result {
	return idx.syncFiles(ctx, r, s, force)
}

type atlasSource struct{ idx *Indexer }

func (a atlasSource) read(ctx context.Context, r RepoConfig, name, revision string) (Document, error) {
	docs, err := a.idx.atlasDocuments(ctx, r, revision)
	if err != nil {
		return Document{}, err
	}
	body, ok := docs.docs[name]
	if !ok {
		return Document{}, fmt.Errorf("%w: atlas document %q in repo %q", ErrDocumentNotFound, name, r.Name)
	}
	return Document{Content: []byte(body), Revision: docs.contentHash}, nil
}
func (a atlasSource) sync(ctx context.Context, idx *Indexer, r RepoConfig, force bool) Result {
	return idx.indexAtlas(ctx, r, force)
}

// Registration also declares whether all documents share a snapshot identity.
// Only the installer changes the registry, before workers start.
type sourceDefinition struct {
	open         func(*Indexer) sourceAdapter
	snapshotName string
}

func sourceRegistry() map[string]sourceDefinition {
	return map[string]sourceDefinition{
		"git":       {open: cloneSource},
		"atlas_api": {open: func(idx *Indexer) sourceAdapter { return atlasSource{idx} }, snapshotName: "Atlas"},
	}
}

func cloneSource(idx *Indexer) sourceAdapter {
	return fileSource{
		list:           gitTree,
		documentReader: idx.readGitDocument,
		blob: func(ctx context.Context, r RepoConfig, id string) ([]byte, error) {
			return gitBlob(ctx, r.gitDirectory(), id)
		},
	}
}

// UsesSnapshot identifies sources whose paths and revisions belong to one
// rendered model. File sources use per-document heading version checks.
func (r RepoConfig) UsesSnapshot() bool { return r.SnapshotName() != "" }

func (r RepoConfig) SnapshotName() string { return sourceRegistry()[r.sourceKey()].snapshotName }

func (r RepoConfig) sourceKey() string {
	if r.SourceType == "" {
		return "git"
	}
	return r.SourceType
}

func (r RepoConfig) SupportedSource() bool { return sourceRegistry()[r.sourceKey()].open != nil }

func (idx *Indexer) sourceFor(r RepoConfig) (sourceAdapter, error) {
	registry := idx.sources
	if registry == nil {
		registry = sourceRegistry()
	}
	if makeSource := registry[r.sourceKey()].open; makeSource != nil {
		if s := makeSource(idx); s != nil {
			return s, nil
		}
	}
	return nil, fmt.Errorf("source unavailable for repo %q", r.Name)
}

// ResolvePath applies the same selection to reads, heading lookups and edits.
// Root bypasses the configured prefix, but never the client directory. Snapshots
// use model-relative names.
func (r RepoConfig) ResolvePath(name string, root bool) (string, error) {
	clean := path.Clean(name)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || path.IsAbs(clean) || strings.ContainsRune(clean, 0) {
		return "", fmt.Errorf("invalid path %q: path traversal detected", name)
	}
	if !root && !r.UsesSnapshot() && r.Path != "" {
		clean = path.Join(r.Path, clean)
	}
	if clean == ".." || strings.HasPrefix(clean, "../") || path.IsAbs(clean) || sourcetree.IsExcluded(clean, r.Exclude) {
		return "", errors.New("document path excluded by repository configuration")
	}
	if !r.inClient(clean) {
		return "", errors.New("document path outside the client directory of the source")
	}
	return clean, nil
}

func (idx *Indexer) ReadDocument(ctx context.Context, repo, name, revision string) (Document, error) {
	r, ok := idx.FindRepo(repo)
	if !ok {
		return Document{}, fmt.Errorf("unknown repo: %s", repo)
	}
	full, err := r.ResolvePath(name, true)
	if err != nil {
		return Document{}, err
	}
	s, err := idx.sourceFor(r)
	if err != nil {
		return Document{}, err
	}
	doc, err := s.read(ctx, r, full, revision)
	if err != nil {
		return Document{}, err
	}
	if doc.Truncated {
		if revision != "" {
			return Document{}, errors.New("cannot verify section: source exceeds the size limit")
		}
		return Document{Content: doc.Content, Truncated: true}, nil
	}
	if doc.Revision == "" || revision != "" && doc.Revision != revision {
		return Document{}, errors.New("source revision changed")
	}
	return doc, nil
}

func (s fileSource) readTreeEntry(ctx context.Context, r RepoConfig, e sourcetree.Entry) ([]byte, error) {
	if s.blob != nil {
		data, err := s.blob(ctx, r, e.ID)
		if err != nil {
			return nil, err
		}
		if !matchesGitBlob(data, e.ID) {
			return nil, errors.New("Git blob revision mismatch")
		}
		return data, nil
	}
	doc, err := s.read(ctx, r, e.Path, e.ID)
	if err != nil {
		return nil, err
	}
	if doc.Truncated || doc.Revision == "" || doc.Revision != e.ID {
		return nil, errors.New("file changed or truncated during indexing")
	}
	return doc.Content, nil
}
