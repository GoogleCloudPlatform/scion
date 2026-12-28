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
  buildManualPlayRequest,
  hasValidManualPlayBinding,
  isManualPlayPlayedStatus,
  isPositiveSafeInteger,
  isValidManualPlayBindingId,
  MANUAL_PLAY_TIMEOUT_MS,
  mapPlayRefusedReason,
  matchesPlayRefusedWake,
  preflightManualPlay,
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

  it('preflight rejects device.muted, disconnected, !playbackOwner, and invalid binding without Audio unavailable', () => {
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

describe('voice-manual-play refusal reason mapping', () => {
  it('emits Audio unavailable exclusively for synth_failed and verify_rejected', () => {
    for (const eligible of ['synth_failed', 'verify_rejected']) {
      const mapped = mapPlayRefusedReason(eligible);
      expect(mapped.isAudioUnavailable).toBe(true);
      expect(mapped.feedback).toBe(AUDIO_UNAVAILABLE_COPY);
      expect(mapped.shouldRefetch).toBe(false);
    }

    const nonAudioUnavailableReasons = [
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
      'unexpected_future_code',
      '',
      undefined,
    ];

    for (const reason of nonAudioUnavailableReasons) {
      const mapped = mapPlayRefusedReason(reason);
      expect(mapped.isAudioUnavailable).toBe(false);
      expect(mapped.feedback).not.toBe(AUDIO_UNAVAILABLE_COPY);
      expect(mapped.feedback.length).toBeGreaterThan(0);
    }

    expect(mapPlayRefusedReason('not_claimable').shouldRefetch).toBe(true);
    expect(mapPlayRefusedReason('source_access_denied').shouldRefetch).toBe(true);
    expect(mapPlayRefusedReason('account_disabled').shouldRefetch).toBe(false);
    expect(mapPlayRefusedReason('device_muted').shouldRefetch).toBe(false);
  });
});

describe('VoiceManualPlayTracker', () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  it('strictly filters play_refused wakes across all binding tuple fields and revision', () => {
    const tracker = new VoiceManualPlayTracker({ scheduleTimers: false });
    const started = tracker.beginPlay({
      updateId: 'upd-1',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(started.ok).toBe(true);
    if (!started.ok) return;

    tracker.recordHttpAccepted('upd-1', 4, 'card_only');
    const pending = tracker.getPending('upd-1');
    expect(pending).not.toBeNull();
    if (!pending) return;

    // Non-play_refused actions are ignored.
    expect(matchesPlayRefusedWake(pending, makeRefusedWake({ action: 'play' }))).toBe(false);
    expect(tracker.handleWake(makeRefusedWake({ action: 'play' }))).toEqual({ matched: false });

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

  it('enforces no false Played on HTTP 200, claiming, interrupted, or timeout — only spoken sets Played', () => {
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
    const start1 = tracker.beginPlay({
      updateId: 'upd-1',
      expectedRevision: 1,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(start1.ok).toBe(true);

    // Double-click while in flight is blocked.
    const dup = tracker.beginPlay({
      updateId: 'upd-1',
      expectedRevision: 1,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(dup.ok).toBe(false);
    if (!dup.ok) {
      expect(dup.reason).toBe('already_in_flight');
    }

    // HTTP 200 never transitions to Played.
    const accepted = tracker.recordHttpAccepted('upd-1', 2, 'card_only');
    expect(accepted.settledAsPlayed).toBe(false);
    expect(tracker.isInFlight('upd-1')).toBe(true);

    // Claiming keeps lock active and is not Played.
    const claiming = tracker.reconcileDeliveryStatus('upd-1', 'claiming');
    expect(claiming).toEqual({
      outcome: 'claiming',
      settledAsPlayed: false,
      clearedPending: false,
    });
    expect(tracker.isInFlight('upd-1')).toBe(true);

    // Interrupted clears lock and is NOT Played.
    const interrupted = tracker.reconcileDeliveryStatus('upd-1', 'interrupted');
    expect(interrupted).toEqual({
      outcome: 'interrupted',
      settledAsPlayed: false,
      clearedPending: true,
    });
    expect(tracker.isInFlight('upd-1')).toBe(false);

    // Fresh explicit replay after settlement uses incremented expected_revision.
    const replay = tracker.beginPlay({
      updateId: 'upd-1',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(replay.ok).toBe(true);
    if (replay.ok) {
      expect(replay.request.expected_revision).toBe(3);
    }

    // Only delivery_status === 'spoken' establishes Played and releases lock.
    const spoken = tracker.reconcileDeliveryStatus('upd-1', 'spoken');
    expect(spoken).toEqual({
      outcome: 'played',
      settledAsPlayed: true,
      clearedPending: true,
    });
    expect(tracker.isInFlight('upd-1')).toBe(false);

    // Another fresh explicit replay after spoken succeeds with next revision.
    const replayAfterSpoken = tracker.beginPlay({
      updateId: 'upd-1',
      expectedRevision: 5,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(replayAfterSpoken.ok).toBe(true);
    if (replayAfterSpoken.ok) {
      expect(replayAfterSpoken.request.expected_revision).toBe(5);
    }
  });

  it('never transitions to Played on MANUAL_PLAY_TIMEOUT_MS and releases lock for retry', () => {
    vi.useFakeTimers();
    const timeouts: ManualPlayCancelledEvent[] = [];
    const tracker = new VoiceManualPlayTracker({
      onTimeout: (ev) => timeouts.push(ev),
    });

    const started = tracker.beginPlay({
      updateId: 'upd-timeout',
      expectedRevision: 2,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(started.ok).toBe(true);
    tracker.recordHttpAccepted('upd-timeout', 3, 'catch_up');

    vi.advanceTimersByTime(MANUAL_PLAY_TIMEOUT_MS - 1);
    expect(timeouts).toHaveLength(0);
    expect(tracker.isInFlight('upd-timeout')).toBe(true);

    vi.advanceTimersByTime(1);
    expect(timeouts).toHaveLength(1);
    expect(timeouts[0]).toEqual({
      updateId: 'upd-timeout',
      reason: 'timeout',
      feedback: 'Could not start audio in this tab. Try again.',
      isAudioUnavailable: false,
      settledAsPlayed: false,
    });
    expect(tracker.isInFlight('upd-timeout')).toBe(false);

    // Retry succeeds cleanly after timeout.
    const retry = tracker.beginPlay({
      updateId: 'upd-timeout',
      expectedRevision: 3,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(retry.ok).toBe(true);
    tracker.dispose();
  });

  it('cancels pending tracker cleanly on disconnect, session/epoch reconnect, owner loss, or lease drift', () => {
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
      expect(tracker.isInFlight('upd-drift'), tc.label).toBe(false);
    }
  });

  it('deduplicates Audio unavailable across WS caption span and SSE play_refused in either order', () => {
    const tracker = new VoiceManualPlayTracker({ scheduleTimers: false });

    // Order 1: WS caption span arrives first, then SSE play_refused(synth_failed).
    expect(
      tracker.beginPlay({
        updateId: 'upd-a',
        expectedRevision: 1,
        deviceMuted: false,
        binding: makeBinding({ sessionEpoch: 2 }),
      }).ok
    ).toBe(true);
    tracker.recordHttpAccepted('upd-a', 2, 'card_only');

    const capFirst = tracker.handleAudioUnavailableCaption(2);
    expect(capFirst).toEqual({
      feedback: AUDIO_UNAVAILABLE_COPY,
      suppressAnnouncement: false,
    });

    const sseSecond = tracker.handleWake(
      makeRefusedWake({
        update_id: 'upd-a',
        revision: 2,
        session_epoch: 2,
        reason: 'synth_failed',
      })
    );
    expect(sseSecond.matched).toBe(true);
    if (sseSecond.matched) {
      expect(sseSecond.isAudioUnavailable).toBe(true);
      expect(sseSecond.feedback).toBe(AUDIO_UNAVAILABLE_COPY);
      expect(sseSecond.suppressAnnouncement).toBe(true);
    }

    // Order 2: SSE play_refused(verify_rejected) arrives first on fresh replay, then WS caption.
    expect(
      tracker.beginPlay({
        updateId: 'upd-a',
        expectedRevision: 2,
        deviceMuted: false,
        binding: makeBinding({ sessionEpoch: 2 }),
      }).ok
    ).toBe(true);
    tracker.recordHttpAccepted('upd-a', 3, 'card_only');

    const sseFirst = tracker.handleWake(
      makeRefusedWake({
        update_id: 'upd-a',
        revision: 3,
        session_epoch: 2,
        reason: 'verify_rejected',
      })
    );
    expect(sseFirst.matched).toBe(true);
    if (sseFirst.matched) {
      expect(sseFirst.isAudioUnavailable).toBe(true);
      expect(sseFirst.feedback).toBe(AUDIO_UNAVAILABLE_COPY);
      expect(sseFirst.suppressAnnouncement).toBe(false);
    }

    const capSecond = tracker.handleAudioUnavailableCaption(2);
    expect(capSecond).toEqual({
      feedback: AUDIO_UNAVAILABLE_COPY,
      suppressAnnouncement: true,
    });
  });

  it('releases per-card lock on recordHttpFailed (e.g. HTTP 409 revision_conflict)', () => {
    const tracker = new VoiceManualPlayTracker({ scheduleTimers: false });
    expect(
      tracker.beginPlay({
        updateId: 'upd-409',
        expectedRevision: 4,
        deviceMuted: false,
        binding: makeBinding(),
      }).ok
    ).toBe(true);
    expect(tracker.isInFlight('upd-409')).toBe(true);

    expect(tracker.recordHttpFailed('upd-409')).toBe(true);
    expect(tracker.isInFlight('upd-409')).toBe(false);

    const retry = tracker.beginPlay({
      updateId: 'upd-409',
      expectedRevision: 5,
      deviceMuted: false,
      binding: makeBinding(),
    });
    expect(retry.ok).toBe(true);
  });
});
