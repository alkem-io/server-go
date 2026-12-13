#!/usr/bin/env bash
# Remove identities without a legacy user from an offline Kratos database selected by libpq.
set -euo pipefail

if [[ ( $# != 3 && $# != 4 ) || -z ${PGDATABASE:-} ]]; then
  echo 'usage: PGDATABASE=... prune-kratos-orphans.sh {--legacy-dsn-file <file>|--legacy-database <database>} <private-receipt> [<verified-archive>]' >&2
  exit 2
fi
case $1 in
  --legacy-dsn-file) legacy_database=$(<"$2") ;;
  --legacy-database) legacy_database=$2 ;;
  *) echo 'Kratos cleanup needs the legacy Core connection' >&2; exit 2 ;;
esac
receipt=$3
archive=${4:-}
if [[ -z $legacy_database || ! -s $receipt ]]; then
  echo 'Kratos cleanup requires the legacy Core connection and completed import receipt' >&2
  exit 1
fi

umask 077
scratch=$(mktemp -d)
updated_receipt=
trap 'rm -rf -- "$scratch"; if [[ -n $updated_receipt ]]; then rm -f -- "$updated_receipt"; fi' EXIT
updated_receipt=$(mktemp -- "$receipt.XXXXXX")

# Keep the pending record beside the receipt so a retry can recover a committed transaction.
export KRATOS_RECEIPT_JOURNAL="$receipt.kratos-pending"
publish_receipt() {
  local summary identities first last total bound_by_id kept_by_email ambiguous_email removed
  summary=$(sed -n '3p' -- "$KRATOS_RECEIPT_JOURNAL")
  if [[ $(tail -n 1 -- "$KRATOS_RECEIPT_JOURNAL") != kratos-receipt-complete ||
        ! $summary =~ ^[0-9]+(\|[0-9]+){7}$ ]]; then
    echo 'The pending Kratos receipt is incomplete' >&2
    return 1
  fi
  sed -n '2p' -- "$KRATOS_RECEIPT_JOURNAL" >"$updated_receipt"
  mv -f -- "$updated_receipt" "$receipt"
  sync -f -- "$receipt"
  rm -f -- "$KRATOS_RECEIPT_JOURNAL"
  IFS='|' read -r identities first last total bound_by_id kept_by_email ambiguous_email removed <<<"$summary"
  printf '{"identities":%s,"first":%s,"last":%s,"kratos_identities":{"read":%s,"bound_by_id":%s,"kept_by_email":%s,"ambiguous_email":%s,"no_legacy_user":%s}}\n' \
    "$identities" "$first" "$last" "$total" "$bound_by_id" "$kept_by_email" "$ambiguous_email" "$removed"
}

if [[ -e $KRATOS_RECEIPT_JOURNAL ]]; then
  # The journal must be durable before COMMIT. Never publish one for a rolled-back transaction.
  if IFS= read -r xid <"$KRATOS_RECEIPT_JOURNAL" && [[ $xid =~ ^[0-9]+$ ]]; then
    if ! status=$(psql -XqAt --set ON_ERROR_STOP=1 --set "xid=$xid" --file=- 2>/dev/null <<'SQL'
SELECT pg_xact_status(:'xid'::xid8);
SQL
    ); then
      echo 'Could not verify the pending Kratos receipt' >&2
      exit 1
    fi
    case $status in
      committed) publish_receipt; exit ;;
      aborted) ;;
      *) echo 'The pending Kratos cleanup transaction has no confirmed outcome' >&2; exit 1 ;;
    esac
  fi
fi

if ! psql -XqAt --set ON_ERROR_STOP=1 --dbname="$legacy_database" >"$scratch/users" 2>/dev/null <<'SQL'
COPY (
  SELECT u."authenticationID",NULLIF(lower(btrim(u.email)),'')
  FROM public."user" u
) TO STDOUT;
SQL
then
  echo 'Could not read the legacy users for Kratos identity matching' >&2
  exit 1
fi

