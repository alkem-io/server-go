"""Shared plumbing of the gates: the change under review and its base.

The change under review is the working tree against merge-base(HEAD, base): exactly the PR diff in CI, and the
uncommitted state too when run locally.
"""
import csv
import hashlib
import io
import os
import re
import subprocess
import sys
from dataclasses import dataclass, field
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
SCHEMA = 'db/schema.sql'
# GATE_SNAPSHOT=index (the commit hook): judge the staged snapshot, not the working tree; untracked files ignored.
INDEX = os.environ.get('GATE_SNAPSHOT', 'worktree') == 'index'


class GateError(ValueError):
    """A gate input is missing or malformed: the gate cannot decide, so it fails."""


# Pathspecs are literal: a changed path holding '*', '?' or '[' must name itself, never a glob.
GIT_ENV = {**os.environ, 'GIT_LITERAL_PATHSPECS': '1'}


def git(*args, text=True, check=True):
    # bytes, decoded here: text mode would translate a CR inside a NUL-framed path name into LF
    r = subprocess.run(['git', '-C', str(ROOT), *args], capture_output=True, env=GIT_ENV)
    if check and r.returncode != 0:
        raise GateError(f"git {' '.join(args)}: {r.stderr.decode('utf-8', 'surrogateescape').strip()}")
    return r.stdout.decode('utf-8', 'surrogateescape') if text else r.stdout


def base_ref():
    for ref in (os.environ.get('GATE_BASE'), os.environ.get('PENDING_BASE'), 'origin/develop', 'develop'):
        if ref and git('rev-parse', '--verify', '-q', ref + '^{commit}', check=False).strip():
            return ref
    raise GateError('no base ref (origin/develop or develop); set GATE_BASE')


def merge_base(ref=None):
    return git('merge-base', 'HEAD', ref or base_ref()).strip()


def candidate_snapshot(expected=None):
    identity = ''
    if git('--no-optional-locks', 'diff', '--cached', '--name-only', '-z'):
        if git('--no-optional-locks', '-c', 'core.untrackedCache=false', '-c', 'core.fsmonitor=false',
               'ls-files', '--others', '--exclude-standard', '-z'):
            raise GateError('candidate snapshot: nonignored untracked inputs')
        entries = git('--no-optional-locks', 'ls-files', '--stage', '-z', text=False)
        for entry in entries.split(b'\0')[:-1]:
            metadata, name = entry.split(b'\t', 1)
            mode, oid, stage = metadata.split()
            path = ROOT / os.fsdecode(name)
            if (stage != b'0' or mode not in (b'100644', b'100755', b'120000') or
                    path.is_symlink() != (mode == b'120000') or
                    (mode != b'120000' and (not path.is_file() or
                     bool(path.stat().st_mode & 0o100) != (mode == b'100755')))):
                raise GateError(f'candidate snapshot: unsupported or mismatched stage/mode at {name!r}')
            content = os.fsencode(os.readlink(path)) if mode == b'120000' else path.read_bytes()
            if content != git('--no-optional-locks', 'cat-file', 'blob', oid.decode('ascii'), text=False):
                raise GateError(f'candidate snapshot: raw working bytes differ at {name!r}')
        identity = hashlib.sha256(
            b'candidate-stage0-v1\0' + merge_base().encode('ascii') + b'\0' + entries).hexdigest()
        print(f'candidate snapshot {identity} HEAD {git("--no-optional-locks", "rev-parse", "HEAD").strip()}', file=sys.stderr)
    if expected is not None and identity != expected:
        raise GateError(f'candidate snapshot changed: {expected} -> {identity}')
    return identity


def branch():
    for value in (os.environ.get('GATE_BRANCH'), os.environ.get('GITHUB_HEAD_REF')):
        if value and value.strip():
            return value.strip()
    current = git('branch', '--show-current').strip()
    if current:
        return current
    ref_name = os.environ.get('GITHUB_REF_NAME', '').strip()
    if ref_name:
        return ref_name
    raise GateError('cannot determine the branch (detached HEAD); set GATE_BRANCH')


def head_text(path):
    if INDEX:
        r = subprocess.run(['git', '-C', str(ROOT), 'show', f':{path}'], capture_output=True, text=True)
        return r.stdout if r.returncode == 0 else None
    p = ROOT / path
    return p.read_text() if p.exists() else None


