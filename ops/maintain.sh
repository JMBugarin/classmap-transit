#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
. ops/lib.sh
tag=$(cat "${DEPLOY_STATE:-.deploy}/current")
dir=${BACKUP_DIR:-backups}
mkdir -p "$dir"
# Old dumps go first so the new one has room. The newest complete dump stays, whatever its age.
newest=$(ls -t "$dir"/*.dump.sha256 2>/dev/null | head -1 || true)
find "$dir" -name '*.dump*' -mtime +"${KEEP_DAYS:-7}" ! -name "$(basename "$newest" .sha256)*" -delete
ok=1
ops/backup.sh || ok=
TAG=$tag dc run --rm --no-deps -e RETAIN="${RETAIN:-168h}" api prune || ok=
[ -n "$ok" ]
