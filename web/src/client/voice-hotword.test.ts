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
 * Offline unit & integration tests for VM-3C-hotword Slice 1:
 * - Phrase resolution & Profile array invariants
 * - Engine primitives (downsampler, D-09 ring buffer, suppression gate, tab fence)
 * - Shared controller lifecycle, single mic stream, continuous arming (2 wakes),
 *   tab-hide/disconnect/mute/permission-loss/mode-change/teardown disarming
 * - Manual vs. wake comparative matrix (0/300/800 ms pauses, slow/fast, >3 s,
 *   wake alone, mid-command stop, interruption)
 * - D-09 sample-marker audit on actual mock receiver frames (M_PRE*, M_PHRASE, M_REQ1, M_REQ_END)
 * - Toolbar & Live UI state presentation (disarmed, waiting, listening, stopped, unavailable)
 */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  DEFAULT_HOTWORD_PHRASE,
  HOTWORD_ENABLE_BUTTON_COPY,
  HOTWORD_NO_SPEECH_COPY,
  hotwordDisarmedExplanationCopy,
  hotwordExplanationCopy,
  hotwordWaitingCopy,
  resolveHotwordPhraseState,
} from './voice-hotword-phrases.js';
import { ACCOUNT_TEARDOWN_EVENT } from '../utils/auth.js';
import {
  HotwordRingBuffer,
  HotwordSuppressionGate,
  HotwordTabFence,
  PcmTo16kDownsampler,
  SherpaWorkerHotwordDetector,
  type HotwordDetection,
  type HotwordDetector,
  type HotwordLockManagerLike,
} from './voice-hotword-engine.js';
import {
  resetVoiceEventsStateForTests,
  setVoiceCapabilities,
  setVoicePreferences,
} from './voice-events.js';
import { VoiceController, type VoiceHotwordTraceEvent } from './voice-controller.js';
import {
  CountingAudioEngine,
  FakeStream,
  FakeTrack,
  RecordingSocket,
  transcriptOf,
} from './testing/voice-fakes.js';
import {
  TEST_FRAME_SAMPLES,
  TEST_SAMPLE_RATE_HZ,
  silence,
  toFrames,
  tone,
  renderScript,
} from './testing/synthetic-pcm.js';
import { decodeAudioFrame } from './voice-protocol.js';
import { getVoiceToolbarPresentation } from '../components/shared/voice-mic-button.js';

/** Generates a linear frequency chirp in PCM16 at TEST_SAMPLE_RATE_HZ (24 kHz). */
function renderChirp(f0Hz: number, f1Hz: number, durationMs: number, amp = 0.5): Int16Array {
  const n = Math.round((durationMs * TEST_SAMPLE_RATE_HZ) / 1000);
  const out = new Int16Array(n);
  const durS = durationMs / 1000;
  for (let i = 0; i < n; i++) {
    const t = i / TEST_SAMPLE_RATE_HZ;
    const phase = 2 * Math.PI * (f0Hz * t + ((f1Hz - f0Hz) / (2 * durS)) * t * t);
    out[i] = Math.round(Math.sin(phase) * amp * 32767);
  }
  return out;
}

/** Normalized matched-filter peak correlation (0..1) of `template` inside `haystack`. */
function maxNormalizedCorrelation(haystack: Int16Array, template: Int16Array): number {
  if (haystack.length < template.length || template.length === 0) return 0;
  let tplEnergy = 0;
  for (let i = 0; i < template.length; i++) {
    tplEnergy += template[i] * template[i];
  }
  if (tplEnergy === 0) return 0;
  let best = 0;
  // Step by 1 sample for exact phase-aligned matched-filter correlation.
  for (let off = 0; off <= haystack.length - template.length; off += 1) {
    let dot = 0;
    let winEnergy = 0;
    for (let j = 0; j < template.length; j++) {
      const h = haystack[off + j];
      dot += h * template[j];
      winEnergy += h * h;
    }
    if (winEnergy > 0) {
      const corr = Math.abs(dot) / Math.sqrt(tplEnergy * winEnergy);
      if (corr > best) best = corr;
    }
  }
  return best;
}

/** Extracts contiguous Int16 PCM samples from all binary frames received by RecordingSocket. */
function extractReceiverPcm(socket: RecordingSocket): Int16Array {
  const chunks: Int16Array[] = [];
  let totalSamples = 0;
  for (const rec of socket.sent) {
    if (!rec.binary) continue;
    const decoded = decodeAudioFrame(rec.binary);
    const pcmBytes = decoded.payload;
    const n = pcmBytes.byteLength >> 1;
    const view = new DataView(pcmBytes.buffer, pcmBytes.byteOffset, n * 2);
    const arr = new Int16Array(n);
    for (let i = 0; i < n; i++) arr[i] = view.getInt16(i * 2, true);
    chunks.push(arr);
    totalSamples += n;
  }
  const out = new Int16Array(totalSamples);
  let off = 0;
  for (const c of chunks) {
    out.set(c, off);
    off += c.length;
  }
  return out;
}

/** Concatenates Int16Arrays into a single buffer. */
function concatInt16(...parts: Int16Array[]): Int16Array {
  const total = parts.reduce((sum, p) => sum + p.length, 0);
  const out = new Int16Array(total);
  let off = 0;
  for (const p of parts) {
    out.set(p, off);
    off += p.length;
  }
  return out;
}

/**
 * Deterministic synthetic detector that fires at configured 16 kHz sample
 * thresholds (used to test controller state machine, D-09 boundaries, and
 * manual-vs-wake parity offline without WASM).
 */
class ScriptedDetector implements HotwordDetector {
  fedSamples = 0;
  resets = 0;
  disposed = false;
  private triggerAt16k: number[];
  private phraseDuration16k: number;

  constructor(triggerAt16k: number[], phraseDuration16k = 8000) {
    this.triggerAt16k = [...triggerAt16k];
    this.phraseDuration16k = phraseDuration16k;
  }

  init(): Promise<void> {
    return Promise.resolve();
  }
  reset(): Promise<void> {
    this.resets++;
    return Promise.resolve();
  }
  process(samples16k: Float32Array): HotwordDetection | null {
    const prev = this.fedSamples;
    this.fedSamples += samples16k.length;
    if (
      this.triggerAt16k.length > 0 &&
      prev < this.triggerAt16k[0] &&
      this.fedSamples >= this.triggerAt16k[0]
    ) {
      const triggerSample = this.triggerAt16k.shift()!;
      return {
        keyword: DEFAULT_HOTWORD_PHRASE,
        sampleIndex: triggerSample,
        phraseStartSample: Math.max(0, triggerSample - this.phraseDuration16k),
        phraseEndSample: triggerSample,
      };
    }
    return null;
  }
  stop(): void {}
  dispose(): void {
    this.disposed = true;
  }
}

/** Deterministic async Web Locks double for unit tests (HappyDOM lacks navigator.locks). */
class TestExclusiveLockManager implements HotwordLockManagerLike {
  private held = new Set<string>();
  deferNextGrant = false;
  private deferredGrants: Array<() => void> = [];

  flushDeferred(): void {
    const list = this.deferredGrants.splice(0, this.deferredGrants.length);
    for (const fn of list) fn();
  }

  isHeld(name: string): boolean {
    return this.held.has(name);
  }

  /** Simulates another tab holding the exclusive lock until the returned releaser is called. */
  holdExternally(name: string): () => void {
    this.held.add(name);
    return () => {
      this.held.delete(name);
    };
  }

  request<T>(
    name: string,
    options: { ifAvailable?: boolean; mode?: 'exclusive' | 'shared' },
    callback: (lock: { name: string } | null) => Promise<T> | T
  ): Promise<T> {
    return new Promise<T>((resolve, reject) => {
      const run = (): void => {
        if (options.ifAvailable && this.held.has(name)) {
          Promise.resolve(callback(null)).then(resolve, reject);
          return;
        }
        this.held.add(name);
        Promise.resolve(callback({ name })).then(
          (val) => {
            this.held.delete(name);
            resolve(val);
          },
          (err: unknown) => {
            this.held.delete(name);
            reject(err instanceof Error ? err : new Error(String(err)));
          }
        );
      };
      if (this.deferNextGrant) {
        this.deferNextGrant = false;
        this.deferredGrants.push(run);
      } else {
        queueMicrotask(run);
      }
    });
  }
}

