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

import { describe, expect, it } from 'vitest';
import {
  DEBUG_PLAYBACK_REASONS,
  DEBUG_WS_STOP_REASONS,
  INITIAL_DEBUG_LEASE_STATE,
  buildDebugPlaybackStatusFrame,
  canonicalStopFromHttp,
  canonicalStopFromWs,
  decodeDebugHttpError,
  decodeDebugTranscriptState,
  interpretDebugHttpStatus,
  isDebugLeaseAuthorized,
  markExplicitStart,
  reduceDebugTranscriptState,
  type DebugLeaseState,
  type DebugTranscriptStateFrame,
} from './voice-debug-transcript-contract.js';

const ACTIVE_RAW = {
  v: 1,
  type: 'debug.transcript.state',
  epoch: 7,
  active: true,
  capture_expires_at: '2026-12-23T05:15:00Z',
  expires_at: '2026-12-23T06:00:00Z',
};
const REVOKED_RAW = {
  v: 1,
  type: 'debug.transcript.state',
  epoch: 8,
  active: false,
  stop_reason: 'standing_revoked',
};
const NOW = Date.parse('2026-12-23T05:01:00Z');

function frame(raw: unknown): DebugTranscriptStateFrame {
  const r = decodeDebugTranscriptState(raw);
  if (!r.ok) throw new Error(r.error);
  return r.value;
}

function activeState(): DebugLeaseState {
  return reduceDebugTranscriptState(markExplicitStart(INITIAL_DEBUG_LEASE_STATE), frame(ACTIVE_RAW))
    .state;
}

describe('decodeDebugTranscriptState', () => {
  it('accepts active and revoked fixtures', () => {
    expect(frame(ACTIVE_RAW)).toMatchObject({ epoch: 7, active: true, stopReason: null });
    expect(frame(REVOKED_RAW)).toMatchObject({
      epoch: 8,
      active: false,
      stopReason: 'standing_revoked',
    });
  });

  it('accepts every closed WS stop reason', () => {
    for (const reason of DEBUG_WS_STOP_REASONS) {
      expect(decodeDebugTranscriptState({ ...REVOKED_RAW, stop_reason: reason }).ok).toBe(true);
    }
  });

  it.each([
    ['null', null],
    ['array', []],
    ['wrong version', { ...ACTIVE_RAW, v: 2 }],
    ['wrong type', { ...ACTIVE_RAW, type: 'debug.playback.status' }],
    ['epoch 0', { ...ACTIVE_RAW, epoch: 0 }],
    ['negative epoch', { ...ACTIVE_RAW, epoch: -1 }],
    ['fractional epoch', { ...ACTIVE_RAW, epoch: 1.5 }],
    ['string epoch', { ...ACTIVE_RAW, epoch: '7' }],
    ['missing active', { ...ACTIVE_RAW, active: undefined }],
    ['unknown stop_reason', { ...REVOKED_RAW, stop_reason: 'revoked' }],
    ['active with stop_reason', { ...ACTIVE_RAW, stop_reason: 'user_stopped' }],
    ['bad capture timestamp', { ...ACTIVE_RAW, capture_expires_at: 'soon' }],
    ['bad expiry timestamp', { ...ACTIVE_RAW, expires_at: 12 }],
  ])('rejects %s without throwing', (_name, raw) => {
    expect(decodeDebugTranscriptState(raw).ok).toBe(false);
  });

  it('ignores owner/user fields instead of surfacing them', () => {
    const decoded = frame({ ...ACTIVE_RAW, owner: 'someone-else', user_id: 'u2' });
    expect(JSON.stringify(decoded)).not.toContain('someone-else');
    expect(Object.keys(decoded).sort()).toEqual(
      ['active', 'captureExpiresAt', 'epoch', 'expiresAt', 'stopReason'].sort()
    );
  });
});

