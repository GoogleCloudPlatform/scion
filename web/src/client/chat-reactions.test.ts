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
import fixture from '../../../pkg/hub/webchat/testdata/reaction_emoji.json';

const apiFetchMock = vi.fn<(path: string, init?: RequestInit) => Promise<Response>>();
const showToastMock = vi.fn();

vi.mock('./api.js', () => ({
  apiFetch: (path: string, init?: RequestInit) => apiFetchMock(path, init),
  extractApiError: async (res: Response, fallback: string): Promise<string> => {
    try {
      const body = (await res.json()) as { error?: { message?: string } };
      return body?.error?.message || fallback;
    } catch {
      return fallback;
    }
  },
}));

vi.mock('../utils/toast.js', () => ({
  showToast: (...args: unknown[]) => showToastMock(...args),
}));

import {
  ChatReactionsStore,
  REACTION_EMOJIS,
  TRIGGER_REACTION_DELAY_MAX_MS,
  TRIGGER_REACTION_DELAY_MIN_MS,
  computeTriggerReactionDelayMs,
  findReactionEmoji,
  formatReactionAriaLabel,
  formatReactionTooltip,
  isTriggerReactionSource,
  type MessageReactions,
} from './chat-reactions.js';

function jsonRes(body: unknown, status = 200): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: () => Promise.resolve(body),
  } as unknown as Response;
}

describe('REACTION_EMOJIS parity with pkg/hub/webchat/reaction_emoji.go', () => {
  it('matches pkg/hub/webchat/testdata/reaction_emoji.json in exact order, glyph, and name', () => {
    const rows = (fixture as { emojis: Array<{ glyph: string; name: string }> }).emojis;
    expect(rows.length).toBe(12);
    expect(REACTION_EMOJIS.map((e) => ({ glyph: e.glyph, name: e.name }))).toEqual(rows);
  });

  it('resolves by canonical glyph or case-insensitive shortcode and rejects invalid tokens', () => {
    expect(findReactionEmoji('👍')).toEqual({ glyph: '👍', name: '+1' });
    expect(findReactionEmoji('+1')).toEqual({ glyph: '👍', name: '+1' });
    expect(findReactionEmoji('HEART')).toEqual({ glyph: '❤️', name: 'heart' });
    expect(findReactionEmoji(':+1:')).toBeUndefined();
    expect(findReactionEmoji('\u2764')).toBeUndefined();
    expect(findReactionEmoji('🔥')).toBeUndefined();
    expect(findReactionEmoji('')).toBeUndefined();
  });
});

