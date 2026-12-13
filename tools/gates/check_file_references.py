#!/usr/bin/env python3
"""Check that saved carriers have a file-admission path and locator parsing is shared."""

from pathlib import Path
import re
import sys

import sqlstmt
from gates import go_blanked
from check_search_facts import calls, factory_set, functions
from check_timestamps import assignments, update_arms

ROOT = Path(__file__).resolve().parents[2]
CARRIERS = 'internal/fileref/carriers.tsv'
EXEMPT = 'tools/gates/file-reference-exempt.tsv'
QUERY = re.compile(r'^-- name: (\w+)\s*:\w+\s*$', re.M)
FUNCTION = re.compile(r'^func\s+(?:\([^\n]*?\)\s*)?(\w+)(?=\s*[\[(])', re.M)
QUERY_USE = re.compile(r'\.\s*(\w+)\b')
ADMIT = re.compile(r'\b(?:referenceCreatedFiles|referenceRequestFiles|ownProfileDescription|'
                   r'ownFileTexts|ownTexts|copyTextFiles|admitLinkedFiles?|admitChoiceText)\(')
FIND_URL = re.compile(r'\b(?:regexp\.(?:MustCompile|Compile)|strings\.(?:CutPrefix|TrimPrefix|HasPrefix|Contains|Index)'
                      r'|bytes\.(?:Index|Contains|HasPrefix))\s*\([^()]*?'
                      r'["`][^"`\n]*(?:/api/files/|/api/private/rest/storage/document/|\{8\}.*\{12\})')
SCAN_UUID = re.compile(r'\bregexp\.(?:MustCompile|Compile)\s*\(\s*["`][^"`\n]*'
                       r'(?:\[[0-9a-fA-F-]+\]\{36\}|\{8\}.*\{12\})')


def query_writes(source, columns, factories):
    toks = sqlstmt.lex(source)
    if calls(toks, factories):
        return True
    for i, tok in enumerate(toks[:-2]):
        if not (sqlstmt.is_id(tok, 'insert') and sqlstmt.is_id(toks[i + 1], 'into')):
            continue
        table, after = sqlstmt.name_at(toks, i + 2)
        if table not in columns:
            continue
        if toks[after].v != '(':
            return True
        end = next(j for j in range(after + 1, len(toks)) if toks[j].v == ')')
        if columns[table] & {t.v for t in toks[after + 1:end] if sqlstmt.is_id(t)}:
            return True
    return any(columns.get(table, set()) & {col for col, _ in assignments(tail)}
               for table, _, tail in update_arms(toks))


def writers(root):
    columns = {table: set(names.split(',')) for table, names in
               (line.split('\t') for line in (root / CARRIERS).read_text().splitlines())}
    schema = functions((root / 'db/schema.sql').read_text())
    factories = factory_set(schema) | {'create_membership_request'}
    write_queries = set()
    for path in (root / 'internal/adapter/postgres/queries').glob('*.sql'):
        sections = QUERY.split(path.read_text())
        for name, body in zip(sections[1::2], sections[2::2]):
            if query_writes(body, columns, factories):
                write_queries.add(name)
    return write_queries


def go_writers(root, queries):
    seen = set()
    failures = []
    unadmitted = set()
    for directory in ('internal', 'cmd'):
        for path in sorted((root / directory).rglob('*.go')):
            relative = path.relative_to(root)
            if (path.name.endswith(('_test.go', '.gen.go', '_gen.go'))
                    or {'sqlc', 'generated', 'testkit', 'importer', 'fileref', 'tools'} & set(relative.parts)):
                continue
            literals, body = go_blanked(path.read_text())
            for match in [*FIND_URL.finditer(literals), *SCAN_UUID.finditer(literals)]:
                if body[match.start()].isspace():
                    continue
                line = literals.count('\n', 0, match.start()) + 1
                failures.append(f'{relative}:{line}: file locators must be identified by internal/fileref')
            items = list(FUNCTION.finditer(body))
            for i, func in enumerate(items):
                end = items[i + 1].start() if i + 1 < len(items) else len(body)
                unit = body[func.end():end]
                called = queries & set(QUERY_USE.findall(unit)) if "internal/adapter/postgres" in str(relative) else set()
                seen |= called
                if ADMIT.search(unit):
                    continue
                unadmitted.update(f'{relative}:{func.group(1)}:{name}' for name in called)
    failures.extend(f'{name}: no Go caller for file carrier write' for name in sorted(queries - seen))
    return unadmitted, failures


def exceptions(root):
    result = set()
    for line in (root / EXEMPT).read_text().splitlines():
        if line.startswith('#') or not line:
            continue
        key, reason = line.split('\t')
        if not reason.strip() or key in result:
            raise ValueError(f'{EXEMPT}: invalid exception {key}')
        result.add(key)
    return result


def main():
    unadmitted, failures = go_writers(ROOT, writers(ROOT))
    if sys.argv[1:] == ['--inventory']:
        print('\n'.join(sorted(unadmitted)))
        return 0
    excluded = exceptions(ROOT)
    failures.extend(f'{item}: carrier write needs file admission' for item in sorted(unadmitted - excluded))
    failures.extend(f'{item}: remove stale carrier exception' for item in sorted(excluded - unadmitted))
    if failures:
        print('\n'.join(failures), file=sys.stderr)
        return 1
    print('check-file-references PASS')
    return 0


if __name__ == '__main__':
    sys.exit(main())
