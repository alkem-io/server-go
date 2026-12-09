#!/usr/bin/env bash
# Deletes the Android SDK and CodeQL that come with a GitHub-hosted runner: the Go build fills its disk.
# Run from inside a container job.
set -euo pipefail
test "${RUNNER_ENVIRONMENT:-}" = github-hosted
docker run --rm -v /usr/local/lib/android:/android -v /opt/hostedtoolcache/CodeQL:/codeql \
  mirror.gcr.io/library/node:24-alpine3.24 sh -c 'rm -rf /android/* /codeql/* && df -h /android'
