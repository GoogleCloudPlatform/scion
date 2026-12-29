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

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { defaultAudioFormat, type AudioFormat } from './voice-protocol.js';
import type {
  VoiceAudioCaptureSession,
  VoiceAudioEngine,
  VoicePlaybackFrameOptions,
  VoicePlaybackRenderedMeta,
} from './voice-audio.js';
import { VoiceController } from './voice-controller.js';
import {
  getVoiceProactiveStore,
  resetVoiceProactiveStoreForTests,
  type VoiceProactiveStore,
  type VoiceProactiveUpdate,
} from './voice-proactive.js';
import { stateManager } from './state.js';
import '../components/shared/voice-updates-panel.js';
import type { ScionVoiceUpdatesPanel } from '../components/shared/voice-updates-panel.js';

const ARCHIVED_STATUSES = new Set(['dismissed', 'superseded', 'expired']);

class FakeAudioEngine implements VoiceAudioEngine {
  enqueuedFrames: Array<{ generation: number; seq: number }> = [];
  beganAttempts: Array<{ generation: number; isCue?: boolean | undefined }> = [];
  endedAttempts: Array<number | undefined> = [];
  disposed = false;

  acquireMicrophone(): Promise<MediaStream> {
    return Promise.resolve({
      getTracks: () => [],
      getAudioTracks: () => [],
    } as unknown as MediaStream);
  }

  stopMediaStream(): void {}

  startCaptureWorklet(): Promise<VoiceAudioCaptureSession> {
    return Promise.resolve({ stop: () => {} });
  }

  enqueuePlaybackFrame(
    generation: number,
    seq: number,
    _pcm: Uint8Array,
    _format: AudioFormat,
    _onRendered: (
      generation: number,
      seq: number,
      queueDepth?: number,
      meta?: VoicePlaybackRenderedMeta
    ) => void,
    _options?: VoicePlaybackFrameOptions
  ): Promise<void> {
    this.enqueuedFrames.push({ generation, seq });
    return Promise.resolve();
  }

  beginPlaybackAttempt(generation: number, options?: VoicePlaybackFrameOptions): void {
    this.beganAttempts.push({ generation, isCue: options?.isCue });
  }

  endPlaybackAttempt(generation?: number): void {
    this.endedAttempts.push(generation);
  }

  setUnderrunListener(): void {}
  setGapListener(): void {}
  setOutputInterruptionListener(): void {}
  isOutputRunning(): boolean {
    return true;
  }
  setQueueDropListener(): void {}
  flushPlayback(): void {}
  dispose(): void {
    this.disposed = true;
  }
}

class MockSocket {
  static readonly OPEN = 1;
  static readonly CLOSED = 3;
  binaryType: BinaryType = 'arraybuffer';
  readyState = MockSocket.OPEN;
  protocols: string[] = [];
  protocol = 'scion.voice.v1.ext';
  sent: Array<string | ArrayBuffer> = [];
  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;

  send(data: string | ArrayBuffer): void {
    this.sent.push(data);
  }

  close(code = 1000, reason = ''): void {
    this.readyState = MockSocket.CLOSED;
    this.onclose?.({ code, reason } as CloseEvent);
  }

  openOnly(): void {
    this.readyState = MockSocket.OPEN;
    this.onopen?.(new Event('open'));
  }

  sendReady(
    opts: {
      sessionId?: string;
      epoch?: number;
      capabilities?: string[];
      proactivePendingCount?: number;
      omitPendingCount?: boolean;
    } = {}
  ): void {
    const payload: Record<string, unknown> = {
      v: 1,
      type: 'session.ready',
      session_id: opts.sessionId ?? 'vs_wake_1',
      epoch: opts.epoch ?? 1,
      audio: defaultAudioFormat(),
      credit_window_frames: 12,
      idle_timeout_ms: 60000,
      pending_count: 0,
      reconciled: true,
      capabilities: opts.capabilities ?? ['spoken_confirm_v1', 'continuity', 'proactive'],
      continuation_id: 'vc_wake_1',
      playback_owner: true,
      playback_lease_generation: 1,
    };
    if (!opts.omitPendingCount && opts.proactivePendingCount !== undefined) {
      payload.proactive_pending_count = opts.proactivePendingCount;
    }
    this.onmessage?.({ data: JSON.stringify(payload) } as MessageEvent);
  }

  receive(msg: Record<string, unknown>): void {
    this.onmessage?.({ data: JSON.stringify(msg) } as MessageEvent);
  }

  drop(code = 1006, reason = ''): void {
    this.readyState = MockSocket.CLOSED;
    this.onclose?.({ code, reason } as CloseEvent);
  }
}