describe('stop vocabulary mapping', () => {
  it('maps every WS reason to the canonical stopped state', () => {
    expect(canonicalStopFromWs('user_stopped')).toEqual({
      state: 'stopped',
      cause: 'user_stop',
      standingLost: false,
    });
    expect(canonicalStopFromWs('capture_expired').cause).toBe('capture_expired');
    expect(canonicalStopFromWs('storage_cap_reached').cause).toBe('storage_cap_reached');
    expect(canonicalStopFromWs('deleted').cause).toBe('deleted');
    expect(canonicalStopFromWs('disconnected').cause).toBe('disconnected');
    expect(canonicalStopFromWs('account_changed').cause).toBe('account_changed');
    expect(canonicalStopFromWs('experiment_disabled')).toMatchObject({
      cause: 'revoked',
      standingLost: false,
    });
  });

  it('infers standing loss only from the WS standing_revoked reason', () => {
    expect(canonicalStopFromWs('standing_revoked')).toMatchObject({
      cause: 'revoked',
      standingLost: true,
    });
    expect(canonicalStopFromHttp('revoked')).toMatchObject({
      cause: 'revoked',
      standingLost: false,
    });
    // A generic "revoked" word on the WS boundary is not a proven cause.
    expect(canonicalStopFromWs('revoked')).toMatchObject({ cause: 'unknown', standingLost: false });
    for (const reason of DEBUG_WS_STOP_REASONS) {
      expect(canonicalStopFromWs(reason).standingLost).toBe(reason === 'standing_revoked');
    }
  });

  it('maps HTTP reasons and never copies unknown raw text', () => {
    expect(canonicalStopFromHttp('user_stop').cause).toBe('user_stop');
    expect(canonicalStopFromHttp('capture_expired').cause).toBe('capture_expired');
    const unknown = canonicalStopFromHttp('your account was banned');
    expect(unknown).toEqual({ state: 'stopped', cause: 'unknown', standingLost: false });
    expect(JSON.stringify(unknown)).not.toContain('banned');
    expect(canonicalStopFromHttp('standing_revoked').cause).toBe('unknown');
  });
});

describe('reduceDebugTranscriptState', () => {
  it('applies in-order frames and revokes', () => {
    const active = activeState();
    expect(active).toMatchObject({ active: true, sessionEpoch: 7, stop: null });
    const revoked = reduceDebugTranscriptState(active, frame(REVOKED_RAW));
    expect(revoked.applied).toBe(true);
    expect(revoked.state).toMatchObject({
      active: false,
      sessionEpoch: 8,
      awaitingExplicitStart: true,
      stop: { state: 'stopped', cause: 'revoked', standingLost: true },
    });
  });

  it('ignores a stale older-epoch active frame after revocation', () => {
    const revoked = reduceDebugTranscriptState(activeState(), frame(REVOKED_RAW)).state;
    const stale = reduceDebugTranscriptState(revoked, frame(ACTIVE_RAW));
    expect(stale).toMatchObject({ applied: false, ignored: 'stale_epoch' });
    expect(stale.state.active).toBe(false);
    // Replaying the same inactive frame is idempotent and stays fenced.
    const replay = reduceDebugTranscriptState(revoked, frame(REVOKED_RAW));
    expect(replay.state.active).toBe(false);
    expect(replay.state.awaitingExplicitStart).toBe(true);
  });

  it('never restarts after revocation without an explicit user Start', () => {
    const revoked = reduceDebugTranscriptState(activeState(), frame(REVOKED_RAW)).state;
    const higher = frame({ ...ACTIVE_RAW, epoch: 9 });
    const auto = reduceDebugTranscriptState(revoked, higher);
    expect(auto).toMatchObject({ applied: false, ignored: 'restart_requires_user_start' });
    expect(auto.state.active).toBe(false);
    expect(auto.state.stop?.cause).toBe('revoked');

    const explicit = reduceDebugTranscriptState(
      markExplicitStart(revoked),
      frame({ ...ACTIVE_RAW, epoch: 10 })
    );
    expect(explicit.applied).toBe(true);
    expect(explicit.state).toMatchObject({
      active: true,
      awaitingExplicitStart: false,
      stop: null,
    });
  });

  it('an explicit Start does not survive a later revocation', () => {
    const restarted = reduceDebugTranscriptState(
      markExplicitStart(reduceDebugTranscriptState(activeState(), frame(REVOKED_RAW)).state),
      frame({ ...ACTIVE_RAW, epoch: 9 })
    ).state;
    const revokedAgain = reduceDebugTranscriptState(
      restarted,
      frame({ ...REVOKED_RAW, epoch: 10, stop_reason: 'experiment_disabled' })
    ).state;
    expect(revokedAgain.explicitStartPending).toBe(false);
    expect(
      reduceDebugTranscriptState(revokedAgain, frame({ ...ACTIVE_RAW, epoch: 11 })).applied
    ).toBe(false);
  });

  it('is fenced immediately by active:false and by the capture cutoff', () => {
    const active = activeState();
    expect(isDebugLeaseAuthorized(active, NOW)).toBe(true);
    expect(isDebugLeaseAuthorized(active, Date.parse('2026-12-23T05:15:00Z'))).toBe(false);
    const stopped = reduceDebugTranscriptState(active, frame(REVOKED_RAW)).state;
    expect(isDebugLeaseAuthorized(stopped, NOW)).toBe(false);
    expect(isDebugLeaseAuthorized(INITIAL_DEBUG_LEASE_STATE, NOW)).toBe(false);
  });
});

