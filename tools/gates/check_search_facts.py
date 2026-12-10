#!/usr/bin/env python3
"""Every write of a column the search index holds is accompanied by a fact search consumes.

A watched write is: INSERT INTO or DELETE FROM profile or label; an UPDATE (or ON CONFLICT DO UPDATE) whose SET names
profile.display_name|tagline|description|location, entity.parent_id|entity_type, post.stage_id|content_kind or
document.role|doc_type|content_file_id|content_version or file.content_hash; and a call of an entity factory — create_entity_with_profile or a schema function whose body
calls one, derived from schema.sql. Writes are collected per sqlc query, per enclosing Go declaration of a production
string literal, and per schema function body (the factories themselves excepted). Each needs one row of
tools/gates/search-facts.tsv naming the consumed fact its intent enqueues and the test that proves it, or an exemption
with a listed reason; a row without a write fails, and so does a fact row whose test function is in no _test.go file.

What this gate cannot see: rows changed by a cascading delete or by a trigger the application does not call; SQL
assembled at run time; code not merged yet; a new caller of a statement that already has a row; and whether the named
test really exercises the row's write. The consumer's subtree rule and the nightly pass heal the first; the second does
not exist for the watched tables on the delivery base; the third is a request to each owner; the last two are review's:
the gate proves the test exists, review proves it is the right one.
"""
import argparse
import json
from pathlib import Path
import re
import subprocess
import sys

import sqlstmt
from check_timestamps import assignments, update_arms

ROOT = Path(__file__).resolve().parents[2]
SCHEMA = 'db/schema.sql'
QUERIES = 'internal/adapter/postgres/queries'
LEDGER = 'tools/gates/search-facts.tsv'
ROW_TABLES = ('profile', 'label')
COLUMNS = {'profile': {'display_name', 'tagline', 'description', 'location'}, 'entity': {'parent_id', 'entity_type'},
           'post': {'stage_id', 'content_kind'}, 'document': {'role', 'doc_type', 'content_file_id', 'content_version'},
           'file': {'content_hash'}}
KINDS = {'entity.changed.v1', 'space.created.v1', 'activity.subspace.created.v1', 'post.published.v1',
         'post.response.created.v1', 'identity.registered.v1', 'document.deleted.v1'}
REASONS = {'not-indexed-type', 'seed', 'database-internal', 'no-text-change'}
ROOT_FACTORY = 'create_entity_with_profile'


def calls(toks, names):
    return {t.v for t, nxt in zip(toks, toks[1:]) if sqlstmt.is_id(t) and t.v in names and nxt.t == 'op' and nxt.v == '('}


def watched(text, factories):
    """Tables a SQL text writes in a watched way ('entity' for a factory call)."""
    toks = sqlstmt.lex(text)
    tables = {'entity'} if calls(toks, factories) else set()
    for i, t in enumerate(toks):
        if sqlstmt.is_id(t, 'insert', 'delete') and i + 2 < len(toks) and sqlstmt.is_id(toks[i + 1], 'into', 'from'):
            name, _ = sqlstmt.name_at(toks, i + 2 + (1 if sqlstmt.is_id(toks[i + 2], 'only') else 0))
            if name in ROW_TABLES:
                tables.add(name)
    for table, _, tail in update_arms(toks):
        if COLUMNS.get(table, set()) & {column for column, _ in assignments(tail)}:
            tables.add(table)
    return tables


def watched_fragment(text, factories):
    """The same patterns over a Go string literal, which may be a fragment of SQL assembled around constants."""
    try:
        return watched(text, factories)
    except (sqlstmt.SQLLexError, IndexError):
        # Some Go strings are only one part of a SQL statement.
        pass
    text = re.sub(r'--[^\n]*', ' ', text)
    tables = {'entity'} if re.search(r'\b(' + '|'.join(factories) + r')\s*\(', text, re.I) else set()
    identifier = r'(?:"[^"]+"|\w+)'
    qualified = rf'(?:{identifier}\s*\.\s*)?({identifier})'
    targets = re.findall(rf'\bupdate\s+(?:only\s+)?{qualified}(?:\s+(?:as\s+)?{identifier})?\s+set\b'
                         r'(.*?)(?=\bfrom\b|\bwhere\b|\breturning\b|;|$)', text, re.I | re.S)
    insert = re.search(rf'\binsert\s+into\s+(?:only\s+)?{qualified}', text, re.I)
    row_writes = re.findall(rf'\b(?:insert\s+into|delete\s+from)\s+(?:only\s+)?{qualified}', text, re.I)
    tables |= {name.strip('"').lower() for name in row_writes}.intersection(ROW_TABLES)
    upsert = re.search(r'\bdo\s+update\s+set\b(.*?)(?=\bwhere\b|\breturning\b|;|$)', text, re.I | re.S)
    if insert and upsert:
        targets.append((insert.group(1), upsert.group(1)))
    for table, clause in targets:
        table = table.strip('"').lower()
        columns = {c.lower() for c in re.findall(r'(?:^|,)\s*"?(\w+)"?\s*=', clause.strip())}
        if COLUMNS.get(table, set()) & columns:
            tables.add(table)
    return tables


