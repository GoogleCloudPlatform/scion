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
import type {
  VoiceDispatchGroupItem,
  VoiceFeedItem,
  VoiceStandaloneTurnItem,
} from './voice-feed.js';
import {
  classifyFeedItem,
  clearedHistoryStorageKey,
  historyReceiptTokens,
  loadClearedHistoryReceipts,
  projectFeedPresentation,
  saveClearedHistoryReceipts,
} from './voice-feed-classify.js';
import type { AnswerSourceMessage } from './voice-protocol.js';

function turn(extra: Partial<VoiceStandaloneTurnItem> = {}): VoiceStandaloneTurnItem {
  return {
    kind: 'standalone_turn',
    id: 'turn:u1',
    captions: [],
    sortTimestampMs: 1,
    sortOrderSeq: 1,
    ...extra,
  };
}

function dispatch(extra: Partial<VoiceDispatchGroupItem> = {}): VoiceDispatchGroupItem {
  return {
    kind: 'dispatch',
    id: 'req_1',
    source: 'live',
    outcome: 'accepted',
    requestId: 'req_1',
    recipient: 'alpha',
    captions: [],
    replies: [],
    sortTimestampMs: 1,
    sortOrderSeq: 1,
    ...extra,
  };
}

function hydratedDispatch(extra: Partial<VoiceDispatchGroupItem> = {}): VoiceDispatchGroupItem {
  return {
    kind: 'dispatch',
    id: 'parent:msg_1',
    source: 'hydrated',
    outcome: 'accepted',
    messageId: 'msg_1',
    recipient: 'alpha',
    captions: [],
    replies: [],
    sortTimestampMs: 1,
    sortOrderSeq: -1,
    ...extra,
  };
}

function answer(
  extra: Partial<AnswerSourceMessage> = {}
): NonNullable<VoiceStandaloneTurnItem['answer']> {
  return {
    utteranceId: 'u1',
    checkingVisible: false,
    receivedAtMs: 1,
    orderSeq: 1,
    message: {
      v: 1,
      type: 'answer.source',
      epoch: 1,
      utterance_id: 'u1',
      state: 'verified',
      ...extra,
    },
  };
}

describe('classifyFeedItem', () => {
  it('keeps ordinary turns as captions', () => {
    expect(classifyFeedItem(turn())).toBe('caption');
    expect(classifyFeedItem(turn({ outcomeKind: 'direct_answer' }))).toBe('caption');
    expect(classifyFeedItem(turn({ outcomeKind: 'limitation' }))).toBe('caption');
  });

  it('keeps a plain verified answer record without sources as a caption', () => {
    expect(classifyFeedItem(turn({ answer: answer() }))).toBe('caption');
  });

  it('keeps source-bearing, pending, withheld and uncertain turns as cards', () => {
    const source = { label: 'Reply', kind: 'reply' } as never;
    expect(classifyFeedItem(turn({ answer: answer({ sources: [source] }) }))).toBe('card');
    expect(classifyFeedItem(turn({ answer: answer({ state: 'checking' }) }))).toBe('card');
    expect(classifyFeedItem(turn({ answer: answer({ state: 'unverified_fallback' }) }))).toBe(
      'card'
    );
    expect(classifyFeedItem(turn({ answer: answer({ state: 'access_changed' }) }))).toBe('card');
    expect(classifyFeedItem(turn({ outcomeKind: 'clarification' }))).toBe('card');
    expect(classifyFeedItem(turn({ outcomeKind: 'unverifiable' }))).toBe('card');
  });

  it('routes clean live and hydrated accepted receipts to history, keeping uncertain items as cards', () => {
    expect(classifyFeedItem(dispatch())).toBe('history');
    expect(classifyFeedItem(hydratedDispatch())).toBe('history');
    expect(classifyFeedItem(dispatch({ outcome: 'unknown' }))).toBe('card');
    expect(classifyFeedItem(dispatch({ outcome: 'ambiguous' }))).toBe('card');
    // Hydrated without messageId lacks identity to prove it is routine.
    const { messageId: _omitMsg, ...hydratedNoMsg } = hydratedDispatch({ id: 'parent:missing' });
    expect(classifyFeedItem(hydratedNoMsg)).toBe('card');
    // Live without requestId stays a card.
    const { requestId: _omit, ...noRequest } = dispatch();
    expect(classifyFeedItem(noRequest)).toBe('card');
    // Hydrated or live with warning or replies stays a card.
    expect(
      classifyFeedItem(
        dispatch({
          warning: { requestId: 'req_1', stage: 'speech_synthesis', message: 'x', committed: true },
        })
      )
    ).toBe('card');
    expect(
      classifyFeedItem(
        hydratedDispatch({
          id: 'parent:msg_2',
          messageId: 'msg_2',
          warning: { requestId: 'req_2', stage: 'speech_synthesis', message: 'x', committed: true },
        })
      )
    ).toBe('card');
  });
});