describe('session-epoch ordering (same-epoch frames)', () => {
  const at = (epoch: number, extra: Record<string, unknown> = {}) =>
    frame({ ...ACTIVE_RAW, epoch, ...extra });
  const stopAt = (epoch: number, reason = 'standing_revoked') =>
    frame({ ...REVOKED_RAW, epoch, stop_reason: reason });
  const fresh = () => markExplicitStart(INITIAL_DEBUG_LEASE_STATE);

  it('start -> revoke on the same epoch fences immediately', () => {
    const active = reduceDebugTranscriptState(fresh(), at(5)).state;
    const r = reduceDebugTranscriptState(active, stopAt(5));
    expect(r.applied).toBe(true);
    expect(r.state).toMatchObject({
      active: false,
      sessionEpoch: 5,
      stop: { cause: 'revoked', standingLost: true },
    });
    expect(isDebugLeaseAuthorized(r.state, NOW)).toBe(false);
    expect(buildDebugPlaybackStatusFrame(r.state, NOW, { speech: 'ok' })).toBeNull();
  });

  it('same-epoch stale active after stop is ignored until a fresh explicit Start', () => {
    const active = reduceDebugTranscriptState(fresh(), at(5)).state;
    const stopped = reduceDebugTranscriptState(active, stopAt(5, 'user_stopped')).state;
    const delayed = reduceDebugTranscriptState(stopped, at(5));
    expect(delayed).toMatchObject({ applied: false, ignored: 'restart_requires_user_start' });
    expect(delayed.state.active).toBe(false);
    const restarted = reduceDebugTranscriptState(markExplicitStart(delayed.state), at(5));
    expect(restarted.applied).toBe(true);
    expect(restarted.state.active).toBe(true);
  });

  it('stop cancels a pending explicit Start', () => {
    const pending = markExplicitStart(reduceDebugTranscriptState(fresh(), at(5)).state);
    const stopped = reduceDebugTranscriptState(pending, stopAt(5)).state;
    expect(stopped.explicitStartPending).toBe(false);
    expect(reduceDebugTranscriptState(stopped, at(5)).applied).toBe(false);
  });

  it('rejects earlier-epoch frames of either kind', () => {
    const active = reduceDebugTranscriptState(fresh(), at(6)).state;
    expect(reduceDebugTranscriptState(active, stopAt(5))).toMatchObject({
      applied: false,
      ignored: 'stale_epoch',
    });
    const stopped = reduceDebugTranscriptState(active, stopAt(6)).state;
    const old = reduceDebugTranscriptState(markExplicitStart(stopped), at(5));
    expect(old).toMatchObject({ applied: false, ignored: 'stale_epoch' });
    expect(old.state.active).toBe(false);
  });

  it('revoked@N then active@N+1 without Start is ignored', () => {
    const stopped = reduceDebugTranscriptState(
      reduceDebugTranscriptState(fresh(), at(5)).state,
      stopAt(5)
    ).state;
    const r = reduceDebugTranscriptState(stopped, at(6));
    expect(r).toMatchObject({ applied: false, ignored: 'restart_requires_user_start' });
    expect(r.state.active).toBe(false);
  });

  it('socket replacement: new epoch continues the same lease without extending deadlines', () => {
    const active = reduceDebugTranscriptState(fresh(), at(5)).state;
    const later = at(6, { capture_expires_at: '2026-12-23T05:45:00Z' });
    const r = reduceDebugTranscriptState(active, later);
    expect(r.state).toMatchObject({ active: true, sessionEpoch: 6 });
    expect(r.state.captureExpiresAt).toBe('2026-12-23T05:15:00Z');
    // Old socket's delayed frames are rejected; the new socket can still revoke.
    expect(reduceDebugTranscriptState(r.state, stopAt(5)).ignored).toBe('stale_epoch');
    expect(reduceDebugTranscriptState(r.state, stopAt(6)).state.active).toBe(false);
  });
});

