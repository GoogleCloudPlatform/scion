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
  NO_RECIPIENT_NOTICE_WINDOW_MS,
  clearNoRecipientNoticeState,
  evaluateNoRecipientNotice,
  isAgentTargetedMessage,
  loadNoRecipientNoticeState,
  noRecipientNoticeStorageKey,
  saveNoRecipientNoticeState,
  type NoRecipientNoticeCandidate,
} from './no-recipient-notice.js';

const BASE_MS = Date.parse('2026-06-01T12:00:00.000Z');

function atMinute(minutes: number): string {
  return new Date(BASE_MS + minutes * 60 * 1000).toISOString();
}

function makeMsg(
  id: string,
  minute: number,
  overrides: Partial<NoRecipientNoticeCandidate> = {}
): NoRecipientNoticeCandidate {
  return {
    id,
    senderId: 'user-1',
    type: 'chat',
    createdAt: atMinute(minute),
    dispatchState: 'no_recipient',
    recipient: '',
    ...overrides,
  };
}

describe('no-recipient-notice', () => {
  beforeEach(() => {
    localStorage.clear();
  });

  afterEach(() => {
    localStorage.clear();
    vi.restoreAllMocks();
  });

  it('shows the inline notice on the first unmentioned message and suppresses subsequent ones within the window', () => {
    const m1 = makeMsg('m1', 0);
    const first = evaluateNoRecipientNotice({
      messages: [m1],
      targetMessageId: 'm1',
      currentUserId: 'user-1',
    });
    expect(first.suppressed).toBe(false);
    expect(first.nextState).toEqual({ shownAtMs: BASE_MS, shownMessageId: 'm1' });
    expect(first.hasSettledOwnMessages).toBe(true);

    const m2 = makeMsg('m2', 5);
    const second = evaluateNoRecipientNotice({
      messages: [m1, m2],
      targetMessageId: 'm2',
      currentUserId: 'user-1',
    });
    expect(second.suppressed).toBe(true);
    // Anchor remains at m1 (non-sliding window).
    expect(second.nextState).toEqual({ shownAtMs: BASE_MS, shownMessageId: 'm1' });

    const m3 = makeMsg('m3', 29);
    const third = evaluateNoRecipientNotice({
      messages: [m1, m2, m3],
      targetMessageId: 'm3',
      currentUserId: 'user-1',
    });
    expect(third.suppressed).toBe(true);
    expect(third.nextState).toEqual({ shownAtMs: BASE_MS, shownMessageId: 'm1' });
  });

  it('shows the inline notice again once the window expires and anchors a new window', () => {
    const windowMinutes = NO_RECIPIENT_NOTICE_WINDOW_MS / (60 * 1000);
    const m1 = makeMsg('m1', 0);
    const m2 = makeMsg('m2', 10);
    const m3 = makeMsg('m3', windowMinutes);
    const m4 = makeMsg('m4', windowMinutes + 5);

    const afterExpiry = evaluateNoRecipientNotice({
      messages: [m1, m2, m3],
      targetMessageId: 'm3',
      currentUserId: 'user-1',
    });
    expect(afterExpiry.suppressed).toBe(false);
    expect(afterExpiry.nextState).toEqual({
      shownAtMs: BASE_MS + NO_RECIPIENT_NOTICE_WINDOW_MS,
      shownMessageId: 'm3',
    });

    const withinNewWindow = evaluateNoRecipientNotice({
      messages: [m1, m2, m3, m4],
      targetMessageId: 'm4',
      currentUserId: 'user-1',
    });
    expect(withinNewWindow.suppressed).toBe(true);
    expect(withinNewWindow.nextState?.shownMessageId).toBe('m3');
  });

  it('resets the suppression window when the user mentions/targets an agent', () => {
    const m1 = makeMsg('m1', 0);
    const m2 = makeMsg('m2', 5, { dispatchState: 'dispatched', recipient: 'agent:coder' });
    const m3 = makeMsg('m3', 8);

    const afterAgent = evaluateNoRecipientNotice({
      messages: [m1, m2],
      targetMessageId: 'm2',
      currentUserId: 'user-1',
    });
    expect(afterAgent.suppressed).toBe(false);
    expect(afterAgent.nextState).toBeNull();

    const afterReset = evaluateNoRecipientNotice({
      messages: [m1, m2, m3],
      targetMessageId: 'm3',
      currentUserId: 'user-1',
    });
    expect(afterReset.suppressed).toBe(false);
    expect(afterReset.nextState).toEqual({
      shownAtMs: BASE_MS + 8 * 60 * 1000,
      shownMessageId: 'm3',
    });
  });

  it('recognizes all settled agent dispatch states and agent recipients as resetting, but not unsettled pending sends', () => {
    for (const state of [
      'dispatched',
      'delivered',
      'deferred',
      'not_applicable',
      'failed',
      'partial',
      'waking',
      'resuming',
    ]) {
      expect(isAgentTargetedMessage(makeMsg('m', 0, { dispatchState: state }))).toBe(true);
    }
    expect(
      isAgentTargetedMessage(makeMsg('m', 0, { dispatchState: 'pending', recipient: 'agent:dev' }))
    ).toBe(true);
    expect(
      isAgentTargetedMessage(makeMsg('m', 0, { dispatchState: 'pending', recipient: '' }))
    ).toBe(false);
    expect(
      isAgentTargetedMessage(
        makeMsg('m', 0, { dispatchState: 'no_recipient', recipient: 'agent:dev' })
      )
    ).toBe(false);
  });

  it('scopes evaluation per user so other users in the same conversation are independent', () => {
    const alice1 = makeMsg('a1', 0, { senderId: 'user-alice' });
    const bob1 = makeMsg('b1', 2, { senderId: 'user-bob' });
    const alice2 = makeMsg('a2', 4, { senderId: 'user-alice' });
    const bobAgent = makeMsg('b2', 5, {
      senderId: 'user-bob',
      dispatchState: 'delivered',
      recipient: 'agent:coder',
    });
    const alice3 = makeMsg('a3', 6, { senderId: 'user-alice' });

    // Bob's first message shows the notice even though Alice already posted one.
    expect(
      evaluateNoRecipientNotice({
        messages: [alice1, bob1],
        targetMessageId: 'b1',
        currentUserId: 'user-bob',
      }).suppressed
    ).toBe(false);

    // Bob mentioning an agent does not reset Alice's suppression window.
    expect(
      evaluateNoRecipientNotice({
        messages: [alice1, bob1, alice2, bobAgent, alice3],
        targetMessageId: 'a3',
        currentUserId: 'user-alice',
      }).suppressed
    ).toBe(true);
  });

  it('does not self-suppress the opening message on re-render when priorState matches it', () => {
    const m1 = makeMsg('m1', 0);
    const evalResult = evaluateNoRecipientNotice({
      messages: [m1],
      targetMessageId: 'm1',
      currentUserId: 'user-1',
      priorState: { shownAtMs: BASE_MS, shownMessageId: 'm1' },
    });
    expect(evalResult.suppressed).toBe(false);
    expect(evalResult.nextState).toEqual({ shownAtMs: BASE_MS, shownMessageId: 'm1' });
  });

  it('uses priorState when the opening message was paginated out of the loaded buffer', () => {
    const m2 = makeMsg('m2', 10);
    const suppressed = evaluateNoRecipientNotice({
      messages: [m2],
      targetMessageId: 'm2',
      currentUserId: 'user-1',
      priorState: { shownAtMs: BASE_MS, shownMessageId: 'm1-paginated-out' },
    });
    expect(suppressed.suppressed).toBe(true);
    expect(suppressed.nextState).toEqual({
      shownAtMs: BASE_MS,
      shownMessageId: 'm1-paginated-out',
    });

    const m3 = makeMsg('m3', 35);
    const expired = evaluateNoRecipientNotice({
      messages: [m3],
      targetMessageId: 'm3',
      currentUserId: 'user-1',
      priorState: { shownAtMs: BASE_MS, shownMessageId: 'm1-paginated-out' },
    });
    expect(expired.suppressed).toBe(false);
    expect(expired.nextState).toEqual({
      shownAtMs: BASE_MS + 35 * 60 * 1000,
      shownMessageId: 'm3',
    });
  });

  it('persists and scopes localStorage entries independently per user and conversation', () => {
    saveNoRecipientNoticeState('user-a', 'conv-1', { shownAtMs: BASE_MS, shownMessageId: 'm1' });
    saveNoRecipientNoticeState('user-a', 'conv-2', {
      shownAtMs: BASE_MS + 60_000,
      shownMessageId: 'm2',
    });
    saveNoRecipientNoticeState('user-b', 'conv-1', {
      shownAtMs: BASE_MS + 120_000,
      shownMessageId: 'm3',
    });

    expect(loadNoRecipientNoticeState('user-a', 'conv-1')).toEqual({
      shownAtMs: BASE_MS,
      shownMessageId: 'm1',
    });
    expect(loadNoRecipientNoticeState('user-a', 'conv-2')).toEqual({
      shownAtMs: BASE_MS + 60_000,
      shownMessageId: 'm2',
    });
    expect(loadNoRecipientNoticeState('user-b', 'conv-1')).toEqual({
      shownAtMs: BASE_MS + 120_000,
      shownMessageId: 'm3',
    });
    expect(loadNoRecipientNoticeState('user-b', 'conv-2')).toBeNull();

    // Clearing one (user, conversation) leaves others intact.
    clearNoRecipientNoticeState('user-a', 'conv-1');
    expect(loadNoRecipientNoticeState('user-a', 'conv-1')).toBeNull();
    expect(loadNoRecipientNoticeState('user-a', 'conv-2')?.shownMessageId).toBe('m2');
    expect(loadNoRecipientNoticeState('user-b', 'conv-1')?.shownMessageId).toBe('m3');
  });

  it('handles corrupt localStorage values and storage errors gracefully', () => {
    const key = noRecipientNoticeStorageKey('user-a', 'conv:1');
    localStorage.setItem(key, '{not-json');
    expect(loadNoRecipientNoticeState('user-a', 'conv:1')).toBeNull();

    localStorage.setItem(key, JSON.stringify({ shownAtMs: 'bad', shownMessageId: '' }));
    expect(loadNoRecipientNoticeState('user-a', 'conv:1')).toBeNull();

    vi.spyOn(Storage.prototype, 'getItem').mockImplementation(() => {
      throw new Error('SecurityError');
    });
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => {
      throw new Error('QuotaExceededError');
    });
    vi.spyOn(Storage.prototype, 'removeItem').mockImplementation(() => {
      throw new Error('SecurityError');
    });

    expect(loadNoRecipientNoticeState('user-a', 'conv:1')).toBeNull();
    expect(() =>
      saveNoRecipientNoticeState('user-a', 'conv:1', { shownAtMs: BASE_MS, shownMessageId: 'm1' })
    ).not.toThrow();
    expect(() => clearNoRecipientNoticeState('user-a', 'conv:1')).not.toThrow();
  });
});
