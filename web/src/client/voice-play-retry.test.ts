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
 * Offline unit tests for Voice Mode Play after unavailable speech (ptone/scion#12590).
 * Reuses voice-fakes.ts; zero network or device dependencies.
 */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  CARD_PLAY_AWAY_COPY,
  CARD_PLAY_CAPTURE_ACTIVE_COPY,
  CARD_PLAY_DISCONNECTED_COPY,
  CARD_PLAY_FAILED_COPY,
  CARD_PLAY_FORBIDDEN_COPY,
  CARD_PLAY_PREPARING_COPY,
  CARD_PLAY_UNAVAILABLE_COPY,
  VoiceController,
} from './voice-controller.js';
import { resetVoiceEventsStateForTests, setVoicePreferences } from './voice-events.js';
import { FrameFlags, FrameKind, defaultAudioFormat, encodeAudioFrame } from './voice-protocol.js';
import { CountingAudioEngine, RecordingSocket, createAutoHarness } from './testing/voice-fakes.js';

function makePlaybackFrame(generation: number, sequence = 0, cue = false): ArrayBuffer {
  return encodeAudioFrame({
    version: 1,
    kind: FrameKind.Playback,
    flags: cue ? FrameFlags.Cue : FrameFlags.None,
    streamId: 1,
    epoch: 1,
    generation,
    sequence,
    payload: new Uint8Array(960),
  });
}

function sendReady(
  socket: RecordingSocket,
  opts: { playRetryV1?: boolean | undefined; epoch?: number | undefined } = {}
): void {
  socket.readyState = RecordingSocket.OPEN;
  socket.onopen?.(new Event('open'));
  socket.receive(
    JSON.stringify({
      v: 1,
      type: 'session.ready',
      capabilities: ['spoken_confirm_v1'],
      session_id: 'vs_play_retry_1',
      epoch: opts.epoch ?? 1,
      audio: defaultAudioFormat(),
      credit_window_frames: 12,
      idle_timeout_ms: 60000,
      pending_count: 0,
      reconciled: true,
      ...(opts.playRetryV1 === false ? {} : { play_retry_v1: true }),
    })
  );
}

function pushFailedCard(socket: RecordingSocket, messageId: string, seq: number): void {
  socket.receive(
    JSON.stringify({
      v: 1,
      type: 'reply.card',
      epoch: 1,
      message_id: messageId,
      sender: `agent-${seq}`,
      project: 'demo',
      summary: `Synthetic reply ${seq} text.`,
      arrival_seq: seq,
      playback_state: 'speech_failed',
    })
  );
}

