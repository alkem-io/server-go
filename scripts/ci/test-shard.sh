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
    sed -nE 's/^func (Test[A-Za-z0-9_]+)\(t \*testing\.T\).*/\1/p' "$1"/*_test.go | sort | awk 'NR % 2 == 1' | paste -sd'|' -
}
case $1 in
    core-1|core-2)
        names=$(half "$core")
        test -n "$names" || { echo "test-shard: found no tests in $core to split" >&2; exit 1; }
        if [ "$1" = core-1 ]; then selection=COVERAGE_RUN; else selection=COVERAGE_SKIP; fi
        printf 'COVERAGE_PACKAGES=%s\n%s=^(%s)$\n' "$core" "$selection" "$names" ;;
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