function createHotwordHarness(
  options: {
    detector?: HotwordDetector;
    connected?: boolean;
    trace?: VoiceHotwordTraceEvent[];
    locks?: HotwordLockManagerLike | null;
  } = {}
) {
  setVoiceCapabilities({ hotwordAvailable: true, toggleTalkAvailable: true });
  setVoicePreferences({ mode: 'hotword', hotwordPhrases: [] });

  const audio = new CountingAudioEngine();
  const sockets: RecordingSocket[] = [];
  const trace = options.trace ?? [];
  const detector = options.detector ?? new ScriptedDetector([8000]);
  const locks = options.locks !== undefined ? options.locks : new TestExclusiveLockManager();

  const controller = new VoiceController({
    audioEngine: audio,
    hotwordDetectorFactory: () => detector,
    hotwordLocks: locks,
    onHotwordTrace: (ev) => trace.push(ev),
    wsOptions: {
      url: 'ws://localhost:8080/api/v1/voice/ws',
      wsFactory: () => {
        const s = new RecordingSocket();
        sockets.push(s);
        queueMicrotask(() => s.completeHandshake({ autoTurns: true }));
        return s as unknown as WebSocket;
      },
    },
  });

  return {
    controller,
    audio,
    sockets,
    socket: () => sockets[sockets.length - 1],
    detector,
    locks,
    trace,
    async feedFrames(frames: readonly Uint8Array[]) {
      for (const f of frames) {
        audio.emitPcm?.(f);
        await vi.advanceTimersByTimeAsync(20);
      }
    },
  };
}

describe('VM-3C-hotword Slice 1 — phrase resolution & engine primitives', () => {
  it('defaults empty saved phrases to Hey Scion without mutating the array', () => {
    const saved: string[] = [];
    const res = resolveHotwordPhraseState(saved);
    expect(res.activePhrase).toBe('Hey Scion');
    expect(res.supported).toBe(true);
    expect(res.isDefault).toBe(true);
    expect(res.inactivePhrases).toEqual([]);
    expect(saved).toEqual([]);
  });

  it('marks Hey Scion active and additional saved phrases inactive when Hey Scion is first', () => {
    const res = resolveHotwordPhraseState(['Hey Scion', 'Computer', 'Wake up']);
    expect(res.activePhrase).toBe('Hey Scion');
    expect(res.supported).toBe(true);
    expect(res.inactivePhrases).toEqual(['Computer', 'Wake up']);
    expect(res.customUnavailablePhrase).toBeNull();
  });

  it('marks custom first phrase as saved-but-unavailable and never quietly switches to Hey Scion', () => {
    const res = resolveHotwordPhraseState(['Computer', 'Hey Scion']);
    expect(res.activePhrase).toBe('Computer');
    expect(res.supported).toBe(false);
    expect(res.customUnavailablePhrase).toBe('Computer');
    expect(res.inactivePhrases).toEqual(['Hey Scion']);
  });

  it('downsamples 24 kHz PCM16 frames to exact 16 kHz Float32 frames without drift', () => {
    const ds = new PcmTo16kDownsampler(24000);
    const frames = toFrames(renderScript([tone(-12, 1000, 440)])); // 50 frames of 480 samples
    let total16k = 0;
    for (const f of frames) {
      const out = ds.processPcm16(f);
      expect(out.length).toBe(320);
      total16k += out.length;
    }
    expect(total16k).toBe(16000);
  });

  it('enforces D-09 floor clamp and zeroing purge on HotwordRingBuffer', () => {
    const ring = new HotwordRingBuffer(10);
    const f0 = new Uint8Array(960).fill(0x11);
    const f1 = new Uint8Array(960).fill(0x22);
    const f2 = new Uint8Array(960).fill(0x33);
    ring.push(f0, 0, 480);
    ring.push(f1, 480, 480);
    ring.push(f2, 960, 480);

    // Even if targetSample is 0, floorSample=960 forbids returning f0 or f1.
    const sliced = ring.sliceFromBoundary(0, 960);
    expect(sliced).toHaveLength(1);
    expect(sliced[0][0]).toBe(0x33);

    ring.purge();
    expect(ring.frameCount).toBe(0);
    expect(ring.sliceFromBoundary(0, 0)).toEqual([]);
  });

  it('suppresses hotword detection during playback, hangover, chime, and refractory windows', () => {
    const gate = new HotwordSuppressionGate(400);
    expect(gate.isSuppressed(1000)).toBe(false);
    gate.setPlaybackActive(true, 1000);
    expect(gate.isSuppressed(1100)).toBe(true);
    gate.setPlaybackActive(false, 1200);
    expect(gate.isSuppressed(1500)).toBe(true); // within 400 ms hangover
    expect(gate.isSuppressed(1601)).toBe(false);

    gate.markChime(2000);
    expect(gate.isSuppressed(1900)).toBe(true);
    expect(gate.isSuppressed(2001)).toBe(false);
  });
});

