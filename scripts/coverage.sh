#!/usr/bin/env bash
# Handwritten-code test coverage (generated code excluded), measured with the live gates.
# Requires DATABASE_URL (migration-loaded PG18), NATS_URL and REDIS_ADDR — a skipped suite is not coverage.
# Usage: scripts/coverage.sh [--check]   (--check fails below coverage.baseline; target 95%)
# COVERAGE_BINARY_DIRS optionally adds native Go binary coverage from real process witnesses.
# COVERAGE_PARALLEL names the packages that may run beside each other.
# COVERAGE_PACKAGES with COVERAGE_RUN or COVERAGE_SKIP narrow the run to one CI shard (default: active packages except the
# trust-gateway e2e). Every test COVERAGE_RUN names must run: go test passes when a pattern matches nothing.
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
# run <events file> <profile> <packages>: one go test invocation under the waiting-list check.
run() {
  local events=$1 profile=$2; shift 2
  python3 -B tools/gates/evaluator_pending.py go "$events" \
    go test "${BUILD[@]}" -timeout=30m -json -coverprofile="$profile" ${COVERAGE_RUN:+-run "$COVERAGE_RUN"} \
    ${COVERAGE_SKIP:+-skip "$COVERAGE_SKIP"} "$@" \
    || { echo "coverage: tests failed — see $events and ${events%.json}.err"; exit 1; }
}
# COVERAGE_PARALLEL names the packages of PACKAGES proven to use no service the others share
# (tools/gates/service_free.py). They run first, beside each other and without the services' addresses, so one that
# does reach for a service fails here; the others then run under the caller's GOFLAGS, one at a time in CI.
serial=$PACKAGES
if [ -n "${COVERAGE_PARALLEL:-}" ]; then
  # shellcheck disable=SC2086 # both are lists of package paths
  serial=$(printf '%s\n' $PACKAGES | grep -vxF "$(printf '%s\n' $COVERAGE_PARALLEL)" | paste -sd' ' -)
  # shellcheck disable=SC2086
  (unset DATABASE_URL NATS_URL REDIS_ADDR FILE_TEST_MINIO_URL FILE_TEST_MINIO_ACCESS FILE_TEST_MINIO_SECRET \
     ELASTICSEARCH_URL TRUST_REFMOCK_URL
   GOFLAGS=$(printf '%s' " ${GOFLAGS:-} " | sed 's/ -p=1 / /') run "${EVENTS%-cover.json}-parallel-cover.json" \
     "${OUT%-cover.out}-parallel-cover.out" $COVERAGE_PARALLEL)
fi
# shellcheck disable=SC2086 # a list of package paths
run "$EVENTS" "$OUT" $serial
if [ -n "${COVERAGE_PARALLEL:-}" ]; then  # one profile and one event stream per shard, as the callers expect
  tail -n +2 "${OUT%-cover.out}-parallel-cover.out" >> "$OUT"
  cat "${EVENTS%-cover.json}-parallel-cover.json" >> "$EVENTS"
  rm -f "${OUT%-cover.out}-parallel-cover.out" "${EVENTS%-cover.json}-parallel-cover.json"
fi
python3 - "$EVENTS" <<'PY' || exit 1
import os, re, sys, json
# A skipped test means a suite did not run.
skipped, ran = set(), set()
for line in open(sys.argv[1]):
    e = json.loads(line)
    if e["Action"] == "skip" and e.get("Test"):
        skipped.add(f'{e["Package"]} {e["Test"]}')
    if e["Action"] == "run":
        ran.add(e["Test"])
if skipped:
    print("coverage: skipped tests are not measurable —", *sorted(skipped), sep="\n  "); sys.exit(1)
named = re.fullmatch(r"\^\((.*)\)\$", os.environ.get("COVERAGE_RUN", ""))
missing = set(named.group(1).split("|")) - ran if named else set()
if missing:
    print("coverage: tests named by COVERAGE_RUN did not run —", *sorted(missing), sep="\n  "); sys.exit(1)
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
