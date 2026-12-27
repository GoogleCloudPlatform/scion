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
import { defaultAudioFormat, type AudioFormat } from '../../client/voice-protocol.js';
import type { VoiceAudioCaptureSession, VoiceAudioEngine } from '../../client/voice-audio.js';
import { VoiceController } from '../../client/voice-controller.js';
import { resetVoiceEventsStateForTests } from '../../client/voice-events.js';
import { ScionPageVoice } from './voice.js';

class StubTrack {
  label = 'Desk Mic';
  muted = false;
  readyState = 'live';
  stop = vi.fn();
}

class StubStream {
  tracks = [new StubTrack()];
  getTracks() {
    return this.tracks;
  }
  getAudioTracks() {
    return this.tracks;
  }
}

class StubAudioEngine implements VoiceAudioEngine {
  streams: StubStream[] = [];
  emitPcm: ((pcm: Uint8Array, meta?: { sourcePeak?: number }) => void) | null = null;
  flushes: number[] = [];

  acquireMicrophone(): Promise<MediaStream> {
    const s = new StubStream();
    this.streams.push(s);
    return Promise.resolve(s as unknown as MediaStream);
  }
  stopMediaStream(stream: MediaStream | null | undefined): void {
    stream?.getTracks().forEach((t) => t.stop());
  }
  startCaptureWorklet(
    stream: MediaStream,
    _format: AudioFormat,
    onPcm: (pcm: Uint8Array, meta?: { sourcePeak?: number }) => void
  ): Promise<VoiceAudioCaptureSession> {
    this.emitPcm = onPcm;
    return Promise.resolve({ stop: () => this.stopMediaStream(stream) });
  }
  underrunListener: ((generation?: number) => void) | null = null;
  setUnderrunListener(listener: ((generation?: number) => void) | null): void {
    this.underrunListener = listener;
  }

  enqueuePlaybackFrame(): Promise<void> {
    return Promise.resolve();
  }
  flushPlayback(minGeneration: number): void {
    this.flushes.push(minGeneration);
  }
  dispose(): void {
    // no-op
  }
}

class StubSocket {
  static readonly OPEN = 1;
  binaryType: BinaryType = 'arraybuffer';
  readyState = StubSocket.OPEN;
  sent: Array<string | ArrayBuffer> = [];
  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;

  send(data: string | ArrayBuffer): void {
    this.sent.push(data);
  }
  close(): void {
    this.onclose?.({ code: 1000, reason: 'client_exit' } as CloseEvent);
  }
  ready(): void {
    this.onopen?.(new Event('open'));
    this.onmessage?.({
      data: JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: 'vs_ui_1',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        capabilities: ['spoken_confirm_v1', 'reply_state_v1'],
      }),
    } as MessageEvent);
  }
  receive(data: string): void {
    this.onmessage?.({ data } as MessageEvent);
  }
}

const TURN_A = 'vt-a1b2c3d4e5f6g7h8j9k0m1n2p3';
const TURN_B = 'vt-zzzzzzzzzzzzzzzzzzzzzzzz99';
const TURN_CLARIFY = 'vt-clarify000000000000000001';
const REPLY_1 = 'vr-r1r1r1r1r1r1r1r1r1r1r1r1ab';

