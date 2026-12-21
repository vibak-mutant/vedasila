# Smoke test with one GitLab repository

1. Create a demo GitLab project on branch `main`. Copy the contents of
   `examples/demo-repo/` to the root of that project and commit them. The
   tracked filename must be `docs/index.md`.
2. In a local VedaSila installation, configure `GITLAB_URL` and a
   `GITLAB_TOKEN` with read access to that project. Set `OLLAMA_URL` and
   `OLLAMA_MODEL` to a working embedding backend and model, and set a local
   `MCP_API_KEY`. Use the following source configuration, replacing
   `your-group/your-demo` with the GitLab project path.

   ```sh
   export REPOS_CONFIG='[{"name":"handbook","project":"your-group/your-demo","branch":"main","path":"","extensions":[".md"],"interval":"30s"}]'
   export RERANK_ENABLED=false
   ```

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
(`pgvector/pgvector:pg17`) and indexes the Markdown files in `demo-repo/docs`.
Local HTTP fixtures supply the GitLab tree and raw files and deterministic
embeddings. No credentials or model downloads are needed. Docker may pull the
PostgreSQL image on first use.

Six labelled queries in `cmd/vedasila/testdata/search_golden.json` each run in
fast and accurate mode. The test checks the first result and its Git blob ID,
then passes the server-supplied arguments back to `read_section`. It compares
the returned text with the original Markdown and verifies the same reference
fails after the source changes. Two additional empty-gold control queries are
available to the scoring benchmark. These deterministic vectors test the
retrieval pipeline; model quality depends on the embedding and reranking
services deployed with the corpus.

## Smoke test with a universal Git source

Push the same demo files to a Git remote and set the source and cache below.
Replace the example URL with the HTTPS or SSH clone URL of your repository.
The server needs a writable cache directory and read access to the remote.

```sh
export GIT_CACHE_DIR="$HOME/.cache/vedasila/git"
export REPOS_CONFIG='[{"name":"handbook","source_type":"git","url":"https://git.example.org/team/demo.git","branch":"main","path":"","extensions":[".md"],"interval":"30s"}]'
```

The profile uses repository-relative paths such as `docs/index.md`, so this
example indexes the root of the dedicated demo repository. Set the database,
embedding and MCP credentials as in the main README.
Start the service and run the same demo smoke profile. For a repeatable
local test of synchronization and section reads, run the following command
on a machine with Git (including git-http-backend), Go and Docker.

```sh
go test -tags=integration -run '^TestUniversalGitSearchReadSection$' -count=1 -v -timeout 3m ./cmd/vedasila
```

The test serves a local Git remote over HTTPS, updates and deletes documents,
and verifies both current search results and previously issued section references.

## Release image acceptance with Gitea

With Docker, Python 3, OpenSSL and ssh-keygen installed, run the following
command in the checkout. Supply the immutable image reference of the release.

```sh
scripts/gitea-acceptance/local.sh "$RELEASE_IMAGE"
```

The script starts Gitea 1.24.7, PostgreSQL with pgvector, a deterministic
embedding service and the released MCP server on an isolated loopback network.
It creates a public fixture repository. HTTPS reads use anonymous Git access
with a temporary trusted certificate. SSH reads use a repository-scoped,
read-only deploy key and the fixture's verified host key. The driver changes
and deletes a document through Gitea, checks current MCP results for both
transports, and reads the original and updated sections by their Git blob
revisions after deletion. A successful run prints the image and revisions.
