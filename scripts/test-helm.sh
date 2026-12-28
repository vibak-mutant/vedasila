#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
chart=charts/vedasila
helm lint --strict "$chart"
helm lint --strict "$chart" -f "$chart/examples/external.yaml"
reject() {
  if helm template check "$chart" "$@" >/dev/null 2>&1; then
    echo "Unexpectedly accepted invalid configuration" >&2
    exit 1
  fi
}
# The clone lives in an emptyDir. Removed Git volume settings must not pass silently.
reject --set cache.enabled=false
reject --set cache.enabled=true
reject --set cache.size=2Gi
reject --set cache.storageClass=fast
reject --set existingClaim=cache
reject --set-string existingClaim=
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
    for kind in Service Deployment; do
      test "$(printf '%s\n' "$out" | grep -c "^kind: $kind$")" = "$count"
    done
    # Only the bundled dependencies keep state. The application has no claim.
    count=$((count-1))
    test "$(printf '%s\n' "$out" | grep -c '^kind: PersistentVolumeClaim$')" = "$count"
    if [ "$pg" = true ]; then count=$((count+1)); fi
    test "$(printf '%s\n' "$out" | grep -c 'helm.sh/resource-policy: keep')" = "$count"
  done
done
custom=$(helm template check "$chart" --set existingSecret=custom,postgresql.existingClaim=db,ollama.existingClaim=models)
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
# The GitLab API source was removed.
reject --set-json 'repositories=[{"name":"handbook","source_type":"gitlab","project":"team/handbook","url":"https://git.example.org/team/handbook.git"}]'
git=$(helm template check "$chart")
# Editing is opt-in: the default rendering does not switch it on.
if printf '%s\n' "$git" | grep -q 'MCP_ENABLE_WRITES'; then exit 1; fi
writes=$(helm template check "$chart" --set existingSecret=custom --set-string extraEnv.MCP_ENABLE_WRITES=true \
  --set-string 'extraEnv.GIT_CONFIG_VALUE_0=password=$GIT_WRITE_TOKEN' --show-only templates/deployment.yaml)
printf '%s\n' "$writes" | grep -A1 'name: "MCP_ENABLE_WRITES"' | grep -q 'value: "true"'
# Kubernetes must leave the variable for Git to expand.
printf '%s\n' "$writes" | grep -q 'value: "password=$$GIT_WRITE_TOKEN"'
api=$(helm template check "$chart" -f "$chart/examples/external.yaml" --set ingress.enabled=true,ingress.host=kb.example.org,ingress.tlsSecret=kb-cert)
printf '%s\n' "$git" | grep -q '^kind: Secret'
if printf '%s\n' "$git" | grep -q 'vs-check-cache'; then exit 1; fi
printf '%s\n' "$api" | grep -q 'type: RollingUpdate'
printf '%s\n' "$api" | grep -q 'path: /mcp'
if printf '%s\n' "$api" | grep -q 'persistentVolumeClaim:'; then exit 1; fi
if printf '%s\n' "$api" | grep -Eq '^kind: (Secret|PersistentVolumeClaim|StatefulSet)$'; then exit 1; fi
app=$(helm template check "$chart" --show-only templates/deployment.yaml)
if printf '%s\n' "$app" | grep -Eq 'persistentVolumeClaim:|type: Recreate'; then exit 1; fi
printf '%s\n' "$app" | grep -q 'type: RollingUpdate'
printf '%s\n' "$app" | grep -q 'emptyDir: {}'
printf '%s\n' "$app" | grep -q 'mountPath: /cache'
printf '%s\n' "$app" | grep -A1 'name: "GIT_CACHE_DIR"' | grep -q 'value: "/cache"'
if printf '%s\n' "$app" | grep -q 'ollama/ollama'; then exit 1; fi
test "$(printf '%s\n' "$app" | grep -c 'image: .*ghcr.io/vibak-mutant/vedasila@')" = 3
printf '%s\n' "$app" | grep -q '/api/pull'
if printf '%s\n' "$api" | grep -q 'prepare-model'; then exit 1; fi

