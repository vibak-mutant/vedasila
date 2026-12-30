# VedaSila

**Knowledge is power.** Give AI agents a way to search your Markdown repositories
and cite the exact section they read.

VedaSila indexes Git repositories and serves them over the Model Context Protocol
(MCP). Search combines keyword and vector matches. Each result with a revision
carries the arguments an agent needs to open the supporting passage.
Your MCP client writes the answer. You can also read the documents in a browser. The web interface is available in English, Russian, Spanish, French and German.

[Documentation](docs/README.md) · [Quick start](docs/quickstart.md) · [MCP tools](docs/search.md) · [Operations](docs/operations.md)

## Install on Kubernetes

With Helm 3 and a default Kubernetes StorageClass, install the public chart:

```sh
helm upgrade --install vedasila oci://ghcr.io/vibak-mutant/charts/vedasila \
  --version 0.6.1 --namespace vedasila --create-namespace \
  --wait --timeout 30m
kubectl -n vedasila port-forward svc/vs-vedasila 8000:8000
```

Connect your MCP client to `http://localhost:8000/mcp`. Retrieve the API key
from the `vs-vedasila-credentials` Secret and configure it as `X-Api-Key`.
The chart provisions PostgreSQL with pgvector and Ollama with persistent volumes.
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

To check the same source yourself, open the [web interface](http://127.0.0.1:8000/ui/),
sign in with the API key and choose **Assembly guide** in the tree, or search
for it in the header. The [web interface](docs/web.md) shows tables, highlighted code, admonitions, Mermaid diagrams and pictures, in
a light or dark theme.

On desktop, hover over search to highlight the field. Use **Ctrl+K** or
**⌘K** to jump to it.

With [single sign-on](docs/web.md#single-sign-on), hover over **Profile**, or over **Sign out** where personal keys are not configured, to see the name supplied by your identity provider.

Editors can [register or delete workspaces through MCP](docs/workspaces.md#manage-workspaces-through-mcp)
with explicit personal-key permissions.

![VedaSila showing the assembly guide of the sample handbook](docs/images/web.png)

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

## Serve several clients

One installation can hold the documentation of several clients. A workspace per
client gives each its own tree and search, from a dedicated repository, a
directory of a shared one or both. Workspaces separate the work, not the access:
every reader sees all of them and every editing key can edit all of them.
Accounts which may edit can add a workspace in the web interface with a name, a
Git URL, a branch and a folder, without a change of the configuration or a
restart. An installation can also start without a repository and connect the
first one there. See [workspaces](docs/workspaces.md).

## Let agents edit

Editing is off by default. With `MCP_ENABLE_WRITES=true` agents that use the
shared key or OAuth can create, update and delete files and edit single sections in Git repositories over HTTPS
or SSH. Each change is a commit that names the caller. An
update or delete of a file must state the revision the agent read, so it never
overwrites a newer change. A section edit is applied to the current file and
keeps changes made to other sections.
Give the source a [credential with write access](docs/configuration.md#write-access)
and see [writing to a Git source](docs/sources.md#writing-to-a-git-source).
Personal access keys can be issued without an expiration date. They do not follow this switch: they edit only for
[accounts which you list](docs/personal-keys.md#let-chosen-accounts-edit).

## How it works

```mermaid
flowchart LR
    G[Git repositories] --> P[Source poller]
    P -->|Sections and headings| I[(PostgreSQL + pgvector)]
    P -->|Document text| E[Embedding service]
    E -->|Document vectors| I
    A[MCP client] -->|search_documents| S[Hybrid search]
    S <-->|Query and vector| E
    S <-->|Ranked matches| I
    S -->|Section references| A
    A -->|read_section| R[Revision check]
    R -->|Source passage| A
    G -->|Current files| W[Web interface]
```

- **Search by intent and exact terms.** Choose Ollama or TEI and optionally
  [add a reranker](docs/configuration.md#models). If query embedding fails,
  full-text search still respects repository and collection filters.
- **Keep current and historical guidance separate.** Configure
  [search scopes](docs/search.md#search-scopes) per repository. Clients can
  explicitly search research, archives or all collections.
- **Verify the evidence.** Pass the selected hit's `read_section` object unchanged.
  If the file has changed or was deleted since the search, the read is refused
  as stale instead of returning different text. VedaSila keeps no Git history.
  See [source adapters](docs/sources.md).
- **Know what is not searchable.** Git files over 2 MiB are left out of the
  index with a warning and a [metric](docs/operations.md#public-sources-and-readiness).
  The rest of the repository stays searchable.

## Deployment choices

The local demo binds to loopback. Before sharing an installation, review the
[access settings](docs/configuration.md#access-boundaries), persist the database
and check [backup and upgrade procedures](docs/operations.md#backup-and-upgrade).
PostgreSQL is the only state to keep. Git clones are rebuilt from the remotes.
Editing, [personal access keys](docs/personal-keys.md) and the Atlas adapter are
optional. A new personal key is made only after Keycloak confirms a live session
of the same account, without asking for the password again.

For a native deployment, see [build and run](docs/configuration.md#build-and-run).
For development, see [tests](docs/operations.md#verify) and
[embedding benchmarks](docs/benchmarks.md).

### Upgrading from 1.0.0

The `gitlab` source type, reading earlier revisions and the Git cache volume are
gone, and the editing tools have a new contract. Follow the
[upgrade notes](docs/operations.md#upgrading-from-100) before you roll out.

## License

VedaSila is available under the [MIT License](LICENSE). The container includes
a copy at `/usr/share/licenses/vedasila/LICENSE`. Dependencies and system
packages retain their own licenses. See the [third-party notices](licenses/README.md).
