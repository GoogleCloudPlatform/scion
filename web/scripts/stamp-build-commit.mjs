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

/**
 * Stamps the git commit the web client build came from into
 * <clientDir>/.build-commit so embedded builds can report webAssetsCommit on
 * /healthz and warn when embedded web assets lag the Go build commit.
 *
 * Usage: node scripts/stamp-build-commit.mjs [clientDir]
 *        (defaults to ../dist/client relative to this script)
 */

import { execFileSync } from 'node:child_process';
import { mkdirSync, writeFileSync } from 'node:fs';
import { dirname, join, relative, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

export const BUILD_COMMIT_FILENAME = '.build-commit';
const VALID_COMMIT_RE = /^[0-9a-f]{7,64}(-dirty)?$/;

function defaultExecGit(args, cwd) {
  return execFileSync('git', args, {
    cwd,
    encoding: 'utf8',
    stdio: ['ignore', 'pipe', 'ignore'],
  });
}

/**
 * Resolves the build commit string:
 * 1. `git rev-parse HEAD`, with `-dirty` appended when `git status --porcelain`
 *    reports uncommitted changes.
 * 2. `env.GIT_COMMIT` when git is unavailable (for example, Docker builds
 *    without `.git`).
 * 3. `'unknown'` as a final fallback.
 *
 * The returned string always matches /^([0-9a-f]{7,64}(-dirty)?|unknown)$/.
 */
export function resolveBuildCommit({
  cwd = process.cwd(),
  env = process.env,
  execGit = defaultExecGit,
} = {}) {
  try {
    const head = execGit(['rev-parse', 'HEAD'], cwd).trim();
    if (VALID_COMMIT_RE.test(head)) {
      let dirty = false;
      try {
        dirty = execGit(['status', '--porcelain'], cwd).trim().length > 0;
      } catch {
        // Ignore dirty-check failures if HEAD resolved cleanly.
      }
      const candidate = dirty ? `${head}-dirty` : head;
      if (VALID_COMMIT_RE.test(candidate)) {
        return candidate;
      }
    }
  } catch {
    // Git unavailable or not inside a git worktree; fall through.
  }

  const fromEnv = typeof env?.GIT_COMMIT === 'string' ? env.GIT_COMMIT.trim() : '';
  if (VALID_COMMIT_RE.test(fromEnv)) {
    return fromEnv;
  }
  return 'unknown';
}

/**
 * Writes the resolved build commit stamp to <clientDir>/.build-commit.
 */
export function writeBuildCommit(clientDir, options = {}) {
  const commit = resolveBuildCommit(options);
  mkdirSync(clientDir, { recursive: true });
  const stampPath = join(clientDir, BUILD_COMMIT_FILENAME);
  writeFileSync(stampPath, `${commit}\n`, 'utf8');
  return { path: stampPath, commit };
}

function main() {
  const defaultDir = resolve(dirname(fileURLToPath(import.meta.url)), '../dist/client');
  const clientDir = resolve(process.argv[2] ?? defaultDir);
  const { path: stampPath, commit } = writeBuildCommit(clientDir);
  console.log(`stamp-build-commit: ${commit} -> ${relative(process.cwd(), stampPath) || stampPath}`);
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  main();
}
