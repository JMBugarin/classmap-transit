#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
. ops/lib.sh
tag=$(cat "${DEPLOY_STATE:-.deploy}/current")
dir=${BACKUP_DIR:-backups}
mkdir -p "$dir"
# Old dumps go first so the new one has room. The newest complete dump stays, whatever its age.
newest=
for sum in "$dir"/*.dump.sha256; do
  [ -f "$sum" ] && [ -f "${sum%.sha256}" ] || continue
  if [[ -z $newest || $sum -nt $newest ]]; then newest=$sum; fi
done
if [ -n "$newest" ]; then
  find "$dir" -name '*.dump*' -mtime +"${KEEP_DAYS:-7}" ! -name "$(basename "$newest" .sha256)*" -delete
fi
ok=1
ops/backup.sh || ok=
TAG=$tag dc run --rm --no-deps -e RETAIN="${RETAIN:-168h}" api prune || ok=
ops/schedule.sh || echo "schedule refresh failed" >&2
[ -n "$ok" ]
