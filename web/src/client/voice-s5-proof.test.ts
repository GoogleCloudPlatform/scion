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
 * Offline synthetic S5 proof harness, browser slice F6/F7/F9/F10
 * (Part of ptone/scion#13056). Depends on the selected-speech-only Hub behaviour
 * of GoogleCloudPlatform/scion#8057 (recall-gate-denial) and
 * GoogleCloudPlatform/scion#8058 (s3-receipt-fallbacks): a muted or away session gets captions
 * only, and a failed receipt keeps its true outcome plus one "Audio unavailable."
 * status. The browser can only prove what it renders and acknowledges from
 * synthetic wire, so these tests mirror those wire shapes. No live calls, no
 * microphone, no real sends.
 */

import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  FrameFlags,
  FrameKind,
  defaultAudioFormat,
  encodeAudioFrame,
  type AudioFormat,
} from './voice-protocol.js';
import type { VoiceAudioCaptureSession, VoiceAudioEngine } from './voice-audio.js';
import { VoiceController } from './voice-controller.js';
import { getVoiceProactiveStore, resetVoiceProactiveStoreForTests } from './voice-proactive.js';
import { VoiceDebugTranscriptController } from './voice-debug-transcript-controller.js';
import type { VoiceDebugTranscriptEntry } from './voice-debug-transcript-types.js';
import '../components/voice/voice-debug-transcript-drawer.js';
import type { ScionVoiceDebugTranscriptDrawer } from '../components/voice/voice-debug-transcript-drawer.js';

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
  sessionId = 'vs_sel_1';
  readyExtras: Record<string, unknown> = {};
  completeHandshake(): void {
    this.onopen?.(new Event('open'));
    this.onmessage?.({
      data: JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: this.sessionId,
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        capabilities: ['spoken_confirm_v1', 'direct_answers'],
        ...this.readyExtras,
      }),
    } as MessageEvent);
  }
  receive(data: string | ArrayBuffer): void {
    this.onmessage?.({ data } as MessageEvent);
  }
}

const UNAVAILABLE = 'Audio unavailable.';
const DENIED_TEXT = "I didn't send that.";
const UNKNOWN_TEXT = 'Delivery status is unconfirmed.';

const user = {
  type: 'caption.update',
  speaker: 'user',
  span_id: 'sp_u',
  seq: 1,
  text: 'Synthetic question.',
  final: true,
  utterance_id: 'utt_1',
};
const assistant = {
  type: 'caption.update',
  speaker: 'assistant',
  span_id: 'sp_a',
  seq: 2,
  text: 'Synthetic authorized answer.',
  final: true,
  utterance_id: 'utt_1',
  outcome_kind: 'direct_answer',
};
const status = {
  type: 'caption.update',
  speaker: 'assistant',
  span_id: 'sp_unavail',
  seq: 3,
  text: UNAVAILABLE,
  final: true,
  utterance_id: 'utt_1',
};

