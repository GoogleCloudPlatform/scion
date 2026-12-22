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
 * Pure, frame-clocked energy endpointer for hands-free turn detection.
 *
 * Input is PCM16 little-endian mono frames; every duration derives from the
 * number of samples seen, never from wall-clock time, so behaviour is fully
 * deterministic. No DOM, timers, or Date access. Display-only level metering
 * lives elsewhere; this module only decides segment boundaries.
 */

export interface EndpointerOptions {
  readonly sampleRateHz: number;
  /** Voiced density (>= 60% of the window) required to confirm speech start. */
  readonly startConfirmMs: number;
  /** Audio retained before the first voiced frame of a segment. */
  readonly prerollMs: number;
  /** Trailing silence that ends a segment. */
  readonly endSilenceMs: number;
  /** Segments with less voiced audio are flagged as too short. */
  readonly minVoicedMs: number;
  readonly warnMs: number;
  readonly stopMs: number;
  /** Speech must exceed the adaptive noise floor by this much. */
  readonly speechAboveFloorDb: number;
  /** Absolute minimum speech level in dBFS. */
  readonly absoluteMinDb: number;
  /** While assistant audio plays: confirmation window. */
  readonly playbackStartConfirmMs: number;
  /** While assistant audio plays: speech must exceed the tracked leakage by this much. */
  readonly playbackMarginDb: number;
  /** Playback-mode lingers this long after playback stops (tail reverb). */
  readonly playbackHangoverMs: number;
  /** At the start of playback, speech cannot start while leakage is measured. */
  readonly playbackCalibrationMs: number;
  /** Initial ambient-level estimate window; audio is buffered, not dropped, meanwhile. */
  readonly ambientCalibrationMs: number;
}

export const DEFAULT_ENDPOINTER_OPTIONS: EndpointerOptions = Object.freeze({
  sampleRateHz: 24000,
  startConfirmMs: 200,
  prerollMs: 400,
  endSilenceMs: 1200,
  minVoicedMs: 300,
  warnMs: 90_000,
  stopMs: 110_000,
  speechAboveFloorDb: 12,
  absoluteMinDb: -45,
  playbackStartConfirmMs: 400,
  playbackMarginDb: 6,
  playbackHangoverMs: 300,
  playbackCalibrationMs: 500,
  ambientCalibrationMs: 500,
});

export type EndpointerEvent =
  | {
      readonly type: 'speech_start';
      /** Sample offset (from the first frame ever pushed) of the first included frame. */
      readonly startSample: number;
      /** Frames of the segment so far, including pre-roll and the current frame. */
      readonly frames: readonly Uint8Array[];
      /** True when playback-aware thresholds were in effect at confirmation. */
      readonly duringPlayback: boolean;
    }
  | {
      readonly type: 'speech_end';
      readonly endSample: number;
      readonly voicedMs: number;
      /** Longest silence run inside the segment before the ending silence, in ms. */
      readonly longestInteriorSilenceMs: number;
      /** True when the segment is shorter than `minVoicedMs` and should be dropped locally. */
      readonly tooShort: boolean;
    }
  | { readonly type: 'long_warning'; readonly atSample: number }
  | { readonly type: 'too_long'; readonly atSample: number };

const INITIAL_FLOOR_DB = -60;
/** Quantile of calibration frame levels taken as ambient (tolerates speech inside the window). */
const CALIBRATION_QUANTILE = 0.2;
const MIN_CALIBRATION_FRAMES = 5;
/** P80-P20 level spread above which the calibration window is taken to contain speech. */
const SPEECH_SPREAD_DB = 4;

/** Ambient estimate of a sorted level window, or null when its spread says speech is present. */
function ambientFromLevels(sorted: readonly number[]): number | null {
  const at = (p: number) => sorted[Math.floor((sorted.length - 1) * p)];
  if (at(0.8) - at(0.2) > SPEECH_SPREAD_DB) return null;
  const level = at(CALIBRATION_QUANTILE);
  // Steady sound louder than any plausible quiet-room ambient is treated as speech, not baseline.
  if (level > MAX_FLOOR_DB) return null;
  return Math.max(level, INITIAL_FLOOR_DB);
}
/** Steady levels above this are never taken as ambient, so loud immediate speech cannot become the floor. */
const MAX_FLOOR_DB = -36;
/** Upward floor drift is slew-limited so quiet speech cannot pull the floor up. */
const FLOOR_RISE_DB_PER_SEC = 1;
/** Downward floor decay: fraction of the gap closed per 20 ms frame. */
const FLOOR_FALL_ALPHA_20MS = 0.02;
const LEAK_DECAY_DB_PER_FRAME = 0.04;
const MIN_DB = -120;

