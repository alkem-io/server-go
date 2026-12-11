#!/usr/bin/env python3
"""Source gates: SQL object growth, kernel loops, query-plan exceptions, direct evaluator calls.

usage: gates.py [all|sql-objects|kernel-loops|sql-plan-baseline|authz-single-path] ...   (exit 1 on any FAIL)
Each gate prints 'PASS <gate>' or one 'FAIL <gate>: …' line per violation. Inputs and their provenance are
described in gatelib.py.
"""
import re
import subprocess
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
for _name in ('gatelib', 'sqlstmt'):   # a module of another checkout must not shadow this one
    _mod = sys.modules.get(_name)
    if _mod is not None and Path(_mod.__file__).resolve().parent != HERE:
        del sys.modules[_name]
import gatelib as g  # noqa: E402
import sqlstmt  # noqa: E402

NATIVE = 'integration/authz/native'
class Context:
    def __init__(self, *, base=None, branch=None):
        self.notes = []
        self.mb = base or g.merge_base()
        self.branch = branch or g.branch()
        self.paths = g.changed_paths(self.mb)


# --------------------------------------------------------------------------------------------- driver

def native_files(ref=None):
    """Read the exact native inputs from the same base, index or working tree as schema.sql."""
    if ref:
        names = g.git('ls-tree', '-r', '-z', '--name-only', ref, '--', NATIVE)
        return {n: g.git('show', f'{ref}:{n}', text=False) for n in names.split('\0') if n}
    names = g.git('ls-files', '-z', '--cached', '--', NATIVE).split('\0')
    if g.INDEX:
        return {n: g.git('show', f':{n}', text=False) for n in names if n}
    names += g.git('ls-files', '-z', '--others', '--exclude-standard', '--', NATIVE).split('\0')
    return {n: (g.ROOT / n).read_bytes() for n in names if n and (g.ROOT / n).is_file()}


def function_lines(stmt, *, schema):
    body = next((token for token in stmt.toks if token.t == 'dstr'), None)
    if body is None and schema:
        raise g.GateError('SQL function body delimiter missing')
    last = body.line + body.v.count('\n') if body else stmt.end
    return last - stmt.start + 1


def gate_sql_objects(ctx):
    """SQL functions, triggers and function body lines may not grow against the merge base."""
    counts = []
    for ref in (ctx.mb, None):
        schema = g.base_text(ref, g.SCHEMA) if ref else g.head_text(g.SCHEMA)
        if schema is None and ref:
            ctx.notes.append(f'BOOTSTRAP {g.SCHEMA}: absent at the merge base, read from the working tree')
            schema, ref = g.head_text(g.SCHEMA), None
        if schema is None:
            raise g.GateError(f'{g.SCHEMA}: missing SQL snapshot')
        statements = sqlstmt.split(schema)
        lines = []
        files = [(statements, True)] + [(sqlstmt.split(contents.decode()), False)
                 for path, contents in native_files(ref).items() if g.glob_match(f'{NATIVE}/*.sql', path)]
        for sql, schema_only in files:
            lines += [function_lines(stmt, schema=schema_only) for stmt in sql if stmt.kind == 'create_function']
        triggers = sum(stmt.kind == 'create_trigger' for stmt in statements)
        counts.append((len(lines), triggers, sum(lines)))
    before, after = counts
    ctx.notes.append(f'SQL objects {after} (functions/triggers/body lines); base {before}')
    if any(new > old for old, new in zip(before, after, strict=True)):
        return [f'SQL objects grow from merge base {before} to {after}']
    return []


# --------------------------------------------------------------------------------------------- kernel loops

