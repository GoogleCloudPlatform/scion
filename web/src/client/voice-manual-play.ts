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
 * Isolated manual-Play request builder, fail-closed binding/preflight validator,
 * strict SSE `play_refused` event filter, and pending state tracker for Voice
 * Mode proactive updates (ptone/scion#13151, matching Hub contract in
 * ptone/scion#13157).
 */

import type { VoiceProactiveDeliveryStatus, VoiceProactiveWakeDetail } from './voice-proactive.js';

/** Default client-side timeout waiting for Hub claim/refusal after manual Play. */
export const MANUAL_PLAY_TIMEOUT_MS = 10_000;

/** Display-only speech-failure copy (emitted only for eligible speech failures). */
export const AUDIO_UNAVAILABLE_COPY = 'Audio unavailable.';

/** Matches Hub `validateInstallationID`: non-empty, <= 128 printable non-space ASCII. */
const BINDING_ID_RE = /^[\x21-\x7e]{1,128}$/;

/** Read-only snapshot of live VoiceController binding state for manual Play. */
export interface VoiceManualPlayBinding {
  readonly connected: boolean;
  readonly playbackOwner: boolean;
  readonly installationId: string;
  readonly deviceId: string;
  readonly sessionId: string | null;
  readonly sessionEpoch: number;
  readonly leaseGeneration: number;
}

/** Exact JSON payload for `POST /api/v1/voice/updates/{id}/action` (`action: 'play'`). */
export interface ManualPlayActionRequest {
  readonly action: 'play';
  readonly expected_revision: number;
  readonly installation_id: string;
  readonly device_id: string;
  readonly session_id: string;
  readonly session_epoch: number;
  readonly lease_generation: number;
}

/** Content-free SSE wake detail carrying Hub manual-Play refusal binding fields. */
export interface VoiceManualPlayWakeDetail extends VoiceProactiveWakeDetail {
  readonly action?: string;
  readonly update_id?: string;
  readonly revision?: number;
  readonly reason?: string;
  readonly topic_state?: string;
  readonly device_id?: string;
  readonly session_id?: string;
  readonly session_epoch?: number;
  readonly lease_generation?: number;
}

export interface ManualPlayPreflightInput {
  readonly updateId: string;
  readonly expectedRevision: number;
  readonly deviceMuted: boolean;
  readonly binding: VoiceManualPlayBinding | null | undefined;
}

export type ManualPlayPreflightFailureReason =
  | 'device_muted'
  | 'disconnected'
  | 'not_playback_owner'
  | 'invalid_binding';

export type ManualPlayPreflightResult =
  | {
      readonly ok: true;
      readonly request: ManualPlayActionRequest;
    }
  | {
      readonly ok: false;
      readonly reason: ManualPlayPreflightFailureReason;
      readonly feedback: string;
      readonly isAudioUnavailable: false;
    };

export interface ManualPlayRefusalFeedback {
  readonly reason: string;
  readonly feedback: string;
  readonly isAudioUnavailable: boolean;
  readonly shouldRefetch: boolean;
}

export interface PendingManualPlay {
  readonly updateId: string;
  readonly expectedRevision: number;
  /** Committed revision returned by HTTP 200 (`expectedRevision + 1`), or null before HTTP settles. */
  readonly committedRevision: number | null;
  readonly installationId: string;
  readonly deviceId: string;
  readonly sessionId: string;
  readonly sessionEpoch: number;
  readonly leaseGeneration: number;
  readonly startedAtMs: number;
  readonly claiming: boolean;
}

export type BeginManualPlayResult =
  | {
      readonly ok: true;
      readonly request: ManualPlayActionRequest;
      readonly pending: PendingManualPlay;
    }
  | {
      readonly ok: false;
      readonly reason: ManualPlayPreflightFailureReason | 'already_in_flight';
      readonly feedback: string;
      readonly isAudioUnavailable: false;
    };

export interface ManualPlayHttpAcceptedResult {
  /** HTTP 200 on manual Play never transitions a card to `Played`. */
  readonly settledAsPlayed: false;
  readonly pending: PendingManualPlay | null;
}

export type ManualPlayDeliveryReconcileOutcome =
  | 'played'
  | 'interrupted'
  | 'claiming'
  | 'pending'
  | 'cleared';

export interface ManualPlayDeliveryReconcileResult {
  readonly outcome: ManualPlayDeliveryReconcileOutcome;
  /** True exclusively when `delivery_status === 'spoken'`. */
  readonly settledAsPlayed: boolean;
  readonly clearedPending: boolean;
}

export type ManualPlayWakeHandleResult =
  | {
      readonly matched: false;
    }
  | {
      readonly matched: true;
      readonly updateId: string;
      readonly reason: string;
      readonly feedback: string;
      readonly isAudioUnavailable: boolean;
      readonly suppressAnnouncement: boolean;
      readonly shouldRefetch: boolean;
      readonly settledAsPlayed: false;
    };

export interface ManualPlayCaptionDedupeResult {
  readonly feedback: typeof AUDIO_UNAVAILABLE_COPY;
  readonly suppressAnnouncement: boolean;
}

export type ManualPlayDriftReason =
  | 'disconnected'
  | 'session_reconnected'
  | 'lease_lost'
  | 'lease_changed';

export interface ManualPlayCancelledEvent {
  readonly updateId: string;
  readonly reason: ManualPlayDriftReason | 'timeout';
  readonly feedback: string;
  readonly isAudioUnavailable: false;
  readonly settledAsPlayed: false;
}

export interface VoiceManualPlayTrackerOptions {
  readonly timeoutMs?: number;
  readonly now?: () => number;
  readonly onTimeout?: (event: ManualPlayCancelledEvent) => void;
  /** When false, skips scheduling `setTimeout` (use `expireTimedOut(nowMs)` instead). */
  readonly scheduleTimers?: boolean;
}

const LEASE_LOSS_FEEDBACK = 'Audio is active in another tab. Select Listen here, then try again.';
const TAKEOVER_FEEDBACK = 'Audio moved to another tab. Select Listen here, then try again.';
const DISCONNECTED_FEEDBACK = 'Connect Voice to play this update.';
const RECONNECTED_FEEDBACK = 'Voice reconnected. Select Play to try again.';
const DEVICE_MUTED_FEEDBACK = 'Muted on this device. Unmute to play.';
const ACCOUNT_DISABLED_FEEDBACK = 'Proactive updates are turned off for your account.';
const NOT_CLAIMABLE_FEEDBACK = 'Update is no longer available and was refreshed.';
const TIMEOUT_FEEDBACK = 'Could not start audio in this tab. Try again.';
const GENERIC_FAILURE_FEEDBACK = 'Could not start audio. Try again.';

const ELIGIBLE_AUDIO_UNAVAILABLE_REASONS = new Set<string>(['synth_failed', 'verify_rejected']);

/**
 * Returns true iff `value` is a valid non-empty printable non-space ASCII
 * binding identifier matching Hub `validateInstallationID` (`<= 128` chars).
 */
export function isValidManualPlayBindingId(value: unknown): value is string {
  return typeof value === 'string' && BINDING_ID_RE.test(value);
}

/**
 * Returns true iff `value` is a positive safe integer (`> 0`).
 */
export function isPositiveSafeInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value > 0;
}

