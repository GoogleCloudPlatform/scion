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

/**
 * Simulated Hub for the Voice recall suite: HTTP mocks for the app shell and
 * the delegate endpoints, and a scripted voice WebSocket. The provider is a
 * simulator only; nothing here talks to a voice or LLM provider.
 */

import type { Page, WebSocketRoute } from '@playwright/test';

import { FrameKind, encodeAudioFrame } from '../../src/client/voice-protocol.js';

export const RECALL_SUBPROTOCOL = 'scion.voice.v1.recall';
export const FEED_SUBPROTOCOL = 'scion.voice.v1.feed';
/** The scripted "now": after the reply below and on the same local day. */
export const NOW = '2026-12-22T22:41:00Z';
export const REPLY_TIME = '2026-12-22T22:10:00Z';

export interface ClientMessage {
  type: string;
  action?: string;
  action_id?: string;
  message_id?: string;
  [key: string]: unknown;
}

export interface MockHubOptions {
  /** Subprotocol the simulated Hub selects. */
  subprotocol?: string;
  /** Session capabilities echoed in session.ready.capabilities. */
  capabilities?: string[];
  /** False simulates a Hub that predates spoken_confirm_v1. Defaults to true. */
  spokenConfirm?: boolean;
  completedReplies?: unknown[];
  /** Mocked responses for GET /api/v1/delegate/sources/{message_id} (S7 contract). */
  sources?: Record<string, { status: number; body: unknown }>;
}

export class MockHub {
  readonly sockets: WebSocketRoute[] = [];
  /** Every JSON control message the browser sent, across all connections. */
  readonly received: ClientMessage[] = [];
  private sessionCounter = 0;
  private capabilities: string[] | undefined;
  spokenConfirm = true;

  constructor(
    readonly page: Page,
    readonly subprotocol: string,
    capabilities?: string[]
  ) {
    this.capabilities = capabilities ? [...capabilities] : undefined;
  }

  /** Overrides the capabilities echoed on subsequent session.ready handshakes. */
  setCapabilities(capabilities?: string[]): void {
    this.capabilities = capabilities ? [...capabilities] : undefined;
  }

  actions(action: string): ClientMessage[] {
    return this.received.filter((m) => m.type === 'card.action' && m.action === action);
  }

  /** Sends a server control message on the newest connection. */
  send(msg: Record<string, unknown>): void {
    const sock = this.sockets[this.sockets.length - 1];
    if (!sock) throw new Error('no voice socket');
    sock.send(JSON.stringify({ v: 1, epoch: 1, ...msg }));
  }

  /**
   * Streams `count` silent PCM16 playback frames (seq `from`..`from+count-1`)
   * on the newest connection, as binary frames the browser renders.
   */
  sendPlaybackFrames(streamId: number, generation: number, from: number, count: number): void {
    const sock = this.sockets[this.sockets.length - 1];
    if (!sock) throw new Error('no voice socket');
    for (let i = 0; i < count; i++) {
      const frame = encodeAudioFrame({
        version: 1,
        kind: FrameKind.Playback,
        flags: 0,
        streamId,
        epoch: 1,
        generation,
        sequence: from + i,
        payload: new Uint8Array(960), // 20 ms of 24 kHz mono PCM16 silence
      });
      sock.send(Buffer.from(frame));
    }
  }

  /** The newest playback.ack of `status` the browser sent for `playbackId`. */
  playbackAck(playbackId: string, status: string): ClientMessage | undefined {
    return this.received
      .filter(
        (m) => m.type === 'playback.ack' && m.playback_id === playbackId && m.status === status
      )
      .pop();
  }

  /** Drops the newest connection from the server side (network loss). */
  drop(): void {
    void this.sockets[this.sockets.length - 1]?.close({ code: 1006, reason: 'network_drop' });
  }

  attach(ws: WebSocketRoute): void {
    this.sockets.push(ws);
    const sessionId = `vs_sim_${++this.sessionCounter}`;
    ws.onMessage((raw) => {
      if (typeof raw !== 'string') return;
      const msg = JSON.parse(raw) as ClientMessage;
      this.received.push(msg);
      if (msg.type === 'session.hello') {
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'session.ready',
            session_id: sessionId,
            epoch: 1,
            audio: {
              encoding: 'pcm16',
              sample_rate_hz: 24000,
              channels: 1,
              frame_duration_ms: 20,
            },
            credit_window_frames: 12,
            idle_timeout_ms: 60000,
            pending_count: 0,
            reconciled: true,
            capabilities: [
              ...(this.spokenConfirm ? ['spoken_confirm_v1'] : []),
              ...(this.capabilities ?? []),
            ],
            ...(this.capabilities?.includes('play_retry_v1') ? { play_retry_v1: true } : {}),
            ...(this.capabilities?.includes('reply_renderer_v1')
              ? { reply_renderer_v1: true }
              : {}),
          })
        );
      }
    });
  }
}

