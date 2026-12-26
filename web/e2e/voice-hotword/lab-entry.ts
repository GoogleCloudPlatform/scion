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
 * Isolated loopback lab entry module for VM-3C-hotword Playwright verification.
 *
 * Mounts the real <scion-voice-mic-button> + <scion-page-voice> + VoiceController,
 * registers the sherpa-onnx Worker detector ONLY in this loopback lab, and exposes
 * deterministic test hooks on window.__HOTWORD_LAB__ for:
 * - UI state & layout bounding-box checks across 320/375/390/1280px viewports
 * - Whole-clip sherpa-onnx WASM Standard vs. Sensitive start-count sweeps
 * - Real sherpa-onnx WASM integrated through VoiceController to the mock WS receiver
 */

import '@shoelace-style/shoelace/dist/themes/light.css';
import '@shoelace-style/shoelace/dist/components/icon/icon.js';
import '@shoelace-style/shoelace/dist/components/button/button.js';
import '@shoelace-style/shoelace/dist/components/badge/badge.js';
import '@shoelace-style/shoelace/dist/components/alert/alert.js';
import '@shoelace-style/shoelace/dist/components/input/input.js';
import '@shoelace-style/shoelace/dist/components/radio/radio.js';
import '@shoelace-style/shoelace/dist/components/radio-group/radio-group.js';
import '@shoelace-style/shoelace/dist/components/details/details.js';
import { setBasePath } from '@shoelace-style/shoelace/dist/utilities/base-path.js';

import { setServerFlags, VOICE_MODE_FLAG } from '../../src/utils/feature-flags.js';
import {
  publishVoiceChromeSnapshot,
  setVoiceCapabilities,
  setVoicePreferences,
} from '../../src/client/voice-events.js';
import {
  VoiceController,
  getVoiceController,
  type VoiceHotwordTraceEvent,
} from '../../src/client/voice-controller.js';
import {
  getLoadedVoiceHotwordEngineModule,
  loadVoiceHotwordEngine,
} from '../../src/client/voice-hotword-loader.js';
import type { HotwordSensitivity } from '../../src/client/voice-hotword-engine.js';
import type { VoiceAudioCaptureSession, VoiceAudioEngine } from '../../src/client/voice-audio.js';
import type { AudioFormat } from '../../src/client/voice-protocol.js';
import '../../src/components/shared/voice-mic-button.js';
import '../../src/components/pages/voice.js';

setBasePath('/shoelace');
setServerFlags({ [VOICE_MODE_FLAG]: true });
setVoiceCapabilities({ hotwordAvailable: true, toggleTalkAvailable: true });
setVoicePreferences({ mode: 'hotword', hotwordPhrases: [] });

const controller = getVoiceController();

/** Upsamples 16 kHz Int16 PCM to 24 kHz Int16 PCM via linear interpolation. */
function upsample16kTo24k(src: Int16Array): Int16Array {
  const outLen = Math.round((src.length * 24000) / 16000);
  const out = new Int16Array(outLen);
  for (let i = 0; i < outLen; i++) {
    const pos = (i * 16000) / 24000;
    const idx = Math.floor(pos);
    const frac = pos - idx;
    const s0 = src[Math.min(idx, src.length - 1)] ?? 0;
    const s1 = src[Math.min(idx + 1, src.length - 1)] ?? s0;
    out[i] = Math.round(s0 + (s1 - s0) * frac);
  }
  return out;
}

/** Generates a 24 kHz linear chirp in Int16 PCM. */
function makeChirp24k(f0: number, f1: number, durationMs: number, amp = 0.5): Int16Array {
  const n = Math.round((durationMs * 24000) / 1000);
  const out = new Int16Array(n);
  const durS = durationMs / 1000;
  for (let i = 0; i < n; i++) {
    const t = i / 24000;
    const phase = 2 * Math.PI * (f0 * t + ((f1 - f0) / (2 * durS)) * t * t);
    out[i] = Math.round(Math.sin(phase) * amp * 32767);
  }
  return out;
}