/**
 * Returns true iff `deliveryStatus` authoritatively establishes `Played`.
 * Only `delivery_status === 'spoken'` establishes `Played` — never HTTP 200,
 * `claiming`, `interrupted`, `card_only`, `catch_up`, or timeout.
 */
export function isManualPlayPlayedStatus(deliveryStatus: string | null | undefined): boolean {
  return deliveryStatus === 'spoken';
}

/**
 * Validates that a `VoiceManualPlayBinding` has all required non-empty,
 * fail-closed binding fields and active playback ownership.
 */
export function hasValidManualPlayBinding(
  binding: VoiceManualPlayBinding | null | undefined
): binding is VoiceManualPlayBinding & { readonly sessionId: string } {
  if (!binding) return false;
  if (binding.connected !== true) return false;
  if (binding.playbackOwner !== true) return false;
  if (!isValidManualPlayBindingId(binding.installationId)) return false;
  if (!isValidManualPlayBindingId(binding.deviceId)) return false;
  if (!isValidManualPlayBindingId(binding.sessionId)) return false;
  if (!isPositiveSafeInteger(binding.sessionEpoch)) return false;
  if (!isPositiveSafeInteger(binding.leaseGeneration)) return false;
  return true;
}

/**
 * Builds the exact 7-field manual-Play `POST .../action` request payload,
 * returning `null` (fail-closed) if `expectedRevision` or any binding field is
 * missing, malformed, non-positive, disconnected, or not playback owner.
 */
