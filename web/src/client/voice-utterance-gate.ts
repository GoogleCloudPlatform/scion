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
 * Single commit authority and ordered, paced outbox for hands-free turns.
 *
 * `UtteranceGate` is the only code allowed to enqueue `input.start` and
 * `input.end` for an automatic-turn utterance. The first transition out of the
 * open state wins; later commit/discard calls are no-ops, so a manual finish
 * racing an automatic endpoint yields exactly one `input.end`.
 *
 * `VoiceOutbox` keeps start / frame / end operations in one FIFO and drains
 * frames through a token bucket sized below the Hub input limiter, so audio
 * buffered while the socket was busy can never trip the Hub's frame limit nor
 * be reordered.
 */

import type { InputDisposition, InputEndReason } from './voice-protocol.js';

/** Why an utterance ended; the gate maps each to the existing wire reasons. */
export type GateSource =
  | 'endpoint'
  | 'stop'
  | 'submit'
  | 'too_short'
  | 'too_long'
  | 'cancel'
  | 'mic_off'
  | 'hidden'
  | 'idle'
  | 'transport_lost'
  | 'backlog_overflow';

export type OutboxOp =
  | { readonly kind: 'start'; readonly utteranceId: string; readonly streamId: number }
  | {
      readonly kind: 'frame';
      readonly utteranceId: string;
      readonly streamId: number;
      readonly sequence: number;
      readonly pcm: Uint8Array;
    }
  | {
      readonly kind: 'end';
      readonly utteranceId: string;
      readonly streamId: number;
      readonly disposition: InputDisposition;
      readonly reason: InputEndReason;
    };

export interface OutboxSink {
  start(utteranceId: string, streamId: number): boolean;
  frame(streamId: number, sequence: number, pcm: Uint8Array): boolean;
  end(
    utteranceId: string,
    streamId: number,
    disposition: InputDisposition,
    reason: InputEndReason
  ): boolean;
}

export interface OutboxOptions {
  /** Sustained frame rate; stays below the Hub default of 125 frames/s. */
  readonly framesPerSecond: number;
  /** Burst allowance; stays below the Hub default of 50 frames. */
  readonly burstFrames: number;
  /** Maximum queued frames (10 s of audio). */
  readonly maxBacklogFrames: number;
  readonly now: () => number;
  readonly frameMs: number;
}

export const DEFAULT_OUTBOX_OPTIONS = {
  framesPerSecond: 100,
  burstFrames: 40,
  maxBacklogFrames: 500,
  frameMs: 20,
} as const;

export interface OutboxSendRecord {
  readonly kind: OutboxOp['kind'];
  readonly utteranceId: string;
  readonly disposition?: InputDisposition;
}

export class VoiceOutbox {
  private readonly opts: OutboxOptions;
  private ops: OutboxOp[] = [];
  private ready = false;
  private tokens: number;
  private lastRefill: number;
  private readonly startedOnWire = new Set<string>();
  private readonly committed = new Set<string>();
  /** Called after each operation is written to the socket. */
  onSent: ((op: OutboxOp) => void) | null = null;
  /** Called when the socket refuses a write; the owner treats this as transport loss. */
  onSendFailure: (() => void) | null = null;

  constructor(
    private readonly sink: OutboxSink,
    options: Partial<OutboxOptions> & Pick<OutboxOptions, 'now'>
  ) {
    this.opts = { ...DEFAULT_OUTBOX_OPTIONS, ...options };
    this.tokens = this.opts.burstFrames;
    this.lastRefill = this.opts.now();
  }

  get isReady(): boolean {
    return this.ready;
  }

  get pendingFrames(): number {
    let n = 0;
    for (const op of this.ops) if (op.kind === 'frame') n++;
    return n;
  }

  get pendingBacklogMs(): number {
    return this.pendingFrames * this.opts.frameMs;
  }

  get isEmpty(): boolean {
    return this.ops.length === 0;
  }

  /** Number of committed utterances whose `input.end` has not yet been written. */
  get pendingCommits(): number {
    let n = 0;
    for (const op of this.ops) if (op.kind === 'end' && op.disposition === 'commit') n++;
    return n;
  }

  /** Utterance ids whose commit has been queued but not yet written. */
  pendingCommitIds(): string[] {
    const ids: string[] = [];
    for (const op of this.ops) {
      if (op.kind === 'end' && op.disposition === 'commit') ids.push(op.utteranceId);
    }
    return ids;
  }

  isStartedOnWire(utteranceId: string): boolean {
    return this.startedOnWire.has(utteranceId);
  }

  setReady(ready: boolean): void {
    this.ready = ready;
    if (ready) {
      this.lastRefill = this.opts.now();
      this.drain();
    }
  }

  /** Returns false (and enqueues nothing) when a frame would exceed the backlog bound. */
  enqueue(op: OutboxOp): boolean {
    if (op.kind === 'frame' && this.pendingFrames >= this.opts.maxBacklogFrames) return false;
    if (op.kind === 'end' && op.disposition === 'commit') this.committed.add(op.utteranceId);
    this.ops.push(op);
    this.drain();
    return true;
  }

