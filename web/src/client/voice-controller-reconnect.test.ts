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
import { VoiceController } from './voice-controller.js';
import { RECONNECT_PREFLIGHT_COPY } from './voice-reconnect-preflight.js';
import { RecordingSocket, CountingAudioEngine } from './testing/voice-fakes.js';

const json = (body: unknown, status = 200): Response =>
  new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });

function setup() {
  const sockets: RecordingSocket[] = [];
  const audio = new CountingAudioEngine();
  const controller = new VoiceController({
    audioEngine: audio,
    wsOptions: {
      url: 'ws://localhost:8080/api/v1/voice/ws',
      wsFactory: () => {
        const s = new RecordingSocket();
        sockets.push(s);
        return s as unknown as WebSocket;
      },
    },
  });
  return { controller, sockets, audio };
}

/** Connects, completes the handshake, then drops with 4401. */
async function connectAndDrop4401(c: ReturnType<typeof setup>): Promise<void> {
  const p = c.controller.connect();
  await vi.waitFor(() => expect(c.sockets).toHaveLength(1));
  c.sockets[0].completeHandshake();
  await p;
  c.sockets[0].drop(4401, 'unauthorized');
}

describe('reconnect after 4401', () => {
  afterEach(() => vi.restoreAllMocks());

  it('shows opaque copy, and opens no socket or request by itself', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch');
    const c = setup();
    await connectAndDrop4401(c);
    expect(c.controller.getState().error?.message).toBe(RECONNECT_PREFLIGHT_COPY);
    expect(c.controller.reconnectRequiresPreflight).toBe(true);
    expect(fetchSpy).not.toHaveBeenCalled();
    expect(c.sockets).toHaveLength(1);
    c.controller.destroyForTests();
  });

  it('opens exactly one fresh handshake after a matching preflight, and is not connected before ready', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValue(json({ id: 'u1' }));
    const c = setup();
    await connectAndDrop4401(c);
    const p = c.controller.reconnectAfterPreflight('u1');
    await vi.waitFor(() => expect(c.sockets).toHaveLength(2));
    expect(fetchSpy).toHaveBeenCalledTimes(1);
    expect(c.controller.getState().connectionState).not.toBe('connected');
    c.sockets[1].completeHandshake();
    await p;
    expect(c.controller.getState().connectionState).toBe('connected');
    expect(c.controller.reconnectRequiresPreflight).toBe(false);
    c.controller.destroyForTests();
  });

  it.each([
    ['mismatch', () => json({ id: 'other' })],
    ['malformed', () => new Response('nope', { status: 200 })],
    ['401', () => json({}, 401)],
    ['403', () => json({}, 403)],
    ['500', () => json({}, 500)],
    ['network', () => Promise.reject(new TypeError('offline'))],
  ])('opens no socket on %s', async (_name, respond) => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async () => respond());
    const c = setup();
    await connectAndDrop4401(c);
    await c.controller.reconnectAfterPreflight('u1');
    expect(c.sockets).toHaveLength(1);
    expect(c.controller.getState().error?.message).toBe(RECONNECT_PREFLIGHT_COPY);
    expect(c.controller.reconnectRequiresPreflight).toBe(true);
    c.controller.destroyForTests();
  });

  it('opens no socket without an expected user', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch');
    const c = setup();
    await connectAndDrop4401(c);
    await c.controller.reconnectAfterPreflight(null);
    expect(c.sockets).toHaveLength(1);
    expect(fetchSpy).not.toHaveBeenCalled();
    c.controller.destroyForTests();
  });

  it('is single-flight across double clicks', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValue(json({ id: 'u1' }));
    const c = setup();
    await connectAndDrop4401(c);
    const a = c.controller.reconnectAfterPreflight('u1');
    const b = c.controller.reconnectAfterPreflight('u1');
    await vi.waitFor(() => expect(c.sockets).toHaveLength(2));
    c.sockets[1].completeHandshake();
    await Promise.all([a, b]);
    expect(fetchSpy).toHaveBeenCalledTimes(1);
    expect(c.sockets).toHaveLength(2);
    c.controller.destroyForTests();
  });

  it.each(['disconnect', 'account'])('opens no socket when cancelled by %s', async (kind) => {
    let release!: (r: Response) => void;
    vi.spyOn(globalThis, 'fetch').mockImplementation(
      () => new Promise<Response>((r) => (release = r))
    );
    const c = setup();
    await connectAndDrop4401(c);
    const p = c.controller.reconnectAfterPreflight('u1');
    await vi.waitFor(() => expect(release).toBeDefined());
    if (kind === 'disconnect') c.controller.disconnect();
    else c.controller.clearDiagnosticsForAccountChange();
    release(json({ id: 'u1' }));
    await p;
    expect(c.sockets).toHaveLength(1);
    c.controller.destroyForTests();
  });

  it('never starts the microphone', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(json({ id: 'u1' }));
    const c = setup();
    await connectAndDrop4401(c);
    const p = c.controller.reconnectAfterPreflight('u1');
    await vi.waitFor(() => expect(c.sockets).toHaveLength(2));
    c.sockets[1].completeHandshake();
    await p;
    expect(c.controller.getState().micState ?? 'off').not.toBe('listening');
    c.controller.destroyForTests();
  });
});

