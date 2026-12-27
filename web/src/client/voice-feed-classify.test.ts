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
import { classifyFeedItem, projectFeedPresentation } from './voice-feed-classify.js';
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

  it('routes only routine accepted live receipts to history', () => {
    expect(classifyFeedItem(dispatch())).toBe('history');
    expect(classifyFeedItem(dispatch({ outcome: 'unknown' }))).toBe('card');
    expect(classifyFeedItem(dispatch({ outcome: 'ambiguous' }))).toBe('card');
    expect(classifyFeedItem(dispatch({ source: 'hydrated' }))).toBe('card');
    const { requestId: _omit, ...noRequest } = dispatch();
    expect(classifyFeedItem(noRequest)).toBe('card');
    expect(
      classifyFeedItem(
        dispatch({
          warning: { requestId: 'req_1', stage: 'speech_synthesis', message: 'x', committed: true },
        })
      )
    ).toBe('card');
  });
});

describe('projectFeedPresentation', () => {
  it('splits items and never merges distinct request ids', () => {
    const items: VoiceFeedItem[] = [
      turn({ id: 'turn:a' }),
      dispatch({ id: 'req_2', requestId: 'req_2' }),
      dispatch({ id: 'req_1', requestId: 'req_1' }),
      dispatch({ id: 'req_3', requestId: 'req_3', outcome: 'ambiguous' }),
    ];
    const p = projectFeedPresentation(items);
    expect(p.captionTurns.map((t) => t.id)).toEqual(['turn:a']);
    expect(p.historyEntries.map((e) => e.requestId)).toEqual(['req_2', 'req_1']);
    expect(p.cardItems.map((i) => i.id)).toEqual(['req_3']);
  });
});
