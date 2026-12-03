import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  OUTPUT_ACTIVITY_THROTTLE_MS,
  TerminalSessionRegistry,
  type TerminalResourceInitializer,
  type TerminalSessionState,
  type TerminalResources,
} from './terminal-sessions.js';

const agentId = '11111111-1111-4111-8111-111111111111';
const scope = { hubUrl: 'https://hub.example/team/', accountId: 'account-1' };
const agent = { id: agentId, name: 'example', phase: 'running', activity: 'executing' };
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });
function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((r) => {
    resolve = r;
  });
  return { promise, resolve };
}
class FakeSocket {
  static OPEN = 1;
  static instances: FakeSocket[] = [];
  readyState = 0;
  onopen: (() => void) | null = null;
  onclose: ((event: { code: number }) => void) | null = null;
  onerror: (() => void) | null = null;
  onmessage: ((event: { data: unknown }) => void) | null = null;
  send = vi.fn<(data: string) => void>();
  close = vi.fn(() => {
    this.readyState = 3;
  });
  constructor(readonly url: string) {
    FakeSocket.instances.push(this);
  }
  open() {
    this.readyState = 1;
    this.onopen?.();
  }
  data(bytes: number[]) {
    this.onmessage?.({
      data: JSON.stringify({ type: 'data', data: btoa(String.fromCharCode(...bytes)) }),
    });
  }
}
function fixture() {
  FakeSocket.instances = [];
  vi.stubGlobal('WebSocket', FakeSocket);
  vi.stubGlobal(
    'EventSource',
    class extends EventTarget {
      close() {}
    }
  );
  const fetcher = vi.fn((_input: RequestInfo | URL, _init?: RequestInit) =>
    Promise.resolve(json(agent))
  );
  vi.stubGlobal('fetch', fetcher);
  const resources = {
    write: vi.fn<(bytes: Uint8Array) => void>(),
    size: () => ({ cols: 80, rows: 24 }),
    dispose: vi.fn(),
    reset: vi.fn(),
  } satisfies TerminalResources;
  const initialize = vi.fn<TerminalResourceInitializer>(() => Promise.resolve(resources));
  const registry = new TerminalSessionRegistry(scope);
  return { fetcher, resources, initialize, registry };
}
afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe('terminal sessions', () => {
  it('registers before async work and shares pending and connected opens', async () => {
    const f = fixture();
    const gate = deferred<Response>();
    f.fetcher.mockReturnValueOnce(gate.promise);
    const first = f.registry.open(agentId, f.initialize);
    expect(f.registry.open(agentId.toUpperCase(), f.initialize)).toBe(first);
    const attempt = first.connect();
    expect(first.connect()).toBe(attempt);
    gate.resolve(json(agent));
    await attempt;
    expect(FakeSocket.instances).toHaveLength(1);
    FakeSocket.instances[0].open();
    FakeSocket.instances[0].data([]);
    expect(f.registry.open(agentId, f.initialize)).toBe(first);
    await first.connect();
    expect(f.fetcher).toHaveBeenCalledTimes(2);
    expect(f.initialize).toHaveBeenCalledTimes(1);
    expect(first.state.connection).toBe('connected');
    expect(first.state.agent?.activity).toBe('executing');
  });

  it('never puts a token or ticket in the PTY WebSocket URL (auth is cookie-based)', async () => {
    // ptone/scion#2122: browser attach authenticates via
    // `credentials: 'include'` cookies on the preflight fetch (line ~545),
    // never a URL parameter. A token/ticket query parameter would leak into
    // server access logs and browser history, which the WebSocket URL below
    // must never do.
    const f = fixture();
    const session = f.registry.open(agentId, f.initialize);
    await session.connect();
    expect(FakeSocket.instances).toHaveLength(1);
    const url = new URL(FakeSocket.instances[0].url);
    expect(url.searchParams.has('token')).toBe(false);
    expect(url.searchParams.has('ticket')).toBe(false);
    expect(Array.from(url.searchParams.keys()).sort()).toEqual(['cols', 'rows']);
  });

  it.each(['metadata', 'metadata body', 'preflight', 'resources'])(
    'close during %s prevents a late socket',
    async (stage) => {
      const f = fixture();
      const response = deferred<Response>();
      const body = deferred<unknown>();
      const resources = deferred<TerminalResources>();
      if (stage === 'metadata') f.fetcher.mockReturnValueOnce(response.promise);
      if (stage === 'metadata body')
        f.fetcher.mockResolvedValueOnce({ ok: true, json: () => body.promise } as Response);
      if (stage === 'preflight')
        f.fetcher.mockResolvedValueOnce(json(agent)).mockReturnValueOnce(response.promise);
      if (stage === 'resources') f.initialize.mockReturnValueOnce(resources.promise);
      const session = f.registry.open(agentId, f.initialize);
      const attempt = session.connect();
      await vi.waitFor(() => {
        if (stage === 'preflight') expect(f.fetcher).toHaveBeenCalledTimes(2);
        else if (stage === 'resources') expect(f.initialize).toHaveBeenCalledTimes(1);
        else expect(f.fetcher).toHaveBeenCalledTimes(1);
      });
      session.close();
      response.resolve(json(agent));
      body.resolve(agent);
      resources.resolve(f.resources);
      await attempt;
      expect(FakeSocket.instances).toHaveLength(0);
      expect(session.state.connection).toBe('closed');
      expect(f.registry.list()).toHaveLength(0);
      const options = f.fetcher.mock.calls[0][1] as RequestInit;
      expect(options.signal?.aborted).toBe(true);
      if (stage === 'resources') expect(f.resources.dispose).toHaveBeenCalledTimes(1);
    }
  );

  it('keeps bytes ordered and never replays disconnected input', async () => {
    const f = fixture();
    const session = f.registry.open(agentId, f.initialize);
    expect(session.sendData('before')).toBe(false);
    await session.connect();
    const socket = FakeSocket.instances[0];
    expect(session.sendData('pending')).toBe(false);
    socket.open();
    for (const bytes of [[0xe2], [0x82], [0xac, 0x1b], [0x5b, 0x32, 0x4a]]) socket.data(bytes);
    expect(vi.mocked(f.resources.write).mock.calls.map(([bytes]) => [...bytes])).toEqual([
      [0xe2],
      [0x82],
      [0xac, 0x1b],
      [0x5b, 0x32, 0x4a],
    ]);
    session.sendData('€');
    expect(socket.send.mock.calls.map(([data]) => JSON.parse(data) as unknown)).toEqual([
      { type: 'data', data: '4oKs' },
    ]);
    socket.readyState = 3;
    socket.onclose?.({ code: 1006 });
    expect(session.sendData('lost')).toBe(false);
    expect(f.registry.open(agentId, f.initialize)).toBe(session);
    expect(FakeSocket.instances).toHaveLength(1);
    await session.connect();
    FakeSocket.instances[1].open();
    FakeSocket.instances[1].data([]);
    expect(FakeSocket.instances[1].send).not.toHaveBeenCalled();
    expect(f.resources.dispose).not.toHaveBeenCalled();
    expect(f.resources.reset).toHaveBeenCalledTimes(1);
  });

  it('ignores old socket callbacks after reconnect and close', async () => {
    const f = fixture();
    const session = f.registry.open(agentId, f.initialize);
    await session.connect();
    const old = FakeSocket.instances[0];
    old.open();
    old.readyState = 3;
    old.onclose?.({ code: 1006 });
    await session.connect();
    const current = FakeSocket.instances[1];
    current.open();
    current.data([]); // confirms the current socket live; clear its own write call below
    f.resources.write.mockClear();
    old.onmessage?.({ data: JSON.stringify({ type: 'data', data: 'eA==' }) });
    old.onclose?.({ code: 1006 });
    old.onerror?.();
    old.onopen?.();
    expect(session.state.connection).toBe('connected');
    expect(f.resources.reset).toHaveBeenCalledTimes(1);
    expect(f.resources.write).not.toHaveBeenCalled();
    session.close();
    current.onopen?.();
    current.onerror?.();
    current.data([1]);
    expect(session.state.connection).toBe('closed');
    expect(f.resources.write).not.toHaveBeenCalled();
  });

  it('detaches and disposes exactly once on explicit close', async () => {
    const f = fixture();
    const session = f.registry.open(agentId, f.initialize);
    await session.connect();
    const socket = FakeSocket.instances[0];
    socket.open();
    socket.data([]);
    session.close();
    session.close();
    await session.connect();
    expect(socket.send).toHaveBeenCalledExactlyOnceWith(
      JSON.stringify({ type: 'data', data: 'AmQ=' })
    );
    expect(socket.close).toHaveBeenCalledTimes(1);
    expect(f.resources.dispose).toHaveBeenCalledTimes(1);
    expect(FakeSocket.instances).toHaveLength(1);
  });

  it('navigation disposal closes without sending tmux detach', async () => {
    const f = fixture();
    const session = f.registry.open(agentId, f.initialize);
    await session.connect();
    const socket = FakeSocket.instances[0];
    socket.open();
    session.close('navigation');
    expect(socket.send).not.toHaveBeenCalled();
    expect(socket.close).toHaveBeenCalledTimes(1);
  });

  it('scopes keys and endpoints to trusted hub base path and account', async () => {
    const f = fixture();
    const session = f.registry.open(agentId, f.initialize);
    await session.connect();
    expect(FakeSocket.instances[0].url).toBe(
      `wss://hub.example/team/api/v1/agents/${agentId}/pty?cols=80&rows=24`
    );
    const otherAccount = new TerminalSessionRegistry({ ...scope, accountId: 'account-2' });
    const otherBase = new TerminalSessionRegistry({
      ...scope,
      hubUrl: 'https://hub.example/other/',
    });
    expect(otherAccount.open(agentId, f.initialize).state.key).not.toBe(session.state.key);
    expect(otherBase.open(agentId, f.initialize).state.key).not.toBe(session.state.key);
    expect(() => f.registry.open('agent-name', f.initialize)).toThrow();
    for (const registry of [f.registry, otherAccount, otherBase]) {
      for (const entry of registry.list()) entry.close();
    }
  });
});