describe('direct gestures after 4401', () => {
  afterEach(() => vi.restoreAllMocks());

  async function gestures(c: ReturnType<typeof setup>): Promise<void> {
    await c.controller.connect();
    await c.controller.connect({ claimPlayback: true });
    c.controller.claimPlayback();
    await c.controller.beginPushToTalk();
    await c.controller.beginToggleTalk();
  }

  function expectNothingOpened(c: ReturnType<typeof setup>, sockets = 1): void {
    expect(c.sockets).toHaveLength(sockets);
    expect(c.audio.acquireCalls).toBe(0);
    expect(c.audio.workletStarts).toBe(0);
    expect(c.controller.getState().micState).toBe('mic_off');
    expect(c.controller.getState().error?.message).toBe(RECONNECT_PREFLIGHT_COPY);
  }

  it('opens nothing while the preflight is deferred, then exactly one handshake', async () => {
    let release!: (r: Response) => void;
    vi.spyOn(globalThis, 'fetch').mockImplementation(
      () => new Promise<Response>((r) => (release = r))
    );
    const c = setup();
    await connectAndDrop4401(c);
    const p = c.controller.reconnectAfterPreflight('u1');
    await vi.waitFor(() => expect(release).toBeDefined());
    await gestures(c);
    expectNothingOpened(c);
    release(json({ id: 'u1' }));
    await vi.waitFor(() => expect(c.sockets).toHaveLength(2));
    c.sockets[1].completeHandshake();
    await p;
    expect(c.sockets).toHaveLength(2);
    c.controller.destroyForTests();
  });

  it.each([
    ['denied', () => json({}, 401)],
    ['mismatch', () => json({ id: 'other' })],
    ['network', () => Promise.reject(new TypeError('offline'))],
  ])('opens nothing after a %s preflight', async (_n, respond) => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async () => respond());
    const c = setup();
    await connectAndDrop4401(c);
    await c.controller.reconnectAfterPreflight('u1');
    await gestures(c);
    expectNothingOpened(c);
    c.controller.destroyForTests();
  });

  it('keeps the gate through the handshake and clears it on session.ready', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(json({ id: 'u1' }));
    const c = setup();
    await connectAndDrop4401(c);
    const p = c.controller.reconnectAfterPreflight('u1');
    await vi.waitFor(() => expect(c.sockets).toHaveLength(2));
    await gestures(c);
    expect(c.sockets).toHaveLength(2);
    expect(c.audio.acquireCalls).toBe(0);
    c.sockets[1].completeHandshake();
    await p;
    expect(c.controller.reconnectRequiresPreflight).toBe(false);
    expect(c.controller.getState().reconnectNeedsAccessCheck).toBe(false);
    c.controller.destroyForTests();
  });

  it('sends a plain fresh hello with the mic off and no capture', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(json({ id: 'u1' }));
    const c = setup();
    await connectAndDrop4401(c);
    const p = c.controller.reconnectAfterPreflight('u1');
    await vi.waitFor(() => expect(c.sockets).toHaveLength(2));
    c.sockets[1].completeHandshake();
    await p;
    expect(c.sockets[1].helloMessages).toHaveLength(1);
    const hello = c.sockets[1].helloMessages[0];
    expect(hello.session_id).toBeUndefined();
    expect(hello.resume).toBeUndefined();
    expect(hello.playback_cursor).toBeUndefined();
    expect(JSON.stringify(hello)).not.toContain('claim');
    expect(c.controller.getState().micState).toBe('mic_off');
    expect(c.audio.acquireCalls).toBe(0);
    expect(c.audio.workletStarts).toBe(0);
    c.controller.destroyForTests();
  });

  it('abandons the handshake on account change before ready and stays gated', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(json({ id: 'u1' }));
    const c = setup();
    await connectAndDrop4401(c);
    const p = c.controller.reconnectAfterPreflight('u1');
    await vi.waitFor(() => expect(c.sockets).toHaveLength(2));
    c.controller.clearDiagnosticsForAccountChange();
    expect(c.sockets[1].readyState).toBe(RecordingSocket.CLOSED);
    await p.catch(() => {});
    await c.controller.connect();
    expect(c.sockets).toHaveLength(2);
    expect(c.controller.reconnectRequiresPreflight).toBe(true);
    c.controller.destroyForTests();
  });

  it('does not retry automatically after a second 4401', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValue(json({ id: 'u1' }));
    const c = setup();
    await connectAndDrop4401(c);
    const p = c.controller.reconnectAfterPreflight('u1');
    await vi.waitFor(() => expect(c.sockets).toHaveLength(2));
    c.sockets[1].onopen?.(new Event('open'));
    c.sockets[1].drop(4401, 'unauthorized');
    await p.catch(() => {});
    await new Promise((r) => setTimeout(r, 50));
    expect(c.sockets).toHaveLength(2);
    expect(fetchSpy).toHaveBeenCalledTimes(1);
    expect(c.controller.reconnectRequiresPreflight).toBe(true);
    expect(c.controller.getState().error?.message).toBe(RECONNECT_PREFLIGHT_COPY);
    await gestures(c);
    expect(c.sockets).toHaveLength(2);
    c.controller.destroyForTests();
  });
});
