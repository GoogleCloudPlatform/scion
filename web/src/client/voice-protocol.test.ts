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

import { describe, expect, it } from 'vitest';
import {
  BINARY_FRAME_HEADER_SIZE,
  FrameFlags,
  FrameKind,
  MAX_AUDIO_FRAME_PAYLOAD_BYTES,
  MAX_CURSOR_IDS,
  KNOWN_SESSION_CAPABILITIES,
  MAX_HELLO_CAPABILITIES,
  VOICE_PROTOCOL_VERSION,
  VOICE_WS_EXT_SUBPROTOCOL,
  VOICE_WS_EXT_SUBPROTOCOLS,
  bytesPerFrame,
  decodeAudioFrame,
  decodeServerMessage,
  defaultAudioFormat,
  encodeAudioFrame,
  encodeClientMessage,
  samplesPerFrame,
} from './voice-protocol.js';

describe('voice-protocol binary audio frames', () => {
  it('encodes and decodes a 36-byte big-endian input frame byte-for-byte', () => {
    const payload = new Uint8Array([0x01, 0x02, 0x7f, 0x80, 0xff, 0x00]);
    const buf = encodeAudioFrame({
      version: VOICE_PROTOCOL_VERSION,
      kind: FrameKind.Input,
      flags: FrameFlags.None,
      streamId: 7,
      epoch: 3,
      generation: 0,
      sequence: 42,
      payload,
    });

    expect(buf.byteLength).toBe(BINARY_FRAME_HEADER_SIZE + payload.byteLength);
    const raw = new Uint8Array(buf);
    // Magic "VM"
    expect(raw[0]).toBe(0x56);
    expect(raw[1]).toBe(0x4d);
    expect(raw[2]).toBe(1);
    expect(raw[3]).toBe(FrameKind.Input);

    const view = new DataView(buf);
    expect(view.getUint32(4, false)).toBe(7);
    expect(view.getBigUint64(8, false)).toBe(3n);
    expect(view.getBigUint64(16, false)).toBe(0n);
    expect(view.getBigUint64(24, false)).toBe(42n);
    expect(view.getUint32(32, false)).toBe(payload.byteLength);

    const decoded = decodeAudioFrame(buf);
    expect(decoded.version).toBe(1);
    expect(decoded.kind).toBe(FrameKind.Input);
    expect(decoded.flags).toBe(0);
    expect(decoded.streamId).toBe(7);
    expect(decoded.epoch).toBe(3);
    expect(decoded.generation).toBe(0);
    expect(decoded.sequence).toBe(42);
    expect(Array.from(decoded.payload)).toEqual(Array.from(payload));
  });

  it('encodes and decodes a playback frame with Cue and EndOfStream flags', () => {
    const buf = encodeAudioFrame({
      version: 1,
      kind: FrameKind.Playback,
      flags: FrameFlags.EndOfStream | FrameFlags.Cue,
      streamId: 12,
      epoch: 5,
      generation: 9,
      sequence: 100,
      payload: new Uint8Array(960),
    });

    const decoded = decodeAudioFrame(buf);
    expect(decoded.kind).toBe(FrameKind.Playback);
    expect(decoded.flags).toBe(FrameFlags.EndOfStream | FrameFlags.Cue);
    expect(decoded.generation).toBe(9);
    expect(decoded.payload.byteLength).toBe(960);
  });

  it('rejects invalid input/playback frame invariants', () => {
    // Input frame with non-zero generation
    expect(() =>
      encodeAudioFrame({
        version: 1,
        kind: FrameKind.Input,
        flags: 0,
        streamId: 1,
        epoch: 1,
        generation: 1,
        sequence: 0,
        payload: new Uint8Array(4),
      })
    ).toThrow(/generation 0/);

    // Input frame with Cue flag
    expect(() =>
      encodeAudioFrame({
        version: 1,
        kind: FrameKind.Input,
        flags: FrameFlags.Cue,
        streamId: 1,
        epoch: 1,
        generation: 0,
        sequence: 0,
        payload: new Uint8Array(4),
      })
    ).toThrow(/cue flag/i);

    // Playback frame with generation 0
    expect(() =>
      encodeAudioFrame({
        version: 1,
        kind: FrameKind.Playback,
        flags: 0,
        streamId: 1,
        epoch: 1,
        generation: 0,
        sequence: 0,
        payload: new Uint8Array(4),
      })
    ).toThrow(/generation >= 1/);

    // Oversized payload
    expect(() =>
      encodeAudioFrame({
        version: 1,
        kind: FrameKind.Input,
        flags: 0,
        streamId: 1,
        epoch: 1,
        generation: 0,
        sequence: 0,
        payload: new Uint8Array(MAX_AUDIO_FRAME_PAYLOAD_BYTES + 1),
      })
    ).toThrow(/exceeds max/);
  });

  it('rejects malformed binary wire buffers', () => {
    expect(() => decodeAudioFrame(new Uint8Array(10))).toThrow(/too short/);

    const badMagic = new Uint8Array(BINARY_FRAME_HEADER_SIZE);
    badMagic[0] = 0x00;
    expect(() => decodeAudioFrame(badMagic)).toThrow(/magic/);

    const valid = new Uint8Array(
      encodeAudioFrame({
        version: 1,
        kind: FrameKind.Playback,
        flags: 0,
        streamId: 1,
        epoch: 1,
        generation: 1,
        sequence: 0,
        payload: new Uint8Array(4),
      })
    );
    // Set reserved high bit
    valid[3] |= 0x10;
    expect(() => decodeAudioFrame(valid)).toThrow(/reserved/);

    // Length mismatch
    const truncated = new Uint8Array(
      encodeAudioFrame({
        version: 1,
        kind: FrameKind.Playback,
        flags: 0,
        streamId: 1,
        epoch: 1,
        generation: 1,
        sequence: 0,
        payload: new Uint8Array(8),
      })
    ).slice(0, BINARY_FRAME_HEADER_SIZE + 4);
    expect(() => decodeAudioFrame(truncated)).toThrow(/length mismatch/);
  });

  it('computes default 24kHz 20ms PCM16 frame dimensions', () => {
    const fmt = defaultAudioFormat();
    expect(samplesPerFrame(fmt)).toBe(480);
    expect(bytesPerFrame(fmt)).toBe(960);
  });
});

