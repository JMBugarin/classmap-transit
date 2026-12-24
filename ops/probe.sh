#!/usr/bin/env bash
# Checks the public service from outside. Prints each problem and exits 1 if there is any.
set -uo pipefail
base=${1:?usage: probe.sh <base url>}
problems=0
bad() { echo "- $*"; problems=1; }
# Prints one value from a JSON page. Fails when the page does not answer or lacks the value.
get() { curl -fs --connect-timeout 5 --max-time 15 --retry 2 --retry-delay "${RETRY_DELAY:-20}" --retry-all-errors "$base$1" | jq -er "$2"; }
since() { echo $(($(date +%s) - $1)); }

# source_time is METRO's own timestamp, so both a stopped poller and a stopped METRO feed show here.
# METRO's own gaps reached 12 minutes in the first 20 days, so the limit is 15.
if t=$(get /v1/feed-status '.source_time | numbers'); then
  [ "$(since "$t")" -le 900 ] || bad "Predictions are $(since "$t") s old."
else
  bad "/v1/feed-status does not answer."
fi
if t=$(get /v1/vehicles '.status.source_time | numbers'); then
  [ "$(since "$t")" -le 900 ] || bad "Vehicles are $(since "$t") s old."
else
  bad "/v1/vehicles does not answer."
fi
get '/v1/departures?stop=1601&limit=1' '.departures | arrays' > /dev/null || bad "/v1/departures does not answer."

if m=$(get /v1/maintenance '"\(.finished_at | numbers) \(.disk_used_percent | numbers) \(.schedule_ends | strings)"'); then
  read -r finished disk ends <<< "$m"
  hours=$(($(since "$finished") / 3600))
  [ "$hours" -lt 26 ] || bad "Daily maintenance last finished $hours h ago."
  [ "$disk" -lt 80 ] || bad "The disk is $disk% full."
  [[ ! $ends < $(TZ=America/Los_Angeles date +%F) ]] || bad "No imported METRO schedule covers today."
else
  bad "/v1/maintenance does not answer."
fi
exit $problems