export function buildManualPlayRequest(
  expectedRevision: number,
  binding: VoiceManualPlayBinding | null | undefined
): ManualPlayActionRequest | null {
  if (!isPositiveSafeInteger(expectedRevision)) return null;
  if (!hasValidManualPlayBinding(binding)) return null;
  return {
    action: 'play',
    expected_revision: expectedRevision,
    installation_id: binding.installationId,
    device_id: binding.deviceId,
    session_id: binding.sessionId,
    session_epoch: binding.sessionEpoch,
    lease_generation: binding.leaseGeneration,
  };
}

/**
 * Runs local preflight checks and constructs the strict manual-Play request.
 * Rejects `device.muted`, disconnected, `!playbackOwner`, and invalid/missing
 * binding fields fail-closed without mutating preferences or emitting
 * `"Audio unavailable."`.
 */
export function preflightManualPlay(input: ManualPlayPreflightInput): ManualPlayPreflightResult {
  if (!isValidManualPlayBindingId(input.updateId)) {
    return {
      ok: false,
      reason: 'invalid_binding',
      feedback: TIMEOUT_FEEDBACK,
      isAudioUnavailable: false,
    };
  }
  if (!isPositiveSafeInteger(input.expectedRevision)) {
    return {
      ok: false,
      reason: 'invalid_binding',
      feedback: TIMEOUT_FEEDBACK,
      isAudioUnavailable: false,
    };
  }
  if (input.deviceMuted) {
    return {
      ok: false,
      reason: 'device_muted',
      feedback: DEVICE_MUTED_FEEDBACK,
      isAudioUnavailable: false,
    };
  }
  const binding = input.binding;
  if (!binding || !binding.connected) {
    return {
      ok: false,
      reason: 'disconnected',
      feedback: DISCONNECTED_FEEDBACK,
      isAudioUnavailable: false,
    };
  }
  if (!binding.playbackOwner) {
    return {
      ok: false,
      reason: 'not_playback_owner',
      feedback: LEASE_LOSS_FEEDBACK,
      isAudioUnavailable: false,
    };
  }
  const request = buildManualPlayRequest(input.expectedRevision, binding);
  if (!request) {
    return {
      ok: false,
      reason: 'invalid_binding',
      feedback: TIMEOUT_FEEDBACK,
      isAudioUnavailable: false,
    };
  }
  return { ok: true, request };
}

/**
 * Maps a closed-set Hub `play_refused` reason code to targeted user-facing
 * feedback. `"Audio unavailable."` (`isAudioUnavailable: true`) is emitted
 * exclusively for eligible speech failures (`synth_failed`, `verify_rejected`).
 */
