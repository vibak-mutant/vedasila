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
- `internal/indexer` handles Git over HTTPS or SSH and the optional Atlas
  adapter. A Git source keeps a disposable depth-one clone and needs a
  trusted remote. Nothing may depend on the clone surviving a restart. Each
  instance keeps its own clone current whoever holds the indexing lock. Change a
  clone only under its lock and replace one that rejects a fetch or cleanup, so
  that lock files of a killed process cannot stop a source. It holds no
  history: serve a cited revision only while the file at that path still has that
  blob ID, otherwise report a stale reference. Never substitute the latest document.
  Apply the configured path, extensions, exclusions and regular-file checks to reads.
- Git writes work in a private clone and push a plain fast-forward. An update or
  delete never replaces a change of the target file. A section edit is applied
  again to the new content, and of two edits of one section the last writer wins,
  which is accepted. Errors carry no Git output or remote URL.
- All edits require explicit enablement and optimistic concurrency. Preserve the
  caller's revision and neighboring sections. Keep maintenance operations opt-in.
- `internal/webui` renders the read-only web interface on the server. It reads
  the clone under the same path selection as other reads and must grant no more
  than `/mcp`. It changes two things only, both for a signed-in OIDC account:
  personal keys and new workspaces. The one exception is the `mkdocs.yml` above
  the configured path,
  which orders the menu: it is untrusted data, parsed into YAML nodes only and
  bounded in `nav.go`, and the exclusions apply to it. Repository text stays untrusted: keep raw HTML off, rewrite every
  link and picture address, load nothing from other origins and use no inline
  script or style. Inline styles have two exceptions: a page with a diagram
  allows them, because the diagram library writes them into its drawings, and so
  does the answer for an SVG file, which brings its own and stays sandboxed.
  Scripts stay as strict there. Its cookie holds the whole session. A sign-in
  through OIDC admits a reader only with an access token which `internal/auth`
  accepts for `/mcp`; never log what the provider sent. Interface
  strings belong to its dictionaries. Parsing cannot be cancelled and a stack
  overflow ends the process. Parse only through the shared pool of `parses.go`, which limits how
  many parses run at once and keeps their results. The bounds of `limits.go` are
  a coarse filter, not a guarantee: still bound the recursion and the obviously
  superlinear paths of a renderer extension there. Client addresses stay out of
  its logs. There is one interface: keep its page complete
  without JavaScript. The browser keeps titles and addresses only under
  the opaque name of the session.
- Parse YAML which a repository holds only with `internal/yamlsafe`, bound its
  size, and bound whatever expands aliases or repeats keys: the library copies
  `%TAG` prefixes into every node. Test such bounds by allocated memory.
- `internal/store` owns PostgreSQL, pgvector, full-text search and the in-memory test
  implementation. Keep migration locks compatible across rolling upgrades. Test
  schema changes against both new and existing databases. Preserve atomic publication
  of indexed content, headings and revisions and avoid redundant embedding work.
- `internal/embedder`, `internal/fusion` and `internal/reranker` handle retrieval.
  Keep indexing concurrency bounded and search responsive during indexing.
  Apply repository visibility and corpus selection before limiting candidates.
  Check full-text fallback with the same filters when vector retrieval fails.
- `internal/catalog` holds the workspaces and their sources, those of the
  configuration and those added in the web interface. The configuration wins over
  an added source, which is then suspended, never removed or rebound. Only an
  account which may issue a key with Editing may add one, checked again after the
  repository was read and with `prompt=none`. The editor chooses the server and
  there is no limit of workspaces. Accept only a plain HTTPS or SSH address,
  checked before any use of the network, and record nothing unless branch and
  folder can be read. A Git credential which names no address goes to servers of
  configured sources only (`indexer.LimitCredentials`); give every new way of
  running Git the same environment. Never store a secret or show Git output. Keep the tables
  outside the schema version. The indexer publishes immutable snapshots of its
  sources. Catalog retirement removes a source from subsequent snapshots and
  stops its polling without changing its Git repository. Sources of
  an installation without a configured list share the index of earlier releases
  (`SharedIndex`): do not pin or rebind it.
- `internal/personalkey` holds the personal access keys, which `internal/webui`
  lets a reader manage in a session with an OIDC account. Issue a key only after the provider confirmed, for that submission and
  with `prompt=none`, a live session of the same account. Its age does not matter.
  Without that confirmation issue nothing. It replaces none of the checks of the
  owner, group, access, web session and form.
  Check the key and its owner in the directory on every request, refuse when
  either cannot be checked and never cache an acceptance. A new tool stays closed
  to these keys unless its map names it. Only the scope `edit` opens tools which
  write documents. This grant also opens workspace management, which honors
  the dedicated grants of previously issued keys. Both require owners in
  `VEDASILA_PERSONAL_KEYS_EDIT_SUBJECTS`:
  exact subjects of the current issuer, empty by default. Check that list, the
  group and the account on every request, and refuse the whole key with `edit`
  when its owner is not listed. Never add `edit` to existing keys or to the
  default scopes. `MCP_ENABLE_WRITES` governs the shared key and OAuth only and
  the list personal keys only: neither may widen the other. Never open
  maintenance or reindexing to these keys. Show a key once and keep only its digest. Log its public identifier,
  not the key, its name or the account. Their table has no schema version, so that
  earlier releases still start.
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
transports and stale reference refusal against disposable services.

When the internal release tooling is present, review the export allowlist for every
new source, test or runtime asset. Build and test the exported tree independently.
Keep infrastructure settings and private reviews out of the distribution. Verify
the source revision and image digest before promoting a tested image.
