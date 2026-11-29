const { test } = require('node:test');
const assert = require('node:assert/strict');
const { mkdtempSync, writeFileSync, copyFileSync, symlinkSync, rmSync, readFileSync } = require('node:fs');
const { tmpdir } = require('node:os');
const { join, resolve } = require('node:path');
const { execFileSync } = require('node:child_process');
const { recheck, lintRange, apiClient } = require('./recheck.cjs');
const base = 'a'.repeat(40);
const head = 'b'.repeat(40);
const next = 'c'.repeat(40);
const pr = (number = 1) => ({ number, state: 'open', base: { ref: 'main' }, head: { sha: head } });

function fixture({ pulls = [pr()], lint = () => ({ valid: true, mergeBase: base }), override } = {}) {
  const calls = [];
  const checks = [];
  const api = async (method, path, body) => {
    calls.push({ method, path, body });
    if (override) {
      const response = override(method, path, body, calls);
      if (response !== undefined) return response;
    }
    if (method === 'POST') { checks.push({ path, ...body }); return { id: checks.length }; }
    if (path.includes('/git/ref/')) return { object: { sha: base } };
    if (path.includes('?')) {
      const page = Number(new URL('https://example.com' + path).searchParams.get('page'));
      return pulls.slice((page - 1) * 100, page * 100);
    }
    return pulls.find(p => path.endsWith(`/pulls/${p.number}`));
  };
  return { calls, checks, run: (event = { ref: 'refs/heads/main', after: base }, runId = '123') => recheck({
    event, repository: 'madflojo/tasks', api, lint, runUrl: 'https://example.com/run',
    runId, attempt: '1', log: () => {},
  }) };
}

test('push paginates all PRs and creates only completed snapshot checks on exact heads', async () => {
  const f = fixture({ pulls: Array.from({ length: 101 }, (_, i) => pr(i + 1)) });
  const results = await f.run();
  assert.equal(results.length, 101);
  assert.equal(f.calls.filter(c => c.path.includes('?')).length, 2);
  assert.equal(f.checks.length, 101);
  assert.ok(f.checks.every(c => c.path.endsWith('/check-runs') && c.status === 'completed' && c.head_sha === head));
  assert.equal(f.checks.at(-1).name, 'commitlint/base-update/pr-101/run-123-1');
  assert.ok(f.checks.every(c => c.output.summary.includes(base) && c.output.summary.includes(head)));
});

test('shared heads on different bases and later runs never reuse a check name', async () => {
  const f = fixture({ pulls: [pr(1), { ...pr(2), base: { ref: 'release' } }] });
  await f.run();
  await f.run({ ref: 'refs/heads/release', after: base });
  await f.run(undefined, '124');
  assert.equal(new Set(f.checks.map(c => c.name)).size, 3);
});

test('fork PRs are linted without checking out the fork', async () => {
  const f = fixture({ pulls: [{ ...pr(), head: { sha: head, repo: { full_name: 'other/fork' } } }] });
  await f.run();
  assert.equal(f.checks[0].conclusion, 'success');
});

test('invalid lint fails its check and continues remaining evaluations', async () => {
  let count = 0;
  const f = fixture({ pulls: [pr(1), pr(2)], lint: () => ({ valid: ++count !== 1, mergeBase: base }) });
  await assert.rejects(f.run(), /validation failed/);
  assert.equal(count, 2);
  assert.deepEqual(f.checks.map(c => c.conclusion), ['failure', 'success']);
});

for (const fault of ['head moves', 'retargeted', 'closed', 'base moves', 'tool failure', 'API failure']) {
  test(`${fault} cannot leave a pending check or publish a stale success`, async () => {
    let gets = 0;
    let bases = 0;
    const f = fixture({
      lint: () => { if (fault === 'tool failure') throw new Error('missing tool'); return { valid: true, mergeBase: base }; },
      override: (method, path) => {
        if (method !== 'GET') return;
        if (path.includes('/git/ref/')) return { object: { sha: fault === 'base moves' && ++bases >= 3 ? next : base } };
        if (path.endsWith('/pulls/1') && ++gets >= 2) {
          if (fault === 'API failure') throw new Error('API unavailable');
          if (fault === 'head moves') return { ...pr(), head: { sha: next } };
          if (fault === 'retargeted') return { ...pr(), base: { ref: 'other' } };
          if (fault === 'closed') return { ...pr(), state: 'closed' };
        }
      },
    });
    const failed = ['tool failure', 'API failure'].includes(fault);
    if (failed) await assert.rejects(f.run(), /validation failed/);
    else await f.run();
    assert.equal(f.checks.length, 1);
    assert.equal(f.checks[0].status, 'completed');
    assert.equal(f.checks[0].conclusion, failed ? 'failure' : 'neutral');
  });
}

