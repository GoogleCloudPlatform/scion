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
 * Runs `tsc --noEmit -p <config>` against every per-suite tsconfig under
 * `web/e2e/<suite>/tsconfig.json`.
 *
 * Usage: npm run typecheck:e2e-suites
 */

import { spawn } from 'node:child_process';
import { existsSync, readdirSync } from 'node:fs';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const webDir = resolve(dirname(fileURLToPath(import.meta.url)), '..');
const e2eDir = join(webDir, 'e2e');
const tscBin = join(webDir, 'node_modules', 'typescript', 'bin', 'tsc');

function discoverSuiteConfigs() {
  return readdirSync(e2eDir, { withFileTypes: true })
    .filter((d) => d.isDirectory())
    .map((d) => d.name)
    .sort()
    .map((suite) => ({
      suite,
      relPath: `e2e/${suite}/tsconfig.json`,
      absPath: join(e2eDir, suite, 'tsconfig.json'),
    }))
    .filter((entry) => existsSync(entry.absPath));
}

function runTsc(entry) {
  return new Promise((resolveRun) => {
    const child = spawn(process.execPath, [tscBin, '--noEmit', '-p', entry.absPath], {
      cwd: webDir,
      stdio: ['ignore', 'pipe', 'pipe'],
    });
    let output = '';
    child.stdout.on('data', (chunk) => {
      output += chunk.toString();
    });
    child.stderr.on('data', (chunk) => {
      output += chunk.toString();
    });
    child.on('error', (err) => {
      resolveRun({ ...entry, code: 1, output: err.message });
    });
    child.on('close', (code) => {
      resolveRun({ ...entry, code: code ?? 1, output });
    });
  });
}

async function main() {
  if (!existsSync(tscBin)) {
    console.error(`typecheck-e2e-suites: local TypeScript compiler not found at ${tscBin}`);
    process.exit(1);
  }
  const configs = discoverSuiteConfigs();
  if (configs.length === 0) {
    console.error(`typecheck-e2e-suites: no e2e/*/tsconfig.json files found under ${e2eDir}`);
    process.exit(1);
  }

  const parsed = Number.parseInt(process.env.TYPECHECK_CONCURRENCY ?? '2', 10);
  const concurrency = Number.isFinite(parsed) && parsed > 0 ? parsed : 2;

  const results = new Array(configs.length);
  let nextIndex = 0;

  async function worker() {
    while (true) {
      const idx = nextIndex++;
      if (idx >= configs.length) return;
      results[idx] = await runTsc(configs[idx]);
    }
  }

  await Promise.all(Array.from({ length: Math.min(concurrency, configs.length) }, () => worker()));

  const failures = results.filter((r) => r.code !== 0);
  if (failures.length > 0) {
    for (const fail of failures) {
      console.error(`\n--- ${fail.relPath} (exit ${fail.code}) ---`);
      if (fail.output.trim()) console.error(fail.output.trimEnd());
    }
    console.error(
      `\ntypecheck:e2e-suites: FAILED (${failures.length}/${configs.length} suites had type errors)`
    );
    process.exit(1);
  }

  console.log(`typecheck:e2e-suites: OK (${configs.length} suites)`);
}

main().catch((err) => {
  console.error(`typecheck-e2e-suites: ${err instanceof Error ? err.message : String(err)}`);
  process.exit(1);
});