describe('idle sessions', () => {
  it('deferConnect gives idle and does not call the initializer', () => {
    const f = fixture();
    const session = f.registry.open(agentId, f.initialize, { deferConnect: true });
    expect(session.state.connection).toBe('idle');
    expect(f.initialize).not.toHaveBeenCalled();
    expect(f.fetcher).not.toHaveBeenCalled();
    // Reopening the same agent (e.g. a later restore attempt) returns the
    // same idle session rather than rebinding.
    expect(f.registry.open(agentId, f.initialize, { deferConnect: true })).toBe(session);
    expect(f.registry.open(agentId, f.initialize)).toBe(session);
    session.close();
  });

  it('setFrontmost(true) on idle connects once', async () => {
    const f = fixture();
    const session = f.registry.open(agentId, f.initialize, { deferConnect: true });
    session.setFrontmost(true);
    expect(session.state.connection).toBe('loading');
    await vi.waitFor(() => expect(f.initialize).toHaveBeenCalledTimes(1));
    await vi.waitFor(() => expect(f.fetcher).toHaveBeenCalled());
    // A further setFrontmost(true) call (no false in between) does not
    // trigger a second connect.
    session.setFrontmost(false);
    session.setFrontmost(true);
    expect(f.initialize).toHaveBeenCalledTimes(1);
    session.close();
  });

  it('close() from idle closes without ever opening a socket', () => {
    const f = fixture();
    const session = f.registry.open(agentId, f.initialize, { deferConnect: true });
    session.close();
    expect(session.state.connection).toBe('closed');
    expect(FakeSocket.instances).toHaveLength(0);
    expect(f.initialize).not.toHaveBeenCalled();
    expect(f.registry.list()).toHaveLength(0);
  });
});