function makeUpdate(over: Partial<VoiceProactiveUpdate> = {}): VoiceProactiveUpdate {
  return {
    id: 'upd-alpha',
    owner_user_id: 'user-synth',
    source_key: 'message:msg-alpha',
    source_message_id: 'msg-alpha',
    source_conversation_id: 'conv-alpha',
    project_id: 'proj-synth',
    sender_agent_id: 'agent-alpha',
    sender_agent_slug: 'SenderAlpha',
    project_slug: 'SynthProj',
    category: 'blocker',
    topic_revision: 1,
    topic_state: 'open',
    summary: 'Authorized synthetic update from SenderAlpha.',
    delivery_status: 'pending',
    seen_at: null,
    snooze_next_session: false,
    claimed_lease_gen: 0,
    attempt_state: 'none',
    cursor_seq: 1,
    revision: 1,
    created_at: '2026-12-29T10:00:00Z',
    updated_at: '2026-12-29T10:00:00Z',
    expires_at: '2027-01-05T10:00:00Z',
    ...over,
  };
}

function jsonRes(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function createDeferred<T>(): { promise: Promise<T>; resolve: (v: T) => void } {
  let resolve!: (v: T) => void;
  const promise = new Promise<T>((r) => {
    resolve = r;
  });
  return { promise, resolve };
}

async function flush(rounds = 12): Promise<void> {
  for (let i = 0; i < rounds; i++) {
    await Promise.resolve();
  }
}

class SyntheticUpdatesHub {
  rows: VoiceProactiveUpdate[] = [];
  private seq = 0;
  readonly getCursors: number[] = [];
  readonly playActions: string[] = [];
  readonly markSeenIds: string[] = [];
  inFlightGets = 0;
  maxConcurrentGets = 0;
  nextGetGate: Promise<void> | null = null;
  forceGetStatus: number | null = null;

  insert(over: Partial<VoiceProactiveUpdate>): VoiceProactiveUpdate {
    this.seq += 1;
    const row = makeUpdate({ ...over, cursor_seq: this.seq, revision: 1 });
    this.rows.push(row);
    return row;
  }

  async handleFetch(input: RequestInfo | URL, init?: RequestInit): Promise<Response> {
    const url = new URL(
      typeof input === 'string' ? input : input instanceof Request ? input.url : input.toString(),
      'http://localhost'
    );
    if (url.pathname === '/api/v1/voice/proactive/preferences') {
      return jsonRes({ delivery_mode: 'spoken_when_eligible', revision: 1 });
    }
    if (url.pathname === '/api/v1/voice/proactive/devices/vi_synth') {
      return jsonRes({
        installation_id: 'vi_synth',
        device_label: 'This device',
        allow_announcements: false,
        muted: false,
        revision: 1,
      });
    }
    if (url.pathname === '/api/v1/delegate/replies') {
      return jsonRes({ replies: [], revision: 1, total_pending_count: 0 });
    }
    if (url.pathname === '/api/v1/voice/interactions') {
      return jsonRes({ interactions: [], total: 0 });
    }
    if (url.pathname === '/api/v1/voice/updates' && (!init?.method || init.method === 'GET')) {
      this.inFlightGets += 1;
      this.maxConcurrentGets = Math.max(this.maxConcurrentGets, this.inFlightGets);
      try {
        const cursor = Number(url.searchParams.get('cursor') ?? '0');
        const includeArchived = url.searchParams.get('include_archived') === 'true';
        this.getCursors.push(cursor);
        const snapshotRows = [...this.rows];
        const statusSnapshot = this.forceGetStatus;
        if (this.nextGetGate) {
          const gate = this.nextGetGate;
          this.nextGetGate = null;
          await gate;
        }
        if (statusSnapshot !== null) {
          return jsonRes(
            { error: { code: 'forbidden', message: 'Access revoked' } },
            statusSnapshot
          );
        }
        const filtered = snapshotRows
          .filter((r) => r.cursor_seq > cursor)
          .filter((r) => includeArchived || !ARCHIVED_STATUSES.has(r.delivery_status))
          .sort((a, b) => a.cursor_seq - b.cursor_seq);
        const nextCursor = filtered.reduce((m, r) => Math.max(m, r.cursor_seq), cursor);
        const unread = snapshotRows.filter(
          (r) =>
            !r.seen_at &&
            (r.delivery_status === 'pending' ||
              r.delivery_status === 'card_only' ||
              r.delivery_status === 'catch_up')
        ).length;
        return jsonRes({
          updates: filtered,
          next_cursor: nextCursor,
          server_time: '2026-12-29T10:10:00Z',
          unread_pending_count: unread,
        });
      } finally {
        this.inFlightGets -= 1;
      }
    }
    const actionMatch = url.pathname.match(/^\/api\/v1\/voice\/updates\/([^/]+)\/action$/);
    if (actionMatch && init?.method === 'POST') {
      const id = decodeURIComponent(actionMatch[1]!);
      const idx = this.rows.findIndex((r) => r.id === id);
      if (idx < 0) return jsonRes({ error: { code: 'not_found' } }, 404);
      const body = JSON.parse(typeof init.body === 'string' ? init.body : '{}') as {
        action: string;
        expected_revision: number;
      };
      if (body.action === 'play') this.playActions.push(id);
      if (body.action === 'mark_seen') this.markSeenIds.push(id);
      const cur = this.rows[idx]!;
      if (cur.revision !== body.expected_revision) {
        return jsonRes({ error: { code: 'revision_conflict' } }, 409);
      }
      this.seq += 1;
      const updated: VoiceProactiveUpdate = {
        ...cur,
        revision: cur.revision + 1,
        cursor_seq: this.seq,
        seen_at: body.action === 'mark_seen' ? '2026-12-29T10:00:05Z' : (cur.seen_at ?? null),
      };
      this.rows[idx] = updated;
      return jsonRes({ update: updated });
    }
    return jsonRes({ error: { code: 'not_found' } }, 404);
  }
}

function renderedIds(el: ScionVoiceUpdatesPanel): string[] {
  return Array.from(el.shadowRoot?.querySelectorAll('[data-update-card]') ?? []).map(
    (n) => n.getAttribute('data-update-card') ?? ''
  );
}

describe('VoiceController proactive updates wake paths (session.ready, proactive.digest, proactive.card)', () => {
  let store: VoiceProactiveStore;
  let controllers: VoiceController[];
  let originalVisibility: PropertyDescriptor | undefined;

  function setVisibility(state: 'visible' | 'hidden'): void {
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => state,
    });
  }

  function createControllerHarness(): {
    controller: VoiceController;
    audio: FakeAudioEngine;
    sockets: MockSocket[];
  } {
    const audio = new FakeAudioEngine();
    const sockets: MockSocket[] = [];
    const controller = new VoiceController({
      audioEngine: audio,
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: (_url, protocols) => {
          const s = new MockSocket();
          s.protocols = [...protocols];
          sockets.push(s);
          queueMicrotask(() => s.openOnly());
          return s as unknown as WebSocket;
        },
      },
    });
    controllers.push(controller);
    return { controller, audio, sockets };
  }

  async function mountPanel(controller: VoiceController): Promise<ScionVoiceUpdatesPanel> {
    const el = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
    el.store = store;
    el.manualPlayController = controller;
    document.body.appendChild(el);
    await flush(16);
    await el.updateComplete;
    return el;
  }

  beforeEach(() => {
    controllers = [];
    originalVisibility = Object.getOwnPropertyDescriptor(document, 'visibilityState');
    setVisibility('visible');
    resetVoiceProactiveStoreForTests();
    store = getVoiceProactiveStore();
  });

  afterEach(() => {
    for (const c of controllers) {
      c.disconnect();
      c.destroyForTests();
    }
    document.body.innerHTML = '';
    if (originalVisibility) {
      Object.defineProperty(document, 'visibilityState', originalVisibility);
    } else {
      delete (document as unknown as Record<string, unknown>).visibilityState;
    }
    resetVoiceProactiveStoreForTests();
    vi.restoreAllMocks();
  });

  it('reconciles missed SSE during disconnect on reconnect session.ready while first item stays pending', async () => {
    const hub = new SyntheticUpdatesHub();
    hub.insert({
      id: 'upd-alpha',
      delivery_status: 'pending',
      created_at: '2026-12-29T11:41:17Z',
    });
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => hub.handleFetch(input, init));

    const { controller, audio, sockets } = createControllerHarness();
    void controller.connect();
    await vi.waitFor(() => expect(sockets.length).toBe(1));
    sockets[0]!.sendReady({ sessionId: 'vs_1', epoch: 1, proactivePendingCount: 1 });

    const el = await mountPanel(controller);
    expect(renderedIds(el)).toEqual(['upd-alpha']);

    sockets[0]!.drop(1006, 'offline');
    hub.insert({
      id: 'upd-beta',
      source_key: 'message:msg-beta',
      source_message_id: 'msg-beta',
      sender_agent_id: 'agent-beta',
      sender_agent_slug: 'SenderBeta',
      summary: 'Authorized update from SenderBeta during disconnect.',
      delivery_status: 'pending',
      created_at: '2026-12-29T11:43:46Z',
    });

    void controller.connect();
    await vi.waitFor(() => expect(sockets.length).toBe(2));
    sockets[1]!.sendReady({ sessionId: 'vs_2', epoch: 1, proactivePendingCount: 2 });
    await flush(16);
    await el.updateComplete;

    expect(renderedIds(el)).toEqual(['upd-beta', 'upd-alpha']);
    expect(hub.playActions).toEqual([]);
    expect(audio.enqueuedFrames).toHaveLength(0);
  });

  it('refreshes mounted panel on session.ready even when badge count is unchanged', async () => {
    const hub = new SyntheticUpdatesHub();
    hub.insert({
      id: 'upd-alpha',
      delivery_status: 'pending',
      seen_at: '2026-12-29T10:00:01Z',
      created_at: '2026-12-29T10:00:00Z',
    });
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => hub.handleFetch(input, init));

    const { controller, sockets } = createControllerHarness();
    void controller.connect();
    await vi.waitFor(() => expect(sockets.length).toBe(1));
    sockets[0]!.sendReady({ sessionId: 'vs_u1', epoch: 1, proactivePendingCount: 0 });

    const el = await mountPanel(controller);
    expect(renderedIds(el)).toEqual(['upd-alpha']);
    expect(store.getState().unreadPendingCount).toBe(0);

    sockets[0]!.drop(1006, 'offline');
    hub.insert({
      id: 'upd-beta',
      source_key: 'message:msg-beta',
      source_message_id: 'msg-beta',
      sender_agent_id: 'agent-beta',
      sender_agent_slug: 'SenderBeta',
      summary: 'Update arriving with unchanged badge count.',
      delivery_status: 'card_only',
      seen_at: '2026-12-29T10:02:00Z',
      created_at: '2026-12-29T10:02:00Z',
    });

    void controller.connect();
    await vi.waitFor(() => expect(sockets.length).toBe(2));
    sockets[1]!.sendReady({ sessionId: 'vs_u2', epoch: 1, proactivePendingCount: 0 });
    await flush(16);
    await el.updateComplete;

    expect(store.getState().unreadPendingCount).toBe(0);
    expect(renderedIds(el)).toEqual(['upd-beta', 'upd-alpha']);
  });

  it('wakes mounted panel on proactive.digest without SSE or raw WS payload leakage', async () => {
    const hub = new SyntheticUpdatesHub();
    hub.insert({
      id: 'upd-alpha',
      delivery_status: 'pending',
      created_at: '2026-12-29T10:00:00Z',
    });
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => hub.handleFetch(input, init));

    const { controller, audio, sockets } = createControllerHarness();
    void controller.connect();
    await vi.waitFor(() => expect(sockets.length).toBe(1));
    sockets[0]!.sendReady({ sessionId: 'vs_d1', epoch: 1, proactivePendingCount: 1 });

    const el = await mountPanel(controller);
    expect(renderedIds(el)).toEqual(['upd-alpha']);

    hub.insert({
      id: 'upd-beta',
      source_key: 'message:msg-beta',
      source_message_id: 'msg-beta',
      sender_agent_id: 'agent-beta',
      sender_agent_slug: 'SenderBeta',
      summary: 'Authorized HTTP summary for Beta via digest.',
      delivery_status: 'pending',
      created_at: '2026-12-29T10:03:00Z',
    });

    sockets[0]!.receive({
      v: 1,
      type: 'proactive.digest',
      epoch: 1,
      digest_id: 'dig_1',
      update_ids: ['upd-alpha', 'upd-beta'],
      update_count: 2,
      project_count: 1,
      prompt: 'UNTRUSTED_RAW_DIGEST_PROMPT_MUST_NOT_RENDER',
    });
    await flush(16);
    await el.updateComplete;

    expect(renderedIds(el)).toEqual(['upd-beta', 'upd-alpha']);
    expect(el.shadowRoot?.textContent).toContain('Authorized HTTP summary for Beta via digest.');
    expect(el.shadowRoot?.textContent).not.toContain('UNTRUSTED_RAW_DIGEST_PROMPT_MUST_NOT_RENDER');
    expect(hub.playActions).toEqual([]);
    expect(audio.enqueuedFrames).toHaveLength(0);
  });

  it('refreshes mounted panel on proactive.digest even when badge count is unchanged', async () => {
    setVisibility('hidden');
    const hub = new SyntheticUpdatesHub();
    hub.insert({
      id: 'upd-alpha',
      delivery_status: 'pending',
      seen_at: null,
      created_at: '2026-12-29T10:00:00Z',
    });
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => hub.handleFetch(input, init));

    const { controller, sockets } = createControllerHarness();
    void controller.connect();
    await vi.waitFor(() => expect(sockets.length).toBe(1));
    sockets[0]!.sendReady({ sessionId: 'vs_du1', epoch: 1, proactivePendingCount: 1 });

    const el = await mountPanel(controller);
    expect(renderedIds(el)).toEqual(['upd-alpha']);
    expect(store.getState().unreadPendingCount).toBe(1);

    hub.insert({
      id: 'upd-beta',
      source_key: 'message:msg-beta',
      source_message_id: 'msg-beta',
      sender_agent_id: 'agent-beta',
      sender_agent_slug: 'SenderBeta',
      summary: 'Digest update with unchanged unread badge.',
      delivery_status: 'catch_up',
      seen_at: '2026-12-29T10:03:00Z',
      created_at: '2026-12-29T10:03:00Z',
    });

    sockets[0]!.receive({
      v: 1,
      type: 'proactive.digest',
      epoch: 1,
      digest_id: 'dig_unchanged',
      update_ids: ['upd-alpha', 'upd-beta'],
      update_count: 2,
      project_count: 1,
      prompt: 'Two updates waiting.',
    });
    await flush(16);
    await el.updateComplete;

    expect(store.getState().unreadPendingCount).toBe(1);
    expect(renderedIds(el)).toEqual(['upd-beta', 'upd-alpha']);
  });

  it('renders repeat delivery minutes later with reconnect while first item stays pending', async () => {
    const hub = new SyntheticUpdatesHub();
    hub.insert({
      id: 'upd-alpha',
      delivery_status: 'pending',
      created_at: '2026-12-29T10:00:00Z',
    });
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => hub.handleFetch(input, init));

    const { controller, sockets } = createControllerHarness();
    void controller.connect();
    await vi.waitFor(() => expect(sockets.length).toBe(1));
    sockets[0]!.sendReady({ sessionId: 'vs_r1', epoch: 1, proactivePendingCount: 1 });

    const el = await mountPanel(controller);
    expect(renderedIds(el)).toEqual(['upd-alpha']);

    sockets[0]!.drop(1006, 'offline-1');
    hub.insert({
      id: 'upd-beta-1',
      source_key: 'message:msg-beta-1',
      source_message_id: 'msg-beta-1',
      sender_agent_id: 'agent-beta',
      sender_agent_slug: 'SenderBeta',
      summary: 'First update from SenderBeta.',
      delivery_status: 'pending',
      created_at: '2026-12-29T10:02:00Z',
    });
    void controller.connect();
    await vi.waitFor(() => expect(sockets.length).toBe(2));
    sockets[1]!.sendReady({ sessionId: 'vs_r2', epoch: 1, proactivePendingCount: 2 });
    await flush(16);
    await el.updateComplete;
    expect(renderedIds(el)).toEqual(['upd-beta-1', 'upd-alpha']);

    sockets[1]!.drop(1006, 'offline-2');
    hub.insert({
      id: 'upd-beta-2',
      source_key: 'message:msg-beta-2',
      source_message_id: 'msg-beta-2',
      sender_agent_id: 'agent-beta',
      sender_agent_slug: 'SenderBeta',
      summary: 'Repeat update from SenderBeta minutes later.',
      delivery_status: 'pending',
      created_at: '2026-12-29T10:08:00Z',
    });
    void controller.connect();
    await vi.waitFor(() => expect(sockets.length).toBe(3));
    sockets[2]!.sendReady({ sessionId: 'vs_r3', epoch: 1, proactivePendingCount: 3 });
    await flush(16);
    await el.updateComplete;
    expect(renderedIds(el)).toEqual(['upd-beta-2', 'upd-beta-1', 'upd-alpha']);
  });

  it('renders repeat delivery minutes later without reconnect via proactive.digest', async () => {
    const hub = new SyntheticUpdatesHub();
    hub.insert({
      id: 'upd-alpha',
      delivery_status: 'pending',
      created_at: '2026-12-29T10:00:00Z',
    });
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => hub.handleFetch(input, init));

    const { controller, sockets } = createControllerHarness();
    void controller.connect();
    await vi.waitFor(() => expect(sockets.length).toBe(1));
    sockets[0]!.sendReady({ sessionId: 'vs_nr1', epoch: 1, proactivePendingCount: 1 });

    const el = await mountPanel(controller);
    expect(renderedIds(el)).toEqual(['upd-alpha']);

    hub.insert({
      id: 'upd-beta-1',
      source_key: 'message:msg-beta-1',
      source_message_id: 'msg-beta-1',
      sender_agent_id: 'agent-beta',
      sender_agent_slug: 'SenderBeta',
      summary: 'First Beta update without reconnect.',
      delivery_status: 'pending',
      created_at: '2026-12-29T10:02:00Z',
    });
    sockets[0]!.receive({
      v: 1,
      type: 'proactive.digest',
      epoch: 1,
      digest_id: 'dig_t2',
      update_ids: ['upd-alpha', 'upd-beta-1'],
      update_count: 2,
      project_count: 1,
      prompt: 'Digest at T+2m.',
    });
    await flush(16);
    await el.updateComplete;
    expect(renderedIds(el)).toEqual(['upd-beta-1', 'upd-alpha']);

    hub.insert({
      id: 'upd-beta-2',
      source_key: 'message:msg-beta-2',
      source_message_id: 'msg-beta-2',
      sender_agent_id: 'agent-beta',
      sender_agent_slug: 'SenderBeta',
      summary: 'Repeat Beta update minutes later without reconnect.',
      delivery_status: 'pending',
      created_at: '2026-12-29T10:08:00Z',
    });
    sockets[0]!.receive({
      v: 1,
      type: 'proactive.digest',
      epoch: 1,
      digest_id: 'dig_t8',
      update_ids: ['upd-alpha', 'upd-beta-1', 'upd-beta-2'],
      update_count: 3,
      project_count: 1,
      prompt: 'Digest at T+8m.',
    });
    await flush(16);
    await el.updateComplete;
    expect(renderedIds(el)).toEqual(['upd-beta-2', 'upd-beta-1', 'upd-alpha']);
  });

  it('coalesces session.ready and proactive.digest wakes arriving during an in-flight delta fetch', async () => {
    const hub = new SyntheticUpdatesHub();
    hub.insert({
      id: 'upd-alpha',
      delivery_status: 'pending',
      seen_at: '2026-12-29T10:00:01Z',
      created_at: '2026-12-29T10:00:00Z',
    });
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => hub.handleFetch(input, init));

    const { controller, sockets } = createControllerHarness();
    void controller.connect();
    await vi.waitFor(() => expect(sockets.length).toBe(1));
    sockets[0]!.sendReady({ sessionId: 'vs_c1', epoch: 1, proactivePendingCount: 0 });

    const el = await mountPanel(controller);
    expect(renderedIds(el)).toEqual(['upd-alpha']);
    const fetchesBefore = hub.getCursors.length;

    const deltaGate = createDeferred<void>();
    hub.nextGetGate = deltaGate.promise;
    const inFlightLoad = el.loadUpdates(true);
    await flush(4);
    expect(hub.inFlightGets).toBe(1);

    hub.insert({
      id: 'upd-beta',
      source_key: 'message:msg-beta',
      source_message_id: 'msg-beta',
      sender_agent_id: 'agent-beta',
      sender_agent_slug: 'SenderBeta',
      summary: 'Coalesced update arriving while delta fetch is in flight.',
      delivery_status: 'pending',
      created_at: '2026-12-29T10:01:00Z',
    });
    sockets[0]!.drop(1006, 'brief-drop');
    void controller.connect();
    await vi.waitFor(() => expect(sockets.length).toBe(2));
    sockets[1]!.sendReady({ sessionId: 'vs_c2', epoch: 1, proactivePendingCount: 1 });
    sockets[1]!.receive({
      v: 1,
      type: 'proactive.digest',
      epoch: 1,
      digest_id: 'dig_coalesce',
      update_ids: ['upd-alpha', 'upd-beta'],
      update_count: 2,
      project_count: 1,
      prompt: 'Coalesced digest.',
    });

    deltaGate.resolve();
    await inFlightLoad;
    await flush(20);
    await el.updateComplete;

    expect(hub.maxConcurrentGets).toBe(1);
    expect(renderedIds(el)).toEqual(['upd-beta', 'upd-alpha']);
    expect(hub.getCursors.length - fetchesBefore).toBeLessThanOrEqual(3);
  });

  it('deduplicates repeated digest wakes with a single card, one polite announcement, and zero auto Play or audio', async () => {
    const hub = new SyntheticUpdatesHub();
    hub.insert({
      id: 'upd-alpha',
      delivery_status: 'pending',
      seen_at: '2026-12-29T10:00:01Z',
      created_at: '2026-12-29T10:00:00Z',
    });
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => hub.handleFetch(input, init));

    const { controller, audio, sockets } = createControllerHarness();
    void controller.connect();
    await vi.waitFor(() => expect(sockets.length).toBe(1));
    sockets[0]!.sendReady({ sessionId: 'vs_dup1', epoch: 1, proactivePendingCount: 0 });

    const el = await mountPanel(controller);
    expect(renderedIds(el)).toEqual(['upd-alpha']);

    hub.insert({
      id: 'upd-beta',
      source_key: 'message:msg-beta',
      source_message_id: 'msg-beta',
      sender_agent_id: 'agent-beta',
      sender_agent_slug: 'SenderBeta',
      summary: 'Duplicate wake test update.',
      delivery_status: 'pending',
      created_at: '2026-12-29T10:04:00Z',
    });

    for (let i = 0; i < 3; i++) {
      sockets[0]!.receive({
        v: 1,
        type: 'proactive.digest',
        epoch: 1,
        digest_id: 'dig_dup',
        update_ids: ['upd-alpha', 'upd-beta'],
        update_count: 2,
        project_count: 1,
        prompt: 'Duplicate digest.',
      });
    }
    await flush(20);
    await el.updateComplete;

    expect(el.shadowRoot?.querySelectorAll('[data-update-card="upd-beta"]')).toHaveLength(1);
    const liveRegion = el.shadowRoot?.querySelector('[data-updates-live-region]');
    expect(liveRegion?.textContent?.trim()).toBe('1 new agent update');
    expect(liveRegion?.getAttribute('data-announcement-seq')).toBe('1');
    expect(hub.playActions).toEqual([]);
    expect(audio.enqueuedFrames).toHaveLength(0);
    expect(audio.beganAttempts).toHaveLength(0);
  });

  it('requires proactive capability grant across session.ready, proactive.digest, and proactive.card', async () => {
    const hub = new SyntheticUpdatesHub();
    hub.insert({
      id: 'upd-alpha',
      delivery_status: 'card_only',
      seen_at: '2026-12-29T10:00:01Z',
      created_at: '2026-12-29T10:00:00Z',
    });
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => hub.handleFetch(input, init));

    const { controller, sockets } = createControllerHarness();
    const el = await mountPanel(controller);
    const fetchesBefore = hub.getCursors.length;

    hub.insert({
      id: 'upd-beta',
      source_key: 'message:msg-beta',
      source_message_id: 'msg-beta',
      sender_agent_id: 'agent-beta',
      sender_agent_slug: 'SenderBeta',
      summary: 'Should not wake without proactive grant.',
      delivery_status: 'pending',
      created_at: '2026-12-29T10:05:00Z',
    });

    void controller.connect();
    await vi.waitFor(() => expect(sockets.length).toBe(1));
    sockets[0]!.sendReady({
      sessionId: 'vs_nogrant',
      epoch: 1,
      capabilities: ['spoken_confirm_v1', 'continuity'],
      proactivePendingCount: 2,
    });
    sockets[0]!.receive({
      v: 1,
      type: 'proactive.digest',
      epoch: 1,
      digest_id: 'dig_ng',
      update_ids: ['upd-beta'],
      update_count: 1,
      project_count: 1,
      prompt: 'No grant digest.',
    });
    sockets[0]!.receive({
      v: 1,
      type: 'proactive.card',
      epoch: 1,
      update_id: 'upd-beta',
      cursor_seq: 2,
      revision: 1,
      sender: 'SenderBeta',
      project: 'SynthProj',
      category: 'blocker',
      topic_state: 'open',
      delivery_status: 'pending',
      summary: 'Raw WS summary.',
      created_at: '2026-12-29T10:05:00Z',
    });
    await flush(16);
    await el.updateComplete;

    expect(hub.getCursors.length).toBe(fetchesBefore);
    expect(renderedIds(el)).toEqual(['upd-alpha']);

    // Explicit Refresh remains independent of WS proactive grant and loads authorized list data.
    await el.loadUpdates(false);
    await el.updateComplete;
    expect(renderedIds(el)).toEqual(['upd-beta', 'upd-alpha']);
  });

  it('ignores session.ready, proactive.card, and proactive.digest on a superseded or closed socket', async () => {
    const hub = new SyntheticUpdatesHub();
    hub.insert({
      id: 'upd-alpha',
      delivery_status: 'card_only',
      seen_at: '2026-12-29T10:00:01Z',
      created_at: '2026-12-29T10:00:00Z',
    });
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => hub.handleFetch(input, init));

    const { controller, sockets } = createControllerHarness();
    void controller.connect();
    await vi.waitFor(() => expect(sockets.length).toBe(1));
    sockets[0]!.sendReady({ sessionId: 'vs_old', epoch: 1, proactivePendingCount: 0 });

    const el = await mountPanel(controller);
    const oldSocket = sockets[0]!;
    controller.disconnect();
    const fetchesAfterDisconnect = hub.getCursors.length;

    hub.insert({
      id: 'upd-beta',
      source_key: 'message:msg-beta',
      source_message_id: 'msg-beta',
      sender_agent_id: 'agent-beta',
      sender_agent_slug: 'SenderBeta',
      summary: 'Stale socket update.',
      delivery_status: 'pending',
      created_at: '2026-12-29T10:06:00Z',
    });

    oldSocket.sendReady({ sessionId: 'vs_old', epoch: 2, proactivePendingCount: 2 });
    oldSocket.receive({
      v: 1,
      type: 'proactive.card',
      epoch: 1,
      update_id: 'upd-beta',
      cursor_seq: 2,
      revision: 1,
      sender: 'SenderBeta',
      project: 'SynthProj',
      category: 'blocker',
      topic_state: 'open',
      delivery_status: 'pending',
      summary: 'Stale raw summary',
      created_at: '2026-12-29T10:06:00Z',
    });
    oldSocket.receive({
      v: 1,
      type: 'proactive.digest',
      epoch: 1,
      digest_id: 'dig_stale',
      update_ids: ['upd-beta'],
      update_count: 1,
      project_count: 1,
      prompt: 'Stale digest',
    });
    await flush(16);
    await el.updateComplete;

    expect(hub.getCursors.length).toBe(fetchesAfterDisconnect);
    expect(renderedIds(el)).toEqual(['upd-alpha']);
  });

  it('shows stale banner and never renders raw WS fields when wake fetch returns 403', async () => {
    const hub = new SyntheticUpdatesHub();
    hub.insert({
      id: 'upd-alpha',
      delivery_status: 'card_only',
      seen_at: '2026-12-29T10:00:01Z',
      created_at: '2026-12-29T10:00:00Z',
    });
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => hub.handleFetch(input, init));

    const { controller, sockets } = createControllerHarness();
    void controller.connect();
    await vi.waitFor(() => expect(sockets.length).toBe(1));
    sockets[0]!.sendReady({ sessionId: 'vs_rev', epoch: 1, proactivePendingCount: 0 });

    const el = await mountPanel(controller);
    expect(renderedIds(el)).toEqual(['upd-alpha']);

    hub.forceGetStatus = 403;
    sockets[0]!.receive({
      v: 1,
      type: 'proactive.digest',
      epoch: 1,
      digest_id: 'dig_revoked',
      update_ids: ['upd-revoked'],
      update_count: 1,
      project_count: 1,
      prompt: 'UNAUTHORIZED_RAW_DIGEST',
    });
    await flush(16);
    await el.updateComplete;

    expect(renderedIds(el)).toEqual(['upd-alpha']);
    expect(el.shadowRoot?.textContent).not.toContain('UNAUTHORIZED_RAW_DIGEST');
    expect(el.shadowRoot?.querySelector('.stale-banner')).toBeTruthy();
  });

  it('falls back to badge hydration on proactive.digest when no panel is mounted, and skips redundant fetch on session.ready', async () => {
    const hub = new SyntheticUpdatesHub();
    hub.insert({
      id: 'upd-alpha',
      delivery_status: 'pending',
      created_at: '2026-12-29T10:00:00Z',
    });
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => hub.handleFetch(input, init));

    const { controller, sockets } = createControllerHarness();
    void controller.connect();
    await vi.waitFor(() => expect(sockets.length).toBe(1));
    sockets[0]!.sendReady({ sessionId: 'vs_unmounted', epoch: 1, proactivePendingCount: 1 });
    await flush(12);

    // session.ready already updated badge via applySessionReadyProactive without fetching.
    expect(store.getState().unreadPendingCount).toBe(1);
    expect(hub.getCursors).toEqual([]);

    // Unmounted proactive.digest falls back to hydrateUnreadCount().
    hub.insert({
      id: 'upd-beta',
      source_key: 'message:msg-beta',
      source_message_id: 'msg-beta',
      sender_agent_id: 'agent-beta',
      sender_agent_slug: 'SenderBeta',
      summary: 'Unmounted digest update.',
      delivery_status: 'pending',
      created_at: '2026-12-29T10:02:00Z',
    });
    sockets[0]!.receive({
      v: 1,
      type: 'proactive.digest',
      epoch: 1,
      digest_id: 'dig_unmounted',
      update_ids: ['upd-alpha', 'upd-beta'],
      update_count: 2,
      project_count: 1,
      prompt: 'Digest while unmounted.',
    });
    await vi.waitFor(() => expect(store.getState().unreadPendingCount).toBe(2));
    expect(hub.getCursors.length).toBeGreaterThan(0);
  });

  it('deduplicates baseline proactive.card plus SSE wake with 1 announcement and zero auto Play', async () => {
    const hub = new SyntheticUpdatesHub();
    hub.insert({
      id: 'upd-alpha',
      delivery_status: 'pending',
      seen_at: '2026-12-29T10:00:01Z',
      created_at: '2026-12-29T10:00:00Z',
    });
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => hub.handleFetch(input, init));

    const { controller, audio, sockets } = createControllerHarness();
    void controller.connect();
    await vi.waitFor(() => expect(sockets.length).toBe(1));
    sockets[0]!.sendReady({ sessionId: 'vs_ctrl4', epoch: 1, proactivePendingCount: 0 });

    const el = await mountPanel(controller);
    expect(renderedIds(el)).toEqual(['upd-alpha']);

    hub.insert({
      id: 'upd-beta',
      source_key: 'message:msg-beta',
      source_message_id: 'msg-beta',
      sender_agent_id: 'agent-beta',
      sender_agent_slug: 'SenderBeta',
      summary: 'Baseline proactive.card update.',
      delivery_status: 'pending',
      created_at: '2026-12-29T10:08:00Z',
    });

    sockets[0]!.receive({
      v: 1,
      type: 'proactive.card',
      epoch: 1,
      update_id: 'upd-beta',
      cursor_seq: 2,
      revision: 1,
      sender: 'RawBeta',
      project: 'RawProj',
      category: 'blocker',
      topic_state: 'open',
      delivery_status: 'pending',
      summary: 'Raw summary',
      created_at: '2026-12-29T10:08:00Z',
    });
    stateManager.dispatchEvent(
      new CustomEvent('voice-proactive-wake', {
        detail: { data: { kind: 'update_changed', update_id: 'upd-beta' } },
      })
    );
    await flush(20);
    await el.updateComplete;

    expect(renderedIds(el)).toEqual(['upd-beta', 'upd-alpha']);
    const liveRegion = el.shadowRoot?.querySelector('[data-updates-live-region]');
    expect(liveRegion?.textContent?.trim()).toBe('1 new agent update');
    expect(liveRegion?.getAttribute('data-announcement-seq')).toBe('1');
    expect(hub.playActions).toEqual([]);
    expect(audio.enqueuedFrames).toHaveLength(0);
    expect(audio.beganAttempts).toHaveLength(0);
  });
});
