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
 * Browser-local microphone input meter.
 *
 * Observes the already-active capture track and the converted PCM16 frames that
 * leave the capture worklet. Everything here is local: nothing is sent to the
 * Hub, logged remotely or added to the voice protocol, and it never gates,
 * delays or alters sending. Readouts carry numbers and enums only (no audio).
 */

export type VoiceInputStatus =
  | 'warming'
  | 'no_frames'
  | 'muted'
  | 'ended'
  | 'exact_zero'
  | 'quiet'
  | 'active';

/** Minimal MediaStreamTrack surface the meter observes. */
export interface VoiceMeterTrack {
  readonly label?: string;
  readonly muted?: boolean;
  readonly readyState?: string;
}

/** Brief window after capture start (e.g. Bluetooth initialisation) with no warnings. */
export const INPUT_WARMUP_MS = 750;
/** Converted PCM must be exactly zero for this long (after warm-up) to report exact_zero. */
export const INPUT_EXACT_ZERO_SUSTAIN_MS = 500;
/** Window used to classify status, so pauses between words do not flicker. */
export const INPUT_STATUS_WINDOW_MS = 1500;
/** Window used for the visible level bucket. */
export const INPUT_LEVEL_WINDOW_MS = 100;
/** Converted peaks below this fraction of full scale (about -34 dBFS) are `quiet`. */
/** No converted frame for this long (after warm-up) means frames stopped arriving. */
export const INPUT_FRAME_STALE_MS = 500;
export const INPUT_QUIET_PEAK = 0.02;
/** Upper bound (exclusive) for each level bucket 1..3; bucket 4 is anything louder. */
const BUCKET_LIMITS = [INPUT_QUIET_PEAK, 0.1, 0.4] as const;
export const INPUT_LEVEL_MAX_BUCKET = 4;
/** Cadence of the mic-glyph level refresh (and decay) tick. */
export const INPUT_METER_REFRESH_MS = 50;
/**
 * Displayed level falls at most this much per refresh tick (quick rise, bounded fall):
 * full scale reaches zero in 4 ticks (200 ms). With the 50 ms fill transition and the
 * 100 ms level window the visible full-to-silence time stays within about 350 ms.
 */
export const INPUT_LEVEL_FALL_PER_TICK = 0.25;
/** Displayed level is quantised to this many steps so the UI only updates on visible change. */
export const INPUT_LEVEL_STEPS = 20;
/** Fill transition of the mic glyph capsule; one refresh tick so it never double-smooths. */
export const INPUT_FILL_TRANSITION_MS = INPUT_METER_REFRESH_MS;
const LEVEL_FLOOR_DBFS = -50;

/** Peak absolute sample of little-endian PCM16 as a 0..1 fraction of full scale. */
export function pcm16Peak(pcm: Uint8Array): number {
  const view = new DataView(pcm.buffer, pcm.byteOffset, pcm.byteLength - (pcm.byteLength % 2));
  let peak = 0;
  for (let i = 0; i + 1 < view.byteLength; i += 2) {
    const v = Math.abs(view.getInt16(i, true));
    if (v > peak) peak = v;
  }
  return Math.min(1, peak / 32768);
}

/** Bucket 0 means exact zero; 1 is nonzero but quiet; 4 is loudest. */
export function levelBucket(peak: number): number {
  if (!(peak > 0)) return 0;
  for (let i = 0; i < BUCKET_LIMITS.length; i++) {
    if (peak < BUCKET_LIMITS[i]) return i + 1;
  }
  return INPUT_LEVEL_MAX_BUCKET;
}

/**
 * Maps a 0..1 peak to a 0..1 display level on a dBFS scale (-50 dBFS and below is 0
 * unless the peak is nonzero, which always lights at least one step so quiet is not zero).
 */
export function levelFraction(peak: number): number {
  if (!(peak > 0)) return 0;
  const db = 20 * Math.log10(Math.min(1, peak));
  const f = (db - LEVEL_FLOOR_DBFS) / -LEVEL_FLOOR_DBFS;
  return Math.max(1 / INPUT_LEVEL_STEPS, Math.min(1, f));
}

/** Quick rise, slower fall, quantised to INPUT_LEVEL_STEPS. */
export function smoothLevel(prev: number, target: number): number {
  const next = target >= prev ? target : Math.max(target, prev - INPUT_LEVEL_FALL_PER_TICK);
  return Math.round(next * INPUT_LEVEL_STEPS) / INPUT_LEVEL_STEPS;
}

/** Content-free local snapshot (UI state and diagnostics readback). */
export interface VoiceInputMeterView {
  readonly status: VoiceInputStatus;
  /** 0..4 bucketed converted-PCM level over a short recent window. */
  readonly bucket: number;
  /** Unsmoothed 0..1 display level of the converted PCM over a short window. */
  readonly level: number;
  /** Local selected device label from the active track; null when blank. */
  readonly deviceLabel: string | null;
  /** True during the capture warm-up window, when warnings are suppressed. */
  readonly warmingUp: boolean;
}

export interface VoiceInputDiagnostics extends VoiceInputMeterView {
  /** Converted PCM16 frames seen since capture start. */
  readonly frames: number;
  /** Peak of converted PCM16 over the status window (0..1). */
  readonly convertedPeak: number;
  readonly convertedExactZero: boolean;
  /** Pre-conversion source peak over the status window (0..1); null when unreported. */
  readonly sourcePeak: number | null;
  readonly sourceExactZero: boolean | null;
  readonly trackMuted: boolean;
  readonly trackEnded: boolean;
}

