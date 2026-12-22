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
 * Deterministic synthetic PCM16 generators for offline voice tests. Segments
 * are described declaratively so the same script can drive the endpointer
 * vectors, the controller scenarios, and (by frame count) a Go replay.
 */

export const TEST_SAMPLE_RATE_HZ = 24000;
export const TEST_FRAME_SAMPLES = 480;
export const TEST_FRAME_MS = 20;

export type PcmSegment =
  | { readonly kind: 'tone'; readonly db: number; readonly ms: number; readonly hz?: number }
  | { readonly kind: 'silence'; readonly ms: number }
  | {
      readonly kind: 'noise';
      readonly seed: number;
      readonly db: number;
      readonly ms: number;
    }
  | {
      /** Speech-like amplitude-modulated tone, as heard through a speaker leak. */
      readonly kind: 'speechlike';
      readonly db: number;
      readonly ms: number;
      readonly hz?: number;
    };

function dbToRms(db: number): number {
  return Math.pow(10, db / 20);
}

function lcg(seed: number): () => number {
  let s = seed >>> 0 || 1;
  return () => {
    s = (Math.imul(s, 1664525) + 1013904223) >>> 0;
    return s / 0x100000000;
  };
}

/** Renders one segment to interleaved Int16 samples; `phase` carries across segments. */
export function renderSegment(seg: PcmSegment, startSample = 0): Int16Array {
  const n = Math.round((seg.ms * TEST_SAMPLE_RATE_HZ) / 1000);
  const out = new Int16Array(n);
  if (seg.kind === 'silence') return out;
  if (seg.kind === 'noise') {
    const rnd = lcg(seg.seed);
    // Uniform noise in [-a, a] has rms a/sqrt(3).
    const a = dbToRms(seg.db) * Math.sqrt(3);
    for (let i = 0; i < n; i++) out[i] = Math.round((rnd() * 2 - 1) * a * 32767);
    return out;
  }
  const hz = seg.hz ?? 440;
  const peak = dbToRms(seg.db) * Math.SQRT2;
  for (let i = 0; i < n; i++) {
    const t = (startSample + i) / TEST_SAMPLE_RATE_HZ;
    let env = 1;
    if (seg.kind === 'speechlike') {
      // Syllable-rate envelope within +-2 dB of the nominal level.
      env = 1 + 0.2 * Math.sin(2 * Math.PI * 4 * t);
    }
    out[i] = Math.round(Math.sin(2 * Math.PI * hz * t) * peak * env * 32767);
  }
  return out;
}

function toBytes(samples: Int16Array): Uint8Array {
  const out = new Uint8Array(samples.length * 2);
  const view = new DataView(out.buffer);
  for (let i = 0; i < samples.length; i++) view.setInt16(i * 2, samples[i], true);
  return out;
}

/** Sample-wise sum of two equal-length PCM16 buffers (saturating). */
export function mixPcm(a: Int16Array, b: Int16Array): Int16Array {
  const n = Math.max(a.length, b.length);
  const out = new Int16Array(n);
  for (let i = 0; i < n; i++) {
    out[i] = Math.max(-32768, Math.min(32767, (a[i] ?? 0) + (b[i] ?? 0)));
  }
  return out;
}

/** Renders a script to contiguous Int16 samples. */
export function renderScript(script: readonly PcmSegment[]): Int16Array {
  const parts: Int16Array[] = [];
  let at = 0;
  for (const seg of script) {
    const p = renderSegment(seg, at);
    parts.push(p);
    at += p.length;
  }
  const out = new Int16Array(at);
  let off = 0;
  for (const p of parts) {
    out.set(p, off);
    off += p.length;
  }
  return out;
}

/** Splits samples into 20 ms PCM16 little-endian frames (the tail is zero padded). */
export function toFrames(samples: Int16Array): Uint8Array[] {
  const frames: Uint8Array[] = [];
  for (let i = 0; i < samples.length; i += TEST_FRAME_SAMPLES) {
    const chunk = new Int16Array(TEST_FRAME_SAMPLES);
    chunk.set(samples.subarray(i, i + TEST_FRAME_SAMPLES));
    frames.push(toBytes(chunk));
  }
  return frames;
}

/** Frames for a declarative script. */
export function scriptFrames(script: readonly PcmSegment[]): Uint8Array[] {
  return toFrames(renderScript(script));
}

export const tone = (db: number, ms: number, hz = 440): PcmSegment => ({
  kind: 'tone',
  db,
  ms,
  hz,
});
export const silence = (ms: number): PcmSegment => ({ kind: 'silence', ms });
export const noise = (seed: number, db: number, ms: number): PcmSegment => ({
  kind: 'noise',
  seed,
  db,
  ms,
});