export function mapPlayRefusedReason(reason: string | undefined): ManualPlayRefusalFeedback {
  const normalized = typeof reason === 'string' ? reason.trim() : '';
  switch (normalized) {
    case 'lease_not_owner':
    case 'lease_verify_failed':
    case 'lease_degraded':
    case 'lease_lost':
      return {
        reason: normalized,
        feedback: LEASE_LOSS_FEEDBACK,
        isAudioUnavailable: false,
        shouldRefetch: false,
      };
    case 'account_disabled':
      return {
        reason: normalized,
        feedback: ACCOUNT_DISABLED_FEEDBACK,
        isAudioUnavailable: false,
        shouldRefetch: false,
      };
    case 'device_muted':
      return {
        reason: normalized,
        feedback: DEVICE_MUTED_FEEDBACK,
        isAudioUnavailable: false,
        shouldRefetch: false,
      };
    case 'not_claimable':
      return {
        reason: normalized,
        feedback: NOT_CLAIMABLE_FEEDBACK,
        isAudioUnavailable: false,
        shouldRefetch: true,
      };
    case 'synth_failed':
    case 'verify_rejected':
      return {
        reason: normalized,
        feedback: AUDIO_UNAVAILABLE_COPY,
        isAudioUnavailable: true,
        shouldRefetch: false,
      };
    case 'not_connected':
    case 'device_unknown':
      return {
        reason: normalized,
        feedback: RECONNECTED_FEEDBACK,
        isAudioUnavailable: false,
        shouldRefetch: false,
      };
    case 'foreground_busy':
    case 'skipped_busy':
      return {
        reason: normalized,
        feedback: 'Finish the active voice turn, then try again.',
        isAudioUnavailable: false,
        shouldRefetch: false,
      };
    case 'away':
      return {
        reason: normalized,
        feedback: 'Return to Live, then try again.',
        isAudioUnavailable: false,
        shouldRefetch: false,
      };
    case 'not_visible':
    case 'not_audio_ready':
    case 'readiness_stale':
      return {
        reason: normalized,
        feedback: 'Keep this tab open and audio ready, then try again.',
        isAudioUnavailable: false,
        shouldRefetch: false,
      };
    case 'source_access_denied':
      return {
        reason: normalized,
        feedback: 'This update is no longer available to play.',
        isAudioUnavailable: false,
        shouldRefetch: true,
      };
    case 'source_access_error':
    case 'experiment_off':
    case 'proactive_not_granted':
      return {
        reason: normalized,
        feedback: 'This update is no longer available to play.',
        isAudioUnavailable: false,
        shouldRefetch: false,
      };
    case 'interrupted_before_claim':
    case 'claim_error':
    case 'preferences_unavailable':
    case 'device_permission_unavailable':
    default:
      return {
        reason: normalized || 'unknown',
        feedback: GENERIC_FAILURE_FEEDBACK,
        isAudioUnavailable: false,
        shouldRefetch: false,
      };
  }
}

/**
 * Strictly matches an inbound SSE `play_refused` wake against a pending
 * manual-Play attempt on `(update_id, revision, installation_id, device_id,
 * session_id, session_epoch, lease_generation)`. Unrelated tab, session, epoch,
 * lease, revision, or update events are ignored (returns `false`).
 */
export function matchesPlayRefusedWake(
  pending: PendingManualPlay,
  wake: VoiceManualPlayWakeDetail | null | undefined
): boolean {
  if (!wake || wake.action !== 'play_refused') return false;
  if (wake.update_id !== pending.updateId) return false;
  if (wake.installation_id !== pending.installationId) return false;
  if (wake.device_id !== pending.deviceId) return false;
  if (wake.session_id !== pending.sessionId) return false;
  if (wake.session_epoch !== pending.sessionEpoch) return false;
  if (wake.lease_generation !== pending.leaseGeneration) return false;
  const expectedWakeRevision = pending.committedRevision ?? pending.expectedRevision + 1;
  if (wake.revision !== expectedWakeRevision) return false;
  return true;
}

const TERMINAL_NON_PLAYED_STATUSES = new Set<VoiceProactiveDeliveryStatus>([
  'dismissed',
  'resolved',
  'superseded',
  'expired',
  'snoozed',
]);