/** RMS level of PCM16 little-endian samples in dBFS. */
export function frameLevelDb(pcm: Uint8Array): number {
  const n = pcm.byteLength >> 1;
  if (n === 0) return MIN_DB;
  const view = new DataView(pcm.buffer, pcm.byteOffset, n * 2);
  let sum = 0;
  for (let i = 0; i < n; i++) {
    const v = view.getInt16(i * 2, true) / 32768;
    sum += v * v;
  }
  const rms = Math.sqrt(sum / n);
  return rms <= 1e-6 ? MIN_DB : Math.max(MIN_DB, 20 * Math.log10(rms));
}

export class VoiceEndpointer {
  private readonly opts: EndpointerOptions;
  private samples = 0;
  private floorDb: number | null = null;
  private ring: Array<{ pcm: Uint8Array; voiced: boolean; startSample: number }> = [];
  private window: boolean[] = [];

  private calibrated = false;
  private floorKnown = false;
  private ambientWindow: number[] = [];
  private calibrationFrames: Uint8Array[] = [];
  private calibrationLevels: number[] = [];
  private calibrationStartSample = 0;

  private open = false;
  private segmentStartSample = 0;
  private voicedSamples = 0;
  private silenceSamples = 0;
  private interiorSilenceSamples = 0;
  private segmentSamples = 0;
  private warned = false;
  private stopped = false;

  private playbackActive = false;
  private playbackSinceSample = 0;
  private playbackHangoverUntilSample = -1;
  private leakDb: number | null = null;

  constructor(options: Partial<EndpointerOptions> = {}) {
    this.opts = { ...DEFAULT_ENDPOINTER_OPTIONS, ...options };
  }

  get isOpen(): boolean {
    return this.open;
  }

  /** True once the segment has been stopped for length; the endpointer then ignores audio. */
  get isStopped(): boolean {
    return this.stopped;
  }

  /** Milliseconds of trailing silence in the open segment (0 when not open or voiced). */
  get trailingSilenceMs(): number {
    return this.open ? this.toMs(this.silenceSamples) : 0;
  }

  get currentVoicedMs(): number {
    return this.open ? this.toMs(this.voicedSamples) : 0;
  }

  get currentSegmentMs(): number {
    return this.open ? this.toMs(this.segmentSamples) : 0;
  }

  get minVoicedMs(): number {
    return this.opts.minVoicedMs;
  }

  /** Informs the endpointer whether assistant audio is playing (enables echo-aware thresholds). */
  setPlaybackActive(active: boolean): void {
    if (active === this.playbackActive) return;
    this.playbackActive = active;
    if (active) {
      this.playbackSinceSample = this.samples;
      this.leakDb = null;
      this.playbackHangoverUntilSample = -1;
    } else {
      this.playbackHangoverUntilSample =
        this.samples + Math.round((this.opts.playbackHangoverMs * this.opts.sampleRateHz) / 1000);
    }
  }

  /**
   * Finishes a calibration that is still buffering audio and returns the resulting events
   * (a `speech_start` carrying every buffered frame), so an explicit Finish can classify it.
   */
  flush(): EndpointerEvent[] {
    const events: EndpointerEvent[] = [];
    if (this.stopped || this.calibrationFrames.length === 0) return events;
    this.finishCalibration(events);
    return events;
  }

  /** Abandons any open segment without emitting an event and re-arms detection. */
  reset(): void {
    this.open = false;
    this.voicedSamples = 0;
    this.silenceSamples = 0;
    this.interiorSilenceSamples = 0;
    this.segmentSamples = 0;
    this.warned = false;
    this.window = [];
    this.ring = [];
  }

  private toMs(samples: number): number {
    return (samples * 1000) / this.opts.sampleRateHz;
  }

  private inPlaybackMode(): boolean {
    return this.playbackActive || this.samples < this.playbackHangoverUntilSample;
  }

  private threshold(): number {
    const floor = this.floorDb ?? INITIAL_FLOOR_DB;
    const base = Math.max(floor + this.opts.speechAboveFloorDb, this.opts.absoluteMinDb);
    if (this.inPlaybackMode() && this.leakDb !== null) {
      return Math.max(base, this.leakDb + this.opts.playbackMarginDb);
    }
    return base;
  }

