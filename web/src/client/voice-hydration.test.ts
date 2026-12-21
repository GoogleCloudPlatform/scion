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
    stubFetch(() => Promise.resolve(jsonResponse({ replies: [reply('m1')] })));
    const { controller } = harness();
    await controller.hydratePendingReplies();
    await controller.connect();
    const d = deferred<Response>();
    stubFetch(() => d.promise);
    const p = controller.hydratePendingReplies();
    controller.dismissCard('m1');
    expect(controller.getState().replyCards).toHaveLength(0);
    d.resolve(jsonResponse({ replies: [reply('m1')] }));
    await p;
    expect(controller.getState().replyCards).toHaveLength(0);
  });

  it('does not remove a card locally when Dismiss is not accepted while disconnected', async () => {
    stubFetch(() => Promise.resolve(jsonResponse({ replies: [reply('m1')] })));
    const { controller } = harness();
    await controller.hydratePendingReplies();
    controller.dismissCard('m1');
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
    // Disconnected card actions are not accepted, so nothing is removed or marked displayed.
    controller.dismissCard('m1');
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
});
