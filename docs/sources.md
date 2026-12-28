# Source adapters

VedaSila loads the sources in `REPOS_CONFIG`. See [configuration](configuration.md)
for examples. An installation using only Git needs no running Atlas server. The choice of embedding backend is independent of
the source.

| Source | Reads and citations | Publication | Writes |
| --- | --- | --- | --- |
| `git` or omitted type, over HTTPS or SSH | Current file in the local clone checked against the cited blob ID | One complete file at a time | Optional file writes and section edits through `git push` |
| `atlas_api` | Rendered Markdown for a model snapshot, identified by its content hash | The complete model in one transaction | Read-only |

## Reading a search result

Pass the supplied `read_section` arguments unchanged, including the repository,
path, revision and heading or excerpt. If that version is unavailable, repeat
the search with the same scope. A Git file may have changed or been deleted, or
a new Atlas snapshot may have replaced the cited one. A Git source reports
this as a stale reference and never returns the current text in place of the
cited version. The `expected_revision` of a Git result also serves as
the precondition of `update_document` and `delete_document`: they refuse if the
file no longer has that blob ID.

`root=true` addresses a path from the repository root. It skips the configured
directory prefix. Excluded directories still apply to direct reads, cached
headings and edits. The configured indexing directory and file extensions
select content for indexing. A Git source also limits direct reads to them and
never reads symlinks or submodules. Use separate repositories and
credentials for separate trust boundaries.

For a Git file over 2 MiB `get_document` returns an explicitly
truncated preview. A preview carries no revision. It cannot
certify a section or a complete table of contents, and such a file cannot be
updated through VedaSila.

Such a file is not indexed. The poll of its source still succeeds and indexes
the other files. If an earlier version of the file was indexed, the poll removes
it from search. Every poll that finds the file logs a warning with the
repository and path and increments `mcp_kb_source_oversized_files_total{repo}`.
The first poll that finds the file at 2 MiB or less indexes it again. To stop
the warning, split the file or add its path to `exclude`, which also closes it
to direct reads.

A Kubernetes manifest in a `.yml` or `.yaml` file is indexed as it is, with a
short description of each resource in front. A YAML document gets no description
when it is larger than 256 KiB, is not UTF-8, has a line starting with `%`, such
as a `%TAG` or `%YAML` directive, or when its aliases stand for many times its
own size or for more than 256 levels. These bounds keep a small file from taking
a large amount of memory.

## Writing to a Git source

