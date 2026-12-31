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
 * Offline fakes for hands-free voice scenarios: a counting audio engine, a
 * recording socket that can withhold readiness or drop, and a transcript
 * builder. No network and no real devices.
 */

import { vi } from 'vitest';
import type { VoiceAudioCaptureSession, VoiceAudioEngine } from '../voice-audio.js';
import { defaultAudioFormat, type AudioFormat } from '../voice-protocol.js';
import { VoiceController } from '../voice-controller.js';
import { setVoicePreferences, setVoiceTurnDetection } from '../voice-events.js';
import { scriptFrames, type PcmSegment } from './synthetic-pcm.js';

export class FakeTrack {
  stopped = false;
  label = '';
  muted = false;
  readyState = 'live';
  stop = vi.fn(() => {
    this.stopped = true;
  });
  addEventListener(): void {}
  removeEventListener(): void {}
}

export class FakeStream {
  readonly tracks = [new FakeTrack()];
  getTracks(): FakeTrack[] {
    return this.tracks;
  }
  getAudioTracks(): FakeTrack[] {
    return this.tracks;
  }
}

export class CountingAudioEngine implements VoiceAudioEngine {
  streams: FakeStream[] = [];
  acquireCalls = 0;
  workletStarts = 0;
  workletStops = 0;
  playbackFrames = 0;
  unlockCalls = 0;
  flushedMinGenerations: number[] = [];
  emitPcm: ((pcm: Uint8Array) => void) | null = null;
  acquireImpl: (() => Promise<MediaStream>) | null = null;

  async acquireMicrophone(): Promise<MediaStream> {
    this.acquireCalls++;
    if (this.acquireImpl) return this.acquireImpl();
    const s = new FakeStream();
    this.streams.push(s);
    return s as unknown as MediaStream;
  }
  stopMediaStream(stream: MediaStream | null | undefined): void {
    if (!stream) return;
    for (const t of stream.getTracks()) t.stop();
  }
  startCaptureWorklet(
    stream: MediaStream,
    _format: AudioFormat,
    onPcmFrame: (pcm: Uint8Array) => void
  ): Promise<VoiceAudioCaptureSession> {
    this.workletStarts++;
    this.emitPcm = onPcmFrame;
    return Promise.resolve({
      stop: () => {
        this.workletStops++;
        this.emitPcm = null;
        this.stopMediaStream(stream);
      },
    });
  }
  renderedCallback: ((generation: number, seq: number, queueDepth?: number) => void) | null = null;
  interruptionListener: (() => void) | null = null;
  enqueuePlaybackFrame(
    _generation?: number,
    _seq?: number,
    _pcm?: Uint8Array,
    _format?: AudioFormat,
    onRendered?: (generation: number, seq: number, queueDepth?: number) => void
  ): Promise<void> {
    this.playbackFrames++;
    if (onRendered) this.renderedCallback = onRendered;
    return Promise.resolve();
  }
  setOutputInterruptionListener(listener: (() => void) | null): void {
    this.interruptionListener = listener;
  }
  unlockPlayback(): void {
    this.unlockCalls++;
  }
  setUnderrunListener(): void {}
  flushPlayback(minGeneration: number): void {
    this.flushedMinGenerations.push(minGeneration);
  }
  dispose(): void {}
  get allTracksStopped(): boolean {
    return this.streams.length > 0 && this.streams.every((s) => s.tracks.every((t) => t.stopped));
  }
}

export interface SentRecord {
  readonly atMs: number;
  readonly control?: Record<string, unknown>;
  readonly binary?: ArrayBuffer;
}

export class RecordingSocket {
  static readonly OPEN = 1;
  static readonly CLOSED = 3;
  binaryType: BinaryType = 'arraybuffer';
  readyState = RecordingSocket.OPEN;
  sent: SentRecord[] = [];
  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;
  helloMessages: Array<Record<string, unknown>> = [];

