# VedaSila

**Knowledge is power.** Give AI agents a way to search your Markdown repositories
and cite the exact section they read.

VedaSila indexes Git repositories and serves them over the Model Context Protocol
(MCP). Search combines keyword and vector matches. Each result with a pinned
revision carries the arguments an agent needs to open the supporting passage.
Your MCP client writes the answer. You can also search and read in a browser.

[Documentation](docs/README.md) · [Quick start](docs/quickstart.md) · [MCP tools](docs/search.md) · [Operations](docs/operations.md)

## Install on Kubernetes

With Helm 3 and a default Kubernetes StorageClass, install the public chart:

```sh
helm upgrade --install vedasila oci://ghcr.io/vibak-mutant/charts/vedasila \
  --version 0.3.1 --namespace vedasila --create-namespace \
  --wait --timeout 30m
kubectl -n vedasila port-forward svc/vs-vedasila 8000:8000
```

Connect your MCP client to `http://localhost:8000/mcp`. Retrieve the API key
from the `vs-vedasila-credentials` Secret and configure it as `X-Api-Key`.
The chart provisions PostgreSQL with pgvector, Ollama, and persistent volumes.
See the [Helm guide](charts/vedasila/README.md) for external services and upgrades.

## Try it locally

From the repository root, run this command with Docker Compose v2 or later.

```sh
docker compose up -d
```

Compose pulls the prebuilt VedaSila and demo Git server images from GHCR
for Linux on amd64. It starts PostgreSQL with pgvector, downloads
`qwen3-embedding:0.6b` through Ollama and indexes a sample Git handbook.
You need internet access for downloads and a free local port 8000. The demo
runs on CPU without a Git account, Atlas server or configuration file.

Wait for `vedasila` to show **healthy** in `docker compose ps`.
[Check startup and run the smoke test](docs/quickstart.md#start-the-cpu-stack)
if indexing takes longer than expected.

### Get your first answer

Load the generated API key into the shell that launches your MCP client.

```sh
export VEDASILA_KEY="$(docker compose exec -T vedasila cat /run/api/key)"
```

Add a Streamable HTTP server at `http://127.0.0.1:8000/mcp`. In the client's
secret settings, map the `X-Api-Key` header to the value of `VEDASILA_KEY`.
Keep the key out of prompts and version control.

> In the handbook repository, search for “assembly guide”. Read the Inspection
> section at the indexed revision. What should I check after installing the
> bracket? Cite the file and heading.

A supported answer should say that the bracket must sit flush, both screws
must be seated and the alignment marks must meet. Compare the citation with
[docs/index.md → Inspection](examples/demo-repo/docs/index.md#inspection).

To check the same source yourself, open the [local browser](http://127.0.0.1:8000/ui/),
enter the API key in **Connection**, search for `assembly guide` and select a hit.
See [browser access](docs/web.md) for credential handling.

![VedaSila showing the assembly guide and its Git revision](docs/images/section.png)

## Connect your Git repository

For a public HTTPS repository on GitHub, GitLab, Gitea or another Git host,
create or edit `.env` beside `compose.yaml`. Replace the URL, branch and directory
below with your own. This example replaces the demo source in the configuration.

```dotenv
REPOS_CONFIG='[{"name":"manual","source_type":"git","url":"https://git.example.org/team/manual.git","branch":"main","path":"docs","extensions":[".md"]}]'
```

Run `docker compose up -d` again. Once the first sync completes, search for a
known phrase with `repo` set to `manual`. For private sources, use a
[credential helper or read-only SSH key](docs/configuration.md#storage-and-sources).
To keep the demo alongside your source, use the
[two-repository example](docs/quickstart.md#add-your-own-git-source).

## How it works

```mermaid
flowchart LR
    G[Git repositories] --> P[Source poller]
    P -->|Sections and headings| I[(PostgreSQL + pgvector)]
    P -->|Document text| E[Embedding service]
    E -->|Document vectors| I
    A[MCP client or browser] -->|search_documents| S[Hybrid search]
    S <-->|Query and vector| E
    S <-->|Ranked matches| I
    S -->|Section references| A
    A -->|read_section| R[Revision check]
    R -->|Source passage| A
```

- **Search by intent and exact terms.** Choose Ollama or TEI and optionally
  [add a reranker](docs/configuration.md#models). If query embedding fails,
  full-text search still respects repository and collection filters.
- **Keep current and historical guidance separate.** Configure
  [search scopes](docs/search.md#search-scopes) per repository. Clients can
  explicitly search research, archives or all collections.
- **Verify the evidence.** Pass the selected hit's `read_section` object unchanged.
  [Source adapters](docs/sources.md) differ in how they handle later edits
  and deletions. A plain Git source can serve a pinned revision from its cache.

## Deployment choices

The local demo binds to loopback. Before sharing an installation, review the
[access settings](docs/configuration.md#access-boundaries), persist the database
and Git cache, and check [backup and upgrade procedures](docs/operations.md#backup-and-upgrade).
GitLab API editing and the Atlas adapter are optional.

For a native deployment, see [build and run](docs/configuration.md#build-and-run).
For development, see [tests](docs/operations.md#verify) and
[embedding benchmarks](docs/benchmarks.md).

### Git cache migration

If you are upgrading an installation with a legacy Git cache, follow the
[cache migration procedure](docs/operations.md#git-cache-migration) before starting new writers.

## License

VedaSila is available under the [MIT License](LICENSE). The container includes
a copy at `/usr/share/licenses/vedasila/LICENSE`. Dependencies and system
packages retain their own licenses. See the [third-party notices](licenses/README.md).
