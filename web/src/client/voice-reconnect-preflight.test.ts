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

import { describe, expect, it, vi } from 'vitest';
import {
  RECONNECT_PREFLIGHT_COPY,
  createReconnectPreflight,
  type FetchAuthMe,
} from './voice-reconnect-preflight.js';

const json = (body: unknown, status = 200): Response =>
  new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });

function deferred(): { promise: Promise<Response>; resolve: (r: Response) => void } {
  let resolve!: (r: Response) => void;
  const promise = new Promise<Response>((r) => (resolve = r));
  return { promise, resolve };
}

describe('createReconnectPreflight', () => {
  it('allows exactly one handshake for a matching user', async () => {
    const fetchAuthMe = vi.fn<FetchAuthMe>().mockResolvedValue(json({ id: 'u1', email: 'a@b' }));
    const result = await createReconnectPreflight(fetchAuthMe).run('u1');
    expect(result.ok).toBe(true);
    if (!result.ok) return;
    expect(result.consumeHandshake()).toBe(true);
    expect(result.consumeHandshake()).toBe(false);
  });

  it('sends a fresh uncached request with caller-handled auth errors', async () => {
    const fetchAuthMe = vi.fn<FetchAuthMe>().mockResolvedValue(json({ id: 'u1' }));
    await createReconnectPreflight(fetchAuthMe).run('u1');
    expect(fetchAuthMe).toHaveBeenCalledTimes(1);
    const [path, init] = fetchAuthMe.mock.calls[0];
    expect(path).toBe('/auth/me');
    expect(init.cache).toBe('no-store');
    expect(init.authErrors).toBe('caller');
    expect(init.signal).toBeInstanceOf(AbortSignal);
  });

  it('refuses a different user', async () => {
    const f = vi.fn<FetchAuthMe>().mockResolvedValue(json({ id: 'u2' }));
    const result = await createReconnectPreflight(f).run('u1');
    expect(result).toEqual({ ok: false, copy: RECONNECT_PREFLIGHT_COPY });
  });

  it.each([
    ['missing id', {}],
    ['null id', { id: null }],
    ['numeric id', { id: 1 }],
    ['empty id', { id: '' }],
    ['array body', []],
    ['null body', null],
    ['string body', 'u1'],
  ])('refuses a malformed body: %s', async (_n, body) => {
    const f = vi.fn<FetchAuthMe>().mockResolvedValue(json(body));
    expect((await createReconnectPreflight(f).run('u1')).ok).toBe(false);
  });

  it('refuses an unparseable body', async () => {
    const f = vi.fn<FetchAuthMe>().mockResolvedValue(new Response('<html>', { status: 200 }));
    expect((await createReconnectPreflight(f).run('u1')).ok).toBe(false);
  });

  it('refuses an empty expected user id without a request', async () => {
    const f = vi.fn<FetchAuthMe>();
    expect((await createReconnectPreflight(f).run('')).ok).toBe(false);
    expect(f).not.toHaveBeenCalled();
  });

  it.each([401, 403, 500])('gives the same opaque result for HTTP %i', async (status) => {
    const f = vi.fn<FetchAuthMe>().mockResolvedValue(json({ id: 'u1' }, status));
    const result = await createReconnectPreflight(f).run('u1');
    expect(result).toEqual({
      ok: false,
      copy: 'Live disconnected. Reconnect to check your access.',
    });
  });

  it('refuses on a network error', async () => {
    const f = vi.fn<FetchAuthMe>().mockRejectedValue(new TypeError('Failed to fetch'));
    expect(await createReconnectPreflight(f).run('u1')).toEqual({
      ok: false,
      copy: RECONNECT_PREFLIGHT_COPY,
    });
  });

  it('refuses without a request when already aborted', async () => {
    const f = vi.fn<FetchAuthMe>();
    const ac = new AbortController();
    ac.abort();
    expect((await createReconnectPreflight(f).run('u1', ac.signal)).ok).toBe(false);
    expect(f).not.toHaveBeenCalled();
  });

  it('refuses and aborts the request when cancelled in flight', async () => {
    const d = deferred();
    let sent: AbortSignal | undefined;
    const f = vi.fn<FetchAuthMe>().mockImplementation((_p, init) => {
      sent = init.signal as AbortSignal;
      return d.promise;
    });
    const ac = new AbortController();
    const pending = createReconnectPreflight(f).run('u1', ac.signal);
    ac.abort();
    expect((await pending).ok).toBe(false);
    expect(sent?.aborted).toBe(true);
    d.resolve(json({ id: 'u1' })); // late success must not matter
  });

  it('refuses a matching response that lands after cancellation', async () => {
    const d = deferred();
    const f = vi.fn<FetchAuthMe>().mockReturnValue(d.promise);
    const ac = new AbortController();
    const pending = createReconnectPreflight(f).run('u1', ac.signal);
    d.resolve(json({ id: 'u1' }));
    ac.abort();
    expect((await pending).ok).toBe(false);
  });

  it('shares one request between concurrent callers', async () => {
    const d = deferred();
    const f = vi.fn<FetchAuthMe>().mockReturnValue(d.promise);
    const p = createReconnectPreflight(f);
    const a = p.run('u1');
    const b = p.run('u1');
    d.resolve(json({ id: 'u1' }));
    const [ra, rb] = await Promise.all([a, b]);
    expect(f).toHaveBeenCalledTimes(1);
    expect(ra.ok && rb.ok).toBe(true);
    if (ra.ok && rb.ok) {
      expect(ra.consumeHandshake()).toBe(true);
      expect(rb.consumeHandshake()).toBe(false); // one spend per successful flight
      expect(ra.consumeHandshake()).toBe(false);
    }
  });

  it('keeps the shared request alive until every caller cancels', async () => {
    const d = deferred();
    let sent: AbortSignal | undefined;
    const f = vi.fn<FetchAuthMe>().mockImplementation((_p, init) => {
      sent = init.signal as AbortSignal;
      return d.promise;
    });
    const p = createReconnectPreflight(f);
    const acA = new AbortController();
    const acB = new AbortController();
    const a = p.run('u1', acA.signal);
    const b = p.run('u1', acB.signal);
    acA.abort();
    expect((await a).ok).toBe(false);
    expect(sent?.aborted).toBe(false);
    acB.abort();
    expect((await b).ok).toBe(false);
    expect(sent?.aborted).toBe(true);
  });

  it('starts a new request after the previous one settled', async () => {
    const f = vi.fn<FetchAuthMe>().mockImplementation(() => Promise.resolve(json({ id: 'u1' })));
    const p = createReconnectPreflight(f);
    await p.run('u1');
    await p.run('u1');
    expect(f).toHaveBeenCalledTimes(2);
  });

  it('does not share a request across different expected users', async () => {
    const f = vi.fn<FetchAuthMe>().mockImplementation(() => Promise.resolve(json({ id: 'u1' })));
    const p = createReconnectPreflight(f);
    const [a, b] = await Promise.all([p.run('u1'), p.run('u2')]);
    expect(f).toHaveBeenCalledTimes(2);
    expect(a.ok).toBe(true);
    expect(b.ok).toBe(false);
  });

  it('starts no timers and no retries', async () => {
    vi.useFakeTimers();
    try {
      const f = vi.fn<FetchAuthMe>().mockResolvedValue(json({}, 500));
      await createReconnectPreflight(f).run('u1');
      expect(vi.getTimerCount()).toBe(0);
      await vi.advanceTimersByTimeAsync(60_000);
      expect(f).toHaveBeenCalledTimes(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it('refuses to spend the permit after the caller aborts post-success', async () => {
    const f = vi.fn<FetchAuthMe>().mockResolvedValue(json({ id: 'u1' }));
    const ac = new AbortController();
    const result = await createReconnectPreflight(f).run('u1', ac.signal);
    expect(result.ok).toBe(true);
    if (!result.ok) return;
    ac.abort();
    expect(result.consumeHandshake()).toBe(false);
  });

  it('lets a surviving waiter spend the permit after another aborted post-success', async () => {
    const f = vi.fn<FetchAuthMe>().mockResolvedValue(json({ id: 'u1' }));
    const p = createReconnectPreflight(f);
    const acA = new AbortController();
    const [a, b] = await Promise.all([p.run('u1', acA.signal), p.run('u1')]);
    expect(a.ok && b.ok).toBe(true);
    if (!a.ok || !b.ok) return;
    acA.abort();
    expect(a.consumeHandshake()).toBe(false);
    expect(b.consumeHandshake()).toBe(true);
    expect(b.consumeHandshake()).toBe(false);
  });

  it('starts a new request when retried right after an abort, even if fetch ignores abort', async () => {
    const first = deferred();
    const f = vi
      .fn<FetchAuthMe>()
      .mockReturnValueOnce(first.promise) // ignores abort
      .mockResolvedValueOnce(json({ id: 'u1' }));
    const p = createReconnectPreflight(f);
    const ac = new AbortController();
    const aborted = p.run('u1', ac.signal);
    ac.abort();
    const retry = p.run('u1'); // same tick, old flight still pending
    expect((await aborted).ok).toBe(false);
    expect((await retry).ok).toBe(true);
    expect(f).toHaveBeenCalledTimes(2);
    first.resolve(json({ id: 'u1' })); // late result of the aborted flight is irrelevant
  });
});
