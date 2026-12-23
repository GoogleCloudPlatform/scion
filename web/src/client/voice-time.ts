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
 * Listener-time phrases for Voice Mode answer sources ("today at 14:10").
 * All rendering goes through utils/time.ts so the listener's display zone
 * applies; the zone is never guessed here.
 */

import { formatInstant, formatInstantWithZone } from '../utils/time.js';

const DAY_MS = 24 * 60 * 60 * 1000;

/** "today at 14:10", "yesterday at 14:10", or "Dec 20, 14:10" in the display zone. */
export function formatSourceTime(iso: string, now: Date = new Date()): string {
  const time = formatInstant(iso, 'time');
  if (!time) return '';
  const day = formatInstant(iso, 'date');
  if (day === formatInstant(now.toISOString(), 'date')) return `today at ${time}`;
  if (day === formatInstant(new Date(now.getTime() - DAY_MS).toISOString(), 'date')) {
    return `yesterday at ${time}`;
  }
  return formatInstant(iso, 'datetime');
}

/** Exact, zone-labelled time for the card (e.g. "Dec 22, 2026, 14:10 (America/New_York)"). */
export function formatSourceExactTime(iso: string): string {
  return formatInstantWithZone(iso, 'datetime-full');
}
