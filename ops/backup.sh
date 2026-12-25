#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
. ops/lib.sh
db=${DB_NAME:-transit}
dir=${BACKUP_DIR:-backups}
mkdir -p "$dir"
# A dump is smaller than its database. The extra 1 GB keeps PostgreSQL able to write its log.
need=$(dc exec -T db psql -U postgres -d "$db" -Atc 'SELECT pg_database_size(current_database())/1024 + 1048576')
free=$(df -Pk "$dir" | awk 'NR==2 {print $4}')
[ "$free" -ge "$need" ] || { echo "backup refused: $((free / 1024)) MB free, $((need / 1024)) MB needed" >&2; exit 1; }
f="$dir/$db-$(date -u +%Y%m%dT%H%M%SZ).dump"
dc exec -T db pg_dump -U postgres --format=custom --no-owner --lock-wait-timeout=1min "$db" > "$f" || { rm -f "$f"; exit 1; }
# A checksum file marks a complete dump, so it appears last, when both files are on disk.
(cd "$dir" && sha256 "$(basename "$f")") > "$f.new"
sync "$f" "$f.new"
mv "$f.new" "$f.sha256"
echo "$f"
