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
 * In-page mock Voice Live receiver for VM-3C-hotword Slice 2.
 *
 * Sits directly behind VoiceController's real VoiceWsClient framing layer
 * (`wsFactory`), decoding every binary frame via `decodeAudioFrame` inside the
 * same browser page with ZERO network audio traffic:
 * - Never substitutes the original microphone buffer for the decoded request.
 * - Counts pre-activation binary bytes (must stay 0).
 * - Holds only the latest committed decoded request in volatile memory, zeroed
 *   and cleared on next attempt, Clear, or any disarm.
 * - Supports explicit-only local Web Audio replay with detection suppression.
 */

import { decodeAudioFrame } from '../../src/client/voice-protocol.js';

interface MockSocketShape {
  binaryType: BinaryType;
  readonly readyState: number;
  onopen: ((ev: Event) => void) | null;
  onmessage: ((ev: MessageEvent) => void) | null;
  onclose: ((ev: CloseEvent) => void) | null;
  onerror: ((ev: Event) => void) | null;
  send(data: string | ArrayBufferLike | ArrayBufferView): void;
  close(code?: number, reason?: string): void;
}

export interface DecodedMockUtterance {
  readonly utteranceId: string;
  readonly streamId: number;
  readonly trigger: string;
  frames: number;
  pcmBytes: number;
  pcmChunks: Int16Array[];
  disposition: string | null;
  reason: string | null;
  ackSummary: string | null;
}

export interface InPageMockStats {
  readonly verifiedLocalOnly: boolean;
  readonly preActivationBinaryBytes: number;
  readonly hasLatestReplay: boolean;
  readonly latestReceipt: string | null;
  readonly utterances: ReadonlyArray<{
    readonly utteranceId: string;
    readonly streamId: number;
    readonly trigger: string;
    readonly frames: number;
    readonly pcmBytes: number;
    readonly disposition: string | null;
    readonly reason: string | null;
    readonly ackSummary: string | null;
    readonly pcmBase64: string;
  }>;
}