  /**
   * Withdraws every unsent operation of an uncommitted utterance. When its
   * `input.start` already reached the Hub, a single discard `input.end` follows
   * so the Hub releases the capture. Committed utterances are untouched.
   */
  abort(utteranceId: string, reason: InputEndReason, notifyHub: boolean): void {
    if (this.committed.has(utteranceId)) return;
    this.ops = this.ops.filter((op) => op.utteranceId !== utteranceId);
    const started = this.startedOnWire.has(utteranceId);
    this.startedOnWire.delete(utteranceId);
    if (started && notifyHub) {
      const streamId = this.streamIds.get(utteranceId) ?? 0;
      this.ops.push({
        kind: 'end',
        utteranceId,
        streamId,
        disposition: 'discard',
        reason,
      });
      this.drain();
    }
    this.streamIds.delete(utteranceId);
  }

  private readonly streamIds = new Map<string, number>();

  /** Drops everything that has not been written (transport loss, teardown). */
  clear(): void {
    this.ops = [];
    this.startedOnWire.clear();
    this.committed.clear();
    this.streamIds.clear();
  }

  private refill(): void {
    const now = this.opts.now();
    const elapsed = Math.max(0, now - this.lastRefill);
    this.lastRefill = now;
    this.tokens = Math.min(
      this.opts.burstFrames,
      this.tokens + (elapsed * this.opts.framesPerSecond) / 1000
    );
  }

  /** Writes as many queued operations as the socket and rate budget allow. */
  drain(): void {
    if (!this.ready) return;
    this.refill();
    while (this.ops.length > 0) {
      const op = this.ops[0];
      let ok: boolean;
      if (op.kind === 'frame') {
        if (this.tokens < 1) return;
        ok = this.sink.frame(op.streamId, op.sequence, op.pcm);
        if (ok) this.tokens -= 1;
      } else if (op.kind === 'start') {
        ok = this.sink.start(op.utteranceId, op.streamId);
        if (ok) {
          this.startedOnWire.add(op.utteranceId);
          this.streamIds.set(op.utteranceId, op.streamId);
        }
      } else {
        ok = this.sink.end(op.utteranceId, op.streamId, op.disposition, op.reason);
        if (ok) {
          this.startedOnWire.delete(op.utteranceId);
          this.committed.delete(op.utteranceId);
          this.streamIds.delete(op.utteranceId);
        }
      }
      if (!ok) {
        this.onSendFailure?.();
        return;
      }
      this.ops.shift();
      this.onSent?.(op);
    }
  }

  /** Milliseconds until another frame can be sent, or null when nothing is waiting on rate. */
  nextDrainDelayMs(): number | null {
    if (!this.ready || this.ops.length === 0) return null;
    const head = this.ops[0];
    if (head.kind !== 'frame' || this.tokens >= 1) return 0;
    return Math.max(1, Math.ceil(((1 - this.tokens) * 1000) / this.opts.framesPerSecond));
  }
}

export type GateState = 'idle' | 'open';

export interface GateIds {
  readonly utteranceId: string;
  readonly streamId: number;
}

export interface GateResult {
  readonly utteranceId: string;
  readonly disposition: InputDisposition;
  readonly source: GateSource;
}

function commitReason(source: GateSource): InputEndReason {
  // Automatic endpoints use `eof`; explicit user finishes use `stop`.
  return source === 'endpoint' ? 'eof' : 'stop';
}

export class UtteranceGate {
  private state: GateState = 'idle';
  private current: (GateIds & { sequence: number }) | null = null;

  constructor(
    private readonly outbox: VoiceOutbox,
    private readonly allocate: () => GateIds
  ) {}

  get isOpen(): boolean {
    return this.state === 'open';
  }

  get utteranceId(): string | null {
    return this.current?.utteranceId ?? null;
  }

  /** Opens an utterance and queues its start followed by the pre-roll frames. */
  begin(frames: readonly Uint8Array[]): GateIds | null {
    if (this.state === 'open') return null;
    const ids = this.allocate();
    this.current = { ...ids, sequence: 0 };
    this.state = 'open';
    this.outbox.enqueue({ kind: 'start', ...ids });
    for (const f of frames) {
      if (!this.append(f)) return ids;
    }
    return ids;
  }

  /**
   * Queues one live frame. Returns false when the local backlog bound was hit;
   * the utterance is then discarded by the caller via `discard('backlog_overflow')`.
   */
  append(pcm: Uint8Array): boolean {
    const cur = this.current;
    if (this.state !== 'open' || !cur) return true;
    const ok = this.outbox.enqueue({
      kind: 'frame',
      utteranceId: cur.utteranceId,
      streamId: cur.streamId,
      sequence: cur.sequence,
      pcm: pcm.slice(),
    });
    if (ok) cur.sequence++;
    return ok;
  }

  /** Commits the open utterance exactly once; returns null when nothing was open. */
  commit(source: GateSource): GateResult | null {
    const cur = this.current;
    if (this.state !== 'open' || !cur) return null;
    this.state = 'idle';
    this.current = null;
    this.outbox.enqueue({
      kind: 'end',
      utteranceId: cur.utteranceId,
      streamId: cur.streamId,
      disposition: 'commit',
      reason: commitReason(source),
    });
    return { utteranceId: cur.utteranceId, disposition: 'commit', source };
  }

  /** Discards the open utterance exactly once; returns null when nothing was open. */
  discard(source: GateSource): GateResult | null {
    const cur = this.current;
    if (this.state !== 'open' || !cur) return null;
    this.state = 'idle';
    this.current = null;
    // After transport loss nothing can be written; otherwise release the Hub capture.
    this.outbox.abort(cur.utteranceId, 'cancel', source !== 'transport_lost');
    return { utteranceId: cur.utteranceId, disposition: 'discard', source };
  }
}
