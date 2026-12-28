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
} from './voice-debug-transcript-contract.js';

export type DebugWireFrameResult =
  | { readonly kind: 'applied'; readonly active: boolean }
  | { readonly kind: 'ignored'; readonly reason: DebugLeaseIgnoreReason }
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

  getState(): DebugLeaseState {
    return this.state;
  }

  /** Handles one raw (already JSON-parsed, unvalidated) `debug.transcript.state` payload. */
  onFrame(raw: unknown): DebugWireFrameResult {
    const decoded = decodeDebugTranscriptState(raw);
    if (!decoded.ok) {
      this.fence();
      return { kind: 'fenced' };
    }
    const reduction = reduceDebugTranscriptState(this.state, decoded.value);
    this.state = reduction.state;
    if (!reduction.applied) {
      return { kind: 'ignored', reason: reduction.ignored ?? 'stale_epoch' };
    }
    if (!reduction.state.active) notifyDebugLeaseFenced();
    return { kind: 'applied', active: reduction.state.active };
  }

  /** Synchronously stops the lease; idempotent. */
  fence(): void {
    this.state = fencedState(this.state);
    notifyDebugLeaseFenced();
  }

  /** Records the user's explicit Start so the next active frame may enable the lease. */
  markExplicitStart(): void {
    this.state = markExplicitStart(this.state);
  }

  /**
   * New socket or session: drops lease authorization and the epoch but keeps an
   * existing "awaiting explicit Start" fence so a reconnect never auto-restarts.
   */
  resetForNewSession(): void {
    const wasActive = this.state.active;
    this.state = {
      ...INITIAL_DEBUG_LEASE_STATE,
      awaitingExplicitStart: this.state.awaitingExplicitStart,
      explicitStartPending: this.state.explicitStartPending,
    };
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
export function setDebugReportingGate(gate: (() => boolean) | null): void {
  reportingGate = gate;
}

/** Fail closed: no registered gate means no reporting. */
export function debugReportingGateOpen(): boolean {
  return reportingGate?.() === true;
}

/** Subscribes to the user's explicit Start click (debug controller -> wire). */
export function onDebugExplicitStart(listener: () => void): () => void {
  explicitStartListeners.add(listener);
  return () => {
    explicitStartListeners.delete(listener);
  };
}

export function notifyDebugExplicitStart(): void {
  for (const l of [...explicitStartListeners]) l();
}
