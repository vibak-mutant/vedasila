# Run VedaSila locally with Docker Compose

Use a trusted checkout, Docker with the Compose v2 plugin or newer, and a free
loopback port (default 8000). Allow space for the container images,
embedding model and PostgreSQL. The first run needs internet access
for downloads. No GPU, external Git account, access token, reranker or Atlas
server is required for the demo. Only the application port is published.

## Start the CPU stack

Run this command at the repository root. No setup files are required. Keep your
existing `.env` if you already configured this installation.

```sh
docker compose up -d
```

Compose pulls two prebuilt `linux/amd64` images from GitHub Container Registry.
The demo requires no local image builds.

| Service | Image |
| --- | --- |
| Engine | `ghcr.io/vibak-mutant/vedasila:1.2.4` |
| Sample Git server | `ghcr.io/vibak-mutant/vedasila-demo:1.2.4` |

The sample server serves three Markdown documents from a temporary
read-only HTTPS Git remote. Its certificate is trusted only
for that remote. Ollama downloads `qwen3-embedding:0.6b` on the first run.
The one-shot services `credentials` and `model` should exit with status 0.
VedaSila starts once the model, database and demo remote are ready. The
download and CPU indexing times depend on the host and network.

```sh
curl --retry 60 --retry-delay 5 --retry-all-errors --max-time 5 -fsS http://127.0.0.1:8000/readyz &&
docker compose exec -T vedasila vedasila smoke --key-file /run/api/key --profiles-file /profiles.json --profile demo
```

The first request may encounter a connection reset during startup or HTTP 503
while the initial index is being built. The command uses curl 7.71 or newer
to retry and runs the smoke check only after HTTP 200. Expect
`SUMMARY profile=demo failed=0 ran=3`. This checks the search results and
heading order. On a busy CPU, the first search can time out while the model
is still indexing headings. The demo sets `retry_embedding_timeout` to
`true` and makes up to six attempts per search, two seconds apart.
Full-text fallback alone never passes the check. Other profiles default
to a single attempt. To diagnose startup, inspect
`docker compose logs model db demo vedasila`.
For a port conflict, change `VEDASILA_PORT` in `.env`, run `docker compose up -d`
and substitute the new port in the host URLs.

## Read a section through MCP

Each installation gets a random API key in a Docker volume. To supply it to a
local client without printing the key, capture it in the launching shell.

```sh
export VEDASILA_KEY="$(docker compose exec -T vedasila cat /run/api/key)"
```

Configure a Streamable HTTP MCP server at `http://127.0.0.1:8000/mcp` and map
its `X-Api-Key` header to the value of `VEDASILA_KEY` using your client's
secret settings. Keep the key out of chat, version control and logs.
The [web interface](web.md) is at `http://127.0.0.1:8000/ui/` and signs you in
with the same key.

Ask the client to call `search_documents` with
`{"query":"assembly guide","repo":"handbook","k":3}`. Find `docs/index.md`,
pass the returned `read_section` arguments unchanged to `read_section`
and verify the section against the [sample](../examples/demo-repo/docs/index.md).
The result should identify a Git blob revision. The embedding model supports
search. The MCP client provides the model that writes answers.

## Add your own Git source

Choose a trusted, publicly readable HTTPS Git remote with a small Markdown
directory. Replace the example hostname and path in this single line of
`.env`. Keep the demo source for the smoke check.

```dotenv
REPOS_CONFIG='[{"name":"handbook","source_type":"git","url":"https://demo:8443/handbook.git","branch":"main","path":"","extensions":[".md"]},{"name":"manual","source_type":"git","url":"https://git.example.org/team/manual.git","branch":"main","path":"docs","extensions":[".md"]}]'
```

```sh
docker compose up -d
docker compose logs --tail 50 vedasila
```

Wait for the new source to synchronize. Repeat the search and section read
with `repo` set to `manual` and a phrase from your document. Check the file
and revision. Never embed a password or token in a Git URL. For private
sources, configure a read-only credential helper or SSH identity as described
in the [deployment guide](configuration.md#storage-and-sources).

## Reference run

On a Debian 13 host with 16 logical CPUs, Docker 29.10.1 and Compose 5.8.1,
the demo took 31 seconds from `docker compose up -d` to the first successful
`/readyz` check. The volumes were empty and all container images were already
present. This included downloading the 639 MB model and indexing three Markdown
files on CPU. Allow extra time to pull images on a new host.

## Stop and restart

Use `docker compose down` to stop the stack and `docker compose up -d` to start
it again. Keep the same Compose project name. Named volumes retain the model,
database and credentials. The Git clone lives in the container and is rebuilt
from the remote. Deleting volumes can permanently lose credentials. This profile is intended for a local
workstation. Use managed secrets, restricted network access, pinned images and
a dedicated database role before adapting it for a shared deployment.
