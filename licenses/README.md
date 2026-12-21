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

The container also records package names, versions, origins and declared
licenses from its own installed Alpine package database in
`/usr/share/licenses/vedasila/alpine-packages.tsv`. Use that inventory for the
OS-package redistribution review, including any applicable source obligations.

The database image has its own package set and requires a separate review.
