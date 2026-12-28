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
 * Selected-speech-only browser contract (ptone/scion#13056 Slice 5, isolated
 * pre-S3 slice). The browser can only prove what it renders and acknowledges
 * from the wire: a caption-only turn, with or without an "Audio unavailable."
 * status, never earns speech credit, and a nonverbal cue is never a spoken
 * answer. Synthetic wire only; no live calls and no microphone.
 */

import { readFileSync, readdirSync, statSync } from 'node:fs';
import { join, relative, sep } from 'node:path';
import { afterEach, describe, expect, it } from 'vitest';
import {
  FrameFlags,
  FrameKind,
  defaultAudioFormat,
  encodeAudioFrame,
  type AudioFormat,
} from './voice-protocol.js';
import type { VoiceAudioCaptureSession, VoiceAudioEngine } from './voice-audio.js';
import { VoiceController } from './voice-controller.js';

class FakeAudioEngine implements VoiceAudioEngine {
  enqueuedFrames: Array<{ generation: number; seq: number; fill: number }> = [];
  renderedCallback: ((generation: number, seq: number, queueDepth?: number) => void) | null = null;

  acquireMicrophone(): Promise<MediaStream> {
    return Promise.reject(new Error('microphone is never used in this suite'));
  }
  stopMediaStream(): void {}
  startCaptureWorklet(
    _stream: MediaStream,
    _format: AudioFormat,
    _onPcmFrame: (pcm: Uint8Array) => void
  ): Promise<VoiceAudioCaptureSession> {
    return Promise.resolve({ stop: () => {} });
  }
  enqueuePlaybackFrame(
    generation: number,
    seq: number,
    pcm: Uint8Array,
    _format: AudioFormat,
    onRendered: (generation: number, seq: number, queueDepth?: number) => void
  ): Promise<void> {
    this.enqueuedFrames.push({ generation, seq, fill: pcm[0] ?? 0 });
    this.renderedCallback = onRendered;
    return Promise.resolve();
  }
  setUnderrunListener(): void {}
  setGapListener(): void {}
  setOutputInterruptionListener(): void {}
  isOutputRunning(): boolean {
    return true;
  }
  setQueueDropListener(): void {}
  flushPlayback(): void {}
  dispose(): void {}
}

class MockSocket {
  static readonly OPEN = 1;
  static readonly CLOSED = 3;
  binaryType: BinaryType = 'arraybuffer';
  readyState = MockSocket.OPEN;
  sent: Array<string | ArrayBuffer> = [];
  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;

  send(data: string | ArrayBuffer): void {
    this.sent.push(data);
  }
  close(code = 1000, reason = ''): void {
    this.readyState = MockSocket.CLOSED;
    this.onclose?.({ code, reason } as CloseEvent);
  }
  completeHandshake(): void {
    this.onopen?.(new Event('open'));
    this.onmessage?.({
      data: JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: 'vs_sel_1',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        capabilities: ['spoken_confirm_v1', 'direct_answers'],
      }),
    } as MessageEvent);
  }
  receive(data: string | ArrayBuffer): void {
    this.onmessage?.({ data } as MessageEvent);
  }
}

/** Wire fixtures: S1 is a separate status caption, S2 is appended to the limitation text. */
const UNAVAILABLE = 'Audio unavailable.';
const CUE_FILL = 0x11;
const REPLY_FILL = 0x22;

const userCaption = {
  type: 'caption.update',
  speaker: 'user',
  span_id: 'sp_u',
  seq: 1,
  text: 'Synthetic question.',
  final: true,
  utterance_id: 'utt_1',
};
const answerCaption = {
  type: 'caption.update',
  speaker: 'assistant',
  span_id: 'sp_a',
  seq: 2,
  text: 'Synthetic authorized answer.',
  final: true,
  utterance_id: 'utt_1',
  outcome_kind: 'direct_answer',
};
/** S1: separate final status span on the same turn, no playback_id. */
const separateStatus = {
  type: 'caption.update',
  speaker: 'assistant',
  span_id: 'sp_unavail',
  seq: 3,
  text: UNAVAILABLE,
  final: true,
  utterance_id: 'utt_1',
};
/** S2: status appended to the limitation text. */
const appendedStatus = {
  type: 'caption.update',
  speaker: 'assistant',
  span_id: 'sp_lim',
  seq: 3,
  text: `Synthetic limitation. ${UNAVAILABLE}`,
  final: true,
  utterance_id: 'utt_1',
  outcome_kind: 'limitation',
};

