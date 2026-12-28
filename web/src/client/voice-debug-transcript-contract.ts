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
 * Pure, side-effect-free wire contract for the opt-in Voice debug transcript
 * lease (`ptone/scion#12597`, slice S2a).
 *
 * Nothing here is wired into the WebSocket client, the voice controller or the
 * page: it only decodes and validates frames, maps the two stop-reason
 * vocabularies onto one canonical UI vocabulary, tracks Hub epochs, and builds
 * content-free playback status frames. Capture stays disabled by default.
 *
 * Vocabulary rules:
 * - Canonical UI state is `stopped`; the generic cause for revocation is
 *   `revoked`.
 * - HTTP status reasons (`user_stop | capture_expired | revoked`) and closed
 *   WebSocket reasons (`user_stopped | ... | standing_revoked`) are preserved
 *   verbatim at their own boundary. Standing loss is only ever inferred from
 *   the WebSocket `standing_revoked` reason, never from a generic `revoked`.
 * - Unknown reasons map to `unknown`; raw reason text is never copied.
 */

export const DEBUG_TRANSCRIPT_CAPABILITY = 'debug_transcript_v1';
export const DEBUG_TRANSCRIPT_STATE_TYPE = 'debug.transcript.state';
export const DEBUG_PLAYBACK_STATUS_TYPE = 'debug.playback.status';

/** Closed WebSocket stop reasons (mirror of `pkg/voiceproto` `DebugTranscriptStopReason`). */
export const DEBUG_WS_STOP_REASONS = [
  'user_stopped',
  'capture_expired',
  'storage_cap_reached',
  'deleted',
  'standing_revoked',
  'disconnected',
  'account_changed',
  'experiment_disabled',
] as const;
export type DebugWsStopReason = (typeof DEBUG_WS_STOP_REASONS)[number];

/** Closed HTTP status stop reasons (Hub debug store). */
export const DEBUG_HTTP_STOP_REASONS = ['user_stop', 'capture_expired', 'revoked'] as const;
export type DebugHttpStopReason = (typeof DEBUG_HTTP_STOP_REASONS)[number];

/** Canonical, boundary-independent cause of a stopped lease. */
export type DebugStopCause =
  | 'user_stop'
  | 'capture_expired'
  | 'storage_cap_reached'
  | 'deleted'
  | 'revoked'
  | 'disconnected'
  | 'account_changed'
  | 'unknown';

export interface CanonicalStop {
  readonly state: 'stopped';
  readonly cause: DebugStopCause;
  /** True only when the closed WS reason `standing_revoked` proved standing loss. */
  readonly standingLost: boolean;
}

const WS_CAUSE: Readonly<Record<DebugWsStopReason, DebugStopCause>> = {
  user_stopped: 'user_stop',
  capture_expired: 'capture_expired',
  storage_cap_reached: 'storage_cap_reached',
  deleted: 'deleted',
  standing_revoked: 'revoked',
  disconnected: 'disconnected',
  account_changed: 'account_changed',
  experiment_disabled: 'revoked',
};

const HTTP_CAUSE: Readonly<Record<DebugHttpStopReason, DebugStopCause>> = {
  user_stop: 'user_stop',
  capture_expired: 'capture_expired',
  revoked: 'revoked',
};

function isOneOf<T extends string>(list: readonly T[], v: unknown): v is T {
  return typeof v === 'string' && (list as readonly string[]).includes(v);
}

export function canonicalStopFromWs(reason: unknown): CanonicalStop {
  if (!isOneOf(DEBUG_WS_STOP_REASONS, reason)) {
    return { state: 'stopped', cause: 'unknown', standingLost: false };
  }
  return { state: 'stopped', cause: WS_CAUSE[reason], standingLost: reason === 'standing_revoked' };
}

export function canonicalStopFromHttp(reason: unknown): CanonicalStop {
  if (!isOneOf(DEBUG_HTTP_STOP_REASONS, reason)) {
    return { state: 'stopped', cause: 'unknown', standingLost: false };
  }
  return { state: 'stopped', cause: HTTP_CAUSE[reason], standingLost: false };
}

// ---------------------------------------------------------------------------
// debug.transcript.state decoding
// ---------------------------------------------------------------------------

