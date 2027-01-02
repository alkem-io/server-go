#!/usr/bin/env bash
# Moves the transaction counter of a PostgreSQL container past every stored xid8, after a logical restore (#464).
#
# Core stores the ID of the transaction that wrote a row as xid8 (message.tx, read_marker.tx, room.change_tx,
# audit_entry.recorded_tx, the admitted_tx columns). pg_restore into a cluster other than the one dumped brings those
# values but not the counter, so they can be ahead of pg_current_xact_id(): every idle Matrix sync then sends the
# rooms holding such a row again, and a new audit entry sorts before the restored ones. pg_resetwal moves the next
# transaction ID into the epoch above the largest stored value, at the start of the cluster's next pg_xact segment
# (the value pg_resetwal documents as safe). The 64-bit counter passes every stored value, the 32-bit one moves less
# than 1,048,576 and no row changes. Nothing happens when the counter is already past every stored value.
#
# usage: deploy/advance-xid.sh <postgres-container>
# Run it after the restore, before Core or anything else writes; it stops and starts the container. Rules and the
# reason: docs/development.md, "Restoring a database".
set -euo pipefail
c=${1:?usage: advance-xid.sh <postgres-container>}
fail() { echo "advance-xid: $*" >&2; exit 1; }
sql() { docker exec "$c" sh -c 'exec psql -U "${POSTGRES_USER:-postgres}" -XqAt -v ON_ERROR_STOP=1 "$@"' psql "$@"; }

# The query that returns the largest stored xid8 of a database, or nothing when it has no xid8 column.
largest_query=$(cat <<'SQL'
SELECT 'SELECT coalesce(max(v), 0) FROM (' || string_agg(format('SELECT max(%I::text::numeric) AS v FROM %s',
         a.attname, a.attrelid::regclass), ' UNION ALL ') || ') x'
FROM pg_attribute a JOIN pg_class r ON r.oid = a.attrelid
WHERE a.atttypid = 'xid8'::regtype AND a.attnum > 0 AND NOT a.attisdropped AND r.relkind IN ('r', 'm')
  AND r.relnamespace NOT IN ('pg_catalog'::regnamespace, 'information_schema'::regnamespace)
SQL
)
largest=0
databases=$(sql -d postgres -c 'SELECT datname FROM pg_database WHERE datallowconn ORDER BY 1') ||
  fail 'cannot list the databases'
while IFS= read -r db; do
  query=$(sql -d "$db" -c "$largest_query")
  [[ -n $query ]] || continue
  value=$(sql -d "$db" -c "$query")
  [[ $value =~ ^[0-9]+$ ]] || fail "unexpected largest xid8 in database $db"
  if ((value > largest)); then largest=$value; fi
done <<< "$databases"
next=$(sql -d postgres -c 'SELECT pg_snapshot_xmax(pg_current_snapshot())')
if ((largest < next)); then
  echo 'advance-xid: the transaction counter is past every stored xid8'
  exit 0
fi

pgdata=$(docker exec "$c" sh -c 'printf %s "$PGDATA"')
[[ -n $pgdata ]] || fail 'the container sets no PGDATA'
image=$(docker inspect -f '{{.Image}}' "$c")
tool() { docker run --rm --volumes-from "$c" -u postgres --entrypoint "$1" "$image" "${@:2}"; }
docker stop -t 120 "$c" >/dev/null
nextxid=$(tool pg_controldata "$pgdata" | sed -n "s/^Latest checkpoint's NextXID: *[0-9]*:\([0-9]*\)$/\1/p")
[[ $nextxid =~ ^[0-9]+$ ]] || fail 'pg_controldata shows no NextXID'
epoch=$(((largest >> 32) + 1))
xid=$((((nextxid >> 20) + 1) << 20))
((xid < 1 << 32)) || xid=$((1 << 20))
# pg_resetwal refuses a cluster that was not shut down cleanly.
tool pg_resetwal -e "$epoch" -x "$xid" "$pgdata" >/dev/null
docker start "$c" >/dev/null
for _ in $(seq 1 120); do sql -d postgres -c 'SELECT 1' >/dev/null 2>&1 && break; sleep 1; done
[[ $(sql -d postgres -c "SELECT pg_snapshot_xmax(pg_current_snapshot()) > '$largest'::xid8") == t ]] ||
  fail 'the transaction counter is still behind a stored xid8'
echo "advance-xid: moved the transaction counter past every stored xid8 (pg_resetwal -e $epoch -x $xid)"