describe('VoiceController play retry (ptone/scion#12590)', () => {
  const controllers: VoiceController[] = [];

  function setup(options: { playRetryV1?: boolean; timeoutMs?: number } = {}) {
    setVoicePreferences({ mode: 'toggle_talk' });
    const audio = new CountingAudioEngine();
    const sockets: RecordingSocket[] = [];
    const controller = new VoiceController({
      audioEngine: audio,
      autoTurnsEnabled: () => false,
      ...(options.timeoutMs !== undefined ? { cardPlayTimeoutMs: options.timeoutMs } : {}),
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: () => {
          const s = new RecordingSocket();
          sockets.push(s);
          queueMicrotask(() => sendReady(s, { playRetryV1: options.playRetryV1 }));
          return s as unknown as WebSocket;
        },
      },
    });
    controllers.push(controller);
    return { controller, audio, sockets, socket: () => sockets[sockets.length - 1] };
  }

  beforeEach(() => {
    vi.useFakeTimers();
  });

  afterEach(() => {
    while (controllers.length > 0) controllers.pop()!.destroyForTests();
    resetVoiceEventsStateForTests();
    vi.useRealTimers();
  });

  it('unlocks the playback AudioContext synchronously inside the Play gesture with the mic off', async () => {
    const { controller, audio, socket } = setup();
    await controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    pushFailedCard(socket(), 'm1', 1);
    expect(audio.unlockCalls).toBe(0);
    controller.selectCard('m1');
    expect(audio.unlockCalls).toBe(1);
    expect(audio.acquireCalls).toBe(0);
  });

  it('handles same-card repeated failure then success with fresh announcements and zero mic activation', async () => {
    const { controller, audio, socket } = setup();
    await controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    const sock = socket();
    pushFailedCard(sock, 'm1', 1);

    // Attempt 1: immediate Preparing audio…
    controller.selectCard('m1');
    let state = controller.getState();
    expect(state.cardPlayStates.m1?.phase).toBe('preparing');
    expect(state.cardPlayStates.m1?.message).toBe(CARD_PLAY_PREPARING_COPY);
    expect(state.cardPlayAnnouncement?.text).toBe(CARD_PLAY_PREPARING_COPY);
    expect(audio.acquireCalls).toBe(0);

    const actions1 = sock.controls('card.action').filter((m) => m.action === 'selected');
    expect(actions1).toHaveLength(1);
    const attempt1 = String(actions1[0].attempt_id);
    expect(attempt1).toMatch(/^pa-/);

    // Failure 1: session.error + reply.card(speech_failed)
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 1,
        code: 'speech_failed',
        stage: 'speech_synthesis',
        message: 'provider error',
        recoverable: true,
        message_id: 'm1',
        attempt_id: attempt1,
      })
    );
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'm1',
        sender: 'agent-1',
        project: 'demo',
        summary: 'Synthetic reply 1 text.',
        arrival_seq: 1,
        playback_state: 'speech_failed',
        attempt_id: attempt1,
      })
    );
    state = controller.getState();
    expect(state.error).toBeNull();
    expect(state.cardPlayStates.m1?.phase).toBe('failed');
    expect(state.cardPlayStates.m1?.failureCount).toBe(1);
    expect(state.cardPlayStates.m1?.message).toBe(CARD_PLAY_FAILED_COPY);
    expect(state.cardPlayStates.m1?.canRetry).toBe(true);
    const seqAfterFail1 = state.cardPlayAnnouncement!.seq;

    // Attempt 2: second failure produces fresh announcement seq even with identical copy.
    controller.selectCard('m1');
    const actions2 = sock.controls('card.action').filter((m) => m.action === 'selected');
    expect(actions2).toHaveLength(2);
    const attempt2 = String(actions2[1].attempt_id);
    expect(attempt2).not.toBe(attempt1);

    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'm1',
        sender: 'agent-1',
        project: 'demo',
        summary: 'Synthetic reply 1 text.',
        arrival_seq: 1,
        playback_state: 'speech_failed',
        attempt_id: attempt2,
      })
    );
    state = controller.getState();
    expect(state.cardPlayStates.m1?.phase).toBe('failed');
    expect(state.cardPlayStates.m1?.failureCount).toBe(2);
    expect(state.cardPlayAnnouncement?.text).toBe(CARD_PLAY_FAILED_COPY);
    expect(state.cardPlayAnnouncement!.seq).toBeGreaterThan(seqAfterFail1);

    // Attempt 3: succeeds only when first reply audio frame is accepted.
    controller.selectCard('m1');
    const attempt3 = String(
      sock.controls('card.action').filter((m) => m.action === 'selected')[2].attempt_id
    );
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_m1',
        stream_id: 1,
        generation: 1,
        message_ids: ['m1'],
        kind: 'reply',
        audio: defaultAudioFormat(),
        total_frames: 2,
        start_seq: 0,
        attempt_id: attempt3,
      })
    );
    // Still preparing until first reply frame is actually accepted!
    expect(controller.getState().cardPlayStates.m1?.phase).toBe('preparing');

    sock.onmessage?.({ data: makePlaybackFrame(1, 0) } as MessageEvent);
    await Promise.resolve();
    expect(controller.getState().cardPlayStates.m1?.phase).toBe('playing');
    expect(controller.getState().cardPlayStates.m1?.message).toBeNull();
    expect(audio.acquireCalls).toBe(0);
    expect(sock.controls('input.start')).toHaveLength(0);
  });

  it('guards rapid double tap to one send and ignores server card_play_busy', async () => {
    const { controller, socket } = setup();
    await controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    const sock = socket();
    pushFailedCard(sock, 'm1', 1);

    controller.selectCard('m1');
    controller.selectCard('m1');
    controller.selectCard('m1');
    const selected = sock.controls('card.action').filter((m) => m.action === 'selected');
    expect(selected).toHaveLength(1);
    const attemptId = String(selected[0].attempt_id);

    // Server busy response does not disturb the original preparing attempt.
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 1,
        code: 'invalid_message',
        stage: 'card_play_busy',
        message: 'already preparing',
        recoverable: true,
        message_id: 'm1',
        attempt_id: 'pa-dup',
      })
    );
    expect(controller.getState().cardPlayStates.m1?.phase).toBe('preparing');
    expect(controller.getState().cardPlayStates.m1?.attemptId).toBe(attemptId);
    expect(controller.getState().error).toBeNull();
  });

  it('switches cards cleanly and drops late results for the superseded card', async () => {
    const { controller, socket } = setup();
    await controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    const sock = socket();
    pushFailedCard(sock, 'mA', 1);
    pushFailedCard(sock, 'mB', 2);

    controller.selectCard('mA');
    const attemptA = String(
      sock.controls('card.action').filter((m) => m.action === 'selected')[0].attempt_id
    );
    expect(controller.getState().cardPlayStates.mA?.phase).toBe('preparing');

    // Switch to card B while A is still preparing.
    controller.selectCard('mB');
    const attemptB = String(
      sock.controls('card.action').filter((m) => m.action === 'selected')[1].attempt_id
    );
    expect(controller.getState().cardPlayStates.mA?.phase).toBe('interrupted');
    expect(controller.getState().cardPlayStates.mA?.message).toBeNull();
    expect(controller.getState().cardPlayStates.mB?.phase).toBe('preparing');

    // Late failure for A arrives -> ignored, A stays interrupted (distinct from failure), B unaffected.
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 1,
        code: 'speech_failed',
        stage: 'speech_synthesis',
        message: 'late error',
        recoverable: true,
        message_id: 'mA',
        attempt_id: attemptA,
      })
    );
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'mA',
        sender: 'agent-1',
        project: 'demo',
        summary: 'Synthetic reply 1 text.',
        arrival_seq: 1,
        playback_state: 'speech_failed',
        attempt_id: attemptA,
      })
    );
    expect(controller.getState().cardPlayStates.mA?.phase).toBe('interrupted');
    expect(controller.getState().cardPlayStates.mA?.message).toBeNull();
    expect(controller.getState().cardPlayStates.mB?.phase).toBe('preparing');

    // Card B receives reply audio and plays.
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_mB',
        stream_id: 1,
        generation: 1,
        message_ids: ['mB'],
        kind: 'reply',
        audio: defaultAudioFormat(),
        start_seq: 0,
        attempt_id: attemptB,
      })
    );
    sock.onmessage?.({ data: makePlaybackFrame(1, 0) } as MessageEvent);
    await Promise.resolve();
    expect(controller.getState().cardPlayStates.mB?.phase).toBe('playing');
  });

  it('times out a stalled attempt and ignores its late result after a fresh retry', async () => {
    const { controller, socket } = setup({ timeoutMs: 5000 });
    await controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    const sock = socket();
    pushFailedCard(sock, 'm1', 1);

    controller.selectCard('m1');
    const attempt1 = String(
      sock.controls('card.action').filter((m) => m.action === 'selected')[0].attempt_id
    );

    await vi.advanceTimersByTimeAsync(5000);
    expect(controller.getState().cardPlayStates.m1?.phase).toBe('failed');
    expect(controller.getState().cardPlayStates.m1?.message).toBe(CARD_PLAY_FAILED_COPY);

    // Retry attempt 2.
    controller.selectCard('m1');
    const attempt2 = String(
      sock.controls('card.action').filter((m) => m.action === 'selected')[1].attempt_id
    );
    expect(controller.getState().cardPlayStates.m1?.phase).toBe('preparing');

    // Late failure for attempt 1 must NOT abort attempt 2.
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'm1',
        sender: 'agent-1',
        project: 'demo',
        summary: 'Synthetic reply 1 text.',
        arrival_seq: 1,
        playback_state: 'speech_failed',
        attempt_id: attempt1,
      })
    );
    expect(controller.getState().cardPlayStates.m1?.phase).toBe('preparing');
    expect(controller.getState().cardPlayStates.m1?.attemptId).toBe(attempt2);
  });

  it('handles disconnected state, sendCardAction returning false, and transport close mid-preparing without mic or auto-replay', async () => {
    const { controller, audio, sockets } = setup();
    await controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    const sock1 = sockets[0];
    pushFailedCard(sock1, 'm1', 1);
    pushFailedCard(sock1, 'm2', 2);

    // 1. Transport closes while m1 is preparing.
    controller.selectCard('m1');
    expect(controller.getState().cardPlayStates.m1?.phase).toBe('preparing');
    sock1.drop(1006, 'network_drop');
    expect(controller.getState().cardPlayStates.m1?.phase).toBe('disconnected');
    expect(controller.getState().cardPlayStates.m1?.message).toBe(CARD_PLAY_DISCONNECTED_COPY);

    // 2. Selecting m2 while disconnected immediately reports disconnected with zero mic activation.
    controller.selectCard('m2');
    expect(controller.getState().cardPlayStates.m2?.phase).toBe('disconnected');
    expect(controller.getState().cardPlayStates.m2?.message).toBe(CARD_PLAY_DISCONNECTED_COPY);
    expect(audio.acquireCalls).toBe(0);

    // 3. Reconnect clears disconnected state with ZERO automatic replay.
    await controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    const sock2 = sockets[1];
    expect(controller.getState().cardPlayStates.m1?.phase).toBe('idle');
    expect(sock2.controls('card.action').filter((m) => m.action === 'selected')).toHaveLength(0);

    // 4. Socket closes silently right before send (sendCardAction returns false).
    sock2.readyState = RecordingSocket.CLOSED;
    controller.selectCard('m1');
    expect(controller.getState().cardPlayStates.m1?.phase).toBe('disconnected');
    expect(controller.getState().cardPlayStates.m1?.message).toBe(CARD_PLAY_DISCONNECTED_COPY);
    expect(audio.acquireCalls).toBe(0);
  });

  it('routes Hub refusal stages to card-scoped copy without polluting the global error banner', async () => {
    const { controller, socket } = setup();
    await controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    const sock = socket();
    pushFailedCard(sock, 'm1', 1);
    pushFailedCard(sock, 'm2', 2);
    pushFailedCard(sock, 'm3', 3);
    pushFailedCard(sock, 'm4', 4);

    const cases: Array<{
      id: string;
      code: 'invalid_message' | 'forbidden';
      stage: string;
      phase: string;
      copy: string;
      canRetry: boolean;
    }> = [
      {
        id: 'm1',
        code: 'invalid_message',
        stage: 'card_play_capture_active',
        phase: 'refused_capture',
        copy: CARD_PLAY_CAPTURE_ACTIVE_COPY,
        canRetry: true,
      },
      {
        id: 'm2',
        code: 'invalid_message',
        stage: 'card_play_away',
        phase: 'refused_away',
        copy: CARD_PLAY_AWAY_COPY,
        canRetry: true,
      },
      {
        id: 'm3',
        code: 'invalid_message',
        stage: 'card_play_unavailable',
        phase: 'refused_unavailable',
        copy: CARD_PLAY_UNAVAILABLE_COPY,
        canRetry: false,
      },
      {
        id: 'm4',
        code: 'forbidden',
        stage: 'card_play_forbidden',
        phase: 'refused_forbidden',
        copy: CARD_PLAY_FORBIDDEN_COPY,
        canRetry: false,
      },
    ];

    for (const c of cases) {
      controller.selectCard(c.id);
      const selected = sock
        .controls('card.action')
        .filter((m) => m.action === 'selected' && m.message_id === c.id);
      const attemptId = String(selected[0].attempt_id);
      sock.receive(
        JSON.stringify({
          v: 1,
          type: 'session.error',
          epoch: 1,
          code: c.code,
          stage: c.stage,
          message: 'refused',
          recoverable: true,
          message_id: c.id,
          attempt_id: attemptId,
        })
      );
      const st = controller.getState();
      expect(st.error).toBeNull();
      expect(st.cardPlayStates[c.id]?.phase).toBe(c.phase);
      expect(st.cardPlayStates[c.id]?.message).toBe(c.copy);
      expect(st.cardPlayStates[c.id]?.canRetry).toBe(c.canRetry);
    }
  });

  it('distinguishes active speech capture from an idle hands-free open mic and preserves the utterance', async () => {
    const h = createAutoHarness();
    controllers.push(h.controller);
    await h.start();
    const sock = h.socket();
    pushFailedCard(sock, 'm1', 1);

    // 1. Idle open mic (autoListening=true, micState='on_device', gate closed) IS Play-eligible!
    expect(h.controller.getState().micState).toBe('on_device');
    expect(h.controller.getState().turnPhase).toBe('listening');
    h.controller.selectCard('m1');
    expect(h.controller.getState().cardPlayStates.m1?.phase).toBe('preparing');
    expect(sock.controls('card.action').filter((m) => m.action === 'selected')).toHaveLength(1);

    // Settle m1 as failed so we can test active speech next.
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'm1',
        sender: 'agent-1',
        project: 'demo',
        summary: 'Synthetic reply 1 text.',
        arrival_seq: 1,
        playback_state: 'speech_failed',
      })
    );

    // 2. User starts speaking (gate opens, micState='sending') -> Play is blocked and utterance is preserved.
    await h.feed([
      { kind: 'silence', ms: 300 },
      { kind: 'speechlike', db: -14, ms: 400 },
    ]);
    expect(h.controller.getState().micState).toBe('sending');
    const startsBefore = sock.inputStarts.length;
    const endsBefore = sock.inputEnds.length;

    h.controller.selectCard('m1');
    expect(h.controller.getState().cardPlayStates.m1?.phase).toBe('refused_capture');
    expect(h.controller.getState().cardPlayStates.m1?.message).toBe(CARD_PLAY_CAPTURE_ACTIVE_COPY);
    // Zero extra selected frames, and active utterance untouched!
    expect(sock.controls('card.action').filter((m) => m.action === 'selected')).toHaveLength(1);
    expect(h.controller.getState().micState).toBe('sending');
    expect(sock.inputStarts.length).toBe(startsBefore);
    expect(sock.inputEnds.length).toBe(endsBefore);
  });

  it('never transitions to Playing on kind="cue" alone and catches browser playback rejection cleanly', async () => {
    const { controller, audio, socket } = setup();
    await controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    const sock = socket();
    pushFailedCard(sock, 'm1', 1);

    controller.selectCard('m1');
    const attempt1 = String(
      sock.controls('card.action').filter((m) => m.action === 'selected')[0].attempt_id
    );

    // Cue stream arrives -> must NEVER transition m1 to playing!
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_cue',
        stream_id: 1,
        generation: 1,
        message_ids: ['m1'],
        kind: 'cue',
        audio: defaultAudioFormat(),
        start_seq: 0,
      })
    );
    sock.onmessage?.({ data: makePlaybackFrame(1, 0, true) } as MessageEvent);
    await Promise.resolve();
    expect(controller.getState().cardPlayStates.m1?.phase).toBe('preparing');

    // Now reply stream starts, but browser AudioContext/worklet rejects enqueuePlaybackFrame!
    audio.enqueuePlaybackFrame = () => Promise.reject(new Error('AudioContext suspended'));
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_reply_rej',
        stream_id: 1,
        generation: 2,
        message_ids: ['m1'],
        kind: 'reply',
        audio: defaultAudioFormat(),
        start_seq: 0,
        attempt_id: attempt1,
      })
    );
    sock.onmessage?.({ data: makePlaybackFrame(2, 0) } as MessageEvent);
    await vi.advanceTimersByTimeAsync(0);

    const state = controller.getState();
    expect(state.playbackActive).toBe(false);
    expect(state.cardPlayStates.m1?.phase).toBe('failed');
    expect(state.cardPlayStates.m1?.message).toBe(CARD_PLAY_FAILED_COPY);
    expect(state.cardPlayStates.m1?.canRetry).toBe(true);
    expect(audio.flushedMinGenerations).toContain(3);
    expect(
      sock
        .controls('playback.ack')
        .some((m) => m.playback_id === 'pb_reply_rej' && m.status === 'interrupted')
    ).toBe(true);
    expect(sock.controls('session.cancel').some((m) => m.playback_id === 'pb_reply_rej')).toBe(
      true
    );
  });

  it('supports older-peer fallback without play_retry_v1 and keeps dismissed cards from reviving', async () => {
    const { controller, socket } = setup({ playRetryV1: false });
    await controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    const sock = socket();
    pushFailedCard(sock, 'm1', 1);
    pushFailedCard(sock, 'm2', 2);

    // Wire omits attempt_id on older Hub.
    controller.selectCard('m1');
    const wire = sock
      .controls('card.action')
      .find((m) => m.action === 'selected' && m.message_id === 'm1')!;
    expect(wire).not.toHaveProperty('attempt_id');
    expect(controller.getState().cardPlayStates.m1?.phase).toBe('preparing');

    // Older Hub emits session.error(speech_failed) without message_id + reply.card(speech_failed).
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 1,
        code: 'speech_failed',
        message: 'failed',
        recoverable: true,
      })
    );
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'm1',
        sender: 'agent-1',
        project: 'demo',
        summary: 'Synthetic reply 1 text.',
        arrival_seq: 1,
        playback_state: 'speech_failed',
      })
    );
    expect(controller.getState().error).toBeNull();
    expect(controller.getState().cardPlayStates.m1?.phase).toBe('failed');
    expect(controller.getState().cardPlayStates.m1?.message).toBe(CARD_PLAY_FAILED_COPY);

    // Dismissing m2 while preparing removes it after HTTP ack and ignores late reply.card.
    const prevFetch = globalThis.fetch;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.includes('/ack')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                id: 'rep-m2',
                message_id: 'm2',
                state: 'acknowledged',
                outcome: 'dismissed',
                revision: 2,
              }),
              { status: 200 }
            )
          );
        }
        return Promise.resolve(
          new Response(
            JSON.stringify({
              revision: 1,
              total_pending_count: 1,
              replies: [
                {
                  id: 'rep-m2',
                  messageId: 'm2',
                  senderAgentSlug: 'agent-2',
                  body: 'Two',
                  state: 'pending',
                  createdAt: '2026-06-01T10:00:00Z',
                },
              ],
            }),
            { status: 200 }
          )
        );
      })
    );
    controller.selectCard('m2');
    await controller.dismissCard('m2');
    vi.stubGlobal('fetch', prevFetch);
    expect(controller.getState().replyCards.some((c) => c.message_id === 'm2')).toBe(false);
    expect(controller.getState().cardPlayStates.m2).toBeUndefined();
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'm2',
        sender: 'agent-2',
        project: 'demo',
        summary: 'Synthetic reply 2 text.',
        arrival_seq: 2,
        playback_state: 'speech_failed',
      })
    );
    expect(controller.getState().replyCards.some((c) => c.message_id === 'm2')).toBe(false);
  });

  it('allows explicit Play replay on completed live cards (Phase 1 Option 1 ruling)', async () => {
    const { controller, socket } = setup();
    await controller.connect();
    await vi.advanceTimersByTimeAsync(0);
    const sock = socket();
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'm_done',
        sender: 'agent-1',
        project: 'demo',
        summary: 'Already heard reply.',
        arrival_seq: 1,
        playback_state: 'completed',
      })
    );

    controller.selectCard('m_done');
    expect(controller.getState().cardPlayStates.m_done?.phase).toBe('preparing');
    const selected = sock.controls('card.action').filter((m) => m.action === 'selected');
    expect(selected).toHaveLength(1);

    // If replay fails, the card transitions to failed with Try again.
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'm_done',
        sender: 'agent-1',
        project: 'demo',
        summary: 'Already heard reply.',
        arrival_seq: 1,
        playback_state: 'speech_failed',
        attempt_id: String(selected[0].attempt_id),
      })
    );
    expect(controller.getState().cardPlayStates.m_done?.phase).toBe('failed');
    expect(controller.getState().cardPlayStates.m_done?.message).toBe(CARD_PLAY_FAILED_COPY);
  });
});
