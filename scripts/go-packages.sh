#!/usr/bin/env bash
# List active package directories for builds and checks. The retired importer is kept for reference.
set -euo pipefail
module=$(go list -m)
go list "$@" ./... | awk -v module="$module" '
    $0 == module { print "." }
    index($0, module "/") == 1 {
        path = substr($0, length(module) + 2)
        if (path !~ /^cmd\/importer(\/|$)/) print "./" path
    }'