/**
 * Pure/isolated per-card manual-Play state tracker:
 * - Enforces per-card in-flight locking (prevents double-click while allowing
 *   fresh explicit replay after settlement with incremented `expected_revision`).
 * - Never promotes HTTP 200 or timeout to `Played`; only `delivery_status === 'spoken'`
 *   establishes `Played`.
 * - Filters `play_refused` wakes strictly by full binding tuple.
 * - Cancels pending attempts immediately on session/epoch/lease/owner drift.
 * - Deduplicates `"Audio unavailable."` across WS display-only caption spans
 *   and SSE `play_refused` (`synth_failed` / `verify_rejected`).
 */
export class VoiceManualPlayTracker {
  private readonly timeoutMs: number;
  private readonly now: () => number;
  private readonly onTimeout: ((event: ManualPlayCancelledEvent) => void) | undefined;
  private readonly scheduleTimers: boolean;

  private readonly pendingByUpdateId = new Map<string, PendingManualPlay>();
  private readonly timersByUpdateId = new Map<string, ReturnType<typeof setTimeout>>();

  private readonly announcedAudioUnavailableKeys = new Set<string>();
  private readonly unconsumedCaptionCountByEpoch = new Map<number, number>();
  private readonly unconsumedRefusalCountByEpoch = new Map<number, number>();

  constructor(options: VoiceManualPlayTrackerOptions = {}) {
    this.timeoutMs =
      options.timeoutMs !== undefined && options.timeoutMs > 0
        ? options.timeoutMs
        : MANUAL_PLAY_TIMEOUT_MS;
    this.now = options.now ?? (() => Date.now());
    this.onTimeout = options.onTimeout;
    this.scheduleTimers = options.scheduleTimers ?? true;
  }

  getPending(updateId: string): PendingManualPlay | null {
    return this.pendingByUpdateId.get(updateId) ?? null;
  }

  isInFlight(updateId: string): boolean {
    return this.pendingByUpdateId.has(updateId);
  }

  listPending(): readonly PendingManualPlay[] {
    return [...this.pendingByUpdateId.values()];
  }

  /**
   * Preflights and locks a card for manual Play. Rejects duplicate clicks while
   * an attempt for `updateId` is already in flight.
   */
  beginPlay(input: ManualPlayPreflightInput): BeginManualPlayResult {
    if (isValidManualPlayBindingId(input.updateId) && this.pendingByUpdateId.has(input.updateId)) {
      return {
        ok: false,
        reason: 'already_in_flight',
        feedback: '',
        isAudioUnavailable: false,
      };
    }

    const preflight = preflightManualPlay(input);
    if (!preflight.ok) {
      return preflight;
    }

    const pending: PendingManualPlay = Object.freeze({
      updateId: input.updateId,
      expectedRevision: preflight.request.expected_revision,
      committedRevision: null,
      installationId: preflight.request.installation_id,
      deviceId: preflight.request.device_id,
      sessionId: preflight.request.session_id,
      sessionEpoch: preflight.request.session_epoch,
      leaseGeneration: preflight.request.lease_generation,
      startedAtMs: this.now(),
      claiming: false,
    });

    this.pendingByUpdateId.set(input.updateId, pending);
    this.armTimer(input.updateId);

    return {
      ok: true,
      request: preflight.request,
      pending,
    };
  }

  /**
   * Records HTTP 200 acceptance of `POST .../action` (`action: 'play'`).
   * Never transitions the card to `Played`.
   */
  recordHttpAccepted(
    updateId: string,
    committedRevision: number,
    _deliveryStatus?: VoiceProactiveDeliveryStatus
  ): ManualPlayHttpAcceptedResult {
    const existing = this.pendingByUpdateId.get(updateId);
    if (!existing) {
      return { settledAsPlayed: false, pending: null };
    }
    const nextRevision = isPositiveSafeInteger(committedRevision)
      ? committedRevision
      : existing.expectedRevision + 1;
    const updated: PendingManualPlay = Object.freeze({
      ...existing,
      committedRevision: nextRevision,
    });
    this.pendingByUpdateId.set(updateId, updated);
    return {
      settledAsPlayed: false,
      pending: updated,
    };
  }

