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
 * Offline simulated Hub for Voice Mode direct-answers browser acceptance.
 * Mocks HTTP shell/delegate endpoints and scripts the voice WebSocket.
 */

import type { Page, WebSocketRoute } from '@playwright/test';

export const RECALL_SUBPROTOCOL = 'scion.voice.v1.recall';
/** Fixed local-day clock: 22:41Z = 17:41 in America/New_York. */
export const NOW = '2026-12-22T22:41:00Z';
/** Prior assistant answer timestamp: 22:10Z = 17:10 in America/New_York. */
export const PRIOR_ANSWER_TIME = '2026-12-22T22:10:00Z';
/** Project count observation timestamp: 22:12Z = 17:12 in America/New_York. */
export const CHECKED_TIME = '2026-12-22T22:12:00Z';

export interface ClientMessage {
  type: string;
  capabilities?: string[];
  [key: string]: unknown;
}

export class MockDirectAnswersHub {
  readonly sockets: WebSocketRoute[] = [];
  readonly received: ClientMessage[] = [];
  private sessionCounter = 0;
  private epochCounter = 0;

  constructor(
    readonly page: Page,
    readonly subprotocol: string = RECALL_SUBPROTOCOL
  ) {}

  send(msg: Record<string, unknown>): void {
    const sock = this.sockets[this.sockets.length - 1];
    if (!sock) throw new Error('no voice socket');
    sock.send(JSON.stringify({ v: 1, epoch: this.epochCounter || 1, ...msg }));
  }

  drop(): void {
    void this.sockets[this.sockets.length - 1]?.close({ code: 1006, reason: 'network_drop' });
  }

  attach(ws: WebSocketRoute): void {
    this.sockets.push(ws);
    const sessionId = `vs_da_sim_${++this.sessionCounter}`;
    const epoch = ++this.epochCounter;
    ws.onMessage((raw) => {
      if (typeof raw !== 'string') return;
      const msg = JSON.parse(raw) as ClientMessage;
      this.received.push(msg);
      if (msg.type === 'session.hello') {
        const granted = (msg.capabilities ?? []).filter((c) =>
          ['spoken_confirm_v1', 'direct_answers', 'recall'].includes(c)
        );
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'session.ready',
            session_id: sessionId,
            epoch,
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
            capabilities: granted,
          })
        );
      }
    });
  }
}

export async function installMockHub(page: Page): Promise<MockDirectAnswersHub> {
  const hub = new MockDirectAnswersHub(page);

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
    route.fulfill({ json: { dispatches: [], completedReplies: [] } })
  );
  await page.routeWebSocket('**/api/v1/voice/ws', (ws) => hub.attach(ws));
  return hub;
}

export async function connectVoice(page: Page, hub: MockDirectAnswersHub): Promise<void> {
  await page.evaluate((negotiated) => {
    const w = window as unknown as { __daProtocolPatched?: boolean };
    if (w.__daProtocolPatched) return;
    w.__daProtocolPatched = true;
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

  await page.evaluate(
    "import('/src/client/voice-controller.ts').then((m) => m.getVoiceController().connect())"
  );
}

export async function openVoice(page: Page, hub: MockDirectAnswersHub): Promise<void> {
  await page.goto('/voice', { waitUntil: 'domcontentloaded' });
  await page.locator('scion-page-voice').waitFor();
  await connectVoice(page, hub);
}
