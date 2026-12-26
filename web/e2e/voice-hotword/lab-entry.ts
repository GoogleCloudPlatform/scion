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
 *   with exact source-sample alignment, full D-09 markers, clean vs. injected-leak
 *   controls, manual-vs-wake pairing, mute/reconnect transitions, and native Web Locks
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

/** Mixes `overlay` into a copy of `base` starting at `offsetSample` (saturating Int16). */
function mixAt(base: Int16Array, overlay: Int16Array, offsetSample: number): Int16Array {
  const out = base.slice();
  for (let i = 0; i < overlay.length && offsetSample + i < out.length; i++) {
    const sum = out[offsetSample + i] + overlay[i];
    out[offsetSample + i] = Math.max(-32768, Math.min(32767, sum));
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

function int16ToBase64(samples: Int16Array): string {
  const bytes = new Uint8Array(samples.buffer, samples.byteOffset, samples.byteLength);
  let bin = '';
  const chunk = 0x8000;
  for (let i = 0; i < bytes.length; i += chunk) {
    bin += String.fromCharCode(...bytes.subarray(i, i + chunk));
  }
  return btoa(bin);
}

interface WholeClipResult {
  id: string;
  sensitivity: HotwordSensitivity;
  wakeStarts: number;
  triggerSamples16k: number[];
  totalSamples16k: number;
}

interface ScenarioBoundaries {
  readonly label: string;
  readonly pauseMs: number;
  readonly nPhraseStart24k: number;
  readonly nPhraseEnd24k: number;
  readonly nReq1Start24k: number;
  readonly nReqEnd24k: number;
  readonly sourcePcmBase64: string;
  readonly cleanRequestBase64: string;
}

interface IntegratedWasmResult {
  readonly acquireCalls: number;
  readonly manualUtteranceId: string | null;
  readonly scenarios: readonly ScenarioBoundaries[];
  readonly secondWakeStateAfter300ms: string;
  readonly thirdWakeStateAfter800ms: string;
  readonly midRequestStopState: string;
  readonly interruptionSuppressedWakes: number;
  readonly muteEvictionCompleted: boolean;
  readonly disconnectDisarmed: boolean;
  readonly nativeWebLocksConcurrentWinners: number;
  readonly nativeWebLocksPostReleaseWinner: boolean;
  readonly traces: readonly VoiceHotwordTraceEvent[];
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
    const [p1Res, p4Res] = await Promise.all([
      fetch('/hotword-fixtures/p1.pcm'),
      fetch('/hotword-fixtures/p4.pcm'),
    ]);
    if (!p1Res.ok || !p4Res.ok) throw new Error('p1.pcm or p4.pcm fixture unavailable');
    const p1_24k = upsample16kTo24k(new Int16Array(await p1Res.arrayBuffer()));
    const p4_24k = upsample16kTo24k(new Int16Array(await p4Res.arrayBuffer()));

    // Deterministic D-09 chirp templates (24 kHz).
    const mPreEarly = makeChirp24k(900, 1300, 40, 0.5);
    const mPreLate = makeChirp24k(1400, 1800, 40, 0.5);
    const mPhrase = makeChirp24k(6400, 6800, 30, 0.25);
    const mReq1 = makeChirp24k(3200, 3600, 20, 0.5);
    const mReqEnd = makeChirp24k(4800, 5200, 30, 0.5);
    const mPreMute = makeChirp24k(2000, 2400, 40, 0.5);
    const mDisconn = makeChirp24k(4000, 4400, 40, 0.5);

    // Embed upper-band M_PHRASE pilot inside p1 ("Hey Scion") at phrase midpoint.
    const p1WithPilot = mixAt(p1_24k, mPhrase, Math.floor(p1_24k.length / 2));

    const buildD09Stimulus = (
      label: string,
      pauseMs: number,
      extraSpeechMs: number
    ): { pcm: Int16Array; meta: ScenarioBoundaries } => {
      const preRegion = concatInt16(
        new Int16Array(2400),
        mPreEarly,
        new Int16Array(4800),
        mPreLate,
        new Int16Array(1200) // 50 ms guard before phrase onset
      );
      const pauseBuf = new Int16Array(Math.round((pauseMs * 24000) / 1000));
      const extraSpeech =
        extraSpeechMs > 0 ? makeSpeechTone24k(extraSpeechMs, 340) : new Int16Array(0);
      const reqCore = concatInt16(mReq1, p4_24k, extraSpeech, mReqEnd);
      const tailSilence = new Int16Array(Math.round(1.5 * 24000));

      const nPhraseStart24k = preRegion.length;
      const nPhraseEnd24k = nPhraseStart24k + p1WithPilot.length;
      const nReq1Start24k = nPhraseEnd24k + pauseBuf.length;
      const nReqEnd24k = nReq1Start24k + reqCore.length;
      const pcm = concatInt16(preRegion, p1WithPilot, pauseBuf, reqCore, tailSilence);
      // Clean control (identical request speech without M_PRE/M_PHRASE chirps).
      const cleanReq = concatInt16(p4_24k, extraSpeech);
      return {
        pcm,
        meta: {
          label,
          pauseMs,
          nPhraseStart24k,
          nPhraseEnd24k,
          nReq1Start24k,
          nReqEnd24k,
          sourcePcmBase64: int16ToBase64(pcm),
          cleanRequestBase64: int16ToBase64(cleanReq),
        },
      };
    };

    const sleep = (ms: number): Promise<void> => new Promise((r) => setTimeout(r, ms));
    const wsUrl = `ws://${window.location.host}/api/v1/voice/ws`;

    // 0. Native Chromium Web Locks cross-tab exclusivity check (same-tick concurrent claims).
    const fenceA = new mod.HotwordTabFence(1500, { lockName: 'lab-native-locks-check' });
    const fenceB = new mod.HotwordTabFence(1500, { lockName: 'lab-native-locks-check' });
    const [wonA, wonB] = await Promise.all([
      fenceA.tryAcquireExclusive(Date.now()),
      fenceB.tryAcquireExclusive(Date.now()),
    ]);
    const nativeWebLocksConcurrentWinners = Number(wonA) + Number(wonB);
    if (wonA) fenceA.release();
    else fenceB.release();
    await sleep(20);
    const nativeWebLocksPostReleaseWinner = await (wonA
      ? fenceB.tryAcquireExclusive(Date.now())
      : fenceA.tryAcquireExclusive(Date.now()));
    fenceA.dispose();
    fenceB.dispose();

    // Shared fake audio engine factory for manual & wake runs.
    const makeFakeAudio = () => {
      let emit: ((pcm: Uint8Array) => void) | null = null;
      let calls = 0;
      const engine: VoiceAudioEngine = {
        acquireMicrophone(): Promise<MediaStream> {
          calls++;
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
          emit = onPcmFrame;
          return Promise.resolve({
            stop(): void {
              emit = null;
            },
          });
        },
        enqueuePlaybackFrame(): Promise<void> {
          return Promise.resolve();
        },
        flushPlayback(): void {},
        dispose(): void {},
      };
      return {
        engine,
        getCalls: () => calls,
        async feed(samples24k: Int16Array, paceMs = 3): Promise<void> {
          for (const f of to24kFrames(samples24k)) {
            emit?.(f);
            await sleep(paceMs);
          }
        },
      };
    };

    // 1. Manual control (ptt) on identical [M_REQ1 + p4 + M_REQ_END] request audio.
    setVoiceCapabilities({ hotwordAvailable: true, toggleTalkAvailable: true });
    setVoicePreferences({ mode: 'push_to_talk', hotwordPhrases: [] });
    const manualAudio = makeFakeAudio();
    const manualCtrl = new VoiceController({
      audioEngine: manualAudio.engine,
      wsOptions: { url: wsUrl },
    });
    const manualReq = concatInt16(mReq1, p4_24k, mReqEnd);
    let manualUtteranceId: string | null;
    try {
      await manualCtrl.connect();
      await manualCtrl.beginPushToTalk();
      await manualAudio.feed(manualReq, 2);
      manualCtrl.endPushToTalk('release', 'commit');
      await sleep(100);
      const statsRes = await fetch('/__mock/stats');
      const statsJson = (await statsRes.json()) as {
        utterances: Array<{ utteranceId: string; trigger: string }>;
      };
      manualUtteranceId = statsJson.utterances[0]?.utteranceId ?? null;
    } finally {
      manualCtrl.disconnect();
    }

    // 2. Real sherpa-onnx WASM through VoiceController for full D-09 + lifecycle matrix.
    const traces: VoiceHotwordTraceEvent[] = [];
    setVoiceCapabilities({ hotwordAvailable: true, toggleTalkAvailable: true });
    setVoicePreferences({ mode: 'hotword', hotwordPhrases: [] });
    const hwAudio = makeFakeAudio();
    const integratedCtrl = new VoiceController({
      audioEngine: hwAudio.engine,
      hotwordDetectorFactory: () =>
        new mod.SherpaWorkerHotwordDetector({ workerUrl: '/hotword-worker.js' }),
      onHotwordTrace: (ev) => traces.push(ev),
      wsOptions: { url: wsUrl },
    });

    const scenarios: ScenarioBoundaries[] = [];

    try {
      await integratedCtrl.connect();
      await integratedCtrl.armHotword();

      // Turn 1: D-09a (0 ms pause, > 3 s request)
      const s0 = buildD09Stimulus('d09a-0ms-over3s', 0, 2200);
      scenarios.push(s0.meta);
      await hwAudio.feed(s0.pcm, 3);
      await sleep(250);

      // Turn 2: D-09a (300 ms pause) — second distinct wake WITHOUT another click!
      const s300 = buildD09Stimulus('d09a-300ms', 300, 0);
      scenarios.push(s300.meta);
      await hwAudio.feed(s300.pcm, 3);
      await sleep(250);
      const secondWakeStateAfter300ms = integratedCtrl.getState().hotwordState;

      // Turn 3: D-09a (800 ms pause) — third distinct wake WITHOUT another click!
      const s800 = buildD09Stimulus('d09a-800ms', 800, 0);
      scenarios.push(s800.meta);
      await hwAudio.feed(s800.pcm, 3);
      await sleep(250);
      const thirdWakeStateAfter800ms = integratedCtrl.getState().hotwordState;

      // Playback interruption check: p1+p4 during playbackActive must produce 0 wakes.
      const wakesBeforePlayback = traces.filter((t) => t.kind === 'wake').length;
      (integratedCtrl as unknown as { playbackActive: boolean }).playbackActive = true;
      await hwAudio.feed(concatInt16(new Int16Array(2400), p1WithPilot, p4_24k), 2);
      const wakesAfterPlayback = traces.filter((t) => t.kind === 'wake').length;
      (integratedCtrl as unknown as { playbackActive: boolean }).playbackActive = false;
      await hwAudio.feed(new Int16Array(480), 2);
      await sleep(450);

      // Mid-request Stop: wake on p1 + p4, stream briefly, then explicit Stop.
      await hwAudio.feed(
        concatInt16(
          new Int16Array(2400),
          p1WithPilot,
          new Int16Array(7200),
          p4_24k.subarray(0, 12000)
        ),
        3
      );
      await sleep(100);
      integratedCtrl.disarmHotword('stop');
      const midRequestStopState = integratedCtrl.getState().hotwordState;

      // D-09b (Mute -> Unmute eviction): arm, feed M_PRE_PREMUTE, micOff(), re-arm, wake + 300ms + M_REQ1 + p4.
      await integratedCtrl.armHotword();
      await hwAudio.feed(concatInt16(mPreMute, new Int16Array(2400)), 2);
      integratedCtrl.micOff();
      await sleep(50);
      await integratedCtrl.armHotword();
      const sMute = buildD09Stimulus('d09b-post-unmute-300ms', 300, 0);
      scenarios.push(sMute.meta);
      await hwAudio.feed(sMute.pcm, 3);
      await sleep(250);
      const muteEvictionCompleted = integratedCtrl.getState().hotwordState === 'waiting';

      // D-09c (Drop -> Reconnect eviction): feed M_PRE_DISCONN, disconnect, reconnect -> stays disarmed!
      await hwAudio.feed(concatInt16(mDisconn, new Int16Array(2400)), 2);
      integratedCtrl.disconnect();
      await sleep(50);
      const disconnectDisarmed = !integratedCtrl.getState().hotwordArmed;
      await integratedCtrl.connect();
      await sleep(50);

      return {
        acquireCalls: hwAudio.getCalls(),
        manualUtteranceId,
        scenarios,
        secondWakeStateAfter300ms,
        thirdWakeStateAfter800ms,
        midRequestStopState,
        interruptionSuppressedWakes: wakesAfterPlayback - wakesBeforePlayback,
        muteEvictionCompleted,
        disconnectDisarmed: disconnectDisarmed && !integratedCtrl.getState().hotwordArmed,
        nativeWebLocksConcurrentWinners,
        nativeWebLocksPostReleaseWinner,
        traces,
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