  /**
   * Releases the per-card lock when the HTTP POST fails (e.g. 409 conflict,
   * 400, 500, or network error).
   */
  recordHttpFailed(updateId: string): boolean {
    return this.clearPending(updateId);
  }

  /**
   * Reconciles an authoritative Hub `delivery_status` for `updateId`.
   * Only `delivery_status === 'spoken'` establishes `Played` and clears the
   * lock for a subsequent fresh explicit replay.
   */
  reconcileDeliveryStatus(
    updateId: string,
    deliveryStatus: VoiceProactiveDeliveryStatus
  ): ManualPlayDeliveryReconcileResult {
    const existing = this.pendingByUpdateId.get(updateId);

    if (isManualPlayPlayedStatus(deliveryStatus)) {
      const cleared = this.clearPending(updateId);
      return {
        outcome: 'played',
        settledAsPlayed: true,
        clearedPending: cleared,
      };
    }

    if (deliveryStatus === 'interrupted') {
      const cleared = this.clearPending(updateId);
      return {
        outcome: 'interrupted',
        settledAsPlayed: false,
        clearedPending: cleared,
      };
    }

    if (deliveryStatus === 'claiming') {
      if (existing) {
        this.clearTimer(updateId);
        this.pendingByUpdateId.set(
          updateId,
          Object.freeze({
            ...existing,
            claiming: true,
          })
        );
      }
      return {
        outcome: 'claiming',
        settledAsPlayed: false,
        clearedPending: false,
      };
    }

    if (TERMINAL_NON_PLAYED_STATUSES.has(deliveryStatus)) {
      const cleared = this.clearPending(updateId);
      return {
        outcome: 'cleared',
        settledAsPlayed: false,
        clearedPending: cleared,
      };
    }

    return {
      outcome: 'pending',
      settledAsPlayed: false,
      clearedPending: false,
    };
  }

  /**
   * Processes an inbound SSE wake. Ignores non-matching `play_refused` events
   * (wrong update, tab, device, installation, session, epoch, lease, or
   * revision). Matching refusals clear the pending tracker and return mapped
   * feedback with `"Audio unavailable."` deduplicated against WS caption spans.
   */
  handleWake(wake: VoiceManualPlayWakeDetail | null | undefined): ManualPlayWakeHandleResult {
    if (!wake || wake.action !== 'play_refused' || !wake.update_id) {
      return { matched: false };
    }
    const pending = this.pendingByUpdateId.get(wake.update_id);
    if (!pending || !matchesPlayRefusedWake(pending, wake)) {
      return { matched: false };
    }

    this.clearPending(pending.updateId);
    const mapped = mapPlayRefusedReason(wake.reason);
    let suppressAnnouncement = false;

    if (mapped.isAudioUnavailable && ELIGIBLE_AUDIO_UNAVAILABLE_REASONS.has(mapped.reason)) {
      const rev = wake.revision ?? pending.committedRevision ?? pending.expectedRevision + 1;
      const attemptKey = this.makeAttemptKey(pending.sessionEpoch, pending.updateId, rev);
      if (this.announcedAudioUnavailableKeys.has(attemptKey)) {
        suppressAnnouncement = true;
      } else {
        this.announcedAudioUnavailableKeys.add(attemptKey);
        const pendingCaptions = this.unconsumedCaptionCountByEpoch.get(pending.sessionEpoch) ?? 0;
        if (pendingCaptions > 0) {
          this.setEpochCount(
            this.unconsumedCaptionCountByEpoch,
            pending.sessionEpoch,
            pendingCaptions - 1
          );
          suppressAnnouncement = true;
        } else {
          const prevRefusals = this.unconsumedRefusalCountByEpoch.get(pending.sessionEpoch) ?? 0;
          this.setEpochCount(
            this.unconsumedRefusalCountByEpoch,
            pending.sessionEpoch,
            prevRefusals + 1
          );
        }
      }
    }

    return {
      matched: true,
      updateId: pending.updateId,
      reason: mapped.reason,
      feedback: mapped.feedback,
      isAudioUnavailable: mapped.isAudioUnavailable,
      suppressAnnouncement,
      shouldRefetch: mapped.shouldRefetch,
      settledAsPlayed: false,
    };
  }

