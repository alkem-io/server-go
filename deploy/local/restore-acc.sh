#!/usr/bin/env bash
# Replaces the data of the phoenix-local stack (deploy/local/compose.yml) with the QA acceptance snapshot:
# the Core database, the Kratos identity store and the files. Every run starts over from the snapshot.
#
#   deploy/local/restore-acc.sh          # all-in-Docker stack (compose.yml)
#   deploy/local/restore-acc.sh --host   # host mode (compose.yml + compose.host.yml); stop the host Core first
#
# ACC_BUNDLE_REPO  checkout of alkemio/acc-db, branch acc, with Git LFS (default ../acc-bundle next to this repository)
# ACC_PULL=0       restore the checked-out snapshot without fetching the newest one first
# The preset logins (emails by role in $ACC_BUNDLE_REPO/bundle/login.json) share the password in
# ${XDG_CACHE_HOME:-~/.cache}/alkemio/phoenix-local/password; every other account can use password recovery (mail UI).
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
repo=${ACC_BUNDLE_REPO:-$root/../acc-bundle}
bundle=$repo/bundle
state=${XDG_CACHE_HOME:-$HOME/.cache}/alkemio/phoenix-local
kratos_admin=http://127.0.0.1:${KRATOS_ADMIN_PORT:-54435}
fail() { echo "restore-acc: $*" >&2; exit 1; }
files=(-f "$here/compose.yml")
case ${1:-} in
  '') ;;
  --host) files+=(-f "$here/compose.host.yml") ;;
  *) fail 'usage: restore-acc.sh [--host]' ;;
esac
dc() { docker compose "${files[@]}" "$@"; }
if [[ ${1:-} == --host ]] && curl -fs -m 2 -o /dev/null "http://127.0.0.1:${CORE_PORT:-8480}/healthz"; then
  fail 'stop the host Core (run-core.sh) before restoring'
fi
sql() { dc exec -T postgres psql -U alkemio -XqAt -v ON_ERROR_STOP=1 "$@"; }

if [[ ${ACC_PULL:-1} == 1 ]]; then
  git -C "$repo" pull --ff-only -q
  git -C "$repo" lfs pull
fi
cd "$bundle"
jq -e '.format == 2 and .dataset == "qa-acceptance"' manifest.json >/dev/null || fail 'not a full QA snapshot bundle'
jq -r '.files | to_entries[] | "\(.value)  \(.key)"' manifest.json | sha256sum -c --quiet ||
  fail 'snapshot files do not match the manifest (run git lfs pull)'
migration=$(jq -er .migration_sha256 manifest.json)
[[ $migration =~ ^[a-f0-9]{64}$ ]] || fail 'snapshot migration fingerprint is invalid'
jq -r --arg d "$root/integration/authz/native" '.native_sources | to_entries[] | "\(.value)  \($d)/\(.key)"' manifest.json |
  sha256sum -c --quiet || fail 'this checkout has a different native PostgreSQL build than the snapshot'
dc build core-migrate
fingerprints=$(dc run -T --rm --no-deps core-migrate -fingerprints)
grep -Fxq -- "$migration" <<< "$fingerprints" || fail 'snapshot fingerprint is outside the embedded migration chain'

echo 'restore-acc: replacing the databases'
dc up -d --wait postgres
dc stop $(dc config --services | grep -xE 'core|file|collaboration|dev-accounts|kratos|hydra')
for db in alkemio kratos; do
  sql -d postgres -c "DROP DATABASE IF EXISTS $db WITH (FORCE)" -c "CREATE DATABASE $db"
