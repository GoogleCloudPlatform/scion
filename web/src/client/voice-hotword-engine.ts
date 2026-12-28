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
 * Lazy-loaded local hotword detection engine (VM-3C Slice 1).
 *
 * Dynamically imported via voice-hotword-loader.ts ONLY when the user explicitly
 * arms hotword mode. Contains:
 * - Rational PCM16 -> 16 kHz Float32 downsampler
 * - Strictly local D-09 ring buffer with boundary slicing & zeroing purge
 * - Non-blocking local Web Audio recognition chime (zero external fetch)
 * - Self-playback & chime suppression gate
 * - Cross-tab single-start BroadcastChannel fence
 * - Pluggable HotwordDetector interface + Web Worker sherpa-onnx adapter
 */

export type HotwordSensitivity = 'standard' | 'sensitive' | 'strict';

export const HOTWORD_THRESHOLDS: Readonly<Record<HotwordSensitivity, number>> = Object.freeze({
  standard: 0.15,
  sensitive: 0.07,
  strict: 0.25,
});

export interface HotwordDetectorConfig {
  readonly phrase: string;
  readonly sensitivity: HotwordSensitivity;
}

export interface HotwordDetection {
  readonly keyword: string;
  /**
   * Coordinate space for `sampleIndex`, `phraseStartSample`, and `phraseEndSample`:
   * - `'window_relative'`: 16 kHz sample offset since the detector's last `reset()`
   *   (e.g. `SherpaWorkerHotwordDetector`). `VoiceController` adds
   *   `hotwordWindowStartSample` to normalize onto the single source sample clock.
   * - `'capture_absolute'` (default when omitted): 16 kHz sample offset since arm.
   *   `VoiceController` still clamps against `hotwordWindowStartSample` as a D-09 floor.
   */
  readonly sampleClock?: 'window_relative' | 'capture_absolute' | undefined;
  /**
   * 16 kHz sample index at which detection fired (in `sampleClock` coordinates).
   */
  readonly sampleIndex?: number | undefined;
  /**
   * Optional 16 kHz sample index of wake phrase start (hard D-09 privacy floor,
   * in `sampleClock` coordinates).
   */
  readonly phraseStartSample?: number | undefined;
  /**
   * Optional locally validated 16 kHz sample index of wake phrase end (target
   * slice boundary, in `sampleClock` coordinates). When omitted, outbound audio
   * begins strictly at the current capture boundary ("now").
   */
  readonly phraseEndSample?: number | undefined;
}

export interface HotwordDetector {
  init(config: HotwordDetectorConfig): Promise<void>;
  reset(config: HotwordDetectorConfig): Promise<void>;
  process(samples16k: Float32Array): Promise<HotwordDetection | null> | HotwordDetection | null;
  /**
   * Optional counter of 16 kHz samples dropped by the detector (for example
   * while an async worker reset was in flight). Consuming resets the counter.
   */
  consumeDroppedSamples?(): number;
  stop(): void;
  dispose(): void;
}

export type HotwordDetectorFactory = () => HotwordDetector;

let defaultDetectorFactory: HotwordDetectorFactory | null = null;

export function setDefaultHotwordDetectorFactory(factory: HotwordDetectorFactory | null): void {
  defaultDetectorFactory = factory;
}

export function getDefaultHotwordDetectorFactory(): HotwordDetectorFactory | null {
  return defaultDetectorFactory;
}

/**
 * Downsamples PCM16LE mono frames at `sourceSampleRateHz` (e.g. 24 kHz) to
 * 16 kHz mono Float32 samples in [-1, 1] using weighted-average interpolation
 * carrying fractional phase across frame boundaries.
 */
export class PcmTo16kDownsampler {
  private readonly targetRateHz = 16000;
  private readonly sourceRateHz: number;
  private phase = 0;
  private sum = 0;

  constructor(sourceSampleRateHz: number) {
    this.sourceRateHz = Math.max(1, Math.round(sourceSampleRateHz));
  }

  reset(): void {
    this.phase = 0;
    this.sum = 0;
  }

