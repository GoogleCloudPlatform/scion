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
 * Browser microphone capture and AudioWorklet playback engine.
 *
 * Loads the AudioWorklet strictly from same-origin bundled assets ('self')
 * with zero blob:/data: URLs, stops every MediaStreamTrack immediately on
 * teardown, and classifies permission vs unsupported-hardware errors cleanly.
 */

import { browserPath } from './navigation.js';
import { samplesPerFrame, type AudioFormat } from './voice-protocol.js';

export type VoiceAudioErrorCode =
  | 'permission_denied'
  | 'unsupported_hardware'
  | 'worklet_failed'
  | 'output_suspended';

/** Maximum time `ensureAudioContextWithWorklet` waits for a suspended `AudioContext.resume()`. */
export const PLAYBACK_RESUME_TIMEOUT_MS = 1_500;

export class VoiceAudioError extends Error {
  readonly code: VoiceAudioErrorCode;

  constructor(code: VoiceAudioErrorCode, message: string) {
    super(message);
    this.name = 'VoiceAudioError';
    this.code = code;
  }
}

/** Local-only metadata delivered with each converted capture frame. */
export interface VoiceCaptureFrameMeta {
  /** Peak absolute pre-conversion device sample (0..1) covered by this frame. */
  readonly sourcePeak?: number | undefined;
}

/** Content-free per-frame consumption metadata reported by the playback AudioWorklet. */
export interface VoicePlaybackRenderedMeta {
  /** True only when the wire frame carried >= 1 PCM16 sample and was fully copied to output. */
  readonly consumed: boolean;
  /** True only when `consumed` is true and at least one post-resample output sample was !== 0. */
  readonly nonzero: boolean;
  /** True when the frame belonged to a cue playback (excluded from speech counters). */
  readonly isCue: boolean;
}

/** Optional per-frame flags passed to the playback AudioWorklet or attempt tracker. */
export interface VoicePlaybackFrameOptions {
  /** Marks a frame or attempt as cue audio so it neither clears nor adds to speech counters. */
  readonly isCue?: boolean | undefined;
}

/**
 * Content-free snapshot of browser-side rendered PCM frame counters for the
 * current or most recent non-cue playback attempt (wire PCM frame units, never
 * WebAudio process() quanta). Contains zero audio, waveform, text, or IDs.
 */
export interface VoicePlaybackPcmFrameCounters {
  readonly renderedPcmFrames: number;
  readonly renderedNonzeroPcmFrames: number;
}

/**
 * Attempt-local, content-free browser PCM frame counter.
 *
 * Counts fully copied non-cue wire PCM frames (and separately nonzero frames
 * measured post-resample in the playback AudioWorklet), deduplicated by exact
 * `(generation, seq)`. Retains the last non-cue attempt's totals after
 * completion or interruption until the next accepted non-cue start/resume or
 * teardown (`reset()`). Cues neither clear nor add.
 */
export class VoicePlaybackFrameCounter {
  private renderedPcmFrames = 0;
  private renderedNonzeroPcmFrames = 0;
  private activeGeneration = 0;
  private minGeneration = 0;
  private attemptActive = false;
  private readonly seenSeqs = new Set<number>();

  beginAttempt(generation: number, options?: VoicePlaybackFrameOptions): void {
    if (options?.isCue) return;
    if (generation < this.minGeneration || generation < this.activeGeneration) {
      return;
    }
    this.renderedPcmFrames = 0;
    this.renderedNonzeroPcmFrames = 0;
    this.seenSeqs.clear();
    this.activeGeneration = generation;
    this.attemptActive = true;
  }

  recordRendered(generation: number, seq: number, meta: VoicePlaybackRenderedMeta): void {
    if (!this.attemptActive) return;
    if (meta.isCue) return;
    if (generation < this.minGeneration || generation !== this.activeGeneration) {
      return;
    }
    if (!meta.consumed) return;
    if (this.seenSeqs.has(seq)) return;
    this.seenSeqs.add(seq);
    this.renderedPcmFrames++;
    if (meta.nonzero) {
      this.renderedNonzeroPcmFrames++;
    }
  }

  endAttempt(generation?: number): void {
    if (!this.attemptActive) return;
    if (generation !== undefined && generation !== this.activeGeneration) return;
    this.attemptActive = false;
  }

