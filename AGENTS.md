# VedaSila contributor instructions

Follow the applicable workspace rules. If the workspace provides engineering
guidelines through a knowledge base, read its common and Go guides before
development. A standalone checkout has no dependency on that service.

## Working agreements

- Confirm the requested scope before editing. Obtain explicit permission before
  committing, pushing, publishing, deploying or performing destructive operations.
- Never invent observations. Record what was tested, what was skipped and why.
  Use a regression test to reproduce a bug before fixing its cause.
- Keep secrets in the deployment's credential store. Never log tokens, credentials,
  raw authorization headers, private source content or environment dumps.
- Keep source, comments, documentation and examples in English. Put localized
  vocabulary in language dictionaries. Use synthetic fixtures and example domains.
- Keep changes focused. Do not add assistant attribution to commits or artifacts.
  Update README, examples and CHANGELOG when user-visible behavior changes.

## Architecture and invariants

- `cmd/vedasila` wires HTTP, MCP, polling, search and smoke checks. Read configuration
  defaults and validation in `internal/config`. Keep the documented commands runnable.
- `internal/indexer` handles read-only Git over HTTPS or SSH, the GitLab API and the
  optional Atlas adapter. Plain Git needs a persistent bare cache and a trusted remote.
  Preserve the path and repository checks on revision-pinned reads, including after
  upstream edits or deletion. Never substitute the latest document for a stale pin.
- GitLab edits require explicit enablement and optimistic concurrency. Preserve the
  caller's revision and neighboring sections. Keep maintenance operations opt-in.
- `internal/store` owns PostgreSQL, pgvector, full-text search and the in-memory test
  implementation. Keep migration locks compatible across rolling upgrades. Test
  schema changes against both new and existing databases. Preserve atomic publication
  of indexed content, headings and revisions and avoid redundant embedding work.
- `internal/embedder`, `internal/fusion` and `internal/reranker` handle retrieval.
  Keep indexing concurrency bounded and search responsive during indexing.
  Apply repository visibility and corpus selection before limiting candidates.
  Check full-text fallback with the same filters when vector retrieval fails.
- Keep MCP authentication, public search visibility and maintenance access separate.
  Verify OAuth discovery, API-key access and fail-closed defaults when changing auth.
  Preserve both text and structured MCP results and section provenance.
- Distinguish liveness (`/healthz`) from readiness (`/ready`, `/readyz`). Check
  `/metrics` and existing metric names before changing observability. The optional
  internal reindex webhook must remain separate from public routes.

## Verification

Run from the repository root with the Go version in `go.mod`.

```sh
gofmt -l .
go vet ./...
go build -o ./vedasila ./cmd/vedasila
go test -race -count=1 -p 1 ./...
docker build -t vedasila:local .
```

Formatting should list no files. For database coverage set `TEST_DATABASE_URL`
to a disposable PostgreSQL database with pgvector and `test` in its name.
Check that PostgreSQL tests ran. Never use production data for these tests.
See [examples](examples/README.md) for integration tests requiring a model.
Use `scripts/gitea-acceptance/local.sh vedasila:local` to exercise both Git
transports and historical reads against disposable services.

When the internal release tooling is present, review the export allowlist for every
new source, test or runtime asset. Build and test the exported tree independently.
Keep infrastructure settings and private reviews out of the distribution. Verify
the source revision and image digest before promoting a tested image.
