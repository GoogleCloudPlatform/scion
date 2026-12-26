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

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  ACTIVE_HEARTBEAT_MS,
  AWAY_HEARTBEAT_MS,
  HIDDEN_GRACE_MS,
  IDLE_TIMEOUT_MS,
  POINTERMOVE_THROTTLE_MS,
  PRESENCE_VISIBILITY_CHANGED_EVENT,
  PresenceController,
  getLocalPresenceState,
  onLocalPresenceChange,
  resetPresenceControllerForTests,
  startPresenceController,
  teardownPresenceController,
  type LocalPresenceState,
  type PresenceBroadcastChannel,
  type PresenceConnectionSource,
} from './presence-controller.js';
import { dispatchTeardown, setActivePresenceClientId } from '../utils/auth.js';
import { resetSSEIdentityForTest } from './sse-client.js';

/** In-memory BroadcastChannel bus linking multiple simulated tabs in one browser. */
class FakeBroadcastBus {
  private readonly channels = new Set<FakeBroadcastChannel>();

  createChannel = (_name: string): PresenceBroadcastChannel => {
    const ch = new FakeBroadcastChannel(this);
    this.channels.add(ch);
    return ch;
  };

  deliver(sender: FakeBroadcastChannel, data: unknown): void {
    for (const ch of [...this.channels]) {
      if (ch === sender || ch.closed) continue;
      ch.emit(data);
    }
  }

  remove(ch: FakeBroadcastChannel): void {
    this.channels.delete(ch);
  }
}

class FakeBroadcastChannel implements PresenceBroadcastChannel {
  closed = false;
  private readonly listeners = new Set<(event: MessageEvent) => void>();

  constructor(private readonly bus: FakeBroadcastBus) {}

  postMessage(message: unknown): void {
    if (this.closed) return;
    this.bus.deliver(this, structuredClone(message));
  }

  close(): void {
    this.closed = true;
    this.listeners.clear();
    this.bus.remove(this);
  }

  addEventListener(_type: 'message', listener: (event: MessageEvent) => void): void {
    this.listeners.add(listener);
  }

  removeEventListener(_type: 'message', listener: (event: MessageEvent) => void): void {
    this.listeners.delete(listener);
  }

  emit(data: unknown): void {
    const event = { data } as MessageEvent;
    for (const listener of [...this.listeners]) {
      listener(event);
    }
  }
}

/** Minimal fake Document + Window pair for isolating multi-tab tests. */
function createFakeEnv(initialVisibility: DocumentVisibilityState = 'visible'): {
  doc: Document;
  win: Window;
  setVisibility: (next: DocumentVisibilityState) => void;
} {
  const docTarget = new EventTarget();
  const winTarget = new EventTarget();
  let visibilityState: DocumentVisibilityState = initialVisibility;

  Object.defineProperty(docTarget, 'visibilityState', {
    get: () => visibilityState,
    configurable: true,
  });

  const setVisibility = (next: DocumentVisibilityState): void => {
    visibilityState = next;
    docTarget.dispatchEvent(new Event('visibilitychange'));
  };

  return {
    doc: docTarget as unknown as Document,
    win: winTarget as unknown as Window,
    setVisibility,
  };
}

class FakeConnectionSource extends EventTarget implements PresenceConnectionSource {
  emit(event: 'connected' | 'disconnected'): void {
    this.dispatchEvent(new Event(event));
  }
}

function jsonResponse(body: unknown, status = 200, headers?: Record<string, string>): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json', ...headers },
  });
}