describe('voice-protocol JSON control envelopes', () => {
  it('encodes strict session.hello matching pkg/voiceproto/examples/01_session_hello.json', () => {
    const encoded = encodeClientMessage({
      v: 1,
      type: 'session.hello',
      client_kind: 'web',
      audio: defaultAudioFormat(),
      requested_credit_window: 12,
    });
    expect(JSON.parse(encoded)).toEqual({
      v: 1,
      type: 'session.hello',
      client_kind: 'web',
      audio: {
        encoding: 'pcm16',
        sample_rate_hz: 24000,
        channels: 1,
        frame_duration_ms: 20,
      },
      requested_credit_window: 12,
    });
  });

  it('adds capabilities to session.hello only when requested', () => {
    const base = {
      v: 1 as const,
      type: 'session.hello' as const,
      client_kind: 'web' as const,
      audio: defaultAudioFormat(),
    };
    expect(JSON.parse(encodeClientMessage(base))).not.toHaveProperty('capabilities');
    expect(JSON.parse(encodeClientMessage({ ...base, capabilities: [] }))).not.toHaveProperty(
      'capabilities'
    );
    expect(
      JSON.parse(encodeClientMessage({ ...base, capabilities: ['auto_turns'] })).capabilities
    ).toEqual(['auto_turns']);
    expect(
      JSON.parse(encodeClientMessage({ ...base, capabilities: ['offer_status_v1', 'auto_turns'] }))
        .capabilities
    ).toEqual(['offer_status_v1', 'auto_turns']);
    expect(
      JSON.parse(
        encodeClientMessage({
          ...base,
          capabilities: ['auto_turns', 'play_retry_v1', 'play_retry_v1'],
        })
      ).capabilities
    ).toEqual(['auto_turns', 'play_retry_v1']);
  });

  it('decodes optional offer_status_v1 on session.ready and offer_kind/message_ids on caption.update', () => {
    const ready = {
      v: 1,
      type: 'session.ready',
      session_id: 'vs_1',
      epoch: 1,
      audio: defaultAudioFormat(),
      credit_window_frames: 12,
      idle_timeout_ms: 60000,
      pending_count: 0,
      reconciled: true,
    };
    expect(
      (
        decodeServerMessage(JSON.stringify({ ...ready, offer_status_v1: true })) as {
          offer_status_v1?: boolean;
        }
      ).offer_status_v1
    ).toBe(true);
    expect(
      (decodeServerMessage(JSON.stringify(ready)) as { offer_status_v1?: boolean }).offer_status_v1
    ).toBeUndefined();
    expect(() =>
      decodeServerMessage(JSON.stringify({ ...ready, offer_status_v1: 'yes' }))
    ).toThrow();

    const baseCaption = {
      v: 1,
      type: 'caption.update',
      epoch: 1,
      speaker: 'assistant',
      span_id: 'cap_1',
      seq: 1,
      text: 'You have 2 replies waiting. Select a reply to play it.',
      final: true,
    };
    // Older Hub without offer_status_v1 fields decodes cleanly.
    const plain = decodeServerMessage(JSON.stringify(baseCaption)) as {
      offer_kind?: string;
      message_ids?: string[];
    };
    expect(plain.offer_kind).toBeUndefined();
    expect(plain.message_ids).toBeUndefined();

    // New Hub with offer_status_v1 fields decodes cleanly.
    const withOffer = decodeServerMessage(
      JSON.stringify({
        ...baseCaption,
        offer_kind: 'catchup_offer',
        message_ids: ['msg_a', 'msg_b'],
      })
    ) as { offer_kind?: string; message_ids?: string[] };
    expect(withOffer.offer_kind).toBe('catchup_offer');
    expect(withOffer.message_ids).toEqual(['msg_a', 'msg_b']);

    // Remainder offer decodes cleanly.
    const withRemainder = decodeServerMessage(
      JSON.stringify({
        ...baseCaption,
        text: 'Playback paused. Select Play to hear the reply from build red again.',
        offer_kind: 'remainder_offer',
        message_ids: ['msg_a'],
      })
    ) as { offer_kind?: string; message_ids?: string[] };
    expect(withRemainder.offer_kind).toBe('remainder_offer');
    expect(withRemainder.message_ids).toEqual(['msg_a']);

    // Rejects invalid offer_kind or malformed message_ids.
    expect(() =>
      decodeServerMessage(JSON.stringify({ ...baseCaption, offer_kind: 'reply' }))
    ).toThrow(/offer_kind/);
    expect(() =>
      decodeServerMessage(JSON.stringify({ ...baseCaption, message_ids: 'not-an-array' }))
    ).toThrow(/message_ids/);
    expect(() =>
      decodeServerMessage(JSON.stringify({ ...baseCaption, message_ids: [''] }))
    ).toThrow(/message_ids/);
  });

  it('encodes and decodes play_retry_v1 additive fields and rejects invalid attempt_id', () => {
    const selectedWithAttempt = JSON.parse(
      encodeClientMessage({
        v: 1,
        type: 'card.action',
        epoch: 1,
        message_id: 'm1',
        action: 'selected',
        attempt_id: 'pa-1',
      })
    );
    expect(selectedWithAttempt).toEqual({
      v: 1,
      type: 'card.action',
      epoch: 1,
      message_id: 'm1',
      action: 'selected',
      attempt_id: 'pa-1',
    });

    expect(() =>
      encodeClientMessage({
        v: 1,
        type: 'card.action',
        epoch: 1,
        message_id: 'm1',
        action: 'dismissed',
        attempt_id: 'pa-1',
      })
    ).toThrow(/only valid for selected/);

    expect(() =>
      encodeClientMessage({
        v: 1,
        type: 'card.action',
        epoch: 1,
        message_id: 'm1',
        action: 'selected',
        attempt_id: 'bad id!',
      })
    ).toThrow(/attempt_id/);

    const ready = decodeServerMessage(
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
        play_retry_v1: true,
      })
    );
    expect(ready.type === 'session.ready' && ready.play_retry_v1).toBe(true);
    expect(() =>
      decodeServerMessage(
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
          play_retry_v1: 'yes',
        })
      )
    ).toThrow(/play_retry_v1/);

    const card = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'm1',
        sender: 'agent',
        project: 'proj',
        summary: 'Summary',
        arrival_seq: 1,
        playback_state: 'speech_failed',
        attempt_id: 'pa-1',
      })
    );
    expect(card.type === 'reply.card' && card.attempt_id).toBe('pa-1');

    const start = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb-1',
        stream_id: 1,
        generation: 1,
        message_ids: ['m1'],
        kind: 'reply',
        audio: defaultAudioFormat(),
        start_seq: 0,
        attempt_id: 'pa-2',
      })
    );
    expect(start.type === 'playback.start' && start.attempt_id).toBe('pa-2');

    const err = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 1,
        code: 'invalid_message',
        stage: 'card_play_capture_active',
        message: 'active capture',
        recoverable: true,
        message_id: 'm1',
        attempt_id: 'pa-3',
      })
    );
    expect(err.type === 'session.error' && err.message_id).toBe('m1');
    expect(err.type === 'session.error' && err.attempt_id).toBe('pa-3');
    expect(err.type === 'session.error' && err.stage).toBe('card_play_capture_active');
  });

  it('decodes optional auto_turns on session.ready and utterance_id on session.error', () => {
    const ready = {
      v: 1,
      type: 'session.ready',
      session_id: 'vs_1',
      epoch: 1,
      audio: defaultAudioFormat(),
      credit_window_frames: 12,
      idle_timeout_ms: 60000,
      pending_count: 0,
      reconciled: true,
    };
    expect(
      (
        decodeServerMessage(JSON.stringify({ ...ready, auto_turns: true })) as {
          auto_turns?: boolean;
        }
      ).auto_turns
    ).toBe(true);
    expect(
      (decodeServerMessage(JSON.stringify(ready)) as { auto_turns?: boolean }).auto_turns
    ).toBeUndefined();
    expect(() => decodeServerMessage(JSON.stringify({ ...ready, auto_turns: 'yes' }))).toThrow();
    const err = {
      v: 1,
      type: 'session.error',
      code: 'provider_error',
      message: 'x',
      recoverable: true,
    };
    expect(
      (
        decodeServerMessage(JSON.stringify({ ...err, utterance_id: 'utt_1' })) as {
          utterance_id?: string;
        }
      ).utterance_id
    ).toBe('utt_1');
    expect(() => decodeServerMessage(JSON.stringify({ ...err, utterance_id: 5 }))).toThrow();
  });

  it('bounds cursor arrays to MAX_CURSOR_IDS and rejects invalid input.end combinations', () => {
    const manyIds = Array.from({ length: MAX_CURSOR_IDS + 20 }, (_, i) => `pb_${i}`);
    const encoded = encodeClientMessage({
      v: 1,
      type: 'session.hello',
      session_id: 'vs_1',
      client_kind: 'web',
      audio: defaultAudioFormat(),
      cursor: {
        last_acked_seq: 3,
        committed_seq: 4,
        buffered_seq: 5,
        completed_ids: manyIds,
      },
    });
    const parsed = JSON.parse(encoded) as { cursor: { completed_ids: string[] } };
    expect(parsed.cursor.completed_ids).toHaveLength(MAX_CURSOR_IDS);
    expect(parsed.cursor.completed_ids[0]).toBe('pb_20');

    expect(() =>
      encodeClientMessage({
        v: 1,
        type: 'input.end',
        epoch: 1,
        utterance_id: 'utt_1',
        stream_id: 1,
        disposition: 'commit',
        reason: 'cancel',
      })
    ).toThrow(/discard disposition/);

    expect(() =>
      encodeClientMessage({
        v: 1,
        type: 'input.end',
        epoch: 1,
        utterance_id: 'utt_1',
        stream_id: 1,
        disposition: 'commit',
        reason: 'transport_lost',
      })
    ).toThrow(/discard disposition/);
  });

  it('decodes golden Hub -> Client envelopes from pkg/voiceproto/examples/', () => {
    const ready = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: 'vs_01JVOICE000000000000000001',
        epoch: 2,
        audio: {
          encoding: 'pcm16',
          sample_rate_hz: 24000,
          channels: 1,
          frame_duration_ms: 20,
        },
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 1,
        reconciled: true,
        resume_from_seq: 12,
      })
    );
    expect(ready.type).toBe('session.ready');

    const receipt = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_1',
        utterance_id: 'utt_1',
        outcome: 'accepted',
        message_id: 'msg_1',
        recipient: 'build-red',
        project: 'red',
      })
    );
    expect(receipt.type).toBe('tool.result');

    const card = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg_reply_1',
        sender: 'build-red',
        project: 'red',
        summary: 'Build failed in pkg/hub/authz_test.go.',
        link: '/projects/red/conversations/dm-build-red#msg_reply_1',
        arrival_seq: 1,
        playback_state: 'pending',
      })
    );
    expect(card.type).toBe('reply.card');

    expect(() => decodeServerMessage('not-json')).toThrow(/Invalid JSON/);
    expect(() => decodeServerMessage(JSON.stringify({ v: 2, type: 'session.ready' }))).toThrow(
      /version/
    );
    expect(() => decodeServerMessage(JSON.stringify({ v: 1, type: 'unknown.msg' }))).toThrow(
      /Unknown/
    );
  });

  it('encodes and decodes catchup_recap_v1 capabilities and recap envelope fields', () => {
    const hello = JSON.parse(
      encodeClientMessage({
        v: 1,
        type: 'session.hello',
        client_kind: 'web',
        audio: defaultAudioFormat(),
        capabilities: ['catchup_recap_v1', 'auto_turns', 'catchup_recap_v1'],
      })
    ) as { capabilities: string[] };
    expect(hello.capabilities).toEqual(['catchup_recap_v1', 'auto_turns']);

    const ready = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: 'vs_recap_1',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 3,
        reconciled: true,
        catchup_recap_v1: true,
      })
    );
    expect(ready.type === 'session.ready' && ready.catchup_recap_v1).toBe(true);
    expect(() =>
      decodeServerMessage(
        JSON.stringify({
          v: 1,
          type: 'session.ready',
          session_id: 'vs_recap_1',
          epoch: 1,
          audio: defaultAudioFormat(),
          credit_window_frames: 12,
          idle_timeout_ms: 60000,
          pending_count: 0,
          reconciled: true,
          catchup_recap_v1: 'yes',
        })
      )
    ).toThrow(/catchup_recap_v1/);

    const card = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg_1',
        sender: 'garden-planner',
        project: 'yard',
        summary: 'Basil for the window.',
        arrival_seq: 1,
        playback_state: 'pending',
        recap_outcome: 'completed',
      })
    );
    expect(card.type === 'reply.card' && card.recap_outcome).toBe('completed');
    expect(() =>
      decodeServerMessage(
        JSON.stringify({
          v: 1,
          type: 'reply.card',
          epoch: 1,
          message_id: 'msg_1',
          sender: 'garden-planner',
          project: 'yard',
          summary: 'Basil for the window.',
          arrival_seq: 1,
          playback_state: 'pending',
          recap_outcome: 'paused',
        })
      )
    ).toThrow(/recap_outcome/);

    const cap = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_1',
        seq: 1,
        text: 'The garden planner picked basil for the window, mint for the patio, and thyme for the border.',
        final: true,
        recap_id: 'recap_0001',
        recap_status: 'playing',
        message_ids: ['msg_1', 'msg_2', 'msg_3'],
      })
    );
    expect(cap.type === 'caption.update' && cap.recap_id).toBe('recap_0001');
    expect(cap.type === 'caption.update' && cap.recap_status).toBe('playing');
    expect(cap.type === 'caption.update' && cap.message_ids).toEqual(['msg_1', 'msg_2', 'msg_3']);

    expect(() =>
      decodeServerMessage(
        JSON.stringify({
          v: 1,
          type: 'caption.update',
          epoch: 1,
          speaker: 'assistant',
          span_id: 'cap_2',
          seq: 2,
          text: 'Paused',
          final: true,
          recap_id: 'recap_0001',
          recap_status: 'paused',
        })
      )
    ).toThrow(/recap_status/);
  });

  it('negotiates draft, recall, auto_turns, and time_zone independently (O5)', () => {
    const base = {
      v: 1 as const,
      type: 'session.hello' as const,
      client_kind: 'web' as const,
      audio: defaultAudioFormat(),
    };

    // Each capability alone and together, deduplicated
    expect(
      JSON.parse(encodeClientMessage({ ...base, capabilities: ['draft'] })).capabilities
    ).toEqual(['draft']);
    expect(
      JSON.parse(encodeClientMessage({ ...base, capabilities: ['recall'] })).capabilities
    ).toEqual(['recall']);
    expect(
      JSON.parse(encodeClientMessage({ ...base, capabilities: ['draft', 'recall', 'draft'] }))
        .capabilities
    ).toEqual(['draft', 'recall']);
    expect(
      JSON.parse(
        encodeClientMessage({
          ...base,
          capabilities: ['draft', 'auto_turns', 'recall'],
          time_zone: 'America/Los_Angeles',
        })
      )
    ).toMatchObject({
      capabilities: ['draft', 'auto_turns', 'recall'],
      time_zone: 'America/Los_Angeles',
    });

    // session.ready grants (both boolean fields and capabilities array; old peer omits all)
    const baseReady = {
      v: 1,
      type: 'session.ready',
      session_id: 'vs_1',
      epoch: 1,
      audio: defaultAudioFormat(),
      credit_window_frames: 12,
      idle_timeout_ms: 60000,
      pending_count: 0,
      reconciled: true,
    };
    const both = decodeServerMessage(
      JSON.stringify({ ...baseReady, draft: true, recall: true, capabilities: ['draft', 'recall'] })
    );
    expect(both).toMatchObject({ type: 'session.ready', draft: true, recall: true });
    const oldPeer = decodeServerMessage(JSON.stringify(baseReady));
    expect(oldPeer).not.toHaveProperty('draft');
    expect(oldPeer).not.toHaveProperty('recall');
  });

  it('encodes cancel/check_status/dismiss draft.action and decodes draft.update only when draft is granted (B19)', () => {
    const cancelFrame = JSON.parse(
      encodeClientMessage({
        v: 1,
        type: 'draft.action',
        epoch: 1,
        draft_id: 'dr_1',
        revision: 1,
        token: 'tok_1',
        action_id: 'act_1',
        action: 'cancel',
      })
    );
    expect(cancelFrame).toEqual({
      v: 1,
      type: 'draft.action',
      epoch: 1,
      draft_id: 'dr_1',
      revision: 1,
      token: 'tok_1',
      action_id: 'act_1',
      action: 'cancel',
    });

    // check_status requires draft_id, revision >= 1, action_id and omits token on the wire.
    const checkFrame = JSON.parse(
      encodeClientMessage({
        v: 1,
        type: 'draft.action',
        epoch: 1,
        draft_id: 'dr_1',
        revision: 1,
        token: 'tok_should_be_omitted',
        action_id: 'act_chk_1',
        action: 'check_status',
      })
    );
    expect(checkFrame).toEqual({
      v: 1,
      type: 'draft.action',
      epoch: 1,
      draft_id: 'dr_1',
      revision: 1,
      action_id: 'act_chk_1',
      action: 'check_status',
    });

    // send requires draft_id, revision >= 1, token, and action_id.
    const sendFrame = JSON.parse(
      encodeClientMessage({
        v: 1,
        type: 'draft.action',
        epoch: 1,
        draft_id: 'dr_1',
        revision: 1,
        token: 'tok_send_1',
        action_id: 'act_send_1',
        action: 'send',
      })
    );
    expect(sendFrame).toEqual({
      v: 1,
      type: 'draft.action',
      epoch: 1,
      draft_id: 'dr_1',
      revision: 1,
      token: 'tok_send_1',
      action_id: 'act_send_1',
      action: 'send',
    });

    expect(() =>
      encodeClientMessage({
        v: 1,
        type: 'draft.action',
        epoch: 1,
        draft_id: 'dr_1',
        revision: 1,
        action_id: 'act_send_notok',
        action: 'send',
      })
    ).toThrow(/requires non-empty token/);

    expect(() =>
      encodeClientMessage({
        v: 1,
        type: 'draft.action',
        epoch: 1,
        draft_id: 'dr_1',
        revision: 1,
        action_id: 'act_cancel_notok',
        action: 'cancel',
      })
    ).toThrow(/requires non-empty token/);

    // W5 edit action encodes strictly with draft_id, revision >= 1, token, action_id, body, and NO agent_id.
    const encodedEdit = JSON.parse(
      encodeClientMessage({
        v: 1,
        type: 'draft.action',
        epoch: 1,
        draft_id: 'dr_1',
        revision: 1,
        token: 'tok_1',
        action_id: 'act_edit_1',
        action: 'edit',
        body: 'Updated message',
      })
    ) as Record<string, unknown>;
    expect(encodedEdit).toEqual({
      v: 1,
      type: 'draft.action',
      epoch: 1,
      draft_id: 'dr_1',
      revision: 1,
      token: 'tok_1',
      action_id: 'act_edit_1',
      action: 'edit',
      body: 'Updated message',
    });
    expect(encodedEdit.agent_id).toBeUndefined();

    // Exact 4096 UTF-8 bytes (multi-byte 4-byte emoji * 1024) passes with zero truncation.
    const emoji4096 = '🚀'.repeat(1024);
    const encodedEmojiEdit = JSON.parse(
      encodeClientMessage({
        v: 1,
        type: 'draft.action',
        epoch: 1,
        draft_id: 'dr_1',
        revision: 1,
        token: 'tok_1',
        action_id: 'act_edit_emoji',
        action: 'edit',
        body: emoji4096,
      })
    ) as Record<string, unknown>;
    expect(encodedEmojiEdit.body).toBe(emoji4096);

    // Edit rejects missing token, empty/whitespace body, >4096 UTF-8 bytes, and agent_id.
    expect(() =>
      encodeClientMessage({
        v: 1,
        type: 'draft.action',
        epoch: 1,
        draft_id: 'dr_1',
        revision: 1,
        action_id: 'act_edit_notok',
        action: 'edit',
        body: 'Hello',
      })
    ).toThrow(/requires non-empty token/);

    expect(() =>
      encodeClientMessage({
        v: 1,
        type: 'draft.action',
        epoch: 1,
        draft_id: 'dr_1',
        revision: 1,
        token: 'tok_1',
        action_id: 'act_edit_empty',
        action: 'edit',
        body: '   \t\n  ',
      })
    ).toThrow(/requires non-empty body/);

    expect(() =>
      encodeClientMessage({
        v: 1,
        type: 'draft.action',
        epoch: 1,
        draft_id: 'dr_1',
        revision: 1,
        token: 'tok_1',
        action_id: 'act_edit_big_ascii',
        action: 'edit',
        body: 'a'.repeat(4097),
      })
    ).toThrow(/4096 UTF-8 bytes/);

    expect(() =>
      encodeClientMessage({
        v: 1,
        type: 'draft.action',
        epoch: 1,
        draft_id: 'dr_1',
        revision: 1,
        token: 'tok_1',
        action_id: 'act_edit_big_emoji',
        action: 'edit',
        body: '🚀'.repeat(1025),
      })
    ).toThrow(/4096 UTF-8 bytes/);

    expect(() =>
      encodeClientMessage({
        v: 1,
        type: 'draft.action',
        epoch: 1,
        draft_id: 'dr_1',
        revision: 1,
        token: 'tok_1',
        action_id: 'act_edit_agent',
        action: 'edit',
        agent_id: 'agent_1',
        body: 'Hello',
      })
    ).toThrow(/must not carry agent_id/);

    expect(() =>
      encodeClientMessage({
        v: 1,
        type: 'draft.action',
        epoch: 1,
        draft_id: 'dr_1',
        revision: 1,
        token: 'tok_1',
        action_id: 'act_unknown',
        action: 'bogus' as unknown as 'cancel',
      })
    ).toThrow(/Unsupported client draft\.action kind/);

    // W4 compose action encodes strictly with agent_id, body, optional draft_id, and NO token/revision.
    const encodedCompose = JSON.parse(
      encodeClientMessage({
        v: 1,
        type: 'draft.action',
        epoch: 2,
        draft_id: 'dr_offer_1',
        action_id: 'act_comp_1',
        action: 'compose',
        agent_id: '11111111-1111-1111-1111-111111111111',
        body: 'Check deploy logs',
      })
    ) as Record<string, unknown>;
    expect(encodedCompose).toEqual({
      v: 1,
      type: 'draft.action',
      epoch: 2,
      draft_id: 'dr_offer_1',
      action_id: 'act_comp_1',
      action: 'compose',
      agent_id: '11111111-1111-1111-1111-111111111111',
      body: 'Check deploy logs',
    });
    expect(encodedCompose.token).toBeUndefined();
    expect(encodedCompose.revision).toBeUndefined();

    // Compose without offer draft_id omits draft_id (never synthesizes one).
    const encodedStandaloneCompose = JSON.parse(
      encodeClientMessage({
        v: 1,
        type: 'draft.action',
        epoch: 2,
        action_id: 'act_comp_2',
        action: 'compose',
        agent_id: '11111111-1111-1111-1111-111111111111',
        body: 'a'.repeat(4096),
      })
    ) as Record<string, unknown>;
    expect(encodedStandaloneCompose.draft_id).toBeUndefined();
    expect((encodedStandaloneCompose.body as string).length).toBe(4096);

    // Compose rejects token, empty agent_id, empty body, and >4096 UTF-8 bytes with zero silent truncation.
    expect(() =>
      encodeClientMessage({
        v: 1,
        type: 'draft.action',
        epoch: 1,
        action_id: 'act_comp_tok',
        action: 'compose',
        token: 'tok_forbidden',
        agent_id: 'agent_1',
        body: 'hello',
      })
    ).toThrow(/must not carry token/);

    expect(() =>
      encodeClientMessage({
        v: 1,
        type: 'draft.action',
        epoch: 1,
        action_id: 'act_comp_noagent',
        action: 'compose',
        agent_id: '   ',
        body: 'hello',
      })
    ).toThrow(/requires non-empty agent_id/);

    expect(() =>
      encodeClientMessage({
        v: 1,
        type: 'draft.action',
        epoch: 1,
        action_id: 'act_comp_nobody',
        action: 'compose',
        agent_id: 'agent_1',
        body: '   ',
      })
    ).toThrow(/requires non-empty body/);

    // 1025 4-byte emoji = 4100 UTF-8 bytes (> 4096) even though JS .length is 2050.
    expect(() =>
      encodeClientMessage({
        v: 1,
        type: 'draft.action',
        epoch: 1,
        action_id: 'act_comp_utf8',
        action: 'compose',
        agent_id: 'agent_1',
        body: '😀'.repeat(1025),
      })
    ).toThrow(/4096 UTF-8 bytes/);

    const rawDraft = JSON.stringify({
      v: 1,
      type: 'draft.update',
      epoch: 1,
      draft_id: 'dr_1',
      revision: 1,
      seq: 1,
      state: 'draft',
      recipient_label: 'Build',
      project_label: 'Atlas',
      body: 'The test passed',
      actions: ['send', 'edit', 'cancel'],
      token: 'tok_1',
      request_id: 'req_1',
    });

    expect(decodeServerMessage(rawDraft, { draftGranted: true }).type).toBe('draft.update');
    expect(() => decodeServerMessage(rawDraft, { draftGranted: false })).toThrow(/Unknown/);

    const correlatedReceipt = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_1',
        action_id: 'act_1',
        outcome: 'accepted',
        message_id: 'msg_1',
      })
    );
    expect(correlatedReceipt).toMatchObject({ type: 'tool.result', action_id: 'act_1' });

    const composerOffer = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'draft.update',
        epoch: 1,
        draft_id: 'dr_offer_1',
        revision: 1,
        seq: 1,
        state: 'composer',
        reason_category: 'evidence_unavailable',
        actions: ['compose', 'dismiss'],
      }),
      { draftGranted: true }
    );
    expect(composerOffer).toMatchObject({
      type: 'draft.update',
      state: 'composer',
      recipient_label: '',
      project_label: '',
      body: '',
      token: '',
    });

    const sendingWithoutToken = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'draft.update',
        epoch: 1,
        draft_id: 'dr_1',
        revision: 1,
        seq: 2,
        state: 'sending',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'The test passed',
        request_id: 'req_1',
      }),
      { draftGranted: true }
    );
    expect(sendingWithoutToken).toMatchObject({
      type: 'draft.update',
      state: 'sending',
      token: '',
      actions: [],
    });

    const dismissWithoutToken = JSON.parse(
      encodeClientMessage({
        v: 1,
        type: 'draft.action',
        epoch: 1,
        draft_id: 'dr_offer_1',
        revision: 1,
        action_id: 'act_dismiss_1',
        action: 'dismiss',
      })
    );
    expect(dismissWithoutToken).not.toHaveProperty('token');
  });

  it('keeps every known capability in session.hello, including the ninth (Go parity cap)', () => {
    const all = [...KNOWN_SESSION_CAPABILITIES];
    expect(all.length).toBeGreaterThan(8);
    expect(all.length).toBeLessThanOrEqual(MAX_HELLO_CAPABILITIES);
    const hello = JSON.parse(
      encodeClientMessage({
        v: 1,
        type: 'session.hello',
        client_kind: 'web',
        audio: defaultAudioFormat(),
        capabilities: all,
      })
    ) as { capabilities: string[] };
    expect(hello.capabilities).toEqual(all);
    expect(hello.capabilities).toContain('memory');
  });

  it('negotiates scion.voice.v1.ext with memory capability and decodes memory/answer.source envelopes', () => {
    expect(VOICE_WS_EXT_SUBPROTOCOL).toBe('scion.voice.v1.ext');
    expect(VOICE_WS_EXT_SUBPROTOCOLS[0]).toBe('scion.voice.v1.ext');
    expect(VOICE_WS_EXT_SUBPROTOCOLS).not.toContain('scion.voice.v1.memory');
    expect(MAX_HELLO_CAPABILITIES).toBe(24);

    const hello = JSON.parse(
      encodeClientMessage({
        v: 1,
        type: 'session.hello',
        client_kind: 'web',
        audio: defaultAudioFormat(),
        capabilities: ['memory', 'auto_turns', 'memory'],
      })
    ) as { capabilities: string[] };
    expect(hello.capabilities).toEqual(['memory', 'auto_turns']);

    const ready = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: 'vs_mem',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        capabilities: ['memory'],
      })
    );
    expect(ready.type).toBe('session.ready');
    if (ready.type === 'session.ready') {
      expect(ready.capabilities).toEqual(['memory']);
    }

    const status = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'memory.status',
        epoch: 1,
        state: 'degraded_slow',
        memory_version: 4,
        loaded_count: 0,
        saved_count: 3,
      })
    );
    expect(status.type).toBe('memory.status');

    const proposal = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'memory.proposal',
        epoch: 1,
        utterance_id: 'utt_1',
        proposal_id: 'prop_1',
        proposal_memory_version: 4,
        kind: 'alias',
        key: 'release team',
        value: 'Atlas',
        display_text: 'By release team I mean Atlas',
        scope: 'global',
        at_limit: false,
      })
    );
    expect(proposal.type).toBe('memory.proposal');

    const invalidated = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'memory.invalidated',
        epoch: 1,
        memory_version: 5,
        invalidated_entry_ids: ['e-91'],
        reason: 'forgotten',
      })
    );
    expect(invalidated.type).toBe('memory.invalidated');

    const answerSource = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'answer.source',
        epoch: 1,
        utterance_id: 'utt_2',
        state: 'verified',
        as_of: '2026-12-22T14:15:00Z',
        sources: [
          {
            ref: 's1',
            kind: 'reply',
            label: 'Atlas · Alpha',
            agent: 'Atlas',
            project: 'Alpha',
            recorded_at: '2026-12-22T14:10:00Z',
          },
        ],
        memory_used: [
          {
            entry_id: 'e-91',
            kind: 'alias',
            key: 'release team',
            value: 'Atlas',
            scope: 'global',
            scope_label: 'Global',
            display_label: 'release team → Atlas',
          },
        ],
      })
    );
    expect(answerSource.type).toBe('answer.source');

    const cancelMsg = JSON.parse(
      encodeClientMessage({
        v: 1,
        type: 'card.action',
        epoch: 1,
        action: 'cancel_memory',
        proposal_id: 'prop_1',
      })
    ) as { action: string; proposal_id: string };
    expect(cancelMsg).toMatchObject({ action: 'cancel_memory', proposal_id: 'prop_1' });

    const retryMsg = JSON.parse(
      encodeClientMessage({
        v: 1,
        type: 'card.action',
        epoch: 1,
        action: 'retry_memory',
      })
    ) as { action: string };
    expect(retryMsg.action).toBe('retry_memory');
  });

  it('encodes direct_answers capability and decodes outcome_kind + assistant/hub answer.source', () => {
    const hello = JSON.parse(
      encodeClientMessage({
        v: 1,
        type: 'session.hello',
        client_kind: 'web',
        audio: defaultAudioFormat(),
        capabilities: ['draft', 'direct_answers', 'offer_status_v1'],
      })
    ) as { capabilities?: string[] };
    expect(hello.capabilities).toEqual(['draft', 'direct_answers', 'offer_status_v1']);

    for (const kind of ['direct_answer', 'clarification', 'limitation'] as const) {
      const cap = decodeServerMessage(
        JSON.stringify({
          v: 1,
          type: 'caption.update',
          epoch: 1,
          speaker: 'assistant',
          span_id: `sp_${kind}`,
          seq: 1,
          text: 'An hour and a half.',
          final: true,
          outcome_kind: kind,
        })
      );
      expect(cap).toMatchObject({ type: 'caption.update', outcome_kind: kind });
    }

    expect(() =>
      decodeServerMessage(
        JSON.stringify({
          v: 1,
          type: 'caption.update',
          epoch: 1,
          speaker: 'assistant',
          span_id: 'sp_bad',
          seq: 1,
          text: 'Bad',
          final: true,
          outcome_kind: 'bogus',
        })
      )
    ).toThrow(/invalid outcome_kind/);

    const assistantSource = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'answer.source',
        epoch: 1,
        utterance_id: 'utt_prior',
        state: 'verified',
        answer_kind: 'direct',
        as_of: '2026-12-22T22:12:00Z',
        sources: [
          {
            ref: 'a1',
            kind: 'assistant',
            label: 'Assistant',
            recorded_at: '2026-12-22T22:10:00Z',
            card_ref: { kind: 'assistant', span_id: 'sp_prev' },
          },
        ],
      })
    );
    expect(assistantSource).toMatchObject({
      type: 'answer.source',
      answer_kind: 'direct',
      sources: [
        {
          ref: 'a1',
          kind: 'assistant',
          label: 'Assistant',
          card_ref: { kind: 'assistant', span_id: 'sp_prev' },
        },
      ],
    });

    const hubSource = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'answer.source',
        epoch: 1,
        utterance_id: 'utt_proj',
        state: 'verified',
        answer_kind: 'projects',
        as_of: '2026-12-22T22:12:00Z',
        sources: [
          {
            ref: 'h1',
            kind: 'hub',
            label: 'Hub',
          },
        ],
      })
    );
    expect(hubSource).toMatchObject({
      type: 'answer.source',
      answer_kind: 'projects',
      sources: [{ ref: 'h1', kind: 'hub', label: 'Hub' }],
    });

    // Reject assistant card_ref missing span_id and assistant source missing recorded_at.
    expect(() =>
      decodeServerMessage(
        JSON.stringify({
          v: 1,
          type: 'answer.source',
          epoch: 1,
          utterance_id: 'utt_bad',
          state: 'verified',
          answer_kind: 'direct',
          as_of: '2026-12-22T22:12:00Z',
          sources: [
            {
              ref: 'a1',
              kind: 'assistant',
              label: 'Assistant',
              recorded_at: '2026-12-22T22:10:00Z',
              card_ref: { kind: 'assistant' },
            },
          ],
        })
      )
    ).toThrow(/span_id/);

    expect(() =>
      decodeServerMessage(
        JSON.stringify({
          v: 1,
          type: 'answer.source',
          epoch: 1,
          utterance_id: 'utt_bad2',
          state: 'verified',
          answer_kind: 'direct',
          as_of: '2026-12-22T22:12:00Z',
          sources: [{ ref: 'a1', kind: 'assistant', label: 'Assistant' }],
        })
      )
    ).toThrow(/recorded_at/);
  });

  it('encodes session.silence and decodes reply.state_changed and revisioned reply.card', () => {
    const audioOnly = JSON.parse(
      encodeClientMessage({
        v: 1,
        type: 'session.silence',
        epoch: 2,
        scope: 'audio_only',
      })
    );
    expect(audioOnly).toEqual({
      v: 1,
      type: 'session.silence',
      epoch: 2,
      scope: 'audio_only',
    });

    const allPending = JSON.parse(
      encodeClientMessage({
        v: 1,
        type: 'session.silence',
        epoch: 3,
        scope: 'all_pending',
      })
    );
    expect(allPending).toEqual({
      v: 1,
      type: 'session.silence',
      epoch: 3,
      scope: 'all_pending',
    });

    expect(() =>
      encodeClientMessage({
        v: 1,
        type: 'session.silence',
        epoch: 0,
        scope: 'audio_only',
      })
    ).toThrow(/epoch/);

    const changed = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'reply.state_changed',
        epoch: 1,
        revision: 44,
        kind: 'bulk_dismissed',
        dismissed_message_ids: ['m1', 'm2'],
        completed_message_ids: ['m3'],
      })
    );
    expect(changed.type).toBe('reply.state_changed');
    if (changed.type === 'reply.state_changed') {
      expect(changed.revision).toBe(44);
      expect(changed.kind).toBe('bulk_dismissed');
      expect(changed.dismissed_message_ids).toEqual(['m1', 'm2']);
      expect(changed.completed_message_ids).toEqual(['m3']);
    }

    expect(() =>
      decodeServerMessage(
        JSON.stringify({
          v: 1,
          type: 'reply.state_changed',
          epoch: 1,
          revision: -1,
          kind: 'dismissed',
        })
      )
    ).toThrow(/revision/);

    expect(() =>
      decodeServerMessage(
        JSON.stringify({
          v: 1,
          type: 'reply.state_changed',
          epoch: 1,
          revision: 2,
          kind: 'invalid_kind',
        })
      )
    ).toThrow(/kind/);

    const revCard = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'm_rev',
        sender: 'builder',
        project: 'demo',
        summary: 'Revisioned card',
        arrival_seq: 1,
        playback_state: 'pending',
        revision: 12,
        created_revision: 11,
      })
    );
    expect(revCard.type === 'reply.card' && revCard.revision).toBe(12);
    expect(revCard.type === 'reply.card' && revCard.created_revision).toBe(11);

    const ackErr = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 1,
        code: 'ack_failed',
        message: 'ack failed',
        recoverable: true,
        message_id: 'm_rev',
      })
    );
    expect(ackErr.type === 'session.error' && ackErr.code).toBe('ack_failed');
  });
});

