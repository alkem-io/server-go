#!/usr/bin/env bash
# Posts or updates one PR comment with the coverage gate and SonarQube's quality gate, until SonarQube decorates this repository
# PRs itself (the SonarQube GitHub App is not installed on this repository yet). Advisory: never fails the job.
# Usage: coverage-comment.sh PR_NUMBER GATE_STATUS COVERAGE_LOG
set -euo pipefail
pr=$1 gate=${2:-unknown} log=$3
project=Phoenix-core dashboard=https://sonarqube.alkem.io
marker='<!-- phoenix-coverage-comment -->'

coverage=$(grep -m1 '^coverage: handwritten' "$log" 2>/dev/null || echo 'coverage: not measured')
baseline=$(grep -m1 -E '^coverage: (ok|FAIL)' "$log" 2>/dev/null || echo '')
case $gate in PASSED) icon='✅';; FAILED) icon='❌';; *) icon='⚪';; esac

# The conditions are optional: the analysis token may not read them, and the comment still carries the gate status.
conditions=$(curl -sf -u "$SONAR_TOKEN:" \
    "$SONAR_HOST_URL/api/qualitygates/project_status?projectKey=$project&pullRequest=$pr" |
  jq -r '.projectStatus.conditions[]? | "| \(.metricKey) | \(.actualValue // "–") | \(.comparator) \(.errorThreshold) | \(.status) |"' 2>/dev/null) ||
  conditions=''

body="$marker
### Coverage and SonarQube

| Check | Result |
|---|---|
| Coverage baseline (advisory) | \`${coverage#coverage: }\` ${baseline:+— ${baseline#coverage: }} |
| SonarQube quality gate (advisory) | $icon $gate |
${conditions:+
| Condition | Actual | Threshold | Status |
|---|---|---|---|
$conditions
}
[SonarQube analysis of this PR]($dashboard/dashboard?id=$project&pullRequest=$pr)"

existing=$(gh api "repos/$GITHUB_REPOSITORY/issues/$pr/comments" --paginate \
  -q ".[] | select(.body | startswith(\"$marker\")) | .id" | sed -n '1p')
if [ -n "$existing" ]; then
  gh api -X PATCH "repos/$GITHUB_REPOSITORY/issues/comments/$existing" -f body="$body" >/dev/null
else
  gh api -X POST "repos/$GITHUB_REPOSITORY/issues/$pr/comments" -f body="$body" >/dev/null
fi
echo "coverage comment ${existing:+updated}${existing:-posted} on #$pr"
