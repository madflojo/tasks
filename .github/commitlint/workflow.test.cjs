const { test } = require('node:test');
const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { resolve } = require('node:path');
const workflow = readFileSync(resolve(__dirname, '../workflows/commitlint.yml'), 'utf8');
test('base branch pushes trigger rechecks alongside all existing PR events', () => {
  assert.match(workflow, /push:\n    branches: \['\*\*'\]/);
  assert.match(workflow, /types: \[opened, synchronize, reopened, edited\]/);
});
