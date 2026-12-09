#!/usr/bin/env bash
# f155 source restore: a fresh DISPOSABLE PostgreSQL restore of the sealed legacy archive,
# brought from 140 to 144 TypeORM migrations by the catalogued replay f155-replay.sql. The sealed archive and every
# existing acceptance database stay untouched: the archive is mounted read-only and only the new container is written.
#
# usage: restore-f155.sh <archive> <expected-sha256> <container-name> <run-dir>
#   <archive>          pg_dump custom-format archive of the legacy `alkemio` database
#   <expected-sha256>  its sealed digest (acceptance: 8208d14813927369d0a8b90c12bcdd965cf9b15dee839591837b2b9cbf483d51)
#   <container-name>   name of the NEW container; refused when it already exists
#   <run-dir>          NEW private directory for replay output and the DSN file (0600)
# Outputs in <run-dir>: replay.out and source.dsn (libpq URL, loopback port).
set -euo pipefail
umask 077

[[ $# -eq 4 ]] || { sed -n "5,12p" "$0" >&2; exit 2; }
archive=$(readlink -f "$1"); expected=$2; name=$3; run=$4
here=$(cd "$(dirname "$0")" && pwd)
image=postgres:18.6
replay="$here/f155-replay.sql"

[[ -f $archive ]] || { echo "archive not found: $archive" >&2; exit 1; }
actual=$(sha256sum "$archive" | cut -d' ' -f1)
[[ $actual == "$expected" ]] || { echo "archive sha256 $actual != expected $expected" >&2; exit 1; }

mkdir "$run"; chmod 700 "$run"
password=$(head -c 24 /dev/urandom | base64 | tr -dc 'A-Za-z0-9')
docker run -d --name "$name" -e POSTGRES_PASSWORD="$password" -p 127.0.0.1::5432 \
  -v "$archive:/src/legacy.dump:ro" "$image" -c fsync=off -c full_page_writes=off -c max_wal_size=8GB >/dev/null
psql_c() { docker exec -i "$name" psql -U postgres -v ON_ERROR_STOP=1 -X -q "$@"; }
for _ in $(seq 1 60); do docker exec "$name" pg_isready -h 127.0.0.1 -U postgres -q 2>/dev/null && break; sleep 1; done
docker exec "$name" pg_isready -h 127.0.0.1 -U postgres -q 2>/dev/null ||
  { echo "source PostgreSQL did not become ready on TCP within 60 seconds" >&2; exit 1; }
psql_c -d postgres -c 'SELECT 1' >/dev/null

docker exec "$name" pg_restore -U postgres --create --no-owner --no-privileges --exit-on-error --jobs 4 \
  --dbname postgres /src/legacy.dump
db=$(docker exec "$name" pg_restore --list /src/legacy.dump | sed -n 's/^; *dbname: //p')
[[ -n $db ]] || { echo "archive names no database" >&2; exit 1; }

query() { psql_c -d "$db" -A -t -c "$1"; }
before=$(query 'SELECT count(*) FROM migrations_typeorm')
last_before=$(query 'SELECT name FROM migrations_typeorm ORDER BY "timestamp" DESC LIMIT 1')
[[ $before == 140 && $last_before == AddCalloutForm1790700000000 ]] ||
  { echo "unexpected source level: $before migrations, latest $last_before (D3.1 expects 140, AddCalloutForm1790700000000)" >&2; exit 1; }

psql_c -d "$db" --single-transaction < "$replay" > "$run/replay.out"
after=$(query 'SELECT count(*) FROM migrations_typeorm')
last_after=$(query 'SELECT name FROM migrations_typeorm ORDER BY "timestamp" DESC LIMIT 1')
push=$(query "SELECT to_regclass('public.device_push_token') IS NOT NULL")
[[ $after == 144 && $last_after == AddMatrixSessionAuditCategory1791300000000 && $push == t ]] ||
  { echo "replay did not reach f155: $after migrations, latest $last_after, device_push_token $push" >&2; exit 1; }
psql_c -d "$db" --single-transaction < "$here/post-details-source-preparation.sql" > "$run/post-details-preparation.private.json"
chmod 600 "$run/post-details-preparation.private.json"
docker exec "$name" psql -U postgres -d "$db" -X -q -c 'VACUUM ANALYZE' >/dev/null


port=$(docker port "$name" 5432/tcp | sed -n 's/.*:\([0-9]*\)$/\1/p' | head -1)
printf 'postgres://postgres:%s@127.0.0.1:%s/%s?sslmode=disable\n' "$password" "$port" "$db" > "$run/source.dsn"
