# Find and verify a passage

Connect a Streamable HTTP MCP client to `http://127.0.0.1:8000/mcp` with a key
from the client secret store or an OAuth bearer token. Check `tools/list` after
initialization. Start with a known sentence from one indexed document.

1. Call `search_documents` with the following arguments, changing the repository and query to match your source.

   ```json
   {"query":"calibration","repo":"manual","mode":"accurate","k":5}
   ```

2. Inspect the returned source, path, section and category. Use the selected
   result's structured `read_section` object as the next tool's arguments.
   Preserve `root`, `repo`, `filename`, `expected_revision` and the heading path
   or excerpt. Avoid rebuilding the arguments from a displayed URL.
3. Call `read_section`. Confirm the passage answers the question for the right
   environment and date. Cite the path, heading and revision. On a stale reference,
   repeat the search with the original scope. Report missing evidence explicitly.

## Use search results in other tools

Keep the result's `repo` when copying a name. Document searches, heading
searches and `regex_scan` return two forms of the same path. For a source
configured with `path: docs`, a result might look like this:

```json
{"repo":"manual","filename":"docs/x.md","path":"docs/docs/x.md"}
```

| Source field | How to use it |
| --- | --- |
| `filename`, text label `File`, or heading result `file` | Pass it as `filename` to `get_document`, `get_toc`, `read_section` or `patch_section`. Omit `root`. |
| `path` | Pass it as `filename` with `root=true`. Use this form for repository links. |
| `read_section` | Forward the entire object unchanged. It is refused as stale if the file has changed. |

For example, `get_document` with `{"repo":"manual","filename":"docs/x.md"}`
reads `docs/docs/x.md`. Adding `root=true` would select a different file,
`docs/x.md`. The server never guesses which file you meant. If a client
previously paired the text label or heading result `file` with `root=true`,
switch it to `path`. Atlas names are relative to the model.

### Edit a file

