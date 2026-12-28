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
    # The driver installs a server hook that moves a branch during a push.
    export GITEA__security__DISABLE_GIT_HOOKS=false
    # The driver counts push attempts in the request log. The git user needs to
    # reach its log directory, and later the application its own files.
    mkdir "$state/gitea-log"
    chown git:git "$state/gitea-log"
    chmod 0711 "$state"
    export GITEA__log__MODE=console,file GITEA__log__ROOT_PATH="$state/gitea-log"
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
    # The application reports here what happened to its clones.
    mkdir "$state/clones"
    chown 10001:10001 "$state/clones"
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
    # As the Helm chart mounts them: owned by root and readable through the
    # group (0440), in a directory the client cannot change.
    ln -s "$state/app-client-key" "$HOME/.ssh/id_ed25519"
    ln -s "$state/app-known_hosts" "$HOME/.ssh/known_hosts"
    chmod 500 "$HOME/.ssh"
    # HTTPS writes take a token from a file the driver can replace.
    git config --global credential.https://127.0.0.1:3000.helper \
        "!f() { test \"\$1\" = get && cat '$state/app-git-credential'; }; f"
    # On request remove the clones inside this container, then only watch for
    # them to return: no read is made meanwhile that could restore them.
    (
        while [ ! -e "$state/drop-clones" ]; do sleep 1; done
        rm -rf /tmp/acceptance-git
        for i in $(seq 1 60); do
            sleep 1
            set -- /tmp/acceptance-git/*/HEAD
            if [ "$#" -eq 2 ] && [ -f "$1" ]; then
                echo "$i" > "$state/clones/restored.tmp"
                mv "$state/clones/restored.tmp" "$state/clones/restored"
                break
            fi
        done
    ) &
    # Use only this fixture's credentials. In particular, no provider API token.
    exec env -i PATH="$PATH" HOME="$HOME" GIT_SSL_CAINFO="$state/app-cert.pem" \
        GIT_CACHE_DIR=/tmp/acceptance-git MCP_HOST=127.0.0.1 MCP_PORT=8000 MCP_INTERNAL_PORT=8001 \
        MCP_API_KEY="$(cat "$state/app-mcp-key")" MCP_ENABLE_WRITES=true \
        VEDASILA_COMMIT_AUTHOR_NAME="Acceptance Bot" VEDASILA_COMMIT_AUTHOR_EMAIL=bot@example.org \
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