describe('S5 proof: F6 deliberate mute/away, F7 stale session, F9 receipt outcome', () => {
  const controllers: VoiceController[] = [];
  afterEach(() => {
    while (controllers.length > 0) controllers.pop()!.destroyForTests();
    resetVoiceProactiveStoreForTests();
  });

  /** Valid start/frame/end sequence for one playback on a socket. */
  function playSeq(
    sock: MockSocket,
    kind: string,
    id: string,
    fill: number,
    flags: number = FrameFlags.None
  ): void {
    const send = (msg: Record<string, unknown>): void =>
      sock.receive(JSON.stringify({ v: 1, epoch: 1, ...msg }));
    send({
      type: 'playback.start',
      playback_id: id,
      stream_id: 1,
      generation: 1,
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
          generation: 1,
          sequence: seq,
          payload: new Uint8Array(960).fill(fill),
        })
      );
    }
    send({
      type: 'playback.end',
      playback_id: id,
      generation: 1,
      reason: 'generated',
      last_sent_seq: 1,
    });
  }

  async function connect(readyExtras: Record<string, unknown> = {}) {
    const audio = new FakeAudioEngine();
    const sockets: MockSocket[] = [];
    let n = 0;
    const controller = new VoiceController({
      audioEngine: audio,
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: (): WebSocket => {
          const s = new MockSocket();
          s.sessionId = `vs_s5_${++n}`;
          s.readyExtras = readyExtras;
          sockets.push(s);
          queueMicrotask(() => s.completeHandshake());
          return s as unknown as WebSocket;
        },
      },
    });
    controllers.push(controller);
    await controller.connect();
    const sendTo = (sock: MockSocket, msg: Record<string, unknown>): void =>
      sock.receive(JSON.stringify({ v: 1, epoch: 1, ...msg }));
    const sentJson = (sock: MockSocket): Array<Record<string, unknown>> =>
      sock.sent
        .filter((m): m is string => typeof m === 'string')
        .map((s) => JSON.parse(s) as Record<string, unknown>);
    return { controller, audio, sockets, sendTo, sentJson };
  }

  const count = (c: VoiceController, text: string): number =>
    c.getState().captions.filter((x) => x.text.includes(text)).length;

  function expectNoCredit(c: VoiceController, sent: Array<Record<string, unknown>>): void {
    for (const cap of c.getState().captions) {
      if (cap.speaker !== 'assistant') continue;
      expect(cap.playbackId).toBeUndefined();
      expect(cap.playbackCompleted).toBeFalsy();
    }
    expect(sent.filter((m) => m.type === 'playback.ack')).toEqual([]);
    expect(sent.filter((m) => m.type === 'answer.source')).toEqual([]);
    expect(sent.filter((m) => m.type === 'card.action')).toEqual([]);
  }

  it('F6 muted device: mute persists, a proactive stream is cancelled unplayed; unmuted control plays', async () => {
    const muted = await connect({ device_muted: true, device_announcements_allowed: true });
    expect(getVoiceProactiveStore().getState().muted).toBe(true);
    for (const m of [user, assistant]) muted.sendTo(muted.sockets[0], m);
    playSeq(muted.sockets[0], 'proactive_update', 'pb_pro', 0x44);

    expect(getVoiceProactiveStore().getState().muted).toBe(true);
    expect(muted.audio.enqueuedFrames).toEqual([]);
    const sent = muted.sentJson(muted.sockets[0]);
    expect(
      sent.filter((m) => m.type === 'session.cancel' && m.reason === 'device_muted')
    ).toHaveLength(1);
    expect(sent.filter((m) => m.type === 'playback.ack' && m.status === 'completed')).toEqual([]);
    expect(count(muted.controller, UNAVAILABLE)).toBe(0);
    expectNoCredit(
      muted.controller,
      sent.filter((m) => m.type !== 'session.cancel')
    );

    // Control: the same stream on an unmuted device reaches the audio engine.
    controllers.pop()!.destroyForTests();
    resetVoiceProactiveStoreForTests();
    const open = await connect({ device_muted: false, device_announcements_allowed: true });
    expect(getVoiceProactiveStore().getState().muted).toBe(false);
    playSeq(open.sockets[0], 'proactive_update', 'pb_pro', 0x44);
    expect(open.audio.enqueuedFrames.map((f) => f.fill)).toEqual([0x44, 0x44]);
    expect(open.sentJson(open.sockets[0]).filter((m) => m.type === 'session.cancel')).toEqual([]);
  });

  it('F6 control: an eligible-but-unspoken turn shows the status exactly once', async () => {
    const { controller, sockets, sendTo } = await connect({ device_muted: false });
    for (const m of [user, assistant, status]) sendTo(sockets[0], m);
    expect(count(controller, UNAVAILABLE)).toBe(1);
  });

  it('F7 stale session: a full playback sequence on the closed socket is neither rendered nor acked; the fresh socket completes', async () => {
    const { controller, audio, sockets, sendTo, sentJson } = await connect();
    sockets[0].close(1000, 'superseded');
    await controller.connect();
    expect(sockets.length).toBeGreaterThanOrEqual(2);
    const fresh = sockets[sockets.length - 1];
    const before = controller.getState().captions.length;

    sendTo(sockets[0], { ...assistant, playback_id: 'pb_stale', generation: 1 });
    playSeq(sockets[0], 'reply', 'pb_stale', 0x33);

    expect(controller.getState().captions.length).toBe(before);
    expect(count(controller, UNAVAILABLE)).toBe(0);
    expect(audio.enqueuedFrames).toEqual([]);
    expect(sentJson(sockets[0]).filter((m) => m.type === 'playback.ack')).toEqual([]);
    expect(sentJson(fresh).filter((m) => m.type === 'playback.ack')).toEqual([]);

    // Control: the equivalent sequence on the fresh socket renders and completes.
    sendTo(fresh, { ...assistant, playback_id: 'pb_fresh', generation: 1 });
    playSeq(fresh, 'reply', 'pb_fresh', 0x22);
    expect(audio.enqueuedFrames.map((f) => f.fill)).toEqual([0x22, 0x22]);
    audio.renderedCallback?.(1, 0);
    audio.renderedCallback?.(1, 1);
    const acks = sentJson(fresh).filter((m) => m.type === 'playback.ack');
    expect(acks.some((m) => m.playback_id === 'pb_fresh' && m.status === 'completed')).toBe(true);
    expect(controller.getState().captions.find((c) => c.spanId === 'sp_a')?.playbackId).toBe(
      'pb_fresh'
    );
  });

  const receiptCases = [
    { outcome: 'denied', text: DENIED_TEXT, reason: 'not_allowed' },
    { outcome: 'unknown', text: UNKNOWN_TEXT, reason: 'timeout' },
  ] as const;
  for (const rc of receiptCases) {
    it(`F9 receipt ${rc.outcome}: receipt and canonical caption together, one status, no false success, no credit`, async () => {
      const { controller, sockets, sendTo, sentJson } = await connect();
      sendTo(sockets[0], user);
      sendTo(sockets[0], {
        type: 'tool.result',
        request_id: 'req_1',
        utterance_id: 'utt_1',
        outcome: rc.outcome,
        recipient: 'scout',
        reason: rc.reason,
      });
      sendTo(sockets[0], { ...assistant, outcome_kind: undefined, text: rc.text });
      sendTo(sockets[0], status);

      const receipts = controller.getState().receipts;
      expect(receipts).toHaveLength(1);
      expect(receipts[0].outcome).toBe(rc.outcome);
      expect(receipts.some((r) => r.outcome === 'accepted')).toBe(false);
      const assistantTexts = controller
        .getState()
        .captions.filter((c) => c.speaker === 'assistant')
        .map((c) => c.text);
      expect(assistantTexts).toEqual([rc.text, UNAVAILABLE]);
      expect(
        assistantTexts.some(
          (t) => /\b(sent|accepted|delivered)\b/i.test(t) && !/didn't send/i.test(t)
        )
      ).toBe(false);
      expect(count(controller, UNAVAILABLE)).toBe(1);
      expectNoCredit(controller, sentJson(sockets[0]));
      expect(controller.getState().error).toBeFalsy();
    });
  }
});