describe('Live activity interaction reference', () => {
  const mounted: ScionPageVoice[] = [];
  const controllers: VoiceController[] = [];
  let writeText: ReturnType<typeof vi.fn>;

  async function mountPage() {
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.includes('/api/v1/delegate/interactions')) {
          return Promise.resolve(
            new Response(JSON.stringify({ dispatches: [], completedReplies: [] }), { status: 200 })
          );
        }
        if (url.includes('/api/v1/voice/voices')) {
          return Promise.resolve(
            new Response(JSON.stringify({ provider: 'gemini', voices: [] }), { status: 200 })
          );
        }
        if (url.includes('/api/v1/voice/continuity')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                degraded: false,
                continuation_verified: false,
                playback_lease: { owner: true, active_elsewhere: false, generation: 1 },
                unresolved_intents: [],
                replay_offered_reply_ids: [],
              }),
              { status: 200 }
            )
          );
        }
        return Promise.resolve(new Response(JSON.stringify({ replies: [] }), { status: 200 }));
      })
    );
    writeText = vi.fn(() => Promise.resolve());
    vi.stubGlobal('navigator', { ...globalThis.navigator, clipboard: { writeText } });
    const sockets: StubSocket[] = [];
    const controller = new VoiceController({
      audioEngine: new StubAudioEngine(),
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: () => {
          const s = new StubSocket();
          sockets.push(s);
          queueMicrotask(() => s.ready());
          return s as unknown as WebSocket;
        },
      },
    });
    controllers.push(controller);
    const el = document.createElement('scion-page-voice') as ScionPageVoice;
    el.controller = controller;
    document.body.appendChild(el);
    mounted.push(el);
    await el.updateComplete;
    await controller.connect();
    return { el, sockets };
  }

  afterEach(() => {
    while (mounted.length > 0) mounted.pop()!.remove();
    while (controllers.length > 0) controllers.pop()!.destroyForTests();
    resetVoiceEventsStateForTests();
    vi.unstubAllGlobals();
  });

  const send = (s: StubSocket, m: Record<string, unknown>) =>
    s.receive(JSON.stringify({ v: 1, epoch: 1, ...m }));
  const card = (id: string, extra: Record<string, unknown> = {}) => ({
    type: 'reply.card',
    message_id: id,
    sender: 'builder',
    project: 'alpha',
    summary: 'Done',
    arrival_seq: 1,
    playback_state: 'pending',
    ...extra,
  });
  const caption = (span: string, utt: string, extra: Record<string, unknown> = {}) => ({
    type: 'caption.update',
    speaker: 'assistant',
    span_id: span,
    seq: 1,
    text: 'hello',
    final: true,
    utterance_id: utt,
    ...extra,
  });

  it('shows the short suffix and copies the full turn_ref for a normal dispatch turn', async () => {
    const { el, sockets } = await mountPage();
    send(sockets[0], {
      type: 'tool.result',
      request_id: 'req_1',
      utterance_id: 'utt_1',
      outcome: 'accepted',
      message_id: 'disp_1',
      recipient: 'builder',
      project: 'alpha',
      turn_ref: TURN_A,
    });
    await el.updateComplete;
    const root = el.shadowRoot!;
    const group = root.querySelector('[data-feed-item="dispatch"]')!;
    expect(group.querySelector('[data-interaction-suffix]')!.textContent).toContain(
      TURN_A.slice(-6)
    );
    expect(group.textContent).not.toContain(TURN_A);
    group.querySelector<HTMLButtonElement>('[data-copy-interaction-id]')!.click();
    await vi.waitFor(() => expect(writeText).toHaveBeenCalledWith(TURN_A));
  });

  it('copies the reply_ref of an unsolicited reply before playback, never the active turn_ref', async () => {
    const { el, sockets } = await mountPage();
    send(sockets[0], {
      type: 'tool.result',
      request_id: 'req_active',
      utterance_id: 'utt_active',
      outcome: 'accepted',
      message_id: 'disp_active',
      turn_ref: TURN_A,
    });
    send(sockets[0], card('reply_unsolicited', { reply_ref: REPLY_1 }));
    await el.updateComplete;
    const replyCard = el.shadowRoot!.querySelector('[data-reply-card="reply_unsolicited"]')!;
    const btn = replyCard.querySelector<HTMLButtonElement>('[data-copy-interaction-id]')!;
    expect(replyCard.querySelector('[data-interaction-suffix]')!.textContent).toContain(
      REPLY_1.slice(-6)
    );
    btn.click();
    await vi.waitFor(() => expect(writeText).toHaveBeenCalledWith(REPLY_1));
    expect(writeText).not.toHaveBeenCalledWith(TURN_A);
  });

  it('keeps the same reply_ref when a retry arrives with a distinct play_ref', async () => {
    const { el, sockets } = await mountPage();
    send(
      sockets[0],
      card('reply_retry', { reply_ref: REPLY_1, play_ref: 'vp-first00000000000000000001' })
    );
    await el.updateComplete;
    send(
      sockets[0],
      card('reply_retry', { reply_ref: REPLY_1, play_ref: 'vp-second0000000000000000002' })
    );
    await el.updateComplete;
    const btn = el
      .shadowRoot!.querySelector('[data-reply-card="reply_retry"]')!
      .querySelector<HTMLButtonElement>('[data-copy-interaction-id]')!;
    btn.click();
    await vi.waitFor(() => expect(writeText).toHaveBeenCalledTimes(1));
    expect(writeText).toHaveBeenCalledWith(REPLY_1);
  });

  it('copies only the current turn for an unrelated request after a clarification', async () => {
    const { el, sockets } = await mountPage();
    send(sockets[0], caption('cap_stale', 'utt_stale', { turn_ref: TURN_A }));
    send(sockets[0], caption('cap_clarify', 'utt_clarify', { turn_ref: TURN_CLARIFY }));
    send(sockets[0], caption('cap_new', 'utt_new', { turn_ref: TURN_B }));
    await el.updateComplete;
    const items = [...el.shadowRoot!.querySelectorAll('[data-feed-item="standalone-turn"]')];
    const fresh = items.find((i) => i.getAttribute('data-utterance-id') === 'utt_new')!;
    fresh.querySelector<HTMLButtonElement>('[data-copy-interaction-id]')!.click();
    await vi.waitFor(() => expect(writeText).toHaveBeenCalledWith(TURN_B));
    expect(writeText).not.toHaveBeenCalledWith(TURN_CLARIFY);
    expect(writeText).not.toHaveBeenCalledWith(TURN_A);
  });

  it('clears Copied and shows a failure on a rejected retry, keeping focus', async () => {
    const { el, sockets } = await mountPage();
    send(sockets[0], card('reply_fail', { reply_ref: REPLY_1 }));
    await el.updateComplete;
    const row = el.shadowRoot!.querySelector('[data-reply-card="reply_fail"]')!;
    const btn = row.querySelector<HTMLButtonElement>('[data-copy-interaction-id]')!;
    btn.focus();
    btn.click();
    await vi.waitFor(() => expect(btn.textContent).toContain('Copied'));
    writeText.mockRejectedValueOnce(new Error('denied'));
    btn.click();
    await vi.waitFor(() =>
      expect(row.querySelector('[data-copy-interaction-failed]')!.textContent).toContain(
        'Couldn’t copy ID'
      )
    );
    expect(btn.textContent).not.toContain('Copied');
    expect(row.querySelector('[data-copy-interaction-id]')).toBe(btn);
    expect(el.shadowRoot!.activeElement).toBe(btn);
    btn.click();
    await vi.waitFor(() => expect(row.querySelector('[data-copy-interaction-failed]')).toBeNull());
  });

  it('keeps dispatch groups and standalone items in one shared card style rule', () => {
    const styles = (ScionPageVoice as unknown as { styles: { cssText: string }[] }).styles;
    const css = (Array.isArray(styles) ? styles : [styles]).map((c) => c.cssText).join('\n');
    expect(css).toMatch(/\.feed-group,\s*\.feed-standalone\s*\{[^}]*padding:/);
  });

  it('renders legacy items without any references and without a Diagnostics row', async () => {
    const { el, sockets } = await mountPage();
    send(sockets[0], {
      type: 'tool.result',
      request_id: 'req_legacy',
      outcome: 'accepted',
      message_id: 'disp_legacy',
    });
    send(sockets[0], card('reply_legacy'));
    send(sockets[0], caption('cap_legacy', 'utt_legacy'));
    send(sockets[0], card('reply_bad', { reply_ref: 'not a valid ref!' }));
    await el.updateComplete;
    const root = el.shadowRoot!;
    expect(root.querySelector('[data-feed-item="dispatch"]')).not.toBeNull();
    expect(root.querySelector('[data-reply-card="reply_legacy"]')).not.toBeNull();
    expect(root.querySelector('[data-feed-item="standalone-turn"]')).not.toBeNull();
    expect(root.querySelector('[data-interaction-diag]')).toBeNull();
  });
});