KERNEL = f'{NATIVE}/kernel.c'
# The kernel's checked loop forms, pinned (comments and whitespace aside): any other text for them fails, so a change to
# a form is a change to this gate.
KERNEL_FORMS = {
    'AZ_POLL': '#define AZ_POLL() (INTERRUPTS_PENDING_CONDITION() ? ProcessInterrupts() : (void) 0)',
    'each': '#define each(cell, list) for (ForEachState cell##__state = {(list), 0}; (AZ_POLL(), cell##__state.i < '
            'list_length(cell##__state.l)) ? (cell = list_nth_cell(cell##__state.l, cell##__state.i), true) : '
            '(cell = NULL, false); cell##__state.i++)',
    'each_for': '#define each_for(init, cond, step) for (init; (AZ_POLL(), (cond)); step)',
    'each_while': '#define each_while(cond) while ((AZ_POLL(), (cond)))',
    'fixed_for': '#define fixed_for(i, n, max) for (int i##__end = Min((n), (max)), i = 0; i < i##__end; i++)',
}
# The kernel's one row step, judged by its purpose: the file's only systable_getnext call sits in
# one function whose body runs CHECK_FOR_INTERRUPTS(); unconditionally before it, so every scan step (a miss included)
# can be cancelled, whatever the function, struct and field names.
KERNEL_SORTS = ('qsort', 'pg_qsort', 'qsort_arg')
KERNEL_LOOP_WORD = re.compile(r'\b(for|while|do|goto|foreach\w*|forboth|forthree|forfour|forfive|for_each_\w+)\b')
# PostgreSQL helpers with data-sized loops of their own, replaced by the kernel's polled code; a sort counts as one data
# loop when a poll statement comes directly before it
KERNEL_UNPOLLED = re.compile(r'\b(list_concat_unique_ptr|list_union\w*|list_append_unique\w*|list_member_ptr|'
                             r'list_difference\w*|list_intersection\w*|qsort|pg_qsort|qsort_arg)\s*\(')


def c_lines(text):
    """Per source line: the code with comments and literals blanked, and the line's comment texts."""
    code, notes, cur, note, line_notes = [], [], [], None, []
    i, n, state, quote = 0, len(text), 'code', ''
    while i < n:
        ch, nx = text[i], text[i + 1] if i + 1 < n else ''
        if ch == '\n':
            if note is not None:
                line_notes.append(''.join(note))
                note = [] if state == 'block' else None
            code.append(''.join(cur))
            notes.append(line_notes)
            cur, line_notes = [], []
            if state == 'line':
                state = 'code'
            i += 1
            continue
        if state == 'code':
            if ch == '/' and nx in '*/':
                state, note = ('block' if nx == '*' else 'line'), []
                cur.append('  ')
                i += 2
                continue
            if ch in '"\'':
                state, quote = 'literal', ch
            cur.append(ch)
        elif state in ('block', 'line'):
            if state == 'block' and ch == '*' and nx == '/':
                line_notes.append(''.join(note))
                state, note = 'code', None
                cur.append('  ')
                i += 2
                continue
            note.append(ch)
            cur.append(' ')
        else:
            if ch == '\\':
                cur.append('  ')
                i += 2
                continue
            if ch == quote:
                state = 'code'
                cur.append(ch)
            else:
                cur.append(' ')
        i += 1
    if note is not None:
        line_notes.append(''.join(note))
    code.append(''.join(cur))
    notes.append(line_notes)
    return code, notes


def _close(text, i, pair='()'):
    """Index just past the bracket matching text[i]."""
    depth = 0
    for j in range(i, len(text)):
        depth += (text[j] == pair[0]) - (text[j] == pair[1])
        if depth == 0:
            return j + 1
    raise ValueError('unbalanced')


def _top(text, sep):
    """text split at sep where no bracket is open."""
    out, depth, start = [], 0, 0
    for j, ch in enumerate(text):
        depth += (ch in '([{') - (ch in ')]}')
        if depth == 0 and text.startswith(sep, j):
            out.append(text[start:j])
            start = j + len(sep)
    return out + [text[start:]]


def _fixed_use(code, at, consts):
    """fixed_for(i, n, MAX) at code[at]: MAX is a compile-time constant and i is assigned nowhere in the loop. None if
    so, else the reason."""
    open_ = code.index('(', at)
    end = _close(code, open_)
    args = [' '.join(a.split()) for a in _top(code[open_ + 1:end - 1], ',')]
    if len(args) != 3 or not re.fullmatch(r'\w+', args[0]):
        return 'not fixed_for(counter, count, bound)'
    if not (args[2].isdigit() or args[2] in consts):
        return f'its bound {args[2]} is not a compile-time constant'
    j = end
    while code[j].isspace():
        j += 1
    body_end = _close(code, j, '{}') if code[j] == '{' else code.index(';', j) + 1
    if code[j] != '{' and re.match(r'\s*else\b', code[body_end:]):
        return 'an unbraced body followed by else'
    body, v = code[j:body_end], args[0]
    assigned = re.search(rf'(?<![=!<>])\b{v}\s*(?:[-+*/%&|^]|<<|>>)?=(?!=)|(?:\+\+|--)\s*{v}\b|\b{v}\s*(?:\+\+|--)',
                         body)
    taken = any(not re.search(r'[\w)\]&]\s*$', body[:m.start()]) for m in re.finditer(rf'&(?!&)\s*{v}\b', body))
    return f'{v} is assigned inside the loop' if assigned or taken else None


