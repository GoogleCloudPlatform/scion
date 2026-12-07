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
 * Client-side user display name validation and normalization, mirroring
 * Hub `NormalizeUserDisplayName` (`pkg/hub/display_name.go`).
 */

export const USER_DISPLAY_NAME_MAX_RUNES = 128;

export type DisplayNameErrorReason = 'blank' | 'too_long' | 'invalid_char' | 'at_sign';

export type DisplayNameValidationResult =
  | { ok: true; value: string }
  | { ok: false; reason: DisplayNameErrorReason; message: string };

// Reject Unicode Cc (control, including \n/\r/\t), Cf (format/bidi/ZW*/BOM),
// and U+2028 / U+2029 (line/paragraph separators).
const INVALID_DISPLAY_NAME_CHAR_RE = /[\p{Cc}\p{Cf}\u2028\u2029]/u;

export function displayNameErrorMessage(reason: string): string | null {
  switch (reason) {
    case 'blank':
      return 'Display name cannot be blank.';
    case 'too_long':
      return `Display name must be ${USER_DISPLAY_NAME_MAX_RUNES} characters or fewer.`;
    case 'at_sign':
      return "Display name cannot contain '@'.";
    case 'invalid_char':
      return 'Display name cannot contain control, formatting, or line-break characters.';
    default:
      return null;
  }
}

/**
 * Trims Unicode whitespace at both ends, collapses internal whitespace runs to
 * one ASCII space, NFC-normalizes, and validates against Hub display name rules.
 */
export function validateUserDisplayName(raw: string): DisplayNameValidationResult {
  if (INVALID_DISPLAY_NAME_CHAR_RE.test(raw)) {
    return {
      ok: false,
      reason: 'invalid_char',
      message: displayNameErrorMessage('invalid_char')!,
    };
  }
  if (raw.includes('@')) {
    return {
      ok: false,
      reason: 'at_sign',
      message: displayNameErrorMessage('at_sign')!,
    };
  }

  const collapsed = raw.trim().replace(/\s+/gu, ' ');
  if (collapsed === '') {
    return {
      ok: false,
      reason: 'blank',
      message: displayNameErrorMessage('blank')!,
    };
  }

  const normalized = collapsed.normalize('NFC');
  if (Array.from(normalized).length > USER_DISPLAY_NAME_MAX_RUNES) {
    return {
      ok: false,
      reason: 'too_long',
      message: displayNameErrorMessage('too_long')!,
    };
  }

  return { ok: true, value: normalized };
}
