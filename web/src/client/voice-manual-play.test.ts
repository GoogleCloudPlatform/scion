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

import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  AUDIO_UNAVAILABLE_COPY,
  AUDIO_UNAVAILABLE_DEDUPE_TTL_MS,
  BUSY_ACTIVE_DRAFT_FEEDBACK,
  BUSY_LOCAL_PLAYBACK_FEEDBACK,
  BUSY_NEUTRAL_FEEDBACK,
  buildManualPlayRequest,
  hasValidManualPlayBinding,
  isBusyRefusalReason,
  isManualPlayPlayedStatus,
  isPositiveSafeInteger,
  isValidManualPlayBindingId,
  MANUAL_PLAY_SETTLE_TIMEOUT_MS,
  MANUAL_PLAY_TIMEOUT_MS,
  mapPlayRefusedReason,
  matchesPlayRefusedWake,
  preflightManualPlay,
  resolveConfirmedActiveDraft,
  resolveManualPlayBusyRecovery,
  VoiceManualPlayTracker,
  type ManualPlayCancelledEvent,
  type VoiceManualPlayBinding,
  type VoiceManualPlayWakeDetail,
} from './voice-manual-play.js';

function makeBinding(over: Partial<VoiceManualPlayBinding> = {}): VoiceManualPlayBinding {
  return {
    connected: true,
    playbackOwner: true,
    installationId: 'vi_install_tab_shared_001',
    deviceId: 'vd_tab_owner_A',
    sessionId: 'vs_session_101',
    sessionEpoch: 2,
    leaseGeneration: 7,
    ...over,
  };
}

function makeRefusedWake(over: Partial<VoiceManualPlayWakeDetail> = {}): VoiceManualPlayWakeDetail {
  return {
    kind: 'update_changed',
    action: 'play_refused',
    update_id: 'upd-1',
    revision: 4,
    reason: 'lease_not_owner',
    installation_id: 'vi_install_tab_shared_001',
    device_id: 'vd_tab_owner_A',
    session_id: 'vs_session_101',
    session_epoch: 2,
    lease_generation: 7,
    ...over,
  };
}

