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
import { CountingAudioEngine, RecordingSocket } from './testing/voice-fakes.js';
import { scriptFrames, silence, tone } from './testing/synthetic-pcm.js';
import { VOICE_WS_EXT_SUBPROTOCOL, defaultAudioFormat } from './voice-protocol.js';
import { VoiceController } from './voice-controller.js';
import {
  resetVoiceEventsStateForTests,
  setVoicePreferences,
  setVoiceTurnDetection,
} from './voice-events.js';

const speech = (ms: number) => tone(-20, ms);

function setVisibility(state: 'visible' | 'hidden'): void {
  Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => state });
  document.dispatchEvent(new Event('visibilitychange'));
}

class ExtRecordingSocket extends RecordingSocket {
  protocol = VOICE_WS_EXT_SUBPROTOCOL;

  override completeHandshake(
    options: Parameters<RecordingSocket['completeHandshake']>[0] = {}
  ): void {
    this.readyState = RecordingSocket.OPEN;
    this.onopen?.(new Event('open'));
    this.receive(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['proactive_v1', 'app_readiness_v1', 'spoken_confirm_v1'],
        session_id: 'vs_hesit_1',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: options.idleTimeoutMs ?? 60000,
        pending_count: 0,
        reconciled: true,
        ...(options.autoTurns === false ? {} : { auto_turns: true }),
      })
    );
  }
}

interface HesitationHarness {
  controller: VoiceController;
  audio: CountingAudioEngine;
  sockets: ExtRecordingSocket[];
  socket: () => ExtRecordingSocket;
  startAuto: () => Promise<void>;
  feedSpeech: (ms: number) => Promise<void>;
  captureCallbacks: Array<(pcm: Uint8Array) => void>;
}

function createHesitationHarness(): HesitationHarness {
  setVoicePreferences({ mode: 'toggle_talk' });
  setVoiceTurnDetection('auto');
  const audio = new CountingAudioEngine();
  const captureCallbacks: Array<(pcm: Uint8Array) => void> = [];
  const origStart = audio.startCaptureWorklet.bind(audio);
  audio.startCaptureWorklet = (stream, format, onPcmFrame) => {
    captureCallbacks.push(onPcmFrame);
    return origStart(stream, format, onPcmFrame);
  };
  const sockets: ExtRecordingSocket[] = [];
  const controller = new VoiceController({
    audioEngine: audio,
    autoTurnsEnabled: () => true,
    wsOptions: {
      url: 'ws://localhost:8080/api/v1/voice/ws',
      wsFactory: () => {
        const s = new ExtRecordingSocket();
        sockets.push(s);
        queueMicrotask(() => s.completeHandshake());
        return s as unknown as WebSocket;
      },
    },
  });

  const startAuto = async () => {
    await controller.toggleTalk();
    await vi.advanceTimersByTimeAsync(0);
  };

  const feedSpeech = async (ms: number) => {
    const frames = scriptFrames([silence(200), speech(ms)]);
    for (const f of frames) {
      audio.emitPcm?.(f);
      await vi.advanceTimersByTimeAsync(20);
    }
  };

  return {
    controller,
    audio,
    sockets,
    socket: () => sockets[sockets.length - 1],
    startAuto,
    feedSpeech,
    captureCallbacks,
  };
}