describe('bounded capture cutoff', () => {
  const base: DebugLeaseState = {
    ...INITIAL_DEBUG_LEASE_STATE,
    sessionEpoch: 3,
    active: true,
    captureExpiresAt: '2026-12-23T05:15:00Z',
  };
  it('authorizes only before a valid cutoff (boundary exclusive)', () => {
    const cutoff = Date.parse('2026-12-23T05:15:00Z');
    expect(isDebugLeaseAuthorized(base, cutoff - 1)).toBe(true);
    expect(isDebugLeaseAuthorized(base, cutoff)).toBe(false);
  });
  it('fails closed on absent or invalid cutoff, even a year later or with a bad clock', () => {
    expect(isDebugLeaseAuthorized({ ...base, captureExpiresAt: null }, NOW)).toBe(false);
    expect(isDebugLeaseAuthorized({ ...base, captureExpiresAt: 'soon' }, NOW)).toBe(false);
    expect(isDebugLeaseAuthorized({ ...base, captureExpiresAt: '2026-12-23' }, NOW)).toBe(false);
    expect(isDebugLeaseAuthorized(base, Number.NaN)).toBe(false);
    expect(
      buildDebugPlaybackStatusFrame({ ...base, captureExpiresAt: null }, NOW, { speech: 'ok' })
    ).toBeNull();
  });
  it('decoder rejects an active frame without a valid cutoff', () => {
    const { capture_expires_at: _drop, ...noCutoff } = ACTIVE_RAW;
    expect(decodeDebugTranscriptState(noCutoff).ok).toBe(false);
    expect(decodeDebugTranscriptState({ ...ACTIVE_RAW, capture_expires_at: '' }).ok).toBe(false);
    expect(decodeDebugTranscriptState({ ...ACTIVE_RAW, capture_expires_at: null }).ok).toBe(false);
    expect(decodeDebugTranscriptState({ ...ACTIVE_RAW, capture_expires_at: 'soon' }).ok).toBe(
      false
    );
    expect(decodeDebugTranscriptState(ACTIVE_RAW).ok).toBe(true);
  });
  it('inactive frames need no cutoff', () => {
    expect(decodeDebugTranscriptState(REVOKED_RAW).ok).toBe(true);
  });
  it('rejects impossible calendar dates and times; accepts real ones', () => {
    for (const bad of [
      '2027-02-29T04:45:00Z',
      '2027-04-31T04:45:00Z',
      '2026-02-31T00:00:00Z',
      '2027-01-01T24:00:00Z',
      '2027-13-01T00:00:00Z',
      '2027-00-10T00:00:00Z',
      '2027-01-00T00:00:00Z',
      '2027-01-01T00:60:00Z',
      '2027-01-01T00:00:60Z',
      '2027-01-01T00:00:00+24:00',
      '2100-02-29T00:00:00Z',
    ]) {
      expect(decodeDebugTranscriptState({ ...ACTIVE_RAW, capture_expires_at: bad }).ok, bad).toBe(
        false
      );
    }
    for (const good of [
      '2028-02-29T04:45:00Z',
      '2000-02-29T00:00:00Z',
      '2027-12-31T23:59:59.999Z',
      '2027-06-30T10:00:00+05:30',
      '2027-06-30T10:00:00-08:00',
    ]) {
      expect(decodeDebugTranscriptState({ ...ACTIVE_RAW, capture_expires_at: good }).ok, good).toBe(
        true
      );
    }
    const state: DebugLeaseState = {
      ...INITIAL_DEBUG_LEASE_STATE,
      sessionEpoch: 1,
      active: true,
      captureExpiresAt: '2027-02-29T04:45:00Z',
    };
    expect(isDebugLeaseAuthorized(state, NOW)).toBe(false);
  });
  it('rejects non-RFC3339 timestamps that Date.parse accepts', () => {
    for (const bad of ['2026-12-23', 'Dec 23 2026 05:15:00 GMT', '2026-12-23 05:15:00Z']) {
      expect(decodeDebugTranscriptState({ ...ACTIVE_RAW, expires_at: bad }).ok).toBe(false);
    }
    expect(
      decodeDebugTranscriptState({ ...ACTIVE_RAW, expires_at: '2026-12-23T06:00:00.123+00:00' }).ok
    ).toBe(true);
  });
});