  processPcm16(pcm: Uint8Array): Float32Array {
    const sampleCount = pcm.byteLength >> 1;
    if (sampleCount === 0) return new Float32Array(0);
    const view = new DataView(pcm.buffer, pcm.byteOffset, sampleCount * 2);

    if (this.sourceRateHz === this.targetRateHz) {
      const out = new Float32Array(sampleCount);
      for (let i = 0; i < sampleCount; i++) {
        out[i] = view.getInt16(i * 2, true) / 32768;
      }
      return out;
    }

    const maxOut = Math.ceil((sampleCount * this.targetRateHz) / this.sourceRateHz) + 2;
    const out = new Float32Array(maxOut);
    let outLen = 0;
    const sr = this.sourceRateHz;
    const tr = this.targetRateHz;

    for (let i = 0; i < sampleCount; i++) {
      const x = view.getInt16(i * 2, true) / 32768;
      let left = tr;
      while (left > 0) {
        const step = Math.min(left, sr - this.phase);
        this.sum += x * step;
        this.phase += step;
        left -= step;
        if (this.phase === sr) {
          out[outLen++] = this.sum / sr;
          this.sum = 0;
          this.phase = 0;
        }
      }
    }
    return out.subarray(0, outLen);
  }
}

interface RingEntry {
  readonly pcm: Uint8Array;
  readonly startSample: number;
  readonly sampleCount: number;
}

/**
 * Strictly local circular buffer for D-09 boundary-safe slicing.
 *
 * Never flushes samples captured before `floorSample` (n_phrase_start), and
 * zeroes all buffered bytes on purge (mute, unmute, stop, disconnect, reconnect).
 */
export class HotwordRingBuffer {
  private readonly maxFrames: number;
  private entries: RingEntry[] = [];

  constructor(maxFrames = 25) {
    this.maxFrames = Math.max(1, maxFrames);
  }

  get frameCount(): number {
    return this.entries.length;
  }

  push(pcm: Uint8Array, startSample: number, sampleCount: number): void {
    if (this.entries.length >= this.maxFrames) {
      const evicted = this.entries.shift();
      evicted?.pcm.fill(0);
    }
    this.entries.push({
      pcm: pcm.slice(),
      startSample,
      sampleCount,
    });
  }

  /**
   * Returns copies of PCM frames starting strictly at or after
   * `Math.max(targetSample, floorSample)`. Any samples before `floorSample`
   * are guaranteed never to be returned.
   */
  sliceFromBoundary(targetSample: number, floorSample: number): Uint8Array[] {
    const boundary = Math.max(targetSample, floorSample);
    const out: Uint8Array[] = [];
    for (const entry of this.entries) {
      const entryEnd = entry.startSample + entry.sampleCount;
      if (entryEnd <= boundary) continue;
      if (entry.startSample >= boundary) {
        out.push(entry.pcm.slice());
      } else {
        const skipSamples = boundary - entry.startSample;
        const skipBytes = skipSamples * 2;
        if (skipBytes < entry.pcm.byteLength) {
          out.push(entry.pcm.slice(skipBytes));
        }
      }
    }
    return out;
  }

  /** Zeroes and discards every buffered frame immediately. */
  purge(): void {
    for (const entry of this.entries) {
      entry.pcm.fill(0);
    }
    this.entries = [];
  }
}

export interface ChimeResult {
  readonly played: boolean;
  readonly startedAtMs: number;
  readonly suppressUntilMs: number;
}

const CHIME_DURATION_MS = 95;
const CHIME_HANGOVER_MS = 250;

let sharedChimeCtx: AudioContext | null = null;

/**
 * Plays one short local recognition chime via Web Audio synthesis.
 * Fire-and-forget: never waits for playback to finish and never fetches external files.
 */
export function playHotwordChime(nowMs = Date.now()): ChimeResult {
  const suppressUntilMs = nowMs + CHIME_DURATION_MS + CHIME_HANGOVER_MS;
  if (typeof AudioContext === 'undefined') {
    return { played: false, startedAtMs: nowMs, suppressUntilMs };
  }
  try {
    if (!sharedChimeCtx || sharedChimeCtx.state === 'closed') {
      sharedChimeCtx = new AudioContext();
    }
    const ctx = sharedChimeCtx;
    if (ctx.state === 'suspended') {
      void ctx.resume().catch(() => undefined);
    }
    const t0 = ctx.currentTime;
    const osc = ctx.createOscillator();
    const gain = ctx.createGain();
    osc.type = 'sine';
    osc.frequency.setValueAtTime(659.25, t0); // E5
    osc.frequency.setValueAtTime(880, t0 + 0.045); // A5
    gain.gain.setValueAtTime(0.0001, t0);
    gain.gain.linearRampToValueAtTime(0.08, t0 + 0.01);
    gain.gain.exponentialRampToValueAtTime(0.0001, t0 + CHIME_DURATION_MS / 1000);
    osc.connect(gain);
    gain.connect(ctx.destination);
    osc.start(t0);
    osc.stop(t0 + CHIME_DURATION_MS / 1000 + 0.01);
    return { played: true, startedAtMs: nowMs, suppressUntilMs };
  } catch {
    return { played: false, startedAtMs: nowMs, suppressUntilMs };
  }
}