  flush(minGeneration: number): void {
    if (minGeneration > this.minGeneration) {
      this.minGeneration = minGeneration;
    }
    if (this.attemptActive && this.activeGeneration < this.minGeneration) {
      this.attemptActive = false;
    }
  }

  reset(): void {
    this.renderedPcmFrames = 0;
    this.renderedNonzeroPcmFrames = 0;
    this.activeGeneration = 0;
    this.minGeneration = 0;
    this.attemptActive = false;
    this.seenSeqs.clear();
  }

  snapshot(): VoicePlaybackPcmFrameCounters {
    return {
      renderedPcmFrames: this.renderedPcmFrames,
      renderedNonzeroPcmFrames: this.renderedNonzeroPcmFrames,
    };
  }
}

export interface VoiceAudioCaptureSession {
  /** Stops all MediaStreamTracks and disconnects audio graph nodes immediately. */
  stop(): void;
}

export interface VoiceAudioEngine {
  /** Acquires the user's microphone stream (no outbound frames emitted yet). */
  acquireMicrophone(): Promise<MediaStream>;
  /** Stops every track on a MediaStream synchronously. */
  stopMediaStream(stream: MediaStream | null | undefined): void;
  /** Connects an already-acquired MediaStream to the same-origin capture AudioWorklet. */
  startCaptureWorklet(
    stream: MediaStream,
    format: AudioFormat,
    onPcmFrame: (pcm: Uint8Array, meta?: VoiceCaptureFrameMeta) => void
  ): Promise<VoiceAudioCaptureSession>;
  /** Queues a decoded PCM16 playback frame into the same-origin playback AudioWorklet. */
  enqueuePlaybackFrame(
    generation: number,
    seq: number,
    pcm: Uint8Array,
    format: AudioFormat,
    onRendered: (
      generation: number,
      seq: number,
      queueDepth?: number,
      meta?: VoicePlaybackRenderedMeta
    ) => void,
    options?: VoicePlaybackFrameOptions
  ): Promise<void>;
  /**
   * Optional: marks an accepted playback start/resume for attempt-local PCM
   * frame counting. Cue starts (`isCue: true`) neither clear nor add.
   */
  beginPlaybackAttempt?(generation: number, options?: VoicePlaybackFrameOptions): void;
  /**
   * Optional: marks the active non-cue attempt completed/interrupted while
   * keeping its totals readable until the next non-cue start/resume or teardown.
   */
  endPlaybackAttempt?(generation?: number): void;
  /** Optional: returns the content-free PCM frame counter snapshot for the last non-cue attempt. */
  playbackFrameCountersSnapshot?(): VoicePlaybackPcmFrameCounters;
  /**
   * Optional: registers a payload-free callback fired when the playback queue runs
   * dry after audio was playing (includes normal end; the controller classifies it).
   */
  setUnderrunListener?(listener: ((generation?: number) => void) | null): void;
  /**
   * Optional: registers a payload-free callback fired when audio resumes after an
   * underrun, with the measured silent duration (ms, render-quantum granularity).
   */
  setGapListener?(listener: ((durationMs: number, generation?: number) => void) | null): void;
  /**
   * Optional: fired when the playback AudioContext leaves `running` (suspended
   * or iOS-interrupted) after it had been running. Frames still queued in the
   * worklet were not played; the controller must interrupt rather than let
   * them render and be acknowledged after the context resumes.
   */
  setOutputInterruptionListener?(listener: (() => void) | null): void;
  /** Optional: fired with the cumulative worklet queue-overflow drop count. */
  setQueueDropListener?(listener: ((totalDrops: number) => void) | null): void;
  /**
   * Optional: called synchronously inside a user gesture (e.g. a reply-card Play tap)
   * so the playback AudioContext is created/resumed while autoplay policy allows it.
   * Must not throw and never awaits; failures surface later via enqueuePlaybackFrame.
   */
  unlockPlayback?(): void;
  /**
   * Optional: called synchronously inside a user gesture (e.g. an Updates panel
   * explicit Play tap) to create/resume the playback AudioContext and await
   * confirmation that the context is verifiably `running`. Never throws and
   * never touches microphone capture (`getUserMedia`).
   */
  resumePlaybackOutput?(): Promise<boolean>;
  /**
   * Optional: true only while the playback AudioContext is verifiably running.
   * Absent engines are treated as recovered once a user gesture re-arms audio.
   */
  isOutputRunning?(): boolean;
  /**
   * Optional: routes playback audio to the chosen output device via
   * `AudioContext.setSinkId` when supported. Returns `true` when applied, or
   * `false` when unsupported/fallback to system default output. Never throws.
   */
  setOutputSink?(sinkId: string): Promise<boolean>;
  /** Immediately flushes queued playback audio and advances the generation floor. */
  flushPlayback(minGeneration: number): void;
  /**
   * Optional: resets playback session state (worklet minGeneration, queued audio,
   * frame counters, and output node isolation) on a changed voice session without
   * closing AudioContext or disrupting microphone capture.
   */
  resetPlaybackSession?(): void;
  /** Releases AudioContext and worklet nodes (used on account teardown / unload). */
  dispose(): void;
}

