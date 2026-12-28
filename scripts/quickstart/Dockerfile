FROM nginx:alpine@sha256:25a0ee122bb000ec1286aa01f6dd34c8e01fb1a2c730e723398c513093cdc2c8
RUN apk add --no-cache git=2.54.1-r0 git-daemon=2.54.1-r0 fcgiwrap=1.1.0-r9 openssl=3.5.10-r0 \
    && mkdir -p /srv /var/cache/nginx \
    && chown -R 10001:10001 /srv /var/cache/nginx \
    && sed -i '/^user /d; s|^pid .*;|pid /tmp/nginx.pid;|' /etc/nginx/nginx.conf
COPY LICENSE /usr/share/licenses/vedasila/LICENSE
COPY --chown=10001:10001 examples/demo-repo/docs/ /sample/
COPY --chown=10001:10001 scripts/quickstart/nginx.conf /etc/nginx/conf.d/default.conf
COPY --chown=10001:10001 scripts/quickstart/demo.sh /demo.sh
ENV HOME=/tmp
USER 10001:10001
ENTRYPOINT ["sh", "/demo.sh"]