def base_text(mb, path):
    r = subprocess.run(['git', '-C', str(ROOT), 'show', f'{mb}:{path}'], capture_output=True, text=True)
    return r.stdout if r.returncode == 0 else None


def read_tsv(text, path, required):
    rows = list(csv.DictReader(io.StringIO(text), delimiter='\t'))
    header = next(csv.reader(io.StringIO(text), delimiter='\t'), [])
    missing = [c for c in required if c not in header]
    if missing:
        raise GateError(f'{path}: missing columns {missing}')
    return rows


# --------------------------------------------------------------------------------------------- the change

@dataclass
class Hunk:
    path: str
    old_start: int
    old_len: int
    new_start: int
    new_len: int
    removed: list = field(default_factory=list)
    added: list = field(default_factory=list)
    binary: bool = False

    @property
    def id(self):
        body = '\n'.join(['-' + x for x in self.removed] + ['+' + x for x in self.added])
        return 'h:' + hashlib.sha256(f'{self.path}\0{body}'.encode()).hexdigest()[:12]

    def changed(self):
        return self.removed + self.added

    def __str__(self):
        first = next((x for x in self.added + self.removed if x.strip()), '')
        path = self.path if self.path.isprintable() else repr(self.path)
        return f'{path}:{self.new_start} {self.id} {first.strip()[:90]}'


def untracked():
    if INDEX:
        return []
    return [p for p in git('ls-files', '--others', '--exclude-standard', '-z').split('\0') if p]


def cached():
    return ['--cached'] if INDEX else []


def changed_paths(mb):
    out = git('diff', *cached(), '--no-renames', '--name-only', '-z', mb).split('\0')
    return sorted({p for p in out if p} | set(untracked()))


HUNK_HEAD = re.compile(r'^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@')


def hunks(mb, paths=None):
    """Zero-context hunks of the working tree against mb (untracked files count as wholly added). Each tracked path
    is diffed on its own, so hunks carry the NUL-framed path: Git C-quotes a non-ASCII or control-character name in
    patch headers, which must never decide what a hunk belongs to."""
    changed = [p for p in git('diff', *cached(), '--no-renames', '--name-only', '-z', mb).split('\0') if p]
    wanted = None if paths is None else set(paths)
    result = []
    for p in changed:
        if wanted is None or p in wanted:
            result += parse_diff(git('diff', *cached(), '--no-renames', '--no-color', '--no-ext-diff', '-U0', mb,
                                     '--', p), p)
    for p in untracked():
        if wanted is not None and p not in wanted:
            continue
        try:
            lines = (ROOT / p).read_text().split('\n')
        except (UnicodeDecodeError, IsADirectoryError):
            result.append(Hunk(p, 0, 0, 0, 0, binary=True)); continue
        if lines and lines[-1] == '':
            lines.pop()
        result.append(Hunk(p, 0, 0, 1, len(lines), added=lines))
    return result


def parse_diff(out, path):
    """Hunks of the `git diff -U0` output of the one file `path` (its headers are not parsed)."""
    result, cur = [], None
    for line in out.split('\n'):
        if line.startswith('diff --git '):
            cur = None
        elif line.startswith('Binary files ') and cur is None:
            result.append(Hunk(path, 0, 0, 0, 0, binary=True))
        elif line.startswith('@@'):
            m = HUNK_HEAD.match(line)
            cur = Hunk(path, int(m.group(1)), int(m.group(2) or 1), int(m.group(3)), int(m.group(4) or 1))
            result.append(cur)
        elif cur is not None and line.startswith('-'):
            cur.removed.append(line[1:])
        elif cur is not None and line.startswith('+'):
            cur.added.append(line[1:])
    return result


def glob_match(pattern, path):
    rx = ''
    i = 0
    while i < len(pattern):
        if pattern.startswith('**', i):
            rx += '.*'; i += 2
        elif pattern[i] == '*':
            rx += '[^/]*'; i += 1
        elif pattern[i] == '?':
            rx += '[^/]'; i += 1
        else:
            rx += re.escape(pattern[i]); i += 1
    # DOTALL: a path may hold a newline (NUL-framed decoding keeps it); '.' must match it like any other character
    return re.fullmatch(rx, path, re.S) is not None or re.fullmatch(rx + '/.*', path, re.S) is not None
