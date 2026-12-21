# VedaSila on Kubernetes

Chart 0.3.1 runs VedaSila 1.0.0. By default it provisions PostgreSQL 17 with pgvector, a CPU Ollama server and three persistent volumes. No Atlas server or Kubernetes operator is required. The bundled services are single-instance deployments for a trusted environment. PostgreSQL uses the bootstrap administrator and an unencrypted cluster connection. Ollama has no API authentication. Restrict access with network policies. For production consider managed services with backups, TLS and failover.

## Install from a checkout

Use Helm 3, Kubernetes 1.25 or later, a default StorageClass, and a release name of up to 49 characters without dots. Run the commands below from the repository root. Ensure the cluster can reach the image registries, GitHub and the Ollama model registry. Allow extra memory for inference.

For a new installation Helm creates the namespace, application credentials and storage. Use a dedicated namespace.

```sh
helm upgrade --install kb charts/vedasila -n knowledge --create-namespace --wait --timeout 30m
kubectl -n knowledge port-forward svc/vs-kb 8000:8000
```

The application waits for PostgreSQL. The prepare-model init container uses curl in the application image to check the bundled Ollama server and request a download only when the model is missing. Only the Ollama server needs the Ollama image. The initial source is the public VedaSila documentation. Replace repositories with your own list before indexing private content.

Check `curl -fsS http://localhost:8000/readyz` in another terminal. Connect an MCP client to `http://localhost:8000/mcp` with the key in the `X-Api-Key` header. Call `search_documents` for "embedding" and pass a result's revision and section to `read_section`. For an optional browser UI set `webEnabled: true` and use the port forward.

## Credentials

For release kb the generated Secret is named vs-kb-credentials. It contains independent random 48-character values for MCP_API_KEY and POSTGRES_PASSWORD. Configure your client to read MCP_API_KEY from your credential store. In a private shell you can capture the key without printing it:

```sh
set +x
export VEDASILA_KEY="$(kubectl -n knowledge get secret vs-kb-credentials -o jsonpath='{.data.MCP_API_KEY}' | base64 -d)"
```

Use the variable only with a trusted local client and unset it afterwards. Never share a rendered manifest, Helm debug output or release history. Helm stores the generated Secret in release records. Restrict access and back up credentials alongside the database.

- A connected Helm install reads the existing release Secret and reuses both values on upgrade or reinstall. The installer needs read access to Secrets and PVCs. Uninstall keeps the generated Secret and claims. A missing Secret on upgrade or a retained PostgreSQL claim without credentials stops installation. Recover the original credentials before proceeding.
- For GitOps with offline rendering (including Argo CD), set existingSecret. A fresh helm template render cannot look up cluster state and generates different values each time. Never apply those generated manifests repeatedly.
- To manage credentials yourself, set existingSecret to the name of a dedicated Secret in the release namespace. Include MCP_API_KEY and, for bundled PostgreSQL, POSTGRES_PASSWORD. Supply nonempty values without trailing newlines. All keys are imported as application environment variables. Helm does not manage a separately provisioned Secret.
- For upgrades from chart 0.2.0, explicitly keep the previous existingSecret name (default vedasila). Do not rotate database credentials by changing Helm values.

## Use existing services

Set either switch independently. This example uses both external services and keeps automatic Git cache storage. Save as values.yaml and pass `-f values.yaml` on install and every upgrade.

```yaml
existingSecret: knowledge-credentials
postgresql:
  enabled: false
  externalUrl: postgres://app@db.example.org:5432/knowledge?sslmode=require
ollama:
  enabled: false
embedding:
  backend: ollama
  url: http://ollama.models.svc:11434
  model: qwen3-embedding:0.6b
  dimension: 1024
```

- With externalUrl, put PGPASSWORD and MCP_API_KEY in the named Secret. For custom connection options, omit externalUrl and supply the full DATABASE_URL in the Secret instead. Provide a dedicated database with pgvector 0.8.0 or later and permission to migrate its schema.
- For external Ollama or TEI prepare the model yourself. The chart does not pull models on external servers. Use backend tei for TEI. Keep the same model and dimensions for existing data.
- Switching services changes endpoints only. No database or model data is transferred. Test a restored copy before cutting over and stop any previous writer.

## Storage

| Purpose | Default PVC for release kb | Size | Reuse a claim | Storage class |
| --- | --- | --- | --- | --- |
| PostgreSQL | vs-kb-postgresql | 10Gi | postgresql.existingClaim | postgresql.storageClass |
| Ollama | vs-kb-ollama | 5Gi | ollama.existingClaim | ollama.storageClass |
| Git | vs-kb-cache | 2Gi | existingClaim | cache.storageClass |

Each size is configurable under the corresponding component. Empty storageClass selects the cluster default. A supplied claim takes precedence. Use dedicated writable volumes with fsGroup support (999 for PostgreSQL, 10001 otherwise). PostgreSQL stores data under pgdata on its volume. Never mount an arbitrary existing database volume. Use an external connection or a compatible restored copy. For API-only sources set cache.enabled to false and leave existingClaim empty.

Helm keeps generated PVCs on uninstall or when disabling a component. Preserve the namespace, release name and Secret for reuse. Deleting the namespace can destroy data. Retention is not a backup. POSTGRES_PASSWORD initializes an empty database only. Updating the Secret does not change an existing database password.

## Custom values

Pass a private values file with `-f` on every install and upgrade. Lists replace the defaults. Example:

```yaml
repositories:
  - name: handbook
    source_type: git
    url: https://git.example.org/team/handbook.git
    branch: main
    path: docs
    extensions: [".md"]
ingress:
  enabled: true
  className: nginx
  host: kb.example.org
  tlsSecret: kb-tls
```

The optional Ingress routes only /mcp. Provide a TLS Secret in the same namespace and configure streaming timeouts on your controller. Do not expose metrics or maintenance routes. For OAuth, configure discovery and issuer routing separately.

For GitLab API access use [examples/gitlab.yaml](examples/gitlab.yaml) with external services and no cache. Replace the URLs and project and add GITLAB_TOKEN to the Secret. Keep editing disabled unless explicitly needed. For additional sources see [configuration](../../docs/configuration.md). Use extraEnv for non-sensitive string settings only. The image is pinned by digest. To select a tag set image.digest to an empty string and specify image.tag.

## Upgrades and recovery

- Plain Git uses Recreate to avoid concurrent writers to one cache. Plan for downtime. API-only sources with an empty existingClaim use RollingUpdate with one surge pod. Allow enough capacity for both pods.
- On a large initial sync increase the Helm timeout. /healthz checks the process and /readyz gates traffic. Check pod events, service logs and the model endpoint if readiness stays false.
- Preserve source names and paths. Never point two independent installations at the same writable database. Back up before upgrades and coordinate cutover with the previous writer.
- After a Secret change increment configRevision as a quoted string. Use helm history and helm rollback only with a compatible schema. A rollback does not restore PostgreSQL.
- When restoring disabled components with retained PVCs, use helm upgrade with the previous chart and values. Helm 3.19 rollback can fail when a retained claim is absent from the current release manifest.
- Before upgrading from 0.1.0, explicitly disable both dependencies, set embedding.url, and preserve your original existingClaim or disable cache for API-only sources. Otherwise the defaults provision a new database and model server.
