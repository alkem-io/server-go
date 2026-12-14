#!/usr/bin/env bash
# Compares the applied migrations with db/schema.sql, runs the guard checks, and proves the runner fails on a
# flipped assertion. Every named guard check goes through assert_ok(name, bool): false or
# NULL raises; the runner compares assertion notices and errors against the evaluator waiting list. Uses LEDGER_DB
# (database URL) when set (CI service container); otherwise a local docker container
# in the composed native-extension image.
set -euo pipefail
cd "$(dirname "$0")/.."
DDL=db/schema.sql
GUARDS=db/guard-checks.sql
HEAD_SHA=$(git rev-parse HEAD)
WORKTREE_STATE=clean
if [ -n "$(git status --porcelain)" ]; then WORKTREE_STATE=dirty; fi
CONTAINER=
cleanup() {
  status=$?
  if ! python3 -B -c 'import sys; from tools.gates.gatelib import candidate_snapshot; candidate_snapshot(sys.argv[1])' "$CANDIDATE_SNAPSHOT"; then
    [ "$status" -ne 0 ] || status=1
  fi
  rm -f "$SCRATCH/schema.sql" "$SCRATCH/migrated.sql" "$SCRATCH/flipped.sql"
  rmdir "$SCRATCH"
  if [ -n "$CONTAINER" ]; then docker rm -fv "$CONTAINER" >/dev/null 2>&1 || true; fi
  exit "$status"
}
CANDIDATE_SNAPSHOT=$(python3 -B -c 'from tools.gates.gatelib import candidate_snapshot; print(candidate_snapshot())')
SCRATCH=$(mktemp -d)
trap cleanup EXIT
echo "schema-check: head=$HEAD_SHA state=$WORKTREE_STATE"
go run ./cmd/tools/gen-migration -check
if [ -n "${LEDGER_DB:-}" ]; then
  PSQL=(psql "$LEDGER_DB")
  DUMP=(pg_dump "$LEDGER_DB")
else
  POSTGRES_IMAGE="alkemio-schema-native:$HEAD_SHA"
  docker buildx build --load --file integration/authz/native/Dockerfile --tag "$POSTGRES_IMAGE" .
  IMAGE_ID=$(docker image inspect --format '{{.Id}}' "$POSTGRES_IMAGE")
  echo "schema-check: native-image=$IMAGE_ID"
  CONTAINER=$(docker run -d --name "schema-check-${HEAD_SHA:0:12}-$$" -p 127.0.0.1::5432 \
    -e POSTGRES_PASSWORD=x -e POSTGRES_USER=x -e POSTGRES_DB=schema_check \
    "$IMAGE_ID" postgres -c jit=off)
  for _ in $(seq 1 40); do
    SERVER_PROCESS=$(docker exec "$CONTAINER" cat /proc/1/comm)
    if [ "$SERVER_PROCESS" = postgres ] && docker exec "$CONTAINER" pg_isready -h 127.0.0.1 -U x -d schema_check >/dev/null 2>&1; then break; fi
    sleep 1
  done
  LEDGER_DB="postgres://x:x@$(docker port "$CONTAINER" 5432)/schema_check?sslmode=disable"
  PSQL=(docker exec -i "$CONTAINER" psql -U x -d schema_check)
  DUMP=(docker exec -i "$CONTAINER" pg_dump -U x -d schema_check)
fi
DATABASE_NAME=$("${PSQL[@]}" -v ON_ERROR_STOP=1 -tA -c 'SELECT current_database()')
echo "schema-check: db=$DATABASE_NAME"
reset_schema() {
  "${PSQL[@]}" -v ON_ERROR_STOP=1 -q -c 'SET client_min_messages=warning; DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public;'
}
dump_schema() {
  # The link defaults, constraints and indexes embed the generated IDs of three named declarations.
  local roles reference mxc avatar
  roles=$("${PSQL[@]}" -v ON_ERROR_STOP=1 -At -c \
    "SELECT public.link_protocol_role('reference'), public.link_protocol_role('mxc'), public.link_protocol_role('mxc_avatar')")
  IFS='|' read -r reference mxc avatar <<< "$roles"
  test -n "$reference" && test -n "$mxc" && test -n "$avatar" || return 1
  "${DUMP[@]}" --schema-only --no-comments --restrict-key=AlkemioSchemaCheck --exclude-table=public.schema_migrations |
    sed -e "s/'$reference'::uuid/'link-role:reference'::uuid/g" \
        -e "s/'$mxc'::uuid/'link-role:mxc'::uuid/g" \
        -e "s/'$avatar'::uuid/'link-role:mxc_avatar'::uuid/g"
}
reset_schema
"${PSQL[@]}" -v ON_ERROR_STOP=1 --single-transaction -q < "$DDL"
dump_schema > "$SCRATCH/schema.sql"
reset_schema
go run ./cmd/tools/migrate -database "$LEDGER_DB" -timeout 5m
dump_schema > "$SCRATCH/migrated.sql"
diff -u "$SCRATCH/schema.sql" "$SCRATCH/migrated.sql"
echo "schema-check: applied migrations match $DDL"

# Seed rows: every golang-migrate table equals its row file
# by natural key, every vocabulary enum equals its vocab file, and every instance table present is empty.
SEED_EXPECT=$(grep -c "RAISE NOTICE 'seed " <(go run ./cmd/tools/gen-migration -seed-check))
if ! SEED_OUT=$(go run ./cmd/tools/gen-migration -seed-check | "${PSQL[@]}" -v ON_ERROR_STOP=1 -q 2>&1); then
  echo "schema-check: seed rows FAILED"; printf '%s\n' "$SEED_OUT" | grep -E "ERROR|CONTEXT" | tail -4; exit 1
fi
SEED_OK=$(printf '%s\n' "$SEED_OUT" | grep -c "NOTICE:  seed .* ok" || true)
if [ "$SEED_OK" != "$SEED_EXPECT" ]; then echo "schema-check: seed rows $SEED_OK/$SEED_EXPECT FAILED"; exit 1; fi
echo "schema-check: seed rows $SEED_OK/$SEED_EXPECT ok"

python3 -B tools/gates/evaluator_pending.py guard "$GUARDS" "${PSQL[@]}"

# runner self-test: the same file with its first assertion flipped to false must fail with a nonzero psql exit
FLIPPED="$SCRATCH/flipped.sql"
awk '!f && /^SELECT assert_ok\(\x27[a-z_0-9]+\x27, / { sub(/, /, ", false AND "); f=1 } { print }' "$GUARDS" > "$FLIPPED"
grep -q "false AND" "$FLIPPED" || { echo "schema-check: self-test could not flip an assertion"; exit 1; }
if FOUT=$("${PSQL[@]}" -v ON_ERROR_STOP=1 -q < "$FLIPPED" 2>&1); then
  echo "schema-check: SELF-TEST FAILED (a false assertion passed the runner)"; exit 1
fi
printf '%s\n' "$FOUT" | grep -q "assertion failed:" || { echo "schema-check: SELF-TEST FAILED (flipped run failed for another reason)"; printf '%s\n' "$FOUT" | grep -E "ERROR" | tail -3; exit 1; }
echo "schema-check: self-test ok (flipped assertion fails the run)"
