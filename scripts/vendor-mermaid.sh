#!/bin/sh
# Rebuild internal/webui/static/mermaid.min.js.gz from the pinned npm release.
# To update, change the version and the digests here, run this script, then
# update licenses/README.md, licenses/mermaid.txt and the test of the library.
set -eu
version=11.17.2
integrity=sha512-V6K3C8EBdEsPFZXSKMJe6ppQOENxuHARr9GvHX4hh47lAbhMRD9qf4oEK7LoaRQxULMa80/qt5gHO73aCleBBg==
digest=581ed7d74bd9048d0e3a91363927d72ef22942d7722546b27f7cc29e35390eb8

cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
curl --fail --silent --show-error --location \
    --output "$work/mermaid.tgz" "https://registry.npmjs.org/mermaid/-/mermaid-$version.tgz"
got="sha512-$(openssl dgst -sha512 -binary "$work/mermaid.tgz" | openssl base64 -A)"
[ "$got" = "$integrity" ] || { echo "The package differs from the pinned one" >&2; exit 1; }
tar -xzf "$work/mermaid.tgz" -C "$work" package/dist/mermaid.min.js
echo "$digest  $work/package/dist/mermaid.min.js" | sha256sum -c - >/dev/null
gzip -9 -n -c "$work/package/dist/mermaid.min.js" > internal/webui/static/mermaid.min.js.gz