# Restore, cleanup, and receipt validation share one transaction.
if ! {
  printf "BEGIN;\nSET LOCAL synchronous_commit = 'on';\n"
  if [[ -n $archive ]]; then
    cat <<'SQL'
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
    pg_restore --no-owner --no-privileges --exit-on-error --file=- <"$archive" || exit 1
  fi
  cat <<'SQL'
CREATE TEMP TABLE import_legacy_users(identity_id uuid,email text) ON COMMIT DROP;
COPY import_legacy_users FROM STDIN;
SQL
  cat "$scratch/users" || exit 1
  printf '%s\n' '\.'
  cat <<'SQL'
ANALYZE import_legacy_users;
CREATE TEMP TABLE import_kratos_receipt(data jsonb) ON COMMIT DROP;
COPY import_kratos_receipt FROM STDIN (FORMAT csv);
SQL
  # The private receipt goes through COPY as one quoted CSV field.
  printf '"'
  sed 's/"/""/g' <"$receipt" || exit 1
  printf '"\n%s\n' '\.'
  cat <<'SQL'
DO $receipt$
BEGIN
  IF (SELECT count(*) FROM import_kratos_receipt
      WHERE jsonb_typeof(data->'Counts')='object' AND NOT COALESCE((data->>'Trial')::boolean,false)) <> 1 THEN
    RAISE EXCEPTION 'Kratos cleanup requires a completed native import receipt';
  END IF;
END
$receipt$;

-- Core looks up the lowercased email trait. Trimming also preserves the legacy email fallback.
CREATE TEMP TABLE import_kratos_matches ON COMMIT DROP AS
WITH by_id AS (
  SELECT DISTINCT identity_id FROM import_legacy_users WHERE identity_id IS NOT NULL
), by_email AS (
  SELECT email,count(*) AS users FROM import_legacy_users WHERE email IS NOT NULL GROUP BY email
)
SELECT i.id,CASE WHEN b.identity_id IS NOT NULL THEN 'bound_by_id'
  WHEN e.users=1 THEN 'kept_by_email'
  WHEN e.users>1 THEN 'ambiguous_email'
  ELSE 'no_legacy_user' END AS outcome
FROM public.identities i
LEFT JOIN by_id b ON b.identity_id=i.id
LEFT JOIN by_email e ON e.email=lower(btrim(i.traits->>'email'));

ANALYZE import_kratos_matches;
DO $retry$
BEGIN
  IF EXISTS(SELECT FROM import_kratos_receipt WHERE data->'Counts' ? 'kratos_identities')
     AND EXISTS(SELECT FROM import_kratos_matches WHERE outcome='no_legacy_user') THEN
    RAISE EXCEPTION 'the recorded Kratos cleanup does not match the database';
  END IF;
END
$retry$;

-- Delete session exchange tokens before their sessions. Kratos cascades the declared foreign keys
-- to credentials, addresses, sessions, and their children when the identity is deleted.
DELETE FROM public.session_token_exchanges t USING public.sessions s,import_kratos_matches m
WHERE t.session_id=s.id AND s.identity_id=m.id AND m.outcome='no_legacy_user';
DELETE FROM public.selfservice_verification_flows f USING import_kratos_matches m
WHERE f.identity_id=m.id AND m.outcome='no_legacy_user';

CREATE TEMP TABLE import_unbound_kratos(id uuid PRIMARY KEY) ON COMMIT DROP;
WITH removed AS (
  DELETE FROM public.identities i USING import_kratos_matches m
  WHERE i.id=m.id AND m.outcome='no_legacy_user'
  RETURNING i.id
)
INSERT INTO import_unbound_kratos SELECT id FROM removed;

SQL
  if [[ -n $archive ]]; then
    cat <<'SQL'
CREATE TEMP TABLE import_kratos_totals ON COMMIT DROP AS
WITH cuts AS (
  SELECT id,
    CASE WHEN jsonb_typeof(traits#>'{name,first}')='string' AND char_length(traits#>>'{name,first}')>64
         THEN left(traits#>>'{name,first}',64) END AS first,
    CASE WHEN jsonb_typeof(traits#>'{name,last}')='string' AND char_length(traits#>>'{name,last}')>63
         THEN left(traits#>>'{name,last}',63) END AS last
  FROM public.identities i JOIN import_kratos_matches m USING(id)
  WHERE m.outcome='bound_by_id'
), fitted AS (
  UPDATE public.identities AS i
  SET traits=jsonb_set(i.traits,'{name}',(i.traits->'name') ||
     jsonb_strip_nulls(jsonb_build_object('first',cuts.first,'last',cuts.last)),false)
  FROM cuts
  WHERE i.id=cuts.id AND (cuts.first IS NOT NULL OR cuts.last IS NOT NULL)
  RETURNING cuts.first,cuts.last
)
SELECT count(*) AS fitted,count(first) AS first,count(last) AS last
FROM fitted;
SQL
  else
    printf '%s\n' 'CREATE TEMP TABLE import_kratos_totals ON COMMIT DROP AS SELECT 0 fitted,0 first,0 last;'
  fi
  cat <<'SQL'
CREATE TEMP TABLE import_kratos_counts ON COMMIT DROP AS
SELECT count(*) AS total,
  count(*) FILTER(WHERE outcome='bound_by_id') AS bound_by_id,
  count(*) FILTER(WHERE outcome='kept_by_email') AS kept_by_email,
  count(*) FILTER(WHERE outcome='ambiguous_email') AS ambiguous_email,
  (SELECT count(*) FROM import_unbound_kratos) AS removed
FROM import_kratos_matches;

CREATE TEMP TABLE import_kratos_receipt_final ON COMMIT DROP AS
SELECT CASE WHEN r.data->'Counts' ? 'kratos_identities' THEN r.data
 ELSE jsonb_set(r.data,'{Counts}',(r.data->'Counts') || jsonb_build_object(
  'kratos_identities',jsonb_build_object(
    'Read',c.total,'Written',c.total-c.removed,'Skipped',c.removed,
    'Refusals',jsonb_build_object('no_legacy_user',jsonb_build_object(
      'Count',c.removed,'IDs',COALESCE((SELECT jsonb_agg(id ORDER BY id) FROM import_unbound_kratos),'[]')))),
  'kratos_identities/bound_by_id',jsonb_build_object('Read',c.bound_by_id,'Written',c.bound_by_id,'Skipped',0),
  'kratos_identities/kept_by_email',jsonb_build_object('Read',c.kept_by_email,'Written',c.kept_by_email,'Skipped',0),
  'kratos_identities/ambiguous_email',jsonb_build_object('Read',c.ambiguous_email,'Written',c.ambiguous_email,'Skipped',0))) END AS data
FROM import_kratos_receipt r CROSS JOIN import_kratos_counts c;
\o :journal
SELECT pg_current_xact_id();
SELECT data FROM import_kratos_receipt_final;
SELECT t.fitted,t.first,t.last,r.data#>>'{Counts,kratos_identities,Read}',
  r.data#>>'{Counts,kratos_identities/bound_by_id,Written}',
  r.data#>>'{Counts,kratos_identities/kept_by_email,Written}',
  r.data#>>'{Counts,kratos_identities/ambiguous_email,Written}',
  r.data#>>'{Counts,kratos_identities,Skipped}'
FROM import_kratos_totals t CROSS JOIN import_kratos_receipt_final r;
SELECT 'kratos-receipt-complete';
\o
\! test "$(wc -l < "$KRATOS_RECEIPT_JOURNAL")" -eq 4 && test "$(tail -n 1 -- "$KRATOS_RECEIPT_JOURNAL")" = kratos-receipt-complete && sync -f -- "$KRATOS_RECEIPT_JOURNAL"
\if :SHELL_ERROR
DO $$ BEGIN RAISE EXCEPTION 'could not persist the pending Kratos receipt'; END $$;
\endif
COMMIT;
SQL
} 2>/dev/null | psql -XqAt --set ON_ERROR_STOP=1 --set "journal=$KRATOS_RECEIPT_JOURNAL" --file=- >/dev/null 2>/dev/null; then
  echo 'Offline Kratos identity cleanup failed' >&2
  exit 1
fi

publish_receipt
