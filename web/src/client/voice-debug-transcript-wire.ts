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
 * WebSocket-side lease tracking for the opt-in Voice debug transcript
 * (`ptone/scion#12597`, slice S2b). A leaf module: it only composes the pure
 * S2a contract helpers and owns the fail-closed decode-error fence.
 *
 * A malformed `debug.transcript.state` frame never leaves an already-active
 * lease active: it is fenced exactly like an inactive frame at the current
 * epoch (no raw payload is copied) and stays fenced until an explicit user
 * Start. Capture stays disabled by default.
 */

import {
  INITIAL_DEBUG_LEASE_STATE,
  buildDebugPlaybackStatusFrame,
  canonicalStopFromWs,
  decodeDebugTranscriptState,
  isDebugLeaseAuthorized,
  markExplicitStart,
  reduceDebugTranscriptState,
  type DebugLeaseIgnoreReason,
  type DebugLeaseState,
  type DebugPlaybackStatusFrame,
  type DebugPlaybackStatusInput,
  type DebugTranscriptStateFrame,
} from './voice-debug-transcript-contract.js';

export type DebugWireFrameResult =
  | { readonly kind: 'applied'; readonly active: boolean }
  | { readonly kind: 'ignored'; readonly reason: DebugLeaseIgnoreReason | 'epoch_mismatch' }
  | { readonly kind: 'fenced' };

/** Returns a fenced inactive state at the current epoch; never extends a cutoff. */
function fencedState(state: DebugLeaseState): DebugLeaseState {
  return {
    sessionEpoch: state.sessionEpoch,
    active: false,
    captureExpiresAt: null,
    expiresAt: null,
    awaitingExplicitStart: true,
    explicitStartPending: false,
    stop: canonicalStopFromWs(undefined),
  };
}

export class DebugTranscriptWire {
  private state: DebugLeaseState = INITIAL_DEBUG_LEASE_STATE;
  /**
   * A valid current-epoch active frame that arrived before the user's Start was
   * confirmed. Applied only if a successful Start follows in the same session;
   * dropped by any fence, inactive frame or session change.
   */
  private deferredActive: DebugTranscriptStateFrame | null = null;

  /** Bumped on every active/inactive transition so a playback can be bound to one lease. */
  private generation = 0;

  private setState(next: DebugLeaseState): void {
    if (next.active !== this.state.active) this.generation++;
    this.state = next;
  }

  /** Identifies the currently authorized capture lease; 0 when none is authorized. */
  captureGeneration(nowMs: number): number {
    return this.isAuthorized(nowMs) ? this.generation : 0;
  }

  /** Socket closed or replaced: a deferred frame from that session must not survive. */
  onSessionLost(): void {
    this.deferredActive = null;
  }

  getState(): DebugLeaseState {
    return this.state;
  }

  /**
   * Handles one raw (already JSON-parsed, unvalidated) `debug.transcript.state`
   * payload. `currentEpoch` is the socket's ready epoch: a valid frame for any
   * other epoch is ignored without touching state, while a malformed frame
   * always fences.
   */
  onFrame(raw: unknown, currentEpoch?: number): DebugWireFrameResult {
    const decoded = decodeDebugTranscriptState(raw);
    if (!decoded.ok) {
      this.fence();
      return { kind: 'fenced' };
    }
    if (currentEpoch !== undefined && decoded.value.epoch !== currentEpoch) {
      return { kind: 'ignored', reason: 'epoch_mismatch' };
    }
    if (!decoded.value.active) this.deferredActive = null;
    const reduction = reduceDebugTranscriptState(this.state, decoded.value);
    this.setState(reduction.state);
    if (!reduction.applied) {
      if (reduction.ignored === 'restart_requires_user_start') {
        this.deferredActive = decoded.value;
      }
      return { kind: 'ignored', reason: reduction.ignored ?? 'stale_epoch' };
    }
    if (!reduction.state.active) notifyDebugLeaseFenced();
    return { kind: 'applied', active: reduction.state.active };
  }

  /** Synchronously stops the lease; idempotent. */
  fence(): void {
    this.deferredActive = null;
    this.setState(fencedState(this.state));
    notifyDebugLeaseFenced();
  }

  /**
   * Records a successful, still-current Start so the next active frame may
   * enable the lease. An active frame that raced ahead of the Start response is
   * applied now.
   */
  markExplicitStart(): void {
    this.setState(markExplicitStart(this.state));
    const deferred = this.deferredActive;
    this.deferredActive = null;
    if (deferred) this.setState(reduceDebugTranscriptState(this.state, deferred).state);
  }

  /**
   * New socket or session: drops lease authorization and the epoch but keeps an
   * existing "awaiting explicit Start" fence so a reconnect never auto-restarts.
   */
  resetForNewSession(): void {
    const wasActive = this.state.active;
    this.deferredActive = null;
    this.setState({
      ...INITIAL_DEBUG_LEASE_STATE,
      awaitingExplicitStart: this.state.awaitingExplicitStart,
    });
    if (wasActive) notifyDebugLeaseFenced();
  }

  isAuthorized(nowMs: number): boolean {
    return isDebugLeaseAuthorized(this.state, nowMs);
  }

  buildPlaybackStatus(
    nowMs: number,
    input: DebugPlaybackStatusInput
  ): DebugPlaybackStatusFrame | null {
    return buildDebugPlaybackStatusFrame(this.state, nowMs, input);
  }
}

// ---------------------------------------------------------------------------
// Leaf-module bridge to the debug transcript controller (which imports the
// voice controller, so the voice controller cannot import it back).
// ---------------------------------------------------------------------------

const fenceListeners = new Set<() => void>();
const explicitStartListeners = new Set<() => void>();
let reportingGate: (() => boolean) | null = null;

/** Subscribes to WS-driven lease fences (decode error, inactive frame, reset). */
export function onDebugLeaseFenced(listener: () => void): () => void {
  fenceListeners.add(listener);
  return () => {
    fenceListeners.delete(listener);
  };
}

function notifyDebugLeaseFenced(): void {
  for (const l of [...fenceListeners]) {
    try {
      l();
    } catch {
      // A listener failure must never undo the fence.
    }
  }
}

/** The debug transcript controller registers its HTTP-side reporting gate here. */
export function setDebugReportingGate(
  gate: (() => boolean) | null,
  onlyIfCurrent?: () => boolean
): void {
  // Compare-and-clear: a disposed controller never removes a newer one's gate.
  if (onlyIfCurrent !== undefined && reportingGate !== onlyIfCurrent) return;
  reportingGate = gate;
}

/** Fail closed: no registered gate means no reporting. */
export function debugReportingGateOpen(): boolean {
  return reportingGate?.() === true;
}

const sessionLostListeners = new Set<() => void>();

/** Subscribes to socket close/replacement (invalidates any in-flight Start). */
export function onDebugSessionLost(listener: () => void): () => void {
  sessionLostListeners.add(listener);
  return () => {
    sessionLostListeners.delete(listener);
  };
}

export function notifyDebugSessionLost(): void {
  for (const l of [...sessionLostListeners]) l();
}

/** Subscribes to a successful, current Start (debug controller -> wire). */
export function onDebugExplicitStart(listener: () => void): () => void {
  explicitStartListeners.add(listener);
  return () => {
    explicitStartListeners.delete(listener);
  };
}

export function notifyDebugExplicitStart(): void {
  for (const l of [...explicitStartListeners]) l();
}
