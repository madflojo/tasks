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
        'X-GitHub-Api-Version': '2022-11-28' },
      ...(body ? { body: JSON.stringify(body) } : {}),
    });
    if (!response.ok) throw new Error(`GitHub API ${method} ${path}: ${response.status}`);
    return response.json();
  };
}

async function recheck({ event, repository, api, lint = lintRange, runUrl, log = console.log }) {
  if (event.deleted || !event.ref?.startsWith('refs/heads/')) return [];
  if (!/^[a-f0-9]{40}$/.test(event.after)) throw new Error('Invalid pushed SHA');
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
    let head;
    const context = `commitlint/base-update/pr-${candidate.number}`;
    const status = (state, description) => api('POST', `${root}/statuses/${head}`, {
      state, context, description, target_url: runUrl,
    });
    try {
      const pull = await api('GET', `${root}/pulls/${candidate.number}`);
      if (pull.state !== 'open' || pull.base.ref !== branch || !pull.head?.sha) continue;
      head = pull.head.sha;
      if (await currentBase() !== event.after) throw new Error('Base changed before validation');
      await status('pending', `Checking PR #${pull.number} against base ${event.after}`);
      const result = lint(event.after, head);
      const fresh = await api('GET', `${root}/pulls/${pull.number}`);
      if (fresh.state !== 'open' || fresh.head.sha !== head || fresh.base.ref !== branch ||
          await currentBase() !== event.after) throw new Error('PR or base changed during validation');
      await status(result.valid ? 'success' : 'failure',
        `Base ${event.after.slice(0, 12)}; range ${result.mergeBase.slice(0, 12)}..${head.slice(0, 12)}`);
      results.push({ number: pull.number, head, base: event.after, ...result });
      log(`PR #${pull.number}: ${result.valid ? 'success' : 'failure'} (${result.mergeBase}..${head}; base ${event.after})`);
    } catch (error) {
      if (head) {
        try {
          const fresh = await api('GET', `${root}/pulls/${candidate.number}`);
          if (fresh.state === 'open' && fresh.head.sha === head && fresh.base.ref === branch &&
              await currentBase() === event.after) {
            await status('error', 'Could not validate current PR range; see base-update run');
          }
        } catch (reportError) {
          log(`PR #${candidate.number}: unable to report error status: ${reportError.message}`);
        }
      }
      results.push({ number: candidate.number, error: error.message });
      log(`PR #${candidate.number}: ${error.message}`);
    }
  }
  if (results.some(result => result.error || !result.valid)) {
    throw new Error(`Base-update validation failed: ${JSON.stringify(results)}`);
  }
  log(`Rechecked ${results.length} open PRs targeting ${branch}`);
  return results;
}

if (require.main === module) {
  const event = JSON.parse(readFileSync(process.env.GITHUB_EVENT_PATH, 'utf8'));
  recheck({ event, repository: process.env.GITHUB_REPOSITORY,
    api: apiClient(process.env.GH_TOKEN),
    runUrl: `${process.env.GITHUB_SERVER_URL}/${process.env.GITHUB_REPOSITORY}/actions/runs/${process.env.GITHUB_RUN_ID}`,
  }).catch(error => { console.error(error.message); process.exitCode = 1; });
}

module.exports = { recheck, lintRange, apiClient };