describe('buildDebugPlaybackStatusFrame', () => {
  const input = {
    playbackId: 'pb-1',
    generation: 1,
    cue: 'ok',
    speech: 'failed',
    reason: 'away_while_hidden',
  } as const;

  it('builds the content-free fixture frame while authorized', () => {
    expect(buildDebugPlaybackStatusFrame(activeState(), NOW, input)).toEqual({
      v: 1,
      type: 'debug.playback.status',
      epoch: 7,
      playback_id: 'pb-1',
      generation: 1,
      cue_playback: 'ok',
      speech_playback: 'failed',
      reason: 'away_while_hidden',
    });
  });

  it('reports nothing once inactive, expired, or never negotiated (including away_while_hidden)', () => {
    const stopped = reduceDebugTranscriptState(activeState(), frame(REVOKED_RAW)).state;
    expect(buildDebugPlaybackStatusFrame(stopped, NOW, input)).toBeNull();
    expect(
      buildDebugPlaybackStatusFrame(activeState(), Date.parse('2026-12-23T05:20:00Z'), input)
    ).toBeNull();
    expect(buildDebugPlaybackStatusFrame(INITIAL_DEBUG_LEASE_STATE, NOW, input)).toBeNull();
  });

  it.each([
    ['no outcome', { reason: 'superseded' }],
    ['bad cue status', { cue: 'partial' }],
    ['bad speech status', { speech: 'bogus' }],
    ['free-text reason', { speech: 'ok', reason: 'user said hello' }],
    ['overlong playback id', { speech: 'ok', playbackId: 'x'.repeat(129) }],
    ['negative generation', { speech: 'ok', generation: -1 }],
    ['fractional generation', { speech: 'ok', generation: 1.2 }],
  ])('rejects %s', (_name, bad) => {
    expect(
      buildDebugPlaybackStatusFrame(activeState(), NOW, bad as unknown as typeof input)
    ).toBeNull();
  });

  it('accepts a 128-char playback id and omits empty optional fields', () => {
    const f = buildDebugPlaybackStatusFrame(activeState(), NOW, {
      speech: 'ok',
      playbackId: 'x'.repeat(128),
    });
    expect(f).toEqual({
      v: 1,
      type: 'debug.playback.status',
      epoch: 7,
      playback_id: 'x'.repeat(128),
      speech_playback: 'ok',
    });
  });

  it('accepts every closed browser playback reason and rejects ack-only/unknown reasons', () => {
    for (const reason of DEBUG_PLAYBACK_REASONS) {
      expect(
        buildDebugPlaybackStatusFrame(activeState(), NOW, {
          playbackId: 'pb-r',
          speech: reason === 'interrupted' ? 'interrupted' : 'failed',
          reason,
        })
      ).toMatchObject({ reason });
    }
    for (const rejected of ['client_interrupted', 'playback_error', 'client_cancelled', 'other']) {
      expect(
        buildDebugPlaybackStatusFrame(activeState(), NOW, {
          playbackId: 'pb-r',
          speech: 'interrupted',
          reason: rejected as unknown as typeof input.reason,
        })
      ).toBeNull();
    }
  });

  it('emits only explicitly supplied cue or speech outcomes without filling sibling unavailable', () => {
    const cueOnly = buildDebugPlaybackStatusFrame(activeState(), NOW, {
      playbackId: 'pb-c',
      cue: 'ok',
    });
    expect(cueOnly).toEqual({
      v: 1,
      type: 'debug.playback.status',
      epoch: 7,
      playback_id: 'pb-c',
      cue_playback: 'ok',
    });
    expect(cueOnly).not.toHaveProperty('speech_playback');

    const speechOnly = buildDebugPlaybackStatusFrame(activeState(), NOW, {
      playbackId: 'pb-s',
      speech: 'interrupted',
      reason: 'interrupted',
    });
    expect(speechOnly).toEqual({
      v: 1,
      type: 'debug.playback.status',
      epoch: 7,
      playback_id: 'pb-s',
      speech_playback: 'interrupted',
      reason: 'interrupted',
    });
    expect(speechOnly).not.toHaveProperty('cue_playback');
  });
});

