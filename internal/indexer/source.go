package indexer

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/vibak-mutant/vedasila/internal/gitlab"
	"github.com/vibak-mutant/vedasila/internal/sourcetree"
)

// Document identifies the bytes actually read. A write precondition is never
// a search revision. An incomplete preview carries neither kind of identity.
type Document struct {
	Content      []byte
	Revision     string
	LastCommitID string
	Truncated    bool
	Pinned       bool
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
	// Only sources with a local history cache need these hooks.
	cache *revisionCache
}

type revisionCache struct {
	stage    func(context.Context, RepoConfig, []sourcetree.Entry) error
	finish   func(context.Context, RepoConfig, map[string]string) error
	readBlob func(context.Context, RepoConfig, string) ([]byte, error)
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
		return Document{}, fmt.Errorf("atlas document %q not found in repo %q", name, r.Name)
	}
	return Document{Content: []byte(body), Revision: docs.contentHash}, nil
}
func (a atlasSource) sync(ctx context.Context, idx *Indexer, r RepoConfig, force bool) Result {
	return idx.indexAtlas(ctx, r, force)
}

type gitLabClient struct{ *gitlab.Client }

func (gl gitLabClient) read(ctx context.Context, r RepoConfig, name, revision string) (Document, error) {
	data, commit, truncated, err := gl.GetFileRawWithCommit(ctx, r.Project, name, r.Branch)
	if err != nil {
		return Document{}, err
	}
	if truncated {
		return Document{Content: data, Truncated: true}, nil
	}
	size := len(revision)
	if size == 0 {
		size = 40
	}
	return Document{Content: data, Revision: GitBlobID(data, size), LastCommitID: commit}, nil
}

// Registration also declares whether all documents share a snapshot identity.
// Only the installer changes the registry, before workers start.
type sourceDefinition struct {
	open         func(*Indexer) sourceAdapter
	snapshotName string
}

func sourceRegistry() map[string]sourceDefinition {
	return map[string]sourceDefinition{
		"gitlab":    {open: gitLabSource},
		"git":       {open: cachedGitSource},
		"atlas_api": {open: func(idx *Indexer) sourceAdapter { return atlasSource{idx} }, snapshotName: "Atlas"},
	}
}

func gitLabSource(idx *Indexer) sourceAdapter {
	if idx.gitlab == nil {
		return nil
	}
	return fileSource{
		list: func(ctx context.Context, r RepoConfig) ([]sourcetree.Entry, error) {
			return idx.gitlab.ListTree(ctx, r.Project, r.Branch, r.Path, r.Extensions, r.Exclude)
		},
		documentReader: idx.gitlab.read,
	}
}

func cachedGitSource(idx *Indexer) sourceAdapter {
	return fileSource{
		list: gitTree,
		documentReader: func(ctx context.Context, r RepoConfig, name, rev string) (Document, error) {
			data, version, err := idx.readGitDocument(ctx, r, name, rev)
			if err != nil {
				return Document{}, err
			}
			if !matchesGitBlob(data, version) {
				return Document{}, errors.New("Git cache revision mismatch")
			}
			return Document{Content: data, Revision: version, Pinned: true}, nil
		},
		cache: &revisionCache{
			stage: stageGitFiles, finish: finishGitFiles,
			readBlob: func(ctx context.Context, r RepoConfig, id string) ([]byte, error) {
				return gitBlob(ctx, r.gitDirectory(), id)
			},
		},
	}
}

// UsesSnapshot identifies sources whose paths and revisions belong to one
// rendered model. File sources use per-document heading version checks.
func (r RepoConfig) UsesSnapshot() bool { return r.SnapshotName() != "" }

func (r RepoConfig) SnapshotName() string { return sourceRegistry()[r.sourceKey()].snapshotName }

func (r RepoConfig) sourceKey() string {
	if r.SourceType == "" {
		return "gitlab"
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
// Root bypasses the configured prefix only. Snapshots use model-relative names.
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
	if s.cache != nil {
		data, err := s.cache.readBlob(ctx, r, e.ID)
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
