#!/usr/bin/env bash
# Prints COVERAGE_PACKAGES and COVERAGE_RUN (for $GITHUB_ENV) selecting one shard of scripts/coverage.sh.
# The tests of cmd/importer/cmd and of cmd/core are each dealt alternately by name into two shards; `rest` is every package
# not named by another shard.
set -euo pipefail
importer=./cmd/importer/cmd
core=./cmd/core
heavy=(./internal/adapter/postgres ./internal/adapter/graphql)
half() {
    local names
    names=$(sed -nE 's/^func (Test[A-Za-z0-9_]+)\(t \*testing\.T\).*/\1/p' "$1"/*_test.go | sort | awk -v i="$2" 'NR % 2 == i' | paste -sd'|')
    test -n "$names"
    echo "COVERAGE_PACKAGES=$1"
    echo "COVERAGE_RUN=^($names)\$"
}
case $1 in
    importer-1) half "$importer" 1 ;;
    importer-2) half "$importer" 0 ;;
    core-1) half "$core" 1 ;;
    core-2) half "$core" 0 ;;
    postgres-graphql) echo "COVERAGE_PACKAGES=${heavy[*]}" ;;
    rest)
        module=$(go list -m)
        excluded=$(printf '%s\n' "$importer" "$core" "${heavy[@]}" ./cmd/file/trust-gateway/e2e | sed "s@^\.@$module@")
        echo "COVERAGE_PACKAGES=$(go list ./... | grep -vxF "$excluded" | paste -sd' ')" ;;
    *) echo "test-shard: unknown shard $1" >&2; exit 2 ;;
esac
