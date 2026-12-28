# Deployment configuration

For a local trial follow the [quick start](quickstart.md). The following settings
are process environment variables. Restart the server after changes. Check the
Compose service environment before assuming a host variable reaches the process.

## Storage and sources

Use `DATABASE_URL` for a persistent PostgreSQL installation with pgvector
0.8.0 or later to support iterative HNSW scans on filtered searches.
Give the service a dedicated database and the permissions to run schema migrations.
A Git source needs a writable `GIT_CACHE_DIR` for disposable clones of depth one.
It does not need a persistent volume. Keep secrets outside repository URLs, JSON
and container layers.

`REPOS_CONFIG` is a JSON array. Choose stable, unique names. A source name
identifies indexed data, so avoid reusing a retired name for unrelated content.
A name must not start with `configured:` preceded by the control character
U+001F. The server keeps this prefix for its storage keys and refuses to start
with such a name, before it changes the list of workspaces.
The following configuration indexes two repositories without Atlas.

```json
[
  {"name":"manual","source_type":"git","url":"https://github.com/example/manual.git","branch":"main","path":"docs","extensions":[".md"],"interval":"60s","corpus_roots":{"research":"docs/lab","archive":"docs/retired"}},
  {"name":"guide","source_type":"git","url":"ssh://git@gitea.example.org/team/guide.git","branch":"main","extensions":[".md"]}
]
```

For Git sources, `"exclude":["docs/private"]` excludes that path
and its descendants. Paths are relative to the repository root. A trailing
`/`, `/*` or `/**` has the same meaning. Other wildcard patterns are rejected.
Atlas does not support this setting. Keep private content in a separate repository
when different users need different access rights.

