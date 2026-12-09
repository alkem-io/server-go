#!/usr/bin/env python3
"""Reject evaluator calls with caller-supplied identities outside reviewed probes."""
import collections
import itertools
import json
from pathlib import Path
import re
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]
EVALUATORS = dict.fromkeys(('authz_grants', 'effective_access', 'has_privilege', 'has_privilege_set',
                           'has_privilege_as', 'matrix_media_access',
                           'account_can_create', 'admit_space_creation', 'file_bytes_lock_operands',
                           'file_read_set', 'file_access_set', 'file_bytes_lock_operands_set', 'file_admission_lock_operands_set',
                           'copy_lock_operands', 'template_copy_lock_operands', 'organization_contact_allowed',
                           'visible_file_refs'), 0)
EVALUATORS.update(export_blueprint=1, export_template_body=1, membership_invite_admission=1)
# Tokens preserve literals but never interpret their contents as executable SQL.
TOKEN = re.compile(r"--[^\n]*|/\*[\s\S]*?\*/|'(?:''|[^'])*'|\"(?:\"\"|[^\"])*\"|[A-Za-z_][A-Za-z_0-9]*|\$\d+|::|[^\s]")
IDENTIFIER = r'(?:[A-Za-z_][A-Za-z_0-9]*|"(?:""|[^"])+")'
FUNCTION = re.compile(r'CREATE\s+(?:OR\s+REPLACE\s+)?FUNCTION\s+(?:' + IDENTIFIER + r'\s*\.\s*)?(' + IDENTIFIER + r')[\s\S]*?(\$(?:[A-Za-z_][A-Za-z_0-9]*)?\$)([\s\S]*?)\2;', re.I)
QUERY = re.compile(r'^--\s*name:\s*(\w+)\s*:[^\n]*\n', re.M)


def identifier(token):
    return token.strip('"').replace('""', '"').lower()


def calls(sql, engines=None):
    evaluators = EVALUATORS | (engines or {})
    tokens = [(m.group(), m.start()) for m in TOKEN.finditer(sql)
              if not m.group().startswith(('--', '/*'))]
    for i, (name, pos) in enumerate(tokens[:-1]):
        if identifier(name) not in evaluators or tokens[i + 1][0] != '(':
            continue
        depth, arguments = 0, [[]]
        for token, _ in tokens[i + 2:]:
            if token == ')' and depth == 0:
                break
            if token == ',' and depth == 0:
                arguments.append([])
                continue
            if token == '(':
                depth += 1
            elif token == ')':
                depth -= 1
            arguments[-1].append(token)
        position = evaluators[identifier(name)]
        actor = ''.join(arguments[position]).lower() if len(arguments) > position else '<missing>'
        expected = 'bound_requester()' if identifier(name) in {'has_privilege_as'} else 'bound_actor()'
        if actor not in {expected, expected + '::uuid'}:
            yield identifier(name), actor, pos


def parameter_positions(definition):
    tokens = (identifier(m.group()) for m in TOKEN.finditer(definition[definition.index('(') + 1:])
              if not m.group().startswith(('--', '/*')))
    depth, arguments = 0, [[]]
    for token in tokens:
        if token == ')' and depth == 0:
            break
        if token == ',' and depth == 0:
            arguments.append([])
            continue
        depth += (token == '(') - (token == ')')
        arguments[-1].append(token)
    positions = {}
    index = 0
    for argument in arguments:
        if not argument or argument[0] == 'out':
            continue
        if argument[0] in {'in', 'inout', 'variadic'}:
            argument = argument[1:]
        positions[f'${index + 1}'] = index
        if len(argument) > 1:
            positions[argument[0]] = index
        index += 1
    return positions


def engine_closure(root, engines):
    functions = list(FUNCTION.finditer((root / 'db/schema.sql').read_text()))
    known = dict(engines)
    errors = set()
    changed = True
    while changed:
        changed = False
        for function in functions:
            name = identifier(function[1])
            parameters = parameter_positions(function[0])
            for callee, actor, _ in calls(function[3], known):
                if callee not in known:
                    continue
                tokens = [identifier(m.group()) for m in TOKEN.finditer(actor)]
                positions = {parameters[token] for i, token in enumerate(tokens)
                             if token in parameters and (i == 0 or tokens[i - 1] not in {'.', '::'})}
                for position in positions:
                    if name not in engines or engines[name] != position:
                        errors.add(f'shared engine {name} forwards actor argument {position} to {callee}; declare its classified actor position')
                    if name not in known:
                        known[name] = position
                        changed = True
    return sorted(errors)


def units(path):
    text = path.read_text()
    if path.name == 'schema.sql':
        for m in FUNCTION.finditer(text):
            yield identifier(m[1]), m[3], text[:m.start(3)].count('\n') + 1
    elif path.suffix == '.sql':
        matches = list(QUERY.finditer(text))
        if not matches:
            yield path.stem, text, 1
        for i, m in enumerate(matches):
            end = matches[i + 1].start() if i + 1 < len(matches) else len(text)
            yield m[1], text[m.end():end], text[:m.end()].count('\n') + 1


