#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
chart=charts/vedasila
helm lint --strict "$chart"
helm lint --strict "$chart" -f "$chart/examples/gitlab.yaml"
reject() {
  if helm template check "$chart" "$@" >/dev/null 2>&1; then
    echo "Unexpectedly accepted invalid configuration" >&2
    exit 1
  fi
}
reject --set cache.enabled=false
reject --set ollama.enabled=false
reject --set embedding.backend=tei
reject --set embedding.url=http://external:11434
reject --set postgresql.externalUrl=postgres://app@db/app
reject --set postgresql.enabled=false,postgresql.externalUrl=postgres://app:invalid@db/app
for pg in true false; do
  for model in true false; do
    flags="postgresql.enabled=$pg,ollama.enabled=$model"
    count=1
    if [ "$pg" = true ]; then count=$((count+1)); else flags="$flags,existingSecret=custom,postgresql.externalUrl=postgres://app@db/app"; fi
    if [ "$model" = true ]; then count=$((count+1)); else flags="$flags,embedding.url=http://external:11434"; fi
    out=$(helm template check "$chart" --set "$flags")
    for kind in Service Deployment PersistentVolumeClaim; do
      test "$(printf '%s\n' "$out" | grep -c "^kind: $kind$")" = "$count"
    done
    if [ "$pg" = true ]; then count=$((count+1)); fi
    test "$(printf '%s\n' "$out" | grep -c 'helm.sh/resource-policy: keep')" = "$count"
  done
done
custom=$(helm template check "$chart" --set existingSecret=custom,existingClaim=cache,postgresql.existingClaim=db,ollama.existingClaim=models)
if printf '%s\n' "$custom" | grep -q '^kind: PersistentVolumeClaim'; then exit 1; fi
reject --set postgresql.enabled=false
reject --set postgresql.existingClaim=old-db
reject --is-upgrade
if printf '%s\n' "$custom" | grep -q '^kind: Secret'; then exit 1; fi
reject --set ingress.enabled=true,ingress.host=kb.example.org
reject --set extraEnv.MCP_AUTH_DISABLED=true
reject --set-string extraEnv.MCP_API_KEY=invalid
reject --set embedding.dimension=0
reject --set-string image.tag=latest
git=$(helm template check "$chart")
api=$(helm template check "$chart" -f "$chart/examples/gitlab.yaml" --set ingress.enabled=true,ingress.host=kb.example.org,ingress.tlsSecret=kb-cert)
printf '%s\n' "$git" | grep -q '^kind: Secret'
printf '%s\n' "$git" | grep -q 'type: Recreate'
printf '%s\n' "$git" | grep -q 'claimName: "vs-check-cache"'
printf '%s\n' "$api" | grep -q 'type: RollingUpdate'
printf '%s\n' "$api" | grep -q 'path: /mcp'
if printf '%s\n' "$api" | grep -q 'persistentVolumeClaim:'; then exit 1; fi
if printf '%s\n' "$api" | grep -Eq '^kind: (Secret|PersistentVolumeClaim|StatefulSet)$'; then exit 1; fi
app=$(helm template check "$chart" --show-only templates/deployment.yaml)
if printf '%s\n' "$app" | grep -q 'ollama/ollama'; then exit 1; fi
test "$(printf '%s\n' "$app" | grep -c 'image: .*ghcr.io/vibak-mutant/vedasila@')" = 3
printf '%s\n' "$app" | grep -q '/api/pull'
if printf '%s\n' "$api" | grep -q 'prepare-model'; then exit 1; fi
echo 'Helm rendering checks passed.'