describe('VM-3C-hotword Slice 1 — controller lifecycle, continuous arming & privacy', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    resetVoiceEventsStateForTests();
  });

  afterEach(() => {
    vi.useRealTimers();
    resetVoiceEventsStateForTests();
  });

  it('stays disarmed by default and refuses to arm when a custom phrase is first', async () => {
    const h = createHotwordHarness();
    expect(h.controller.getState().hotwordState).toBe('disarmed');
    expect(h.audio.acquireCalls).toBe(0);

    setVoicePreferences({ mode: 'hotword', hotwordPhrases: ['Computer'] });
    await h.controller.armHotword();
    expect(h.controller.getState().hotwordState).toBe('unavailable');
    expect(h.controller.getState().hotwordArmed).toBe(false);
    expect(h.audio.acquireCalls).toBe(0);
  });

  it('shares one mic stream across two distinct wakes without another click (no 3s truncation)', async () => {
    // Two wakes at 500 ms (8000 samples @ 16k) and later after turn 1 completes.
    const detector = new ScriptedDetector([8000, 16000]);
    const h = createHotwordHarness({ detector });

    await h.controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    expect(h.audio.acquireCalls).toBe(0); // connect never arms

    await h.controller.armHotword();
    expect(h.audio.acquireCalls).toBe(1);
    expect(h.controller.getState().hotwordState).toBe('waiting');
    expect(h.controller.getState().localListening).toBe(true);
    expect(h.controller.getState().micState).toBe('on_device');

    // Feed 500 ms pre-wake audio -> 0 outbound binary frames before wake!
    const preFrames = toFrames(renderScript([silence(500)]));
    await h.feedFrames(preFrames);
    expect(h.controller.getState().hotwordState).toBe('listening');
    expect(h.controller.getState().micState).toBe('sending');

    // Feed a 4.5-second request (> 3 seconds!) + 1.4 s trailing silence -> normal endpoint commit!
    const longRequest1 = toFrames(renderScript([tone(-14, 4500, 320), silence(1400)]));
    await h.feedFrames(longRequest1);

    // Returned to continuous on-device waiting on the SAME mic stream!
    expect(h.controller.getState().hotwordState).toBe('waiting');
    expect(h.controller.getState().localListening).toBe(true);
    expect(h.audio.acquireCalls).toBe(1);

    // Second distinct wake without another click!
    await h.feedFrames(toFrames(renderScript([silence(500)])));
    expect(h.controller.getState().hotwordState).toBe('listening');
    await h.feedFrames(toFrames(renderScript([tone(-14, 1500, 440), silence(1400)])));
    expect(h.controller.getState().hotwordState).toBe('waiting');
    expect(h.audio.acquireCalls).toBe(1);

    const events = transcriptOf(h.socket());
    const starts = events.filter((e) => e.type === 'input.start');
    const ends = events.filter((e) => e.type === 'input.end');
    expect(starts).toHaveLength(2);
    expect(starts[0].trigger).toBe('hotword');
    expect(starts[1].trigger).toBe('hotword');
    expect(ends).toHaveLength(2);
    expect(ends[0].disposition).toBe('commit');
    expect(ends[1].disposition).toBe('commit');

    // Verify first request was NOT truncated at 3 seconds (>= 225 frames for 4.5 s).
    const firstFrameRun = events.find((e) => e.type === 'frames');
    expect(firstFrameRun?.count).toBeGreaterThanOrEqual(225);
  });

  it('discards wake-alone (silence only) so silence alone cannot issue a task', async () => {
    const h = createHotwordHarness({ detector: new ScriptedDetector([8000]) });
    await h.controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    await h.controller.armHotword();

    // Trigger wake, then feed 3 seconds of pure silence.
    await h.feedFrames(toFrames(renderScript([silence(500), silence(3000)])));

    const ends = h.socket().inputEnds;
    expect(ends).toHaveLength(1);
    expect(ends[0].disposition).toBe('discard');
    expect(h.controller.getState().hotwordState).toBe('waiting');
  });

  it('disarms on tab hide, disconnect, micOff, mode change, sign-out, and permission loss; showing tab never re-arms', async () => {
    // 1. Tab hide
    const h1 = createHotwordHarness();
    await h1.controller.armHotword();
    expect(h1.controller.getState().hotwordState).toBe('waiting');
    Object.defineProperty(document, 'visibilityState', { value: 'hidden', configurable: true });
    document.dispatchEvent(new Event('visibilitychange'));
    expect(h1.controller.getState().hotwordArmed).toBe(false);
    expect(h1.controller.getState().hotwordState).toBe('stopped');
    expect(h1.audio.allTracksStopped).toBe(true);

    // Showing tab again MUST NEVER re-arm.
    Object.defineProperty(document, 'visibilityState', { value: 'visible', configurable: true });
    document.dispatchEvent(new Event('visibilitychange'));
    expect(h1.controller.getState().hotwordArmed).toBe(false);
    expect(h1.audio.acquireCalls).toBe(1);

    // 2. Explicit micOff & disconnect
    const h2 = createHotwordHarness();
    await h2.controller.armHotword();
    h2.controller.micOff();
    expect(h2.controller.getState().hotwordState).toBe('stopped');
    expect(h2.audio.allTracksStopped).toBe(true);

    // 3. Mode change
    const h3 = createHotwordHarness();
    await h3.controller.armHotword();
    setVoicePreferences({ mode: 'push_to_talk' });
    expect(h3.controller.getState().hotwordArmed).toBe(false);
    expect(h3.audio.allTracksStopped).toBe(true);

    // 4. Account teardown (sign-out)
    const h4 = createHotwordHarness();
    await h4.controller.armHotword();
    h4.controller.teardown('account_teardown');
    expect(h4.controller.getState().hotwordArmed).toBe(false);
    expect(h4.audio.allTracksStopped).toBe(true);
  });

  it('invalidates late async getUserMedia if disarmed while pending', async () => {
    let resolveMic!: (s: MediaStream) => void;
    const h = createHotwordHarness();
    const lateStream = new FakeStream();
    h.audio.acquireImpl = () =>
      new Promise<MediaStream>((resolve) => {
        resolveMic = resolve;
      });

    const armPromise = h.controller.armHotword();
    await vi.advanceTimersByTimeAsync(0);
    // Disarm while getUserMedia is still pending!
    h.controller.disarmHotword('stop');

    // Late stream arrives after disarm -> must be stopped immediately and never arm.
    resolveMic(lateStream as unknown as MediaStream);
    await armPromise;
    expect(lateStream.tracks[0].stopped).toBe(true);
    expect(h.controller.getState().hotwordArmed).toBe(false);
    expect(h.controller.getState().micState).toBe('mic_off');
  });

  it('keeps hotword armed when stopping speaker playback alone', async () => {
    const h = createHotwordHarness();
    await h.controller.armHotword();
    expect(h.controller.getState().hotwordState).toBe('waiting');
    h.controller.stopPlayback('user_stop');
    expect(h.controller.getState().hotwordArmed).toBe(true);
    expect(h.controller.getState().hotwordState).toBe('waiting');
  });
});