  push(pcm: Uint8Array): EndpointerEvent[] {
    const events: EndpointerEvent[] = [];
    if (this.stopped) return events;
    const frameSamples = pcm.byteLength >> 1;
    if (frameSamples === 0) return events;

    // Estimate the ambient level from the first frames; audio is held back (not discarded)
    // and replayed with the estimate in place so immediate speech keeps its first word.
    if (!this.calibrated && !this.inPlaybackMode()) {
      if (this.calibrationFrames.length === 0) this.calibrationStartSample = this.samples;
      this.calibrationFrames.push(pcm.slice());
      this.calibrationLevels.push(frameLevelDb(pcm));
      this.samples += frameSamples;
      const needSamples = (this.opts.ambientCalibrationMs * this.opts.sampleRateHz) / 1000;
      if (this.samples - this.calibrationStartSample >= needSamples) {
        this.finishCalibration(events);
      }
      return events;
    }
    if (this.calibrationFrames.length > 0) {
      // Playback began mid-calibration: replay what was heard before it started.
      this.finishCalibration(events);
    }
    this.processFrame(pcm, events, false);
    return events;
  }

  private finishCalibration(events: EndpointerEvent[]): void {
    const levels = [...this.calibrationLevels].sort((a, b) => a - b);
    const frames = this.calibrationFrames;
    const end = this.samples;
    this.samples = this.calibrationStartSample;
    this.calibrationFrames = [];
    this.calibrationLevels = [];
    if (levels.length >= MIN_CALIBRATION_FRAMES) {
      const steady = ambientFromLevels(levels);
      // A wide spread means speech is already in the window: the ambient level is unknown, so
      // keep the conservative default floor until a later quiet window reveals it.
      if (steady !== null) {
        this.floorDb = steady;
        this.floorKnown = true;
      } else {
        this.floorDb ??= INITIAL_FLOOR_DB;
      }
      this.calibrated = true;
    } else {
      this.floorDb ??= INITIAL_FLOOR_DB;
    }
    // A segment opened during replay reports its frames up to the frame that confirmed it;
    // the caller only appends live frames after the event, so extend it to the end of replay.
    let openedAt = -1;
    for (let i = 0; i < frames.length && !this.stopped; i++) {
      const before = events.length;
      this.processFrame(frames[i], events, true);
      if (openedAt < 0 && events.slice(before).some((e) => e.type === 'speech_start')) {
        openedAt = i;
      }
    }
    if (openedAt >= 0 && openedAt < frames.length - 1) {
      const idx = events.findIndex((e) => e.type === 'speech_start');
      const ev = events[idx];
      if (ev.type === 'speech_start') {
        events[idx] = { ...ev, frames: [...ev.frames, ...frames.slice(openedAt + 1)] };
      }
    }
    this.samples = Math.max(this.samples, end);
  }

