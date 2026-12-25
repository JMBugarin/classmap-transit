#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
latest=$(git log -1 --format='%H %ct')
read -r commit timestamp <<< "$latest"
marker="Last commit: $commit"
issue=$(gh api "repos/{owner}/{repo}/issues?labels=uptime-reminder&state=all&per_page=1" |
  jq -r --arg marker "$marker" '.[] | [.number, .state, (.body // "" | contains($marker))] | @tsv')
read -r number state same <<< "$issue"
[ "$same" != true ] || exit 0
[ "$state" != open ] || gh issue close "$number"

now=$(date +%s)
(( now - timestamp >= 50 * 86400 )) || exit 0
deadline=$(jq -nr --argjson ts "$timestamp" '$ts + 60 * 86400 | strftime("%Y-%m-%d UTC")')
gh label create uptime-reminder --force
gh issue create --title "Transit uptime check stops on $deadline" --label uptime-reminder --assignee "$GITHUB_REPOSITORY_OWNER" \
  --body "GitHub stops this check on $deadline, 60 days after the last commit. Any commit to main before then prevents this. $marker"
