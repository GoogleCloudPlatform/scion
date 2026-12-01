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

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';

const { apiFetch } = vi.hoisted(() => ({ apiFetch: vi.fn() }));
vi.mock('./api.js', () => ({ apiFetch }));

import {
  SharedJsonLoad,
  chatDMsLoad,
  chatSpacesLoad,
  fetchChatDMsWithRetry,
  parseRetryAfterMs,
} from './chat-list-cache.js';

/** A fetcher whose calls resolve only when the test says so. */
function deferredFetcher(): {
  fetchOnce: () => Promise<{ n: number } | null>;
  calls: number;
  resolve: (index: number, value: { n: number } | null) => void;
  reject: (index: number) => void;
} {
  const pending: Array<{
    resolve: (v: { n: number } | null) => void;
    reject: (e: Error) => void;
  }> = [];
  const state = {
    calls: 0,
    fetchOnce: () => {
      state.calls++;
      return new Promise<{ n: number } | null>((resolve, reject) => {
        pending.push({ resolve, reject });
      });
    },
    resolve: (index: number, value: { n: number } | null) => pending[index].resolve(value),
    reject: (index: number) => pending[index].reject(new Error('offline')),
  };
  return state;
}

describe('SharedJsonLoad', () => {
  let now = 1_000;
  const clock = (): number => now;

  beforeEach(() => {
    now = 1_000;
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it('shares one in-flight request between initial loads', async () => {
    const f = deferredFetcher();
    const load = new SharedJsonLoad(f.fetchOnce, clock);

    const a = load.load({ maxAgeMs: 5_000 });
    const b = load.load({ maxAgeMs: 5_000 });
    expect(f.calls).toBe(1);

    f.resolve(0, { n: 1 });
    expect(await a).toEqual({ n: 1 });
    expect(await b).toBe(await a);
  });

  it('reuses a completed result while it is young enough, then fetches again', async () => {
    const f = deferredFetcher();
    const load = new SharedJsonLoad(f.fetchOnce, clock);
    const first = load.load({ maxAgeMs: 5_000 });
    f.resolve(0, { n: 1 });
    await first;

    now += 5_000;
    expect(await load.load({ maxAgeMs: 5_000 })).toEqual({ n: 1 });
    expect(f.calls).toBe(1);

    now += 1;
    const later = load.load({ maxAgeMs: 5_000 });
    expect(f.calls).toBe(2);
    f.resolve(1, { n: 2 });
    expect(await later).toEqual({ n: 2 });
  });

  it('a refresh always starts a new request, even with one in flight', async () => {
    const f = deferredFetcher();
    const load = new SharedJsonLoad(f.fetchOnce, clock);

    const initial = load.load({ maxAgeMs: 5_000 });
    // Something changed after the first request went out: it may predate
    // the change, so the refresh must not join it.
    const refresh = load.load();
    expect(f.calls).toBe(2);

    f.resolve(0, { n: 1 });
    f.resolve(1, { n: 2 });
    expect(await initial).toEqual({ n: 1 });
    expect(await refresh).toEqual({ n: 2 });
  });

  it('a later initial load joins the refresh rather than the older request', async () => {
    const f = deferredFetcher();
    const load = new SharedJsonLoad(f.fetchOnce, clock);

    void load.load({ maxAgeMs: 5_000 });
    const refresh = load.load();
    const joiner = load.load({ maxAgeMs: 5_000 });
    expect(f.calls).toBe(2);

    f.resolve(0, { n: 1 });
    f.resolve(1, { n: 2 });
    expect(await joiner).toBe(await refresh);
  });

  it('does not cache a failure, so the next caller retries', async () => {
    const f = deferredFetcher();
    const load = new SharedJsonLoad(f.fetchOnce, clock);

    const failed = load.load({ maxAgeMs: 5_000 });
    f.resolve(0, null);
    expect(await failed).toBeNull();

    const retry = load.load({ maxAgeMs: 5_000 });
    expect(f.calls).toBe(2);
    f.resolve(1, { n: 1 });
    expect(await retry).toEqual({ n: 1 });
  });

  it('turns a thrown fetch into null for every caller sharing it', async () => {
    const f = deferredFetcher();
    const load = new SharedJsonLoad(f.fetchOnce, clock);

    const a = load.load({ maxAgeMs: 5_000 });
    const b = load.load({ maxAgeMs: 5_000 });
    f.reject(0);
    expect(await a).toBeNull();
    expect(await b).toBeNull();
  });

  it('a late failure of a superseded request does not drop the newer result', async () => {
    const f = deferredFetcher();
    const load = new SharedJsonLoad(f.fetchOnce, clock);

    const old = load.load({ maxAgeMs: 5_000 });
    const fresh = load.load();
    f.resolve(1, { n: 2 });
    await fresh;
    f.resolve(0, null);
    await old;

    expect(await load.load({ maxAgeMs: 5_000 })).toEqual({ n: 2 });
    expect(f.calls).toBe(2);
  });

  it('startedAfter shares only a request that started after the event', async () => {
    const f = deferredFetcher();
    const load = new SharedJsonLoad(f.fetchOnce, clock);

    void load.load(); // sent before the event
    const eventAt = now;
    // Same tick as the event: it may have been sent before it.
    expect(f.calls).toBe(1);
    void load.load({ startedAfter: eventAt });
    expect(f.calls).toBe(2);

    // A request another owner sent after the event is shared.
    now += 1;
    const ownerRefresh = load.load();
    const shared = load.load({ startedAfter: eventAt });
    expect(f.calls).toBe(3);
    f.resolve(2, { n: 3 });
    expect(await shared).toBe(await ownerRefresh);
  });

  it('startedAfter shares a completed request too, however old the event', async () => {
    const f = deferredFetcher();
    const load = new SharedJsonLoad(f.fetchOnce, clock);
    const eventAt = now;
    now += 1;
    const first = load.load();
    f.resolve(0, { n: 1 });
    await first;

    now += 60_000;
    expect(await load.load({ startedAfter: eventAt })).toEqual({ n: 1 });
    expect(f.calls).toBe(1);
  });

  it('invalidate makes the next initial load fetch', async () => {
    const f = deferredFetcher();
    const load = new SharedJsonLoad(f.fetchOnce, clock);
    const first = load.load({ maxAgeMs: 5_000 });
    f.resolve(0, { n: 1 });
    await first;

    load.invalidate();
    void load.load({ maxAgeMs: 5_000 });
    expect(f.calls).toBe(2);
  });

  it('singleFlight keeps at most one request in flight and collapses concurrent refreshes into one trailing fetch', async () => {
    const f = deferredFetcher();
    const load = new SharedJsonLoad(f.fetchOnce, clock, { singleFlight: true });

    const first = load.load();
    expect(f.calls).toBe(1);

    // Burst of event-driven refreshes while the first request is still in flight:
    // none starts concurrently; all share one queued trailing follow-up.
    const r1 = load.load({ startedAfter: now });
    const r2 = load.load({ startedAfter: now + 1 });
    const r3 = load.load({ singleFlight: true });
    expect(f.calls).toBe(1);
    expect(r2).toBe(r1);
    expect(r3).toBe(r1);

    // Settling the first triggers exactly one trailing request.
    f.resolve(0, { n: 1 });
    expect(await first).toEqual({ n: 1 });
    // Flush microtasks so the trailing fetch starts.
    await Promise.resolve();
    expect(f.calls).toBe(2);

    f.resolve(1, { n: 2 });
    expect(await r1).toEqual({ n: 2 });
    expect(await r2).toEqual({ n: 2 });
    expect(await r3).toEqual({ n: 2 });
  });

  it('defers loads requested during a cooldown until expiry and resolves them with the deferred fetch', async () => {
    vi.useFakeTimers();
    const f = deferredFetcher();
    const load = new SharedJsonLoad(f.fetchOnce, () => Date.now(), { singleFlight: true });

    load.setCooldown(1_000);
    const eventAt = Date.now();
    const p1 = load.load({ startedAfter: eventAt });
    const p2 = load.load({ maxAgeMs: 5_000 });
    expect(p2).toBe(p1);
    expect(f.calls).toBe(0);

    await vi.advanceTimersByTimeAsync(999);
    expect(f.calls).toBe(0);

    // At cooldown expiry, exactly one fetch fires and resolves all waiting callers.
    await vi.advanceTimersByTimeAsync(1);
    expect(f.calls).toBe(1);
    f.resolve(0, { n: 7 });
    expect(await p1).toEqual({ n: 7 });
    expect(await p2).toEqual({ n: 7 });
  });

  it('defers a queued single-flight trailing load when the in-flight request triggers a cooldown', async () => {
    vi.useFakeTimers();
    const f = deferredFetcher();
    const load = new SharedJsonLoad(f.fetchOnce, () => Date.now(), { singleFlight: true });

    const first = load.load();
    expect(f.calls).toBe(1);

    // Queue a trailing load while the first request is in flight.
    const trailing = load.load({ startedAfter: Date.now() });
    expect(f.calls).toBe(1);

    // The in-flight request triggers a 429 cooldown and resolves null.
    load.setCooldown(1_000);
    f.resolve(0, null);
    await Promise.resolve();
    await Promise.resolve();

    // Neither the initial request nor the trailing load may fire inside the cooldown.
    await vi.advanceTimersByTimeAsync(999);
    expect(f.calls).toBe(1);

    // At cooldown expiry, exactly one deferred fetch runs and resolves both callers.
    await vi.advanceTimersByTimeAsync(1);
    expect(f.calls).toBe(2);
    f.resolve(1, { n: 9 });
    expect(await first).toEqual({ n: 9 });
    expect(await trailing).toEqual({ n: 9 });
  });

  it('trailing single-flight load defers instead of fetching inside an active cooldown after a non-429 completion', async () => {
    vi.useFakeTimers();
    const f = deferredFetcher();
    const load = new SharedJsonLoad(f.fetchOnce, () => Date.now(), { singleFlight: true });

    const first = load.load();
    const trailing = load.load({ startedAfter: Date.now() });

    // Cooldown set externally (e.g. from a direct ?archived= 429) while first is in flight.
    load.setCooldown(1_000);
    f.resolve(0, { n: 1 });
    expect(await first).toEqual({ n: 1 });

    // Trailing load must not fetch inside the cooldown.
    await vi.advanceTimersByTimeAsync(999);
    expect(f.calls).toBe(1);

    // Fires once when cooldown expires.
    await vi.advanceTimersByTimeAsync(1);
    expect(f.calls).toBe(2);
    f.resolve(1, { n: 2 });
    expect(await trailing).toEqual({ n: 2 });
  });

  it('invalidate clears cached data while preserving an active cooldown', async () => {
    vi.useFakeTimers();
    const f = deferredFetcher();
    const load = new SharedJsonLoad(f.fetchOnce, () => Date.now(), { singleFlight: true });

    load.setCooldown(1_000);
    load.invalidate();

    const pending = load.load({ maxAgeMs: 5_000 });
    expect(f.calls).toBe(0);

    await vi.advanceTimersByTimeAsync(1_000);
    expect(f.calls).toBe(1);
    f.resolve(0, { n: 4 });
    expect(await pending).toEqual({ n: 4 });
  });
});

describe('parseRetryAfterMs', () => {
  it('parses integer seconds, HTTP dates, and clamps to [1s, 60s]', () => {
    expect(parseRetryAfterMs(null)).toBe(2_000);
    expect(parseRetryAfterMs('5')).toBe(5_000);
    expect(parseRetryAfterMs('0')).toBe(1_000);
    expect(parseRetryAfterMs('300')).toBe(60_000);
    const now = Date.UTC(2026, 0, 1, 0, 0, 0);
    const fiveSecLater = new Date(now + 5_000).toUTCString();
    expect(parseRetryAfterMs(fiveSecLater, now)).toBe(5_000);
    expect(parseRetryAfterMs('not-a-date', now)).toBe(2_000);
  });
});

describe('page-wide chat list loads', () => {
  beforeEach(() => {
    apiFetch.mockReset();
    chatSpacesLoad.reset();
    chatDMsLoad.reset();
  });

  afterEach(() => {
    chatSpacesLoad.reset();
    chatDMsLoad.reset();
    vi.useRealTimers();
  });

  it('read their endpoints and hand every caller the parsed body', async () => {
    apiFetch.mockImplementation((url: string) =>
      Promise.resolve(
        new Response(JSON.stringify(url.endsWith('/dms') ? { dms: [1] } : { spaces: [2] }), {
          status: 200,
        })
      )
    );

    const [spacesA, spacesB, dms] = await Promise.all([
      chatSpacesLoad.load({ maxAgeMs: 5_000 }),
      chatSpacesLoad.load({ maxAgeMs: 5_000 }),
      chatDMsLoad.load({ maxAgeMs: 5_000 }),
    ]);

    expect(spacesA).toEqual({ spaces: [2] });
    expect(spacesB).toBe(spacesA);
    expect(dms).toEqual({ dms: [1] });
    expect(apiFetch.mock.calls.map((c) => c[0])).toEqual([
      '/api/v1/chat/spaces',
      '/api/v1/chat/dms',
    ]);
  });

  it('resolve null for a non-OK response', async () => {
    apiFetch.mockResolvedValue(new Response('{}', { status: 503 }));
    expect(await chatSpacesLoad.load()).toBeNull();
  });

  it('chatDMsLoad defers one retry after 429 Retry-After and resolves callers with the recovered body', async () => {
    vi.useFakeTimers();
    apiFetch
      .mockResolvedValueOnce(new Response('{}', { status: 429, headers: { 'Retry-After': '1' } }))
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ dms: [{ peerId: 'p1' }] }), { status: 200 })
      );

    const first = chatDMsLoad.load();
    await Promise.resolve();
    await Promise.resolve();
    expect(apiFetch).toHaveBeenCalledTimes(1);

    // Caller arriving during cooldown shares the single deferred retry.
    const duringCooldown = chatDMsLoad.load({ startedAfter: performance.now() });
    await vi.advanceTimersByTimeAsync(999);
    expect(apiFetch).toHaveBeenCalledTimes(1);

    await vi.advanceTimersByTimeAsync(1);
    expect(apiFetch).toHaveBeenCalledTimes(2);
    expect(await first).toEqual({ dms: [{ peerId: 'p1' }] });
    expect(await duringCooldown).toEqual({ dms: [{ peerId: 'p1' }] });
  });

  it('chatDMsLoad bounds persistent 429s to at most one fetch per cooldown window without looping', async () => {
    vi.useFakeTimers();
    apiFetch.mockImplementation(() =>
      Promise.resolve(new Response('{}', { status: 429, headers: { 'Retry-After': '5' } }))
    );

    const first = chatDMsLoad.load();
    await Promise.resolve();
    await Promise.resolve();
    expect(apiFetch).toHaveBeenCalledTimes(1);

    // Multiple callers during the first 5s cooldown trigger zero extra fetches.
    const second = chatDMsLoad.load();
    const third = chatDMsLoad.load({ maxAgeMs: 5_000 });
    await vi.advanceTimersByTimeAsync(4_999);
    expect(apiFetch).toHaveBeenCalledTimes(1);

    // At 5s, exactly one deferred retry runs, gets 429, and resolves null without looping.
    await vi.advanceTimersByTimeAsync(1);
    expect(apiFetch).toHaveBeenCalledTimes(2);
    expect(await first).toBeNull();
    expect(await second).toBeNull();
    expect(await third).toBeNull();

    // Advancing much further with no new callers causes zero additional fetches.
    await vi.advanceTimersByTimeAsync(60_000);
    expect(apiFetch).toHaveBeenCalledTimes(2);
  });

  it('fetchChatDMsWithRetry retries once on 429 and propagates cooldown to chatDMsLoad', async () => {
    vi.useFakeTimers();
    apiFetch
      .mockResolvedValueOnce(new Response('{}', { status: 429, headers: { 'Retry-After': '1' } }))
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ dms: [{ conversationKey: 'dm:1' }] }), { status: 200 })
      );

    const pending = fetchChatDMsWithRetry('/api/v1/chat/dms?archived=include');
    await Promise.resolve();
    await Promise.resolve();
    expect(apiFetch).toHaveBeenCalledTimes(1);

    // Cooldown was propagated to chatDMsLoad, so a background load waits too.
    const bg = chatDMsLoad.load({ maxAgeMs: 5_000 });
    await vi.advanceTimersByTimeAsync(999);
    expect(apiFetch).toHaveBeenCalledTimes(1);

    await vi.advanceTimersByTimeAsync(1);
    const res = await pending;
    expect(res.status).toBe(200);
    expect(await res.json()).toEqual({ dms: [{ conversationKey: 'dm:1' }] });
    await bg;
  });

  it('fetchChatDMsWithRetry does not loop on persistent 429', async () => {
    vi.useFakeTimers();
    apiFetch.mockImplementation(() =>
      Promise.resolve(new Response('{}', { status: 429, headers: { 'Retry-After': '1' } }))
    );

    const pending = fetchChatDMsWithRetry('/api/v1/chat/dms?archived=only');
    await vi.advanceTimersByTimeAsync(1_000);
    const res = await pending;
    expect(res.status).toBe(429);
    expect(apiFetch).toHaveBeenCalledTimes(2);
  });
});