export interface DebugTranscriptStateFrame {
  readonly epoch: number;
  readonly active: boolean;
  readonly captureExpiresAt: string | null;
  readonly expiresAt: string | null;
  /** Verbatim closed WS reason; null when absent. */
  readonly stopReason: DebugWsStopReason | null;
}

export type DecodeResult<T> =
  | { readonly ok: true; readonly value: T }
  | { readonly ok: false; readonly error: string };

function fail<T>(error: string): DecodeResult<T> {
  return { ok: false, error };
}

function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === 'object' && v !== null && !Array.isArray(v);
}

const RFC3339 =
  /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.\d+)?(?:Z|[+-](\d{2}):(\d{2}))$/;

function isLeapYear(y: number): boolean {
  return (y % 4 === 0 && y % 100 !== 0) || y % 400 === 0;
}

/** Strict RFC3339 with real calendar dates and time ranges (no 24:00, no Feb 30). */
function isRfc3339(v: unknown): v is string {
  if (typeof v !== 'string') return false;
  const m = RFC3339.exec(v);
  if (!m) return false;
  const [year, month, day, hour, minute, second] = m.slice(1, 7).map(Number);
  const offH = m[7] === undefined ? 0 : Number(m[7]);
  const offM = m[8] === undefined ? 0 : Number(m[8]);
  if (month < 1 || month > 12) return false;
  const dim = [31, isLeapYear(year) ? 29 : 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31];
  if (day < 1 || day > dim[month - 1]) return false;
  if (hour > 23 || minute > 59 || second > 59) return false;
  if (offH > 23 || offM > 59) return false;
  return Number.isFinite(Date.parse(v));
}

function optionalTimestamp(v: unknown, name: string): DecodeResult<string | null> {
  if (v === undefined || v === null || v === '') return { ok: true, value: null };
  if (!isRfc3339(v)) return fail(`invalid ${name}`);
  return { ok: true, value: v };
}

/**
 * Strictly decodes a Hub `debug.transcript.state` frame. Never throws.
 *
 * S2b callers MUST treat a decode error (including `active: true` with a
 * `stop_reason`, or an `active` frame without a valid capture cutoff) as a
 * fence/stop, never ignore it.
 *
 * Fields outside the schema (including any owner/user field) are ignored.
 */
export function decodeDebugTranscriptState(raw: unknown): DecodeResult<DebugTranscriptStateFrame> {
  if (!isRecord(raw)) return fail('frame is not an object');
  if (raw.v !== 1) return fail('unsupported protocol version');
  if (raw.type !== DEBUG_TRANSCRIPT_STATE_TYPE) return fail('unexpected message type');
  const epoch = raw.epoch;
  if (typeof epoch !== 'number' || !Number.isSafeInteger(epoch) || epoch < 1) {
    return fail('epoch must be an integer >= 1');
  }
  if (typeof raw.active !== 'boolean') return fail('active must be a boolean');
  let stopReason: DebugWsStopReason | null = null;
  if (raw.stop_reason !== undefined && raw.stop_reason !== '') {
    if (!isOneOf(DEBUG_WS_STOP_REASONS, raw.stop_reason)) return fail('invalid stop_reason');
    stopReason = raw.stop_reason;
  }
  if (raw.active && stopReason !== null) return fail('active frame carries stop_reason');
  const capture = optionalTimestamp(raw.capture_expires_at, 'capture_expires_at');
  if (!capture.ok) return capture;
  if (raw.active && capture.value === null) return fail('active frame lacks capture_expires_at');
  const expires = optionalTimestamp(raw.expires_at, 'expires_at');
  if (!expires.ok) return expires;
  return {
    ok: true,
    value: {
      epoch,
      active: raw.active,
      captureExpiresAt: capture.value,
      expiresAt: expires.value,
      stopReason,
    },
  };
}

// ---------------------------------------------------------------------------
// Epoch-monotonic lease state (no automatic restart)
// ---------------------------------------------------------------------------

export interface DebugLeaseState {
  readonly sessionEpoch: number;
  readonly active: boolean;
  readonly captureExpiresAt: string | null;
  readonly expiresAt: string | null;
  /** Set once an inactive frame is applied; cleared only by an explicit user Start. */
  readonly awaitingExplicitStart: boolean;
  /** Set by `markExplicitStart`; lets exactly the next active frame through. */
  readonly explicitStartPending: boolean;
  readonly stop: CanonicalStop | null;
}

