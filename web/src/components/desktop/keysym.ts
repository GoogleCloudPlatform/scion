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
 * Maps DOM KeyboardEvent keys/codes to X11 keysyms for RFB 3.8 KeyEvent
 * messages (RFC 6143), matching `pkg/desktop/rfb.go`.
 */

export const KEYSYM_SHIFT_L = 0xffe1;
export const KEYSYM_SHIFT_R = 0xffe2;
export const KEYSYM_CTRL_L = 0xffe3;
export const KEYSYM_CTRL_R = 0xffe4;
export const KEYSYM_META_L = 0xffe7;
export const KEYSYM_META_R = 0xffe8;
export const KEYSYM_ALT_L = 0xffe9;
export const KEYSYM_ALT_R = 0xffea;
export const KEYSYM_SUPER_L = 0xffeb;
export const KEYSYM_SUPER_R = 0xffec;

const SPECIAL_KEY_MAP: Record<string, number> = {
  Backspace: 0xff08,
  Tab: 0xff09,
  Enter: 0xff0d,
  Escape: 0xff1b,
  Delete: 0xffff,
  Home: 0xff50,
  ArrowLeft: 0xff51,
  ArrowUp: 0xff52,
  ArrowRight: 0xff53,
  ArrowDown: 0xff54,
  PageUp: 0xff55,
  PageDown: 0xff56,
  End: 0xff57,
  Insert: 0xff63,
  F1: 0xffbe,
  F2: 0xffbf,
  F3: 0xffc0,
  F4: 0xffc1,
  F5: 0xffc2,
  F6: 0xffc3,
  F7: 0xffc4,
  F8: 0xffc5,
  F9: 0xffc6,
  F10: 0xffc7,
  F11: 0xffc8,
  F12: 0xffc9,
};

/**
 * Converts a DOM KeyboardEvent (or `{ key, code }`) into an X11 keysym, or
 * `null` if the key has no RFB representation.
 */
export function keyboardEventToKeysym(e: Pick<KeyboardEvent, 'key' | 'code'>): number | null {
  if (e.key === 'Shift') {
    return e.code === 'ShiftRight' ? KEYSYM_SHIFT_R : KEYSYM_SHIFT_L;
  }
  if (e.key === 'Control') {
    return e.code === 'ControlRight' ? KEYSYM_CTRL_R : KEYSYM_CTRL_L;
  }
  if (e.key === 'Alt') {
    return e.code === 'AltRight' ? KEYSYM_ALT_R : KEYSYM_ALT_L;
  }
  if (e.key === 'Meta') {
    return e.code === 'MetaRight' ? KEYSYM_META_R : KEYSYM_META_L;
  }
  const special = SPECIAL_KEY_MAP[e.key];
  if (special !== undefined) {
    return special;
  }
  if (e.key.length === 1) {
    const cp = e.key.codePointAt(0);
    if (cp === undefined) return null;
    // Latin-1 printable characters map directly to X11 keysyms (0x0020..0x00FF).
    if (cp >= 0x20 && cp <= 0xff) {
      return cp;
    }
    // Unicode keysyms use 0x01000000 | codepoint per X11 protocol.
    if (cp > 0xff && cp <= 0x10ffff) {
      return 0x01000000 | cp;
    }
  }
  return null;
}
