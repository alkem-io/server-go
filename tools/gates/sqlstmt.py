"""The one SQL lexer of the gates, and the top-level statements of a DDL file with 1-based line spans.

The lexer follows PostgreSQL's lexical rules (standard_conforming_strings on): '…' and E'…'/U&'…'/B'…'/X'…'/N'…'
strings (E and U& values decoded), "…" and U&"…" identifiers, $tag$…$tag$ quotes, -- and nested /* */ comments, parameters, numbers and
operators. Unquoted identifiers fold to lower case; quoted ones keep their exact text. Anything it does not model
raises SQLLexError: a gate that cannot read a statement fails, it never absorbs it into a neighbour.
"""
import re
from dataclasses import dataclass, field


class SQLLexError(ValueError):
    def __init__(self, msg, line=None):
        super().__init__(msg)
        self.line = line   # where the lexer stopped, when it raised


class Tok:
    __slots__ = ('t', 'v', 'line', 'quoted', 'pos', 'end', 'body_line')

    def __init__(self, t, v, line, quoted=False):
        self.t, self.v, self.line, self.quoted = t, v, line, quoted
        self.pos = self.end = self.body_line = None

    def __repr__(self):
        return f'{self.t}:{self.v}@{self.line}'


IDENT_START = re.compile(r'[A-Za-z_\x80-\U0010ffff]')
IDENT_REST = re.compile(r'[A-Za-z0-9_$\x80-\U0010ffff]*')
NUMBER = re.compile(r'(?:\d+(?:\.\d*)?|\.\d+)(?:[eE][-+]?\d+)?|0[xX][0-9A-Fa-f_]+|0[oO][0-7_]+|0[bB][01_]+')
OPERATOR = re.compile(r'[-+*/<>=~!@#%^&|`?]+')
PUNCT = '(),;[]'
BLOCK_COMMENT_MARK = re.compile(r'/\*|\*/')
# A line comment consumes the rest of its line before the required newline.
STRING_CONTINUATION = re.compile(r"'[ \t\f\v]*(?:--[^\r\n]*)?[\r\n]"
                                 r"(?:[ \t\f\v\r\n]|--[^\r\n]*[\r\n])*'")


def block_comment_end(text, start):
    """Position after a possibly nested block comment, or None for an unterminated comment."""
    depth = 1
    for mark in BLOCK_COMMENT_MARK.finditer(text, start + 2):
        depth += 1 if mark.group() == '/*' else -1
        if depth == 0:
            return mark.end()
    return None


def unicode_escapes(body, line):
    """Decode the default-escape-character forms of U&'…' and U&"…": \\XXXX, \\+XXXXXX and \\\\."""
    out, i = [], 0
    while i < len(body):
        if body[i] != '\\':
            out.append(body[i]); i += 1; continue
        if body.startswith('\\\\', i):
            out.append('\\'); i += 2; continue
        m = re.match(r'\\(?:\+([0-9A-Fa-f]{6})|([0-9A-Fa-f]{4}))', body[i:])
        if not m:
            raise SQLLexError(f'line {line}: invalid Unicode escape in U& literal', line)
        code = int(m.group(1) or m.group(2), 16)
        if code > 0x10FFFF:
            raise SQLLexError(f'line {line}: invalid Unicode escape in U& literal', line)
        out.append(chr(code))
        i += m.end()
    return ''.join(out)


E_ESCAPE = re.compile(r"''|\\(?:([0-7]{1,3})|x([0-9A-Fa-f]{1,2})|u([0-9A-Fa-f]{4})|U([0-9A-Fa-f]{8})|(.))", re.S)


def e_escapes(body, line):
    """Decode one segment of E'…' to bytes. Continued segments can share a UTF-8 sequence."""
    out, last = bytearray(), 0
    escapes = iter(E_ESCAPE.finditer(body))
    for m in escapes:
        out += body[last:m.start()].encode('utf-8', 'surrogateescape')
        last = m.end()
        octal, hex_, u4, u8, other = m.groups()
        if octal or hex_:
            out.append(int(octal, 8) & 0xFF if octal else int(hex_, 16))
        elif u4 or u8:
            code = int(u4 or u8, 16)
            if 0xD800 <= code <= 0xDBFF:
                following = next(escapes, None)
                low = (following and following.start() == last and (following[3] or following[4]))
                if not low or not 0xDC00 <= int(low, 16) <= 0xDFFF:
                    raise SQLLexError(f'line {line}: invalid Unicode surrogate pair in E literal', line)
                code = 0x10000 + ((code - 0xD800) << 10) + int(low, 16) - 0xDC00
                last = following.end()
            if 0xDC00 <= code <= 0xDFFF or code > 0x10FFFF:
                raise SQLLexError(f'line {line}: invalid Unicode escape in E literal', line)
            out += chr(code).encode('utf-8')
        else:
            out += {'b': b'\b', 'f': b'\f', 'n': b'\n', 'r': b'\r', 't': b'\t'}.get(
                other, (other or "'").encode('utf-8', 'surrogateescape'))
    out += body[last:].encode('utf-8', 'surrogateescape')
    return out