def kernel_loop_faults(text, path=KERNEL, local=lambda name: False):
    """Every loop of the native kernel is one of its pinned forms (KERNEL_FORMS): a loop whose length depends
    on data checks for a cancel on each iteration (each / each_for / each_while, through AZ_POLL()); a fixed-width loop is fixed_for(i, n, MAX) with a compile-time MAX and
    i assigned nowhere in it. No bare loop keyword, macro, include or goto adds another loop, and the PostgreSQL
    helpers that loop over data on their own are not called."""
    code, notes = c_lines(text)
    raw = text.split('\n')
    fails, consts, forms, directives = [], set(), {}, set()
    body, k = list(code), 0
    while k < len(code):   # preprocessor directives, continuation lines included, taken out of the code scanned below
        if not code[k].lstrip().startswith('#'):
            k += 1
            continue
        first, lines = k + 1, [code[k]]
        while code[k].rstrip().endswith('\\') and k + 1 < len(code):
            k += 1
            lines.append(code[k])
        for j in range(first - 1, k + 1):
            body[j] = ''
            directives.add(j + 1)
        k += 1
        d = ' '.join(' '.join(lines).replace('\\', ' ').split())
        m = re.match(r'#\s*(define|undef|include)\s*(\S+)', d)
        if not m:
            continue
        kind, name = m.group(1), m.group(2).split('(')[0]
        if kind == 'include':
            name = re.match(r'\s*#\s*include\s*[<"]?([^>"\s]*)', raw[first - 1]).group(1)
            if local(name):
                fails.append(f'{path}:{first}: includes {name}; the kernel is one file')
        elif kind == 'undef':
            if name in KERNEL_FORMS or KERNEL_LOOP_WORD.fullmatch(name):
                fails.append(f'{path}:{first}: #undef {name}')
        elif name in KERNEL_FORMS:
            forms.setdefault(name, []).append(first)
            if d != KERNEL_FORMS[name]:
                fails.append(f'{path}:{first}: {name} differs from its pinned definition in tools/gates/gates.py')
        else:
            if KERNEL_LOOP_WORD.search(d.split(name, 1)[1]) or KERNEL_LOOP_WORD.fullmatch(name) or '##' in d:
                fails.append(f'{path}:{first}: macro {name} hides a loop or pastes tokens; only the pinned forms may')
            c = re.fullmatch(r'#\s*define (\w+) (\d+)', d)
            if c:
                consts.add(c.group(1))
    for name in KERNEL_FORMS:
        if len(forms.get(name, [])) != 1:
            fails.append(f'{path}: {name} must be defined once, as pinned')
    joined = '\n'.join(body)
    for m in re.finditer(r'\benum\b[^{;]*\{([^}]*)\}', joined):
        consts.update(re.findall(r'(?:^|,)\s*(\w+)', m.group(1)))
    labels = {m.group(1): m.start() for m in re.finditer(r'(?m)^\s*(\w+)\s*:(?!:)', joined) if m.group(1) != 'default'}
    for m in KERNEL_LOOP_WORD.finditer(joined):
        word, line = m.group(1), joined.count('\n', 0, m.start()) + 1
        if word == 'goto':
            target = re.match(r'\s*(\w+)', joined[m.end():]).group(1)
            if labels.get(target, len(joined)) < m.start():
                fails.append(f'{path}:{line}: goto {target} jumps back')
            continue
        fails.append(f'{path}:{line}: bare {word}; a data-sized loop uses each / each_for / each_while, a fixed-width '
                     f'one fixed_for(i, n, MAX)')
    for m in re.finditer(r'\bfixed_for\s*\(', joined):
        try:
            why = _fixed_use(joined, m.start(), consts)
        except ValueError:
            why = 'it does not parse'
        if why:
            fails.append(f'{path}:{joined.count(chr(10), 0, m.start()) + 1}: fixed_for: {why}')
    for m in KERNEL_UNPOLLED.finditer(joined):
        if not (m.group(1) in KERNEL_SORTS and _polled_right_before(joined, m.start(), r'AZ_POLL|CHECK_FOR_INTERRUPTS', directives)):
            fails.append(f'{path}:{joined.count(chr(10), 0, m.start()) + 1}: {m.group(1)} loops over data without a check')
    calls = [m.start() for m in re.finditer(r'\bsystable_getnext\s*\(', joined)]
    if len(calls) != 1 or not _polled_right_before(joined, calls[0], 'CHECK_FOR_INTERRUPTS', directives):
        fails.append(f'{path}: systable_getnext must be called once, in the one row step, directly after an '
                     'unconditional CHECK_FOR_INTERRUPTS(); statement in the same block')
    return fails


