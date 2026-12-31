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
 * Bounded, content-free browser diagnostics store for Voice Mode (ptone/scion#12589).
 *
 * Privacy invariants:
 * - Tab memory only: never writes to localStorage, sessionStorage, or IndexedDB.
 * - Strictly closed-set enums, monotonic elapsed ms, and opaque support refs (vref-/vt-/vr-/vp-).
 * - Never stores or exports audio, transcripts, prompts, message contents, deviceLabel,
 *   user/agent/project/conversation/message/reply/session IDs, URLs, credentials, or raw errors.
 * - Bounded ring buffer: max 10 attempts, max 40 stage entries per attempt, hard serialized cap < 64 KiB.
 */

import type { VoiceInputDiagnostics } from './voice-input-meter.js';

declare const __SCION_WEB_BUILD__: string | undefined;

export const DIAG_SCHEMA_VERSION = 1;
export const MAX_DIAG_ATTEMPTS = 10;
export const MAX_DIAG_STAGES_PER_ATTEMPT = 40;
export const MAX_DIAG_RECOVERABLE_ERRORS = 12;
export const MAX_DIAG_SERIALIZED_BYTES = 60 * 1024;

export type DiagTriState = 'yes' | 'no' | 'unknown';
export type DiagProviderFamily = 'gemini' | 'openai' | 'simulator' | 'none' | 'unknown';
export type DiagActivationMode = 'manual' | 'hands_free' | 'unknown';
export type DiagInitiatingSide = 'server' | 'client' | 'network' | 'unknown';
export type DiagPlaybackStatus =
  | 'ok'
  | 'failed'
  | 'interrupted'
  | 'blocked'
  | 'skipped'
  | 'unknown';
export type DiagComponent = 'voice.ws_client' | 'voice.controller' | 'voice.audio';
export type DiagStageOutcome = 'ok' | 'failed' | 'skipped' | 'interrupted' | 'unknown';
export type DiagPlaybackKind =
  | 'cue'
  | 'reply'
  | 'receipt'
  | 'catchup_recap'
  | 'proactive_digest'
  | 'proactive_update'
  | 'proactive_catchup_recap'
  | 'none';

export type DiagTiming =
  | { readonly state: 'ok'; readonly ms: number }
  | { readonly state: 'skipped' }
  | { readonly state: 'unknown' };

export type DiagCloseReason =
  | 'resume_missing'
  | 'provider_unavailable'
  | 'input_rate_limit'
  | 'control_rate_limit'
  | 'duration_limit'
  | 'size_limit'
  | 'unauthorized'
  | 'forbidden'
  | 'experiment_disabled'
  | 'hello_timeout'
  | 'superseded'
  | 'idle_timeout'
  | 'idle_timeout_in_flight_turn'
  | 'client_close'
  | 'config_changed'
  | 'server_shutdown'
  | 'protocol_error'
  | 'message_too_big'
  | 'internal_error'
  | 'network_close'
  | 'unknown';

export type DiagSpeechFailedReason =
  | 'synthesis_failed'
  | 'transcript_missing'
  | 'transcript_partial'
  | 'transcript_dense'
  | 'transcript_mismatch'
  | 'playback_start_failed'
  | 'browser_playback_failed'
  | 'unknown';

export type DiagErrorCode =
  | 'invalid_message'
  | 'stale_epoch'
  | 'stale_generation'
  | 'not_reconciled'
  | 'credit_exceeded'
  | 'provider_error'
  | 'voice_config_changed'
  | 'session_not_found'
  | 'experiment_disabled'
  | 'forbidden'
  | 'unauthorized'
  | 'speech_failed'
  | 'idle_timeout'
  | 'policy_violation'
  | 'unsupported_version'
  | 'focus_unavailable'
  | 'unknown';

export type DiagStage =
  | 'ws.connect'
  | 'ws.hello_send'
  | 'ws.ready_received'
  | 'ws.recoverable_error'
  | 'ws.closed'
  | 'capture.mic_gesture'
  | 'capture.first_frame'
  | 'capture.commit'
  | 'reply.browser_card_rendered'
  | 'reply.first_frame_received'
  | 'reply.playback_started'
  | 'reply.playback_ended'
  | 'reply.play_action_written';

export interface DiagAutoTurnsState {
  readonly requested: DiagTriState;
  readonly offered: DiagTriState;
  readonly granted: DiagTriState;
}

export interface DiagTimingsSummary {
  readonly connect: DiagTiming;
  readonly mic_to_frame: DiagTiming;
  readonly commit_to_ready: DiagTiming;
  readonly card_render: DiagTiming;
}

export interface VoiceDiagnosticsStageEntry {
  readonly seq: number;
  readonly component: DiagComponent;
  readonly stage: DiagStage;
  readonly outcome: DiagStageOutcome;
  readonly elapsed_ms: number;
  readonly stage_duration: DiagTiming;
  readonly error_code?: DiagErrorCode;
  readonly ws_closed?: boolean;
  readonly speech_failed_reason?: DiagSpeechFailedReason;
  readonly playback_kind?: DiagPlaybackKind;
}

export interface VoiceDiagnosticsRecoverableError {
  readonly seq: number;
  readonly elapsed_ms: number;
  readonly stage: 'ws.recoverable_error';
  readonly error_code: DiagErrorCode;
  readonly recoverable: true;
  readonly ws_closed: false;
  readonly speech_failed_reason: DiagSpeechFailedReason | null;
}

export type VoiceDiagnosticsAttemptStatus = 'connecting' | 'ready' | 'closed' | 'failed';

export interface VoiceDiagnosticsAttempt {
  readonly attempt_index: number;
  readonly status: VoiceDiagnosticsAttemptStatus;
  readonly support_ref: string;
  readonly diag_v1: boolean;
  readonly resumed: DiagTriState;
  readonly subprotocol: string;
  readonly build: string;
  readonly provider_family: DiagProviderFamily;
  readonly activation_mode: DiagActivationMode;
  readonly auto_turns: DiagAutoTurnsState;
  readonly ws_close_code: number | null;
  readonly close_reason: DiagCloseReason | null;
  readonly initiating_side: DiagInitiatingSide | null;
  readonly speech_failed_reason: DiagSpeechFailedReason | null;
  readonly browser_cue_playback: DiagPlaybackStatus;
  readonly browser_reply_playback: DiagPlaybackStatus;
  readonly timings: DiagTimingsSummary;
  readonly latest_stage: {
    readonly stage: DiagStage;
    readonly outcome: DiagStageOutcome;
    readonly elapsed_ms: number;
  } | null;
  readonly recoverable_errors: readonly VoiceDiagnosticsRecoverableError[];
  readonly stages: readonly VoiceDiagnosticsStageEntry[];
  readonly approx_client_utc?: string;
  readonly approx_client_utc_note?: 'approx_for_log_search_only';
}

export interface VoiceDiagnosticsSnapshot {
  readonly schema_version: 1;
  readonly build: string;
  readonly provider_family: DiagProviderFamily;
  readonly activation_mode: DiagActivationMode;
  readonly currentAttempt: VoiceDiagnosticsAttempt | null;
  readonly lastFailedAttempt: VoiceDiagnosticsAttempt | null;
  readonly attempts: readonly VoiceDiagnosticsAttempt[];
  readonly totalAttemptCount: number;
}

/** Sanitized input meter readback with deviceLabel strictly excluded. */
export type SanitizedVoiceInputDiagnostics = Omit<VoiceInputDiagnostics, 'deviceLabel'>;

export function sanitizeVoiceInputDiagnostics(
  raw: VoiceInputDiagnostics | null
): SanitizedVoiceInputDiagnostics | null {
  if (!raw) return null;
  return {
    status: raw.status,
    bucket: raw.bucket,
    level: raw.level,
    warmingUp: raw.warmingUp,
    frames: raw.frames,
    convertedPeak: raw.convertedPeak,
    convertedExactZero: raw.convertedExactZero,
    sourcePeak: raw.sourcePeak,
    sourceExactZero: raw.sourceExactZero,
    trackMuted: raw.trackMuted,
    trackEnded: raw.trackEnded,
  };
}

// Matches Hub newOpaqueRef (26-char unpadded Crockford Base32) and compact 8+ char refs;
// strictly rejects i/l/o/u, spaces, punctuation, and oversized strings.
const SUPPORT_REF_RE = /^(?:vref|vt|vr|vp)-[0-9a-hjkmnp-tv-z]{8,32}$/i;
const BUILD_ID_RE = /^[0-9a-zA-Z._-]{4,32}$/;

const ALLOWED_PROVIDER_FAMILIES: ReadonlySet<string> = new Set<DiagProviderFamily>([
  'gemini',
  'openai',
  'simulator',
  'none',
  'unknown',
]);

const ALLOWED_SUBPROTOCOLS: ReadonlySet<string> = new Set([
  'scion.voice.v1.recall',
  'scion.voice.v1.feed.tz',
  'scion.voice.v1.feed',
  'scion.voice.v1',
]);

const ALLOWED_CLOSE_REASONS: ReadonlySet<string> = new Set<DiagCloseReason>([
  'resume_missing',
  'provider_unavailable',
  'input_rate_limit',
  'control_rate_limit',
  'duration_limit',
  'size_limit',
  'unauthorized',
  'forbidden',
  'experiment_disabled',
  'hello_timeout',
  'superseded',
  'idle_timeout',
  'idle_timeout_in_flight_turn',
  'client_close',
  'config_changed',
  'server_shutdown',
  'protocol_error',
  'message_too_big',
  'internal_error',
  'network_close',
  'unknown',
]);

const ALLOWED_SPEECH_FAILED_REASONS: ReadonlySet<string> = new Set<DiagSpeechFailedReason>([
  'synthesis_failed',
  'transcript_missing',
  'transcript_partial',
  'transcript_dense',
  'transcript_mismatch',
  'playback_start_failed',
  'browser_playback_failed',
  'unknown',
]);

const ALLOWED_ERROR_CODES: ReadonlySet<string> = new Set<DiagErrorCode>([
  'invalid_message',
  'stale_epoch',
  'stale_generation',
  'not_reconciled',
  'credit_exceeded',
  'provider_error',
  'voice_config_changed',
  'session_not_found',
  'experiment_disabled',
  'forbidden',
  'unauthorized',
  'speech_failed',
  'idle_timeout',
  'policy_violation',
  'unsupported_version',
  'focus_unavailable',
  'unknown',
]);

export function sanitizeSupportRef(raw: unknown): string {
  if (typeof raw !== 'string') return 'unknown';
  const trimmed = raw.trim();
  if (!SUPPORT_REF_RE.test(trimmed)) return 'unknown';
  return trimmed.toLowerCase();
}

export function sanitizeBuildId(raw: unknown): string {
  if (typeof raw !== 'string') return 'unknown';
  const trimmed = raw.trim();
  return BUILD_ID_RE.test(trimmed) ? trimmed : 'unknown';
}

export function resolveDefaultWebBuildId(): string {
  return typeof __SCION_WEB_BUILD__ === 'string' ? sanitizeBuildId(__SCION_WEB_BUILD__) : 'unknown';
}

export function sanitizeProviderFamily(raw: unknown): DiagProviderFamily {
  if (typeof raw !== 'string') return 'unknown';
  const lower = raw.trim().toLowerCase();
  return ALLOWED_PROVIDER_FAMILIES.has(lower) ? (lower as DiagProviderFamily) : 'unknown';
}

export function sanitizeSubprotocol(raw: unknown): string {
  if (typeof raw !== 'string') return 'unknown';
  return ALLOWED_SUBPROTOCOLS.has(raw) ? raw : 'unknown';
}

export function sanitizeCloseReason(raw: unknown): DiagCloseReason {
  if (typeof raw !== 'string') return 'unknown';
  const lower = raw.trim().toLowerCase();
  // Privacy invariant: private 4401 standing details never appear externally.
  if (lower === 'expired' || lower === 'revoked' || lower === 'verification_unavailable') {
    return 'unauthorized';
  }
  if (lower === 'voice_config_changed') return 'config_changed';
  if (lower === 'session_not_found') return 'resume_missing';
  if (lower === 'provider_error') return 'provider_unavailable';
  if (lower === 'client_exit' || lower === 'normal') return 'client_close';
  return ALLOWED_CLOSE_REASONS.has(lower) ? (lower as DiagCloseReason) : 'unknown';
}

export function sanitizeSpeechFailedReason(raw: unknown): DiagSpeechFailedReason {
  if (typeof raw !== 'string') return 'unknown';
  const lower = raw.trim().toLowerCase();
  return ALLOWED_SPEECH_FAILED_REASONS.has(lower) ? (lower as DiagSpeechFailedReason) : 'unknown';
}

export function sanitizeErrorCode(raw: unknown): DiagErrorCode {
  if (typeof raw !== 'string') return 'unknown';
  const lower = raw.trim().toLowerCase();
  return ALLOWED_ERROR_CODES.has(lower) ? (lower as DiagErrorCode) : 'unknown';
}

export function sanitizeInitiatingSide(raw: unknown): DiagInitiatingSide {
  if (raw === 'server' || raw === 'client' || raw === 'network' || raw === 'unknown') {
    return raw;
  }
  return 'unknown';
}

export function timingOk(ms: number): DiagTiming {
  const rounded = Number.isFinite(ms) ? Math.max(0, Math.round(ms)) : 0;
  return { state: 'ok', ms: rounded };
}

export const TIMING_SKIPPED: DiagTiming = { state: 'skipped' };
export const TIMING_UNKNOWN: DiagTiming = { state: 'unknown' };

export function formatApproxClientUtc(nowMs: number = Date.now()): string {
  const safeMs = Number.isFinite(nowMs) ? nowMs : Date.now();
  return `${new Date(safeMs).toISOString().slice(0, 16)}Z`;
}

export function inferCloseReasonFromClose(params: {
  code: number;
  closeReason?: string | undefined;
  errorCode?: string | undefined;
  protocolCode?: string | undefined;
  reason?: string | undefined;
}): DiagCloseReason {
  if (params.closeReason) {
    const sanitized = sanitizeCloseReason(params.closeReason);
    if (sanitized !== 'unknown') return sanitized;
  }
  if (params.errorCode) {
    const sanitized = sanitizeCloseReason(params.errorCode);
    if (sanitized !== 'unknown') return sanitized;
  }
  if (params.protocolCode) {
    const sanitized = sanitizeCloseReason(params.protocolCode);
    if (sanitized !== 'unknown') return sanitized;
  }
  if (params.reason) {
    const sanitized = sanitizeCloseReason(params.reason);
    if (sanitized !== 'unknown') return sanitized;
  }
  switch (params.code) {
    case 4401:
      return 'unauthorized';
    case 4403:
      return 'forbidden';
    case 4404:
      return 'experiment_disabled';
    case 1002:
      return 'protocol_error';
    case 1009:
      return 'message_too_big';
    case 1011:
      return 'internal_error';
    case 1006:
      return 'network_close';
    default:
      return 'unknown';
  }
}

interface MutableAttempt {
  attempt_index: number;
  startMs: number;
  seq: number;
  status: VoiceDiagnosticsAttemptStatus;
  support_ref: string;
  diag_v1: boolean;
  resumed: DiagTriState;
  subprotocol: string;
  build: string;
  provider_family: DiagProviderFamily;
  activation_mode: DiagActivationMode;
  auto_turns: {
    requested: DiagTriState;
    offered: DiagTriState;
    granted: DiagTriState;
  };
  ws_close_code: number | null;
  close_reason: DiagCloseReason | null;
  initiating_side: DiagInitiatingSide | null;
  speech_failed_reason: DiagSpeechFailedReason | null;
  browser_cue_playback: DiagPlaybackStatus;
  browser_reply_playback: DiagPlaybackStatus;
  timings: {
    connect: DiagTiming;
    mic_to_frame: DiagTiming;
    commit_to_ready: DiagTiming;
    card_render: DiagTiming;
  };
  latest_stage: {
    stage: DiagStage;
    outcome: DiagStageOutcome;
    elapsed_ms: number;
  } | null;
  recoverable_errors: VoiceDiagnosticsRecoverableError[];
  stages: VoiceDiagnosticsStageEntry[];
  approx_client_utc?: string;
  approx_client_utc_note?: 'approx_for_log_search_only';
  micGestureMs: number | null;
  commitMs: number | null;
  cardReceivedMs: number | null;
}

export interface VoiceDiagnosticsStoreOptions {
  readonly build?: string;
  readonly nowMono?: () => number;
  readonly nowWall?: () => number;
}

export class VoiceDiagnosticsStore {
  private readonly nowMono: () => number;
  private readonly nowWall: () => number;
  private build: string;
  private providerFamily: DiagProviderFamily = 'unknown';
  private activationMode: DiagActivationMode = 'manual';
  private attempts: MutableAttempt[] = [];
  private activeAttempt: MutableAttempt | null = null;
  private lastFailedAttempt: VoiceDiagnosticsAttempt | null = null;
  private totalAttemptCount = 0;

  constructor(options: VoiceDiagnosticsStoreOptions = {}) {
    this.build =
      options.build !== undefined ? sanitizeBuildId(options.build) : resolveDefaultWebBuildId();
    this.nowMono =
      options.nowMono ??
      (() => (typeof performance !== 'undefined' ? performance.now() : Date.now()));
    this.nowWall = options.nowWall ?? (() => Date.now());
  }

  setProviderFamily(provider: unknown): void {
    const next = sanitizeProviderFamily(provider);
    this.providerFamily = next;
    if (this.activeAttempt) {
      this.activeAttempt.provider_family = next;
    }
  }

  setActivationMode(mode: DiagActivationMode): void {
    this.activationMode = mode;
    if (this.activeAttempt) {
      this.activeAttempt.activation_mode = mode;
    }
  }

  beginConnect(params: {
    resumed: boolean;
    autoTurnsRequested: boolean;
    autoTurnsOffered: DiagTriState;
    activationMode?: DiagActivationMode;
  }): void {
    const startMs = this.nowMono();
    if (params.activationMode) {
      this.activationMode = params.activationMode;
    }
    this.totalAttemptCount += 1;
    const attempt: MutableAttempt = {
      attempt_index: this.totalAttemptCount,
      startMs,
      seq: 0,
      status: 'connecting',
      support_ref: 'unknown',
      diag_v1: false,
      resumed: params.resumed ? 'yes' : 'no',
      subprotocol: 'unknown',
      build: this.build,
      provider_family: this.providerFamily,
      activation_mode: this.activationMode,
      auto_turns: {
        requested: params.autoTurnsRequested ? 'yes' : 'no',
        offered: params.autoTurnsOffered,
        granted: 'unknown',
      },
      ws_close_code: null,
      close_reason: null,
      initiating_side: null,
      speech_failed_reason: null,
      browser_cue_playback: 'unknown',
      browser_reply_playback: 'unknown',
      timings: {
        connect: TIMING_UNKNOWN,
        mic_to_frame: TIMING_UNKNOWN,
        commit_to_ready: TIMING_UNKNOWN,
        card_render: TIMING_UNKNOWN,
      },
      latest_stage: null,
      recoverable_errors: [],
      stages: [],
      micGestureMs: null,
      commitMs: null,
      cardReceivedMs: null,
    };
    this.activeAttempt = attempt;
    this.attempts.push(attempt);
    if (this.attempts.length > MAX_DIAG_ATTEMPTS) {
      this.attempts.splice(0, this.attempts.length - MAX_DIAG_ATTEMPTS);
    }
    this.appendStage(attempt, {
      component: 'voice.ws_client',
      stage: 'ws.connect',
      outcome: 'ok',
      stage_duration: timingOk(0),
    });
    this.enforceSerializedBudget();
  }

  recordHelloSent(params: { subprotocol: string; autoTurnsRequested: boolean }): void {
    const attempt = this.activeAttempt;
    if (!attempt) return;
    attempt.subprotocol = sanitizeSubprotocol(params.subprotocol);
    attempt.auto_turns.requested = params.autoTurnsRequested ? 'yes' : 'no';
    const elapsed = this.elapsedMs(attempt);
    this.appendStage(attempt, {
      component: 'voice.ws_client',
      stage: 'ws.hello_send',
      outcome: 'ok',
      stage_duration: timingOk(elapsed),
    });
    this.enforceSerializedBudget();
  }

  recordReady(params: {
    diagV1: boolean;
    supportRef?: string | undefined;
    autoTurnsGranted: boolean;
    resumed?: boolean;
  }): void {
    const attempt = this.activeAttempt;
    if (!attempt) return;
    attempt.status = 'ready';
    attempt.diag_v1 = params.diagV1 === true;
    attempt.support_ref = params.diagV1 ? sanitizeSupportRef(params.supportRef) : 'unknown';
    attempt.auto_turns.granted = params.autoTurnsGranted ? 'yes' : 'no';
    if (params.resumed !== undefined) {
      attempt.resumed = params.resumed ? 'yes' : 'no';
    }
    const elapsed = this.elapsedMs(attempt);
    attempt.timings.connect = timingOk(elapsed);
    this.appendStage(attempt, {
      component: 'voice.ws_client',
      stage: 'ws.ready_received',
      outcome: 'ok',
      stage_duration: timingOk(elapsed),
    });
    this.enforceSerializedBudget();
  }

  recordRecoverableError(params: {
    code: unknown;
    supportRef?: string | undefined;
    speechFailedReason?: string | undefined;
  }): void {
    const attempt = this.activeAttempt;
    if (!attempt) return;
    if (params.supportRef && attempt.support_ref === 'unknown') {
      const ref = sanitizeSupportRef(params.supportRef);
      if (ref !== 'unknown') attempt.support_ref = ref;
    }
    const errorCode = sanitizeErrorCode(params.code);
    const speechReason = params.speechFailedReason
      ? sanitizeSpeechFailedReason(params.speechFailedReason)
      : null;
    if (speechReason) {
      attempt.speech_failed_reason = speechReason;
    }
    const elapsed = this.elapsedMs(attempt);
    const seq = this.appendStage(attempt, {
      component: 'voice.controller',
      stage: 'ws.recoverable_error',
      outcome: 'failed',
      stage_duration: TIMING_UNKNOWN,
      error_code: errorCode,
      ws_closed: false,
      ...(speechReason ? { speech_failed_reason: speechReason } : {}),
    });
    attempt.recoverable_errors.push({
      seq,
      elapsed_ms: elapsed,
      stage: 'ws.recoverable_error',
      error_code: errorCode,
      recoverable: true,
      ws_closed: false,
      speech_failed_reason: speechReason,
    });
    if (attempt.recoverable_errors.length > MAX_DIAG_RECOVERABLE_ERRORS) {
      attempt.recoverable_errors.splice(
        0,
        attempt.recoverable_errors.length - MAX_DIAG_RECOVERABLE_ERRORS
      );
    }
    this.enforceSerializedBudget();
  }

  recordSpeechFailed(reason: unknown, kind: 'hub' | 'browser' = 'hub'): void {
    const attempt = this.activeAttempt;
    if (!attempt) return;
    const sanitized =
      kind === 'browser' ? 'browser_playback_failed' : sanitizeSpeechFailedReason(reason);
    attempt.speech_failed_reason = sanitized;
    if (kind === 'browser') {
      attempt.browser_reply_playback = 'failed';
    } else if (attempt.browser_reply_playback === 'unknown') {
      attempt.browser_reply_playback = 'skipped';
    }
    this.enforceSerializedBudget();
  }

  recordMicGesture(): void {
    const attempt = this.activeAttempt;
    if (!attempt) return;
    attempt.micGestureMs = this.nowMono();
    this.appendStage(attempt, {
      component: 'voice.audio',
      stage: 'capture.mic_gesture',
      outcome: 'ok',
      stage_duration: timingOk(0),
    });
    this.enforceSerializedBudget();
  }

  recordFirstCaptureFrame(): void {
    const attempt = this.activeAttempt;
    if (!attempt) return;
    if (attempt.timings.mic_to_frame.state !== 'unknown') return;
    const now = this.nowMono();
    const dur =
      attempt.micGestureMs !== null ? timingOk(now - attempt.micGestureMs) : TIMING_UNKNOWN;
    attempt.timings.mic_to_frame = dur;
    this.appendStage(attempt, {
      component: 'voice.audio',
      stage: 'capture.first_frame',
      outcome: 'ok',
      stage_duration: dur,
    });
    this.enforceSerializedBudget();
  }

  recordCaptureCommit(): void {
    const attempt = this.activeAttempt;
    if (!attempt) return;
    attempt.commitMs = this.nowMono();
    this.appendStage(attempt, {
      component: 'voice.controller',
      stage: 'capture.commit',
      outcome: 'ok',
      stage_duration: timingOk(0),
    });
    this.enforceSerializedBudget();
  }

  recordReplyCardReceived(speechFailedReason?: string): void {
    const attempt = this.activeAttempt;
    if (!attempt) return;
    attempt.cardReceivedMs = this.nowMono();
    if (attempt.commitMs !== null) {
      attempt.timings.commit_to_ready = timingOk(attempt.cardReceivedMs - attempt.commitMs);
      attempt.commitMs = null;
    }
    if (speechFailedReason) {
      attempt.speech_failed_reason = sanitizeSpeechFailedReason(speechFailedReason);
      if (attempt.browser_reply_playback === 'unknown') {
        attempt.browser_reply_playback = 'skipped';
      }
    }
    this.enforceSerializedBudget();
  }

  recordReplyCardRendered(): void {
    const attempt = this.activeAttempt;
    if (!attempt) return;
    const dur =
      attempt.cardReceivedMs !== null
        ? timingOk(this.nowMono() - attempt.cardReceivedMs)
        : TIMING_UNKNOWN;
    attempt.cardReceivedMs = null;
    if (dur.state === 'ok') {
      attempt.timings.card_render = dur;
    }
    this.appendStage(attempt, {
      component: 'voice.controller',
      stage: 'reply.browser_card_rendered',
      outcome: 'ok',
      stage_duration: dur,
    });
    this.enforceSerializedBudget();
  }

  recordPlaybackStarted(kind: DiagPlaybackKind): void {
    const attempt = this.activeAttempt;
    if (!attempt) return;
    this.appendStage(attempt, {
      component: 'voice.audio',
      stage: 'reply.playback_started',
      outcome: 'ok',
      stage_duration: TIMING_UNKNOWN,
      playback_kind: kind,
    });
    this.enforceSerializedBudget();
  }

  recordPlaybackFirstFrame(kind: DiagPlaybackKind): void {
    const attempt = this.activeAttempt;
    if (!attempt) return;
    this.appendStage(attempt, {
      component: 'voice.audio',
      stage: 'reply.first_frame_received',
      outcome: 'ok',
      stage_duration: TIMING_UNKNOWN,
      playback_kind: kind,
    });
    this.enforceSerializedBudget();
  }

  recordPlaybackEnded(kind: DiagPlaybackKind, status: DiagPlaybackStatus): void {
    const attempt = this.activeAttempt;
    if (!attempt) return;
    if (kind === 'cue') {
      attempt.browser_cue_playback = status;
    } else if (kind === 'reply') {
      attempt.browser_reply_playback = status;
    }
    const outcome: DiagStageOutcome =
      status === 'ok'
        ? 'ok'
        : status === 'interrupted'
          ? 'interrupted'
          : status === 'skipped'
            ? 'skipped'
            : status === 'unknown'
              ? 'unknown'
              : 'failed';
    this.appendStage(attempt, {
      component: 'voice.audio',
      stage: 'reply.playback_ended',
      outcome,
      stage_duration: TIMING_UNKNOWN,
      playback_kind: kind,
    });
    this.enforceSerializedBudget();
  }

  recordPlayActionWritten(outcome: 'ok' | 'failed'): void {
    const attempt = this.activeAttempt;
    if (!attempt) return;
    this.appendStage(attempt, {
      component: 'voice.controller',
      stage: 'reply.play_action_written',
      outcome,
      stage_duration: timingOk(0),
    });
    this.enforceSerializedBudget();
  }

  recordClose(params: {
    code: number;
    closeReason?: string | undefined;
    errorCode?: string | undefined;
    protocolCode?: string | undefined;
    reason?: string | undefined;
    supportRef?: string | undefined;
    initiatingSide?: DiagInitiatingSide | undefined;
    ordinaryIdle?: boolean | undefined;
  }): void {
    const attempt = this.activeAttempt;
    if (!attempt) return;
    if (params.supportRef) {
      const ref = sanitizeSupportRef(params.supportRef);
      if (ref !== 'unknown') attempt.support_ref = ref;
    }
    const closeReason = inferCloseReasonFromClose(params);
    const side = sanitizeInitiatingSide(params.initiatingSide);
    const isCleanNonFailure =
      closeReason === 'client_close' ||
      Boolean(params.ordinaryIdle) ||
      (params.code === 1000 &&
        (params.protocolCode === 'client_exit' || params.protocolCode === 'normal'));

    attempt.ws_close_code = Number.isInteger(params.code) ? params.code : null;
    attempt.close_reason = closeReason;
    attempt.initiating_side = side;
    attempt.status = isCleanNonFailure ? 'closed' : 'failed';

    if (attempt.support_ref === 'unknown') {
      attempt.approx_client_utc = formatApproxClientUtc(this.nowWall());
      attempt.approx_client_utc_note = 'approx_for_log_search_only';
    }

    const elapsed = this.elapsedMs(attempt);
    this.appendStage(attempt, {
      component: 'voice.ws_client',
      stage: 'ws.closed',
      outcome: isCleanNonFailure ? 'ok' : 'failed',
      stage_duration: timingOk(elapsed),
    });

    if (!isCleanNonFailure) {
      this.lastFailedAttempt = this.freezeAttempt(attempt);
    }
    this.activeAttempt = null;
    this.enforceSerializedBudget();
  }

  clear(): void {
    this.attempts = [];
    this.activeAttempt = null;
    this.lastFailedAttempt = null;
    this.totalAttemptCount = 0;
  }

  snapshot(): VoiceDiagnosticsSnapshot {
    const current = this.activeAttempt ?? this.attempts[this.attempts.length - 1] ?? null;
    return {
      schema_version: DIAG_SCHEMA_VERSION,
      build: this.build,
      provider_family: this.providerFamily,
      activation_mode: this.activationMode,
      currentAttempt: current ? this.freezeAttempt(current) : null,
      lastFailedAttempt: this.lastFailedAttempt,
      attempts: this.attempts.map((a) => this.freezeAttempt(a)),
      totalAttemptCount: this.totalAttemptCount,
    };
  }

  private elapsedMs(attempt: MutableAttempt): number {
    const delta = this.nowMono() - attempt.startMs;
    return Number.isFinite(delta) ? Math.max(0, Math.round(delta)) : 0;
  }

  private appendStage(
    attempt: MutableAttempt,
    entry: Omit<VoiceDiagnosticsStageEntry, 'seq' | 'elapsed_ms'>
  ): number {
    attempt.seq += 1;
    const elapsed_ms = this.elapsedMs(attempt);
    const full: VoiceDiagnosticsStageEntry = {
      seq: attempt.seq,
      elapsed_ms,
      ...entry,
    };
    attempt.stages.push(full);
    if (attempt.stages.length > MAX_DIAG_STAGES_PER_ATTEMPT) {
      attempt.stages.splice(0, attempt.stages.length - MAX_DIAG_STAGES_PER_ATTEMPT);
    }
    attempt.latest_stage = {
      stage: full.stage,
      outcome: full.outcome,
      elapsed_ms: full.elapsed_ms,
    };
    return full.seq;
  }

  private freezeAttempt(a: MutableAttempt): VoiceDiagnosticsAttempt {
    return {
      attempt_index: a.attempt_index,
      status: a.status,
      support_ref: a.support_ref,
      diag_v1: a.diag_v1,
      resumed: a.resumed,
      subprotocol: a.subprotocol,
      build: a.build,
      provider_family: a.provider_family,
      activation_mode: a.activation_mode,
      auto_turns: {
        requested: a.auto_turns.requested,
        offered: a.auto_turns.offered,
        granted: a.auto_turns.granted,
      },
      ws_close_code: a.ws_close_code,
      close_reason: a.close_reason,
      initiating_side: a.initiating_side,
      speech_failed_reason: a.speech_failed_reason,
      browser_cue_playback: a.browser_cue_playback,
      browser_reply_playback: a.browser_reply_playback,
      timings: {
        connect: a.timings.connect,
        mic_to_frame: a.timings.mic_to_frame,
        commit_to_ready: a.timings.commit_to_ready,
        card_render: a.timings.card_render,
      },
      latest_stage: a.latest_stage ? { ...a.latest_stage } : null,
      recoverable_errors: [...a.recoverable_errors],
      stages: [...a.stages],
      ...(a.approx_client_utc
        ? {
            approx_client_utc: a.approx_client_utc,
            approx_client_utc_note: 'approx_for_log_search_only' as const,
          }
        : {}),
    };
  }

  private enforceSerializedBudget(): void {
    // Keep serialized snapshot strictly below 64 KiB.
    let serialized = JSON.stringify(this.snapshot());
    while (serialized.length > MAX_DIAG_SERIALIZED_BYTES && this.attempts.length > 1) {
      this.attempts.shift();
      serialized = JSON.stringify(this.snapshot());
    }
    while (serialized.length > MAX_DIAG_SERIALIZED_BYTES) {
      let trimmed = false;
      for (const attempt of this.attempts) {
        if (attempt.stages.length > 5) {
          attempt.stages.shift();
          trimmed = true;
        }
      }
      if (!trimmed) break;
      serialized = JSON.stringify(this.snapshot());
    }
  }
}

export function formatDiagTiming(timing: DiagTiming): string {
  switch (timing.state) {
    case 'ok':
      return String(timing.ms);
    case 'skipped':
      return 'skipped';
    case 'unknown':
      return 'unknown';
  }
}

function formatCloseSummary(attempt: VoiceDiagnosticsAttempt | null): string {
  if (!attempt || (attempt.ws_close_code === null && !attempt.close_reason)) {
    return 'none';
  }
  const parts: string[] = [];
  if (attempt.close_reason) parts.push(attempt.close_reason);
  if (attempt.ws_close_code !== null) parts.push(`code=${attempt.ws_close_code}`);
  if (attempt.initiating_side) parts.push(`side=${attempt.initiating_side}`);
  return parts.join(', ');
}

function formatLastFailedLine(failed: VoiceDiagnosticsAttempt | null): string {
  if (!failed) return 'Last failed attempt: none';
  const parts = [
    `Ref=${failed.support_ref}`,
    `code=${failed.ws_close_code ?? 'unknown'}`,
    `reason=${failed.close_reason ?? 'unknown'}`,
    `side=${failed.initiating_side ?? 'unknown'}`,
  ];
  if (failed.latest_stage) {
    parts.push(`stage=${failed.latest_stage.stage} (${failed.latest_stage.elapsed_ms}ms)`);
  }
  if (failed.approx_client_utc) {
    parts.push(`approx_client_utc=${failed.approx_client_utc} (approx_for_log_search_only)`);
  }
  return `Last failed attempt: ${parts.join(', ')}`;
}

/**
 * Formats a sanitized VoiceDiagnosticsSnapshot into the compact, content-free
 * plain-text summary for clipboard copy (per frozen design contract §3.2).
 */
export function formatVoiceDiagnosticsText(
  snapshot: VoiceDiagnosticsSnapshot,
  playbackMetrics?: VoicePlaybackMetricsLike | null
): string {
  const text = formatVoiceDiagnosticsBase(snapshot);
  return playbackMetrics ? `${text}\n${formatPlaybackMetricsLine(playbackMetrics)}` : text;
}

/** Structural copy of the controller's VoicePlaybackMetrics (avoids a circular import). */
export interface VoicePlaybackMetricsLike {
  readonly gapCount: number;
  readonly gapTotalMs: number;
  readonly gapMaxMs: number;
  readonly negotiatedWindow: number;
  readonly ackBatchSize: number;
  readonly minQueueDepthFrames: number | null;
  readonly workletQueueDrops: number;
}

/** Measured browser-side values only; causes (credit- vs network-starved) are not inferred. */
export function formatPlaybackMetricsLine(m: VoicePlaybackMetricsLike): string {
  const minDepth = m.minQueueDepthFrames === null ? 'unknown' : String(m.minQueueDepthFrames);
  return `Playback (browser measured): gaps=${m.gapCount} gap_total=${m.gapTotalMs}ms gap_max=${m.gapMaxMs}ms window=${m.negotiatedWindow} ack_batch=${m.ackBatchSize} min_queue=${minDepth} queue_drops=${m.workletQueueDrops}`;
}

function formatVoiceDiagnosticsBase(snapshot: VoiceDiagnosticsSnapshot): string {
  const cur = snapshot.currentAttempt;
  const lines: string[] = ['Scion Voice Diagnostics (v1)'];

  if (!cur) {
    lines.push('Ref: none');
    lines.push(
      `Build: ${snapshot.build} | Provider: ${snapshot.provider_family} | Mode: ${snapshot.activation_mode} (auto_turns: req=unknown off=unknown grant=unknown)`
    );
    lines.push('Connection: idle | Close: none');
    lines.push('Latest stage: none');
    lines.push(
      'Timings (browser monotonic ms): connect=unknown, mic_to_frame=unknown, commit_to_ready=unknown, card_render=unknown, cue_play=unknown, reply_play=unknown'
    );
    lines.push(formatLastFailedLine(snapshot.lastFailedAttempt));
    return lines.join('\n');
  }

  lines.push(`Ref: ${cur.support_ref}`);
  lines.push(
    `Build: ${cur.build} | Provider: ${cur.provider_family} | Mode: ${cur.activation_mode} (auto_turns: req=${cur.auto_turns.requested} off=${cur.auto_turns.offered} grant=${cur.auto_turns.granted})`
  );
  lines.push(
    `Connection: ${cur.status} (resumed=${cur.resumed}, diag_v1=${cur.diag_v1 ? 'yes' : 'no'}) | Close: ${formatCloseSummary(cur)}`
  );
  if (cur.latest_stage) {
    lines.push(
      `Latest stage: ${cur.latest_stage.stage} (outcome=${cur.latest_stage.outcome}, elapsed=${cur.latest_stage.elapsed_ms}ms)`
    );
  } else {
    lines.push('Latest stage: none');
  }
  lines.push(
    `Timings (browser monotonic ms): connect=${formatDiagTiming(cur.timings.connect)}, mic_to_frame=${formatDiagTiming(cur.timings.mic_to_frame)}, commit_to_ready=${formatDiagTiming(cur.timings.commit_to_ready)}, card_render=${formatDiagTiming(cur.timings.card_render)}, cue_play=${cur.browser_cue_playback}, reply_play=${cur.browser_reply_playback}`
  );
  if (cur.speech_failed_reason) {
    lines.push(`Speech failed: ${cur.speech_failed_reason}`);
  }
  if (cur.recoverable_errors.length > 0) {
    const summary = cur.recoverable_errors
      .map((e) => `${e.error_code}@${e.elapsed_ms}ms`)
      .join(', ');
    lines.push(`Recoverable errors (ws_closed=false): ${summary}`);
  }
  if (cur.approx_client_utc) {
    lines.push(`Approx client UTC (approx_for_log_search_only): ${cur.approx_client_utc}`);
  }
  lines.push(formatLastFailedLine(snapshot.lastFailedAttempt));
  return lines.join('\n');
}
