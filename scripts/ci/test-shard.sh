#!/usr/bin/env bash
# Prints COVERAGE_PACKAGES for the requested CI shard.
set -euo pipefail
heavy=(./internal/adapter/postgres ./internal/adapter/graphql)
case $1 in
    postgres-graphql) echo "COVERAGE_PACKAGES=${heavy[*]}" ;;
    rest)
        excluded=$(printf '%s\n' "${heavy[@]}" ./cmd/file/trust-gateway/e2e)
        packages=$(bash scripts/go-packages.sh | grep -vxF "$excluded" | paste -sd' ')
        echo "COVERAGE_PACKAGES=$packages" ;;
    *) echo "test-shard: unknown shard $1" >&2; exit 2 ;;
esac