describe('voice-protocol app.readiness', () => {
  it('encodes the exact wire shape and rejects a zero epoch', () => {
    const wire = encodeClientMessage({
      v: 1,
      type: 'app.readiness',
      epoch: 4,
      visible: true,
      audio_ready: true,
      mic_state: 'mic_off',
    });
    expect(JSON.parse(wire)).toEqual({
      v: 1,
      type: 'app.readiness',
      epoch: 4,
      visible: true,
      audio_ready: true,
      mic_state: 'mic_off',
    });
    expect(() =>
      encodeClientMessage({
        v: 1,
        type: 'app.readiness',
        epoch: 0,
        visible: true,
        audio_ready: true,
        mic_state: 'mic_off',
      })
    ).toThrow();
  });

  it('encodes optional seq on app.readiness and decodes app.readiness.ack strictly', () => {
    const wire = encodeClientMessage({
      v: 1,
      type: 'app.readiness',
      epoch: 4,
      seq: 2,
      visible: true,
      audio_ready: true,
      mic_state: 'mic_off',
    });
    expect(JSON.parse(wire)).toEqual({
      v: 1,
      type: 'app.readiness',
      epoch: 4,
      seq: 2,
      visible: true,
      audio_ready: true,
      mic_state: 'mic_off',
    });
    expect(() =>
      encodeClientMessage({
        v: 1,
        type: 'app.readiness',
        epoch: 4,
        seq: 0,
        visible: true,
        audio_ready: true,
        mic_state: 'mic_off',
      })
    ).toThrow();

    const ack = decodeServerMessage(
      JSON.stringify({ v: 1, type: 'app.readiness.ack', epoch: 4, seq: 2, ready: true })
    );
    expect(ack).toEqual({ v: 1, type: 'app.readiness.ack', epoch: 4, seq: 2, ready: true });

    expect(() =>
      decodeServerMessage(
        JSON.stringify({ v: 1, type: 'app.readiness.ack', epoch: 0, seq: 2, ready: true })
      )
    ).toThrow();
    expect(() =>
      decodeServerMessage(
        JSON.stringify({ v: 1, type: 'app.readiness.ack', epoch: 4, seq: 0, ready: true })
      )
    ).toThrow();
    expect(() =>
      decodeServerMessage(
        JSON.stringify({ v: 1, type: 'app.readiness.ack', epoch: 4, seq: 2, ready: true, extra: 1 })
      )
    ).toThrow();
  });

  it('keeps app_readiness_v1 and app_readiness_ack_v1 in hello only as known capabilities', () => {
    const hello = JSON.parse(
      encodeClientMessage({
        v: 1,
        type: 'session.hello',
        client_kind: 'web',
        audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
        capabilities: ['proactive', 'app_readiness_v1', 'app_readiness_ack_v1'],
      } as Parameters<typeof encodeClientMessage>[0])
    ) as { capabilities: string[] };
    expect(hello.capabilities).toEqual(['proactive', 'app_readiness_v1', 'app_readiness_ack_v1']);
  });

  it('keeps proactive_catchup_recap_v1 in hello as a known capability and decodes proactive_catchup_recap playback.start', () => {
    const hello = JSON.parse(
      encodeClientMessage({
        v: 1,
        type: 'session.hello',
        client_kind: 'web',
        audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
        capabilities: ['proactive', 'proactive_catchup_recap_v1'],
      } as Parameters<typeof encodeClientMessage>[0])
    ) as { capabilities: string[] };
    expect(hello.capabilities).toEqual(['proactive', 'proactive_catchup_recap_v1']);

    const start = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_recap_1',
        stream_id: 1,
        generation: 1,
        kind: 'proactive_catchup_recap',
        audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
        start_seq: 0,
      })
    );
    expect(start).toMatchObject({
      type: 'playback.start',
      playback_id: 'pb_recap_1',
      kind: 'proactive_catchup_recap',
    });
  });
});
