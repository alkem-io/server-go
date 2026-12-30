#!/usr/bin/env bash
# List package directories for builds and checks.
set -euo pipefail
module=$(go list -m)
go list "$@" ./... | awk -v module="$module" '
    $0 == module { print "." }
    index($0, module "/") == 1 {
        print "./" substr($0, length(module) + 2)
    }'