describe('terminal lifecycle boundaries', () => {
  it('preserves the first adapter and retains its screen on denied reconnect', async () => {
    const f = fixture();
    const session = f.registry.open(agentId, f.initialize);
    const replacement = vi.fn(() => Promise.resolve(f.resources));
    expect(f.registry.open(agentId, replacement)).toBe(session);
    await session.connect();
    const socket = FakeSocket.instances[0];
    socket.open();
    socket.readyState = 3;
    socket.onclose?.({ code: 1006 });
    f.fetcher.mockResolvedValueOnce(json(agent)).mockResolvedValueOnce(json({}, 403));
    await session.connect();
    expect(session.state.error).toContain('permission');
    expect(f.resources.dispose).not.toHaveBeenCalled();
    expect(replacement).not.toHaveBeenCalled();
    expect(FakeSocket.instances).toHaveLength(1);
  });

  it('late resource completion disposes only the closed record after UUID reopen', async () => {
    const f = fixture();
    const late = deferred<TerminalResources>();
    f.initialize.mockReturnValueOnce(late.promise);
    const old = f.registry.open(agentId, f.initialize);
    const oldAttempt = old.connect();
    await vi.waitFor(() => expect(f.initialize).toHaveBeenCalledTimes(1));
    old.close();
    const replacementResources = { ...f.resources, dispose: vi.fn(), write: vi.fn() };
    const current = f.registry.open(agentId, () => Promise.resolve(replacementResources));
    await current.connect();
    FakeSocket.instances[0].open();
    FakeSocket.instances[0].data([97]); // confirms live and is the payload under test
    late.resolve(f.resources);
    await oldAttempt;
    expect(f.resources.dispose).toHaveBeenCalledTimes(1);
    expect(replacementResources.dispose).not.toHaveBeenCalled();
    expect(current.state.connection).toBe('connected');
    expect(f.registry.list()).toEqual([current]);
    expect(replacementResources.write).toHaveBeenCalledExactlyOnceWith(new Uint8Array([97]));
  });

  it.each([401, 403, 404, 503])('does not attach after preflight %s', async (status) => {
    const f = fixture();
    f.fetcher
      .mockResolvedValueOnce(json(agent))
      .mockResolvedValueOnce(json({ error: { message: 'broker unavailable' } }, status));
    const session = f.registry.open(agentId, f.initialize);
    await session.connect();
    expect(session.state.connection).toBe('disconnected');
    expect(session.state.error).toBeTruthy();
    expect(f.initialize).not.toHaveBeenCalled();
    expect(FakeSocket.instances).toHaveLength(0);
  });

  it('keeps unavailable agent activity separate from terminal connection', async () => {
    const f = fixture();
    f.fetcher.mockResolvedValueOnce(json({ ...agent, activity: 'offline' }));
    const session = f.registry.open(agentId, f.initialize);
    await session.connect();
    expect(session.state.connection).toBe('unavailable');
    expect(session.state.agent?.phase).toBe('running');
    expect(FakeSocket.instances).toHaveLength(0);
  });

  it('rejects mismatching metadata identity before preflight', async () => {
    const f = fixture();
    f.fetcher.mockResolvedValueOnce(json({ ...agent, id: '22222222-2222-4222-8222-222222222222' }));
    const session = f.registry.open(agentId, f.initialize);
    await session.connect();
    expect(session.state.error).toContain('UUID');
    expect(f.fetcher).toHaveBeenCalledTimes(1);
    expect(FakeSocket.instances).toHaveLength(0);
  });

  it('preserves data/resize order and suppresses invalid geometry', async () => {
    const f = fixture();
    const session = f.registry.open(agentId, f.initialize);
    await session.connect();
    const socket = FakeSocket.instances[0];
    socket.open();
    socket.data([]);
    session.sendData('a');
    session.resize(100, 30);
    session.sendData('b');
    session.resize(0, 0);
    session.resize(-1, 20);
    session.resize(NaN, 20);
    expect(socket.send.mock.calls.map(([data]) => JSON.parse(data) as unknown)).toEqual([
      { type: 'data', data: 'YQ==' },
      { type: 'resize', cols: 100, rows: 30 },
      { type: 'data', data: 'Yg==' },
    ]);
    expect(session.state.lastSize).toEqual({ cols: 100, rows: 30 });
  });

  it('notifies state changes and supports subscriber cancellation', async () => {
    const f = fixture();
    const session = f.registry.open(agentId, f.initialize);
    const listener = vi.fn<(state: TerminalSessionState) => void>();
    const unsubscribe = session.subscribe(listener);
    await session.connect();
    FakeSocket.instances[0].open();
    FakeSocket.instances[0].data([]);
    expect(listener.mock.calls.map(([state]) => state.connection)).toEqual([
      'loading',
      'loading',
      'connecting',
      'connected',
    ]);
    unsubscribe();
    listener.mockClear();
    session.close();
    expect(listener).not.toHaveBeenCalled();
  });
});

