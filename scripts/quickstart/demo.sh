#!/bin/sh
set -eu
tree=$(mktemp -d)
mkdir -p "$tree/docs" /srv
cp -R /sample/. "$tree/docs/"
git -C "$tree" init -q -b main
git -C "$tree" add docs
export GIT_AUTHOR_DATE=2025-01-01T00:00:00Z GIT_COMMITTER_DATE=2025-01-01T00:00:00Z
git -C "$tree" -c user.name=Fixture -c user.email=fixture@example.org commit -qm "Sample handbook"
git clone -q --bare "$tree" "$tree/handbook.git"
rm -rf /srv/handbook.git
mv "$tree/handbook.git" /srv/
rm -rf "$tree"
openssl req -x509 -newkey rsa:2048 -nodes -days 365 -subj /CN=demo \
    -addext subjectAltName=DNS:demo -keyout /tmp/key.pem -out /trust/demo.tmp
mv /trust/demo.tmp /trust/demo.pem
# A restarted container still has the socket of the previous run.
rm -f /tmp/fcgiwrap.sock
fcgiwrap -s unix:/tmp/fcgiwrap.sock &
exec nginx -g 'daemon off;'
