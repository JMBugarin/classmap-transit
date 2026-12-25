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
dc exec -T db psql -qU postgres -d "${DB_NAME:-transit}" -v ON_ERROR_STOP=1 < ops/feed-days.sql || ok=
ops/backup.sh || ok=
TAG=$tag dc run --rm --no-deps -e RETAIN="${RETAIN:-168h}" api prune || ok=
checked=${DEPLOY_STATE:-.deploy}/schedule-checked
if ops/schedule.sh; then date +%s > "$checked"; else echo "schedule refresh failed" >&2; fi
[ -n "$ok" ]
ends=$(dc exec -T db psql -U postgres -d "${DB_NAME:-transit}" -At < ops/schedule-ends.sql)
disk=$(df -Pk . | awk 'NR==2 {print $5+0}')
last=$(cat "$checked" 2>/dev/null || true)
mkdir -p status
printf '{"finished_at":%s,"disk_used_percent":%s,"schedule_checked_at":%s,"schedule_ends":"%s"}\n' "$(date +%s)" "$disk" "${last:-0}" "$ends" > status/new
mv status/new status/maintenance.json
