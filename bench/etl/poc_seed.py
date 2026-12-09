#!/usr/bin/env python3
"""Load the preserved E1 bench dump into a clean, local POC database."""
import argparse
import hashlib
import json
import os
import pathlib
import subprocess
import tempfile
import uuid
from urllib.error import HTTPError, URLError
from urllib.parse import unquote, urlsplit
from urllib.request import Request, urlopen

import run

DATABASE = "alkemio_dev_postgres"
DUMP_SHA256 = "c23e8d12a6a3eecbd26048c6957e3907270cde6544308877238ee3ffb738358d"
CLEAN = """
DO $$ BEGIN
  IF current_database()<>'alkemio_dev_postgres' THEN
    RAISE EXCEPTION 'poc-seed refuses any database except alkemio_dev_postgres';
  END IF;
  IF current_setting('server_version_num')::int < 180000 THEN
    RAISE EXCEPTION 'poc-seed requires PostgreSQL 18+';
  END IF;
  IF (SELECT count(*) FROM entity)<>3 OR EXISTS(SELECT 1 FROM "user")
      OR EXISTS(SELECT 1 FROM account) OR EXISTS(SELECT 1 FROM space)
      OR EXISTS(SELECT 1 FROM outbox) OR EXISTS(SELECT 1 FROM plan_assignment)
      OR to_regnamespace('legacy') IS NOT NULL OR to_regnamespace('etl') IS NOT NULL THEN
    RAISE EXCEPTION 'poc-seed requires a clean POC database before core startup';
  END IF;
END $$;
"""


def validate_url(value):
    url = urlsplit(value)
    if (url.scheme not in ("postgres", "postgresql")
            or url.hostname not in ("localhost", "127.0.0.1", "::1")
            or unquote(url.path) != "/" + DATABASE or url.query or url.fragment):
        raise ValueError("poc-seed requires a loopback PostgreSQL URL for alkemio_dev_postgres without query options")
    return value


def kratos_request(base_url, method, path, body=None):
    url = urlsplit(base_url)
    if (url.scheme != "http" or url.hostname not in ("localhost", "127.0.0.1", "::1")
            or url.path not in ("", "/") or url.query or url.fragment or url.username):
        raise ValueError("poc-seed requires a loopback Kratos admin URL")
    request = Request(base_url.rstrip("/") + path, method=method,
                      data=json.dumps(body).encode() if body is not None else None,
                      headers={"Content-Type": "application/json"})
    try:
        with urlopen(request, timeout=60) as response:
            data = response.read()
            return json.loads(data) if data else None
    except HTTPError as error:
        raise RuntimeError(f"Kratos {method} failed: HTTP {error.code}; no automatic retry") from None
    except (URLError, TimeoutError):
        raise RuntimeError(f"Kratos {method} failed with unknown outcome; reset the POC before retrying") from None


def create_identities(base_url, users, password, identities):
    if not password:
        raise SystemExit("POC_SEED_PASSWORD must be supplied; no default is provided")
    if kratos_request(base_url, "GET", "/admin/identities?per_page=1"):
        raise SystemExit("poc-seed requires a clean Kratos database; run poc-up")
    for user in users:
        identity = kratos_request(base_url, "POST", "/admin/identities", {
            "schema_id": "default", "state": "active",
            "traits": {"email": user["email"],
                       "name": {"first": user["firstName"], "last": user["lastName"]},
                       "accepted_terms": True},
            "credentials": {"password": {"config": {"password": password}}},
            "verifiable_addresses": [{"value": user["email"], "via": "email",
                                      "verified": True, "status": "completed"}],
        })
        identities.append((str(uuid.UUID(user["id"])), str(uuid.UUID(identity["id"]))))


def retire_identities(base_url, identities):
    failed = 0
    for _, identity_id in reversed(identities):
        try:
            kratos_request(base_url, "DELETE", "/admin/identities/" + identity_id)
        except (RuntimeError, ValueError):
            failed += 1
    if failed:
        print(f"Kratos cleanup failed for {failed} identities; reset the POC before retrying")


def query(url, statement, output):
    result = subprocess.run(["psql", "-X", "--dbname", url, "-v", "ON_ERROR_STOP=1", "-qAt"],
                            input=statement, text=True, capture_output=True)
    if result.returncode:
        (output / "target-error.log").write_text(result.stderr)
        raise SystemExit(f"POC SQL failed; see {output / 'target-error.log'}")
    return result.stdout.strip()


