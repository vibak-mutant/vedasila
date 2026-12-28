# VedaSila documentation

## First run

1. [Start the demo](quickstart.md#start-the-cpu-stack) with `docker compose up -d`.
2. [Read a section through MCP](quickstart.md#read-a-section-through-mcp) and check it against the bundled handbook.
3. [Connect your Git repository](quickstart.md#add-your-own-git-source).

For Kubernetes, [install with Helm](../charts/vedasila/README.md).

## Find and verify answers

- [Choose an MCP tool](search.md#choosing-a-tool) and [verify a result](sources.md#reading-a-search-result) at its indexed revision.
- [Read documents in a browser](web.md).
- [Interpret scope and validity](search.md#scope-versus-validity).

## Configure an installation

- [Set up storage and sources](configuration.md#storage-and-sources).
- [Serve several clients from one installation](workspaces.md) with workspaces.
- [Build and run the server outside Compose](configuration.md#build-and-run).
- [Separate operational, research and archive collections](search.md#search-scopes).
- [Select embedding and ranking models](configuration.md#models) and [choose languages](configuration.md#language-selection).
- [Review access boundaries](configuration.md#access-boundaries) before exposing the service.

## Operate and extend

- [Follow a request through the system](operations.md#request-flow).
- [Check readiness](operations.md#checks-after-startup) and [diagnose failures](operations.md#failure-diagnosis).
- [Understand synchronization and recovery](sources.md#synchronization-and-recovery) and [plan backups and upgrades](operations.md#backup-and-upgrade).
- [Run the CPU benchmark and interpret GPU results](benchmarks.md).
- [Run unit, PostgreSQL and MCP integration tests](operations.md#verify).
- [Add a read-only provider](sources.md#adding-a-read-only-file-provider).