def go_units(paths):
    if not paths:
        return
    result = subprocess.run(['go', 'run', './cmd/tools/check-go-literals', *map(str, paths)],
                            cwd=ROOT, text=True, capture_output=True, check=False)
    if result.returncode:
        raise ValueError('Go AST literal scan failed: ' + result.stderr.strip())
    for line in result.stdout.splitlines():
        record = json.loads(line)
        yield Path(record['path']), record['unit'], record['value'], record['line']


def census(root, engines):
    found = collections.Counter()
    locations = {}
    paths = [root / 'db/schema.sql']
    paths += sorted((root / 'internal').rglob('*.sql'))
    go_paths = sorted(p for p in (root / 'internal').rglob('*.go')
                    if 'sqlc' not in p.parts and not p.name.endswith(('_test.go', '.gen.go'))
                    and 'generated' not in p.parts)
    sources = ((path, unit, sql, line) for path in paths for unit, sql, line in units(path))
    for path, unit, sql, line in itertools.chain(sources, go_units(go_paths)):
        relative = str(path.relative_to(root))
        for callee, actor, pos in calls(sql, engines):
            key = (relative, unit, callee, actor)
            found[key] += 1
            locations[key] = f'{relative}:{line + sql[:pos].count(chr(10))}'
    return found, locations


def verify(root):
    policy = json.loads((root / 'scripts/sql-actor-probes.json').read_text())
    declarations = policy['engines']
    if not isinstance(declarations, dict) or any(
            not re.fullmatch(r'[a-z_][a-z_0-9]*', name) or name in EVALUATORS
            or not row.get('owner') or not row.get('reason')
            or type(row.get('actor_argument')) is not int or row['actor_argument'] < 0
            for name, row in declarations.items()):
        raise ValueError('invalid or unclassified shared-engine actor positions')
    engines = {name: row['actor_argument'] for name, row in declarations.items()}
    found, locations = census(root, engines)
    proofs = (root / 'db/proofs.md').read_text()
    declared = {}
    for row in policy['probes']:
        key = (row['file'], row['unit'], row['callee'], row['actor'])
        if key in declared or not row['owner'] or not row['reason'] or row['proof'] not in proofs:
            raise ValueError(f'invalid or undocumented probe: {key}')
        declared[key] = row['count']
    errors = engine_closure(root, engines)
    for key in found.keys() | declared.keys():
        actual, allowed = found[key], declared.get(key, 0)
        if actual != allowed:
            errors.append(f'{locations.get(key, key[0])}: {key[1]}: {key[2]}({key[3]}, ...) count {actual}, declared {allowed}')
    return sorted(errors)


