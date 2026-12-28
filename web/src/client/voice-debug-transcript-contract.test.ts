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
    expect(active).toMatchObject({ active: true, lastEpoch: 7, stop: null });
    const revoked = reduceDebugTranscriptState(active, frame(REVOKED_RAW));
    expect(revoked.applied).toBe(true);
    expect(revoked.state).toMatchObject({
      active: false,
      lastEpoch: 8,
      awaitingExplicitStart: true,
      stop: { state: 'stopped', cause: 'revoked', standingLost: true },
    });
  });

  it('ignores a stale older-epoch active frame after revocation', () => {
    const revoked = reduceDebugTranscriptState(activeState(), frame(REVOKED_RAW)).state;
    const stale = reduceDebugTranscriptState(revoked, frame(ACTIVE_RAW));
    expect(stale).toMatchObject({ applied: false, ignored: 'stale_epoch' });
    expect(stale.state.active).toBe(false);
    // Equal epoch is a replay, also ignored.
    expect(reduceDebugTranscriptState(revoked, frame(REVOKED_RAW)).ignored).toBe('stale_epoch');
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