Writes are off by default. `MCP_ENABLE_WRITES=true` opens them to the shared key
and OAuth, and `VEDASILA_PERSONAL_KEYS_EDIT_SUBJECTS` to the
[personal keys of listed accounts](personal-keys.md#let-chosen-accounts-edit).
Then `create_document`, `update_document`, `delete_document`, `patch_section` and
`insert_section` commit a change of one file on the configured branch and push it.

Updates and deletes require `expected_revision`, the blob ID shown by
`get_document` as `revision` or by a search result. The server compares it with
the file at the current remote branch tip. On a mismatch nothing is committed
and the refusal names the current revision. Creating a path that already exists
is refused.

`patch_section` and `insert_section` take no revision. They apply the operation
to the file at the branch tip, so a change that another writer made to a
different section is kept. If the branch moves before the push arrives, the
operation is applied again to the new content. Of two edits of the same section
the later one wins. See [editing a section](search.md#edit-a-section) for the
operations and the `drop_children` guard for subsections. An edit that changes
nothing is refused with `no changes made`. A retry can refuse
what the first attempt accepted, for example when the section was renamed in
between. A file over 2 MiB cannot be edited, and an edit cannot grow a file over
that limit.

A write stays within what reads serve: the configured directory and extensions,
outside excluded directories, regular files only. It never replaces or passes
through a symbolic link or a submodule. Content is limited to 2 MiB and stored
byte for byte.

Each write works in a private temporary clone of depth one, without file
contents if the server supports partial clones, so polling and reads keep their
own clone. One write at a time runs per source and `GIT_CACHE_DIR`. The push is
a plain fast-forward, never forced.

| Push result | Behavior |
| --- | --- |
| Reported as rejected, but its commit is in the branch | Success, not repeated, whatever was committed on top |
| Rejected, the branch has moved and its history cannot be searched for the commit | `write outcome unknown`, not repeated |
| Rejected and the branch cannot be read (section edits) | `write outcome unknown`, not applied again |
| Rejected and the branch cannot be read (file writes) | The write fails, without retry. The branch was not checked: the answer asks to check the document before retrying |
| Rejected because other files changed | Repeated on the new tip, at most three attempts, or twelve in a [workspace](workspaces.md) |
| Rejected because the target file changed or appeared (file writes) | Refused, nothing committed |
| Rejected because the target file changed (section edits) | Applied again to the new content, at most three attempts |
| Refused without a branch change (access, hook, protected branch) | Error without retry |
| No answer (timeout, broken connection), the change is in the branch | Success |
| No answer, the change is not there, the branch has not moved and the push ended within its time | Error without retry |
| No answer, the change is not there, and the branch has moved or the push ran out of time | `write outcome unknown`: the commit may have been applied and replaced, or may still be applied |
| No answer and the branch cannot be read | `write outcome unknown` |

Without `WORKSPACES_CONFIG` a write makes at most three attempts, whichever file
moved the branch. In a workspace other clients may commit to the same branch, so
only attempts that lost to a change of the target file count towards the three,
and a write makes at most twelve in total. The time limit of a write is the same
in both modes. Only a push that was reported as rejected is repeated, after the
branch has moved and its history shows that the commit is not there.

After a push that was rejected or not answered the branch is read again to tell
these cases apart. A server can apply a push and still report it as rejected, so
a commit found in the branch history counts as written. The instance then
refreshes its own clone, so `get_document` shows the current revision if the Git
server is reachable. After `write outcome unknown`
check the document and the branch history before retrying. A push without an
answer is never repeated by the server. Check the section before you repeat an
`insert_section` or an `append` or `prepend` after an unknown outcome: repeating
one that did land adds the text twice.

A write that has started continues if the client disconnects, and ends with its
check within one minute. A [stopping server](operations.md#stopping-the-server)
waits for it. Errors never include the remote URL or Git output.
The commit carries the trailer `mcp-actor` with the authenticated caller.
The author and committer are set by `VEDASILA_COMMIT_AUTHOR_NAME` and
`VEDASILA_COMMIT_AUTHOR_EMAIL`. Server-side hooks, branch protection and
required signatures apply as for any other client. VedaSila does not sign commits.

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
A forced refresh can reuse cached embeddings.

A Git source keeps a bare clone of depth one in `GIT_CACHE_DIR`. Each poll
fetches the branch tip and drops superseded objects. The remote must support
shallow clones, which SSH and smart HTTP servers do and static file hosting
(dumb HTTP) does not. A clone that is lost, unreadable or rejects a fetch or
cleanup, for example because an interrupted Git process left a lock file, is
created again on the next poll without new embeddings. Reads come from the
clone, so they continue while the Git server is unreachable. A new process that
cannot reach the server serves search from the existing index but no documents
until a transfer succeeds.

Replicas keep separate clones. Each one refreshes its own at the polling
interval, also while another replica holds the indexing lock. A read that finds
no clone creates it first, and a replica that lags behind a cited revision in
the shared index fetches once before answering. Processes that share a
`GIT_CACHE_DIR` take turns through a `.flock` file beside each clone. Do not
run other Git commands that write to these clones.

Atlas retains the complete rendered documents in PostgreSQL along with the
index. A restarted replica can read this snapshot during an upstream outage
if the source endpoint and credentials still match. A citation newer than
the local cache triggers a storage check even during the cache lifetime.
Check the reported snapshot status and last successful poll before relying
on the answer. No local cache can recover a snapshot that was never published.

### A configured path that is not in the branch

A Git source with a `path` that the branch does not hold, for example after a
directory was renamed or the value was mistyped, fails its poll with
`configured path not in the branch`. Nothing is added to, changed in or removed
from its index, and the next poll after the path is back succeeds. An existing
directory without a single file the source selects is not an error, and neither
is a `path` that names one file. Without `path` an empty branch is a complete,
empty listing.

Git keeps no empty directories. Removing or renaming the last file of the
configured directory, also with `delete_document`, therefore removes the path and
gives the same error: the removed documents stay in the index until the path is
back. To empty such a directory and have the deletions confirmed, keep a file of
any kind in it, for example `.gitkeep`. To drop the source for good, remove it
from `REPOS_CONFIG`.

While the poll fails:

- MCP search still returns the rows indexed last. `get_document` does not find
  their files and `read_section` refuses such a reference as stale.
- `create_document` still works and creates the path again.
- Anonymous `/api/search` answers HTTP 503 for this source and for every request
  that includes it, so kept rows are not served to anonymous callers. `/readyz`
  is not affected once this process has confirmed the public sources, as after
  any other [failed poll of a public source](operations.md#public-sources-and-readiness).
- `mcp_kb_source_poll_errors_total` and the `status="error"` count of
  `mcp_kb_source_poll_duration_seconds` rise with every poll.
  `mcp_kb_source_last_success_timestamp_seconds` ages, and
  `mcp_kb_source_corpus_documents` and
  `mcp_kb_source_last_change_timestamp_seconds` keep their values.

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