export const INITIAL_DEBUG_LEASE_STATE: DebugLeaseState = Object.freeze({
  sessionEpoch: 0,
  active: false,
  captureExpiresAt: null,
  expiresAt: null,
  awaitingExplicitStart: false,
  explicitStartPending: false,
  stop: null,
});

export type DebugLeaseIgnoreReason = 'stale_epoch' | 'restart_requires_user_start';

export interface DebugLeaseReduction {
  readonly state: DebugLeaseState;
  readonly applied: boolean;
  readonly ignored?: DebugLeaseIgnoreReason;
}

/** Records the user's explicit Start click so the next active frame may re-enable the lease. */
export function markExplicitStart(state: DebugLeaseState): DebugLeaseState {
  return { ...state, explicitStartPending: true };
}

function earlier(a: string | null, b: string | null): string | null {
  if (a === null) return b;
  if (b === null) return a;
  return Date.parse(b) < Date.parse(a) ? b : a;
}

/**
 * Applies a decoded state frame. \`frame.epoch\` is the Hub *session
 * connection* epoch (not a per-frame sequence), so several frames legitimately
 * share one epoch.
 * - Any frame with an older epoch is ignored; an older epoch never un-fences.
 * - An inactive frame at the current or a newer epoch applies immediately,
 *   cancels a pending Start and fences later active frames.
 * - After an inactive frame, active frames are ignored unless the user
 *   explicitly started a new lease (reconnects and gate recovery never restart).
 * - Re-delivery of the same lease (repeat or reconnect) never extends deadlines.
 */
export function reduceDebugTranscriptState(
  state: DebugLeaseState,
  frame: DebugTranscriptStateFrame
): DebugLeaseReduction {
  if (frame.epoch < state.sessionEpoch) {
    return { state, applied: false, ignored: 'stale_epoch' };
  }
  if (!frame.active) {
    return {
      applied: true,
      state: {
        sessionEpoch: frame.epoch,
        active: false,
        captureExpiresAt: null,
        expiresAt: frame.expiresAt,
        awaitingExplicitStart: true,
        explicitStartPending: false,
        stop: canonicalStopFromWs(frame.stopReason),
      },
    };
  }
  if (state.awaitingExplicitStart && !state.explicitStartPending) {
    return {
      state: { ...state, sessionEpoch: frame.epoch },
      applied: false,
      ignored: 'restart_requires_user_start',
    };
  }
  const sameLease = state.active;
  return {
    applied: true,
    state: {
      sessionEpoch: frame.epoch,
      active: true,
      captureExpiresAt: sameLease
        ? earlier(state.captureExpiresAt, frame.captureExpiresAt)
        : frame.captureExpiresAt,
      expiresAt: sameLease ? earlier(state.expiresAt, frame.expiresAt) : frame.expiresAt,
      awaitingExplicitStart: false,
      explicitStartPending: false,
      stop: null,
    },
  };
}

/**
 * True only while the lease is active AND a valid bounded capture cutoff exists
 * that has not passed. Fails closed on a missing/invalid cutoff or clock.
 */
export function isDebugLeaseAuthorized(state: DebugLeaseState, nowMs: number): boolean {
  if (!state.active || !Number.isFinite(nowMs)) return false;
  if (!isRfc3339(state.captureExpiresAt)) return false;
  return nowMs < Date.parse(state.captureExpiresAt);
}

// ---------------------------------------------------------------------------
// debug.playback.status (client -> Hub), content-free
// ---------------------------------------------------------------------------

export const DEBUG_CUE_STATUSES = ['ok', 'failed', 'skipped', 'unavailable'] as const;
export const DEBUG_SPEECH_STATUSES = [
  'ok',
  'partial',
  'interrupted',
  'failed',
  'skipped',
  'unavailable',
] as const;
export const DEBUG_PLAYBACK_REASONS = [
  'audio_context_failed',
  'worklet_failed',
  'away_while_hidden',
  'interrupted',
  'superseded',
] as const;
/** Mirror of `voiceproto.MaxIdentifierLen`. */
export const DEBUG_MAX_IDENTIFIER_LEN = 128;

