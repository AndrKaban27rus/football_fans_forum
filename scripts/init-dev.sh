#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
umask 077
mkdir -p .local-dev logs
chmod 700 .local-dev
for name in db-owner db-app; do
    file=".local-dev/$name"
    if [ ! -f "$file" ]; then
        (set -C; openssl rand -hex 32 > "$file")
    fi
    chmod 644 "$file"
done