const entry = (
  id: string,
  source: 'caption_only' | 'non_verbal_cue',
  cue: 'ok' | 'skipped'
): VoiceDebugTranscriptEntry => ({
  entry_id: id,
  log_session_id: 'vdt_s5',
  turn_group_key: `vt_${id}`,
  attempt_seq: 1,
  entry_kind: 'ordinary_turn',
  created_at: '2026-12-23T05:01:00Z',
  expires_at: '2026-12-23T05:30:00Z',
  turn_ref: `vt-${id}`,
  user_input_transcription: { status: 'unavailable', reason: 'not_enabled', text: null },
  translation: { status: 'unavailable', reason: 'not_supported', text: null },
  intended_speech: { status: 'skipped', source, text: null },
  provider_output_transcript: { status: 'empty', reason: 'provider_empty', text: null },
  browser_playback_status: {
    cue_playback: { status: cue },
    speech_playback: { status: 'skipped' },
    playback_ack_received: false,
  },
});

describe('S5 proof: F10 debug transcript display', () => {
  afterEach(() => {
    document.body.innerHTML = '';
    vi.unstubAllGlobals();
  });

  it('shows no speech text for Audio unavailable and never labels a cue or caption-only row as spoken', async () => {
    const fetchMock = vi.fn().mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          entries: [
            entry('ent_co', 'caption_only', 'skipped'),
            entry('ent_cue', 'non_verbal_cue', 'ok'),
          ],
        }),
        { status: 200 }
      )
    );
    vi.stubGlobal('fetch', fetchMock);
    const ctrl = new VoiceDebugTranscriptController({
      now: () => Date.parse('2026-12-23T05:05:00Z'),
      createChannel: () => null,
    });
    await ctrl.loadEntries();
    const drawer = document.createElement(
      'scion-voice-debug-transcript-drawer'
    ) as ScionVoiceDebugTranscriptDrawer;
    drawer.debugController = ctrl;
    drawer.open = true;
    drawer.mode = 'review';
    document.body.appendChild(drawer);
    await drawer.updateComplete;

    const text = (drawer.shadowRoot!.textContent ?? '').replace(/\s+/g, ' ');
    expect(text).toContain('Caption only');
    expect(text).toContain('Non-verbal cue');
    expect(text).not.toContain(UNAVAILABLE);
    expect(text).toContain('Spoken reply: Skipped');
    expect(text).not.toMatch(/Spoken reply: Started/);
    ctrl.dispose();
  });
});
