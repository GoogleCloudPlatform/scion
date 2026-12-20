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
  DEFAULT_CHAT_MEMBERS_PREF,
  LEGACY_PARTICIPANTS_FILTER_STORAGE_KEY,
  MEMBERS_PREF_STORAGE_KEY,
  legacyParticipantsFilterStorageKey,
  loadChatMembersPref,
  membersPrefStorageKey,
  saveChatMembersPref,
} from './chat-members-pref.js';

describe('chat-members-pref', () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    vi.restoreAllMocks();
    localStorage.clear();
  });

  it('returns defaults when nothing is stored', () => {
    expect(loadChatMembersPref('u1')).toEqual(DEFAULT_CHAT_MEMBERS_PREF);
    expect(loadChatMembersPref('')).toEqual(DEFAULT_CHAT_MEMBERS_PREF);
  });

  it('stores both sort and showOnlyParticipants under one per-user key and merges patches', () => {
    expect(membersPrefStorageKey('u1')).toBe(`${MEMBERS_PREF_STORAGE_KEY}:u1`);
    expect(membersPrefStorageKey('')).toBe(MEMBERS_PREF_STORAGE_KEY);

    saveChatMembersPref('u1', { sort: 'activity' });
    expect(loadChatMembersPref('u1')).toEqual({
      sort: 'activity',
      showOnlyParticipants: false,
    });

    saveChatMembersPref('u1', { showOnlyParticipants: true });
    expect(loadChatMembersPref('u1')).toEqual({
      sort: 'activity',
      showOnlyParticipants: true,
    });
    expect(JSON.parse(localStorage.getItem(membersPrefStorageKey('u1')) ?? '{}')).toEqual({
      sort: 'activity',
      showOnlyParticipants: true,
    });

    saveChatMembersPref('u1', { sort: 'alpha' });
    expect(loadChatMembersPref('u1')).toEqual({
      sort: 'alpha',
      showOnlyParticipants: true,
    });
  });

  it('keeps preferences isolated per user', () => {
    saveChatMembersPref('u1', { sort: 'activity', showOnlyParticipants: true });

    expect(loadChatMembersPref('u2')).toEqual(DEFAULT_CHAT_MEMBERS_PREF);
    expect(loadChatMembersPref('')).toEqual(DEFAULT_CHAT_MEMBERS_PREF);

    saveChatMembersPref('u2', { sort: 'alpha', showOnlyParticipants: false });
    expect(loadChatMembersPref('u1')).toEqual({
      sort: 'activity',
      showOnlyParticipants: true,
    });
  });

  it('ignores legacy per-conversation entries on read and drops the old key on first write', () => {
    const legacyKey = legacyParticipantsFilterStorageKey('u1');
    expect(legacyKey).toBe(`${LEGACY_PARTICIPANTS_FILTER_STORAGE_KEY}:u1`);
    localStorage.setItem(legacyKey, JSON.stringify(['project:p1:topic:general']));
    localStorage.setItem(
      legacyParticipantsFilterStorageKey('u2'),
      JSON.stringify(['project:p1:topic:general'])
    );

    // Reading ignores the old key and leaves it untouched.
    expect(loadChatMembersPref('u1')).toEqual(DEFAULT_CHAT_MEMBERS_PREF);
    expect(localStorage.getItem(legacyKey)).not.toBeNull();

    // First write for u1 drops u1's legacy key only, leaving u2's intact.
    saveChatMembersPref('u1', { sort: 'activity' });
    expect(localStorage.getItem(legacyKey)).toBeNull();
    expect(localStorage.getItem(legacyParticipantsFilterStorageKey('u2'))).not.toBeNull();
  });

  it('handles corrupt JSON, wrong shapes, and invalid field values gracefully', () => {
    const key = membersPrefStorageKey('u1');

    localStorage.setItem(key, '{not valid json');
    expect(loadChatMembersPref('u1')).toEqual(DEFAULT_CHAT_MEMBERS_PREF);

    localStorage.setItem(key, JSON.stringify(['alpha', true]));
    expect(loadChatMembersPref('u1')).toEqual(DEFAULT_CHAT_MEMBERS_PREF);

    localStorage.setItem(key, JSON.stringify('activity'));
    expect(loadChatMembersPref('u1')).toEqual(DEFAULT_CHAT_MEMBERS_PREF);

    localStorage.setItem(key, JSON.stringify(null));
    expect(loadChatMembersPref('u1')).toEqual(DEFAULT_CHAT_MEMBERS_PREF);

    // Valid field preserved while invalid sibling field falls back to default.
    localStorage.setItem(key, JSON.stringify({ sort: 'bogus', showOnlyParticipants: true }));
    expect(loadChatMembersPref('u1')).toEqual({
      sort: 'alpha',
      showOnlyParticipants: true,
    });

    localStorage.setItem(key, JSON.stringify({ sort: 'activity', showOnlyParticipants: 'yes' }));
    expect(loadChatMembersPref('u1')).toEqual({
      sort: 'activity',
      showOnlyParticipants: false,
    });
  });

  it('swallows storage errors on read and write', () => {
    vi.spyOn(localStorage, 'getItem').mockImplementation(() => {
      throw new Error('storage unavailable');
    });
    vi.spyOn(localStorage, 'setItem').mockImplementation(() => {
      throw new Error('quota exceeded');
    });

    expect(loadChatMembersPref('u1')).toEqual(DEFAULT_CHAT_MEMBERS_PREF);
    expect(() =>
      saveChatMembersPref('u1', { sort: 'activity', showOnlyParticipants: true })
    ).not.toThrow();
  });
});
