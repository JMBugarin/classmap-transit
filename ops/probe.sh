#!/usr/bin/env bash
# Checks the public service from outside. Prints each problem and exits 1 if there is any.
set -uo pipefail
base=${1:?usage: probe.sh <base url>}
problems=0
bad() { echo "- $*"; problems=1; }
# Prints one value from a JSON page. Fails when three tries get no answer or no value.
get() {
  local try value
  for try in 1 2 3; do
    value=$(curl -fs --connect-timeout 5 --max-time 15 "$base$1" | jq -esr '
      def whole: numbers | tostring | select(test("^[0-9]{1,10}$"));
      select(length == 1) | .[0] | '"$2") && echo "$value" && return
    [ "$try" = 3 ] || sleep "${RETRY_DELAY:-20}"
  done
  return 1
}
since() { echo $(($(date +%s) - $1)); }

# source_time is METRO's own timestamp, so both a stopped poller and a stopped METRO feed show here.
# METRO's two longest gaps in the first 20 days were 21 and 12 minutes.
if t=$(get /v1/feed-status '"\(.source_time | whole) \(if has("newest_event_time") and .newest_event_time == null then 0 else .newest_event_time | whole end)"'); then
  read -r file trip <<< "$t"
  hour=${HOUR:-$(date -u +%H)}
  if [ "$(since "$file")" -gt 900 ]; then
    bad "Predictions are $(since "$file") s old."
  # By day METRO's file always has trips. At night it has none, or a last one that has been silent for up to 30 minutes.
  elif [[ $hour < 05 || $hour > 14 ]] && [ "$(since "$trip")" -gt 900 ]; then
    bad "METRO's file is current, but no trip in it was updated in the last 15 minutes."
  fi
else
  bad "/v1/feed-status does not answer."
fi
if t=$(get /v1/vehicles '.status.source_time | whole'); then
  [ "$(since "$t")" -le 900 ] || bad "Vehicles are $(since "$t") s old."
else
  bad "/v1/vehicles does not answer."
fi
get '/v1/departures?stop=1601&limit=1' '.departures | arrays' > /dev/null || bad "/v1/departures does not answer."

if m=$(get /v1/maintenance '"\(.finished_at | whole) \(.disk_used_percent | whole) \(.schedule_checked_at | whole) \(.schedule_ends | strings)"'); then
  read -r finished disk checked ends <<< "$m"
  hours=$(($(since "$finished") / 3600))
  [ "$hours" -lt 26 ] || bad "Daily maintenance last finished $hours h ago."
  [ "$disk" -lt 80 ] || bad "The disk is $disk% full."
  days=$(($(since "$checked") / 86400))
  [ "$days" -lt 3 ] || bad "METRO's schedule file was last checked $days days ago."
  [[ ! $ends < $(TZ=America/Los_Angeles date +%F) ]] || bad "No imported METRO schedule covers today."
else
  bad "/v1/maintenance does not answer."
fi
exit $problems
