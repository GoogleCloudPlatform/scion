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
  CARD_PLAY_DISCONNECTED_COPY,
  CARD_PLAY_FAILED_COPY,
  VoiceController,
} from './voice-controller.js';
import {
  FrameKind,
  VOICE_PROTOCOL_VERSION,
  decodeServerMessage,
  defaultAudioFormat,
  encodeAudioFrame,
  encodeClientMessage,
} from './voice-protocol.js';
import { CountingAudioEngine, RecordingSocket } from './testing/voice-fakes.js';

const LATE_CAVEAT_BODY =
  'No agents are pending cleanup. Historical agents from earlier runs: `garden-planner` ' +
  '(2026-12-20T14:00:00Z, id 37a7a707-8a8a-48f6-9328-1596f072ef78, /workspace/runs/2026-12-20/log.txt), ' +
  '`patio-scheduler` (commit a8b4c9d), and `border-helper`. Note: `patio-scheduler` still needs a manual log check before Friday.';

const NO_CAVEAT_TWIN_BODY =
  'No agents are pending cleanup. Historical agents from earlier runs: `garden-planner` ' +
  '(2026-12-20T14:00:00Z, id 37a7a707-8a8a-48f6-9328-1596f072ef78), `patio-scheduler`, and `border-helper`.';

function sentControls(sock: RecordingSocket): Array<Record<string, unknown>> {
  return sock.sent
    .map((s) => s.control)
    .filter((c): c is Record<string, unknown> => c !== undefined);
}

function makeReady(replyRendererV1: boolean): string {
  return JSON.stringify({
    v: 1,
    type: 'session.ready',
    capabilities: ['spoken_confirm_v1'],
    session_id: 'vs_rr_1',
    epoch: 1,
    audio: defaultAudioFormat(),
    credit_window_frames: 12,
    idle_timeout_ms: 60000,
    pending_count: 0,
    reconciled: true,
    play_retry_v1: true,
    ...(replyRendererV1 ? { reply_renderer_v1: true } : {}),
  });
}

function makePlaybackFrame(generation: number, seq = 0): ArrayBuffer {
  return encodeAudioFrame({
    version: VOICE_PROTOCOL_VERSION,
    kind: FrameKind.Playback,
    flags: 0,
    streamId: 1,
    epoch: 1,
    generation,
    sequence: seq,
    payload: new Uint8Array(960),
  });
}

describe('reply_renderer_v1 protocol codec', () => {
  it('encodes reply_renderer_v1 capability and card.action rendition strictly', () => {
    const hello = JSON.parse(
      encodeClientMessage({
        v: 1,
        type: 'session.hello',
        client_kind: 'web',
        audio: defaultAudioFormat(),
        capabilities: ['play_retry_v1', 'reply_renderer_v1'],
      })
    );
    expect(hello.capabilities).toEqual(['play_retry_v1', 'reply_renderer_v1']);

    const summaryAction = JSON.parse(
      encodeClientMessage({
        v: 1,
        type: 'card.action',
        epoch: 1,
        message_id: 'msg-1',
        action: 'selected',
        attempt_id: 'pa-1',
        rendition: 'summary',
      })
    );
    expect(summaryAction.rendition).toBe('summary');

    const fullAction = JSON.parse(
      encodeClientMessage({
        v: 1,
        type: 'card.action',
        epoch: 1,
        message_id: 'msg-1',
        action: 'selected',
        attempt_id: 'pa-2',
        rendition: 'full',
      })
    );
    expect(fullAction.rendition).toBe('full');

    expect(() =>
      encodeClientMessage({
        v: 1,
        type: 'card.action',
        epoch: 1,
        message_id: 'msg-1',
        action: 'dismissed',
        rendition: 'full',
      })
    ).toThrow(/only valid for selected/);
  });

  it('decodes and validates reply_renderer_v1 server fields', () => {
    const ready = decodeServerMessage(makeReady(true));
    expect(ready.type === 'session.ready' && ready.reply_renderer_v1).toBe(true);

    const card = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg-1',
        sender: 'coordinator',
        project: 'scion',
        summary: LATE_CAVEAT_BODY,
        arrival_seq: 1,
        playback_state: 'completed',
        has_summary: true,
        active_rendition: 'summary',
      })
    );
    expect(card.type === 'reply.card' && card.has_summary).toBe(true);
    expect(card.type === 'reply.card' && card.active_rendition).toBe('summary');

    const caption = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap-1',
        seq: 1,
        text: 'The coordinator says no agents are waiting for cleanup.',
        final: true,
        playback_id: 'pb-1',
        rendition: 'summary',
        attempt_id: 'pa-1',
      })
    );
    expect(caption.type === 'caption.update' && caption.rendition).toBe('summary');
    expect(caption.type === 'caption.update' && caption.attempt_id).toBe('pa-1');

    expect(() =>
      decodeServerMessage(
        JSON.stringify({
          v: 1,
          type: 'caption.update',
          epoch: 1,
          speaker: 'assistant',
          span_id: 'cap-bad',
          seq: 1,
          text: 'bad',
          final: true,
          rendition: 'verbatim',
        })
      )
    ).toThrow(/invalid rendition/);
  });
});

