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
import './voice.js';
import type { ScionPageVoice } from './voice.js';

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

describe('Live feed presentation', () => {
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

  const sections = (root: ParentNode) => ({
    cards: root.querySelectorAll('[data-voice-feed] > li'),
    captions: root.querySelectorAll('[data-voice-caption-stream] > li'),
    history: root.querySelector<HTMLDetailsElement>('[data-feed-history]'),
  });
  const accepted = (n: number, recipient = 'builder') => ({
    type: 'tool.result',
    request_id: `req_${n}`,
    utterance_id: `utt_${n}`,
    outcome: 'accepted',
    message_id: `disp_${n}`,
    recipient,
    project: 'alpha',
  });

  it('keeps greeting and plain status turns as captions with zero cards', async () => {
    const { el, sockets } = await mountPage();
    send(sockets[0], caption('s1', 'utt_hi', { text: 'Hi, how can I help?' }));
    send(
      sockets[0],
      caption('s2', 'utt_status', { text: 'Two agents are idle.', outcome_kind: 'direct_answer' })
    );
    await el.updateComplete;
    const s = sections(el.shadowRoot!);
    expect(s.captions).toHaveLength(2);
    expect(s.cards).toHaveLength(0);
    expect(s.history).toBeNull();
  });

  it('collapses an accepted receipt and its caption into one closed history entry', async () => {
    const { el, sockets } = await mountPage();
    send(sockets[0], accepted(1));
    send(sockets[0], caption('r1', 'utt_1', { request_id: 'req_1', text: 'Sent it.' }));
    await el.updateComplete;
    const s = sections(el.shadowRoot!);
    expect(s.cards).toHaveLength(0);
    expect(s.history).not.toBeNull();
    expect(s.history!.open).toBe(false);
    expect(s.history!.querySelector('summary')!.textContent).toContain('History (1)');
    const entries = s.history!.querySelectorAll('[data-feed-history-request]');
    expect(entries).toHaveLength(1);
    expect(entries[0].textContent).toContain('Sent it.');
    expect(el.shadowRoot!.querySelectorAll('[data-feed-presentation="card"]')).toHaveLength(0);
  });

  it('keeps separate requests to one agent as separate history entries', async () => {
    const { el, sockets } = await mountPage();
    send(sockets[0], accepted(1));
    send(sockets[0], accepted(2));
    await el.updateComplete;
    const history = sections(el.shadowRoot!).history!;
    expect(history.querySelectorAll('[data-feed-history-request]')).toHaveLength(2);
  });

  it('announces a new receipt once and keeps expanded state across arrivals', async () => {
    const { el, sockets } = await mountPage();
    send(sockets[0], accepted(1));
    await el.updateComplete;
    const announcer = () =>
      el.shadowRoot!.querySelector('[data-feed-history-announcer]')!.textContent!.trim();
    expect(announcer()).toBe('Sent to builder. Added to history (1).');
    const history = sections(el.shadowRoot!).history!;
    history.open = true;
    // Unrelated arrival and re-render: no new announcement, still expanded.
    send(sockets[0], caption('s1', 'utt_hi', { text: 'Hello.' }));
    await el.updateComplete;
    expect(announcer()).toBe('Sent to builder. Added to history (1).');
    expect(sections(el.shadowRoot!).history!.open).toBe(true);
    send(sockets[0], accepted(2));
    await el.updateComplete;
    expect(announcer()).toBe('Sent to builder. Added to history (2).');
    expect(sections(el.shadowRoot!).history!.open).toBe(true);
  });

  it('shows a warning after acceptance as a visible card, not buried in history', async () => {
    const { el, sockets } = await mountPage();
    send(sockets[0], accepted(1));
    await el.updateComplete;
    expect(sections(el.shadowRoot!).history).not.toBeNull();
    send(sockets[0], {
      type: 'session.error',
      code: 'provider_error',
      stage: 'speech_synthesis',
      request_id: 'req_1',
      message: 'speech failed',
      recoverable: true,
    });
    await el.updateComplete;
    const s = sections(el.shadowRoot!);
    expect(s.cards).toHaveLength(1);
    expect(s.cards[0].textContent).toContain('audio playback failed');
    expect(s.history).toBeNull();
  });

  it('shows a clarification once, not as both a caption and a card', async () => {
    const { el, sockets } = await mountPage();
    send(
      sockets[0],
      caption('c1', 'utt_c', { text: 'Which agent do you mean?', outcome_kind: 'clarification' })
    );
    await el.updateComplete;
    const root = el.shadowRoot!;
    expect(sections(root).captions).toHaveLength(0);
    expect(sections(root).cards).toHaveLength(1);
    // The existing sr-only announcer repeats the prompt for screen readers only.
    expect(sections(root).cards[0].textContent!.split('Which agent do you mean?')).toHaveLength(2);
  });

  it('keeps each pending reply individually counted and addressable', async () => {
    const { el, sockets } = await mountPage();
    send(sockets[0], accepted(1));
    send(sockets[0], card('reply_a', { reply_to_message_id: 'disp_1', arrival_seq: 1 }));
    send(sockets[0], card('reply_b', { reply_to_message_id: 'disp_1', arrival_seq: 2 }));
    await el.updateComplete;
    const root = el.shadowRoot!;
    expect(root.querySelector('[data-reply-card="reply_a"]')).not.toBeNull();
    expect(root.querySelector('[data-reply-card="reply_b"]')).not.toBeNull();
    expect(root.querySelector('[data-pending-heading]')!.textContent).toContain('(2)');
  });

  it('gives same-recipient, same-minute history entries unique accessible names', async () => {
    const { el, sockets } = await mountPage();
    send(sockets[0], accepted(1));
    send(sockets[0], accepted(2));
    send(sockets[0], accepted(3, 'other'));
    await el.updateComplete;
    const names = [...el.shadowRoot!.querySelectorAll('[data-feed-history-request-summary]')].map(
      (n) => n.textContent!.replace(/\s+/g, ' ').trim()
    );
    expect(new Set(names).size).toBe(names.length);
    expect(names.filter((n) => n.includes('#1'))).toHaveLength(1);
    expect(names.filter((n) => n.includes('#2'))).toHaveLength(1);
    expect(names.find((n) => n.includes('other'))).not.toMatch(/#/);
  });

  const warn = (n: number) => ({
    type: 'session.error',
    code: 'provider_error',
    stage: 'speech_synthesis',
    request_id: `req_${n}`,
    message: 'speech failed',
    recoverable: true,
  });

  it('moves focus to the visible item when the last focused history entry becomes a warning', async () => {
    const { el, sockets } = await mountPage();
    send(sockets[0], accepted(1));
    await el.updateComplete;
    const root = el.shadowRoot!;
    root.querySelector<HTMLDetailsElement>('[data-feed-history]')!.open = true;
    const summary = root.querySelector<HTMLElement>('[data-feed-history-request-summary]')!;
    summary.focus();
    expect(root.activeElement).toBe(summary);
    send(sockets[0], warn(1));
    await el.updateComplete;
    expect(root.querySelector('[data-feed-history]')).toBeNull();
    const item = root.querySelector('[data-voice-feed] [data-dispatch-id="req_1"]');
    expect(item).not.toBeNull();
    expect(root.activeElement).toBe(item);
  });

  it('moves focus to a stable heading when the History summary itself disappears', async () => {
    const { el, sockets } = await mountPage();
    send(sockets[0], accepted(1));
    await el.updateComplete;
    const root = el.shadowRoot!;
    root.querySelector<HTMLElement>('[data-feed-history-summary]')!.focus();
    send(sockets[0], warn(1));
    await el.updateComplete;
    expect(root.querySelector('[data-feed-history]')).toBeNull();
    expect(root.activeElement).toBe(root.querySelector('[data-pending-heading]'));
  });

  it('keeps focus and expansion on an ordinary arrival and never steals focus elsewhere', async () => {
    const { el, sockets } = await mountPage();
    send(sockets[0], accepted(1));
    await el.updateComplete;
    const root = el.shadowRoot!;
    const history = root.querySelector<HTMLDetailsElement>('[data-feed-history]')!;
    history.open = true;
    const summary = root.querySelector<HTMLElement>('[data-feed-history-request-summary]')!;
    summary.focus();
    send(sockets[0], accepted(2));
    await el.updateComplete;
    expect(root.activeElement).toBe(summary);
    expect(root.querySelector<HTMLDetailsElement>('[data-feed-history]')!.open).toBe(true);
    // Focus elsewhere is left alone when History changes.
    const other = root.querySelector<HTMLElement>('[data-pending-heading]')!;
    other.focus();
    send(sockets[0], warn(2));
    await el.updateComplete;
    expect(root.activeElement).toBe(other);
  });
});
