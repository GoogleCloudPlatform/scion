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
 * Seams guard (M5 §8 item 6):
 * P6's generic trigger UI files must never contain GitHub-specific identifiers.
 */

import { readFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { describe, it, expect } from 'vitest';

const __dirname = dirname(fileURLToPath(import.meta.url));
const WEB_SRC = resolve(__dirname, '../../..');

const GENERIC_TRIGGER_FILES = [
  'components/triggers/trigger-list.ts',
  'components/triggers/action-editor.ts',
  'components/triggers/trigger-fire-list.ts',
  'components/triggers/trigger-event-list.ts',
  'components/pages/project-triggers.ts',
  'components/triggers/source-extensions.ts',
] as const;

describe('Generic trigger files contain no GitHub identifiers (M5 §8 item 6)', () => {
  for (const relPath of GENERIC_TRIGGER_FILES) {
    it(`${relPath} contains no GitHub identifiers`, () => {
      const content = readFileSync(resolve(WEB_SRC, relPath), 'utf8');
      expect(content).not.toMatch(/github/i);
    });
  }
});