  /**
   * Records a display-only WS `"Audio unavailable."` caption span (no
   * `playback_id`, fenced to `sessionEpoch`) and reports whether it should be
   * suppressed because the corresponding SSE `play_refused` already announced
   * it (or vice versa when SSE arrives second).
   */
  handleAudioUnavailableCaption(
    sessionEpoch: number,
    updateId?: string,
    revision?: number
  ): ManualPlayCaptionDedupeResult {
    if (!isPositiveSafeInteger(sessionEpoch)) {
      return { feedback: AUDIO_UNAVAILABLE_COPY, suppressAnnouncement: false };
    }

    if (isValidManualPlayBindingId(updateId) && isPositiveSafeInteger(revision)) {
      const attemptKey = this.makeAttemptKey(sessionEpoch, updateId, revision);
      if (this.announcedAudioUnavailableKeys.has(attemptKey)) {
        return { feedback: AUDIO_UNAVAILABLE_COPY, suppressAnnouncement: true };
      }
      this.announcedAudioUnavailableKeys.add(attemptKey);
      return { feedback: AUDIO_UNAVAILABLE_COPY, suppressAnnouncement: false };
    }

    const pendingRefusals = this.unconsumedRefusalCountByEpoch.get(sessionEpoch) ?? 0;
    if (pendingRefusals > 0) {
      this.setEpochCount(this.unconsumedRefusalCountByEpoch, sessionEpoch, pendingRefusals - 1);
      return { feedback: AUDIO_UNAVAILABLE_COPY, suppressAnnouncement: true };
    }

    const prevCaptions = this.unconsumedCaptionCountByEpoch.get(sessionEpoch) ?? 0;
    this.setEpochCount(this.unconsumedCaptionCountByEpoch, sessionEpoch, prevCaptions + 1);
    return { feedback: AUDIO_UNAVAILABLE_COPY, suppressAnnouncement: false };
  }

  /**
   * Cancels any pending manual-Play attempt whose session, epoch, installation,
   * device, playback ownership, or lease generation has drifted from
   * `nextBinding`. Never transitions cancelled attempts to `Played`.
   */
  handleBindingChange(
    nextBinding: VoiceManualPlayBinding | null | undefined
  ): readonly ManualPlayCancelledEvent[] {
    const cancelled: ManualPlayCancelledEvent[] = [];

    for (const pending of [...this.pendingByUpdateId.values()]) {
      const drift = classifyBindingDrift(pending, nextBinding);
      if (!drift) continue;
      this.clearPending(pending.updateId);
      cancelled.push({
        updateId: pending.updateId,
        reason: drift.reason,
        feedback: drift.feedback,
        isAudioUnavailable: false,
        settledAsPlayed: false,
      });
    }

    if (!nextBinding || !nextBinding.connected) {
      this.unconsumedCaptionCountByEpoch.clear();
      this.unconsumedRefusalCountByEpoch.clear();
    } else if (isPositiveSafeInteger(nextBinding.sessionEpoch)) {
      for (const epoch of [...this.unconsumedCaptionCountByEpoch.keys()]) {
        if (epoch !== nextBinding.sessionEpoch) {
          this.unconsumedCaptionCountByEpoch.delete(epoch);
        }
      }
      for (const epoch of [...this.unconsumedRefusalCountByEpoch.keys()]) {
        if (epoch !== nextBinding.sessionEpoch) {
          this.unconsumedRefusalCountByEpoch.delete(epoch);
        }
      }
    }

    return cancelled;
  }