/**
 * Suppresses hotword detection while assistant playback is active (+ acoustic
 * hangover), while the local recognition chime is sounding, or during the
 * post-wake refractory window.
 */
export class HotwordSuppressionGate {
  private readonly playbackHangoverMs: number;
  private playbackActive = false;
  private playbackHangoverUntilMs = 0;
  private localReplayActive = false;
  private localReplayHangoverUntilMs = 0;
  private chimeSuppressUntilMs = 0;
  private refractoryUntilMs = 0;

  constructor(playbackHangoverMs = 400) {
    this.playbackHangoverMs = playbackHangoverMs;
  }

  setPlaybackActive(active: boolean, nowMs = Date.now()): void {
    if (active === this.playbackActive) return;
    this.playbackActive = active;
    if (!active) {
      this.playbackHangoverUntilMs = Math.max(
        this.playbackHangoverUntilMs,
        nowMs + this.playbackHangoverMs
      );
    }
  }

  /** Suppresses detection while local test replay is playing (+ acoustic tail). */
  setLocalReplayActive(active: boolean, nowMs = Date.now()): void {
    if (active === this.localReplayActive) return;
    this.localReplayActive = active;
    if (!active) {
      this.localReplayHangoverUntilMs = Math.max(
        this.localReplayHangoverUntilMs,
        nowMs + this.playbackHangoverMs
      );
    }
  }

  markChime(suppressUntilMs: number): void {
    this.chimeSuppressUntilMs = Math.max(this.chimeSuppressUntilMs, suppressUntilMs);
  }

  markWake(nowMs = Date.now(), refractoryMs = 600): void {
    this.refractoryUntilMs = Math.max(this.refractoryUntilMs, nowMs + refractoryMs);
  }

  isSuppressed(nowMs = Date.now()): boolean {
    return (
      this.playbackActive ||
      this.localReplayActive ||
      nowMs < this.playbackHangoverUntilMs ||
      nowMs < this.localReplayHangoverUntilMs ||
      nowMs < this.chimeSuppressUntilMs ||
      nowMs < this.refractoryUntilMs
    );
  }

  reset(): void {
    this.playbackActive = false;
    this.playbackHangoverUntilMs = 0;
    this.localReplayActive = false;
    this.localReplayHangoverUntilMs = 0;
    this.chimeSuppressUntilMs = 0;
    this.refractoryUntilMs = 0;
  }
}

const HOTWORD_FENCE_LOCK = 'scion-voice-hotword-exclusive';

/** Minimal subset of the standard Web Locks API (`navigator.locks`) for DI/testing. */
export interface HotwordLockManagerLike {
  request<T>(
    name: string,
    options: { ifAvailable?: boolean; mode?: 'exclusive' | 'shared' },
    callback: (lock: { name: string } | null) => Promise<T> | T
  ): Promise<T>;
}

/**
 * Cross-tab exclusive ownership fence for local hotword capture.
 *
 * Requires the Web Locks API (`navigator.locks.request(..., { ifAvailable: true })`)
 * so two visible tabs detecting the same spoken wake phrase in the same tick
 * cannot both win. Fails closed (`isSupported === false`, `tryAcquireExclusive()`
 * returns `false`) whenever exclusive lock support is unavailable rather than
 * falling back to racy BroadcastChannel-only claiming.
 */
export class HotwordTabFence {
  private readonly lockName: string;
  private readonly locks: HotwordLockManagerLike | null;
  private heldRelease: (() => void) | null = null;
  private attemptToken = 0;
  private disposed = false;

  constructor(
    _dedupeWindowMs = 1500,
    options: {
      readonly lockName?: string;
      readonly locks?: HotwordLockManagerLike | null;
    } = {}
  ) {
    this.lockName = options.lockName ?? HOTWORD_FENCE_LOCK;
    if (options.locks !== undefined) {
      this.locks = options.locks;
    } else if (
      typeof navigator !== 'undefined' &&
      navigator.locks &&
      typeof navigator.locks.request === 'function'
    ) {
      this.locks = navigator.locks;
    } else {
      this.locks = null;
    }
  }

  /** True only when an exclusive Web Locks provider is available. */
  get isSupported(): boolean {
    return this.locks !== null;
  }

  /** True while this tab currently holds the exclusive hotword capture lock. */
  get isHolding(): boolean {
    return this.heldRelease !== null;
  }

