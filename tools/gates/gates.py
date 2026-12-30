#!/usr/bin/env python3
"""Source gates: migration history, SQL object growth, kernel loops, query-plan exceptions, direct evaluator calls.

usage: gates.py [all|released-migrations|sql-objects|kernel-loops|sql-plan-baseline|authz-single-path] ...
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
# The SQL entry points count in any file type, Go strings included (sqlc output and the scope package hold their SQL
# there); the Go entry point counts in Go code only.
EVALUATOR_SQL = re.compile(r'\b(?:authz_evaluate|authz_evaluate_bound|authz_subtree_batch|authz_holders'
                           r'|authz_file_access|matrix_media_access|authz_native_check)\s*\(', re.I)
EVALUATOR_GO = re.compile(r'\.Decide\s*\(')
SQL_COMMENT = re.compile(r'--[^\n]*|/\*.*?(?:\*/|\Z)', re.S)
GO_LITERAL = re.compile(r'//[^\n]*|/\*.*?(?:\*/|\Z)|`[^`]*`?|"(?:\\.|[^"\\\n])*"?|\'(?:\\.|[^\'\\\n])*\'?', re.S)


def go_blanked(text):
    """Two copies of Go source with every character but a newline blanked: (comments, comments and literals)."""
    comments, literals = [], []
    last = 0
    for m in GO_LITERAL.finditer(text):
        blank = re.sub(r'[^\n]', ' ', m.group())
        comments += [text[last:m.start()], blank if m.group()[0] == '/' else m.group()]
        literals += [text[last:m.start()], blank]
        last = m.end()
    return ''.join(comments + [text[last:]]), ''.join(literals + [text[last:]])


def schema_definitions_blanked(text, schema):
    """A numbered migration changes an evaluator function by repeating db/schema.sql's definition: its CREATE FUNCTION,
    GRANT and REVOKE statements that db/schema.sql holds verbatim, and its DROP FUNCTION statements, call nothing."""
    defined = {s.text for s in sqlstmt.split(schema) if s.kind in ('create_function', 'grant')}
    for s in sqlstmt.split(text):
        if (s.kind in ('create_function', 'grant') and s.text in defined) or sqlstmt.is_id(s.toks[0], 'drop') \
                and len(s.toks) > 1 and sqlstmt.is_id(s.toks[1], 'function'):
            a, b = s.toks[0].pos, s.toks[-1].end
            text = text[:a] + re.sub(r'[^\n]', ' ', text[a:b]) + text[b:]
    return text


def evaluator_calls():
    """Find evaluator calls in the tracked snapshot, apart from tests and Markdown."""
    where = ['--cached'] if g.INDEX else []
    r = subprocess.run(['git', '-C', str(g.ROOT), 'grep', '-l', '-z', '-I', '-i', '-F', '-e', 'authz_',
                        '-e', 'matrix_media_access', '-e', '.Decide', *where], capture_output=True, env=g.GIT_ENV)
    if r.returncode not in (0, 1):
        raise g.GateError(f"git grep: {r.stderr.decode('utf-8', 'surrogateescape').strip()}")
    calls = []
    for path in filter(None, r.stdout.decode('utf-8', 'surrogateescape').split('\0')):
        name = path.rsplit('/', 1)[-1]
        if name.endswith(('_test.go', '.md')) or (name.startswith('test_') and name.endswith('.py')):
            continue
        text = g.head_text(path)
        sql_text, code = go_blanked(text) if name.endswith(('.go', '.c', '.h')) else (text, text)
        if MIGRATION_FILE.fullmatch(path):
            sql_text = schema_definitions_blanked(sql_text, g.head_text(g.SCHEMA) or '')
        sql_text = SQL_COMMENT.sub(lambda comment: re.sub(r'[^\n]', ' ', comment.group()), sql_text)
        found = list(EVALUATOR_SQL.finditer(sql_text))
        if name.endswith('.go'):
            found.extend(EVALUATOR_GO.finditer(code))
        calls += sorted((path, text.count('\n', 0, m.start()) + 1) for m in found)
    return calls


def authz_single_path_entries(text):
    listed = []
    for row in g.read_tsv(text, AUTHZ_SINGLE_PATH, ('path', 'reason')):
        if not (row['path'] or '').strip() or not (row['reason'] or '').strip():
            raise g.GateError(f'{AUTHZ_SINGLE_PATH}: entry {row["path"]!r} without a reason')
        listed.append(row['path'])
    return listed


def covers(entry, path):
    return path == entry or (entry.endswith('/') and path.startswith(entry))


def gate_authz_single_path(ctx):
    """Only the listed paths call the evaluator, and the list can shrink or narrow."""
    text = g.head_text(AUTHZ_SINGLE_PATH)
    if text is None:
        raise g.GateError(f'{AUTHZ_SINGLE_PATH}: missing')
    listed = authz_single_path_entries(text)
    calls = evaluator_calls()
    fails = [f'{path}:{line}: calls the authorization evaluator directly; only the files in {AUTHZ_SINGLE_PATH} '
             'may, everything else asks the guard (AGENTS.md rule 5)'
             for path, line in calls if not any(covers(entry, path) for entry in listed)]
    fails += [f'{AUTHZ_SINGLE_PATH}: {entry} no longer calls the evaluator; remove it from the list'
              for entry in listed if not any(covers(entry, path) for path, _ in calls)]
    before = g.base_text(ctx.mb, AUTHZ_SINGLE_PATH)
    if before is not None:
        base = authz_single_path_entries(before)
        fails += [f'{AUTHZ_SINGLE_PATH}: added or widened entry {entry}'
                  for entry in listed if not any(covers(old, entry) for old in base)]
    return fails

MIGRATION_FILE = re.compile(r'migrations/([0-9]+)_[^/]*\.(?:up|down)\.sql')
NEW_UP_MIGRATION = re.compile(r'migrations/([0-9]{4})_[^/\r\n]+\.up\.sql')


def migration_versions(ref):
    files = g.git('ls-tree', '-r', '-z', '--name-only', ref, '--', 'migrations').split('\0')
    return {int(match[1]) for path in files if (match := MIGRATION_FILE.fullmatch(path))}


def gate_released_migrations(ctx):
    """A stable release freezes its migration bytes and version numbers."""
    tags = g.git('tag', '--merged', ctx.mb, '--sort=-version:refname', '--list', 'v[0-9]*').splitlines()
    release = next((tag for tag in tags if re.fullmatch(r'v\d+\.\d+\.\d+', tag)), None)
    if release is None:
        raise g.GateError('no stable release tag in the base history; fetch the release tags')
    last = max(migration_versions(release))
    changes = g.git('diff', *g.cached(), '--name-only', '--no-renames', '-z', release, '--', 'migrations').split('\0')
    faults = [f'{path}: cannot change migration history through version {last} ({release})'
              for path in sorted(set(changes) | set(g.untracked()))
              if (match := MIGRATION_FILE.fullmatch(path)) and int(match[1]) <= last]
    return faults + new_migration_faults(ctx.mb)


def new_migration_faults(merge_base):
    # Identify the PR's additions from its fork point, but number them against the current target branch.
    entries = g.git('diff', *g.cached(), '--diff-filter=AD', '--no-renames', '--name-status', '-z',
                    merge_base, '--', 'migrations').split('\0')[:-1]
    changes = dict(zip(entries[1::2], entries[::2], strict=True))
    # Preserving the base's up migrations also prevents a rename from punching a hole in the chain.
    faults = [f'{path}: cannot remove an existing up migration'
              for path, status in changes.items()
              if status == 'D' and path.endswith('.up.sql') and MIGRATION_FILE.fullmatch(path)]
    added = {path for path, status in changes.items() if status == 'A'}
    paths = sorted(path for path in added | set(g.untracked())
                   if path.startswith('migrations/') and path.endswith('.sql'))
    if not paths:
        return faults
    base = g.base_ref()
    versions = migration_versions(base)
    last = max(versions, default=0)
    expected, seen = last + 1, set()
    for path in paths:
        name = Path(path).stem.removesuffix('.up')
        match = NEW_UP_MIGRATION.fullmatch(path)
        if not match:
            faults.append(f'{path}: new migration files must use NNNN_name.up.sql')
            continue
        version = int(match[1])
        if version <= last:
            branch = base.rsplit('/', 1)[-1]
            head = f'{branch} already has {version:04}' if version in versions else f'{branch} is already at {last:04}'
            faults.append(f'migration {name} collides: {head}; renumber to {last + 1:04}')
        elif version in seen:
            faults.append(f'migration {name} duplicates version {version:04}')
        else:
            if version != expected:
                faults.append(f'migration {name} leaves a gap: expected {expected:04}')
            expected = version + 1
            seen.add(version)
    return faults


GATES = {'released-migrations': gate_released_migrations,
         'sql-objects': gate_sql_objects, 'kernel-loops': gate_kernel_loops,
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