def functions(schema):
    """{name: body} of the schema's functions written in dollar quotes."""
    return {s.name: ''.join(t.v for t in s.toks if t.t == 'dstr') for s in sqlstmt.split(schema)
            if s.kind == 'create_function'}


def factory_set(bodies):
    found = {ROOT_FACTORY}
    while True:
        more = {name for name, body in bodies.items() if name not in found and calls(sqlstmt.lex(body), found)}
        if not more:
            return found
        found |= more


def writes(schema, queries, literals):
    """{key: source} of every watched write; queries is [(label, text)], literals [(path, unit, text)]."""
    bodies = functions(schema)
    factories = factory_set(bodies)
    found = {}

    def add(prefix, text, scan=watched):
        for table in scan(text, factories):
            found[f'{prefix}:{table}'] = prefix

    for name, body in bodies.items():
        if name not in factories:
            add(f'{SCHEMA}:{name}', body)
    for label, text in queries:
        parts = re.split(r'--\s*name:\s*(\w+)\s+:[^\n]*\n', text)
        for name, body in zip(parts[1::2], parts[2::2]):
            add(f'{label}:{name}', body)
    for path, unit, text in literals:
        add(f'{path}:{unit or "FILE"}', text, watched_fragment)
    return found


def ledger(text):
    """{write: (cover, test)} and the row errors."""
    rows, errors = {}, []
    lines = text.splitlines()
    if not lines or lines[0].split('\t') != ['write', 'cover', 'reason', 'test']:
        return rows, ['ledger header must be: write<TAB>cover<TAB>reason<TAB>test']
    for n, line in enumerate(lines[1:], 2):
        if not line.strip():
            continue
        parts = line.split('\t')
        if len(parts) != 4:
            errors.append(f'{LEDGER}:{n}: expected four tab-separated columns')
            continue
        write, cover, reason, test = parts
        if write in rows:
            errors.append(f'{LEDGER}:{n}: duplicate row {write}')
        elif cover == 'exempt' and re.split(r'[:\s]', reason, maxsplit=1)[0] not in REASONS:
            errors.append(f'{LEDGER}:{n}: exemption of {write} needs a reason from {sorted(REASONS)}')
        elif cover != 'exempt' and cover not in KINDS:
            errors.append(f'{LEDGER}:{n}: {cover} is not a kind search consumes')
        elif cover != 'exempt' and not re.fullmatch(r'Test\w+', test):
            errors.append(f'{LEDGER}:{n}: {write} names a fact and needs the test that proves it')
        rows[write] = (cover, test)
    return rows, errors


def tests(root):
    """The test functions declared in the repository's _test.go files."""
    return {m for p in root.rglob('*_test.go') for m in re.findall(r'^func (Test\w+)\(', p.read_text(), re.M)}


def check(found, rows, declared):
    return [f'{key}: watched write without a {LEDGER} row' for key in sorted(found.keys() - rows.keys())] + \
           [f'{LEDGER}: row {key} matches no watched write' for key in sorted(rows.keys() - found.keys())] + \
           [f'{LEDGER}: row {key} names {test}, which no _test.go file declares' for key, (cover, test) in sorted(rows.items())
            if cover != 'exempt' and test and test not in declared]


def go_literals(root):
    paths = [p for p in (root / 'internal').rglob('*.go') if not (p.name.endswith('_test.go') or p.name.endswith('.gen.go')
             or {'sqlc', 'generated', 'testkit'} & set(p.parts) or p.name == 'models_gen.go')]
    result = subprocess.run(['go', 'run', './cmd/tools/check-go-literals', *map(str, paths)], cwd=root, text=True,
                            capture_output=True)
    if result.returncode:
        raise ValueError(f'Go literal scan failed: {result.stderr.strip()}')
    for line in result.stdout.splitlines():
        record = json.loads(line)
        yield str(Path(record['path']).resolve().relative_to(root.resolve())), record['unit'], record['value']


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--root', type=Path, default=ROOT)
    parser.add_argument('--list', action='store_true', help='print the watched writes and exit')
    args = parser.parse_args(argv)
    root = args.root
    try:
        queries = [(str(p.relative_to(root)), p.read_text()) for p in sorted((root / QUERIES).glob('*.sql'))]
        found = writes((root / SCHEMA).read_text(), queries, go_literals(root))
        if args.list:
            print('\n'.join(sorted(found)))
            return 0
        rows, errors = ledger((root / LEDGER).read_text())
    except (OSError, ValueError, IndexError) as exc:
        print(f'check-search-facts FAIL: {exc}', file=sys.stderr)
        return 1
    errors += check(found, rows, tests(root))
    if errors:
        print('\n'.join(errors), file=sys.stderr)
        return 1
    print(f'check-search-facts PASS: {len(found)} watched writes, each with a fact and its test or a listed exemption')
    return 0


if __name__ == '__main__':
    sys.exit(main())
