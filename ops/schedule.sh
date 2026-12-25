#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
. ops/lib.sh
state=${DEPLOY_STATE:-.deploy}
# -r: Docker leaves a directory there if the file is missing when it mounts it.
trap 'rm -rf "$state/gtfs.new"' EXIT
curl -fsSL --max-time 120 --max-filesize 33554432 -o "$state/gtfs.new" "${SCHEDULE_URL:-https://developer.scmetro.org/gtfs.zip}"
hash=$(sha256 < "$state/gtfs.new")
latest=$(dc exec -T db psql -U postgres -d "${DB_NAME:-transit}" -Atc 'SELECT id FROM schedules ORDER BY imported_at DESC,id LIMIT 1')
[ "${hash%% *}" = "$latest" ] && exit 0
TAG=$(cat "$state/current") dc run --rm --no-deps -v "$PWD/$state/gtfs.new:/gtfs.zip:ro" api schedule /gtfs.zip
