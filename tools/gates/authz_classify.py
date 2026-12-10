"""Which authorization changes a diff carries: one JSON document on stdout, for review routing and a later gate.

Reads the committed diff from merge-base(HEAD, base) to HEAD (base: --base, else gatelib's base ref). A changed line
is a privilege check when it lies inside the argument list of a call to a named evaluator entry point, or when it
holds an authz_privilege value in a file that calls one or sits under the query directories. Values are never followed
through casts, CTEs or result columns: over-reporting only routes a change to the evaluator's code owner. SQL is
read with sqlstmt.lex, the gates' one SQL lexer. Go strings are decoded, strings joined by `+` alone are lexed as one
text, and all of a file's strings form one token stream, so a call whose name or arguments span several strings is one
call.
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

GO_CALL = re.compile(r'(?<!\w)(?:CheckPrivileges?|HasPrivilege|checkVisibleAction)\s*\(|\.\s*Decide\s*\(')
SQL_ENTRY = ('authz_evaluate', 'authz_evaluate_bound', 'authz_subtree_batch', 'authz_holders', 'authz_file_access',
             'file_read_set', 'file_access_set', 'matrix_media_access', 'authz_native_check')
SQL_ENTRY_WORD = re.compile(r'(?<![\w$])(?:%s)(?![\w$])' % '|'.join(SQL_ENTRY), re.I)
TEMPLATE_ACTION = re.compile(r'\{\{.*?\}\}', re.S)
GO_CHAR = re.compile(r'\\(?:x[0-9a-fA-F]{2}|u[0-9a-fA-F]{4}|U[0-9a-fA-F]{8}|[0-7]{3}|.)|.', re.S)
GO_SIMPLE_ESCAPE = {'a': '\a', 'b': '\b', 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t', 'v': '\v'}
GO_JOIN = re.compile(r'\s*\+\s*')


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


def go_calls(code):
    """(start, end) of each named Go call through its closing parenthesis (end of text when unbalanced)."""
    for m in GO_CALL.finditer(code):
        depth, end = 0, len(code)
        for k in range(m.end() - 1, len(code)):
            depth += {'(': 1, ')': -1}.get(code[k], 0)
            if depth == 0:
                end = k + 1
                break
        yield m.start(), end


def go_decode(text, a, b):
    """The characters the contents text[a:b] of a Go string denote, and the offset in `text` of each."""
    if text[a - 1] == '`':
        return text[a:b], list(range(a, b))
    chars, offsets = [], []
    for m in GO_CHAR.finditer(text, a, b):
        e = m.group()
        if e[0] != '\\':
            chars.append(e)
        elif e[1] in 'xuU' or e[1].isdigit():
            chars.append(chr(int(e[2:], 16) if e[1] in 'xuU' else int(e[1:], 8)))
        else:
            chars.append(GO_SIMPLE_ESCAPE.get(e[1], e[1]))
        offsets.append(m.start())
    return ''.join(chars), offsets


def go_sql(text, code, strings):
    """sqlstmt tokens, function bodies included, of the Go strings that lex as SQL, as one stream positioned in
    `text`; strings joined by `+` alone are decoded and lexed as one text. Also the spans of the texts that do not lex
    but name an entry point, which run to the end of the text like an unclosed call."""
    units = []                                     # [characters, their offsets in text, end of the last string]
    for a, b in strings:
        if text[a - 1] == "'":                     # a rune literal, never SQL
            continue
        chars, offsets = go_decode(text, a, b)
        if units and GO_JOIN.fullmatch(code, units[-1][2] + 1, a - 1):
            units[-1][0] += chars
            units[-1][1] += offsets
            units[-1][2] = b
        else:
            units.append([chars, offsets, b])
    toks, opaque = [], []
    for chars, offsets, _ in units:
        try:
            part, spans = with_bodies(sqlstmt.lex(chars))
        except sqlstmt.SQLLexError:
            if SQL_ENTRY_WORD.search(chars):
                opaque.append((offsets[0], len(text)))
            continue
        for t in part:
            t.pos, t.end = offsets[t.pos], offsets[t.end - 1] + 1
        toks += part
        opaque += [(offsets[s], offsets[e - 1] + 1) for s, e in spans]
    return toks, opaque


def with_bodies(toks):
    """`toks` with the tokens of each dollar-quoted body that lexes as SQL (a function body) after its string token,
    positioned in the same text; and the spans of the bodies that do not lex but name an entry point."""
    out, opaque = [], []
    for t in toks:
        out.append(t)
        if t.t != 'dstr':
            continue
        a = t.pos + (t.end - t.pos - len(t.v)) // 2     # the body's first character, past the opening tag
        try:
            inner = sqlstmt.lex(t.v)
        except sqlstmt.SQLLexError:
            if SQL_ENTRY_WORD.search(t.v):
                opaque.append((t.pos, t.end))
            continue
        for u in inner:
            u.pos, u.end = u.pos + a, u.end + a
        inner, more = with_bodies(inner)
        out += inner
        opaque += more
    return out, opaque


def sql_calls(toks, n):
    """(start, end) of each call of a named SQL entry point (a quoted or schema-qualified name included) through its
    closing parenthesis token (n when unbalanced); parentheses inside strings, identifiers and comments never count,
    nor do those of a dollar-quoted body passed as an argument."""
    for k, t in enumerate(toks[:-1]):
        if t.t == 'id' and t.v in SQL_ENTRY and toks[k + 1].t == 'op' and toks[k + 1].v == '(':
            depth, end, body_end = 0, n, -1
            for j in range(k + 1, len(toks)):
                u = toks[j]
                if u.pos < body_end:
                    continue
                if u.t == 'dstr':
                    body_end = u.end
                elif u.t == 'op' and u.v in ('(', ')'):
                    depth += 1 if u.v == '(' else -1
                    if depth == 0:
                        end = u.end
                        break
            yield t.pos, end


def privilege_value(v, names):
    """Whether string contents `v` are an authz_privilege value, or an array literal holding one."""
    v = v.strip()
    if v[:1] == '{' and v[-1:] == '}':
        return any(x.strip().strip('"') in names for x in v[1:-1].split(','))
    return v in names


def check_lines(path, text, names):
    """1-based numbers of the lines of `text` that are privilege checks."""
    if path.endswith('.go'):
        code, strings = go_scan(text)
        toks, spans = go_sql(text, code, strings)
        spans += go_calls(code)
        values = [(a, b) for a, b in strings if privilege_value(go_decode(text, a, b)[0], names)]
    else:   # template actions blanked, psql meta-commands dropped; SQL the lexer cannot read fails the run
        toks, spans = with_bodies(sqlstmt.lex(TEMPLATE_ACTION.sub(lambda m: re.sub(r'[^\n]', ' ', m.group()), text),
                                              psql=True))
        values = []
    spans += list(sql_calls(toks, len(text)))
    values += [(t.pos, t.end) for t in toks if t.t in ('str', 'dstr') and privilege_value(t.v, names)]
    starts = [0] + [m.end() for m in re.finditer('\n', text)]
    lines = set()
    for s, e in spans + (values if spans or path.startswith(QUERY_DIRS) else []):
        lines.update(range(bisect.bisect(starts, s), bisect.bisect(starts, max(s, e - 1)) + 1))
    return lines


def schema_spans(text):
    """Line spans of CREATE TYPE authz_privilege and of the evaluator functions, and the privilege names."""
    enum, evaluator, names = [], [], set()
    for s in sqlstmt.split(text or ''):
        if s.kind == 'create_type' and s.name == 'authz_privilege':
            enum.append((s.start, s.end))
            names.update(t.v for t in s.toks if t.t in ('str', 'dstr'))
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
    names = base_names | head_names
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
            # --text: a source marked binary by Git attributes is still classified from its text;
            # --inter-hunk-context=0: a diff.interHunkContext setting must not merge hunks over unchanged lines
            hunks = g.parse_diff(g.git('diff', '--no-renames', '--no-color', '--no-ext-diff', '--text', '--no-textconv',
                                       '-U0', '--inter-hunk-context=0', mb, 'HEAD', '--', p), p)
            rest = []
            for h in hunks:
                support = p == GUARDS or (p == g.SCHEMA and touches(h, base_enum, head_enum))
                evaluator = p == g.SCHEMA and touches(h, base_eval, head_eval)
                if support:
                    out['rule_support'].append(record(h))
                if evaluator:
                    out['evaluator_sql'].append(record(h))
                if not (support or evaluator):
                    rest.append(h)
            if classify_lines(out, p, mb, rest, names) or not hunks:
                out['other_code'].append(p)
    return out


def classify_lines(out, path, mb, hunks, names):
    """Record the changed lines of `hunks` that are privilege checks; whether any other changed line remains."""
    if not hunks:
        return False
    sides = {}
    for side, ref, start, attr in (('removed', mb, 'old_start', 'removed'), ('added', 'HEAD', 'new_start', 'added')):
        checks = check_lines(path, g.base_text(ref, path) or '', names)
        sides[side] = [{'line': getattr(h, start) + i, 'text': t} for h in hunks for i, t in enumerate(getattr(h, attr))
                       if getattr(h, start) + i in checks]
    if sides['removed'] or sides['added']:
        out['gated_actions'][path] = sides
    return sum(len(h.changed()) for h in hunks) > len(sides['removed']) + len(sides['added'])


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__.split('\n', 1)[0])
    parser.add_argument('--base', help='base ref (default: GATE_BASE, then PENDING_BASE, then origin/develop, '
                                       'then develop)')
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
