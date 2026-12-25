#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
. ops/lib.sh
state=${DEPLOY_STATE:-.deploy}
curl -fsS --max-time 120 --max-filesize 33554432 -o "$state/gtfs.new" "${SCHEDULE_URL:-https://developer.scmetro.org/gtfs.zip}"
cmp -s "$state/gtfs.new" "$state/gtfs.zip" && exit 0
TAG=$(cat "$state/current") dc run --rm --no-deps -v "$PWD/$state/gtfs.new:/gtfs.zip:ro" api schedule /gtfs.zip
mv "$state/gtfs.new" "$state/gtfs.zip"
