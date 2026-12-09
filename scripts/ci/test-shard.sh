#!/usr/bin/env bash
# Prints COVERAGE_PACKAGES and COVERAGE_RUN (for $GITHUB_ENV) selecting one shard of scripts/coverage.sh.
# The importer's tests are dealt alternately by name into two shards; `rest` is every package not named by another shard.
set -euo pipefail
importer=./cmd/importer/cmd
heavy=(./internal/adapter/postgres ./internal/adapter/graphql)
importer_half() {
    local names
    names=$(sed -nE 's/^func (Test[A-Za-z0-9_]+)\(t \*testing\.T\).*/\1/p' "$importer"/*_test.go | sort | awk -v i="$1" 'NR % 2 == i' | paste -sd'|')
    test -n "$names"
    echo "COVERAGE_PACKAGES=$importer"
    echo "COVERAGE_RUN=^($names)\$"
}
case $1 in
    importer-1) importer_half 1 ;;
    importer-2) importer_half 0 ;;
    postgres-graphql) echo "COVERAGE_PACKAGES=${heavy[*]}" ;;
    rest)
        module=$(go list -m)
        excluded=$(printf '%s\n' "$importer" "${heavy[@]}" ./cmd/file/trust-gateway/e2e | sed "s@^\.@$module@")
        echo "COVERAGE_PACKAGES=$(go list ./... | grep -vxF "$excluded" | paste -sd' ')" ;;
    *) echo "test-shard: unknown shard $1" >&2; exit 2 ;;
esac