it('keeps prior screen/resources until a reconnect socket actually opens', async () => {
  const f = fixture();
  const session = f.registry.open(agentId, f.initialize);
  await session.connect();
  const initial = FakeSocket.instances[0];
  initial.open();
  initial.data([65]);
  initial.readyState = 3;
  initial.onclose?.({ code: 1006 });
  await session.connect();
  expect(f.resources.dispose).not.toHaveBeenCalled();
  expect(f.resources.reset).not.toHaveBeenCalled();
  // onerror alone never classifies or releases the socket; browsers always
  // follow it with close, which is what actually transitions the session
  // back to 'disconnected'.
  FakeSocket.instances[1].onerror?.();
  FakeSocket.instances[1].readyState = 3;
  FakeSocket.instances[1].onclose?.({ code: 1006 });
  expect(f.resources.reset).not.toHaveBeenCalled();
  expect(f.resources.dispose).not.toHaveBeenCalled();
  await session.connect();
  FakeSocket.instances[2].open();
  FakeSocket.instances[2].data([]);
  expect(f.resources.reset).toHaveBeenCalledTimes(1);
  expect(f.initialize).toHaveBeenCalledTimes(1);
  session.close();
  expect(f.resources.dispose).toHaveBeenCalledTimes(1);
});

it('releases every retained entry and metadata when a renderer disposer throws', async () => {
  const f = fixture();
  const first = f.registry.open(agentId, f.initialize);
  await first.connect();
  const otherId = '22222222-2222-4222-8222-222222222222';
  f.fetcher.mockResolvedValue(json({ ...agent, id: otherId }));
  const otherResources = { ...f.resources, dispose: vi.fn() };
  const second = f.registry.open(otherId, () => Promise.resolve(otherResources));
  await second.connect();
  f.resources.dispose.mockImplementation(() => {
    throw new Error('renderer failed');
  });
  expect(() => f.registry.dispose()).toThrow('Terminal disposal failed');
  expect(otherResources.dispose).toHaveBeenCalledTimes(1);
  expect(f.registry.list()).toEqual([]);
  expect(first.state.connection).toBe('closed');
  expect(second.state.connection).toBe('closed');
  expect(f.registry.metadata.get(agentId)).toBeUndefined();
  expect(f.registry.metadata.get(otherId)).toBeUndefined();
  expect(() => f.registry.open(agentId, f.initialize)).toThrow('disposed');
  expect(() => f.registry.dispose()).not.toThrow();
});

