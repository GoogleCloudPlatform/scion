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
 * Isolated browser lab entry module for VM-3C-hotword Slice 2 verification.
 *
 * - Instantiates ONE InPageMockReceiver and binds the app-shell VoiceController
 *   singleton to it BEFORE mounting <scion-voice-mic-button> and <scion-page-voice>.
 * - Displays the local-only promise ONLY after verifying the live singleton
 *   actually bound its transport socket to InPageMockReceiver (never hardcoded).
 * - Clears all volatile replay PCM copies on next attempt, Clear, or ANY disarm
 *   transition (stopped, unavailable, disarmed, teardown).
 * - Supports driving the real visible controls with injected synthetic media for
 *   manual, hotword, and replay verification with zero network audio.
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
  getVoiceCapabilities,
  getVoicePreferences,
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
import {
  BrowserVoiceAudioEngine,
  type VoiceAudioCaptureSession,
  type VoiceAudioEngine,
} from '../../src/client/voice-audio.js';
import type { AudioFormat } from '../../src/client/voice-protocol.js';
import { InPageMockReceiver, type InPageMockStats } from './in-page-mock-receiver.js';
import {
  formatDeviceReadinessSummary,
  probeHotwordDeviceReadiness,
  type HotwordDeviceReadinessReport,
} from './device-readiness.js';

setBasePath('/shoelace');
setServerFlags({ [VOICE_MODE_FLAG]: true });
// Keep hotword unavailable until bootstrapLab verifies live in-page mock transport binding.
setVoiceCapabilities({ hotwordAvailable: false, toggleTalkAvailable: true });
setVoicePreferences({ mode: 'hotword', hotwordPhrases: [] });

// Switchable audio engine: real browser mic by default, or synthetic PCM feeder
// when Playwright drives the real visible controls offline.
let syntheticMicEnabled = false;
let syntheticEmit: ((pcm: Uint8Array) => void) | null = null;
const browserAudio = new BrowserVoiceAudioEngine();

const labAudioEngine: VoiceAudioEngine = {
  acquireMicrophone(): Promise<MediaStream> {
    if (!syntheticMicEnabled) return browserAudio.acquireMicrophone();
    const track = {
      stop(): void {},
      addEventListener(): void {},
      removeEventListener(): void {},
      label: 'Synthetic Lab Mic',
      muted: false,
      readyState: 'live',
    };
    return Promise.resolve({
      getTracks: () => [track],
      getAudioTracks: () => [track],
    } as unknown as MediaStream);
  },
  stopMediaStream(stream: MediaStream): void {
    if (!syntheticMicEnabled) {
      browserAudio.stopMediaStream(stream);
      return;
    }
    for (const t of stream.getTracks()) t.stop();
  },
  startCaptureWorklet(
    stream: MediaStream,
    format: AudioFormat,
    onPcmFrame: (pcm: Uint8Array, meta?: { sourcePeak: number }) => void
  ): Promise<VoiceAudioCaptureSession> {
    if (!syntheticMicEnabled) {
      return browserAudio.startCaptureWorklet(stream, format, onPcmFrame);
    }
    syntheticEmit = onPcmFrame;
    return Promise.resolve({
      stop(): void {
        syntheticEmit = null;
        for (const t of stream.getTracks()) t.stop();
      },
    });
  },
  enqueuePlaybackFrame(frame: Uint8Array, format: AudioFormat, generation: number): Promise<void> {
    return browserAudio.enqueuePlaybackFrame(frame, format, generation);
  },
  flushPlayback(newGeneration: number): void {
    browserAudio.flushPlayback(newGeneration);
  },
  dispose(): void {
    syntheticEmit = null;
    browserAudio.dispose();
  },
};

// 1. Bind the app-shell singleton VoiceController to ONE isolated in-page mock
// receiver BEFORE mounting any UI components.
let controllerRef: VoiceController | null = null;
const inPageMock = new InPageMockReceiver({
  onReplayStateChange: (active) => {
    controllerRef?.setHotwordLocalReplayActive(active);
  },
});

const controller = getVoiceController({
  audioEngine: labAudioEngine,
  wsOptions: {
    url: 'ws://inpage.local/mock',
    wsFactory: () => inPageMock.createSocket(),
  },
});
controllerRef = controller;

type VoicePageHost = HTMLElement & {
  hotwordTestMode: boolean;
  voiceState: Record<string, unknown>;
  requestUpdate(): void;
};

let voicePageEl: VoicePageHost | null = null;
const promiseEl = document.querySelector<HTMLElement>('[data-lab-promise]');
const receiptStatusEl = document.querySelector<HTMLElement>('[data-lab-receipt-status]');
const playReplayBtn = document.querySelector<HTMLButtonElement>('[data-lab-play-replay]');
const clearReplayBtn = document.querySelector<HTMLButtonElement>('[data-lab-clear-replay]');

function syncReplayUi(): void {
  if (receiptStatusEl) {
    receiptStatusEl.textContent = inPageMock.receiptText ?? 'No test request captured yet.';
  }
  const hasReplay = inPageMock.hasLatestReplay;
  if (playReplayBtn) {
    playReplayBtn.disabled = !hasReplay;
    playReplayBtn.textContent = inPageMock.isReplayActive
      ? 'Stop replay'
      : 'Play last test request';
  }
  if (clearReplayBtn) {
    clearReplayBtn.disabled = !hasReplay;
  }
}

inPageMock.subscribe(syncReplayUi);
syncReplayUi();

playReplayBtn?.addEventListener('click', () => {
  if (inPageMock.isReplayActive) {
    inPageMock.stopReplay();
    return;
  }
  void inPageMock.playLatestReplay();
});

clearReplayBtn?.addEventListener('click', () => {
  inPageMock.clearLatestReplay(false);
});

// Clear volatile replay on ANY disarm transition (stopped, unavailable, disarmed)
// AND on disconnect, pagehide, or tab hide regardless of arming state.
let prevHotwordArmed = false;
let prevConnState: string = controller.getState().connectionState;
controller.subscribe((st) => {
  const disarmedNow = prevHotwordArmed && !st.hotwordArmed;
  const disconnectedNow = prevConnState !== 'disconnected' && st.connectionState === 'disconnected';
  prevHotwordArmed = st.hotwordArmed;
  prevConnState = st.connectionState;
  if (
    disarmedNow ||
    disconnectedNow ||
    (!st.hotwordArmed && st.hotwordState === 'unavailable' && inPageMock.hasLatestReplay)
  ) {
    inPageMock.clearLatestReplay(false);
  }
});

window.addEventListener('pagehide', () => {
  inPageMock.clearLatestReplay(false);
});
document.addEventListener('visibilitychange', () => {
  if (document.hidden) {
    inPageMock.clearLatestReplay(false);
  }
});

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

/** Trims leading/trailing silence below threshold (keeping 10 ms guard). */
function trimSilence24k(pcm: Int16Array, threshold = 300): Int16Array {
  let start = 0;
  let end = pcm.length;
  while (start < end && Math.abs(pcm[start]) < threshold) start++;
  while (end > start && Math.abs(pcm[end - 1]) < threshold) end--;
  return pcm.subarray(Math.max(0, start - 240), Math.min(pcm.length, end + 240));
}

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