/** Resolves the same-origin URL of the bundled AudioWorklet module. */
export function resolveVoiceWorkletUrl(): string {
  const workletPath = import.meta.env.DEV
    ? '/src/client/voice-audio-worklet.ts'
    : '/assets/voice-audio-worklet.js';
  return browserPath(workletPath);
}

/** Classifies a getUserMedia error into a user-actionable VoiceAudioError. */
export function classifyMediaError(err: unknown): VoiceAudioError {
  const name = err instanceof Error ? err.name : '';
  if (name === 'NotAllowedError' || name === 'PermissionDeniedError' || name === 'SecurityError') {
    return new VoiceAudioError(
      'permission_denied',
      'Microphone access is blocked. Allow microphone permission for this site in your browser settings and try again.'
    );
  }
  if (
    name === 'NotFoundError' ||
    name === 'DevicesNotFoundError' ||
    name === 'NotReadableError' ||
    name === 'OverconstrainedError'
  ) {
    return new VoiceAudioError(
      'unsupported_hardware',
      'No usable microphone was found. Check your audio input device and browser permissions.'
    );
  }
  return new VoiceAudioError(
    'unsupported_hardware',
    err instanceof Error ? err.message : 'Unable to access microphone.'
  );
}

/** iOS Safari reports `interrupted` (not `suspended`) after audio-session interruptions. */
function needsResume(ctx: AudioContext): boolean {
  // iOS Safari adds 'interrupted', which lib.dom's AudioContextState lacks.
  const state: string = ctx.state;
  return state === 'suspended' || state === 'interrupted';
}

export class BrowserVoiceAudioEngine implements VoiceAudioEngine {
  private audioCtx: AudioContext | null = null;
  private workletLoadPromise: Promise<void> | null = null;
  private playbackNode: AudioWorkletNode | null = null;
  private playbackSessionToken = 0;
  private minPlaybackGeneration = 1;
  private selectedSinkId = '';
  private onUnderrunCallback: ((generation?: number) => void) | null = null;
  private onGapCallback: ((durationMs: number, generation?: number) => void) | null = null;
  private onQueueDropCallback: ((totalDrops: number) => void) | null = null;
  private onInterruptionCallback: (() => void) | null = null;
  private onRenderedCallback:
    | ((
        generation: number,
        seq: number,
        queueDepth?: number,
        meta?: VoicePlaybackRenderedMeta
      ) => void)
    | null = null;
  private readonly frameCounter = new VoicePlaybackFrameCounter();

  async acquireMicrophone(): Promise<MediaStream> {
    if (
      typeof navigator === 'undefined' ||
      !navigator.mediaDevices ||
      typeof navigator.mediaDevices.getUserMedia !== 'function'
    ) {
      throw new VoiceAudioError(
        'unsupported_hardware',
        'This browser does not support microphone capture (getUserMedia unavailable).'
      );
    }
    try {
      return await navigator.mediaDevices.getUserMedia({
        audio: {
          channelCount: 1,
          echoCancellation: true,
          noiseSuppression: true,
          autoGainControl: true,
        },
        video: false,
      });
    } catch (err) {
      throw classifyMediaError(err);
    }
  }

  stopMediaStream(stream: MediaStream | null | undefined): void {
    if (!stream) return;
    for (const track of stream.getTracks()) {
      try {
        track.stop();
      } catch {
        // Best-effort track teardown.
      }
    }
  }