/** Generates a 24 kHz speech-like amplitude-modulated tone. */
function makeSpeechTone24k(durationMs: number, hz = 340, amp = 0.25): Int16Array {
  const n = Math.round((durationMs * 24000) / 1000);
  const out = new Int16Array(n);
  for (let i = 0; i < n; i++) {
    const t = i / 24000;
    const env = 1 + 0.2 * Math.sin(2 * Math.PI * 4 * t);
    out[i] = Math.round(Math.sin(2 * Math.PI * hz * t) * amp * env * 32767);
  }
  return out;
}

function concatInt16(...parts: Int16Array[]): Int16Array {
  const total = parts.reduce((acc, p) => acc + p.length, 0);
  const out = new Int16Array(total);
  let off = 0;
  for (const p of parts) {
    out.set(p, off);
    off += p.length;
  }
  return out;
}

function to24kFrames(samples: Int16Array): Uint8Array[] {
  const frames: Uint8Array[] = [];
  for (let i = 0; i < samples.length; i += 480) {
    const buf = new Uint8Array(960);
    const view = new DataView(buf.buffer);
    for (let j = 0; j < 480; j++) {
      view.setInt16(j * 2, samples[i + j] ?? 0, true);
    }
    frames.push(buf);
  }
  return frames;
}

interface WholeClipResult {
  id: string;
  sensitivity: HotwordSensitivity;
  wakeStarts: number;
  triggerSamples16k: number[];
  totalSamples16k: number;
}

interface IntegratedWasmResult {
  acquireCalls: number;
  traces: VoiceHotwordTraceEvent[];
  secondWakeStateAfterTurn2: string;
  midRequestStopState: string;
  interruptionSuppressedWakes: number;
  mPreChirpDurationMs: number;
  mReqEndChirpDurationMs: number;
}

interface LabApi {
  isHotwordEngineLoaded(): boolean;
  configureSherpaWorker(): Promise<void>;
  setHotwordPreferences(phrases: string[], available?: boolean): void;
  setSensitivity(sensitivity: HotwordSensitivity): void;
  runWasmFixture(fixtureId: string, sensitivity: HotwordSensitivity): Promise<WholeClipResult>;
  runIntegratedWasmE2E(): Promise<IntegratedWasmResult>;
  getState(): ReturnType<typeof controller.getState>;
  arm(): Promise<void>;
  disarm(): void;
  simulateStateForScreenshot(
    state: 'disarmed' | 'waiting' | 'listening' | 'stopped' | 'unavailable'
  ): void;
}

