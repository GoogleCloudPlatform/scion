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
import { PLAYBACK_RESUME_TIMEOUT_MS } from '../../client/voice-audio.js';
import { VoiceController } from '../../client/voice-controller.js';
import {
  VoiceProactiveStore,
  resetVoiceProactiveStoreForTests,
} from '../../client/voice-proactive.js';
import { VOICE_WS_EXT_SUBPROTOCOL, defaultAudioFormat } from '../../client/voice-protocol.js';
import { CountingAudioEngine, RecordingSocket } from '../../client/testing/voice-fakes.js';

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

  sendReady(overrides: Record<string, unknown> = {}): void {
    this.receiveJson({
      v: 1,
      type: 'session.ready',
      session_id: 'vs_ext_r2',
      epoch: 1,
      audio: defaultAudioFormat(),
      credit_window_frames: 12,
      idle_timeout_ms: 60_000,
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
}

class DeferredResumeAudioEngine extends CountingAudioEngine {
  outputRunning = true;
  resumeImpl: () => Promise<boolean> = () => Promise.resolve(this.outputRunning);
  resumeCalls = 0;

  isOutputRunning(): boolean {
    return this.outputRunning;
  }

  resumePlaybackOutput(): Promise<boolean> {
    this.resumeCalls++;
    return this.resumeImpl();
  }
}

interface Deferred<T> {
  promise: Promise<T>;
  resolve: (value: T) => void;
}

function createDeferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((res) => {
    resolve = res;
  });
  return { promise, resolve };
}

function setVisibility(state: 'visible' | 'hidden'): void {
  Object.defineProperty(document, 'visibilityState', {
    configurable: true,
    value: state,
  });
  document.dispatchEvent(new Event('visibilitychange'));
}

async function flushMicrotasks(): Promise<void> {
  await Promise.resolve();
  await Promise.resolve();
  await Promise.resolve();
}

describe('Two-tab Connect + deferred AudioContext.resume() handoff (ptone/scion#13357 + #13356)', () => {
  const controllers: VoiceController[] = [];
  const stores: VoiceProactiveStore[] = [];

  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-12-31T00:00:00.000Z'));
    FakeBroadcastChannel.peers.clear();
    vi.stubGlobal('BroadcastChannel', FakeBroadcastChannel);
    setVisibility('visible');
  });

  afterEach(() => {
    for (const c of controllers.splice(0)) {
      c.destroyForTests();
    }
    for (const s of stores.splice(0)) {
      s.dispose();
    }
    resetVoiceProactiveStoreForTests();
    FakeBroadcastChannel.peers.clear();
    setVisibility('visible');
    vi.useRealTimers();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  function createTab(initialRunning = true) {
    const audio = new DeferredResumeAudioEngine();
    audio.outputRunning = initialRunning;
    const sockets: ExtSocket[] = [];
    const holder: { controller?: VoiceController } = {};
    const proactiveStore = new VoiceProactiveStore({
      onSilenceLocalPlayback: () => holder.controller?.stopPlayback('device_muted'),
    });
    const claimSpy = vi.spyOn(proactiveStore, 'claimListenHere');
    const controller = new VoiceController({
      audioEngine: audio,
      proactiveStore,
      autoTurnsEnabled: () => false,
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: () => {
          const s = new ExtSocket();
          sockets.push(s);
          return s as unknown as WebSocket;
        },
      },
    });
    holder.controller = controller;
    controllers.push(controller);
    stores.push(proactiveStore);
    return { controller, proactiveStore, audio, sockets, claimSpy };
  }

  it('Timing 1: deferred resume() resolving between session.hello and session.ready claims on ready and yields sibling exactly once upon confirmed lease', async () => {
    const tabA = createTab(true);
    const connA = tabA.controller.connect({ claimPlayback: true });
    tabA.sockets[0].openSocket();
    tabA.sockets[0].sendReady({ playback_owner: true, playback_lease_generation: 1 });
    await connA;
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);

    // Tab B starts suspended with a deferred resume().
    const tabB = createTab(false);
    const deferred = createDeferred<boolean>();
    tabB.audio.resumeImpl = () => deferred.promise;

    const connB = tabB.controller.connect({ claimPlayback: true });
    tabB.sockets[0].openSocket();

    // At session.hello, output is still suspended -> no claim_playback, no audio_ready, Tab A untouched.
    expect(tabB.sockets[0].helloMessages).toHaveLength(1);
    expect(tabB.sockets[0].helloMessages[0].claim_playback).toBeUndefined();
    expect(tabB.sockets[0].helloMessages[0].audio_ready).toBeUndefined();
    expect(tabB.claimSpy).not.toHaveBeenCalled();
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);

    // Deferred resume() resolves BETWEEN hello and ready.
    tabB.audio.outputRunning = true;
    deferred.resolve(true);
    await flushMicrotasks();

    // Still connecting: must not send playback.claim or yield Tab A before session.ready.
    expect(tabB.sockets[0].controls('playback.claim')).toHaveLength(0);
    expect(tabB.claimSpy).not.toHaveBeenCalled();
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);

    // Hub sends session.ready with playback_owner: false (Tab A still holds lease).
    tabB.sockets[0].sendReady({ playback_owner: false, playback_lease_generation: 1 });
    await connB;

    // Tab B syncs audio_ready: true and sends playback.claim('claim'), still waiting for Hub lease before yielding Tab A.
    expect(
      tabB.sockets[0]
        .controls('activity.update')
        .some((a) => a.visible === true && a.audio_ready === true)
    ).toBe(true);
    expect(tabB.sockets[0].controls('playback.claim')).toHaveLength(1);
    expect(tabB.claimSpy).not.toHaveBeenCalled();
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);

    // Hub confirms lease ownership -> Tab B yields Tab A EXACTLY ONCE.
    tabB.sockets[0].receiveJson({
      v: 1,
      type: 'playback.lease',
      epoch: 1,
      owner: true,
      generation: 2,
      reason: 'claimed',
    });
    expect(tabB.claimSpy).toHaveBeenCalledTimes(1);
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(true);

    // Duplicate playback.lease must NOT yield a second time.
    tabB.sockets[0].receiveJson({
      v: 1,
      type: 'playback.lease',
      epoch: 1,
      owner: true,
      generation: 2,
      reason: 'claimed',
    });
    expect(tabB.claimSpy).toHaveBeenCalledTimes(1);
  });

  it('Timing 2: deferred resume() resolving AFTER session.ready sends playback.claim and yields sibling exactly once upon confirmed lease', async () => {
    const tabA = createTab(true);
    const connA = tabA.controller.connect({ claimPlayback: true });
    tabA.sockets[0].openSocket();
    tabA.sockets[0].sendReady({ playback_owner: true, playback_lease_generation: 1 });
    await connA;

    const tabB = createTab(false);
    const deferred = createDeferred<boolean>();
    tabB.audio.resumeImpl = () => deferred.promise;

    const connB = tabB.controller.connect({ claimPlayback: true });
    tabB.sockets[0].openSocket();
    tabB.sockets[0].sendReady({ playback_owner: false, playback_lease_generation: 1 });
    await connB;

    // Still suspended after session.ready: zero claims, Tab A untouched.
    expect(tabB.sockets[0].controls('playback.claim')).toHaveLength(0);
    expect(tabB.claimSpy).not.toHaveBeenCalled();
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);

    // Deferred resume() resolves AFTER session.ready.
    tabB.audio.outputRunning = true;
    deferred.resolve(true);
    await flushMicrotasks();

    // Tab B syncs audio_ready: true and sends playback.claim('claim'), awaiting Hub confirmation.
    expect(
      tabB.sockets[0]
        .controls('activity.update')
        .some((a) => a.visible === true && a.audio_ready === true)
    ).toBe(true);
    expect(tabB.sockets[0].controls('playback.claim')).toHaveLength(1);
    expect(tabB.claimSpy).not.toHaveBeenCalled();
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);

    // Hub confirms lease -> Tab B yields Tab A EXACTLY ONCE.
    tabB.sockets[0].receiveJson({
      v: 1,
      type: 'playback.lease',
      epoch: 1,
      owner: true,
      generation: 2,
      reason: 'claimed',
    });
    expect(tabB.claimSpy).toHaveBeenCalledTimes(1);
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(true);
  });

  it('never yields sibling on Hub refusal, hidden tab, output loss, or resume timeout', async () => {
    const tabA = createTab(true);
    const connA = tabA.controller.connect({ claimPlayback: true });
    tabA.sockets[0].openSocket();
    tabA.sockets[0].sendReady({ playback_owner: true, playback_lease_generation: 1 });
    await connA;

    // Case 1: Hub refuses deferred claim (playback.lease owner=false).
    const tabRefuse = createTab(false);
    const defRefuse = createDeferred<boolean>();
    tabRefuse.audio.resumeImpl = () => defRefuse.promise;
    const connRefuse = tabRefuse.controller.connect({ claimPlayback: true });
    tabRefuse.sockets[0].openSocket();
    tabRefuse.sockets[0].sendReady({ playback_owner: false, playback_lease_generation: 1 });
    await connRefuse;
    tabRefuse.audio.outputRunning = true;
    defRefuse.resolve(true);
    await flushMicrotasks();
    expect(tabRefuse.sockets[0].controls('playback.claim')).toHaveLength(1);
    tabRefuse.sockets[0].receiveJson({
      v: 1,
      type: 'playback.lease',
      epoch: 1,
      owner: false,
      generation: 2,
      reason: 'refused',
    });
    expect(tabRefuse.claimSpy).not.toHaveBeenCalled();
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);

    // Case 2: Tab becomes hidden before resume() resolves.
    const tabHidden = createTab(false);
    const defHidden = createDeferred<boolean>();
    tabHidden.audio.resumeImpl = () => defHidden.promise;
    const connHidden = tabHidden.controller.connect({ claimPlayback: true });
    tabHidden.sockets[0].openSocket();
    tabHidden.sockets[0].sendReady({ playback_owner: false, playback_lease_generation: 1 });
    await connHidden;
    setVisibility('hidden');
    tabHidden.audio.outputRunning = true;
    defHidden.resolve(true);
    await flushMicrotasks();
    expect(tabHidden.sockets[0].controls('playback.claim')).toHaveLength(0);
    expect(tabHidden.claimSpy).not.toHaveBeenCalled();
    setVisibility('visible');

    // Case 3: Output interruption fires before resume() resolves.
    const tabLost = createTab(false);
    const defLost = createDeferred<boolean>();
    tabLost.audio.resumeImpl = () => defLost.promise;
    const connLost = tabLost.controller.connect({ claimPlayback: true });
    tabLost.sockets[0].openSocket();
    tabLost.sockets[0].sendReady({ playback_owner: false, playback_lease_generation: 1 });
    await connLost;
    tabLost.audio.interruptionListener?.();
    tabLost.audio.outputRunning = true;
    defLost.resolve(true);
    await flushMicrotasks();
    expect(tabLost.sockets[0].controls('playback.claim')).toHaveLength(0);
    expect(tabLost.claimSpy).not.toHaveBeenCalled();

    // Case 4: resume() hangs past PLAYBACK_RESUME_TIMEOUT_MS.
    const tabTimeout = createTab(false);
    tabTimeout.audio.resumeImpl = () => new Promise<boolean>(() => {});
    const connTimeout = tabTimeout.controller.connect({ claimPlayback: true });
    tabTimeout.sockets[0].openSocket();
    tabTimeout.sockets[0].sendReady({ playback_owner: false, playback_lease_generation: 1 });
    await connTimeout;
    await vi.advanceTimersByTimeAsync(PLAYBACK_RESUME_TIMEOUT_MS + 10);
    expect(tabTimeout.sockets[0].controls('playback.claim')).toHaveLength(0);
    expect(tabTimeout.claimSpy).not.toHaveBeenCalled();
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);
  });

  it('fences stale deferred resume() completions after disconnect, account change, passive reconnect, or newer attempt, and never double-yields on pre-hello resolution', async () => {
    const tabA = createTab(true);
    const connA = tabA.controller.connect({ claimPlayback: true });
    tabA.sockets[0].openSocket();
    tabA.sockets[0].sendReady({ playback_owner: true, playback_lease_generation: 1 });
    await connA;

    // Case 1: Disconnect + passive reconnect must ignore stale deferred resume() from earlier explicit Connect.
    const tabB = createTab(false);
    const staleDef = createDeferred<boolean>();
    tabB.audio.resumeImpl = () => staleDef.promise;
    const conn1 = tabB.controller.connect({ claimPlayback: true });
    tabB.sockets[0].openSocket();
    tabB.sockets[0].sendReady({ playback_owner: false, playback_lease_generation: 1 });
    await conn1;

    tabB.controller.disconnect();
    const passiveConn = tabB.controller.connect({ claimPlayback: false });
    tabB.sockets[1].openSocket();
    tabB.sockets[1].sendReady({ playback_owner: false, playback_lease_generation: 1 });
    await passiveConn;

    // Stale resume() from conn1 resolves now -> MUST NOT claim or yield Tab A.
    tabB.audio.outputRunning = true;
    staleDef.resolve(true);
    await flushMicrotasks();
    expect(tabB.sockets[1].controls('playback.claim')).toHaveLength(0);
    expect(tabB.claimSpy).not.toHaveBeenCalled();
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(false);

    // Case 2: Account change invalidates pending deferred resume().
    const tabAcct = createTab(false);
    const acctDef = createDeferred<boolean>();
    tabAcct.audio.resumeImpl = () => acctDef.promise;
    const connAcct = tabAcct.controller.connect({ claimPlayback: true });
    tabAcct.sockets[0].openSocket();
    tabAcct.sockets[0].sendReady({ playback_owner: false, playback_lease_generation: 1 });
    await connAcct;
    tabAcct.controller.clearDiagnosticsForAccountChange();
    tabAcct.audio.outputRunning = true;
    acctDef.resolve(true);
    await flushMicrotasks();
    expect(tabAcct.sockets[0].controls('playback.claim')).toHaveLength(0);
    expect(tabAcct.claimSpy).not.toHaveBeenCalled();

    // Case 3: Newer explicit Connect attempt fences stale resume() from earlier attempt, then succeeds once.
    const tabNewer = createTab(false);
    const defOld = createDeferred<boolean>();
    const defNew = createDeferred<boolean>();
    tabNewer.audio.resumeImpl = () => defOld.promise;
    const connOld = tabNewer.controller.connect({ claimPlayback: true });
    tabNewer.sockets[0].openSocket();
    tabNewer.sockets[0].sendReady({ playback_owner: false, playback_lease_generation: 1 });
    await connOld;

    tabNewer.controller.disconnect();
    tabNewer.audio.resumeImpl = () => defNew.promise;
    const connNew = tabNewer.controller.connect({ claimPlayback: true });
    tabNewer.sockets[1].openSocket();
    tabNewer.sockets[1].sendReady({ playback_owner: false, playback_lease_generation: 1 });
    await connNew;

    // Stale defOld resolving must NOT claim or yield Tab A.
    tabNewer.audio.outputRunning = true;
    defOld.resolve(true);
    await flushMicrotasks();
    expect(tabNewer.sockets[1].controls('playback.claim')).toHaveLength(0);
    expect(tabNewer.claimSpy).not.toHaveBeenCalled();

    // Current defNew resolving claims once and yields Tab A exactly once upon confirmed lease.
    defNew.resolve(true);
    await flushMicrotasks();
    expect(tabNewer.sockets[1].controls('playback.claim')).toHaveLength(1);
    tabNewer.sockets[1].receiveJson({
      v: 1,
      type: 'playback.lease',
      epoch: 1,
      owner: true,
      generation: 2,
      reason: 'claimed',
    });
    expect(tabNewer.claimSpy).toHaveBeenCalledTimes(1);
    expect(tabA.proactiveStore.getState().playbackOwnerElsewhere).toBe(true);

    // Case 4: Pre-hello resolution yields sibling EXACTLY ONCE (no double-yield).
    const tabPre = createTab(false);
    const preDef = createDeferred<boolean>();
    tabPre.audio.resumeImpl = () => preDef.promise;
    const connPre = tabPre.controller.connect({ claimPlayback: true });
    tabPre.audio.outputRunning = true;
    preDef.resolve(true);
    await flushMicrotasks();
    tabPre.sockets[0].openSocket();
    expect(tabPre.sockets[0].helloMessages[0]).toMatchObject({
      claim_playback: true,
      audio_ready: true,
    });
    tabPre.sockets[0].sendReady({ playback_owner: true, playback_lease_generation: 3 });
    await connPre;
    expect(tabPre.claimSpy).toHaveBeenCalledTimes(1);
  });
});