  async startCaptureWorklet(
    stream: MediaStream,
    format: AudioFormat,
    onPcmFrame: (pcm: Uint8Array, meta?: VoiceCaptureFrameMeta) => void
  ): Promise<VoiceAudioCaptureSession> {
    const ctx = await this.ensureAudioContextWithWorklet();
    const source = ctx.createMediaStreamSource(stream);
    const captureNode = new AudioWorkletNode(ctx, 'scion-voice-capture', {
      numberOfInputs: 1,
      numberOfOutputs: 0,
      channelCount: 1,
      processorOptions: {
        targetSampleRateHz: format.sample_rate_hz,
        samplesPerFrame: samplesPerFrame(format),
      },
    });

    let stopped = false;
    captureNode.port.onmessage = (event: MessageEvent) => {
      if (stopped) return;
      const data = event.data as { type?: string; pcm?: ArrayBuffer; sourcePeak?: number };
      if (data?.type === 'pcm' && data.pcm instanceof ArrayBuffer) {
        onPcmFrame(new Uint8Array(data.pcm), { sourcePeak: data.sourcePeak });
      }
    };

    source.connect(captureNode);

    return {
      stop: () => {
        if (stopped) return;
        stopped = true;
        captureNode.port.onmessage = null;
        try {
          captureNode.port.postMessage({ type: 'stop' });
        } catch {
          // Ignore closed port.
        }
        try {
          source.disconnect();
        } catch {
          // Ignore already-disconnected source.
        }
        try {
          captureNode.disconnect();
        } catch {
          // Ignore already-disconnected node.
        }
        this.stopMediaStream(stream);
      },
    };
  }

  async enqueuePlaybackFrame(
    generation: number,
    seq: number,
    pcm: Uint8Array,
    format: AudioFormat,
    onRendered: (
      generation: number,
      seq: number,
      queueDepth?: number,
      meta?: VoicePlaybackRenderedMeta
    ) => void,
    options?: VoicePlaybackFrameOptions
  ): Promise<void> {
    const sessionToken = this.playbackSessionToken;
    if (generation < this.minPlaybackGeneration) return;
    let ctx: AudioContext;
    try {
      ctx = await this.ensureAudioContextWithWorklet();
    } catch (err) {
      if (sessionToken !== this.playbackSessionToken || generation < this.minPlaybackGeneration) {
        return;
      }
      throw err;
    }
    if (sessionToken !== this.playbackSessionToken || generation < this.minPlaybackGeneration) {
      return;
    }
    this.onRenderedCallback = onRendered;
    if (!this.playbackNode) {
      const node = new AudioWorkletNode(ctx, 'scion-voice-playback', {
        numberOfInputs: 0,
        numberOfOutputs: 1,
        outputChannelCount: [1],
        processorOptions: {
          sourceSampleRateHz: format.sample_rate_hz,
        },
      });
      const nodeSessionToken = this.playbackSessionToken;
      node.port.onmessage = (event: MessageEvent) => {
        if (node !== this.playbackNode || nodeSessionToken !== this.playbackSessionToken) {
          return;
        }
        const msg = event.data as {
          type?: string;
          generation?: number;
          seq?: number;
          queueDepth?: number;
          consumed?: boolean;
          nonzero?: boolean;
          isCue?: boolean;
          durationMs?: number;
          total?: number;
        };
        if (msg?.type === 'rendered' && msg.generation !== undefined && msg.seq !== undefined) {
          if (msg.generation < this.minPlaybackGeneration) {
            return;
          }
          const consumed = Boolean(msg.consumed);
          const meta: VoicePlaybackRenderedMeta = {
            consumed,
            nonzero: consumed && Boolean(msg.nonzero),
            isCue: Boolean(msg.isCue),
          };
          this.frameCounter.recordRendered(msg.generation, msg.seq, meta);
          this.onRenderedCallback?.(msg.generation, msg.seq, msg.queueDepth, meta);
        } else if (msg?.type === 'underrun') {
          this.onUnderrunCallback?.(msg.generation);
        } else if (msg?.type === 'gap' && typeof msg.durationMs === 'number') {
          this.onGapCallback?.(msg.durationMs, msg.generation);
        } else if (msg?.type === 'drop' && typeof msg.total === 'number') {
          this.onQueueDropCallback?.(msg.total);
        }
      };
      node.connect(ctx.destination);
      this.playbackNode = node;
    }

    const copy = new Uint8Array(pcm.byteLength);
    copy.set(pcm);
    this.playbackNode.port.postMessage(
      {
        type: 'frame',
        generation,
        seq,
        pcm: copy.buffer,
        sourceSampleRateHz: format.sample_rate_hz,
        ...(options?.isCue ? { isCue: true } : {}),
      },
      [copy.buffer]
    );
  }

