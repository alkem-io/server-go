#!/usr/bin/env bash
# Deletes the Android SDK and CodeQL that come with a GitHub-hosted runner, when the disk has less room than
# FREE_DISK_MIN_GB (default 40): the Go build of the largest shard is what fills it. The deletion takes one to two
# minutes, so a runner with room skips it. Run from inside a container job.
#   free-disk.sh          delete when short of room
#   free-disk.sh report   print the room left (end of a job: the evidence for the threshold)
set -euo pipefail
test "${RUNNER_ENVIRONMENT:-}" = github-hosted
available=$(df -Pk "$GITHUB_WORKSPACE" | awk 'NR == 2 { print int($4 / 1048576) }')
echo "free-disk: ${available} GB available"
if [ "${1:-}" = report ] || [ "$available" -ge "${FREE_DISK_MIN_GB:-40}" ]; then exit 0; fi
docker run --rm -v /usr/local/lib/android:/android -v /opt/hostedtoolcache/CodeQL:/codeql \
  mirror.gcr.io/library/node:24-alpine3.24 sh -c 'rm -rf /android/* /codeql/* && df -h /android'
