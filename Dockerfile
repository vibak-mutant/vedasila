# Build Go binary (cross-compile for target platform)
FROM --platform=$BUILDPLATFORM golang:1.25-alpine@sha256:1ae0735f00daffa3aaf1363a5184c0d2dc55c78e3db4ec70241cdac97bf84b59 AS builder
ARG TARGETOS TARGETARCH
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY internal/ internal/
COPY migrations/ migrations/
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o vedasila ./cmd/vedasila
COPY licenses/go_notices.go licenses/go_notices.go
RUN go build -o /tmp/notices ./licenses && /tmp/notices ./vedasila > /tmp/THIRD-PARTY-NOTICES.txt

# Minimal runtime
FROM alpine:3.21@sha256:bc21487101ae47172509130ee1092cc273a831968d64b617776d1f69c81e42ab
RUN apk add --no-cache ca-certificates=20261020-r0 curl=8.14.1-r3 \
    bind-tools=9.18.50-r0 netcat-openbsd=1.226.1.1-r0 postgresql17-client=17.12-r0 \
    git=2.47.3-r0 openssh-client-default=9.9_p2-r1 \
    && addgroup -S -g 10001 vedasila \
    && adduser -S -u 10001 -G vedasila -h /home/vedasila vedasila \
    && mkdir -p /var/cache/vedasila/git \
    && chown 10001:10001 /var/cache/vedasila/git
COPY --from=builder /app/vedasila /usr/local/bin/vedasila
COPY LICENSE /usr/share/licenses/vedasila/LICENSE
COPY licenses/goldmark.txt /usr/share/licenses/vedasila/goldmark.txt
COPY licenses/mermaid.txt /usr/share/licenses/vedasila/mermaid.txt
COPY --from=builder /tmp/THIRD-PARTY-NOTICES.txt /usr/share/licenses/vedasila/
COPY licenses/alpine-packages.awk /usr/share/licenses/vedasila/
COPY scripts/quickstart/start.sh /start.sh
COPY examples/smoke-profiles.json /profiles.json
RUN awk -f /usr/share/licenses/vedasila/alpine-packages.awk /lib/apk/db/installed \
    > /usr/share/licenses/vedasila/alpine-packages.tsv \
    && chmod 0444 /start.sh /profiles.json /usr/share/licenses/vedasila/*
ENV HOME=/home/vedasila
USER 10001:10001
EXPOSE 8000 8001
ENTRYPOINT ["/usr/local/bin/vedasila"]