Once [editing is enabled](sources.md#writing-to-a-git-source) for your credential,
the file tools work on Git sources.
`create_document` adds a new path. `update_document` replaces a whole file and
`delete_document` removes it. Both require `expected_revision`: the `revision`
shown by `get_document`, or `expected_revision` of a search result.

```json
{
  "repo": "manual",
  "path": "x.md",
  "content": "# Guide\n\nCalibrate before the first use.\n",
  "commit_message": "Clarify the calibration schedule",
  "expected_revision": "<revision from get_document>"
}
```

If the file has changed since, nothing is committed and the refusal names the
current revision. Read the document again and reapply the change. For a Git
source the result carries the new `revision` for a following edit. See
[writing to a Git source](sources.md#writing-to-a-git-source).

### Edit a section

`patch_section` and `insert_section` work on Git sources. When writes
are enabled, use `get_toc` to obtain the exact heading path. For example, the
following `patch_section` arguments update only the section body:

```json
{
  "repo": "manual",
  "filename": "docs/x.md",
  "heading_path": "# Guide / ## Calibration",
  "op": "replace_body",
  "content": "Calibrate before the first use.",
  "commit_message": "Clarify the calibration schedule"
}
```

Choose `op` explicitly. The other operations are `append`, `prepend`,
`replace` and `delete`. Only `delete` allows omitting `content`. A full
`replace` must preserve subsections unless you explicitly allow their removal
with `drop_children=true`. An invalid operation fails before the source is
contacted. `insert_section` takes `heading_path`, `position` (`before` or
`after`) and `content` that starts with a heading.

Section edits need no revision. They are applied to the current file of the
branch and applied again if another commit arrives first, so changes to other
sections are kept. Of two edits of one section the later one wins. Passing a
search revision has no effect: it pins reads and guards whole-file writes.

## Choosing a tool

| Task | Tool |
| --- | --- |
| Current operational instructions | search_documents |
| Investigations and experiments | search_research |
| Retired material | search_archive |
| Explicit cross-category comparison | search_all |
| Locate a heading or pattern | search_headings or regex_scan with scope |
| Navigate by repository and path | browse_documents, list_documents, get_toc |
| Read a whole file | get_document |

Use `fast` for hybrid retrieval and `accurate` for additional heading and
reranking signals when available. Narrow by repository for ambiguous names.
A top-k list cannot establish a complete inventory. For counts, enumerate the
relevant files and verify the authoritative list before calculating totals.

## Scope versus validity

Configured directory roots select the corpus before ranking. A section declaration
modifies ranking metadata within that corpus. Place it immediately after a heading.

```markdown
## Database maintenance
<!-- kb-section kind=instruction environment=prod valid_from=2026-01-01 valid_until=2027-01-01 -->
Check replication before maintenance.
```

The start is inclusive and the end exclusive. An observation date describes a
single observation. Use ISO dates for declarations. Duplicate fields, invalid
dates and unknown attributes invalidate the whole override. Compare two dates
with separate queries when you need evidence for each point in time.

## Anonymous REST search

Only explicitly published sources are eligible. For example, after configuring
`MCP_PUBLIC_SEARCH_REPOS=manual` and waiting for synchronization:

```sh
curl --fail --get http://127.0.0.1:8000/api/search \
  --data-urlencode 'q=calibration' --data-urlencode 'repo=manual' --data-urlencode 'k=5'
```

This route has its own publication boundary. Do not assume the default MCP
operational scope excludes historical material from public REST results.

In both `fast` and `accurate` mode, an HTTP 429 from the embedding service
switches this request directly to PostgreSQL full-text search. The next
request tries vector retrieval again. Other embedding failures or a timeout
also trigger full-text search. The embedding budget is at most four seconds.
Indexing keeps its own retry policy.

Successful fallback returns HTTP 200 with the usual `results` array and
three additional fields. An empty array means no matching published documents.

```json
{"results":[],"degraded":true,"retrieval_mode":"fts_only","reason":"embedding_rate_limited"}
```

The other reasons are `embedding_timeout` and `embedding_error`. MCP document
search reports the same fields in its structured result. Full-text search
skips reranking and keeps repository and revision checks. An unpublished
repository returns HTTP 404. Pending source verification or a failed database
lookup returns HTTP 503. The HTTP endpoint's own rate limiter still applies.

## Search scopes

| MCP tool | Use it for | Scope |
| --- | --- | --- |
| `search_documents` | Current runbooks, service configuration and operational investigation | `operational` |
| `search_research` | Experiments, technical evaluations and architectural investigations | `research` |
| `search_archive` | Retired services, old procedures and historical decisions | `archive` |
| `search_all` | Explicit comparisons across operational, research and historical material | `all` |

All four accept `query`, `k`, `repo` and `mode` (`accurate` or `fast`). `search_documents` excludes configured research and archive directories. Omit `repo` to search across the configured sources eligible for the selected scope. Empty intersections return zero hits. Category selection uses the same source permissions in hybrid search and full-text fallback.

Add `corpus_roots` to each Git source in `REPOS_CONFIG` that should separate research and historical material.

```json
[{"name":"manual","source_type":"git","url":"https://example.org/manual.git","branch":"main","path":"docs","corpus_roots":{"research":"docs/research","archive":"docs/archive"}}]
```

Both directories are relative to the repository root, even when `path` is set. Matching is case-sensitive and respects directory boundaries. A trailing slash is optional. Both directories must be under the indexed path. Equal or nested roots are rejected. Each source can use different directories. Other paths, sources without `corpus_roots`, and Atlas documents remain operational. When upgrading from a version with implicit classification, set both roots before switching images to preserve search behavior. Restart after configuration changes. No reindex is required.

Use the optional `scope` argument on `search_headings` and `regex_scan` to select the same four scopes. Both default to `operational`. `browse_documents` and `list_documents` navigate the whole accessible catalog. Direct file reads, editing and the public `/api/search` keep their existing access and corpus rules.

Research and archive hits include an applicability warning. Existing citation fields retain their meaning, including `source` (chunk or heading), `section`, and the exact inputs for a revision-pinned `read_section`. Section reads carry category and applicability in structured metadata and preserve the original text block.

### Rollout verification

Classification uses existing index rows, so an upgrade and rollback use the same indexed data. On an isolated installation, compare the previous version and the candidate against the same index and embedding/reranking endpoints. Replay the same fast and accurate operational queries with and without a repository filter. Record p50 and p95 per mode, embedding failures, candidate timings and expected result paths. Investigate any reproducible increase in operational p95 before rollout. For a rare eligible document buried behind other categories, verify retrieval at `k=1` against an exact vector query. Check the specialized corpora and use `search_all` to confirm that historical controls remain discoverable. Compare public search's results and revision gating with the previous version.