  private processFrame(pcm: Uint8Array, events: EndpointerEvent[], replay: boolean): void {
    const frameSamples = pcm.byteLength >> 1;
    const frameStart = this.samples;
    this.samples += frameSamples;
    const db = frameLevelDb(pcm);
    const playbackMode = !replay && this.inPlaybackMode();
    const calibrating =
      !replay &&
      this.playbackActive &&
      this.samples - this.playbackSinceSample <
        (this.opts.playbackCalibrationMs * this.opts.sampleRateHz) / 1000;

    this.floorDb ??= INITIAL_FLOOR_DB;
    const threshold = this.threshold();
    const voiced = db > threshold && !calibrating;

    // Track the quiet floor and the playback leakage level while no segment is open.
    if (!this.floorKnown) {
      this.observeAmbient(db, frameSamples, playbackMode);
    }
    if (!this.open) {
      if (playbackMode) {
        if (this.leakDb === null) {
          this.leakDb = db;
        } else if (calibrating || db <= this.leakDb + this.opts.playbackMarginDb) {
          this.leakDb = Math.max(db, this.leakDb - LEAK_DECAY_DB_PER_FRAME);
        } else {
          this.leakDb = this.leakDb - LEAK_DECAY_DB_PER_FRAME;
        }
      } else if (!voiced) {
        this.adaptFloor(db, frameSamples);
      }
    }

    if (!this.open) {
      this.ring.push({ pcm: pcm.slice(), voiced, startSample: frameStart });
      const maxRing = Math.ceil(
        ((this.opts.prerollMs + this.opts.playbackStartConfirmMs) * this.opts.sampleRateHz) /
          1000 /
          frameSamples
      );
      while (this.ring.length > maxRing) this.ring.shift();
      this.window.push(voiced);
      const confirmMs = playbackMode ? this.opts.playbackStartConfirmMs : this.opts.startConfirmMs;
      const windowFrames = Math.max(
        1,
        Math.round((confirmMs * this.opts.sampleRateHz) / 1000 / frameSamples)
      );
      while (this.window.length > windowFrames) this.window.shift();
      const voicedCount = this.window.filter(Boolean).length;
      if (
        voiced &&
        this.window.length >= windowFrames &&
        voicedCount >= Math.ceil(windowFrames * 0.6)
      ) {
        // First voiced frame inside the confirmation window anchors the pre-roll.
        const windowStartIdx = this.ring.length - this.window.length;
        const firstVoicedIdx = windowStartIdx + this.window.indexOf(true);
        const prerollFrames = Math.round(
          (this.opts.prerollMs * this.opts.sampleRateHz) / 1000 / frameSamples
        );
        const fromIdx = Math.max(0, firstVoicedIdx - prerollFrames);
        const frames = this.ring.slice(fromIdx).map((f) => f.pcm);
        const startSample = this.ring[fromIdx].startSample;
        this.open = true;
        this.segmentStartSample = startSample;
        this.segmentSamples = this.samples - startSample;
        this.voicedSamples = this.ring.slice(fromIdx).filter((f) => f.voiced).length * frameSamples;
        this.silenceSamples = 0;
        this.interiorSilenceSamples = 0;
        this.warned = false;
        this.ring = [];
        this.window = [];
        events.push({ type: 'speech_start', startSample, frames, duringPlayback: playbackMode });
        this.checkLength(events);
      }
      return;
    }

    // Open segment.
    this.segmentSamples = this.samples - this.segmentStartSample;
    if (voiced) {
      this.voicedSamples += frameSamples;
      this.interiorSilenceSamples = Math.max(this.interiorSilenceSamples, this.silenceSamples);
      this.silenceSamples = 0;
    } else {
      this.silenceSamples += frameSamples;
    }
    if (this.checkLength(events)) return;
    if (this.toMs(this.silenceSamples) >= this.opts.endSilenceMs) {
      const voicedMs = this.toMs(this.voicedSamples);
      events.push({
        type: 'speech_end',
        endSample: this.samples,
        voicedMs,
        longestInteriorSilenceMs: this.toMs(this.interiorSilenceSamples),
        tooShort: voicedMs < this.opts.minVoicedMs,
      });
      this.reset();
    }
  }

  /**
   * While the ambient level is unknown, learns it from the first steady window, even inside an
   * open segment, so steady noise that was mistaken for speech can still end.
   */
  private observeAmbient(db: number, frameSamples: number, playbackMode: boolean): void {
    if (playbackMode) {
      this.ambientWindow = [];
      return;
    }
    this.ambientWindow.push(db);
    const need = Math.round(
      (this.opts.ambientCalibrationMs * this.opts.sampleRateHz) / 1000 / frameSamples
    );
    if (this.ambientWindow.length < need) return;
    const steady = ambientFromLevels([...this.ambientWindow].sort((a, b) => a - b));
    this.ambientWindow.shift();
    if (steady !== null) {
      this.floorDb = steady;
      this.floorKnown = true;
      this.ambientWindow = [];
    }
  }

  /**
   * Follows steady ambient changes using only unvoiced, non-playback frames: falls
   * moderately fast, rises slowly and never above `MAX_FLOOR_DB`.
   */
  private adaptFloor(db: number, frameSamples: number): void {
    const floor = this.floorDb ?? INITIAL_FLOOR_DB;
    const frames20ms = frameSamples / this.opts.sampleRateHz / 0.02;
    if (db < floor) {
      const alpha = 1 - Math.pow(1 - FLOOR_FALL_ALPHA_20MS, frames20ms);
      this.floorDb = Math.max(INITIAL_FLOOR_DB, floor + (db - floor) * alpha);
    } else {
      const rise = FLOOR_RISE_DB_PER_SEC * (frameSamples / this.opts.sampleRateHz);
      this.floorDb = Math.min(MAX_FLOOR_DB, floor + Math.min(db - floor, rise));
    }
  }

  /** Emits long-segment events; returns true when the segment was stopped. */
  private checkLength(events: EndpointerEvent[]): boolean {
    const ms = this.toMs(this.segmentSamples);
    if (!this.warned && ms >= this.opts.warnMs) {
      this.warned = true;
      events.push({ type: 'long_warning', atSample: this.samples });
    }
    if (ms >= this.opts.stopMs) {
      events.push({ type: 'too_long', atSample: this.samples });
      this.stopped = true;
      this.open = false;
      return true;
    }
    return false;
  }
}
