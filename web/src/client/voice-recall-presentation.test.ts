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
import type { VoiceCaptionEntry, VoiceStandaloneTurnItem } from './voice-feed.js';
import type { ReplyCardMessage } from './voice-protocol.js';
import {
  classifyReplyCardCaptions,
  classifyStandaloneTurnRead,
  isIdenticalFullRead,
} from './voice-recall-presentation.js';

const caption = (
  speaker: 'user' | 'assistant',
  text: string,
  final = true,
  spanId = 'sp1'
): VoiceCaptionEntry => ({
  epoch: 1,
  spanId,
  speaker,
  text,
  final,
  interrupted: false,
  seq: 1,
});

describe('isIdenticalFullRead', () => {
  it('matches identical text across whitespace and case differences', () => {
    expect(
      isIdenticalFullRead('Line one.\n\nLine two   by three.', 'line one. line two by three.')
    ).toBe(true);
  });

  it('treats summaries or altered wording as distinct', () => {
    expect(
      isIdenticalFullRead(
        'I expect the report to be ready by three, pending review.',
        'The designer expected it by three.'
      )
    ).toBe(false);
  });

  it('matches when only the known attribution prefix differs, while preserving omission disclosures', () => {
    const body = 'We chose teal for the primary accent.';
    expect(
      isIdenticalFullRead(body, 'Designer said: We chose teal for the primary accent.', {
        attribution: { sender: 'designer', project: 'alpha' },
      })
    ).toBe(true);
    expect(
      isIdenticalFullRead(
        body,
        'The designer agent in Alpha replied: "We chose teal for the primary accent."',
        { attribution: { sender: 'designer', project: 'alpha' } }
      )
    ).toBe(true);
    // Omission disclosure is a meaningful difference and MUST NOT be collapsed.
    expect(
      isIdenticalFullRead(
        body,
        'Designer said (omitting the code block): We chose teal for the primary accent.',
        { attribution: { sender: 'designer', project: 'alpha' } }
      )
    ).toBe(false);
  });

  it('matches a streaming prefix only while streaming is active', () => {
    const full = 'I expect the report to be ready by three, pending review.';
    const prefix = 'I expect the report to be';
    expect(isIdenticalFullRead(full, prefix, { streaming: true })).toBe(true);
    expect(isIdenticalFullRead(full, prefix, { streaming: false })).toBe(false);
  });
});

describe('classifyReplyCardCaptions', () => {
  it('uses the source card as visible transcript when full read matches identically', () => {
    const body = 'We chose teal for the primary accent and left the riddle for later.';
    const res = classifyReplyCardCaptions(body, [caption('assistant', body, true)], false);
    expect(res.useSourceAsTranscript).toBe(true);
    expect(res.visibleCaptions).toEqual([]);
  });

  it('keeps distinct spoken content visible when speech differs from the source card', () => {
    const body = 'We chose teal for the primary accent and left the riddle for later.';
    const spoken = 'They chose teal and deferred the riddle.';
    const res = classifyReplyCardCaptions(body, [caption('assistant', spoken, true)], false);
    expect(res.useSourceAsTranscript).toBe(false);
    expect(res.visibleCaptions).toHaveLength(1);
    expect(res.visibleCaptions[0]?.text).toBe(spoken);
  });
});

describe('classifyStandaloneTurnRead', () => {
  const card: ReplyCardMessage = {
    v: 1,
    type: 'reply.card',
    epoch: 1,
    message_id: 'msg_9',
    sender: 'designer',
    project: 'alpha',
    summary: 'I expect the report to be ready by three.',
    arrival_seq: 1,
    playback_state: 'completed',
  };

  const makeTurn = (assistantText: string): VoiceStandaloneTurnItem => ({
    kind: 'standalone_turn',
    id: 'turn:utt_1',
    utteranceId: 'utt_1',
    captions: [
      caption('user', 'Read it all.', true, 'sp_u'),
      caption('assistant', assistantText, true, 'sp_a'),
    ],
    answer: {
      utteranceId: 'utt_1',
      checkingVisible: false,
      receivedAtMs: 1,
      orderSeq: 1,
      message: {
        v: 1,
        type: 'answer.source',
        epoch: 1,
        utterance_id: 'utt_1',
        state: 'verified',
        as_of: '2026-12-22T22:41:00Z',
        sources: [
          {
            ref: 's1',
            kind: 'reply',
            label: 'Designer · Alpha',
            recorded_at: '2026-12-22T22:10:00Z',
            card_ref: { message_id: 'msg_9', kind: 'reply' },
          },
        ],
      },
    },
    sortTimestampMs: 1,
    sortOrderSeq: 1,
  });

  it('returns full_read_in_feed when spoken text matches a visible reply card', () => {
    const res = classifyStandaloneTurnRead(
      makeTurn('I expect the report to be ready by three.'),
      [card],
      false
    );
    expect(res.kind).toBe('full_read_in_feed');
    if (res.kind === 'full_read_in_feed') {
      expect(res.cardMessageId).toBe('msg_9');
    }
  });

  it('returns spoken_summary when spoken text is a summary or card is not in feed', () => {
    expect(
      classifyStandaloneTurnRead(makeTurn('The designer expected it by three.'), [card], false).kind
    ).toBe('spoken_summary');
    expect(
      classifyStandaloneTurnRead(makeTurn('I expect the report to be ready by three.'), [], false)
        .kind
    ).toBe('spoken_summary');
  });

  it('does not classify a non-final streaming prefix as full_read_in_feed when allowStreamingPrefix is false', () => {
    const tealCard: ReplyCardMessage = {
      ...card,
      summary: 'Teal is the choice we made',
    };
    const streamingTurn: VoiceStandaloneTurnItem = {
      ...makeTurn('Teal'),
      captions: [
        caption('user', 'Summarize', true, 'sp_u'),
        caption('assistant', 'Teal', false, 'sp_a'),
      ],
    };
    expect(
      classifyStandaloneTurnRead(streamingTurn, [tealCard], true, { allowStreamingPrefix: false })
        .kind
    ).toBe('spoken_summary');
  });
});
