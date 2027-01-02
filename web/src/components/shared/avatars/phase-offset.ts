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
 * Compute a deterministic non-negative CSS animation-delay in seconds within
 * `[0, periodSeconds)` using 32-bit FNV-1a so multiple agents in the same
 * rail blink and bounce independently while always starting from the neutral,
 * centered pose.
 */
export function computePhaseOffset(seed: string, periodSeconds = 5.2): number {
  if (!seed || periodSeconds <= 0) {
    return 0;
  }
  let hash = 0x811c9dc5;
  for (let i = 0; i < seed.length; i++) {
    hash ^= seed.charCodeAt(i);
    hash = Math.imul(hash, 0x01000193);
  }
  const fraction = (hash >>> 0) / 0x100000000;
  return Number((fraction * periodSeconds).toFixed(3));
}