export type DebugCueStatus = (typeof DEBUG_CUE_STATUSES)[number];
export type DebugSpeechStatus = (typeof DEBUG_SPEECH_STATUSES)[number];
export type DebugPlaybackReason = (typeof DEBUG_PLAYBACK_REASONS)[number];

export interface DebugPlaybackStatusInput {
  readonly playbackId?: string;
  readonly generation?: number;
  readonly cue?: DebugCueStatus;
  readonly speech?: DebugSpeechStatus;
  readonly reason?: DebugPlaybackReason;
}

export interface DebugPlaybackStatusFrame {
  readonly v: 1;
  readonly type: typeof DEBUG_PLAYBACK_STATUS_TYPE;
  readonly epoch: number;
  readonly playback_id?: string;
  readonly generation?: number;
  readonly cue_playback?: DebugCueStatus;
  readonly speech_playback?: DebugSpeechStatus;
  readonly reason?: DebugPlaybackReason;
}

/**
 * Builds a playback status frame, or returns null when reporting is not
 * authorized (lease inactive/expired) or the input would fail Hub validation.
 * Authorization is evaluated for every reason, including `away_while_hidden`.
 */
export function buildDebugPlaybackStatusFrame(
  state: DebugLeaseState,
  nowMs: number,
  input: DebugPlaybackStatusInput
): DebugPlaybackStatusFrame | null {
  if (!isDebugLeaseAuthorized(state, nowMs) || state.sessionEpoch < 1) return null;
  if (input.cue === undefined && input.speech === undefined) return null;
  if (input.cue !== undefined && !isOneOf(DEBUG_CUE_STATUSES, input.cue)) return null;
  if (input.speech !== undefined && !isOneOf(DEBUG_SPEECH_STATUSES, input.speech)) return null;
  if (input.reason !== undefined && !isOneOf(DEBUG_PLAYBACK_REASONS, input.reason)) return null;
  if (input.playbackId !== undefined && input.playbackId.length > DEBUG_MAX_IDENTIFIER_LEN) {
    return null;
  }
  if (
    input.generation !== undefined &&
    (!Number.isSafeInteger(input.generation) || input.generation < 0)
  ) {
    return null;
  }
  return {
    v: 1,
    type: DEBUG_PLAYBACK_STATUS_TYPE,
    epoch: state.sessionEpoch,
    ...(input.playbackId ? { playback_id: input.playbackId } : {}),
    ...(input.generation ? { generation: input.generation } : {}),
    ...(input.cue ? { cue_playback: input.cue } : {}),
    ...(input.speech ? { speech_playback: input.speech } : {}),
    ...(input.reason ? { reason: input.reason } : {}),
  };
}

// ---------------------------------------------------------------------------
// HTTP boundary: status and error envelope
// ---------------------------------------------------------------------------

export interface DebugHttpError {
  readonly code: string;
  readonly message: string;
}

/** Decodes the nested `{"error":{"code","message"}}` envelope. Returns null otherwise. */
export function decodeDebugHttpError(raw: unknown): DebugHttpError | null {
  if (!isRecord(raw) || !isRecord(raw.error)) return null;
  const { code, message } = raw.error;
  if (typeof code !== 'string' || code === '' || typeof message !== 'string') return null;
  return { code, message };
}

export interface DebugHttpStatusView {
  readonly active: boolean;
  readonly stop: CanonicalStop | null;
  /** Verbatim HTTP reason for boundary preservation; null when absent. */
  readonly httpStopReason: DebugHttpStopReason | null;
}

/** Interprets a Hub status payload. `active:false` always fences immediately. */
export function interpretDebugHttpStatus(raw: unknown): DecodeResult<DebugHttpStatusView> {
  if (!isRecord(raw) || typeof raw.active !== 'boolean') return fail('invalid status');
  if (raw.active) return { ok: true, value: { active: true, stop: null, httpStopReason: null } };
  const reason = raw.stop_reason;
  if (reason === null || reason === undefined || reason === '') {
    return { ok: true, value: { active: false, stop: null, httpStopReason: null } };
  }
  return {
    ok: true,
    value: {
      active: false,
      stop: canonicalStopFromHttp(reason),
      httpStopReason: isOneOf(DEBUG_HTTP_STOP_REASONS, reason) ? reason : null,
    },
  };
}