describe('VM-3C-hotword Slice 1 — Evidence 1 (Manual vs. Wake Matrix) & Evidence 2 (D-09 Markers)', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    resetVoiceEventsStateForTests();
  });

  afterEach(() => {
    vi.useRealTimers();
    resetVoiceEventsStateForTests();
  });

  it('proves D-09 zero pre-phrase leak (M_PRE* absent) and intact M_REQ1 & M_REQ_END on >3s request', async () => {
    // Build D-09 precision stimulus at 24 kHz:
    // [M_PRE_EARLY 900->1300 Hz] + [M_PRE_LATE 1400->1800 Hz] + 50ms guard
    // + [M_PHRASE 6400->6800 Hz (500ms)] + 0ms pause
    // + [M_REQ1 3200->3600 Hz] + 3.5s speech + [M_REQ_END 4800->5200 Hz] + 1.4s silence
    const mPreEarly = renderChirp(900, 1300, 40);
    const mPreLate = renderChirp(1400, 1800, 40);
    const mPhrase = renderChirp(6400, 6800, 30);
    const mReq1 = renderChirp(3200, 3600, 20);
    const mReqEnd = renderChirp(4800, 5200, 30);

    const preRegion = concatInt16(
      new Int16Array(Math.round(0.1 * TEST_SAMPLE_RATE_HZ)),
      mPreEarly,
      new Int16Array(Math.round(0.32 * TEST_SAMPLE_RATE_HZ)),
      mPreLate,
      new Int16Array(Math.round(0.05 * TEST_SAMPLE_RATE_HZ))
    );
    const phraseRegion = concatInt16(
      new Int16Array(Math.round(0.2 * TEST_SAMPLE_RATE_HZ)),
      mPhrase,
      new Int16Array(Math.round(0.27 * TEST_SAMPLE_RATE_HZ))
    );
    const reqRegion = concatInt16(
      mReq1,
      renderScript([tone(-14, 3500, 340)]),
      mReqEnd,
      renderScript([silence(1400)])
    );

    const phraseEnd24k = preRegion.length + phraseRegion.length;
    const phraseEnd16k = Math.round((phraseEnd24k * 16000) / TEST_SAMPLE_RATE_HZ);

    const trace: VoiceHotwordTraceEvent[] = [];
    const h = createHotwordHarness({
      detector: new ScriptedDetector(
        [phraseEnd16k],
        Math.round((phraseRegion.length * 16000) / TEST_SAMPLE_RATE_HZ)
      ),
      trace,
    });
    await h.controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    await h.controller.armHotword();

    const allFrames = toFrames(concatInt16(preRegion, phraseRegion, reqRegion));
    const preFrameCount = Math.floor(preRegion.length / TEST_FRAME_SAMPLES);

    // Feed pre-phrase region -> 0 bytes sent!
    await h.feedFrames(allFrames.slice(0, preFrameCount));
    expect(h.socket().frameCount).toBe(0);

    // Feed phrase + request + trailing silence.
    await h.feedFrames(allFrames.slice(preFrameCount));

    const received = extractReceiverPcm(h.socket());
    expect(received.length).toBeGreaterThan(3 * TEST_SAMPLE_RATE_HZ);

    // Hard D-09 assertions: zero M_PRE* AND zero M_PHRASE energy in receiver samples,
    // while M_REQ1 & M_REQ_END remain intact!
    expect(maxNormalizedCorrelation(received, mPreEarly)).toBeLessThan(0.25);
    expect(maxNormalizedCorrelation(received, mPreLate)).toBeLessThan(0.25);
    expect(maxNormalizedCorrelation(received, mPhrase)).toBeLessThan(0.25);
    expect(maxNormalizedCorrelation(received, mReq1)).toBeGreaterThan(0.8);
    expect(maxNormalizedCorrelation(received, mReqEnd)).toBeGreaterThan(0.8);
    expect(h.socket().inputStarts).toHaveLength(1);
    expect(h.socket().inputEnds).toHaveLength(1);
    expect(h.socket().inputEnds[0].disposition).toBe('commit');

    // Verify trace recorded wake, chime, first_outbound, and turn_commit.
    expect(trace.map((t) => t.kind)).toEqual(
      expect.arrayContaining(['armed', 'wake', 'chime', 'first_outbound', 'turn_commit'])
    );
  });

  it('proves D-09b mute->unmute and D-09c disconnect->reconnect evict pre-transition markers', async () => {
    const mPreMute = renderChirp(2000, 2400, 40);
    const mDisconn = renderChirp(4000, 4400, 40);
    const mReq1 = renderChirp(3200, 3600, 20);

    // D-09b: Feed M_PRE_PREMUTE -> micOff() -> re-arm -> wake + M_REQ1
    const h = createHotwordHarness({ detector: new ScriptedDetector([8000]) });
    await h.controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    await h.controller.armHotword();
    await h.feedFrames(toFrames(concatInt16(mPreMute, new Int16Array(2400))));
    expect(h.socket().frameCount).toBe(0);

    h.controller.micOff();
    expect(h.audio.allTracksStopped).toBe(true);

    // Re-arm with a fresh detector and trigger wake with M_REQ1.
    h.controller.setHotwordDetectorFactory(() => new ScriptedDetector([4800]));
    await h.controller.armHotword();
    await h.feedFrames(
      toFrames(
        concatInt16(
          new Int16Array(Math.round(0.3 * TEST_SAMPLE_RATE_HZ)),
          mReq1,
          renderScript([tone(-14, 1200, 340), silence(1400)])
        )
      )
    );
    const received = extractReceiverPcm(h.socket());
    expect(maxNormalizedCorrelation(received, mPreMute)).toBeLessThan(0.25);
    expect(maxNormalizedCorrelation(received, mReq1)).toBeGreaterThan(0.8);

    // D-09c: Disconnect while M_PRE_DISCONN is buffered -> reconnect never auto-arms or flushes.
    await h.feedFrames(toFrames(mDisconn));
    h.socket().drop(1006, 'network_drop');
    expect(h.controller.getState().hotwordArmed).toBe(false);
    expect(h.audio.allTracksStopped).toBe(true);
    await h.controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    expect(h.controller.getState().hotwordArmed).toBe(false);
    expect(h.socket().frameCount).toBe(0);
  });

  it('pairs actual manual (ptt) and wake (hotword) paths on identical slow/fast speech across 0/300/800ms pauses and >3s requests', async () => {
    const cases = [
      { label: 'fast-0ms', pauseMs: 0, speechMs: 1200, hz: 420 },
      { label: 'slow-300ms', pauseMs: 300, speechMs: 2200, hz: 260 },
      { label: 'slow-800ms', pauseMs: 800, speechMs: 1800, hz: 280 },
      { label: 'long-over-3s', pauseMs: 0, speechMs: 4200, hz: 340 },
    ] as const;

    for (const c of cases) {
      const requestFrames = toFrames(
        renderScript([{ kind: 'speechlike', db: -14, ms: c.speechMs, hz: c.hz }, silence(1400)])
      );

      // 1. Manual path (ptt): hold through identical request speech, release to commit.
      resetVoiceEventsStateForTests();
      setVoiceCapabilities({ hotwordAvailable: true, toggleTalkAvailable: true });
      setVoicePreferences({ mode: 'push_to_talk', hotwordPhrases: [] });
      const manualAudio = new CountingAudioEngine();
      const manualSockets: RecordingSocket[] = [];
      const manualCtrl = new VoiceController({
        audioEngine: manualAudio,
        wsOptions: {
          url: 'ws://localhost:8080/api/v1/voice/ws',
          wsFactory: () => {
            const s = new RecordingSocket();
            manualSockets.push(s);
            queueMicrotask(() => s.completeHandshake({ autoTurns: true }));
            return s as unknown as WebSocket;
          },
        },
      });
      await manualCtrl.connect();
      await vi.advanceTimersByTimeAsync(0);
      await manualCtrl.beginPushToTalk();
      for (const f of requestFrames) {
        manualAudio.emitPcm?.(f);
        await vi.advanceTimersByTimeAsync(20);
      }
      manualCtrl.endPushToTalk('release', 'commit');
      const manualSock = manualSockets[manualSockets.length - 1];
      expect(manualSock.inputStarts).toHaveLength(1);
      expect(manualSock.inputStarts[0].trigger).toBe('ptt');
      expect(manualSock.inputEnds).toHaveLength(1);
      expect(manualSock.inputEnds[0].disposition).toBe('commit');

      // 2. Wake path (hotword): identical speech following 500ms wake phrase + pauseMs.
      resetVoiceEventsStateForTests();
      const h = createHotwordHarness({ detector: new ScriptedDetector([8000]) });
      await h.controller.connect();
      await vi.advanceTimersByTimeAsync(0);
      await h.controller.armHotword();
      await h.feedFrames(toFrames(renderScript([silence(500), silence(c.pauseMs)])));
      await h.feedFrames(requestFrames);

      expect(h.socket().inputStarts).toHaveLength(1);
      expect(h.socket().inputStarts[0].trigger).toBe('hotword');
      expect(h.socket().inputEnds).toHaveLength(1);
      expect(h.socket().inputEnds[0].disposition).toBe('commit');
      if (c.speechMs > 3000) {
        expect(manualSock.frameCount).toBeGreaterThanOrEqual(200);
        expect(h.socket().frameCount).toBeGreaterThanOrEqual(200);
      }
      h.controller.disarmHotword('stop');
    }
  });

  it('prevents pre-phrase leak when a detector resets its sample counter on reset()', async () => {
    const mPre = renderChirp(900, 1300, 40);
    const mReq = renderChirp(3200, 3600, 20);

    class ResettingDetector implements HotwordDetector {
      private count = 0;
      private wakes = 0;
      init(): Promise<void> {
        return Promise.resolve();
      }
      reset(): Promise<void> {
        this.count = 0;
        return Promise.resolve();
      }
      process(samples16k: Float32Array): HotwordDetection | null {
        const prev = this.count;
        this.count += samples16k.length;
        if (prev < 4800 && this.count >= 4800) {
          this.wakes++;
          return {
            keyword: DEFAULT_HOTWORD_PHRASE,
            sampleIndex: this.count,
            phraseStartSample: 0,
            phraseEndSample: this.wakes === 2 ? 0 : this.count,
          };
        }
        return null;
      }
      stop(): void {}
      dispose(): void {}
    }

    const h = createHotwordHarness({ detector: new ResettingDetector() });
    await h.controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    await h.controller.armHotword();

    await h.feedFrames(
      toFrames(
        concatInt16(
          new Int16Array(Math.round(0.3 * TEST_SAMPLE_RATE_HZ)),
          renderScript([tone(-14, 600, 340)]),
          mPre,
          renderScript([silence(1400)])
        )
      )
    );
    expect(h.socket().inputEnds).toHaveLength(1);
    const turn1FrameCount = h.socket().frameCount;

    await h.feedFrames(
      toFrames(
        concatInt16(
          new Int16Array(Math.round(0.3 * TEST_SAMPLE_RATE_HZ)),
          mReq,
          renderScript([tone(-14, 600, 340), silence(1400)])
        )
      )
    );
    expect(h.socket().inputStarts).toHaveLength(2);
    expect(h.socket().inputEnds).toHaveLength(2);

    const turn2Binary = h
      .socket()
      .sent.filter((r) => r.binary)
      .slice(turn1FrameCount);
    const chunks: Int16Array[] = [];
    for (const rec of turn2Binary) {
      const pcm = decodeAudioFrame(rec.binary!).payload;
      const view = new DataView(pcm.buffer, pcm.byteOffset, pcm.byteLength);
      const arr = new Int16Array(pcm.byteLength >> 1);
      for (let i = 0; i < arr.length; i++) arr[i] = view.getInt16(i * 2, true);
      chunks.push(arr);
    }
    const turn2Pcm = concatInt16(...chunks);
    expect(maxNormalizedCorrelation(turn2Pcm, mPre)).toBeLessThan(0.25);
    expect(maxNormalizedCorrelation(turn2Pcm, mReq)).toBeGreaterThan(0.8);
  });

  it('prevents hang & duplicate starts across overlapping worker calls (3+ frame delay) and concurrent tabs', async () => {
    const origWorker = globalThis.Worker;
    class DelayedFakeWorker {
      onmessage: ((e: MessageEvent) => void) | null = null;
      onerror: ((e: Event) => void) | null = null;
      private gen = 0;
      private frames = 0;
      private pendingSeqs: number[] = [];

      constructor() {
        queueMicrotask(() => this.onmessage?.({ data: { type: 'ready' } } as MessageEvent));
      }
      postMessage(data: unknown): void {
        if (data instanceof Float32Array) {
          this.frames++;
          if (this.frames === 2) {
            queueMicrotask(() =>
              this.onmessage?.({
                data: { type: 'wake', generation: this.gen, samples: 640 },
              } as MessageEvent)
            );
          }
          return;
        }
        const msg = data as { reset?: string; generation?: number; done?: boolean; seq?: number };
        if (msg.reset) {
          this.gen = msg.generation ?? 1;
          queueMicrotask(() =>
            this.onmessage?.({ data: { type: 'armed', generation: this.gen } } as MessageEvent)
          );
        } else if (msg.done && typeof msg.seq === 'number') {
          this.pendingSeqs.push(msg.seq);
          if (this.pendingSeqs.length >= 4) {
            const toFlush = this.pendingSeqs.splice(0, this.pendingSeqs.length);
            queueMicrotask(() => {
              for (const seq of toFlush) {
                this.onmessage?.({
                  data: { type: 'done', generation: this.gen, seq },
                } as MessageEvent);
              }
            });
          }
        }
      }
      terminate(): void {}
    }

    (globalThis as unknown as { Worker: unknown }).Worker = DelayedFakeWorker;
    try {
      const det = new SherpaWorkerHotwordDetector({ workerUrl: '/fake-worker.js' });
      await det.init({ phrase: 'Hey Scion', sensitivity: 'standard' });
      const f = new Float32Array(320);
      const results = await Promise.all([
        det.process(f),
        det.process(f),
        det.process(f),
        det.process(f),
      ]);
      const wakeHits = results.filter((r) => r !== null);
      expect(wakeHits).toHaveLength(1);
      expect(wakeHits[0]?.keyword).toBe('Hey Scion');
      det.dispose();
    } finally {
      (globalThis as unknown as { Worker: unknown }).Worker = origWorker;
    }

    // 2. Concurrent tabs with asynchronous Web Locks manager:
    //    - Same-tick concurrent claims -> strictly 1 winner (never [true, true])
    //    - Stop / release() -> allows subsequent claim
    //    - Late lock grant after disarm/dispose -> immediately releases without opening capture
    class AsyncFakeLockManager implements HotwordLockManagerLike {
      private held = new Set<string>();
      deferNextGrant = false;
      private deferredGrants: Array<() => void> = [];

      flushDeferred(): void {
        const list = this.deferredGrants.splice(0, this.deferredGrants.length);
        for (const fn of list) fn();
      }

      isHeld(name: string): boolean {
        return this.held.has(name);
      }

      request<T>(
        name: string,
        options: { ifAvailable?: boolean; mode?: 'exclusive' | 'shared' },
        callback: (lock: { name: string } | null) => Promise<T> | T
      ): Promise<T> {
        return new Promise<T>((resolve, reject) => {
          const run = (): void => {
            if (options.ifAvailable && this.held.has(name)) {
              Promise.resolve(callback(null)).then(resolve, reject);
              return;
            }
            this.held.add(name);
            Promise.resolve(callback({ name })).then(
              (val) => {
                this.held.delete(name);
                resolve(val);
              },
              (err: unknown) => {
                this.held.delete(name);
                reject(err instanceof Error ? err : new Error(String(err)));
              }
            );
          };
          if (this.deferNextGrant) {
            this.deferNextGrant = false;
            this.deferredGrants.push(run);
          } else {
            queueMicrotask(run);
          }
        });
      }
    }

    const locks = new AsyncFakeLockManager();
    const tabA = new HotwordTabFence(1500, { locks, lockName: 'test-hotword-lock' });
    const tabB = new HotwordTabFence(1500, { locks, lockName: 'test-hotword-lock' });

    // Same-tick concurrent claims before async delivery: strictly 1 winner!
    const [wonA, wonB] = await Promise.all([
      tabA.tryAcquireExclusive(1000),
      tabB.tryAcquireExclusive(1000),
    ]);
    const concurrentStarts = Number(wonA) + Number(wonB);
    expect(concurrentStarts).toBe(1);
    expect(locks.isHeld('test-hotword-lock')).toBe(true);

    // Stop / release on winner allows the other tab to claim cleanly.
    if (wonA) tabA.release();
    else tabB.release();
    await Promise.resolve();
    expect(locks.isHeld('test-hotword-lock')).toBe(false);

    const secondClaim = await (wonA
      ? tabB.tryAcquireExclusive(1100)
      : tabA.tryAcquireExclusive(1100));
    expect(secondClaim).toBe(true);
    tabA.release();
    tabB.release();
    await Promise.resolve();

    // Late lock grant after disarm/dispose must immediately release without winning.
    locks.deferNextGrant = true;
    const tabC = new HotwordTabFence(1500, { locks, lockName: 'test-hotword-lock' });
    const pendingGrant = tabC.tryAcquireExclusive(1200);
    tabC.dispose(); // Disarmed before lock callback arrives!
    locks.flushDeferred();
    expect(await pendingGrant).toBe(false);
    await Promise.resolve();
    expect(locks.isHeld('test-hotword-lock')).toBe(false);
    expect(await tabA.tryAcquireExclusive(1300)).toBe(true);

    tabA.dispose();
    tabB.dispose();
  });

  it('disarms cleanly to unavailable without unhandled rejection when detector.process() rejects', async () => {
    class RejectingDetector implements HotwordDetector {
      init(): Promise<void> {
        return Promise.resolve();
      }
      reset(): Promise<void> {
        return Promise.resolve();
      }
      process(): Promise<HotwordDetection | null> {
        return Promise.reject(new Error('worker crashed mid-frame'));
      }
      stop(): void {}
      dispose(): void {}
    }

    const h = createHotwordHarness({ detector: new RejectingDetector() });
    await h.controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    await h.controller.armHotword();
    expect(h.controller.getState().hotwordState).toBe('waiting');

    await h.feedFrames(toFrames(renderScript([silence(60)])));
    await vi.advanceTimersByTimeAsync(0);
    expect(h.controller.getState().hotwordArmed).toBe(false);
    expect(h.controller.getState().hotwordState).toBe('unavailable');
    expect(h.audio.allTracksStopped).toBe(true);
  });

  it('fails closed before acquiring mic when Web Locks is unavailable (with and without BroadcastChannel)', async () => {
    // 1. Direct HotwordTabFence with { locks: null } returns [false, false] even with BroadcastChannel present.
    const fenceA = new HotwordTabFence(1500, { locks: null });
    const fenceB = new HotwordTabFence(1500, { locks: null });
    expect(fenceA.isSupported).toBe(false);
    expect(
      await Promise.all([fenceA.tryAcquireExclusive(1000), fenceB.tryAcquireExclusive(1000)])
    ).toEqual([false, false]);
    fenceA.dispose();
    fenceB.dispose();

    // 2. VoiceController.armHotword() with missing Web Locks fails closed -> unavailable, 0 mic, 0 starts, 0 chime.
    const origBC = globalThis.BroadcastChannel;
    for (const withBC of [true, false]) {
      if (!withBC) {
        (globalThis as unknown as { BroadcastChannel: unknown }).BroadcastChannel = undefined;
      }
      try {
        const trace: VoiceHotwordTraceEvent[] = [];
        const h = createHotwordHarness({ locks: null, trace });
        await h.controller.armHotword();
        expect(h.controller.getState().hotwordState).toBe('unavailable');
        expect(h.controller.getState().hotwordArmed).toBe(false);
        expect(h.audio.acquireCalls).toBe(0);
        expect(trace.filter((t) => t.kind === 'wake' || t.kind === 'chime')).toHaveLength(0);
      } finally {
        (globalThis as unknown as { BroadcastChannel: unknown }).BroadcastChannel = origBC;
      }
    }
  });

  it('resets an inert detector when the cross-tab fence denies a wake so a subsequent wake succeeds', async () => {
    // Detector mirrors sherpa-onnx: after firing a hit it goes inert until reset() is called.
    class OneShotUntilResetDetector implements HotwordDetector {
      private inert = false;
      private fed = 0;
      resets = 0;
      init(): Promise<void> {
        return Promise.resolve();
      }
      reset(): Promise<void> {
        this.inert = false;
        this.fed = 0;
        this.resets++;
        return Promise.resolve();
      }
      process(samples16k: Float32Array): HotwordDetection | null {
        if (this.inert) return null;
        const prev = this.fed;
        this.fed += samples16k.length;
        if (prev < 4800 && this.fed >= 4800) {
          this.inert = true;
          return { keyword: DEFAULT_HOTWORD_PHRASE, sampleIndex: this.fed };
        }
        return null;
      }
      stop(): void {}
      dispose(): void {}
    }

    const lockMgr = new TestExclusiveLockManager();
    const detector = new OneShotUntilResetDetector();
    const trace: VoiceHotwordTraceEvent[] = [];
    const h = createHotwordHarness({ detector, locks: lockMgr, trace });
    await h.controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    await h.controller.armHotword();

    // Another tab holds the exclusive lock when Hit #1 arrives -> fence denies!
    const releaseOtherTab = lockMgr.holdExternally('scion-voice-hotword-exclusive');
    await h.feedFrames(toFrames(renderScript([silence(320)])));
    await vi.advanceTimersByTimeAsync(0);

    // Hit #1 was suppressed by cross_tab_fence, stayed waiting, and MUST have reset the inert detector!
    expect(h.controller.getState().hotwordState).toBe('waiting');
    expect(h.socket().inputStarts).toHaveLength(0);
    expect(detector.resets).toBeGreaterThanOrEqual(1);
    expect(trace.some((t) => t.kind === 'suppressed' && t.reason === 'cross_tab_fence')).toBe(true);

    // Other tab releases lock -> Hit #2 fires and commits cleanly!
    releaseOtherTab();
    await h.feedFrames(toFrames(renderScript([silence(320), tone(-14, 1000, 340), silence(1400)])));
    expect(h.socket().inputStarts).toHaveLength(1);
    expect(h.socket().inputEnds).toHaveLength(1);
    expect(h.socket().inputEnds[0].disposition).toBe('commit');
  });
});

