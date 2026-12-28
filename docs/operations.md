# Architecture and operations

## Container permissions

The engine and sample Git server run as UID and GID `10001`. The one-shot
Compose credentials service runs as root without network access. It prepares
the dedicated volumes and grants the engine group read access to the API key.
Existing keys are reused. Do not mount unrelated directories into this service.

For a custom deployment, allow UID 10001 to write to `GIT_CACHE_DIR`
(default `/var/cache/vedasila/git`) and to read its configuration. For SSH,
mount the private key under `/home/vedasila/.ssh` with owner 10001 and mode
`0600`, or owned by root with group 10001 and mode `0440`. OpenSSH refuses a key
that belongs to the runtime user and is readable by its group. Name the file as
OpenSSH expects it, for example `id_ed25519`. Provide a trusted `known_hosts`
file beside it. Keep the key out of the image. The
[Helm chart](../charts/vedasila/README.md#ssh-sources) does this from a Secret.

The clones are disposable. Do not back them up or share them between instances.
Git may reject a directory owned by another user. Do not disable its ownership
checks. Point `GIT_CACHE_DIR` at an empty writable directory instead.

## Request flow

```text
Git via HTTPS/SSH or optional Atlas
  -> source poller -> Markdown sections and headings -> document embeddings
  -> PostgreSQL (pgvector and full-text indexes)

MCP client -> authenticated MCP endpoint -> scope and repository filter
  -> hybrid retrieval -> optional reranker -> references -> read_section

Browser -> /ui/ with a session cookie -> current files of the clone -> HTML

Anonymous HTTP client -> /api/search -> public repositories only
  -> search results from verified documents
```

The client generates any final answer. The embedding service processes documents
and queries. The reranker sees selected passages. Use trusted endpoints and
review their retention policies before sending private content. An external
Atlas server is only needed for configured Atlas sources.

Polling and queries share the index. Git reads return the
current file and report a changed revision instead of an earlier one. An Atlas
result describes a snapshot whose age matters for operational decisions.
Check source synchronization separately from process health.

## Checks after startup

```sh
curl -fsS http://127.0.0.1:8000/healthz
curl -fsS http://127.0.0.1:8000/readyz
curl -fsS http://127.0.0.1:8000/metrics | grep mcp_kb_source_last_success_timestamp_seconds
```

Use the configured port. Liveness can succeed before indexing. Readiness
depends on a usable index and database availability. Check each configured
repository's last successful sync against its polling interval. Then search
for a known passage and read its pinned revision. Never expose metrics or
maintenance routes on a public proxy. In Kubernetes use separate readiness
and liveness probes and persist PostgreSQL.

See [source adapters](sources.md) for snapshot semantics.

## Public sources and readiness

A new process answers `/readyz` with 503 until it has confirmed every Git source
of `MCP_PUBLIC_SEARCH_REPOS` by a successful poll of its own. Rows left in the
database by an earlier process do not count. Keep the previous replica serving
until the replacement is ready.

After that first confirmation a failed poll, for example an unreachable Git
server or a configured path that is not in the branch, does not change `/readyz`,
so the pod stays in its Service. Only anonymous `/api/search` is withdrawn: it
answers HTTP 503 for the failed source and for every request that includes it,
until the next successful poll of that source. An unusable database or an empty
search index make `/readyz` answer 503 as before.

An installation without configured sources may serve an empty index. After
`clear_index` every replica which shares the database answers 503 while the
index has no rows, until one of them has read all its sources in passes which
started after the last clear. Replicas of an earlier release neither count a
clear nor look at it.

Readiness therefore does not report such a failure. Alert on an increase of
`mcp_kb_source_poll_errors_total` and on the age of
`mcp_kb_source_last_success_timestamp_seconds`. The log has a
`source poll failed` line. A scheduled smoke check keeps running: its
publication probe fails while anonymous search is withdrawn, and its freshness
probe fails once the last successful poll of that source is older than 15
minutes. A profile without these probes may not notice.

A file over 2 MiB neither fails the poll nor withdraws anonymous search. It is
left out of the index and counted in every poll by the instance that ran it. To
be told of such files, alert on an increase over a window of several polling
intervals, summed over the replicas:

```promql
sum by (repo) (increase(mcp_kb_source_oversized_files_total[15m])) > 0
```

The log names the path. See [source adapters](sources.md#reading-a-search-result).

A restarted process has confirmed nothing. While the Git server is unreachable,
a restarted or newly created pod stays not ready, and a Service sends it no
traffic, MCP included, until a poll of every public Git source has succeeded.

An optional Atlas source never delays readiness. While it is unconfirmed, mixed
public queries use the confirmed Git sources, and a request restricted to it
returns HTTP 503. Public repository visibility is independent of MCP access and
of the [web interface](web.md), which never shows a document without a session
unless `/mcp` is open too.

## Writes

`mcp_kb_git_writes_total{repo,op,outcome}` counts writes to Git sources.
`op` is `create`, `update`, `delete`, `patch` or `insert`. `outcome` is `ok`,
`conflict` (the branch does not hold what the caller expects, or kept moving),
`refused` (a file extension the source does not serve, a path outside the source
`path` or inside `.git`, not a regular file, size, unchanged content or a section
edit that does not apply to the document), `rejected` (the Git server did not
accept the push), `unknown` (the branch cannot tell whether the write was
applied) or `error`. A push reported as rejected whose commit is in the branch
counts as `ok`. A file write whose push is rejected while the branch cannot be
read counts as `error`, although the server may have applied it: the answer asks
to check the document. Calls stopped before the write starts are
not counted: a missing argument, an empty commit message, input that fails the
tool's own check, an unknown or read-only source, an excluded directory and path
traversal. Each write logs the caller, repository, path, operation and outcome.
Alert on `unknown` and on repeated `rejected`.

## Web interface

Watch `mcp_kb_ui_requests_total` for 5xx answers,
`mcp_kb_ui_render_errors_total` for pages shown as source text,
`mcp_kb_ui_login_failures_total` for guessing and, with reasons which begin with
`oidc_`, for trouble with [single sign-on](web.md#single-sign-on), and
`mcp_kb_ui_searches_total{outcome="busy"}` for more searches than the interface
runs at once. See the [metrics](web.md#metrics). A search which its caller drops
counts as `status="cancelled"` in `mcp_kb_embed_request_duration_seconds`, not as
an error.

With [personal access keys](personal-keys.md#operate) watch
`mcp_kb_personal_key_checks_total{outcome="unavailable"}`: these requests were
refused because Keycloak or the database could not be asked.

## Stopping the server

On `SIGTERM` or `SIGINT` the server stops accepting connections and finishes the
requests in flight. It closes what is still open after 20 seconds, or after 75
seconds with `MCP_ENABLE_WRITES=true` or accounts in
`VEDASILA_PERSONAL_KEYS_EDIT_SUBJECTS`, because a Git write that has started can
take up to a minute. Its caller then gets the answer and the log its
`Git write committed` or `Git write failed` line. An idle server stops at once.
Indexing that a write started can continue after the answer. An interrupted run
is repeated at the next start.

Whatever stops the process has to wait longer than that, or it kills the server
during a write and the outcome is unknown to the caller. `docker stop` and
Compose wait 10 seconds by default: use `--time` or `stop_grace_period`. The
shipped Compose file sets 90 seconds and the Helm chart sets
`terminationGracePeriodSeconds` to 105.

## Failure diagnosis

| Symptom | First checks |
| --- | --- |
| Readiness returns 503 | Verify database connectivity, pgvector, model availability and the first successful ingestion of a nonempty source. After a start also the first successful poll of every [public Git source](#public-sources-and-readiness). |
| Search only returns lexical matches | Check query embedder health, model identity and output dimensions. Compare a known exact phrase and a paraphrase. |
| `source poll failed` with `configured path not in the branch` | The `path` of the source is not in its branch: a renamed or emptied directory, or a typo. The index is kept as it was. See [the effects](sources.md#a-configured-path-that-is-not-in-the-branch). |
| Missing document | Check the branch, extension filter, repository-relative path, exclusions, publication state and scope. Compare with search_all. |
| MCP rejects credentials | Check the chosen header, proxy forwarding, issuer, audience and required scopes. Do not log the credential. For a personal key see its [answers](personal-keys.md#connect-a-client). |
| Stale reference | The file changed or was deleted after the search. Search again. Earlier versions are not kept. |
| Git source is not synchronized | Check that the clone directory is writable, the remote is reachable and supports shallow clones, look for `Git clone refresh failed` in the log, and wait for the next successful poll. |
| Git write rejected | Check that the deploy key or token may write to the branch, branch protection and server hooks. The server log of the Git host holds the reason. |
| `write outcome unknown` | Check the document and the branch history before repeating the write. Repeating an insert or append that did land adds the text twice. |
| Anonymous search unavailable | Check the explicit public list and the last successful poll of each selected repository. A ready pod can still refuse this search after a [failed poll](#public-sources-and-readiness). Do not widen access to debug a private source. |

## Backup and upgrade

VedaSila embeds [the initial schema](../migrations/000001_initial.up.sql) in
the binary. On startup the server substitutes the configured vector dimension,
acquires the same PostgreSQL advisory lock as earlier versions, and records
schema version 1 in `vedasila_schema_migrations`. The initial migration also
adopts compatible unversioned installations. Concurrent starters serialize
this step. An unsupported newer schema version stops startup.

[Personal access keys](personal-keys.md#operate) add a table of their own when
they are first switched on, under the same lock and without a new schema version.
Earlier releases ignore it and refuse the keys.

The [catalog of workspaces](workspaces.md#added-workspaces-and-the-configuration)
adds two tables in the same way, `catalog_workspaces` and `catalog_sources`.
Workspaces added in the web interface exist only there, so restore them with the
database. Releases up to 1.1.0 ignore the tables and do not serve those
workspaces; see [roll back](workspaces.md#roll-back). The catalog holds no
repository credential. A running replica keeps the workspaces it knows when the
database cannot be read. Without PostgreSQL the catalog is in memory and nobody
can add a workspace.

Keep the embedding model and dimensions unchanged during an upgrade. Changing
either can clear the vector index and trigger a full rebuild. For an application
rollback to a compatible unversioned build, restart that binary with the same
configuration. It ignores the version table. Reserve
[the down migration](../migrations/000001_initial.down.sql) for empty, disposable
databases only. It removes the application schema.

Allow disk space for temporary file batches in `git_chunk_stage` and, if you
use Atlas, published Markdown in `atlas_documents`. Protect database backups
as carefully as the source documents.

The file publication guarantee starts with the upgraded writer. Drain older
writers before relying on it. If an older release stopped midway through a
new file, its single stored blob ID cannot prove completeness. After upgrade,
use the authorized maintenance workflow to refresh the affected repository
and verify a passage near the end of that file.

1. Record the running image digest, source revision, embedding model, dimensions,
   prefixes and configuration. Store secrets separately.
2. Pause writes and pollers. Back up PostgreSQL. Test restoration in isolation
   with separate volumes and no write credentials.
3. Test the new image with a restored copy. Check migrations, health, an updated
   file, a deleted file and that an earlier reference to it is refused as stale.
4. When changing embeddings, build a separate index with a consistent model for
   both documents and queries. Keep the previous database until the new setup
   passes acceptance.
5. Roll back using the previous image and compatible data. Restoring a snapshot
   discards subsequent changes. Reconcile changed sources before serving traffic.

## Upgrading from 1.0.0

The search page at `/ui/` is replaced by the [web interface](web.md), which signs
readers in and shows whole pages. It no longer accepts an OAuth bearer token
typed into the page. Set `VEDASILA_WEB_SESSION_KEY` for stable sessions.

A Git source now keeps a clone of depth one and no history.

- `read_section` answers only for the current version of a file. References to
  earlier versions are refused as stale. Clients search again.
- A source whose `path` is not in the branch now fails its polls and keeps its
  index, where an earlier release removed every document of it. See
  [configured path](sources.md#a-configured-path-that-is-not-in-the-branch).
- `GIT_CACHE_DIR` needs no persistent volume. The old bare repositories and their
  private refs are not read or migrated.
- HTTPS remotes must speak smart HTTP. Static file hosting cannot serve shallow
  clones. With Compose, upgrade the sample Git server image together with the engine.
- Helm: remove every `cache.*` value and `existingClaim`. Rendering fails while
  any of them is set, so do not upgrade with `--reuse-values`. Pass your values
  file again. The old `vs-<release>-cache` claim is kept by its resource policy.
  Delete it yourself once you no longer need to roll back.
- Helm: an `ssh://` source needs the private key and `known_hosts` in a Secret
  named by `ssh.existingSecret`, see
  [SSH sources](../charts/vedasila/README.md#ssh-sources).
- Compose: the old `<project>_git-cache` volume is no longer used. Remove it with
  `docker volume rm` once you no longer need to roll back.

Editing changed as well:

- `MCP_ENABLE_GITLAB_WRITES` is now `MCP_ENABLE_WRITES`. The old name is ignored
  with a warning, so editing stays off until you rename it.
- `update_document` and `delete_document` require `expected_revision` instead of
  the optional `expected_last_commit_id`.
- `get_document` shows `revision` (a blob ID) instead of `last_commit_id`.
  Update clients and smoke checks that parse the header.

To roll back, restore the previous chart or Compose file together with its Git
cache volume. Without that volume 1.0.0 cannot read earlier references either.

### Replace a GitLab source

The GitLab API source is removed without a transition period. A server with
`source_type: gitlab` in `REPOS_CONFIG` exits at startup and names the
repository. A repository hosted on GitLab stays supported as a Git source.
Change each such entry, and each entry without `source_type` that names a
`project`, before you upgrade:

```json
{"name":"handbook","source_type":"gitlab","project":"team/handbook","branch":"main","path":"docs","extensions":[".md"]}
```

```json
{"name":"handbook","source_type":"git","url":"https://gitlab.example.org/team/handbook.git","branch":"main","path":"docs","extensions":[".md"]}
```

- Keep `name`, `branch` and `path`, and the file selection. Then the existing
  index stays valid and unchanged files are not embedded again.
- Set `url` to the HTTPS or SSH clone address and remove `project`. `branch`
  must be named: the default branch of the project is no longer assumed.
- `path` must be relative to the repository root without `./` or a leading `/`.
- `GITLAB_URL` and `GITLAB_TOKEN` are not read any more. Give Git its own
  [credential](configuration.md#storage-and-sources), for example a deploy key or
  a token with repository read access. Editing needs
  [write access](configuration.md#write-access) through Git, and commits carry
  `VEDASILA_COMMIT_AUTHOR_NAME` instead of the owner of the API token.
- The server needs a writable `GIT_CACHE_DIR` with room for one checkout depth
  of each repository. The container image and the Helm chart provide one.
- Symbolic links are no longer indexed. Links that the API source had indexed
  leave the index at the first poll.

## Verify

Run `go test ./...` for local tests. Set `TEST_DATABASE_URL` to a **disposable test database** with pgvector to run the PostgreSQL tests as well. Use a dedicated role with `CREATEDB`, permission to install the `vector` extension and a database name such as `vedasila_test`. Each test creates and removes an isolated database. Never point the test suite at a shared or production cluster. To test the MCP search-to-section path using Docker and local fixture services, run:

```sh
go test -tags=integration -run '^TestPublicSearchReadSection$' -count=1 -v -timeout 3m ./cmd/vedasila
```

The optional retrieval benchmark uses a separate `BENCHMARK_DATABASE_URL`
for a pre-indexed test corpus. Grant only read access. It ignores the application
database URL and does not install extensions.
