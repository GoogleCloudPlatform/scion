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

import { afterEach, describe, expect, it, vi } from 'vitest';
import { loadPage } from './navigation.js';
import { _resetSuspendedState } from './api.js';
import { defaultAudioFormat } from './voice-protocol.js';
import type { VoiceAudioEngine } from './voice-audio.js';
import { VoiceController } from './voice-controller.js';
import { publishVoiceExperimentChanged, resetVoiceEventsStateForTests } from './voice-events.js';

vi.mock('./navigation.js', () => ({ loadPage: vi.fn() }));

const reply = (messageId: string, state = 'pending', createdAt = '2026-01-01T00:00:00Z') => ({
  id: `r_${messageId}`,
  messageId,
  senderAgentSlug: 'build-agent',
  projectId: 'proj',
  body: `body ${messageId}`,
  state,
  createdAt,
});

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function deferred<T>() {
  let resolve!: (v: T) => void;
  const promise = new Promise<T>((r) => (resolve = r));
  return { promise, resolve };
}

class MockSocket {
  static readonly OPEN = 1;
  binaryType: BinaryType = 'arraybuffer';
  readyState = MockSocket.OPEN;
  sent: string[] = [];
  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;
  send(d: string): void {
    this.sent.push(d);
  }
  close(): void {
    this.onclose?.({ code: 1000, reason: '' } as CloseEvent);
  }
  handshake(): void {
    this.onopen?.(new Event('open'));
    this.onmessage?.({
      data: JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: 's1',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        capabilities: ['spoken_confirm_v1', 'reply_state_v1'],
      }),
    } as MessageEvent);
  }
  drop(code = 1006, reason = 'network_drop'): void {
    this.readyState = 3;
    this.onclose?.({ code, reason } as CloseEvent);
  }
  receive(msg: object): void {
    this.onmessage?.({ data: JSON.stringify(msg) } as MessageEvent);
  }
}

const card = (id: string, extra: object = {}) => ({
  v: 1,
  type: 'reply.card',
  epoch: 1,
  message_id: id,
  sender: 'build-agent',
  project: 'proj',
  summary: 'live',
  arrival_seq: 1,
  playback_state: 'pending',
  ...extra,
});