def _polled_right_before(text, at, polls, directives=frozenset()):
    """Whether the statement holding text[at] directly follows an unconditional poll statement in the same block and
    compilation branch: no label or condition opens the operation's statement, the poll is not the body of a condition,
    and no preprocessor directive line lies between them."""
    start = max(text.rfind(c, 0, at) for c in ';{}')
    if start < 0 or text[start] != ';' or re.search(r'\w\s*:(?!:)|\b(?:if|else|case|default)\b', text[start + 1:at]):
        return False
    poll = re.search(rf'\b(?:{polls})\s*\(\s*\)\s*;$', text[:start + 1])
    if not poll or text[max(text.rfind(c, 0, poll.start()) for c in ';{}') + 1:poll.start()].strip():
        return False
    first, last = text.count('\n', 0, poll.start()) + 1, text.count('\n', 0, at) + 1
    return not any(first < line < last for line in directives)


def gate_kernel_loops(ctx):
    text = g.head_text(KERNEL)
    if text is None:
        return []
    return kernel_loop_faults(text, local=lambda name: g.head_text(f'{NATIVE}/{name}') is not None)


SQL_PLAN_BASELINE = 'internal/adapter/postgres/sql-plan-baseline.tsv'


def gate_sql_plan_baseline(ctx):
    before = g.base_text(ctx.mb, SQL_PLAN_BASELINE) or ''
    after = g.head_text(SQL_PLAN_BASELINE) or ''
    startup = '\tstartup-only'
    before_rows = set(filter(None, before.splitlines()))
    after_rows = set(filter(None, after.splitlines()))
    allowed = before_rows | {line + startup for line in before_rows if not line.endswith(startup)}
    return [f'{SQL_PLAN_BASELINE}: added or widened exception {line}'
            for line in sorted(after_rows - allowed)]


# Only the files listed here reach the authorization evaluator; everything else asks the guard (AGENTS.md rule 5).
AUTHZ_SINGLE_PATH = 'tools/gates/authz-single-path.tsv'
# SQL is read by the gates' one PostgreSQL lexer (sqlstmt.lex), so a call counts in every spelling PostgreSQL resolves
# to the entry point: any letter case, schema-qualified, quoted, U&-escaped, built in an E string, with comments before
# its '('. SQL files (a .sql file, its .sql.in and .sql.tmpl templates) are read as SQL, and so is every Go string
# constant (sqlc output and the scope package hold their SQL there): a literal, or literals joined by +, decoded as Go
# decodes them. SQL the lexer cannot read that may hold a call is refused where it stands. The Go entry point counts in
# Go code only.
EVALUATORS = ('authz_evaluate', 'authz_evaluate_bound', 'authz_subtree_batch', 'authz_holders',
              'authz_file_access', 'matrix_media_access', 'authz_native_check')
EVALUATOR_NAME = re.compile('|'.join(EVALUATORS), re.I)
# A U& literal holding an escape or followed by UESCAPE (blanks and comments may come between), or an E string holding
# an escape, may spell any text.
SQL_ENCODED = re.compile(r'''(?<![\w$])(?:u&(['"])(?:\1\1|(?!\1)[^\\])*\\|e'(?:''|[^'\\])*\\)|\buescape\b''', re.I)
SQL_FILE = re.compile(r'\.sql(?:\.[^./]+)?$')
SOURCE_SUFFIXES = ('.bash', '.c', '.cc', '.cjs', '.cpp', '.cxx', '.fish', '.go', '.h', '.hpp', '.js', '.jsx',
                   '.ksh', '.lua', '.mjs', '.php', '.pl', '.ps1', '.py', '.rb', '.rs', '.sh', '.ts', '.tsx', '.zsh')
