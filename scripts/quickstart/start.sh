#!/bin/sh
set -eu
if [ -z "${REPOS_CONFIG:-}" ]; then
    export REPOS_CONFIG='[{"name":"handbook","source_type":"git","url":"https://demo:8443/handbook.git","branch":"main","path":"","extensions":[".md"],"interval":"60s"}]'
fi
MCP_API_KEY=$(cat /run/api/key)
password=$(cat /run/database/key)
: "${MCP_API_KEY:?Missing API key}" "${password:?Missing database password}"
export MCP_API_KEY
export DATABASE_URL="postgres://postgres:${password}@db:5432/vedasila?sslmode=disable"
exec /usr/local/bin/vedasila "$@"