describe('formatReactionAriaLabel and formatReactionTooltip', () => {
  it('formats singular/plural aria-labels with and without mine', () => {
    expect(
      formatReactionAriaLabel({ emoji: '👍', name: '+1', count: 3, mine: true, actors: [] })
    ).toBe('👍 3 reactions, including you');
    expect(
      formatReactionAriaLabel({ emoji: '👍', name: '+1', count: 1, mine: true, actors: [] })
    ).toBe('👍 1 reaction, including you');
    expect(
      formatReactionAriaLabel({ emoji: '👀', name: 'eyes', count: 1, mine: false, actors: [] })
    ).toBe('👀 1 reaction');
    expect(
      formatReactionAriaLabel({ emoji: '🚀', name: 'rocket', count: 2, mine: false, actors: [] })
    ).toBe('🚀 2 reactions');
  });

  it('formats tooltip with actor names and overflow suffix', () => {
    expect(
      formatReactionTooltip({
        emoji: '👍',
        name: '+1',
        count: 2,
        actors: [
          { kind: 'user', id: 'u1', name: 'Alice', reactedAt: '2026-12-01T00:00:00Z' },
          { kind: 'user', id: 'u2', name: 'Bob', reactedAt: '2026-12-01T00:01:00Z' },
        ],
      })
    ).toBe('Alice, Bob');

    expect(
      formatReactionTooltip({
        emoji: '👍',
        name: '+1',
        count: 5,
        actors: [
          { kind: 'user', id: 'u1', name: 'Alice', reactedAt: '2026-12-01T00:00:00Z' },
          { kind: 'user', id: 'u2', name: 'Bob', reactedAt: '2026-12-01T00:01:00Z' },
        ],
      })
    ).toBe('Alice, Bob, and 3 others');

    expect(
      formatReactionTooltip({
        emoji: '👍',
        name: '+1',
        count: 2,
        actors: [{ kind: 'user', id: 'u1', name: 'Alice', reactedAt: '2026-12-01T00:00:00Z' }],
      })
    ).toBe('Alice, and 1 other');

    // Caps rendered names at 10 even if more than 10 actors are present.
    const twelveActors = Array.from({ length: 12 }, (_, i) => ({
      kind: 'user',
      id: `u${i + 1}`,
      name: `User${i + 1}`,
      reactedAt: `2026-12-01T00:00:${String(i).padStart(2, '0')}Z`,
    }));
    expect(
      formatReactionTooltip({
        emoji: '👍',
        name: '+1',
        count: 12,
        actors: twelveActors,
      })
    ).toBe('User1, User2, User3, User4, User5, User6, User7, User8, User9, User10, and 2 others');
  });

  it('marks trigger-only reactions with "(auto)" tooltip and ", automated" aria without leaking raw trigger IDs', () => {
    const triggerUuid = '550e8400-e29b-41d4-a716-446655440000';
    const singleTrigger = {
      emoji: '👍',
      name: '+1',
      count: 1,
      mine: false,
      actors: [
        {
          kind: 'agent',
          id: 'a1',
          name: 'agent-alpha',
          reactedAt: '2026-12-01T00:00:00Z',
          source: `trigger:${triggerUuid}`,
        },
      ],
    };

    const tooltip = formatReactionTooltip(singleTrigger);
    const aria = formatReactionAriaLabel(singleTrigger);
    expect(tooltip).toBe('agent-alpha (auto)');
    expect(aria).toBe('👍 1 reaction, automated');
    expect(tooltip).not.toContain('trigger:');
    expect(tooltip).not.toContain(triggerUuid);
    expect(aria).not.toContain('trigger:');
    expect(aria).not.toContain(triggerUuid);

    const twoTriggers = {
      emoji: '🎉',
      name: 'tada',
      count: 2,
      mine: false,
      actors: [
        {
          kind: 'agent',
          id: 'a1',
          name: 'agent-alpha',
          reactedAt: '2026-12-01T00:00:00Z',
          source: `trigger:${triggerUuid}`,
        },
        {
          kind: 'agent',
          id: 'a2',
          name: 'agent-beta',
          reactedAt: '2026-12-01T00:00:01Z',
          source: 'trigger:trig-2',
        },
      ],
    };
    expect(formatReactionTooltip(twoTriggers)).toBe('agent-alpha (auto), agent-beta (auto)');
    expect(formatReactionAriaLabel(twoTriggers)).toBe('🎉 2 reactions, automated');

    // When count exceeds shown actors, unshown actors may be non-automated -> ", includes automated".
    const overflowTrigger = {
      emoji: '👍',
      name: '+1',
      count: 3,
      mine: false,
      actors: singleTrigger.actors,
    };
    expect(formatReactionTooltip(overflowTrigger)).toBe('agent-alpha (auto), and 2 others');
    expect(formatReactionAriaLabel(overflowTrigger)).toBe('👍 3 reactions, includes automated');
  });

  it('marks mixed human and trigger reactions with "(auto)" per trigger actor and ", includes automated" aria', () => {
    const triggerUuid = '9f8c7b6a-1234-4567-89ab-cdef01234567';
    const mixed = {
      emoji: '👍',
      name: '+1',
      count: 2,
      mine: false,
      actors: [
        {
          kind: 'agent',
          id: 'a1',
          name: 'agent-alpha',
          reactedAt: '2026-12-01T00:00:00Z',
          source: `trigger:${triggerUuid}`,
        },
        {
          kind: 'user',
          id: 'u1',
          name: 'Alice',
          reactedAt: '2026-12-01T00:00:01Z',
        },
      ],
    };

    const tooltip = formatReactionTooltip(mixed);
    const aria = formatReactionAriaLabel(mixed);
    expect(tooltip).toBe('agent-alpha (auto), Alice');
    expect(aria).toBe('👍 2 reactions, includes automated');
    expect(tooltip).not.toContain('trigger:');
    expect(tooltip).not.toContain(triggerUuid);
    expect(aria).not.toContain('trigger:');
    expect(aria).not.toContain(triggerUuid);
  });

  it('preserves mine phrasing when a trigger actor is also present', () => {
    const triggerUuid = '11111111-2222-3333-4444-555555555555';
    const mixedMine = {
      emoji: '👍',
      name: '+1',
      count: 2,
      mine: true,
      actors: [
        {
          kind: 'agent',
          id: 'a1',
          name: 'agent-alpha',
          reactedAt: '2026-12-01T00:00:00Z',
          source: `trigger:${triggerUuid}`,
        },
        {
          kind: 'user',
          id: 'u1',
          name: 'Alice',
          reactedAt: '2026-12-01T00:00:01Z',
        },
      ],
    };

    expect(formatReactionTooltip(mixedMine)).toBe('agent-alpha (auto), Alice');
    expect(formatReactionAriaLabel(mixedMine)).toBe(
      '👍 2 reactions, including you, includes automated'
    );
  });

  it('leaves agent self-placed reactions (empty or absent source) unchanged', () => {
    const emptySource = {
      emoji: '👀',
      name: 'eyes',
      count: 1,
      mine: false,
      actors: [
        {
          kind: 'agent',
          id: 'a1',
          name: 'agent-alpha',
          reactedAt: '2026-12-01T00:00:00Z',
          source: '',
        },
      ],
    };
    const absentSource = {
      emoji: '👀',
      name: 'eyes',
      count: 1,
      mine: false,
      actors: [
        {
          kind: 'agent',
          id: 'a1',
          name: 'agent-alpha',
          reactedAt: '2026-12-01T00:00:00Z',
        },
      ],
    };

    expect(formatReactionTooltip(emptySource)).toBe('agent-alpha');
    expect(formatReactionAriaLabel(emptySource)).toBe('👀 1 reaction');
    expect(formatReactionTooltip(absentSource)).toBe('agent-alpha');
    expect(formatReactionAriaLabel(absentSource)).toBe('👀 1 reaction');
  });
});

