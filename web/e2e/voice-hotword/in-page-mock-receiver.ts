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
 * In-page mock Voice Live receiver for the isolated browser hotword test shell.
 *
 * Sits directly behind VoiceController's real VoiceWsClient framing layer
 * (`wsFactory`), decoding every binary frame via `decodeAudioFrame` inside the
 * same browser page with ZERO network audio traffic:
 * - Never substitutes the original microphone buffer for the decoded request.
 * - Tracks verified live socket bindings (`boundSocketCount > 0`) rather than
 *   hardcoding isolation status.
 * - Holds ONLY the latest committed decoded request in volatile memory; zeroes
 *   and discards ALL PCM copies (active chunks + latest replay buffer) on next
 *   attempt, discard, Clear, or any disarm.
 * - Never exposes raw PCM base64 in mic-test stats; synthetic offline harnesses
 *   receive per-turn decoded PCM strictly via an explicit opt-in callback.
 * - Stopping or clearing during active replay immediately stops audio playback
 *   and notifies the controller to end local replay suppression.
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

export interface DecodedMockUtteranceMeta {
  readonly utteranceId: string;
  readonly streamId: number;
  readonly trigger: string;
  frames: number;
  pcmBytes: number;
  disposition: string | null;
  reason: string | null;
  ackSummary: string | null;
}

export interface InPageMockStats {
  readonly boundSocketCount: number;
  readonly preActivationBinaryBytes: number;
  readonly hasLatestReplay: boolean;
  readonly isReplayActive: boolean;
  readonly latestReceipt: string | null;
  readonly utterances: readonly DecodedMockUtteranceMeta[];
}

export interface InPageMockReceiverOptions {
  /**
   * Optional callback invoked ONLY in synthetic offline verification harnesses
   * with a detached copy of a committed utterance's decoded PCM16 samples.
   * Never set in interactive mic-test mode.
   */
  readonly onSyntheticCommit?: (utteranceId: string, decodedPcm: Int16Array) => void;
  /** Optional hook notified whenever local replay playback starts or stops. */
  readonly onReplayStateChange?: (active: boolean) => void;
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

function zeroAndClearChunks(chunks: Int16Array[]): void {
  for (const c of chunks) c.fill(0);
  chunks.length = 0;
}

export type InPageMockListener = () => void;

export class InPageMockReceiver {
  boundSocketCount = 0;
  preActivationBinaryBytes = 0;
  utterances: DecodedMockUtteranceMeta[] = [];
  private activeUtterance: DecodedMockUtteranceMeta | null = null;
  private activePcmChunks: Int16Array[] = [];
  private latestDecodedPcm: Int16Array | null = null;
  private latestReceipt: string | null = null;
  private replayCtx: AudioContext | null = null;
  private replaySource: AudioBufferSourceNode | null = null;
  private replayBuffer: AudioBuffer | null = null;
  private replayActive = false;
  private replayStarting = false;
  private replayToken = 0;
  private activeReplayCallback: ((active: boolean) => void) | null = null;
  private replayResolve: ((played: boolean) => void) | null = null;
  private readonly onSyntheticCommit:
    | ((utteranceId: string, decodedPcm: Int16Array) => void)
    | null;
  private readonly defaultReplayCallback: ((active: boolean) => void) | null;
  private readonly listeners = new Set<InPageMockListener>();

  constructor(options: InPageMockReceiverOptions = {}) {
    this.onSyntheticCommit = options.onSyntheticCommit ?? null;
    this.defaultReplayCallback = options.onReplayStateChange ?? null;
  }

  subscribe(fn: InPageMockListener): () => void {
    this.listeners.add(fn);
    return () => this.listeners.delete(fn);
  }

  private emit(): void {
    for (const fn of this.listeners) fn();
  }

  /** True only after at least one VoiceController socket has actually bound here. */
  get isTransportBound(): boolean {
    return this.boundSocketCount > 0;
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

  /**
   * Zeroes and discards ALL volatile PCM buffers (both latest replay and any
   * in-flight chunks) and immediately stops active replay + ends suppression.
   */
  clearLatestReplay(clearReceipt = false): void {
    this.stopReplay();
    if (this.latestDecodedPcm) {
      this.latestDecodedPcm.fill(0);
      this.latestDecodedPcm = null;
    }
    zeroAndClearChunks(this.activePcmChunks);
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
      boundSocketCount: this.boundSocketCount,
      preActivationBinaryBytes: this.preActivationBinaryBytes,
      hasLatestReplay: this.hasLatestReplay,
      isReplayActive: this.replayActive,
      latestReceipt: this.latestReceipt,
      utterances: this.utterances.map((u) => ({ ...u })),
    };
  }

  private zeroReplayBuffer(): void {
    const buf = this.replayBuffer;
    this.replayBuffer = null;
    if (!buf) return;
    for (let chIdx = 0; chIdx < buf.numberOfChannels; chIdx++) {
      buf.getChannelData(chIdx).fill(0);
    }
  }