def lex(text, line=1, psql=False):
    """Tokens of `text` (comments and whitespace dropped); `line` is the line number of text[0]. With psql=True a
    backslash outside quotes starts a psql meta-command, dropped to the end of its line (psql scripts)."""
    out, i, n = [], 0, len(text)
    u_end = None   # where the last U& literal or identifier ends

    def emit(tok, start, stop):
        tok.pos, tok.end = start, stop
        out.append(tok)

    def err(msg):
        raise SQLLexError(f'line {line}: {msg}: {text[i:i + 40]!r}', line)

    def quoted_string(j, backslash):
        """Index after the closing quote of a string whose opening quote is at j."""
        k = j + 1
        while k < n:
            c = text[k]
            if backslash and c == '\\':
                k += 2
                continue
            if c == "'":
                if k + 1 < n and text[k + 1] == "'":
                    k += 2
                    continue
                return k + 1
            k += 1
        err('unterminated string')

    while i < n:
        c = text[i]
        if c == '\n':
            line += 1; i += 1; continue
        if c in ' \t\r\f\v':
            i += 1; continue
        if text.startswith('--', i):
            j = text.find('\n', i)
            i = n if j < 0 else j
            continue
        if text.startswith('/*', i):
            j = block_comment_end(text, i)
            if j is None:
                err('unterminated block comment')
            line += text.count('\n', i, j); i = j
            continue
        if psql and c == '\\':
            j = text.find('\n', i)
            i = n if j < 0 else j
            continue
        start_line = line
        # prefixed strings and identifiers: E'…', U&'…', U&"…", B'…', X'…', N'…'
        m = re.match(r"([EeBbXxNn])'|[Uu]&(['\"])", text[i:i + 3])
        if m:
            if m.group(2) == '"':
                j = text.find('"', i + 3)
                while j >= 0 and j + 1 < n and text[j + 1] == '"':
                    j = text.find('"', j + 2)
                if j < 0:
                    err('unterminated identifier')
                emit(Tok('id', unicode_escapes(text[i + 3:j].replace('""', '"'), line), start_line, True),
                     i, j + 1)
                line += text.count('\n', i, j + 1); i = u_end = j + 1
                continue
            prefix = (m.group(1) or 'u').lower()
            q = i + (1 if m.group(1) else 2)
        else:
            prefix, q = '', i if c == "'" else None
        if q is not None:
            parts = []
            while True:
                j = quoted_string(q, backslash=(prefix == 'e'))
                body = text[q + 1:j - 1]
                parts.append(e_escapes(body, line) if prefix == 'e' else body.replace("''", "'"))
                continued = STRING_CONTINUATION.match(text, j - 1)
                if not continued:
                    break
                q = continued.end() - 1
            if prefix == 'e':
                try:
                    value = b''.join(parts).decode('utf-8')
                except UnicodeDecodeError:
                    raise SQLLexError(f'line {line}: invalid UTF-8 escape in E literal', line) from None
            else:
                value = ''.join(parts)
                value = unicode_escapes(value, line) if prefix == 'u' else value
            emit(Tok('str', value, start_line), i, j)
            line += text.count('\n', i, j); i = j
            if prefix == 'u':
                u_end = j
            continue
        if c == '"':
            j = text.find('"', i + 1)
            while j >= 0 and j + 1 < n and text[j + 1] == '"':
                j = text.find('"', j + 2)
            if j < 0 or j == i + 1:
                err('unterminated or empty quoted identifier')
            emit(Tok('id', text[i + 1:j].replace('""', '"'), start_line, True), i, j + 1)
            line += text.count('\n', i, j + 1); i = j + 1
            continue
        if c == '$':
            m = re.match(r'\$(\d+)', text[i:])
            if m:
                emit(Tok('param', m.group(0), start_line), i, i + m.end()); i += m.end(); continue
            m = re.match(r'\$([A-Za-z_\x80-\U0010ffff][A-Za-z0-9_\x80-\U0010ffff]*)?\$', text[i:])
            if not m:
                err('stray $')
            tag = m.group(0)
            j = text.find(tag, i + len(tag))
            if j < 0:
                err(f'unterminated dollar quote {tag}')
            tok = Tok('dstr', text[i + len(tag):j], start_line)
            tok.body_line = start_line + text.count('\n', i, i + len(tag))   # line of the body's first character
            emit(tok, i, j + len(tag))
            line += text.count('\n', i, j + len(tag)); i = j + len(tag)
            continue
        if IDENT_START.match(c):
            m = IDENT_REST.match(text, i + 1)
            word = text[i:m.end()].lower()
            if word == 'uescape' and out and out[-1].end == u_end:   # the next token, past blanks and comments
                err('UESCAPE is not modelled')
            emit(Tok('id', word, start_line), i, m.end()); i = m.end()
            continue
        m = NUMBER.match(text, i)
        if m and (c.isdigit() or (c == '.' and i + 1 < n and text[i + 1].isdigit())):
            emit(Tok('num', m.group(0), start_line), i, m.end()); i = m.end()
            continue
        if text.startswith('::', i) or text.startswith(':=', i):
            emit(Tok('op', text[i:i + 2], start_line), i, i + 2); i += 2; continue
        if c in PUNCT or c in '.:':
            emit(Tok('op', c, start_line), i, i + 1); i += 1; continue
        m = OPERATOR.match(text, i)
        if m:
            emit(Tok('op', m.group(0), start_line), i, m.end()); i = m.end()
            continue
        err('character not modelled by the lexer')
    return out