def self_test():
    assert list(calls("SELECT has_privilege(bound_actor(), x, 'READ')")) == []
    assert list(calls("SELECT HAS_PRIVILEGE(/*mask*/ $1::uuid,x,'READ')"))[0][:2] == ('has_privilege', '$1::uuid')
    assert list(calls("SELECT 'has_privilege($1,x)', has_privilege_as(bound_requester(),$1,x,'READ') -- has_privilege($2,x)")) == []
    assert list(calls('SELECT authz_grants(sqlc.arg(actor)::uuid, ARRAY[x])'))[0][1] == 'sqlc.arg(actor)::uuid'
    assert list(calls('SELECT has_privilege_as(bound_actor(),x,y,z)'))
    for engine in ('file_read_set', 'file_access_set', 'file_bytes_lock_operands_set', 'file_admission_lock_operands_set'):
        assert list(calls(f'SELECT {engine}($1, ARRAY[$2], $3)'))[0][:2] == (engine, '$1')
        assert list(calls(f'SELECT {engine}(bound_actor(), ARRAY[$1], $2)')) == []
    # Adding a call to an approved function still changes the exact counted inventory.
    assert len(list(calls('SELECT has_privilege(p_actor,x,y),has_privilege(p_actor,x,y)'))) == 2
    with tempfile.TemporaryDirectory() as directory:
        root = Path(directory)
        (root / 'db').mkdir(parents=True)
        (root / 'scripts').mkdir()
        (root / 'internal').mkdir()
        (root / 'db/schema.sql').write_text('')
        (root / 'db/proofs.md').write_text('reviewed probe')
        policy = root / 'scripts/sql-actor-probes.json'
        policy.write_text(json.dumps(dict(engines={}, probes=[])))
        query = root / 'internal/viewer.sql'
        query.write_text('-- name: Viewer :one\nSELECT has_privilege(bound_actor(), x, \'READ\');')
        assert not verify(root)
        query.write_text(query.read_text().replace('bound_actor()', '$1'))
        assert verify(root), 'explicit viewer argument escaped the gate'
        row = dict(file='internal/viewer.sql', unit='Viewer', callee='has_privilege', actor='$1',
                   count=1, owner='test', reason='probe', proof='reviewed probe')
        policy.write_text(json.dumps(dict(engines={}, probes=[row])))
        assert not verify(root)
        query.write_text(query.read_text() + "\nSELECT has_privilege($1,x,'READ');")
        assert verify(root), 'additional call inside an approved routine escaped the gate'
        query.write_text('')
        assert verify(root), 'stale exemption escaped the gate'
        policy.write_text(json.dumps(dict(engines={}, probes=[])))
        (root / 'internal/raw.go').write_text('package test\nfunc read() { q := `SELECT has_privilege($1,x,y)` }')
        assert verify(root), 'embedded raw SQL escaped the gate'
        raw = root / 'internal/raw.go'
        raw.write_text("package test\nfunc read() {\n switch '\"' { case '\"': }\n _ = \"SELECT has_\" + \"\\x70rivilege(\\0441,x,y)\"\n}")
        assert verify(root), 'Go escapes or concatenation hid an explicit viewer identity'
        raw.write_text(raw.read_text().replace('\\0441', 'bound_actor()'))
        assert not verify(root), 'valid Go rune/string syntax was misclassified'
        raw.write_text('package test\nconst query = "unterminated\n')
        try:
            verify(root)
        except ValueError as error:
            assert 'raw.go:2' in str(error)
        else:
            raise AssertionError('malformed Go source escaped the gate')
        raw.unlink()
        (root / 'db/schema.sql').write_text(
            'CREATE FUNCTION probe() RETURNS bool LANGUAGE sql AS $tag$ SELECT has_privilege($1,x,y) $tag$;')
        assert verify(root), 'tagged function body escaped the gate'
        # A reviewed engine body cannot authorize a new caller through wrappers.
        schema = root / 'db/schema.sql'
        schema.write_text(
            'CREATE FUNCTION base(subject uuid) RETURNS bool LANGUAGE sql AS $$ SELECT true $$;\n'
            'CREATE FUNCTION wrapper(unused text, subject uuid) RETURNS bool LANGUAGE sql AS $$ SELECT base(subject) $$;\n'
            'CREATE FUNCTION outer_wrapper(subject uuid) RETURNS bool LANGUAGE sql AS $$ SELECT wrapper(\'x\',subject) $$;')
        declaration = dict(actor_argument=0, owner='test', reason='classified engine')
        engines = dict(base=declaration)
        policy.write_text(json.dumps(dict(engines=engines, probes=[])))
        errors = verify(root)
        assert any('shared engine wrapper forwards actor argument 1' in e for e in errors)
        assert any('shared engine outer_wrapper forwards actor argument 0' in e for e in errors), 'recursive wrapper escaped closure'
        engines.update(wrapper=dict(declaration, actor_argument=1), outer_wrapper=declaration)
        rows = [dict(row, file='db/schema.sql', unit='wrapper', callee='base', actor='subject'),
                dict(row, file='db/schema.sql', unit='outer_wrapper', callee='wrapper', actor='subject')]
        policy.write_text(json.dumps(dict(engines=engines, probes=rows)))
        assert not verify(root)
        query.write_text('-- name: Viewer :one\nSELECT outer_wrapper(bound_actor());')
        assert not verify(root)
        query.write_text(query.read_text().replace('bound_actor()', '$1'))
        assert verify(root), 'reviewed wrapper laundered an unreviewed caller'
        query.write_text('')
        schema.write_text(schema.read_text().replace('SELECT base(subject)', 'SELECT base(subject) AND base(subject)'))
        assert verify(root), 'additional engine call escaped exact counts'
        schema.write_text(schema.read_text().replace('AND base(subject)', "AND base(COALESCE(subject,bound_actor()))"))
        engines.pop('wrapper')
        policy.write_text(json.dumps(dict(engines=engines, probes=rows)))
        assert any('shared engine wrapper' in e for e in verify(root)), 'expression-wrapped parameter escaped closure'
        schema.write_text(schema.read_text().replace('FUNCTION wrapper(', 'FUNCTION public."wrapper"(')
                          .replace('base(subject)', '"base"(subject)'))
        assert any('shared engine wrapper' in e for e in verify(root)), 'quoted wrapper escaped closure'

    print('check-sql-actors: lexer and explicit-identity mutation checks pass')


def main():
    try:
        if '--self-test' in sys.argv:
            self_test()
            return 0
        problems = verify(ROOT)
        if problems:
            print('\n'.join(problems))
            return 1
        print('check-sql-actors: viewer identities bound; explicit probes match reviewed inventory')
        return 0
    except (OSError, ValueError) as error:
        print(f'check-sql-actors: {error}', file=sys.stderr)
        return 2


if __name__ == '__main__':
    sys.exit(main())
