"""Which authorization changes a diff carries: one JSON document on stdout, for review routing and a later gate.

Reads the committed diff from merge-base(HEAD, base) to HEAD (base: --base, else gatelib's base ref). A changed line
is a privilege check when it lies inside the argument list of a call to a named evaluator entry point, or when it
holds an authz_privilege value in a file that calls one or sits under the query directories. Values are never followed
through casts, CTEs or result columns: over-reporting only routes a change to the evaluator's code owner.
"""
import argparse
import bisect
import json
import os
import re
import sys

import gatelib as g
import sqlstmt

RULES = 'db/seed/rules/'
KERNEL = 'integration/authz/native/'
BINDING = 'internal/adapter/postgres/scope/authorization.go'
GUARDS = 'db/guard-checks.sql'
QUERY_DIRS = ('internal/adapter/postgres/queries/', 'internal/adapter/postgres/page_queries/')
GENERATED_DIRS = ('internal/adapter/postgres/sqlc/', 'internal/adapter/graphql/generated/', 'migrations/')
CODE = ('.go', '.sql', '.in', '.tmpl')

GO_CALL = re.compile(r'(?<!\w)(?:CheckPrivileges?|checkVisibleAction)\s*\(|\.\s*Decide\s*\(')
SQL_CALL = re.compile(r'(?<![\w$])(?:authz_evaluate|authz_evaluate_bound|authz_subtree_batch|authz_holders|'
                      r'authz_file_access|matrix_media_access|authz_native_check)\s*\(', re.I)


def generated(path):
    return (path.startswith(GENERATED_DIRS) or path.endswith('model/models_gen.go')
            or '.gen.' in os.path.basename(path))


def blank(chars, a, b):
    for k in range(a, b):
        if chars[k] != '\n':
            chars[k] = ' '


def go_scan(text):
    """The Go source with comments and string contents blanked, and the (start, end) of each string's contents."""
    code, strings, i, n = list(text), [], 0, len(text)
    while i < n:
        if text.startswith('//', i) or text.startswith('/*', i):
            j = text.find('\n' if text[i + 1] == '/' else '*/', i + 2)
            j = n if j < 0 else j + (0 if text[i + 1] == '/' else 2)
            blank(code, i, j)
            i = j
        elif text[i] in '`"\'':
            j = i + 1
            while j < n and text[j] != text[i] and (text[i] == '`' or text[j] != '\n'):
                j += 2 if text[i] != '`' and text[j] == '\\' else 1
            j = min(j, n)
            strings.append((i + 1, j))
            blank(code, i + 1, j)
            i = j + 1
        else:
            i += 1
    return ''.join(code), strings


def sql_scan(text):
    """The SQL text with -- and /* */ comments blanked; quoted strings and identifiers are kept."""
    code, i, n = list(text), 0, len(text)
    while i < n:
        if text.startswith('--', i) or text.startswith('/*', i):
            j = text.find('\n' if text[i] == '-' else '*/', i + 2)
            j = n if j < 0 else j + (0 if text[i] == '-' else 2)
            blank(code, i, j)
            i = j
        elif text[i] in '\'"':
            j = text.find(text[i], i + 1)
            i = n if j < 0 else j + 1
        else:
            i += 1
    return ''.join(code)


def call_spans(code, pattern):
    """(start, end) of each call of `pattern` through its closing parenthesis (end of text when unbalanced)."""
    for m in pattern.finditer(code):
        depth, end = 0, len(code)
        for k in range(m.end() - 1, len(code)):
            depth += {'(': 1, ')': -1}.get(code[k], 0)
            if depth == 0:
                end = k + 1
                break
        yield m.start(), end


def check_lines(path, text, values):
    """1-based numbers of the lines of `text` that are privilege checks."""
    if path.endswith('.go'):
        code, strings = go_scan(text)
        spans = list(call_spans(code, GO_CALL))
        for a, b in strings:
            spans += [(a + s, a + e) for s, e in call_spans(sql_scan(text[a:b]), SQL_CALL)]
    else:
        spans = list(call_spans(sql_scan(text), SQL_CALL))
    starts = [0] + [m.end() for m in re.finditer('\n', text)]
    lines = set()
    for s, e in spans:
        lines.update(range(bisect.bisect(starts, s), bisect.bisect(starts, max(s, e - 1)) + 1))
    if values and (spans or path.startswith(QUERY_DIRS)):
        lines.update(n for n, line in enumerate(text.split('\n'), 1) if values.search(line))
    return lines


