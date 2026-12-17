#!/usr/bin/env bash
# Run before a Go build cache is saved: removes the entries this run did not use.
#
# A saved cache is the restored one plus what the run added, and go itself removes an entry only after five days
# without use, so every generation carried the stale output of the commits before it. go marks an entry as used by
# setting its modification time, at most once an hour; whatever is older than 90 minutes was not read by this run.
set -euo pipefail
cache=$(go env GOCACHE)
before=$(du -sm "$cache" | cut -f1)
find "$cache" -type f -mmin +90 ! -name README ! -name trim.txt -delete
echo "go build cache: $before MB before, $(du -sm "$cache" | cut -f1) MB after removing what this run did not use"