describe('selected-speech-only browser contract', () => {
  const controllers: VoiceController[] = [];

  afterEach(() => {
    while (controllers.length > 0) controllers.pop()!.destroyForTests();
  });

  async function connect(): Promise<{
    controller: VoiceController;
    audio: FakeAudioEngine;
    send: (msg: Record<string, unknown>) => void;
    sentJson: () => Array<Record<string, unknown>>;
    playback: (
      kind: 'cue' | 'reply',
      id: string,
      fill: number,
      flags: number,
      generation?: number
    ) => void;
  }> {
    const audio = new FakeAudioEngine();
    const sockets: MockSocket[] = [];
    const controller = new VoiceController({
      audioEngine: audio,
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: (): WebSocket => {
          const s = new MockSocket();
          sockets.push(s);
          queueMicrotask(() => s.completeHandshake());
          return s as unknown as WebSocket;
        },
      },
    });
    controllers.push(controller);
    await controller.connect();
    const sock = sockets[0];
    const send = (msg: Record<string, unknown>): void =>
      sock.receive(JSON.stringify({ v: 1, epoch: 1, ...msg }));
    const sentJson = (): Array<Record<string, unknown>> =>
      sock.sent
        .filter((m): m is string => typeof m === 'string')
        .map((s) => JSON.parse(s) as Record<string, unknown>);
    const playback = (
      kind: 'cue' | 'reply',
      id: string,
      fill: number,
      flags: number,
      generation = 1
    ): void => {
      send({
        type: 'playback.start',
        playback_id: id,
        stream_id: 1,
        generation,
        kind,
        audio: defaultAudioFormat(),
        total_frames: 2,
        start_seq: 0,
      });
      for (let seq = 0; seq < 2; seq++) {
        sock.receive(
          encodeAudioFrame({
            version: 1,
            kind: FrameKind.Playback,
            flags,
            streamId: 1,
            epoch: 1,
            generation,
            sequence: seq,
            payload: new Uint8Array(960).fill(fill),
          })
        );
      }
      send({
        type: 'playback.end',
        playback_id: id,
        generation,
        reason: 'generated',
        last_sent_seq: 1,
      });
    };
    return { controller, audio, send, sentJson, playback };
  }

  /** Nothing in this suite may earn speech credit or trigger a client side effect. */
  function expectNoSpeechCredit(
    controller: VoiceController,
    sent: Array<Record<string, unknown>>
  ): void {
    for (const c of controller.getState().captions) {
      if (c.speaker !== 'assistant') continue;
      expect(c.playbackId).toBeUndefined();
      expect(c.playbackCompleted).toBeFalsy();
    }
    expect(sent.filter((m) => m.type === 'answer.source')).toEqual([]);
    expect(sent.filter((m) => m.type === 'card.action')).toEqual([]);
  }

  const assistantTexts = (controller: VoiceController): string[] =>
    controller
      .getState()
      .captions.filter((c) => c.speaker === 'assistant')
      .map((c) => c.text);
  const unavailableCount = (controller: VoiceController): number =>
    controller.getState().captions.filter((c) => c.text.includes(UNAVAILABLE)).length;

  it('S1 separate status: one status caption, no playback id, no credit, no acks', async () => {
    const { controller, send, sentJson } = await connect();
    for (const m of [userCaption, answerCaption, separateStatus]) send(m);

    const caps = controller.getState().captions;
    expect(caps.map((c) => c.spanId)).toEqual(['sp_u', 'sp_a', 'sp_unavail']);
    expect(unavailableCount(controller)).toBe(1);
    expect(assistantTexts(controller)).toContain('Synthetic authorized answer.');
    // The status shares the turn but is its own span.
    expect(caps.find((c) => c.spanId === 'sp_unavail')?.utteranceId).toBe('utt_1');
    expect(sentJson().filter((m) => m.type === 'playback.ack')).toEqual([]);
    expectNoSpeechCredit(controller, sentJson());
  });

  it('S2 appended status: one caption carries the status once, no credit', async () => {
    const { controller, send, sentJson } = await connect();
    for (const m of [userCaption, appendedStatus]) send(m);

    expect(unavailableCount(controller)).toBe(1);
    const text = controller.getState().captions.find((c) => c.spanId === 'sp_lim')?.text ?? '';
    expect(text.split(UNAVAILABLE).length - 1).toBe(1);
    expect(sentJson().filter((m) => m.type === 'playback.ack')).toEqual([]);
    expectNoSpeechCredit(controller, sentJson());
  });

  it('redelivery of the same status span updates in place, never duplicates', async () => {
    const { controller, send } = await connect();
    for (const m of [userCaption, answerCaption, separateStatus, separateStatus]) send(m);
    send({ ...appendedStatus, span_id: 'sp_lim2', seq: 4 });
    send({ ...appendedStatus, span_id: 'sp_lim2', seq: 4 });

    expect(unavailableCount(controller)).toBe(2);
    expect(controller.getState().captions.filter((c) => c.spanId === 'sp_unavail')).toHaveLength(1);
  });

  it('missing playback id alone does not make a caption failed: an unannounced answer carries no status', async () => {
    const { controller, send } = await connect();
    for (const m of [userCaption, answerCaption]) send(m);

    expect(unavailableCount(controller)).toBe(0);
    expect(controller.getState().captions.find((c) => c.spanId === 'sp_a')?.playbackId).toBe(
      undefined
    );
  });

  it('cue-only playback is acked but never credits the answer caption', async () => {
    const { controller, audio, send, sentJson, playback } = await connect();
    for (const m of [userCaption, answerCaption, separateStatus]) send(m);
    playback('cue', 'pb_cue', CUE_FILL, FrameFlags.Cue);

    expect(audio.enqueuedFrames.map((f) => f.fill)).toEqual([CUE_FILL, CUE_FILL]);
    audio.renderedCallback?.(1, 0);
    audio.renderedCallback?.(1, 1);

    const acks = sentJson().filter((m) => m.type === 'playback.ack');
    expect(acks.some((m) => m.playback_id === 'pb_cue' && m.status === 'completed')).toBe(true);
    expect(acks.filter((m) => m.playback_id !== 'pb_cue')).toEqual([]);
    expect(controller.getState().playbackActive).toBe(false);
    expect(unavailableCount(controller)).toBe(1);
    expectNoSpeechCredit(controller, sentJson());
  });

  it('a cue does not clear a transient playback error', async () => {
    const { controller, send, playback } = await connect();
    send({
      type: 'session.error',
      code: 'playback_failed',
      recoverable: true,
      message: 'Playback failed.',
    });
    const before = controller.getState().error;
    expect(before).toBeTruthy();
    playback('cue', 'pb_cue', CUE_FILL, FrameFlags.Cue);
    expect(controller.getState().error).toEqual(before);
  });

  it('interrupted caption stays interrupted and shows no status', async () => {
    const { controller, send, sentJson } = await connect();
    send(userCaption);
    send({ ...answerCaption, interrupted: true });

    const a = controller.getState().captions.find((c) => c.spanId === 'sp_a');
    expect(a?.interrupted).toBe(true);
    expect(unavailableCount(controller)).toBe(0);
    expectNoSpeechCredit(controller, sentJson());
  });

  it('status is per turn: an affected later turn shows it once without touching earlier turns', async () => {
    const { controller, send } = await connect();
    for (const m of [userCaption, answerCaption]) send(m);
    send({ ...userCaption, span_id: 'sp_u2', seq: 4, utterance_id: 'utt_2' });
    send({ ...answerCaption, span_id: 'sp_a2', seq: 5, utterance_id: 'utt_2' });
    send({ ...separateStatus, span_id: 'sp_unavail2', seq: 6, utterance_id: 'utt_2' });

    expect(unavailableCount(controller)).toBe(1);
    expect(
      controller.getState().captions.find((c) => c.text.includes(UNAVAILABLE))?.utteranceId
    ).toBe('utt_2');
  });

  it('verified provider speech (positive control) is credited and carries no status', async () => {
    const { controller, audio, send, sentJson, playback } = await connect();
    send(userCaption);
    send({ ...answerCaption, playback_id: 'pb_reply', generation: 1 });
    playback('reply', 'pb_reply', REPLY_FILL, FrameFlags.None);

    expect(audio.enqueuedFrames.map((f) => f.fill)).toEqual([REPLY_FILL, REPLY_FILL]);
    audio.renderedCallback?.(1, 0);
    audio.renderedCallback?.(1, 1);

    const acks = sentJson().filter((m) => m.type === 'playback.ack');
    expect(acks.some((m) => m.status === 'completed')).toBe(true);
    const a = controller.getState().captions.find((c) => c.spanId === 'sp_a');
    expect(a?.playbackId).toBe('pb_reply');
    expect(unavailableCount(controller)).toBe(0);
  });
});

describe('web production code has no local speech synthesis', () => {
  const SRC = join(__dirname, '..');
  const FORBIDDEN = /speechSynthesis|SpeechSynthesisUtterance|new Audio\(/;

  function walk(dir: string, out: string[] = []): string[] {
    for (const name of readdirSync(dir)) {
      const p = join(dir, name);
      if (statSync(p).isDirectory()) walk(p, out);
      else if (/\.ts$/.test(name) && !/\.test\.ts$/.test(name)) out.push(p);
    }
    return out;
  }

  it('finds no browser speech synthesis or prerecorded Audio element in src', () => {
    const offenders = walk(SRC)
      .filter((f) => FORBIDDEN.test(readFileSync(f, 'utf8')))
      .map((f) => relative(SRC, f).split(sep).join('/'));
    expect(offenders).toEqual([]);
  });
});