const labApi: LabApi = {
  isHotwordEngineLoaded: () => getLoadedVoiceHotwordEngineModule() !== null,

  async configureSherpaWorker(): Promise<void> {
    const mod = await loadVoiceHotwordEngine();
    controller.setHotwordDetectorFactory(
      () => new mod.SherpaWorkerHotwordDetector({ workerUrl: '/hotword-worker.js' })
    );
  },

  setHotwordPreferences(phrases: string[], available = true): void {
    setVoiceCapabilities({ hotwordAvailable: available, toggleTalkAvailable: true });
    setVoicePreferences({ mode: 'hotword', hotwordPhrases: phrases });
  },

  setSensitivity(sensitivity: HotwordSensitivity): void {
    controller.setHotwordSensitivity(sensitivity);
  },

  async runWasmFixture(
    fixtureId: string,
    sensitivity: HotwordSensitivity
  ): Promise<WholeClipResult> {
    const mod = await loadVoiceHotwordEngine();
    const detector = new mod.SherpaWorkerHotwordDetector({ workerUrl: '/hotword-worker.js' });
    try {
      await detector.init({ phrase: 'Hey Scion', sensitivity });
      const res = await fetch(`/hotword-fixtures/${fixtureId}.pcm`);
      if (!res.ok) throw new Error(`Fixture ${fixtureId} not found (${res.status})`);
      const pcm16 = new Int16Array(await res.arrayBuffer());
      const padded = new Float32Array(pcm16.length + 16000);
      for (let i = 0; i < pcm16.length; i++) {
        padded[4000 + i] = pcm16[i] / 32768;
      }
      // Feed the ENTIRE clip (re-arming after any trigger) to count actual wake starts,
      // not just a first-hit boolean.
      const triggerSamples16k: number[] = [];
      for (let off = 0; off < padded.length; off += 320) {
        const frame = padded.subarray(off, Math.min(off + 320, padded.length));
        const hit = await detector.process(frame);
        if (hit) {
          triggerSamples16k.push(off + frame.length);
          await detector.reset({ phrase: 'Hey Scion', sensitivity });
        }
      }
      return {
        id: fixtureId,
        sensitivity,
        wakeStarts: triggerSamples16k.length,
        triggerSamples16k,
        totalSamples16k: pcm16.length,
      };
    } finally {
      detector.dispose();
    }
  },

  async runIntegratedWasmE2E(): Promise<IntegratedWasmResult> {
    await fetch('/__mock/reset', { method: 'POST' });
    const mod = await loadVoiceHotwordEngine();
    const p3Res = await fetch('/hotword-fixtures/p3.pcm');
    if (!p3Res.ok) throw new Error('p3.pcm fixture unavailable');
    const p3_16k = new Int16Array(await p3Res.arrayBuffer());
    const p3_24k = upsample16kTo24k(p3_16k);

    let emitPcm: ((pcm: Uint8Array) => void) | null = null;
    let acquireCalls = 0;
    const fakeAudio: VoiceAudioEngine = {
      acquireMicrophone(): Promise<MediaStream> {
        acquireCalls++;
        const track = {
          stop(): void {},
          addEventListener(): void {},
          removeEventListener(): void {},
          label: 'Loopback Synthetic Mic',
          muted: false,
          readyState: 'live',
        };
        return Promise.resolve({
          getTracks: () => [track],
          getAudioTracks: () => [track],
        } as unknown as MediaStream);
      },
      stopMediaStream(): void {},
      startCaptureWorklet(
        _stream: MediaStream,
        _format: AudioFormat,
        onPcmFrame: (pcm: Uint8Array) => void
      ): Promise<VoiceAudioCaptureSession> {
        emitPcm = onPcmFrame;
        return Promise.resolve({
          stop(): void {
            emitPcm = null;
          },
        });
      },
      enqueuePlaybackFrame(): Promise<void> {
        return Promise.resolve();
      },
      flushPlayback(): void {},
      dispose(): void {},
    };

    const traces: VoiceHotwordTraceEvent[] = [];
    setVoiceCapabilities({ hotwordAvailable: true, toggleTalkAvailable: true });
    setVoicePreferences({ mode: 'hotword', hotwordPhrases: [] });

    const wsUrl = `ws://${window.location.host}/api/v1/voice/ws`;
    const integratedCtrl = new VoiceController({
      audioEngine: fakeAudio,
      hotwordDetectorFactory: () =>
        new mod.SherpaWorkerHotwordDetector({ workerUrl: '/hotword-worker.js' }),
      onHotwordTrace: (ev) => traces.push(ev),
      wsOptions: { url: wsUrl },
    });

    const sleep = (ms: number): Promise<void> => new Promise((r) => setTimeout(r, ms));
    const feed = async (samples24k: Int16Array, paceMs = 2): Promise<void> => {
      for (const f of to24kFrames(samples24k)) {
        emitPcm?.(f);
        await sleep(paceMs);
      }
    };

    try {
      await integratedCtrl.connect();
      await integratedCtrl.armHotword();
      if (acquireCalls === 0) {
        const st = integratedCtrl.getState();
        throw new Error(
          `armHotword did not acquire mic: hotwordState=${st.hotwordState} conn=${st.connectionState} error=${JSON.stringify(st.error)}`
        );
      }

      // Turn 1: M_PRE chirp (900->1300 Hz, 40ms) -> p3 ("Hey Scion ask the build agent what failed.")
      // -> extended continuous request (> 3 s) -> M_REQ_END chirp (4800->5200 Hz, 30ms) -> 1.4s silence
      const mPre = makeChirp24k(900, 1300, 40);
      const mReqEnd = makeChirp24k(4800, 5200, 30);
      const turn1Pcm = concatInt16(
        new Int16Array(2400),
        mPre,
        new Int16Array(2400),
        p3_24k,
        makeSpeechTone24k(3400, 340),
        mReqEnd,
        new Int16Array(Math.round(1.5 * 24000))
      );
      await feed(turn1Pcm, 3);
      // Wait for worker + turn commit settlement back into waiting.
      await sleep(250);

      // Interruption check: verify playbackActive suppresses wake on p3 while waiting.
      const wakesBeforePlayback = traces.filter((t) => t.kind === 'wake').length;
      (integratedCtrl as unknown as { playbackActive: boolean }).playbackActive = true;
      await feed(concatInt16(new Int16Array(2400), p3_24k), 2);
      const wakesAfterPlayback = traces.filter((t) => t.kind === 'wake').length;
      (integratedCtrl as unknown as { playbackActive: boolean }).playbackActive = false;
      // Deliver one frame so the suppression gate observes playbackActive=false,
      // then wait past the 400 ms playback hangover before Turn 2 begins.
      await feed(new Int16Array(480), 2);
      await sleep(450);

      // Turn 2: Second distinct wake WITHOUT another click!
      const turn2Pcm = concatInt16(
        new Int16Array(2400),
        p3_24k,
        makeSpeechTone24k(1200, 410),
        new Int16Array(Math.round(1.5 * 24000))
      );
      await feed(turn2Pcm, 3);
      await sleep(250);
      const secondWakeStateAfterTurn2 = integratedCtrl.getState().hotwordState;

      // Turn 3: Mid-request Stop — trigger wake, stream 400 ms, then explicit Stop!
      await feed(concatInt16(new Int16Array(2400), p3_24k.subarray(0, 32000)), 3);
      await sleep(100);
      integratedCtrl.disarmHotword('stop');
      const midRequestStopState = integratedCtrl.getState().hotwordState;

      return {
        acquireCalls,
        traces,
        secondWakeStateAfterTurn2,
        midRequestStopState,
        interruptionSuppressedWakes: wakesAfterPlayback - wakesBeforePlayback,
        mPreChirpDurationMs: 40,
        mReqEndChirpDurationMs: 30,
      };
    } finally {
      integratedCtrl.disarmHotword('teardown');
      integratedCtrl.disconnect();
    }
  },

  getState: () => controller.getState(),
  arm: () => controller.armHotword(),
  disarm: () => controller.disarmHotword('stop'),

  simulateStateForScreenshot(state) {
    const page = document.getElementById('voice-page') as unknown as {
      voiceState: Record<string, unknown>;
      requestUpdate(): void;
    };
    if (!page) return;
    if (state === 'unavailable') {
      setVoiceCapabilities({ hotwordAvailable: true, toggleTalkAvailable: true });
      setVoicePreferences({ mode: 'hotword', hotwordPhrases: ['Computer'] });
      page.voiceState = {
        ...controller.getState(),
        connectionState: 'connected',
        hotwordState: 'unavailable',
        hotwordArmed: false,
        localListening: false,
        micState: 'mic_off',
      };
      publishVoiceChromeSnapshot({
        micState: 'mic_off',
        connectionState: 'connected',
        localListening: false,
        pendingReplyCount: 0,
        playbackActive: false,
        errorMessage: null,
      });
    } else {
      setVoiceCapabilities({ hotwordAvailable: true, toggleTalkAvailable: true });
      setVoicePreferences({ mode: 'hotword', hotwordPhrases: [] });
      const micState =
        state === 'listening' ? 'sending' : state === 'waiting' ? 'on_device' : 'mic_off';
      const localListening = state === 'waiting';
      page.voiceState = {
        ...controller.getState(),
        connectionState: 'connected',
        hotwordState: state,
        hotwordArmed: state === 'waiting' || state === 'listening',
        localListening,
        micState,
      };
      publishVoiceChromeSnapshot({
        micState,
        connectionState: 'connected',
        localListening,
        pendingReplyCount: 0,
        playbackActive: false,
        errorMessage: null,
      });
    }
    page.requestUpdate();
  },
};

(window as unknown as { __HOTWORD_LAB__: LabApi }).__HOTWORD_LAB__ = labApi;