describe('ChatReactionsStore', () => {
  beforeEach(() => {
    apiFetchMock.mockReset();
    showToastMock.mockReset();
  });

  it('keeps stable object references per message when seeding unchanged revs', () => {
    const store = new ChatReactionsStore();
    const initial: MessageReactions = {
      rev: 2,
      items: [
        {
          emoji: '👍',
          name: '+1',
          count: 1,
          mine: false,
          actors: [{ kind: 'user', id: 'u2', name: 'Bob', reactedAt: '2026-12-01T00:00:00Z' }],
        },
      ],
    };
    expect(store.seedFromMessages([{ id: 'm1', reactions: initial }])).toBe(true);
    const ref1 = store.get('m1');
    expect(ref1).toBe(initial);

    // Re-seeding the same rev or an older rev does not replace the reference.
    expect(store.seedFromMessages([{ id: 'm1', reactions: { ...initial, rev: 2 } }])).toBe(false);
    expect(store.seedFromMessages([{ id: 'm1', reactions: { ...initial, rev: 1 } }])).toBe(false);
    expect(store.get('m1')).toBe(ref1);

    // A newer rev replaces the reference.
    const newer: MessageReactions = { rev: 3, items: [] };
    expect(store.seedFromMessages([{ id: 'm1', reactions: newer }])).toBe(true);
    expect(store.get('m1')).toBe(newer);
  });

  it('optimistically adds via PUT and reconciles with server rev', async () => {
    const store = new ChatReactionsStore();
    let resolveFetch!: (res: Response) => void;
    apiFetchMock.mockImplementationOnce(
      () =>
        new Promise<Response>((resolve) => {
          resolveFetch = resolve;
        })
    );

    const onChange = vi.fn();
    const togglePromise = store.toggle({
      conversationId: 'conv-uuid-1',
      messageId: 'msg-1',
      emoji: '👍',
      actor: { id: 'u1', name: 'Alice' },
      onChange,
    });

    // Immediately updated optimistically before network resolves.
    expect(onChange).toHaveBeenCalledTimes(1);
    expect(store.get('msg-1')?.items).toEqual([
      expect.objectContaining({ emoji: '👍', name: '+1', count: 1, mine: true }),
    ]);
    expect(apiFetchMock).toHaveBeenCalledWith(
      `/api/v1/conversations/conv-uuid-1/messages/msg-1/reactions/${encodeURIComponent('👍')}`,
      { method: 'PUT' }
    );

    const serverReactions: MessageReactions = {
      rev: 5,
      items: [
        {
          emoji: '👍',
          name: '+1',
          count: 2,
          mine: true,
          actors: [
            { kind: 'user', id: 'u2', name: 'Bob', reactedAt: '2026-12-01T00:00:00Z' },
            { kind: 'user', id: 'u1', name: 'Alice', reactedAt: '2026-12-01T00:01:00Z' },
          ],
        },
      ],
    };
    resolveFetch(jsonRes({ changed: true, reactions: serverReactions }));
    await togglePromise;

    expect(onChange).toHaveBeenCalledTimes(2);
    expect(store.get('msg-1')).toBe(serverReactions);
    expect(showToastMock).not.toHaveBeenCalled();
  });

  it('optimistically removes via DELETE and reconciles with server rev', async () => {
    const store = new ChatReactionsStore();
    store.seedFromMessages([
      {
        id: 'msg-1',
        reactions: {
          rev: 1,
          items: [
            {
              emoji: '👍',
              name: '+1',
              count: 1,
              mine: true,
              actors: [
                { kind: 'user', id: 'u1', name: 'Alice', reactedAt: '2026-12-01T00:00:00Z' },
              ],
            },
          ],
        },
      },
    ]);

    const serverReactions: MessageReactions = { rev: 2, items: [] };
    apiFetchMock.mockResolvedValueOnce(jsonRes({ changed: true, reactions: serverReactions }));

    const onChange = vi.fn();
    await store.toggle({
      conversationId: 'conv-uuid-1',
      messageId: 'msg-1',
      emoji: '👍',
      actor: { id: 'u1', name: 'Alice' },
      onChange,
    });

    expect(apiFetchMock).toHaveBeenCalledWith(
      `/api/v1/conversations/conv-uuid-1/messages/msg-1/reactions/${encodeURIComponent('👍')}`,
      { method: 'DELETE' }
    );
    expect(store.get('msg-1')).toBe(serverReactions);
  });

  it('rolls back optimistic update and shows toast on error', async () => {
    const store = new ChatReactionsStore();
    const initial: MessageReactions = {
      rev: 1,
      items: [
        {
          emoji: '👍',
          name: '+1',
          count: 1,
          mine: false,
          actors: [{ kind: 'user', id: 'u2', name: 'Bob', reactedAt: '2026-12-01T00:00:00Z' }],
        },
      ],
    };
    store.seedFromMessages([{ id: 'msg-1', reactions: initial }]);

    apiFetchMock.mockResolvedValueOnce(
      jsonRes({ error: { code: 'chat_post_denied', message: 'Read only' } }, 403)
    );

    const onChange = vi.fn();
    await store.toggle({
      conversationId: 'conv-uuid-1',
      messageId: 'msg-1',
      emoji: '👍',
      actor: { id: 'u1', name: 'Alice' },
      onChange,
    });

    expect(store.get('msg-1')).toBe(initial);
    expect(onChange).toHaveBeenCalledTimes(2);
    expect(showToastMock).toHaveBeenCalledWith('Read only', 'danger');
  });

  it('ignores a stale lower-rev server response so state never regresses', async () => {
    const store = new ChatReactionsStore();
    const rev10: MessageReactions = {
      rev: 10,
      items: [
        {
          emoji: '🚀',
          name: 'rocket',
          count: 3,
          mine: true,
          actors: [],
        },
      ],
    };
    store.reconcile('msg-1', rev10);

    // Server responds with an out-of-order lower rev (e.g. rev 8).
    apiFetchMock.mockResolvedValueOnce(
      jsonRes({ changed: true, reactions: { rev: 8, items: [] } })
    );
    const onChange = vi.fn();
    await store.toggle({
      conversationId: 'conv-uuid-1',
      messageId: 'msg-1',
      emoji: '🚀',
      actor: { id: 'u1', name: 'Alice' },
      onChange,
    });

    // Server rev 8 was ignored (rev 10 stays authoritative in serverRev).
    expect(store.reconcile('msg-1', { rev: 9, items: [] })).toBe(false);
    expect(store.reconcile('msg-1', { rev: 11, items: [] })).toBe(true);
    expect(store.get('msg-1')?.rev).toBe(11);
  });

  it('clears stale chips when seedFromMessages receives an empty items list with a newer rev', () => {
    const store = new ChatReactionsStore();
    const initial: MessageReactions = {
      rev: 1,
      items: [
        {
          emoji: '👍',
          name: '+1',
          count: 1,
          mine: false,
          actors: [{ kind: 'user', id: 'u2', name: 'Bob', reactedAt: '2026-12-01T00:00:00Z' }],
        },
      ],
    };
    expect(store.seedFromMessages([{ id: 'msg-1', reactions: initial }])).toBe(true);
    expect(store.get('msg-1')?.items).toHaveLength(1);

    // After Bob removes the last reaction, history returns { rev: 2, items: [] }.
    expect(store.seedFromMessages([{ id: 'msg-1', reactions: { rev: 2, items: [] } }])).toBe(true);
    expect(store.get('msg-1')).toEqual({ rev: 2, items: [] });

    // Re-seeding with an equal or older rev is a no-op and preserves object identity.
    const ref = store.get('msg-1');
    expect(store.seedFromMessages([{ id: 'msg-1', reactions: initial }])).toBe(false);
    expect(store.get('msg-1')).toBe(ref);
  });

  it('rolls back to the last server-confirmed snapshot when two overlapping toggles both fail', async () => {
    const store = new ChatReactionsStore();
    const initial: MessageReactions = {
      rev: 1,
      items: [
        {
          emoji: '👍',
          name: '+1',
          count: 1,
          mine: false,
          actors: [{ kind: 'user', id: 'u2', name: 'Bob', reactedAt: '2026-12-01T00:00:00Z' }],
        },
      ],
    };
    store.seedFromMessages([{ id: 'msg-1', reactions: initial }]);

    let rejectFirst!: (err: unknown) => void;
    let rejectSecond!: (err: unknown) => void;
    apiFetchMock
      .mockReturnValueOnce(
        new Promise<Response>((_, reject) => {
          rejectFirst = reject;
        })
      )
      .mockReturnValueOnce(
        new Promise<Response>((_, reject) => {
          rejectSecond = reject;
        })
      );

    const onChange = vi.fn();
    const p1 = store.toggle({
      conversationId: 'conv-uuid-1',
      messageId: 'msg-1',
      emoji: '👍',
      actor: { id: 'u1', name: 'Alice' },
      onChange,
    });
    const p2 = store.toggle({
      conversationId: 'conv-uuid-1',
      messageId: 'msg-1',
      emoji: '❤️',
      actor: { id: 'u1', name: 'Alice' },
      onChange,
    });

    // Both optimistic updates are visible while in flight.
    expect(store.get('msg-1')?.items.map((i) => i.emoji)).toEqual(['👍', '❤️']);

    // Fail the first request, then the second; final state must equal `initial`
    // (not the first toggle's unconfirmed optimistic state).
    rejectFirst(new Error('Network error 1'));
    await p1;
    rejectSecond(new Error('Network error 2'));
    await p2;

    expect(store.get('msg-1')).toBe(initial);
    expect(showToastMock).toHaveBeenCalledTimes(2);
  });

  it('rejects equal-rev replays in reconcile() to preserve object identity', () => {
    const store = new ChatReactionsStore();
    const rev4: MessageReactions = {
      rev: 4,
      items: [
        {
          emoji: '👍',
          name: '+1',
          count: 1,
          mine: true,
          actors: [{ kind: 'user', id: 'u1', name: 'Alice', reactedAt: '2026-12-01T00:00:00Z' }],
        },
      ],
    };
    expect(store.reconcile('msg-1', rev4)).toBe(true);
    const ref = store.get('msg-1');

    // Equal rev must be rejected and preserve object identity.
    expect(store.reconcile('msg-1', { rev: 4, items: [] })).toBe(false);
    expect(store.get('msg-1')).toBe(ref);

    // Lower rev must also be rejected.
    expect(store.reconcile('msg-1', { rev: 3, items: [] })).toBe(false);
    expect(store.get('msg-1')).toBe(ref);

    // Strictly higher rev replaces.
    expect(store.reconcile('msg-1', { rev: 5, items: [] })).toBe(true);
    expect(store.get('msg-1')).toEqual({ rev: 5, items: [] });
  });

  it('applyLiveEvent enforces strict rev > localRev and resolves mine per actor.id', () => {
    const store = new ChatReactionsStore();
    store.seedFromMessages([
      {
        id: 'msg-1',
        reactions: {
          rev: 2,
          items: [
            {
              emoji: '👍',
              name: '+1',
              count: 1,
              mine: true,
              actors: [{ kind: 'user', id: 'me', name: 'Me', reactedAt: '2026-12-01T00:00:00Z' }],
            },
          ],
        },
      },
    ]);
    const refAt2 = store.get('msg-1');

    // Out-of-order lower rev and same-rev replay are ignored; object identity preserved.
    expect(
      store.applyLiveEvent(
        {
          conversationKey: 'topic-1',
          messageId: 'msg-1',
          rev: 1,
          op: 'add',
          emoji: '❤️',
          actor: { kind: 'user', id: 'other', name: 'Bob' },
          reactions: { rev: 1, items: [] },
        },
        'me'
      )
    ).toBe(false);
    expect(
      store.applyLiveEvent(
        {
          conversationKey: 'topic-1',
          messageId: 'msg-1',
          rev: 2,
          op: 'add',
          emoji: '👍',
          actor: { kind: 'user', id: 'me', name: 'Me' },
          reactions: { rev: 2, items: [] },
        },
        'me'
      )
    ).toBe(false);
    expect(store.get('msg-1')).toBe(refAt2);

    // Another user adds ❤️ at rev 3: payload has no `mine`; local `mine: true` on 👍 is preserved,
    // and ❤️ gets `mine: false`.
    expect(
      store.applyLiveEvent(
        {
          conversationKey: 'topic-1',
          messageId: 'msg-1',
          rev: 3,
          op: 'add',
          emoji: '❤️',
          actor: { kind: 'user', id: 'other', name: 'Bob' },
          reactions: {
            rev: 3,
            items: [
              {
                emoji: '👍',
                name: '+1',
                count: 1,
                actors: [{ kind: 'user', id: 'me', name: 'Me', reactedAt: '2026-12-01T00:00:00Z' }],
              },
              {
                emoji: '❤️',
                name: 'heart',
                count: 1,
                actors: [
                  { kind: 'user', id: 'other', name: 'Bob', reactedAt: '2026-12-01T00:00:01Z' },
                ],
              },
            ],
          },
        },
        'me'
      )
    ).toBe(true);
    expect(store.get('msg-1')?.items.map((i) => ({ e: i.emoji, mine: i.mine }))).toEqual([
      { e: '👍', mine: true },
      { e: '❤️', mine: false },
    ]);

    // Self adds ❤️ from another tab at rev 4: actor.id === 'me' sets mine=true on ❤️,
    // keeping mine=true on 👍.
    expect(
      store.applyLiveEvent(
        {
          conversationKey: 'topic-1',
          messageId: 'msg-1',
          rev: 4,
          op: 'add',
          emoji: '❤️',
          actor: { kind: 'user', id: 'me', name: 'Me' },
          reactions: {
            rev: 4,
            items: [
              { emoji: '👍', name: '+1', count: 1, actors: [] },
              { emoji: '❤️', name: 'heart', count: 2, actors: [] },
            ],
          },
        },
        'me'
      )
    ).toBe(true);
    expect(store.get('msg-1')?.items.map((i) => ({ e: i.emoji, mine: i.mine }))).toEqual([
      { e: '👍', mine: true },
      { e: '❤️', mine: true },
    ]);

    // Self removes ❤️ from another tab at rev 5: actor.id === 'me' sets mine=false on ❤️.
    expect(
      store.applyLiveEvent(
        {
          conversationKey: 'topic-1',
          messageId: 'msg-1',
          rev: 5,
          op: 'remove',
          emoji: '❤️',
          actor: { kind: 'user', id: 'me', name: 'Me' },
          reactions: {
            rev: 5,
            items: [
              { emoji: '👍', name: '+1', count: 1, actors: [] },
              { emoji: '❤️', name: 'heart', count: 1, actors: [] },
            ],
          },
        },
        'me'
      )
    ).toBe(true);
    expect(store.get('msg-1')?.items.map((i) => ({ e: i.emoji, mine: i.mine }))).toEqual([
      { e: '👍', mine: true },
      { e: '❤️', mine: false },
    ]);

    // Soft-delete op='clear' at rev 6 clears all chips.
    expect(
      store.applyLiveEvent(
        {
          conversationKey: 'topic-1',
          messageId: 'msg-1',
          rev: 6,
          op: 'clear',
          reactions: { rev: 6, items: [] },
        },
        'me'
      )
    ).toBe(true);
    expect(store.get('msg-1')).toEqual({ rev: 6, items: [] });
  });

  it('keeps mine accurate when a failed optimistic add races a live event from another actor', async () => {
    const store = new ChatReactionsStore();
    store.seedFromMessages([
      {
        id: 'msg-1',
        reactions: {
          rev: 1,
          items: [
            {
              emoji: '👍',
              name: '+1',
              count: 1,
              mine: false,
              actors: [{ kind: 'user', id: 'u2', name: 'Bob', reactedAt: '2026-12-01T00:00:00Z' }],
            },
          ],
        },
      },
    ]);

    let rejectToggle!: (err: unknown) => void;
    apiFetchMock.mockReturnValueOnce(
      new Promise<Response>((_, reject) => {
        rejectToggle = reject;
      })
    );

    const onChange = vi.fn();
    const togglePromise = store.toggle({
      conversationId: 'conv-uuid-1',
      messageId: 'msg-1',
      emoji: '👍',
      actor: { id: 'u1', name: 'Alice' },
      onChange,
    });

    // While in flight, optimistic add shows mine=true, count=2.
    expect(store.get('msg-1')?.items[0]).toMatchObject({ emoji: '👍', count: 2, mine: true });

    // Live SSE from another actor (Carol) arrives for the same emoji at rev 2.
    expect(
      store.applyLiveEvent(
        {
          conversationKey: 'topic-1',
          messageId: 'msg-1',
          rev: 2,
          op: 'add',
          emoji: '👍',
          actor: { kind: 'user', id: 'u3', name: 'Carol' },
          reactions: {
            rev: 2,
            items: [
              {
                emoji: '👍',
                name: '+1',
                count: 2,
                actors: [
                  { kind: 'user', id: 'u2', name: 'Bob', reactedAt: '2026-12-01T00:00:00Z' },
                  { kind: 'user', id: 'u3', name: 'Carol', reactedAt: '2026-12-01T00:00:01Z' },
                ],
              },
            ],
          },
        },
        'u1'
      )
    ).toBe(true);

    // While Alice's PUT is still in flight, the optimistic overlay stays on top of rev 2.
    expect(store.get('msg-1')?.rev).toBe(2);
    expect(store.get('msg-1')?.items[0]).toMatchObject({ emoji: '👍', count: 3, mine: true });

    // Now Alice's PUT fails: overlay is dropped and confirmed rev 2 (mine=false, count=2) remains.
    rejectToggle(new Error('Network failure'));
    await togglePromise;

    expect(store.get('msg-1')?.rev).toBe(2);
    expect(store.get('msg-1')?.items).toEqual([
      {
        emoji: '👍',
        name: '+1',
        count: 2,
        mine: false,
        actors: [
          { kind: 'user', id: 'u2', name: 'Bob', reactedAt: '2026-12-01T00:00:00Z' },
          { kind: 'user', id: 'u3', name: 'Carol', reactedAt: '2026-12-01T00:00:01Z' },
        ],
      },
    ]);
    expect(showToastMock).toHaveBeenCalledWith('Network failure', 'danger');
  });

  it('keeps mine=true when a failed optimistic remove races a live event from another actor', async () => {
    const store = new ChatReactionsStore();
    store.seedFromMessages([
      {
        id: 'msg-1',
        reactions: {
          rev: 1,
          items: [
            {
              emoji: '👍',
              name: '+1',
              count: 1,
              mine: true,
              actors: [
                { kind: 'user', id: 'u1', name: 'Alice', reactedAt: '2026-12-01T00:00:00Z' },
              ],
            },
          ],
        },
      },
    ]);

    let rejectToggle!: (err: unknown) => void;
    apiFetchMock.mockReturnValueOnce(
      new Promise<Response>((_, reject) => {
        rejectToggle = reject;
      })
    );

    const onChange = vi.fn();
    const togglePromise = store.toggle({
      conversationId: 'conv-uuid-1',
      messageId: 'msg-1',
      emoji: '👍',
      actor: { id: 'u1', name: 'Alice' },
      onChange,
    });

    // Optimistic remove clears the chip while in flight.
    expect(store.get('msg-1')?.items).toEqual([]);

    // Live SSE from Bob adds 👍 at rev 2 while Alice's DELETE is still in flight.
    store.applyLiveEvent(
      {
        conversationKey: 'topic-1',
        messageId: 'msg-1',
        rev: 2,
        op: 'add',
        emoji: '👍',
        actor: { kind: 'user', id: 'u2', name: 'Bob' },
        reactions: {
          rev: 2,
          items: [
            {
              emoji: '👍',
              name: '+1',
              count: 2,
              actors: [
                { kind: 'user', id: 'u1', name: 'Alice', reactedAt: '2026-12-01T00:00:00Z' },
                { kind: 'user', id: 'u2', name: 'Bob', reactedAt: '2026-12-01T00:00:01Z' },
              ],
            },
          ],
        },
      },
      'u1'
    );

    // While DELETE is in flight, optimistic overlay keeps mine=false, count=1.
    expect(store.get('msg-1')?.items[0]).toMatchObject({ emoji: '👍', count: 1, mine: false });

    // DELETE fails: confirmed rev 2 with mine=true, count=2 is restored.
    rejectToggle(new Error('Server error'));
    await togglePromise;

    expect(store.get('msg-1')?.items[0]).toMatchObject({ emoji: '👍', count: 2, mine: true });
  });
});

