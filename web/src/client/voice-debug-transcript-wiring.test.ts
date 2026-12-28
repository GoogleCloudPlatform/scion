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
 * WebSocket and controller wiring for the debug transcript lease
 * (`ptone/scion#12597`, S2b). Synthetic frames only: no network, no
 * microphone, no model calls. Capture stays disabled by default.
 */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { resetServerFlagStateForTests, setServerFlags } from '../utils/feature-flags.js';
import { VOICE_DEBUG_TRANSCRIPT_FLAG } from '../utils/feature-flags.js';
import { VoiceAudioError } from './voice-audio.js';
import { VoiceController } from './voice-controller.js';
import {
  VoiceDebugTranscriptController,
  resetVoiceDebugTranscriptControllerForTests,
} from './voice-debug-transcript-controller.js';
import {
  FrameKind,
  VOICE_WS_EXT_SUBPROTOCOL,
  VOICE_WS_SUBPROTOCOL,
  defaultAudioFormat,
  encodeAudioFrame,
} from './voice-protocol.js';
import { VoiceWSClient } from './voice-ws-client.js';
import { CountingAudioEngine, RecordingSocket } from './testing/voice-fakes.js';

const BAD = '{"v":1,"type":"debug.transcript.state"}';
const CUTOFF = '2026-12-23T05:15:00Z';
const state = (over: Record<string, unknown> = {}): string =>
  JSON.stringify({
    v: 1,
    type: 'debug.transcript.state',
    epoch: 1,
    active: true,
    capture_expires_at: CUTOFF,
    ...over,
  });

class ProtoSocket extends RecordingSocket {
  protocol: string;
  readyEpoch = 1;
  constructor(protocol: string) {
    super();
    this.protocol = protocol;
  }
  ready(caps: string[], epoch = 1): void {
    this.readyEpoch = epoch;
    this.onopen?.(new Event('open'));
    this.receive(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: caps,
        session_id: 'vs_dbg_1',
        epoch,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
      })
    );
  }
}