describe('connect timeouts', () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  /** Subscribes after the attempt is in 'connecting' and returns the listener. */
  function watch(session: { subscribe: (l: (s: TerminalSessionState) => void) => () => void }) {
    const listener = vi.fn<(state: TerminalSessionState) => void>();
    session.subscribe(listener);
    listener.mockClear();
    return listener;
  }

  it('an initial connect whose socket opens but sends no data for 60s ends in disconnected with Retry', async () => {
    vi.useFakeTimers();
    const f = fixture();
    const session = f.registry.open(agentId, f.initialize);
    await session.connect();
    const socket = FakeSocket.instances[0];
    socket.open();
    const listener = watch(session);

    // The reconnect bound (10s) does not apply before the first connect.
    await vi.advanceTimersByTimeAsync(10_000 + 1);
    expect(session.state.connection).toBe('connecting');
    await vi.advanceTimersByTimeAsync(60_000 - 10_000 - 2);
    expect(session.state.connection).toBe('connecting');
    expect(listener).not.toHaveBeenCalled();

    await vi.advanceTimersByTimeAsync(1);
    expect(session.state.connection).toBe('disconnected');
    expect(session.state.disconnectReason).toBe('network');
    expect(session.state.error).toBe('No response from the terminal stream.');
    // An initial connect is not a failed reconnect.
    expect(session.state.reconnectFailed).toBe(false);
    expect(session.reconnecting).toBe(false);
    expect(listener).toHaveBeenCalledTimes(1);
    expect(socket.close).toHaveBeenCalledTimes(1);
    expect(socket.onopen).toBeNull();
    expect(socket.onmessage).toBeNull();
    expect(socket.onclose).toBeNull();
    expect(socket.onerror).toBeNull();
    expect(vi.getTimerCount()).toBe(0);

    // Retry starts a fresh attempt on a new socket.
    await session.connect();
    expect(FakeSocket.instances).toHaveLength(2);
    FakeSocket.instances[1].open();
    FakeSocket.instances[1].data([65]);
    expect(session.state.connection).toBe('connected');
  });

  it('an initial connect whose socket never opens ends in disconnected', async () => {
    vi.useFakeTimers();
    const f = fixture();
    const session = f.registry.open(agentId, f.initialize);
    await session.connect();
    const socket = FakeSocket.instances[0];
    const listener = watch(session);

    await vi.advanceTimersByTimeAsync(10_000 - 1);
    expect(session.state.connection).toBe('connecting');

    await vi.advanceTimersByTimeAsync(1);
    expect(session.state.connection).toBe('disconnected');
    expect(session.state.disconnectReason).toBe('network');
    expect(session.state.reconnectFailed).toBe(false);
    expect(listener).toHaveBeenCalledTimes(1);
    expect(socket.close).toHaveBeenCalledTimes(1);
    expect(socket.onopen).toBeNull();
    expect(vi.getTimerCount()).toBe(0);
  });

  it('a reconnect whose socket opens but sends no data for 10s ends as a failed attempt', async () => {
    vi.useFakeTimers();
    const f = fixture();
    const session = f.registry.open(agentId, f.initialize);
    await session.connect();
    FakeSocket.instances[0].open();
    FakeSocket.instances[0].data([65]);
    FakeSocket.instances[0].onclose?.({ code: 1006 });

    await session.connect();
    const socket = FakeSocket.instances[1];
    socket.open();
    await vi.advanceTimersByTimeAsync(10_000 - 1);
    expect(session.state.connection).toBe('connecting');
    await vi.advanceTimersByTimeAsync(1);
    expect(session.state.connection).toBe('disconnected');
    expect(session.state.disconnectReason).toBe('network');
    expect(session.state.reconnectFailed).toBe(true);
    expect(socket.close).toHaveBeenCalledTimes(1);
    expect(FakeSocket.instances).toHaveLength(2);
  });

  it('a reconnect whose socket never opens ends as a failed attempt', async () => {
    vi.useFakeTimers();
    const f = fixture();
    const session = f.registry.open(agentId, f.initialize);
    await session.connect();
    FakeSocket.instances[0].open();
    FakeSocket.instances[0].data([65]);
    FakeSocket.instances[0].onclose?.({ code: 1006 });
    expect(session.state.connection).toBe('disconnected');

    await session.connect();
    const socket = FakeSocket.instances[1];
    expect(session.state.connection).toBe('connecting');

    await vi.advanceTimersByTimeAsync(10_000);
    expect(session.state.connection).toBe('disconnected');
    expect(session.state.disconnectReason).toBe('network');
    expect(session.state.reconnectFailed).toBe(true);
    expect(socket.close).toHaveBeenCalledTimes(1);
    expect(socket.onopen).toBeNull();
    expect(FakeSocket.instances).toHaveLength(2);
  });

  it('a close before open clears the pre-open guard: no timer left, nothing fires later', async () => {
    vi.useFakeTimers();
    const f = fixture();
    const session = f.registry.open(agentId, f.initialize);
    await session.connect();
    const socket = FakeSocket.instances[0];
    expect(vi.getTimerCount()).toBe(1); // the pre-open guard

    socket.onclose?.({ code: 1006 });
    expect(session.state.connection).toBe('disconnected');
    expect(session.state.disconnectReason).toBe('network');
    expect(vi.getTimerCount()).toBe(0);
    const settled = session.state;
    const listener = watch(session);

    await vi.advanceTimersByTimeAsync(5 * 60_000);
    expect(session.state).toBe(settled);
    expect(listener).not.toHaveBeenCalled();
    expect(socket.close).not.toHaveBeenCalled();
    expect(FakeSocket.instances).toHaveLength(1);
  });

  it('markUnavailable before open clears the pre-open guard: no timer left, nothing fires later', async () => {
    vi.useFakeTimers();
    const f = fixture();
    const session = f.registry.open(agentId, f.initialize);
    await session.connect();
    expect(vi.getTimerCount()).toBe(1); // the pre-open guard

    session.markUnavailable('agent-stopped', 'Agent has stopped.');
    expect(session.state.connection).toBe('unavailable');
    expect(vi.getTimerCount()).toBe(0);
    const settled = session.state;
    const listener = watch(session);

    await vi.advanceTimersByTimeAsync(5 * 60_000);
    expect(session.state).toBe(settled);
    expect(listener).not.toHaveBeenCalled();
    expect(FakeSocket.instances).toHaveLength(1);
  });

  it.each(['before open', 'after open'])(
    'a late open, message or close after a timeout %s changes nothing',
    async (stage) => {
      vi.useFakeTimers();
      const f = fixture();
      const session = f.registry.open(agentId, f.initialize);
      await session.connect();
      const socket = FakeSocket.instances[0];
      if (stage === 'after open') socket.open();
      // Keep the handlers the session installed, as a browser that already
      // queued these events would still deliver them.
      const { onopen, onmessage, onclose, onerror } = socket;
      await vi.advanceTimersByTimeAsync(stage === 'after open' ? 60_000 : 10_000);
      expect(session.state.connection).toBe('disconnected');
      const settled = session.state;
      const listener = watch(session);

      onopen?.();
      onmessage?.({
        data: JSON.stringify({ type: 'data', data: btoa('late') }),
      });
      onclose?.({ code: 4410 });
      onerror?.();
      socket.open();
      socket.data([65]);
      socket.onclose?.({ code: 4410 });
      await vi.advanceTimersByTimeAsync(60_000);

      expect(session.state).toBe(settled);
      expect(listener).not.toHaveBeenCalled();
      expect(f.resources.write).not.toHaveBeenCalled();
      expect(FakeSocket.instances).toHaveLength(1);
    }
  );
});

