#!/usr/bin/env bash
# Usage: test-shard.sh <shard> [<JSON list of the selected test files>]
# Prints COVERAGE_PACKAGES and COVERAGE_RUN (for $GITHUB_ENV) selecting one shard of scripts/coverage.sh.
# Prints COVERAGE_SKIP in place of COVERAGE_RUN for core-2. core-1 runs every other test of cmd/core by name and
# core-2 skips exactly those, so a test the name pattern does not see still runs, in core-2. `rest` is every active
# package not named by another shard. With a list of test files (tools/gates/select_tests.py), the shard runs only
# the tests those files declare.
set -euo pipefail
core=./cmd/core
postgres=./internal/adapter/postgres
graphql=./internal/adapter/graphql
shard() {
case $1 in
    core-1|core-2)
        names=$(python3 -B tools/gates/select_tests.py half)  # every other test of cmd/core, by name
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
}
if [ -n "${2:-}" ]; then
    lines=$(shard "$1")
    printf '%s\n' "$lines" | python3 -B tools/gates/select_tests.py narrow "$1" "$2"
else
    shard "$1"
fi
