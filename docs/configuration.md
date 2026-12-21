# Deployment configuration

For a local trial follow the [quick start](quickstart.md). The following settings
are process environment variables. Restart the server after changes. Check the
Compose service environment before assuming a host variable reaches the process.

## Storage and sources

Use `DATABASE_URL` for a persistent PostgreSQL installation with pgvector
0.8.0 or later to support iterative HNSW scans on filtered searches.
Give the service a dedicated database and the permissions to run schema migrations.
Use a persistent, writable `GIT_CACHE_DIR` for plain Git. Keep secrets outside
repository URLs, JSON and container layers.

`REPOS_CONFIG` is a JSON array. Choose stable, unique names. A source name
identifies indexed data, so avoid reusing a retired name for unrelated content.
The following configuration indexes two repositories without Atlas.

```json
[
  {"name":"manual","source_type":"git","url":"https://github.com/example/manual.git","branch":"main","path":"docs","extensions":[".md"],"interval":"60s","corpus_roots":{"research":"docs/lab","archive":"docs/retired"}},
  {"name":"guide","source_type":"git","url":"ssh://git@gitea.example.org/team/guide.git","branch":"main","extensions":[".md"]}
]
```

For Git and GitLab sources, `"exclude":["docs/private"]` excludes that path
and its descendants. Paths are relative to the repository root. A trailing
`/`, `/*` or `/**` has the same meaning. Other wildcard patterns are rejected.
Atlas does not support this setting. Keep private content in a separate repository
when different users need different access rights.

Replace both example URLs. Verify the branch and path exist. Use a credential
helper for authenticated HTTPS. For SSH mount a read-only key and a verified
known_hosts file for the runtime user. The transport is non-interactive and
rejects unknown host keys. File URLs are unsupported. Only select trusted remotes.

For GitLab API access set `GITLAB_URL` and `GITLAB_TOKEN`. For optional Atlas
access supply an API endpoint and reference a secret by its environment name.
The API adapter is independent of plain Git.

```json
[
  {"name":"guide","source_type":"gitlab","project":"team/guide","branch":"main","path":"docs","extensions":[".md"]},
  {"name":"architecture","source_type":"atlas_api","api_url":"https://atlas.example.org","api_key_env":"ATLAS_API_KEY"}
]
```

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

- Supply `MCP_API_KEY` and send it via `X-Api-Key`, or enable OAuth with
  `OAUTH_ENABLED=true`, `OAUTH_ISSUER` and `OAUTH_AUDIENCE`. Set
  `OAUTH_JWKS_URL` explicitly for providers without the default Keycloak path.
  Check `OAUTH_RESOURCE_URL`, `OAUTH_AUTH_SERVERS` and `OAUTH_REQUIRED_SCOPES`
  against your provider. Omit the API key for OAuth-only installations.
- Do not enable `MCP_AUTH_DISABLED` outside isolated development.
- Leave `MCP_ENABLE_GITLAB_WRITES` and `MCP_ENABLE_MAINTENANCE` disabled for readers.
  These are installation-wide capabilities. Use separate instances for different
  trust boundaries. A repository filter is not per-user authorization.
- Keep `MCP_PUBLIC_SEARCH_REPOS` empty unless you intend to publish documents
  anonymously. `WEB_SEARCH_ORIGIN` only controls cross-origin browser access.

## Build and run

Use Go as specified in `go.mod`, or build the container with `docker build -t vedasila:local .`. A persistent installation needs PostgreSQL with the vector extension, an embedding endpoint (Ollama or TEI), and read access to a Git repository. Start with the [sample document and smoke profile](../examples/README.md). The Atlas adapter is optional. Omit Atlas sources to run entirely without it.

Here is a local configuration for a GitLab source using Ollama. Supply the three credential-bearing variables from your local secret store. Set DATABASE_URL to the database connection string, GITLAB_TOKEN to a GitLab token with read access, and MCP_API_KEY to an application key. The model must already be loaded or available to Ollama.

```sh
export MCP_HOST=127.0.0.1
export MCP_PORT=8000
export GITLAB_URL=https://gitlab.example.org
export REPOS_CONFIG='[{"name":"handbook","project":"example/handbook","branch":"main","extensions":[".md"],"interval":"30s"}]'
export EMBEDDER_BACKEND=ollama OLLAMA_URL=http://127.0.0.1:11434
export OLLAMA_MODEL=qwen3-embedding:0.6b EMBEDDING_DIM=1024
go build -o ./vedasila ./cmd/vedasila
./vedasila
```

Wait for `GET /readyz`. Connect the MCP client to `http://127.0.0.1:8000/mcp` with the configured API key in the `X-Api-Key` header. Call `search_documents` with a query and the configured repo name. Pass the structured result's `read_section` arguments, including `expected_revision`, to `read_section` before citing a passage. Universal Git reads a previously indexed version from the repository cache. If the GitLab revision check fails, repeat the original search in the same scope.