describe('HTTP boundary', () => {
  it('decodes the nested error envelope only', () => {
    expect(
      decodeDebugHttpError({ error: { code: 'experiment_disabled', message: 'gate closed' } })
    ).toEqual({ code: 'experiment_disabled', message: 'gate closed' });
    expect(decodeDebugHttpError({ code: 'forbidden', message: 'flat' })).toBeNull();
    expect(decodeDebugHttpError({ error: 'forbidden' })).toBeNull();
    expect(decodeDebugHttpError({ error: { code: '', message: 'x' } })).toBeNull();
    expect(decodeDebugHttpError({ error: { code: 'x' } })).toBeNull();
    expect(decodeDebugHttpError(null)).toBeNull();
  });

  it('interprets revoked status as stopped without standing loss, preserving the HTTP reason', () => {
    const v = interpretDebugHttpStatus({
      active: false,
      stopped_at: '2026-12-23T05:03:00Z',
      stop_reason: 'revoked',
    });
    expect(v).toEqual({
      ok: true,
      value: {
        active: false,
        stop: { state: 'stopped', cause: 'revoked', standingLost: false },
        httpStopReason: 'revoked',
      },
    });
  });

  it('handles active, never-started, user_stop and malformed statuses', () => {
    expect(interpretDebugHttpStatus({ active: true, stop_reason: null })).toMatchObject({
      ok: true,
      value: { active: true, stop: null },
    });
    expect(interpretDebugHttpStatus({ active: false, stop_reason: null })).toMatchObject({
      ok: true,
      value: { active: false, stop: null, httpStopReason: null },
    });
    expect(interpretDebugHttpStatus({ active: false, stop_reason: 'user_stop' })).toMatchObject({
      value: { httpStopReason: 'user_stop', stop: { cause: 'user_stop' } },
    });
    expect(interpretDebugHttpStatus({ active: false, stop_reason: 'mystery' })).toMatchObject({
      value: { httpStopReason: null, stop: { cause: 'unknown' } },
    });
    expect(interpretDebugHttpStatus({ active: 'yes' }).ok).toBe(false);
    expect(interpretDebugHttpStatus(null).ok).toBe(false);
  });
});
