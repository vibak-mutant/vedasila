# Architecture and operations

## Container permissions

The engine and sample Git server run as UID and GID `10001`. The one-shot
Compose credentials service runs as root without network access. It prepares
the dedicated volumes, grants the engine group read access to the API key
and adjusts ownership of the Git cache. Existing keys are reused. Do not
mount unrelated directories into this service.

For a custom deployment, allow UID 10001 to write to `GIT_CACHE_DIR`
(default `/var/cache/vedasila/git`) and to read its configuration. For SSH,
mount the private key under `/home/vedasila/.ssh` with owner 10001 and mode
`0600`. Provide a trusted `known_hosts` file. Keep the key out of the image.

Before upgrading, stop all writers and back up the database and Git cache
together. To revert to an older image that ran as root, stop the service and
restore the cache with its former ownership, including the bare repositories.
Git may reject a cache owned by another user. Do not disable its ownership
checks. On the next upgrade, Compose repairs nested entries as well.

## Request flow

```text
Git via HTTPS/SSH, GitLab API or optional Atlas
  -> source poller -> Markdown sections and headings -> document embeddings
  -> PostgreSQL (pgvector and full-text indexes)

MCP client or built-in web UI -> authenticated MCP endpoint -> scope and repository filter
  -> hybrid retrieval -> optional reranker -> references -> read_section

Anonymous HTTP client -> /api/search -> public repositories only
  -> search results from verified documents
```

The client generates any final answer. The embedding service processes documents
and queries. The reranker sees selected passages. Use trusted endpoints and
review their retention policies before sending private content. An external
Atlas server is only needed for configured Atlas sources.

Polling and queries share the index. Plain Git caches immutable objects for
historical reads. A GitLab API read can report a changed revision. An Atlas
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
and liveness probes and persist both PostgreSQL and the Git cache.

For anonymous `/api/search`, a replacement process waits for its own verification of
the configured public Git sources. Keep the previous replica serving until
the replacement is ready. If an optional Atlas source is unavailable, mixed
public queries can still use confirmed Git sources. A request restricted to
an unconfirmed source returns HTTP 503. Public repository visibility is
independent of MCP access, including access through the built-in web UI.
See [source adapters](sources.md) for snapshot semantics.

## Failure diagnosis

| Symptom | First checks |
| --- | --- |
| Readiness returns 503 | Verify database connectivity, pgvector, model availability and the first successful ingestion of a nonempty source. |
| Search only returns lexical matches | Check query embedder health, model identity and output dimensions. Compare a known exact phrase and a paraphrase. |
| Missing document | Check the branch, extension filter, repository-relative path, exclusions, publication state and scope. Compare with search_all. |
| MCP rejects credentials | Check the chosen header, proxy forwarding, issuer, audience and required scopes. Do not log the credential. |
| A revision cannot be read | Check cache persistence and source identity. Search again and verify whether the upstream version changed. |
| Anonymous search unavailable | Check the explicit public list and wait for the selected repositories to sync. Do not widen access to debug a private source. |

## Backup and upgrade

VedaSila embeds [the initial schema](../migrations/000001_initial.up.sql) in
the binary. On startup the server substitutes the configured vector dimension,
acquires the same PostgreSQL advisory lock as earlier versions, and records
schema version 1 in `vedasila_schema_migrations`. The initial migration also
adopts compatible unversioned installations. Concurrent starters serialize
this step. An unsupported newer schema version stops startup.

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
2. Pause writes and pollers. Back up PostgreSQL and the Git cache at the same
   point in time. Test restoration in isolation with separate volumes and no
   write credentials.
3. Test the new image with a restored copy. Check migrations, health, an updated
   file, a deleted file and a previously pinned section. Follow the
   [Git cache migration](#git-cache-migration) if the cache uses a legacy namespace.
4. When changing embeddings, build a separate index with a consistent model for
   both documents and queries. Keep the previous database and cache until the
   new setup passes acceptance.
5. Roll back using the previous image and compatible data. Restoring a snapshot
   discards subsequent changes. Reconcile changed sources before serving traffic.

## Git cache migration

Skip this step if your cache already uses `refs/vedasila/`.
Fresh native installs use `/var/cache/vedasila/git` by default. When upgrading an existing
plain Git source, stop writers and take a consistent backup of PostgreSQL and the cache. Point `GIT_CACHE_DIR`
at the previous cache root. For each bare repository in that cache, copy the
previous server's private `files/` and `pending/` refs into the new namespace
before starting VedaSila. Run the following in Bash inside each bare repository,
with `OLD_NAMESPACE` set to the previous server name. The transaction refuses to
overwrite existing refs. Retain the original refs for rollback.

```bash
set -eo pipefail
[[ ${OLD_NAMESPACE:?} =~ ^[a-zA-Z0-9_-]+$ ]] || exit 1
batch=$(mktemp)
trap 'rm -- "$batch"' EXIT
git for-each-ref --format='%(refname) %(objectname)' \
  "refs/$OLD_NAMESPACE/files/" "refs/$OLD_NAMESPACE/pending/" |
while read -r ref oid; do
  printf 'create refs/vedasila/%s %s\n' "${ref#refs/*/}" "$oid"
done > "$batch"
[[ -s "$batch" ]] || { echo "No matching refs. Check OLD_NAMESPACE and the repository." >&2; exit 1; }
git update-ref --stdin < "$batch"
```

Verify a revision-pinned read of a previously deleted file before resuming writes.
The original refs support rollback only until the first new write or indexing pass.
After that, restore PostgreSQL and the cache together from the same backup to roll back.
This loses changes since the backup.
GitLab API and Atlas sources do not use this cache.

## Verify

Run `go test ./...` for local tests. Set `TEST_DATABASE_URL` to a **disposable test database** with pgvector to run the PostgreSQL tests as well. Use a dedicated role with `CREATEDB`, permission to install the `vector` extension and a database name such as `vedasila_test`. Each test creates and removes an isolated database. Never point the test suite at a shared or production cluster. To test the MCP search-to-section path using Docker and local fixture services, run:

```sh
go test -tags=integration -run '^TestPublicSearchReadSection$' -count=1 -v -timeout 3m ./cmd/vedasila
```

The optional retrieval benchmark uses a separate `BENCHMARK_DATABASE_URL`
for a pre-indexed test corpus. Grant only read access. It ignores the application
database URL and does not install extensions.
