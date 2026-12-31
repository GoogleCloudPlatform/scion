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
  FrameKind,
  VOICE_WS_FEED_SUBPROTOCOL,
  VOICE_WS_RECALL_SUBPROTOCOL,
  VOICE_WS_SUBPROTOCOL,
  defaultAudioFormat,
  encodeAudioFrame,
  type AudioFrame,
} from './voice-protocol.js';
import {
  IDLE_TIMEOUT_IN_FLIGHT_TURN_REASON,
  VoiceWSClient,
  buildVoiceWebSocketUrl,
  classifyVoiceClose,
  formatSessionErrorMessage,
  hasMatchingCommittedReceipt,
  type VoiceCloseInfo,
} from './voice-ws-client.js';

class FakeWebSocket {
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSING = 2;
  static readonly CLOSED = 3;

  readonly url: string;
  readonly protocols: string[];
  protocol = '';
  binaryType: BinaryType = 'blob';
  readyState = FakeWebSocket.CONNECTING;
  sent: Array<string | ArrayBuffer> = [];

  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;

  constructor(url: string, protocols: string[]) {
    this.url = url;
    this.protocols = protocols;
  }

  send(data: string | ArrayBuffer): void {
    this.sent.push(data);
  }

  close(code = 1000, reason = ''): void {
    this.readyState = FakeWebSocket.CLOSED;
    this.onclose?.({ code, reason } as CloseEvent);
  }

  triggerOpen(): void {
    this.readyState = FakeWebSocket.OPEN;
    this.onopen?.(new Event('open'));
  }

  triggerMessage(data: string | ArrayBuffer): void {
    this.onmessage?.({ data } as MessageEvent);
  }

  triggerClose(code: number, reason = ''): void {
    this.readyState = FakeWebSocket.CLOSED;
    this.onclose?.({ code, reason } as CloseEvent);
  }
}

