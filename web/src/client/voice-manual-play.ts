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

/**
 * Default client-side timeout waiting for terminal settlement (`spoken` or
 * `interrupted`) after `claiming`, so a missed terminal refresh cannot strand
 * an in-flight lock forever. Never infers `Played`.
 */
export const MANUAL_PLAY_SETTLE_TIMEOUT_MS = 60_000;

/** Correlation TTL for attempt-scoped `"Audio unavailable."` deduplication. */
export const AUDIO_UNAVAILABLE_DEDUPE_TTL_MS = 15_000;

/** Maximum retained dedupe entries to keep bookkeeping strictly bounded. */
const MAX_AUDIO_UNAVAILABLE_DEDUPE_ENTRIES = 64;

/** Display-only speech-failure copy (emitted only for eligible speech failures). */
export const AUDIO_UNAVAILABLE_COPY = 'Audio unavailable.';

/** Neutral busy copy used when `foreground_busy`/`skipped_busy` has no confirmed local source. */
export const BUSY_NEUTRAL_FEEDBACK = 'Voice is busy right now. Select Play to try again.';

/** Busy copy used only when a confirmed current local playback attempt is active in this tab. */
export const BUSY_LOCAL_PLAYBACK_FEEDBACK =
  'Audio is playing in this tab. Stop playback, then select Play to try again.';

/** Busy copy used only when an actual, unexpired active draft is present. */
export const BUSY_ACTIVE_DRAFT_FEEDBACK =
  'A voice draft is open. Open draft to finish or cancel it, then select Play to try again.';

/** Minimal, read-only reference to an actual active draft for non-cancelling navigation. */
export interface VoiceActiveDraftRef {
  readonly draftId: string;
  readonly state: string;
  readonly expiresAt?: string | number | null;
  readonly href?: string | null;
}

/** Local tab evidence inspected when resolving recovery for a busy manual-Play refusal. */
export interface ManualPlayBusyContext {
  readonly binding: VoiceManualPlayBinding | null | undefined;
  readonly playbackActive: boolean;
  readonly activePlaybackId: string | null | undefined;
  readonly canStopPlayback: boolean;
  readonly activeDraft?: VoiceActiveDraftRef | null | undefined;
  readonly nowMs?: number;
}

export type ManualPlayBusyRecovery =
  | {
      readonly kind: 'stop_playback';
      readonly feedback: string;
      readonly playbackId: string;
    }
  | {
      readonly kind: 'open_draft';
      readonly feedback: string;
      readonly draftId: string;
      readonly draftHref: string;
    }
  | {
      readonly kind: 'neutral';
      readonly feedback: string;
    };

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

/** Closed-set normalized Hub `play_refused` reason codes (unknown values normalize to `'unknown'`). */
export type ManualPlayRefusedReason =
  | 'lease_not_owner'
  | 'lease_verify_failed'
  | 'lease_degraded'
  | 'lease_lost'
  | 'account_disabled'
  | 'device_muted'
  | 'not_claimable'
  | 'synth_failed'
  | 'verify_rejected'
  | 'not_connected'
  | 'device_unknown'
  | 'foreground_busy'
  | 'skipped_busy'
  | 'away'
  | 'not_visible'
  | 'not_audio_ready'
  | 'readiness_stale'
  | 'source_access_denied'
  | 'source_access_error'
  | 'experiment_off'
  | 'proactive_not_granted'
  | 'interrupted_before_claim'
  | 'claim_error'
  | 'preferences_unavailable'
  | 'device_permission_unavailable'
  | 'unknown';

export interface ManualPlayRefusalFeedback {
  readonly reason: ManualPlayRefusedReason;
  readonly feedback: string;
  readonly isAudioUnavailable: boolean;
  readonly shouldRefetch: boolean;
}

export interface PendingManualPlay {
  /** Immutable local attempt identity, unique per `beginPlay()` call. */
  readonly attemptId: string;
  readonly updateId: string;
  readonly expectedRevision: number;
  /** Committed revision returned by HTTP 200 (`expectedRevision + 1`), or null before HTTP settles. */
  readonly committedRevision: number | null;
  /** Authoritative revision observed on `claiming` (`> committedRevision`), or null before claim. */
  readonly claimedRevision: number | null;
  /** True when matching local WS `playback.start` was observed for this attempt. */
  readonly playbackObserved: boolean;
  /**
   * True when an earlier unresolved attempt timed out at the same revision and
   * binding, making pre-HTTP `play_refused` wakes ambiguous until HTTP 200
   * confirms this attempt owns `expectedRevision + 1`.
   */
  readonly requiresHttpCommitBeforeRefusal: boolean;
  readonly installationId: string;
  readonly deviceId: string;
  readonly sessionId: string;
  readonly sessionEpoch: number;
  readonly leaseGeneration: number;
  readonly startedAtMs: number;
  readonly claimedAtMs: number | null;
  readonly claiming: boolean;
}

export type BeginManualPlayResult =
  | {
      readonly ok: true;
      readonly attemptId: string;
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
  /** True iff `attemptId` matched the active attempt and `committedRevision` was valid (`expectedRevision + 1`). */
  readonly accepted: boolean;
  /** HTTP 200 on manual Play never transitions a card to `Played`. */
  readonly settledAsPlayed: false;
  readonly pending: PendingManualPlay | null;
  /**
   * Populated when an ambiguous early `play_refused` wake was buffered while
   * this attempt's HTTP POST was in flight and flushed once HTTP 200 confirmed
   * ownership of `committedRevision`.
   */
  readonly earlyRefusal?: Extract<ManualPlayWakeHandleResult, { readonly matched: true }>;
  /**
   * Populated when ambiguous pre-HTTP claim/local-playback/settlement evidence
   * was buffered while this attempt's HTTP POST was in flight and replayed once
   * HTTP 200 confirmed ownership of `committedRevision`.
   */
  readonly earlySettlement?: ManualPlayDeliveryReconcileResult;
}

export type ManualPlayDeliveryReconcileOutcome =
  | 'played'
  | 'interrupted'
  | 'claiming'
  | 'pending'
  | 'stale_ignored'
  | 'cleared';

