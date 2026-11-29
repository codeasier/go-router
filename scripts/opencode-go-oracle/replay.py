#!/usr/bin/env python3
"""Independently replay the pinned reference; never update candidate fixtures."""
import argparse
from collections import defaultdict
from hashlib import sha1, sha256
import json
import os
from pathlib import Path, PurePosixPath
import shutil
import subprocess
import tempfile

HERE = Path(__file__).resolve().parent
FIXTURES = HERE.parents[1] / 'internal/openaichat/testdata'
COMMIT = '39a793a282629ad8f1bfd6ce703e5dad26be700a'
TREE = '0aec6fc334ab6cf68cf58a0fb92fd1326685cbf7'
CAPTURE = 'c9ed90170bc87deedc3ba643038acef5be74ee92653e736fbb5936e69dfcd6ba'
MANIFEST = 'fd2f36a783f5d6d8951458f326996d9ee6714be85cdd0faf265b5c2f90c7a4ed'


def require(ok, what):
    if not ok:
        raise SystemExit('Mismatch: ' + what)


def source_index(ref, tree_json, env):
    if tree_json:
        doc = json.loads(tree_json.read_bytes())
        require(not doc.get('truncated') and doc['sha'] == COMMIT, 'reference tree metadata')
        entries = doc['tree']
    else:
        def git(*args):
            return subprocess.check_output(['git', '-C', ref, *args], env=env)
        require(git('rev-parse', COMMIT + '^{tree}').decode().strip() == TREE, 'reference commit')
        entries = []
        for row in git('ls-tree', '-r', '-t', '-z', TREE).split(b'\0')[:-1]:
            meta, name = row.split(b'\t', 1)
            mode, kind, oid = meta.decode().split()
            entries.append(dict(path=name.decode(), mode=mode, type=kind, sha=oid))

    children = defaultdict(list)
    trees = {'.': TREE}
    seen = set()
    for e in entries:
        p = PurePosixPath(e['path'])
        require(not p.is_absolute() and '..' not in p.parts and str(p) == e['path']
                and p.name and p not in seen, 'source index paths')
        seen.add(p)
        mode, kind = e['mode'].lstrip('0'), e['type']
        require((mode, kind) in [('40000', 'tree'), ('100644', 'blob'), ('100755', 'blob'),
                                 ('120000', 'blob'), ('160000', 'commit')], 'entry type')
        if kind == 'tree':
            trees[str(p)] = e['sha']
        children[str(p.parent)].append((p.name.encode(), mode, bytes.fromhex(e['sha'])))
    require(children.keys() <= trees.keys(), 'source index parents')
    for path, oid in trees.items():
        items = sorted(children[path], key=lambda x: x[0] + (b'/' if x[1] == '40000' else b''))
        data = b''.join(mode.encode() + b' ' + name + b'\0' + obj for name, mode, obj in items)
        require(sha1(b'tree %d\0' % len(data) + data).hexdigest() == oid, 'source tree ' + path)
    return dict(sha=COMMIT, truncated=False, tree=entries)


def projections(rows):
    # Verify the retained candidate data, not implementation-produced expectations.
    by_name = {v['name']: v for v in rows}
    require(len(by_name) == len(rows) == 847, 'capture cardinality')
    trim = lambda x: {k: v for k, v in x.items() if k not in ('model', 'messages')}
    grid = json.loads((FIXTURES / 'opencodego_thinking.json').read_bytes())
    require(grid['reference'] == COMMIT, 'grid revision')
    cases = {(model, case): index for g in grid['groups'] for model in g['models']
             for case, index in g['expect'].items()}
    require(len(cases) == 744, 'grid size')
    for row in rows[103:]:
        lane, model, case = row['name'].split('/')
        require(lane == 'reason' and model == row['model'], 'grid identity')
        require(row['input']['messages'] == row['transport']['body']['messages']
                == [{'role': 'user', 'content': 'ping'}], 'grid fixed message')
        index = cases.pop((model, case))
        require(trim(row['input']) == grid['cases'][case] and
                trim(row['transport']['body']) == grid['outputs'][index], row['name'])
    require(not cases, 'unused grid records')
    for probe in rows[79:103]:
        pair = by_name[probe['name'].replace('thinking/', 'reason/', 1)]
        require(all(probe[k] == pair[k] for k in ('model', 'input', 'up', 'transport', 'client')),
                'overlap ' + probe['name'])

    samples = [json.loads(line) for line in (FIXTURES / 'opencodego_wire.jsonl').read_bytes().splitlines()]
    require(len(samples) == len({s['name'] for s in samples}) == 28, 'retained wire cases')
    for sample in samples:
        row = by_name[sample['name']]
        client, upstream, wire = row['client'], row['up'], row['transport']
        stream = upstream['type'] == 'text/event-stream'
        expected = client['events'] if stream else [client['body']]
        strict = ('invalid' if upstream['status'] == 200 else 'status') if not client['success'] else ''
        if row['name'] == 'input-no-done':
            strict = 'incomplete'
        hdrs = row['headers']
        tool = ('deepseek-tui' if 'deepseek-tui' in hdrs.get('user-agent', '') else
                'claude' if hdrs.get('x-app') == 'cli' else '')
        usage = None
        if not strict:
            frames = ([json.loads(l[5:].strip()) for l in upstream['body'].splitlines()
                       if l.startswith('data:') and l[5:].strip() != '[DONE]'] if stream else
                      [json.loads(upstream['body'])])
            raw = frames[-1].get('usage') if not stream or frames[-1]['choices'] == [] else None
            fields = ('prompt_tokens', 'completion_tokens', 'total_tokens')
            if raw and not raw.get('estimated') and all(type(raw.get(f)) is int for f in fields):
                usage = {f: raw[f] for f in fields}
        require((sample['tool'], sample['strict'], sample['rawUsage']) == (tool, strict, usage),
                'selection / stricter policy / accounting: ' + sample['name'])
        require((sample['model'], sample['input'], sample['accept'], sample['body'], sample['wireAccept'],
                 sample['status'], sample['type'], sample['up'], sample['want']) ==
                (row['model'], row['input'], row['headers']['accept'], wire['body'], wire['headers'].get('accept', ''),
                 upstream['status'], upstream['type'], upstream['body'], expected), sample['name'])