test('a reporting failure does not abandon remaining PRs', async () => {
  const f = fixture({ pulls: [pr(1), pr(2)], override: (method, path, body) => {
    if (method === 'POST' && body.name.includes('/pr-1/')) throw new Error('check denied');
  } });
  await assert.rejects(f.run(), /validation failed/);
  assert.equal(f.checks.at(-1).conclusion, 'success');
});

test('empty, superseded, deleted and tag pushes do not create checks', async () => {
  for (const event of [undefined, { ref: 'refs/heads/main', after: next },
    { ref: 'refs/heads/main', deleted: true }, { ref: 'refs/tags/v1', after: base }]) {
    const f = fixture({ pulls: [] });
    assert.deepEqual(await f.run(event), []);
    assert.equal(f.checks.length, 0);
  }
});

test('branch names with slashes are encoded and retargeted list entries are refreshed', async () => {
  const f = fixture({ pulls: [pr()] });
  assert.deepEqual(await f.run({ ref: 'refs/heads/release/next', after: base }), []);
  assert.ok(f.calls.some(c => c.path.includes('base=release%2Fnext')));
});

test('initial API failure is an evidence gap, never an empty successful sweep', async () => {
  const f = fixture({ override: () => { throw new Error('403'); } });
  await assert.rejects(f.run(), /403/);
});

test('API client checks HTTP errors', async () => {
  const original = global.fetch;
  global.fetch = async () => ({ ok: false, status: 403 });
  try { await assert.rejects(apiClient('test', 'https://example.com')('GET', '/pulls'), /403/); }
  finally { global.fetch = original; }
});

test('late older publication cannot replace a newer check, even after final freshness reads', async () => {
  const f = fixture();
  await f.run(undefined, 'newer');
  await f.run(undefined, 'older');
  assert.notEqual(f.checks[0].name, f.checks[1].name);
  assert.equal(f.checks[0].name, 'commitlint/base-update/pr-1/run-newer-1');
  assert.ok(f.calls.filter(c => c.method === 'POST').every(c => c.path.endsWith('/check-runs')));
});

test('real git ranges change from failing to passing as base absorbs a commit; PR config is never checked out', () => {
  const dir = mkdtempSync(join(tmpdir(), 'commitlint-range-'));
  const cwd = process.cwd();
  const git = args => execFileSync('git', args, { cwd: dir, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] }).trim();
  try {
    git(['init', '-q']);
    git(['config', 'user.name', 'Fixture']); git(['config', 'user.email', 'fixture@example.invalid']);
    git(['config', 'commit.gpgsign', 'false']);
    const commit = message => { git(['add', '.']); git(['commit', '-q', '--allow-empty', '-m', message]); return git(['rev-parse', 'HEAD']); };
    const initial = commit('chore: initial');
    const absorbed = commit('invalid commit message');
    writeFileSync(join(dir, '.commitlintrc.yaml'), 'this is malicious PR configuration');
    const tip = commit('fix: valid remaining change');
    git(['remote', 'add', 'origin', dir]);
    git(['checkout', '--detach', initial]);
    copyFileSync(resolve('.commitlintrc.yaml'), join(dir, '.commitlintrc.yaml'));
    const config = readFileSync(join(dir, '.commitlintrc.yaml'), 'utf8');
    symlinkSync(resolve(process.env.NODE_PATH, '..'), join(dir, 'commitlint'), 'dir');
    process.chdir(dir);
    assert.equal(lintRange(initial, tip, dir).valid, false);
    assert.equal(lintRange(absorbed, tip, dir).valid, true);
    assert.equal(lintRange(tip, tip, dir).valid, true);
    assert.equal(git(['rev-parse', 'HEAD']), initial);
    assert.equal(readFileSync(join(dir, '.commitlintrc.yaml'), 'utf8'), config);
    assert.throws(() => lintRange(base, tip, dir));
  } finally { process.chdir(cwd); rmSync(dir, { recursive: true, force: true }); }
});
