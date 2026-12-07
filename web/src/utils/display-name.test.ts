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

import { describe, expect, it } from 'vitest';
import {
  displayNameErrorMessage,
  USER_DISPLAY_NAME_MAX_RUNES,
  validateUserDisplayName,
} from './display-name.js';

describe('validateUserDisplayName', () => {
  it('trims and collapses whitespace runs and NFC-normalizes', () => {
    expect(validateUserDisplayName('  Alice   Smith  ')).toEqual({
      ok: true,
      value: 'Alice Smith',
    });
    expect(validateUserDisplayName('Jose\u0301 Garci\u0301a')).toEqual({
      ok: true,
      value: 'Jos\u00e9 Garc\u00eda',
    });
  });

  it('allows exact 128 runes and rejects 129 runes', () => {
    const exact = 'a'.repeat(USER_DISPLAY_NAME_MAX_RUNES);
    expect(validateUserDisplayName(exact)).toEqual({ ok: true, value: exact });

    const tooLong = 'a'.repeat(USER_DISPLAY_NAME_MAX_RUNES + 1);
    const res = validateUserDisplayName(tooLong);
    expect(res.ok).toBe(false);
    if (!res.ok) {
      expect(res.reason).toBe('too_long');
    }
  });

  it('rejects blank, @, control chars, bidi overrides, and line separators', () => {
    const cases: Array<[string, string]> = [
      ['', 'blank'],
      ['   \u00a0  ', 'blank'],
      ['alice@example.com', 'at_sign'],
      ['Alice\nSmith', 'invalid_char'],
      ['Alice\tSmith', 'invalid_char'],
      ['Alice \u202eSmith', 'invalid_char'],
      ['Alice\u200bSmith', 'invalid_char'],
      ['Alice\u2028Smith', 'invalid_char'],
      ['Alice\u2029Smith', 'invalid_char'],
    ];

    for (const [input, expectedReason] of cases) {
      const res = validateUserDisplayName(input);
      expect(res.ok, `expected "${input}" to fail`).toBe(false);
      if (!res.ok) {
        expect(res.reason).toBe(expectedReason);
        expect(res.message).toBe(displayNameErrorMessage(expectedReason));
      }
    }
  });
});