def seed(url, dump, output, kratos_url="http://localhost:4434"):
    validate_url(url)
    password = os.environ.pop("POC_SEED_PASSWORD", "")
    if not password:
        raise SystemExit("POC_SEED_PASSWORD must be supplied; no default is provided")
    with dump.open("rb") as source:
        if hashlib.file_digest(source, "sha256").hexdigest() != DUMP_SHA256:
            raise SystemExit("source is not the preserved E1 bench dump; refusing seed")
    output.mkdir(parents=True, exist_ok=True, mode=0o700)
    query(url, CLEAN, output)
    run.CONTAINER = "etl-poc-seed-source"
    counts = run.prepare(dump, output)
    tables = json.loads(run.sql("e1_target", "SELECT json_agg(tablename) FROM pg_tables WHERE schemaname='public'"))
    pristine = run.sql("e1_target", "SELECT jsonb_object_agg(name,rows) FROM (" + " UNION ALL ".join(
        f"SELECT '{table}' AS name,count(*) AS rows FROM public.{run.quote(table)}" for table in tables) + ") expected")
    guard = CLEAN + """
DO $$ DECLARE table_ text; expected_ bigint; actual_ bigint; BEGIN
  FOR table_,expected_ IN SELECT key,value::text::bigint FROM jsonb_each('%s'::jsonb) LOOP
    EXECUTE format('SELECT count(*) FROM public.%%I',table_) INTO actual_;
    IF actual_<>expected_ THEN RAISE EXCEPTION 'POC tables differ from pristine schema seeds'; END IF;
  END LOOP;
END $$;
""" % pristine.replace("'", "''")
    query(url, guard, output)
    users = json.loads(run.sql("e1_source", 'SELECT json_agg(u) FROM public."user" u'))
    identities = []
    load_started = False
    try:
        create_identities(kratos_url, users, password, identities)
        load_started = True
        load(url, output, identities, guard)
    except BaseException:
        if load_started:
            identity_ids = ",".join(f"'{identity_id}'" for _, identity_id in identities)
            try:
                linked = int(query(url, f"SELECT count(*) FROM identity_binding WHERE provider='kratos' AND state='bound' AND external_id IN ({identity_ids})", output))
            except BaseException:
                raise SystemExit("POC commit outcome unknown; identities retained, inspect/reset before retrying") from None
            if linked:
                raise SystemExit("POC import may have committed; identities retained, inspect before retrying") from None
        retire_identities(kratos_url, identities)
        raise
    run.report(counts, dump, output, lambda statement: query(url, statement, output))
    summary = json.loads(query(url, """SELECT jsonb_build_object(
      'users',(SELECT count(*) FROM "user"), 'organizations',(SELECT count(*) FROM organization),
      'accounts',(SELECT count(*) FROM account), 'spaces',(SELECT count(*) FROM space WHERE kind='space'),
      'space_levels',(SELECT jsonb_object_agg(level,rows) FROM (
        SELECT s.level,count(*) AS rows FROM legacy.space s JOIN public.space t USING(id) GROUP BY s.level) levels),
      'packs',(SELECT count(*) FROM space WHERE kind='pack'), 'homepages',(SELECT count(*) FROM space WHERE kind='homepage'),
      'profiles',(SELECT count(*) FROM profile), 'credentials',(SELECT count(*) FROM credential),
      'credentials_from_source',(SELECT count(*) FROM credential c JOIN legacy.credential s USING(id)),
      'plans',(SELECT count(*) FROM license_plan), 'plan_assignments',(SELECT count(*) FROM plan_assignment),
      'templates',(SELECT count(*) FROM template),
      'users_linked_to_kratos',(SELECT count(*) FROM identity_binding WHERE provider='kratos' AND state='bound'))""", output))
    (output / "summary.json").write_text(json.dumps(summary, indent=2) + "\n")
    print(json.dumps(summary, sort_keys=True))
    print("Source accounting: tables.tsv")


def load(url, output, identities, guard):
    # Raw source values are kept in a private temporary directory, never reports.
    with tempfile.TemporaryDirectory(prefix="poc-seed-") as directory:
        script = pathlib.Path(directory) / "load.sql"
        with script.open("w") as target:
            target.write("SET LOCAL jit=off;\nLOCK TABLE entity IN EXCLUSIVE MODE;\n" + guard)
            target.flush()
            run.command(["docker", "exec", run.CONTAINER, "pg_dump", "-U", "x", "-d", "e1_target",
                         "--schema=legacy", "--no-owner", "--no-privileges"], stdout=target)
            target.write("\nSET LOCAL search_path=public,pg_catalog;\nCREATE SCHEMA etl;\n")
            links = [{"user_id": user_id, "kratos_identity_id": identity_id} for user_id, identity_id in identities]
            target.write("SET LOCAL etl.identities='" + json.dumps(links) + "';\n")
            target.write((run.ROOT / "bench/etl/mapping.sql").read_text())
            target.write((run.ROOT / "bench/etl/checks.sql").read_text())
            target.write("""
DO $$ BEGIN
  IF EXISTS(SELECT 1 FROM etl.failures) OR EXISTS(SELECT 1 FROM etl.check_result WHERE NOT passed) THEN
    RAISE EXCEPTION 'E1 loaded-data checks failed; seed rolled back';
  END IF;
  IF (SELECT count(*) FROM etl.identities)<>(SELECT count(*) FROM "user") THEN
    RAISE EXCEPTION 'every imported user requires a Kratos identity';
  END IF;
END $$;
SET CONSTRAINTS ALL IMMEDIATE;
""")
        with (output / "target-load.log").open("w") as log:
            result = subprocess.run(["psql", "-X", "--dbname", url, "-v", "ON_ERROR_STOP=1", "-q",
                                     "--single-transaction", "--file", str(script)], stdout=log, stderr=log)
        if result.returncode:
            raise SystemExit(f"POC import failed; see {output / 'target-load.log'}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--database-url", default="postgres://synapse:synapse@localhost:55439/" + DATABASE)
    parser.add_argument("--dump", type=pathlib.Path,
                        default=pathlib.Path.home() / "alkemio/backups/alkemio-old-bench-seeded-20260612.dump")
    parser.add_argument("--output", type=pathlib.Path, default=pathlib.Path("/tmp/poc-seed-results"))
    parser.add_argument("--kratos-admin-url", default="http://localhost:4434")
    args = parser.parse_args()
    try:
        seed(args.database_url, args.dump, args.output, args.kratos_admin_url)
    except (ValueError, FileNotFoundError, RuntimeError) as error:
        parser.error(str(error))


if __name__ == "__main__":
    main()
