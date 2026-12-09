#!/usr/bin/env bash
# Restore a legacy Kratos archive into an empty, offline database selected by libpq.
# Fit imported traits before Kratos starts.
set -euo pipefail

if [[ $# != 2 || -z ${PGDATABASE:-} ]]; then
  echo 'usage: PGDATABASE=... restore-kratos.sh <archive> <sha256>' >&2
  exit 2
fi
umask 077
archive=$(mktemp)
trap 'rm -f -- "$archive"' EXIT
cat <"$1" >"$archive"
actual=$(sha256sum <"$archive" | cut -d' ' -f1)
if [[ $actual != "$2" ]]; then
  echo 'Kratos archive checksum differs' >&2
  exit 1
fi

# The transaction stays uncommitted if either the archive or the lowering fails.
if ! counts=$({
  cat <<'SQL'
BEGIN;
DO $restore$
BEGIN
  IF EXISTS (SELECT FROM pg_depend
             WHERE refclassid='pg_namespace'::regclass AND refobjid='public'::regnamespace)
     OR EXISTS (SELECT FROM pg_namespace
                WHERE nspname NOT IN ('public','pg_catalog','pg_toast','information_schema')
                  AND nspname NOT LIKE 'pg_temp_%' AND nspname NOT LIKE 'pg_toast_temp_%')
     OR EXISTS (SELECT FROM pg_extension WHERE extname<>'plpgsql')
     OR EXISTS (SELECT FROM pg_largeobject_metadata) THEN
    RAISE EXCEPTION 'Kratos restore requires an empty database';
  END IF;
END
$restore$;
SQL
  pg_restore --no-owner --no-privileges --exit-on-error --file=- <"$archive" &&
  cat <<'SQL'
WITH cuts AS (
  SELECT id,
    CASE WHEN jsonb_typeof(traits#>'{name,first}')='string' AND char_length(traits#>>'{name,first}')>64
         THEN left(traits#>>'{name,first}',64) END AS first,
    CASE WHEN jsonb_typeof(traits#>'{name,last}')='string' AND char_length(traits#>>'{name,last}')>63
         THEN left(traits#>>'{name,last}',63) END AS last
  FROM public.identities
), fitted AS (
  UPDATE public.identities AS i
  SET traits=jsonb_set(i.traits,'{name}',(i.traits->'name') ||
     jsonb_strip_nulls(jsonb_build_object('first',cuts.first,'last',cuts.last)),false)
  FROM cuts
  WHERE i.id=cuts.id AND (cuts.first IS NOT NULL OR cuts.last IS NOT NULL)
  RETURNING cuts.first,cuts.last
)
SELECT count(*),count(first),count(last) FROM fitted;
COMMIT;
SQL
} 2>/dev/null | psql -XqAt --set ON_ERROR_STOP=1 --file=- 2>/dev/null); then
  echo 'Kratos archive restore or name lowering failed' >&2
  exit 1
fi
IFS='|' read -r identities first last <<<"${counts##*$'\n'}"
printf '{"identities":%s,"first":%s,"last":%s}\n' "$identities" "$first" "$last"
