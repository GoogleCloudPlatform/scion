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
 * Decode-error fence fixtures for the debug transcript lease
 * (`ptone/scion#12597`, S2b). All payloads are synthetic and content-free.
 */

import { afterEach, describe, expect, it, vi } from 'vitest';
import { DebugTranscriptWire, onDebugLeaseFenced } from './voice-debug-transcript-wire.js';

const NOW = Date.parse('2026-12-23T05:05:00Z');
const CUTOFF = '2026-12-23T05:15:00Z';
const EXPIRES = '2026-12-23T06:00:00Z';

const valid = (over: Record<string, unknown> = {}): Record<string, unknown> => ({
  v: 1,
  type: 'debug.transcript.state',
  epoch: 7,
  active: true,
  capture_expires_at: CUTOFF,
  expires_at: EXPIRES,
  ...over,
});

function activeWire(): DebugTranscriptWire {
  const w = new DebugTranscriptWire();
  w.markExplicitStart();
  expect(w.onFrame(valid())).toEqual({ kind: 'applied', active: true });
  expect(w.isAuthorized(NOW)).toBe(true); // positive control
  return w;
}

const malformed: Array<[string, unknown]> = [
  ['F1 active+stop_reason', valid({ stop_reason: 'user_stopped' })],
  ['F2 active+standing_revoked', valid({ stop_reason: 'standing_revoked' })],
  ['F3 missing capture_expires_at', valid({ capture_expires_at: undefined })],
  ['F4 null capture_expires_at', valid({ capture_expires_at: null })],
  ['F5 empty capture_expires_at', valid({ capture_expires_at: '' })],
  ['F6 not-a-date', valid({ capture_expires_at: 'not-a-date' })],
  ['F7 calendar-invalid', valid({ capture_expires_at: '2027-02-29T00:00:00Z' })],
  ['F8 hour 24', valid({ capture_expires_at: '2026-12-23T24:00:00Z' })],
  ['F9 no zone', valid({ capture_expires_at: '2026-12-23T05:15:00' })],
  ['F10 numeric', valid({ capture_expires_at: 1798000000 })],
  ['F11 bad expires_at', valid({ expires_at: 'garbage' })],
  ['F12 active string', valid({ active: 'true' })],
  ['F13 active missing', valid({ active: undefined })],
  ['F14a epoch 0', valid({ epoch: 0 })],
  ['F14b epoch -1', valid({ epoch: -1 })],
  ['F14c epoch 1.5', valid({ epoch: 1.5 })],
  ['F14d epoch string', valid({ epoch: '7' })],
  ['F14e epoch NaN', valid({ epoch: NaN })],
  ['F14f epoch 2**53', valid({ epoch: 2 ** 53 })],
  ['F15 inactive unknown reason', valid({ active: false, stop_reason: 'made_up' })],
  ['F16a v2', valid({ v: 2 })],
  ['F16b v missing', valid({ v: undefined })],
  ['F17 wrong type', valid({ type: 'debug.transcript.stat' })],
  ['F18a null', null],
  ['F18b array', []],
  ['F18c string', 'x'],
  ['F18d number', 42],
];

