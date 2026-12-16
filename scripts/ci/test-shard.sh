#!/usr/bin/env bash
# Prints COVERAGE_PACKAGES and COVERAGE_RUN (for $GITHUB_ENV) selecting one shard of scripts/coverage.sh.
# Prints COVERAGE_SKIP in place of COVERAGE_RUN for core-2. core-1 runs every other test of cmd/core by name and
# core-2 skips exactly those, so a test the name pattern does not see still runs, in core-2. `rest` is every active
# package not named by another shard.
set -euo pipefail
core=./cmd/core
postgres=./internal/adapter/postgres
graphql=./internal/adapter/graphql
# The names of every other test of the package $1, joined for a go test pattern.
half() {
    local names
    names=$(sed -nE 's/^func (Test[A-Za-z0-9_]+)\(t \*testing\.T\).*/\1/p' "$1"/*_test.go | sort | awk 'NR % 2 == 1' | paste -sd'|' -)
    test -n "$names"
    echo "$names"
}
case $1 in
    core-1) printf 'COVERAGE_PACKAGES=%s\nCOVERAGE_RUN=^(%s)$\n' "$core" "$(half "$core")" ;;
    core-2) printf 'COVERAGE_PACKAGES=%s\nCOVERAGE_SKIP=^(%s)$\n' "$core" "$(half "$core")" ;;
    postgres) echo "COVERAGE_PACKAGES=$postgres" ;;
    graphql) echo "COVERAGE_PACKAGES=$graphql" ;;
    rest)
        excluded=$(printf '%s\n' "$core" "$postgres" "$graphql" ./cmd/file/trust-gateway/e2e)
        packages=$(bash scripts/go-packages.sh | grep -vxF "$excluded" | paste -sd' ' -)
        echo "COVERAGE_PACKAGES=$packages"
        # shellcheck disable=SC2086 # a list of package paths
        echo "COVERAGE_PARALLEL=$(python3 -B tools/gates/service_free.py $packages)" ;;
    *) echo "test-shard: unknown shard $1" >&2; exit 2 ;;
esac