describe('projectFeedPresentation', () => {
  it('splits items and never merges distinct receipt ids', () => {
    const items: VoiceFeedItem[] = [
      turn({ id: 'turn:a' }),
      dispatch({ id: 'req_2', requestId: 'req_2', messageId: 'msg_2' }),
      dispatch({ id: 'req_1', requestId: 'req_1', messageId: 'msg_1' }),
      hydratedDispatch({ id: 'parent:msg_old', messageId: 'msg_old' }),
      dispatch({ id: 'req_3', requestId: 'req_3', outcome: 'ambiguous' }),
    ];
    const p = projectFeedPresentation(items);
    expect(p.captionTurns.map((t) => t.id)).toEqual(['turn:a']);
    expect(p.historyEntries.map((e) => e.key)).toEqual(['req_2', 'req_1', 'parent:msg_old']);
    expect(p.historyEntries.map((e) => e.requestId)).toEqual(['req_2', 'req_1', undefined]);
    expect(p.cardItems.map((i) => i.id)).toEqual(['req_3']);
  });

  it('filters cleared history receipts without hiding warnings, cards, or future receipts', () => {
    const liveCleared = dispatch({ id: 'req_1', requestId: 'req_1', messageId: 'msg_1' });
    const cleared = new Set(historyReceiptTokens(liveCleared));
    const items: VoiceFeedItem[] = [
      liveCleared,
      // Same dispatch returning as hydrated after reload stays hidden via msg:msg_1.
      hydratedDispatch({ id: 'parent:msg_1', messageId: 'msg_1' }),
      // Future receipt is not hidden.
      dispatch({ id: 'req_future', requestId: 'req_future', messageId: 'msg_future' }),
      // Warning on a previously cleared receipt still surfaces as a card.
      dispatch({
        id: 'req_1',
        requestId: 'req_1',
        messageId: 'msg_1',
        warning: {
          requestId: 'req_1',
          stage: 'speech_synthesis',
          message: 'fail',
          committed: true,
        },
      }),
      // Ambiguous card is never hidden.
      dispatch({ id: 'req_ambig', requestId: 'req_ambig', outcome: 'ambiguous' }),
    ];
    const p = projectFeedPresentation(items, cleared);
    expect(p.historyEntries.map((e) => e.key)).toEqual(['req_future']);
    expect(p.cardItems.map((i) => i.id)).toEqual(['req_1', 'req_ambig']);
  });
});

describe('cleared history localStorage persistence', () => {
  class MemoryStorage implements Storage {
    private data = new Map<string, string>();
    get length(): number {
      return this.data.size;
    }
    clear(): void {
      this.data.clear();
    }
    getItem(key: string): string | null {
      return this.data.get(key) ?? null;
    }
    key(index: number): string | null {
      return [...this.data.keys()][index] ?? null;
    }
    removeItem(key: string): void {
      this.data.delete(key);
    }
    setItem(key: string, value: string): void {
      this.data.set(key, value);
    }
  }

  it('scopes storage strictly by Hub origin and signed-in user id', () => {
    const store = new MemoryStorage();
    expect(clearedHistoryStorageKey('https://hub-a.example', null)).toBeNull();
    expect(clearedHistoryStorageKey('', 'user-a')).toBeNull();

    saveClearedHistoryReceipts(
      'https://hub-a.example',
      'user-a',
      new Set(['msg:1', 'req:1']),
      store
    );
    saveClearedHistoryReceipts('https://hub-a.example', 'user-b', new Set(['msg:2']), store);
    saveClearedHistoryReceipts('https://hub-b.example', 'user-a', new Set(['msg:3']), store);

    expect([...loadClearedHistoryReceipts('https://hub-a.example', 'user-a', store)]).toEqual([
      'msg:1',
      'req:1',
    ]);
    expect([...loadClearedHistoryReceipts('https://hub-a.example', 'user-b', store)]).toEqual([
      'msg:2',
    ]);
    expect([...loadClearedHistoryReceipts('https://hub-b.example', 'user-a', store)]).toEqual([
      'msg:3',
    ]);
  });

  it('persists opaque receipt tokens only and ignores invalid or corrupt payloads', () => {
    const store = new MemoryStorage();
    saveClearedHistoryReceipts(
      'https://hub-a.example',
      'user-a',
      new Set(['msg:valid_1', 'req:valid_2', 'body:sensitive prompt text', 'msg:has space']),
      store
    );
    const key = clearedHistoryStorageKey('https://hub-a.example', 'user-a')!;
    const raw = store.getItem(key)!;
    expect(raw).not.toContain('sensitive');
    expect(raw).not.toContain('has space');
    expect([...loadClearedHistoryReceipts('https://hub-a.example', 'user-a', store)]).toEqual([
      'msg:valid_1',
      'req:valid_2',
    ]);

    store.setItem(key, '{bad json');
    expect(loadClearedHistoryReceipts('https://hub-a.example', 'user-a', store).size).toBe(0);
  });
});