  send(data: string | ArrayBuffer): void {
    const atMs = Date.now();
    if (typeof data === 'string') {
      const control = JSON.parse(data) as Record<string, unknown>;
      if (control.type === 'session.hello') this.helloMessages.push(control);
      this.sent.push({ atMs, control });
    } else {
      this.sent.push({ atMs, binary: data });
    }
  }
  close(code = 1000, reason = ''): void {
    this.readyState = RecordingSocket.CLOSED;
    this.onclose?.({ code, reason } as CloseEvent);
  }
  completeHandshake(
    options: {
      autoTurns?: boolean | undefined;
      epoch?: number | undefined;
      idleTimeoutMs?: number | undefined;
      spokenConfirm?: boolean | undefined;
      spokenSendVerification?: boolean | undefined;
    } = {}
  ): void {
    this.readyState = RecordingSocket.OPEN;
    this.onopen?.(new Event('open'));
    this.receive(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: options.spokenConfirm === false ? [] : ['spoken_confirm_v1'],
        ...(options.spokenSendVerification === undefined
          ? {}
          : { spoken_send_verification: options.spokenSendVerification }),
        session_id: 'vs_auto_1',
        epoch: options.epoch ?? 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: options.idleTimeoutMs ?? 60000,
        pending_count: 0,
        reconciled: true,
        ...(options.autoTurns === false ? {} : { auto_turns: true }),
      })
    );
  }
  receive(data: string): void {
    this.onmessage?.({ data } as MessageEvent);
  }
  drop(code = 1006, reason = 'network_drop'): void {
    this.readyState = RecordingSocket.CLOSED;
    this.onclose?.({ code, reason } as CloseEvent);
  }

  controls(type?: string): Array<Record<string, unknown>> {
    return this.sent
      .filter((r) => r.control && (type === undefined || r.control.type === type))
      .map((r) => r.control!);
  }
  get frameCount(): number {
    return this.sent.filter((r) => r.binary).length;
  }
  get inputEnds(): Array<Record<string, unknown>> {
    return this.controls('input.end');
  }
  get inputStarts(): Array<Record<string, unknown>> {
    return this.controls('input.start');
  }
  /** Count of all messages (control and binary) written so far. */
  get totalSent(): number {
    return this.sent.length;
  }
}

export interface AutoHarness {
  readonly controller: VoiceController;
  readonly audio: CountingAudioEngine;
  readonly sockets: RecordingSocket[];
  readonly socket: () => RecordingSocket;
  /** Pushes frames of a script at real-time cadence (20 ms per frame). */
  feed(script: readonly PcmSegment[]): Promise<void>;
  feedFrames(frames: readonly Uint8Array[]): Promise<void>;
  /** Starts listening and settles the connection. */
  start(): Promise<void>;
}

export function createAutoHarness(
  options: {
    holdHandshake?: boolean;
    autoTurns?: boolean;
    autoEnabled?: boolean;
    spokenConfirm?: boolean;
    spokenSendVerification?: boolean | undefined;
  } = {}
): AutoHarness {
  setVoicePreferences({ mode: 'toggle_talk' });
  setVoiceTurnDetection('auto');
  const audio = new CountingAudioEngine();
  const sockets: RecordingSocket[] = [];
  const controller = new VoiceController({
    audioEngine: audio,
    autoTurnsEnabled: () => options.autoEnabled ?? true,
    wsOptions: {
      url: 'ws://localhost:8080/api/v1/voice/ws',
      wsFactory: () => {
        const s = new RecordingSocket();
        sockets.push(s);
        if (!options.holdHandshake) {
          queueMicrotask(() =>
            s.completeHandshake({
              autoTurns: options.autoTurns,
              spokenConfirm: options.spokenConfirm,
              spokenSendVerification: options.spokenSendVerification,
            })
          );
        }
        return s as unknown as WebSocket;
      },
    },
  });
  const harness: AutoHarness = {
    controller,
    audio,
    sockets,
    socket: () => sockets[sockets.length - 1],
    async feedFrames(frames) {
      for (const f of frames) {
        audio.emitPcm?.(f);
        await vi.advanceTimersByTimeAsync(20);
      }
    },
    async feed(script) {
      await harness.feedFrames(scriptFrames(script));
    },
    async start() {
      await controller.toggleTalk();
      await vi.advanceTimersByTimeAsync(0);
    },
  };
  return harness;
}

export interface TranscriptEvent {
  type: 'input.start' | 'input.end' | 'frames';
  utterance?: string;
  trigger?: string;
  disposition?: string;
  reason?: string;
  count?: number;
}

/** Ordered control/frame transcript with stable utterance aliases (u1, u2, ...). */
export function transcriptOf(socket: RecordingSocket): TranscriptEvent[] {
  const alias = new Map<string, string>();
  const out: TranscriptEvent[] = [];
  const name = (id: unknown): string => {
    const key = String(id);
    if (!alias.has(key)) alias.set(key, `u${alias.size + 1}`);
    return alias.get(key)!;
  };
  for (const rec of socket.sent) {
    if (rec.binary) {
      const last = out[out.length - 1];
      if (last?.type === 'frames') last.count = (last.count ?? 0) + 1;
      else out.push({ type: 'frames', count: 1 });
    } else if (rec.control?.type === 'input.start') {
      out.push({
        type: 'input.start',
        utterance: name(rec.control.utterance_id),
        trigger: String(rec.control.trigger),
      });
    } else if (rec.control?.type === 'input.end') {
      out.push({
        type: 'input.end',
        utterance: name(rec.control.utterance_id),
        disposition: String(rec.control.disposition),
        reason: String(rec.control.reason),
      });
    }
  }
  return out;
}