# The gate parses no other language (a C file, a shell script, a Python source). There a call is matched on its
# spelling, comments and prose included: a name in any letter case, then blanks, SQL comments, quotes or backslashes
# (the host language's quoting), then '('; or a U& literal holding an escape or followed by UESCAPE (the same
# separators may come between), as it may spell any name.
EVALUATOR_TEXT = re.compile(r'(?P<name>\b(?:' + '|'.join(EVALUATORS) + r''')\b)'''
                            r'''|(?<![\w$])u&\\*(?P<quote>['"])(?:(?P=quote)(?P=quote)|(?!(?P=quote))[^\\])*'''
                            r'''(?:(?P<escape>\\)|(?P=quote))''', re.I | re.S)
AFTER_NAME, AFTER_U_LITERAL = re.compile(r'\('), re.compile(r'uescape\b', re.I)
TEXT_SEPARATOR = re.compile(r'''(?:\s|\\|["'`]|--[^\n]*\n)*''')
EVALUATOR_GO = re.compile(r'\.\s*Decide\b')   # a selector, called or taken as a method value
GO_TOKEN = re.compile(r'//[^\n]*|/\*.*?(?:\*/|\Z)|`[^`]*`?|"(?:\\.|[^"\\\n])*"?|\'(?:\\.|[^\'\\\n])*\'?', re.S)
GO_ESCAPE = re.compile(r'\\(?:x[0-9A-Fa-f]{2}|u[0-9A-Fa-f]{4}|U[0-9A-Fa-f]{8}|[0-7]{3}|.)', re.S)
GO_JOIN = re.compile(r'[\s()]*\+[\s()]*')


def sql_calls(text, line=1):
    """[(line, why)] of the evaluator calls in text read as SQL, why '' for a call and the lexer's error for text it
    cannot read that names an entry point or holds an encoded literal. The values of dollar quotes (function bodies),
    strings and quoted identifiers (dynamic SQL, or SQL in another language's string) are read as SQL too, each on its
    own: one the lexer cannot read is refused on its line and the others are still read."""
    if not (SQL_ENCODED.search(text) or sqlstmt.STRING_CONTINUATION.search(text)
            or (EVALUATOR_NAME.search(text) and '(' in text)):
        return []   # no call without a name and a '(', or literals that can spell them
    try:
        toks = sqlstmt.lex(text, line)
    except sqlstmt.SQLLexError as e:
        return [(e.line, str(e))]
    found = []
    for tok, nxt in zip(toks, toks[1:] + [None]):
        if tok.t == 'id' and tok.v in EVALUATORS and nxt is not None and nxt.t == 'op' and nxt.v == '(':
            found.append((tok.line, ''))
        if tok.t in ('str', 'dstr') or (tok.t == 'id' and tok.quoted):
            last = tok.line + text.count('\n', tok.pos, tok.end)   # an escaped newline adds no source line
            found += [(min(n, last), why) for n, why in sql_calls(tok.v, tok.body_line or tok.line)]
    return found