interface Sample {
  readonly t: number;
  readonly converted: number;
  readonly source: number | null;
}

export class VoiceInputMeter {
  private track: VoiceMeterTrack | null = null;
  private startedAt = 0;
  private running = false;
  private frames = 0;
  private samples: Sample[] = [];
  /** Start of the current run of exact-zero converted frames (or capture start). */
  private zeroSince = 0;
  private lastFrameAt = 0;

  constructor(private readonly now: () => number = () => Date.now()) {}

  get isRunning(): boolean {
    return this.running;
  }

  start(track: VoiceMeterTrack | null): void {
    this.track = track;
    this.startedAt = this.now();
    this.zeroSince = this.startedAt;
    this.lastFrameAt = 0;
    this.frames = 0;
    this.samples = [];
    this.running = true;
  }

  /** Records one converted PCM16 frame and, when reported, its pre-conversion source peak. */
  onFrame(pcm: Uint8Array, sourcePeak?: number): void {
    if (!this.running) return;
    const t = this.now();
    const converted = pcm16Peak(pcm);
    this.frames++;
    this.lastFrameAt = t;
    if (converted > 0) this.zeroSince = t;
    else if (this.frames === 1) this.zeroSince = this.startedAt;
    this.samples.push({
      t,
      converted,
      source: typeof sourcePeak === 'number' && Number.isFinite(sourcePeak) ? sourcePeak : null,
    });
    this.prune(t);
  }

  /** Clears all levels and warnings immediately. */
  stop(): void {
    this.running = false;
    this.track = null;
    this.frames = 0;
    this.samples = [];
  }

  diagnostics(): VoiceInputDiagnostics | null {
    if (!this.running) return null;
    const t = this.now();
    this.prune(t);
    const statusSamples = this.samples;
    const levelSamples = statusSamples.filter((s) => t - s.t <= INPUT_LEVEL_WINDOW_MS);
    const convertedPeak = maxOf(statusSamples.map((s) => s.converted));
    const sources = statusSamples.map((s) => s.source).filter((v): v is number => v !== null);
    const sourcePeak = sources.length > 0 ? maxOf(sources) : null;
    const trackMuted = this.track?.muted === true;
    const trackEnded = this.track?.readyState === 'ended';
    const label = (this.track?.label ?? '').trim();
    const recentPeak = maxOf(levelSamples.map((s) => s.converted));
    const bucket = levelBucket(recentPeak);
    const fresh = this.frames > 0 && t - this.lastFrameAt < INPUT_FRAME_STALE_MS;
    const convertedExactZero = fresh && convertedPeak === 0;

    return {
      status: this.classify(t, trackMuted, trackEnded, convertedPeak),
      bucket,
      level: levelFraction(recentPeak),
      deviceLabel: label === '' ? null : label,
      warmingUp: t - this.startedAt < INPUT_WARMUP_MS,
      frames: this.frames,
      convertedPeak,
      convertedExactZero,
      sourcePeak,
      sourceExactZero: sourcePeak === null ? null : sourcePeak === 0,
      trackMuted,
      trackEnded,
    };
  }

  view(): VoiceInputMeterView | null {
    const d = this.diagnostics();
    return d
      ? {
          status: d.status,
          bucket: d.bucket,
          level: d.level,
          deviceLabel: d.deviceLabel,
          warmingUp: d.warmingUp,
        }
      : null;
  }

  private classify(
    t: number,
    muted: boolean,
    ended: boolean,
    convertedPeak: number
  ): VoiceInputStatus {
    if (ended) return 'ended';
    if (muted) return 'muted';
    const fresh = this.frames > 0 && t - this.lastFrameAt < INPUT_FRAME_STALE_MS;
    if (fresh && convertedPeak > 0) return convertedPeak < INPUT_QUIET_PEAK ? 'quiet' : 'active';
    if (t - this.startedAt < INPUT_WARMUP_MS) return 'warming';
    // Frames stopped (or never started): not a zero signal, so never exact_zero.
    if (!fresh) return 'no_frames';
    // Zero-only window after warm-up; zeros are never labelled quiet.
    return t - this.zeroSince >= INPUT_EXACT_ZERO_SUSTAIN_MS ? 'exact_zero' : 'warming';
  }

  private prune(t: number): void {
    const cutoff = t - INPUT_STATUS_WINDOW_MS;
    let drop = 0;
    while (drop < this.samples.length && this.samples[drop].t < cutoff) drop++;
    if (drop > 0) this.samples.splice(0, drop);
  }
}

function maxOf(values: number[]): number {
  let m = 0;
  for (const v of values) if (v > m) m = v;
  return m;
}

/** Visible, accessible status text. Low level is never called "silent". */
export const VOICE_INPUT_STATUS_LABELS: Record<VoiceInputStatus, string> = {
  warming: 'Starting microphone',
  no_frames: 'No audio reaching capture',
  muted: 'Microphone muted',
  ended: 'Microphone disconnected',
  exact_zero: 'No input detected',
  quiet: 'Low input level',
  active: 'Input detected',
};

/**
 * Accessible status text for a meter view. Empty during warm-up (no warning yet) so
 * assistive tech hears nothing until the status is meaningful; it changes only when
 * the status changes, never per level update.
 */
export function inputStatusText(view: { status: VoiceInputStatus; warmingUp: boolean }): string {
  const definitive = view.status === 'muted' || view.status === 'ended';
  if (view.status === 'warming' || (view.warmingUp && !definitive)) return '';
  return VOICE_INPUT_STATUS_LABELS[view.status];
}