function makeChime16k(): Int16Array {
  const n = Math.round(0.095 * 16000);
  const out = new Int16Array(n);
  for (let i = 0; i < n; i++) {
    const t = i / 16000;
    const f = t < 0.045 ? 659.25 : 880;
    const env = t < 0.01 ? t / 0.01 : Math.exp(-40 * (t - 0.01));
    out[i] = Math.round(Math.sin(2 * Math.PI * f * t) * 0.25 * env * 32767);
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

const pcmFetchCache = new Map<string, Promise<Int16Array>>();

async function fetchPcm16(url: string): Promise<Int16Array> {
  let pending = pcmFetchCache.get(url);
  if (!pending) {
    pending = fetch(url)
      .then(async (res) => {
        if (!res.ok) throw new Error(`Fixture ${url} not found (${res.status})`);
        return new Int16Array(await res.arrayBuffer());
      })
      .catch((err: unknown) => {
        pcmFetchCache.delete(url);
        throw err;
      });
    pcmFetchCache.set(url, pending);
  }
  return await pending;
}

const sleep = (ms: number): Promise<void> => new Promise((r) => setTimeout(r, ms));

function makeFakeAudio(options?: {
  delayAcquireMs?: number;
  failCapture?: boolean;
  onTrackStopped?: () => void;
}) {
  let emit: ((pcm: Uint8Array) => void) | null = null;
  let calls = 0;
  let stoppedTracks = 0;
  const engine: VoiceAudioEngine = {
    async acquireMicrophone(): Promise<MediaStream> {
      calls++;
      if (options?.delayAcquireMs) {
        await sleep(options.delayAcquireMs);
      }
      const track = {
        stopped: false,
        stop(): void {
          if (!this.stopped) {
            this.stopped = true;
            stoppedTracks++;
            options?.onTrackStopped?.();
          }
        },
        addEventListener(): void {},
        removeEventListener(): void {},
        label: 'Loopback Synthetic Mic',
        muted: false,
        readyState: 'live',
      };
      return {
        getTracks: () => [track],
        getAudioTracks: () => [track],
      } as unknown as MediaStream;
    },
    stopMediaStream(stream: MediaStream): void {
      for (const t of stream.getTracks()) t.stop();
    },
    startCaptureWorklet(
      _stream: MediaStream,
      _format: AudioFormat,
      onPcmFrame: (pcm: Uint8Array) => void
    ): Promise<VoiceAudioCaptureSession> {
      if (options?.failCapture) {
        return Promise.reject(new Error('Simulated AudioWorklet capture setup failure.'));
      }
      emit = onPcmFrame;
      return Promise.resolve({
        stop(): void {
          emit = null;
          for (const t of _stream.getTracks()) t.stop();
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
    getStoppedTracks: () => stoppedTracks,
    async feed(samples24k: Int16Array, paceMs = 3): Promise<void> {
      for (const f of to24kFrames(samples24k)) {
        emit?.(f);
        await sleep(paceMs);
      }
    },
  };
}

export interface WholeClipResult {
  id: string;
  sensitivity: HotwordSensitivity;
  wakeStarts: number;
  triggerSamples16k: number[];
  totalSamples16k: number;
}

export interface ScenarioBoundaries {
  readonly label: string;
  readonly sensitivity: HotwordSensitivity;
  readonly boundaryMode: 'now' | 'validated_phrase_end';
  readonly pauseMs: number;
  readonly nPhraseStart24k: number;
  readonly nPhraseActiveEnd24k: number;
  readonly nPhraseEnd24k: number;
  readonly nReq1Start24k: number;
  readonly nReqEnd24k: number;
  readonly sourcePcmBase64: string;
  readonly cleanRequestBase64: string;
}

export interface IntegratedWasmResult {
  readonly boundaryMode: 'now' | 'validated_phrase_end';
  readonly acquireCalls: number;
  readonly manualUtteranceId: string | null;
  readonly scenarios: readonly ScenarioBoundaries[];
  readonly mockStats: InPageMockStats;
  readonly committedPcmByUtteranceId: Readonly<Record<string, string>>;
  readonly secondWakeStateAfter300ms: string;
  readonly thirdWakeStateAfter800ms: string;
  readonly midRequestStopState: string;
  readonly silenceNotice: string | null;
  readonly replayClearedOnDisarm: boolean;
  readonly replaySuppressedWakes: number;
  readonly assistantSpeechSuppressedWakes: number;
  readonly muteEvictionCompleted: boolean;
  readonly disconnectDisarmed: boolean;
  readonly sameTabNavKeptArmed: boolean;
  readonly speakerMuteKeptArmed: boolean;
  readonly nativeWebLocksConcurrentWinners: number;
  readonly nativeWebLocksPostReleaseWinner: boolean;
  readonly unavailableLocksBlockedMic: boolean;
  readonly tamperedAssetBlockedMic: boolean;
  readonly lateGrantStoppedImmediately: boolean;
  readonly captureFailureDisarmedCleanly: boolean;
  readonly traces: readonly VoiceHotwordTraceEvent[];
}

export interface ExpandedCorpusSummary {
  readonly sensitivity: HotwordSensitivity;
  readonly positives: { total: number; hits: number; misses: number; missedIds: string[] };
  readonly negatives: { total: number; falseStarts: number; rejected: number; hitIds: string[] };
  readonly nearMatches: {
    total: number;
    falseStarts: number;
    rejected: number;
    hitIds: string[];
  };
  readonly backgroundConversation: {
    minutes: number;
    falseStarts: number;
    falseStartsPerHour: number;
  };
  readonly chimeFalseStarts: number;
  readonly localReplayFalseStarts: number;
  readonly duplicateStarts: number;
}

export interface ClippingCandidateOptions {
  readonly id: string;
  readonly boundaryMode: 'now' | 'validated_phrase_end';
  readonly tailMarginMs?: number;
  readonly keywordsScore?: number;
  readonly numTrailingBlanks?: number;
  readonly queueDuringReset?: boolean;
}

export interface ClippingCandidateResult {
  readonly id: string;
  readonly boundaryMode: 'now' | 'validated_phrase_end';
  readonly tailMarginMs: number;
  readonly keywordsScore: number;
  readonly numTrailingBlanks: number;
  readonly queueDuringReset: boolean;
  readonly scenarios: readonly ScenarioBoundaries[];
  readonly mockStats: InPageMockStats;
  readonly committedPcmByUtteranceId: Readonly<Record<string, string>>;
  readonly droppedFrameEvents: number;
  readonly standaloneStretchedFinal: {
    readonly standard: {
      readonly detected: boolean;
      readonly wakeSample16k: number | null;
      readonly phraseEndSample16k: number | null;
      readonly activePhraseSamples16k: number;
      readonly standaloneOverlapSamples16k: number;
      readonly standaloneOverlapMs: number;
    };
    readonly sensitive: {
      readonly detected: boolean;
      readonly wakeSample16k: number | null;
      readonly phraseEndSample16k: number | null;
      readonly activePhraseSamples16k: number;
      readonly standaloneOverlapSamples16k: number;
      readonly standaloneOverlapMs: number;
    };
  };
}

export interface FalseWakeSweepOptions {
  readonly id: string;
  readonly sensitivity: HotwordSensitivity;
  readonly keywordsScore?: number;
  readonly keywordsThreshold?: number;
  readonly numTrailingBlanks?: number;
  readonly keywords?: string;
}

export interface FalseWakeSweepResult extends ExpandedCorpusSummary {
  readonly id: string;
  readonly keywordsScore: number;
  readonly keywordsThreshold: number;
  readonly numTrailingBlanks: number;
  readonly keywords: string;
}

interface LabApi {
  isHotwordEngineLoaded(): boolean;
  isMockLocalOnlyVerified(): boolean;
  configureSherpaWorker(): Promise<void>;
  enableSyntheticMicForVisibleControls(): void;
  feedVisibleSyntheticWakeAndRequest(): Promise<void>;
  feedVisibleSyntheticManualSpeech(): Promise<void>;
  triggerVisibleDisarmUnavailable(): void;
  setHotwordPreferences(phrases: string[], available?: boolean): void;
  setSensitivity(sensitivity: HotwordSensitivity): void;
  runWasmFixture(
    fixtureUrl: string,
    fixtureId: string,
    sensitivity: HotwordSensitivity
  ): Promise<WholeClipResult>;
  runExpandedCorpusForSetting(sensitivity: HotwordSensitivity): Promise<ExpandedCorpusSummary>;
  runFalseWakeSweepCandidate(options: FalseWakeSweepOptions): Promise<FalseWakeSweepResult>;
  runClippingCandidateComparison(
    options: ClippingCandidateOptions
  ): Promise<ClippingCandidateResult>;
  runIntegratedWasmE2E(
    boundaryMode?: 'now' | 'validated_phrase_end'
  ): Promise<IntegratedWasmResult>;
  getState(): ReturnType<typeof controller.getState>;
  getMockStats(): InPageMockStats;
  getDeviceReadiness(): HotwordDeviceReadinessReport;
  arm(): Promise<void>;
  disarm(): void;
  simulateStateForScreenshot(
    state:
      | 'disarmed'
      | 'preparing'
      | 'waiting'
      | 'listening'
      | 'receipt'
      | 'stopped'
      | 'unavailable'
  ): void;
}

const labApi: LabApi = {
  isHotwordEngineLoaded: () => getLoadedVoiceHotwordEngineModule() !== null,
  isMockLocalOnlyVerified: () => inPageMock.isTransportBound,

  async configureSherpaWorker(): Promise<void> {
    const mod = await loadVoiceHotwordEngine();
    controller.setHotwordDetectorFactory(
      () => new mod.SherpaWorkerHotwordDetector({ workerUrl: '/hotword-worker.js' })
    );
  },

  enableSyntheticMicForVisibleControls(): void {
    syntheticMicEnabled = true;
  },

  async feedVisibleSyntheticWakeAndRequest(): Promise<void> {
    const [p1_16k, inbox16k] = await Promise.all([
      fetchPcm16('/hotword-fixtures/p1.pcm'),
      fetchPcm16('/hotword-synthetic/inbox_normal.pcm'),
    ]);
    const p1_24k = upsample16kTo24k(p1_16k);
    const inbox_24k = trimSilence24k(upsample16kTo24k(inbox16k));
    const stimulus = concatInt16(
      new Int16Array(2400),
      makeChirp24k(900, 1300, 40, 0.4),
      new Int16Array(4800),
      p1_24k,
      new Int16Array(7200),
      inbox_24k,
      new Int16Array(Math.round(1.5 * 24000))
    );
    for (const f of to24kFrames(stimulus)) {
      syntheticEmit?.(f);
      await sleep(3);
    }
    await sleep(220);
  },

  async feedVisibleSyntheticManualSpeech(): Promise<void> {
    const inbox16k = await fetchPcm16('/hotword-synthetic/inbox_normal.pcm');
    const inbox_24k = trimSilence24k(upsample16kTo24k(inbox16k));
    for (const f of to24kFrames(inbox_24k)) {
      syntheticEmit?.(f);
      await sleep(2);
    }
    await sleep(80);
  },

  triggerVisibleDisarmUnavailable(): void {
    controller.disarmHotword('unavailable');
  },

  setHotwordPreferences(phrases: string[], available = true): void {
    setVoiceCapabilities({ hotwordAvailable: available, toggleTalkAvailable: true });
    setVoicePreferences({ mode: 'hotword', hotwordPhrases: phrases });
  },

  setSensitivity(sensitivity: HotwordSensitivity): void {
    controller.setHotwordSensitivity(sensitivity);
  },

  async runWasmFixture(
    fixtureUrl: string,
    fixtureId: string,
    sensitivity: HotwordSensitivity
  ): Promise<WholeClipResult> {
    const mod = await loadVoiceHotwordEngine();
    const detector = new mod.SherpaWorkerHotwordDetector({ workerUrl: '/hotword-worker.js' });
    try {
      await detector.init({ phrase: 'Hey Scion', sensitivity });
      const pcm16 = await fetchPcm16(fixtureUrl);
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

  async runExpandedCorpusForSetting(
    sensitivity: HotwordSensitivity
  ): Promise<ExpandedCorpusSummary> {
    return await labApi.runFalseWakeSweepCandidate({
      id: `baseline-${sensitivity}`,
      sensitivity,
    });
  },

  async runFalseWakeSweepCandidate(options: FalseWakeSweepOptions): Promise<FalseWakeSweepResult> {
    const mod = await loadVoiceHotwordEngine();
    const sensitivity = options.sensitivity;
    const keywordsScore = options.keywordsScore ?? 2;
    const keywordsThreshold =
      options.keywordsThreshold ??
      (sensitivity === 'strict' ? 0.25 : sensitivity === 'sensitive' ? 0.07 : 0.15);
    const numTrailingBlanks = options.numTrailingBlanks ?? 1;
    const keywords = options.keywords ?? '▁HE Y ▁S I EN @scion';

    const params = new URLSearchParams({
      score: String(keywordsScore),
      threshold: String(keywordsThreshold),
      trailingBlanks: String(numTrailingBlanks),
      keywords,
    });
    const detector = new mod.SherpaWorkerHotwordDetector({
      workerUrl: `/hotword-worker.js?${params.toString()}`,
    });
    const POSITIVES = ['p1', 'p2', 'p3', 'p11', 'test', 'joined'];
    const NEGATIVES = ['p4', 'p5', 'p6', 'p7', 'p9', 'science'];
    const NEAR_MATCHES = [
      'nm01_hey_science',
      'nm02_hey_simon',
      'nm03_hey_zion',
      'nm04_hey_lion',
      'nm05_hey_ryan',
      'nm06_hey_cyan',
      'nm07_say_scion',
      'nm08_hey_silent',
      'nm09_hey_sign_on',
      'nm10_hey_siren',
      'nm11_hey_bison',
      'nm12_hey_ion',
      'nm13_hey_icon',
      'nm14_hey_tyson',
      'nm15_hey_mayan',
      'nm16_may_scion',
      'nm17_pay_scion',
      'nm18_day_sign',
      'nm19_hey_design',
      'nm20_hey_assign',
      'nm21_hey_client',
      'nm22_hey_giant',
      'nm23_hey_brian',
      'nm24_hey_dion',
    ];
    const BG_CHUNKS = Array.from(
      { length: 10 },
      (_, i) => `bg_conv_${String(i + 1).padStart(2, '0')}`
    );

    let duplicateStarts = 0;

    async function evalPcm16(pcm16: Int16Array, chunkSize = 320): Promise<number> {
      await detector.reset({ phrase: 'Hey Scion', sensitivity });
      const padded = new Float32Array(4000 + pcm16.length + 8000);
      for (let i = 0; i < pcm16.length; i++) padded[4000 + i] = pcm16[i] / 32768;
      let starts = 0;
      for (let off = 0; off < padded.length; off += chunkSize) {
        const frame = padded.subarray(off, Math.min(off + chunkSize, padded.length));
        const hit = await detector.process(frame);
        if (hit) {
          starts++;
          await detector.reset({ phrase: 'Hey Scion', sensitivity });
        }
      }
      return starts;
    }

    try {
      await detector.init({ phrase: 'Hey Scion', sensitivity });

      const missedIds: string[] = [];
      let posHits = 0;
      for (const id of POSITIVES) {
        const starts = await evalPcm16(await fetchPcm16(`/hotword-fixtures/${id}.pcm`));
        if (starts >= 1) posHits++;
        else missedIds.push(id);
        if (starts > 1) duplicateStarts += starts - 1;
      }

      const negHitIds: string[] = [];
      for (const id of NEGATIVES) {
        const starts = await evalPcm16(await fetchPcm16(`/hotword-fixtures/${id}.pcm`));
        if (starts >= 1) negHitIds.push(id);
        if (starts > 1) duplicateStarts += starts - 1;
      }

      const nearHitIds: string[] = [];
      for (const id of NEAR_MATCHES) {
        const starts = await evalPcm16(await fetchPcm16(`/hotword-synthetic/${id}.pcm`));
        if (starts >= 1) nearHitIds.push(id);
        if (starts > 1) duplicateStarts += starts - 1;
      }

      let bgFalseStarts = 0;
      for (const id of BG_CHUNKS) {
        bgFalseStarts += await evalPcm16(await fetchPcm16(`/hotword-synthetic/${id}.pcm`), 1600);
      }

      const chimeFalseStarts = await evalPcm16(makeChime16k());
      const localReplayFalseStarts = await evalPcm16(
        await fetchPcm16('/hotword-synthetic/inbox_normal.pcm')
      );

      return {
        id: options.id,
        sensitivity,
        keywordsScore,
        keywordsThreshold,
        numTrailingBlanks,
        keywords,
        positives: {
          total: POSITIVES.length,
          hits: posHits,
          misses: missedIds.length,
          missedIds,
        },
        negatives: {
          total: NEGATIVES.length,
          falseStarts: negHitIds.length,
          rejected: NEGATIVES.length - negHitIds.length,
          hitIds: negHitIds,
        },
        nearMatches: {
          total: NEAR_MATCHES.length,
          falseStarts: nearHitIds.length,
          rejected: NEAR_MATCHES.length - nearHitIds.length,
          hitIds: nearHitIds,
        },
        backgroundConversation: {
          minutes: BG_CHUNKS.length,
          falseStarts: bgFalseStarts,
          falseStartsPerHour: Number(((bgFalseStarts * 60) / BG_CHUNKS.length).toFixed(2)),
        },
        chimeFalseStarts,
        localReplayFalseStarts,
        duplicateStarts,
      };
    } finally {
      detector.dispose();
    }
  },

  async runClippingCandidateComparison(
    options: ClippingCandidateOptions
  ): Promise<ClippingCandidateResult> {
    const boundaryMode = options.boundaryMode;
    const tailMarginMs = options.tailMarginMs ?? 120;
    const keywordsScore = options.keywordsScore ?? 2;
    const numTrailingBlanks = options.numTrailingBlanks ?? 1;
    const queueDuringReset = options.queueDuringReset ?? false;

    const workerParams = new URLSearchParams({
      boundary: boundaryMode,
      tailMarginMs: String(tailMarginMs),
      score: String(keywordsScore),
      trailingBlanks: String(numTrailingBlanks),
    });
    const workerUrl = `/hotword-worker.js?${workerParams.toString()}`;

    const mod = await loadVoiceHotwordEngine();
    const [
      p1_16k,
      p4_16k,
      wakeFast16k,
      wakeSlow16k,
      wakeStretched16k,
      inboxNormal16k,
      inboxFast16k,
      inboxLong16k,
    ] = await Promise.all([
      fetchPcm16('/hotword-fixtures/p1.pcm'),
      fetchPcm16('/hotword-fixtures/p4.pcm'),
      fetchPcm16('/hotword-synthetic/wake_p1_fast.pcm'),
      fetchPcm16('/hotword-synthetic/wake_p1_slow.pcm'),
      fetchPcm16('/hotword-synthetic/wake_p1_stretched_final.pcm'),
      fetchPcm16('/hotword-synthetic/inbox_normal.pcm'),
      fetchPcm16('/hotword-synthetic/inbox_fast.pcm'),
      fetchPcm16('/hotword-synthetic/inbox_long.pcm'),
    ]);

    // 1. Standalone KWS timestamp audit on wake_p1_stretched_final.pcm (16 kHz) at BOTH sensitivities
    const runStandaloneStretched = async (sensitivity: 'standard' | 'sensitive') => {
      const standaloneDet = new mod.SherpaWorkerHotwordDetector({ workerUrl });
      try {
        await standaloneDet.init({ phrase: 'Hey Scion', sensitivity });
        const leadPad = 4000;
        const padded = new Float32Array(leadPad + wakeStretched16k.length + 12000);
        for (let i = 0; i < wakeStretched16k.length; i++) {
          padded[leadPad + i] = wakeStretched16k[i] / 32768;
        }
        for (let off = 0; off < padded.length; off += 320) {
          const hit = await standaloneDet.process(
            padded.subarray(off, Math.min(off + 320, padded.length))
          );
          if (hit) {
            const activeEnd16k = leadPad + wakeStretched16k.length;
            const boundary16k =
              boundaryMode === 'validated_phrase_end' && hit.phraseEndSample !== undefined
                ? hit.phraseEndSample
                : (hit.sampleIndex ?? off + 320);
            const overlapSamples = Math.max(0, activeEnd16k - boundary16k);
            return {
              detected: true,
              wakeSample16k: hit.sampleIndex ?? off + 320,
              phraseEndSample16k: hit.phraseEndSample ?? null,
              activePhraseSamples16k: wakeStretched16k.length,
              standaloneOverlapSamples16k: overlapSamples,
              standaloneOverlapMs: Number(((overlapSamples / 16000) * 1000).toFixed(1)),
            };
          }
        }
        return {
          detected: false,
          wakeSample16k: null,
          phraseEndSample16k: null,
          activePhraseSamples16k: wakeStretched16k.length,
          standaloneOverlapSamples16k: 0,
          standaloneOverlapMs: 0,
        };
      } finally {
        standaloneDet.dispose();
      }
    };
    const standaloneStretchedFinal = {
      standard: await runStandaloneStretched('standard'),
      sensitive: await runStandaloneStretched('sensitive'),
    };

    // 2. Integrated VoiceController -> VoiceWsClient -> InPageMockReceiver 10-scenario run
    const committedPcmByUtteranceId: Record<string, string> = {};
    const runMock = new InPageMockReceiver({
      onSyntheticCommit: (utteranceId, decodedPcm) => {
        committedPcmByUtteranceId[utteranceId] = int16ToBase64(decodedPcm);
      },
    });
    const p1_24k = upsample16kTo24k(p1_16k);
    const p1Trim_24k = trimSilence24k(p1_24k);
    const wakeFast_24k = upsample16kTo24k(wakeFast16k);
    const wakeSlow_24k = upsample16kTo24k(wakeSlow16k);
    const wakeStretched_24k = upsample16kTo24k(wakeStretched16k);
    const p4_24k = upsample16kTo24k(p4_16k);
    const inboxNormal_24k = trimSilence24k(upsample16kTo24k(inboxNormal16k));
    const inboxFast_24k = trimSilence24k(upsample16kTo24k(inboxFast16k));
    const inboxLong_24k = trimSilence24k(upsample16kTo24k(inboxLong16k));

    const mPreEarly = makeChirp24k(900, 1300, 40, 0.5);
    const mPreLate = makeChirp24k(1400, 1800, 40, 0.5);
    const mPhrase = makeChirp24k(6400, 6800, 30, 0.25);
    const mReq1 = makeChirp24k(3200, 3600, 20, 0.5);
    const mReqEnd = makeChirp24k(4800, 5200, 30, 0.5);

    const p1WithPilot = mixAt(p1_24k, mPhrase, Math.floor(p1Trim_24k.length / 2));
    const p1TrimWithPilot = mixAt(p1Trim_24k, mPhrase, Math.floor(p1Trim_24k.length / 2));
    const wakeFastWithPilot = mixAt(wakeFast_24k, mPhrase, Math.floor(wakeFast_24k.length / 2));
    const wakeSlowWithPilot = mixAt(wakeSlow_24k, mPhrase, Math.floor(wakeSlow_24k.length / 2));
    const wakeStretchedWithPilot = mixAt(
      wakeStretched_24k,
      mPhrase,
      Math.floor(wakeStretched_24k.length / 2)
    );

    const buildStimulus = (
      label: string,
      wakeClip: Int16Array,
      wakeActiveLen: number,
      reqClip: Int16Array,
      pauseMs: number,
      extraSpeechMs: number,
      sensitivity: HotwordSensitivity
    ): { pcm: Int16Array; meta: ScenarioBoundaries } => {
      const preRegion = concatInt16(
        new Int16Array(2400),
        mPreEarly,
        new Int16Array(4800),
        mPreLate,
        new Int16Array(1200)
      );
      const pauseBuf = new Int16Array(Math.round((pauseMs * 24000) / 1000));
      const extraSpeech =
        extraSpeechMs > 0 ? makeSpeechTone24k(extraSpeechMs, 340) : new Int16Array(0);
      const reqCore = concatInt16(mReq1, reqClip, extraSpeech, mReqEnd);
      const tailSilence = new Int16Array(Math.round(1.5 * 24000));

      const nPhraseStart24k = preRegion.length;
      const nPhraseActiveEnd24k = nPhraseStart24k + wakeActiveLen;
      const nPhraseEnd24k = nPhraseStart24k + wakeClip.length;
      const nReq1Start24k = nPhraseEnd24k + pauseBuf.length;
      const nReqEnd24k = nReq1Start24k + reqCore.length;
      const pcm = concatInt16(preRegion, wakeClip, pauseBuf, reqCore, tailSilence);
      const cleanReq = concatInt16(reqClip, extraSpeech);
      return {
        pcm,
        meta: {
          label,
          sensitivity,
          boundaryMode,
          pauseMs,
          nPhraseStart24k,
          nPhraseActiveEnd24k,
          nPhraseEnd24k,
          nReq1Start24k,
          nReqEnd24k,
          sourcePcmBase64: int16ToBase64(pcm),
          cleanRequestBase64: int16ToBase64(cleanReq),
        },
      };
    };

    const traces: VoiceHotwordTraceEvent[] = [];
    const prevCaps = getVoiceCapabilities();
    setVoiceCapabilities({ hotwordAvailable: true, toggleTalkAvailable: true });
    setVoicePreferences({ mode: 'hotword', hotwordPhrases: [] });
    const hwAudio = makeFakeAudio();
    const ctrl = new VoiceController({
      audioEngine: hwAudio.engine,
      hotwordDetectorFactory: () =>
        new mod.SherpaWorkerHotwordDetector({
          workerUrl,
          queueDuringReset,
        }),
      onHotwordTrace: (ev) => traces.push(ev),
      wsOptions: { url: 'ws://inpage.local/mock', wsFactory: () => runMock.createSocket() },
    });

    const scenarios: ScenarioBoundaries[] = [];
    try {
      await ctrl.connect();
      await ctrl.armHotword();

      const standardRuns: Array<[string, Int16Array, number, Int16Array, number, number]> = [
        ['d09a-p1-p4-0ms-over3s', p1WithPilot, p1Trim_24k.length, p4_24k, 0, 2200],
        ['d09a-p1-p4-300ms', p1WithPilot, p1Trim_24k.length, p4_24k, 300, 0],
        ['d09a-p1-p4-800ms', p1WithPilot, p1Trim_24k.length, p4_24k, 800, 0],
        ['inbox-fast-wake-0ms', wakeFastWithPilot, wakeFast_24k.length, inboxFast_24k, 0, 0],
        ['inbox-slow-wake-0ms', wakeSlowWithPilot, wakeSlow_24k.length, inboxNormal_24k, 0, 0],
        [
          'inbox-stretched-final-0ms',
          wakeStretchedWithPilot,
          wakeStretched_24k.length,
          inboxNormal_24k,
          0,
          0,
        ],
      ];
      for (const [label, wake, activeLen, req, pauseMs, extraMs] of standardRuns) {
        const s = buildStimulus(label, wake, activeLen, req, pauseMs, extraMs, 'standard');
        scenarios.push(s.meta);
        await hwAudio.feed(s.pcm, 3);
        await sleep(220);
      }

      ctrl.setHotwordSensitivity('sensitive');
      await sleep(700);
      const sensRuns: Array<[string, Int16Array, number, Int16Array, number]> = [
        ['inbox-long-over3s-sensitive-0ms', p1TrimWithPilot, p1Trim_24k.length, inboxLong_24k, 0],
        ['inbox-fast-wake-sensitive-0ms', wakeFastWithPilot, wakeFast_24k.length, inboxFast_24k, 0],
        [
          'inbox-stretched-final-sensitive-0ms',
          wakeStretchedWithPilot,
          wakeStretched_24k.length,
          inboxNormal_24k,
          0,
        ],
        ['inbox-normal-sensitive-300ms', p1TrimWithPilot, p1Trim_24k.length, inboxNormal_24k, 300],
        [
          'inbox-normal-sensitive-800ms',
          wakeSlowWithPilot,
          wakeSlow_24k.length,
          inboxNormal_24k,
          800,
        ],
      ];
      for (const [label, wake, activeLen, req, pauseMs] of sensRuns) {
        const s = buildStimulus(label, wake, activeLen, req, pauseMs, 0, 'sensitive');
        scenarios.push(s.meta);
        await hwAudio.feed(s.pcm, 3);
        await sleep(220);
      }

      return {
        id: options.id,
        boundaryMode,
        tailMarginMs,
        keywordsScore,
        numTrailingBlanks,
        queueDuringReset,
        scenarios,
        mockStats: runMock.getStats(),
        committedPcmByUtteranceId,
        droppedFrameEvents: traces.filter((t) => t.kind === 'frames_dropped').length,
        standaloneStretchedFinal,
      };
    } finally {
      ctrl.disarmHotword('teardown');
      ctrl.destroyForTests();
      setVoiceCapabilities(prevCaps);
    }
  },

  async runIntegratedWasmE2E(
    boundaryMode: 'now' | 'validated_phrase_end' = 'validated_phrase_end'
  ): Promise<IntegratedWasmResult> {
    const committedPcmByUtteranceId: Record<string, string> = {};
    const runMock = new InPageMockReceiver({
      onSyntheticCommit: (utteranceId, decodedPcm) => {
        committedPcmByUtteranceId[utteranceId] = int16ToBase64(decodedPcm);
      },
    });
    const mod = await loadVoiceHotwordEngine();
    const [
      p1_16k,
      p4_16k,
      wakeFast16k,
      wakeSlow16k,
      wakeStretched16k,
      inboxNormal16k,
      inboxSlow16k,
      inboxFast16k,
      inboxLong16k,
      assistant16k,
    ] = await Promise.all([
      fetchPcm16('/hotword-fixtures/p1.pcm'),
      fetchPcm16('/hotword-fixtures/p4.pcm'),
      fetchPcm16('/hotword-synthetic/wake_p1_fast.pcm'),
      fetchPcm16('/hotword-synthetic/wake_p1_slow.pcm'),
      fetchPcm16('/hotword-synthetic/wake_p1_stretched_final.pcm'),
      fetchPcm16('/hotword-synthetic/inbox_normal.pcm'),
      fetchPcm16('/hotword-synthetic/inbox_slow.pcm'),
      fetchPcm16('/hotword-synthetic/inbox_fast.pcm'),
      fetchPcm16('/hotword-synthetic/inbox_long.pcm'),
      fetchPcm16('/hotword-synthetic/assistant_with_phrase.pcm'),
    ]);

    const p1_24k = upsample16kTo24k(p1_16k);
    const p1Trim_24k = trimSilence24k(p1_24k);
    const wakeFast_24k = upsample16kTo24k(wakeFast16k);
    const wakeSlow_24k = upsample16kTo24k(wakeSlow16k);
    const wakeStretched_24k = upsample16kTo24k(wakeStretched16k);
    const p4_24k = upsample16kTo24k(p4_16k);
    const inboxNormal_24k = trimSilence24k(upsample16kTo24k(inboxNormal16k));
    const inboxSlow_24k = trimSilence24k(upsample16kTo24k(inboxSlow16k));
    const inboxFast_24k = trimSilence24k(upsample16kTo24k(inboxFast16k));
    const inboxLong_24k = trimSilence24k(upsample16kTo24k(inboxLong16k));
    const assistant_24k = upsample16kTo24k(assistant16k);

    const mPreEarly = makeChirp24k(900, 1300, 40, 0.5);
    const mPreLate = makeChirp24k(1400, 1800, 40, 0.5);
    const mPhrase = makeChirp24k(6400, 6800, 30, 0.25);
    const mReq1 = makeChirp24k(3200, 3600, 20, 0.5);
    const mReqEnd = makeChirp24k(4800, 5200, 30, 0.5);
    const mPreMute = makeChirp24k(2000, 2400, 40, 0.5);
    const mDisconn = makeChirp24k(4000, 4400, 40, 0.5);

    const p1WithPilot = mixAt(p1_24k, mPhrase, Math.floor(p1Trim_24k.length / 2));
    const p1TrimWithPilot = mixAt(p1Trim_24k, mPhrase, Math.floor(p1Trim_24k.length / 2));
    const wakeFastWithPilot = mixAt(wakeFast_24k, mPhrase, Math.floor(wakeFast_24k.length / 2));
    const wakeSlowWithPilot = mixAt(wakeSlow_24k, mPhrase, Math.floor(wakeSlow_24k.length / 2));
    const wakeStretchedWithPilot = mixAt(
      wakeStretched_24k,
      mPhrase,
      Math.floor(wakeStretched_24k.length / 2)
    );

    const buildStimulus = (
      label: string,
      wakeClip: Int16Array,
      wakeActiveLen: number,
      reqClip: Int16Array,
      pauseMs: number,
      extraSpeechMs: number,
      sensitivity: HotwordSensitivity
    ): { pcm: Int16Array; meta: ScenarioBoundaries } => {
      const preRegion = concatInt16(
        new Int16Array(2400),
        mPreEarly,
        new Int16Array(4800),
        mPreLate,
        new Int16Array(1200)
      );
      const pauseBuf = new Int16Array(Math.round((pauseMs * 24000) / 1000));
      const extraSpeech =
        extraSpeechMs > 0 ? makeSpeechTone24k(extraSpeechMs, 340) : new Int16Array(0);
      const reqCore = concatInt16(mReq1, reqClip, extraSpeech, mReqEnd);
      const tailSilence = new Int16Array(Math.round(1.5 * 24000));

      const nPhraseStart24k = preRegion.length;
      const nPhraseActiveEnd24k = nPhraseStart24k + wakeActiveLen;
      const nPhraseEnd24k = nPhraseStart24k + wakeClip.length;
      const nReq1Start24k = nPhraseEnd24k + pauseBuf.length;
      const nReqEnd24k = nReq1Start24k + reqCore.length;
      const pcm = concatInt16(preRegion, wakeClip, pauseBuf, reqCore, tailSilence);
      const cleanReq = concatInt16(reqClip, extraSpeech);
      return {
        pcm,
        meta: {
          label,
          sensitivity,
          boundaryMode,
          pauseMs,
          nPhraseStart24k,
          nPhraseActiveEnd24k,
          nPhraseEnd24k,
          nReq1Start24k,
          nReqEnd24k,
          sourcePcmBase64: int16ToBase64(pcm),
          cleanRequestBase64: int16ToBase64(cleanReq),
        },
      };
    };

    const fenceA = new mod.HotwordTabFence(1500, { lockName: 'lab-s2-native-locks' });
    const fenceB = new mod.HotwordTabFence(1500, { lockName: 'lab-s2-native-locks' });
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

    setVoiceCapabilities({ hotwordAvailable: true, toggleTalkAvailable: true });
    setVoicePreferences({ mode: 'hotword', hotwordPhrases: [] });

    const noLockAudio = makeFakeAudio();
    const noLockCtrl = new VoiceController({
      audioEngine: noLockAudio.engine,
      hotwordLocks: null,
      hotwordDetectorFactory: () =>
        new mod.SherpaWorkerHotwordDetector({
          workerUrl: `/hotword-worker.js?boundary=${boundaryMode}`,
        }),
      wsOptions: { url: 'ws://inpage.local/mock', wsFactory: () => runMock.createSocket() },
    });
    await noLockCtrl.armHotword();
    const unavailableLocksBlockedMic =
      noLockAudio.getCalls() === 0 && noLockCtrl.getState().hotwordState === 'unavailable';
    noLockCtrl.destroyForTests();

    const tamperAudio = makeFakeAudio();
    const tamperCtrl = new VoiceController({
      audioEngine: tamperAudio.engine,
      hotwordDetectorFactory: () =>
        new mod.SherpaWorkerHotwordDetector({
          workerUrl: '/hotword-worker.js?tamper=encoder.onnx',
        }),
      wsOptions: { url: 'ws://inpage.local/mock', wsFactory: () => runMock.createSocket() },
    });
    await tamperCtrl.armHotword();
    const tamperedAssetBlockedMic =
      tamperAudio.getCalls() === 0 && tamperCtrl.getState().hotwordState === 'unavailable';
    tamperCtrl.destroyForTests();

    const lateAudio = makeFakeAudio({ delayAcquireMs: 80 });
    const lateCtrl = new VoiceController({
      audioEngine: lateAudio.engine,
      hotwordDetectorFactory: () =>
        new mod.SherpaWorkerHotwordDetector({
          workerUrl: `/hotword-worker.js?boundary=${boundaryMode}`,
        }),
      wsOptions: { url: 'ws://inpage.local/mock', wsFactory: () => runMock.createSocket() },
    });
    const lateArm = lateCtrl.armHotword();
    await sleep(30);
    lateCtrl.disarmHotword('stop');
    await lateArm;
    await sleep(40);
    const lateGrantStoppedImmediately =
      !lateCtrl.getState().hotwordArmed && lateAudio.getStoppedTracks() >= lateAudio.getCalls();
    lateCtrl.destroyForTests();

    const failCapAudio = makeFakeAudio({ failCapture: true });
    const failCapCtrl = new VoiceController({
      audioEngine: failCapAudio.engine,
      hotwordDetectorFactory: () =>
        new mod.SherpaWorkerHotwordDetector({
          workerUrl: `/hotword-worker.js?boundary=${boundaryMode}`,
        }),
      wsOptions: { url: 'ws://inpage.local/mock', wsFactory: () => runMock.createSocket() },
    });
    await failCapCtrl.armHotword();
    const captureFailureDisarmedCleanly =
      failCapCtrl.getState().hotwordState === 'unavailable' &&
      !failCapCtrl.getState().hotwordArmed &&
      failCapAudio.getStoppedTracks() >= 1;
    failCapCtrl.destroyForTests();

    runMock.reset();
    const manualAudio = makeFakeAudio();
    const manualCtrl = new VoiceController({
      audioEngine: manualAudio.engine,
      wsOptions: { url: 'ws://inpage.local/mock', wsFactory: () => runMock.createSocket() },
    });
    const manualReq = concatInt16(mReq1, p4_24k, mReqEnd);
    let manualUtteranceId: string | null;
    try {
      await manualCtrl.connect();
      await manualCtrl.beginPushToTalk();
      await manualAudio.feed(manualReq, 3);
      await sleep(100);
      manualCtrl.endPushToTalk('release', 'commit');
      await sleep(80);
      manualUtteranceId = runMock.utterances[0]?.utteranceId ?? null;
    } finally {
      manualCtrl.destroyForTests();
    }

    const traces: VoiceHotwordTraceEvent[] = [];
    setVoicePreferences({ mode: 'hotword', hotwordPhrases: [] });
    const hwAudio = makeFakeAudio();
    const integratedCtrl = new VoiceController({
      audioEngine: hwAudio.engine,
      hotwordDetectorFactory: () =>
        new mod.SherpaWorkerHotwordDetector({
          workerUrl: `/hotword-worker.js?boundary=${boundaryMode}`,
        }),
      onHotwordTrace: (ev) => traces.push(ev),
      wsOptions: { url: 'ws://inpage.local/mock', wsFactory: () => runMock.createSocket() },
    });

    const scenarios: ScenarioBoundaries[] = [];

    try {
      await integratedCtrl.connect();
      await integratedCtrl.armHotword();

      const s0 = buildStimulus(
        'd09a-p1-p4-0ms-over3s',
        p1WithPilot,
        p1Trim_24k.length,
        p4_24k,
        0,
        2200,
        'standard'
      );
      scenarios.push(s0.meta);
      await hwAudio.feed(s0.pcm, 3);
      await sleep(220);

      const s300 = buildStimulus(
        'd09a-p1-p4-300ms',
        p1WithPilot,
        p1Trim_24k.length,
        p4_24k,
        300,
        0,
        'standard'
      );
      scenarios.push(s300.meta);
      await hwAudio.feed(s300.pcm, 3);
      await sleep(220);
      const secondWakeStateAfter300ms = integratedCtrl.getState().hotwordState;

      const s800 = buildStimulus(
        'd09a-p1-p4-800ms',
        p1WithPilot,
        p1Trim_24k.length,
        p4_24k,
        800,
        0,
        'standard'
      );
      scenarios.push(s800.meta);
      await hwAudio.feed(s800.pcm, 3);
      await sleep(220);
      const thirdWakeStateAfter800ms = integratedCtrl.getState().hotwordState;

      const sInboxFast = buildStimulus(
        'inbox-fast-wake-0ms',
        wakeFastWithPilot,
        wakeFast_24k.length,
        inboxFast_24k,
        0,
        0,
        'standard'
      );
      scenarios.push(sInboxFast.meta);
      await hwAudio.feed(sInboxFast.pcm, 3);
      await sleep(220);

      const sInboxSlow = buildStimulus(
        'inbox-slow-wake-0ms',
        wakeSlowWithPilot,
        wakeSlow_24k.length,
        inboxSlow_24k,
        0,
        0,
        'standard'
      );
      scenarios.push(sInboxSlow.meta);
      await hwAudio.feed(sInboxSlow.pcm, 3);
      await sleep(220);

      const sInboxStretched = buildStimulus(
        'inbox-stretched-final-0ms',
        wakeStretchedWithPilot,
        wakeStretched_24k.length,
        inboxNormal_24k,
        0,
        0,
        'standard'
      );
      scenarios.push(sInboxStretched.meta);
      await hwAudio.feed(sInboxStretched.pcm, 3);
      await sleep(220);

      integratedCtrl.setHotwordSensitivity('sensitive');
      await sleep(700);
      const sInboxLongSens = buildStimulus(
        'inbox-long-over3s-sensitive-0ms',
        p1TrimWithPilot,
        p1Trim_24k.length,
        inboxLong_24k,
        0,
        0,
        'sensitive'
      );
      scenarios.push(sInboxLongSens.meta);
      await hwAudio.feed(sInboxLongSens.pcm, 3);
      await sleep(220);

      const sInbox300Sens = buildStimulus(
        'inbox-normal-sensitive-300ms',
        p1TrimWithPilot,
        p1Trim_24k.length,
        inboxNormal_24k,
        300,
        0,
        'sensitive'
      );
      scenarios.push(sInbox300Sens.meta);
      await hwAudio.feed(sInbox300Sens.pcm, 3);
      await sleep(220);

      const sInbox800Sens = buildStimulus(
        'inbox-normal-sensitive-800ms',
        wakeSlowWithPilot,
        wakeSlow_24k.length,
        inboxNormal_24k,
        800,
        0,
        'sensitive'
      );
      scenarios.push(sInbox800Sens.meta);
      await hwAudio.feed(sInbox800Sens.pcm, 3);
      await sleep(220);
      integratedCtrl.setHotwordSensitivity('standard');
      await sleep(700);

      window.history.pushState({}, '', '/voice-hotword-lab.html?view=inbox');
      window.dispatchEvent(new PopStateEvent('popstate'));
      const sameTabNavKeptArmed = integratedCtrl.getState().hotwordArmed;
      integratedCtrl.stopPlayback('user_stop');
      const speakerMuteKeptArmed = integratedCtrl.getState().hotwordArmed;

      const wakesBeforeAsst = traces.filter((t) => t.kind === 'wake').length;
      (integratedCtrl as unknown as { playbackActive: boolean }).playbackActive = true;
      await hwAudio.feed(concatInt16(new Int16Array(2400), assistant_24k), 2);
      const assistantSpeechSuppressedWakes =
        traces.filter((t) => t.kind === 'wake').length - wakesBeforeAsst;
      (integratedCtrl as unknown as { playbackActive: boolean }).playbackActive = false;
      await hwAudio.feed(new Int16Array(480), 2);
      await sleep(450);

      const wakesBeforeReplay = traces.filter((t) => t.kind === 'wake').length;
      integratedCtrl.setHotwordLocalReplayActive(true);
      await hwAudio.feed(concatInt16(new Int16Array(2400), p1WithPilot, inboxNormal_24k), 2);
      integratedCtrl.setHotwordLocalReplayActive(false);
      await hwAudio.feed(new Int16Array(480), 2);
      const replaySuppressedWakes =
        traces.filter((t) => t.kind === 'wake').length - wakesBeforeReplay;
      await sleep(450);
      await hwAudio.feed(new Int16Array(480), 2);
      await sleep(100);

      await hwAudio.feed(
        concatInt16(
          new Int16Array(2400),
          mPreEarly,
          new Int16Array(4800),
          p1WithPilot,
          new Int16Array(Math.round(3.8 * 24000))
        ),
        3
      );
      await sleep(200);
      const silenceNotice = integratedCtrl.getState().hotwordNotice;

      await hwAudio.feed(
        concatInt16(
          new Int16Array(2400),
          p1WithPilot,
          new Int16Array(7200),
          p4_24k.subarray(0, 12000)
        ),
        3
      );
      await sleep(80);
      integratedCtrl.disarmHotword('stop');
      runMock.clearLatestReplay(false);
      const midRequestStopState = integratedCtrl.getState().hotwordState;
      const replayClearedOnDisarm = !runMock.hasLatestReplay;

      await integratedCtrl.armHotword();
      await hwAudio.feed(concatInt16(mPreMute, new Int16Array(2400)), 2);
      integratedCtrl.micOff();
      await sleep(50);
      await integratedCtrl.armHotword();
      const sMute = buildStimulus(
        'd09b-post-unmute-300ms',
        p1WithPilot,
        p1Trim_24k.length,
        p4_24k,
        300,
        0,
        'standard'
      );
      scenarios.push(sMute.meta);
      await hwAudio.feed(sMute.pcm, 3);
      await sleep(220);
      const muteEvictionCompleted = integratedCtrl.getState().hotwordState === 'waiting';

      await hwAudio.feed(concatInt16(mDisconn, new Int16Array(2400)), 2);
      integratedCtrl.disconnect();
      await sleep(50);
      const disconnectDisarmed = !integratedCtrl.getState().hotwordArmed;
      await integratedCtrl.connect();
      await sleep(50);

      return {
        boundaryMode,
        acquireCalls: hwAudio.getCalls(),
        manualUtteranceId,
        scenarios,
        mockStats: runMock.getStats(),
        committedPcmByUtteranceId,
        secondWakeStateAfter300ms,
        thirdWakeStateAfter800ms,
        midRequestStopState,
        silenceNotice,
        replayClearedOnDisarm,
        replaySuppressedWakes,
        assistantSpeechSuppressedWakes,
        muteEvictionCompleted,
        disconnectDisarmed: disconnectDisarmed && !integratedCtrl.getState().hotwordArmed,
        sameTabNavKeptArmed,
        speakerMuteKeptArmed,
        nativeWebLocksConcurrentWinners,
        nativeWebLocksPostReleaseWinner,
        unavailableLocksBlockedMic,
        tamperedAssetBlockedMic,
        lateGrantStoppedImmediately,
        captureFailureDisarmedCleanly,
        traces,
      };
    } finally {
      integratedCtrl.disarmHotword('teardown');
      integratedCtrl.destroyForTests();
    }
  },

  getState: () => controller.getState(),
  getMockStats: () => inPageMock.getStats(),
  getDeviceReadiness: () =>
    probeHotwordDeviceReadiness({
      savedPhrases: getVoicePreferences().hotwordPhrases,
      sensitivity: controller.getState().hotwordSensitivity,
      engineAssetsAvailable: null,
      mockTransportBound: inPageMock.isTransportBound,
    }),
  arm: () => controller.armHotword(),
  disarm: () => controller.disarmHotword('stop'),

  simulateStateForScreenshot(state) {
    if (!voicePageEl) return;
    if (state === 'unavailable') {
      setVoiceCapabilities({ hotwordAvailable: true, toggleTalkAvailable: true });
      setVoicePreferences({ mode: 'hotword', hotwordPhrases: ['Computer'] });
      voicePageEl.voiceState = {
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
      inPageMock.clearLatestReplay(true);
    } else if (state === 'receipt') {
      setVoiceCapabilities({ hotwordAvailable: true, toggleTalkAvailable: true });
      setVoicePreferences({ mode: 'hotword', hotwordPhrases: [] });
      voicePageEl.voiceState = {
        ...controller.getState(),
        connectionState: 'connected',
        hotwordState: 'waiting',
        hotwordArmed: true,
        localListening: true,
        micState: 'on_device',
      };
      publishVoiceChromeSnapshot({
        micState: 'on_device',
        connectionState: 'connected',
        localListening: true,
        pendingReplyCount: 0,
        playbackActive: false,
        errorMessage: null,
      });
      if (receiptStatusEl) {
        receiptStatusEl.textContent = 'Test request captured · Nothing sent';
      }
      if (playReplayBtn) playReplayBtn.disabled = false;
      if (clearReplayBtn) clearReplayBtn.disabled = false;
    } else {
      setVoiceCapabilities({ hotwordAvailable: true, toggleTalkAvailable: true });
      setVoicePreferences({ mode: 'hotword', hotwordPhrases: [] });
      const micState =
        state === 'listening' ? 'sending' : state === 'waiting' ? 'on_device' : 'mic_off';
      const localListening = state === 'waiting';
      voicePageEl.voiceState = {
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
      if (state === 'disarmed' || state === 'stopped' || state === 'preparing') {
        inPageMock.clearLatestReplay(true);
      }
    }
    voicePageEl.requestUpdate();
  },
};

// Bootstrap the isolated lab: connect the bound singleton to verify in-page
// transport isolation BEFORE mounting <scion-page-voice> and showing the promise.
async function bootstrapLab(): Promise<void> {
  await controller.connect();
  await Promise.all([
    import('../../src/components/shared/voice-mic-button.js'),
    import('../../src/components/pages/voice.js'),
  ]);

  if (inPageMock.isTransportBound) {
    // Register a lazy detector factory so clicking "Enable hotword on this device"
    // works directly after a clean page load without eager WASM/engine loading.
    controller.setHotwordDetectorFactory(() => {
      const mod = getLoadedVoiceHotwordEngineModule();
      if (!mod) {
        throw new Error('Local hotword detector module was not loaded before arming.');
      }
      return new mod.SherpaWorkerHotwordDetector({ workerUrl: '/hotword-worker.js' });
    });
    setVoiceCapabilities({ hotwordAvailable: true, toggleTalkAvailable: true });
    if (promiseEl) {
      promiseEl.textContent =
        "This test listens for 'Hey Scion' on this device. No audio leaves this browser. Nothing will be sent.";
    }
  } else {
    // Fail closed if transport binding could not be verified.
    controller.setHotwordDetectorFactory(null);
    setVoiceCapabilities({ hotwordAvailable: false, toggleTalkAvailable: true });
    if (promiseEl) {
      promiseEl.textContent =
        'Isolated local mock transport could not be verified. Hotword testing is unavailable.';
    }
  }

  const mount = document.getElementById('lab-voice-mount');
  if (mount) {
    const el = document.createElement('scion-page-voice') as VoicePageHost;
    el.id = 'voice-page';
    if (inPageMock.isTransportBound) {
      el.hotwordTestMode = true;
    }
    mount.appendChild(el);
    voicePageEl = el;
  }

  const readinessSummaryEl = document.querySelector<HTMLElement>('[data-lab-readiness-summary]');
  if (readinessSummaryEl) {
    readinessSummaryEl.textContent = formatDeviceReadinessSummary(
      probeHotwordDeviceReadiness({
        savedPhrases: getVoicePreferences().hotwordPhrases,
        sensitivity: controller.getState().hotwordSensitivity,
        engineAssetsAvailable: null,
        mockTransportBound: inPageMock.isTransportBound,
      })
    );
  }

  (window as unknown as { __HOTWORD_LAB__: LabApi }).__HOTWORD_LAB__ = labApi;
}

void bootstrapLab();
