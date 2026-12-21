#!/bin/sh
set -eu
umask 077
for kind in database api; do
    key=/run/$kind/key
    if [ ! -e "$key" ]; then
        od -An -N32 -tx1 /dev/urandom | tr -d ' \n' > "$key.tmp"
        [ "$(wc -c < "$key.tmp")" -eq 64 ]
        if [ "$kind" = database ]; then chmod 444 "$key.tmp"; else chmod 400 "$key.tmp"; fi
        mv "$key.tmp" "$key"
    fi
    grep -Eq '^[0-9a-f]{64}$' "$key"
done

# Keep the key root-owned and grant only the application group read access.
chown 0:10001 /run/api/key
chmod 0440 /run/api/key
chown 10001:10001 /trust

# A previous image may have created new objects after a rollback. Repair
# only mismatched entries, without following symlinks or crossing mounts.
find /cache -xdev \( ! -user 10001 -o ! -group 10001 \) -exec chown -h 10001:10001 {} +