def check_dependency_versions(node, ref, env, work):
    # Resolve packages as seen from the reference, not from the Go repo.
    check = """const {createRequire} = require('node:module');
const path = require('node:path');
const fs = require('node:fs');
const local = createRequire(path.join(process.argv[1], 'package.json'));
for (const [name, version] of [['uuid','13.0.0'], ['undici','7.30.2']]) {
  let dir = path.dirname(local.resolve(name));
  while (true) {
    const file = path.join(dir, 'package.json');
    if (fs.existsSync(file)) {
      const pkg = JSON.parse(fs.readFileSync(file));
      if (pkg.name === name) { if (pkg.version !== version) process.exit(1); break; }
    }
    const parent = path.dirname(dir); if (parent === dir) process.exit(1); dir = parent;
  }
}"""
    proc = subprocess.run([node, '-e', check, ref], env=env, cwd=work,
                          stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    require(proc.returncode == 0, 'preinstalled reference dependencies (uuid/undici)')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('reference', type=Path, help='local, disposable 9router checkout or source tree')
    parser.add_argument('--tree-json', type=Path, help='complete recursive Git tree for a non-Git export')
    parser.add_argument('--manifest', type=Path, help='save verified source manifest to a NEW file')
    parser.add_argument('--go', type=Path, help='also compare 57 routed cases using this local Go 1.26.2 binary')
    parser.add_argument('--historical-502', action='store_true',
                        help='assert the archived pre-fix 502 policy (requires --go)')
    args = parser.parse_args()
    if args.historical_502 and not args.go:
        parser.error('--historical-502 requires --go')
    node = shutil.which('node')
    if not node:
        parser.error('Node v24.22.3 required')
    with tempfile.TemporaryDirectory(prefix='opencode-oracle-') as tmp:
        work = Path(tmp)
        # No proxy, token, inherited Node preload, or Git lazy fetch.
        env = dict(PATH=os.defpath, HOME=tmp, TMPDIR=tmp, TZ='UTC', LANG='C',
                   GIT_ALLOW_PROTOCOL='', GIT_NO_LAZY_FETCH='1', GIT_NO_REPLACE_OBJECTS='1',
                   GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=os.devnull)
        require(subprocess.check_output([node, '--version'], env=env).strip() == b'v24.22.3', 'Node version')
        ref = args.reference.resolve(strict=True)
        index_path, manifest, output = (work / s for s in ('tree.json', 'blobs', 'capture'))
        check_dependency_versions(node, ref, env, work)
        index_path.write_text(json.dumps(source_index(ref, args.tree_json, env)))
        manifest.touch()
        env.update(REF_ROOT=str(ref), REF_TREE=str(index_path), MANIFEST=str(manifest), OUT=str(output))
        if args.go:
            env['ROUTE_CASES'] = str(work / 'route-cases.json')
        proc = subprocess.run([node, '--no-warnings', '--loader', HERE / 'loader.mjs', HERE / 'run.mjs'],
                              cwd=work, env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        require(proc.returncode == 0, 'reference driver (check pinned source, toolchain and local dependencies)')
        captured = output.read_bytes()
        require(sha256(captured).hexdigest() == CAPTURE, '847-row reference bytes')
        stable = b''.join(line + b'\n' for line in sorted(set(manifest.read_bytes().splitlines())))
        require(sha256(stable).hexdigest() == MANIFEST and len(stable.splitlines()) == 319, 'loaded blobs')
        projections(json.loads(captured)['rows'])
        if args.go:
            go = args.go.resolve(strict=True)
            env.update(OC_ERROR_POLICY='historical-502' if args.historical_502 else 'current',
                       GOPROXY='off', GOSUMDB='off', GOTOOLCHAIN='local', GOVCS='*:off', GOWORK='off',
                       GOENV='off', GOFLAGS='', GOCACHE=str(work / 'gocache'), OC_ROWS=env['ROUTE_CASES'])
            version = subprocess.check_output([go, 'version'], env=env).split()
            require(version[2] == b'go1.26.2', 'Go version')
            repo = HERE.parents[1]
            virtual = repo / 'internal/singlepilot/opencodego_oracle_overlay_test.go'
            require(not virtual.exists(), 'overlay path already exists')
            overlay = work / 'overlay.json'
            overlay.write_text(json.dumps({'Replace': {str(virtual): str(HERE / 'route_test.go.in')}}))
            subprocess.run([go, 'test', '-count=1', '-v', '-overlay', overlay, './internal/singlepilot',
                            '-run', '^TestOpenCodeGoPinnedRouteDifferential$'], cwd=repo, env=env, check=True)
        if args.manifest:
            with args.manifest.open('xb') as dest:
                dest.write(stable)
        print(f'reference {COMMIT}; capture {CAPTURE}; loaded source manifest {MANIFEST}')
        print('847 reference executions; 744 grid and 28 selected wire fixtures checked; no live service.')


if __name__ == '__main__':
    main()
