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
import { VoiceController } from '../../client/voice-controller.js';
import {
  VoiceProactiveStore,
  resetVoiceProactiveStoreForTests,
} from '../../client/voice-proactive.js';
import {
  getVoicePreferences,
  resetVoiceEventsStateForTests,
  setVoicePreferences,
} from '../../client/voice-events.js';
import { RECONNECT_PREFLIGHT_COPY } from '../../client/voice-reconnect-preflight.js';
import {
  FrameKind,
  VOICE_WS_EXT_SUBPROTOCOL,
  defaultAudioFormat,
  encodeAudioFrame,
} from '../../client/voice-protocol.js';
import { CountingAudioEngine, RecordingSocket } from '../../client/testing/voice-fakes.js';
import './voice.js';
import type { ScionPageVoice } from './voice.js';

class MemoryStorage implements Storage {
  private readonly data = new Map<string, string>();
  get length(): number {
    return this.data.size;
  }
  clear(): void {
    this.data.clear();
  }
  getItem(key: string): string | null {
    return this.data.get(key) ?? null;
  }
  key(index: number): string | null {
    return Array.from(this.data.keys())[index] ?? null;
  }
  removeItem(key: string): void {
    this.data.delete(key);
  }
  setItem(key: string, value: string): void {
    this.data.set(key, value);
  }
}

class FakeBroadcastChannel {
  static peers = new Map<string, Set<FakeBroadcastChannel>>();
  readonly name: string;
  onmessage: ((event: MessageEvent) => void) | null = null;
  private closed = false;

  constructor(name: string) {
    this.name = name;
    let set = FakeBroadcastChannel.peers.get(name);
    if (!set) {
      set = new Set();
      FakeBroadcastChannel.peers.set(name, set);
    }
    set.add(this);
  }

  postMessage(data: unknown): void {
    if (this.closed) return;
    const set = FakeBroadcastChannel.peers.get(this.name);
    if (!set) return;
    for (const peer of set) {
      if (peer === this || peer.closed) continue;
      peer.onmessage?.({ data } as MessageEvent);
    }
  }

  close(): void {
    this.closed = true;
    FakeBroadcastChannel.peers.get(this.name)?.delete(this);
  }
}

class ExtSocket extends RecordingSocket {
  protocol = VOICE_WS_EXT_SUBPROTOCOL;

  openSocket(): void {
    this.readyState = RecordingSocket.OPEN;
    this.onopen?.(new Event('open'));
  }

  receiveJson(msg: Record<string, unknown>): void {
    this.receive(JSON.stringify(msg));
  }

  receiveBinary(frame: ArrayBuffer): void {
    this.onmessage?.({ data: frame } as MessageEvent);
  }

  sendReady(overrides: Record<string, unknown> = {}): void {
    this.receiveJson({
      v: 1,
      type: 'session.ready',
      session_id: 'vs_ext_1',
      epoch: 1,
      audio: defaultAudioFormat(),
      credit_window_frames: 12,
      idle_timeout_ms: 60000,
      pending_count: 0,
      reconciled: true,
      capabilities: [
        'spoken_confirm_v1',
        'continuity',
        'proactive',
        'reply_state_v1',
        'app_readiness_v1',
      ],
      playback_owner: true,
      playback_lease_generation: 1,
      ...overrides,
    });
  }

  completeExtHandshake(overrides: Record<string, unknown> = {}): void {
    this.openSocket();
    this.sendReady(overrides);
  }
}

const json = (body: unknown, status = 200): Response =>
  new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });

interface TabRig {
  el: ScionPageVoice;
  controller: VoiceController;
  proactiveStore: VoiceProactiveStore;
  audio: CountingAudioEngine & { outputRunning: boolean };
  sockets: ExtSocket[];
}