  beginPlaybackAttempt(generation: number, options?: VoicePlaybackFrameOptions): void {
    this.frameCounter.beginAttempt(generation, options);
  }

  endPlaybackAttempt(generation?: number): void {
    this.frameCounter.endAttempt(generation);
  }

  playbackFrameCountersSnapshot(): VoicePlaybackPcmFrameCounters {
    return this.frameCounter.snapshot();
  }

  isOutputRunning(): boolean {
    return this.audioCtx?.state === 'running';
  }

  unlockPlayback(): void {
    if (typeof AudioContext === 'undefined') return;
    try {
      if (!this.audioCtx || this.audioCtx.state === 'closed') {
        this.resetPlaybackGraph();
        this.audioCtx = new AudioContext();
        this.watchContextState(this.audioCtx);
      }
      if (needsResume(this.audioCtx)) {
        void this.audioCtx.resume().catch(() => undefined);
      }
    } catch {
      // Best-effort; the enqueue path reports real failures.
    }
  }

  resumePlaybackOutput(): Promise<boolean> {
    if (typeof AudioContext === 'undefined') return Promise.resolve(false);
    try {
      if (!this.audioCtx || this.audioCtx.state === 'closed') {
        this.resetPlaybackGraph();
        this.audioCtx = new AudioContext();
        this.watchContextState(this.audioCtx);
        if (this.selectedSinkId) {
          void this.applySinkIdToContext(this.audioCtx, this.selectedSinkId);
        }
      }
      const ctx = this.audioCtx;
      if (ctx.state === 'running') {
        return Promise.resolve(true);
      }
      if (!needsResume(ctx)) {
        return Promise.resolve(false);
      }
      return ctx
        .resume()
        .then(() => this.audioCtx === ctx && ctx.state === 'running')
        .catch(() => false);
    } catch {
      return Promise.resolve(false);
    }
  }

  setUnderrunListener(listener: ((generation?: number) => void) | null): void {
    this.onUnderrunCallback = listener;
  }

  setGapListener(listener: ((durationMs: number, generation?: number) => void) | null): void {
    this.onGapCallback = listener;
  }

  setOutputInterruptionListener(listener: (() => void) | null): void {
    this.onInterruptionCallback = listener;
  }

  /** Reports a running -> not-running transition of the playback context. */
  private watchContextState(ctx: AudioContext): void {
    let wasRunning = ctx.state === 'running';
    ctx.onstatechange = () => {
      const running = ctx.state === 'running';
      if (wasRunning && !running) {
        this.onInterruptionCallback?.();
      }
      wasRunning = running;
    };
  }

  setQueueDropListener(listener: ((totalDrops: number) => void) | null): void {
    this.onQueueDropCallback = listener;
  }

  async setOutputSink(sinkId: string): Promise<boolean> {
    this.selectedSinkId = sinkId;
    if (!this.audioCtx || this.audioCtx.state === 'closed') {
      return (
        typeof AudioContext !== 'undefined' &&
        typeof (AudioContext.prototype as unknown as { setSinkId?: unknown }).setSinkId ===
          'function'
      );
    }
    return this.applySinkIdToContext(this.audioCtx, sinkId);
  }

  private async applySinkIdToContext(ctx: AudioContext, sinkId: string): Promise<boolean> {
    const sinkable = ctx as unknown as { setSinkId?: (id: string) => Promise<void> };
    if (typeof sinkable.setSinkId !== 'function') {
      return false;
    }
    try {
      await sinkable.setSinkId(sinkId);
      return true;
    } catch {
      return false;
    }
  }

  flushPlayback(minGeneration: number): void {
    if (minGeneration > this.minPlaybackGeneration) {
      this.minPlaybackGeneration = minGeneration;
    }
    this.frameCounter.flush(minGeneration);
    if (!this.playbackNode) return;
    try {
      this.playbackNode.port.postMessage({ type: 'flush', minGeneration });
    } catch {
      // Ignore closed port.
    }
  }

  resetPlaybackSession(): void {
    this.playbackSessionToken++;
    this.minPlaybackGeneration = 1;
    this.onRenderedCallback = null;
    this.frameCounter.reset();
    if (this.playbackNode) {
      const node = this.playbackNode;
      this.playbackNode = null;
      node.port.onmessage = null;
      try {
        node.port.postMessage({ type: 'reset' });
      } catch {
        // Ignore closed port.
      }
      try {
        node.disconnect();
      } catch {
        // Ignore already-disconnected node.
      }
    }
  }