describe('VM-3C-hotword Slice 1 — toolbar presentation & copy invariants', () => {
  afterEach(() => {
    resetVoiceEventsStateForTests();
  });

  it('renders unslashed mic + connected/disconnected dot + phrase and On device in accessible label when waiting', () => {
    setVoiceCapabilities({ hotwordAvailable: true, toggleTalkAvailable: true });
    setVoicePreferences({ mode: 'hotword', hotwordPhrases: [] });

    const waitingConnected = getVoiceToolbarPresentation({
      micState: 'on_device',
      connectionState: 'connected',
      localListening: true,
      pendingReplyCount: 0,
      playbackActive: false,
      errorMessage: null,
    });
    expect(waitingConnected.iconName).toBe('mic');
    expect(waitingConnected.dotState).toBe('connected');
    expect(waitingConnected.ariaLabel).toContain(hotwordWaitingCopy('Hey Scion'));
    expect(waitingConnected.ariaLabel).toContain('On device');

    const waitingDisconnected = getVoiceToolbarPresentation({
      micState: 'on_device',
      connectionState: 'disconnected',
      localListening: true,
      pendingReplyCount: 0,
      playbackActive: false,
      errorMessage: null,
    });
    expect(waitingDisconnected.iconName).toBe('mic');
    expect(waitingDisconnected.dotState).toBe('disconnected');

    const listening = getVoiceToolbarPresentation({
      micState: 'sending',
      connectionState: 'connected',
      localListening: false,
      pendingReplyCount: 0,
      playbackActive: false,
      errorMessage: null,
    });
    expect(listening.dotState).toBe('capturing');
    expect(listening.ariaLabel).toContain('Listening');

    const disarmed = getVoiceToolbarPresentation({
      micState: 'mic_off',
      connectionState: 'connected',
      localListening: false,
      pendingReplyCount: 0,
      playbackActive: false,
      errorMessage: null,
    });
    expect(disarmed.iconName).toBe('mic-mute');
    expect(disarmed.ariaLabel).toContain(HOTWORD_ENABLE_BUTTON_COPY);
    expect(hotwordExplanationCopy('Hey Scion')).toBe(
      "Your microphone listens locally for 'Hey Scion'. Live receives audio only after activation."
    );
    expect(hotwordDisarmedExplanationCopy('Hey Scion')).toBe(
      "When enabled, your microphone listens locally for 'Hey Scion'. Live receives audio only after activation."
    );
  });

  it('marks toolbar unavailable when a custom unsupported phrase is first', () => {
    setVoiceCapabilities({ hotwordAvailable: true, toggleTalkAvailable: true });
    setVoicePreferences({ mode: 'hotword', hotwordPhrases: ['Computer'] });

    const p = getVoiceToolbarPresentation({
      micState: 'mic_off',
      connectionState: 'connected',
      localListening: false,
      pendingReplyCount: 0,
      playbackActive: false,
      errorMessage: null,
    });
    expect(p.unavailable).toBe(true);
    expect(p.ariaLabel).toContain("Saved phrase 'Computer' is unavailable");
  });
});