describe('debug transcript WS client wiring (S2b)', () => {
  beforeEach(() => {
    setServerFlags({ [VOICE_DEBUG_TRANSCRIPT_FLAG]: true });
  });
  afterEach(() => {
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
  });

  function client(
    protocol: string,
    onDebug: (raw: unknown, granted: boolean) => void,
    onProtocolError = vi.fn()
  ): { client: VoiceWSClient; socket: () => ProtoSocket; protocolError: typeof onProtocolError } {
    let sock: ProtoSocket | null = null;
    const c = new VoiceWSClient(
      { onDebugTranscriptState: onDebug, onProtocolError },
      {
        url: 'ws://localhost/api/v1/voice/ws',
        getCapabilities: () => ['continuity', 'debug_transcript_v1'],
        wsFactory: () => {
          sock = new ProtoSocket(protocol);
          return sock as unknown as WebSocket;
        },
      }
    );
    return { client: c, socket: () => sock!, protocolError: onProtocolError };
  }

  it('W5 hello carries debug_transcript_v1 only on the ext subprotocol', async () => {
    const ext = client(VOICE_WS_EXT_SUBPROTOCOL, vi.fn());
    const p1 = ext.client.connect();
    ext.socket().ready(['debug_transcript_v1']);
    await p1;
    expect(ext.socket().helloMessages[0].capabilities).toContain('debug_transcript_v1');
    expect(ext.client.debugTranscriptGranted).toBe(true);

    const plain = client(VOICE_WS_SUBPROTOCOL, vi.fn());
    const p2 = plain.client.connect();
    plain.socket().ready(['debug_transcript_v1']);
    await p2;
    expect(plain.socket().helloMessages[0].capabilities).not.toContain('debug_transcript_v1');
    expect(plain.client.debugTranscriptGranted).toBe(false);
  });

  it('W1 a malformed frame reaches the callback and is not a protocol error', async () => {
    const seen: Array<[unknown, boolean]> = [];
    const c = client(VOICE_WS_EXT_SUBPROTOCOL, (raw, g) => seen.push([raw, g]));
    const p = c.client.connect();
    c.socket().ready(['debug_transcript_v1']);
    await p;
    // Wrong epoch and missing fields: generic validation would drop it.
    c.socket().receive(state({ epoch: 99, active: 'x', capture_expires_at: undefined }));
    expect(seen).toHaveLength(1);
    expect(seen[0][1]).toBe(true);
    expect(c.protocolError).not.toHaveBeenCalled();
    expect(c.client.connectionState).toBe('connected');
    expect(c.client.currentSessionId).toBe('vs_dbg_1');
  });

  it('routes the frame as ungranted when the capability was not echoed', async () => {
    const seen: boolean[] = [];
    const c = client(VOICE_WS_EXT_SUBPROTOCOL, (_r, g) => seen.push(g));
    const p = c.client.connect();
    c.socket().ready([]);
    await p;
    c.socket().receive(state());
    expect(seen).toEqual([false]);
  });

  it('sendDebugPlaybackStatus is a no-op unless granted and current-epoch', async () => {
    const c = client(VOICE_WS_EXT_SUBPROTOCOL, vi.fn());
    const p = c.client.connect();
    c.socket().ready(['debug_transcript_v1'], 3);
    await p;
    const frame = { v: 1, type: 'debug.playback.status', epoch: 3, cue_playback: 'ok' } as const;
    expect(c.client.sendDebugPlaybackStatus({ ...frame, epoch: 2 })).toBe(false);
    expect(c.client.sendDebugPlaybackStatus(frame)).toBe(true);
    expect(c.socket().controls('debug.playback.status')).toEqual([frame]);

    const ungranted = client(VOICE_WS_EXT_SUBPROTOCOL, vi.fn());
    const p2 = ungranted.client.connect();
    ungranted.socket().ready([], 3);
    await p2;
    expect(ungranted.client.sendDebugPlaybackStatus(frame)).toBe(false);
  });
});