describe('VoiceController pending-reply hydration', () => {
  const controllers: VoiceController[] = [];

  function harness() {
    const acquire = vi.fn();
    const sockets: MockSocket[] = [];
    const wsFactory = vi.fn(() => {
      const s = new MockSocket();
      sockets.push(s);
      queueMicrotask(() => s.handshake());
      return s as unknown as WebSocket;
    });
    const audio = {
      acquireMicrophone: acquire,
      stopMediaStream: vi.fn(),
      startCaptureWorklet: vi.fn(),
      enqueuePlaybackFrame: vi.fn(),
      flushPlayback: vi.fn(),
      dispose: vi.fn(),
    } as unknown as VoiceAudioEngine;
    const controller = new VoiceController({
      audioEngine: audio,
      wsOptions: { url: 'ws://localhost/api/v1/voice/ws', wsFactory },
    });
    controllers.push(controller);
    return { controller, acquire, sockets, wsFactory, audio };
  }

  function stubFetch(impl: (url: string, init?: RequestInit) => Promise<Response>) {
    const f = vi.fn(impl);
    vi.stubGlobal('fetch', f);
    return f;
  }

  afterEach(() => {
    while (controllers.length) controllers.pop()!.destroyForTests();
    vi.unstubAllGlobals();
    resetVoiceEventsStateForTests();
    _resetSuspendedState();
    vi.mocked(loadPage).mockClear();
  });

  it('hydrates silently: no mic, no WebSocket, no playback, no acks', async () => {
    const f = stubFetch(() =>
      Promise.resolve(
        jsonResponse({ replies: [reply('m2', 'presented', '2026-01-02T00:00:00Z'), reply('m1')] })
      )
    );
    const { controller, acquire, wsFactory, audio } = harness();
    await controller.hydratePendingReplies();

    expect(f).toHaveBeenCalledTimes(1);
    expect(f.mock.calls[0][0]).toBe('/api/v1/delegate/replies');
    expect((f.mock.calls[0][1] as RequestInit | undefined)?.method ?? 'GET').toBe('GET');
    const s = controller.getState();
    expect(s.hydration).toBe('ready');
    expect(s.replyCards.map((c) => [c.message_id, c.playback_state])).toEqual([
      ['m1', 'pending'],
      ['m2', 'interrupted'],
    ]);
    expect(acquire).not.toHaveBeenCalled();
    expect(wsFactory).not.toHaveBeenCalled();
    expect(audio.enqueuePlaybackFrame).not.toHaveBeenCalled();
    expect(s.connectionState).toBe('disconnected');
    expect(s.playbackActive).toBe(false);
    // Only the list GET: no ack/completion POSTs.
    expect(f.mock.calls.every(([u]) => u === '/api/v1/delegate/replies')).toBe(true);
  });

  it('moves loading -> ready(empty) and loading -> error, and retry recovers', async () => {
    const d = deferred<Response>();
    let call = 0;
    stubFetch(() => {
      call++;
      if (call === 1) return d.promise;
      if (call === 2) return Promise.resolve(jsonResponse({ error: 'x' }, 500));
      return Promise.resolve(jsonResponse({ replies: [reply('m1')] }));
    });
    const { controller } = harness();
    const states: string[] = [];
    controller.subscribe((s) => states.push(s.hydration));

    const p = controller.hydratePendingReplies();
    expect(controller.getState().hydration).toBe('loading');
    d.resolve(jsonResponse({ replies: [] }));
    await p;
    expect(controller.getState().hydration).toBe('ready');
    expect(controller.getState().replyCards).toHaveLength(0);

    // A re-entry that fails keeps the already-loaded state; a first failure is an error.
    const { controller: c2 } = harness();
    stubFetch(() => Promise.reject(new Error('network')));
    await c2.hydratePendingReplies();
    expect(c2.getState().hydration).toBe('error');
    stubFetch(() => Promise.resolve(jsonResponse({ replies: [reply('m1')] })));
    await c2.hydratePendingReplies();
    expect(c2.getState().hydration).toBe('ready');
    expect(c2.getState().replyCards).toHaveLength(1);
    expect(states[0]).toBe('idle');
    expect(states).toContain('loading');
  });

  it('keeps interrupted replies across reload and omits completed ones', async () => {
    // Reload 1: Hub still lists the presented (interrupted) reply.
    stubFetch(() => Promise.resolve(jsonResponse({ replies: [reply('m1', 'presented')] })));
    const first = harness().controller;
    await first.hydratePendingReplies();
    expect(first.getState().replyCards[0].playback_state).toBe('interrupted');
    // Reload 2 (fresh controller): completed reply was acknowledged, so Hub omits it.
    stubFetch(() => Promise.resolve(jsonResponse({ replies: [] })));
    const second = harness().controller;
    await second.hydratePendingReplies();
    expect(second.getState().replyCards).toHaveLength(0);
    expect(second.getState().hydration).toBe('ready');
  });

  it('merges by messageId with WS cards without duplicates', async () => {
    stubFetch(() => Promise.resolve(jsonResponse({ replies: [reply('m1'), reply('m2')] })));
    const { controller, sockets } = harness();
    await controller.hydratePendingReplies();
    await controller.connect();
    sockets[0].receive(card('m1', { summary: 'live m1', playback_state: 'queued' }));
    sockets[0].receive(card('m3', { arrival_seq: 5 }));

    const cards = controller.getState().replyCards;
    expect(cards.map((c) => c.message_id).sort()).toEqual(['m1', 'm2', 'm3']);
    expect(cards.find((c) => c.message_id === 'm1')!.summary).toBe('live m1');

    // Hydrating again (page re-entry) never duplicates or overwrites live cards.
    await controller.hydratePendingReplies();
    const again = controller.getState().replyCards;
    expect(again).toHaveLength(3);
    expect(again.find((c) => c.message_id === 'm1')!.summary).toBe('live m1');
  });

  it('ignores a stale response after a newer completion', async () => {
    const d = deferred<Response>();
    stubFetch(() => d.promise);
    const { controller, sockets } = harness();
    await controller.connect();
    const p = controller.hydratePendingReplies();
    sockets[0].receive(card('m1', { playback_state: 'completed' }));
    d.resolve(jsonResponse({ replies: [reply('m1'), reply('m2')] }));
    await p;
    const cards = controller.getState().replyCards;
    // Live card is retained as-is (completed); no pending m1 resurrected.
    expect(cards.filter((c) => c.message_id === 'm1')).toHaveLength(1);
    expect(cards.find((c) => c.message_id === 'm1')!.playback_state).toBe('completed');
    expect(cards.map((c) => c.message_id)).toContain('m2');
  });

  it('ignores a stale response after a newer dismissal', async () => {
    stubFetch(() =>
      Promise.resolve(jsonResponse({ revision: 1, total_pending_count: 1, replies: [reply('m1')] }))
    );
    const { controller } = harness();
    await controller.hydratePendingReplies();
    await controller.connect();
    const d = deferred<Response>();
    stubFetch((url) => {
      if (url.includes('/ack')) {
        return Promise.resolve(
          jsonResponse({
            id: 'r-m1',
            message_id: 'm1',
            state: 'acknowledged',
            outcome: 'dismissed',
            revision: 2,
          })
        );
      }
      return d.promise;
    });
    const p = controller.hydratePendingReplies();
    await controller.dismissCard('m1');
    expect(controller.getState().replyCards).toHaveLength(0);
    d.resolve(jsonResponse({ revision: 1, total_pending_count: 1, replies: [reply('m1')] }));
    await p;
    expect(controller.getState().replyCards).toHaveLength(0);
  });

  it('does not remove a card locally when Dismiss is not accepted while disconnected', async () => {
    stubFetch((url) =>
      url.includes('/ack')
        ? Promise.reject(new Error('offline'))
        : Promise.resolve(jsonResponse({ replies: [reply('m1')] }))
    );
    const { controller } = harness();
    await controller.hydratePendingReplies();
    await controller.dismissCard('m1');
    expect(controller.getState().replyCards).toHaveLength(1);
  });

  it('ignores a stale response after account teardown', async () => {
    const d = deferred<Response>();
    stubFetch(() => d.promise);
    const { controller } = harness();
    const p = controller.hydratePendingReplies();
    controller.teardown('account_teardown');
    d.resolve(jsonResponse({ replies: [reply('m1')] }));
    await p;
    expect(controller.getState().replyCards).toHaveLength(0);
    expect(controller.getState().hydration).toBe('idle');
  });

  it('ignores a stale response after the voice experiment is disabled', async () => {
    const d = deferred<Response>();
    stubFetch(() => d.promise);
    const { controller } = harness();
    const p = controller.hydratePendingReplies();
    publishVoiceExperimentChanged(false);
    d.resolve(jsonResponse({ replies: [reply('m1')] }));
    await p;
    expect(controller.getState().replyCards).toHaveLength(0);
    expect(controller.getState().hydration).toBe('idle');
  });

  it('transport loss interrupts live playing cards but keeps hydrated cards and hydration state', async () => {
    stubFetch(() =>
      Promise.resolve(
        jsonResponse({ replies: [reply('m1'), reply('m2', 'presented', '2026-01-02T00:00:00Z')] })
      )
    );
    const { controller, sockets } = harness();
    await controller.hydratePendingReplies();
    await controller.connect();
    sockets[0].receive(card('m3', { arrival_seq: 5, playback_state: 'playing' }));
    sockets[0].drop();

    const s = controller.getState();
    expect(s.hydration).toBe('ready');
    expect(s.replyCards.map((c) => [c.message_id, c.playback_state])).toEqual([
      ['m1', 'pending'],
      ['m2', 'interrupted'],
      ['m3', 'interrupted'],
    ]);
    // Disconnected HTTP ack failure keeps the card locally without removing it.
    stubFetch(() => Promise.reject(new Error('offline')));
    await controller.dismissCard('m1');
    expect(controller.getState().replyCards).toHaveLength(3);
  });

  it('keeps global auth handling: a 401 redirects to login instead of a silent error', async () => {
    stubFetch(() => Promise.resolve(jsonResponse({ error: 'unauthorized' }, 401)));
    const { controller } = harness();
    await controller.hydratePendingReplies();
    expect(loadPage).toHaveBeenCalledTimes(1);
    expect(vi.mocked(loadPage).mock.calls[0][0]).toContain('/login?error=session_expired');
    expect(controller.getState().hydration).toBe('error');
  });

  it('does not toast on an ordinary 403', async () => {
    const toast = vi.fn();
    window.addEventListener('scion:access-denied', toast);
    stubFetch(() => Promise.resolve(jsonResponse({ error: { code: 'forbidden' } }, 403)));
    const { controller } = harness();
    await controller.hydratePendingReplies();
    window.removeEventListener('scion:access-denied', toast);
    expect(toast).not.toHaveBeenCalled();
    expect(controller.getState().hydration).toBe('error');
  });

  it('orders hydrated backlog before live cards and tolerates a bad createdAt', async () => {
    stubFetch(() =>
      Promise.resolve(
        jsonResponse({
          replies: [
            reply('m2', 'pending', '2026-01-02T00:00:00Z'),
            reply('bad', 'pending', 'not-a-date'),
            reply('m1', 'pending', '2026-01-01T00:00:00Z'),
          ],
        })
      )
    );
    const { controller, sockets } = harness();
    await controller.connect();
    sockets[0].receive(card('live1', { arrival_seq: 1 }));
    await controller.hydratePendingReplies();
    const ids = controller.getState().replyCards.map((c) => c.message_id);
    expect(ids).toHaveLength(4);
    expect(ids[3]).toBe('live1');
    expect(ids.indexOf('m1')).toBeLessThan(ids.indexOf('m2'));
  });

  it('hydrates history silently, excludes completed history from pendingReplyCount, and suppresses WS card actions', async () => {
    const chromeEvents: number[] = [];
    const onChrome = (e: Event) => {
      chromeEvents.push((e as CustomEvent<{ pendingReplyCount: number }>).detail.pendingReplyCount);
    };
    window.addEventListener('scion:voice-chrome-state', onChrome);

    const fetchMock = stubFetch(() =>
      Promise.resolve(
        jsonResponse({
          dispatches: [
            {
              messageId: 'disp-1',
              dispatchedAt: '2026-06-01T10:00:00Z',
              recipientSlug: 'builder',
              projectSlug: 'scion',
              accepted: true,
            },
          ],
          completedReplies: [
            {
              id: 'r-comp',
              messageId: 'msg-comp',
              senderAgentSlug: 'builder',
              projectSlug: 'scion',
              body: 'Done.',
              state: 'acknowledged',
              ackReason: 'completed',
              createdAt: '2026-06-01T10:01:00Z',
              replyToMessageId: 'disp-1',
              parent: {
                messageId: 'disp-1',
                dispatchedAt: '2026-06-01T10:00:00Z',
                recipientSlug: 'builder',
                projectSlug: 'scion',
                accepted: true,
              },
            },
          ],
        })
      )
    );

    const { controller, acquire, audio, sockets } = harness();
    await controller.hydrateInteractionHistory();
    window.removeEventListener('scion:voice-chrome-state', onChrome);

    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(acquire).not.toHaveBeenCalled();
    expect(audio.enqueuePlaybackFrame).not.toHaveBeenCalled();
    expect(sockets).toHaveLength(0);
    expect(controller.getState().historyHydration).toBe('ready');
    expect(controller.getState().feedItems).toHaveLength(1);
    // Completed history never increments pendingReplyCount.
    expect(chromeEvents.every((n) => n === 0)).toBe(true);

    // Connecting WS: markCardDisplayed, selectCard, and dismissCard on hydrated history are no-ops.
    await controller.connect();
    controller.markCardDisplayed('msg-comp');
    controller.selectCard('msg-comp');
    await controller.dismissCard('msg-comp');
    const cardActionsBeforeReplay = sockets[0].sent
      .map((s) => JSON.parse(s) as { type: string })
      .filter((m) => m.type === 'card.action');
    expect(cardActionsBeforeReplay).toHaveLength(0);
    // Card remains intact and completed.
    expect(controller.getState().replyCards.map((c) => c.message_id)).toEqual(['msg-comp']);
  });

  it('deduplicates on WS resume without regressing completed or dismissed state', async () => {
    stubFetch(() =>
      Promise.resolve(
        jsonResponse({
          dispatches: [],
          completedReplies: [
            {
              id: 'r-comp',
              messageId: 'msg-comp',
              senderAgentSlug: 'builder',
              body: 'Already played.',
              state: 'acknowledged',
              ackReason: 'completed',
              createdAt: '2026-06-01T10:01:00Z',
            },
          ],
        })
      )
    );
    const { controller, sockets } = harness();
    await controller.hydrateInteractionHistory();
    await controller.connect();

    // Stale WS reply.card trying to regress completed -> pending is ignored.
    sockets[0].receive(card('msg-comp', { playback_state: 'pending', arrival_seq: 1 }));
    expect(controller.getState().replyCards).toHaveLength(1);
    expect(controller.getState().replyCards[0].playback_state).toBe('completed');

    // Live card dismissed via HTTP ack -> subsequent WS reply.card never resurrects it.
    sockets[0].receive(card('msg-live', { playback_state: 'pending', arrival_seq: 2 }));
    stubFetch((url) => {
      if (url.includes('/ack')) {
        return Promise.resolve(
          jsonResponse({
            id: 'r-live',
            message_id: 'msg-live',
            state: 'acknowledged',
            outcome: 'dismissed',
            revision: 3,
          })
        );
      }
      return Promise.resolve(
        jsonResponse({ revision: 2, total_pending_count: 1, replies: [reply('msg-live')] })
      );
    });
    await controller.dismissCard('msg-live');
    expect(controller.getState().replyCards.map((c) => c.message_id)).toEqual(['msg-comp']);
    sockets[0].receive(card('msg-live', { playback_state: 'pending', arrival_seq: 3 }));
    expect(controller.getState().replyCards.map((c) => c.message_id)).toEqual(['msg-comp']);
  });

  it('ignores stale history responses after account teardown and experiment disable', async () => {
    const d1 = deferred<Response>();
    stubFetch(() => d1.promise);

    const { controller } = harness();
    const p1 = controller.hydrateInteractionHistory();
    controller.teardown('account_teardown');
    d1.resolve(
      jsonResponse({
        dispatches: [
          {
            messageId: 'stale-disp',
            dispatchedAt: '2026-06-01T10:00:00Z',
            recipientSlug: 'builder',
            accepted: true,
          },
        ],
        completedReplies: [],
      })
    );
    await p1;
    expect(controller.getState().feedItems).toHaveLength(0);
    expect(controller.getState().historyHydration).toBe('idle');

    // Experiment disabled mid-flight also discards stale response.
    const d2 = deferred<Response>();
    stubFetch(() => d2.promise);
    const p2 = controller.hydrateInteractionHistory();
    publishVoiceExperimentChanged(false);
    d2.resolve(
      jsonResponse({
        dispatches: [
          {
            messageId: 'stale-disp-2',
            dispatchedAt: '2026-06-01T10:00:00Z',
            recipientSlug: 'builder',
            accepted: true,
          },
        ],
        completedReplies: [],
      })
    );
    await p2;
    expect(controller.getState().feedItems).toHaveLength(0);
    expect(controller.getState().historyHydration).toBe('idle');
  });

  it('preserves recapOutcome on hydrated pending replies without marking them completed', async () => {
    stubFetch(() =>
      Promise.resolve(
        jsonResponse({
          replies: [
            {
              messageId: 'reply-recapped-completed',
              senderAgentSlug: 'garden-planner',
              projectSlug: 'yard',
              body: 'Basil for the window.',
              state: 'presented',
              createdAt: '2026-06-01T10:00:00Z',
              recappedAt: '2026-06-01T10:01:00Z',
              recapOutcome: 'completed',
            },
            {
              messageId: 'reply-recapped-stopped',
              senderAgentSlug: 'garden-planner',
              projectSlug: 'yard',
              body: 'Mint for the patio.',
              state: 'pending',
              createdAt: '2026-06-01T10:02:00Z',
              recappedAt: '2026-06-01T10:03:00Z',
              recapOutcome: 'stopped',
            },
            {
              messageId: 'reply-unrecapped',
              senderAgentSlug: 'garden-planner',
              projectSlug: 'yard',
              body: 'Thyme for the border.',
              state: 'pending',
              createdAt: '2026-06-01T10:04:00Z',
            },
          ],
        })
      )
    );

    const { controller } = harness();
    await controller.hydratePendingReplies();

    const cards = controller.getState().replyCards;
    expect(cards).toHaveLength(3);
    expect(cards[0]).toMatchObject({
      message_id: 'reply-recapped-completed',
      playback_state: 'interrupted',
      recap_outcome: 'completed',
    });
    expect(cards[1]).toMatchObject({
      message_id: 'reply-recapped-stopped',
      playback_state: 'pending',
      recap_outcome: 'stopped',
    });
    expect(cards[2]).toMatchObject({
      message_id: 'reply-unrecapped',
      playback_state: 'pending',
    });
    expect(cards[2].recap_outcome).toBeUndefined();
  });

  it('rejects stale HTTP hydration responses (revision < maxSeenRevision) and tracks total_pending_count', async () => {
    const dStale = deferred<Response>();
    let call = 0;
    stubFetch(() => {
      call++;
      if (call === 1) {
        return Promise.resolve(
          jsonResponse({
            revision: 10,
            total_pending_count: 5,
            replies: [
              { ...reply('m1'), created_revision: 8 },
              { ...reply('m2'), created_revision: 9 },
            ],
          })
        );
      }
      return dStale.promise;
    });

    const { controller, sockets } = harness();
    await controller.hydratePendingReplies();
    // Includes 3 offscreen paginated pending items (total_pending_count = 5).
    expect(controller.getState().pendingCountKnown).toBe(true);
    expect(controller.getState().pendingCount).toBe(5);
    expect(controller.getState().maxSeenRevision).toBe(10);

    // Start a second hydration that will resolve with a stale revision (9 < 12).
    const pStale = controller.hydratePendingReplies();
    await controller.connect();
    // Newer WS reply.state_changed advances maxSeenRevision to 12 and dismisses m1.
    sockets[0].receive({
      v: 1,
      type: 'reply.state_changed',
      epoch: 1,
      revision: 12,
      kind: 'dismissed',
      dismissed_message_ids: ['m1'],
    });
    expect(controller.getState().maxSeenRevision).toBe(12);
    expect(controller.getState().pendingItems.map((e) => e.card.message_id)).toEqual(['m2']);

    // Stale HTTP response arrives with revision 9 containing m1 -> rejected!
    dStale.resolve(
      jsonResponse({
        revision: 9,
        total_pending_count: 2,
        replies: [reply('m1'), reply('m2')],
      })
    );
    await pStale;
    expect(controller.getState().pendingItems.map((e) => e.card.message_id)).toEqual(['m2']);
    expect(controller.getState().maxSeenRevision).toBe(12);
  });

  it('triggers a bounded follow-up re-hydrate on stale first-load responses and converges when fresh revision arrives', async () => {
    const firstReplies = deferred<Response>();
    const firstInteractions = deferred<Response>();
    let repliesCalls = 0;
    let interactionsCalls = 0;

    stubFetch((url) => {
      if (url.includes('/interactions')) {
        interactionsCalls++;
        if (interactionsCalls === 1) return firstInteractions.promise;
        return Promise.resolve(
          jsonResponse({
            delegateId: 'del-stale',
            revision: 5,
            dispatches: [],
            completedReplies: [
              {
                id: 'r-hist-1',
                messageId: 'm-hist-1',
                senderAgentSlug: 'builder',
                body: 'Completed before reload.',
                state: 'acknowledged',
                ackReason: 'completed',
                createdAt: '2026-06-01T09:50:00Z',
                first_completed_at: '2026-06-01T09:51:00Z',
                updated_revision: 3,
              },
            ],
          })
        );
      }
      repliesCalls++;
      if (repliesCalls === 1) return firstReplies.promise;
      return Promise.resolve(
        jsonResponse({
          delegateId: 'del-stale',
          revision: 5,
          total_pending_count: 2,
          replies: [
            { ...reply('m1'), created_revision: 4 },
            { ...reply('m2'), created_revision: 5 },
          ],
        })
      );
    });

    const { controller, sockets } = harness();
    const pReplies = controller.hydratePendingReplies();
    const pInteractions = controller.hydrateInteractionHistory();

    // A live WS card advances maxSeenRevision to 5 before the initial GETs resolve.
    await controller.connect();
    sockets[0].receive(card('m2', { arrival_seq: 1, revision: 5, created_revision: 5 }));
    expect(controller.getState().pendingCountKnown).toBe(false);

    // Initial GETs resolve with stale revision 4 (< 5) -> each schedules one follow-up GET.
    firstReplies.resolve(
      jsonResponse({
        delegateId: 'del-stale',
        revision: 4,
        total_pending_count: 1,
        replies: [{ ...reply('m1'), created_revision: 4 }],
      })
    );
    firstInteractions.resolve(
      jsonResponse({
        delegateId: 'del-stale',
        revision: 4,
        dispatches: [],
        completedReplies: [],
      })
    );
    await Promise.all([pReplies, pInteractions]);

    await vi.waitFor(() => {
      expect(controller.getState().pendingCountKnown).toBe(true);
      expect(controller.getState().pendingCount).toBe(2);
      expect(controller.getState().previouslyPlayedItems.map((e) => e.card.message_id)).toEqual([
        'm-hist-1',
      ]);
    });
    expect(repliesCalls).toBe(2);
    expect(interactionsCalls).toBe(2);
  });

  it('stops cleanly after one bounded follow-up re-hydrate when responses remain persistently stale', async () => {
    const firstReplies = deferred<Response>();
    let repliesCalls = 0;

    stubFetch((url) => {
      if (url.includes('/interactions')) {
        return Promise.resolve(jsonResponse({ revision: 5, dispatches: [], completedReplies: [] }));
      }
      if (url.includes('/replies')) {
        repliesCalls++;
        if (repliesCalls === 1) return firstReplies.promise;
      }
      return Promise.resolve(
        jsonResponse({
          delegateId: 'del-loop',
          revision: 4,
          total_pending_count: 1,
          replies: [reply('m1')],
        })
      );
    });

    const { controller, sockets } = harness();
    const p = controller.hydratePendingReplies();
    await controller.connect();
    sockets[0].receive(card('m-live', { arrival_seq: 1, revision: 5, created_revision: 5 }));

    firstReplies.resolve(
      jsonResponse({
        delegateId: 'del-loop',
        revision: 4,
        total_pending_count: 1,
        replies: [reply('m1')],
      })
    );
    await p;
    await vi.waitFor(() => expect(controller.getState().hydration).toBe('ready'));

    // Exactly 1 initial GET + 1 bounded follow-up GET (never loops to a 3rd GET).
    expect(repliesCalls).toBe(2);
  });
});
