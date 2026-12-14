#!/usr/bin/env bash
# Handwritten-code test coverage (generated code excluded), measured with the live gates.
# Requires DATABASE_URL (migration-loaded PG18), NATS_URL and REDIS_ADDR — a skipped suite is not coverage.
# Usage: scripts/coverage.sh [--check]   (--check fails below coverage.baseline; target 95%)
# COVERAGE_BINARY_DIRS optionally adds native Go binary coverage from real process witnesses.
# COVERAGE_PACKAGES narrows the run to one CI shard (default: active packages except the trust-gateway e2e).
set -euo pipefail
cd "$(dirname "$0")/.."
: "${DATABASE_URL:?coverage: DATABASE_URL must point at a migration-loaded database (no skips)}"
: "${NATS_URL:?coverage: NATS_URL must point at a live JetStream (no skips)}"
: "${REDIS_ADDR:?coverage: REDIS_ADDR must point at a live Redis (no skips)}"
OUT=${COVERAGE_OUT:-.cache/cover.out}; mkdir -p "$(dirname "$OUT")"
EVENTS="${OUT%.out}.json"
packages=$(bash scripts/go-packages.sh)
cover_packages=$(printf '%s\n' "$packages" | grep -E '^\./(internal|cmd|migrations)(/|$)' | paste -sd, -)
test_packages=${COVERAGE_PACKAGES:-$(printf '%s\n' "$packages" | grep -v '/cmd/file/trust-gateway/e2e$')}
python3 -B tools/gates/evaluator_pending.py go "$EVENTS" \
  go test -count=1 -race -timeout=30m -json -coverprofile="$OUT" -coverpkg="$cover_packages" \
  $test_packages \
  || { echo "coverage: tests failed — see $EVENTS and ${OUT%.out}.err"; exit 1; }
python3 - "$EVENTS" <<'PY' || exit 1
import sys, json
# Dedicated-fixture gates select themselves with LATENCY_CREDENTIALS and run in their own CI step;
# every other skipped test means a suite did not run.
DEDICATED_GATES = {"TestBootLatency", "TestBootTemplateLatency", "TestBootHeavyLatency", "TestNotificationActivityLatency", "TestMembershipListLatency"}
skipped = set()
for line in open(sys.argv[1]):
    e = json.loads(line)
    if e["Action"] == "skip" and e.get("Test") and e["Test"].split("/")[0] not in DEDICATED_GATES:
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