export async function installMockHub(page: Page, opts: MockHubOptions = {}): Promise<MockHub> {
  const subprotocol = opts.subprotocol ?? RECALL_SUBPROTOCOL;
  const hub = new MockHub(page, subprotocol, opts.capabilities);
  hub.spokenConfirm = opts.spokenConfirm ?? true;

  // Fixed clock (timers keep running) so "today at" is deterministic.
  await page.clock.setFixedTime(new Date(NOW));

  await page.addInitScript(() => {
    window.localStorage.setItem('scion-theme', 'light');
    window.__SCION_FEATURES__ = { 'hub.voice_mode': true };
    window.EventSource = class extends EventTarget {
      onopen: (() => void) | null = null;
      onerror: (() => void) | null = null;
      readyState = 1;
      constructor() {
        super();
        queueMicrotask(() => this.onopen?.());
      }
      close(): void {}
    } as unknown as typeof EventSource;
  });

  await page.route('**/api/**', (route) => route.fulfill({ json: {} }));
  await page.route('**/auth/me', (route) =>
    route.fulfill({
      json: { id: 'user-1', email: 'owner@example.test', displayName: 'Owner', role: 'admin' },
    })
  );
  await page.route('**/api/v1/settings/public', (route) => route.fulfill({ json: {} }));
  await page.route('**/api/v1/experiments', (route) =>
    route.fulfill({ json: { experiments: { 'hub.voice_mode': true } } })
  );
  await page.route('**/api/v1/system/status', (route) =>
    route.fulfill({ json: { complete: true } })
  );
  await page.route('**/api/v1/delegate/replies', (route) =>
    route.fulfill({ json: { replies: [] } })
  );
  await page.route('**/api/v1/delegate/interactions', (route) =>
    route.fulfill({
      json: { dispatches: [], completedReplies: opts.completedReplies ?? [] },
    })
  );
  await page.route('**/api/v1/delegate/sources/*', (route) => {
    const url = new URL(route.request().url());
    const id = decodeURIComponent(url.pathname.split('/').pop() ?? '');
    const match = opts.sources?.[id];
    if (match) {
      return route.fulfill({
        status: match.status,
        contentType: 'application/json',
        body: JSON.stringify(match.body),
      });
    }
    return route.fulfill({
      status: 404,
      contentType: 'application/json',
      body: JSON.stringify({
        error: { code: 'source_unavailable', message: 'Source is not available' },
      }),
    });
  });
  await page.routeWebSocket('**/api/v1/voice/ws', (ws) => hub.attach(ws));
  return hub;
}

/** Opens /voice and connects the shared controller (no microphone involved). */
export async function openVoice(page: Page, hub: MockHub): Promise<void> {
  await page.goto('/voice', { waitUntil: 'domcontentloaded' });
  await page.locator('scion-page-voice').waitFor();
  await connectVoice(page, hub);
}

/**
 * Connects the page's own controller singleton (no microphone involved).
 * Routed WebSockets do not perform subprotocol selection, so the socket reports
 * the subprotocol the simulated Hub "selected"; this wraps the already
 * route-aware WebSocket, which is why it runs here and not in an init script.
 */
export async function connectVoice(page: Page, hub: MockHub): Promise<void> {
  await patchSubprotocol(page, hub);
  // The Vite dev server serves the same module instance the page imports.
  await page.evaluate(
    "import('/src/client/voice-controller.ts').then((m) => m.getVoiceController().connect())"
  );
}

/** Makes routed sockets report the simulated Hub's selected subprotocol (no connect). */
export async function patchSubprotocol(page: Page, hub: MockHub): Promise<void> {
  await page.evaluate((negotiated) => {
    const w = window as unknown as { __recallProtocolPatched?: boolean };
    if (w.__recallProtocolPatched) return;
    w.__recallProtocolPatched = true;
    const proto = window.WebSocket.prototype;
    const original = Object.getOwnPropertyDescriptor(proto, 'protocol');
    const assigned = new WeakMap<object, string>();
    Object.defineProperty(proto, 'protocol', {
      configurable: true,
      get(this: WebSocket): string {
        if (String(this.url ?? '').includes('/api/v1/voice/ws')) return negotiated;
        if (assigned.has(this)) return assigned.get(this) ?? '';
        return original?.get ? (original.get.call(this) as string) : '';
      },
      set(this: WebSocket, value: string) {
        assigned.set(this, value);
      },
    });
  }, hub.subprotocol);
}

export const answerSource = (
  state: string,
  extra: Record<string, unknown> = {}
): Record<string, unknown> => ({
  type: 'answer.source',
  utterance_id: 'utt_1',
  request_id: 'req_1',
  state,
  ...(state === 'checking' ? {} : { as_of: NOW }),
  ...extra,
});

export const REPLY_SOURCE = {
  ref: 's1',
  kind: 'reply',
  label: 'Designer · Alpha',
  agent: 'designer',
  project: 'alpha',
  recorded_at: REPLY_TIME,
  mentions: ['by three'],
  heard: 'played',
  verified_link: true,
  card_ref: { message_id: 'msg_9', kind: 'reply' },
};

export const ASK = { action_id: 'act_1', label: 'Designer · Alpha' };

export const caption = (
  speaker: 'user' | 'assistant',
  text: string,
  spanId: string
): Record<string, unknown> => ({
  type: 'caption.update',
  speaker,
  span_id: spanId,
  seq: 1,
  text,
  final: true,
  utterance_id: 'utt_1',
});