describe('VoiceWSClient', () => {
  it('builds a same-origin WebSocket URL with zero query parameters', () => {
    expect(buildVoiceWebSocketUrl('https://hub.example.com')).toBe(
      'wss://hub.example.com/api/v1/voice/ws'
    );
    expect(buildVoiceWebSocketUrl('http://localhost:8080')).toBe(
      'ws://localhost:8080/api/v1/voice/ws'
    );
    const parsed = new URL(buildVoiceWebSocketUrl('https://hub.example.com'));
    expect(parsed.search).toBe('');
  });

  it('completes session.hello -> session.ready handshake negotiating scion.voice.v1.feed with scion.voice.v1 fallback', async () => {
    let createdSocket: FakeWebSocket | null = null;
    const client = new VoiceWSClient(
      {},
      {
        url: 'wss://hub.example.com/api/v1/voice/ws',
        wsFactory: (url, protocols) => {
          createdSocket = new FakeWebSocket(url, protocols);
          createdSocket.protocol = VOICE_WS_FEED_SUBPROTOCOL;
          return createdSocket as unknown as WebSocket;
        },
      }
    );

    const connectPromise = client.connect();
    expect(createdSocket).not.toBeNull();
    expect(createdSocket!.protocols).toEqual([
      VOICE_WS_RECALL_SUBPROTOCOL,
      VOICE_WS_FEED_SUBPROTOCOL,
      VOICE_WS_SUBPROTOCOL,
    ]);
    expect(createdSocket!.binaryType).toBe('arraybuffer');

    createdSocket!.triggerOpen();
    expect(client.subprotocol).toBe(VOICE_WS_FEED_SUBPROTOCOL);
    expect(createdSocket!.sent).toHaveLength(1);
    const hello = JSON.parse(createdSocket!.sent[0] as string) as Record<string, unknown>;
    expect(hello.type).toBe('session.hello');
    expect(hello.client_kind).toBe('web');
    expect(hello.v).toBe(1);
    expect(hello.requested_credit_window).toBe(64);

    createdSocket!.triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_123',
        epoch: 4,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
      })
    );

    const ready = await connectPromise;
    expect(ready.session_id).toBe('vs_123');
    expect(client.currentEpoch).toBe(4);
    expect(client.connectionState).toBe('connected');
  });

  it('falls back cleanly to scion.voice.v1 when an older Hub selects the v1 subprotocol', async () => {
    let createdSocket: FakeWebSocket | null = null;
    const client = new VoiceWSClient(
      {},
      {
        url: 'wss://old-hub.example.com/api/v1/voice/ws',
        wsFactory: (url, protocols) => {
          createdSocket = new FakeWebSocket(url, protocols);
          // Simulate older Hub selecting scion.voice.v1
          createdSocket.protocol = VOICE_WS_SUBPROTOCOL;
          return createdSocket as unknown as WebSocket;
        },
      }
    );

    const connectPromise = client.connect();
    expect(createdSocket!.protocols).toEqual([
      VOICE_WS_RECALL_SUBPROTOCOL,
      VOICE_WS_FEED_SUBPROTOCOL,
      VOICE_WS_SUBPROTOCOL,
    ]);
    createdSocket!.triggerOpen();
    expect(client.subprotocol).toBe(VOICE_WS_SUBPROTOCOL);

    createdSocket!.triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_old_1',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
      })
    );

    const ready = await connectPromise;
    expect(ready.session_id).toBe('vs_old_1');
    expect(client.connectionState).toBe('connected');
  });

  it('fences stale-epoch and stale-generation playback frames silently', async () => {
    let sock: FakeWebSocket | null = null;
    const frames: AudioFrame[] = [];
    const client = new VoiceWSClient(
      {
        onPlaybackFrame: (f) => frames.push(f),
      },
      {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: (url, protocols) => {
          sock = new FakeWebSocket(url, protocols);
          return sock as unknown as WebSocket;
        },
      }
    );

    const p = client.connect();
    sock!.triggerOpen();
    sock!.triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_1',
        epoch: 5,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
      })
    );
    await p;

    // Start playback generation 2
    sock!.triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 5,
        playback_id: 'pb_2',
        stream_id: 2,
        generation: 2,
        kind: 'reply',
        audio: defaultAudioFormat(),
        start_seq: 0,
      })
    );

    // Stale epoch (4 != 5) -> dropped
    sock!.triggerMessage(
      encodeAudioFrame({
        version: 1,
        kind: FrameKind.Playback,
        flags: 0,
        streamId: 2,
        epoch: 4,
        generation: 2,
        sequence: 0,
        payload: new Uint8Array(8),
      })
    );

    // Stale generation (1 < 2) -> dropped
    sock!.triggerMessage(
      encodeAudioFrame({
        version: 1,
        kind: FrameKind.Playback,
        flags: 0,
        streamId: 1,
        epoch: 5,
        generation: 1,
        sequence: 0,
        payload: new Uint8Array(8),
      })
    );

    // Valid epoch 5, generation 2 -> accepted
    sock!.triggerMessage(
      encodeAudioFrame({
        version: 1,
        kind: FrameKind.Playback,
        flags: 0,
        streamId: 2,
        epoch: 5,
        generation: 2,
        sequence: 0,
        payload: new Uint8Array(8),
      })
    );

    expect(frames).toHaveLength(1);
    expect(frames[0].generation).toBe(2);
    expect(frames[0].epoch).toBe(5);
  });

  it('batches playback.ack progress credit grants and flushes immediately on completed', async () => {
    let sock: FakeWebSocket | null = null;
    const client = new VoiceWSClient(
      {},
      {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: (url, protocols) => {
          sock = new FakeWebSocket(url, protocols);
          return sock as unknown as WebSocket;
        },
      }
    );

    const p = client.connect();
    sock!.triggerOpen();
    sock!.triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_1',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
      })
    );
    await p;
    sock!.sent = [];

    // 3 progress frames buffered (< batch threshold 4)
    client.ackPlayback('pb_1', 1, 0, 'progress', 1);
    client.ackPlayback('pb_1', 1, 1, 'progress', 1);
    client.ackPlayback('pb_1', 1, 2, 'progress', 1);
    expect(sock!.sent).toHaveLength(0);

    // 4th progress frame flushes credit_grant: 4
    client.ackPlayback('pb_1', 1, 3, 'progress', 1);
    expect(sock!.sent).toHaveLength(1);
    expect(JSON.parse(sock!.sent[0] as string)).toMatchObject({
      type: 'playback.ack',
      seq: 3,
      status: 'progress',
      credit_grant: 4,
    });

    // Completed flushes immediately even with creditDelta 1
    client.ackPlayback('pb_1', 1, 4, 'completed', 1);
    expect(sock!.sent).toHaveLength(2);
    expect(JSON.parse(sock!.sent[1] as string)).toMatchObject({
      type: 'playback.ack',
      seq: 4,
      status: 'completed',
      credit_grant: 1,
    });
  });

  describe('ack batch clamp(floor(W/2), 1, 4)', () => {
    async function readyClient(window: number) {
      let sock: FakeWebSocket | null = null;
      const client = new VoiceWSClient(
        {},
        {
          url: 'ws://localhost:8080/api/v1/voice/ws',
          wsFactory: (url, protocols) => {
            sock = new FakeWebSocket(url, protocols);
            return sock as unknown as WebSocket;
          },
        }
      );
      const p = client.connect();
      sock!.triggerOpen();
      sock!.triggerMessage(
        JSON.stringify({
          v: 1,
          type: 'session.ready',
          capabilities: ['spoken_confirm_v1'],
          session_id: 'vs_1',
          epoch: 1,
          audio: defaultAudioFormat(),
          credit_window_frames: window,
          idle_timeout_ms: 60000,
          pending_count: 0,
          reconciled: true,
        })
      );
      await p;
      sock!.sent = [];
      return { client, sock: sock! };
    }

    it.each([
      [1, 1],
      [2, 1],
      [3, 1],
      [4, 2],
      [5, 2],
      [6, 3],
      [8, 4],
      [24, 4],
      [64, 4],
    ])('window %i acks every %i rendered frames and never stalls', async (window, batch) => {
      const { client, sock } = await readyClient(window);
      expect(client.ackBatchSize).toBe(batch);
      // Render 3 windows of frames, as the Hub would while credit keeps flowing.
      const total = window * 3;
      for (let seq = 0; seq < total; seq++) client.ackPlayback('pb_1', 1, seq, 'progress', 1);
      const acks = sock.sent.map((m) => JSON.parse(m as string));
      expect(acks).toHaveLength(Math.floor(total / batch));
      for (const ack of acks) expect(ack.credit_grant).toBe(batch);
      // Credit returned never lags more than one batch behind frames rendered.
      expect(acks[acks.length - 1].seq).toBeGreaterThanOrEqual(total - batch);
    });

    it('short tails below the batch threshold ack only rendered frames, terminal ack is immediate', async () => {
      const { client, sock } = await readyClient(64);
      client.ackPlayback('pb_1', 1, 0, 'progress', 1);
      client.ackPlayback('pb_1', 1, 1, 'progress', 1);
      expect(sock.sent).toHaveLength(0); // held: below batch, nothing rendered beyond seq 1
      client.ackPlayback('pb_1', 1, 2, 'completed', 1);
      expect(sock.sent).toHaveLength(1);
      expect(JSON.parse(sock.sent[0] as string)).toMatchObject({
        status: 'completed',
        seq: 2,
        credit_grant: 3,
      });
    });

    it('interrupted acks are immediate and a fenced generation drops its pending grant', async () => {
      const { client, sock } = await readyClient(64);
      client.ackPlayback('pb_1', 1, 0, 'progress', 1);
      client.fencePlaybackGeneration(2);
      client.ackPlayback('pb_1', 2, 5, 'interrupted', 1);
      expect(sock.sent).toHaveLength(1);
      expect(JSON.parse(sock.sent[0] as string)).toMatchObject({
        status: 'interrupted',
        credit_grant: 1,
      });
    });
  });

  it('classifies terminal and recoverable WebSocket close codes accurately', () => {
    expect(classifyVoiceClose(4401, '').terminal).toBe(true);
    expect(classifyVoiceClose(4403, '').terminal).toBe(true);
    expect(classifyVoiceClose(4404, '').terminal).toBe(true);
    expect(classifyVoiceClose(1002, '').terminal).toBe(true);
    expect(classifyVoiceClose(1008, '').terminal).toBe(true);
    expect(classifyVoiceClose(1009, '').terminal).toBe(true);
    expect(classifyVoiceClose(1000, '', 'superseded').terminal).toBe(true);
    expect(classifyVoiceClose(1000, '', 'idle_timeout').terminal).toBe(false);
    expect(classifyVoiceClose(1006, '').terminal).toBe(false);

    const onClose = vi.fn<(info: VoiceCloseInfo) => void>();
    let sock: FakeWebSocket | null = null;
    const client = new VoiceWSClient(
      { onClose },
      {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: (url, protocols) => {
          sock = new FakeWebSocket(url, protocols);
          return sock as unknown as WebSocket;
        },
      }
    );
    void client.connect().catch(() => undefined);
    sock!.triggerClose(4404, 'disabled');
    expect(onClose).toHaveBeenCalledWith(expect.objectContaining({ code: 4404, terminal: true }));
  });

  it('returns the rejected readyPromise without unhandled rejection if wsFactory throws synchronously', async () => {
    const client = new VoiceWSClient(
      {},
      {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: () => {
          throw new Error('ws_init_failed');
        },
      }
    );

    await expect(client.connect()).rejects.toThrow('ws_init_failed');
    expect(client.connectionState).toBe('disconnected');
  });

  describe('default close copy by turn state', () => {
    const idle = { uncertainCommit: false, unsentCapture: false, acceptedReceipt: false };
    const msg = (turn?: Parameters<typeof classifyVoiceClose>[5]) =>
      classifyVoiceClose(1006, '', undefined, undefined, undefined, turn).userMessage;

    it('preserves an accepted receipt without suggesting a resend', () => {
      const m = msg({ ...idle, acceptedReceipt: true });
      expect(m).toContain('already sent');
      expect(m).not.toMatch(/discarded|try again|resend\.$/i);
      expect(m).toContain('no need to resend');
    });

    it('asks to check delivery for a committed turn without a receipt', () => {
      const m = msg({ ...idle, uncertainCommit: true });
      expect(m).toContain('Check the receipt panel to confirm delivery before trying again');
      expect(m).not.toMatch(/discarded|already sent|was sent/i);
    });

    it('says discarded only for known unsent capture', () => {
      expect(msg({ ...idle, unsentCapture: true })).toContain('was discarded');
      expect(msg(idle)).not.toMatch(/discarded/i);
      expect(msg({ ...idle, acceptedReceipt: true })).not.toMatch(/discarded/i);
      expect(msg({ ...idle, uncertainCommit: true })).not.toMatch(/discarded/i);
    });

    it('shows a neutral message when idle or when no turn state is known', () => {
      const neutral = 'Voice connection lost. Use the toolbar microphone to talk again.';
      expect(msg(idle)).toBe(neutral);
      expect(msg(undefined)).toBe(neutral);
    });

    it('does not let a prior accepted turn mask a newer uncertain turn', () => {
      const m = msg({ uncertainCommit: true, unsentCapture: false, acceptedReceipt: true });
      expect(m).toContain('confirm delivery');
      expect(m).not.toContain('already sent');
    });

    it('keeps the idle_timeout_in_flight_turn reason message', () => {
      const info = classifyVoiceClose(1000, 'idle_timeout_in_flight_turn', 'idle_timeout');
      expect(info.userMessage).toContain('Check the receipt before retrying');
    });
  });

  it('parameterizes sendInputStart trigger and omits manual Reconnect copy from close messages', async () => {
    expect(classifyVoiceClose(1000, '', 'idle_timeout').userMessage).not.toMatch(/reconnect/i);
    expect(classifyVoiceClose(1000, '').userMessage).not.toMatch(/reconnect/i);
    expect(classifyVoiceClose(1006, '').userMessage).not.toMatch(/reconnect/i);

    let sock: FakeWebSocket | null = null;
    const client = new VoiceWSClient(
      {},
      {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: (url, protocols) => {
          sock = new FakeWebSocket(url, protocols);
          return sock as unknown as WebSocket;
        },
      }
    );

    const p = client.connect();
    sock!.triggerOpen();
    sock!.triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_trig',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
      })
    );
    await p;
    sock!.sent = [];

    expect(client.sendInputStart('u_ptt', 1)).toBe(true);
    expect(client.sendInputStart('u_toggle', 2, 'toggle')).toBe(true);
    expect(client.sendInputStart('u_hotword', 3, 'hotword')).toBe(true);

    const triggers = sock!.sent.map(
      (raw) => (JSON.parse(raw as string) as { trigger: string }).trigger
    );
    expect(triggers).toEqual(['ptt', 'toggle', 'hotword']);
  });

  it('preserves a safe user-facing setup message for pre-ready epoch 0 provider_error + 1008 without leaking raw server details', async () => {
    const onClose = vi.fn<(info: VoiceCloseInfo) => void>();
    let sock: FakeWebSocket | null = null;
    const client = new VoiceWSClient(
      { onClose },
      {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: (url, protocols) => {
          sock = new FakeWebSocket(url, protocols);
          return sock as unknown as WebSocket;
        },
      }
    );

    const connectPromise = client.connect();
    sock!.triggerOpen();
    sock!.triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 0,
        code: 'provider_error',
        message: 'internal: missing GEMINI_API_KEY in /etc/scion/config.yaml',
        recoverable: false,
      })
    );
    sock!.triggerClose(1008, 'provider_error');

    await expect(connectPromise).rejects.toThrow(
      'Voice Mode is not configured on this server. Ask an administrator to configure a voice provider.'
    );
    expect(onClose).toHaveBeenCalledWith(
      expect.objectContaining({
        code: 1008,
        errorCode: 'provider_error',
        terminal: true,
        userMessage:
          'Voice Mode is not configured on this server. Ask an administrator to configure a voice provider.',
      })
    );
    const closeInfo = onClose.mock.calls[0][0];
    expect(closeInfo.userMessage).not.toBe('Voice connection closed by server policy.');
    expect(closeInfo.userMessage).not.toContain('GEMINI_API_KEY');
    expect(closeInfo.userMessage).not.toContain('/etc/scion');
  });

  it('maps stale/missing session_not_found + 1008 distinctly from unconfigured provider and clears stale session_id for retry', async () => {
    const onClose = vi.fn<(info: VoiceCloseInfo) => void>();
    const sockets: FakeWebSocket[] = [];
    const client = new VoiceWSClient(
      { onClose },
      {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: (url, protocols) => {
          const s = new FakeWebSocket(url, protocols);
          sockets.push(s);
          return s as unknown as WebSocket;
        },
      }
    );

    // Establish an initial session (epoch 2) and drop transport.
    const first = client.connect();
    sockets[0].triggerOpen();
    sockets[0].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_stale_1',
        epoch: 2,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
      })
    );
    await first;
    sockets[0].triggerClose(1006, '');

    // Reconnect sends stale session_id; server replies with epoch 0 session_not_found + 1008.
    const second = client.connect();
    sockets[1].triggerOpen();
    const reconnectHello = JSON.parse(sockets[1].sent[0] as string) as { session_id?: string };
    expect(reconnectHello.session_id).toBe('vs_stale_1');

    sockets[1].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 0,
        code: 'session_not_found',
        message: 'session vs_stale_1 evicted from registry',
        recoverable: false,
      })
    );
    sockets[1].triggerClose(1008, 'session_not_found');

    await expect(second).rejects.toThrow(
      'Your previous voice session expired. Use the toolbar microphone to start a new session.'
    );
    const staleCloseInfo = onClose.mock.calls.at(-1)![0];
    expect(staleCloseInfo.errorCode).toBe('session_not_found');
    expect(staleCloseInfo.terminal).toBe(false);
    expect(staleCloseInfo.userMessage).not.toBe(
      classifyVoiceClose(1008, 'provider_error').userMessage
    );
    expect(staleCloseInfo.userMessage).not.toContain('vs_stale_1');
    expect(staleCloseInfo.userMessage).not.toMatch(/reconnect/i);
    expect(client.currentSessionId).toBeNull();

    // Next retry omits stale session_id so the Hub can create a fresh session.
    const third = client.connect();
    sockets[2].triggerOpen();
    const retryHello = JSON.parse(sockets[2].sent[0] as string) as { session_id?: string };
    expect(retryHello.session_id).toBeUndefined();
    sockets[2].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_fresh_2',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
      })
    );
    const ready = await third;
    expect(ready.session_id).toBe('vs_fresh_2');
  });

  it.each([4401, 4403, 4404])(
    'clears the stale session_id on terminal standing close %i so the next explicit connect sends a fresh hello',
    async (closeCode) => {
      const onClose = vi.fn<(info: VoiceCloseInfo) => void>();
      const sockets: FakeWebSocket[] = [];
      const client = new VoiceWSClient(
        { onClose },
        {
          url: 'ws://localhost:8080/api/v1/voice/ws',
          wsFactory: (url, protocols) => {
            const s = new FakeWebSocket(url, protocols);
            sockets.push(s);
            return s as unknown as WebSocket;
          },
        }
      );
      const first = client.connect();
      sockets[0].triggerOpen();
      sockets[0].triggerMessage(
        JSON.stringify({
          v: 1,
          type: 'session.ready',
          capabilities: ['spoken_confirm_v1'],
          session_id: 'vs_standing_1',
          epoch: 1,
          audio: defaultAudioFormat(),
          credit_window_frames: 12,
          idle_timeout_ms: 60000,
          pending_count: 0,
          reconciled: true,
        })
      );
      await first;
      sockets[0].triggerClose(closeCode, 'unauthorized');

      expect(onClose.mock.calls.at(-1)![0].terminal).toBe(true);
      expect(client.currentSessionId).toBeNull();
      // No automatic reconnect: only the explicit connect below opens a socket.
      expect(sockets).toHaveLength(1);

      const second = client.connect();
      sockets[1].triggerOpen();
      const hello = JSON.parse(sockets[1].sent[0] as string) as { session_id?: string };
      expect(hello.session_id).toBeUndefined();
      second.catch(() => undefined);
    }
  );

  it('falls back safely to the generic policy message for unknown 1008 closes and clears prior fatal error on retry', async () => {
    const onClose = vi.fn<(info: VoiceCloseInfo) => void>();
    const sockets: FakeWebSocket[] = [];
    const client = new VoiceWSClient(
      { onClose },
      {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: (url, protocols) => {
          const s = new FakeWebSocket(url, protocols);
          sockets.push(s);
          return s as unknown as WebSocket;
        },
      }
    );

    // 1. First attempt fails with provider_error + 1008.
    const first = client.connect();
    sockets[0].triggerOpen();
    sockets[0].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 0,
        code: 'provider_error',
        message: 'voice provider is not configured',
        recoverable: false,
      })
    );
    sockets[0].triggerClose(1008, 'provider_error');
    await expect(first).rejects.toThrow('Voice Mode is not configured on this server.');

    // 2. Retry fails with an unknown 1008 close -> prior provider_error must NOT bleed over.
    const second = client.connect();
    sockets[1].triggerOpen();
    sockets[1].triggerClose(1008, 'opaque_internal_policy_reason');
    await expect(second).rejects.toThrow('Voice connection closed by server policy.');
    expect(onClose.mock.calls.at(-1)![0]).toMatchObject({
      code: 1008,
      terminal: true,
      userMessage: 'Voice connection closed by server policy.',
    });

    // 3. Policy violation with raw server message still falls back to generic policy message.
    const third = client.connect();
    sockets[2].triggerOpen();
    sockets[2].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 0,
        code: 'policy_violation',
        message: 'internal limiter bucket overflow at 0xdeadbeef',
        recoverable: false,
      })
    );
    sockets[2].triggerClose(1008, 'policy_violation');
    await expect(third).rejects.toThrow('Voice connection closed by server policy.');
    expect(onClose.mock.calls.at(-1)![0].userMessage).toBe(
      'Voice connection closed by server policy.'
    );
    expect(onClose.mock.calls.at(-1)![0].userMessage).not.toContain('0xdeadbeef');
  });

  it('produces distinct curated post-ready provider_error guidance by stage and gates "already sent" on committed receipts', () => {
    const planningMsg = formatSessionErrorMessage('provider_error', {
      preReady: false,
      stage: 'planning',
      hasCommittedReceipt: true,
    });
    const dispatchMsg = formatSessionErrorMessage('provider_error', {
      preReady: false,
      stage: 'dispatch',
      hasCommittedReceipt: true,
    });
    const speechWithReceiptMsg = formatSessionErrorMessage('provider_error', {
      preReady: false,
      stage: 'speech_synthesis',
      hasCommittedReceipt: true,
    });
    const speechWithoutReceiptMsg = formatSessionErrorMessage('provider_error', {
      preReady: false,
      stage: 'speech_synthesis',
      hasCommittedReceipt: false,
    });
    const receiptRespWithReceiptMsg = formatSessionErrorMessage('provider_error', {
      preReady: false,
      stage: 'receipt_response',
      hasCommittedReceipt: true,
    });
    const receiptRespWithoutReceiptMsg = formatSessionErrorMessage('provider_error', {
      preReady: false,
      stage: 'receipt_response',
      hasCommittedReceipt: false,
    });
    const turnBusyMsg = formatSessionErrorMessage('provider_error', {
      preReady: false,
      stage: 'turn_busy',
      hasCommittedReceipt: true,
    });
    const unknownStageMsg = formatSessionErrorMessage('provider_error', {
      preReady: false,
      stage: 'raw_provider_leak_should_be_ignored',
      hasCommittedReceipt: true,
    });

    // Distinct curated guidance across stages
    expect(planningMsg).not.toBe(speechWithReceiptMsg);
    expect(planningMsg).not.toBe(dispatchMsg);
    expect(speechWithReceiptMsg).not.toBe(speechWithoutReceiptMsg);
    expect(receiptRespWithReceiptMsg).not.toBe(receiptRespWithoutReceiptMsg);

    // "already sent" appears ONLY for post-dispatch stages with a matching committed receipt
    expect(speechWithReceiptMsg.toLowerCase()).toContain('already sent');
    expect(receiptRespWithReceiptMsg.toLowerCase()).toContain('already sent');
    for (const msg of [
      planningMsg,
      dispatchMsg,
      speechWithoutReceiptMsg,
      receiptRespWithoutReceiptMsg,
      turnBusyMsg,
      unknownStageMsg,
    ]) {
      expect(msg.toLowerCase()).not.toContain('already sent');
    }
    expect(unknownStageMsg).not.toContain('raw_provider_leak');

    // Committed receipt matcher requires matching request_id, outcome === 'accepted', and non-empty message_id
    expect(
      hasMatchingCommittedReceipt('req-accepted', [
        {
          v: 1,
          type: 'tool.result',
          epoch: 1,
          request_id: 'req-accepted',
          outcome: 'accepted',
          message_id: 'msg-1',
        },
      ])
    ).toBe(true);
    expect(
      hasMatchingCommittedReceipt('req-other', [
        {
          v: 1,
          type: 'tool.result',
          epoch: 1,
          request_id: 'req-accepted',
          outcome: 'accepted',
          message_id: 'msg-1',
        },
      ])
    ).toBe(false);
    for (const outcome of ['denied', 'ambiguous', 'unknown'] as const) {
      expect(
        hasMatchingCommittedReceipt('req-1', [
          {
            v: 1,
            type: 'tool.result',
            epoch: 1,
            request_id: 'req-1',
            outcome,
          },
        ])
      ).toBe(false);
    }
    expect(
      hasMatchingCommittedReceipt('req-empty-msg', [
        {
          v: 1,
          type: 'tool.result',
          epoch: 1,
          request_id: 'req-empty-msg',
          outcome: 'accepted',
          message_id: '   ',
        },
      ])
    ).toBe(false);
    expect(hasMatchingCommittedReceipt(undefined, [])).toBe(false);
  });

  it('distinguishes idle timeout interrupting an in-flight turn from ordinary idle close', async () => {
    const ordinary = classifyVoiceClose(
      1000,
      'idle_timeout',
      'idle_timeout',
      undefined,
      'session idle timeout exceeded'
    );
    expect(ordinary.terminal).toBe(false);
    expect(ordinary.userMessage).toBe(
      'Voice session timed out while idle. Use the toolbar microphone to talk again.'
    );

    const interruptedFromEnvelope = classifyVoiceClose(
      1000,
      'idle_timeout',
      'idle_timeout',
      undefined,
      IDLE_TIMEOUT_IN_FLIGHT_TURN_REASON
    );
    expect(interruptedFromEnvelope.terminal).toBe(false);
    expect(interruptedFromEnvelope.userMessage).toMatch(/receipt/i);
    expect(interruptedFromEnvelope.userMessage).not.toMatch(/\b(sent|unsent|reconnect)\b/i);

    const interruptedFromFrameReason = classifyVoiceClose(1000, IDLE_TIMEOUT_IN_FLIGHT_TURN_REASON);
    expect(interruptedFromFrameReason.protocolCode).toBe('idle_timeout');
    expect(interruptedFromFrameReason.userMessage).toBe(interruptedFromEnvelope.userMessage);

    const onClose = vi.fn<(info: VoiceCloseInfo) => void>();
    const sockets: FakeWebSocket[] = [];
    const client = new VoiceWSClient(
      { onClose },
      {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: (url, protocols) => {
          const s = new FakeWebSocket(url, protocols);
          sockets.push(s);
          return s as unknown as WebSocket;
        },
      }
    );

    // 1. Interrupted in-flight turn close via session.close reason + WS 1000.
    const first = client.connect();
    sockets[0].triggerOpen();
    sockets[0].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_idle_1',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
      })
    );
    await first;
    sockets[0].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.close',
        epoch: 1,
        code: 'idle_timeout',
        reason: IDLE_TIMEOUT_IN_FLIGHT_TURN_REASON,
      })
    );
    sockets[0].triggerClose(1000, IDLE_TIMEOUT_IN_FLIGHT_TURN_REASON);
    expect(onClose).toHaveBeenLastCalledWith(
      expect.objectContaining({
        code: 1000,
        protocolCode: 'idle_timeout',
        terminal: false,
        userMessage: interruptedFromEnvelope.userMessage,
      })
    );

    // 2. Subsequent ordinary idle close must not inherit prior interrupted-turn reason.
    const second = client.connect();
    sockets[1].triggerOpen();
    sockets[1].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_idle_1',
        epoch: 2,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
      })
    );
    await second;
    sockets[1].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.close',
        epoch: 2,
        code: 'idle_timeout',
        reason: 'session idle timeout exceeded',
      })
    );
    sockets[1].triggerClose(1000, 'idle_timeout');
    expect(onClose).toHaveBeenLastCalledWith(
      expect.objectContaining({
        code: 1000,
        protocolCode: 'idle_timeout',
        terminal: false,
        userMessage: ordinary.userMessage,
      })
    );
  });

  it('handles full voice_config_changed eviction sequence, clears stale resume identity, and opens a fresh session on first reconnect', async () => {
    const onClose = vi.fn<(info: VoiceCloseInfo) => void>();
    let uncertainCommit = false;
    const sockets: FakeWebSocket[] = [];
    const client = new VoiceWSClient(
      {
        onClose,
        getTurnState: () => ({
          uncertainCommit,
          unsentCapture: false,
          acceptedReceipt: false,
        }),
      },
      {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: (url, protocols) => {
          const s = new FakeWebSocket(url, protocols);
          sockets.push(s);
          return s as unknown as WebSocket;
        },
      }
    );

    const first = client.connect();
    sockets[0].triggerOpen();
    sockets[0].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_gemini_1',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
      })
    );
    await first;
    expect(client.currentSessionId).toBe('vs_gemini_1');

    // Real handler.go sequence: fatal session.error (recoverable: false + required message) followed by 1001("voice_config_changed").
    sockets[0].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 1,
        code: 'voice_config_changed',
        message: 'voice session closed because hub voice configuration changed',
        recoverable: false,
      })
    );
    sockets[0].triggerClose(1001, 'voice_config_changed');

    expect(onClose).toHaveBeenLastCalledWith(
      expect.objectContaining({
        code: 1001,
        errorCode: 'voice_config_changed',
        terminal: false,
        userMessage: 'Voice settings changed. Select the microphone to reconnect.',
      })
    );
    // Resume identity cleared immediately so the first reconnect opens a fresh session.
    expect(client.currentSessionId).toBeNull();
    expect(client.currentEpoch).toBe(0);

    // First explicit reconnect sends session.hello with NO stale session_id.
    const second = client.connect();
    sockets[1].triggerOpen();
    const hello = JSON.parse(sockets[1].sent[0] as string) as Record<string, unknown>;
    expect(hello.type).toBe('session.hello');
    expect(hello).not.toHaveProperty('session_id');
    sockets[1].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_openai_2',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
      })
    );
    await second;

    // With an uncertain commit in flight, eviction appends receipt-check guidance.
    uncertainCommit = true;
    sockets[1].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 1,
        code: 'voice_config_changed',
        message: 'voice session closed because hub voice configuration changed',
        recoverable: false,
      })
    );
    sockets[1].triggerClose(1001, 'voice_config_changed');
    expect(onClose).toHaveBeenLastCalledWith(
      expect.objectContaining({
        code: 1001,
        errorCode: 'voice_config_changed',
        terminal: false,
        userMessage:
          'Voice settings changed. Select the microphone to reconnect. Check the receipt panel before retrying.',
      })
    );
  });

  it('keeps generic 1001 neutral and preserves cross-version compatibility without parsing server strings', async () => {
    // New browser + Old Hub: Hub sends provider_error + 1001("provider_error") with config-changed prose.
    const onClose = vi.fn<(info: VoiceCloseInfo) => void>();
    const sockets: FakeWebSocket[] = [];
    const client = new VoiceWSClient(
      { onClose },
      {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: (url, protocols) => {
          const s = new FakeWebSocket(url, protocols);
          sockets.push(s);
          return s as unknown as WebSocket;
        },
      }
    );

    const p = client.connect();
    sockets[0].triggerOpen();
    sockets[0].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_old_hub',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
      })
    );
    await p;

    sockets[0].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 1,
        code: 'provider_error',
        message: 'voice session closed because hub voice configuration changed sk-secret-leak',
        recoverable: false,
      })
    );
    sockets[0].triggerClose(1001, 'provider_error');

    const closeInfo = onClose.mock.calls.at(-1)![0];
    expect(closeInfo.code).toBe(1001);
    expect(closeInfo.errorCode).toBeUndefined();
    expect(closeInfo.userMessage).toBe(
      'Voice session disconnected. Select the microphone to reconnect.'
    );
    expect(closeInfo.userMessage).not.toContain('Voice settings changed');
    expect(closeInfo.userMessage).not.toContain('sk-secret-leak');
    expect(client.currentSessionId).toBeNull();

    // Generic 1001 with an in-flight turn uses connection-lost turn copy.
    const inFlight = classifyVoiceClose(1001, '', undefined, undefined, undefined, {
      uncertainCommit: true,
      unsentCapture: false,
      acceptedReceipt: false,
    });
    expect(inFlight.userMessage).toContain('Check the receipt panel');
    expect(inFlight.userMessage).not.toContain('Voice settings changed');

    // Old browser + Updated Hub fallback: unknown error codes fall back to neutral copy cleanly.
    expect(formatSessionErrorMessage('voice_config_changed')).toBe(
      'Voice settings changed. Select the microphone to reconnect.'
    );
    expect(formatSessionErrorMessage('future_unknown_code' as never)).toBe(
      'Voice Mode encountered an error. Please try again.'
    );
  });

  it('negotiates play_retry_v1 and gates card.action attempt_id on negotiation', async () => {
    const sockets: FakeWebSocket[] = [];
    const client = new VoiceWSClient(
      {},
      {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        getCapabilities: () => ['play_retry_v1'],
        wsFactory: (url, protocols) => {
          const s = new FakeWebSocket(url, protocols);
          sockets.push(s);
          return s as unknown as WebSocket;
        },
      }
    );

    // 1. Upgraded Hub echoes play_retry_v1: true -> attempt_id sent on selected only.
    const p1 = client.connect();
    sockets[0].triggerOpen();
    expect(JSON.parse(sockets[0].sent[0] as string).capabilities).toEqual(['play_retry_v1']);
    sockets[0].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_pr_1',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        play_retry_v1: true,
      })
    );
    await p1;
    expect(client.playRetryNegotiated).toBe(true);

    expect(client.sendCardAction('m1', 'selected', 'pa-1')).toBe(true);
    expect(JSON.parse(sockets[0].sent.at(-1) as string)).toMatchObject({
      type: 'card.action',
      message_id: 'm1',
      action: 'selected',
      attempt_id: 'pa-1',
    });

    expect(client.sendCardAction('m1', 'dismissed', 'pa-ignored')).toBe(true);
    expect(JSON.parse(sockets[0].sent.at(-1) as string)).not.toHaveProperty('attempt_id');

    // Disconnect resets playRetryNegotiated.
    sockets[0].triggerClose(1006, 'drop');
    expect(client.playRetryNegotiated).toBe(false);

    // 2. Older Hub omits play_retry_v1 -> attempt_id omitted on wire.
    const p2 = client.connect();
    sockets[1].triggerOpen();
    sockets[1].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_pr_old',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
      })
    );
    await p2;
    expect(client.playRetryNegotiated).toBe(false);

    expect(client.sendCardAction('m1', 'selected', 'pa-2')).toBe(true);
    const oldWire = JSON.parse(sockets[1].sent.at(-1) as string) as Record<string, unknown>;
    expect(oldWire.action).toBe('selected');
    expect(oldWire).not.toHaveProperty('attempt_id');
  });

  it('gates sendFocus and sendClearFocus on session.ready capabilities echoing recall_focus_v1', async () => {
    const sockets: FakeWebSocket[] = [];
    const client = new VoiceWSClient(
      {},
      {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: (url, protocols) => {
          const sock = new FakeWebSocket(url, protocols);
          sockets.push(sock);
          return sock as unknown as WebSocket;
        },
        getCapabilities: () => ['recall_focus_v1'],
      }
    );

    // 1. Hub does not echo recall_focus_v1 -> focus/clear_focus blocked.
    const p1 = client.connect();
    sockets[0].triggerOpen();
    expect(JSON.parse(sockets[0].sent[0] as string)).toMatchObject({
      type: 'session.hello',
      capabilities: ['recall_focus_v1'],
    });
    sockets[0].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_rf_none',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
      })
    );
    await p1;
    sockets[0].sent = [];

    expect(client.recallFocusGranted).toBe(false);
    expect(client.sendFocus('m1')).toBe(false);
    expect(client.sendClearFocus()).toBe(false);
    expect(sockets[0].sent).toHaveLength(0);

    sockets[0].triggerClose(1006, 'drop');

    // 2. Hub echoes recall_focus_v1 -> focus/clear_focus sent normally.
    const p2 = client.connect();
    sockets[1].triggerOpen();
    sockets[1].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: 'vs_rf_yes',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        capabilities: ['spoken_confirm_v1', 'recall_focus_v1'],
      })
    );
    await p2;
    sockets[1].sent = [];

    expect(client.recallFocusGranted).toBe(true);
    expect(client.sendFocus('m1')).toBe(true);
    expect(client.sendClearFocus()).toBe(true);
    expect(sockets[1].sent.map((raw) => JSON.parse(raw as string))).toEqual([
      { v: 1, type: 'card.action', epoch: 1, message_id: 'm1', action: 'focus' },
      { v: 1, type: 'card.action', epoch: 1, action: 'clear_focus' },
    ]);

    // Disconnect resets recallFocusGranted.
    client.close('client_exit');
    expect(client.recallFocusGranted).toBe(false);
    expect(client.sendFocus('m1')).toBe(false);
  });

  it('gates replyStateV1Granted and sendSessionSilence on positive session.ready.capabilities confirmation', async () => {
    const sockets: FakeWebSocket[] = [];
    const client = new VoiceWSClient(
      {},
      {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: (u, p) => {
          const s = new FakeWebSocket(u, p);
          sockets.push(s);
          return s as unknown as WebSocket;
        },
        getCapabilities: () => ['reply_state_v1'],
      }
    );

    // 1. Hub omits reply_state_v1 -> sendSessionSilence is refused.
    const p1 = client.connect();
    sockets[0].triggerOpen();
    sockets[0].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: 'vs_rs_no',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        capabilities: ['spoken_confirm_v1', 'continuity'],
      })
    );
    await p1;
    sockets[0].sent = [];

    expect(client.replyStateV1Granted).toBe(false);
    expect(client.sendSessionSilence('audio_only')).toBe(false);
    expect(client.sendSessionSilence('all_pending')).toBe(false);
    expect(sockets[0].sent).toHaveLength(0);
    client.close('client_exit');

    // 2. Hub echoes reply_state_v1 -> sendSessionSilence sends normally.
    const p2 = client.connect();
    sockets[1].triggerOpen();
    sockets[1].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: 'vs_rs_yes',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        capabilities: ['spoken_confirm_v1', 'reply_state_v1'],
      })
    );
    await p2;
    sockets[1].sent = [];

    expect(client.replyStateV1Granted).toBe(true);
    expect(client.sendSessionSilence('audio_only')).toBe(true);
    expect(sockets[1].sent.map((raw) => JSON.parse(raw as string))).toEqual([
      { v: 1, type: 'session.silence', epoch: 1, scope: 'audio_only' },
    ]);

    // Disconnect resets replyStateV1Granted.
    client.close('client_exit');
    expect(client.replyStateV1Granted).toBe(false);
    expect(client.sendSessionSilence('all_pending')).toBe(false);
  });

  it('requires scion.voice.v1.ext + proactive + proactive_catchup_recap_v1 and revokes on grant loss across reconnect', async () => {
    const sockets: FakeWebSocket[] = [];
    const client = new VoiceWSClient(
      {},
      {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: (u, p) => {
          const s = new FakeWebSocket(u, p);
          sockets.push(s);
          return s as unknown as WebSocket;
        },
        getCapabilities: () => ['proactive', 'proactive_catchup_recap_v1'],
      }
    );

    // 1. Legacy subprotocol (scion.voice.v1) omits proactive_catchup_recap_v1 from session.hello
    // and never grants proactive_catchup_recap_v1 even if echoed.
    const p1 = client.connect();
    sockets[0].protocol = 'scion.voice.v1';
    sockets[0].triggerOpen();
    expect(JSON.parse(sockets[0].sent[0] as string)).toMatchObject({
      type: 'session.hello',
      capabilities: ['proactive'],
    });
    sockets[0].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: 'vs_pcr_1',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        capabilities: ['proactive', 'proactive_catchup_recap_v1'],
      })
    );
    await p1;
    expect(client.proactiveCatchupRecapGranted).toBe(false);
    client.close('client_exit');

    // 1b. scion.voice.v1.ext without proactive in requested capabilities omits proactive_catchup_recap_v1 from session.hello.
    const noProSockets: FakeWebSocket[] = [];
    const noProClient = new VoiceWSClient(
      {},
      {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: (u, p) => {
          const s = new FakeWebSocket(u, p);
          noProSockets.push(s);
          return s as unknown as WebSocket;
        },
        getCapabilities: () => ['proactive_catchup_recap_v1'],
      }
    );
    const pNoPro = noProClient.connect();
    noProSockets[0].protocol = 'scion.voice.v1.ext';
    noProSockets[0].triggerOpen();
    const noProHello = JSON.parse(noProSockets[0].sent[0] as string) as {
      capabilities?: string[];
    };
    expect(noProHello.capabilities ?? []).not.toContain('proactive_catchup_recap_v1');
    noProSockets[0].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: 'vs_pcr_nopro',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        capabilities: ['proactive_catchup_recap_v1'],
      })
    );
    await pNoPro;
    expect(noProClient.proactiveCatchupRecapGranted).toBe(false);
    noProClient.close('client_exit');

    // 2. scion.voice.v1.ext with proactive_catchup_recap_v1 alone (missing proactive) does NOT grant.
    const p2 = client.connect();
    sockets[1].protocol = 'scion.voice.v1.ext';
    sockets[1].triggerOpen();
    sockets[1].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: 'vs_pcr_2',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        capabilities: ['proactive_catchup_recap_v1'],
      })
    );
    await p2;
    expect(client.proactiveCatchupRecapGranted).toBe(false);
    client.close('client_exit');

    // 3. scion.voice.v1.ext with BOTH proactive and proactive_catchup_recap_v1 grants.
    const p3 = client.connect();
    sockets[2].protocol = 'scion.voice.v1.ext';
    sockets[2].triggerOpen();
    expect(JSON.parse(sockets[2].sent[0] as string)).toMatchObject({
      type: 'session.hello',
      capabilities: ['proactive', 'proactive_catchup_recap_v1'],
    });
    sockets[2].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: 'vs_pcr_3',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        capabilities: ['proactive', 'proactive_catchup_recap_v1'],
      })
    );
    await p3;
    expect(client.proactiveCatchupRecapGranted).toBe(true);

    // 4. Transport drop immediately revokes grant, and resume without token keeps it false (no sticky grant).
    sockets[2].triggerClose(1006, 'drop');
    expect(client.proactiveCatchupRecapGranted).toBe(false);

    const p4 = client.connect();
    sockets[3].protocol = 'scion.voice.v1.ext';
    sockets[3].triggerOpen();
    sockets[3].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: 'vs_pcr_3',
        epoch: 2,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        capabilities: ['proactive'],
      })
    );
    await p4;
    expect(client.proactiveCatchupRecapGranted).toBe(false);
    client.close('client_exit');
  });

  it('sendAppReadinessWithAck requires app_readiness_ack_v1, correlates (epoch, seq) acks, and fails closed on 4401/reconnect grant loss', async () => {
    const sockets: FakeWebSocket[] = [];
    const client = new VoiceWSClient(
      {},
      {
        wsFactory: (u, p) => {
          const s = new FakeWebSocket(u, p);
          sockets.push(s);
          return s as unknown as WebSocket;
        },
        getCapabilities: () => ['proactive', 'app_readiness_v1', 'app_readiness_ack_v1'],
      }
    );

    // 1. New Web / Old Hub (only app_readiness_v1 echoed): never sends seq, resolves false.
    const pOld = client.connect();
    sockets[0].protocol = 'scion.voice.v1.ext';
    sockets[0].triggerOpen();
    expect(JSON.parse(sockets[0].sent[0] as string)).toMatchObject({
      type: 'session.hello',
      capabilities: ['proactive', 'app_readiness_v1', 'app_readiness_ack_v1'],
    });
    sockets[0].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: 'vs_ack_old',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        capabilities: ['proactive', 'app_readiness_v1'],
      })
    );
    await pOld;
    expect(client.appReadinessGranted).toBe(true);
    expect(client.appReadinessAckGranted).toBe(false);
    const sentBeforeOld = sockets[0].sent.length;
    expect(await client.sendAppReadinessWithAck(true, true, 'mic_off')).toBe(false);
    expect(sockets[0].sent.length).toBe(sentBeforeOld);
    client.close('client_exit');

    // 2. Both New (app_readiness_v1 + app_readiness_ack_v1 echoed): correlates (epoch, seq) acks.
    const pReady = client.connect();
    sockets[1].protocol = 'scion.voice.v1.ext';
    sockets[1].triggerOpen();
    sockets[1].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: 'vs_ack_1',
        epoch: 2,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        capabilities: ['proactive', 'app_readiness_v1', 'app_readiness_ack_v1'],
      })
    );
    await pReady;
    expect(client.appReadinessAckGranted).toBe(true);

    const p1 = client.sendAppReadinessWithAck(true, true, 'mic_off');
    const sent1 = JSON.parse(sockets[1].sent[sockets[1].sent.length - 1] as string) as {
      type: string;
      epoch: number;
      seq: number;
    };
    expect(sent1.type).toBe('app.readiness');
    expect(sent1.epoch).toBe(2);
    expect(sent1.seq).toBe(1);

    // Mismatched seq does not settle p1; matching (epoch, seq) settles true.
    sockets[1].triggerMessage(
      JSON.stringify({ v: 1, type: 'app.readiness.ack', epoch: 2, seq: 99, ready: false })
    );
    sockets[1].triggerMessage(
      JSON.stringify({ v: 1, type: 'app.readiness.ack', epoch: 2, seq: 1, ready: true })
    );
    expect(await p1).toBe(true);

    // ready: false settles false.
    const p2 = client.sendAppReadinessWithAck(true, true, 'mic_off');
    sockets[1].triggerMessage(
      JSON.stringify({ v: 1, type: 'app.readiness.ack', epoch: 2, seq: 2, ready: false })
    );
    expect(await p2).toBe(false);

    // 4401 close settles any in-flight ack promise false immediately and drops grant.
    const p3 = client.sendAppReadinessWithAck(true, true, 'mic_off');
    sockets[1].triggerClose(4401, 'unauthorized');
    expect(await p3).toBe(false);
    expect(client.appReadinessAckGranted).toBe(false);

    // 3. Reconnect losing grant (epoch 3 omits app_readiness_ack_v1): no sticky grant, no seq sent.
    const pReconn = client.connect();
    sockets[2].protocol = 'scion.voice.v1.ext';
    sockets[2].triggerOpen();
    sockets[2].triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: 'vs_ack_2',
        epoch: 3,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        capabilities: ['proactive', 'app_readiness_v1'],
      })
    );
    await pReconn;
    expect(client.appReadinessAckGranted).toBe(false);
    const sentBeforeReconn = sockets[2].sent.length;
    expect(await client.sendAppReadinessWithAck(true, true, 'mic_off')).toBe(false);
    expect(sockets[2].sent.length).toBe(sentBeforeReconn);
    client.close('client_exit');
  });

  describe('session.ready epoch and identity fencing', () => {
    it.each<[label: string, sessionId: string, epoch: number]>([
      ['same session, lower epoch', 'vs_new_account', 1],
      ['same session, equal epoch (duplicate)', 'vs_new_account', 2],
      ['different session, lower epoch', 'vs_old_account', 1],
      ['different session, equal epoch', 'vs_old_account', 2],
      ['different session, higher epoch (unauthorized identity change)', 'vs_other_account', 3],
    ])(
      'fences %s before any side effect and keeps follow-on data fenced',
      async (label, staleSessionId, staleEpoch) => {
        const sockets: FakeWebSocket[] = [];
        const onReady = vi.fn();
        const onControlMessage = vi.fn();
        const onStateChange = vi.fn();
        const onPlaybackFrame = vi.fn<(frame: AudioFrame) => void>();
        const onProtocolError = vi.fn();

        const client = new VoiceWSClient(
          { onReady, onControlMessage, onStateChange, onPlaybackFrame, onProtocolError },
          {
            url: 'ws://localhost:8080/api/v1/voice/ws',
            wsFactory: (u, p) => {
              const s = new FakeWebSocket(u, p);
              sockets.push(s);
              return s as unknown as WebSocket;
            },
            getCapabilities: () => [
              'proactive',
              'app_readiness_v1',
              'app_readiness_ack_v1',
              'recall',
              'recall_focus_v1',
              'spoken_confirm_v1',
              'auto_turns',
              'diag_v1',
            ],
          }
        );

        const p = client.connect();
        sockets[0].protocol = 'scion.voice.v1.ext';
        sockets[0].triggerOpen();
        sockets[0].triggerMessage(
          JSON.stringify({
            v: 1,
            type: 'session.ready',
            session_id: 'vs_new_account',
            epoch: 2,
            audio: defaultAudioFormat(),
            credit_window_frames: 16,
            idle_timeout_ms: 60000,
            pending_count: 0,
            reconciled: true,
            auto_turns: true,
            recall: true,
            diag_v1: true,
            support_ref: 'vref-new-2',
            capabilities: [
              'proactive',
              'app_readiness_v1',
              'app_readiness_ack_v1',
              'recall',
              'recall_focus_v1',
              'spoken_confirm_v1',
              'auto_turns',
            ],
          })
        );
        await p;

        // Establish active playback generation 3 and an in-flight readiness ACK on epoch 2.
        sockets[0].triggerMessage(
          JSON.stringify({
            v: 1,
            type: 'playback.start',
            epoch: 2,
            playback_id: 'pb_active',
            stream_id: 1,
            generation: 3,
            audio: defaultAudioFormat(),
            total_frames: 4,
            start_seq: 0,
          })
        );
        const pendingAck = client.sendAppReadinessWithAck(true, true, 'mic_off');
        const sentAckReq = JSON.parse(sockets[0].sent[sockets[0].sent.length - 1] as string) as {
          type: string;
          epoch: number;
          seq: number;
        };
        expect(sentAckReq).toMatchObject({ type: 'app.readiness', epoch: 2, seq: 1 });

        onReady.mockClear();
        onControlMessage.mockClear();
        onStateChange.mockClear();
        onPlaybackFrame.mockClear();

        sockets[0].triggerMessage(
          JSON.stringify({
            v: 1,
            type: 'session.ready',
            session_id: staleSessionId,
            epoch: staleEpoch,
            audio: { ...defaultAudioFormat(), sample_rate_hz: 16000 },
            credit_window_frames: 4,
            idle_timeout_ms: 30000,
            pending_count: 9,
            reconciled: true,
            auto_turns: false,
            recall: false,
            diag_v1: false,
            support_ref: 'vref-fenced',
            capabilities: [],
          })
        );

        // Zero side effects: identity, epoch, audio, credit window, capabilities, callbacks unchanged.
        expect(client.currentSessionId, label).toBe('vs_new_account');
        expect(client.currentEpoch, label).toBe(2);
        expect(client.connectionState, label).toBe('connected');
        expect(client.audioFormat.sample_rate_hz, label).toBe(24000);
        expect(client.creditWindow, label).toBe(16);
        expect(client.autoTurnsGranted, label).toBe(true);
        expect(client.recallGranted, label).toBe(true);
        expect(client.recallFocusGranted, label).toBe(true);
        expect(client.spokenConfirmGranted, label).toBe(true);
        expect(client.appReadinessAckGranted, label).toBe(true);
        expect(client.diagV1Granted, label).toBe(true);
        expect(client.currentSupportRef, label).toBe('vref-new-2');
        expect(onReady, label).not.toHaveBeenCalled();
        expect(onControlMessage, label).not.toHaveBeenCalled();
        expect(onStateChange, label).not.toHaveBeenCalled();
        expect(onProtocolError, label).not.toHaveBeenCalled();

        // Pending readiness ACK must NOT have been settled by the fenced session.ready.
        const ackRace = await Promise.race([
          pendingAck.then((v) => `settled:${String(v)}`),
          Promise.resolve('pending'),
        ]);
        expect(ackRace, label).toBe('pending');

        // Active playback generation (3) must NOT have been reset.
        sockets[0].triggerMessage(
          encodeAudioFrame({
            version: 1,
            kind: FrameKind.Playback,
            flags: 0,
            streamId: 1,
            epoch: 2,
            generation: 2,
            sequence: 0,
            payload: new Uint8Array([1, 2]),
          })
        );
        sockets[0].triggerMessage(
          encodeAudioFrame({
            version: 1,
            kind: FrameKind.Playback,
            flags: 0,
            streamId: 1,
            epoch: 1,
            generation: 3,
            sequence: 0,
            payload: new Uint8Array([3, 4]),
          })
        );
        expect(onPlaybackFrame, label).not.toHaveBeenCalled();

        sockets[0].triggerMessage(
          encodeAudioFrame({
            version: 1,
            kind: FrameKind.Playback,
            flags: 0,
            streamId: 1,
            epoch: 2,
            generation: 3,
            sequence: 1,
            payload: new Uint8Array([5, 6]),
          })
        );
        expect(onPlaybackFrame, label).toHaveBeenCalledTimes(1);
        expect(onPlaybackFrame.mock.calls[0][0]).toMatchObject({ epoch: 2, generation: 3 });

        // Stale follow-on control data (epoch 1 and epoch 3) stays fenced.
        sockets[0].triggerMessage(
          JSON.stringify({
            v: 1,
            type: 'answer.source',
            epoch: 1,
            utterance_id: 'utt_stale_1',
            request_id: 'r_stale_1',
            state: 'verified',
            answer_kind: 'recall',
            as_of: '2026-12-22T22:43:00Z',
          })
        );
        sockets[0].triggerMessage(
          JSON.stringify({
            v: 1,
            type: 'answer.source',
            epoch: 3,
            utterance_id: 'utt_stale_3',
            request_id: 'r_stale_3',
            state: 'verified',
            answer_kind: 'recall',
            as_of: '2026-12-22T22:43:00Z',
          })
        );
        expect(onControlMessage, label).not.toHaveBeenCalled();

        // Valid current-epoch (epoch 2) data and readiness ACK still work normally.
        sockets[0].triggerMessage(
          JSON.stringify({
            v: 1,
            type: 'answer.source',
            epoch: 2,
            utterance_id: 'utt_valid_2',
            request_id: 'r_valid_2',
            state: 'verified',
            answer_kind: 'recall',
            as_of: '2026-12-22T22:44:00Z',
          })
        );
        expect(onControlMessage, label).toHaveBeenCalledTimes(1);
        expect(onControlMessage.mock.calls[0][0]).toMatchObject({
          type: 'answer.source',
          epoch: 2,
          utterance_id: 'utt_valid_2',
        });

        sockets[0].triggerMessage(
          JSON.stringify({ v: 1, type: 'app.readiness.ack', epoch: 2, seq: 1, ready: true })
        );
        expect(await pendingAck).toBe(true);
        client.close('client_exit');
      }
    );

    it('preserves legitimate same-socket epoch advancement (1 -> 2) for the same session', async () => {
      const sockets: FakeWebSocket[] = [];
      const onReady = vi.fn();
      const onControlMessage = vi.fn();

      const client = new VoiceWSClient(
        { onReady, onControlMessage },
        {
          url: 'ws://localhost:8080/api/v1/voice/ws',
          wsFactory: (u, p) => {
            const s = new FakeWebSocket(u, p);
            sockets.push(s);
            return s as unknown as WebSocket;
          },
          getCapabilities: () => [
            'proactive',
            'app_readiness_v1',
            'app_readiness_ack_v1',
            'recall',
          ],
        }
      );

      const p = client.connect();
      sockets[0].protocol = 'scion.voice.v1.ext';
      sockets[0].triggerOpen();
      sockets[0].triggerMessage(
        JSON.stringify({
          v: 1,
          type: 'session.ready',
          session_id: 'vs_same',
          epoch: 1,
          audio: defaultAudioFormat(),
          credit_window_frames: 12,
          idle_timeout_ms: 60000,
          pending_count: 0,
          reconciled: true,
          capabilities: ['proactive', 'app_readiness_v1', 'app_readiness_ack_v1'],
        })
      );
      await p;

      const epoch1Ack = client.sendAppReadinessWithAck(true, true, 'mic_off');
      onReady.mockClear();
      onControlMessage.mockClear();

      // Same-socket legitimate epoch advancement: vs_same 1 -> 2.
      sockets[0].triggerMessage(
        JSON.stringify({
          v: 1,
          type: 'session.ready',
          session_id: 'vs_same',
          epoch: 2,
          audio: defaultAudioFormat(),
          credit_window_frames: 20,
          idle_timeout_ms: 60000,
          pending_count: 0,
          reconciled: true,
          recall: true,
          capabilities: ['proactive', 'app_readiness_v1', 'app_readiness_ack_v1', 'recall'],
        })
      );

      expect(await epoch1Ack).toBe(false);
      expect(client.currentSessionId).toBe('vs_same');
      expect(client.currentEpoch).toBe(2);
      expect(client.creditWindow).toBe(20);
      expect(client.recallGranted).toBe(true);
      expect(onReady).toHaveBeenCalledTimes(1);
      expect(onReady.mock.calls[0][0]).toMatchObject({ session_id: 'vs_same', epoch: 2 });
      expect(onControlMessage).toHaveBeenCalledTimes(1);

      // Old epoch-1 data is now fenced; new epoch-2 data is delivered.
      onControlMessage.mockClear();
      sockets[0].triggerMessage(
        JSON.stringify({
          v: 1,
          type: 'answer.source',
          epoch: 1,
          utterance_id: 'utt_old_1',
          request_id: 'r_old_1',
          state: 'verified',
          answer_kind: 'recall',
          as_of: '2026-12-22T22:45:00Z',
        })
      );
      expect(onControlMessage).not.toHaveBeenCalled();

      sockets[0].triggerMessage(
        JSON.stringify({
          v: 1,
          type: 'answer.source',
          epoch: 2,
          utterance_id: 'utt_new_2',
          request_id: 'r_new_2',
          state: 'verified',
          answer_kind: 'recall',
          as_of: '2026-12-22T22:45:05Z',
        })
      );
      expect(onControlMessage).toHaveBeenCalledTimes(1);
      expect(onControlMessage.mock.calls[0][0]).toMatchObject({
        type: 'answer.source',
        epoch: 2,
        utterance_id: 'utt_new_2',
      });
      client.close('client_exit');
    });

    it('preserves fresh authorized handshake at epoch 1 after account_teardown resetSession without a global high-water mark', async () => {
      const sockets: FakeWebSocket[] = [];
      const onReady = vi.fn();
      const onControlMessage = vi.fn();

      const client = new VoiceWSClient(
        { onReady, onControlMessage },
        {
          url: 'ws://localhost:8080/api/v1/voice/ws',
          wsFactory: (u, p) => {
            const s = new FakeWebSocket(u, p);
            sockets.push(s);
            return s as unknown as WebSocket;
          },
          getCapabilities: () => ['recall', 'recall_focus_v1'],
        }
      );

      // Establish initial session at a high epoch (5).
      const p1 = client.connect();
      sockets[0].triggerOpen();
      sockets[0].triggerMessage(
        JSON.stringify({
          v: 1,
          type: 'session.ready',
          session_id: 'vs_old_account',
          epoch: 5,
          audio: defaultAudioFormat(),
          credit_window_frames: 12,
          idle_timeout_ms: 60000,
          pending_count: 0,
          reconciled: true,
          recall: true,
          capabilities: ['recall', 'recall_focus_v1'],
        })
      );
      await p1;
      expect(client.currentSessionId).toBe('vs_old_account');
      expect(client.currentEpoch).toBe(5);

      // Account teardown clears session identity and epoch.
      client.resetSession();
      expect(client.currentSessionId).toBeNull();
      expect(client.currentEpoch).toBe(0);
      expect(client.connectionState).toBe('disconnected');

      onReady.mockClear();
      onControlMessage.mockClear();

      // Fresh authorized handshake after teardown at epoch 1 must be accepted.
      const p2 = client.connect();
      sockets[1].triggerOpen();
      const hello2 = JSON.parse(sockets[1].sent[0] as string) as Record<string, unknown>;
      expect(hello2.type).toBe('session.hello');
      expect(hello2.session_id).toBeUndefined();

      sockets[1].triggerMessage(
        JSON.stringify({
          v: 1,
          type: 'session.ready',
          session_id: 'vs_new_account',
          epoch: 1,
          audio: defaultAudioFormat(),
          credit_window_frames: 12,
          idle_timeout_ms: 60000,
          pending_count: 0,
          reconciled: true,
          recall: true,
          capabilities: ['recall', 'recall_focus_v1'],
        })
      );
      await p2;

      expect(client.currentSessionId).toBe('vs_new_account');
      expect(client.currentEpoch).toBe(1);
      expect(client.connectionState).toBe('connected');
      expect(onReady).toHaveBeenCalledTimes(1);
      expect(onReady.mock.calls[0][0]).toMatchObject({ session_id: 'vs_new_account', epoch: 1 });

      // Stale epoch-5 data is fenced; valid epoch-1 data is delivered.
      onControlMessage.mockClear();
      sockets[1].triggerMessage(
        JSON.stringify({
          v: 1,
          type: 'answer.source',
          epoch: 5,
          utterance_id: 'utt_old_5',
          request_id: 'r_old_5',
          state: 'verified',
          answer_kind: 'recall',
          as_of: '2026-12-22T22:46:00Z',
        })
      );
      expect(onControlMessage).not.toHaveBeenCalled();

      sockets[1].triggerMessage(
        JSON.stringify({
          v: 1,
          type: 'answer.source',
          epoch: 1,
          utterance_id: 'utt_fresh_1',
          request_id: 'r_fresh_1',
          state: 'verified',
          answer_kind: 'recall',
          as_of: '2026-12-22T22:46:05Z',
        })
      );
      expect(onControlMessage).toHaveBeenCalledTimes(1);
      expect(onControlMessage.mock.calls[0][0]).toMatchObject({
        type: 'answer.source',
        epoch: 1,
        utterance_id: 'utt_fresh_1',
      });
      client.close('client_exit');
    });
  });
});