describe('debug transcript controller wiring (S2b)', () => {
  let sockets: ProtoSocket[];
  let controller: VoiceController;
  let debug: VoiceDebugTranscriptController;
  let fetchMock: ReturnType<typeof vi.fn<(url: unknown) => Promise<Response>>>;
  let granted: string[];

  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(Date.parse('2026-12-23T05:05:00Z'));
    setServerFlags({ [VOICE_DEBUG_TRANSCRIPT_FLAG]: true });
    sockets = [];
    granted = ['debug_transcript_v1'];
    fetchMock = vi.fn<(url: unknown) => Promise<Response>>();
    vi.stubGlobal('fetch', fetchMock);
    debug = new VoiceDebugTranscriptController({ createChannel: () => null });
    controller = new VoiceController({
      audioEngine: new CountingAudioEngine(),
      wsOptions: {
        url: 'ws://localhost/api/v1/voice/ws',
        wsFactory: () => {
          const s = new ProtoSocket(VOICE_WS_EXT_SUBPROTOCOL);
          sockets.push(s);
          queueMicrotask(() => s.ready(granted, sockets.length));
          return s as unknown as WebSocket;
        },
      },
    });
  });
  afterEach(() => {
    controller.destroyForTests();
    debug.dispose();
    resetVoiceDebugTranscriptControllerForTests();
    vi.unstubAllGlobals();
    vi.useRealTimers();
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
  });

  const status = (over: Record<string, unknown> = {}): Response =>
    new Response(
      JSON.stringify({
        active: true,
        log_session_id: 'dbg_a',
        started_at: '2026-12-23T05:00:00Z',
        capture_expires_at: CUTOFF,
        expires_at: '2026-12-23T06:00:00Z',
        stopped_at: null,
        stop_reason: null,
        entry_count: 0,
        storage_cap_reached: false,
        ...over,
      }),
      { status: 200, headers: { 'Content-Type': 'application/json' } }
    );

  async function startActive(): Promise<ProtoSocket> {
    fetchMock.mockImplementation(() => Promise.resolve(status()));
    await controller.connect();
    expect(await debug.startLog()).toBe(true);
    const s = sockets[0];
    s.receive(state());
    return s;
  }

  /** Drives one failed reply playback so the controller reports its outcome. */
  function failPlayback(s: ProtoSocket, generation: number): void {
    s.receive(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: s.readyEpoch,
        playback_id: `pb_${generation}`,
        stream_id: generation,
        generation,
        kind: 'reply',
        audio: defaultAudioFormat(),
        start_seq: 0,
      })
    );
    s.receive(
      JSON.stringify({
        v: 1,
        type: 'playback.end',
        epoch: s.readyEpoch,
        playback_id: `pb_${generation}`,
        generation,
        reason: 'error',
        last_sent_seq: 0,
      })
    );
  }

  it('W2/W3 reports once while authorized, then a malformed frame silences reporting', async () => {
    const s = await startActive();
    failPlayback(s, 1);
    expect(s.controls('debug.playback.status')).toHaveLength(1);
    expect(s.controls('debug.playback.status')[0]).toMatchObject({
      epoch: 1,
      speech_playback: 'failed',
    });

    const before = s.totalSent;
    s.receive(state({ active: true, stop_reason: 'user_stopped' }));
    expect(debug.canReportPlaybackStatus()).toBe(false);
    failPlayback(s, 2);
    expect(s.controls('debug.playback.status')).toHaveLength(1);
    // The fence neither closes the socket nor sends anything else.
    expect(s.readyState).toBe(RecordingSocket.OPEN);
    expect(s.totalSent).toBe(before);
  });

  it('W6 a stale HTTP active status cannot re-enable reporting after a fence', async () => {
    const s = await startActive();
    expect(debug.canReportPlaybackStatus()).toBe(true);
    s.receive(state({ capture_expires_at: 'not-a-date' }));
    expect(debug.canReportPlaybackStatus()).toBe(false);
    await debug.fetchStatus();
    expect(debug.getState().status.active).toBe(true);
    expect(debug.canReportPlaybackStatus()).toBe(false);
  });

  it('W4 session.ready without the capability fences an active lease', async () => {
    const s = await startActive();
    expect(debug.canReportPlaybackStatus()).toBe(true);
    granted = [];
    s.drop();
    await controller.connect();
    const next = sockets[1];
    expect(next.helloMessages[0].capabilities).toContain('debug_transcript_v1');
    next.receive(state({ epoch: next.readyEpoch }));
    failPlayback(next, 1);
    expect(next.controls('debug.playback.status')).toHaveLength(0);
    expect(debug.canReportPlaybackStatus()).toBe(false);
  });

  it('a socket drop fences the lease and a reconnect never auto-restarts it', async () => {
    const s = await startActive();
    s.drop();
    expect(debug.canReportPlaybackStatus()).toBe(false);
    await controller.connect();
    const next = sockets[1];
    next.receive(state({ epoch: next.readyEpoch }));
    failPlayback(next, 1);
    expect(next.controls('debug.playback.status')).toHaveLength(0);
  });

  it('an explicit Start after a fence re-enables reporting for the next active frame', async () => {
    const s = await startActive();
    s.receive('{"v":1,"type":"debug.transcript.state"}');
    expect(debug.canReportPlaybackStatus()).toBe(false);
    expect(await debug.startLog()).toBe(true);
    s.receive(state({ epoch: 2 }));
    expect(debug.canReportPlaybackStatus()).toBe(true);
  });

  it('a failed Start after a fence never re-arms, even with HTTP active and a later WS active frame', async () => {
    const s = await startActive();
    s.receive(state({ stop_reason: 'user_stopped' })); // malformed -> fence
    fetchMock.mockImplementation((url: unknown) =>
      Promise.resolve(
        String(url).endsWith('/start')
          ? new Response('{}', { status: 503, headers: { 'Content-Type': 'application/json' } })
          : status()
      )
    );
    expect(await debug.startLog()).toBe(false);
    s.drop();
    await controller.connect();
    const next = sockets[1];
    await debug.fetchStatus();
    next.receive(state({ epoch: next.readyEpoch }));
    failPlayback(next, 1);
    expect(next.controls('debug.playback.status')).toHaveLength(0);
    expect(debug.canReportPlaybackStatus()).toBe(false);
  });

  it('a WS active frame racing ahead of the Start response reports only after Start succeeds', async () => {
    const s = await startActive();
    s.receive('{"v":1,"type":"debug.transcript.state"}');
    let release: (r: Response) => void = () => undefined;
    fetchMock.mockImplementation((url: unknown) =>
      String(url).endsWith('/start')
        ? new Promise<Response>((r) => {
            release = r;
          })
        : Promise.resolve(status())
    );
    const starting = debug.startLog();
    s.receive(state());
    failPlayback(s, 1);
    expect(s.controls('debug.playback.status')).toHaveLength(0);
    release(status());
    expect(await starting).toBe(true);
    failPlayback(s, 2);
    expect(s.controls('debug.playback.status')).toHaveLength(1);
  });

  it('a Start superseded by a fence while in flight does not re-arm', async () => {
    const s = await startActive();
    s.receive(BAD);
    let release: (r: Response) => void = () => undefined;
    fetchMock.mockImplementation((url: unknown) =>
      String(url).endsWith('/start')
        ? new Promise<Response>((r) => {
            release = r;
          })
        : Promise.resolve(status())
    );
    const starting = debug.startLog();
    s.receive(BAD); // malformed again while the Start is in flight
    release(status());
    await starting;
    s.receive(state());
    failPlayback(s, 1);
    expect(s.controls('debug.playback.status')).toHaveLength(0);
    expect(debug.canReportPlaybackStatus()).toBe(false);
  });

  it('valid frames for a non-current ready epoch are ignored; malformed still fences', async () => {
    const s = await startActive();
    s.receive(state({ epoch: 5, active: false })); // future epoch must not poison state
    s.receive(state({ epoch: 0 + 1, capture_expires_at: CUTOFF }));
    expect(debug.canReportPlaybackStatus()).toBe(true);
    failPlayback(s, 1);
    expect(s.controls('debug.playback.status')).toHaveLength(1);
    s.receive(state({ epoch: 'bad' }));
    expect(debug.canReportPlaybackStatus()).toBe(false);
  });

  it('late playback from epoch A is never reported under epoch B', async () => {
    const s = await startActive();
    s.receive(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_a',
        stream_id: 1,
        generation: 1,
        kind: 'reply',
        audio: defaultAudioFormat(),
        start_seq: 0,
      })
    );
    s.drop();
    expect(await controller.connect()).toBeUndefined();
    const next = sockets[1];
    expect(debug.canReportPlaybackStatus()).toBe(false);
    // Re-arm for B with a genuine Start, then A's playback ends late under B.
    expect(await debug.startLog()).toBe(true);
    next.receive(state({ epoch: next.readyEpoch }));
    next.receive(
      JSON.stringify({
        v: 1,
        type: 'playback.end',
        epoch: next.readyEpoch,
        playback_id: 'pb_a',
        generation: 1,
        reason: 'error',
        last_sent_seq: 0,
      })
    );
    expect(debug.canReportPlaybackStatus()).toBe(true);
    expect(next.controls('debug.playback.status')).toHaveLength(0);
  });

  const pbStart = (s: ProtoSocket, g: number): void =>
    s.receive(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: s.readyEpoch,
        playback_id: `pb_${g}`,
        stream_id: g,
        generation: g,
        kind: 'reply',
        audio: defaultAudioFormat(),
        start_seq: 0,
      })
    );
  const pbEnd = (s: ProtoSocket, g: number): void =>
    s.receive(
      JSON.stringify({
        v: 1,
        type: 'playback.end',
        epoch: s.readyEpoch,
        playback_id: `pb_${g}`,
        generation: g,
        reason: 'error',
        last_sent_seq: 0,
      })
    );
  const stopFrame = (): string =>
    state({ active: false, stop_reason: 'user_stopped', capture_expires_at: undefined });

  it('binds playback to the capture lease on one socket epoch (A stop, Start B)', async () => {
    const s = await startActive();
    pbStart(s, 1); // pb_A under lease A
    s.receive(stopFrame());
    expect(await debug.startLog()).toBe(true); // Start B, same socket epoch
    s.receive(state());
    pbEnd(s, 1); // late pb_A
    expect(s.controls('debug.playback.status')).toHaveLength(0);
    pbStart(s, 2); // fresh pb_B
    pbEnd(s, 2);
    expect(s.controls('debug.playback.status')).toHaveLength(1);
  });

  it('playback that started before Start emits nothing under the later lease', async () => {
    const s = await startActive();
    s.receive(stopFrame());
    pbStart(s, 1); // lease stopped: never bound
    expect(await debug.startLog()).toBe(true);
    s.receive(state());
    pbEnd(s, 1);
    expect(s.controls('debug.playback.status')).toHaveLength(0);
  });

  it('a stopped lease emits nothing for playback that starts and ends while stopped', async () => {
    const s = await startActive();
    s.receive(stopFrame());
    pbStart(s, 1);
    pbEnd(s, 1);
    expect(s.controls('debug.playback.status')).toHaveLength(0);
  });

  it('a deferred active frame from a lost socket never applies after reconnect and Start', async () => {
    const s = await startActive();
    s.receive(BAD);
    s.receive(state()); // ignored, deferred
    s.drop();
    await controller.connect();
    const next = sockets[1];
    expect(await debug.startLog()).toBe(true); // Start, but no new frame
    pbStart(next, 1);
    pbEnd(next, 1);
    expect(next.controls('debug.playback.status')).toHaveLength(0);
  });

  it('on a fresh wire, playback that starts before the Start response succeeds is never reported', async () => {
    fetchMock.mockImplementation(() => Promise.resolve(status()));
    await controller.connect();
    const s = sockets[0];
    let release: (r: Response) => void = () => undefined;
    fetchMock.mockImplementation(
      () =>
        new Promise<Response>((r) => {
          release = r;
        })
    );
    const starting = debug.startLog();
    s.receive(state()); // WS active before the HTTP Start succeeded
    pbStart(s, 1); // before_HTTP_success
    release(status());
    expect(await starting).toBe(true);
    pbEnd(s, 1);
    expect(s.controls('debug.playback.status')).toHaveLength(0);
    pbStart(s, 2); // after_HTTP_success
    pbEnd(s, 2);
    expect(s.controls('debug.playback.status')).toHaveLength(1);
  });

  it('never reports when no debug controller gate is registered (fail closed)', async () => {
    fetchMock.mockImplementation(() => Promise.resolve(status()));
    debug.dispose();
    await controller.connect();
    sockets[0].receive(state());
    failPlayback(sockets[0], 1);
    expect(sockets[0].controls('debug.playback.status')).toHaveLength(0);
  });

  describe('Slice 2 browser playback reason parity and exclusions', () => {
    function startKind(
      s: ProtoSocket,
      kind: 'cue' | 'reply' | 'receipt' | 'proactive_update' | 'proactive_digest',
      generation: number
    ): void {
      s.receive(
        JSON.stringify({
          v: 1,
          type: 'playback.start',
          epoch: s.readyEpoch,
          playback_id: `pb_${kind}_${generation}`,
          stream_id: generation,
          generation,
          kind,
          audio: defaultAudioFormat(),
          start_seq: 0,
        })
      );
    }

    function endKind(
      s: ProtoSocket,
      kind: 'cue' | 'reply' | 'receipt' | 'proactive_update' | 'proactive_digest',
      generation: number,
      reason: 'generated' | 'cancelled' | 'error'
    ): void {
      s.receive(
        JSON.stringify({
          v: 1,
          type: 'playback.end',
          epoch: s.readyEpoch,
          playback_id: `pb_${kind}_${generation}`,
          generation,
          reason,
          last_sent_seq: reason === 'generated' ? -1 : 0,
        })
      );
    }

    it('emits browser interrupted on cancelled reply and omits unknown error reasons', async () => {
      const s = await startActive();
      startKind(s, 'reply', 1);
      endKind(s, 'reply', 1, 'cancelled');
      startKind(s, 'reply', 2);
      endKind(s, 'reply', 2, 'error');
      startKind(s, 'cue', 3);
      endKind(s, 'cue', 3, 'generated');

      const frames = s.controls('debug.playback.status');
      expect(frames).toHaveLength(3);
      expect(frames[0]).toEqual({
        v: 1,
        type: 'debug.playback.status',
        epoch: 1,
        playback_id: 'pb_reply_1',
        generation: 1,
        speech_playback: 'interrupted',
        reason: 'interrupted',
      });
      expect(frames[1]).toEqual({
        v: 1,
        type: 'debug.playback.status',
        epoch: 1,
        playback_id: 'pb_reply_2',
        generation: 2,
        speech_playback: 'failed',
      });
      expect(frames[1]).not.toHaveProperty('reason');
      expect(frames[2]).toEqual({
        v: 1,
        type: 'debug.playback.status',
        epoch: 1,
        playback_id: 'pb_cue_3',
        generation: 3,
        cue_playback: 'ok',
      });
      expect(frames[2]).not.toHaveProperty('speech_playback');
    });

    it('reports typed worklet_failed on enqueue rejection and omits reason for arbitrary messages and generic NotAllowedError', async () => {
      const audio = new CountingAudioEngine();
      controller.destroyForTests();
      controller = new VoiceController({
        audioEngine: audio,
        wsOptions: {
          url: 'ws://localhost/api/v1/voice/ws',
          wsFactory: () => {
            const s = new ProtoSocket(VOICE_WS_EXT_SUBPROTOCOL);
            sockets.push(s);
            queueMicrotask(() => s.ready(granted, sockets.length));
            return s as unknown as WebSocket;
          },
        },
      });
      fetchMock.mockImplementation(() => Promise.resolve(status()));
      await controller.connect();
      expect(await debug.startLog()).toBe(true);
      const s = sockets[sockets.length - 1];
      s.receive(state({ epoch: s.readyEpoch }));

      const sendFrame = (gen: number) => {
        s.onmessage?.({
          data: encodeAudioFrame({
            version: 1,
            kind: FrameKind.Playback,
            flags: 0,
            streamId: gen,
            epoch: s.readyEpoch,
            generation: gen,
            sequence: 0,
            payload: new Uint8Array(8),
          }),
        } as MessageEvent);
      };

      const cases: Array<{ err: Error; wantReason?: string }> = [
        {
          err: new VoiceAudioError('worklet_failed', 'processor failed'),
          wantReason: 'worklet_failed',
        },
        // Negative controls: arbitrary Error.message substrings, generic NotAllowedError,
        // and non-worklet VoiceAudioError codes must omit reason rather than speculate.
        { err: new Error('AudioContext suspended by autoplay policy') },
        { err: new Error('AudioWorklet failed to initialize') },
        { err: new DOMException('playback blocked', 'NotAllowedError') },
        { err: new VoiceAudioError('unsupported_hardware', 'AudioContext unavailable') },
        { err: new Error('unclassified device glitch') },
      ];

      for (let i = 0; i < cases.length; i++) {
        const gen = i + 1;
        const { err } = cases[i];
        audio.enqueuePlaybackFrame = () => Promise.reject(err);
        startKind(s, 'reply', gen);
        sendFrame(gen);
        await Promise.resolve();
        await Promise.resolve();
      }

      const frames = s.controls('debug.playback.status');
      expect(frames).toHaveLength(cases.length);
      for (let i = 0; i < cases.length; i++) {
        const gen = i + 1;
        const { wantReason } = cases[i];
        if (wantReason) {
          expect(frames[i]).toEqual({
            v: 1,
            type: 'debug.playback.status',
            epoch: s.readyEpoch,
            playback_id: `pb_reply_${gen}`,
            generation: gen,
            speech_playback: 'failed',
            reason: wantReason,
          });
        } else {
          expect(frames[i]).toEqual({
            v: 1,
            type: 'debug.playback.status',
            epoch: s.readyEpoch,
            playback_id: `pb_reply_${gen}`,
            generation: gen,
            speech_playback: 'failed',
          });
          expect(frames[i]).not.toHaveProperty('reason');
        }
      }
    });

    it('reports observed interrupt reasons (interrupted, superseded, away_while_hidden) and omits unknown ones', async () => {
      const s = await startActive();
      startKind(s, 'reply', 1);
      controller.stopPlayback('user_stop');
      startKind(s, 'reply', 2);
      controller.stopPlayback('card_selected');
      startKind(s, 'reply', 3);
      controller.stopPlayback('page_hidden');
      startKind(s, 'reply', 4);
      controller.stopPlayback('custom_unknown_reason');

      const frames = s.controls('debug.playback.status');
      expect(frames).toHaveLength(4);
      expect(frames[0]).toMatchObject({
        playback_id: 'pb_reply_1',
        speech_playback: 'interrupted',
        reason: 'interrupted',
      });
      expect(frames[1]).toMatchObject({
        playback_id: 'pb_reply_2',
        speech_playback: 'interrupted',
        reason: 'superseded',
      });
      expect(frames[2]).toMatchObject({
        playback_id: 'pb_reply_3',
        speech_playback: 'interrupted',
        reason: 'away_while_hidden',
      });
      expect(frames[3]).toEqual({
        v: 1,
        type: 'debug.playback.status',
        epoch: 1,
        playback_id: 'pb_reply_4',
        generation: 4,
        speech_playback: 'interrupted',
      });
      expect(frames[3]).not.toHaveProperty('reason');
    });

    it.each(['proactive_update', 'proactive_digest', 'receipt'] as const)(
      'emits zero debug.playback.status frames for excluded kind %s',
      async (kind) => {
        const s = await startActive();
        startKind(s, kind, 1);
        endKind(s, kind, 1, 'generated');
        startKind(s, kind, 2);
        endKind(s, kind, 2, 'error');
        startKind(s, kind, 3);
        controller.stopPlayback('user_stop');
        expect(s.controls('debug.playback.status')).toHaveLength(0);
      }
    );

    it('emits zero frames for stale epoch and replaced lease', async () => {
      const s = await startActive();
      // Stale epoch: reply started under epoch 1, socket drops, epoch 2 re-arms,
      // old reply ends late under epoch 2 -> zero frames.
      startKind(s, 'reply', 1);
      s.drop();
      await controller.connect();
      const next = sockets[1];
      expect(await debug.startLog()).toBe(true);
      next.receive(state({ epoch: next.readyEpoch }));
      endKind(next, 'reply', 1, 'error');
      expect(next.controls('debug.playback.status')).toHaveLength(0);

      // Replaced lease on the same epoch: reply starts under lease A, lease A
      // stops, lease B starts, reply from A ends -> zero frames.
      startKind(next, 'reply', 2);
      next.receive(
        state({
          epoch: next.readyEpoch,
          active: false,
          stop_reason: 'user_stopped',
          capture_expires_at: undefined,
        })
      );
      expect(await debug.startLog()).toBe(true);
      next.receive(state({ epoch: next.readyEpoch }));
      endKind(next, 'reply', 2, 'cancelled');
      expect(next.controls('debug.playback.status')).toHaveLength(0);
    });
  });
});