describe('VoiceController hesitation reset & stale-callback guards', () => {
  const controllers: VoiceController[] = [];

  function makeHarness(): HesitationHarness {
    const h = createHesitationHarness();
    controllers.push(h.controller);
    return h;
  }

  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(1_800_000_000_000);
    setVisibility('visible');
  });

  afterEach(() => {
    while (controllers.length > 0) controllers.pop()!.destroyForTests();
    resetVoiceEventsStateForTests();
    vi.useRealTimers();
    setVisibility('visible');
  });

  it('sends user_hesitating: true during active speech (positive control) and clears it on commit/finishListening', async () => {
    const h = makeHarness();
    await h.startAuto();
    await h.feedSpeech(600);

    const sock = h.socket();
    const hesitatingUpdates = sock
      .controls('activity.update')
      .filter((m) => m.user_hesitating === true);
    expect(hesitatingUpdates.length).toBeGreaterThanOrEqual(1);

    // Finish listening (commits turn and transitions mic_off).
    h.controller.finishListening();
    await vi.advanceTimersByTimeAsync(500);

    const micOffUpdates = sock.controls('activity.update').filter((m) => m.mic_state === 'mic_off');
    expect(micOffUpdates.length).toBeGreaterThanOrEqual(1);
    expect(micOffUpdates[micOffUpdates.length - 1].user_hesitating).toBe(false);

    // Subsequent claimPlayback while mic_off must NOT re-send user_hesitating: true.
    const beforeClaim = sock.controls('activity.update').length;
    h.controller.claimPlayback();
    const afterClaim = sock.controls('activity.update').slice(beforeClaim);
    expect(afterClaim.length).toBeGreaterThanOrEqual(1);
    expect(afterClaim.every((m) => m.user_hesitating === false)).toBe(true);
  });

  it('resets hesitation on micOff / stopListening and never re-sends true on claimPlayback or visibility change', async () => {
    const h = makeHarness();
    await h.startAuto();
    await h.feedSpeech(600);

    const sock = h.socket();
    expect(sock.controls('activity.update').some((m) => m.user_hesitating === true)).toBe(true);

    h.controller.micOff();
    await vi.advanceTimersByTimeAsync(500);

    const micOffUpdates = sock.controls('activity.update').filter((m) => m.mic_state === 'mic_off');
    expect(micOffUpdates.length).toBeGreaterThanOrEqual(1);
    expect(micOffUpdates.every((m) => m.user_hesitating === false)).toBe(true);

    // Hidden -> visible cycle while mic_off must send user_hesitating: false.
    const beforeVis = sock.controls('activity.update').length;
    setVisibility('hidden');
    setVisibility('visible');
    const visUpdates = sock.controls('activity.update').slice(beforeVis);
    expect(visUpdates.length).toBeGreaterThanOrEqual(2);
    expect(visUpdates.every((m) => m.user_hesitating === false)).toBe(true);
  });

  it('resets hesitation on hidden -> away -> visible transition during active speech', async () => {
    const h = makeHarness();
    await h.startAuto();
    await h.feedSpeech(600);

    const sock = h.socket();
    const beforeHide = sock.controls('activity.update').length;
    setVisibility('hidden');
    setVisibility('visible');

    const updates = sock.controls('activity.update').slice(beforeHide);
    const awayUpdate = updates.find((m) => m.presence === 'away');
    const activeUpdate = updates.find((m) => m.presence === 'active' && m.mic_state === 'mic_off');
    expect(awayUpdate).toBeDefined();
    expect(awayUpdate!.user_hesitating).toBe(false);
    expect(activeUpdate).toBeDefined();
    expect(activeUpdate!.user_hesitating).toBe(false);
  });

  it('sends user_hesitating: false on manual stopCapture mic_off update', async () => {
    const h = makeHarness();
    setVoicePreferences({ mode: 'toggle_talk' });
    setVoiceTurnDetection('manual');

    await h.controller.toggleTalk();
    await vi.advanceTimersByTimeAsync(0);

    const sock = h.socket();
    // Feed one frame so input.start is sent.
    h.audio.emitPcm?.(scriptFrames([speech(100)])[0]);
    const beforeStop = sock.controls('activity.update').length;
    h.controller.stopCapture('stop', 'commit');

    const afterStop = sock
      .controls('activity.update')
      .slice(beforeStop)
      .filter((m) => m.mic_state === 'mic_off');
    expect(afterStop.length).toBeGreaterThanOrEqual(1);
    expect(afterStop.every((m) => m.user_hesitating === false)).toBe(true);
  });

  it('rejects late capture callbacks from an old capture generation after stop and across restart', async () => {
    const h = makeHarness();
    await h.startAuto();
    expect(h.captureCallbacks).toHaveLength(1);
    const oldCallback = h.captureCallbacks[0];

    // Stop listening cleanly.
    h.controller.micOff();
    await vi.advanceTimersByTimeAsync(500);

    const sock = h.socket();
    const countAfterStop = sock.controls('activity.update').length;

    // Fire late PCM frames into the stale callback from the stopped capture session.
    for (const f of scriptFrames([silence(200), speech(600)])) {
      oldCallback(f);
      await vi.advanceTimersByTimeAsync(20);
    }

    const lateUpdates = sock.controls('activity.update').slice(countAfterStop);
    expect(lateUpdates.some((m) => m.user_hesitating === true)).toBe(false);
    expect(h.controller.getState().micState).toBe('mic_off');

    // Start a fresh capture session (generation 2); oldCallback must still be rejected.
    await h.startAuto();
    expect(h.captureCallbacks).toHaveLength(2);
    const countBeforeStale = sock.controls('activity.update').length;
    for (const f of scriptFrames([silence(200), speech(600)])) {
      oldCallback(f);
      await vi.advanceTimersByTimeAsync(20);
    }
    const staleDuringNew = sock.controls('activity.update').slice(countBeforeStale);
    expect(staleDuringNew.some((m) => m.user_hesitating === true)).toBe(false);
  });

  it('does not leak stale user_hesitating across transport disconnect and reconnect', async () => {
    const h = makeHarness();
    await h.startAuto();
    await h.feedSpeech(600);

    // Drop transport mid-hesitation.
    h.socket().drop(1006, 'network_drop');
    await Promise.resolve();
    await Promise.resolve();

    expect(h.controller.getState().micState).toBe('mic_off');

    // Reconnect and claim playback while mic_off.
    await h.controller.connect({ claimPlayback: true });
    await Promise.resolve();
    await Promise.resolve();

    const sock2 = h.socket();
    expect(sock2).not.toBe(h.sockets[0]);
    h.controller.claimPlayback();

    const updates = sock2.controls('activity.update');
    expect(updates.length).toBeGreaterThanOrEqual(1);
    expect(updates.every((m) => m.user_hesitating === false)).toBe(true);
  });
});