def is_id(tok, *values):
    return tok is not None and tok.t == 'id' and not tok.quoted and (not values or tok.v in values)


def name_at(toks, k):
    """(name, index after it) of a possibly schema-qualified, possibly quoted name starting at toks[k]."""
    if k >= len(toks) or toks[k].t != 'id':
        return '', k
    name, k = toks[k].v, k + 1
    while k + 1 < len(toks) and toks[k].t == 'op' and toks[k].v == '.' and toks[k + 1].t == 'id':
        name, k = toks[k + 1].v, k + 2
    return name, k


@dataclass
class Stmt:
    start: int            # line of the first token
    end: int              # line of the terminating ';' (or of the last token)
    text: str
    toks: list = field(default_factory=list, repr=False)
    kind: str = 'other'
    name: str = ''        # object defined or written (table, type, function, view, index, trigger)
    table: str = ''       # table the statement writes or attaches to ('' when none)
    columns: list = field(default_factory=list)   # create_table: [(column, type, nullable, line)]


def split(text):
    """Statements of `text`, split on top-level ';' tokens of the lexer."""
    toks = lex(text)
    for a, b in zip(toks, toks[1:]):
        if is_id(a, 'begin') and is_id(b, 'atomic'):
            raise SQLLexError(f'line {a.line}: BEGIN ATOMIC function bodies are not modelled')
    out, cur = [], []
    for t in toks:
        cur.append(t)
        if t.t == 'op' and t.v == ';':
            out.append(cur); cur = []
    if cur:
        out.append(cur)
    stmts = []
    for group in out:
        start, end = group[0].line, group[-1].line + text.count('\n', group[-1].pos, group[-1].end)
        s = Stmt(start, end, text[group[0].pos:group[-1].end], group)
        classify(s)
        stmts.append(s)
    return stmts


HEADS = (  # (kind, token words after CREATE/ALTER/…; the object name follows)
    ('create_table', ('create', 'table'), ('create', 'unlogged', 'table'), ('create', 'temporary', 'table'),
     ('create', 'temp', 'table')),
    ('create_type', ('create', 'type')),
    ('create_domain', ('create', 'domain')),
    ('create_function', ('create', 'function'), ('create', 'or', 'replace', 'function'), ('create', 'procedure'),
     ('create', 'or', 'replace', 'procedure')),
    ('create_view', ('create', 'view'), ('create', 'or', 'replace', 'view'), ('create', 'materialized', 'view')),
    ('alter_table', ('alter', 'table')),
    ('alter_type', ('alter', 'type')),
    ('alter_domain', ('alter', 'domain')),
    ('alter_function', ('alter', 'function'), ('alter', 'procedure')),
)


def words(toks, k, n):
    return tuple(t.v if is_id(t) else None for t in toks[k:k + n])