export interface ManualPlayDeliveryReconcileResult {
  readonly outcome: ManualPlayDeliveryReconcileOutcome;
  /** True exclusively when fresh post-claim `delivery_status === 'spoken'` settles this attempt. */
  readonly settledAsPlayed: boolean;
  readonly clearedPending: boolean;
}

export type ManualPlayWakeHandleResult =
  | {
      readonly matched: false;
      readonly buffered?: boolean;
    }
  | {
      readonly matched: true;
      readonly attemptId: string;
      readonly updateId: string;
      readonly reason: ManualPlayRefusedReason;
      readonly feedback: string;
      readonly isAudioUnavailable: boolean;
      readonly suppressAnnouncement: boolean;
      readonly shouldRefetch: boolean;
      readonly settledAsPlayed: false;
    };

export interface ManualPlayCaptionAttribution {
  readonly attemptId?: string;
  readonly updateId?: string;
  readonly revision?: number;
}

export interface ManualPlayCaptionDedupeResult {
  readonly feedback: typeof AUDIO_UNAVAILABLE_COPY;
  readonly suppressAnnouncement: boolean;
  readonly attributedAttemptId: string | null;
}

export type ManualPlayDriftReason =
  | 'disconnected'
  | 'session_reconnected'
  | 'lease_lost'
  | 'lease_changed';

export interface ManualPlayCancelledEvent {
  readonly attemptId: string;
  readonly updateId: string;
  readonly reason: ManualPlayDriftReason | 'timeout' | 'settle_timeout';
  readonly feedback: string;
  readonly isAudioUnavailable: false;
  readonly settledAsPlayed: false;
  readonly shouldRefetch: boolean;
}

export interface VoiceManualPlayTrackerOptions {
  readonly timeoutMs?: number;
  readonly settleTimeoutMs?: number;
  readonly dedupeTtlMs?: number;
  readonly now?: () => number;
  readonly onTimeout?: (event: ManualPlayCancelledEvent) => void;
  /** When false, skips scheduling `setTimeout` (use `expireTimedOut(nowMs)` instead). */
  readonly scheduleTimers?: boolean;
}

interface DedupeBindingTuple {
  readonly installationId: string;
  readonly deviceId: string;
  readonly sessionId: string;
  readonly sessionEpoch: number;
  readonly leaseGeneration: number;
}

interface RecentRefusalDedupeEntry extends DedupeBindingTuple {
  readonly attemptId: string;
  readonly updateId: string;
  readonly revision: number;
  readonly recordedAtMs: number;
  consumedByCaption: boolean;
}

interface AttributedCaptionDedupeEntry extends DedupeBindingTuple {
  readonly attemptId: string;
  readonly recordedAtMs: number;
}

interface UnresolvedTimedOutAttempt extends DedupeBindingTuple {
  readonly attemptId: string;
  readonly updateId: string;
  readonly expectedRevision: number;
  readonly timedOutAtMs: number;
}

interface BufferedDeliveryEvent {
  readonly deliveryStatus: VoiceProactiveDeliveryStatus;
  readonly revision: number;
}

const NOT_OWNER_FEEDBACK =
  'This tab does not currently control Voice audio. Select Listen here, then try again.';
const LEASE_CHECK_FAILED_FEEDBACK = 'Could not verify Voice audio control for this tab. Try again.';
const LEASE_CHANGED_FEEDBACK =
  'Voice audio control changed for this tab. Select Listen here, then try again.';
const DISCONNECTED_FEEDBACK = 'Connect Voice to play this update.';
const SESSION_CHANGED_FEEDBACK = 'Voice session changed. Select Play to try again.';
const CONNECTION_CHANGED_FEEDBACK =
  'Voice connection changed. Reconnect if needed and select Play to try again.';
const DEVICE_MUTED_FEEDBACK = 'Muted on this device. Unmute to play.';
const ACCOUNT_DISABLED_FEEDBACK = 'Proactive updates are turned off for your account.';
const NOT_CLAIMABLE_FEEDBACK =
  'This update changed and could not be played. Refresh and try again.';
const TIMEOUT_FEEDBACK = 'Could not start audio in this tab. Try again.';
const SETTLE_TIMEOUT_FEEDBACK = 'Could not confirm audio playback in this tab. Try again.';
const GENERIC_FAILURE_FEEDBACK = 'Could not start audio. Try again.';

const ELIGIBLE_AUDIO_UNAVAILABLE_REASONS = new Set<ManualPlayRefusedReason>([
  'synth_failed',
  'verify_rejected',
]);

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
 * Returns true iff `deliveryStatus` is the authoritative `Played` badge status.
 * Only `delivery_status === 'spoken'` represents `Played` — never HTTP 200,
 * `claiming`, `interrupted`, `card_only`, `catch_up`, or timeout.
 *
 * Note: For an active replay of a previously `spoken` card, historical
 * `delivery_status === 'spoken'` does NOT settle the new attempt; use
 * `VoiceManualPlayTracker.reconcileDeliveryStatus` with the authoritative
 * revision to confirm fresh post-claim settlement.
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
      feedback: NOT_OWNER_FEEDBACK,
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
 * feedback using neutral lease wording. Any unrecognized reason is normalized
 * to `'unknown'`. `"Audio unavailable."` (`isAudioUnavailable: true`) is
 * emitted exclusively for eligible speech failures (`synth_failed`,
 * `verify_rejected`).
 */