`source_type` may be omitted and then means `git`. Every Git source needs `url`
and `branch`, and `path` is relative to the repository root. The former
`gitlab` type was removed. See the [upgrade notes](operations.md#replace-a-gitlab-source).

Replace both example URLs. Verify the branch and path exist: a source whose
[path is not in the branch](sources.md#a-configured-path-that-is-not-in-the-branch)
fails its polls and keeps its index unchanged. Use a credential
helper for authenticated HTTPS. For SSH mount a read-only key and a verified
known_hosts file for the runtime user. The [Helm chart](../charts/vedasila/README.md#ssh-sources)
mounts both from a Secret. The transport is non-interactive and
rejects unknown host keys. HTTPS remotes must speak smart HTTP because the clone
is shallow. File URLs are unsupported. Only select trusted remotes.

### Write access

A source needs write access to its branch only if you enable editing, with
`MCP_ENABLE_WRITES=true` for the shared key and OAuth or with
`VEDASILA_PERSONAL_KEYS_EDIT_SUBJECTS` for
[personal keys](personal-keys.md#let-chosen-accounts-edit). Set the commit identity with
`VEDASILA_COMMIT_AUTHOR_NAME` (default `VedaSila`) and
`VEDASILA_COMMIT_AUTHOR_EMAIL` (default `vedasila@localhost`).

- SSH: use a deploy key with write access, restricted to the repository.
  Mount it as described for [SSH sources](#storage-and-sources).
- HTTPS: use a token limited to writing that repository and hand it to Git with
  a credential helper. The following reads it from the `GIT_WRITE_TOKEN`
  variable, which your secret store supplies. Replace the host and user name.

```sh
export GIT_CONFIG_COUNT=1
export GIT_CONFIG_KEY_0=credential.https://git.example.org.helper
export GIT_CONFIG_VALUE_0='!f() { test "$1" = get && printf "username=vedasila\npassword=%s\n" "$GIT_WRITE_TOKEN"; }; f'
```

If `GIT_CONFIG_COUNT` is already in use, append with the next index. The
variables apply to every Git source of the instance. Scope the helper to a host
or repository URL as shown. A helper or header without a URL reaches only the
[servers of configured sources](workspaces.md#repository-addresses-and-credentials),
and askpass programs are switched off.

With Compose put the equivalent in `compose.override.yaml`. The shipped file
already uses index 0 for the demo certificate, and `$$` keeps Compose from
expanding the variable.

```yaml
services:
  vedasila:
    environment:
      GIT_WRITE_TOKEN: ${GIT_WRITE_TOKEN}
      GIT_CONFIG_COUNT: "2"
      GIT_CONFIG_KEY_1: credential.https://git.example.org.helper
      GIT_CONFIG_VALUE_1: '!f() { test "$$1" = get && printf "username=vedasila\npassword=%s\n" "$$GIT_WRITE_TOKEN"; }; f'
```

For optional Atlas access supply an API endpoint and reference a secret by its
environment name. The Atlas adapter is independent of Git.

```json
[
  {"name":"guide","source_type":"git","url":"https://git.example.org/team/guide.git","branch":"main","path":"docs","extensions":[".md"]},
  {"name":"architecture","source_type":"atlas_api","api_url":"https://atlas.example.org","api_key_env":"ATLAS_API_KEY"}
]
```

## Web interface

`VEDASILA_WEB=true` serves a read-only interface below `/ui/`, off by default.
Readers sign in with `MCP_API_KEY`. Set `VEDASILA_WEB_SESSION_KEY`, a secret of
at least 32 characters, so that sessions survive restarts and work across
replicas, and `VEDASILA_WEB_SESSION_TTL` to change their 12h lifetime. Behind a
reverse proxy set `VEDASILA_WEB_TRUSTED_PROXIES` to its addresses, so that
failed sign-ins are limited by reader. See [web interface](web.md).

With OAuth enabled readers can also sign in through its provider. Set
`VEDASILA_WEB_OIDC_CLIENT_ID`, `VEDASILA_WEB_OIDC_CLIENT_SECRET` and
`VEDASILA_WEB_OIDC_REDIRECT_URL`, and `VEDASILA_WEB_OIDC_GROUP` to admit one
group only. See [single sign-on](web.md#single-sign-on).

`VEDASILA_PERSONAL_KEYS=true` lets these readers make keys for their own MCP
clients. It needs PostgreSQL, Keycloak and three more settings, see
[personal access keys](personal-keys.md). They search and read.
`VEDASILA_PERSONAL_KEYS_EDIT_SUBJECTS`, empty by default, names the accounts which
may also make [keys for editing](personal-keys.md#let-chosen-accounts-edit).

The same accounts may
[add workspaces](workspaces.md#add-a-workspace-in-the-web-interface) in the
interface, from any HTTPS or SSH repository and without a limit of their number.
Read [which credentials reach such a repository](workspaces.md#repository-addresses-and-credentials).
`REPOS_CONFIG=[]` starts an installation without any source.

## Models

| Setting | Usage |
| --- | --- |
| EMBEDDER_BACKEND | `ollama` (default) or `tei` |
| OLLAMA_URL, OLLAMA_MODEL | Required for either backend. Use the endpoint reachable from the server container and the exact deployed model name. |
| EMBEDDING_DIM | Defaults to 1024. Match the model output. Check before ingesting data. |
| EMBED_QUERY_PREFIX, EMBED_DOC_PREFIX | Use the model's query and passage instructions, including spaces. |
| OLLAMA_SEARCH_URL | Optional separate query endpoint. Keep the same model, dimensions and normalization as indexing. |
| RERANK_URL, RERANK_FALLBACK_URL | Optional primary and standby cross-encoder endpoints. |
| RERANK_ENABLED | Set to false to disable reranking. Without an endpoint no reranker is started. |
| RERANK_TIMEOUT | Request timeout, default 5s. |
| RERANK_POOL, RERANK_FALLBACK_POOL, RERANK_HEADING_POOL | Candidate budgets, default 50, 16 and 20. |

## Language selection

The default `VEDASILA_LANGUAGES=en,ru,de,fr,es` combines all built-ins. Use
`en` for a minimal installation. To customize vocabulary copy a complete
[language file](../internal/sectionmeta/dictionaries/en.yaml) into a mounted directory,
set `VEDASILA_DICTIONARY_DIR` to its container path and restart. A matching file
replaces that language. Missing files fall back to embedded versions.
A new language requires a two- or three-letter lowercase code in the list and
a corresponding YAML file. Use one document with six nonempty lists. For example:

```yaml
prod: [prod, production, live]
test: [test, staging]
current: [currently, now, today]
proposal: [proposal, proposals]
historical: [archive, historical]
experiment: [experiment, benchmark]
```

Avoid ambiguous terms. Using the same word for production and test fails startup.
These terms affect intent and passage classification. Full-text stemming and
the languages supported by the embedding model are separate concerns.

## Access boundaries

The application defaults to port 8000. Bind to loopback on an untrusted host or
put it behind a TLS proxy. Protect metrics and internal routes separately.

- The [web interface](web.md), if enabled, shows every configured source to a
  holder of the API key and, with single sign-on, to everybody whose token
  `/mcp` accepts, limited by `VEDASILA_WEB_OIDC_GROUP` if set.

- Supply `MCP_API_KEY` and send it via `X-Api-Key`, or enable OAuth with
  `OAUTH_ENABLED=true`, `OAUTH_ISSUER` and `OAUTH_AUDIENCE`. Set
  `OAUTH_JWKS_URL` explicitly for providers without the default Keycloak path.
  Check `OAUTH_RESOURCE_URL`, `OAUTH_AUTH_SERVERS` and `OAUTH_REQUIRED_SCOPES`
  against your provider. Omit the API key for OAuth-only installations.
- Give each integration an OAuth client of its own with the `client_credentials`
  grant. [Personal access keys](personal-keys.md) are for people. They search and
  read, and edit only for accounts which you list.
- Do not enable `MCP_AUTH_DISABLED` outside isolated development.
- Leave `MCP_ENABLE_WRITES` and `MCP_ENABLE_MAINTENANCE` disabled for readers.
  These are installation-wide capabilities for the shared key and every accepted
  OAuth token. `MCP_ENABLE_WRITES` covers every Git source whose credential allows
  writing. It does not open editing to personal keys: that takes
  `VEDASILA_PERSONAL_KEYS_EDIT_SUBJECTS`, which covers the same sources and works
  without it. Maintenance is never open to personal keys. Use separate instances for different
  trust boundaries. A repository filter is not per-user authorization.
- Keep `MCP_PUBLIC_SEARCH_REPOS` empty unless you intend to publish documents
  anonymously. `WEB_SEARCH_ORIGIN` only controls cross-origin browser access.

## Build and run

Use Go as specified in `go.mod`, or build the container with `docker build -t vedasila:local .`. A persistent installation needs PostgreSQL with the vector extension, an embedding endpoint (Ollama or TEI), and read access to a Git repository. Start with the [sample document and smoke profile](../examples/README.md). The Atlas adapter is optional. Omit Atlas sources to run entirely without it.

Here is a local configuration for a Git source using Ollama. Supply the two credential-bearing variables from your local secret store. Set DATABASE_URL to the database connection string and MCP_API_KEY to an application key. For a private repository also set up a [credential helper or SSH key](#storage-and-sources) with read access. The model must already be loaded or available to Ollama.

```sh
export MCP_HOST=127.0.0.1
export MCP_PORT=8000
export GIT_CACHE_DIR="$HOME/.cache/vedasila/git"
export REPOS_CONFIG='[{"name":"handbook","url":"https://git.example.org/team/handbook.git","branch":"main","extensions":[".md"],"interval":"30s"}]'
export EMBEDDER_BACKEND=ollama OLLAMA_URL=http://127.0.0.1:11434
export OLLAMA_MODEL=qwen3-embedding:0.6b EMBEDDING_DIM=1024
go build -o ./vedasila ./cmd/vedasila
./vedasila
```

Wait for `GET /readyz`. Connect the MCP client to `http://127.0.0.1:8000/mcp` with the configured API key in the `X-Api-Key` header. Call `search_documents` with a query and the configured repo name. Pass the structured result's `read_section` arguments, including `expected_revision`, to `read_section` before citing a passage. If the revision check fails, the file has changed since the search. Repeat the original search in the same scope.
