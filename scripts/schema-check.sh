#!/usr/bin/env bash
# Loads db/schema.sql into a throwaway Postgres, runs the guard checks, proves the runner fails on a
# flipped assertion. Every named guard check goes through assert_ok(name, bool): false or
# NULL raises; the runner compares assertion notices and errors against the evaluator waiting list. Uses LEDGER_DB
# (psql args) when set (CI service container); otherwise a local docker container
# in the composed native-extension image.
set -euo pipefail
cd "$(dirname "$0")/.."
DDL=db/schema.sql
GUARDS=db/guard-checks.sql
HEAD_SHA=$(git rev-parse HEAD)
WORKTREE_STATE=clean
if [ -n "$(git status --porcelain)" ]; then WORKTREE_STATE=dirty; fi
INITIAL_FINGERPRINT=$(sha256sum migrations/0001_initial.up.sql | cut -d' ' -f1)
CONTAINER=
FLIPPED=
cleanup() {
  status=$?
  if ! python3 -B -c 'import sys; from tools.gates.gatelib import candidate_snapshot; candidate_snapshot(sys.argv[1])' "$CANDIDATE_SNAPSHOT"; then
    [ "$status" -ne 0 ] || status=1
  fi
  if [ -n "$FLIPPED" ]; then rm -f "$FLIPPED"; fi
  if [ -n "$CONTAINER" ]; then docker rm -fv "$CONTAINER" >/dev/null 2>&1 || true; fi
  exit "$status"
}
CANDIDATE_SNAPSHOT=$(python3 -B -c 'from tools.gates.gatelib import candidate_snapshot; print(candidate_snapshot())')
trap cleanup EXIT
echo "schema-check: head=$HEAD_SHA state=$WORKTREE_STATE"
echo "schema-check: fingerprint=$INITIAL_FINGERPRINT"
go run ./cmd/tools/gen-migration -check
if [ -n "${LEDGER_DB:-}" ]; then
  PSQL="psql $LEDGER_DB"
else
  POSTGRES_IMAGE="alkemio-schema-native:$HEAD_SHA"
  docker buildx build --load --file integration/authz/native/Dockerfile --tag "$POSTGRES_IMAGE" .
  IMAGE_ID=$(docker image inspect --format '{{.Id}}' "$POSTGRES_IMAGE")
  echo "schema-check: native-image=$IMAGE_ID"
  CONTAINER=$(docker run -d --name "schema-check-${HEAD_SHA:0:12}-$$" --network none \
    --mount "type=bind,src=$PWD,dst=/workspace,readonly" \
    -e POSTGRES_PASSWORD=x -e POSTGRES_USER=x -e POSTGRES_DB=schema_check \
    "$IMAGE_ID" postgres -c jit=off)
  for _ in $(seq 1 40); do
    SERVER_PROCESS=$(docker exec "$CONTAINER" cat /proc/1/comm)
    if [ "$SERVER_PROCESS" = postgres ] && docker exec "$CONTAINER" pg_isready -h 127.0.0.1 -U x -d schema_check >/dev/null 2>&1; then break; fi
    sleep 1
  done
  PSQL="docker exec -i $CONTAINER psql -U x -d schema_check"
fi
DATABASE_NAME=$($PSQL -v ON_ERROR_STOP=1 -tA -c 'SELECT current_database()')
echo "schema-check: db=$DATABASE_NAME"
$PSQL -q -c "DROP SCHEMA public CASCADE; CREATE SCHEMA public;" >/dev/null 2>&1 || true   # first run: no schema to drop
# One database role, the database admin, applies the migration and installs the native extension in it.
$PSQL -v ON_ERROR_STOP=1 --single-transaction -q < "$DDL"
$PSQL -v ON_ERROR_STOP=1 -q -c "COMMENT ON SCHEMA public IS '$INITIAL_FINGERPRINT';"
echo "schema-check: DDL loaded"

# Seed rows: every golang-migrate table equals its row file
# by natural key, every vocabulary enum equals its vocab file, and every instance table present is empty.
SEED_EXPECT=$(grep -c "RAISE NOTICE 'seed " <(go run ./cmd/tools/gen-migration -seed-check))
if ! SEED_OUT=$(go run ./cmd/tools/gen-migration -seed-check | $PSQL -v ON_ERROR_STOP=1 -q 2>&1); then
  echo "schema-check: seed rows FAILED"; printf '%s\n' "$SEED_OUT" | grep -E "ERROR|CONTEXT" | tail -4; exit 1
fi
SEED_OK=$(printf '%s\n' "$SEED_OUT" | grep -c "NOTICE:  seed .* ok" || true)
if [ "$SEED_OK" != "$SEED_EXPECT" ]; then echo "schema-check: seed rows $SEED_OK/$SEED_EXPECT FAILED"; exit 1; fi
echo "schema-check: seed rows $SEED_OK/$SEED_EXPECT ok"

python3 -B tools/gates/evaluator_pending.py guard "$GUARDS" $PSQL

# runner self-test: the same file with its first assertion flipped to false must fail with a nonzero psql exit
FLIPPED=$(mktemp)
awk '!f && /^SELECT assert_ok\(\x27[a-z_0-9]+\x27, / { sub(/, /, ", false AND "); f=1 } { print }' "$GUARDS" > "$FLIPPED"
grep -q "false AND" "$FLIPPED" || { echo "schema-check: self-test could not flip an assertion"; exit 1; }
if FOUT=$($PSQL -v ON_ERROR_STOP=1 -q < "$FLIPPED" 2>&1); then
  echo "schema-check: SELF-TEST FAILED (a false assertion passed the runner)"; exit 1
fi
printf '%s\n' "$FOUT" | grep -q "assertion failed:" || { echo "schema-check: SELF-TEST FAILED (flipped run failed for another reason)"; printf '%s\n' "$FOUT" | grep -E "ERROR" | tail -3; exit 1; }
echo "schema-check: self-test ok (flipped assertion fails the run)"
