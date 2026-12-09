#!/usr/bin/env python3
"""Destructive only inside the label-verified E1 scratch container; no host DB input."""
import argparse
import hashlib
import json
import pathlib
import subprocess
import time

ROOT = pathlib.Path(__file__).resolve().parents[2]
CONTAINER = "etl-e1-postgres"


def command(args, **kwargs):
    return subprocess.run(args, check=True, **kwargs)


def sql(database, statement):
    result = subprocess.run(["docker", "exec", "-i", CONTAINER, "psql", "-X", "-U", "x",
                      "-d", database, "-v", "ON_ERROR_STOP=1", "-At", "-q"],
                     input=statement, text=True, capture_output=True)
    if result.returncode:
        # Keep source details off the console; diagnostics stay in the scratch run.
        pathlib.Path('/tmp/e1-etl-last-error.log').write_text(result.stderr)
        raise RuntimeError(f"{database} SQL failed; /tmp/e1-etl-last-error.log")
    return result.stdout.strip()


def quote(name):
    return '"' + name.replace('"', '""') + '"'


def prepare(dump, output):
    inspection = subprocess.run(["docker", "inspect", CONTAINER], capture_output=True, text=True)
    if inspection.returncode:
        command(["docker", "run", "-d", "--name", CONTAINER, "--label", "io.alkemio.etl=E1",
                 "-e", "POSTGRES_USER=x", "-e", "POSTGRES_PASSWORD=x", "-e", "POSTGRES_DB=postgres",
                 "postgres:18-alpine"], capture_output=True)
    else:
        info = json.loads(inspection.stdout)[0]
        if info["Config"].get("Labels", {}).get("io.alkemio.etl") != "E1":
            raise SystemExit("refusing container without E1 ownership label")
        command(["docker", "start", CONTAINER], capture_output=True)
    for _ in range(60):
        if subprocess.run(["docker", "exec", CONTAINER, "pg_isready", "-h", "127.0.0.1", "-U", "x"],
                          stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0:
            break
        time.sleep(0.5)
    else:
        raise SystemExit("scratch Postgres not ready")
    output.mkdir(parents=True, exist_ok=True)
    # Database names are fixed; no URI or arbitrary SQL identifier is accepted.
    for database in ("e1_target", "e1_source"):
        sql("postgres", f"DROP DATABASE IF EXISTS {database} WITH (FORCE)")
        sql("postgres", f"CREATE DATABASE {database}")
    with dump.open("rb") as source, (output / "restore.log").open("w") as log:
        command(["docker", "exec", "-i", CONTAINER, "pg_restore", "-U", "x", "-d", "e1_source",
                 "--no-owner", "--no-privileges", "--exit-on-error"], stdin=source, stdout=log, stderr=log)
    networks = json.loads(subprocess.check_output(
        ["docker", "inspect", "--format", "{{json .NetworkSettings.Networks}}", CONTAINER], text=True))
    addresses = [network["IPAddress"] for network in networks.values() if network.get("IPAddress")]
    if len(addresses) != 1:
        raise SystemExit("E1 scratch container must have one database address")
    with (output / "migrate.log").open("w") as log:
        command(["go", "run", "./cmd/tools/migrate", "-database",
                 f"postgres://x:x@{addresses[0]}:5432/e1_target?sslmode=disable", "-timeout", "300s"],
                cwd=ROOT, stdout=log, stderr=log)
    sql("e1_target", """CREATE EXTENSION postgres_fdw;
        CREATE SERVER legacy_source FOREIGN DATA WRAPPER postgres_fdw
          OPTIONS(host '127.0.0.1',dbname 'e1_source',port '5432');
        CREATE USER MAPPING FOR CURRENT_USER SERVER legacy_source OPTIONS(user 'x',password 'x');
        CREATE SCHEMA remote; CREATE SCHEMA legacy; CREATE SCHEMA etl;""")
    columns = json.loads(sql("e1_source", """SELECT json_agg(x ORDER BY table_name,ordinal_position) FROM
        (SELECT table_name,column_name,ordinal_position,data_type='USER-DEFINED' AS is_enum,
          CASE WHEN data_type='USER-DEFINED' THEN 'text'
               WHEN data_type='ARRAY' THEN 'text[]' ELSE data_type END AS target_type
         FROM information_schema.columns c WHERE table_schema='public'
         AND EXISTS(SELECT 1 FROM information_schema.tables t WHERE t.table_schema=c.table_schema
           AND t.table_name=c.table_name AND t.table_type='BASE TABLE')) x"""))
    tables, exports = {}, {}
    for column in columns:
        tables.setdefault(column["table_name"], []).append(
            quote(column["column_name"]) + " " + column["target_type"])
        field = quote(column['column_name'])
        exports.setdefault(column['table_name'], []).append(
            field + ('::text AS ' + field if column['is_enum'] else ''))
    sql('e1_source', 'CREATE SCHEMA etl_export;' + '\n'.join(
        f'CREATE VIEW etl_export.{quote(table)} AS SELECT {",".join(fields)} FROM public.{quote(table)};'
        for table, fields in exports.items()))
    declarations = []
    for table, fields in tables.items():
        # Legacy enums are read as text; target registry types are never altered.
        declarations.append(f"CREATE FOREIGN TABLE remote.{quote(table)} ({','.join(fields)}) "
            f"SERVER legacy_source OPTIONS(schema_name 'etl_export',table_name '{table}');")
    sql('e1_target', '\n'.join(declarations))
    sql('e1_target', '\n'.join(
        f'CREATE TABLE legacy.{quote(table)} AS SELECT * FROM remote.{quote(table)};'
        for table in tables) + 'ANALYZE;')
    counts = json.loads(sql('e1_source', 'SELECT json_agg(x) FROM (' + ' UNION ALL '.join(
        f"SELECT '{table}' AS table,count(*) AS rows FROM public.{quote(table)}" for table in tables) + ') x'))
    counts.sort(key=lambda x: (-x["rows"], x["table"]))
    return counts


def rehearse(dump, output):
    counts = prepare(dump, output)
    sql("e1_target", "BEGIN; SET LOCAL jit=off;\n" + (ROOT / "bench/etl/mapping.sql").read_text() + "\nCOMMIT;")
    sql("e1_target", (ROOT / "bench/etl/checks.sql").read_text())
    report(counts, dump, output, lambda statement: sql("e1_target", statement))


def report(counts, dump, output, query):
    checks = query("SELECT name||': '||CASE WHEN passed THEN 'PASS' ELSE 'FAIL' END FROM etl.check_result ORDER BY name")
    probes = json.loads(query((ROOT / "bench/etl/probes.sql").read_text()))
    outcomes = json.loads(query("SELECT coalesce(json_agg(x),'[]') FROM etl.outcomes x"))
    rules = json.loads((ROOT / "bench/etl/classification.json").read_text())
    results = {row["source_table"]: row for row in outcomes}
    report = []
    for position, count in enumerate(counts):
        table = count["table"]
        rule = rules.get(table)
        if rule is None and count['rows'] == 0 and (
                table.startswith(('_agent_backup_', '_auth_profile_backup_')) or
                table in ('_agent_table_backup', '_invitation_contributor_type_backup')):
            rule = {"class": "dropped", "reason": "obsolete migration backup, empty in this dump"}
        if rule is None:
            raise SystemExit(f"unclassified source table: {table}")
        result = results.get(table, {})
        mapped, partial = int(result.get("mapped", 0)), int(result.get("partial", 0))
        dropped = count["rows"] if rule["class"] == "dropped" else int(result.get("dropped", 0))
        if mapped + partial + dropped > count["rows"]:
            raise SystemExit(f"overcount: {table}")
        report.append({**count, **rule, "top20": position < 20, "mapped": mapped,
                       "partial": partial, "dropped": dropped,
                       "unmappable": count["rows"]-mapped-partial-dropped})
    failures = json.loads(query("SELECT coalesce(json_agg(x),'[]') FROM etl.failures x"))
    (output / "tables.json").write_text(json.dumps(report, indent=2) + "\n")
    header = ['table', 'rows', 'class', 'mapped', 'partial', 'dropped', 'unmappable', 'reason']
    (output/'tables.tsv').write_text('\t'.join(header)+'\n'+'\n'.join(
        '\t'.join(str(row[key]) for key in header) for row in report)+'\n')
    (output / "failures.json").write_text(json.dumps(failures, indent=2) + "\n")
    (output / "probes.json").write_text(json.dumps(probes, indent=2) + "\n")
    (output / "checks.txt").write_text(checks + "\n")
    with dump.open('rb') as source:
        dump_hash = hashlib.file_digest(source, 'sha256').hexdigest()
    manifest = {'source_sha256': dump_hash,
                'target_schema_sha256': hashlib.sha256((ROOT/'db/schema.sql').read_bytes()).hexdigest(),
                'postgres_version': query('SHOW server_version')}
    (output/'manifest.json').write_text(json.dumps(manifest, indent=2)+'\n')
    print(f"{len(report)} tables; {sum(x['rows'] for x in report)} source rows")
    print(checks)
    print(f"Aggregate results: {output}; no source row contents exported")
    if query('SELECT count(*) FROM etl.check_result WHERE NOT passed') != '0' or failures:
        raise SystemExit('loaded-data invariants failed; see checks.txt')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--dump", type=pathlib.Path,
                        default=pathlib.Path.home() / "alkemio/backups/alkemio-old-bench-seeded-20260612.dump")
    parser.add_argument("--output", type=pathlib.Path, default=pathlib.Path("/tmp/e1-etl-results"))
    args = parser.parse_args()
    if not args.dump.is_file():
        parser.error("source dump missing")
    rehearse(args.dump, args.output)


if __name__ == "__main__":
    main()