describe('voice-manual-play binding & request builder', () => {
  it('builds the exact 7-field manual Play request matching Hub contract', () => {
    const req = buildManualPlayRequest(3, makeBinding());
    expect(req).toEqual({
      action: 'play',
      expected_revision: 3,
      installation_id: 'vi_install_tab_shared_001',
      device_id: 'vd_tab_owner_A',
      session_id: 'vs_session_101',
      session_epoch: 2,
      lease_generation: 7,
    });
  });

  it('rejects missing, empty, malformed, non-positive, disconnected, or non-owner bindings fail-closed', () => {
    expect(buildManualPlayRequest(0, makeBinding())).toBeNull();
    expect(buildManualPlayRequest(-1, makeBinding())).toBeNull();
    expect(buildManualPlayRequest(1.5, makeBinding())).toBeNull();
    expect(buildManualPlayRequest(Number.NaN, makeBinding())).toBeNull();
    expect(buildManualPlayRequest(1, null)).toBeNull();
    expect(buildManualPlayRequest(1, undefined)).toBeNull();

    expect(buildManualPlayRequest(1, makeBinding({ connected: false }))).toBeNull();
    expect(buildManualPlayRequest(1, makeBinding({ playbackOwner: false }))).toBeNull();
    expect(buildManualPlayRequest(1, makeBinding({ installationId: '' }))).toBeNull();
    expect(buildManualPlayRequest(1, makeBinding({ installationId: 'vi has space' }))).toBeNull();
    expect(buildManualPlayRequest(1, makeBinding({ installationId: 'a'.repeat(129) }))).toBeNull();
    expect(buildManualPlayRequest(1, makeBinding({ deviceId: '' }))).toBeNull();
    expect(buildManualPlayRequest(1, makeBinding({ deviceId: 'vd\ntab' }))).toBeNull();
    expect(buildManualPlayRequest(1, makeBinding({ sessionId: null }))).toBeNull();
    expect(buildManualPlayRequest(1, makeBinding({ sessionId: '' }))).toBeNull();
    expect(buildManualPlayRequest(1, makeBinding({ sessionEpoch: 0 }))).toBeNull();
    expect(buildManualPlayRequest(1, makeBinding({ sessionEpoch: -2 }))).toBeNull();
    expect(buildManualPlayRequest(1, makeBinding({ sessionEpoch: 1.2 }))).toBeNull();
    expect(buildManualPlayRequest(1, makeBinding({ leaseGeneration: 0 }))).toBeNull();
    expect(buildManualPlayRequest(1, makeBinding({ leaseGeneration: -5 }))).toBeNull();

    expect(hasValidManualPlayBinding(makeBinding())).toBe(true);
    expect(hasValidManualPlayBinding(makeBinding({ playbackOwner: false }))).toBe(false);
    expect(isValidManualPlayBindingId('vi_ok-123.456')).toBe(true);
    expect(isValidManualPlayBindingId('vi_non_ascii_\u00e9')).toBe(false);
    expect(isPositiveSafeInteger(1)).toBe(true);
    expect(isPositiveSafeInteger(0)).toBe(false);
  });

  it('preflight rejects device.muted, disconnected, !playbackOwner, and invalid binding with neutral wording and without Audio unavailable', () => {
    const muted = preflightManualPlay({
      updateId: 'upd-1',
      expectedRevision: 3,
      deviceMuted: true,
      binding: makeBinding(),
    });
    expect(muted.ok).toBe(false);
    if (!muted.ok) {
      expect(muted.reason).toBe('device_muted');
      expect(muted.isAudioUnavailable).toBe(false);
      expect(muted.feedback).not.toContain(AUDIO_UNAVAILABLE_COPY);
      expect(muted.feedback).toContain('Muted on this device');
    }

    const disconnected = preflightManualPlay({
      updateId: 'upd-1',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding({ connected: false }),
    });
    expect(disconnected.ok).toBe(false);
    if (!disconnected.ok) {
      expect(disconnected.reason).toBe('disconnected');
      expect(disconnected.isAudioUnavailable).toBe(false);
      expect(disconnected.feedback).not.toContain(AUDIO_UNAVAILABLE_COPY);
    }

    const nonOwner = preflightManualPlay({
      updateId: 'upd-1',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding({ playbackOwner: false }),
    });
    expect(nonOwner.ok).toBe(false);
    if (!nonOwner.ok) {
      expect(nonOwner.reason).toBe('not_playback_owner');
      expect(nonOwner.isAudioUnavailable).toBe(false);
      expect(nonOwner.feedback).not.toContain(AUDIO_UNAVAILABLE_COPY);
      expect(nonOwner.feedback).not.toContain('another tab');
    }

    const missingSession = preflightManualPlay({
      updateId: 'upd-1',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding({ sessionId: null }),
    });
    expect(missingSession.ok).toBe(false);
    if (!missingSession.ok) {
      expect(missingSession.reason).toBe('invalid_binding');
      expect(missingSession.isAudioUnavailable).toBe(false);
      expect(missingSession.feedback).not.toContain(AUDIO_UNAVAILABLE_COPY);
    }

    const badUpdateId = preflightManualPlay({
      updateId: '',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(badUpdateId.ok).toBe(false);
    if (!badUpdateId.ok) {
      expect(badUpdateId.reason).toBe('invalid_binding');
    }
  });
});

describe('voice-manual-play refusal reason mapping & neutral lease truth', () => {
  it('emits Audio unavailable exclusively for synth_failed and verify_rejected, uses neutral lease wording, and normalizes unknown reasons', () => {
    for (const eligible of ['synth_failed', 'verify_rejected']) {
      const mapped = mapPlayRefusedReason(eligible);
      expect(mapped.reason).toBe(eligible);
      expect(mapped.isAudioUnavailable).toBe(true);
      expect(mapped.feedback).toBe(AUDIO_UNAVAILABLE_COPY);
      expect(mapped.shouldRefetch).toBe(false);
    }

    const knownNonAudioReasons = [
      'lease_not_owner',
      'lease_verify_failed',
      'lease_degraded',
      'lease_lost',
      'account_disabled',
      'device_muted',
      'not_claimable',
      'not_connected',
      'device_unknown',
      'foreground_busy',
      'skipped_busy',
      'away',
      'not_visible',
      'not_audio_ready',
      'readiness_stale',
      'source_access_denied',
      'source_access_error',
      'experiment_off',
      'proactive_not_granted',
      'interrupted_before_claim',
      'claim_error',
      'preferences_unavailable',
      'device_permission_unavailable',
    ] as const;

    for (const reason of knownNonAudioReasons) {
      const mapped = mapPlayRefusedReason(reason);
      expect(mapped.reason).toBe(reason);
      expect(mapped.isAudioUnavailable).toBe(false);
      expect(mapped.feedback).not.toBe(AUDIO_UNAVAILABLE_COPY);
      expect(mapped.feedback).not.toContain('another tab');
      expect(mapped.feedback.length).toBeGreaterThan(0);
    }

    // Neutral truthfulness checks on specific reasons:
    expect(mapPlayRefusedReason('lease_degraded').feedback).not.toContain('another tab');
    expect(mapPlayRefusedReason('lease_verify_failed').feedback).not.toContain('another tab');
    expect(mapPlayRefusedReason('not_claimable').feedback).not.toContain('was refreshed');
    expect(mapPlayRefusedReason('not_claimable').shouldRefetch).toBe(true);
    expect(mapPlayRefusedReason('device_unknown').feedback).not.toContain('Voice reconnected');
    expect(mapPlayRefusedReason('source_access_error').feedback).not.toContain(
      'no longer available'
    );
    expect(mapPlayRefusedReason('source_access_error').shouldRefetch).toBe(false);
    expect(mapPlayRefusedReason('source_access_denied').shouldRefetch).toBe(true);

    // Busy reasons never claim an active voice turn when alone.
    for (const busyReason of ['foreground_busy', 'skipped_busy'] as const) {
      const mapped = mapPlayRefusedReason(busyReason);
      expect(mapped.feedback).toBe(BUSY_NEUTRAL_FEEDBACK);
      expect(mapped.feedback).not.toContain('Finish the active voice turn');
      expect(isBusyRefusalReason(busyReason)).toBe(true);
    }
    expect(isBusyRefusalReason('away')).toBe(false);
    expect(isBusyRefusalReason('unknown')).toBe(false);

    // Arbitrary unrecognized reasons always normalize to 'unknown' (never raw content).
    for (const raw of ['synthetic-unrecognized', 'unexpected_future_code', '', '   ', undefined]) {
      const mapped = mapPlayRefusedReason(raw);
      expect(mapped.reason).toBe('unknown');
      expect(mapped.isAudioUnavailable).toBe(false);
      expect(mapped.feedback).not.toBe(AUDIO_UNAVAILABLE_COPY);
    }
  });
});

describe('VoiceManualPlayTracker', () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  it('strictly filters play_refused wakes across kind, action, all binding tuple fields, and revision', () => {
    const tracker = new VoiceManualPlayTracker({ scheduleTimers: false });
    const started = tracker.beginPlay({
      updateId: 'upd-1',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(started.ok).toBe(true);
    if (!started.ok) return;

    const accepted = tracker.recordHttpAccepted('upd-1', started.attemptId, 4, 'card_only');
    expect(accepted.accepted).toBe(true);
    const pending = tracker.getPending('upd-1');
    expect(pending).not.toBeNull();
    if (!pending) return;

    // Non-play_refused actions and non-update_changed wake kinds are ignored.
    expect(matchesPlayRefusedWake(pending, makeRefusedWake({ action: 'play' }))).toBe(false);
    expect(tracker.handleWake(makeRefusedWake({ action: 'play' }))).toEqual({ matched: false });
    expect(tracker.handleWake(makeRefusedWake({ kind: 'prefs_changed' }))).toEqual({
      matched: false,
    });
    expect(tracker.handleWake(makeRefusedWake({ kind: 'device_changed' }))).toEqual({
      matched: false,
    });
    const { kind: _omittedKind, ...wakeWithoutKind } = makeRefusedWake();
    void _omittedKind;
    expect(tracker.handleWake(wakeWithoutKind)).toEqual({ matched: false });

    // Every single binding field mismatch must be ignored without clearing pending.
    const mismatches: Partial<VoiceManualPlayWakeDetail>[] = [
      { update_id: 'upd-other' },
      { installation_id: 'vi_other_profile' },
      { device_id: 'vd_tab_sibling_B' },
      { session_id: 'vs_other_session' },
      { session_epoch: 1 },
      { session_epoch: 3 },
      { lease_generation: 6 },
      { lease_generation: 8 },
      { revision: 3 },
      { revision: 5 },
    ];
    for (const patch of mismatches) {
      const res = tracker.handleWake(makeRefusedWake(patch));
      expect(res.matched).toBe(false);
      expect(tracker.isInFlight('upd-1')).toBe(true);
    }

    // Missing revision field must also fail closed without clearing pending.
    const { revision: _omittedRevision, ...wakeWithoutRevision } = makeRefusedWake();
    void _omittedRevision;
    expect(tracker.handleWake(wakeWithoutRevision).matched).toBe(false);
    expect(tracker.isInFlight('upd-1')).toBe(true);

    // Exact match clears pending and returns mapped refusal feedback.
    const matched = tracker.handleWake(makeRefusedWake({ reason: 'account_disabled' }));
    expect(matched).toEqual({
      matched: true,
      attemptId: started.attemptId,
      updateId: 'upd-1',
      reason: 'account_disabled',
      feedback: 'Proactive updates are turned off for your account.',
      isAudioUnavailable: false,
      suppressAnnouncement: false,
      shouldRefetch: false,
      settledAsPlayed: false,
    });
    expect(tracker.isInFlight('upd-1')).toBe(false);
  });

  it('isolates late HTTP failure and late HTTP acceptance across timeout A -> retry B (including same-revision retry)', () => {
    let clock = 0;
    const tracker = new VoiceManualPlayTracker({ scheduleTimers: false, now: () => clock });

    // Case 1: Timeout A (rev 3) -> retry B (rev 4), late A failure and late A acceptance cannot affect B.
    const attemptA = tracker.beginPlay({
      updateId: 'upd-1',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(attemptA.ok).toBe(true);
    if (!attemptA.ok) return;

    clock = MANUAL_PLAY_TIMEOUT_MS + 1;
    expect(tracker.expireTimedOut(clock)).toHaveLength(1);
    expect(tracker.isInFlight('upd-1')).toBe(false);

    const attemptB = tracker.beginPlay({
      updateId: 'upd-1',
      expectedRevision: 4,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(attemptB.ok).toBe(true);
    if (!attemptB.ok) return;
    expect(attemptB.attemptId).not.toBe(attemptA.attemptId);

    // Late A failure cannot clear B.
    expect(tracker.recordHttpFailed('upd-1', attemptA.attemptId)).toBe(false);
    expect(tracker.isInFlight('upd-1')).toBe(true);

    // Late A acceptance (rev 4) cannot rewrite B's revision or authorize A's refusal against B.
    const lateAcceptA = tracker.recordHttpAccepted('upd-1', attemptA.attemptId, 4, 'card_only');
    expect(lateAcceptA.accepted).toBe(false);
    expect(tracker.handleWake(makeRefusedWake({ revision: 4 })).matched).toBe(false);
    expect(tracker.isInFlight('upd-1')).toBe(true);

    // Invalid or unexpected committed revision on B is rejected.
    expect(tracker.recordHttpAccepted('upd-1', attemptB.attemptId, 4).accepted).toBe(false);
    expect(tracker.recordHttpAccepted('upd-1', attemptB.attemptId, 0).accepted).toBe(false);
    expect(tracker.recordHttpAccepted('upd-1', attemptB.attemptId, 6).accepted).toBe(false);
    expect(tracker.getPending('upd-1')?.committedRevision).toBeNull();

    // Valid B acceptance (rev 5) succeeds.
    expect(tracker.recordHttpAccepted('upd-1', attemptB.attemptId, 5).accepted).toBe(true);
    expect(tracker.getPending('upd-1')?.committedRevision).toBe(5);

    // Clear B via B failure.
    expect(tracker.recordHttpFailed('upd-1', attemptB.attemptId)).toBe(true);
    expect(tracker.isInFlight('upd-1')).toBe(false);

    // Case 2: Same-revision retry after timeout (A at rev 3 times out -> B retries at rev 3).
    const sameRevA = tracker.beginPlay({
      updateId: 'upd-1',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(sameRevA.ok).toBe(true);
    if (!sameRevA.ok) return;

    clock += MANUAL_PLAY_TIMEOUT_MS + 1;
    expect(tracker.expireTimedOut(clock)).toHaveLength(1);

    const sameRevB = tracker.beginPlay({
      updateId: 'upd-1',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(sameRevB.ok).toBe(true);
    if (!sameRevB.ok) return;

    // Late A acceptance & failure at same revision are still rejected because attemptId differs.
    expect(tracker.recordHttpAccepted('upd-1', sameRevA.attemptId, 4).accepted).toBe(false);
    expect(tracker.recordHttpFailed('upd-1', sameRevA.attemptId)).toBe(false);
    expect(tracker.getPending('upd-1')?.attemptId).toBe(sameRevB.attemptId);
    expect(tracker.getPending('upd-1')?.committedRevision).toBeNull();
    expect(tracker.recordHttpFailed('upd-1', sameRevB.attemptId)).toBe(true);

    // Case 3: Ambiguous early refusal on same-revision retry B after A timed out is buffered
    // until B's HTTP outcome confirms ownership of rev 4 (discarded on 409/failure, flushed once on 200).
    const ambigA = tracker.beginPlay({
      updateId: 'upd-ambig',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(ambigA.ok).toBe(true);
    if (!ambigA.ok) return;
    clock += MANUAL_PLAY_TIMEOUT_MS + 1;
    expect(tracker.expireTimedOut(clock)).toHaveLength(1);

    const ambigB = tracker.beginPlay({
      updateId: 'upd-ambig',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(ambigB.ok).toBe(true);
    if (!ambigB.ok) return;

    // Delayed refusal for rev 4 before B's HTTP settles must NOT prematurely clear B.
    const bufferedRes = tracker.handleWake(
      makeRefusedWake({ update_id: 'upd-ambig', revision: 4, reason: 'device_muted' })
    );
    expect(bufferedRes).toEqual({ matched: false, buffered: true });
    expect(tracker.isInFlight('upd-ambig')).toBe(true);

    // If B's HTTP 200 confirms B owns rev 4, the genuine early refusal flushes exactly once.
    const bAccepted = tracker.recordHttpAccepted('upd-ambig', ambigB.attemptId, 4, 'card_only');
    expect(bAccepted.accepted).toBe(true);
    expect(bAccepted.settledAsPlayed).toBe(false);
    expect(bAccepted.earlyRefusal).toMatchObject({
      matched: true,
      attemptId: ambigB.attemptId,
      updateId: 'upd-ambig',
      reason: 'device_muted',
      settledAsPlayed: false,
    });
    expect(tracker.isInFlight('upd-ambig')).toBe(false);

    // If instead B's HTTP fails (e.g. 409 conflict because A won rev 4), buffered refusal is discarded.
    const ambigC = tracker.beginPlay({
      updateId: 'upd-ambig',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(ambigC.ok).toBe(true);
    if (!ambigC.ok) return;
    expect(
      tracker.handleWake(
        makeRefusedWake({ update_id: 'upd-ambig', revision: 4, reason: 'account_disabled' })
      )
    ).toEqual({ matched: false, buffered: true });
    expect(tracker.recordHttpFailed('upd-ambig', ambigC.attemptId)).toBe(true);
    expect(tracker.isInFlight('upd-ambig')).toBe(false);

    // Case 4: Ambiguous same-revision retry B must not credit A's claiming/spoken or local playback
    // before B's HTTP outcome confirms ownership (discarded on 409; flushed if B legitimately wins).
    const raceA = tracker.beginPlay({
      updateId: 'upd-race-claim',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(raceA.ok).toBe(true);
    clock += MANUAL_PLAY_TIMEOUT_MS + 1;
    expect(tracker.expireTimedOut(clock)).toHaveLength(1);

    // 4a: A wins rev 4 -> claiming rev 5 -> spoken rev 6 while B's POST is still in flight; B gets 409.
    const raceB = tracker.beginPlay({
      updateId: 'upd-race-claim',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(raceB.ok).toBe(true);
    if (!raceB.ok) return;
    expect(tracker.reconcileDeliveryStatus('upd-race-claim', 'claiming', 5)).toEqual({
      outcome: 'pending',
      settledAsPlayed: false,
      clearedPending: false,
    });
    expect(tracker.reconcileDeliveryStatus('upd-race-claim', 'spoken', 6)).toEqual({
      outcome: 'pending',
      settledAsPlayed: false,
      clearedPending: false,
    });
    expect(tracker.isInFlight('upd-race-claim')).toBe(true);
    expect(tracker.recordHttpFailed('upd-race-claim', raceB.attemptId)).toBe(true);
    expect(tracker.isInFlight('upd-race-claim')).toBe(false);

    // 4b: B legitimately wins rev 4 on claim path (SSE beat HTTP 200) -> replays cleanly on HTTP 200.
    const raceBWin = tracker.beginPlay({
      updateId: 'upd-race-claim',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(raceBWin.ok).toBe(true);
    if (!raceBWin.ok) return;
    expect(tracker.reconcileDeliveryStatus('upd-race-claim', 'claiming', 5).outcome).toBe(
      'pending'
    );
    expect(tracker.reconcileDeliveryStatus('upd-race-claim', 'spoken', 6).settledAsPlayed).toBe(
      false
    );
    const bWinAcc = tracker.recordHttpAccepted(
      'upd-race-claim',
      raceBWin.attemptId,
      4,
      'card_only'
    );
    expect(bWinAcc.accepted).toBe(true);
    expect(bWinAcc.earlySettlement).toEqual({
      outcome: 'played',
      settledAsPlayed: true,
      clearedPending: true,
    });
    expect(tracker.isInFlight('upd-race-claim')).toBe(false);

    // 4c: Coalesced local-start path: A's local playback + spoken cannot settle B before 409,
    // and B legitimately winning rev 4 flushes buffered local playback + spoken on HTTP 200.
    const coalA = tracker.beginPlay({
      updateId: 'upd-race-coal',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(coalA.ok).toBe(true);
    clock += MANUAL_PLAY_TIMEOUT_MS + 1;
    expect(tracker.expireTimedOut(clock)).toHaveLength(1);

    const coalB409 = tracker.beginPlay({
      updateId: 'upd-race-coal',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(coalB409.ok).toBe(true);
    if (!coalB409.ok) return;
    expect(tracker.recordLocalPlaybackStarted('upd-race-coal', makeBinding())).toBe(false);
    expect(tracker.reconcileDeliveryStatus('upd-race-coal', 'spoken', 6).settledAsPlayed).toBe(
      false
    );
    expect(tracker.isInFlight('upd-race-coal')).toBe(true);
    expect(tracker.recordHttpFailed('upd-race-coal', coalB409.attemptId)).toBe(true);

    const coalBWin = tracker.beginPlay({
      updateId: 'upd-race-coal',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(coalBWin.ok).toBe(true);
    if (!coalBWin.ok) return;
    expect(tracker.recordLocalPlaybackStarted('upd-race-coal', makeBinding())).toBe(false);
    expect(tracker.reconcileDeliveryStatus('upd-race-coal', 'spoken', 6).settledAsPlayed).toBe(
      false
    );
    const coalWinAcc = tracker.recordHttpAccepted(
      'upd-race-coal',
      coalBWin.attemptId,
      4,
      'card_only'
    );
    expect(coalWinAcc.accepted).toBe(true);
    expect(coalWinAcc.earlySettlement).toEqual({
      outcome: 'played',
      settledAsPlayed: true,
      clearedPending: true,
    });
    expect(tracker.isInFlight('upd-race-coal')).toBe(false);
  });

  it('prevents replay false success on historically spoken/interrupted cards and requires fresh post-claim revision evidence', () => {
    expect(isManualPlayPlayedStatus('spoken')).toBe(true);
    for (const nonPlayed of [
      'pending',
      'claiming',
      'interrupted',
      'catch_up',
      'card_only',
      'snoozed',
      'dismissed',
      'resolved',
      'superseded',
      'expired',
      '',
      null,
      undefined,
    ] as const) {
      expect(isManualPlayPlayedStatus(nonPlayed)).toBe(false);
    }

    const tracker = new VoiceManualPlayTracker({ scheduleTimers: false });

    // Replaying an already-spoken card (click rev 3 -> HTTP 200 rev 4 with unchanged 'spoken').
    const replay = tracker.beginPlay({
      updateId: 'upd-1',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(replay.ok).toBe(true);
    if (!replay.ok) return;

    // Double-click while in flight is blocked.
    const dup = tracker.beginPlay({
      updateId: 'upd-1',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(dup.ok).toBe(false);
    if (!dup.ok) {
      expect(dup.reason).toBe('already_in_flight');
    }

    const accepted = tracker.recordHttpAccepted('upd-1', replay.attemptId, 4, 'spoken');
    expect(accepted.accepted).toBe(true);
    expect(accepted.settledAsPlayed).toBe(false);

    // Historical 'spoken', 'interrupted', or stale 'claiming' at rev <= 4 cannot settle this replay!
    expect(tracker.reconcileDeliveryStatus('upd-1', 'spoken', 3)).toEqual({
      outcome: 'stale_ignored',
      settledAsPlayed: false,
      clearedPending: false,
    });
    expect(tracker.reconcileDeliveryStatus('upd-1', 'spoken', 4)).toEqual({
      outcome: 'stale_ignored',
      settledAsPlayed: false,
      clearedPending: false,
    });
    expect(tracker.reconcileDeliveryStatus('upd-1', 'interrupted', 4)).toEqual({
      outcome: 'stale_ignored',
      settledAsPlayed: false,
      clearedPending: false,
    });
    expect(tracker.reconcileDeliveryStatus('upd-1', 'claiming', 4)).toEqual({
      outcome: 'stale_ignored',
      settledAsPlayed: false,
      clearedPending: false,
    });
    expect(tracker.isInFlight('upd-1')).toBe(true);

    // Fresh claim at rev 5 advances to claiming (still not Played).
    expect(tracker.reconcileDeliveryStatus('upd-1', 'claiming', 5)).toEqual({
      outcome: 'claiming',
      settledAsPlayed: false,
      clearedPending: false,
    });
    // Even at rev 5 (the claim rev itself), 'spoken' is not beyond claim.
    expect(tracker.reconcileDeliveryStatus('upd-1', 'spoken', 5)).toEqual({
      outcome: 'stale_ignored',
      settledAsPlayed: false,
      clearedPending: false,
    });
    expect(tracker.isInFlight('upd-1')).toBe(true);

    // Fresh post-claim settlement at rev 6 establishes Played and releases lock.
    expect(tracker.reconcileDeliveryStatus('upd-1', 'spoken', 6)).toEqual({
      outcome: 'played',
      settledAsPlayed: true,
      clearedPending: true,
    });
    expect(tracker.isInFlight('upd-1')).toBe(false);

    // Two metadata writes (e.g. mark_seen + mute_source) bumping rev 4 -> 5 -> 6 while
    // retaining historical 'spoken' MUST NOT prove replay without claim or local playback!
    const replay2 = tracker.beginPlay({
      updateId: 'upd-1',
      expectedRevision: 6,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(replay2.ok).toBe(true);
    if (!replay2.ok) return;
    tracker.recordHttpAccepted('upd-1', replay2.attemptId, 7, 'spoken');
    expect(tracker.reconcileDeliveryStatus('upd-1', 'spoken', 8)).toEqual({
      outcome: 'stale_ignored',
      settledAsPlayed: false,
      clearedPending: false,
    });
    expect(tracker.reconcileDeliveryStatus('upd-1', 'spoken', 9)).toEqual({
      outcome: 'stale_ignored',
      settledAsPlayed: false,
      clearedPending: false,
    });
    expect(tracker.isInFlight('upd-1')).toBe(true);

    // Wrong-binding local playback start is ignored.
    expect(
      tracker.recordLocalPlaybackStarted('upd-1', makeBinding({ sessionId: 'vs_other' }))
    ).toBe(false);
    expect(tracker.reconcileDeliveryStatus('upd-1', 'spoken', 9).settledAsPlayed).toBe(false);

    // Matching local playback start (coalesced claiming refresh) + post-commit spoken settles cleanly.
    expect(tracker.recordLocalPlaybackStarted('upd-1', makeBinding())).toBe(true);
    expect(tracker.reconcileDeliveryStatus('upd-1', 'spoken', 7).settledAsPlayed).toBe(false);
    expect(tracker.reconcileDeliveryStatus('upd-1', 'spoken', 9)).toEqual({
      outcome: 'played',
      settledAsPlayed: true,
      clearedPending: true,
    });
    expect(tracker.isInFlight('upd-1')).toBe(false);
  });

  it('never infers Played on startup timeout or post-claim settle timeout, and never strands a claiming lock forever', () => {
    vi.useFakeTimers();
    const timeouts: ManualPlayCancelledEvent[] = [];
    const tracker = new VoiceManualPlayTracker({
      onTimeout: (ev) => timeouts.push(ev),
    });

    // Startup timeout (no claim within MANUAL_PLAY_TIMEOUT_MS).
    const start1 = tracker.beginPlay({
      updateId: 'upd-timeout',
      expectedRevision: 2,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(start1.ok).toBe(true);
    if (!start1.ok) return;
    tracker.recordHttpAccepted('upd-timeout', start1.attemptId, 3, 'catch_up');

    vi.advanceTimersByTime(MANUAL_PLAY_TIMEOUT_MS - 1);
    expect(timeouts).toHaveLength(0);
    expect(tracker.isInFlight('upd-timeout')).toBe(true);

    vi.advanceTimersByTime(1);
    expect(timeouts).toHaveLength(1);
    expect(timeouts[0]).toEqual({
      attemptId: start1.attemptId,
      updateId: 'upd-timeout',
      reason: 'timeout',
      feedback: 'Could not start audio in this tab. Try again.',
      isAudioUnavailable: false,
      settledAsPlayed: false,
      shouldRefetch: false,
    });
    expect(tracker.isInFlight('upd-timeout')).toBe(false);

    // Missed terminal refresh after claiming: bounded settle timeout releases lock without inferring Played.
    const start2 = tracker.beginPlay({
      updateId: 'upd-timeout',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(start2.ok).toBe(true);
    if (!start2.ok) return;
    tracker.recordHttpAccepted('upd-timeout', start2.attemptId, 4, 'catch_up');
    expect(tracker.reconcileDeliveryStatus('upd-timeout', 'claiming', 5).outcome).toBe('claiming');

    // Startup timeout passes without cancelling active claiming attempt.
    vi.advanceTimersByTime(MANUAL_PLAY_TIMEOUT_MS);
    expect(timeouts).toHaveLength(1);
    expect(tracker.isInFlight('upd-timeout')).toBe(true);

    // Advancing to MANUAL_PLAY_SETTLE_TIMEOUT_MS releases the lock cleanly with shouldRefetch: true.
    vi.advanceTimersByTime(MANUAL_PLAY_SETTLE_TIMEOUT_MS - MANUAL_PLAY_TIMEOUT_MS);
    expect(timeouts).toHaveLength(2);
    expect(timeouts[1]).toEqual({
      attemptId: start2.attemptId,
      updateId: 'upd-timeout',
      reason: 'settle_timeout',
      feedback: 'Could not confirm audio playback in this tab. Try again.',
      isAudioUnavailable: false,
      settledAsPlayed: false,
      shouldRefetch: true,
    });
    expect(tracker.isInFlight('upd-timeout')).toBe(false);
    tracker.dispose();
  });

  it('cancels pending tracker cleanly on disconnect, session/epoch reconnect, owner loss, or lease drift with neutral copy', () => {
    const tracker = new VoiceManualPlayTracker({ scheduleTimers: false });

    const cases: Array<{
      label: string;
      nextBinding: VoiceManualPlayBinding | null;
      expectedReason: ManualPlayCancelledEvent['reason'];
    }> = [
      {
        label: 'disconnect',
        nextBinding: makeBinding({ connected: false }),
        expectedReason: 'disconnected',
      },
      {
        label: 'null binding',
        nextBinding: null,
        expectedReason: 'disconnected',
      },
      {
        label: 'session id change',
        nextBinding: makeBinding({ sessionId: 'vs_session_202' }),
        expectedReason: 'session_reconnected',
      },
      {
        label: 'epoch advance',
        nextBinding: makeBinding({ sessionEpoch: 3 }),
        expectedReason: 'session_reconnected',
      },
      {
        label: 'playback owner lost',
        nextBinding: makeBinding({ playbackOwner: false }),
        expectedReason: 'lease_lost',
      },
      {
        label: 'device id drift',
        nextBinding: makeBinding({ deviceId: 'vd_tab_other' }),
        expectedReason: 'lease_lost',
      },
      {
        label: 'lease generation drift',
        nextBinding: makeBinding({ leaseGeneration: 8 }),
        expectedReason: 'lease_changed',
      },
    ];

    for (const tc of cases) {
      const start = tracker.beginPlay({
        updateId: 'upd-drift',
        expectedRevision: 1,
        deviceMuted: false,
        binding: makeBinding(),
      });
      expect(start.ok, tc.label).toBe(true);

      // Identical binding does not cancel.
      expect(tracker.handleBindingChange(makeBinding()), tc.label).toEqual([]);
      expect(tracker.isInFlight('upd-drift'), tc.label).toBe(true);

      const cancelled = tracker.handleBindingChange(tc.nextBinding);
      expect(cancelled, tc.label).toHaveLength(1);
      expect(cancelled[0].reason, tc.label).toBe(tc.expectedReason);
      expect(cancelled[0].settledAsPlayed, tc.label).toBe(false);
      expect(cancelled[0].isAudioUnavailable, tc.label).toBe(false);
      expect(cancelled[0].feedback, tc.label).not.toContain('another tab');
      expect(tracker.isInFlight('upd-drift'), tc.label).toBe(false);
    }
  });

  it('scopes Audio unavailable dedupe to attributable attempts and never silences future failures from unrelated earlier captions', () => {
    let clock = 1000;
    const tracker = new VoiceManualPlayTracker({ scheduleTimers: false, now: () => clock });

    // Unrelated earlier caption when zero manual-Play attempts are pending must NOT silence a future failure.
    const unrelatedCap = tracker.handleAudioUnavailableCaption(2);
    expect(unrelatedCap).toEqual({
      feedback: AUDIO_UNAVAILABLE_COPY,
      suppressAnnouncement: false,
      attributedAttemptId: null,
    });

    const a1 = tracker.beginPlay({
      updateId: 'upd-1',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding({ sessionEpoch: 2 }),
    });
    expect(a1.ok).toBe(true);
    if (!a1.ok) return;

    const r1 = tracker.handleWake(makeRefusedWake({ reason: 'synth_failed' }));
    expect(r1).toMatchObject({
      matched: true,
      attemptId: a1.attemptId,
      isAudioUnavailable: true,
      feedback: AUDIO_UNAVAILABLE_COPY,
      suppressAnnouncement: false,
    });

    // Subsequent WS caption for r1 IS suppressed (SSE-first -> WS-second).
    const capAfterR1 = tracker.handleAudioUnavailableCaption(2);
    expect(capAfterR1).toEqual({
      feedback: AUDIO_UNAVAILABLE_COPY,
      suppressAnnouncement: true,
      attributedAttemptId: a1.attemptId,
    });

    // Order 2: WS caption arrives while single attempt a2 is in flight -> SSE refusal is suppressed.
    const a2 = tracker.beginPlay({
      updateId: 'upd-1',
      expectedRevision: 4,
      deviceMuted: false,
      binding: makeBinding({ sessionEpoch: 2 }),
    });
    expect(a2.ok).toBe(true);
    if (!a2.ok) return;
    tracker.recordHttpAccepted('upd-1', a2.attemptId, 5, 'card_only');

    const capDuringA2 = tracker.handleAudioUnavailableCaption(2);
    expect(capDuringA2).toEqual({
      feedback: AUDIO_UNAVAILABLE_COPY,
      suppressAnnouncement: false,
      attributedAttemptId: a2.attemptId,
    });

    const r2 = tracker.handleWake(makeRefusedWake({ revision: 5, reason: 'verify_rejected' }));
    expect(r2).toMatchObject({
      matched: true,
      attemptId: a2.attemptId,
      isAudioUnavailable: true,
      suppressAnnouncement: true,
    });

    // TTL expiration: stale refusal beyond AUDIO_UNAVAILABLE_DEDUPE_TTL_MS does not suppress later caption.
    const a3 = tracker.beginPlay({
      updateId: 'upd-1',
      expectedRevision: 5,
      deviceMuted: false,
      binding: makeBinding({ sessionEpoch: 2 }),
    });
    expect(a3.ok).toBe(true);
    if (!a3.ok) return;
    expect(
      tracker.handleWake(makeRefusedWake({ revision: 6, reason: 'synth_failed' })).matched
    ).toBe(true);
    clock += AUDIO_UNAVAILABLE_DEDUPE_TTL_MS + 1;
    expect(tracker.handleAudioUnavailableCaption(2)).toEqual({
      feedback: AUDIO_UNAVAILABLE_COPY,
      suppressAnnouncement: false,
      attributedAttemptId: null,
    });

    // Ambiguous uncorrelated caption across two concurrent pending attempts does not swallow either.
    const c1 = tracker.beginPlay({
      updateId: 'upd-c1',
      expectedRevision: 1,
      deviceMuted: false,
      binding: makeBinding({ sessionEpoch: 2 }),
    });
    const c2 = tracker.beginPlay({
      updateId: 'upd-c2',
      expectedRevision: 1,
      deviceMuted: false,
      binding: makeBinding({ sessionEpoch: 2 }),
    });
    expect(c1.ok && c2.ok).toBe(true);
    expect(tracker.handleAudioUnavailableCaption(2)).toEqual({
      feedback: AUDIO_UNAVAILABLE_COPY,
      suppressAnnouncement: false,
      attributedAttemptId: null,
    });
    const rc1 = tracker.handleWake(
      makeRefusedWake({ update_id: 'upd-c1', revision: 2, reason: 'synth_failed' })
    );
    expect(rc1).toMatchObject({ matched: true, suppressAnnouncement: false });

    // Full binding change (including same-epoch session_id replacement and leaseGeneration drift)
    // invalidates recent refusal dedupe bookkeeping even when no attempt is currently pending.
    tracker.handleBindingChange(makeBinding({ sessionId: 'vs_different', sessionEpoch: 2 }));
    expect(tracker.handleAudioUnavailableCaption(2).suppressAnnouncement).toBe(false);

    const a4 = tracker.beginPlay({
      updateId: 'upd-lease-dedupe',
      expectedRevision: 1,
      deviceMuted: false,
      binding: makeBinding({ sessionId: 'vs_different', sessionEpoch: 2, leaseGeneration: 7 }),
    });
    expect(a4.ok).toBe(true);
    expect(
      tracker.handleWake(
        makeRefusedWake({
          update_id: 'upd-lease-dedupe',
          revision: 2,
          session_id: 'vs_different',
          session_epoch: 2,
          lease_generation: 7,
          reason: 'synth_failed',
        })
      ).matched
    ).toBe(true);
    tracker.handleBindingChange(
      makeBinding({ sessionId: 'vs_different', sessionEpoch: 2, leaseGeneration: 8 })
    );
    expect(tracker.handleAudioUnavailableCaption(2).suppressAnnouncement).toBe(false);
  });

  it('expireTimedOut enforces exact startup and post-claim settle boundaries without early expiry', () => {
    let clock = 1000;
    const tracker = new VoiceManualPlayTracker({ scheduleTimers: false, now: () => clock });

    const a1 = tracker.beginPlay({
      updateId: 'upd-exp',
      expectedRevision: 1,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(a1.ok).toBe(true);

    // 1ms before startup timeout must NOT expire.
    expect(tracker.expireTimedOut(clock + MANUAL_PLAY_TIMEOUT_MS - 1)).toEqual([]);
    expect(tracker.isInFlight('upd-exp')).toBe(true);

    // Exactly at startup timeout expires cleanly without Played.
    const expired1 = tracker.expireTimedOut(clock + MANUAL_PLAY_TIMEOUT_MS);
    expect(expired1).toHaveLength(1);
    expect(expired1[0].reason).toBe('timeout');
    expect(expired1[0].settledAsPlayed).toBe(false);
    expect(tracker.isInFlight('upd-exp')).toBe(false);

    // Post-claim settle timeout boundary: 1ms before must NOT expire, at boundary expires with shouldRefetch: true.
    clock = 50_000;
    const a2 = tracker.beginPlay({
      updateId: 'upd-exp',
      expectedRevision: 2,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(a2.ok).toBe(true);
    if (!a2.ok) return;
    tracker.recordHttpAccepted('upd-exp', a2.attemptId, 3, 'card_only');
    clock = 51_000;
    expect(tracker.reconcileDeliveryStatus('upd-exp', 'claiming', 4).outcome).toBe('claiming');

    expect(tracker.expireTimedOut(51_000 + MANUAL_PLAY_SETTLE_TIMEOUT_MS - 1)).toEqual([]);
    expect(tracker.isInFlight('upd-exp')).toBe(true);

    const expired2 = tracker.expireTimedOut(51_000 + MANUAL_PLAY_SETTLE_TIMEOUT_MS);
    expect(expired2).toHaveLength(1);
    expect(expired2[0].reason).toBe('settle_timeout');
    expect(expired2[0].settledAsPlayed).toBe(false);
    expect(expired2[0].shouldRefetch).toBe(true);
    expect(tracker.isInFlight('upd-exp')).toBe(false);
  });

  it('matches play_refused arriving via SSE before HTTP 200 settles using expectedRevision + 1', () => {
    const tracker = new VoiceManualPlayTracker({ scheduleTimers: false });
    const started = tracker.beginPlay({
      updateId: 'upd-1',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(started.ok).toBe(true);

    const matched = tracker.handleWake(makeRefusedWake({ revision: 4, reason: 'device_muted' }));
    expect(matched.matched).toBe(true);
    if (matched.matched) {
      expect(matched.reason).toBe('device_muted');
      expect(matched.isAudioUnavailable).toBe(false);
      expect(matched.settledAsPlayed).toBe(false);
    }
    expect(tracker.isInFlight('upd-1')).toBe(false);
  });
});

describe('context-aware busy manual-Play recovery resolution', () => {
  const NOW_MS = Date.parse('2026-12-29T00:00:00Z');

  it('offers stop_playback only for a confirmed current local playback attempt in this connected owner tab', () => {
    const confirmed = resolveManualPlayBusyRecovery({
      binding: makeBinding(),
      playbackActive: true,
      activePlaybackId: 'pb_local_1',
      canStopPlayback: true,
      nowMs: NOW_MS,
    });
    expect(confirmed).toEqual({
      kind: 'stop_playback',
      feedback: BUSY_LOCAL_PLAYBACK_FEEDBACK,
      playbackId: 'pb_local_1',
    });

    // Missing playback id, inactive playback, non-owner, disconnected, or missing stopPlayback seam
    // must all fail closed to neutral (never showing Stop playback).
    const unconfirmedCases = [
      { playbackActive: false, activePlaybackId: 'pb_local_1', canStopPlayback: true },
      { playbackActive: true, activePlaybackId: null, canStopPlayback: true },
      { playbackActive: true, activePlaybackId: '   ', canStopPlayback: true },
      { playbackActive: true, activePlaybackId: 'pb_local_1', canStopPlayback: false },
    ];
    for (const patch of unconfirmedCases) {
      expect(
        resolveManualPlayBusyRecovery({
          binding: makeBinding(),
          ...patch,
          nowMs: NOW_MS,
        })
      ).toEqual({
        kind: 'neutral',
        feedback: BUSY_NEUTRAL_FEEDBACK,
      });
    }

    expect(
      resolveManualPlayBusyRecovery({
        binding: makeBinding({ connected: false }),
        playbackActive: true,
        activePlaybackId: 'pb_local_1',
        canStopPlayback: true,
        nowMs: NOW_MS,
      }).kind
    ).toBe('neutral');

    expect(
      resolveManualPlayBusyRecovery({
        binding: makeBinding({ playbackOwner: false }),
        playbackActive: true,
        activePlaybackId: 'pb_local_1',
        canStopPlayback: true,
        nowMs: NOW_MS,
      }).kind
    ).toBe('neutral');
  });

  it('offers open_draft only for an actual unexpired active draft and sanitizes hrefs', () => {
    const active = resolveManualPlayBusyRecovery({
      binding: makeBinding(),
      playbackActive: false,
      activePlaybackId: null,
      canStopPlayback: true,
      activeDraft: {
        draftId: 'draft_42',
        state: 'draft',
        expiresAt: '2026-12-29T00:05:00Z',
      },
      nowMs: NOW_MS,
    });
    expect(active).toEqual({
      kind: 'open_draft',
      feedback: BUSY_ACTIVE_DRAFT_FEEDBACK,
      draftId: 'draft_42',
      draftHref: '/voice?draftId=draft_42',
    });

    // Safe relative href is preserved; unsafe external/protocol href falls back to /voice?draftId=...
    expect(
      resolveConfirmedActiveDraft(
        { draftId: 'draft_42', state: 'draft', href: '/voice?draftId=draft_42&focus=1' },
        NOW_MS
      )?.draftHref
    ).toBe('/voice?draftId=draft_42&focus=1');
    expect(
      resolveConfirmedActiveDraft(
        { draftId: 'draft_42', state: 'draft', href: 'https://evil.example/x' },
        NOW_MS
      )?.draftHref
    ).toBe('/voice?draftId=draft_42');
    expect(
      resolveConfirmedActiveDraft(
        { draftId: 'draft_42', state: 'draft', href: '//evil.example/x' },
        NOW_MS
      )?.draftHref
    ).toBe('/voice?draftId=draft_42');

    // Expired, terminal, or blank drafts must never offer Open draft.
    const inactiveDrafts = [
      { draftId: 'draft_exp', state: 'draft', expiresAt: '2026-12-29T00:00:00Z' },
      { draftId: 'draft_past', state: 'draft', expiresAt: '2026-12-28T23:59:59Z' },
      { draftId: 'draft_bad_ts', state: 'draft', expiresAt: 'not-a-date' },
      { draftId: 'draft_sent', state: 'sent', expiresAt: '2026-12-29T00:05:00Z' },
      { draftId: 'draft_cancelled', state: 'cancelled' },
      { draftId: '   ', state: 'draft' },
    ];
    for (const draft of inactiveDrafts) {
      expect(resolveConfirmedActiveDraft(draft, NOW_MS)).toBeNull();
      expect(
        resolveManualPlayBusyRecovery({
          binding: makeBinding(),
          playbackActive: false,
          activePlaybackId: null,
          canStopPlayback: true,
          activeDraft: draft,
          nowMs: NOW_MS,
        })
      ).toEqual({
        kind: 'neutral',
        feedback: BUSY_NEUTRAL_FEEDBACK,
      });
    }
  });
});
