#!/usr/bin/env bash
# Keeps one open GitHub issue while ops/probe.sh reports problems. Needs GH_TOKEN and GITHUB_REPOSITORY_OWNER.
set -euo pipefail
cd "$(dirname "$0")/.."
open=$(gh issue list --label outage --state open --json number --jq '.[0].number // empty')
if problems=$(ops/probe.sh "$1"); then
  [ -z "$open" ] || gh issue close "$open" --comment "All checks pass again."
elif [ -z "$open" ]; then
  gh label create outage --force
  gh issue create --title "Transit service check is failing" --label outage --assignee "$GITHUB_REPOSITORY_OWNER" --body "$problems"
else
  last=$(gh issue view "$open" --json body,comments --jq '.comments[-1].body // .body')
  # Ages and percentages change on every run. Only a different problem is news.
  [ "$(tr -d 0-9 <<< "$last")" = "$(tr -d 0-9 <<< "$problems")" ] || gh issue comment "$open" --body "$problems"
fi