  /**
   * Acquires exclusive cross-tab ownership before starting Live capture.
   *
   * - Fails closed (`false`) if exclusive Web Locks support is unavailable or disposed.
   * - Requests an exclusive lock with `ifAvailable: true` and holds it until
   *   `release()` or `dispose()`. Concurrent callers across tabs get `false`.
   * - If `release()` or `dispose()` occurs while the lock request is in flight,
   *   any late grant immediately releases the lock and resolves `false`.
   */
  async tryAcquireExclusive(_nowMs = Date.now()): Promise<boolean> {
    if (this.disposed || !this.locks) return false;
    if (this.heldRelease !== null) return true;
    const token = ++this.attemptToken;

    return await new Promise<boolean>((resolveAcquire) => {
      let settled = false;
      const finish = (granted: boolean): void => {
        if (settled) return;
        settled = true;
        resolveAcquire(granted);
      };

      void this.locks!.request(this.lockName, { mode: 'exclusive', ifAvailable: true }, (lock) => {
        if (!lock) {
          finish(false);
          return;
        }
        // Guard against late grant arriving after release() or dispose().
        if (this.disposed || token !== this.attemptToken) {
          finish(false);
          return;
        }
        return new Promise<void>((releaseLock) => {
          this.heldRelease = () => {
            this.heldRelease = null;
            releaseLock();
          };
          finish(true);
        });
      }).catch(() => {
        finish(false);
      });
    });
  }

  /** Releases any held exclusive lock and invalidates any in-flight lock request. */
  release(): void {
    this.attemptToken++;
    const rel = this.heldRelease;
    this.heldRelease = null;
    rel?.();
  }

  dispose(): void {
    this.disposed = true;
    this.release();
  }
}

export interface SherpaWorkerConfig {
  readonly workerUrl: string;
  /** Maximum in-flight `process()` frames before treating a stalled worker as failed. */
  readonly maxPendingFrames?: number;
  /**
   * When true, frames arriving while a worker `reset()` is in flight are posted
   * behind the `{ reset }` message on the FIFO worker queue rather than dropped,
   * preserving exact window-relative sample alignment with zero dropped frames.
   */
  readonly queueDuringReset?: boolean;
}

const DEFAULT_MAX_PENDING_WORKER_FRAMES = 64;

/**
 * Web Worker adapter for sherpa-onnx KWS (used inside the isolated loopback
 * test shell; never embedded in production web/dist/client).
 *
 * Uses per-call sequence correlation so overlapping process() calls under
 * worker latency (>1 frame) never clobber or hang pending promises, bounds
 * pending promises so a stalled worker fails closed cleanly, and delivers any
 * wake arriving during overlap once with window-relative sample coordinates.
 */
export class SherpaWorkerHotwordDetector implements HotwordDetector {
  private readonly workerUrl: string;
  private readonly maxPendingFrames: number;
  private readonly queueDuringReset: boolean;
  private worker: Worker | null = null;
  private readyPromise: Promise<void> | null = null;
  private generation = 0;
  private nextSeq = 1;
  private phrase = 'Hey Scion';
  private pendingWake: HotwordDetection | null = null;
  private pendingResolvers = new Map<number, () => void>();
  private armedResolve: { gen: number; resolve: () => void } | null = null;
  private droppedSamples16k = 0;

  constructor(config: SherpaWorkerConfig) {
    this.workerUrl = config.workerUrl;
    this.maxPendingFrames = Math.max(
      1,
      config.maxPendingFrames ?? DEFAULT_MAX_PENDING_WORKER_FRAMES
    );
    this.queueDuringReset = config.queueDuringReset ?? false;
  }

  private mapMode(sensitivity: HotwordSensitivity): 'normal' | 'sensitive' | 'strict' {
    return sensitivity === 'standard' ? 'normal' : sensitivity;
  }

  private drainPendingResolvers(): void {
    const entries = Array.from(this.pendingResolvers.values());
    this.pendingResolvers.clear();
    for (const resolve of entries) resolve();
  }

