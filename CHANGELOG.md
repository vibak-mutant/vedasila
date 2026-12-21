# Changelog

## Unreleased

- Add a Kubernetes Helm chart for VedaSila 1.0.0 with optional PostgreSQL/pgvector, Ollama and persistent volumes.
- Generate and retain application and PostgreSQL credentials for new bundled installations.
- Reuse the VedaSila image for Helm model preparation to avoid a second Ollama image download on a different node.
