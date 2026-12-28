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
 * Synthetic HTTP-boundary fixtures for the debug transcript lease
 * (`ptone/scion#12597`, S2a). Drives the existing controller with content-free
 * payloads; no capture is enabled, no network, no microphone.
 */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { resetServerFlagStateForTests } from '../utils/feature-flags.js';
import {
  VoiceDebugTranscriptController,
  resetVoiceDebugTranscriptControllerForTests,
} from './voice-debug-transcript-controller.js';
import { interpretDebugHttpStatus } from './voice-debug-transcript-contract.js';

const ACTIVE = {
  active: true,
  log_session_id: 'dbg_aaaa',
  started_at: '2026-12-23T05:00:00Z',
  capture_expires_at: '2026-12-23T05:15:00Z',
  expires_at: '2026-12-23T06:00:00Z',
  stopped_at: null,
  stop_reason: null,
  entry_count: 0,
  storage_cap_reached: false,
  capture_window_label: 'Capture stops automatically after the shown time.',
  retention_window_label: 'Entries are deleted from the Hub at the shown time.',
};
const REVOKED = {
  ...ACTIVE,
  active: false,
  stopped_at: '2026-12-23T05:03:00Z',
  stop_reason: 'revoked',
};
const NEVER_STARTED = {
  active: false,
  log_session_id: null,
  started_at: null,
  capture_expires_at: null,
  expires_at: null,
  stopped_at: null,
  stop_reason: null,
  entry_count: 0,
  storage_cap_reached: false,
};

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}
function errorBody(code: string, message: string): unknown {
  return { error: { code, message } };
}