def classify(s):
    toks = s.toks
    w = [t.v if is_id(t) else None for t in toks[:6]]
    for kind, *patterns in HEADS:
        for p in patterns:
            if tuple(w[:len(p)]) == p:
                k = len(p)
                while is_id(toks[k] if k < len(toks) else None, 'if', 'not', 'exists', 'only'):
                    k += 1
                s.kind = kind
                s.name, _ = name_at(toks, k)
                if kind in ('create_table', 'alter_table'):
                    s.table = s.name
                if kind == 'create_table':
                    s.columns = table_columns(s)
                return s
    if w[:1] == ['create'] and ('index' in w[:4]):
        k = next(i for i, t in enumerate(toks) if is_id(t, 'index')) + 1
        if is_id(toks[k] if k < len(toks) else None, 'concurrently'):
            k += 1
        while k < len(toks) and is_id(toks[k], 'if', 'not', 'exists'):
            k += 1
        name = '' if is_id(toks[k], 'on') else name_at(toks, k)[0]
        on = next(i for i, t in enumerate(toks) if is_id(t, 'on'))
        k = on + 1 + (1 if is_id(toks[on + 1], 'only') else 0)
        s.kind, s.name, s.table = 'create_index', name, name_at(toks, k)[0]
        return s
    if w[:1] == ['create'] and 'trigger' in w[:4]:
        k = next(i for i, t in enumerate(toks) if is_id(t, 'trigger')) + 1
        on = next(i for i, t in enumerate(toks) if is_id(t, 'on'))
        s.kind, s.name, s.table = 'create_trigger', name_at(toks, k)[0], name_at(toks, on + 1)[0]
        return s
    if w[:2] == ['insert', 'into']:
        s.kind = 'insert'; s.name = s.table = name_at(toks, 2)[0]; return s
    if w[:1] == ['update']:
        s.kind = 'update'; s.name = s.table = name_at(toks, 2 if is_id(toks[1], 'only') else 1)[0]; return s
    if w[:2] == ['delete', 'from']:
        s.kind = 'delete'; s.name = s.table = name_at(toks, 3 if is_id(toks[2], 'only') else 2)[0]; return s
    if w[:2] == ['comment', 'on']:
        s.kind = 'comment'
        k = 3 if w[2] != 'trigger' else next(i for i, t in enumerate(toks) if is_id(t, 'on') and i > 2) + 1
        name, j = name_at(toks, k)
        if w[2] == 'column':
            parts = [t.v for t in toks[k:j] if t.t == 'id']
            s.table, s.name = (parts[-2] if len(parts) > 1 else ''), parts[-1]
        else:
            s.name = name
        return s
    if w[:1] in (['grant'], ['revoke']):
        s.kind = 'grant'
        on = next((i for i, t in enumerate(toks) if is_id(t, 'on')), None)
        if on is not None:
            k = on + 1
            while is_id(toks[k], 'table', 'function', 'procedure', 'routine', 'type', 'sequence', 'schema', 'domain'):
                k += 1
            s.name = name_at(toks, k)[0]
        return s
    return s


CONSTRAINT_WORDS = ('constraint', 'primary', 'unique', 'check', 'foreign', 'exclude', 'like')


def items(toks, open_index):
    """Top-level comma-separated token groups inside the parenthesis at toks[open_index]."""
    out, cur, depth = [], [], 0
    for t in toks[open_index + 1:]:
        if t.t == 'op' and t.v in '([':
            depth += 1
        elif t.t == 'op' and t.v in ')]':
            if depth == 0:
                out.append(cur); return out
            depth -= 1
        elif t.t == 'op' and t.v == ',' and depth == 0:
            out.append(cur); cur = []; continue
        cur.append(t)
    raise SQLLexError('unbalanced parentheses')


def table_columns(s):
    """[(column, line)] of a CREATE TABLE (the authz-input generator's column names)."""
    toks = s.toks
    k = next(i for i, t in enumerate(toks) if is_id(t, 'table')) + 1
    while k < len(toks) and is_id(toks[k], 'if', 'not', 'exists'):
        k += 1
    _, after = name_at(toks, k)
    if after < len(toks) and is_id(toks[after], 'partition'):
        return []                                   # PARTITION OF: the parent's columns, counted there
    if after >= len(toks) or toks[after].t != 'op' or toks[after].v != '(':
        raise SQLLexError(f'line {s.start}: CREATE TABLE {s.name} without a column list (AS/OF) is not modelled')
    open_ = after
    groups = items(toks, open_)
    if any(g and is_id(g[0], 'like') for g in groups):
        raise SQLLexError(f'line {s.start}: CREATE TABLE {s.name} (LIKE …) is not modelled')
    depth, close = 0, None
    for i in range(open_, len(toks)):
        if toks[i].t == 'op' and toks[i].v == '(':
            depth += 1
        elif toks[i].t == 'op' and toks[i].v == ')':
            depth -= 1
            if depth == 0:
                close = i; break
    if close is not None and any(is_id(t, 'inherits') for t in toks[close + 1:]):
        raise SQLLexError(f'line {s.start}: CREATE TABLE {s.name} INHERITS is not modelled')
    cols = []
    for g in groups:
        if not g or (is_id(g[0]) and g[0].v in CONSTRAINT_WORDS):
            continue
        if g[0].t != 'id':
            raise SQLLexError(f'line {g[0].line}: column definition not modelled')
        cols.append((g[0].v, g[0].line))
    return cols


def at_lines(stmts, lo, hi):
    """Statements whose span intersects [lo, hi] (1-based, inclusive); hi < lo means a pure insertion point."""
    if hi < lo:
        lo, hi = hi, hi
    return [s for s in stmts if s.start <= max(hi, lo) and s.end >= lo]
