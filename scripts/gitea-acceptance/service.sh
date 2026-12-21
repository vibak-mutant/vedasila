#!/bin/sh
# These services share a fresh pod network and fixture directory with the driver.
set -eu
state=${KB_GITEA_FIXTURE_DIR:?}
wait_for() {
    for i in $(seq 1 240); do
        [ -f "$1" ] && return 0
        sleep 1
    done
    echo "Fixture setup timed out" >&2
    return 1
}

case "$1" in
gitea)
    wait_for "$state/prepared"
    mkdir -p /data/gitea/tls
    cp "$state/cert.pem" "$state/key.pem" /data/gitea/tls/
    chown -R git:git /data/gitea/tls
    chmod 600 /data/gitea/tls/key.pem

    export INSTALL_LOCK=true DISABLE_REGISTRATION=true DB_TYPE=sqlite3
    export GITEA__server__PROTOCOL=https GITEA__server__CERT_FILE=/data/gitea/tls/cert.pem GITEA__server__KEY_FILE=/data/gitea/tls/key.pem
    export ROOT_URL=https://127.0.0.1:3000/ SSH_PORT=2222 SSH_LISTEN_PORT=2222
    /usr/bin/entrypoint /usr/bin/s6-svscan /etc/s6 &
    service_pid=$!
    trap 'kill "$service_pid" 2>/dev/null || true' EXIT
    wait_for "$state/gitea-ready"
    # SQLite and Git/SSH configuration have been initialized by Gitea itself.
    su-exec git /usr/local/bin/gitea admin user create --username fixture-admin \
        --email fixture@example.org --password "$(cat "$state/admin-password")" \
        --must-change-password=false --admin >/dev/null
    printf '[127.0.0.1]:2222 %s\n' "$(cat /data/ssh/ssh_host_ed25519_key.pub)" > "$state/known_hosts"
    # The driver owns the private originals. Give the application group only
    # the files needed by the unprivileged SSH/HTTPS client.
    chmod 0711 "$state"
    for file in client-key known_hosts cert.pem mcp-key pg-password repos.json; do
        cp "$state/$file" "$state/app-$file"
        chown 0:10001 "$state/app-$file"
        chmod 0440 "$state/app-$file"
    done
    touch "$state/admin-ready"
    wait "$service_pid"
    ;;
mcp)
    wait_for "$state/repo-ready"
    umask 077
    mkdir -p "$HOME/.ssh"
    cp "$state/app-client-key" "$HOME/.ssh/id_ed25519"
    cp "$state/app-known_hosts" "$HOME/.ssh/known_hosts"
    chmod 600 "$HOME/.ssh/id_ed25519"
    # Use only this fixture's credentials. In particular, no provider API token.
    exec env -i PATH="$PATH" HOME="$HOME" GIT_SSL_CAINFO="$state/app-cert.pem" \
        GIT_CACHE_DIR=/tmp/acceptance-git MCP_HOST=127.0.0.1 MCP_PORT=8000 MCP_INTERNAL_PORT=8001 \
        MCP_API_KEY="$(cat "$state/app-mcp-key")" \
        OLLAMA_URL=http://127.0.0.1:11434 OLLAMA_MODEL=fixture EMBEDDING_DIM=4 RERANK_ENABLED=false \
        DATABASE_URL="postgres://postgres:$(cat "$state/app-pg-password")@127.0.0.1:5432/acceptance_test?sslmode=disable" \
        REPOS_CONFIG="$(cat "$state/app-repos.json")" /usr/local/bin/vedasila
    ;;
postgres)
    wait_for "$state/prepared"
    export POSTGRES_PASSWORD="$(cat "$state/pg-password")" POSTGRES_DB=acceptance_test
    exec docker-entrypoint.sh postgres
    ;;
*) exit 2 ;;
esac
