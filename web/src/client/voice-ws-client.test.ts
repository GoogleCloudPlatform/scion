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
  VOICE_WS_SUBPROTOCOL,
  defaultAudioFormat,
  encodeAudioFrame,
  type AudioFrame,
} from './voice-protocol.js';
import {
  VoiceWSClient,
  buildVoiceWebSocketUrl,
  classifyVoiceClose,
  type VoiceCloseInfo,
} from './voice-ws-client.js';

class FakeWebSocket {
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSING = 2;
  static readonly CLOSED = 3;

  readonly url: string;
  readonly protocols: string[];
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

  it('completes session.hello -> session.ready handshake with scion.voice.v1 subprotocol', async () => {
    let createdSocket: FakeWebSocket | null = null;
    const client = new VoiceWSClient(
      {},
      {
        url: 'wss://hub.example.com/api/v1/voice/ws',
        wsFactory: (url, protocols) => {
          createdSocket = new FakeWebSocket(url, protocols);
          return createdSocket as unknown as WebSocket;
        },
      }
    );

    const connectPromise = client.connect();
    expect(createdSocket).not.toBeNull();
    expect(createdSocket!.protocols).toEqual([VOICE_WS_SUBPROTOCOL]);
    expect(createdSocket!.binaryType).toBe('arraybuffer');

    createdSocket!.triggerOpen();
    expect(createdSocket!.sent).toHaveLength(1);
    const hello = JSON.parse(createdSocket!.sent[0] as string) as Record<string, unknown>;
    expect(hello.type).toBe('session.hello');
    expect(hello.client_kind).toBe('web');
    expect(hello.v).toBe(1);

    createdSocket!.triggerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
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
});
