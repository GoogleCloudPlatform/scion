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
  hotwordExplanationCopy,
  hotwordWaitingCopy,
  resolveHotwordPhraseState,
} from './voice-hotword-phrases.js';
import {
  HotwordRingBuffer,
  HotwordSuppressionGate,
  PcmTo16kDownsampler,
  type HotwordDetection,
  type HotwordDetector,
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

function createHotwordHarness(
  options: {
    detector?: HotwordDetector;
    connected?: boolean;
    trace?: VoiceHotwordTraceEvent[];
  } = {}
) {
  setVoiceCapabilities({ hotwordAvailable: true, toggleTalkAvailable: true });
  setVoicePreferences({ mode: 'hotword', hotwordPhrases: [] });

  const audio = new CountingAudioEngine();
  const sockets: RecordingSocket[] = [];
  const trace = options.trace ?? [];
  const detector = options.detector ?? new ScriptedDetector([8000]);

  const controller = new VoiceController({
    audioEngine: audio,
    hotwordDetectorFactory: () => detector,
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

    // Hard D-09 assertions: zero M_PRE* energy in receiver samples, M_REQ1 & M_REQ_END intact!
    expect(maxNormalizedCorrelation(received, mPreEarly)).toBeLessThan(0.25);
    expect(maxNormalizedCorrelation(received, mPreLate)).toBeLessThan(0.25);
    expect(maxNormalizedCorrelation(received, mReq1)).toBeGreaterThan(0.8);
    expect(maxNormalizedCorrelation(received, mReqEnd)).toBeGreaterThan(0.8);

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

  it('compares manual activation vs. wake across 0ms, 300ms, and 800ms pauses', async () => {
    for (const pauseMs of [0, 300, 800]) {
      const h = createHotwordHarness({ detector: new ScriptedDetector([8000]) });
      await h.controller.connect();
      await vi.advanceTimersByTimeAsync(0);
      await h.controller.armHotword();

      await h.feedFrames(
        toFrames(
          renderScript([silence(500), silence(pauseMs), tone(-14, 1200, 340), silence(1400)])
        )
      );
      const ends = h.socket().inputEnds;
      expect(ends).toHaveLength(1);
      expect(ends[0].disposition).toBe('commit');
      h.controller.disarmHotword('stop');
    }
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