describe('output activity tracking', () => {
  it('tracks lastOutputAt on non-empty PTY data frames with leading/trailing throttling', async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-11-19T12:00:00.000Z'));
    const f = fixture();
    const session = f.registry.open(agentId, f.initialize);
    expect(session.state.lastOutputAt).toBeNull();
    await session.connect();
    const socket = FakeSocket.instances[0];
    socket.open();

    // Empty probe frame confirms connection without recording output activity.
    socket.data([]);
    expect(session.state.connection).toBe('connected');
    expect(session.state.lastOutputAt).toBeNull();

    const outputEvents: Array<number | null> = [];
    const unsub = session.subscribe((s) => outputEvents.push(s.lastOutputAt));
    outputEvents.length = 0;

    // Leading edge: first non-empty output publishes immediately.
    const t0 = Date.now();
    socket.data([65]);
    expect(session.state.lastOutputAt).toBe(t0);
    expect(outputEvents).toEqual([t0]);

    // Rapid burst within throttle window does not immediately republish.
    vi.advanceTimersByTime(200);
    socket.data([66]);
    vi.advanceTimersByTime(300);
    const tBurstEnd = Date.now();
    socket.data([67]);
    expect(session.state.lastOutputAt).toBe(t0);
    expect(outputEvents).toEqual([t0]);

    // Trailing edge fires once at the end of the throttle window with latest burst timestamp.
    vi.advanceTimersByTime(OUTPUT_ACTIVITY_THROTTLE_MS - 500);
    expect(session.state.lastOutputAt).toBe(tBurstEnd);
    expect(outputEvents).toEqual([t0, tBurstEnd]);

    // After a quiet period >= OUTPUT_ACTIVITY_THROTTLE_MS, next output publishes immediately again.
    vi.advanceTimersByTime(OUTPUT_ACTIVITY_THROTTLE_MS);
    const tAfterQuiet = Date.now();
    socket.data([68]);
    expect(session.state.lastOutputAt).toBe(tAfterQuiet);
    expect(outputEvents).toEqual([t0, tBurstEnd, tAfterQuiet]);

    // Closing the session cancels any pending trailing throttle update.
    vi.advanceTimersByTime(100);
    socket.data([69]);
    session.close('explicit');
    const afterCloseCount = outputEvents.length;
    vi.advanceTimersByTime(OUTPUT_ACTIVITY_THROTTLE_MS * 2);
    expect(outputEvents).toHaveLength(afterCloseCount);
    unsub();
    vi.useRealTimers();
  });
});
