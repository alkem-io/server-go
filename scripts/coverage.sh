#!/usr/bin/env bash
# Handwritten-code test coverage (generated code excluded), measured with the live gates.
# Requires DATABASE_URL (migration-loaded PG18), NATS_URL and REDIS_ADDR — a skipped suite is not coverage.
# Usage: scripts/coverage.sh [--check]   (--check fails below coverage.baseline; target 95%)
# COVERAGE_BINARY_DIRS optionally adds native Go binary coverage from real process witnesses.
# COVERAGE_PACKAGES with COVERAGE_RUN or COVERAGE_SKIP narrow the run to one CI shard (default: active packages except the
# trust-gateway e2e).
set -euo pipefail
cd "$(dirname "$0")/.."
: "${DATABASE_URL:?coverage: DATABASE_URL must point at a migration-loaded database (no skips)}"
: "${NATS_URL:?coverage: NATS_URL must point at a live JetStream (no skips)}"
: "${REDIS_ADDR:?coverage: REDIS_ADDR must point at a live Redis (no skips)}"
OUT=${COVERAGE_OUT:-.cache/cover.out}; mkdir -p "$(dirname "$OUT")"
EVENTS="${OUT%.out}.json"
packages=$(bash scripts/go-packages.sh)
cover_packages=$(printf '%s\n' "$packages" | grep -E '^\./(internal|cmd|migrations)(/|$)' | paste -sd, -)
PACKAGES=${COVERAGE_PACKAGES:-$(printf '%s\n' "$packages" | grep -v '/cmd/file/trust-gateway/e2e$')}
# go vet runs in lint (make lint, the CI lint job), not once more per test binary.
BUILD=(-count=1 -race -vet=off -coverpkg="$cover_packages")
# CI runs one package at a time (-p=1 in GOFLAGS), which would also compile one package at a time. Build the test
# binaries with every CPU first, running none (-exec true); the run below finds them in the build cache.
case " ${GOFLAGS:-} " in *" -p=1 "*)
  # shellcheck disable=SC2086 # PACKAGES is a list of package paths
  GOFLAGS=$(printf '%s' " $GOFLAGS " | sed 's/ -p=1 / /') go test "${BUILD[@]}" -cover -exec true $PACKAGES >/dev/null \
    || echo 'coverage: the parallel build failed; the run below reports why' >&2 ;;
esac
# shellcheck disable=SC2086 # PACKAGES is a list of package paths
python3 -B tools/gates/evaluator_pending.py go "$EVENTS" \
  go test "${BUILD[@]}" -timeout=30m -json -coverprofile="$OUT" ${COVERAGE_RUN:+-run "$COVERAGE_RUN"} \
  ${COVERAGE_SKIP:+-skip "$COVERAGE_SKIP"} $PACKAGES \
  || { echo "coverage: tests failed — see $EVENTS and ${OUT%.out}.err"; exit 1; }
python3 - "$EVENTS" <<'PY' || exit 1
import sys, json
# A skipped test means a suite did not run.
skipped = set()
for line in open(sys.argv[1]):
    e = json.loads(line)
    if e["Action"] == "skip" and e.get("Test"):
        skipped.add(f'{e["Package"]} {e["Test"]}')
if skipped:
    print("coverage: skipped tests are not measurable —", *sorted(skipped), sep="\n  "); sys.exit(1)
PY
BINARY_PROFILE=""
if [ -n "${COVERAGE_BINARY_DIRS:-}" ]; then
    BINARY_PROFILE="${OUT%.out}.binary.out"
    go tool covdata textfmt -i="$COVERAGE_BINARY_DIRS" -o="$BINARY_PROFILE"
    cp "$OUT" "${OUT%.out}.unit.out"
fi
MERGE_ARGS=("$OUT")
case "${1:-}" in
  --check) MERGE_ARGS+=(--check) ;;
  "") ;;
  *) echo "coverage: unknown argument ${1}" >&2; exit 2 ;;
esac
if [ -n "$BINARY_PROFILE" ]; then MERGE_ARGS+=(--binary "$BINARY_PROFILE"); fi
python3 scripts/coverage_merge.py "${MERGE_ARGS[@]}"
