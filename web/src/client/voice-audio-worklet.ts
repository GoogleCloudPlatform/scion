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
 * Same-origin bundled AudioWorklet module (built as assets/voice-audio-worklet.js).
 *
 * Registers two processors:
 * 1. `scion-voice-capture`: resamples device mono Float32 input to the negotiated
 *    PCM16 sample rate and posts exact `samplesPerFrame` transferable ArrayBuffers.
 * 2. `scion-voice-playback`: maintains a bounded PCM16 -> Float32 ring buffer with
 *    immediate generation-fenced flush (silence within one 128-sample render quantum)
 *    and posts `{ type: 'rendered', generation, seq, queueDepth, consumed, nonzero, isCue }`
 *    notifications for playback.ack and content-free PCM frame counters, plus a
 *    payload-free `{ type: 'underrun', generation }` when the queue runs dry after audio was playing.
 */

// Minimal AudioWorkletGlobalScope declarations so this module typechecks cleanly
// under the shared browser tsconfig without pulling worker-only lib conflicts.
declare const sampleRate: number;

declare abstract class AudioWorkletProcessor {
  readonly port: MessagePort;
  constructor(options?: AudioWorkletNodeOptions);
  abstract process(
    inputs: Float32Array[][],
    outputs: Float32Array[][],
    parameters: Record<string, Float32Array>
  ): boolean;
}

declare function registerProcessor(
  name: string,
  processorCtor: new (options?: AudioWorkletNodeOptions) => AudioWorkletProcessor
): void;

const MAX_PLAYBACK_QUEUE_FRAMES = 128; // MaxCreditWindowFrames (64) * 2

interface CaptureOptions {
  targetSampleRateHz?: number;
  samplesPerFrame?: number;
}

class ScionVoiceCaptureProcessor extends AudioWorkletProcessor {
  private targetSampleRateHz: number;
  private samplesPerFrame: number;
  private active = true;
  private outBuffer: Int16Array;
  private outOffset = 0;
  private fracPos = 0;
  private lastSample = 0;
  // Peak absolute device sample (pre-conversion) since the last posted frame.
  private sourcePeak = 0;

  constructor(options?: AudioWorkletNodeOptions) {
    super(options);
    const opts = (options?.processorOptions ?? {}) as CaptureOptions;
    this.targetSampleRateHz = opts.targetSampleRateHz ?? 24000;
    this.samplesPerFrame = opts.samplesPerFrame ?? 480;
    this.outBuffer = new Int16Array(this.samplesPerFrame);

    this.port.onmessage = (event: MessageEvent) => {
      const data = event.data as {
        type?: string;
        targetSampleRateHz?: number;
        samplesPerFrame?: number;
      };
      if (!data) return;
      if (data.type === 'stop') {
        this.active = false;
        this.outOffset = 0;
      } else if (data.type === 'configure') {
        if (data.targetSampleRateHz) this.targetSampleRateHz = data.targetSampleRateHz;
        if (data.samplesPerFrame && data.samplesPerFrame !== this.samplesPerFrame) {
          this.samplesPerFrame = data.samplesPerFrame;
          this.outBuffer = new Int16Array(this.samplesPerFrame);
          this.outOffset = 0;
        }
      }
    };
  }

  override process(inputs: Float32Array[][]): boolean {
    if (!this.active) return false;
    const channel = inputs[0]?.[0];
    if (!channel || channel.length === 0) return true;

    for (let i = 0; i < channel.length; i++) {
      const a = Math.abs(channel[i]);
      if (a > this.sourcePeak) this.sourcePeak = a;
    }

    const ratio = sampleRate / this.targetSampleRateHz;
    let pos = this.fracPos;

    while (pos < channel.length) {
      const idx = Math.floor(pos);
      const frac = pos - idx;
      const s0 = idx === 0 && pos < 1 ? this.lastSample : channel[idx];
      const s1 = idx + 1 < channel.length ? channel[idx + 1] : channel[channel.length - 1];
      const sample = s0 + (s1 - s0) * frac;
      const clamped = Math.max(-1, Math.min(1, sample));
      this.outBuffer[this.outOffset++] =
        clamped < 0 ? Math.round(clamped * 32768) : Math.round(clamped * 32767);

      if (this.outOffset >= this.samplesPerFrame) {
        const chunk = this.outBuffer.buffer;
        // sourcePeak is a local-only level for the input meter (never sent to the Hub).
        this.port.postMessage({ type: 'pcm', pcm: chunk, sourcePeak: this.sourcePeak }, [chunk]);
        this.sourcePeak = 0;
        this.outBuffer = new Int16Array(this.samplesPerFrame);
        this.outOffset = 0;
      }

      pos += ratio;
    }

    this.fracPos = pos - channel.length;
    this.lastSample = channel[channel.length - 1];
    return true;
  }
}

interface QueuedPlaybackFrame {
  generation: number;
  seq: number;
  samples: Float32Array;
  offset: number;
  isCue: boolean;
  nonzeroWritten: boolean;
}

class ScionVoicePlaybackProcessor extends AudioWorkletProcessor {
  private sourceSampleRateHz = 24000;
  private minGeneration = 1;
  private queue: QueuedPlaybackFrame[] = [];
  // True once audible samples were rendered since the last flush or starvation.
  // Startup (nothing rendered yet) and flushed/interrupted playback never report.
  private rendering = false;
  // Generation of the most recently rendered frame; tags underrun signals so the
  // controller can drop ones that arrive after a newer generation started.
  private lastRenderedGeneration = 0;
  // Silent samples counted since the queue ran dry mid-stream; null when no gap is open.
  // Posted as a payload-free `gap` (duration only) once audio resumes. Flush discards it.
  private gapSamples: number | null = null;
  // Cumulative count of frames dropped by the bounded-queue overflow guard.
  private queueDrops = 0;