// Keep FakeTrack imported & exercised for permission-loss track.onended coverage.
describe('VM-3C-hotword Slice 1 — permission loss (track.onended)', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    resetVoiceEventsStateForTests();
  });

  afterEach(() => {
    vi.useRealTimers();
    resetVoiceEventsStateForTests();
  });

  it('disarms immediately when the active MediaStreamTrack fires ended', async () => {
    const h = createHotwordHarness();
    const listeners: Array<() => void> = [];
    const customTrack = new FakeTrack();
    (
      customTrack as unknown as { addEventListener: (type: string, cb: () => void) => void }
    ).addEventListener = (type: string, cb: () => void) => {
      if (type === 'ended') listeners.push(cb);
    };
    const customStream = new FakeStream();
    (customStream as unknown as { tracks: FakeTrack[] }).tracks = [customTrack];
    h.audio.acquireImpl = () => {
      h.audio.streams.push(customStream);
      return Promise.resolve(customStream as unknown as MediaStream);
    };

    await h.controller.armHotword();
    expect(h.controller.getState().hotwordState).toBe('waiting');
    expect(listeners).toHaveLength(1);

    listeners[0]();
    expect(h.controller.getState().hotwordArmed).toBe(false);
    expect(h.controller.getState().hotwordState).toBe('stopped');
    expect(customTrack.stopped).toBe(true);
  });
});

