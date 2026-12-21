/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

// node:test coverage for stamp-build-commit.mjs. Run: npm run test:build-scripts

import { test } from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import {
  BUILD_COMMIT_FILENAME,
  resolveBuildCommit,
  writeBuildCommit,
} from './stamp-build-commit.mjs';

const SCRIPT = resolve(dirname(fileURLToPath(import.meta.url)), 'stamp-build-commit.mjs');

function makeTempDir(t, prefix = 'stamp-build-commit-') {
  const dir = mkdtempSync(join(tmpdir(), prefix));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  return dir;
}

function initGitRepo(dir) {
  const git = (args) =>
    execFileSync('git', args, {
      cwd: dir,
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe'],
    }).trim();
  git(['init']);
  git(['config', 'user.email', 'test@example.com']);
  git(['config', 'user.name', 'Test User']);
  writeFileSync(join(dir, 'index.txt'), 'initial\n', 'utf8');
  git(['add', 'index.txt']);
  git(['commit', '-m', 'init']);
  return git(['rev-parse', 'HEAD']);
}

test('clean git repo stamps exact HEAD commit without dirty suffix', (t) => {
  const repoDir = makeTempDir(t);
  const sha = initGitRepo(repoDir);
  const outDir = join(repoDir, 'dist', 'client');

  const res = writeBuildCommit(outDir, { cwd: repoDir, env: {} });
  assert.equal(res.commit, sha);
  assert.equal(readFileSync(join(outDir, BUILD_COMMIT_FILENAME), 'utf8'), `${sha}\n`);
});

test('dirty git repo appends -dirty suffix', (t) => {
  const repoDir = makeTempDir(t);
  const sha = initGitRepo(repoDir);
  writeFileSync(join(repoDir, 'index.txt'), 'modified\n', 'utf8');

  const commit = resolveBuildCommit({ cwd: repoDir, env: {} });
  assert.equal(commit, `${sha}-dirty`);
});

test('falls back to GIT_COMMIT env var when git is unavailable', () => {
  const commit = resolveBuildCommit({
    env: { GIT_COMMIT: '  0123456789abcdef0123456789abcdef01234567  ' },
    execGit: () => {
      throw new Error('git not found');
    },
  });
  assert.equal(commit, '0123456789abcdef0123456789abcdef01234567');
});

test('rejects invalid GIT_COMMIT values and falls back to unknown', () => {
  const noGit = () => {
    throw new Error('git not found');
  };
  for (const bad of [
    '0123456789abcdef\nmalicious',
    '0123456789abcdef\x1b[31m',
    'a'.repeat(5000),
    'not-a-hex-commit-sha',
  ]) {
    assert.equal(resolveBuildCommit({ env: { GIT_COMMIT: bad }, execGit: noGit }), 'unknown');
  }
});

test('rejects invalid git HEAD output and falls back to unknown', () => {
  const commit = resolveBuildCommit({
    env: {},
    execGit: () => 'not-a-commit\n',
  });
  assert.equal(commit, 'unknown');
});

test('falls back to unknown when git is unavailable and GIT_COMMIT is unset', () => {
  const commit = resolveBuildCommit({
    env: {},
    execGit: () => {
      throw new Error('git not found');
    },
  });
  assert.equal(commit, 'unknown');
});

test('CLI writes .build-commit into target directory and exits 0', (t) => {
  const repoDir = makeTempDir(t);
  const sha = initGitRepo(repoDir);
  const outDir = join(repoDir, 'dist', 'client');

  const res = spawnSync(process.execPath, [SCRIPT, outDir], {
    cwd: repoDir,
    encoding: 'utf8',
  });
  assert.equal(res.status, 0, res.stderr);
  assert.equal(readFileSync(join(outDir, BUILD_COMMIT_FILENAME), 'utf8'), `${sha}\n`);
});