describe('VoiceController reply_renderer_v1 state & twin-fixture acceptance', () => {
  let sockets: RecordingSocket[];
  let audioEngine: CountingAudioEngine;
  let controller: VoiceController;

  beforeEach(() => {
    sockets = [];
    audioEngine = new CountingAudioEngine();
    controller = new VoiceController({
      audioEngine,
      wsOptions: {
        wsFactory: () => {
          const s = new RecordingSocket();
          sockets.push(s);
          return s as unknown as WebSocket;
        },
      },
    });
  });

  afterEach(() => {
    controller.destroyForTests();
    vi.useRealTimers();
  });

  async function connectReady(replyRendererV1: boolean): Promise<RecordingSocket> {
    const p = controller.connect();
    const sock = sockets[sockets.length - 1];
    sock.readyState = RecordingSocket.OPEN;
    sock.onopen?.(new Event('open'));
    sock.receive(makeReady(replyRendererV1));
    await p;
    return sock;
  }

  it('omits rendition when reply_renderer_v1 is not negotiated (default-off zero change)', async () => {
    const sock = await connectReady(false);
    expect(controller.getState().replyRendererNegotiated).toBe(false);

    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg-off',
        sender: 'coordinator',
        project: 'scion',
        summary: LATE_CAVEAT_BODY,
        arrival_seq: 1,
        playback_state: 'pending',
      })
    );

    controller.selectCard('msg-off', 'full');
    const selected = sentControls(sock).find(
      (m) => m.type === 'card.action' && m.action === 'selected'
    );
    expect(selected).toBeDefined();
    expect(selected?.rendition).toBeUndefined();
    expect(controller.getState().cardPlayStates['msg-off']?.rendition).toBeNull();
  });

  it('handles late-caveat and no-caveat twin fixtures, keeping written reply byte-identical and switching summary <-> full', async () => {
    const sock = await connectReady(true);
    expect(controller.getState().replyRendererNegotiated).toBe(true);

    // 1. Late-caveat fixture arrives with has_summary: true.
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg-caveat',
        sender: 'coordinator',
        project: 'scion',
        summary: LATE_CAVEAT_BODY,
        arrival_seq: 1,
        playback_state: 'pending',
        has_summary: true,
        active_rendition: 'summary',
      })
    );

    // 2. No-caveat twin fixture arrives.
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg-nocaveat',
        sender: 'coordinator',
        project: 'scion',
        summary: NO_CAVEAT_TWIN_BODY,
        arrival_seq: 2,
        playback_state: 'pending',
        has_summary: true,
        active_rendition: 'summary',
      })
    );

    // Play summary on no-caveat twin: summary ends cleanly without technical-detail disclaimer.
    controller.selectCard('msg-nocaveat', 'summary');
    const sumAction = sentControls(sock).find(
      (m) => m.type === 'card.action' && m.action === 'selected' && m.message_id === 'msg-nocaveat'
    );
    expect(sumAction?.rendition).toBe('summary');
    const sumAttemptId = String(sumAction?.attempt_id);

    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb-nc-sum',
        stream_id: 1,
        generation: 1,
        message_ids: ['msg-nocaveat'],
        kind: 'reply',
        audio: defaultAudioFormat(),
        start_seq: 0,
        attempt_id: sumAttemptId,
        rendition: 'summary',
      })
    );
    sock.onmessage?.({ data: makePlaybackFrame(1, 0) } as MessageEvent);
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap-nc-sum',
        seq: 1,
        text: 'The coordinator says no agents are waiting for cleanup.',
        final: true,
        playback_id: 'pb-nc-sum',
        rendition: 'summary',
        attempt_id: sumAttemptId,
      })
    );

    const twinCaption = controller.getState().captions.find((c) => c.spanId === 'cap-nc-sum');
    expect(twinCaption?.rendition).toBe('summary');
    expect(twinCaption?.text).toBe('The coordinator says no agents are waiting for cleanup.');
    expect(twinCaption?.text).not.toContain('Technical details');

    // Switch to Read full reply mid-playback: stops prior audio, sends rendition: 'full', ignores late summary captions.
    controller.selectCard('msg-nocaveat', 'full');
    const fullAction = sentControls(sock).filter(
      (m) => m.type === 'card.action' && m.action === 'selected' && m.message_id === 'msg-nocaveat'
    )[1];
    expect(fullAction?.rendition).toBe('full');
    const fullAttemptId = String(fullAction?.attempt_id);
    expect(fullAttemptId).not.toBe(sumAttemptId);
    expect(audioEngine.flushedMinGenerations.length).toBeGreaterThan(0);

    // Late caption for superseded summary attempt must be dropped.
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap-stale-late',
        seq: 2,
        text: 'STALE LATE CAPTION SHOULD BE DROPPED',
        final: true,
        playback_id: 'pb-nc-sum',
        rendition: 'summary',
        attempt_id: sumAttemptId,
      })
    );
    expect(controller.getState().captions.some((c) => c.spanId === 'cap-stale-late')).toBe(false);

    // Full reply starts and includes single disclosure (never labeled verbatim).
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb-nc-full',
        stream_id: 1,
        generation: 2,
        message_ids: ['msg-nocaveat'],
        kind: 'reply',
        audio: defaultAudioFormat(),
        start_seq: 0,
        attempt_id: fullAttemptId,
        rendition: 'full',
      })
    );
    sock.onmessage?.({ data: makePlaybackFrame(2, 0) } as MessageEvent);
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap-nc-full',
        seq: 1,
        text: 'Reply from coordinator. No agents are pending cleanup. Historical agents from earlier runs: garden planner, patio scheduler, and border helper. Technical details are in the written reply.',
        final: true,
        playback_id: 'pb-nc-full',
        rendition: 'full',
        attempt_id: fullAttemptId,
      })
    );

    const fullCaption = controller.getState().captions.find((c) => c.spanId === 'cap-nc-full');
    expect(fullCaption?.rendition).toBe('full');
    expect(fullCaption?.text).toContain('Technical details are in the written reply.');
    // Original written reply stays byte-identical.
    const twinCard = controller.getState().replyCards.find((c) => c.message_id === 'msg-nocaveat');
    expect(twinCard?.summary).toBe(NO_CAVEAT_TWIN_BODY);
    const caveatCard = controller.getState().replyCards.find((c) => c.message_id === 'msg-caveat');
    expect(caveatCard?.summary).toBe(LATE_CAVEAT_BODY);
  });

  it('never presents failed audio as heard and surfaces #12590 retry copy on speech_failed', async () => {
    const sock = await connectReady(true);
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg-fail',
        sender: 'coordinator',
        project: 'scion',
        summary: LATE_CAVEAT_BODY,
        arrival_seq: 1,
        playback_state: 'pending',
        has_summary: true,
      })
    );

    controller.selectCard('msg-fail', 'summary');
    const action = sentControls(sock).find(
      (m) => m.type === 'card.action' && m.action === 'selected'
    );
    const attemptId = String(action?.attempt_id);

    // Partial caption arrives before failure.
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb-fail',
        stream_id: 1,
        generation: 1,
        message_ids: ['msg-fail'],
        kind: 'reply',
        audio: defaultAudioFormat(),
        start_seq: 0,
        attempt_id: attemptId,
        rendition: 'summary',
      })
    );
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap-fail',
        seq: 1,
        text: 'Partial failed summary text',
        final: false,
        playback_id: 'pb-fail',
        rendition: 'summary',
        attempt_id: attemptId,
      })
    );

    // Synthesis fails.
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg-fail',
        sender: 'coordinator',
        project: 'scion',
        summary: LATE_CAVEAT_BODY,
        arrival_seq: 1,
        playback_state: 'speech_failed',
        attempt_id: attemptId,
        has_summary: true,
      })
    );

    // Failed caption is purged and late final caption for that failed attempt is ignored.
    expect(controller.getState().captions.some((c) => c.spanId === 'cap-fail')).toBe(false);
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap-fail-late',
        seq: 2,
        text: 'Should never show as heard',
        final: true,
        playback_id: 'pb-fail',
        rendition: 'summary',
        attempt_id: attemptId,
      })
    );
    expect(controller.getState().captions.some((c) => c.spanId === 'cap-fail-late')).toBe(false);

    const playState = controller.getState().cardPlayStates['msg-fail'];
    expect(playState?.phase).toBe('failed');
    expect(playState?.message).toBe(CARD_PLAY_FAILED_COPY);
    expect(playState?.canRetry).toBe(true);
  });

  it('handles disconnect without mic activation, resend, or auto-replay on reconnect', async () => {
    const sock = await connectReady(true);
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg-disc',
        sender: 'coordinator',
        project: 'scion',
        summary: LATE_CAVEAT_BODY,
        arrival_seq: 1,
        playback_state: 'pending',
        has_summary: true,
      })
    );

    controller.selectCard('msg-disc', 'summary');
    sock.close(1006, 'network_drop');

    expect(controller.getState().cardPlayStates['msg-disc']?.phase).toBe('disconnected');
    expect(controller.getState().cardPlayStates['msg-disc']?.message).toBe(
      CARD_PLAY_DISCONNECTED_COPY
    );

    // Reconnect: must NOT auto-replay or start mic capture.
    const sock2 = await connectReady(true);
    const replayed = sentControls(sock2).filter(
      (m) => m.type === 'card.action' && m.action === 'selected'
    );
    expect(replayed).toHaveLength(0);
    expect(sentControls(sock2).filter((m) => m.type === 'input.start')).toHaveLength(0);
    expect(audioEngine.acquireCalls).toBe(0);
    expect(controller.getState().micState).toBe('mic_off');
  });
});
