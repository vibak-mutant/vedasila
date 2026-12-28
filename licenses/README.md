# Third-party materials

The container build generates `/usr/share/licenses/vedasila/THIRD-PARTY-NOTICES.txt`
from the binary's Go build information, the dependency sources and the Go
toolchain used by that build. It includes the binary SHA-256, target, linked
module versions, upstream license files, notices, patent grants and source
attributions. The existing standalone Goldmark license is also included.

For a binary archive, include the [VedaSila license](../LICENSE) and the
generated third-party notices alongside the binary. Run the following command
from the source checkout with the original Go toolchain
and dependencies. The generator supports the project's CGO-disabled builds.

```sh
go run licenses/go_notices.go ./vedasila > THIRD-PARTY-NOTICES.txt
```

## Diagram library

The web interface draws Mermaid diagrams in the reader's browser with a copy of
the library which is embedded in the binary, so nothing is loaded from another
origin.

| | |
| --- | --- |
| Library | [mermaid](https://github.com/mermaid-js/mermaid) 11.17.2, MIT |
| Origin | `dist/mermaid.min.js` of `https://registry.npmjs.org/mermaid/-/mermaid-11.17.2.tgz` |
| Package integrity | `sha512-V6K3C8EBdEsPFZXSKMJe6ppQOENxuHARr9GvHX4hh47lAbhMRD9qf4oEK7LoaRQxULMa80/qt5gHO73aCleBBg==` |
| SHA-256 of the file | `581ed7d74bd9048d0e3a91363927d72ef22942d7722546b27f7cc29e35390eb8` |
| Kept as | `internal/webui/static/mermaid.min.js.gz`, the file compressed with `gzip -9 -n` |

[`scripts/vendor-mermaid.sh`](../scripts/vendor-mermaid.sh) rebuilds the copy
and checks both digests. The licenses of the library and of the packages its
bundle is built from are in [`mermaid.txt`](mermaid.txt), which the container
keeps as `/usr/share/licenses/vedasila/mermaid.txt`. Include that file with a
binary archive too.

## Operating system packages

The container also records package names, versions, origins and declared
licenses from its own installed Alpine package database in
`/usr/share/licenses/vedasila/alpine-packages.tsv`. Use that inventory for the
OS-package redistribution review, including any applicable source obligations.

The database image has its own package set and requires a separate review.
