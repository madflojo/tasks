const { execFileSync } = require('node:child_process');
const { readFileSync } = require('node:fs');
const { join, resolve } = require('node:path');

function git(args) {
  return execFileSync('git', args, { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] }).trim();
}

function lintRange(base, head, tools = process.env.RUNNER_TEMP) {
  for (const sha of [base, head]) {
    if (!/^[a-f0-9]{40}$/.test(sha)) throw new Error('Invalid commit SHA');
    // Fetch objects only. Never check out a PR or load its configuration.
    git(['fetch', '--no-tags', 'origin', sha]);
    git(['cat-file', '-e', `${sha}^{commit}`]);
  }
  const mergeBase = git(['merge-base', base, head]);
  if (mergeBase === head) return { valid: true, mergeBase };
  const result = require('node:child_process').spawnSync(process.execPath, [
    join(tools, 'commitlint/node_modules/@commitlint/cli/cli.js'),
    '--config', resolve('.commitlintrc.yaml'), '--from', mergeBase, '--to', head, '--verbose', '--strict',
  ], { encoding: 'utf8' });
  if (result.error) throw result.error;
  // commitlint uses exit 3 for invalid commits with --strict; other exits are tool failures.
  if (result.status !== 0 && result.status !== 3) {
    throw new Error(`commitlint failed to run (exit ${result.status})`);
  }
  return { valid: result.status === 0, mergeBase };
}

function apiClient(token, apiUrl = process.env.GITHUB_API_URL || 'https://api.github.com') {
  return async (method, path, body) => {
    const response = await fetch(`${apiUrl}${path}`, {
      method,
      headers: { Authorization: `Bearer ${token}`, Accept: 'application/vnd.github+json',
        'X-GitHub-Api-Version': '2022-11-28', 'Content-Type': 'application/json' },
      ...(body ? { body: JSON.stringify(body) } : {}),
    });
    if (!response.ok) throw new Error(`GitHub API ${method} ${path}: ${response.status}`);
    return response.json();
  };
}

async function recheck({ event, repository, api, lint = lintRange, runUrl, runId, attempt, log = console.log }) {
  if (event.deleted || !event.ref?.startsWith('refs/heads/')) return [];
  if (!/^[a-f0-9]{40}$/.test(event.after)) throw new Error('Invalid pushed SHA');
  if (!runId || !attempt) throw new Error('Workflow run ID and attempt are required');
  const branch = event.ref.slice('refs/heads/'.length);
  const root = `/repos/${repository}`;
  const currentBase = async () => (await api('GET', `${root}/git/ref/heads/${encodeURIComponent(branch)}`)).object.sha;
  if (await currentBase() !== event.after) {
    log('Ignoring superseded base push');
    return [];
  }
  const pulls = [];
  for (let page = 1; ; page++) {
    const batch = await api('GET', `${root}/pulls?state=open&base=${encodeURIComponent(branch)}&per_page=100&page=${page}`);
    pulls.push(...batch);
    if (batch.length < 100) break;
  }
  const results = [];
  for (const candidate of pulls) {
    let head = candidate.head?.sha;
    let result;
    try {
      const pull = await api('GET', `${root}/pulls/${candidate.number}`);
      if (pull.state !== 'open' || pull.base.ref !== branch || !pull.head?.sha) continue;
      head = pull.head.sha;
      if (await currentBase() !== event.after) {
        result = { conclusion: 'neutral', detail: 'Base push superseded before validation' };
      } else {
        const evaluated = lint(event.after, head);
        // Read the PR after the awaited ref lookup. Publication is still not atomic.
        const baseNow = await currentBase();
        const fresh = await api('GET', `${root}/pulls/${pull.number}`);
        const superseded = fresh.state !== 'open' || fresh.head.sha !== head ||
          fresh.base.ref !== branch || baseNow !== event.after;
        result = { ...evaluated, conclusion: superseded ? 'neutral' : evaluated.valid ? 'success' : 'failure',
          detail: superseded ? 'Validation snapshot superseded' : 'Commit range evaluated' };
      }
    } catch (error) {
      result = { conclusion: 'failure', error: error.message, detail: 'Could not validate the snapshot' };
    }
    try {
      if (!/^[a-f0-9]{40}$/.test(head || '')) throw new Error('No verified PR head to report');
      // Unique informational snapshots cannot overwrite another run's result.
      // Create only terminal checks, so cancellation/retargeting cannot strand a pending check.
      await api('POST', `${root}/check-runs`, {
        name: `commitlint/base-update/pr-${candidate.number}/run-${runId}-${attempt}`,
        head_sha: head, status: 'completed', conclusion: result.conclusion,
        details_url: runUrl,
        output: { title: result.detail, summary:
          `PR #${candidate.number}; base ${branch} at ${event.after}; head ${head}.` +
          (result.mergeBase ? ` Range ${result.mergeBase}..${head}.` : '') +
          (result.error ? ` Validation error: ${result.error}.` : '') +
          ' Informational snapshot only; the existing PR commitlint check remains authoritative.' },
      });
    } catch (error) {
      result.error = `Result reporting failed: ${error.message}`;
    }
    results.push({ number: candidate.number, head, base: event.after, ...result });
    log(`PR #${candidate.number}: ${result.conclusion} for base ${event.after}, head ${head}`);
  }
  if (results.some(result => result.error || result.conclusion === 'failure')) {
    throw new Error(`Base-update validation failed: ${JSON.stringify(results)}`);
  }
  log(`Rechecked ${results.length} open PR snapshots targeting ${branch}`);
  return results;
}

if (require.main === module) {
  const event = JSON.parse(readFileSync(process.env.GITHUB_EVENT_PATH, 'utf8'));
  recheck({ event, repository: process.env.GITHUB_REPOSITORY,
    api: apiClient(process.env.GH_TOKEN), runId: process.env.GITHUB_RUN_ID, attempt: process.env.GITHUB_RUN_ATTEMPT,
    runUrl: `${process.env.GITHUB_SERVER_URL}/${process.env.GITHUB_REPOSITORY}/actions/runs/${process.env.GITHUB_RUN_ID}`,
  }).catch(error => { console.error(error.message); process.exitCode = 1; });
}

module.exports = { recheck, lintRange, apiClient };
