# Source adapters

VedaSila loads the sources in `REPOS_CONFIG`. See [configuration](configuration.md)
for examples. An installation using only Git needs neither a GitLab token nor
a running Atlas server. The choice of embedding backend is independent of
the source.

| Source | Reads and citations | Publication | Writes |
| --- | --- | --- | --- |
| `git` over HTTPS or SSH | Published file at the requested path and blob ID, including earlier versions retained in the bare cache | One complete file at a time | Read-only |
| `gitlab` or omitted type | Current branch contents checked against the cited blob ID | One complete file at a time | Optional GitLab API writes with a separate commit precondition |
| `atlas_api` | Rendered Markdown for a model snapshot, identified by its content hash | The complete model in one transaction | Read-only |

## Reading a search result

Pass the supplied `read_section` arguments unchanged, including the repository,
path, revision and heading or excerpt. If that version is unavailable, repeat
the search with the same scope. A GitLab branch may have moved, a Git cache may
have been lost, or a new Atlas snapshot may have replaced the cited one.
A search citation never serves as a write precondition.

`root=true` addresses a path from the repository root. It skips the configured
directory prefix. Excluded directories still apply to direct reads, cached
headings, historical revisions and edits. The configured indexing directory
and file extensions select content for indexing. Use separate repositories
and credentials for separate trust boundaries.

`get_document` may return an explicitly truncated GitLab preview. Such a
preview carries no edit token. It cannot certify a section or a complete table
of contents. For an edit, read the full document and use its
`last_commit_id` with the GitLab write tools.

## Synchronization and recovery

Startup, scheduled polls and explicit refreshes use the same source lock and
publication path. Each source progresses independently. A complete listing
identifies added, changed and removed paths. A rename is a removal and an
addition. A failed listing leaves the previous index intact. A complete empty
file tree confirms deletions. An incomplete Atlas model cannot replace a
published snapshot.

File batches go to private staging. Once a file is complete, the transaction
switches its chunks, heading structure, tracking revision and embedding
references together. A failed file retains its last published generation.
Other files can advance. A later poll discards abandoned batches under the
repository lock. Unchanged files normally require no new embeddings.
A forced refresh can reuse cached embeddings. Plain Git stages path-specific
refs so a restart between the database commit and ref update can recover.

Atlas retains the complete rendered documents in PostgreSQL along with the
index. A restarted replica can read this snapshot during an upstream outage
if the source endpoint and credentials still match. A citation newer than
the local cache triggers a storage check even during the cache lifetime.
Check the reported snapshot status and last successful poll before relying
on the answer. No local cache can recover a snapshot that was never published.

## Adding a read-only file provider

Providers are compiled into the server. In `internal/indexer/source.go`,
register a factory in `sourceRegistry`. For example, the following entry uses
two functions implemented by a new provider in the indexer package.

```go
"manuals": {open: func(*Indexer) sourceAdapter {
    return fileSource{list: listManuals, documentReader: readManual}
}},
```

1. Implement `listManuals(ctx context.Context, r RepoConfig) ([]sourcetree.Entry, error)`.
   Return a complete, filtered list with unique canonical repository-relative
   paths. Give each entry a nonempty stable content ID without `@`. Report
   partial responses, pagination errors and cancellation as errors. Never
   report a failed listing as an empty success.
2. Implement `readManual(ctx context.Context, r RepoConfig, name, revision string) (Document, error)`.
   Return the bytes and their actual revision from the same read. Compute the
   ID from the bytes or verify it against an immutable source object. Never
   echo an unverified requested revision. An empty revision requests the
   current document. Mark partial previews as truncated. Omit write tokens.
3. Validate any additional provider settings when loading configuration.
   Reference credentials by environment variable. Configure the source
   with `{"name":"handbook","source_type":"manuals","interval":"60s"}`
   after registering the adapter. Unknown types fail configuration validation.
4. Follow `TestAdditionalFileSource` in `internal/indexer/source_test.go`.
   Exercise a read, unchanged poll, update, stale citation, interrupted
   listing, duplicate path, exclusion, rename and deletion. Test the
   repository filter before enabling an anonymous search scope.

The shared worker owns retries on later polls, parsing, embedding, file
publication and metrics. A provider requiring atomic publication of an
entire model needs a snapshot adapter with its own completeness checks and
storage transaction. See [operations](operations.md) for rollout checks.
