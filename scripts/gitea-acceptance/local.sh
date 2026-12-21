#!/bin/sh
# Run all fixtures on the same private loopback, like GitLab's Kubernetes executor.
set -eu
image=${1:?Usage: local.sh registry/image@sha256:digest}
suite=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
state=$(mktemp -d)
prefix=gitea-accept-$(basename "$state" | tr A-Z a-z)
cleanup() {
    docker rm -fv "$prefix-mcp" "$prefix-gitea" "$prefix-pg" >/dev/null 2>&1 || true
    rm -rf "$state"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
KB_GITEA_FIXTURE_DIR="$state" python3 "$suite/run.py" prepare
service() {
    name=$1 role=$2 container=$3
    shift 3
    docker run -d --name "$prefix-$name" "$@" -v "$state:/state" -v "$suite:/suite:ro" \
        -e KB_GITEA_FIXTURE_DIR=/state --entrypoint /bin/sh "$container" -c "$(cat "$suite/service.sh")" service "$role" >/dev/null
}
service pg postgres pgvector/pgvector:pg17
service gitea gitea gitea/gitea:1.24.7 --network container:"$prefix-pg"
service mcp mcp "$image" --network container:"$prefix-pg"
docker run --rm --network container:"$prefix-pg" -e KB_GITEA_FIXTURE_DIR=/state -e KB_ACCEPTANCE_IMAGE="$image" \
    -v "$state:/state" -v "$suite:/suite:ro" python:3.13-alpine python /suite/run.py exercise