export function mapPlayRefusedReason(reason: string | undefined): ManualPlayRefusalFeedback {
  const normalized = typeof reason === 'string' ? reason.trim() : '';
  switch (normalized) {
    case 'lease_not_owner':
    case 'lease_lost':
      return {
        reason: normalized,
        feedback: NOT_OWNER_FEEDBACK,
        isAudioUnavailable: false,
        shouldRefetch: false,
      };
    case 'lease_verify_failed':
    case 'lease_degraded':
      return {
        reason: normalized,
        feedback: LEASE_CHECK_FAILED_FEEDBACK,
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
        feedback: CONNECTION_CHANGED_FEEDBACK,
        isAudioUnavailable: false,
        shouldRefetch: false,
      };
    case 'foreground_busy':
    case 'skipped_busy':
      return {
        reason: normalized,
        feedback: BUSY_NEUTRAL_FEEDBACK,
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
      return {
        reason: normalized,
        feedback: 'Could not verify access to this update right now. Try again.',
        isAudioUnavailable: false,
        shouldRefetch: false,
      };
    case 'experiment_off':
    case 'proactive_not_granted':
      return {
        reason: normalized,
        feedback: 'Proactive voice playback is not enabled for this account.',
        isAudioUnavailable: false,
        shouldRefetch: false,
      };
    case 'interrupted_before_claim':
    case 'claim_error':
    case 'preferences_unavailable':
    case 'device_permission_unavailable':
      return {
        reason: normalized,
        feedback: GENERIC_FAILURE_FEEDBACK,
        isAudioUnavailable: false,
        shouldRefetch: false,
      };
    default:
      return {
        reason: 'unknown',
        feedback: GENERIC_FAILURE_FEEDBACK,
        isAudioUnavailable: false,
        shouldRefetch: false,
      };
  }
}

/**
 * Returns true iff `reason` is a busy manual-Play refusal (`foreground_busy` or
 * `skipped_busy`), which by itself cannot identify whether local playback, an
 * active draft, remote activity, or a scheduler slot is holding the session.
 */
export function isBusyRefusalReason(reason: ManualPlayRefusedReason | undefined): boolean {
  return reason === 'foreground_busy' || reason === 'skipped_busy';
}

function isSafeRelativeInAppHref(href: string): boolean {
  return href.startsWith('/') && !href.startsWith('//') && !/[\r\n]/.test(href);
}

/**
 * Validates that `draft` represents an actual, currently active, unexpired
 * draft (`state === 'draft'`, non-empty `draftId`, and `expiresAt > nowMs`
 * when provided). Returns `null` fail-closed for missing, terminal, or expired
 * drafts so the UI never offers draft navigation when none is active.
 */
export function resolveConfirmedActiveDraft(
  draft: VoiceActiveDraftRef | null | undefined,
  nowMs: number = Date.now()
): { readonly draftId: string; readonly draftHref: string } | null {
  if (!draft || typeof draft !== 'object') return null;
  const draftId = typeof draft.draftId === 'string' ? draft.draftId.trim() : '';
  if (!draftId) return null;
  if (draft.state !== 'draft') return null;
  if (draft.expiresAt !== undefined && draft.expiresAt !== null) {
    const expiresMs =
      typeof draft.expiresAt === 'number' ? draft.expiresAt : Date.parse(String(draft.expiresAt));
    if (!Number.isFinite(expiresMs) || expiresMs <= nowMs) {
      return null;
    }
  }
  const rawHref = typeof draft.href === 'string' ? draft.href.trim() : '';
  const draftHref =
    rawHref && isSafeRelativeInAppHref(rawHref)
      ? rawHref
      : `/voice?draftId=${encodeURIComponent(draftId)}`;
  return { draftId, draftHref };
}

/**
 * Resolves context-aware recovery for `foreground_busy` / `skipped_busy`
 * manual-Play refusals:
 * - Offers `stop_playback` ONLY for a confirmed current local playback attempt
 *   in this connected playback-owning tab (valid binding, `playbackActive`,
 *   non-empty `activePlaybackId`, and `canStopPlayback`).
 * - Offers `open_draft` ONLY for an actual, unexpired active draft (navigating
 *   without cancelling it).
 * - Falls back to `neutral` busy feedback + a way back to Play otherwise.
 */
export function resolveManualPlayBusyRecovery(
  context: ManualPlayBusyContext
): ManualPlayBusyRecovery {
  const playbackId =
    typeof context.activePlaybackId === 'string' ? context.activePlaybackId.trim() : '';
  if (
    context.canStopPlayback &&
    context.playbackActive === true &&
    playbackId.length > 0 &&
    hasValidManualPlayBinding(context.binding)
  ) {
    return {
      kind: 'stop_playback',
      feedback: BUSY_LOCAL_PLAYBACK_FEEDBACK,
      playbackId,
    };
  }

  const confirmedDraft = resolveConfirmedActiveDraft(context.activeDraft, context.nowMs);
  if (confirmedDraft) {
    return {
      kind: 'open_draft',
      feedback: BUSY_ACTIVE_DRAFT_FEEDBACK,
      draftId: confirmedDraft.draftId,
      draftHref: confirmedDraft.draftHref,
    };
  }

  return {
    kind: 'neutral',
    feedback: BUSY_NEUTRAL_FEEDBACK,
  };
}

/**
 * Strictly matches an inbound SSE `play_refused` wake against a pending
 * manual-Play attempt on `kind === 'update_changed'`, `action === 'play_refused'`,
 * and the full `(update_id, revision, installation_id, device_id, session_id,
 * session_epoch, lease_generation)` tuple. Unrelated wake kinds, tabs,
 * sessions, epochs, leases, revisions, or updates are ignored (`false`).
 */
export function matchesPlayRefusedWake(
  pending: PendingManualPlay,
  wake: VoiceManualPlayWakeDetail | null | undefined
): boolean {
  if (!wake || wake.kind !== 'update_changed' || wake.action !== 'play_refused') return false;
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
 * - Assigns an immutable local `attemptId` to every attempt so late HTTP
 *   results from a timed-out or cancelled attempt cannot clear or rewrite a
 *   newer retry on the same card.
 * - Enforces per-card in-flight locking (prevents double-click while allowing
 *   fresh explicit replay after settlement with incremented `expected_revision`).
 * - Never promotes HTTP 200, historical `spoken`/`interrupted` status on
 *   replay, or timeout to `Played`; requires fresh post-claim revision evidence
 *   with `delivery_status === 'spoken'`.
 * - Bounds post-claim waiting with `MANUAL_PLAY_SETTLE_TIMEOUT_MS` so a missed
 *   terminal refresh cannot strand an in-flight lock forever (never inferring
 *   `Played`).
 * - Filters `play_refused` wakes strictly by `kind === 'update_changed'` and
 *   the full binding tuple.
 * - Cancels pending attempts immediately on session/epoch/lease/owner drift.
 * - Scopes `"Audio unavailable."` deduplication to attributable attempts with
 *   bounded, expiring bookkeeping cleared on binding change.
 */
export class VoiceManualPlayTracker {
  private readonly timeoutMs: number;
  private readonly settleTimeoutMs: number;
  private readonly dedupeTtlMs: number;
  private readonly now: () => number;
  private readonly onTimeout: ((event: ManualPlayCancelledEvent) => void) | undefined;
  private readonly scheduleTimers: boolean;

  private nextAttemptSeq = 1;
  private readonly pendingByUpdateId = new Map<string, PendingManualPlay>();
  private readonly timersByUpdateId = new Map<string, ReturnType<typeof setTimeout>>();
  private readonly bufferedEarlyRefusalsByAttemptId = new Map<string, VoiceManualPlayWakeDetail>();
  private readonly bufferedEarlyPlaybackStartedByAttemptId = new Map<
    string,
    VoiceManualPlayBinding
  >();
  private readonly bufferedEarlyDeliveriesByAttemptId = new Map<string, BufferedDeliveryEvent[]>();
  private readonly unresolvedTimedOutByAttemptId = new Map<string, UnresolvedTimedOutAttempt>();

  private readonly attributedCaptionsByAttemptId = new Map<string, AttributedCaptionDedupeEntry>();
  private readonly recentRefusalsByAttemptId = new Map<string, RecentRefusalDedupeEntry>();

  constructor(options: VoiceManualPlayTrackerOptions = {}) {
    this.timeoutMs =
      options.timeoutMs !== undefined && options.timeoutMs > 0
        ? options.timeoutMs
        : MANUAL_PLAY_TIMEOUT_MS;
    this.settleTimeoutMs =
      options.settleTimeoutMs !== undefined && options.settleTimeoutMs > 0
        ? options.settleTimeoutMs
        : MANUAL_PLAY_SETTLE_TIMEOUT_MS;
    this.dedupeTtlMs =
      options.dedupeTtlMs !== undefined && options.dedupeTtlMs > 0
        ? options.dedupeTtlMs
        : AUDIO_UNAVAILABLE_DEDUPE_TTL_MS;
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
   * Preflights and locks a card for manual Play with a fresh immutable
   * `attemptId`. Rejects duplicate clicks while an attempt for `updateId` is
   * already in flight.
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

    const attemptId = `mp_${this.nextAttemptSeq++}`;
    const requiresHttpCommitBeforeRefusal = this.hasUnresolvedTimedOutMatch(
      input.updateId,
      preflight.request.expected_revision,
      {
        installationId: preflight.request.installation_id,
        deviceId: preflight.request.device_id,
        sessionId: preflight.request.session_id,
        sessionEpoch: preflight.request.session_epoch,
        leaseGeneration: preflight.request.lease_generation,
      }
    );
    const pending: PendingManualPlay = Object.freeze({
      attemptId,
      updateId: input.updateId,
      expectedRevision: preflight.request.expected_revision,
      committedRevision: null,
      claimedRevision: null,
      playbackObserved: false,
      requiresHttpCommitBeforeRefusal,
      installationId: preflight.request.installation_id,
      deviceId: preflight.request.device_id,
      sessionId: preflight.request.session_id,
      sessionEpoch: preflight.request.session_epoch,
      leaseGeneration: preflight.request.lease_generation,
      startedAtMs: this.now(),
      claimedAtMs: null,
      claiming: false,
    });

    this.pendingByUpdateId.set(input.updateId, pending);
    this.armTimer(input.updateId, attemptId, this.timeoutMs, 'timeout');

    return {
      ok: true,
      attemptId,
      request: preflight.request,
      pending,
    };
  }

  /**
   * Records HTTP 200 acceptance of `POST .../action` (`action: 'play'`) for a
   * specific `attemptId`. Ignores stale/unknown attempts and rejects invalid or
   * unexpected committed revisions (must equal `expectedRevision + 1`). Never
   * transitions the card to `Played`.
   */
  recordHttpAccepted(
    updateId: string,
    attemptId: string,
    committedRevision: number,
    _deliveryStatus?: VoiceProactiveDeliveryStatus
  ): ManualPlayHttpAcceptedResult {
    const existing = this.pendingByUpdateId.get(updateId);
    if (!existing || existing.attemptId !== attemptId) {
      return { accepted: false, settledAsPlayed: false, pending: existing ?? null };
    }
    const expectedCommitted = existing.expectedRevision + 1;
    if (!isPositiveSafeInteger(committedRevision) || committedRevision !== expectedCommitted) {
      return { accepted: false, settledAsPlayed: false, pending: existing };
    }
    if (existing.committedRevision !== null && existing.committedRevision !== committedRevision) {
      return { accepted: false, settledAsPlayed: false, pending: existing };
    }
    const updated: PendingManualPlay = Object.freeze({
      ...existing,
      committedRevision,
      requiresHttpCommitBeforeRefusal: false,
    });
    this.pendingByUpdateId.set(updateId, updated);

    const bufferedWake = this.bufferedEarlyRefusalsByAttemptId.get(attemptId);
    const bufferedPlaybackBinding = this.bufferedEarlyPlaybackStartedByAttemptId.get(attemptId);
    const bufferedDeliveries = this.bufferedEarlyDeliveriesByAttemptId.get(attemptId);
    this.bufferedEarlyRefusalsByAttemptId.delete(attemptId);
    this.bufferedEarlyPlaybackStartedByAttemptId.delete(attemptId);
    this.bufferedEarlyDeliveriesByAttemptId.delete(attemptId);

    if (bufferedWake && matchesPlayRefusedWake(updated, bufferedWake)) {
      const flushed = this.settleMatchedRefusal(updated, bufferedWake);
      return {
        accepted: true,
        settledAsPlayed: false,
        pending: null,
        earlyRefusal: flushed,
      };
    }

    if (bufferedPlaybackBinding) {
      this.recordLocalPlaybackStarted(updateId, bufferedPlaybackBinding);
    }

    let earlySettlement: ManualPlayDeliveryReconcileResult | undefined;
    if (bufferedDeliveries && bufferedDeliveries.length > 0) {
      for (const ev of bufferedDeliveries) {
        const res = this.reconcileDeliveryStatus(updateId, ev.deliveryStatus, ev.revision);
        earlySettlement = res;
        if (res.clearedPending) {
          break;
        }
      }
    }

    const currentPending = this.pendingByUpdateId.get(updateId) ?? null;
    return {
      accepted: true,
      settledAsPlayed: false,
      pending: currentPending,
      ...(earlySettlement ? { earlySettlement } : {}),
    };
  }

  /**
   * Releases the per-card lock when the HTTP POST fails (e.g. 409 conflict,
   * 400, 500, or network error), strictly gated on the owning `attemptId`.
   */
  recordHttpFailed(updateId: string, attemptId: string): boolean {
    this.unresolvedTimedOutByAttemptId.delete(attemptId);
    this.bufferedEarlyRefusalsByAttemptId.delete(attemptId);
    this.bufferedEarlyPlaybackStartedByAttemptId.delete(attemptId);
    this.bufferedEarlyDeliveriesByAttemptId.delete(attemptId);
    const existing = this.pendingByUpdateId.get(updateId);
    if (!existing || existing.attemptId !== attemptId) {
      return false;
    }
    return this.clearPending(updateId);
  }

  /**
   * Records matching local WS `playback.start(kind: 'proactive_update')`
   * evidence for an active attempt so a coalesced `spoken`/`interrupted`
   * settlement (where the intermediate `claiming` refresh was coalesced) can
   * still settle cleanly once an authoritative post-commit revision arrives.
   *
   * When the attempt is an ambiguous same-revision retry whose HTTP POST has
   * not yet confirmed ownership, the local-start event is buffered until HTTP
   * acceptance and discarded on HTTP failure, timeout, or binding drift.
   */
  recordLocalPlaybackStarted(
    updateId: string,
    binding: VoiceManualPlayBinding | null | undefined
  ): boolean {
    const existing = this.pendingByUpdateId.get(updateId);
    if (!existing || !binding || !matchesBindingTuple(existing, binding)) {
      return false;
    }
    if (existing.committedRevision === null && existing.requiresHttpCommitBeforeRefusal) {
      if (!this.bufferedEarlyPlaybackStartedByAttemptId.has(existing.attemptId)) {
        this.bufferedEarlyPlaybackStartedByAttemptId.set(existing.attemptId, binding);
      }
      return false;
    }
    if (existing.playbackObserved) {
      return true;
    }
    const claimedAtMs = existing.claimedAtMs ?? this.now();
    this.pendingByUpdateId.set(
      updateId,
      Object.freeze({
        ...existing,
        playbackObserved: true,
        claimedAtMs,
      })
    );
    if (!existing.claiming) {
      this.armTimer(updateId, existing.attemptId, this.settleTimeoutMs, 'settle_timeout');
    }
    return true;
  }

  /**
   * Reconciles an authoritative Hub `(deliveryStatus, revision)` snapshot for
   * `updateId` against an active attempt.
   *
   * - Historical `spoken`/`interrupted` or stale `claiming` at or below the
   *   HTTP click-commit revision (`committedRevision ?? expectedRevision + 1`)
   *   are ignored (`outcome: 'stale_ignored'`, `settledAsPlayed: false`) so
   *   replaying a previously spoken or interrupted card never produces false
   *   completion.
   * - `claiming` requires `revision > commitRev` and arms the bounded
   *   `settleTimeoutMs` safety timer so a missed terminal refresh cannot strand
   *   the lock forever.
   * - `spoken` / `interrupted` require fresh post-claim revision evidence
   *   (`revision > claimedRevision` when claim was observed, or
   *   `revision >= commitRev + 2` when `claiming` and settlement coalesced).
   */
  reconcileDeliveryStatus(
    updateId: string,
    deliveryStatus: VoiceProactiveDeliveryStatus,
    revision: number
  ): ManualPlayDeliveryReconcileResult {
    const existing = this.pendingByUpdateId.get(updateId);
    if (!existing) {
      return {
        outcome: 'pending',
        settledAsPlayed: false,
        clearedPending: false,
      };
    }

    if (!isPositiveSafeInteger(revision)) {
      return {
        outcome: 'stale_ignored',
        settledAsPlayed: false,
        clearedPending: false,
      };
    }

    // For an ambiguous same-revision retry whose HTTP POST has not yet
    // confirmed ownership, buffer delivery transitions until HTTP acceptance
    // (and discard on conflict/failure, timeout, or binding drift).
    if (existing.committedRevision === null && existing.requiresHttpCommitBeforeRefusal) {
      const queue = this.bufferedEarlyDeliveriesByAttemptId.get(existing.attemptId) ?? [];
      if (queue.length < MAX_AUDIO_UNAVAILABLE_DEDUPE_ENTRIES) {
        queue.push({ deliveryStatus, revision });
        this.bufferedEarlyDeliveriesByAttemptId.set(existing.attemptId, queue);
      }
      return {
        outcome: 'pending',
        settledAsPlayed: false,
        clearedPending: false,
      };
    }

    const commitRev = existing.committedRevision ?? existing.expectedRevision + 1;

    if (deliveryStatus === 'claiming') {
      if (revision <= commitRev) {
        return {
          outcome: 'stale_ignored',
          settledAsPlayed: false,
          clearedPending: false,
        };
      }
      if (existing.claimedRevision !== null && revision < existing.claimedRevision) {
        return {
          outcome: 'stale_ignored',
          settledAsPlayed: false,
          clearedPending: false,
        };
      }
      const nextClaimedRev =
        existing.claimedRevision !== null ? Math.max(existing.claimedRevision, revision) : revision;
      const claimedAtMs = existing.claimedAtMs ?? this.now();
      this.pendingByUpdateId.set(
        updateId,
        Object.freeze({
          ...existing,
          claiming: true,
          claimedRevision: nextClaimedRev,
          claimedAtMs,
        })
      );
      if (!existing.claiming) {
        this.armTimer(updateId, existing.attemptId, this.settleTimeoutMs, 'settle_timeout');
      }
      return {
        outcome: 'claiming',
        settledAsPlayed: false,
        clearedPending: false,
      };
    }

    if (deliveryStatus === 'spoken' || deliveryStatus === 'interrupted') {
      // Revision distance alone cannot prove playback (e.g. metadata writes
      // such as mark_seen/mute_source can bump revision while retaining
      // historical 'spoken'). Require either an observed post-commit claim
      // or matching local playback evidence for this attempt.
      if (existing.claimedRevision !== null) {
        if (revision <= existing.claimedRevision) {
          return {
            outcome: 'stale_ignored',
            settledAsPlayed: false,
            clearedPending: false,
          };
        }
      } else if (existing.playbackObserved) {
        if (revision <= commitRev) {
          return {
            outcome: 'stale_ignored',
            settledAsPlayed: false,
            clearedPending: false,
          };
        }
      } else {
        return {
          outcome: 'stale_ignored',
          settledAsPlayed: false,
          clearedPending: false,
        };
      }
      const cleared = this.clearPending(updateId);
      if (deliveryStatus === 'spoken') {
        return {
          outcome: 'played',
          settledAsPlayed: true,
          clearedPending: cleared,
        };
      }
      return {
        outcome: 'interrupted',
        settledAsPlayed: false,
        clearedPending: cleared,
      };
    }

    if (TERMINAL_NON_PLAYED_STATUSES.has(deliveryStatus)) {
      if (revision <= existing.expectedRevision) {
        return {
          outcome: 'stale_ignored',
          settledAsPlayed: false,
          clearedPending: false,
        };
      }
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
   * Processes an inbound SSE wake. Ignores wakes whose `kind !== 'update_changed'`
   * or whose binding/revision does not match the active attempt. Matching
   * refusals clear the pending tracker and return normalized feedback with
   * attempt-scoped `"Audio unavailable."` deduplication.
   */
  handleWake(wake: VoiceManualPlayWakeDetail | null | undefined): ManualPlayWakeHandleResult {
    if (!wake || wake.kind !== 'update_changed' || wake.action !== 'play_refused') {
      return { matched: false };
    }
    if (!wake.update_id) {
      return { matched: false };
    }
    const pending = this.pendingByUpdateId.get(wake.update_id);
    if (!pending || !matchesPlayRefusedWake(pending, wake)) {
      return { matched: false };
    }

    if (pending.committedRevision === null && pending.requiresHttpCommitBeforeRefusal) {
      if (!this.bufferedEarlyRefusalsByAttemptId.has(pending.attemptId)) {
        this.bufferedEarlyRefusalsByAttemptId.set(pending.attemptId, wake);
      }
      return { matched: false, buffered: true };
    }

    return this.settleMatchedRefusal(pending, wake);
  }

  private settleMatchedRefusal(
    pending: PendingManualPlay,
    wake: VoiceManualPlayWakeDetail
  ): Extract<ManualPlayWakeHandleResult, { readonly matched: true }> {
    const nowMs = this.now();
    this.pruneDedupeState(nowMs);
    const attributedCaption = this.attributedCaptionsByAttemptId.get(pending.attemptId);
    this.clearPending(pending.updateId);

    const mapped = mapPlayRefusedReason(wake.reason);
    let suppressAnnouncement = false;

    if (mapped.isAudioUnavailable && ELIGIBLE_AUDIO_UNAVAILABLE_REASONS.has(mapped.reason)) {
      if (attributedCaption && nowMs - attributedCaption.recordedAtMs <= this.dedupeTtlMs) {
        suppressAnnouncement = true;
      } else {
        const rev = wake.revision ?? pending.committedRevision ?? pending.expectedRevision + 1;
        this.recordRecentRefusal({
          attemptId: pending.attemptId,
          updateId: pending.updateId,
          revision: rev,
          installationId: pending.installationId,
          deviceId: pending.deviceId,
          sessionId: pending.sessionId,
          sessionEpoch: pending.sessionEpoch,
          leaseGeneration: pending.leaseGeneration,
          recordedAtMs: nowMs,
          consumedByCaption: false,
        });
      }
    }

    return {
      matched: true,
      attemptId: pending.attemptId,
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
   * suppressed because an attributable manual-Play refusal already announced
   * it (or vice versa when SSE arrives second).
   *
   * Unrelated captions (no active attributable attempt and no recent matching
   * manual-Play refusal) are never stored to silence future manual-Play
   * failures, and ambiguous uncorrelated captions across multiple concurrent
   * pending attempts do not swallow feedback.
   */
  handleAudioUnavailableCaption(
    sessionEpoch: number,
    attribution?: ManualPlayCaptionAttribution
  ): ManualPlayCaptionDedupeResult {
    const nowMs = this.now();
    this.pruneDedupeState(nowMs);

    if (!isPositiveSafeInteger(sessionEpoch)) {
      return {
        feedback: AUDIO_UNAVAILABLE_COPY,
        suppressAnnouncement: false,
        attributedAttemptId: null,
      };
    }

    // 1. Explicit attribution by attemptId or (updateId, revision).
    if (attribution && isValidManualPlayBindingId(attribution.attemptId)) {
      const recent = this.recentRefusalsByAttemptId.get(attribution.attemptId);
      if (recent && recent.sessionEpoch === sessionEpoch && !recent.consumedByCaption) {
        recent.consumedByCaption = true;
        return {
          feedback: AUDIO_UNAVAILABLE_COPY,
          suppressAnnouncement: true,
          attributedAttemptId: recent.attemptId,
        };
      }
      const active = this.findPendingByAttemptId(attribution.attemptId);
      if (active && active.sessionEpoch === sessionEpoch) {
        this.recordAttributedCaption(active, nowMs);
        return {
          feedback: AUDIO_UNAVAILABLE_COPY,
          suppressAnnouncement: false,
          attributedAttemptId: active.attemptId,
        };
      }
      return {
        feedback: AUDIO_UNAVAILABLE_COPY,
        suppressAnnouncement: false,
        attributedAttemptId: null,
      };
    }

    if (
      attribution &&
      isValidManualPlayBindingId(attribution.updateId) &&
      isPositiveSafeInteger(attribution.revision)
    ) {
      for (const recent of this.recentRefusalsByAttemptId.values()) {
        if (
          recent.sessionEpoch === sessionEpoch &&
          recent.updateId === attribution.updateId &&
          recent.revision === attribution.revision &&
          !recent.consumedByCaption
        ) {
          recent.consumedByCaption = true;
          return {
            feedback: AUDIO_UNAVAILABLE_COPY,
            suppressAnnouncement: true,
            attributedAttemptId: recent.attemptId,
          };
        }
      }
      const active = this.pendingByUpdateId.get(attribution.updateId);
      if (
        active &&
        active.sessionEpoch === sessionEpoch &&
        (active.committedRevision ?? active.expectedRevision + 1) === attribution.revision
      ) {
        this.recordAttributedCaption(active, nowMs);
        return {
          feedback: AUDIO_UNAVAILABLE_COPY,
          suppressAnnouncement: false,
          attributedAttemptId: active.attemptId,
        };
      }
      return {
        feedback: AUDIO_UNAVAILABLE_COPY,
        suppressAnnouncement: false,
        attributedAttemptId: null,
      };
    }

    // 2. Uncorrelated caption (epoch-only): match only if uniquely attributable.
    const matchingRefusals = [...this.recentRefusalsByAttemptId.values()].filter(
      (entry) => entry.sessionEpoch === sessionEpoch && !entry.consumedByCaption
    );
    const matchingActive = [...this.pendingByUpdateId.values()].filter(
      (pending) => pending.sessionEpoch === sessionEpoch
    );

    if (matchingRefusals.length === 1 && matchingActive.length === 0) {
      const target = matchingRefusals[0];
      target.consumedByCaption = true;
      return {
        feedback: AUDIO_UNAVAILABLE_COPY,
        suppressAnnouncement: true,
        attributedAttemptId: target.attemptId,
      };
    }

    if (matchingActive.length === 1 && matchingRefusals.length === 0) {
      const target = matchingActive[0];
      this.recordAttributedCaption(target, nowMs);
      return {
        feedback: AUDIO_UNAVAILABLE_COPY,
        suppressAnnouncement: false,
        attributedAttemptId: target.attemptId,
      };
    }

    // Either zero attributable attempts (unrelated earlier caption) or ambiguous
    // across multiple concurrent attempts: do not record or swallow feedback.
    return {
      feedback: AUDIO_UNAVAILABLE_COPY,
      suppressAnnouncement: false,
      attributedAttemptId: null,
    };
  }

  /**
   * Cancels any pending manual-Play attempt whose session, epoch, installation,
   * device, playback ownership, or lease generation has drifted from
   * `nextBinding`, and clears stale dedupe bookkeeping. Never transitions
   * cancelled attempts to `Played`.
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
        attemptId: pending.attemptId,
        updateId: pending.updateId,
        reason: drift.reason,
        feedback: drift.feedback,
        isAudioUnavailable: false,
        settledAsPlayed: false,
        shouldRefetch: false,
      });
    }

    if (!nextBinding || !nextBinding.connected || !nextBinding.playbackOwner) {
      this.attributedCaptionsByAttemptId.clear();
      this.recentRefusalsByAttemptId.clear();
      this.unresolvedTimedOutByAttemptId.clear();
    } else {
      for (const [attemptId, entry] of [...this.attributedCaptionsByAttemptId.entries()]) {
        if (
          !matchesBindingTuple(entry, nextBinding) ||
          cancelled.some((c) => c.attemptId === attemptId)
        ) {
          this.attributedCaptionsByAttemptId.delete(attemptId);
        }
      }
      for (const [attemptId, entry] of [...this.recentRefusalsByAttemptId.entries()]) {
        if (
          !matchesBindingTuple(entry, nextBinding) ||
          cancelled.some((c) => c.attemptId === attemptId)
        ) {
          this.recentRefusalsByAttemptId.delete(attemptId);
        }
      }
      for (const [attemptId, entry] of [...this.unresolvedTimedOutByAttemptId.entries()]) {
        if (!matchesBindingTuple(entry, nextBinding)) {
          this.unresolvedTimedOutByAttemptId.delete(attemptId);
        }
      }
    }

    return cancelled;
  }

  /**
   * Expires any pending attempts that have waited at least `timeoutMs` without
   * claiming, or at least `settleTimeoutMs` after claiming without terminal
   * settlement. Never transitions timed-out attempts to `Played`.
   */
  expireTimedOut(nowMs: number = this.now()): readonly ManualPlayCancelledEvent[] {
    const expired: ManualPlayCancelledEvent[] = [];
    for (const pending of [...this.pendingByUpdateId.values()]) {
      if (!pending.claiming && !pending.playbackObserved) {
        if (nowMs - pending.startedAtMs < this.timeoutMs) continue;
        this.recordUnresolvedTimedOut(pending, nowMs);
        this.clearPending(pending.updateId);
        const event: ManualPlayCancelledEvent = {
          attemptId: pending.attemptId,
          updateId: pending.updateId,
          reason: 'timeout',
          feedback: TIMEOUT_FEEDBACK,
          isAudioUnavailable: false,
          settledAsPlayed: false,
          shouldRefetch: false,
        };
        expired.push(event);
        this.onTimeout?.(event);
      } else {
        const anchorMs = pending.claimedAtMs ?? pending.startedAtMs;
        if (nowMs - anchorMs < this.settleTimeoutMs) continue;
        this.clearPending(pending.updateId);
        const event: ManualPlayCancelledEvent = {
          attemptId: pending.attemptId,
          updateId: pending.updateId,
          reason: 'settle_timeout',
          feedback: SETTLE_TIMEOUT_FEEDBACK,
          isAudioUnavailable: false,
          settledAsPlayed: false,
          shouldRefetch: true,
        };
        expired.push(event);
        this.onTimeout?.(event);
      }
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
    this.bufferedEarlyRefusalsByAttemptId.clear();
    this.bufferedEarlyPlaybackStartedByAttemptId.clear();
    this.bufferedEarlyDeliveriesByAttemptId.clear();
    this.unresolvedTimedOutByAttemptId.clear();
    this.attributedCaptionsByAttemptId.clear();
    this.recentRefusalsByAttemptId.clear();
  }

  private armTimer(
    updateId: string,
    attemptId: string,
    delayMs: number,
    reason: 'timeout' | 'settle_timeout'
  ): void {
    if (!this.scheduleTimers) return;
    this.clearTimer(updateId);
    const timer = setTimeout(() => {
      const pending = this.pendingByUpdateId.get(updateId);
      if (!pending || pending.attemptId !== attemptId) return;
      if (reason === 'timeout' && (pending.claiming || pending.playbackObserved)) return;
      if (reason === 'settle_timeout' && !pending.claiming && !pending.playbackObserved) return;
      if (reason === 'timeout') {
        this.recordUnresolvedTimedOut(pending, this.now());
      }
      this.clearPending(updateId);
      this.onTimeout?.({
        attemptId: pending.attemptId,
        updateId: pending.updateId,
        reason,
        feedback: reason === 'timeout' ? TIMEOUT_FEEDBACK : SETTLE_TIMEOUT_FEEDBACK,
        isAudioUnavailable: false,
        settledAsPlayed: false,
        shouldRefetch: reason === 'settle_timeout',
      });
    }, delayMs);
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
    const existing = this.pendingByUpdateId.get(updateId);
    if (existing) {
      this.attributedCaptionsByAttemptId.delete(existing.attemptId);
      this.bufferedEarlyRefusalsByAttemptId.delete(existing.attemptId);
      this.bufferedEarlyPlaybackStartedByAttemptId.delete(existing.attemptId);
      this.bufferedEarlyDeliveriesByAttemptId.delete(existing.attemptId);
    }
    return this.pendingByUpdateId.delete(updateId);
  }

  private findPendingByAttemptId(attemptId: string): PendingManualPlay | null {
    for (const pending of this.pendingByUpdateId.values()) {
      if (pending.attemptId === attemptId) return pending;
    }
    return null;
  }

  private recordUnresolvedTimedOut(pending: PendingManualPlay, nowMs: number): void {
    this.unresolvedTimedOutByAttemptId.set(pending.attemptId, {
      attemptId: pending.attemptId,
      updateId: pending.updateId,
      expectedRevision: pending.expectedRevision,
      installationId: pending.installationId,
      deviceId: pending.deviceId,
      sessionId: pending.sessionId,
      sessionEpoch: pending.sessionEpoch,
      leaseGeneration: pending.leaseGeneration,
      timedOutAtMs: nowMs,
    });
    this.enforceMapBound(this.unresolvedTimedOutByAttemptId);
  }

  private hasUnresolvedTimedOutMatch(
    updateId: string,
    expectedRevision: number,
    binding: DedupeBindingTuple
  ): boolean {
    for (const entry of this.unresolvedTimedOutByAttemptId.values()) {
      if (
        entry.updateId === updateId &&
        entry.expectedRevision === expectedRevision &&
        entry.installationId === binding.installationId &&
        entry.deviceId === binding.deviceId &&
        entry.sessionId === binding.sessionId &&
        entry.sessionEpoch === binding.sessionEpoch &&
        entry.leaseGeneration === binding.leaseGeneration
      ) {
        return true;
      }
    }
    return false;
  }

  private recordAttributedCaption(pending: PendingManualPlay, nowMs: number): void {
    this.attributedCaptionsByAttemptId.set(pending.attemptId, {
      attemptId: pending.attemptId,
      installationId: pending.installationId,
      deviceId: pending.deviceId,
      sessionId: pending.sessionId,
      sessionEpoch: pending.sessionEpoch,
      leaseGeneration: pending.leaseGeneration,
      recordedAtMs: nowMs,
    });
    this.enforceMapBound(this.attributedCaptionsByAttemptId);
  }

  private recordRecentRefusal(entry: RecentRefusalDedupeEntry): void {
    this.recentRefusalsByAttemptId.set(entry.attemptId, entry);
    this.enforceMapBound(this.recentRefusalsByAttemptId);
  }

  private pruneDedupeState(nowMs: number): void {
    for (const [key, entry] of [...this.attributedCaptionsByAttemptId.entries()]) {
      if (nowMs - entry.recordedAtMs > this.dedupeTtlMs) {
        this.attributedCaptionsByAttemptId.delete(key);
      }
    }
    for (const [key, entry] of [...this.recentRefusalsByAttemptId.entries()]) {
      if (nowMs - entry.recordedAtMs > this.dedupeTtlMs) {
        this.recentRefusalsByAttemptId.delete(key);
      }
    }
  }

  private enforceMapBound<V>(map: Map<string, V>): void {
    while (map.size > MAX_AUDIO_UNAVAILABLE_DEDUPE_ENTRIES) {
      const next = map.keys().next();
      if (next.done) break;
      map.delete(next.value);
    }
  }
}

function matchesBindingTuple(entry: DedupeBindingTuple, binding: VoiceManualPlayBinding): boolean {
  return (
    binding.connected === true &&
    binding.playbackOwner === true &&
    entry.installationId === binding.installationId &&
    entry.deviceId === binding.deviceId &&
    entry.sessionId === binding.sessionId &&
    entry.sessionEpoch === binding.sessionEpoch &&
    entry.leaseGeneration === binding.leaseGeneration
  );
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
    return { reason: 'session_reconnected', feedback: SESSION_CHANGED_FEEDBACK };
  }
  if (
    !nextBinding.playbackOwner ||
    nextBinding.installationId !== pending.installationId ||
    nextBinding.deviceId !== pending.deviceId
  ) {
    return { reason: 'lease_lost', feedback: LEASE_CHANGED_FEEDBACK };
  }
  if (nextBinding.leaseGeneration !== pending.leaseGeneration) {
    return { reason: 'lease_changed', feedback: LEASE_CHANGED_FEEDBACK };
  }
  return null;
}