# The Go runtime stays below the memory limit of the pod, unless told otherwise.
printf '%s\n' "$app" | grep -A1 'name: "GOMEMLIMIT"' | grep -q 'value: "400MiB"'
printf '%s\n' "$app" | grep -q 'memory: 512Mi'
helm template check "$chart" --show-only templates/deployment.yaml --set-string extraEnv.GOMEMLIMIT=900MiB |
  grep -A1 'name: "GOMEMLIMIT"' | grep -q 'value: "900MiB"'

# The web interface is opt-in. Its cookie key stays in a Secret.
printf '%s\n' "$app" | grep -A1 'name: "VEDASILA_WEB"' | grep -q 'value: "false"'
if printf '%s\n' "$app" | grep -q 'VEDASILA_WEB_SESSION'; then exit 1; fi
printf '%s\n' "$git" | grep -q '^  VEDASILA_WEB_SESSION_KEY: '
if printf '%s\n' "$api" | grep -q 'path: /ui'; then exit 1; fi
web=$(helm template check "$chart" -f "$chart/examples/external.yaml" --set ingress.enabled=true,ingress.host=kb.example.org,ingress.tlsSecret=kb-cert \
  --set webEnabled=true,webSessionTTL=1h30m)
printf '%s\n' "$web" | grep -q 'path: /ui$'
printf '%s\n' "$web" | grep -q 'path: /mcp$'
printf '%s\n' "$web" | grep -A1 'name: "VEDASILA_WEB"' | grep -q 'value: "true"'
printf '%s\n' "$web" | grep -A1 'name: "VEDASILA_WEB_SESSION_TTL"' | grep -q 'value: "1h30m"'
reject --set webSessionTTL=12
reject --set webSessionTTL=never
reject --set-string extraEnv.VEDASILA_WEB_SESSION_KEY=invalid
reject --set-string extraEnv.VEDASILA_WEB_SESSION_TTL=1h,webSessionTTL=2h
# Without a list no proxy is trusted.
if printf '%s\n' "$web" | grep -q 'VEDASILA_WEB_TRUSTED_PROXIES'; then exit 1; fi
proxied=$(helm template check "$chart" --show-only templates/deployment.yaml --set-json 'webTrustedProxies=["10.42.0.0/16","fd00:42::/56"]')
printf '%s\n' "$proxied" | grep -A1 'name: "VEDASILA_WEB_TRUSTED_PROXIES"' | grep -q 'value: "10.42.0.0/16,fd00:42::/56"'
reject --set-json 'webTrustedProxies=["ingress.example.org"]'
reject --set-json 'webTrustedProxies=["10.0.0.1"]'
reject --set-string webTrustedProxies=10.42.0.0/16
reject --set-json 'webTrustedProxies=["10.42.0.0/16"]' --set-string extraEnv.VEDASILA_WEB_TRUSTED_PROXIES=10.0.0.0/8
# Single sign-on is set up by extraEnv, its client secret by the Secret only.
sso=$(helm template check "$chart" --show-only templates/deployment.yaml --set webEnabled=true,existingSecret=custom \
  --set-string extraEnv.OAUTH_ENABLED=true,extraEnv.OAUTH_ISSUER=https://id.example.org/realms/docs \
  --set-string extraEnv.OAUTH_AUDIENCE=https://kb.example.org/mcp,extraEnv.VEDASILA_WEB_OIDC_CLIENT_ID=vedasila-ui \
  --set-string extraEnv.VEDASILA_WEB_OIDC_REDIRECT_URL=https://kb.example.org/ui/login/oidc/callback,extraEnv.VEDASILA_WEB_OIDC_GROUP=kb-readers)
printf '%s\n' "$sso" | grep -A1 'name: "VEDASILA_WEB_OIDC_CLIENT_ID"' | grep -q 'value: "vedasila-ui"'
printf '%s\n' "$sso" | grep -A1 'name: "VEDASILA_WEB_OIDC_REDIRECT_URL"' | grep -q 'value: "https://kb.example.org/ui/login/oidc/callback"'
printf '%s\n' "$sso" | grep -A1 'name: "VEDASILA_WEB_OIDC_GROUP"' | grep -q 'value: "kb-readers"'
reject --set webEnabled=true --set-string extraEnv.VEDASILA_WEB_OIDC_CLIENT_SECRET=invalid
# So are personal access keys.
personal=$(helm template check "$chart" --show-only templates/deployment.yaml --set webEnabled=true,existingSecret=custom \
  --set-string extraEnv.OAUTH_ENABLED=true,extraEnv.VEDASILA_PERSONAL_KEYS=true \
  --set-string extraEnv.VEDASILA_PERSONAL_KEYS_GROUP_PATH=/kb-readers,extraEnv.VEDASILA_PERSONAL_KEYS_STATUS_CLIENT_ID=vedasila-status)
printf '%s\n' "$personal" | grep -A1 'name: "VEDASILA_PERSONAL_KEYS"' | grep -q 'value: "true"'
printf '%s\n' "$personal" | grep -A1 'name: "VEDASILA_PERSONAL_KEYS_GROUP_PATH"' | grep -q 'value: "/kb-readers"'
reject --set webEnabled=true --set-string extraEnv.VEDASILA_PERSONAL_KEYS_STATUS_CLIENT_SECRET=invalid
if printf '%s\n' "$app" | grep -q 'VEDASILA_PERSONAL_KEYS'; then exit 1; fi

# The shared key can be left out, but only with OAuth.
printf '%s\n' "$app" | grep -q 'MCP_API_KEY:?'
printf '%s\n' "$app" | grep -q 'key: MCP_API_KEY$'
oauth_only=$(helm template check "$chart" --show-only templates/deployment.yaml --set apiKeyEnabled=false,existingSecret=custom \
  --set-string extraEnv.OAUTH_ENABLED=true)
if printf '%s\n' "$oauth_only" | grep -Eq 'MCP_API_KEY:[?]|key: MCP_API_KEY$'; then exit 1; fi
printf '%s\n' "$oauth_only" | grep -A1 'name: MCP_API_KEY$' | grep -q 'value: ""'
reject --set apiKeyEnabled=false
reject --set apiKeyEnabled=false --set-string extraEnv.OAUTH_ENABLED=false
reject --set-string apiKeyEnabled=no

# SSH sources mount the key and known_hosts from a dedicated Secret.
ssh_repo='repositories=[{"name":"handbook","source_type":"git","url":"ssh://git@git.example.org/team/handbook.git","branch":"main"}]'
ssh_app() {
  helm template check "$chart" --show-only templates/deployment.yaml --set-json "$ssh_repo" --set ssh.existingSecret=git-ssh "$@"
}
reject_ssh() {
  reject --set-json "$ssh_repo" --set ssh.existingSecret=git-ssh "$@"
}
has() {
  if ! printf '%s\n' "$rendered" | grep -q -- "$1"; then
    echo "Missing in the SSH rendering: $1" >&2
    exit 1
  fi
}
rendered=$(ssh_app)
has 'secretName: "git-ssh"'
has 'defaultMode: 0440'
has 'mountPath: /home/vedasila/.ssh'
test "$(printf '%s\n' "$rendered" | grep -A1 'mountPath: /home/vedasila/.ssh' | grep -c 'readOnly: true')" = 1
test "$(printf '%s\n' "$rendered" | grep -A1 'key: "ssh-privatekey"' | grep -c 'path: id_ed25519$')" = 1
test "$(printf '%s\n' "$rendered" | grep -A1 'key: "known_hosts"' | grep -c 'path: known_hosts$')" = 1
# The files must be readable by the user and group of the container.
has 'runAsNonRoot: true'
has 'runAsUser: 10001'
has 'fsGroup: 10001'
rendered=$(ssh_app --set ssh.privateKeyKey=deploy.key,ssh.knownHostsKey=hosts)
test "$(printf '%s\n' "$rendered" | grep -A1 'key: "deploy.key"' | grep -c 'path: id_ed25519$')" = 1
test "$(printf '%s\n' "$rendered" | grep -A1 'key: "hosts"' | grep -c 'path: known_hosts$')" = 1
# Editing over SSH renders with the same mount.
rendered=$(ssh_app --set-string extraEnv.MCP_ENABLE_WRITES=true)
has 'name: "MCP_ENABLE_WRITES"'
has 'mountPath: /home/vedasila/.ssh'
# Nothing in the chart weakens host key verification.
if printf '%s\n' "$rendered" | grep -Eiq 'StrictHostKeyChecking|UserKnownHostsFile|GIT_SSH'; then exit 1; fi
if printf '%s\n' "$app" | grep -q '/home/vedasila/.ssh'; then exit 1; fi
# An SSH source needs the Secret, whatever the case of the scheme.
reject --set-json "$ssh_repo"
reject --set-json 'repositories=[{"name":"handbook","source_type":"git","url":"SSH://git@git.example.org/team/handbook.git","branch":"main"}]'
# known_hosts cannot be left out.
reject_ssh --set-string ssh.knownHostsKey=
reject_ssh --set ssh.knownHostsKey=null
reject_ssh --set-string ssh.privateKeyKey=
reject_ssh --set ssh.privateKeyKey=null
reject_ssh --set-string ssh.knownHostsKey=dir/known_hosts
# Values take a reference only: no key material and no switch for verification.
reject_ssh --set-string ssh.privateKey=material
reject_ssh --set-string ssh.knownHosts=material
reject_ssh --set ssh.strictHostKeyChecking=false
reject_ssh --set-string ssh.existingSecret=Invalid_Name
reject --set ssh=null
# Entries of the credentials Secret become environment variables.
reject_ssh --set ssh.existingSecret=vs-check-credentials
reject_ssh --set existingSecret=shared,ssh.existingSecret=shared

# The pinned image starts without a repository. Earlier images need one.
helm template check "$chart" --set-json 'repositories=[]' >/dev/null
reject --set-json 'repositories=[]' --set-string image.digest=sha256:37c2ff4a74e2b89879e8fcbc3098f5e2ef3469833bd96640c45ffac46dfa7aea
reject --set-json 'repositories=[]' --set-string image.digest=,image.tag=1.1.0
reject --set-json 'repositories=[]' --set-string image.digest=,image.tag=1.0.0
none=$(helm template check "$chart" --show-only templates/deployment.yaml --set-json 'repositories=[]' \
  --set-string image.digest=,image.tag=local)
printf '%s\n' "$none" | grep -A1 'name: "REPOS_CONFIG"' | grep -q 'value: "\[\]"'

# Without a configured list the manifest does not mention workspaces.
if printf '%s\n' "$git" | grep -q 'WORKSPACES_CONFIG'; then exit 1; fi
# Verify explicit downgrades to the previous release.
# This digest is made up. The checks below set it, to fail for their own reason.
newer="image.digest=sha256:$(printf '%064d' 1)"
reject_workspaces() {
  reject --set "$newer" "$@"
}
reject_old_image() {
  if refusal=$(helm template check "$chart" "$@" 2>&1); then
    echo "Accepted workspaces with an image which ignores them" >&2
    exit 1
  fi
  printf '%s\n' "$refusal" | grep -q 'does not support workspaces'
}
one='workspaces=[{"id":"alpha","name":"Alpha","sources":["handbook"]}]'
HELM_OLD=sha256:6160ada62e860fd33f7d3031d10437fb91e433b3317563d3ded48f70be6376a9
helm template check "$chart" --set-json "$one" >/dev/null
reject_old_image -f "$chart/examples/workspaces.yaml" --set-string image.digest="$HELM_OLD"
reject_old_image --set-json "$one" --set-string image.digest="$HELM_OLD",image.repository=registry.example.org/vedasila
reject_old_image --set-json "$one" --set-string image.digest=,image.tag=1.0.0
reject_old_image --set-string extraEnv.WORKSPACES_CONFIG=other --set-string image.digest="$HELM_OLD"
helm template check "$chart" --set-json "$one" --set-string image.digest=,image.tag=local >/dev/null
# Without workspaces 1.0.0 stays usable, by its tag too.
helm template check "$chart" --set-string image.digest=,image.tag=1.0.0 >/dev/null
helm lint --strict "$chart" -f "$chart/examples/workspaces.yaml" --set "$newer"
# An empty list, or none in values reused from an older release, changes nothing.
for empty in 'workspaces=[]' 'workspaces=null'; do
  test "$(helm template check "$chart" --show-only templates/deployment.yaml --set-json "$empty")" = "$app"
done
hybrid=$(helm template check "$chart" --show-only templates/deployment.yaml -f "$chart/examples/workspaces.yaml" --set "$newer")
test "$(printf '%s\n' "$hybrid" | grep -c 'name: "WORKSPACES_CONFIG"')" = 1
# The order of workspaces and of their sources is kept.
printf '%s\n' "$hybrid" | grep -A1 'name: "WORKSPACES_CONFIG"' | tr -d '\\' |
  grep -q '"id":"alpha".*"id":"beta".*"id":"gamma".*"id":"delta","name":"Delta","sources":\["delta-infra","delta-ops"\]'
printf '%s\n' "$hybrid" | grep -A1 'name: "REPOS_CONFIG"' | tr -d '\\' | grep -q '"client_root":"clients/beta"'
printf '%s\n' "$hybrid" | grep -A1 'name: "REPOS_CONFIG"' | tr -d '\\' | grep -q '"remote_id":"clients"'
# Kubernetes must not expand a name.
dollar=$(helm template check "$chart" --show-only templates/deployment.yaml --set "$newer" \
  --set-json 'workspaces=[{"id":"alpha","name":"Alpha $(HOME)","sources":["handbook"]}]')
printf '%s\n' "$dollar" | grep -A1 'name: "WORKSPACES_CONFIG"' | grep -Fq 'Alpha $$(HOME)'
# handbook is the only default repository.
reject_workspaces --set-json 'workspaces=[{"id":"alpha","name":"Alpha","sources":[]}]'
reject_workspaces --set-json 'workspaces=[{"id":"alpha","name":"Alpha"}]'
reject_workspaces --set-json 'workspaces=[{"id":"alpha","sources":["handbook"]}]'
reject_workspaces --set-json 'workspaces=[{"name":"Alpha","sources":["handbook"]}]'
reject_workspaces --set-json 'workspaces=[{"id":" ","name":"Alpha","sources":["handbook"]}]'
reject_workspaces --set-json 'workspaces=[{"id":"alpha","name":"Alpha","sources":["handbook"],"source":"handbook"}]'
reject_workspaces --set-json 'workspaces=[{"id":"alpha","name":"Alpha","sources":["handbook","handbook"]}]'
reject_workspaces --set-json 'workspaces=[{"id":"alpha","name":"Alpha","sources":["handbook","missing"]}]'
reject_workspaces --set-json 'workspaces=[{"id":"alpha","name":"Alpha","sources":["handbook"]},{"id":"beta","name":"Beta","sources":["handbook"]}]'
reject_workspaces --set-string workspaces=alpha
# A duplicate ID, then repositories without a workspace.
reject_workspaces -f "$chart/examples/workspaces.yaml" --set-json 'workspaces=[{"id":"alpha","name":"Alpha","sources":["alpha-kb","beta-kb"]},{"id":"alpha","name":"Other","sources":["gamma-kb","delta-infra","delta-ops"]}]'
reject_workspaces -f "$chart/examples/workspaces.yaml" --set-json 'workspaces=[{"id":"alpha","name":"Alpha","sources":["alpha-kb"]}]'
# One place sets the list.
reject_workspaces --set-json 'workspaces=[{"id":"alpha","name":"Alpha","sources":["handbook"]}]' --set-string extraEnv.WORKSPACES_CONFIG=other

# A stop waits for the preStop delay and for the 75s that requests in flight get
# with editing enabled, with a margin.
grace=$(printf '%s\n' "$app" | sed -n 's/^ *terminationGracePeriodSeconds: //p')
delay=$(printf '%s\n' "$app" | sed -n 's/.*"sleep \([0-9]*\)".*/\1/p')
test "$grace" -ge "$((delay + 75 + 15))"
echo 'Helm rendering checks passed.'