  /**
   * Explicitly plays back ONLY the latest volatile decoded request (never the
   * raw mic buffer), notifying the controller so hotword detection stays
   * suppressed during playback and its acoustic tail.
   */
  async playLatestReplay(onReplayState?: (active: boolean) => void): Promise<boolean> {
    const pcm = this.latestDecodedPcm;
    if (!pcm || pcm.length === 0) return false;
    // Re-entrancy guard: ignore overlapping play calls while resuming or playing.
    if (this.replayStarting || this.replayActive) return false;
    const notifyReplay = onReplayState ?? this.defaultReplayCallback;
    if (typeof AudioContext === 'undefined') return false;
    const token = ++this.replayToken;
    this.replayStarting = true;
    try {
      if (!this.replayCtx || this.replayCtx.state === 'closed') {
        this.replayCtx = new AudioContext({ sampleRate: 24000 });
      }
      const ctx = this.replayCtx;
      if (ctx.state === 'suspended') {
        await ctx.resume();
      }
      // Re-check after awaiting resume in case Stop/Clear/disarm/close ran meanwhile.
      if (
        token !== this.replayToken ||
        !this.latestDecodedPcm ||
        this.latestDecodedPcm !== pcm ||
        pcm.length === 0
      ) {
        if (token === this.replayToken) {
          this.replayStarting = false;
        }
        return false;
      }
      const buf = ctx.createBuffer(1, pcm.length, 24000);
      const ch = buf.getChannelData(0);
      for (let i = 0; i < pcm.length; i++) {
        ch[i] = pcm[i] / 32768;
      }
      const src = ctx.createBufferSource();
      src.buffer = buf;
      src.connect(ctx.destination);
      this.replayBuffer = buf;
      this.replaySource = src;
      this.replayStarting = false;
      this.replayActive = true;
      this.activeReplayCallback = notifyReplay;
      notifyReplay?.(true);
      this.emit();

      return await new Promise<boolean>((resolve) => {
        this.replayResolve = resolve;
        src.onended = () => {
          if (this.replaySource === src) {
            src.onended = null;
            this.replaySource = null;
            this.zeroReplayBuffer();
            this.replayActive = false;
            const cb = this.activeReplayCallback;
            this.activeReplayCallback = null;
            const done = this.replayResolve;
            this.replayResolve = null;
            cb?.(false);
            this.emit();
            done?.(true);
          }
        };
        src.start();
      });
    } catch {
      // Ignore stale failures (e.g. a deferred ctx.resume() rejecting after Stop
      // and a newer replay started) so they cannot clobber the active replay.
      if (token !== this.replayToken) {
        return false;
      }
      const src = this.replaySource;
      this.replaySource = null;
      if (src) {
        try {
          src.onended = null;
          src.stop();
        } catch {
          // Ignore if source never started.
        }
      }
      this.zeroReplayBuffer();
      this.replayStarting = false;
      this.replayActive = false;
      this.activeReplayCallback = null;
      const done = this.replayResolve;
      this.replayResolve = null;
      notifyReplay?.(false);
      this.emit();
      done?.(false);
      return false;
    }
  }

  /** Stops any active replay immediately, zeroes its AudioBuffer, resolves pending promise, and ends suppression. */
  stopReplay(onReplayState?: (active: boolean) => void): void {
    this.replayToken++;
    this.replayStarting = false;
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
    this.zeroReplayBuffer();
    const done = this.replayResolve;
    this.replayResolve = null;
    if (this.replayActive) {
      this.replayActive = false;
      const cb = onReplayState ?? this.activeReplayCallback ?? this.defaultReplayCallback;
      this.activeReplayCallback = null;
      cb?.(false);
      this.emit();
    }
    done?.(false);
  }

  /** Creates an in-memory WebSocket-compatible transport bound to this receiver. */
  createSocket(): WebSocket {
    this.boundSocketCount++;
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
                  capabilities: ['spoken_confirm_v1'],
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
            // Next attempt zeroes and clears any previous volatile replay + chunks immediately.
            this.clearLatestReplay(false);
            const rec: DecodedMockUtteranceMeta = {
              utteranceId: typeof msg.utterance_id === 'string' ? msg.utterance_id : '',
              streamId: typeof msg.stream_id === 'number' ? msg.stream_id : 0,
              trigger: typeof msg.trigger === 'string' ? msg.trigger : 'unknown',
              frames: 0,
              pcmBytes: 0,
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
                // Store ONLY the decoded received PCM16 frames in volatile memory,
                // then immediately zero and release the temporary chunk array.
                const decodedPcm = int16ChunksToSingle(this.activePcmChunks);
                zeroAndClearChunks(this.activePcmChunks);
                if (this.latestDecodedPcm) {
                  this.latestDecodedPcm.fill(0);
                }
                this.latestDecodedPcm = decodedPcm;
                if (this.onSyntheticCommit) {
                  this.onSyntheticCommit(cur.utteranceId, decodedPcm.slice());
                }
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
        this.activePcmChunks.push(decodedSamples);
        // Acknowledge received frames in batches of 4 so flow-control credit stays
        // healthy on long (>3 s) requests just like the real Voice Live server.
        if (this.activeUtterance.frames % 4 === 0) {
          const ackStreamId = this.activeUtterance.streamId;
          const ackSeq = this.activeUtterance.frames - 1;
          queueMicrotask(() => {
            if (readyState !== 1) return;
            sock.onmessage?.({
              data: JSON.stringify({
                v: 1,
                type: 'input.ack',
                stream_id: ackStreamId,
                ack_seq: ackSeq,
              }),
            } as MessageEvent);
          });
        }
      },
      close: (code = 1000, reason = ''): void => {
        if (readyState === 3) return;
        readyState = 3;
        // Purge all volatile PCM copies and stop any active replay on socket close
        // regardless of hotword arming state; late frames are ignored once closed.
        this.activeUtterance = null;
        this.clearLatestReplay(false);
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