describe('PresenceController', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-12-26T12:00:00Z'));
    resetPresenceControllerForTests();
    resetSSEIdentityForTest();
    setActivePresenceClientId(null);
    // Ensure Live (voice mode) is disabled throughout all presence tests.
    window.__SCION_FEATURES__ = {
      'hub.user_presence': true,
      'hub.voice_mode': false,
    };
  });

  afterEach(() => {
    resetPresenceControllerForTests();
    setActivePresenceClientId(null);
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it('passive reads and subscriptions never start tracking or send heartbeats (Live disabled)', () => {
    const fetchSpy = vi.fn();
    vi.stubGlobal('fetch', fetchSpy);

    const observed: LocalPresenceState[] = [];
    const unsub = onLocalPresenceChange((s) => observed.push(s));

    expect(getLocalPresenceState()).toBe('unknown');

    window.dispatchEvent(new Event('pointerdown'));
    vi.advanceTimersByTime(ACTIVE_HEARTBEAT_MS * 2);

    expect(getLocalPresenceState()).toBe('unknown');
    expect(observed).toEqual([]);
    expect(fetchSpy).not.toHaveBeenCalled();

    unsub();
  });

  it('transitions visible tab active -> away at 5m idle timeout and returns to active on interaction', async () => {
    const env = createFakeEnv('visible');
    const bus = new FakeBroadcastBus();
    const conn = new FakeConnectionSource();
    const upsertCalls: Array<{
      path: string;
      body: Record<string, unknown>;
      headers: HeadersInit | undefined;
    }> = [];
    const upsertFetch = vi.fn((path: string, init: RequestInit) => {
      upsertCalls.push({
        path,
        body: JSON.parse(typeof init.body === 'string' ? init.body : '') as Record<string, unknown>,
        headers: init.headers,
      });
      return Promise.resolve(jsonResponse({ state: 'active' }));
    });

    let monoMs = 1000;
    const observed: LocalPresenceState[] = [];
    const unsub = onLocalPresenceChange((s) => observed.push(s));

    startPresenceController({
      accountId: 'user-a',
      clientId: 'browser-1',
      tabId: 'tab-1',
      doc: env.doc,
      win: env.win,
      createBroadcastChannel: bus.createChannel,
      connectionSource: conn,
      upsertFetch,
      perfNow: () => monoMs,
      random: () => 0.5, // zero jitter
    });

    await vi.advanceTimersByTimeAsync(0);
    expect(getLocalPresenceState()).toBe('active');
    expect(observed).toEqual(['active']);
    expect(upsertCalls).toHaveLength(1);
    expect(upsertCalls[0]).toEqual({
      path: '/api/v1/presence',
      body: { clientId: 'browser-1', state: 'active' },
      headers: { 'Content-Type': 'application/json' },
    });
    // Closed-set body keys only (no raw activity/URL metadata).
    expect(Object.keys(upsertCalls[0].body).sort()).toEqual(['clientId', 'state']);

    // Still active just before 5m (4m 59s); heartbeats run every 60s.
    monoMs += IDLE_TIMEOUT_MS - 1000;
    await vi.advanceTimersByTimeAsync(IDLE_TIMEOUT_MS - 1000);
    expect(getLocalPresenceState()).toBe('active');

    // Cross the 5m threshold -> transitions to away immediately.
    monoMs += 1000;
    await vi.advanceTimersByTimeAsync(1000);
    expect(getLocalPresenceState()).toBe('away');
    expect(observed).toEqual(['active', 'away']);
    expect(upsertCalls[upsertCalls.length - 1].body).toEqual({
      clientId: 'browser-1',
      state: 'away',
    });

    // Local interaction (keydown) immediately returns away -> active.
    env.win.dispatchEvent(new Event('keydown'));
    await vi.advanceTimersByTimeAsync(0);
    expect(getLocalPresenceState()).toBe('active');
    expect(observed).toEqual(['active', 'away', 'active']);
    expect(upsertCalls[upsertCalls.length - 1].body).toEqual({
      clientId: 'browser-1',
      state: 'active',
    });

    unsub();
  });

  it('throttles pointermove interactions to 10s so cursor jitter does not churn idle timers', async () => {
    const env = createFakeEnv('visible');
    const bus = new FakeBroadcastBus();
    const upsertFetch = vi.fn(() => Promise.resolve(jsonResponse({ state: 'active' })));

    let monoMs = 0;
    const ctrl = new PresenceController({
      accountId: 'user-a',
      clientId: 'browser-1',
      tabId: 'tab-1',
      doc: env.doc,
      win: env.win,
      createBroadcastChannel: bus.createChannel,
      connectionSource: null,
      upsertFetch,
      perfNow: () => monoMs,
      random: () => 0.5,
    });
    ctrl.start();
    await vi.advanceTimersByTimeAsync(0);

    // First pointermove at t=0 sets lastPointermoveAt=0.
    env.win.dispatchEvent(new Event('pointermove'));

    // Advance 5s (inside 10s throttle window) and fire pointermove -> ignored.
    monoMs += 5000;
    await vi.advanceTimersByTimeAsync(5000);
    env.win.dispatchEvent(new Event('pointermove'));

    // Advance remaining 4m55s (total 5m from t=0) -> should transition to away
    // because the throttled pointermove at t=5s did NOT reset lastInteractionAt.
    monoMs += IDLE_TIMEOUT_MS - 5000;
    await vi.advanceTimersByTimeAsync(IDLE_TIMEOUT_MS - 5000);
    expect(ctrl.getLocalState()).toBe('away');

    // Now pointermove after >= 10s since last sampled pointermove transitions back to active.
    monoMs += POINTERMOVE_THROTTLE_MS;
    await vi.advanceTimersByTimeAsync(POINTERMOVE_THROTTLE_MS);
    env.win.dispatchEvent(new Event('pointermove'));
    await vi.advanceTimersByTimeAsync(0);
    expect(ctrl.getLocalState()).toBe('active');

    ctrl.stop();
  });

  it('applies 15s hidden-tab grace without flapping on brief hide/show', async () => {
    const env = createFakeEnv('visible');
    const bus = new FakeBroadcastBus();
    const sentStates: string[] = [];
    const upsertFetch = vi.fn((_path: string, init: RequestInit) => {
      const body = JSON.parse(typeof init.body === 'string' ? init.body : '') as { state: string };
      sentStates.push(body.state);
      return Promise.resolve(jsonResponse({ state: body.state }));
    });

    let monoMs = 1000;
    const ctrl = new PresenceController({
      accountId: 'user-a',
      clientId: 'browser-1',
      tabId: 'tab-1',
      doc: env.doc,
      win: env.win,
      createBroadcastChannel: bus.createChannel,
      connectionSource: null,
      upsertFetch,
      perfNow: () => monoMs,
      random: () => 0.5,
    });
    ctrl.start();
    await vi.advanceTimersByTimeAsync(0);
    expect(sentStates).toEqual(['active']);

    // Hide for 10s (< 15s grace) then return to visible -> stays active, zero extra POST.
    env.setVisibility('hidden');
    monoMs += 10_000;
    await vi.advanceTimersByTimeAsync(10_000);
    expect(ctrl.getLocalState()).toBe('active');
    env.setVisibility('visible');
    monoMs += 10_000;
    await vi.advanceTimersByTimeAsync(10_000);
    expect(ctrl.getLocalState()).toBe('active');
    expect(sentStates).toEqual(['active']);

    // Hide for full 15s -> transitions active -> away.
    env.setVisibility('hidden');
    monoMs += HIDDEN_GRACE_MS;
    await vi.advanceTimersByTimeAsync(HIDDEN_GRACE_MS);
    expect(ctrl.getLocalState()).toBe('away');
    expect(sentStates).toEqual(['active', 'away']);

    ctrl.stop();
  });

  it('heartbeats at 60s (active) and 120s (away) with +/-10% jitter', async () => {
    const env = createFakeEnv('visible');
    const bus = new FakeBroadcastBus();
    const upsertFetch = vi.fn(() => Promise.resolve(jsonResponse({ state: 'active' })));

    let monoMs = 0;
    const ctrl = new PresenceController({
      accountId: 'user-a',
      clientId: 'browser-1',
      tabId: 'tab-1',
      doc: env.doc,
      win: env.win,
      createBroadcastChannel: bus.createChannel,
      connectionSource: null,
      upsertFetch,
      perfNow: () => monoMs,
      random: () => 0, // -10% jitter => 54s active, 108s away
    });
    ctrl.start();
    await vi.advanceTimersByTimeAsync(0);
    expect(upsertFetch).toHaveBeenCalledTimes(1);

    // 54s (-10% of 60s) fires next active heartbeat.
    monoMs += Math.round(ACTIVE_HEARTBEAT_MS * 0.9);
    await vi.advanceTimersByTimeAsync(Math.round(ACTIVE_HEARTBEAT_MS * 0.9));
    expect(upsertFetch).toHaveBeenCalledTimes(2);

    // Transition to away via hidden grace.
    env.setVisibility('hidden');
    monoMs += HIDDEN_GRACE_MS;
    await vi.advanceTimersByTimeAsync(HIDDEN_GRACE_MS);
    expect(upsertFetch).toHaveBeenCalledTimes(3);

    // 107s is before -10% of 120s (108s) -> no heartbeat yet.
    const awayDelay = Math.round(AWAY_HEARTBEAT_MS * 0.9);
    monoMs += awayDelay - 1000;
    await vi.advanceTimersByTimeAsync(awayDelay - 1000);
    expect(upsertFetch).toHaveBeenCalledTimes(3);

    // At 108s -> away heartbeat fires.
    monoMs += 1000;
    await vi.advanceTimersByTimeAsync(1000);
    expect(upsertFetch).toHaveBeenCalledTimes(4);

    ctrl.stop();
  });

  it('merges same-account tabs via BroadcastChannel, elects one leader, and sends offline only on last tab close', async () => {
    const bus = new FakeBroadcastBus();
    const env1 = createFakeEnv('visible');
    const env2 = createFakeEnv('visible');
    const otherAcctEnv = createFakeEnv('visible');

    const sentTab1: Array<{ clientId: string; state: string }> = [];
    const sentTab2: Array<{ clientId: string; state: string }> = [];
    const offlineTab1 = vi.fn(() => Promise.resolve(jsonResponse({ state: 'offline' })));
    const offlineTab2 = vi.fn(() => Promise.resolve(jsonResponse({ state: 'offline' })));

    let monoMs = 1000;
    const tab1 = new PresenceController({
      accountId: 'user-a',
      clientId: 'browser-shared',
      tabId: 'tab-a', // lowest tabId -> leader
      doc: env1.doc,
      win: env1.win,
      createBroadcastChannel: bus.createChannel,
      connectionSource: null,
      upsertFetch: vi.fn((_p, init) => {
        sentTab1.push(
          JSON.parse(typeof init.body === 'string' ? init.body : '') as {
            clientId: string;
            state: string;
          }
        );
        return Promise.resolve(jsonResponse({ state: 'active' }));
      }),
      offlineFetch: offlineTab1,
      perfNow: () => monoMs,
      random: () => 0.5,
    });

    const tab2 = new PresenceController({
      accountId: 'user-a',
      clientId: 'browser-shared',
      tabId: 'tab-b', // non-leader
      doc: env2.doc,
      win: env2.win,
      createBroadcastChannel: bus.createChannel,
      connectionSource: null,
      upsertFetch: vi.fn((_p, init) => {
        sentTab2.push(
          JSON.parse(typeof init.body === 'string' ? init.body : '') as {
            clientId: string;
            state: string;
          }
        );
        return Promise.resolve(jsonResponse({ state: 'active' }));
      }),
      offlineFetch: offlineTab2,
      perfNow: () => monoMs,
      random: () => 0.5,
    });

    // Different-account tab on the same BroadcastChannel must be ignored.
    const otherAcct = new PresenceController({
      accountId: 'user-other',
      clientId: 'browser-other',
      tabId: 'tab-0', // even lower tabId, but different accountId!
      doc: otherAcctEnv.doc,
      win: otherAcctEnv.win,
      createBroadcastChannel: bus.createChannel,
      connectionSource: null,
      upsertFetch: vi.fn(() => Promise.resolve(jsonResponse({ state: 'active' }))),
      perfNow: () => monoMs,
      random: () => 0.5,
    });

    tab1.start();
    tab2.start();
    otherAcct.start();
    await vi.advanceTimersByTimeAsync(0);

    // Tab 1 hides for >15s while Tab 2 remains visible & active.
    // Merged browser state MUST stay 'active' with zero server 'away' transition!
    env1.setVisibility('hidden');
    monoMs += HIDDEN_GRACE_MS + 1000;
    await vi.advanceTimersByTimeAsync(HIDDEN_GRACE_MS + 1000);
    expect(tab1.getLocalState()).toBe('active');
    expect(tab2.getLocalState()).toBe('active');
    expect(sentTab1.every((c) => c.state === 'active')).toBe(true);

    // Periodic heartbeat runs only on leader (tab1), not non-leader (tab2).
    const tab1Before = sentTab1.length;
    const tab2Before = sentTab2.length;
    monoMs += ACTIVE_HEARTBEAT_MS;
    await vi.advanceTimersByTimeAsync(ACTIVE_HEARTBEAT_MS);
    expect(sentTab1.length).toBe(tab1Before + 1);
    expect(sentTab2.length).toBe(tab2Before);

    // Close Tab 2 while Tab 1 (hidden/away) is still open:
    // Tab 2 must NOT send /api/v1/presence/offline; Tab 1 transitions to 'away'.
    env2.win.dispatchEvent(new Event('pagehide'));
    await vi.advanceTimersByTimeAsync(0);
    expect(offlineTab2).not.toHaveBeenCalled();
    expect(tab1.getLocalState()).toBe('away');
    expect(sentTab1[sentTab1.length - 1]).toEqual({
      clientId: 'browser-shared',
      state: 'away',
    });

    // Close Tab 1 (last open same-account tab) -> sends keepalive JSON offline POST.
    env1.win.dispatchEvent(new Event('pagehide'));
    await vi.advanceTimersByTimeAsync(0);
    expect(offlineTab1).toHaveBeenCalledTimes(1);
    expect(offlineTab1).toHaveBeenCalledWith('/api/v1/presence/offline', {
      method: 'POST',
      keepalive: true,
      credentials: 'include',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ clientId: 'browser-shared' }),
    });

    otherAcct.stop();
  });

  it('falls back to tab-local clientId when BroadcastChannel is unavailable', async () => {
    const env = createFakeEnv('visible');
    const upsertFetch = vi.fn(() => Promise.resolve(jsonResponse({ state: 'active' })));
    const offlineFetch = vi.fn(() => Promise.resolve(jsonResponse({ state: 'offline' })));

    const ctrl = new PresenceController({
      accountId: 'user-a',
      tabId: 'tab-fallback-1',
      doc: env.doc,
      win: env.win,
      createBroadcastChannel: () => null,
      connectionSource: null,
      upsertFetch,
      offlineFetch,
      random: () => 0.5,
    });
    ctrl.start();
    await vi.advanceTimersByTimeAsync(0);

    expect(ctrl.getClientId()).toBe('tab-fallback-1');
    expect(upsertFetch).toHaveBeenCalledWith(
      '/api/v1/presence',
      expect.objectContaining({
        body: JSON.stringify({ clientId: 'tab-fallback-1', state: 'active' }),
      })
    );

    env.win.dispatchEvent(new Event('pagehide'));
    await vi.advanceTimersByTimeAsync(0);
    expect(offlineFetch).toHaveBeenCalledWith(
      '/api/v1/presence/offline',
      expect.objectContaining({
        keepalive: true,
        body: JSON.stringify({ clientId: 'tab-fallback-1' }),
      })
    );
  });

  it('does not tear down presence or send offline on beforeunload', async () => {
    const env = createFakeEnv('visible');
    const upsertFetch = vi.fn(() => Promise.resolve(jsonResponse({ state: 'active' })));
    const offlineFetch = vi.fn(() => Promise.resolve(jsonResponse({ state: 'offline' })));

    let monoMs = 1000;
    startPresenceController({
      accountId: 'user-a',
      clientId: 'browser-1',
      tabId: 'tab-1',
      doc: env.doc,
      win: env.win,
      createBroadcastChannel: () => null,
      connectionSource: null,
      upsertFetch,
      offlineFetch,
      perfNow: () => monoMs,
      random: () => 0.5,
    });
    await vi.advanceTimersByTimeAsync(0);
    expect(getLocalPresenceState()).toBe('active');
    expect(upsertFetch).toHaveBeenCalledTimes(1);

    // Cancelled beforeunload must leave tracking, state, and heartbeats intact.
    env.win.dispatchEvent(new Event('beforeunload'));
    await vi.advanceTimersByTimeAsync(0);
    expect(offlineFetch).not.toHaveBeenCalled();
    expect(getLocalPresenceState()).toBe('active');

    monoMs += ACTIVE_HEARTBEAT_MS;
    await vi.advanceTimersByTimeAsync(ACTIVE_HEARTBEAT_MS);
    expect(upsertFetch).toHaveBeenCalledTimes(2);
    expect(getLocalPresenceState()).toBe('active');
  });

  it('restores active tracking and re-syncs cleanly after bfcache pagehide + pageshow', async () => {
    const env = createFakeEnv('visible');
    const observed: LocalPresenceState[] = [];
    const unsub = onLocalPresenceChange((s) => observed.push(s));

    const upsertFetch = vi.fn(() => Promise.resolve(jsonResponse({ state: 'active' })));
    const offlineFetch = vi.fn(() => Promise.resolve(jsonResponse({ state: 'offline' })));

    let monoMs = 1000;
    startPresenceController({
      accountId: 'user-a',
      clientId: 'browser-1',
      tabId: 'tab-1',
      doc: env.doc,
      win: env.win,
      createBroadcastChannel: () => null,
      connectionSource: null,
      upsertFetch,
      offlineFetch,
      perfNow: () => monoMs,
      random: () => 0.5,
    });
    await vi.advanceTimersByTimeAsync(0);
    expect(getLocalPresenceState()).toBe('active');
    expect(upsertFetch).toHaveBeenCalledTimes(1);

    // Enter bfcache: sends offline, stops heartbeats, invalidates local state.
    const pagehide = new Event('pagehide') as PageTransitionEvent;
    Object.defineProperty(pagehide, 'persisted', { value: true });
    env.win.dispatchEvent(pagehide);
    await vi.advanceTimersByTimeAsync(0);

    expect(offlineFetch).toHaveBeenCalledTimes(1);
    expect(getLocalPresenceState()).toBe('unknown');

    // No heartbeats while frozen in bfcache.
    monoMs += ACTIVE_HEARTBEAT_MS * 2;
    await vi.advanceTimersByTimeAsync(ACTIVE_HEARTBEAT_MS * 2);
    expect(upsertFetch).toHaveBeenCalledTimes(1);

    // Restore from bfcache: restarts tracking, restores active state, resyncs immediately.
    const pageshow = new Event('pageshow') as PageTransitionEvent;
    Object.defineProperty(pageshow, 'persisted', { value: true });
    env.win.dispatchEvent(pageshow);
    await vi.advanceTimersByTimeAsync(0);

    expect(getLocalPresenceState()).toBe('active');
    expect(upsertFetch).toHaveBeenCalledTimes(2);
    expect(observed).toEqual(['active', 'unknown', 'active']);

    // Heartbeats and idle timeout continue working normally after restore.
    monoMs += ACTIVE_HEARTBEAT_MS;
    await vi.advanceTimersByTimeAsync(ACTIVE_HEARTBEAT_MS);
    expect(upsertFetch).toHaveBeenCalledTimes(3);

    monoMs += IDLE_TIMEOUT_MS - ACTIVE_HEARTBEAT_MS;
    await vi.advanceTimersByTimeAsync(IDLE_TIMEOUT_MS - ACTIVE_HEARTBEAT_MS);
    expect(getLocalPresenceState()).toBe('away');

    env.win.dispatchEvent(new Event('pointerdown'));
    await vi.advanceTimersByTimeAsync(0);
    expect(getLocalPresenceState()).toBe('active');

    unsub();
  });

  it('keeps local-browser state isolated from cross-device Hub aggregate (active desktop + idle phone)', async () => {
    const phoneEnv = createFakeEnv('hidden');
    const observed: LocalPresenceState[] = [];
    const unsub = onLocalPresenceChange((s) => observed.push(s));

    // Hub returns aggregate "active" because user's desktop is active elsewhere.
    const upsertFetch = vi.fn(() => Promise.resolve(jsonResponse({ state: 'active' })));

    startPresenceController({
      accountId: 'user-a',
      clientId: 'phone-client',
      tabId: 'phone-tab',
      doc: phoneEnv.doc,
      win: phoneEnv.win,
      createBroadcastChannel: () => null,
      connectionSource: null,
      upsertFetch,
      random: () => 0.5,
    });

    await vi.advanceTimersByTimeAsync(0);
    // Phone reported 'away' and its local hook MUST stay 'away', never 'active'.
    expect(upsertFetch).toHaveBeenCalledWith(
      '/api/v1/presence',
      expect.objectContaining({
        body: JSON.stringify({ clientId: 'phone-client', state: 'away' }),
      })
    );
    expect(getLocalPresenceState()).toBe('away');
    expect(observed).toEqual(['away']);

    unsub();
  });

  it('stops heartbeating and invalidates to disabled on server opt-out (200 { state: "disabled" }) and resumes on visibility event', async () => {
    const env = createFakeEnv('visible');
    const bus = new FakeBroadcastBus();
    const observed: LocalPresenceState[] = [];
    const unsub = onLocalPresenceChange((s) => observed.push(s));

    let serverDisabled = true;
    const upsertFetch = vi.fn(() =>
      Promise.resolve(jsonResponse({ state: serverDisabled ? 'disabled' : 'active' }))
    );

    startPresenceController({
      accountId: 'user-a',
      clientId: 'browser-1',
      tabId: 'tab-1',
      doc: env.doc,
      win: env.win,
      createBroadcastChannel: bus.createChannel,
      connectionSource: null,
      upsertFetch,
      random: () => 0.5,
    });

    await vi.advanceTimersByTimeAsync(0);
    expect(getLocalPresenceState()).toBe('disabled');
    expect(observed).toEqual(['active', 'disabled']);
    expect(upsertFetch).toHaveBeenCalledTimes(1);

    // No further heartbeats while disabled.
    await vi.advanceTimersByTimeAsync(ACTIVE_HEARTBEAT_MS * 3);
    expect(upsertFetch).toHaveBeenCalledTimes(1);

    // User re-enables presence in Profile Settings -> resumes immediately.
    serverDisabled = false;
    env.win.dispatchEvent(
      new CustomEvent(PRESENCE_VISIBILITY_CHANGED_EVENT, {
        detail: { visibility: 'shared_projects' },
      })
    );
    await vi.advanceTimersByTimeAsync(0);
    expect(getLocalPresenceState()).toBe('active');
    expect(upsertFetch).toHaveBeenCalledTimes(2);

    // Switching back to hidden stops immediately.
    env.win.dispatchEvent(
      new CustomEvent(PRESENCE_VISIBILITY_CHANGED_EVENT, {
        detail: { visibility: 'hidden' },
      })
    );
    await vi.advanceTimersByTimeAsync(0);
    expect(getLocalPresenceState()).toBe('disabled');

    unsub();
  });

  it('invalidates stale active state on ACCOUNT_TEARDOWN_EVENT and broadcasts logout to sibling tabs', async () => {
    const bus = new FakeBroadcastBus();
    const env1 = createFakeEnv('visible');
    const env2 = createFakeEnv('visible');
    const upsert1 = vi.fn(() => Promise.resolve(jsonResponse({ state: 'active' })));
    const upsert2 = vi.fn(() => Promise.resolve(jsonResponse({ state: 'active' })));

    const observed1: LocalPresenceState[] = [];
    const observed2: LocalPresenceState[] = [];

    const unsub1 = onLocalPresenceChange((s) => observed1.push(s));
    startPresenceController({
      accountId: 'user-a',
      clientId: 'browser-1',
      tabId: 'tab-a',
      doc: env1.doc,
      win: window, // real window so dispatchTeardown('logout') hits it
      createBroadcastChannel: bus.createChannel,
      connectionSource: null,
      upsertFetch: upsert1,
      random: () => 0.5,
    });

    const sibling = new PresenceController({
      accountId: 'user-a',
      clientId: 'browser-1',
      tabId: 'tab-b',
      doc: env2.doc,
      win: env2.win,
      createBroadcastChannel: bus.createChannel,
      connectionSource: null,
      upsertFetch: upsert2,
      random: () => 0.5,
    });
    const unsub2 = sibling.onLocalStateChange((s) => observed2.push(s));
    sibling.start();

    await vi.advanceTimersByTimeAsync(0);
    expect(getLocalPresenceState()).toBe('active');
    expect(sibling.getLocalState()).toBe('active');

    dispatchTeardown('logout');
    await vi.advanceTimersByTimeAsync(0);

    expect(getLocalPresenceState()).toBe('unknown');
    expect(sibling.getLocalState()).toBe('unknown');
    expect(observed1).toEqual(['active', 'unknown']);
    expect(observed2).toEqual(['active', 'unknown']);

    // Neither tab sends any more heartbeats after teardown.
    const count1 = upsert1.mock.calls.length;
    const count2 = upsert2.mock.calls.length;
    await vi.advanceTimersByTimeAsync(ACTIVE_HEARTBEAT_MS * 2);
    expect(upsert1).toHaveBeenCalledTimes(count1);
    expect(upsert2).toHaveBeenCalledTimes(count2);

    unsub1();
    unsub2();
  });

  it('invalidates to unknown on disconnect and resyncs on online, SSE reconnect, and ResumeRefresh', async () => {
    const env = createFakeEnv('visible');
    const conn = new FakeConnectionSource();
    const observed: LocalPresenceState[] = [];
    const unsub = onLocalPresenceChange((s) => observed.push(s));

    let failNetwork = false;
    const upsertFetch = vi.fn(() => {
      if (failNetwork) return Promise.reject(new Error('offline'));
      return Promise.resolve(jsonResponse({ state: 'active' }));
    });

    let monoMs = 1000;
    startPresenceController({
      accountId: 'user-a',
      clientId: 'browser-1',
      tabId: 'tab-1',
      doc: env.doc,
      win: env.win,
      createBroadcastChannel: () => null,
      connectionSource: conn,
      upsertFetch,
      perfNow: () => monoMs,
      random: () => 0.5,
    });

    await vi.advanceTimersByTimeAsync(0);
    expect(getLocalPresenceState()).toBe('active');
    expect(upsertFetch).toHaveBeenCalledTimes(1);

    // SSE disconnect invalidates stale 'active' -> 'unknown'.
    conn.emit('disconnected');
    expect(getLocalPresenceState()).toBe('unknown');

    // SSE reconnect resyncs immediately -> 'active' + upsert.
    conn.emit('connected');
    await vi.advanceTimersByTimeAsync(0);
    expect(getLocalPresenceState()).toBe('active');
    expect(upsertFetch).toHaveBeenCalledTimes(2);

    // Window offline event invalidates -> 'unknown'; online event resyncs.
    env.win.dispatchEvent(new Event('offline'));
    expect(getLocalPresenceState()).toBe('unknown');
    env.win.dispatchEvent(new Event('online'));
    await vi.advanceTimersByTimeAsync(0);
    expect(getLocalPresenceState()).toBe('active');
    expect(upsertFetch).toHaveBeenCalledTimes(3);

    // Network fetch error invalidates -> 'unknown'.
    failNetwork = true;
    monoMs += ACTIVE_HEARTBEAT_MS;
    await vi.advanceTimersByTimeAsync(ACTIVE_HEARTBEAT_MS);
    expect(getLocalPresenceState()).toBe('unknown');

    // ResumeRefresh (bfcache pageshow persisted) resyncs once network is back.
    failNetwork = false;
    const pageshow = new Event('pageshow') as PageTransitionEvent;
    Object.defineProperty(pageshow, 'persisted', { value: true });
    env.win.dispatchEvent(pageshow);
    await vi.advanceTimersByTimeAsync(0);
    expect(getLocalPresenceState()).toBe('active');
    expect(upsertFetch).toHaveBeenCalledTimes(5);

    expect(observed).toEqual([
      'active',
      'unknown',
      'active',
      'unknown',
      'active',
      'unknown',
      'active',
    ]);

    teardownPresenceController('account_teardown');
    unsub();
  });

  it('stops and invalidates on 404 (experiment disabled) and respects 429 Retry-After', async () => {
    const env = createFakeEnv('visible');
    const upsertFetch = vi
      .fn()
      .mockResolvedValueOnce(
        jsonResponse({ error: { code: 'rate_limited' } }, 429, { 'Retry-After': '15' })
      )
      .mockResolvedValueOnce(jsonResponse({ error: { code: 'experiment_disabled' } }, 404));

    const ctrl = new PresenceController({
      accountId: 'user-a',
      clientId: 'browser-1',
      tabId: 'tab-1',
      doc: env.doc,
      win: env.win,
      createBroadcastChannel: () => null,
      connectionSource: null,
      upsertFetch,
      random: () => 0.5,
    });
    ctrl.start();
    await vi.advanceTimersByTimeAsync(0);
    expect(upsertFetch).toHaveBeenCalledTimes(1);

    // Respects 15s Retry-After instead of 60s.
    await vi.advanceTimersByTimeAsync(15_000);
    expect(upsertFetch).toHaveBeenCalledTimes(2);
    expect(ctrl.getLocalState()).toBe('unknown');

    // After 404, no further heartbeats are scheduled.
    await vi.advanceTimersByTimeAsync(ACTIVE_HEARTBEAT_MS * 2);
    expect(upsertFetch).toHaveBeenCalledTimes(2);

    ctrl.stop();
  });

  it('invalidates to unknown on a transient fetch error and automatically recovers on the next heartbeat retry', async () => {
    const env = createFakeEnv('visible');
    const observed: LocalPresenceState[] = [];
    const unsub = onLocalPresenceChange((s) => observed.push(s));

    const upsertFetch = vi
      .fn()
      .mockResolvedValueOnce(jsonResponse({ state: 'active' }))
      .mockRejectedValueOnce(new Error('transient proxy reset'))
      .mockResolvedValueOnce(jsonResponse({ state: 'active' }));

    let monoMs = 1000;
    startPresenceController({
      accountId: 'user-a',
      clientId: 'browser-1',
      tabId: 'tab-1',
      doc: env.doc,
      win: env.win,
      createBroadcastChannel: () => null,
      connectionSource: null,
      upsertFetch,
      perfNow: () => monoMs,
      random: () => 0.5,
    });
    await vi.advanceTimersByTimeAsync(0);
    expect(getLocalPresenceState()).toBe('active');
    expect(upsertFetch).toHaveBeenCalledTimes(1);

    // Next heartbeat fails transiently -> immediately invalidates to 'unknown'.
    monoMs += ACTIVE_HEARTBEAT_MS;
    await vi.advanceTimersByTimeAsync(ACTIVE_HEARTBEAT_MS);
    expect(upsertFetch).toHaveBeenCalledTimes(2);
    expect(getLocalPresenceState()).toBe('unknown');

    // Without any online/SSE/pageshow event, the scheduled retry recovers automatically.
    monoMs += ACTIVE_HEARTBEAT_MS;
    await vi.advanceTimersByTimeAsync(ACTIVE_HEARTBEAT_MS);
    expect(upsertFetch).toHaveBeenCalledTimes(3);
    expect(getLocalPresenceState()).toBe('active');
    expect(observed).toEqual(['active', 'unknown', 'active']);

    teardownPresenceController('account_teardown');
    unsub();
  });
});