describe('debug transcript HTTP fixtures (S2a)', () => {
  let nowMs: number;
  let fetchMock: ReturnType<typeof vi.fn<(url: unknown, init?: RequestInit) => Promise<Response>>>;
  const controllers: VoiceDebugTranscriptController[] = [];

  beforeEach(() => {
    vi.useFakeTimers();
    nowMs = Date.parse('2026-12-23T05:01:00Z');
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    while (controllers.length > 0) controllers.pop()!.dispose();
    resetVoiceDebugTranscriptControllerForTests();
    vi.unstubAllGlobals();
    vi.useRealTimers();
  });

  function create(): VoiceDebugTranscriptController {
    const ctrl = new VoiceDebugTranscriptController({
      now: () => nowMs,
      createChannel: () => null,
    });
    controllers.push(ctrl);
    return ctrl;
  }
  /** Routes by URL suffix; each route returns a fresh Response per call. */
  function route(table: Record<string, () => Response>): void {
    fetchMock.mockImplementation((url: unknown) => {
      const u = String(url);
      const key = Object.keys(table).find((k) => u.endsWith(k));
      if (!key) throw new Error(`unrouted ${u}`);
      return Promise.resolve(table[key]());
    });
  }
  const urls = (): string[] => fetchMock.mock.calls.map((c) => String(c[0]));
  const startCalls = (): string[] => urls().filter((u) => u.endsWith('/start'));

  it('fixtures satisfy the contract interpreter', () => {
    expect(interpretDebugHttpStatus(ACTIVE)).toMatchObject({ ok: true, value: { active: true } });
    expect(interpretDebugHttpStatus(REVOKED)).toMatchObject({
      value: { active: false, stop: { cause: 'revoked', standingLost: false } },
    });
    expect(interpretDebugHttpStatus(NEVER_STARTED)).toMatchObject({
      value: { active: false, stop: null },
    });
  });

  it('start posts exactly {} as JSON with no-store and Stop does the same', async () => {
    const ctrl = create();
    fetchMock
      .mockResolvedValueOnce(json(ACTIVE))
      .mockResolvedValueOnce(json({ ...ACTIVE, active: false, stop_reason: 'user_stop' }));
    expect(await ctrl.startLog()).toBe(true);
    await ctrl.stopLog();
    for (const call of fetchMock.mock.calls) {
      const init = call[1] as RequestInit;
      expect(init.method).toBe('POST');
      expect(init.body).toBe('{}');
      expect(init.cache).toBe('no-store');
      expect(new Headers(init.headers).get('Content-Type')).toBe('application/json');
    }
    expect(urls()[0]).toMatch(/\/start$/);
    expect(urls()[1]).toMatch(/\/stop$/);
  });

  it('a mounted panel never auto-starts: inactive status issues zero /start calls', async () => {
    const ctrl = create();
    fetchMock.mockResolvedValue(json(NEVER_STARTED));
    ctrl.onVoicePageMounted();
    await vi.advanceTimersByTimeAsync(1000);
    expect(ctrl.getState().status.active).toBe(false);
    expect(ctrl.canReportPlaybackStatus()).toBe(false);
    expect(startCalls()).toHaveLength(0);
  });

  it('revoked status fences reporting immediately and reconnect never POSTs /start', async () => {
    const ctrl = create();
    route({ '/status': () => json(NEVER_STARTED), '/start': () => json(ACTIVE) });
    ctrl.onVoicePageMounted();
    await vi.advanceTimersByTimeAsync(10);
    expect(await ctrl.startLog()).toBe(true);
    expect(ctrl.canReportPlaybackStatus()).toBe(true);

    route({ '/status': () => json(REVOKED) });
    await ctrl.fetchStatus();
    expect(ctrl.getState().status.active).toBe(false);
    expect(ctrl.getState().status.stop_reason).toBe('revoked');
    expect(ctrl.canReportPlaybackStatus()).toBe(false);

    ctrl.onVoiceConnectionStateChanged('disconnected');
    ctrl.onVoiceConnectionStateChanged('connected');
    await vi.advanceTimersByTimeAsync(1000);
    expect(ctrl.canReportPlaybackStatus()).toBe(false);
    expect(startCalls()).toHaveLength(1); // only the explicit Start above
  });

  it('after revocation only an explicit Start yields a new lease', async () => {
    const ctrl = create();
    ctrl.onVoicePageMounted();
    fetchMock.mockResolvedValueOnce(json(REVOKED));
    await ctrl.fetchStatus();
    // Gate recovers; status still inactive.
    fetchMock.mockResolvedValueOnce(json(NEVER_STARTED));
    await ctrl.fetchStatus();
    expect(ctrl.getState().status.active).toBe(false);
    expect(startCalls()).toHaveLength(0);

    fetchMock.mockResolvedValueOnce(json({ ...ACTIVE, log_session_id: 'dbg_bbbb' }));
    expect(await ctrl.startLog()).toBe(true);
    expect(ctrl.getState().status.log_session_id).toBe('dbg_bbbb');
    expect(startCalls()).toHaveLength(1);
  });

  it('a stale GET that returns active cannot regress a later inactive result', async () => {
    const ctrl = create();
    ctrl.onVoicePageMounted();
    let releaseStale!: (r: Response) => void;
    fetchMock.mockReturnValueOnce(new Promise<Response>((r) => (releaseStale = r)));
    const stale = ctrl.fetchStatus();
    fetchMock.mockResolvedValueOnce(json(REVOKED));
    await ctrl.fetchStatus();
    releaseStale(json(ACTIVE));
    await stale;
    expect(ctrl.getState().status.active).toBe(false);
    expect(ctrl.canReportPlaybackStatus()).toBe(false);
  });

  it('hidden visibility alone neither starts nor stops an existing lease nor extends deadlines', async () => {
    const ctrl = create();
    route({ '/status': () => json(NEVER_STARTED), '/start': () => json(ACTIVE) });
    ctrl.onVoicePageMounted();
    await vi.advanceTimersByTimeAsync(10);
    expect(await ctrl.startLog()).toBe(true);
    const before = ctrl.getState().status;
    const calls = fetchMock.mock.calls.length;

    Object.defineProperty(document, 'visibilityState', { configurable: true, value: 'hidden' });
    document.dispatchEvent(new Event('visibilitychange'));
    await vi.advanceTimersByTimeAsync(1000);

    expect(fetchMock.mock.calls.length).toBe(calls);
    expect(ctrl.getState().lifecycle).toBe('active');
    expect(ctrl.canReportPlaybackStatus()).toBe(true);
    expect(ctrl.getState().status.capture_expires_at).toBe(before.capture_expires_at);
    expect(ctrl.getState().status.expires_at).toBe(before.expires_at);

    Object.defineProperty(document, 'visibilityState', { configurable: true, value: 'visible' });
    document.dispatchEvent(new Event('visibilitychange'));
    expect(startCalls()).toHaveLength(1);
  });

  it('pagehide still stops and wipes with no automatic restart', async () => {
    const ctrl = create();
    route({ '/status': () => json(NEVER_STARTED), '/start': () => json(ACTIVE) });
    ctrl.onVoicePageMounted();
    await vi.advanceTimersByTimeAsync(10);
    await ctrl.startLog();
    route({
      '/status': () => json({ ...ACTIVE, active: false, stop_reason: 'user_stop' }),
      '/stop': () => json({ ...ACTIVE, active: false, stop_reason: 'user_stop' }),
    });
    window.dispatchEvent(new Event('pagehide'));
    await vi.advanceTimersByTimeAsync(1000);
    expect(urls().some((u) => u.endsWith('/stop'))).toBe(true);
    expect(ctrl.getState().entries).toHaveLength(0);
    expect(ctrl.canReportPlaybackStatus()).toBe(false);
    ctrl.onVoicePageMounted();
    await vi.advanceTimersByTimeAsync(1000);
    expect(startCalls()).toHaveLength(1);
  });

  it.each([
    [404, 'experiment_disabled', 'expired'],
    [403, 'forbidden', 'account_teardown'],
    [401, 'unauthorized', 'account_teardown'],
  ] as const)('status %i (%s) wipes as %s with no retry loop', async (status, code, cleared) => {
    const ctrl = create();
    fetchMock.mockResolvedValue(json(errorBody(code, 'nope'), status));
    await ctrl.fetchStatus();
    await vi.advanceTimersByTimeAsync(60_000);
    expect(ctrl.getState().clearedReason).toBe(cleared);
    expect(ctrl.getState().lifecycle).toBe('inactive');
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it('active:false 200 is not treated as a cleared/expired wipe', async () => {
    const ctrl = create();
    fetchMock.mockResolvedValueOnce(json(NEVER_STARTED));
    await ctrl.fetchStatus();
    expect(ctrl.getState().clearedReason).toBeNull();
  });

  it.each([
    [415, 'unsupported_media_type'],
    [409, 'session_limit_reached'],
    [503, 'capture_unavailable'],
  ] as const)('start error %i (%s) leaves the lease inactive', async (status, code) => {
    const ctrl = create();
    fetchMock.mockResolvedValueOnce(json(errorBody(code, 'detail'), status));
    expect(await ctrl.startLog()).toBe(false);
    expect(ctrl.getState().lifecycle).toBe('inactive');
    expect(ctrl.getState().status.active).toBe(false);
    expect(ctrl.canReportPlaybackStatus()).toBe(false);
  });
});