describe('DebugTranscriptWire decode-error fence on an active lease', () => {
  for (const [name, frame] of malformed) {
    it(`${name} fences immediately`, () => {
      const w = activeWire();
      let result: ReturnType<DebugTranscriptWire['onFrame']> | undefined;
      expect(() => {
        result = w.onFrame(frame);
      }).not.toThrow();
      expect(result).toEqual({ kind: 'fenced' });
      const s = w.getState();
      expect(s.active).toBe(false);
      expect(s.captureExpiresAt).toBeNull();
      expect(s.stop?.standingLost).toBe(false);
      expect(w.isAuthorized(NOW)).toBe(false);
      expect(w.isAuthorized(NOW - 3_600_000)).toBe(false);
      expect(w.buildPlaybackStatus(NOW, { cue: 'ok' })).toBeNull();
      // A later valid active frame stays ignored until an explicit Start.
      for (const epoch of [7, 8]) {
        expect(w.onFrame(valid({ epoch }))).toEqual({
          kind: 'ignored',
          reason: 'restart_requires_user_start',
        });
        expect(w.isAuthorized(NOW)).toBe(false);
      }
      w.markExplicitStart();
      expect(w.onFrame(valid({ epoch: 8 }))).toEqual({ kind: 'applied', active: true });
    });
  }

  it('F19 extra owner fields on a valid frame are not an error', () => {
    const w = activeWire();
    expect(w.onFrame(valid({ owner: 'x', user_id: 'y' }))).toEqual({
      kind: 'applied',
      active: true,
    });
    expect(w.isAuthorized(NOW)).toBe(true);
  });

  it('F20 an older epoch is ignored as stale and does not fence', () => {
    const w = activeWire();
    expect(w.onFrame(valid({ epoch: 6 }))).toEqual({ kind: 'ignored', reason: 'stale_epoch' });
    expect(w.isAuthorized(NOW)).toBe(true);
  });

  it('FS1 malformed while already awaiting an explicit Start stays fenced', () => {
    const w = new DebugTranscriptWire();
    w.onFrame(valid({ active: false }));
    expect(w.onFrame({ v: 1 })).toEqual({ kind: 'fenced' });
    expect(w.getState().awaitingExplicitStart).toBe(true);
    expect(w.getState().active).toBe(false);
  });

  it('FS2 malformed cancels a pending Start', () => {
    const w = new DebugTranscriptWire();
    w.markExplicitStart();
    w.onFrame('x');
    expect(w.getState().explicitStartPending).toBe(false);
    expect(w.onFrame(valid())).toEqual({
      kind: 'ignored',
      reason: 'restart_requires_user_start',
    });
  });

  it('FS3 malformed after the cutoff passed still fences without error', () => {
    const w = activeWire();
    const late = Date.parse(CUTOFF) + 1000;
    expect(w.isAuthorized(late)).toBe(false);
    expect(w.onFrame(valid({ stop_reason: 'user_stopped' }))).toEqual({ kind: 'fenced' });
    expect(w.getState().active).toBe(false);
  });

  it('FS4 malformed, inactive, then active at a newer epoch without Start stays fenced', () => {
    const w = activeWire();
    w.onFrame('x');
    expect(w.onFrame(valid({ active: false }))).toEqual({ kind: 'applied', active: false });
    expect(w.onFrame(valid({ epoch: 8 })).kind).toBe('ignored');
    expect(w.isAuthorized(NOW)).toBe(false);
  });

  it('FS5 a new session drops authorization but keeps the awaiting-Start fence', () => {
    const w = activeWire();
    w.onFrame('x');
    w.resetForNewSession();
    expect(w.getState().sessionEpoch).toBe(0);
    expect(w.getState().active).toBe(false);
    expect(w.onFrame(valid({ epoch: 1 })).kind).toBe('ignored');
    // A never-fenced wire is not forced to await a Start by a reset.
    const fresh = new DebugTranscriptWire();
    fresh.resetForNewSession();
    expect(fresh.onFrame(valid({ epoch: 1 }))).toEqual({ kind: 'applied', active: true });
  });

  it('FS6 sentinels in a malformed frame never reach state, console or storage', () => {
    const spies = (['log', 'warn', 'error', 'info', 'debug'] as const).map((m) =>
      vi.spyOn(console, m).mockImplementation(() => undefined)
    );
    const w = activeWire();
    w.onFrame(
      valid({ stop_reason: 'SENTINEL-DO-NOT-LEAK', extra: 'SENTINEL-DO-NOT-LEAK', epoch: 7 })
    );
    expect(JSON.stringify(w.getState())).not.toContain('SENTINEL');
    for (const s of spies) expect(s).not.toHaveBeenCalled();
    expect(localStorage.length).toBe(0);
    expect(sessionStorage.length).toBe(0);
    spies.forEach((s) => s.mockRestore());
  });

  it('the fence is synchronous and notifies listeners within onFrame', () => {
    const w = activeWire();
    const seen: boolean[] = [];
    const off = onDebugLeaseFenced(() => seen.push(w.getState().active));
    w.onFrame({ v: 1, type: 'debug.transcript.state', epoch: 7, active: 'nope' });
    off();
    expect(seen).toEqual([false]);
  });

  it('a throwing fence listener cannot undo the fence', () => {
    const w = activeWire();
    const off = onDebugLeaseFenced(() => {
      throw new Error('boom');
    });
    expect(() => w.onFrame(null)).not.toThrow();
    off();
    expect(w.getState().active).toBe(false);
  });
});

afterEach(() => {
  vi.restoreAllMocks();
});

describe('DebugTranscriptWire epoch and Start binding', () => {
  it('ignores valid frames for a non-current ready epoch without changing state', () => {
    const w = activeWire();
    const before = w.getState();
    expect(w.onFrame(valid({ epoch: 9 }), 7)).toEqual({
      kind: 'ignored',
      reason: 'epoch_mismatch',
    });
    expect(w.onFrame(valid({ epoch: 9, active: false }), 7)).toEqual({
      kind: 'ignored',
      reason: 'epoch_mismatch',
    });
    expect(w.getState()).toBe(before);
    expect(w.onFrame(valid({ active: 'x' }), 7)).toEqual({ kind: 'fenced' });
  });

  it('applies an active frame that raced ahead of Start only once Start is marked', () => {
    const w = new DebugTranscriptWire();
    w.onFrame(valid({ active: false }));
    expect(w.onFrame(valid({ epoch: 8 })).kind).toBe('ignored');
    expect(w.isAuthorized(NOW)).toBe(false);
    w.markExplicitStart();
    expect(w.isAuthorized(NOW)).toBe(true);
  });

  it('drops a deferred active frame on fence or new session', () => {
    for (const drop of [
      (w: DebugTranscriptWire) => w.fence(),
      (w: DebugTranscriptWire) => w.resetForNewSession(),
    ]) {
      const w = new DebugTranscriptWire();
      w.onFrame(valid({ active: false }));
      w.onFrame(valid({ epoch: 8 }));
      drop(w);
      w.markExplicitStart();
      expect(w.isAuthorized(NOW)).toBe(false);
    }
  });
});