  /** Detaches the playback node and forgets worklet state bound to the current context. */
  private resetPlaybackGraph(): void {
    if (this.playbackNode) {
      this.playbackNode.port.onmessage = null;
      try {
        this.playbackNode.disconnect();
      } catch {
        // Ignore already-disconnected node.
      }
      this.playbackNode = null;
    }
    this.workletLoadPromise = null;
  }

  dispose(): void {
    this.playbackSessionToken++;
    this.minPlaybackGeneration = 1;
    this.resetPlaybackGraph();
    this.frameCounter.reset();
    this.onRenderedCallback = null;
    this.onUnderrunCallback = null;
    this.onGapCallback = null;
    this.onQueueDropCallback = null;
    this.onInterruptionCallback = null;
    if (this.audioCtx) {
      const ctx = this.audioCtx;
      this.audioCtx = null;
      void ctx.close().catch(() => undefined);
    }
  }

  private async awaitContextResume(ctx: AudioContext): Promise<void> {
    let timer: ReturnType<typeof setTimeout> | null = null;
    let timedOut = false;
    const resumePromise = Promise.resolve(ctx.resume());
    try {
      await new Promise<void>((resolve, reject) => {
        timer = setTimeout(() => {
          timedOut = true;
          timer = null;
          reject(
            new VoiceAudioError(
              'output_suspended',
              'Audio playback is paused or blocked by the browser. Tap to resume audio.'
            )
          );
        }, PLAYBACK_RESUME_TIMEOUT_MS);
        void resumePromise.then(
          () => {
            if (timer !== null) {
              clearTimeout(timer);
              timer = null;
            }
            if (!timedOut) resolve();
          },
          (err) => {
            if (timer !== null) {
              clearTimeout(timer);
              timer = null;
            }
            if (!timedOut) reject(err instanceof Error ? err : new Error(String(err)));
          }
        );
      });
    } catch (err) {
      // Silence late rejection if resume() fails after the timeout already rejected.
      void resumePromise.catch(() => undefined);
      if (err instanceof VoiceAudioError) throw err;
      throw new VoiceAudioError(
        'output_suspended',
        `Audio playback could not resume: ${err instanceof Error ? err.message : String(err)}`
      );
    } finally {
      if (timer !== null) {
        clearTimeout(timer);
        timer = null;
      }
    }
  }

  private async ensureAudioContextWithWorklet(): Promise<AudioContext> {
    if (typeof AudioContext === 'undefined') {
      throw new VoiceAudioError(
        'unsupported_hardware',
        'This browser does not support Web Audio playback/capture (AudioContext unavailable).'
      );
    }
    if (!this.audioCtx || this.audioCtx.state === 'closed') {
      this.resetPlaybackGraph();
      this.audioCtx = new AudioContext();
      this.watchContextState(this.audioCtx);
      if (this.selectedSinkId) {
        void this.applySinkIdToContext(this.audioCtx, this.selectedSinkId);
      }
    }
    const ctx = this.audioCtx;
    if (needsResume(ctx)) {
      await this.awaitContextResume(ctx);
    }
    if (this.audioCtx !== ctx || ctx.state !== 'running') {
      throw new VoiceAudioError(
        'output_suspended',
        'Audio playback is paused or blocked by the browser. Tap to resume audio.'
      );
    }
    if (!ctx.audioWorklet) {
      throw new VoiceAudioError(
        'unsupported_hardware',
        'This browser does not support AudioWorklet.'
      );
    }
    if (!this.workletLoadPromise) {
      this.workletLoadPromise = ctx.audioWorklet
        .addModule(resolveVoiceWorkletUrl())
        .catch((err) => {
          this.workletLoadPromise = null;
          throw new VoiceAudioError(
            'worklet_failed',
            `Failed to load same-origin audio processor: ${err instanceof Error ? err.message : String(err)}`
          );
        });
    }
    await this.workletLoadPromise;
    if (this.audioCtx !== ctx || ctx.state !== 'running') {
      throw new VoiceAudioError(
        'output_suspended',
        'Audio playback is paused or blocked by the browser. Tap to resume audio.'
      );
    }
    return ctx;
  }
}