  /**
   * Expires any pending attempts that have waited at least `timeoutMs` without
   * claiming or settling. Never transitions timed-out attempts to `Played`.
   */
  expireTimedOut(nowMs: number = this.now()): readonly ManualPlayCancelledEvent[] {
    const expired: ManualPlayCancelledEvent[] = [];
    for (const pending of [...this.pendingByUpdateId.values()]) {
      if (pending.claiming) continue;
      if (nowMs - pending.startedAtMs < this.timeoutMs) continue;
      this.clearPending(pending.updateId);
      const event: ManualPlayCancelledEvent = {
        updateId: pending.updateId,
        reason: 'timeout',
        feedback: TIMEOUT_FEEDBACK,
        isAudioUnavailable: false,
        settledAsPlayed: false,
      };
      expired.push(event);
      this.onTimeout?.(event);
    }
    return expired;
  }

  /** Clears all pending attempts, timers, and dedupe state. */
  dispose(): void {
    for (const timer of this.timersByUpdateId.values()) {
      clearTimeout(timer);
    }
    this.timersByUpdateId.clear();
    this.pendingByUpdateId.clear();
    this.announcedAudioUnavailableKeys.clear();
    this.unconsumedCaptionCountByEpoch.clear();
    this.unconsumedRefusalCountByEpoch.clear();
  }

  private armTimer(updateId: string): void {
    if (!this.scheduleTimers) return;
    this.clearTimer(updateId);
    const timer = setTimeout(() => {
      const pending = this.pendingByUpdateId.get(updateId);
      if (!pending || pending.claiming) return;
      this.clearPending(updateId);
      this.onTimeout?.({
        updateId,
        reason: 'timeout',
        feedback: TIMEOUT_FEEDBACK,
        isAudioUnavailable: false,
        settledAsPlayed: false,
      });
    }, this.timeoutMs);
    this.timersByUpdateId.set(updateId, timer);
  }

  private clearTimer(updateId: string): void {
    const timer = this.timersByUpdateId.get(updateId);
    if (timer !== undefined) {
      clearTimeout(timer);
      this.timersByUpdateId.delete(updateId);
    }
  }

  private clearPending(updateId: string): boolean {
    this.clearTimer(updateId);
    return this.pendingByUpdateId.delete(updateId);
  }

  private makeAttemptKey(sessionEpoch: number, updateId: string, revision: number): string {
    return `${sessionEpoch}:${updateId}:${revision}`;
  }

  private setEpochCount(map: Map<number, number>, epoch: number, count: number): void {
    if (count <= 0) {
      map.delete(epoch);
    } else {
      map.set(epoch, count);
    }
  }
}

function classifyBindingDrift(
  pending: PendingManualPlay,
  nextBinding: VoiceManualPlayBinding | null | undefined
): { readonly reason: ManualPlayDriftReason; readonly feedback: string } | null {
  if (!nextBinding || !nextBinding.connected) {
    return { reason: 'disconnected', feedback: DISCONNECTED_FEEDBACK };
  }
  if (
    nextBinding.sessionId !== pending.sessionId ||
    nextBinding.sessionEpoch !== pending.sessionEpoch
  ) {
    return { reason: 'session_reconnected', feedback: RECONNECTED_FEEDBACK };
  }
  if (
    !nextBinding.playbackOwner ||
    nextBinding.installationId !== pending.installationId ||
    nextBinding.deviceId !== pending.deviceId
  ) {
    return { reason: 'lease_lost', feedback: TAKEOVER_FEEDBACK };
  }
  if (nextBinding.leaseGeneration !== pending.leaseGeneration) {
    return { reason: 'lease_changed', feedback: TAKEOVER_FEEDBACK };
  }
  return null;
}
