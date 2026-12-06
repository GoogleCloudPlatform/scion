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
 * Seams guard (R4-3 arch facts-help ruling):
 * Neutral trigger UI files must never contain quoted `'chat'` / `"chat"` literals.
 */

import { readFileSync } from 'node:fs';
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

describe('Generic trigger files contain no quoted chat source literals (R4-3)', () => {
  for (const relPath of GENERIC_TRIGGER_FILES) {
    const absPath = resolve(WEB_SRC, relPath);
    const normalizedRel = relative(WEB_SRC, absPath).split(sep).join('/');
    it(`${normalizedRel} contains no quoted 'chat' literal`, () => {
      const content = readFileSync(absPath, 'utf8');
      expect(content).not.toMatch(/['"`]chat['"`]/);
    });
  }
});