describe('Voice page Connect includes Listen here (ptone/scion#13353)', () => {
  const mounted: ScionPageVoice[] = [];
  const controllers: VoiceController[] = [];
  const stores: VoiceProactiveStore[] = [];

  function setVisibility(state: 'visible' | 'hidden'): void {
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      value: state,
    });
  }

  function createAudio(): CountingAudioEngine & { outputRunning: boolean } {
    const audio = new CountingAudioEngine() as CountingAudioEngine & {
      outputRunning: boolean;
      isOutputRunning: () => boolean;
    };
    audio.outputRunning = true;
    audio.isOutputRunning = () => audio.outputRunning;
    return audio;
  }

  async function createTab(
    sharedStorage: MemoryStorage,
    opts?: { userId?: string; allowAnnouncements?: boolean; muted?: boolean }
  ): Promise<TabRig> {
    const sockets: ExtSocket[] = [];
    const audio = createAudio();
    let controllerRef: VoiceController | null = null;
    const channel = new FakeBroadcastChannel(
      'scion-voice-proactive'
    ) as unknown as BroadcastChannel;
    const proactiveStore = new VoiceProactiveStore({
      storage: sharedStorage,
      channel,
      setSinkIdSupported: true,
      attachLiveListeners: false,
      onSilenceLocalPlayback: () => {
        controllerRef?.stopPlayback('device_muted');
      },
    });
    if (opts?.allowAnnouncements !== undefined || opts?.muted !== undefined) {
      proactiveStore.applyDevicePermissionFromServer(
        {
          owner_user_id: opts?.userId ?? 'u-1',
          installation_id: proactiveStore.getState().installationId,
          device_label: 'Synthetic Browser',
          allow_announcements: opts?.allowAnnouncements ?? true,
          muted: opts?.muted ?? false,
          revision: 1,
        },
        false
      );
    }

    const controller = new VoiceController({
      audioEngine: audio,
      proactiveStore,
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: () => {
          const s = new ExtSocket();
          sockets.push(s);
          return s as unknown as WebSocket;
        },
      },
    });
    controllerRef = controller;
    controllers.push(controller);
    stores.push(proactiveStore);

    const el = document.createElement('scion-page-voice') as ScionPageVoice;
    el.controller = controller;
    el.proactiveStore = proactiveStore;
    el.pageData = { user: { id: opts?.userId ?? 'u-1' } } as unknown as ScionPageVoice['pageData'];
    document.body.appendChild(el);
    mounted.push(el);
    await el.updateComplete;

    return { el, controller, proactiveStore, audio, sockets };
  }

  function stubDefaultFetch(authMeHandler?: () => Promise<Response>): ReturnType<typeof vi.fn> {
    const mock = vi.fn((input: RequestInfo | URL) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      if (url.includes('/auth/me') && authMeHandler) {
        return authMeHandler();
      }
      if (url.includes('/api/v1/voice/continuity')) {
        return Promise.resolve(
          json({
            continuation_verified: false,
            degraded: false,
            unresolved_intents: [],
            replay_offered_reply_ids: [],
          })
        );
      }
      if (url.includes('/api/v1/delegate/replies')) {
        return Promise.resolve(json({ replies: [] }));
      }
      if (url.includes('/api/v1/delegate/interactions')) {
        return Promise.resolve(json({ dispatches: [], completedReplies: [] }));
      }
      if (url.includes('/api/v1/voice/updates')) {
        return Promise.resolve(
          json({
            updates: [],
            next_cursor: 0,
            server_time: '2026-12-31T00:00:00Z',
            unread_pending_count: 0,
          })
        );
      }
      return Promise.resolve(json({}));
    });
    vi.stubGlobal('fetch', mock);
    return mock;
  }

  const connectButton = (el: ScionPageVoice): HTMLButtonElement =>
    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-voice-connection-action]')!;

  afterEach(() => {
    for (const el of mounted.splice(0)) el.remove();
    for (const c of controllers.splice(0)) c.destroyForTests();
    for (const s of stores.splice(0)) s.dispose();
    FakeBroadcastChannel.peers.clear();
    setVisibility('visible');
    resetVoiceEventsStateForTests();
    resetVoiceProactiveStoreForTests();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('explicit Connect click unlocks audio once, claims playback once, keeps focus, and does not start mic or alter mute/settings', async () => {
    stubDefaultFetch();
    setVoicePreferences({ mode: 'push_to_talk' });
    const storage = new MemoryStorage();
    const tab = await createTab(storage, { allowAnnouncements: true, muted: true });

    const btn = connectButton(tab.el);
    expect(btn.textContent?.trim()).toBe('Connect');
    btn.focus();
    btn.click();

    await vi.waitFor(() => expect(tab.sockets).toHaveLength(1));
    expect(tab.audio.unlockCalls).toBe(1);

    tab.sockets[0].completeExtHandshake({ playback_owner: true, playback_lease_generation: 1 });
    await vi.waitFor(() => expect(tab.controller.getState().connectionState).toBe('connected'));
    await tab.el.updateComplete;

    // Single socket, single session.hello with claim_playback: true, no duplicate playback.claim.
    expect(tab.sockets).toHaveLength(1);
    expect(tab.sockets[0].helloMessages).toHaveLength(1);
    expect(tab.sockets[0].helloMessages[0].claim_playback).toBe(true);
    expect(tab.sockets[0].helloMessages[0].audio_ready).toBe(true);
    const explicitClaims = tab.sockets[0].controls('playback.claim');
    expect(explicitClaims).toHaveLength(0);

    // Focus stays on the connection action control after Connect -> Disconnect transition.
    const nextBtn = connectButton(tab.el);
    expect(nextBtn.textContent?.trim()).toBe('Disconnect');
    expect(tab.el.shadowRoot!.activeElement).toBe(nextBtn);

    // No mic activation, no mute change, no settings change.
    expect(tab.controller.getState().micState).toBe('mic_off');
    expect(tab.audio.acquireCalls).toBe(0);
    expect(tab.audio.workletStarts).toBe(0);
    expect(tab.proactiveStore.getState().muted).toBe(true);
    expect(getVoicePreferences().mode).toBe('push_to_talk');
  });

  it('explicit Connect keyboard activation (Enter and Space) unlocks audio once and claims ownership once', async () => {
    stubDefaultFetch();
    const storage = new MemoryStorage();
    const tab = await createTab(storage);

    const btn = connectButton(tab.el);
    expect(btn.tagName).toBe('BUTTON');
    expect(btn.type).toBe('button');
    btn.focus();

    // Native button keyboard activation (Enter) dispatches a click event.
    btn.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    btn.dispatchEvent(new MouseEvent('click', { bubbles: true, composed: true, detail: 0 }));

    await vi.waitFor(() => expect(tab.sockets).toHaveLength(1));
    expect(tab.audio.unlockCalls).toBe(1);
    tab.sockets[0].completeExtHandshake({ playback_owner: true, playback_lease_generation: 1 });
    await vi.waitFor(() => expect(tab.controller.getState().connectionState).toBe('connected'));
    await tab.el.updateComplete;

    expect(tab.sockets[0].helloMessages).toHaveLength(1);
    expect(tab.sockets[0].helloMessages[0].claim_playback).toBe(true);
    expect(tab.el.shadowRoot!.activeElement).toBe(connectButton(tab.el));
    expect(tab.audio.acquireCalls).toBe(0);

    // Disconnect and re-activate via Space key.
    tab.controller.disconnect();
    await tab.el.updateComplete;
    const btnAgain = connectButton(tab.el);
    btnAgain.focus();
    btnAgain.dispatchEvent(new KeyboardEvent('keyup', { key: ' ', bubbles: true }));
    btnAgain.dispatchEvent(new MouseEvent('click', { bubbles: true, composed: true, detail: 0 }));

    await vi.waitFor(() => expect(tab.sockets).toHaveLength(2));
    expect(tab.audio.unlockCalls).toBe(2);
    tab.sockets[1].completeExtHandshake({ playback_owner: true, playback_lease_generation: 2 });
    await vi.waitFor(() => expect(tab.controller.getState().connectionState).toBe('connected'));
    await tab.el.updateComplete;

    expect(tab.sockets[1].helloMessages).toHaveLength(1);
    expect(tab.sockets[1].helloMessages[0].claim_playback).toBe(true);
    expect(tab.el.shadowRoot!.activeElement).toBe(connectButton(tab.el));
    expect(tab.audio.acquireCalls).toBe(0);
  });

  it('two tabs: with A listening, connecting B grants B, yields A proactive playback, leaves Listen here on A, and only B plays next reply & notice', async () => {
    stubDefaultFetch();
    const storage = new MemoryStorage();
    const tabA = await createTab(storage, { allowAnnouncements: true, muted: false });
    const tabB = await createTab(storage, { allowAnnouncements: true, muted: false });

    // Tab A connects and is actively playing a proactive notice.
    connectButton(tabA.el).click();
    await vi.waitFor(() => expect(tabA.sockets).toHaveLength(1));
    tabA.sockets[0].completeExtHandshake({
      session_id: 'vs_tab_a',
      playback_owner: true,
      playback_lease_generation: 1,
    });
    await vi.waitFor(() => expect(tabA.controller.getState().connectionState).toBe('connected'));

    // Start synthetic proactive playback on Tab A.
    tabA.sockets[0].receiveJson({
      v: 1,
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_proactive_a1',
      stream_id: 1,
      generation: 1,
      kind: 'proactive_update',
      update_id: 'upd_1',
      audio: defaultAudioFormat(),
    });
    tabA.sockets[0].receiveBinary(
      encodeAudioFrame({
        version: 1,
        kind: FrameKind.Playback,
        flags: 0,
        streamId: 1,
        epoch: 1,
        generation: 1,
        sequence: 0,
        payload: new Uint8Array([1, 2, 3, 4]),
      })
    );
    await vi.waitFor(() => expect(tabA.controller.getState().playbackActive).toBe(true));

    // Tab B clicks Connect -> opens one socket with claim_playback: true.
    // Before session.ready arrives, Tab A must NOT have yielded yet.
    connectButton(tabB.el).click();
    await vi.waitFor(() => expect(tabB.sockets).toHaveLength(1));
    expect(tabB.audio.unlockCalls).toBe(1);
    expect(tabA.controller.getState().playbackActive).toBe(true);
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);

    // Hub grants Tab B in session.ready and notifies Tab A via playback.lease.
    tabB.sockets[0].completeExtHandshake({
      session_id: 'vs_tab_b',
      playback_owner: true,
      playback_lease_generation: 2,
    });
    tabA.sockets[0].receiveJson({
      v: 1,
      type: 'playback.lease',
      epoch: 1,
      owner: false,
      generation: 2,
      reason: 'taken_over',
    });

    await vi.waitFor(() => expect(tabB.controller.getState().connectionState).toBe('connected'));
    await tabA.el.updateComplete;
    await tabB.el.updateComplete;

    // Tab B owns playback; Tab A yielded active playback and shows Listen here for recovery.
    expect(tabB.controller.getState().playbackOwner).toBe(true);
    expect(tabB.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);
    expect(tabA.controller.getState().playbackOwner).toBe(false);
    expect(tabA.controller.getState().playbackActive).toBe(false);
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(true);
    expect(tabA.el.shadowRoot!.querySelector('[data-listen-here]')).not.toBeNull();

    // Next eligible synthetic reply and proactive notice play ONLY on Tab B.
    const framesBeforeA = tabA.audio.playbackFrames;
    const framesBeforeB = tabB.audio.playbackFrames;

    tabB.sockets[0].receiveJson({
      v: 1,
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_reply_b1',
      stream_id: 1,
      generation: 2,
      kind: 'reply',
      message_ids: ['msg_1'],
      audio: defaultAudioFormat(),
    });
    tabB.sockets[0].receiveBinary(
      encodeAudioFrame({
        version: 1,
        kind: FrameKind.Playback,
        flags: 0,
        streamId: 1,
        epoch: 1,
        generation: 2,
        sequence: 0,
        payload: new Uint8Array([5, 6, 7, 8]),
      })
    );

    tabB.sockets[0].receiveJson({
      v: 1,
      type: 'playback.end',
      epoch: 1,
      playback_id: 'pb_reply_b1',
      generation: 2,
      reason: 'completed',
    });

    tabB.sockets[0].receiveJson({
      v: 1,
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_proactive_b2',
      stream_id: 1,
      generation: 3,
      kind: 'proactive_update',
      update_id: 'upd_2',
      audio: defaultAudioFormat(),
    });
    tabB.sockets[0].receiveBinary(
      encodeAudioFrame({
        version: 1,
        kind: FrameKind.Playback,
        flags: 0,
        streamId: 1,
        epoch: 1,
        generation: 3,
        sequence: 0,
        payload: new Uint8Array([9, 10, 11, 12]),
      })
    );

    await vi.waitFor(() => expect(tabB.audio.playbackFrames).toBe(framesBeforeB + 2));
    expect(tabA.audio.playbackFrames).toBe(framesBeforeA);
    expect(tabB.audio.acquireCalls).toBe(0);
    expect(tabA.audio.acquireCalls).toBe(0);
  });

  it('Hub refusal (playback_owner: false) does not yield sibling A, does not claim success on B, and keeps Listen here available on B', async () => {
    stubDefaultFetch();
    const storage = new MemoryStorage();
    const tabA = await createTab(storage, { allowAnnouncements: true, muted: false });
    const tabB = await createTab(storage, { allowAnnouncements: true, muted: false });

    connectButton(tabA.el).click();
    await vi.waitFor(() => expect(tabA.sockets).toHaveLength(1));
    tabA.sockets[0].completeExtHandshake({
      session_id: 'vs_tab_a',
      playback_owner: true,
      playback_lease_generation: 2,
    });
    await vi.waitFor(() => expect(tabA.controller.getState().connectionState).toBe('connected'));

    connectButton(tabB.el).click();
    await vi.waitFor(() => expect(tabB.sockets).toHaveLength(1));
    tabB.sockets[0].completeExtHandshake({
      session_id: 'vs_tab_b',
      playback_owner: false,
      playback_lease_generation: 2,
    });

    await vi.waitFor(() => expect(tabB.controller.getState().connectionState).toBe('connected'));
    await tabB.el.updateComplete;

    // Sibling A was NOT signaled to yield.
    expect(tabA.controller.getState().playbackOwner).toBe(true);
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);

    // Tab B does NOT claim ownership and shows Listen here for recovery.
    expect(tabB.controller.getState().playbackOwner).toBe(false);
    expect(tabB.el.shadowRoot!.querySelector('[data-listen-here]')).not.toBeNull();

    // Continuity degraded also refuses ownership without yielding sibling A.
    tabB.controller.disconnect();
    await tabB.el.updateComplete;
    connectButton(tabB.el).click();
    await vi.waitFor(() => expect(tabB.sockets).toHaveLength(2));
    tabB.sockets[1].completeExtHandshake({
      session_id: 'vs_tab_b_deg',
      continuity_degraded: true,
      playback_owner: false,
      playback_lease_generation: 2,
    });
    await vi.waitFor(() => expect(tabB.controller.getState().connectionState).toBe('connected'));
    expect(tabB.controller.getState().playbackOwner).toBe(false);
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);
  });

  it('failed handshake does not yield sibling A, clears stale claim intent, and Retry succeeds', async () => {
    stubDefaultFetch();
    const storage = new MemoryStorage();
    const tabA = await createTab(storage, { allowAnnouncements: true, muted: false });
    const tabB = await createTab(storage, { allowAnnouncements: true, muted: false });

    connectButton(tabA.el).click();
    await vi.waitFor(() => expect(tabA.sockets).toHaveLength(1));
    tabA.sockets[0].completeExtHandshake({
      session_id: 'vs_tab_a',
      playback_owner: true,
      playback_lease_generation: 1,
    });
    await vi.waitFor(() => expect(tabA.controller.getState().connectionState).toBe('connected'));

    // First attempt on Tab B fails before session.ready.
    connectButton(tabB.el).click();
    await vi.waitFor(() => expect(tabB.sockets).toHaveLength(1));
    tabB.sockets[0].drop(1006, 'abnormal');
    await vi.waitFor(() => expect(tabB.controller.getState().connectionState).toBe('disconnected'));
    await tabB.el.updateComplete;

    // Tab A is untouched.
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);
    expect(tabA.controller.getState().playbackOwner).toBe(true);

    // Passive connect() without claimPlayback must NOT inherit stale claim intent.
    const passiveP = tabB.controller.connect();
    await vi.waitFor(() => expect(tabB.sockets).toHaveLength(2));
    tabB.sockets[1].completeExtHandshake({
      session_id: 'vs_tab_b_passive',
      playback_owner: false,
      playback_lease_generation: 1,
    });
    await passiveP;
    expect(tabB.sockets[1].helloMessages[0].claim_playback).toBeUndefined();
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);

    // Disconnect and Retry explicit Connect -> succeeds and claims ownership cleanly.
    tabB.controller.disconnect();
    await tabB.el.updateComplete;
    connectButton(tabB.el).click();
    await vi.waitFor(() => expect(tabB.sockets).toHaveLength(3));
    tabB.sockets[2].completeExtHandshake({
      session_id: 'vs_tab_b_retry',
      playback_owner: true,
      playback_lease_generation: 2,
    });
    await vi.waitFor(() => expect(tabB.controller.getState().connectionState).toBe('connected'));
    expect(tabB.sockets[2].helloMessages[0].claim_playback).toBe(true);
    expect(tabB.controller.getState().playbackOwner).toBe(true);
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(true);
  });

  it('double-clicking Connect is single-flight: unlocks once and opens one socket', async () => {
    stubDefaultFetch();
    const storage = new MemoryStorage();
    const tab = await createTab(storage);

    const p1 = tab.controller.connect({ claimPlayback: true });
    const p2 = tab.controller.connect({ claimPlayback: true });
    await vi.waitFor(() => expect(tab.sockets).toHaveLength(1));
    expect(tab.audio.unlockCalls).toBe(1);

    tab.sockets[0].completeExtHandshake({ playback_owner: true, playback_lease_generation: 1 });
    await Promise.all([p1, p2]);
    expect(tab.sockets).toHaveLength(1);
    expect(tab.sockets[0].helloMessages).toHaveLength(1);
    expect(tab.sockets[0].helloMessages[0].claim_playback).toBe(true);
  });

  it('4401 preflight intact on explicit Reconnect: unlocks once in gesture, no socket/takeover before auth, claims on success, clears on failure/cancel, and retries cleanly', async () => {
    let authResponse: () => Promise<Response> = () => Promise.resolve(json({}, 401));
    const fetchSpy = stubDefaultFetch(() => authResponse());
    const storage = new MemoryStorage();
    const tabA = await createTab(storage, { allowAnnouncements: true, muted: false });
    const tabB = await createTab(storage, {
      userId: 'u-1',
      allowAnnouncements: true,
      muted: false,
    });

    // Tab A is listening.
    connectButton(tabA.el).click();
    await vi.waitFor(() => expect(tabA.sockets).toHaveLength(1));
    tabA.sockets[0].completeExtHandshake({
      session_id: 'vs_a',
      playback_owner: true,
      playback_lease_generation: 1,
    });
    await vi.waitFor(() => expect(tabA.controller.getState().connectionState).toBe('connected'));

    // Tab B connects then drops with 4401.
    const initP = tabB.controller.connect();
    await vi.waitFor(() => expect(tabB.sockets).toHaveLength(1));
    tabB.sockets[0].completeExtHandshake({
      session_id: 'vs_b1',
      playback_owner: false,
      playback_lease_generation: 1,
    });
    await initP;
    tabB.sockets[0].drop(4401, 'unauthorized');
    await tabB.el.updateComplete;

    expect(tabB.controller.reconnectRequiresPreflight).toBe(true);
    expect(connectButton(tabB.el).textContent?.trim()).toBe('Reconnect');

    // 1) Failed preflight (401): unlocks once in gesture, opens NO socket, does NOT yield Tab A.
    const unlocksBeforeFail = tabB.audio.unlockCalls;
    connectButton(tabB.el).click();
    await vi.waitFor(() =>
      expect(tabB.controller.getState().error?.message).toBe(RECONNECT_PREFLIGHT_COPY)
    );
    expect(tabB.audio.unlockCalls).toBe(unlocksBeforeFail + 1);
    expect(tabB.sockets).toHaveLength(1);
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);

    // 2) Cancelled preflight (disconnect during deferred /auth/me): no socket, no sibling yield.
    let releaseAuth!: (r: Response) => void;
    authResponse = () => new Promise<Response>((r) => (releaseAuth = r));
    connectButton(tabB.el).click();
    await vi.waitFor(() => expect(releaseAuth).toBeDefined());
    expect(tabB.sockets).toHaveLength(1);
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);
    tabB.controller.disconnect();
    releaseAuth(json({ id: 'u-1' }));
    await new Promise((r) => setTimeout(r, 20));
    expect(tabB.sockets).toHaveLength(1);
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);

    // 3) Retry explicit Reconnect with passing /auth/me: single unlock, single socket, claims ownership, yields Tab A.
    authResponse = () => Promise.resolve(json({ id: 'u-1' }));
    const unlocksBeforeSuccess = tabB.audio.unlockCalls;
    const authCallsBefore = fetchSpy.mock.calls.filter(([u]) =>
      String(u).includes('/auth/me')
    ).length;
    connectButton(tabB.el).click();

    await vi.waitFor(() => expect(tabB.sockets).toHaveLength(2));
    expect(tabB.audio.unlockCalls).toBe(unlocksBeforeSuccess + 1);
    expect(fetchSpy.mock.calls.filter(([u]) => String(u).includes('/auth/me')).length).toBe(
      authCallsBefore + 1
    );
    // Still no sibling yield before session.ready.
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);

    tabB.sockets[1].completeExtHandshake({
      session_id: 'vs_b2',
      playback_owner: true,
      playback_lease_generation: 2,
    });
    await vi.waitFor(() => expect(tabB.controller.getState().connectionState).toBe('connected'));

    expect(tabB.sockets[1].helloMessages).toHaveLength(1);
    expect(tabB.sockets[1].helloMessages[0].claim_playback).toBe(true);
    expect(tabB.controller.getState().playbackOwner).toBe(true);
    expect(tabB.controller.reconnectRequiresPreflight).toBe(false);
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(true);
    expect(tabB.audio.acquireCalls).toBe(0);
  });

  it('suppresses takeover when output is interrupted or tab is hidden before open (and during 4401 preflight), then explicit recovery yields sibling A once', async () => {
    let authResponse: () => Promise<Response> = () => Promise.resolve(json({ id: 'u-1' }));
    stubDefaultFetch(() => authResponse());
    const storage = new MemoryStorage();
    const tabA = await createTab(storage, { allowAnnouncements: true, muted: false });
    const tabB = await createTab(storage, {
      userId: 'u-1',
      allowAnnouncements: true,
      muted: false,
    });

    // Tab A connects and is actively playing.
    connectButton(tabA.el).click();
    await vi.waitFor(() => expect(tabA.sockets).toHaveLength(1));
    tabA.sockets[0].completeExtHandshake({
      session_id: 'vs_a',
      playback_owner: true,
      playback_lease_generation: 1,
    });
    await vi.waitFor(() => expect(tabA.controller.getState().connectionState).toBe('connected'));
    tabA.sockets[0].receiveJson({
      v: 1,
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_a_active',
      stream_id: 1,
      generation: 1,
      kind: 'proactive_update',
      update_id: 'upd_a1',
      audio: defaultAudioFormat(),
    });
    tabA.sockets[0].receiveBinary(
      encodeAudioFrame({
        version: 1,
        kind: FrameKind.Playback,
        flags: 0,
        streamId: 1,
        epoch: 1,
        generation: 1,
        sequence: 0,
        payload: new Uint8Array([1, 2, 3, 4]),
      })
    );
    await vi.waitFor(() => expect(tabA.controller.getState().playbackActive).toBe(true));

    // 1) Interrupted before open: must suppress BOTH claim_playback and audio_ready, leaving A undisturbed.
    connectButton(tabB.el).click();
    await vi.waitFor(() => expect(tabB.sockets).toHaveLength(1));
    tabB.audio.outputRunning = false;
    tabB.audio.interruptionListener?.();

    tabB.sockets[0].completeExtHandshake({
      session_id: 'vs_b_int',
      playback_owner: false,
      playback_lease_generation: 1,
    });
    await vi.waitFor(() => expect(tabB.controller.getState().connectionState).toBe('connected'));
    expect(tabB.sockets[0].helloMessages[0].claim_playback).toBeUndefined();
    expect(tabB.sockets[0].helloMessages[0].audio_ready).toBeUndefined();
    expect(tabA.controller.getState().playbackActive).toBe(true);
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);

    // 2) Hidden before open: must also suppress BOTH claim_playback and audio_ready, leaving A undisturbed.
    tabB.controller.disconnect();
    await tabB.el.updateComplete;
    tabB.audio.outputRunning = true;
    setVisibility('hidden');
    connectButton(tabB.el).click();
    await vi.waitFor(() => expect(tabB.sockets).toHaveLength(2));
    tabB.sockets[1].completeExtHandshake({
      session_id: 'vs_b_hidden',
      playback_owner: false,
      playback_lease_generation: 1,
    });
    await vi.waitFor(() => expect(tabB.controller.getState().connectionState).toBe('connected'));
    expect(tabB.sockets[1].helloMessages[0].claim_playback).toBeUndefined();
    expect(tabB.sockets[1].helloMessages[0].audio_ready).toBeUndefined();
    expect(tabA.controller.getState().playbackActive).toBe(true);
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);

    // 3) Interruption during 4401 preflight: suppresses takeover on the post-preflight hello.
    setVisibility('visible');
    tabB.sockets[1].drop(4401, 'unauthorized');
    await tabB.el.updateComplete;
    let releaseAuth!: (r: Response) => void;
    authResponse = () => new Promise<Response>((r) => (releaseAuth = r));
    connectButton(tabB.el).click();
    await vi.waitFor(() => expect(releaseAuth).toBeDefined());
    tabB.audio.outputRunning = false;
    tabB.audio.interruptionListener?.();
    releaseAuth(json({ id: 'u-1' }));

    await vi.waitFor(() => expect(tabB.sockets).toHaveLength(3));
    tabB.sockets[2].completeExtHandshake({
      session_id: 'vs_b_4401_int',
      playback_owner: false,
      playback_lease_generation: 1,
    });
    await vi.waitFor(() => expect(tabB.controller.getState().connectionState).toBe('connected'));
    expect(tabB.sockets[2].helloMessages[0].claim_playback).toBeUndefined();
    expect(tabB.sockets[2].helloMessages[0].audio_ready).toBeUndefined();
    expect(tabA.controller.getState().playbackActive).toBe(true);
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);

    // 4) Explicit recovery via Listen here once output is ready yields sibling A once.
    tabB.audio.outputRunning = true;
    await tabB.el.updateComplete;
    const listenHereBtn =
      tabB.el.shadowRoot!.querySelector<HTMLButtonElement>('[data-listen-here]');
    expect(listenHereBtn).not.toBeNull();
    listenHereBtn!.click();
    expect(tabB.sockets[2].controls('playback.claim')).toHaveLength(1);
    expect(tabA.controller.getState().playbackActive).toBe(false);
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(true);

    // Subsequent interruption after ready still sends app.readiness(visible, false).
    tabB.audio.outputRunning = false;
    tabB.audio.interruptionListener?.();
    const readinessMsgs = tabB.sockets[2].controls('app.readiness');
    expect(readinessMsgs.some((m) => m.audio_ready === false)).toBe(true);
  });

  it('skips sibling signal and notifies Hub of audio_ready=false when output is lost or tab is hidden between session.hello and session.ready', async () => {
    stubDefaultFetch();
    const storage = new MemoryStorage();
    const tabA = await createTab(storage, { allowAnnouncements: true, muted: false });
    const tabB = await createTab(storage, { allowAnnouncements: true, muted: false });

    // Tab A is listening and actively playing.
    connectButton(tabA.el).click();
    await vi.waitFor(() => expect(tabA.sockets).toHaveLength(1));
    tabA.sockets[0].completeExtHandshake({
      session_id: 'vs_a',
      playback_owner: true,
      playback_lease_generation: 1,
    });
    await vi.waitFor(() => expect(tabA.controller.getState().connectionState).toBe('connected'));

    // 1) Output loss between session.hello and session.ready:
    connectButton(tabB.el).click();
    await vi.waitFor(() => expect(tabB.sockets).toHaveLength(1));
    tabB.sockets[0].openSocket();
    expect(tabB.sockets[0].helloMessages).toHaveLength(1);
    expect(tabB.sockets[0].helloMessages[0].audio_ready).toBe(true);

    // Output interruption fires AFTER hello was sent, BEFORE session.ready arrives.
    tabB.audio.outputRunning = false;
    tabB.audio.interruptionListener?.();

    tabB.sockets[0].sendReady({
      session_id: 'vs_b_int_mid',
      playback_owner: true,
      playback_lease_generation: 2,
    });
    await vi.waitFor(() => expect(tabB.controller.getState().connectionState).toBe('connected'));

    // Must NOT signal sibling A and MUST send app.readiness(audio_ready: false) to Hub.
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);
    const readinessAfterInt = tabB.sockets[0].controls('app.readiness');
    expect(readinessAfterInt.some((m) => m.audio_ready === false)).toBe(true);

    // 2) Tab becomes hidden between session.hello and session.ready:
    tabB.controller.disconnect();
    await tabB.el.updateComplete;
    tabB.audio.outputRunning = true;
    setVisibility('visible');

    connectButton(tabB.el).click();
    await vi.waitFor(() => expect(tabB.sockets).toHaveLength(2));
    tabB.sockets[1].openSocket();
    expect(tabB.sockets[1].helloMessages).toHaveLength(1);
    expect(tabB.sockets[1].helloMessages[0].audio_ready).toBe(true);

    // Tab becomes hidden AFTER hello was sent, BEFORE session.ready arrives.
    setVisibility('hidden');
    document.dispatchEvent(new Event('visibilitychange'));

    tabB.sockets[1].sendReady({
      session_id: 'vs_b_hid_mid',
      playback_owner: true,
      playback_lease_generation: 3,
    });
    await vi.waitFor(() => expect(tabB.controller.getState().connectionState).toBe('connected'));

    // Must NOT signal sibling A and MUST send background activity.update + app.readiness(visible: false, audio_ready: false).
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);
    const activityAfterHidden = tabB.sockets[1].controls('activity.update');
    expect(activityAfterHidden.some((m) => m.visible === false && m.audio_ready === false)).toBe(
      true
    );
    const readinessAfterHidden = tabB.sockets[1].controls('app.readiness');
    expect(readinessAfterHidden.some((m) => m.visible === false && m.audio_ready === false)).toBe(
      true
    );
  });

  it('requires explicit current continuity grant before signaling siblings (missing ownership, degraded, old peer, stale ready)', async () => {
    stubDefaultFetch();
    const storage = new MemoryStorage();
    const tabA = await createTab(storage, { allowAnnouncements: true, muted: false });
    const tabB = await createTab(storage, { allowAnnouncements: true, muted: false });

    // Tab A is listening at generation 5.
    connectButton(tabA.el).click();
    await vi.waitFor(() => expect(tabA.sockets).toHaveLength(1));
    tabA.sockets[0].completeExtHandshake({
      session_id: 'vs_a',
      playback_owner: true,
      playback_lease_generation: 5,
    });
    await vi.waitFor(() => expect(tabA.controller.getState().connectionState).toBe('connected'));

    // 1) Missing playback_owner field on continuity-enabled peer -> local default does not notify sibling.
    connectButton(tabB.el).click();
    await vi.waitFor(() => expect(tabB.sockets).toHaveLength(1));
    tabB.sockets[0].completeExtHandshake({
      session_id: 'vs_b_missing',
      playback_owner: undefined,
      playback_lease_generation: 5,
    });
    await vi.waitFor(() => expect(tabB.controller.getState().connectionState).toBe('connected'));
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);

    // 2) Degraded continuity (even if playback_owner: true) -> does not notify sibling.
    tabB.controller.disconnect();
    await tabB.el.updateComplete;
    connectButton(tabB.el).click();
    await vi.waitFor(() => expect(tabB.sockets).toHaveLength(2));
    tabB.sockets[1].completeExtHandshake({
      session_id: 'vs_b_degraded',
      continuity_degraded: true,
      playback_owner: true,
      playback_lease_generation: 5,
    });
    await vi.waitFor(() => expect(tabB.controller.getState().connectionState).toBe('connected'));
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);

    // 3) Old peer without continuity capability -> local compat default playbackOwner=true, no sibling broadcast.
    tabB.controller.disconnect();
    await tabB.el.updateComplete;
    connectButton(tabB.el).click();
    await vi.waitFor(() => expect(tabB.sockets).toHaveLength(3));
    tabB.sockets[2].completeExtHandshake({
      session_id: 'vs_b_legacy',
      capabilities: ['spoken_confirm_v1', 'proactive'],
      playback_owner: undefined,
      playback_lease_generation: undefined,
    });
    await vi.waitFor(() => expect(tabB.controller.getState().connectionState).toBe('connected'));
    expect(tabB.controller.getState().playbackOwner).toBe(true);
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);

    // 4) Stale ready (generation 4 < observed 5) -> does not notify sibling.
    tabB.controller.disconnect();
    await tabB.el.updateComplete;
    const seedP = tabB.controller.connect();
    await vi.waitFor(() => expect(tabB.sockets).toHaveLength(4));
    tabB.sockets[3].completeExtHandshake({
      session_id: 'vs_b_seed',
      playback_owner: false,
      playback_lease_generation: 5,
    });
    await seedP;
    tabB.controller.disconnect();
    await tabB.el.updateComplete;

    connectButton(tabB.el).click();
    await vi.waitFor(() => expect(tabB.sockets).toHaveLength(5));
    tabB.sockets[4].completeExtHandshake({
      session_id: 'vs_b_stale',
      playback_owner: true,
      playback_lease_generation: 4,
    });
    await vi.waitFor(() => expect(tabB.controller.getState().connectionState).toBe('connected'));
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);
  });

  it('disconnect + immediate new explicit Connect B is not clobbered by old attempt A settling, claims & broadcasts once, and passive retry does not claim', async () => {
    stubDefaultFetch();
    const storage = new MemoryStorage();
    const tabA = await createTab(storage, { allowAnnouncements: true, muted: false });
    const tabB = await createTab(storage, { allowAnnouncements: true, muted: false });

    // Tab A is listening.
    connectButton(tabA.el).click();
    await vi.waitFor(() => expect(tabA.sockets).toHaveLength(1));
    tabA.sockets[0].completeExtHandshake({
      session_id: 'vs_a',
      playback_owner: true,
      playback_lease_generation: 1,
    });
    await vi.waitFor(() => expect(tabA.controller.getState().connectionState).toBe('connected'));

    // Attempt A starts connecting, then disconnects and IMMEDIATELY (same tick, before A's finally microtask runs)
    // explicit Connect B begins.
    const attemptA = tabB.controller.connect({ claimPlayback: true });
    expect(tabB.sockets).toHaveLength(1);
    tabB.controller.disconnect();
    const attemptB = tabB.controller.connect({ claimPlayback: true });
    expect(tabB.sockets).toHaveLength(2);

    // Let attempt A's rejection + finally microtasks flush before socket B opens.
    await attemptA;
    await Promise.resolve();

    let broadcastCount = 0;
    const origClaimListenHere = tabB.proactiveStore.claimListenHere.bind(tabB.proactiveStore);
    vi.spyOn(tabB.proactiveStore, 'claimListenHere').mockImplementation((invoke) => {
      broadcastCount++;
      origClaimListenHere(invoke);
    });

    tabB.sockets[1].completeExtHandshake({
      session_id: 'vs_b_second',
      playback_owner: true,
      playback_lease_generation: 2,
    });
    await attemptB;

    expect(tabB.sockets[1].helloMessages).toHaveLength(1);
    expect(tabB.sockets[1].helloMessages[0].claim_playback).toBe(true);
    expect(tabB.controller.getState().playbackOwner).toBe(true);
    expect(broadcastCount).toBe(1);
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(true);

    // Subsequent passive reconnect must NOT carry any claim_playback or broadcast again.
    tabB.controller.disconnect();
    const passiveP = tabB.controller.connect();
    await vi.waitFor(() => expect(tabB.sockets).toHaveLength(3));
    tabB.sockets[2].completeExtHandshake({
      session_id: 'vs_b_passive',
      playback_owner: false,
      playback_lease_generation: 2,
    });
    await passiveP;
    expect(tabB.sockets[2].helloMessages[0].claim_playback).toBeUndefined();
    expect(broadcastCount).toBe(1);
  });

  it('stale completion after a newer claim does not overwrite ownership or yield sibling, and passive reconnect accepts Hub generation reset', async () => {
    stubDefaultFetch();
    const storage = new MemoryStorage();
    const tabA = await createTab(storage, { allowAnnouncements: true, muted: false });
    const tabB = await createTab(storage, { allowAnnouncements: true, muted: false });

    // Tab A is already listening at generation 5.
    connectButton(tabA.el).click();
    await vi.waitFor(() => expect(tabA.sockets).toHaveLength(1));
    tabA.sockets[0].completeExtHandshake({
      session_id: 'vs_a',
      playback_owner: true,
      playback_lease_generation: 5,
    });
    await vi.waitFor(() => expect(tabA.controller.getState().connectionState).toBe('connected'));

    // Tab B connects explicitly at generation 6, then a newer claim (gen 7) supersedes it,
    // and a stale playback.lease (gen 5) is ignored.
    connectButton(tabB.el).click();
    await vi.waitFor(() => expect(tabB.sockets).toHaveLength(1));
    tabB.sockets[0].completeExtHandshake({
      session_id: 'vs_b1',
      playback_owner: true,
      playback_lease_generation: 6,
    });
    tabB.sockets[0].receiveJson({
      v: 1,
      type: 'playback.lease',
      epoch: 1,
      owner: false,
      generation: 7,
      reason: 'taken_over',
    });
    tabB.sockets[0].receiveJson({
      v: 1,
      type: 'playback.lease',
      epoch: 1,
      owner: true,
      generation: 5,
      reason: 'claimed',
    });
    await vi.waitFor(() => expect(tabB.controller.getState().playbackLeaseGeneration).toBe(7));
    expect(tabB.controller.getState().playbackOwner).toBe(false);
    expect(tabB.proactiveStore.getState().playbackOwnerElsewhere).toBe(true);

    // Passive reconnect after a Hub restart / generation reset (gen 5 -> gen 1, owner: false)
    // updates local ownership to the new session's truth rather than keeping stale owner=true.
    tabA.controller.disconnect();
    const passiveResetP = tabA.controller.connect();
    await vi.waitFor(() => expect(tabA.sockets).toHaveLength(2));
    tabA.sockets[1].completeExtHandshake({
      session_id: 'vs_a_restarted',
      playback_owner: false,
      playback_lease_generation: 1,
    });
    await passiveResetP;
    expect(tabA.controller.getState().playbackOwner).toBe(false);
    expect(tabA.controller.getState().playbackLeaseGeneration).toBe(1);
  });

  it('passive reconnect, page load, and tab visibility changes never initiate autonomous takeover', async () => {
    stubDefaultFetch();
    const storage = new MemoryStorage();
    const tabA = await createTab(storage, { allowAnnouncements: true, muted: false });
    const tabB = await createTab(storage, { allowAnnouncements: true, muted: false });

    // Page load opens no sockets and triggers no takeover.
    expect(tabA.sockets).toHaveLength(0);
    expect(tabB.sockets).toHaveLength(0);

    // Tab A connects and owns playback.
    connectButton(tabA.el).click();
    await vi.waitFor(() => expect(tabA.sockets).toHaveLength(1));
    tabA.sockets[0].completeExtHandshake({
      session_id: 'vs_a',
      playback_owner: true,
      playback_lease_generation: 1,
    });
    await vi.waitFor(() => expect(tabA.controller.getState().connectionState).toBe('connected'));

    // Passive connect() on Tab B sends no claim_playback and does not yield Tab A.
    const passiveP = tabB.controller.connect();
    await vi.waitFor(() => expect(tabB.sockets).toHaveLength(1));
    tabB.sockets[0].completeExtHandshake({
      session_id: 'vs_b',
      playback_owner: false,
      playback_lease_generation: 1,
    });
    await passiveP;
    expect(tabB.sockets[0].helloMessages[0].claim_playback).toBeUndefined();
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);

    // Visibility changes (hidden -> visible) never send playback.claim or yield Tab A.
    setVisibility('hidden');
    document.dispatchEvent(new Event('visibilitychange'));
    setVisibility('visible');
    document.dispatchEvent(new Event('visibilitychange'));

    const claimsB = tabB.sockets[0].controls('playback.claim');
    expect(claimsB).toHaveLength(0);
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);
    expect(tabA.controller.getState().playbackOwner).toBe(true);
  });
});