done
dc cp core.dump postgres:/tmp/core.dump
dc cp kratos.dump postgres:/tmp/kratos.dump
dc exec -T postgres bash -euo pipefail -s <<'SH'
trap 'rm -f /tmp/core.dump /tmp/kratos.dump /tmp/core.toc' EXIT
restore() { pg_restore -U alkemio --no-owner --no-privileges --exit-on-error "$@"; }
restore --dbname=kratos /tmp/kratos.dump
# pg_dump lists the native authorization extension after functions whose types it provides: restore it first.
pg_restore --list /tmp/core.dump | awk '
  / (EXTENSION -|COMMENT - EXTENSION) authz_v01_native( |$)/ { native = native $0 "\n"; next }
  !placed && / FUNCTION public / { printf "%s", native; placed = 1 }
  { print }
  END { if (!placed || native == "") exit 1 }' > /tmp/core.toc
restore --use-list=/tmp/core.toc --dbname=alkemio /tmp/core.dump
SH
[[ $(sql -d alkemio -c "SELECT obj_description('public'::regnamespace, 'pg_namespace')") == "$migration" ]] ||
  fail 'restored schema fingerprint differs from the snapshot'
# The snapshot's transaction IDs are those of the database it was dumped from (docs/development.md, "Restoring a database").
"$root/deploy/advance-xid.sh" "$(dc ps -q postgres)"
dc run -T --rm --no-deps core-migrate
# Files are served from this stack's storage volume.
sql -d alkemio <<'SQL'
DO $$ BEGIN
  IF (SELECT count(*) FROM storage_target WHERE enabled) <> 1 OR
     NOT EXISTS (SELECT FROM storage_target WHERE enabled AND name = 'local' AND kind = 'fs') THEN
    RAISE EXCEPTION 'the snapshot must have one enabled local filesystem storage target';
  END IF;
END $$;
UPDATE storage_target SET endpoint = '/storage' WHERE name = 'local';
SQL
sql -d alkemio -c 'VACUUM (ANALYZE)'

echo 'restore-acc: replacing the files'
docker run --rm -v phoenix-local_storage:/storage -v "$bundle/files.tar.gz:/files.tar.gz:ro" alpine:3.24 sh -ec '
  find /storage -mindepth 1 -delete
  tar -xzf /files.tar.gz -C /storage
  find /storage -type d -exec chmod 755 {} +
  find /storage -type f -exec chmod 644 {} +
  chown -R 65532:65532 /storage'

echo 'restore-acc: setting the preset login passwords'
dc up -d --wait kratos
mkdir -p "$state"
[[ -s $state/password ]] || (umask 077; head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n' > "$state/password")
jq -r 'if has("identityId") then .identityId else .[].identityId end' login.json | while read -r id; do
  [[ $id =~ ^[a-f0-9-]{36}$ ]] || fail 'login.json has an invalid identity id'
  curl -fsS "$kratos_admin/admin/identities/$id" |
    jq -c --rawfile password "$state/password" '{schema_id, state, traits, metadata_public, metadata_admin, external_id}
      + {credentials: {password: {config: {password: ($password | rtrimstr("\n"))}}}}' |
    curl -fsS -o /dev/null -X PUT -H 'Content-Type: application/json' --data-binary @- "$kratos_admin/admin/identities/$id"
done
# admin@alkem.io gets the stack's development password (DEV_ACCOUNT_PASSWORD in deploy/dev/dev.env).
admin=$(curl -fsS "$kratos_admin/admin/identities?credentials_identifier=admin@alkem.io" | jq -r '.[0].id // empty')
if [[ -n $admin ]]; then
  curl -fsS "$kratos_admin/admin/identities/$admin" |
    jq -c --arg password "$(sed -n 's/^DEV_ACCOUNT_PASSWORD=//p' "$root/deploy/dev/dev.env")" \
      '{schema_id, state, traits, metadata_public, metadata_admin, external_id}
      + {credentials: {password: {config: {password: $password}}}}' |
    curl -fsS -o /dev/null -X PUT -H 'Content-Type: application/json' --data-binary @- "$kratos_admin/admin/identities/$admin"
fi

echo 'restore-acc: starting the stack'
dc up -d --wait
echo "restore-acc: done. Gateway http://localhost:${HTTP_PORT:-3400}, logins by role in $bundle/login.json, password in $state/password"