describe('trigger-placed reaction display delay', () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it('computes deterministic jitter within [1000, 1500] ms per (messageId, actorId, emoji)', () => {
    const d1 = computeTriggerReactionDelayMs('msg-1', 'agent-1', '👍');
    const d2 = computeTriggerReactionDelayMs('msg-1', 'agent-1', '👍');
    expect(d1).toBe(d2);
    expect(d1).toBeGreaterThanOrEqual(TRIGGER_REACTION_DELAY_MIN_MS);
    expect(d1).toBeLessThanOrEqual(TRIGGER_REACTION_DELAY_MAX_MS);

    const seen = new Set<number>();
    for (let i = 0; i < 30; i++) {
      const d = computeTriggerReactionDelayMs(`msg-${i}`, `agent-${i % 5}`, '👍');
      expect(d).toBeGreaterThanOrEqual(1000);
      expect(d).toBeLessThanOrEqual(1500);
      seen.add(d);
    }
    expect(seen.size).toBeGreaterThan(1);

    expect(isTriggerReactionSource('trigger:abc-123')).toBe(true);
    expect(isTriggerReactionSource('')).toBe(false);
    expect(isTriggerReactionSource(undefined)).toBe(false);
    expect(isTriggerReactionSource('user:abc')).toBe(false);
  });

  it('holds live trigger-placed new pill for deterministic jitter then releases via onRelease', () => {
    const store = new ChatReactionsStore();
    const onRelease = vi.fn();
    const delayMs = computeTriggerReactionDelayMs('msg-1', 'agent-1', '👍');

    store.applyLiveEvent(
      {
        conversationKey: 'topic-1',
        messageId: 'msg-1',
        rev: 1,
        op: 'add',
        emoji: '👍',
        actor: { kind: 'agent', id: 'agent-1', name: 'Helper', source: 'trigger:trig-1' },
        reactions: {
          rev: 1,
          items: [
            {
              emoji: '👍',
              name: '+1',
              count: 1,
              actors: [
                {
                  kind: 'agent',
                  id: 'agent-1',
                  name: 'Helper',
                  reactedAt: '2026-12-20T00:00:00Z',
                  source: 'trigger:trig-1',
                },
              ],
            },
          ],
        },
      },
      'me',
      onRelease
    );

    // Held before delay elapses.
    expect(store.get('msg-1')?.items).toEqual([]);
    expect(onRelease).not.toHaveBeenCalled();

    vi.advanceTimersByTime(delayMs - 1);
    expect(store.get('msg-1')?.items).toEqual([]);
    expect(onRelease).not.toHaveBeenCalled();

    // Released at exact deterministic delay.
    vi.advanceTimersByTime(1);
    expect(onRelease).toHaveBeenCalledTimes(1);
    expect(store.get('msg-1')?.items).toHaveLength(1);
    expect(store.get('msg-1')?.items[0]).toMatchObject({ emoji: '👍', count: 1 });
  });

  it('delays count increment when pill already exists and merges self-placed actors immediately', () => {
    const store = new ChatReactionsStore();
    store.seedFromMessages([
      {
        id: 'msg-1',
        reactions: {
          rev: 1,
          items: [
            {
              emoji: '👍',
              name: '+1',
              count: 1,
              mine: true,
              actors: [
                { kind: 'user', id: 'me', name: 'Alice', reactedAt: '2026-12-20T00:00:00Z' },
              ],
            },
          ],
        },
      },
    ]);

    const onRelease = vi.fn();
    const delayMs = computeTriggerReactionDelayMs('msg-1', 'agent-1', '👍');

    // Trigger actor adds 👍 at rev 2: count must stay 1 until delay elapses.
    store.applyLiveEvent(
      {
        conversationKey: 'topic-1',
        messageId: 'msg-1',
        rev: 2,
        op: 'add',
        emoji: '👍',
        actor: { kind: 'agent', id: 'agent-1', name: 'Helper', source: 'trigger:trig-1' },
        reactions: {
          rev: 2,
          items: [
            {
              emoji: '👍',
              name: '+1',
              count: 2,
              actors: [
                { kind: 'user', id: 'me', name: 'Alice', reactedAt: '2026-12-20T00:00:00Z' },
                {
                  kind: 'agent',
                  id: 'agent-1',
                  name: 'Helper',
                  reactedAt: '2026-12-20T00:00:01Z',
                  source: 'trigger:trig-1',
                },
              ],
            },
          ],
        },
      },
      'me',
      onRelease
    );

    expect(store.get('msg-1')?.items[0]).toMatchObject({ emoji: '👍', count: 1, mine: true });
    expect(store.get('msg-1')?.items[0].actors.map((a) => a.id)).toEqual(['me']);

    // Self-placed actor Bob adds 👍 at rev 3 while agent-1 is still held: Bob appears immediately.
    vi.advanceTimersByTime(100);
    store.applyLiveEvent(
      {
        conversationKey: 'topic-1',
        messageId: 'msg-1',
        rev: 3,
        op: 'add',
        emoji: '👍',
        actor: { kind: 'user', id: 'u-bob', name: 'Bob' },
        reactions: {
          rev: 3,
          items: [
            {
              emoji: '👍',
              name: '+1',
              count: 3,
              actors: [
                { kind: 'user', id: 'me', name: 'Alice', reactedAt: '2026-12-20T00:00:00Z' },
                {
                  kind: 'agent',
                  id: 'agent-1',
                  name: 'Helper',
                  reactedAt: '2026-12-20T00:00:01Z',
                  source: 'trigger:trig-1',
                },
                { kind: 'user', id: 'u-bob', name: 'Bob', reactedAt: '2026-12-20T00:00:02Z' },
              ],
            },
          ],
        },
      },
      'me'
    );

    expect(store.get('msg-1')?.items[0]).toMatchObject({ emoji: '👍', count: 2, mine: true });
    expect(store.get('msg-1')?.items[0].actors.map((a) => a.id)).toEqual(['me', 'u-bob']);

    // After remaining delay, agent-1 merges in -> count 3.
    vi.advanceTimersByTime(delayMs - 100);
    expect(onRelease).toHaveBeenCalledTimes(1);
    expect(store.get('msg-1')?.items[0]).toMatchObject({ emoji: '👍', count: 3, mine: true });
    expect(store.get('msg-1')?.items[0].actors.map((a) => a.id)).toEqual([
      'me',
      'agent-1',
      'u-bob',
    ]);
  });

  it('renders trigger-placed reactions in fetched history immediately with no delay', () => {
    const store = new ChatReactionsStore();
    store.seedFromMessages([
      {
        id: 'msg-hist',
        reactions: {
          rev: 1,
          items: [
            {
              emoji: '👍',
              name: '+1',
              count: 1,
              actors: [
                {
                  kind: 'agent',
                  id: 'agent-1',
                  name: 'Helper',
                  reactedAt: '2026-12-20T00:00:00Z',
                  source: 'trigger:trig-1',
                },
              ],
            },
          ],
        },
      },
    ]);

    expect(store.get('msg-hist')?.items).toHaveLength(1);
    expect(store.get('msg-hist')?.items[0]).toMatchObject({ emoji: '👍', count: 1 });
    expect(vi.getTimerCount()).toBe(0);
  });

  it('clears pending timers on delete, clear, cancelPendingDelays, and live remove', () => {
    const store = new ChatReactionsStore();
    const onRelease = vi.fn();

    const sendTrig = (msgId: string, rev: number) => {
      store.applyLiveEvent(
        {
          conversationKey: 'topic-1',
          messageId: msgId,
          rev,
          op: 'add',
          emoji: '👍',
          actor: { kind: 'agent', id: 'agent-1', name: 'Helper', source: 'trigger:trig-1' },
          reactions: {
            rev,
            items: [
              {
                emoji: '👍',
                name: '+1',
                count: 1,
                actors: [
                  {
                    kind: 'agent',
                    id: 'agent-1',
                    name: 'Helper',
                    reactedAt: '2026-12-20T00:00:00Z',
                    source: 'trigger:trig-1',
                  },
                ],
              },
            ],
          },
        },
        'me',
        onRelease
      );
    };

    // delete(messageId) clears that message's timer.
    sendTrig('msg-del', 1);
    expect(vi.getTimerCount()).toBe(1);
    store.delete('msg-del');
    expect(vi.getTimerCount()).toBe(0);

    // clear() clears all timers.
    sendTrig('msg-clr', 1);
    expect(vi.getTimerCount()).toBe(1);
    store.clear();
    expect(vi.getTimerCount()).toBe(0);

    // cancelPendingDelays() clears timers without wiping state.
    sendTrig('msg-cancel', 1);
    expect(vi.getTimerCount()).toBe(1);
    store.cancelPendingDelays();
    expect(vi.getTimerCount()).toBe(0);

    // live remove cancels the held actor's timer.
    sendTrig('msg-rem', 1);
    expect(vi.getTimerCount()).toBe(1);
    store.applyLiveEvent(
      {
        conversationKey: 'topic-1',
        messageId: 'msg-rem',
        rev: 2,
        op: 'remove',
        emoji: '👍',
        actor: { kind: 'agent', id: 'agent-1', name: 'Helper' },
        reactions: { rev: 2, items: [] },
      },
      'me'
    );
    expect(vi.getTimerCount()).toBe(0);

    vi.advanceTimersByTime(5000);
    expect(onRelease).not.toHaveBeenCalled();
  });

  it('recomputes affected messages on cancelPendingDelays so held reactions become visible without further events', () => {
    const store = new ChatReactionsStore();
    const onRelease = vi.fn();

    store.applyLiveEvent(
      {
        conversationKey: 'topic-1',
        messageId: 'msg-cancel-visible',
        rev: 1,
        op: 'add',
        emoji: '👍',
        actor: { kind: 'agent', id: 'agent-1', name: 'Helper', source: 'trigger:trig-1' },
        reactions: {
          rev: 1,
          items: [
            {
              emoji: '👍',
              name: '+1',
              count: 1,
              actors: [
                {
                  kind: 'agent',
                  id: 'agent-1',
                  name: 'Helper',
                  reactedAt: '2026-12-20T00:00:00Z',
                  source: 'trigger:trig-1',
                },
              ],
            },
          ],
        },
      },
      'me',
      onRelease
    );

    expect(store.get('msg-cancel-visible')?.items).toEqual([]);
    expect(vi.getTimerCount()).toBe(1);

    // Cancelling pending delays clears timers and reveals the server snapshot without any further event.
    store.cancelPendingDelays();
    expect(vi.getTimerCount()).toBe(0);
    expect(store.get('msg-cancel-visible')?.items).toHaveLength(1);
    expect(store.get('msg-cancel-visible')?.items[0]).toMatchObject({
      emoji: '👍',
      count: 1,
    });
    expect(store.get('msg-cancel-visible')?.items[0].actors.map((a) => a.id)).toEqual(['agent-1']);

    vi.advanceTimersByTime(5000);
    expect(onRelease).not.toHaveBeenCalled();
  });

  it('preserves server summary counts when another actor adds while trigger reaction is held and then releases', () => {
    const store = new ChatReactionsStore();
    const onRelease = vi.fn();
    const delayMs = computeTriggerReactionDelayMs('msg-ord-a', 'agent-t', '👍');

    const actorT = {
      kind: 'agent' as const,
      id: 'agent-t',
      name: 'TriggerBot',
      reactedAt: '2026-12-20T00:00:00Z',
      source: 'trigger:trig-1',
    };
    const actorH = {
      kind: 'user' as const,
      id: 'user-h',
      name: 'Hannah',
      reactedAt: '2026-12-20T00:00:01Z',
    };

    // Step 1: trigger T adds 👍 (held).
    store.applyLiveEvent(
      {
        conversationKey: 'topic-1',
        messageId: 'msg-ord-a',
        rev: 1,
        op: 'add',
        emoji: '👍',
        actor: { kind: 'agent', id: 'agent-t', name: 'TriggerBot', source: 'trigger:trig-1' },
        reactions: {
          rev: 1,
          items: [{ emoji: '👍', name: '+1', count: 1, actors: [actorT] }],
        },
      },
      'me',
      onRelease
    );
    expect(store.get('msg-ord-a')?.items).toEqual([]);
    expect(vi.getTimerCount()).toBe(1);

    // Step 2: human H adds 👍 while T is held -> displayed count is 1 (H only).
    vi.advanceTimersByTime(100);
    store.applyLiveEvent(
      {
        conversationKey: 'topic-1',
        messageId: 'msg-ord-a',
        rev: 2,
        op: 'add',
        emoji: '👍',
        actor: { kind: 'user', id: 'user-h', name: 'Hannah' },
        reactions: {
          rev: 2,
          items: [{ emoji: '👍', name: '+1', count: 2, actors: [actorT, actorH] }],
        },
      },
      'me'
    );
    expect(store.get('msg-ord-a')?.items).toHaveLength(1);
    expect(store.get('msg-ord-a')?.items[0]).toMatchObject({ emoji: '👍', count: 1 });
    expect(store.get('msg-ord-a')?.items[0].actors.map((a) => a.id)).toEqual(['user-h']);
    expect(vi.getTimerCount()).toBe(1);

    // Step 3: T's hold releases -> displayed count equals server summary (2: T and H).
    vi.advanceTimersByTime(delayMs - 100);
    expect(onRelease).toHaveBeenCalledTimes(1);
    expect(store.get('msg-ord-a')?.items).toHaveLength(1);
    expect(store.get('msg-ord-a')?.items[0]).toMatchObject({ emoji: '👍', count: 2 });
    expect(store.get('msg-ord-a')?.items[0].actors.map((a) => a.id)).toEqual(['agent-t', 'user-h']);
    expect(vi.getTimerCount()).toBe(0);
  });

  it('prevents double counting and resurrection when a held trigger reaction is removed before release and re-added', () => {
    const store = new ChatReactionsStore();
    const onReleaseFirst = vi.fn();
    const onReleaseSecond = vi.fn();

    const actorT = {
      kind: 'agent' as const,
      id: 'agent-t',
      name: 'TriggerBot',
      reactedAt: '2026-12-20T00:00:00Z',
      source: 'trigger:trig-1',
    };
    const actorH = {
      kind: 'user' as const,
      id: 'user-h',
      name: 'Hannah',
      reactedAt: '2026-12-20T00:00:01Z',
    };

    // 1. Trigger T adds 👍 (held) -> displayed count 0.
    store.applyLiveEvent(
      {
        conversationKey: 'topic-1',
        messageId: 'msg-ord-b',
        rev: 1,
        op: 'add',
        emoji: '👍',
        actor: { kind: 'agent', id: 'agent-t', name: 'TriggerBot', source: 'trigger:trig-1' },
        reactions: {
          rev: 1,
          items: [{ emoji: '👍', name: '+1', count: 1, actors: [actorT] }],
        },
      },
      'me',
      onReleaseFirst
    );
    expect(store.get('msg-ord-b')?.items).toEqual([]);
    expect(vi.getTimerCount()).toBe(1);

    // 2. Human H adds 👍 -> displayed count 1.
    store.applyLiveEvent(
      {
        conversationKey: 'topic-1',
        messageId: 'msg-ord-b',
        rev: 2,
        op: 'add',
        emoji: '👍',
        actor: { kind: 'user', id: 'user-h', name: 'Hannah' },
        reactions: {
          rev: 2,
          items: [{ emoji: '👍', name: '+1', count: 2, actors: [actorT, actorH] }],
        },
      },
      'me'
    );
    expect(store.get('msg-ord-b')?.items[0]).toMatchObject({ emoji: '👍', count: 1 });

    // 3. Trigger T removes 👍 before release -> displayed count stays 1, 0 timers.
    store.applyLiveEvent(
      {
        conversationKey: 'topic-1',
        messageId: 'msg-ord-b',
        rev: 3,
        op: 'remove',
        emoji: '👍',
        actor: { kind: 'agent', id: 'agent-t', name: 'TriggerBot' },
        reactions: {
          rev: 3,
          items: [{ emoji: '👍', name: '+1', count: 1, actors: [actorH] }],
        },
      },
      'me'
    );
    expect(store.get('msg-ord-b')?.items[0]).toMatchObject({ emoji: '👍', count: 1 });
    expect(vi.getTimerCount()).toBe(0);

    // 4. Advance 2s past original delay -> no resurrection, count still 1.
    vi.advanceTimersByTime(2000);
    expect(onReleaseFirst).not.toHaveBeenCalled();
    expect(store.get('msg-ord-b')?.items[0]).toMatchObject({ emoji: '👍', count: 1 });
    expect(store.get('msg-ord-b')?.items[0].actors.map((a) => a.id)).toEqual(['user-h']);

    // 5. Trigger T re-adds 👍 -> held again, displayed count still 1.
    store.applyLiveEvent(
      {
        conversationKey: 'topic-1',
        messageId: 'msg-ord-b',
        rev: 4,
        op: 'add',
        emoji: '👍',
        actor: { kind: 'agent', id: 'agent-t', name: 'TriggerBot', source: 'trigger:trig-1' },
        reactions: {
          rev: 4,
          items: [{ emoji: '👍', name: '+1', count: 2, actors: [actorH, actorT] }],
        },
      },
      'me',
      onReleaseSecond
    );
    expect(store.get('msg-ord-b')?.items[0]).toMatchObject({ emoji: '👍', count: 1 });
    expect(vi.getTimerCount()).toBe(1);

    // 6. Advance 1.5s -> released once, final count 2 matching server summary, 0 timers left.
    vi.advanceTimersByTime(1500);
    expect(onReleaseFirst).not.toHaveBeenCalled();
    expect(onReleaseSecond).toHaveBeenCalledTimes(1);
    expect(store.get('msg-ord-b')?.items[0]).toMatchObject({ emoji: '👍', count: 2 });
    expect(store.get('msg-ord-b')?.items[0].actors.map((a) => a.id)).toEqual(['user-h', 'agent-t']);
    expect(vi.getTimerCount()).toBe(0);
  });
});