function int16ChunksToSingle(chunks: readonly Int16Array[]): Int16Array {
  let total = 0;
  for (const c of chunks) total += c.length;
  const out = new Int16Array(total);
  let off = 0;
  for (const c of chunks) {
    out.set(c, off);
    off += c.length;
  }
  return out;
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

export type InPageMockListener = () => void;

export class InPageMockReceiver {
  readonly verifiedLocalOnly = true;
  preActivationBinaryBytes = 0;
  utterances: DecodedMockUtterance[] = [];
  private activeUtterance: DecodedMockUtterance | null = null;
  private latestDecodedPcm: Int16Array | null = null;
  private latestReceipt: string | null = null;
  private replayCtx: AudioContext | null = null;
  private replaySource: AudioBufferSourceNode | null = null;
  private replayActive = false;
  private readonly listeners = new Set<InPageMockListener>();

  subscribe(fn: InPageMockListener): () => void {
    this.listeners.add(fn);
    return () => this.listeners.delete(fn);
  }

  private emit(): void {
    for (const fn of this.listeners) fn();
  }

  get hasLatestReplay(): boolean {
    return this.latestDecodedPcm !== null && this.latestDecodedPcm.length > 0;
  }

  get isReplayActive(): boolean {
    return this.replayActive;
  }

  get receiptText(): string | null {
    return this.latestReceipt;
  }

  /** Zeroes and discards the volatile decoded request immediately. */
  clearLatestReplay(clearReceipt = false): void {
    this.stopReplay();
    if (this.latestDecodedPcm) {
      this.latestDecodedPcm.fill(0);
      this.latestDecodedPcm = null;
    }
    if (clearReceipt) {
      this.latestReceipt = null;
    }
    this.emit();
  }

  reset(): void {
    this.clearLatestReplay(true);
    this.preActivationBinaryBytes = 0;
    this.utterances = [];
    this.activeUtterance = null;
    this.emit();
  }

  getStats(): InPageMockStats {
    return {
      verifiedLocalOnly: this.verifiedLocalOnly,
      preActivationBinaryBytes: this.preActivationBinaryBytes,
      hasLatestReplay: this.hasLatestReplay,
      latestReceipt: this.latestReceipt,
      utterances: this.utterances.map((u) => ({
        utteranceId: u.utteranceId,
        streamId: u.streamId,
        trigger: u.trigger,
        frames: u.frames,
        pcmBytes: u.pcmBytes,
        disposition: u.disposition,
        reason: u.reason,
        ackSummary: u.ackSummary,
        pcmBase64: int16ToBase64(int16ChunksToSingle(u.pcmChunks)),
      })),
    };
  }

  /**
   * Explicitly plays back ONLY the latest volatile decoded request (never the
   * raw mic buffer), notifying `onReplayState` so hotword detection stays
   * suppressed during playback and its acoustic tail.
   */
  async playLatestReplay(onReplayState?: (active: boolean) => void): Promise<boolean> {
    if (!this.latestDecodedPcm || this.latestDecodedPcm.length === 0) return false;
    this.stopReplay(onReplayState);
    if (typeof AudioContext === 'undefined') return false;
    try {
      if (!this.replayCtx || this.replayCtx.state === 'closed') {
        this.replayCtx = new AudioContext({ sampleRate: 24000 });
      }
      const ctx = this.replayCtx;
      if (ctx.state === 'suspended') {
        await ctx.resume();
      }
      const pcm = this.latestDecodedPcm;
      const buf = ctx.createBuffer(1, pcm.length, 24000);
      const ch = buf.getChannelData(0);
      for (let i = 0; i < pcm.length; i++) {
        ch[i] = pcm[i] / 32768;
      }
      const src = ctx.createBufferSource();
      src.buffer = buf;
      src.connect(ctx.destination);
      this.replaySource = src;
      this.replayActive = true;
      onReplayState?.(true);
      this.emit();

      return await new Promise<boolean>((resolve) => {
        src.onended = () => {
          if (this.replaySource === src) {
            this.replaySource = null;
            this.replayActive = false;
            onReplayState?.(false);
            this.emit();
          }
          resolve(true);
        };
        src.start();
      });
    } catch {
      this.replayActive = false;
      onReplayState?.(false);
      this.emit();
      return false;
    }
  }

  stopReplay(onReplayState?: (active: boolean) => void): void {
    const src = this.replaySource;
    this.replaySource = null;
    if (src) {
      try {
        src.onended = null;
        src.stop();
      } catch {
        // Ignore already-stopped source.
      }
    }
    if (this.replayActive) {
      this.replayActive = false;
      onReplayState?.(false);
      this.emit();
    }
  }

  /** Creates an in-memory WebSocket-compatible transport bound to this receiver. */
  createSocket(): WebSocket {
    let readyState = 0; // CONNECTING
    const sock: MockSocketShape = {
      binaryType: 'arraybuffer',
      get readyState() {
        return readyState;
      },
      onopen: null,
      onmessage: null,
      onclose: null,
      onerror: null,
      send: (data: string | ArrayBufferLike | ArrayBufferView): void => {
        if (readyState !== 1) return;
        if (typeof data === 'string') {
          let msg: Record<string, unknown>;
          try {
            msg = JSON.parse(data) as Record<string, unknown>;
          } catch {
            return;
          }
          if (msg.type === 'session.hello') {
            queueMicrotask(() => {
              if (readyState !== 1) return;
              sock.onmessage?.({
                data: JSON.stringify({
                  v: 1,
                  type: 'session.ready',
                  session_id: 'vs_hotword_inpage_mock_1',
                  epoch: 1,
                  audio: {
                    encoding: 'pcm16',
                    sample_rate_hz: 24000,
                    channels: 1,
                    frame_duration_ms: 20,
                  },
                  credit_window_frames: 24,
                  idle_timeout_ms: 120000,
                  pending_count: 0,
                  reconciled: true,
                  auto_turns: true,
                }),
              } as MessageEvent);
            });
          } else if (msg.type === 'input.start') {
            // Next attempt clears any previous volatile replay immediately.
            this.clearLatestReplay(false);
            const rec: DecodedMockUtterance = {
              utteranceId: typeof msg.utterance_id === 'string' ? msg.utterance_id : '',
              streamId: typeof msg.stream_id === 'number' ? msg.stream_id : 0,
              trigger: typeof msg.trigger === 'string' ? msg.trigger : 'unknown',
              frames: 0,
              pcmBytes: 0,
              pcmChunks: [],
              disposition: null,
              reason: null,
              ackSummary: null,
            };
            this.activeUtterance = rec;
            this.utterances.push(rec);
            this.emit();
          } else if (msg.type === 'input.end') {
            const cur = this.activeUtterance;
            const endUttId = typeof msg.utterance_id === 'string' ? msg.utterance_id : '';
            if (cur && cur.utteranceId === endUttId) {
              cur.disposition = typeof msg.disposition === 'string' ? msg.disposition : '';
              cur.reason = typeof msg.reason === 'string' ? msg.reason : '';
              this.activeUtterance = null;
              if (cur.disposition === 'commit') {
                // Store ONLY the decoded received PCM16 frames in volatile memory.
                const decodedPcm = int16ChunksToSingle(cur.pcmChunks);
                this.latestDecodedPcm = decodedPcm;
                const summary = 'Test request captured · Nothing sent';
                cur.ackSummary = summary;
                this.latestReceipt = summary;
                this.emit();
                queueMicrotask(() => {
                  if (readyState !== 1) return;
                  sock.onmessage?.({
                    data: JSON.stringify({
                      v: 1,
                      type: 'tool.result',
                      utterance_id: cur.utteranceId,
                      tool: 'mock_test_ack',
                      status: 'ok',
                      summary,
                    }),
                  } as MessageEvent);
                });
              } else {
                this.clearLatestReplay(false);
              }
            }
          }
          return;
        }

        // Binary audio frame: decode via the real VoiceProtocol frame decoder.
        const rawBytes =
          data instanceof ArrayBuffer
            ? new Uint8Array(data)
            : ArrayBuffer.isView(data)
              ? new Uint8Array(data.buffer, data.byteOffset, data.byteLength)
              : new Uint8Array(0);
        let payload: Uint8Array;
        try {
          payload = decodeAudioFrame(rawBytes).payload;
        } catch {
          return;
        }
        const pcmBytes = payload.byteLength;
        if (!this.activeUtterance) {
          this.preActivationBinaryBytes += pcmBytes;
          return;
        }
        const sampleCount = pcmBytes >> 1;
        const view = new DataView(payload.buffer, payload.byteOffset, sampleCount * 2);
        const decodedSamples = new Int16Array(sampleCount);
        for (let i = 0; i < sampleCount; i++) {
          decodedSamples[i] = view.getInt16(i * 2, true);
        }
        this.activeUtterance.frames++;
        this.activeUtterance.pcmBytes += pcmBytes;
        this.activeUtterance.pcmChunks.push(decodedSamples);
      },
      close: (code = 1000, reason = ''): void => {
        if (readyState === 3) return;
        readyState = 3;
        sock.onclose?.({ code, reason } as CloseEvent);
      },
    };

    queueMicrotask(() => {
      if (readyState !== 0) return;
      readyState = 1;
      sock.onopen?.(new Event('open'));
    });

    return sock as unknown as WebSocket;
  }
}
