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

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import {
  PARTICIPANTS_FILTER_STORAGE_KEY,
  loadParticipantsFilterPref,
  participantsFilterStorageKey,
  saveParticipantsFilterPref,
} from './chat-participants-filter-pref.js';

describe('chat-participants-filter-pref', () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    vi.restoreAllMocks();
    localStorage.clear();
  });

  it('defaults to false when nothing is stored', () => {
    expect(loadParticipantsFilterPref('u1', 'project:p1:topic:general')).toBe(false);
    expect(loadParticipantsFilterPref('u1', '')).toBe(false);
  });

  it('persists enabled state per conversation and removes key when last conversation is disabled', () => {
    saveParticipantsFilterPref('u1', 'project:p1:topic:general', true);
    expect(loadParticipantsFilterPref('u1', 'project:p1:topic:general')).toBe(true);
    expect(loadParticipantsFilterPref('u1', 'project:p1:topic:other')).toBe(false);

    saveParticipantsFilterPref('u1', 'project:p1:topic:general', false);
    expect(loadParticipantsFilterPref('u1', 'project:p1:topic:general')).toBe(false);
    expect(localStorage.getItem(participantsFilterStorageKey('u1'))).toBeNull();
  });

  it('isolates preferences across users in the same browser', () => {
    saveParticipantsFilterPref('u1', 'project:p1:topic:general', true);
    expect(loadParticipantsFilterPref('u1', 'project:p1:topic:general')).toBe(true);
    expect(loadParticipantsFilterPref('u2', 'project:p1:topic:general')).toBe(false);
    expect(loadParticipantsFilterPref('', 'project:p1:topic:general')).toBe(false);
    expect(participantsFilterStorageKey('u1')).toBe(`${PARTICIPANTS_FILTER_STORAGE_KEY}:u1`);
  });

  it('evicts the oldest entries when exceeding the cap and refreshes touched entries', () => {
    saveParticipantsFilterPref('u1', 'conv-1', true, 3);
    saveParticipantsFilterPref('u1', 'conv-2', true, 3);
    saveParticipantsFilterPref('u1', 'conv-3', true, 3);
    // Re-enabling conv-1 moves it to the most-recent slot so conv-2 is evicted next.
    saveParticipantsFilterPref('u1', 'conv-1', true, 3);
    saveParticipantsFilterPref('u1', 'conv-4', true, 3);

    expect(loadParticipantsFilterPref('u1', 'conv-2')).toBe(false);
    expect(loadParticipantsFilterPref('u1', 'conv-1')).toBe(true);
    expect(loadParticipantsFilterPref('u1', 'conv-3')).toBe(true);
    expect(loadParticipantsFilterPref('u1', 'conv-4')).toBe(true);
  });

  it('falls back to false on corrupt or non-array stored values', () => {
    const key = participantsFilterStorageKey('u1');
    localStorage.setItem(key, '{not json');
    expect(loadParticipantsFilterPref('u1', 'conv-1')).toBe(false);

    localStorage.setItem(key, '{"conv-1":true}');
    expect(loadParticipantsFilterPref('u1', 'conv-1')).toBe(false);

    localStorage.setItem(key, '[123, null, "", "conv-1"]');
    expect(loadParticipantsFilterPref('u1', 'conv-1')).toBe(true);
  });

  it('swallows storage errors on read and write without throwing', () => {
    vi.spyOn(localStorage, 'getItem').mockImplementation(() => {
      throw new Error('storage unavailable');
    });
    vi.spyOn(localStorage, 'setItem').mockImplementation(() => {
      throw new Error('quota exceeded');
    });

    expect(() => loadParticipantsFilterPref('u1', 'conv-1')).not.toThrow();
    expect(loadParticipantsFilterPref('u1', 'conv-1')).toBe(false);
    expect(() => saveParticipantsFilterPref('u1', 'conv-1', true)).not.toThrow();
  });
});
