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
  AGENT_CREATE_TRIGGERS,
  ALL_TRIGGERS,
  DEFAULT_TRIGGERS,
  defaultTriggersHint,
  triggerLabel,
} from './notification-triggers.js';

describe('triggerLabel', () => {
  it("shows WAITING_FOR_INPUT as 'Waiting on Parent' (ptone/scion#3301)", () => {
    expect(triggerLabel('WAITING_FOR_INPUT')).toBe('Waiting on Parent');
  });

  it('labels every selectable trigger', () => {
    expect(ALL_TRIGGERS.map(triggerLabel)).toEqual([
      'Completed',
      'Idle',
      'Waiting on Parent',
      'Limits Exceeded',
      'Stalled',
      'Error',
      'Harness Error',
      'Quota Exhausted',
      'Degenerate Output',
      'Halted',
      'Suspended',
      'Resumed',
      'Deleted',
    ]);
  });

  it('falls back to the raw value for unknown triggers', () => {
    expect(triggerLabel('SOMETHING_NEW')).toBe('SOMETHING_NEW');
  });

  it('falls back to the raw value for inherited object keys', () => {
    expect(triggerLabel('constructor')).toBe('constructor');
    expect(triggerLabel('toString')).toBe('toString');
  });

  it('keeps the API trigger values unchanged and matches the hub actionable defaults', () => {
    // Routine lifecycle triggers (IDLE, SUSPENDED, RESUMED) are opt-in rather
    // than enabled by default (ptone/scion#10832), while remaining selectable
    // in ALL_TRIGGERS.
    expect(DEFAULT_TRIGGERS).toEqual([
      'COMPLETED',
      'WAITING_FOR_INPUT',
      'LIMITS_EXCEEDED',
      'STALLED',
      'ERROR',
      'HARNESS_ERROR',
      'QUOTA_EXHAUSTED',
      'DEGENERATE_OUTPUT',
      'HALTED',
    ]);
    expect(DEFAULT_TRIGGERS).not.toContain('IDLE');
    expect(DEFAULT_TRIGGERS).not.toContain('SUSPENDED');
    expect(DEFAULT_TRIGGERS).not.toContain('RESUMED');
    expect(ALL_TRIGGERS).toContain('IDLE');
    expect(ALL_TRIGGERS).toContain('SUSPENDED');
    expect(ALL_TRIGGERS).toContain('RESUMED');
    expect(triggerLabel('RESUMED')).toBe('Resumed');
    expect(AGENT_CREATE_TRIGGERS).toEqual(DEFAULT_TRIGGERS);
    expect(AGENT_CREATE_TRIGGERS).not.toContain('RESUMED');
  });
});

describe('defaultTriggersHint', () => {
  it('lists the default triggers by display label', () => {
    expect(defaultTriggersHint()).toBe(
      'You will be notified when this agent reaches: Completed, Waiting on Parent, Limits Exceeded, Stalled, Error, Harness Error, Quota Exhausted, Degenerate Output, or Halted.'
    );
  });

  it('handles a single default trigger', () => {
    expect(defaultTriggersHint(['COMPLETED'])).toBe(
      'You will be notified when this agent reaches: Completed.'
    );
  });

  it('joins two default triggers with or', () => {
    expect(defaultTriggersHint(['COMPLETED', 'ERROR'])).toBe(
      'You will be notified when this agent reaches: Completed or Error.'
    );
  });

  it('returns an empty hint with no default triggers', () => {
    expect(defaultTriggersHint([])).toBe('');
  });
});