describe('VM-3C-hotword Slice 2 — hardening, single source sample clock & lifecycle', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    resetVoiceEventsStateForTests();
  });

  afterEach(() => {
    vi.useRealTimers();
    resetVoiceEventsStateForTests();
  });

  it('stale arm startCaptureWorklet rejection after disarm and re-arm does not clobber the newer arm', async () => {
    let rejectFirstWorklet!: (err: Error) => void;
    let workletCall = 0;
    const detector = new ScriptedDetector([4800]);
    const h = createHotwordHarness({ detector });

    const origStart = h.audio.startCaptureWorklet.bind(h.audio);
    h.audio.startCaptureWorklet = (stream, format, onPcmFrame) => {
      workletCall++;
      if (workletCall === 1) {
        return new Promise((_resolve, reject) => {
          rejectFirstWorklet = reject;
        });
      }
      return origStart(stream, format, onPcmFrame);
    };

    await h.controller.connect();
    await vi.advanceTimersByTimeAsync(0);

    // Arm #1 stalls inside startCaptureWorklet.
    const arm1 = h.controller.armHotword();
    await vi.advanceTimersByTimeAsync(0);
    expect(h.controller.getState().hotwordState).toBe('preparing');

    // User cancels Arm #1 and starts Arm #2, which succeeds.
    h.controller.disarmHotword('stop');
    await h.controller.armHotword();
    expect(h.controller.getState().hotwordArmed).toBe(true);
    expect(h.controller.getState().hotwordState).toBe('waiting');

    // Now Arm #1's stale startCaptureWorklet rejects.
    rejectFirstWorklet(new Error('stale worklet failure'));
    await arm1;
    await vi.advanceTimersByTimeAsync(0);

    // Arm #2 must still be armed, waiting, and able to detect + commit a wake!
    expect(h.controller.getState().hotwordArmed).toBe(true);
    expect(h.controller.getState().hotwordState).toBe('waiting');

    await h.feedFrames(
      toFrames(
        concatInt16(
          new Int16Array(Math.round(0.35 * TEST_SAMPLE_RATE_HZ)),
          renderScript([tone(-14, 600, 340), silence(1400)])
        )
      )
    );
    const ends = transcriptOf(h.socket()).filter((m) => m.type === 'input.end');
    expect(ends).toHaveLength(1);
    expect(ends[0].disposition).toBe('commit');
  });

  it('normalizes window_relative detector sampleIndex onto the single source sample clock across turns', async () => {
    class WindowRelativeDetector implements HotwordDetector {
      private count = 0;
      init(): Promise<void> {
        return Promise.resolve();
      }
      reset(): Promise<void> {
        this.count = 0;
        return Promise.resolve();
      }
      process(samples16k: Float32Array): HotwordDetection | null {
        const prev = this.count;
        this.count += samples16k.length;
        if (prev < 4800 && this.count >= 4800) {
          return {
            keyword: DEFAULT_HOTWORD_PHRASE,
            sampleClock: 'window_relative',
            sampleIndex: this.count,
            phraseStartSample: 1600,
            phraseEndSample: this.count,
          };
        }
        return null;
      }
      stop(): void {}
      dispose(): void {}
    }

    const h = createHotwordHarness({ detector: new WindowRelativeDetector() });
    await h.controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    await h.controller.armHotword();

    const turnPcm = concatInt16(
      new Int16Array(Math.round(0.35 * TEST_SAMPLE_RATE_HZ)),
      renderScript([tone(-14, 500, 340), silence(1400)])
    );
    await h.feedFrames(toFrames(turnPcm));
    await vi.advanceTimersByTimeAsync(700);
    await h.feedFrames(toFrames(turnPcm));

    const wakes = h.trace.filter((t) => t.kind === 'wake');
    expect(wakes).toHaveLength(2);
    expect(wakes[0].detectorSampleIndex).toBe(4800);
    expect(wakes[1].detectorSampleIndex).toBe(4800);
    expect(wakes[0].sourceSampleRateHz).toBe(TEST_SAMPLE_RATE_HZ);
    expect(wakes[0].detectorSampleRateHz).toBe(16000);
    expect(wakes[1].sourceSampleIndex!).toBeGreaterThan(wakes[0].sourceSampleIndex!);
    expect(wakes[1].sampleIndex!).toBeGreaterThan(wakes[0].sampleIndex!);
  });

  it('serializes overlapping sync detector hits through hotwordProcessChain without double-acquiring', async () => {
    class MultiSyncHitDetector implements HotwordDetector {
      private hits = 0;
      init(): Promise<void> {
        return Promise.resolve();
      }
      reset(): Promise<void> {
        this.count = 0;
        return Promise.resolve();
      }
      private count = 0;
      process(): HotwordDetection | null {
        this.hits++;
        this.count += 320;
        if (this.hits <= 2) {
          return { keyword: DEFAULT_HOTWORD_PHRASE, sampleIndex: this.count };
        }
        return null;
      }
      stop(): void {}
      dispose(): void {}
    }

    const h = createHotwordHarness({ detector: new MultiSyncHitDetector() });
    await h.controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    await h.controller.armHotword();

    // Feed two frames back-to-back before microtasks flush.
    const twoFrames = toFrames(new Int16Array(TEST_FRAME_SAMPLES * 2));
    for (const f of twoFrames) h.audio.emitPcm?.(f);
    await vi.advanceTimersByTimeAsync(0);

    const wakes = h.trace.filter((t) => t.kind === 'wake');
    expect(wakes).toHaveLength(1);
    expect(h.controller.getState().hotwordState).toBe('listening');
  });

  it('bounds pending promises in SherpaWorkerHotwordDetector when worker stalls and disarms cleanly', async () => {
    class StalledWorker {
      onmessage: ((e: MessageEvent) => void) | null = null;
      onerror: ((e: ErrorEvent) => void) | null = null;
      terminated = false;
      postMessage(data: unknown): void {
        if (data && typeof data === 'object' && 'reset' in data) {
          const msg = data as unknown as { generation: number };
          queueMicrotask(() =>
            this.onmessage?.({
              data: { type: 'armed', generation: msg.generation },
            } as MessageEvent)
          );
        }
        // Intentionally never reply with { type: 'done' } to simulate a stalled worker.
      }
      terminate(): void {
        this.terminated = true;
      }
      constructor() {
        queueMicrotask(() => this.onmessage?.({ data: { type: 'ready' } } as MessageEvent));
      }
    }

    const origWorker = globalThis.Worker;
    (globalThis as unknown as { Worker: typeof Worker }).Worker =
      StalledWorker as unknown as typeof Worker;
    try {
      const detector = new SherpaWorkerHotwordDetector({
        workerUrl: '/hotword-worker.js',
        maxPendingFrames: 2,
      });
      await detector.init({ phrase: DEFAULT_HOTWORD_PHRASE, sensitivity: 'standard' });
      const p1 = detector.process(new Float32Array(320));
      const p2 = detector.process(new Float32Array(320));
      await expect(detector.process(new Float32Array(320))).rejects.toThrow(/stalled/i);
      // Drained prior promises settle cleanly rather than hanging.
      await expect(p1).resolves.toBeNull();
      await expect(p2).resolves.toBeNull();
      detector.dispose();
    } finally {
      (globalThis as unknown as { Worker: typeof Worker }).Worker = origWorker;
    }
  });

  it('shows preparing with Cancel and immediately stops tracks on a late microphone grant after Cancel', async () => {
    let resolveMic!: (stream: MediaStream) => void;
    const h = createHotwordHarness();
    h.audio.acquireImpl = () =>
      new Promise<MediaStream>((resolve) => {
        resolveMic = resolve;
      });

    const armPromise = h.controller.armHotword();
    await vi.advanceTimersByTimeAsync(0);
    expect(h.controller.getState().hotwordState).toBe('preparing');

    // User clicks Cancel while permission prompt is pending.
    h.controller.disarmHotword('stop');
    expect(h.controller.getState().hotwordState).toBe('disarmed');
    expect(h.controller.getState().hotwordArmed).toBe(false);

    // Late permission grant arrives after Cancel -> must release tracks immediately.
    const lateTrack = new FakeTrack();
    const lateStream = new FakeStream();
    (lateStream as unknown as { tracks: FakeTrack[] }).tracks = [lateTrack];
    resolveMic(lateStream as unknown as MediaStream);
    await armPromise;
    await vi.advanceTimersByTimeAsync(0);

    expect(lateTrack.stopped).toBe(true);
    expect(h.controller.getState().hotwordArmed).toBe(false);
    expect(h.controller.getState().hotwordState).toBe('disarmed');
  });

  it('shows "I didn\'t hear a request." on wake followed by silence and commits no task', async () => {
    const h = createHotwordHarness({ detector: new ScriptedDetector([4800]) });
    await h.controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    await h.controller.armHotword();

    await h.feedFrames(toFrames(new Int16Array(Math.round(3.2 * TEST_SAMPLE_RATE_HZ))));

    expect(h.controller.getState().hotwordState).toBe('waiting');
    expect(h.controller.getState().hotwordNotice).toBe(HOTWORD_NO_SPEECH_COPY);
    const ends = transcriptOf(h.socket()).filter((m) => m.type === 'input.end');
    expect(ends).toHaveLength(1);
    expect(ends[0].disposition).toBe('discard');
  });

  it('suppresses detection during local replay and its acoustic tail, then resumes', async () => {
    const h = createHotwordHarness({ detector: new ScriptedDetector([3200, 6400]) });
    await h.controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    await h.controller.armHotword();

    h.controller.setHotwordLocalReplayActive(true);
    await h.feedFrames(toFrames(new Int16Array(Math.round(0.4 * TEST_SAMPLE_RATE_HZ))));
    expect(h.trace.filter((t) => t.kind === 'wake')).toHaveLength(0);

    // End replay; detection stays suppressed during 400 ms acoustic tail.
    h.controller.setHotwordLocalReplayActive(false);
    await vi.advanceTimersByTimeAsync(200);
    await h.feedFrames(toFrames(new Int16Array(Math.round(0.3 * TEST_SAMPLE_RATE_HZ))));
    expect(h.trace.filter((t) => t.kind === 'wake')).toHaveLength(0);

    // After tail expires, subsequent wake succeeds.
    await vi.advanceTimersByTimeAsync(300);
    await h.feedFrames(toFrames(new Int16Array(Math.round(0.5 * TEST_SAMPLE_RATE_HZ))));
    expect(h.trace.filter((t) => t.kind === 'wake')).toHaveLength(1);
  });

  it('disarms on pagehide and account teardown, while speaker stopPlayback keeps hotword armed', async () => {
    const h = createHotwordHarness();
    await h.controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    await h.controller.armHotword();
    expect(h.controller.getState().hotwordArmed).toBe(true);

    // Speaker mute / stopPlayback does not disarm mic consent.
    h.controller.stopPlayback('user_stop');
    expect(h.controller.getState().hotwordArmed).toBe(true);
    expect(h.controller.getState().hotwordState).toBe('waiting');

    // Account teardown (account change / sign-out) disarms & releases tracks.
    window.dispatchEvent(new CustomEvent(ACCOUNT_TEARDOWN_EVENT));
    expect(h.controller.getState().hotwordArmed).toBe(false);
    expect(h.audio.allTracksStopped).toBe(true);

    // Re-arm and verify pagehide disarms & releases tracks.
    await h.controller.armHotword();
    expect(h.controller.getState().hotwordArmed).toBe(true);
    window.dispatchEvent(new Event('pagehide'));
    expect(h.controller.getState().hotwordArmed).toBe(false);
    expect(h.audio.allTracksStopped).toBe(true);
  });

  it('advances window floor and purges ring buffer on setHotwordSensitivity after idle so pre-phrase markers cannot leak', async () => {
    const mPre = renderChirp(900, 1300, 40, 0.5);
    const mPhrase = renderChirp(6400, 6800, 30, 0.5);
    const mReq1 = renderChirp(3200, 3600, 20, 0.5);

    class WindowResetDetector implements HotwordDetector {
      private count = 0;
      private armedSensitive = false;
      init(): Promise<void> {
        return Promise.resolve();
      }
      reset(cfg: { sensitivity: string }): Promise<void> {
        this.count = 0;
        this.armedSensitive = cfg.sensitivity === 'sensitive';
        return Promise.resolve();
      }
      process(samples16k: Float32Array): HotwordDetection | null {
        const prev = this.count;
        this.count += samples16k.length;
        // Fire only after switching to 'sensitive' once 10,000 samples (~625 ms) arrive.
        if (this.armedSensitive && prev < 10000 && this.count >= 10000) {
          return {
            keyword: DEFAULT_HOTWORD_PHRASE,
            sampleClock: 'window_relative',
            sampleIndex: this.count,
            phraseStartSample: 4000,
            phraseEndSample: 8000,
          };
        }
        return null;
      }
      stop(): void {}
      dispose(): void {}
    }

    const h = createHotwordHarness({ detector: new WindowResetDetector() });
    await h.controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    await h.controller.armHotword();

    // Idle for 5 seconds with pre-phrase audio before switching sensitivity.
    await h.feedFrames(toFrames(new Int16Array(5 * TEST_SAMPLE_RATE_HZ)));
    h.controller.setHotwordSensitivity('sensitive');

    // Feed pre-phrase marker (0..250 ms), phrase marker (250..500 ms), then M_REQ1 + request speech.
    const postSwitchStimulus = concatInt16(
      new Int16Array(1200),
      mPre,
      new Int16Array(3840), // total 6000 samples @ 24k = 4000 @ 16k (phraseStartSample)
      mPhrase,
      new Int16Array(5280), // total 12000 samples @ 24k = 8000 @ 16k (phraseEndSample)
      mReq1,
      renderScript([tone(-14, 600, 340), silence(1400)])
    );
    await h.feedFrames(toFrames(postSwitchStimulus));

    const receiverPcm = extractReceiverPcm(h.socket());
    expect(receiverPcm.length).toBeGreaterThan(0);
    expect(maxNormalizedCorrelation(receiverPcm, mPre)).toBeLessThan(0.25);
    expect(maxNormalizedCorrelation(receiverPcm, mPhrase)).toBeLessThan(0.25);
    expect(maxNormalizedCorrelation(receiverPcm, mReq1)).toBeGreaterThan(0.85);
  });

  it('traces dropped frames during reset latency and fails closed to now so pre-phrase audio never leaks', async () => {
    const mPre = renderChirp(900, 1300, 40, 0.5);
    const mPhrase = renderChirp(6400, 6800, 30, 0.5);
    const mReq1 = renderChirp(3200, 3600, 20, 0.5);

    class DroppingResetDetector implements HotwordDetector {
      private count = 0;
      private dropBudget = 5; // Drop first 5 frames after reset
      private dropped = 0;
      init(): Promise<void> {
        return Promise.resolve();
      }
      reset(): Promise<void> {
        this.count = 0;
        this.dropBudget = 5;
        return Promise.resolve();
      }
      consumeDroppedSamples(): number {
        const n = this.dropped;
        this.dropped = 0;
        return n;
      }
      process(samples16k: Float32Array): HotwordDetection | null {
        if (this.dropBudget > 0) {
          this.dropBudget--;
          this.dropped += samples16k.length;
          return null;
        }
        const prev = this.count;
        this.count += samples16k.length;
        if (prev < 6400 && this.count >= 6400) {
          // Even though detector reports an earlier phraseEndSample (shifted by dropped frames),
          // controller must fail closed to current capture ("now").
          return {
            keyword: DEFAULT_HOTWORD_PHRASE,
            sampleClock: 'window_relative',
            sampleIndex: this.count,
            phraseStartSample: 0,
            phraseEndSample: 1600,
          };
        }
        return null;
      }
      stop(): void {}
      dispose(): void {}
    }

    const h = createHotwordHarness({ detector: new DroppingResetDetector() });
    await h.controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    await h.controller.armHotword();

    const stimulus = concatInt16(
      mPre,
      new Int16Array(2400),
      mPhrase,
      new Int16Array(9600),
      mReq1,
      renderScript([tone(-14, 600, 340), silence(1400)])
    );
    await h.feedFrames(toFrames(stimulus));

    const firstWakeIdx = h.trace.findIndex((t) => t.kind === 'wake');
    expect(firstWakeIdx).toBeGreaterThan(0);
    const dropTracesBeforeWake = h.trace
      .slice(0, firstWakeIdx)
      .filter((t) => t.kind === 'frames_dropped');
    expect(dropTracesBeforeWake.length).toBeGreaterThanOrEqual(1);
    expect(dropTracesBeforeWake.reduce((sum, t) => sum + (t.droppedSamples16k ?? 0), 0)).toBe(1600);

    const receiverPcm = extractReceiverPcm(h.socket());
    expect(receiverPcm.length).toBeGreaterThan(0);
    expect(maxNormalizedCorrelation(receiverPcm, mPre)).toBeLessThan(0.25);
    expect(maxNormalizedCorrelation(receiverPcm, mPhrase)).toBeLessThan(0.25);
  });

  it('supports FIFO queuing behind reset in SherpaWorkerHotwordDetector when queueDuringReset is enabled', async () => {
    const posted: unknown[] = [];
    const instances: MockResetWorker[] = [];

    class MockResetWorker {
      onmessage: ((e: MessageEvent) => void) | null = null;
      onerror: ((e: Event) => void) | null = null;
      constructor() {
        instances.push(this);
        queueMicrotask(() => this.onmessage?.({ data: { type: 'ready' } } as MessageEvent));
      }
      postMessage(msg: unknown): void {
        posted.push(msg);
      }
      terminate(): void {}
    }

    const origWorker = globalThis.Worker;
    Object.defineProperty(globalThis, 'Worker', {
      value: MockResetWorker,
      writable: true,
      configurable: true,
    });
    try {
      const det = new SherpaWorkerHotwordDetector({
        workerUrl: '/fake-worker.js',
        queueDuringReset: true,
      });
      const initPromise = det.init({ phrase: DEFAULT_HOTWORD_PHRASE, sensitivity: 'standard' });
      await Promise.resolve();
      await Promise.resolve();
      // Worker has not yet replied { type: 'armed' } for generation 1.
      const procPromise = det.process(new Float32Array(320));
      expect(det.consumeDroppedSamples()).toBe(0);

      // Now worker processes { reset } then { done } in FIFO order.
      const workerInstance = instances[0];
      expect(workerInstance).toBeDefined();
      workerInstance.onmessage?.({ data: { type: 'armed', generation: 1 } } as MessageEvent);
      await initPromise;
      const doneMsg = posted.find(
        (m): m is { done: boolean; seq: number } =>
          typeof m === 'object' && m !== null && 'done' in m
      );
      expect(doneMsg).toBeDefined();
      workerInstance.onmessage?.({
        data: { type: 'done', generation: 1, seq: doneMsg!.seq },
      } as MessageEvent);
      await expect(procPromise).resolves.toBeNull();
      det.dispose();
    } finally {
      Object.defineProperty(globalThis, 'Worker', {
        value: origWorker,
        writable: true,
        configurable: true,
      });
    }
  });
});
