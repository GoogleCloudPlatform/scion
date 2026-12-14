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
 * Seams and zero-flag-text guards for the `agent_lifecycle` trigger provider:
 * 1. Neutral trigger UI files must never contain quoted `'agent_lifecycle'` literals.
 * 2. No file under `web/src/` may contain experiment-flag names for lifecycle triggers.
 */

import { readdirSync, readFileSync, statSync } from 'node:fs';
import { dirname, relative, resolve, sep } from 'node:path';
import { fileURLToPath } from 'node:url';
import { describe, it, expect } from 'vitest';

const __dirname = dirname(fileURLToPath(import.meta.url));
const WEB_SRC = resolve(__dirname, '../../..');

const GENERIC_TRIGGER_FILES = [
  'components/triggers/trigger-list.ts',
  'components/triggers/where-editor.ts',
  'components/triggers/action-editor.ts',
  'components/triggers/trigger-fire-list.ts',
  'components/triggers/trigger-event-list.ts',
  'components/pages/project-triggers.ts',
  'components/triggers/source-extensions.ts',
  'components/triggers/source-providers.ts',
] as const;

function collectSourceFiles(dir: string): string[] {
  const out: string[] = [];
  for (const entry of readdirSync(dir)) {
    const full = resolve(dir, entry);
    const st = statSync(full);
    if (st.isDirectory()) {
      out.push(...collectSourceFiles(full));
    } else if (/\.(ts|js|json|css)$/.test(entry)) {
      out.push(full);
    }
  }
  return out;
}

describe('Generic trigger files contain no quoted agent_lifecycle literals', () => {
  for (const relPath of GENERIC_TRIGGER_FILES) {
    const absPath = resolve(WEB_SRC, relPath);
    const normalizedRel = relative(WEB_SRC, absPath).split(sep).join('/');
    it(`${normalizedRel} contains no quoted 'agent_lifecycle' literal`, () => {
      const content = readFileSync(absPath, 'utf8');
      expect(content).not.toMatch(/['"`]agent_lifecycle['"`]/);
    });
  }
});

describe('Zero lifecycle experiment-flag text anywhere in web/src', () => {
  const forbiddenFlagRe = new RegExp('lifecycle' + '_triggers|lifecycle' + 'Triggers', 'i');

  it('no file under web/src contains lifecycle trigger experiment flag identifiers', () => {
    const offenders: string[] = [];
    for (const file of collectSourceFiles(WEB_SRC)) {
      const content = readFileSync(file, 'utf8');
      if (forbiddenFlagRe.test(content)) {
        offenders.push(relative(WEB_SRC, file).split(sep).join('/'));
      }
    }
    expect(offenders).toEqual([]);
  });
});