def schema_spans(text):
    """Line spans of CREATE TYPE authz_privilege and of the evaluator functions, and the privilege names."""
    enum, evaluator, names = [], [], set()
    for s in sqlstmt.split(text or ''):
        if s.kind == 'create_type' and s.name == 'authz_privilege':
            enum.append((s.start, s.end))
            names.update(t.v for t in s.toks if t.t == 'str')
        elif s.kind == 'create_function' and (s.name.startswith('authz_') or s.name == 'matrix_media_access'):
            evaluator.append((s.start, s.end))
    return enum, evaluator, names


def touches(h, base, head):
    """Whether hunk h changes a line inside one of the base spans (removed side) or head spans (added side)."""
    def hit(start, length, spans):
        return length > 0 and any(a <= start + length - 1 and start <= b for a, b in spans)
    return hit(h.old_start, h.old_len, base) or hit(h.new_start, h.new_len, head)


def record(h):
    return {'path': h.path, 'id': h.id, 'old_start': h.old_start, 'old_lines': h.old_len, 'new_start': h.new_start,
            'new_lines': h.new_len, 'removed': h.removed, 'added': h.added}


def classify(mb):
    paths = [p for p in g.git('diff', '--no-renames', '--name-only', '-z', mb, 'HEAD').split('\0')
             if p and not generated(p)]
    base_enum, base_eval, base_names = schema_spans(g.base_text(mb, g.SCHEMA))
    head_enum, head_eval, head_names = schema_spans(g.base_text('HEAD', g.SCHEMA))
    names = sorted(base_names | head_names, key=lambda x: (-len(x), x))
    values = re.compile(r"""['"`{,]\s*(?:%s)\s*['"`},]""" % '|'.join(map(re.escape, names))) if names else None
    out = {'binding': [], 'evaluator_sql': [], 'gated_actions': {}, 'kernel': [], 'other_code': [], 'rule_rows': [],
           'rule_support': []}
    for p in sorted(paths):
        if p.startswith(RULES):
            out['rule_rows'].append(p)
        elif p.startswith(KERNEL):
            out['kernel'].append(p)
        elif p == BINDING:
            out['binding'].append(p)
        elif p.endswith(CODE):
            hunks = g.parse_diff(g.git('diff', '--no-renames', '--no-color', '--no-ext-diff', '-U0', mb, 'HEAD',
                                       '--', p), p)
            rest = []
            for h in hunks:
                support = p == GUARDS or (p == g.SCHEMA and touches(h, base_enum, head_enum))
                evaluator = p == g.SCHEMA and touches(h, base_eval, head_eval)
                if support:
                    out['rule_support'].append(record(h))
                if evaluator:
                    out['evaluator_sql'].append(record(h))
                if not (support or evaluator or h.binary):
                    rest.append(h)
            classify_lines(out, p, mb, rest, values)
    return out


def classify_lines(out, path, mb, hunks, values):
    if not hunks:
        return
    sides = {}
    for side, ref, start, attr in (('removed', mb, 'old_start', 'removed'), ('added', 'HEAD', 'new_start', 'added')):
        checks = check_lines(path, g.base_text(ref, path) or '', values)
        sides[side] = [{'line': getattr(h, start) + i, 'text': t} for h in hunks for i, t in enumerate(getattr(h, attr))
                       if getattr(h, start) + i in checks]
    if sides['removed'] or sides['added']:
        out['gated_actions'][path] = sides
    reported = sum(1 for side in sides.values() for x in side if x['text'].strip())
    if sum(1 for h in hunks for t in h.changed() if t.strip()) > reported:
        out['other_code'].append(path)


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__.split('\n', 1)[0])
    parser.add_argument('--base', help='base ref (default: GATE_BASE, then origin/develop, then develop)')
    args = parser.parse_args(argv)
    try:
        result = classify(g.merge_base(args.base))
    except (g.GateError, sqlstmt.SQLLexError) as e:
        print(f'authz_classify: {e}', file=sys.stderr)
        return 1
    print(json.dumps(result, indent=2, sort_keys=True))
    return 0


if __name__ == '__main__':
    sys.exit(main(sys.argv[1:]))
