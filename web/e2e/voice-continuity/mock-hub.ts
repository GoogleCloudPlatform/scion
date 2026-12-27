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
 * Simulated Hub for Voice Mode continuity browser acceptance tests
 * (ptone/scion#12550). Offline only: zero credentials, zero real provider calls,
 * zero raw conversation logs, zero microphone recordings.
 */

import type { Page, WebSocketRoute } from '@playwright/test';

export const EXT_SUBPROTOCOL = 'scion.voice.v1.ext';
export const BASE_TIME = '2026-12-23T22:00:00Z';

export interface ClientMessage {
  type: string;
  action?: string;
  message_id?: string;
  continuation_id?: string;
  device_id?: string;
  claim_playback?: boolean;
  capabilities?: string[];
  [key: string]: unknown;
}

export interface ContinuityHttpState {
  status?: number;
  body: Record<string, unknown>;
}

export interface MockContinuityHubOptions {
  readonly subprotocol?: string;
  readonly playbackOwner?: boolean;
  readonly playbackLeaseGeneration?: number;
  readonly continuityDegraded?: boolean;
  readonly continuationId?: string;
  readonly initialHttpStatus?: ContinuityHttpState;
  readonly pendingReplies?: unknown[];
}

export class MockContinuityHub {
  readonly sockets: WebSocketRoute[] = [];
  readonly received: ClientMessage[] = [];
  readonly continuityRequests: Array<{ continuation?: string; deviceId?: string }> = [];
  private sessionCounter = 0;

  playbackOwner: boolean;
  playbackLeaseGeneration: number;
  continuityDegraded: boolean;
  continuationId: string;
  unresolvedIntentsOnReady: unknown[] = [];
  httpState: ContinuityHttpState;

  constructor(
    readonly page: Page,
    readonly subprotocol: string,
    opts: MockContinuityHubOptions
  ) {
    this.playbackOwner = opts.playbackOwner ?? true;
    this.playbackLeaseGeneration = opts.playbackLeaseGeneration ?? 1;
    this.continuityDegraded = opts.continuityDegraded ?? false;
    this.continuationId = opts.continuationId ?? 'vc_sim_continuation_001';
    this.httpState = opts.initialHttpStatus ?? {
      status: 200,
      body: {
        degraded: this.continuityDegraded,
        continuation_verified: false,
        playback_lease: {
          owner: this.playbackOwner,
          active_elsewhere: !this.playbackOwner && !this.continuityDegraded,
          generation: this.playbackLeaseGeneration,
        },
        unresolved_intents: [],
        replay_offered_reply_ids: [],
      },
    };
  }

  send(msg: Record<string, unknown>): void {
    const sock = this.sockets[this.sockets.length - 1];
    if (!sock) throw new Error('no voice socket');
    sock.send(JSON.stringify({ v: 1, epoch: 1, ...msg }));
  }

  drop(): void {
    void this.sockets[this.sockets.length - 1]?.close({ code: 1006, reason: 'hub_failover' });
  }

  attach(ws: WebSocketRoute): void {
    this.sockets.push(ws);
    const sessionId = `vs_sim_hub_${++this.sessionCounter}`;
    ws.onMessage((raw) => {
      if (typeof raw !== 'string') return;
      const msg = JSON.parse(raw) as ClientMessage;
      this.received.push(msg);

      if (msg.type === 'session.hello') {
        const verified =
          typeof msg.continuation_id === 'string' && msg.continuation_id === this.continuationId;
        if (msg.claim_playback === true && !this.continuityDegraded) {
          this.playbackOwner = true;
          this.playbackLeaseGeneration++;
        }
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
            capabilities: ['spoken_confirm_v1', 'continuity', 'draft', 'play_retry_v1', 'diag_v1'],
            continuation_id: this.continuationId,
            continuation_verified: verified,
            playback_owner: this.continuityDegraded ? false : this.playbackOwner,
            playback_lease_generation: this.playbackLeaseGeneration,
            continuity_degraded: this.continuityDegraded,
            ...(this.unresolvedIntentsOnReady.length > 0
              ? { unresolved_intents: this.unresolvedIntentsOnReady }
              : {}),
          })
        );
      } else if (msg.type === 'playback.claim') {
        if (msg.action === 'claim' && !this.continuityDegraded) {
          this.playbackOwner = true;
          this.playbackLeaseGeneration++;
          ws.send(
            JSON.stringify({
              v: 1,
              type: 'playback.lease',
              epoch: 1,
              owner: true,
              generation: this.playbackLeaseGeneration,
              reason: 'claimed',
            })
          );
        } else if (msg.action === 'release') {
          this.playbackOwner = false;
          ws.send(
            JSON.stringify({
              v: 1,
              type: 'playback.lease',
              epoch: 1,
              owner: false,
              generation: this.playbackLeaseGeneration,
              reason: 'released',
            })
          );
        }
      }
    });
  }
}

export async function installMockContinuityHub(
  page: Page,
  opts: MockContinuityHubOptions = {}
): Promise<MockContinuityHub> {
  const subprotocol = opts.subprotocol ?? EXT_SUBPROTOCOL;
  const hub = new MockContinuityHub(page, subprotocol, opts);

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
    route.fulfill({ json: { replies: opts.pendingReplies ?? [] } })
  );
  await page.route('**/api/v1/delegate/interactions', (route) =>
    route.fulfill({ json: { dispatches: [], completedReplies: [] } })
  );
  await page.route('**/api/v1/voice/voices', (route) =>
    route.fulfill({ json: { provider: 'simulator', voices: [] } })
  );
  await page.route('**/api/v1/voice/continuity', (route) => {
    const headers = route.request().headers();
    hub.continuityRequests.push({
      continuation: headers['x-voice-continuation'],
      deviceId: headers['x-voice-device-id'],
    });
    return route.fulfill({
      status: hub.httpState.status ?? 200,
      contentType: 'application/json',
      body: JSON.stringify(hub.httpState.body),
    });
  });
  await page.routeWebSocket('**/api/v1/voice/ws', (ws) => hub.attach(ws));
  return hub;
}

export async function connectVoice(
  page: Page,
  hub: MockContinuityHub,
  opts: { claimPlayback?: boolean } = {}
): Promise<void> {
  await page.evaluate((negotiated) => {
    const w = window as unknown as { __continuityProtocolPatched?: boolean };
    if (w.__continuityProtocolPatched) return;
    w.__continuityProtocolPatched = true;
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

  await page.evaluate(async (claimPlayback) => {
    const mod = (await import('/src/client/voice-controller.ts')) as {
      getVoiceController: () => { connect: (o?: { claimPlayback?: boolean }) => Promise<void> };
    };
    await mod.getVoiceController().connect({ claimPlayback });
  }, Boolean(opts.claimPlayback));
}

export async function openVoice(
  page: Page,
  hub: MockContinuityHub,
  opts: { claimPlayback?: boolean } = {}
): Promise<void> {
  await page.goto('/voice', { waitUntil: 'domcontentloaded' });
  await page.locator('scion-page-voice').waitFor();
  await connectVoice(page, hub, opts);
}
