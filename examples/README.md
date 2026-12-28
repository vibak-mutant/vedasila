# Smoke test with one Git repository

1. Create a demo repository with the branch `main` on any Git server with HTTPS
   or SSH access. Copy the contents of `examples/demo-repo/` to the root of the
   repository, commit and push them. The tracked filename must be
   `docs/index.md`.
2. In a local VedaSila installation, set `OLLAMA_URL` and `OLLAMA_MODEL` to a
   working embedding backend and model, and set a local `MCP_API_KEY`. The server
   needs a writable clone directory and read access to the remote. Use the
   following source configuration, replacing the URL with the clone URL of your
   repository.

   ```sh
   export GIT_CACHE_DIR="$HOME/.cache/vedasila/git"
   export REPOS_CONFIG='[{"name":"handbook","source_type":"git","url":"https://git.example.org/team/demo.git","branch":"main","path":"","extensions":[".md"],"interval":"30s"}]'
   export RERANK_ENABLED=false
   ```

   The profile uses repository-relative paths such as `docs/index.md`, so this
   example indexes the root of the dedicated demo repository.

3. Start VedaSila on port 8000 and wait until `GET /readyz` returns HTTP 200.
   From the VedaSila checkout, in the same network namespace and with the server's
   `MCP_API_KEY` in the environment, run:

   ```sh
   ./vedasila smoke --profiles-file examples/smoke-profiles.json --profile demo
   ```

The CLI checks that both fast and accurate search return `handbook/docs/index.md`
and that its table of contents lists **Assembly** before **Inspection**.
Success ends with `SUMMARY profile=demo failed=0 ran=3`. An unavailable
reranker can fall back to hybrid ranking for this example. The profile
still requires the expected result from both searches.

Profiles that set both `metrics` and `freshness_repo` also check the last
successful poll timestamp. It must be at most 15 minutes old and no more
than one minute ahead of the smoke runner's clock. This demo omits that check.

For an installation with a published documentation site, supply trusted site
and search origins in a separate browser profile. With Playwright available,
run `node scripts/smoke-browser.cjs --profiles-file examples/browser-smoke-profiles.json --profile demo < site-token`.
Configure the example origins for that installation first and supply the
site bearer on standard input.

## Search and read a revision-pinned section

From the checkout, with Go, the Docker CLI and a running local Docker daemon:

```sh
go test -tags=integration -run '^TestPublicSearchReadSection$' -count=1 -v -timeout 3m ./cmd/vedasila
```

The test builds the server, starts a disposable PostgreSQL 17 container
(`pgvector/pgvector:pg17`) and indexes the Markdown files in `demo-repo/docs`
from a local Git remote over HTTPS, which needs Git with git-http-backend. A
local HTTP fixture supplies deterministic embeddings. No credentials or model
downloads are needed. Docker may pull the PostgreSQL image on first use.

Six labelled queries in `cmd/vedasila/testdata/search_golden.json` each run in
fast and accurate mode. The test checks the first result and its Git blob ID,
then passes the server-supplied arguments back to `read_section`. It compares
the returned text with the original Markdown and verifies the same reference
fails after the source changes. Two additional empty-gold control queries are
available to the scoring benchmark. These deterministic vectors test the
retrieval pipeline; model quality depends on the embedding and reranking
services deployed with the corpus.

## Synchronization and section reads

For a repeatable local test of synchronization and section reads, run the
following command on a machine with Git (including git-http-backend), Go and
Docker.

```sh
go test -tags=integration -run '^TestUniversalGitSearchReadSection$' -count=1 -v -timeout 3m ./cmd/vedasila
```

The test serves a local Git remote over HTTPS, updates and deletes documents,
verifies current search results and checks that previously issued section
references are refused as stale.

## Release image acceptance with Gitea

With Docker, Python 3, OpenSSL and ssh-keygen installed, run the following
command in the checkout. Supply the immutable image reference of the release.

```sh
scripts/gitea-acceptance/local.sh "$RELEASE_IMAGE"
```

The script starts Gitea 1.24.7, PostgreSQL with pgvector, a deterministic
embedding service and the released MCP server on an isolated loopback network.
It creates a public fixture repository. HTTPS uses a temporary trusted
certificate and an access token through a credential helper. SSH uses a
repository-scoped deploy key and the fixture's verified host key. Both may
write. The driver first has
both clones removed inside the server container and waits, without reading, for
polling to restore them within the interval. It then changes
and deletes a document through Gitea, checks current MCP results for both
transports, and checks that references to the original and updated versions are
refused as stale once the file changes or is deleted. It creates, updates and
deletes a file through each transport, checks the pushed commits in Gitea and
that a conflicting update commits nothing. It runs `patch_section` and
`insert_section` through each transport while a server-side hook moves the
branch during the first push, and checks that the other writer's section and the
edit are both kept. Finally it replaces both credentials
with read-only ones and checks that writes are rejected after a single push
attempt, counted per transport in the Gitea request log. The server log must not
contain the credentials. A successful run prints the image and revisions.