  async init(config: HotwordDetectorConfig): Promise<void> {
    this.phrase = config.phrase;
    if (!this.worker) {
      if (typeof Worker === 'undefined') {
        throw new Error('Web Workers are unavailable in this browser.');
      }
      this.worker = new Worker(this.workerUrl);
      this.readyPromise = new Promise<void>((resolve, reject) => {
        if (!this.worker) {
          reject(new Error('Worker failed to initialize.'));
          return;
        }
        this.worker.onerror = () => {
          this.drainPendingResolvers();
          reject(new Error('Local hotword detector worker failed.'));
        };
        this.worker.onmessage = (event: MessageEvent) => {
          const data = event.data as {
            type?: string;
            generation?: number;
            seq?: number;
            samples?: number;
            phraseStartSample?: number;
            phraseEndSample?: number;
            message?: string;
          };
          if (data.type === 'ready') {
            resolve();
          } else if (data.type === 'error') {
            this.drainPendingResolvers();
            reject(new Error(data.message ?? 'Local hotword model failed to load.'));
          } else if (
            data.type === 'armed' &&
            this.armedResolve &&
            data.generation === this.armedResolve.gen
          ) {
            const done = this.armedResolve.resolve;
            this.armedResolve = null;
            done();
          } else if (data.type === 'wake' && data.generation === this.generation) {
            if (!this.pendingWake) {
              const sampleIndex =
                typeof data.samples === 'number' && Number.isFinite(data.samples)
                  ? Math.max(0, Math.round(data.samples))
                  : undefined;
              const phraseStartSample =
                typeof data.phraseStartSample === 'number' &&
                Number.isFinite(data.phraseStartSample)
                  ? Math.max(0, Math.round(data.phraseStartSample))
                  : undefined;
              const phraseEndSample =
                typeof data.phraseEndSample === 'number' && Number.isFinite(data.phraseEndSample)
                  ? Math.max(0, Math.round(data.phraseEndSample))
                  : undefined;
              this.pendingWake = {
                keyword: this.phrase,
                sampleClock: 'window_relative',
                sampleIndex,
                phraseStartSample,
                phraseEndSample,
              };
            }
          } else if (data.type === 'done' && data.generation === this.generation) {
            if (typeof data.seq === 'number') {
              const done = this.pendingResolvers.get(data.seq);
              if (done) {
                this.pendingResolvers.delete(data.seq);
                done();
              }
            } else {
              // Fallback for workers that do not echo seq: resolve oldest pending call.
              const first = this.pendingResolvers.entries().next();
              if (!first.done) {
                const [seq, done] = first.value;
                this.pendingResolvers.delete(seq);
                done();
              }
            }
          }
        };
      });
    }
    try {
      await this.readyPromise;
    } catch (err) {
      this.dispose();
      throw err;
    }
    await this.reset(config);
  }

  consumeDroppedSamples(): number {
    const n = this.droppedSamples16k;
    this.droppedSamples16k = 0;
    return n;
  }

  async reset(config: HotwordDetectorConfig): Promise<void> {
    this.phrase = config.phrase;
    if (!this.worker) return;
    this.generation++;
    this.pendingWake = null;
    this.droppedSamples16k = 0;
    this.drainPendingResolvers();
    if (this.armedResolve) {
      const prev = this.armedResolve.resolve;
      this.armedResolve = null;
      prev();
    }
    const targetGen = this.generation;
    await new Promise<void>((resolve) => {
      if (!this.worker) {
        resolve();
        return;
      }
      this.armedResolve = { gen: targetGen, resolve };
      this.worker.postMessage({ reset: this.mapMode(config.sensitivity), generation: targetGen });
    });
  }

  async process(samples16k: Float32Array): Promise<HotwordDetection | null> {
    if (!this.worker || samples16k.length === 0) return null;
    // Drop frames while a worker reset() / model reconfigure is in flight (unless
    // FIFO queuing behind `{ reset }` is enabled), and record the dropped sample
    // count so the controller fails closed on alignment.
    if (this.armedResolve !== null && !this.queueDuringReset) {
      this.droppedSamples16k += samples16k.length;
      return null;
    }
    if (this.pendingWake) {
      const hit = this.pendingWake;
      this.pendingWake = null;
      return hit;
    }
    if (this.pendingResolvers.size >= this.maxPendingFrames) {
      this.stop();
      throw new Error('Local hotword detector worker stalled.');
    }
    const seq = this.nextSeq++;
    const copy = new Float32Array(samples16k);
    await new Promise<void>((resolve) => {
      this.pendingResolvers.set(seq, resolve);
      this.worker?.postMessage(copy, [copy.buffer]);
      this.worker?.postMessage({ done: true, seq });
    });
    const hit = this.pendingWake;
    this.pendingWake = null;
    return hit;
  }

  stop(): void {
    this.generation++;
    this.pendingWake = null;
    this.drainPendingResolvers();
    if (this.armedResolve) {
      const prev = this.armedResolve.resolve;
      this.armedResolve = null;
      prev();
    }
    try {
      this.worker?.postMessage({ stop: true });
    } catch {
      // Ignore closed worker.
    }
  }

  dispose(): void {
    this.stop();
    try {
      this.worker?.terminate();
    } catch {
      // Ignore terminate error.
    }
    this.worker = null;
    this.readyPromise = null;
  }
}
