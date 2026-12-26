import { describe, expect, it } from 'vitest';
import {
  interactionRefSuffix,
  replyInteractionRef,
  validInteractionRef,
} from './voice-interaction-ref.js';
import { buildVoiceFeed } from './voice-feed.js';
import type { VoiceCaptionEntry } from './voice-feed.js';

const cap = (spanId: string, utt: string, seq: number, turnRef?: string): VoiceCaptionEntry => ({
  epoch: 1,
  spanId,
  speaker: 'assistant',
  text: 't',
  final: true,
  interrupted: false,
  seq,
  utteranceId: utt,
  ...(turnRef ? { turnRef } : {}),
});

describe('voice interaction refs', () => {
  it('validates opaque refs and rejects malformed values', () => {
    expect(validInteractionRef('vt-abc123')).toBe('vt-abc123');
    for (const bad of [undefined, null, 5, '', 'has space', 'x'.repeat(129), 'a/b']) {
      expect(validInteractionRef(bad)).toBeUndefined();
    }
  });

  it('uses the tail as the short suffix', () => {
    expect(interactionRefSuffix('vt-0123456789abcdef')).toBe('abcdef');
    expect(interactionRefSuffix('abc')).toBe('abc');
  });

  it('replyInteractionRef ignores turn/play refs', () => {
    expect(replyInteractionRef({ reply_ref: 'vr-x1' })).toBe('vr-x1');
    expect(replyInteractionRef({})).toBeUndefined();
  });

  it('feed turn items carry only their own turn_ref', () => {
    const items = buildVoiceFeed({
      receipts: [],
      hydratedParents: {},
      replyCards: [],
      replyMeta: {},
      captions: [cap('a', 'u1', 1, 'vt-stale'), cap('b', 'u2', 2, 'vt-clarify'), cap('c', 'u3', 3)],
      captionMeta: {},
      playbackMessageIds: {},
      receiptWarnings: {},
    });
    const byUtt = Object.fromEntries(
      items.flatMap((i) => (i.kind === 'standalone_turn' ? [[i.utteranceId, i]] : []))
    );
    expect(byUtt['u1']?.interactionRef).toBe('vt-stale');
    expect(byUtt['u2']?.interactionRef).toBe('vt-clarify');
    expect(byUtt['u3']?.interactionRef).toBeUndefined();
  });

  it('dispatch items carry the receipt turn_ref and legacy receipts carry none', () => {
    const rec = (id: string, turn_ref?: string) => ({
      receipt: {
        v: 1 as const,
        type: 'tool.result' as const,
        epoch: 1,
        request_id: id,
        outcome: 'accepted' as const,
        ...(turn_ref ? { turn_ref } : {}),
      },
      receivedAtMs: 1,
      dispatchedAt: '2026-01-01T00:00:00Z',
      orderSeq: 1,
    });
    const items = buildVoiceFeed({
      receipts: [rec('r1', 'vt-one'), rec('r2')],
      hydratedParents: {},
      replyCards: [],
      replyMeta: {},
      captions: [],
      captionMeta: {},
      playbackMessageIds: {},
      receiptWarnings: {},
    });
    const get = (id: string) => items.find((i) => i.id === id);
    expect(
      get('r1') &&
        'interactionRef' in get('r1')! &&
        (get('r1') as { interactionRef?: string }).interactionRef
    ).toBe('vt-one');
    expect((get('r2') as { interactionRef?: string }).interactionRef).toBeUndefined();
  });
});