def go_string(lit):
    """The value of a Go string literal."""
    if lit[0] == '`':
        return lit[1:-1].replace('\r', '')

    def escape(m):
        e = m.group()[1:]
        if e[0] in 'xuU' and len(e) > 1:
            return chr(min(int(e[1:], 16), 0x10FFFF))
        if e[0] in '01234567':
            return chr(int(e, 8))
        return {'a': '\a', 'b': '\b', 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t', 'v': '\v'}.get(e, e)
    return GO_ESCAPE.sub(escape, lit[1:-1])


def go_calls(text):
    """[(line, why)] of the evaluator calls in Go source: .Decide in code, and the SQL entry points in its string
    constants (see sql_calls)."""
    code, strings, last = [], [], 0
    for m in GO_TOKEN.finditer(text):
        code += [text[last:m.start()], re.sub(r'[^\n]', ' ', m.group())]
        last = m.end()
        if m.group()[0] in '"`':
            strings.append(m)
    code = ''.join(code + [text[last:]])
    found = [(text.count('\n', 0, m.start()) + 1, '') for m in EVALUATOR_GO.finditer(code)]
    runs = []   # literals joined by +, each [first literal, value, a lone raw literal, end of the last literal]
    for m in strings:
        if runs and GO_JOIN.fullmatch(code, runs[-1][3], m.start()):
            runs[-1][1] += go_string(m.group())
            runs[-1][2], runs[-1][3] = False, m.end()
        else:
            runs.append([m, go_string(m.group()), m.group()[0] == '`', m.end()])
    for first, value, raw, _ in runs:
        hits = sql_calls(value, 0)
        if hits:
            line = text.count('\n', 0, first.start()) + 1
            # a lone raw literal keeps its source lines; any other run is reported on its first line
            found += [(line + n if raw else line, why) for n, why in hits]
    return found


def snapshot_texts(ref):
    """{path: text} of the tracked text files of ref, the index (GATE_SNAPSHOT=index) or the working tree, test files
    and Markdown aside."""
    entries = g.git('ls-tree', '-r', '-z', ref) if ref else g.git('ls-files', '-z', '--stage')
    paths = {}
    for entry in filter(None, entries.split('\0')):
        metadata, path = entry.split('\t', 1)
        if not path.endswith(('_test.go', '.md')) and not re.fullmatch(r'(?:.*/)?test_[^/]*\.py', path):
            paths[path] = metadata.split()[0]
    blobs = {}
    links = set()
    if ref or g.INDEX:
        links = {p for p, mode in paths.items() if mode == '120000'}
        spec = ''.join(f'{ref or ""}:{p}\n' for p in paths if '\n' not in p)
        out = subprocess.run(['git', '-C', str(g.ROOT), 'cat-file', '--batch'], input=spec.encode(),
                             capture_output=True, env=g.GIT_ENV, check=True).stdout
        i = 0
        for p in (p for p in paths if '\n' not in p):
            head_end = out.index(b'\n', i)
            head = out[i:head_end].split()
            if head[-1] == b'missing':
                i = head_end + 1
                continue
            size = int(head[2])
            blobs[p] = out[head_end + 1:head_end + 1 + size] if head[1] == b'blob' else b''
            i = head_end + 1 + size + 1
        for p in (p for p in paths if '\n' in p):
            blobs[p] = g.git('show', f'{ref or ""}:{p}', text=False)
    else:
        for p in paths:
            f = g.ROOT / p
            if f.is_symlink():
                links.add(p)
                blobs[p] = bytes(f.readlink())
            elif f.is_file():
                blobs[p] = f.read_bytes()
    for p in sorted(links):
        # This repository's skills directory is already scanned at its real paths.
        if p == '.claude/skills' and blobs.pop(p) == b'../.agents/skills':
            continue
        raise g.GateError(f'{p}: cannot inspect a tracked symlink; use a regular source file')
    for path, data in blobs.items():
        if b'\0' in data:
            name = path.lower()
            if name.endswith(SOURCE_SUFFIXES) or SQL_FILE.search(name) or data.startswith(b'#!'):
                raise g.GateError(f'{path}: source file contains a NUL byte')
    return {p: b.decode('utf-8', 'surrogateescape') for p, b in blobs.items() if b'\0' not in b[:8000]}


def evaluator_calls(ref=None):
    """[(path, line, how)] of the tracked files of the snapshot, or of ref, test files and Markdown aside: every
    evaluator call, reported on the line where it starts, and all SQL the lexer cannot read that may hold one; in a
    file the gate does not parse, a call spelling or an encoded identifier."""
    calls = []
    for path, text in sorted(snapshot_texts(ref).items()):
        if path.endswith('.go'):
            found = go_calls(text)
        elif SQL_FILE.search(path):
            found = sql_calls(text)
        else:
            found = []
            for candidate in EVALUATOR_TEXT.finditer(text):
                if not candidate.group('escape'):   # a name needs a '(' after it, a plain U& literal a UESCAPE
                    at = TEXT_SEPARATOR.match(text, candidate.end()).end()
                    while text.startswith('/*', at):
                        end = sqlstmt.block_comment_end(text, at)
                        if end is None:
                            break
                        at = TEXT_SEPARATOR.match(text, end).end()
                    follows = AFTER_NAME if candidate.group('name') else AFTER_U_LITERAL
                    if not (text.startswith('/*', at) or follows.match(text, at)):
                        continue
                found.append((1 + text.count('\n', 0, candidate.start()), None))
        lines = {}
        for line, why in sorted(found, key=lambda f: (f[0], bool(f[1]))):
            lines.setdefault(line, why)   # a call and unreadable SQL on one line count once, as the call
        calls += [(path, line, 'calls the authorization evaluator directly' if why == '' else
                   'calls the authorization evaluator in a file the gate does not parse' if why is None else
                   f'calls the authorization evaluator in SQL the lexer cannot read ({why})')
                  for line, why in sorted(lines.items())]
    return calls


def authz_single_path_entries(text):
    listed = set()
    for row in g.read_tsv(text, AUTHZ_SINGLE_PATH, ('path', 'reason')):
        path = row['path'] or ''
        if not path.strip() or path.endswith('/'):
            raise g.GateError(f'{AUTHZ_SINGLE_PATH}: entry {path!r} must name one file')
        if not (row['reason'] or '').strip():
            raise g.GateError(f'{AUTHZ_SINGLE_PATH}: entry {path!r} without a reason')
        listed.add(path)
    return listed


def gate_authz_single_path(ctx):
    """Only the listed files call the evaluator, and the list may only shrink against the merge base."""
    text = g.head_text(AUTHZ_SINGLE_PATH)
    if text is None:
        raise g.GateError(f'{AUTHZ_SINGLE_PATH}: missing')
    listed = authz_single_path_entries(text)
    calls = evaluator_calls()
    callers = {path for path, _, _ in calls}
    fails = [f'{path}:{line}: {how}; only the files in {AUTHZ_SINGLE_PATH} may, everything else asks the guard '
             '(AGENTS.md rule 5)'
             for path, line, how in calls if path not in listed]
    fails += [f'{AUTHZ_SINGLE_PATH}: {entry} no longer calls the evaluator; remove it from the list'
              for entry in sorted(listed - callers)]
    before = g.base_text(ctx.mb, AUTHZ_SINGLE_PATH)
    if before is not None:
        base = authz_single_path_entries(before)
        return fails + [f'{AUTHZ_SINGLE_PATH}: added entry {entry}' for entry in sorted(listed - base)]
    # The list's first appearance may cover only the callers the merge base already has.
    ctx.notes.append(f'BOOTSTRAP {AUTHZ_SINGLE_PATH}: absent at the merge base, checked against its callers')
    base_callers = {path for path, _, _ in evaluator_calls(ctx.mb)}
    return fails + [f'{AUTHZ_SINGLE_PATH}: {entry} was not a caller at the merge base'
                    for entry in sorted(listed - base_callers)]


GATES = {'sql-objects': gate_sql_objects, 'kernel-loops': gate_kernel_loops,
         'sql-plan-baseline': gate_sql_plan_baseline, 'authz-single-path': gate_authz_single_path}


def gate_names(argv):
    names = argv or ['all']
    if names == ['all']:
        return list(GATES)
    unknown = [n for n in names if n not in GATES]
    if unknown:
        print(f'unknown gate(s) {unknown}; choose from {list(GATES)}')
        return []
    return names


def main(argv):
    try:
        branch = g.branch()
        names = gate_names(argv)
        return run_gates(Context(branch=branch), names) if names else 2
    except g.GateError as e:
        print(f'FAIL gates: {e}')
        return 1


def run_gates(ctx, names):
    print(f'gates: branch={ctx.branch} merge-base={ctx.mb[:12]} changed-paths={len(ctx.paths)}')
    failed = False
    for name in names:
        try:
            fails = GATES[name](ctx)
        except g.GateError as e:
            fails = [str(e)]
        except Exception as e:  # noqa: BLE001 — a gate that cannot decide fails, it never crashes open
            fails = [f'internal error {type(e).__name__}: {e}; the gate cannot clear the change']
        for f in fails:
            print(f'FAIL {name}: {f}')
        if not fails:
            print(f'PASS {name}')
        failed |= bool(fails)
    for n in dict.fromkeys(ctx.notes):
        print(f'  note: {n}')
    return 1 if failed else 0


if __name__ == '__main__':
    sys.exit(main(sys.argv[1:]))