  constructor(options?: AudioWorkletNodeOptions) {
    super(options);
    const opts = (options?.processorOptions ?? {}) as { sourceSampleRateHz?: number };
    if (opts.sourceSampleRateHz) {
      this.sourceSampleRateHz = opts.sourceSampleRateHz;
    }

    this.port.onmessage = (event: MessageEvent) => {
      const msg = event.data as
        | {
            type: 'frame';
            generation: number;
            seq: number;
            pcm: ArrayBuffer;
            sourceSampleRateHz?: number;
            isCue?: boolean;
          }
        | { type: 'flush'; minGeneration: number }
        | { type: 'reset' };
      if (!msg) return;

      if (msg.type === 'reset') {
        this.minGeneration = 1;
        this.queue = [];
        this.rendering = false;
        this.gapSamples = null;
        this.lastRenderedGeneration = 0;
        return;
      }

      if (msg.type === 'flush') {
        if (msg.minGeneration > this.minGeneration) {
          this.minGeneration = msg.minGeneration;
        }
        this.queue = [];
        this.rendering = false;
        this.gapSamples = null;
        this.lastRenderedGeneration = 0;
        return;
      }

      if (msg.type === 'frame') {
        if (msg.generation < this.minGeneration) return;
        if (msg.sourceSampleRateHz) {
          this.sourceSampleRateHz = msg.sourceSampleRateHz;
        }
        if (this.queue.length >= MAX_PLAYBACK_QUEUE_FRAMES) {
          // Bounded ring buffer: drop oldest frame if producer ever overruns.
          this.queue.shift();
          this.queueDrops++;
          this.port.postMessage({ type: 'drop', total: this.queueDrops });
        }
        const sampleCount = Math.floor(msg.pcm.byteLength / 2);
        const int16 = sampleCount > 0 ? new Int16Array(msg.pcm, 0, sampleCount) : new Int16Array(0);
        const resampled = resamplePcm16ToDevice(int16, this.sourceSampleRateHz, sampleRate);
        this.queue.push({
          generation: msg.generation,
          seq: msg.seq,
          samples: resampled,
          offset: 0,
          isCue: Boolean(msg.isCue),
          nonzeroWritten: false,
        });
      }
    };
  }

  override process(_inputs: Float32Array[][], outputs: Float32Array[][]): boolean {
    const out = outputs[0]?.[0];
    if (!out) return true;
    out.fill(0);

    let writeIdx = 0;
    while (writeIdx < out.length && this.queue.length > 0) {
      const head = this.queue[0];
      if (head.generation < this.minGeneration) {
        this.queue.shift();
        continue;
      }
      const remainingInFrame = head.samples.length - head.offset;
      const toCopy = Math.min(out.length - writeIdx, remainingInFrame);
      for (let i = 0; i < toCopy; i++) {
        const sample = head.samples[head.offset + i];
        out[writeIdx + i] = sample;
        if (sample !== 0) {
          head.nonzeroWritten = true;
        }
      }
      writeIdx += toCopy;
      if (toCopy > 0) {
        this.lastRenderedGeneration = head.generation;
      }
      head.offset += toCopy;

      if (head.offset >= head.samples.length) {
        this.queue.shift();
        const consumed = head.samples.length > 0;
        const nonzero = consumed && head.nonzeroWritten;
        this.port.postMessage({
          type: 'rendered',
          generation: head.generation,
          seq: head.seq,
          // Frames still queued behind this one when it finished rendering.
          queueDepth: this.queue.length,
          consumed,
          nonzero,
          isCue: head.isCue,
        });
      }
    }

    if (writeIdx > 0) {
      if (this.gapSamples !== null) {
        this.port.postMessage({
          type: 'gap',
          generation: this.lastRenderedGeneration,
          durationMs: Math.round((this.gapSamples / sampleRate) * 1000),
        });
        this.gapSamples = null;
      }
      this.rendering = true;
    } else if (this.gapSamples !== null) {
      this.gapSamples += out.length;
    }
    if (writeIdx < out.length && this.rendering) {
      // Queue ran dry after audio was playing. Payload-free signal: the
      // controller decides whether this was a normal end or a mid-speech gap.
      this.rendering = false;
      this.gapSamples = out.length - writeIdx;
      this.port.postMessage({ type: 'underrun', generation: this.lastRenderedGeneration });
    }

    return true;
  }
}

function resamplePcm16ToDevice(
  pcm16: Int16Array,
  sourceRate: number,
  deviceRate: number
): Float32Array {
  if (pcm16.length === 0) return new Float32Array(0);
  if (sourceRate === deviceRate) {
    const out = new Float32Array(pcm16.length);
    for (let i = 0; i < pcm16.length; i++) {
      out[i] = pcm16[i] / 32768;
    }
    return out;
  }
  const ratio = sourceRate / deviceRate;
  const outLen = Math.max(1, Math.round(pcm16.length / ratio));
  const out = new Float32Array(outLen);
  for (let i = 0; i < outLen; i++) {
    const srcPos = i * ratio;
    const idx = Math.floor(srcPos);
    const frac = srcPos - idx;
    const s0 = (pcm16[Math.min(idx, pcm16.length - 1)] ?? 0) / 32768;
    const s1 = (pcm16[Math.min(idx + 1, pcm16.length - 1)] ?? 0) / 32768;
    out[i] = s0 + (s1 - s0) * frac;
  }
  return out;
}

if (typeof registerProcessor === 'function') {
  registerProcessor('scion-voice-capture', ScionVoiceCaptureProcessor);
  registerProcessor('scion-voice-playback', ScionVoicePlaybackProcessor);
}
