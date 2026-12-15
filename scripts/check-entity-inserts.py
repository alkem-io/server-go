#!/usr/bin/env python3
"""Conservative raw-spine-write gate; not a SQL/Go parser or runtime enforcement.

Scan SQL queries and production Go string literals for raw spine or authz writes, including qualified identifiers,
comments, INSERT/MERGE/COPY. Runtime-built identifiers, generated external code and
nonliteral SQL cannot be proved here; factories/DB guards remain the write contract.
"""
import json
import os
from pathlib import Path
import re
import subprocess

ROOT = Path(__file__).resolve().parents[1]
MANIFEST = 'internal/adapter/postgres/queries/entity-inserts.pending'
WRITE = (r'\b(?:INSERT\s+INTO|MERGE\s+INTO|COPY)\s+(?:ONLY\s+)?(?:(?:"[^"]+"|\w+)\s*\.\s*)?(?:"{table}"|{table})(?=\s|\(|;|$)')


def entries(text):
    return {line.strip() for line in text.splitlines() if line.strip() and not line.startswith('#')}


def strip_comments(sql):
    """Keep separators and quoted tokens; PostgreSQL block comments may nest."""
    result = []
    i = 0
    while i < len(sql):
        if sql[i:i+2] == '--':
            end = sql.find('\n', i)
            i = len(sql) if end < 0 else end
            result.append(' ')
        elif sql[i:i+2] == '/*':
            depth = 1
            i += 2
            while i < len(sql) and depth:
                pair = sql[i:i+2]
                if pair == '/*':
                    depth += 1
                    i += 2
                elif pair == '*/':
                    depth -= 1
                    i += 2
                else:
                    i += 1
            result.append(' ')
        elif sql[i] in "'\"":
            quote = sql[i]
            start = i
            i += 1
            while i < len(sql):
                if sql[i] == quote:
                    i += 1
                    if i < len(sql) and sql[i] == quote:
                        i += 1
                    else:
                        break
                else:
                    i += 1
            result.append(sql[start:i])
        else:
            result.append(sql[i])
            i += 1
    return ''.join(result)


def has_spine_write(sql):
    return has_table_write(sql, "entity")


def has_table_write(sql, table):
    return re.search(WRITE.format(table=re.escape(table)), strip_comments(sql), re.I) is not None


def has_authz_write(sql):
    text = strip_comments(sql)
    # Deliberately reject any write statement mentioning the protected carrier;
    # extra SET targets, aliases, MERGE and COPY do not obscure its ownership.
    return re.search(r'\bauthz_settings\b', text, re.I) is not None and re.search(
        r'\b(?:UPDATE|INSERT|MERGE|COPY)\b', text, re.I) is not None


def handwritten_go(path):
    return not (path.name.endswith('_test.go') or 'sqlc' in path.parts or 'generated' in path.parts
                or path.name == 'models_gen.go' or path.name.endswith('.gen.go'))


def go_literals(paths):
    result = subprocess.run(['go', 'run', './cmd/tools/check-go-literals', *map(str, paths)], cwd=ROOT,
                            text=True, capture_output=True)
    if result.returncode:
        raise SystemExit(f'check-entity-inserts: Go AST literal scan failed: {result.stderr.strip()}')
    for line in result.stdout.splitlines():
        record = json.loads(line)
        yield Path(record['path']), record['value']


def main():
    allowed = entries((ROOT / MANIFEST).read_text())
    found = set()
    authz_writes = set()
    organization_writes = set()
    import_context = set()
    queries = ROOT / 'internal/adapter/postgres/queries'
    for path in [*(ROOT / 'internal').rglob('*.sql'), *(ROOT / 'migrations').glob('*.sql')]:
        # The initial migration is the generated schema snapshot; schema-check owns its
        # bootstrap factories and seed rows. Later migration SQL is an executable delta
        # and must receive the same raw-write scan as query SQL, except the function
        # definitions it replaces, which schema-check holds equal to db/schema.sql.
        if path.name == '0001_initial.up.sql':
            continue
        label = path.relative_to(queries) if path.is_relative_to(queries) else path.relative_to(ROOT)
        text = path.read_text()
        if path.parent.name == 'migrations':
            text = re.sub(r'CREATE\s+OR\s+REPLACE\s+FUNCTION\b.*?\bAS\s+(\$\w*\$).*?\1', '', strip_comments(text),
                          flags=re.S | re.I)
        parts = re.split(r'-- name:\s+(\w+)\s+:[^\n]+\n', text)
        segments = [('UNNAMED', parts[0]), *zip(parts[1::2], parts[2::2])]
        for name, body in segments:
            if 'app.import_batch' in body.lower():
                import_context.add(f'{label}:{name}')
            if has_authz_write(body):
                authz_writes.add(f'{label}:{name}')
            if has_table_write(body, "organization"):
                organization_writes.add(f'{label}:{name}')
            if has_spine_write(body):
                found.add(f'{label}:{name}')
    paths = [path for path in (ROOT / 'internal').rglob('*.go') if handwritten_go(path)]
    for path, value in go_literals(paths):
        path = path.resolve()
        if 'app.import_batch' in value.lower():
            import_context.add(f'{path.relative_to(ROOT)}:SQL_LITERAL')
        if has_authz_write(value):
            authz_writes.add(f'{path.relative_to(ROOT)}:SQL_LITERAL')
        if has_table_write(value, "organization"):
            organization_writes.add(f'{path.relative_to(ROOT)}:SQL_LITERAL')
        if has_spine_write(value):
            found.add(f'{path.relative_to(ROOT)}:SQL_LITERAL')
    errors = []
    if import_context:
        errors.append(f'app.import_batch is reserved for the future E1 runner: {sorted(import_context)}')
    if organization_writes:
        errors.append(f'organization writes require create_organization: {sorted(organization_writes)}')
    if authz_writes:
        errors.append(f'authz_settings writes belong only to declared DB projection triggers: {sorted(authz_writes)}')
    if found != allowed:
        errors.append(f'raw entity writes unlisted={sorted(found-allowed)}; stale debt={sorted(allowed-found)}')
    for ref in (os.environ.get('PENDING_BASE'), 'origin/develop', 'develop'):
        if not ref:
            continue
        base = subprocess.run(['git', 'rev-parse', '--verify', '--quiet', f'{ref}^{{commit}}'], cwd=ROOT, capture_output=True)
        if base.returncode:
            continue
        previous = subprocess.run(['git', 'show', f'{ref}:{MANIFEST}'], cwd=ROOT, text=True, capture_output=True)
        if previous.returncode == 0 and allowed - entries(previous.stdout):
            errors.append(f'{MANIFEST} may only shrink vs {ref}')
        break
    else:
        errors.append('no base ref; set PENDING_BASE')
    if errors:
        raise SystemExit('\n'.join(errors))
    print(f'check-entity-inserts: {len(found)} declared raw insert debt; no unlisted writes')


if __name__ == '__main__':
    main()
