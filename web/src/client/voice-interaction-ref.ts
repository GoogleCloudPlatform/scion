/**
 * @license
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
 * Content-free interaction references for Live activity cards. A reference is
 * an opaque Hub-issued string (turn_ref `vt-…`, reply_ref `vr-…`) used only to
 * find the matching log lines; it never grants access. Each card uses exactly
 * its own source reference and never borrows one from a neighbouring item.
 */

const SUFFIX_LEN = 6;
const MAX_REF_LEN = 128;
const REF_PATTERN = /^[A-Za-z0-9_.:-]+$/;

/** Returns the reference when it is a well-formed opaque string, else undefined. */
export function validInteractionRef(ref: unknown): string | undefined {
  if (typeof ref !== 'string') return undefined;
  if (ref.length === 0 || ref.length > MAX_REF_LEN || !REF_PATTERN.test(ref)) return undefined;
  return ref;
}

/** Short display suffix of a complete reference (the tail, which carries the entropy). */
export function interactionRefSuffix(ref: string): string {
  return ref.length <= SUFFIX_LEN ? ref : ref.slice(-SUFFIX_LEN);
}

/** Reference of a reply card: always its own reply_ref, never a turn or play ref. */
export function replyInteractionRef(card: { reply_ref?: string }): string | undefined {
  return validInteractionRef(card.reply_ref);
}
