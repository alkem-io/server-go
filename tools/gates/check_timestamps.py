#!/usr/bin/env python3
"""ARCH-NAMESPACE-A: sqlc UPDATE arms explicitly maintain retained updated_at fields.

Tables come from canonical CREATE TABLE columns. This source gate covers queries/*.sql,
not function bodies or arbitrary SQL; INSERT creation timestamps are reviewed separately.
"""
import argparse
from pathlib import Path
import re
import sys

import sqlstmt


ROOT = Path(__file__).resolve().parents[2]
SCHEMA = 'db/schema.sql'
QUERIES = 'internal/adapter/postgres/queries'


def op(tok, *values):
    return tok.t == 'op' and tok.v in values


def closing(toks, start):
    """Index closing the parenthesis/bracket at start; refuse unmodelled nesting."""
    stack = []
    for i in range(start, len(toks)):
        t = toks[i]
        if op(t, '(', '['):
            stack.append(')' if t.v == '(' else ']')
        elif op(t, ')', ']'):
            if not stack or t.v != stack.pop():
                raise sqlstmt.SQLLexError(f'line {t.line}: mismatched brackets')
            if not stack:
                return i
    raise sqlstmt.SQLLexError(f'line {toks[start].line}: unclosed bracket')


def update_arms(toks):
    """(table, UPDATE token, tokens after SET), including CTEs and each upsert arm.

    An INSERT target belongs to its parenthesis scope, so a nested INSERT cannot
    rebind the enclosing ON CONFLICT. Resolve relation names with sqlstmt.classify.
    """
    insert_target, k = None, 0
    while k < len(toks):
        t = toks[k]
        prev = toks[k - 1] if k else None
        if op(t, '(', '['):
            end = closing(toks, k)
            yield from update_arms(toks[k + 1:end])
            k = end + 1
            continue
        if op(t, ')', ']'):
            raise sqlstmt.SQLLexError(f'line {t.line}: unexpected closing bracket')
        if sqlstmt.is_id(t, 'merge'):
            raise sqlstmt.SQLLexError(f'line {t.line}: MERGE writes are not modelled')
        if sqlstmt.is_id(t, 'insert'):
            stmt = sqlstmt.classify(sqlstmt.Stmt(t.line, t.line, '', toks[k:]))
            if stmt.kind != 'insert' or not stmt.table:
                raise sqlstmt.SQLLexError(f'line {t.line}: INSERT target is not modelled')
            insert_target = stmt.table
        if sqlstmt.is_id(t, 'update') and not sqlstmt.is_id(prev, 'for', 'key'):
            if sqlstmt.is_id(prev, 'do'):
                table, j = insert_target, k + 1
            else:
                stmt = sqlstmt.classify(sqlstmt.Stmt(t.line, t.line, '', toks[k:]))
                table = stmt.table
                _, j = sqlstmt.name_at(toks, k + (2 if sqlstmt.is_id(toks[k + 1], 'only') else 1))
                if j < len(toks) and op(toks[j], '*'):
                    j += 1
                if j < len(toks) and sqlstmt.is_id(toks[j], 'as'):
                    j += 2
                elif j < len(toks) and toks[j].t == 'id' and not sqlstmt.is_id(toks[j], 'set'):
                    j += 1
            if not table or j >= len(toks) or not sqlstmt.is_id(toks[j], 'set'):
                raise sqlstmt.SQLLexError(f'line {t.line}: UPDATE target/SET is not modelled')
            yield table, t, toks[j + 1:]
        k += 1


def assignments(toks):
    """Actual SET items, bounded before FROM/WHERE/RETURNING, with CASE/brackets nested."""
    groups, current, case_depth, k = [], [], 0, 0
    while k < len(toks):
        t = toks[k]
        if op(t, '(', '['):
            end = closing(toks, k)
            current.extend(toks[k:end + 1])
            k = end + 1
            continue
        if sqlstmt.is_id(t, 'case'):
            case_depth += 1
        elif sqlstmt.is_id(t, 'end'):
            case_depth -= 1
        if case_depth == 0:
            if sqlstmt.is_id(t, 'from', 'where', 'returning') or op(t, ';'):
                break
            if op(t, ','):
                groups.append(current)
                current = []
                k += 1
                continue
        current.append(t)
        k += 1
    groups.append(current)
    for group in groups:
        if len(group) < 3 or group[0].t != 'id' or not op(group[1], '='):
            line = group[0].line if group else toks[0].line
            raise sqlstmt.SQLLexError(f'line {line}: SET assignment is not modelled (requires column = expression)')
        yield group[0].v, group[2:]


def is_now(toks):
    while toks and op(toks[0], '(') and closing(toks, 0) == len(toks) - 1:
        toks = toks[1:-1]
    names = [(t.t, t.v) for t in toks]
    return names in ([('id', 'now'), ('op', '('), ('op', ')')],
                     [('id', 'pg_catalog'), ('op', '.'), ('id', 'now'), ('op', '('), ('op', ')')])


def timestamp_tables(schema):
    return {s.table for s in sqlstmt.split(schema)
            if s.kind == 'create_table' and any(c == 'updated_at' for c, _ in s.columns)}


def check_query(text, tables, path):
    """Diagnostics include source line, sqlc query name and the actual write target."""
    names = [(i, m.group(1)) for i, line in enumerate(text.splitlines(), 1)
             if (m := re.match(r'\s*--\s*name:\s*(\w+)\s+:', line))]

    def query(line):
        return next((name for first, name in reversed(names) if first <= line), '<unnamed>')

    errors = []
    try:
        stmts = sqlstmt.split(text)
        for stmt in stmts:
            if not sqlstmt.is_id(stmt.toks[0], 'select', 'with', 'insert', 'update', 'delete', 'values', 'table'):
                raise sqlstmt.SQLLexError(f'line {stmt.start}: query statement head is not modelled')
            for table, token, tail in update_arms(stmt.toks):
                if table not in tables:
                    continue
                values = [rhs for column, rhs in assignments(tail) if column == 'updated_at']
                if len(values) != 1 or not is_now(values[0]):
                    errors.append(f'{path}:{token.line}: query {query(token.line)}: {table} UPDATE requires '
                                  'explicit updated_at = now()')
    except (sqlstmt.SQLLexError, IndexError) as exc:
        errors.append(f'{path}: query timestamp scan refused: {exc}')
    return errors


def check(root):
    tables = timestamp_tables((root / SCHEMA).read_text())
    paths = sorted((root / QUERIES).glob('*.sql'))
    if not tables or not paths:
        raise ValueError('canonical timestamp tables or sqlc query files missing')
    errors = [error for path in paths for error in check_query(path.read_text(), tables, path.relative_to(root))]
    return errors, len(tables), len(paths)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--root', type=Path, default=ROOT)
    args = parser.parse_args(argv)
    try:
        errors, tables, files = check(args.root)
    except (OSError, ValueError) as exc:
        print(f'check-timestamps FAIL: {exc}', file=sys.stderr)
        return 1
    if errors:
        print('\n'.join(errors), file=sys.stderr)
        return 1
    print(f'check-timestamps PASS: {tables} timestamp tables; {files} query files; UPDATE/DO UPDATE arms')
    return 0


if __name__ == '__main__':
    sys.exit(main())
