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
import {
  VOICE_WS_RECALL_SUBPROTOCOL,
  defaultAudioFormat,
  type AudioFormat,
} from '../../client/voice-protocol.js';
import type { VoiceAudioCaptureSession, VoiceAudioEngine } from '../../client/voice-audio.js';
import { VoiceController } from '../../client/voice-controller.js';
import type { DelegateSourceFetcher } from '../../client/voice-source-api.js';
import './voice.js';
import type { ScionPageVoice } from './voice.js';

class StubAudioEngine implements VoiceAudioEngine {
  flushes: number[] = [];
  acquireMicrophone(): Promise<MediaStream> {
    return Promise.reject(new Error('mic should not be acquired'));
  }
  stopMediaStream(): void {}
  startCaptureWorklet(
    _stream: MediaStream,
    _format: AudioFormat,
    _onPcm: (pcm: Uint8Array) => void
  ): Promise<VoiceAudioCaptureSession> {
    return Promise.resolve({ stop: () => {} });
  }
  setUnderrunListener(): void {}
  enqueuePlaybackFrame(): Promise<void> {
    return Promise.resolve();
  }
  flushPlayback(minGeneration: number): void {
    this.flushes.push(minGeneration);
  }
  dispose(): void {}
}

class StubRecallSocket {
  static readonly OPEN = 1;
  static readonly CLOSED = 3;
  binaryType: BinaryType = 'arraybuffer';
  readyState = StubRecallSocket.OPEN;
  protocol = VOICE_WS_RECALL_SUBPROTOCOL;
  sent: string[] = [];
  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;

  send(data: string | ArrayBuffer): void {
    if (typeof data === 'string') this.sent.push(data);
  }
  close(code = 1000, reason = 'client_exit'): void {
    if (this.readyState === StubRecallSocket.CLOSED) return;
    this.readyState = StubRecallSocket.CLOSED;
    this.onclose?.({ code, reason } as CloseEvent);
  }
  ready(capabilities?: string[], sessionId = 'vs_w3_1'): void {
    this.onopen?.(new Event('open'));
    this.receive({
      v: 1,
      type: 'session.ready',
      session_id: sessionId,
      epoch: 1,
      audio: defaultAudioFormat(),
      credit_window_frames: 12,
      idle_timeout_ms: 60000,
      pending_count: 0,
      reconciled: true,
      capabilities: ['spoken_confirm_v1', ...(capabilities ?? [])],
    });
  }
  receive(payload: Record<string, unknown>): void {
    this.onmessage?.({ data: JSON.stringify({ v: 1, epoch: 1, ...payload }) } as MessageEvent);
  }
  cardActions(): Array<{ type: string; action?: string; message_id?: string }> {
    return this.sent
      .map((raw) => JSON.parse(raw) as { type: string; action?: string; message_id?: string })
      .filter((m) => m.type === 'card.action');
  }
}

function jsonResponse(status: number, body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('<scion-page-voice> W3 recall presentation and S7 source disclosure', () => {
  const cleanups: Array<() => void> = [];

  afterEach(() => {
    while (cleanups.length) cleanups.pop()!();
  });

  async function mount(
    sourceFetcher?: DelegateSourceFetcher,
    capabilities?: string[]
  ): Promise<{
    el: ScionPageVoice;
    ctrl: VoiceController;
    sock: StubRecallSocket;
    sockets: StubRecallSocket[];
  }> {
    let sock!: StubRecallSocket;
    const sockets: StubRecallSocket[] = [];
    const ctrl = new VoiceController({
      audioEngine: new StubAudioEngine(),
      wsOptions: {
        url: 'ws://localhost/api/v1/voice/ws',
        wsFactory: () => {
          sock = new StubRecallSocket();
          sockets.push(sock);
          return sock as unknown as WebSocket;
        },
      },
    });
    const el = document.createElement('scion-page-voice') as ScionPageVoice;
    el.controller = ctrl;
    if (sourceFetcher) el.sourceFetcher = sourceFetcher;
    document.body.appendChild(el);
    cleanups.push(() => {
      el.remove();
      ctrl.destroyForTests();
    });
    const connectPromise = ctrl.connect();
    sock.ready(capabilities);
    await connectPromise;
    await el.updateComplete;
    return { el, ctrl, sock, sockets };
  }

  it('does not label a caption-only recall turn as a spoken summary', async () => {
    const { el, sock } = await mount();

    sock.receive({
      type: 'caption.update',
      speaker: 'user',
      span_id: 'sp_u_co',
      seq: 1,
      text: 'What did the designer say?',
      final: true,
      utterance_id: 'utt_co',
    });
    sock.receive({
      type: 'answer.source',
      utterance_id: 'utt_co',
      state: 'unverified_fallback',
      answer_kind: 'recall',
      as_of: '2026-12-22T22:41:00Z',
      sources: [],
    });
    sock.receive({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_a_co',
      seq: 2,
      text: 'I found a reply, but I cannot repeat it reliably.',
      final: true,
      utterance_id: 'utt_co',
    });
    await el.updateComplete;

    const turn = el.shadowRoot!.querySelector<HTMLElement>('[data-utterance-id="utt_co"]')!;
    expect(turn.querySelectorAll('[data-spoken-summary]')).toHaveLength(0);
    expect(turn.textContent).not.toContain('Spoken summary');
    expect(turn.textContent).toContain('Caption only');
  });

  it('shows "Spoken summary" and matching caption once with "Read full reply", rendering S7 body via textContent only and restoring focus on Esc/Close', async () => {
    const xssBody =
      '<script>window.__xss=1</script><img src=x onerror="window.__xss=2">[click](javascript:alert(1))\nLine 2 verbatim.';
    const fetcher = vi.fn<DelegateSourceFetcher>().mockResolvedValue(
      jsonResponse(200, {
        messageId: 'msg_9',
        kind: 'reply',
        delegateId: 'd1',
        conversationId: 'c1',
        agentId: 'a1',
        agentSlug: 'designer',
        speaker: 'designer',
        recipient: 'you',
        projectSlug: 'alpha',
        body: xssBody,
        recordedAt: '2026-12-22T22:10:00Z',
        heard: 'played',
        replyState: 'acknowledged',
        verifiedLink: true,
        parentStatus: 'verified',
      })
    );
    const { el, sock } = await mount(fetcher);

    sock.receive({
      type: 'caption.update',
      speaker: 'user',
      span_id: 'sp_u',
      seq: 1,
      text: 'What did the designer say?',
      final: true,
      utterance_id: 'utt_1',
    });
    sock.receive({
      type: 'answer.source',
      utterance_id: 'utt_1',
      state: 'verified',
      answer_kind: 'recall',
      as_of: '2026-12-22T22:41:00Z',
      sources: [
        {
          ref: 's1',
          kind: 'reply',
          label: 'Designer · Alpha',
          recorded_at: '2026-12-22T22:10:00Z',
          card_ref: { message_id: 'msg_9', kind: 'reply' },
        },
      ],
    });
    sock.receive({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_a',
      seq: 1,
      text: 'The designer expected it by three.',
      final: true,
      playback_id: 'pb_1',
      generation: 1,
      utterance_id: 'utt_1',
    });
    await el.updateComplete;

    const root = el.shadowRoot!;
    // The stream has no completion ack yet, so the caption is not a spoken summary.
    const captionItems = root.querySelectorAll('[data-caption-span="sp_a"]');
    expect(captionItems).toHaveLength(1);
    expect(captionItems[0]?.hasAttribute('data-spoken-summary')).toBe(false);
    expect(captionItems[0]?.textContent).toContain('Playback unconfirmed');
    expect(captionItems[0]?.textContent).toContain('The designer expected it by three.');

    const opener = root.querySelector<HTMLButtonElement>('[data-read-full-reply="msg_9"]')!;
    expect(opener).not.toBeNull();
    expect(opener.textContent?.trim()).toBe('Read full reply');
    expect(opener.getAttribute('aria-expanded')).toBe('false');

    opener.click();
    await vi.waitFor(() => {
      expect(root.querySelector('[data-source-disclosure="msg_9"]')).not.toBeNull();
      expect(root.querySelector('[data-source-disclosure-body]')).not.toBeNull();
    });

    const blockquote = root.querySelector<HTMLElement>('[data-source-disclosure-body]')!;
    expect(blockquote.childElementCount).toBe(0);
    expect(blockquote.textContent).toBe(xssBody);
    expect(opener.getAttribute('aria-expanded')).toBe('true');

    // Close via Escape restores focus to the opener button.
    const disclosure = root.querySelector<HTMLElement>('[data-source-disclosure="msg_9"]')!;
    disclosure.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    await el.updateComplete;
    expect(root.querySelector('[data-source-disclosure]')).toBeNull();
    expect(root.activeElement).toBe(opener);

    // Reopen and close via Close button restores focus to the opener button.
    opener.click();
    await vi.waitFor(() => {
      expect(root.querySelector('[data-source-disclosure-close]')).not.toBeNull();
    });
    root.querySelector<HTMLButtonElement>('[data-source-disclosure-close]')!.click();
    await el.updateComplete;
    expect(root.querySelector('[data-source-disclosure]')).toBeNull();
    expect(root.activeElement).toBe(opener);
  });

  it('shows clean copy and NO body for unavailable (404), expired (410), and lookup_failed (503) states', async () => {
    const cases: Array<{ status: number; code: string; state: string; copy: string }> = [
      {
        status: 404,
        code: 'source_unavailable',
        state: 'unavailable',
        copy: 'That source is no longer available to you.',
      },
      {
        status: 410,
        code: 'source_expired',
        state: 'expired',
        copy: 'The original is older than 7 days and is no longer kept.',
      },
      {
        status: 503,
        code: 'lookup_failed',
        state: 'lookup_failed',
        copy: "Couldn't check the Hub right now.",
      },
    ];

    for (const tc of cases) {
      const fetcher = vi
        .fn<DelegateSourceFetcher>()
        .mockResolvedValue(jsonResponse(tc.status, { error: { code: tc.code, message: 'err' } }));
      const { el, sock } = await mount(fetcher);
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_err',
        state: 'verified',
        as_of: '2026-12-22T22:41:00Z',
        sources: [
          {
            ref: 's1',
            kind: 'reply',
            label: 'Designer · Alpha',
            recorded_at: '2026-12-22T22:10:00Z',
            card_ref: { message_id: 'msg_err', kind: 'reply' },
          },
        ],
      });
      await el.updateComplete;
      const root = el.shadowRoot!;
      root.querySelector<HTMLButtonElement>('[data-read-full-reply="msg_err"]')!.click();
      await vi.waitFor(() => {
        expect(root.querySelector(`[data-source-disclosure-state="${tc.state}"]`)).not.toBeNull();
      });
      expect(root.querySelector('[data-source-disclosure-error]')?.textContent?.trim()).toBe(
        tc.copy
      );
      expect(root.querySelector('[data-source-disclosure-body]')).toBeNull();
    }
  });

  it('shows revoked (expired_unheard) and missing_parent disclosures per S7 contract without leaking parent IDs', async () => {
    const fetcher = vi.fn<DelegateSourceFetcher>().mockResolvedValue(
      jsonResponse(200, {
        messageId: 'msg_rev',
        kind: 'reply',
        delegateId: 'd1',
        conversationId: 'c1',
        agentId: 'a1',
        agentSlug: 'designer',
        speaker: 'designer',
        recipient: 'you',
        projectSlug: 'alpha',
        body: 'Status update: waiting on review.',
        recordedAt: '2026-12-20T18:00:00Z',
        heard: 'expired_unheard',
        replyState: 'revoked',
        revoked: true,
        verifiedLink: false,
        parentStatus: 'missing_parent',
      })
    );
    const { el, sock } = await mount(fetcher);
    sock.receive({
      type: 'answer.source',
      utterance_id: 'utt_rev',
      state: 'verified',
      as_of: '2026-12-22T22:41:00Z',
      sources: [
        {
          ref: 's1',
          kind: 'reply',
          label: 'Designer · Alpha',
          recorded_at: '2026-12-20T18:00:00Z',
          card_ref: { message_id: 'msg_rev', kind: 'reply' },
        },
      ],
    });
    await el.updateComplete;
    const root = el.shadowRoot!;
    root.querySelector<HTMLButtonElement>('[data-read-full-reply="msg_rev"]')!.click();
    await vi.waitFor(() => {
      expect(root.querySelector('[data-source-disclosure-revoked]')).not.toBeNull();
    });
    expect(root.querySelector('[data-source-disclosure-missing-parent]')?.textContent?.trim()).toBe(
      'Not linked to a request'
    );
    expect(root.querySelector('[data-source-disclosure-body]')?.textContent).toBe(
      'Status update: waiting on review.'
    );
  });

  it('uses the source reply card as the visible transcript with a playback indicator for identical full reads, and keeps distinct spoken content accessible', async () => {
    const { el, sock } = await mount();
    const longBody =
      'First we clarified the scope, then shared the riddle, and finally picked teal for the accent.';

    sock.receive({
      type: 'reply.card',
      message_id: 'msg_full',
      sender: 'designer',
      project: 'alpha',
      summary: longBody,
      arrival_seq: 1,
      playback_state: 'playing',
    });
    sock.receive({
      type: 'playback.start',
      playback_id: 'pb_full',
      stream_id: 1,
      generation: 1,
      message_ids: ['msg_full'],
      kind: 'reply',
      audio: defaultAudioFormat(),
      start_seq: 1,
    });
    sock.receive({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_full',
      seq: 1,
      text: longBody,
      final: true,
      playback_id: 'pb_full',
      generation: 1,
    });
    await el.updateComplete;

    const root = el.shadowRoot!;
    const card = root.querySelector<HTMLElement>('[data-reply-card="msg_full"]')!;
    // Source card serves as visible transcript; no duplicate long block.
    expect(card.querySelector('[data-playback-transcript="source"]')?.textContent?.trim()).toBe(
      'Original transcript'
    );
    expect(card.querySelectorAll('.caption-item')).toHaveLength(0);
    expect(card.querySelector('[data-reply-body="msg_full"]')?.textContent).toBe(longBody);
    // Immediate Stop button is visible on the playing card.
    const stopBtn = card.querySelector<HTMLButtonElement>('[data-reply-stop-button="msg_full"]');
    expect(stopBtn).not.toBeNull();
    stopBtn!.click();
    await el.updateComplete;
    const cancels = sock.sent
      .map((raw) => JSON.parse(raw) as { type: string })
      .filter((m) => m.type === 'session.cancel');
    expect(cancels.length).toBeGreaterThanOrEqual(1);

    // Distinct spoken content on another card stays visible and accessible alongside preserved written card.
    sock.receive({
      type: 'reply.card',
      message_id: 'msg_diff',
      sender: 'reviewer',
      project: 'beta',
      summary: longBody,
      arrival_seq: 2,
      playback_state: 'completed',
    });
    sock.receive({
      type: 'playback.start',
      playback_id: 'pb_diff',
      stream_id: 2,
      generation: 2,
      message_ids: ['msg_diff'],
      kind: 'reply',
      audio: defaultAudioFormat(),
      start_seq: 1,
    });
    sock.receive({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_diff',
      seq: 1,
      text: 'Summary: clarified scope, shared a riddle, and chose teal.',
      final: true,
      playback_id: 'pb_diff',
      generation: 2,
    });
    await el.updateComplete;

    const diffCard = root.querySelector<HTMLElement>('[data-reply-card="msg_diff"]')!;
    expect(diffCard.querySelector('[data-reply-body="msg_diff"]')?.textContent).toBe(longBody);
    expect(diffCard.querySelectorAll('.caption-item')).toHaveLength(1);
    expect(diffCard.querySelector('.caption-item')?.textContent).toContain(
      'Summary: clarified scope, shared a riddle, and chose teal.'
    );
  });

  it('deduplicates a standalone full read when the source card is already in the feed, and announces concisely once', async () => {
    const { el, sock } = await mount();
    const originalBody = 'Exact wording: we chose teal for the primary accent.';
    sock.receive({
      type: 'reply.card',
      message_id: 'msg_in_feed',
      sender: 'designer',
      project: 'alpha',
      summary: originalBody,
      arrival_seq: 1,
      playback_state: 'completed',
    });
    sock.receive({
      type: 'caption.update',
      speaker: 'user',
      span_id: 'sp_u_exact',
      seq: 1,
      text: 'Read it all.',
      final: true,
      utterance_id: 'utt_exact',
    });
    sock.receive({
      type: 'answer.source',
      utterance_id: 'utt_exact',
      state: 'verified',
      answer_kind: 'recall',
      as_of: '2026-12-22T22:41:00Z',
      sources: [
        {
          ref: 's1',
          kind: 'reply',
          label: 'Designer · Alpha',
          recorded_at: '2026-12-22T22:10:00Z',
          card_ref: { message_id: 'msg_in_feed', kind: 'reply' },
        },
      ],
    });
    sock.receive({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_a_exact',
      seq: 1,
      text: originalBody,
      final: true,
      utterance_id: 'utt_exact',
    });
    await el.updateComplete;

    const root = el.shadowRoot!;
    const turn = root.querySelector<HTMLElement>('[data-utterance-id="utt_exact"]')!;
    // No duplicate assistant caption block in the turn.
    expect(turn.querySelectorAll('[data-spoken-summary]')).toHaveLength(0);
    expect(turn.querySelector('[data-full-read-indicator="msg_in_feed"]')).not.toBeNull();
    // Source card in feed shows the original transcript indicator.
    const card = root.querySelector<HTMLElement>('[data-reply-card="msg_in_feed"]')!;
    expect(card.querySelector('[data-playback-transcript="source"]')).not.toBeNull();
    // Live region announces concisely without repeating the whole body.
    expect(root.querySelector('[data-voice-announcer]')?.textContent?.trim()).toBe(
      'Reading full reply from Designer · Alpha.'
    );
  });

  it('dedupes screen-reader announcements between inline play status and [data-card-play-announcer], and card-local Stop leaves queued cards and mic state intact', async () => {
    const { el, ctrl, sock } = await mount();
    sock.receive({
      type: 'reply.card',
      message_id: 'msg_q1',
      sender: 'designer',
      project: 'alpha',
      summary: 'First queued reply.',
      arrival_seq: 1,
      playback_state: 'pending',
    });
    sock.receive({
      type: 'reply.card',
      message_id: 'msg_q2',
      sender: 'reviewer',
      project: 'beta',
      summary: 'Second queued reply stays in queue.',
      arrival_seq: 2,
      playback_state: 'pending',
    });
    await el.updateComplete;

    const root = el.shadowRoot!;
    root.querySelector<HTMLButtonElement>('[data-reply-play-button="msg_q1"]')!.click();
    await el.updateComplete;
    await el.updateComplete;

    // Inline play status is linked via aria-describedby and avoids duplicating
    // role="status" while [data-card-play-announcer] announces the exact same text.
    const inlineStatus = root.querySelector<HTMLElement>('[data-reply-play-status="msg_q1"]')!;
    expect(inlineStatus).not.toBeNull();
    expect(inlineStatus.getAttribute('role')).toBeNull();
    expect(root.querySelector('[data-card-play-announcer]')?.textContent?.trim()).toBe(
      'Preparing audio…'
    );

    // Non-recall card arriving directly in speech_failed (without Play click) keeps role="status"
    // so the failure is announced exactly once.
    sock.receive({
      type: 'reply.card',
      message_id: 'msg_fail_non_recall',
      sender: 'ops',
      project: 'gamma',
      summary: 'Ordinary non-recall reply.',
      arrival_seq: 3,
      playback_state: 'speech_failed',
    });
    await el.updateComplete;
    const failStatus = root.querySelector<HTMLElement>(
      '[data-reply-play-status="msg_fail_non_recall"]'
    )!;
    expect(failStatus).not.toBeNull();
    expect(failStatus.getAttribute('role')).toBe('status');

    // Start playing msg_q1, then click card-local Stop.
    sock.receive({
      type: 'playback.start',
      playback_id: 'pb_q1',
      stream_id: 1,
      generation: 1,
      message_ids: ['msg_q1'],
      kind: 'reply',
      audio: defaultAudioFormat(),
      start_seq: 1,
    });
    sock.receive({
      type: 'reply.card',
      message_id: 'msg_q1',
      sender: 'designer',
      project: 'alpha',
      summary: 'First queued reply.',
      arrival_seq: 1,
      playback_state: 'playing',
    });
    await el.updateComplete;

    root.querySelector<HTMLButtonElement>('[data-reply-stop-button="msg_q1"]')!.click();
    await el.updateComplete;

    // Both cards remain in the queue (neither dismissed), playback stopped, mic untouched.
    expect(ctrl.getState().playbackActive).toBe(false);
    expect(ctrl.getState().micState).toBe('mic_off');
    expect(root.querySelector('[data-reply-card="msg_q1"]')).not.toBeNull();
    expect(root.querySelector('[data-reply-card="msg_q2"]')).not.toBeNull();
    expect(
      sock.sent
        .map((raw) => JSON.parse(raw) as { type: string; action?: string })
        .filter((m) => m.type === 'card.action' && m.action === 'dismissed')
    ).toHaveLength(0);
  });

  it('announces a streaming summary whose first delta shares a prefix with the source as a summary, never as a full read', async () => {
    const { el, sock } = await mount();
    sock.receive({
      type: 'reply.card',
      message_id: 'msg_teal',
      sender: 'designer',
      project: 'alpha',
      summary: 'Teal is the choice we made',
      arrival_seq: 1,
      playback_state: 'completed',
    });
    sock.receive({
      type: 'playback.start',
      playback_id: 'pb_teal',
      stream_id: 1,
      generation: 1,
      kind: 'clarification',
      audio: defaultAudioFormat(),
      start_seq: 1,
    });
    sock.receive({
      type: 'answer.source',
      utterance_id: 'utt_teal',
      state: 'verified',
      answer_kind: 'recall',
      as_of: '2026-12-22T22:41:00Z',
      sources: [
        {
          ref: 's_teal',
          kind: 'reply',
          label: 'Designer · Alpha',
          recorded_at: '2026-12-22T22:10:00Z',
          card_ref: { message_id: 'msg_teal', kind: 'reply' },
        },
      ],
    });
    // First non-final delta shares a prefix ("Teal") with the source card.
    sock.receive({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_teal',
      seq: 1,
      text: 'Teal',
      final: false,
      utterance_id: 'utt_teal',
    });
    await el.updateComplete;
    const root = el.shadowRoot!;
    expect(root.querySelector('[data-voice-announcer]')?.textContent?.trim()).toBe('');

    // Final caption diverges into a summary -> announced as summary once, never "Reading full reply".
    sock.receive({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_teal',
      seq: 2,
      text: 'Teal was chosen after the color review.',
      final: true,
      utterance_id: 'utt_teal',
    });
    await el.updateComplete;
    const announced = root.querySelector('[data-voice-announcer]')?.textContent?.trim() ?? '';
    expect(announced).toContain('Answer: Teal was chosen after the color review.');
    expect(announced).not.toContain('Reading full reply');
  });

  it('shows card-local Stop only for the card whose reply playback is active, never for stale playing cards or standalone exact reads', async () => {
    const { el, ctrl, sock } = await mount();
    const bodyA = 'Stale playing card body.';
    const bodyB = 'Actively playing card body.';

    // Card A has stale server playback_state='playing' and is a full-read target,
    // while unrelated reply playback is active for Card B (pb_b).
    sock.receive({
      type: 'reply.card',
      message_id: 'msg_a',
      sender: 'designer',
      project: 'alpha',
      summary: bodyA,
      arrival_seq: 1,
      playback_state: 'playing',
    });
    sock.receive({
      type: 'answer.source',
      utterance_id: 'utt_a',
      state: 'verified',
      answer_kind: 'recall',
      as_of: '2026-12-22T22:41:00Z',
      sources: [
        {
          ref: 's_a',
          kind: 'reply',
          label: 'Designer · Alpha',
          recorded_at: '2026-12-22T22:10:00Z',
          card_ref: { message_id: 'msg_a', kind: 'reply' },
        },
      ],
    });
    sock.receive({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_a',
      seq: 1,
      text: bodyA,
      final: true,
      utterance_id: 'utt_a',
    });
    sock.receive({
      type: 'reply.card',
      message_id: 'msg_b',
      sender: 'reviewer',
      project: 'beta',
      summary: bodyB,
      arrival_seq: 2,
      playback_state: 'playing',
    });
    sock.receive({
      type: 'playback.start',
      playback_id: 'pb_b',
      stream_id: 1,
      generation: 1,
      message_ids: ['msg_b'],
      kind: 'reply',
      audio: defaultAudioFormat(),
      start_seq: 1,
    });
    await el.updateComplete;

    const root = el.shadowRoot!;
    const cardA = root.querySelector<HTMLElement>('[data-reply-card="msg_a"]')!;
    const cardB = root.querySelector<HTMLElement>('[data-reply-card="msg_b"]')!;

    // Card A shows "Original transcript" (never "Playing original") and NO card Stop.
    expect(cardA.querySelector('[data-playback-transcript="source"]')?.textContent?.trim()).toBe(
      'Original transcript'
    );
    expect(cardA.querySelector('[data-reply-stop-button="msg_a"]')).toBeNull();

    // Direct stopCardPlayback for A must NOT interrupt Card B's playback.
    ctrl.stopCardPlayback('msg_a', 'user_stop');
    expect(ctrl.getState().playbackActive).toBe(true);
    expect(
      sock.sent
        .map((r) => JSON.parse(r) as { type: string })
        .filter((m) => m.type === 'session.cancel')
    ).toHaveLength(0);

    // Card B has its own Stop button which interrupts ONLY Card B.
    const stopB = cardB.querySelector<HTMLButtonElement>('[data-reply-stop-button="msg_b"]')!;
    expect(stopB).not.toBeNull();
    stopB.click();
    await el.updateComplete;

    expect(ctrl.getState().playbackActive).toBe(false);
    const cancels = sock.sent
      .map((r) => JSON.parse(r) as { type: string; playback_id?: string })
      .filter((m) => m.type === 'session.cancel');
    expect(cancels).toHaveLength(1);
    expect(cancels[0]?.playback_id).toBe('pb_b');
  });

  it('still announces speech_failed and disconnected failures once on full-read target cards', async () => {
    const { el, ctrl, sock } = await mount();
    const body = 'Full-read target reply body.';

    sock.receive({
      type: 'reply.card',
      message_id: 'msg_fr_fail',
      sender: 'designer',
      project: 'alpha',
      summary: body,
      arrival_seq: 1,
      playback_state: 'pending',
    });
    sock.receive({
      type: 'answer.source',
      utterance_id: 'utt_fr_fail',
      state: 'verified',
      answer_kind: 'recall',
      as_of: '2026-12-22T22:41:00Z',
      sources: [
        {
          ref: 's_fr',
          kind: 'reply',
          label: 'Designer · Alpha',
          recorded_at: '2026-12-22T22:10:00Z',
          card_ref: { message_id: 'msg_fr_fail', kind: 'reply' },
        },
      ],
    });
    sock.receive({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_fr_fail',
      seq: 1,
      text: body,
      final: true,
      utterance_id: 'utt_fr_fail',
    });
    await el.updateComplete;

    // 1. Later speech_failed on the full-read target card -> inline status keeps role="status" (announced once).
    sock.receive({
      type: 'reply.card',
      message_id: 'msg_fr_fail',
      sender: 'designer',
      project: 'alpha',
      summary: body,
      arrival_seq: 1,
      playback_state: 'speech_failed',
    });
    await el.updateComplete;
    await Promise.resolve();
    await el.updateComplete;

    const root = el.shadowRoot!;
    const speechFailEl = root.querySelector<HTMLElement>('[data-reply-play-status="msg_fr_fail"]')!;
    expect(speechFailEl).not.toBeNull();
    expect(speechFailEl.getAttribute('role')).toBe('status');
    expect(root.querySelector('[data-card-play-announcer]')?.textContent?.trim()).toBe('');

    // 2. Passive disconnect while in speech_failed preserves speech_failed copy with role="status"
    //    (connection state is announced once in the offline feed notice, not repeated per card).
    sock.close();
    await el.updateComplete;
    await Promise.resolve();
    await el.updateComplete;

    const passiveDisconnectEl = root.querySelector<HTMLElement>(
      '[data-reply-play-status="msg_fr_fail"]'
    )!;
    expect(passiveDisconnectEl).not.toBeNull();
    expect(passiveDisconnectEl.getAttribute('data-play-phase')).toBe('idle');
    expect(passiveDisconnectEl.textContent?.trim()).toBe(
      'Unable to play audio for this reply. Text summary is preserved above.'
    );
    expect(passiveDisconnectEl.getAttribute('role')).toBe('status');
    expect(root.querySelector('[data-card-play-announcer]')?.textContent?.trim()).toBe('');

    // 3. Explicit play attempt while disconnected surfaces disconnected phase with role="status" once.
    ctrl.selectCard('msg_fr_fail');
    await el.updateComplete;
    await Promise.resolve();
    await el.updateComplete;

    const disconnectedAttemptEl = root.querySelector<HTMLElement>(
      '[data-reply-play-status="msg_fr_fail"]'
    )!;
    expect(disconnectedAttemptEl).not.toBeNull();
    expect(disconnectedAttemptEl.getAttribute('data-play-phase')).toBe('disconnected');
    expect(disconnectedAttemptEl.getAttribute('role')).toBe('status');
    expect(root.querySelector('[data-card-play-announcer]')?.textContent?.trim()).toBe('');
  });

  it('announces identical failure copy once per card sequentially and concurrently without text-equality suppression', async () => {
    const sockets: StubRecallSocket[] = [];
    const ctrl = new VoiceController({
      audioEngine: new StubAudioEngine(),
      wsOptions: {
        url: 'ws://localhost/api/v1/voice/ws',
        wsFactory: () => {
          const s = new StubRecallSocket();
          sockets.push(s);
          return s as unknown as WebSocket;
        },
      },
    });
    const el = document.createElement('scion-page-voice') as ScionPageVoice;
    el.controller = ctrl;
    document.body.appendChild(el);
    cleanups.push(() => {
      el.remove();
      ctrl.destroyForTests();
    });
    const connect1 = ctrl.connect();
    const s1 = sockets[0]!;
    s1.ready();
    await connect1;
    await el.updateComplete;

    // 1. Sequential identical copy across two cards:
    //    Card A fails while disconnected -> reconnect -> Card B arrives speech_failed -> disconnect again.
    s1.receive({
      type: 'reply.card',
      message_id: 'msg_seq_a',
      sender: 'designer',
      project: 'alpha',
      summary: 'Card A body.',
      arrival_seq: 1,
      playback_state: 'speech_failed',
    });
    await el.updateComplete;
    s1.close();
    await el.updateComplete;

    // Simulate clicking Play on Card A while disconnected (sets controller cardPlayAnnouncement to disconnected copy,
    // which must NOT enter [data-card-play-announcer] or suppress Card B).
    ctrl.selectCard('msg_seq_a');
    await el.updateComplete;
    await el.updateComplete;

    const root = el.shadowRoot!;
    expect(root.querySelector('[data-card-play-announcer]')?.textContent?.trim()).toBe('');
    expect(root.querySelector('[data-reply-play-status="msg_seq_a"]')?.getAttribute('role')).toBe(
      'status'
    );

    // Reconnect and receive Card B in speech_failed, then disconnect again.
    const connect2 = ctrl.connect();
    const s2 = sockets[1]!;
    s2.ready();
    await connect2;
    s2.receive({
      type: 'reply.card',
      message_id: 'msg_seq_b',
      sender: 'reviewer',
      project: 'beta',
      summary: 'Card B body.',
      arrival_seq: 2,
      playback_state: 'speech_failed',
    });
    await el.updateComplete;
    s2.close();
    await el.updateComplete;

    // 2. Concurrent identical copy: BOTH Card A and Card B have role="status" with identical disconnected copy,
    //    neither is silenced, and [data-card-play-announcer] does not duplicate failure copy.
    const statusA = root.querySelector<HTMLElement>('[data-reply-play-status="msg_seq_a"]')!;
    const statusB = root.querySelector<HTMLElement>('[data-reply-play-status="msg_seq_b"]')!;
    expect(statusA.getAttribute('role')).toBe('status');
    expect(statusB.getAttribute('role')).toBe('status');
    expect(statusA.textContent?.trim()).toBe(statusB.textContent?.trim());
    expect(root.querySelector('[data-card-play-announcer]')?.textContent?.trim()).toBe('');
  });

  it('gates follow-up focus UI on recall_focus_v1, uses "Use for follow-up" / "Using this reply" + Clear copy, and shows polite refusal notice on focus_unavailable', async () => {
    // Mixed-version: without recall_focus_v1 echoed, no control renders and nothing is sent.
    const noCap = await mount();
    noCap.sock.receive({
      type: 'reply.card',
      message_id: 'msg_no_cap',
      sender: 'designer',
      project: 'alpha',
      summary: 'No focus capability.',
      arrival_seq: 1,
      playback_state: 'completed',
    });
    await noCap.el.updateComplete;
    expect(noCap.el.shadowRoot!.querySelector('[data-discuss="msg_no_cap"]')).toBeNull();
    const sentBefore = noCap.sock.sent.length;
    noCap.ctrl.focusCard('msg_no_cap');
    noCap.ctrl.clearFocus();
    expect(noCap.sock.sent).toHaveLength(sentBefore);

    // With recall_focus_v1 echoed: control renders with new copy and handles refusal politely.
    const { el, sock } = await mount(undefined, ['recall_focus_v1']);
    sock.receive({
      type: 'reply.card',
      message_id: 'msg_focus_1',
      sender: 'designer',
      project: 'alpha',
      summary: 'Follow-up target.',
      arrival_seq: 1,
      playback_state: 'completed',
    });
    await el.updateComplete;

    const root = el.shadowRoot!;
    const btn = root.querySelector<HTMLButtonElement>('[data-discuss="msg_focus_1"]')!;
    expect(btn.textContent?.trim()).toBe('Use for follow-up');
    btn.click();
    await el.updateComplete;

    expect(root.querySelector('[data-in-focus]')?.textContent?.trim()).toBe('Using this reply');
    expect(root.querySelector('[data-clear-focus]')?.textContent?.trim()).toBe('Clear');

    // Refusal clears selection and renders polite status message without error banner.
    sock.receive({
      type: 'session.error',
      code: 'focus_unavailable',
      message: 'x',
      recoverable: true,
    });
    await el.updateComplete;

    expect(root.querySelector('[data-in-focus]')).toBeNull();
    expect(btn.getAttribute('aria-pressed')).toBe('false');
    const notice = root.querySelector<HTMLElement>('[data-focus-bar] [role="status"]')!;
    expect(notice).not.toBeNull();
    expect(notice.textContent?.trim()).toBe("Couldn't use this reply.");
    expect(root.querySelector('.error-banner')).toBeNull();
  });

  it('clears stale focusNotice on disconnect so it does not resurface after reconnect with recall_focus_v1, while still surfacing a new focus_unavailable error', async () => {
    const { el, ctrl, sockets } = await mount(undefined, ['recall_focus_v1']);
    sockets[0]!.receive({
      type: 'reply.card',
      message_id: 'msg_reconn_1',
      sender: 'designer',
      project: 'alpha',
      summary: 'Follow-up target.',
      arrival_seq: 1,
      playback_state: 'completed',
    });
    await el.updateComplete;

    const root = el.shadowRoot!;
    root.querySelector<HTMLButtonElement>('[data-discuss="msg_reconn_1"]')!.click();
    await el.updateComplete;
    expect(sockets[0]!.cardActions()).toEqual([
      expect.objectContaining({ type: 'card.action', action: 'focus', message_id: 'msg_reconn_1' }),
    ]);

    // Session 1 receives focus_unavailable: notice is visible in state and DOM before disconnect.
    sockets[0]!.receive({
      type: 'session.error',
      code: 'focus_unavailable',
      message: 'refused',
      recoverable: true,
    });
    await el.updateComplete;
    expect(ctrl.getState().focusNotice).toBe("Couldn't use this reply.");
    expect(root.querySelector('[data-focus-bar] [role="status"]')?.textContent?.trim()).toBe(
      "Couldn't use this reply."
    );
    expect(root.querySelector('[data-dismiss-focus-notice]')).not.toBeNull();

    // Transport drops (1006) and reconnects Session 2 with recall_focus_v1 still granted.
    sockets[0]!.close(1006, 'drop');
    await el.updateComplete;
    expect(ctrl.getState().focusNotice).toBeNull();
    expect(root.querySelector('[data-focus-bar]')).toBeNull();

    const reconnect = ctrl.connect();
    sockets[1]!.ready(['recall_focus_v1'], 'vs_w3_2');
    await reconnect;
    await el.updateComplete;

    // Stale focusNotice from Session 1 must stay absent in state and DOM after reconnect.
    expect(ctrl.getState().connectionState).toBe('connected');
    expect(ctrl.getState().recallFocusGranted).toBe(true);
    expect(ctrl.getState().focusedMessageId).toBeNull();
    expect(ctrl.getState().focusNotice).toBeNull();
    expect(root.querySelector('[data-focus-bar]')).toBeNull();
    expect(root.querySelector('[data-dismiss-focus-notice]')).toBeNull();
    expect(sockets[1]!.cardActions()).toHaveLength(0);

    // A genuine new focus_unavailable error on Session 2 still surfaces in state and DOM.
    root.querySelector<HTMLButtonElement>('[data-discuss="msg_reconn_1"]')!.click();
    await el.updateComplete;
    expect(sockets[1]!.cardActions()).toEqual([
      expect.objectContaining({ type: 'card.action', action: 'focus', message_id: 'msg_reconn_1' }),
    ]);

    sockets[1]!.receive({
      type: 'session.error',
      code: 'focus_unavailable',
      message: 'refused again',
      recoverable: true,
    });
    await el.updateComplete;
    expect(ctrl.getState().focusedMessageId).toBeNull();
    expect(ctrl.getState().focusNotice).toBe("Couldn't use this reply.");
    expect(root.querySelector('[data-focus-bar] [role="status"]')?.textContent?.trim()).toBe(
      "Couldn't use this reply."
    );
    expect(root.querySelector('[data-dismiss-focus-notice]')).not.toBeNull();
  });

  it('unmounts focus controls on reverse capability loss (with-focus -> no-focus) while keeping reply card intact and emitting zero focus frames', async () => {
    const { el, ctrl, sockets } = await mount(undefined, ['recall_focus_v1']);
    sockets[0]!.receive({
      type: 'reply.card',
      message_id: 'msg_rev_loss_1',
      sender: 'designer',
      project: 'alpha',
      summary: 'Focused before capability loss.',
      arrival_seq: 1,
      playback_state: 'completed',
    });
    await el.updateComplete;

    const root = el.shadowRoot!;
    root.querySelector<HTMLButtonElement>('[data-discuss="msg_rev_loss_1"]')!.click();
    await el.updateComplete;

    expect(ctrl.getState().recallFocusGranted).toBe(true);
    expect(ctrl.getState().focusedMessageId).toBe('msg_rev_loss_1');
    expect(root.querySelector('[data-reply-card="msg_rev_loss_1"]')).not.toBeNull();
    expect(root.querySelector('[data-in-focus]')?.textContent?.trim()).toBe('Using this reply');
    expect(root.querySelector('[data-clear-focus]')).not.toBeNull();
    expect(root.querySelector('[data-focus-bar]')).not.toBeNull();
    expect(sockets[0]!.cardActions()).toHaveLength(1);

    // Drop Session 1 and reconnect Session 2 without recall_focus_v1.
    sockets[0]!.close(1006, 'drop');
    await el.updateComplete;

    const reconnect = ctrl.connect();
    sockets[1]!.ready([], 'vs_w3_rev_2');
    await reconnect;
    await el.updateComplete;

    ctrl.focusCard('msg_rev_loss_1');
    ctrl.clearFocus();
    await el.updateComplete;

    expect(ctrl.getState().connectionState).toBe('connected');
    expect(ctrl.getState().recallFocusGranted).toBe(false);
    expect(ctrl.getState().focusedMessageId).toBeNull();
    expect(ctrl.getState().focusNotice).toBeNull();
    expect(root.querySelector('[data-reply-card="msg_rev_loss_1"]')).not.toBeNull();
    expect(root.querySelector('[data-discuss="msg_rev_loss_1"]')).toBeNull();
    expect(root.querySelector('[data-in-focus]')).toBeNull();
    expect(root.querySelector('[data-clear-focus]')).toBeNull();
    expect(root.querySelector('[data-focus-bar]')).toBeNull();
    expect(sockets[1]!.cardActions()).toHaveLength(0);
  });

  it.each(['Enter', ' '])(
    'restores keyboard focus to Mute button when toolbar Stop is activated via %j and cancels card plays + checking',
    async (key) => {
      vi.useFakeTimers();
      try {
        const { el, sock, ctrl } = await mount();
        sock.receive({
          type: 'reply.card',
          message_id: 'msg_tb_stop',
          sender: 'designer',
          project: 'alpha',
          summary: 'Reply playing during toolbar stop.',
          arrival_seq: 1,
          playback_state: 'queued',
        });
        ctrl.selectCard('msg_tb_stop');
        sock.receive({
          type: 'playback.start',
          playback_id: 'pb_global_stop',
          stream_id: 1,
          generation: 1,
          kind: 'assistant',
          audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
          start_seq: 1,
        });
        sock.receive({
          type: 'answer.source',
          utterance_id: 'utt_tb_checking',
          state: 'checking',
          sources: [],
        });
        vi.advanceTimersByTime(600);
        await el.updateComplete;

        const root = el.shadowRoot!;
        // Status-bar Stop is consolidated onto the toolbar strip Stop.
        expect(root.querySelector('.status-bar [data-voice-stop]')).toBeNull();
        const stopBtn = root.querySelector<HTMLButtonElement>('[data-voice-strip-stop]')!;
        expect(stopBtn).not.toBeNull();
        expect(stopBtn.textContent?.trim()).toBe('Stop playback');
        stopBtn.focus();
        expect(root.activeElement).toBe(stopBtn);

        stopBtn.dispatchEvent(new KeyboardEvent('keydown', { key, bubbles: true, composed: true }));
        stopBtn.dispatchEvent(
          new MouseEvent('click', { bubbles: true, composed: true, detail: 0 })
        );
        await el.updateComplete;
        await Promise.resolve();

        expect(root.querySelector('[data-voice-strip-stop]')).toBeNull();
        expect(root.querySelector('[data-answer-state="checking"]')).toBeNull();
        expect(ctrl.getState().cardPlayStates['msg_tb_stop']?.phase).toBe('interrupted');
        expect(ctrl.getState().micState).toBe('mic_off');
        const muteBtn = root.querySelector<HTMLElement>('[data-voice-strip-mute]')!;
        expect(document.activeElement).not.toBe(document.body);
        expect(root.activeElement).toBe(muteBtn);
      } finally {
        vi.useRealTimers();
      }
    }
  );

  it('hides global Stop when mic is active without playback, and preserves active mic when stopping simultaneous playback', async () => {
    const { el, sock, ctrl } = await mount();
    const root = el.shadowRoot!;

    // 1. Mic-only (hands-free listening, no playback) => NO global Stop button anywhere.
    const baseState = ctrl.getState();
    const listeningState = { ...baseState, micState: 'listening' as const, localListening: true };
    (el as unknown as { voiceState: typeof listeningState }).voiceState = listeningState;
    el.requestUpdate();
    await el.updateComplete;

    expect(root.querySelector('[data-voice-strip-stop]')).toBeNull();
    expect(root.querySelector('.status-bar [data-voice-stop]')).toBeNull();

    // 2. Simultaneous hands-free listening + active playback => single "Stop playback" shown.
    const cancelSpy = vi.spyOn(ctrl, 'cancelActiveInput');
    const micOffSpy = vi.spyOn(ctrl, 'micOff');
    sock.receive({
      type: 'playback.start',
      playback_id: 'pb_simultaneous',
      stream_id: 1,
      generation: 1,
      kind: 'assistant',
      audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
      start_seq: 1,
    });
    const simState = {
      ...ctrl.getState(),
      micState: 'listening' as const,
      localListening: true,
    };
    (el as unknown as { voiceState: typeof simState }).voiceState = simState;
    el.requestUpdate();
    await el.updateComplete;

    expect(root.querySelector('.status-bar [data-voice-stop]')).toBeNull();
    const stopBtn = root.querySelector<HTMLButtonElement>('[data-voice-strip-stop]')!;
    expect(stopBtn).not.toBeNull();
    expect(stopBtn.textContent?.trim()).toBe('Stop playback');

    stopBtn.click();
    await el.updateComplete;

    // Playback stopped, mic state preserved (never cancelled or turned off).
    expect(ctrl.getState().playbackActive).toBe(false);
    expect(cancelSpy).not.toHaveBeenCalled();
    expect(micOffSpy).not.toHaveBeenCalled();
    expect(
      sock.sent
        .map((r) => JSON.parse(r) as { type: string })
        .filter((m) => m.type === 'input.cancel')
    ).toHaveLength(0);
    expect(
      sock.sent
        .map((r) => JSON.parse(r) as { type: string })
        .filter((m) => m.type === 'session.cancel').length
    ).toBeGreaterThanOrEqual(1);
  });

  it.each(['Enter', ' '])(
    'restores keyboard focus to the feed heading when checking-row Stop is activated via %j',
    async (key) => {
      vi.useFakeTimers();
      try {
        const { el, sock } = await mount();
        sock.receive({
          type: 'answer.source',
          utterance_id: 'utt_checking_stop',
          state: 'checking',
          sources: [],
        });
        vi.advanceTimersByTime(600);
        await el.updateComplete;

        const root = el.shadowRoot!;
        const stopBtn = root.querySelector<HTMLButtonElement>(
          '[data-answer-state="checking"] [data-voice-stop]'
        )!;
        expect(stopBtn).not.toBeNull();
        expect(stopBtn.textContent?.trim()).toBe('Stop checking');
        stopBtn.focus();
        expect(root.activeElement).toBe(stopBtn);

        stopBtn.dispatchEvent(new KeyboardEvent('keydown', { key, bubbles: true, composed: true }));
        stopBtn.dispatchEvent(
          new MouseEvent('click', { bubbles: true, composed: true, detail: 0 })
        );
        await el.updateComplete;
        await Promise.resolve();

        expect(root.querySelector('[data-answer-state="checking"] [data-voice-stop]')).toBeNull();
        const feedHeading = root.querySelector<HTMLElement>('[data-voice-feed-heading]')!;
        expect(document.activeElement).not.toBe(document.body);
        expect(root.activeElement).toBe(feedHeading);
      } finally {
        vi.useRealTimers();
      }
    }
  );

  it('does not steal focus when toolbar or checking-row Stop is triggered while focus is elsewhere', async () => {
    vi.useFakeTimers();
    try {
      const { el, sock } = await mount();
      sock.receive({
        type: 'reply.card',
        message_id: 'msg_other_focus',
        sender: 'designer',
        project: 'alpha',
        summary: 'Another card.',
        arrival_seq: 1,
        playback_state: 'completed',
      });
      sock.receive({
        type: 'playback.start',
        playback_id: 'pb_other_focus',
        stream_id: 1,
        generation: 1,
        kind: 'assistant',
        audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
        start_seq: 1,
      });
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_other_focus',
        state: 'checking',
        sources: [],
      });
      vi.advanceTimersByTime(600);
      await el.updateComplete;

      const root = el.shadowRoot!;
      const otherBtn = root.querySelector<HTMLButtonElement>(
        '[data-reply-play-button="msg_other_focus"]'
      )!;
      expect(otherBtn).not.toBeNull();
      otherBtn.focus();
      expect(root.activeElement).toBe(otherBtn);

      // Programmatic click on toolbar Stop while focus is on otherBtn must not steal focus.
      const toolbarStop = root.querySelector<HTMLButtonElement>('[data-voice-strip-stop]')!;
      toolbarStop.click();
      await el.updateComplete;
      await Promise.resolve();
      expect(root.activeElement).toBe(otherBtn);

      // Re-open checking state and trigger checking-row Stop while focus is on otherBtn.
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_other_focus_2',
        state: 'checking',
        sources: [],
      });
      vi.advanceTimersByTime(600);
      await el.updateComplete;

      const checkingStop = root.querySelector<HTMLButtonElement>(
        '[data-answer-state="checking"] [data-voice-stop]'
      )!;
      checkingStop.click();
      await el.updateComplete;
      await Promise.resolve();
      expect(root.activeElement).toBe(otherBtn);
    } finally {
      vi.useRealTimers();
    }
  });

  it('handles reply_renderer_v1 summary -> full -> failure -> retry full -> Stop with late summary rejection and focus recovery', async () => {
    const originalBody =
      'Deployment finished for `api-worker` (id 37a7a707-8a8a-48f6-9328-1596f072ef78). Note: check staging logs before Friday.';
    const summaryText =
      'The coordinator says deployment finished, and staging logs still need a check before Friday. Technical details are in the written reply.';
    const fullText =
      'Reply from coordinator. Deployment finished for api worker. Note: check staging logs before Friday. Technical details are in the written reply.';

    const { el, sock } = await mount(['recall_focus_v1', 'reply_renderer_v1']);
    sock.receive({
      type: 'session.ready',
      session_id: 'vs_rr_w3_1',
      audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
      credit_window_frames: 12,
      idle_timeout_ms: 60000,
      pending_count: 0,
      reconciled: true,
      play_retry_v1: true,
      reply_renderer_v1: true,
      capabilities: ['spoken_confirm_v1', 'recall_focus_v1', 'reply_renderer_v1'],
    });
    sock.receive({
      type: 'reply.card',
      message_id: 'msg_rr_flow',
      sender: 'coordinator',
      project: 'scion',
      summary: originalBody,
      arrival_seq: 1,
      playback_state: 'completed',
      has_summary: true,
      active_rendition: 'summary',
    });
    sock.receive({
      type: 'playback.start',
      playback_id: 'pb_rr_sum_1',
      stream_id: 1,
      generation: 1,
      message_ids: ['msg_rr_flow'],
      kind: 'reply',
      audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
      start_seq: 1,
      rendition: 'summary',
    });
    sock.receive({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'cap_rr_sum_1',
      seq: 1,
      text: summaryText,
      final: true,
      playback_id: 'pb_rr_sum_1',
      rendition: 'summary',
    });
    sock.receive({
      type: 'playback.end',
      playback_id: 'pb_rr_sum_1',
      generation: 1,
      reason: 'completed',
      last_sent_seq: 1,
    });
    await el.updateComplete;

    const root = el.shadowRoot!;
    const card = root.querySelector('[data-reply-card="msg_rr_flow"]')!;
    expect(card.querySelector('[data-reply-original-body="msg_rr_flow"]')?.textContent).toBe(
      originalBody
    );
    expect(
      card.querySelector('[data-caption-rendition-label="summary"]')?.textContent?.trim()
    ).toBe('Summary caption'); // stream not yet acknowledged as completed

    // 1. Tap Read full reply -> single card.action (rendition: 'full'), summary not relabeled as full.
    const readFullBtn = card.querySelector<HTMLButtonElement>(
      '[data-reply-read-full-button="msg_rr_flow"]'
    )!;
    readFullBtn.focus();
    readFullBtn.click();
    await el.updateComplete;
    const fullActions1 = sock.sent
      .map((s) => JSON.parse(s) as Record<string, unknown>)
      .filter((m) => m.type === 'card.action' && m.action === 'selected' && m.rendition === 'full');
    expect(fullActions1).toHaveLength(1);
    const attempt1 = String(fullActions1[0].attempt_id);
    expect(card.querySelector('[data-caption-rendition-label="full"]')).toBeNull();

    // 2. Full attempt fails -> restores labeled Spoken summary, single inline role="status" failure,
    //    not duplicated in [data-card-play-announcer], and Read full reply becomes "Try again".
    sock.receive({
      type: 'reply.card',
      message_id: 'msg_rr_flow',
      sender: 'coordinator',
      project: 'scion',
      summary: originalBody,
      arrival_seq: 1,
      playback_state: 'speech_failed',
      has_summary: true,
      attempt_id: attempt1,
    });
    await el.updateComplete;
    await Promise.resolve();
    expect(
      card.querySelector('[data-caption-rendition-label="summary"]')?.textContent?.trim()
    ).toBe('Summary caption'); // stream not yet acknowledged as completed
    const statusEl = card.querySelector('[data-reply-play-status="msg_rr_flow"]');
    expect(statusEl?.getAttribute('role')).toBe('status');
    expect(statusEl?.textContent).toContain('Audio still unavailable');
    expect(root.querySelector('[data-card-play-announcer]')?.textContent?.trim()).not.toContain(
      'Audio still unavailable'
    );
    expect(readFullBtn.textContent?.trim()).toBe('Try again');
    expect(readFullBtn.getAttribute('aria-label')).toBe(
      'Try reading full reply from coordinator again'
    );

    // 3. Retry full -> sends one new full action; late summary caption cannot take over.
    readFullBtn.click();
    await el.updateComplete;
    const fullActions2 = sock.sent
      .map((s) => JSON.parse(s) as Record<string, unknown>)
      .filter((m) => m.type === 'card.action' && m.action === 'selected' && m.rendition === 'full');
    expect(fullActions2).toHaveLength(2);
    const attempt2 = String(fullActions2[1].attempt_id);

    sock.receive({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'cap_rr_late_summary',
      seq: 2,
      text: 'LATE STALE SUMMARY',
      final: true,
      playback_id: 'pb_rr_sum_1',
      attempt_id: attempt1,
      rendition: 'summary',
    });
    await el.updateComplete;
    expect(card.querySelector('[data-caption-span="cap_rr_late_summary"]')).toBeNull();

    // 4. Retry full starts playing -> card-local Stop playback appears; global Stop playback appears.
    sock.receive({
      type: 'playback.start',
      playback_id: 'pb_rr_full_2',
      stream_id: 2,
      generation: 2,
      message_ids: ['msg_rr_flow'],
      kind: 'reply',
      audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
      start_seq: 1,
      attempt_id: attempt2,
      rendition: 'full',
    });
    sock.receive({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'cap_rr_full_2',
      seq: 1,
      text: fullText,
      final: false,
      playback_id: 'pb_rr_full_2',
      attempt_id: attempt2,
      rendition: 'full',
    });
    await el.updateComplete;
    expect(card.querySelector('[data-caption-rendition-label="full"]')?.textContent?.trim()).toBe(
      'Full reply caption'
    );
    expect(root.querySelectorAll('[data-voice-strip-stop]')).toHaveLength(1);
    const cardStopBtn = card.querySelector<HTMLButtonElement>(
      '[data-reply-stop-button="msg_rr_flow"]'
    )!;
    expect(cardStopBtn).not.toBeNull();

    // 5. Card-local Stop playback -> stops audio, restores focus to Read full reply (initiating control),
    //    and blocks late captions from the stopped attempt.
    cardStopBtn.focus();
    cardStopBtn.click();
    await el.updateComplete;
    await Promise.resolve();
    expect(card.querySelector('[data-reply-stop-button="msg_rr_flow"]')).toBeNull();
    expect(root.activeElement).toBe(readFullBtn);

    sock.receive({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'cap_rr_after_stop',
      seq: 2,
      text: 'LATE CAPTION AFTER STOP',
      final: true,
      playback_id: 'pb_rr_full_2',
      attempt_id: attempt2,
      rendition: 'full',
    });
    await el.updateComplete;
    expect(card.querySelector('[data-caption-span="cap_rr_after_stop"]')).toBeNull();
    expect(card.querySelector('[data-reply-original-body="msg_rr_flow"]')?.textContent).toBe(
      originalBody
    );
  });

  it('deduplicates a reply_renderer_v1 full caption when verbatim identical to the written reply', async () => {
    const plainBody = 'Deployment finished with zero errors and all checks green.';
    const { el, sock } = await mount(['recall_focus_v1', 'reply_renderer_v1']);
    sock.receive({
      type: 'session.ready',
      session_id: 'vs_rr_dedupe',
      audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
      credit_window_frames: 12,
      idle_timeout_ms: 60000,
      pending_count: 0,
      reconciled: true,
      play_retry_v1: true,
      reply_renderer_v1: true,
      capabilities: ['spoken_confirm_v1', 'recall_focus_v1', 'reply_renderer_v1'],
    });
    sock.receive({
      type: 'reply.card',
      message_id: 'msg_rr_exact',
      sender: 'coordinator',
      project: 'scion',
      summary: plainBody,
      arrival_seq: 1,
      playback_state: 'completed',
      has_summary: true,
      active_rendition: 'full',
    });
    sock.receive({
      type: 'playback.start',
      playback_id: 'pb_rr_exact',
      stream_id: 1,
      generation: 1,
      message_ids: ['msg_rr_exact'],
      kind: 'reply',
      audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
      start_seq: 1,
      rendition: 'full',
    });
    sock.receive({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'cap_rr_exact',
      seq: 1,
      text: `Coordinator said: ${plainBody}`,
      final: true,
      playback_id: 'pb_rr_exact',
      rendition: 'full',
    });
    await el.updateComplete;

    const card = el.shadowRoot!.querySelector('[data-reply-card="msg_rr_exact"]')!;
    expect(card.hasAttribute('data-source-transcript-active')).toBe(true);
    expect(card.querySelector('[data-playback-transcript="source"]')).not.toBeNull();
    expect(card.querySelector('[data-caption-rendition-label="full"]')).toBeNull();
    expect(card.querySelector('[data-reply-original-body="msg_rr_exact"]')?.textContent).toBe(
      plainBody
    );
  });

  it('keeps Spoken summary visible and never relabels it as Original transcript even when summary text equals card body', async () => {
    const bodyText = 'Deployment finished with zero errors and all checks green.';
    const { el, sock } = await mount(['recall_focus_v1', 'reply_renderer_v1']);
    sock.receive({
      type: 'session.ready',
      session_id: 'vs_rr_sum_same_body',
      audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
      credit_window_frames: 12,
      idle_timeout_ms: 60000,
      pending_count: 0,
      reconciled: true,
      play_retry_v1: true,
      reply_renderer_v1: true,
      capabilities: ['spoken_confirm_v1', 'recall_focus_v1', 'reply_renderer_v1'],
    });
    sock.receive({
      type: 'reply.card',
      message_id: 'msg_rr_sum_exact',
      sender: 'coordinator',
      project: 'scion',
      summary: bodyText,
      arrival_seq: 1,
      playback_state: 'completed',
      has_summary: true,
      active_rendition: 'summary',
    });
    sock.receive({
      type: 'playback.start',
      playback_id: 'pb_rr_sum_exact',
      stream_id: 1,
      generation: 1,
      message_ids: ['msg_rr_sum_exact'],
      kind: 'reply',
      audio: { encoding: 'pcm16', sample_rate_hz: 24000, channels: 1, frame_duration_ms: 20 },
      start_seq: 1,
      rendition: 'summary',
    });
    sock.receive({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'cap_rr_sum_exact',
      seq: 1,
      text: bodyText,
      final: true,
      playback_id: 'pb_rr_sum_exact',
      rendition: 'summary',
    });
    await el.updateComplete;

    const card = el.shadowRoot!.querySelector('[data-reply-card="msg_rr_sum_exact"]')!;
    expect(
      card.querySelector('[data-caption-rendition-label="summary"]')?.textContent?.trim()
    ).toBe('Summary caption'); // stream not yet acknowledged as completed
    expect(card.querySelector('[data-caption-text="cap_rr_sum_exact"]')?.textContent).toBe(
      bodyText
    );
    expect(card.querySelector('[data-caption-rendition="summary"]')).not.toBeNull();
    expect(card.hasAttribute('data-source-transcript-active')).toBe(false);
    expect(card.querySelector('[data-playback-transcript="source"]')).toBeNull();
    expect(card.querySelector('[data-reply-original-body="msg_rr_sum_exact"]')?.textContent).toBe(
      bodyText
    );
  });

  describe('Checked as_of timestamp truthfulness (zero source reads vs verified reads)', () => {
    const syntheticInboxGroups = (decisionsCount: number) => [
      { id: 'decisions', state: 'ok', count: decisionsCount, capped: false },
      { id: 'reviews_to_address', state: 'ok', count: 0, capped: false },
      { id: 'reviews_requested', state: 'ok', count: 0, capped: false },
      { id: 'agent_questions', state: 'ok', count: 0, capped: false },
      { id: 'agent_secrets', state: 'ok', count: 0, capped: false },
      { id: 'pending_secrets', state: 'ok', count: 0, capped: false },
      { id: 'agent_commands', state: 'ok', count: 0, capped: false },
      { id: 'unread_conversations', state: 'ok', count: 0, capped: false },
    ];

    it('hides Checked as_of across repeated refusals when zero source reads occur', async () => {
      const { el, sock } = await mount(undefined, ['recall', 'inbox_read_v1']);

      // First ambiguous / unopened-Inbox refusal (zero source reads).
      sock.receive({
        type: 'caption.update',
        speaker: 'user',
        span_id: 'sp_u_ref1',
        seq: 1,
        text: 'check messages',
        final: true,
        utterance_id: 'utt_ref1',
      });
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_ref1',
        state: 'ambiguous',
        answer_kind: 'recall',
        as_of: '2026-12-28T22:01:00Z',
      });
      sock.receive({
        type: 'caption.update',
        speaker: 'assistant',
        span_id: 'sp_a_ref1',
        seq: 2,
        text: 'Do you want me to check your Scion Inbox?',
        final: true,
        utterance_id: 'utt_ref1',
      });

      // Repeated refusal on a follow-up turn (still zero source reads).
      sock.receive({
        type: 'caption.update',
        speaker: 'user',
        span_id: 'sp_u_ref2',
        seq: 3,
        text: 'just check it',
        final: true,
        utterance_id: 'utt_ref2',
      });
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_ref2',
        state: 'ambiguous',
        answer_kind: 'recall',
        as_of: '2026-12-28T22:02:00Z',
      });
      sock.receive({
        type: 'caption.update',
        speaker: 'assistant',
        span_id: 'sp_a_ref2',
        seq: 4,
        text: 'Say "check my Scion Inbox" if you want me to open it.',
        final: true,
        utterance_id: 'utt_ref2',
      });

      // Unopened Inbox unavailable/ambiguous reason without spoken caption still hides Checked.
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_ref3',
        state: 'unavailable',
        answer_kind: 'inbox',
        reason: 'ambiguous',
        as_of: '2026-12-28T22:03:00Z',
      });

      await el.updateComplete;
      const root = el.shadowRoot!;

      expect(root.querySelectorAll('[data-answer-as-of]')).toHaveLength(0);
      expect(root.textContent ?? '').not.toContain('Checked');
      expect(root.textContent ?? '').toContain('Do you want me to check your Scion Inbox?');
      expect(root.textContent ?? '').toContain(
        'Say "check my Scion Inbox" if you want me to open it.'
      );
      expect(root.querySelector('[data-answer-copy]')?.textContent?.trim()).toBe(
        'Your Scion Inbox or unplayed Voice replies?'
      );
      expect(root.querySelectorAll('[data-answer-state="ambiguous"]')).toHaveLength(0);
    });

    it('recovers cleanly when the user confirms and opens Inbox on the next turn', async () => {
      const { el, sock } = await mount(undefined, ['recall', 'inbox_read_v1']);

      // Turn 1: ambiguous refusal, Inbox not opened.
      sock.receive({
        type: 'caption.update',
        speaker: 'user',
        span_id: 'sp_u_rec1',
        seq: 1,
        text: 'anything waiting?',
        final: true,
        utterance_id: 'utt_rec1',
      });
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_rec1',
        state: 'ambiguous',
        answer_kind: 'recall',
        as_of: '2026-12-28T22:05:00Z',
      });
      sock.receive({
        type: 'caption.update',
        speaker: 'assistant',
        span_id: 'sp_a_rec1',
        seq: 2,
        text: 'Do you want me to check your Scion Inbox?',
        final: true,
        utterance_id: 'utt_rec1',
      });
      await el.updateComplete;

      const root = el.shadowRoot!;
      expect(root.querySelectorAll('[data-answer-as-of]')).toHaveLength(0);
      expect(root.querySelector('scion-voice-inbox-card')).toBeNull();

      // Turn 2: user explicitly confirms -> verified Inbox read.
      sock.receive({
        type: 'caption.update',
        speaker: 'user',
        span_id: 'sp_u_rec2',
        seq: 3,
        text: 'Yes, check my Scion Inbox.',
        final: true,
        utterance_id: 'utt_rec2',
      });
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_rec2',
        state: 'verified',
        answer_kind: 'inbox',
        as_of: '2026-12-28T22:06:00Z',
        sources: [
          {
            ref: 'i1',
            kind: 'hub',
            label: 'Scion Inbox',
            recorded_at: '2026-12-28T22:06:00Z',
          },
        ],
        inbox: {
          generated_at: '2026-12-28T22:06:00Z',
          partial: false,
          complete: true,
          total: 2,
          total_capped: false,
          href: '/profile/inbox',
          groups: syntheticInboxGroups(2),
        },
      });
      sock.receive({
        type: 'caption.update',
        speaker: 'assistant',
        span_id: 'sp_a_rec2',
        seq: 4,
        text: 'Two decisions need you.',
        final: true,
        utterance_id: 'utt_rec2',
      });
      await el.updateComplete;

      // Turn 1 stays free of Checked as_of; Turn 2 renders the verified Inbox card without a duplicate footer.
      expect(root.querySelectorAll('[data-answer-as-of]')).toHaveLength(0);
      expect(root.querySelectorAll('[data-answer-state="ambiguous"]')).toHaveLength(0);
      const verifiedBlock = root.querySelector('[data-answer-state="verified"]');
      expect(verifiedBlock).not.toBeNull();
      const inboxCard = verifiedBlock!.querySelector('scion-voice-inbox-card') as
        | (HTMLElement & { inbox?: { generated_at: string; total: number } })
        | null;
      expect(inboxCard).not.toBeNull();
      expect(inboxCard!.inbox?.generated_at).toBe('2026-12-28T22:06:00Z');
      expect(inboxCard!.inbox?.total).toBe(2);
    });

    it('preserves truthful Checked as_of timestamps when a source read actually occurred', async () => {
      const { el, sock } = await mount(undefined, ['recall', 'inbox_read_v1']);

      // Verified recall read with cited source.
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_ok_1',
        state: 'verified',
        answer_kind: 'recall',
        as_of: '2026-12-28T22:10:00Z',
        sources: [
          {
            ref: 's1',
            kind: 'reply',
            label: 'Designer · Alpha',
            recorded_at: '2026-12-28T22:08:00Z',
          },
        ],
      });

      // Verified recall read with empty result set (Hub was checked).
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_ok_2',
        state: 'verified',
        answer_kind: 'recall',
        as_of: '2026-12-28T22:11:00Z',
        sources: [],
      });

      // Unverified fallback after a real source read.
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_ok_3',
        state: 'unverified_fallback',
        answer_kind: 'recall',
        as_of: '2026-12-28T22:12:00Z',
        sources: [
          {
            ref: 's2',
            kind: 'reply',
            label: 'Builder · Beta',
            recorded_at: '2026-12-28T22:09:00Z',
          },
        ],
      });

      await el.updateComplete;
      const root = el.shadowRoot!;
      const asOfNodes = Array.from(root.querySelectorAll('[data-answer-as-of]'));
      expect(asOfNodes).toHaveLength(3);
      for (const node of asOfNodes) {
        expect(node.textContent).toContain('Checked');
      }
      const datetimes = asOfNodes.map((n) => n.querySelector('time')?.getAttribute('datetime'));
      expect(datetimes).toEqual(
        expect.arrayContaining([
          '2026-12-28T22:10:00Z',
          '2026-12-28T22:11:00Z',
          '2026-12-28T22:12:00Z',
        ])
      );
    });
  });

  describe('Authorized Open Scion Inbox link on ambiguous inbox answer', () => {
    it('renders explicit Open Scion Inbox link for state=ambiguous + answer_kind=inbox without auto-opening', async () => {
      const openSpy = vi.spyOn(window, 'open').mockImplementation(() => null);
      const pushStateSpy = vi.spyOn(window.history, 'pushState');
      const replaceStateSpy = vi.spyOn(window.history, 'replaceState');
      const initialPath = window.location.pathname;
      cleanups.push(() => {
        openSpy.mockRestore();
        pushStateSpy.mockRestore();
        replaceStateSpy.mockRestore();
      });

      const { el, sock } = await mount(undefined, ['recall', 'inbox_read_v1']);

      sock.receive({
        type: 'caption.update',
        speaker: 'user',
        span_id: 'sp_u_open_inbox',
        seq: 1,
        text: 'What needs my attention?',
        final: true,
        utterance_id: 'utt_open_inbox',
      });
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_open_inbox',
        state: 'ambiguous',
        answer_kind: 'inbox',
        as_of: '2026-12-28T22:20:00Z',
      });
      sock.receive({
        type: 'caption.update',
        speaker: 'assistant',
        span_id: 'sp_a_open_inbox',
        seq: 2,
        text: 'I can’t check your Scion Inbox by voice here. Open Scion Inbox to review it.',
        final: true,
        utterance_id: 'utt_open_inbox',
      });
      await el.updateComplete;

      const root = el.shadowRoot!;
      const block = root.querySelector('[data-answer-state="ambiguous"]');
      expect(block).not.toBeNull();
      const links = Array.from(
        block!.querySelectorAll<HTMLAnchorElement>('[data-open-inbox-link]')
      );
      expect(links).toHaveLength(1);
      expect(links[0]!.getAttribute('href')).toBe('/profile/inbox');
      expect(links[0]!.textContent?.trim()).toBe('Open Scion Inbox');
      expect(root.querySelector('scion-voice-inbox-card')).toBeNull();

      // Must never auto-open or auto-navigate on receipt of answer.source.
      expect(openSpy).not.toHaveBeenCalled();
      expect(pushStateSpy).not.toHaveBeenCalled();
      expect(replaceStateSpy).not.toHaveBeenCalled();
      expect(window.location.pathname).toBe(initialPath);

      // Coexistence with #8129: ambiguous answers perform zero source reads, so Checked stays hidden.
      expect(root.querySelectorAll('[data-answer-as-of]')).toHaveLength(0);
      expect(root.textContent ?? '').not.toContain('Checked');
    });

    it('does not render Open Scion Inbox link for generic ambiguous recall or unset answer_kind', async () => {
      const { el, sock } = await mount(undefined, ['recall', 'inbox_read_v1']);

      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_gen_recall',
        state: 'ambiguous',
        answer_kind: 'recall',
        as_of: '2026-12-28T22:21:00Z',
      });
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_gen_unset',
        state: 'ambiguous',
        as_of: '2026-12-28T22:22:00Z',
      });
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_unavail_inbox',
        state: 'unavailable',
        answer_kind: 'inbox',
        reason: 'unavailable_here',
        as_of: '2026-12-28T22:23:00Z',
      });
      await el.updateComplete;

      const root = el.shadowRoot!;
      expect(root.querySelectorAll('[data-open-inbox-link]')).toHaveLength(0);
      expect(root.querySelectorAll('a[href="/profile/inbox"]')).toHaveLength(0);
      expect(root.querySelectorAll('[data-answer-state="ambiguous"]')).toHaveLength(0);
      expect(root.querySelectorAll('[data-answer-as-of]')).toHaveLength(0);
    });

    it('does not render Open Scion Inbox link from matching caption text without structured answer_kind=inbox', async () => {
      const { el, sock } = await mount(undefined, ['recall', 'inbox_read_v1']);

      // Turn 1: ambiguous recall with caption explicitly saying "Open Scion Inbox".
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_cap_recall',
        state: 'ambiguous',
        answer_kind: 'recall',
        as_of: '2026-12-28T22:24:00Z',
      });
      sock.receive({
        type: 'caption.update',
        speaker: 'assistant',
        span_id: 'sp_a_cap_recall',
        seq: 1,
        text: 'I can’t check your Scion Inbox by voice here. Open Scion Inbox to review it.',
        final: true,
        utterance_id: 'utt_cap_recall',
      });

      // Turn 2: ambiguous with unset answer_kind and matching caption text.
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_cap_unset',
        state: 'ambiguous',
        as_of: '2026-12-28T22:25:00Z',
      });
      sock.receive({
        type: 'caption.update',
        speaker: 'assistant',
        span_id: 'sp_a_cap_unset',
        seq: 2,
        text: 'Open Scion Inbox to review it.',
        final: true,
        utterance_id: 'utt_cap_unset',
      });

      // Turn 3: caption-only turn mentioning "Open Scion Inbox" without any answer.source.
      sock.receive({
        type: 'caption.update',
        speaker: 'assistant',
        span_id: 'sp_a_cap_only',
        seq: 3,
        text: 'Open Scion Inbox',
        final: true,
        utterance_id: 'utt_cap_only',
      });
      await el.updateComplete;

      const root = el.shadowRoot!;
      expect(root.querySelectorAll('[data-open-inbox-link]')).toHaveLength(0);
      expect(root.querySelectorAll('a[href="/profile/inbox"]')).toHaveLength(0);
      expect(root.querySelectorAll('[data-answer-as-of]')).toHaveLength(0);
    });

    it('coexists cleanly with hidden Checked as_of on unopened turns and truthful Checked on verified reads', async () => {
      const { el, sock } = await mount(undefined, ['recall', 'inbox_read_v1']);

      // Turn 1: authorized ambiguous inbox -> renders Open Scion Inbox link, hides Checked as_of.
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_coex_1',
        state: 'ambiguous',
        answer_kind: 'inbox',
        as_of: '2026-12-28T22:30:00Z',
      });
      sock.receive({
        type: 'caption.update',
        speaker: 'assistant',
        span_id: 'sp_a_coex_1',
        seq: 1,
        text: 'I can’t check your Scion Inbox by voice here. Open Scion Inbox to review it.',
        final: true,
        utterance_id: 'utt_coex_1',
      });

      // Turn 2: generic ambiguous recall -> no link, no answer block, hides Checked as_of.
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_coex_2',
        state: 'ambiguous',
        answer_kind: 'recall',
        as_of: '2026-12-28T22:31:00Z',
      });
      sock.receive({
        type: 'caption.update',
        speaker: 'assistant',
        span_id: 'sp_a_coex_2',
        seq: 2,
        text: 'Which agent did you mean?',
        final: true,
        utterance_id: 'utt_coex_2',
      });

      // Turn 3: verified recall read -> truthful Checked as_of preserved, no Inbox link.
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_coex_3',
        state: 'verified',
        answer_kind: 'recall',
        as_of: '2026-12-28T22:32:00Z',
        sources: [
          {
            ref: 's1',
            kind: 'reply',
            label: 'Designer · Alpha',
            recorded_at: '2026-12-28T22:29:00Z',
          },
        ],
      });
      await el.updateComplete;

      const root = el.shadowRoot!;
      const inboxLinks = root.querySelectorAll<HTMLAnchorElement>('[data-open-inbox-link]');
      expect(inboxLinks).toHaveLength(1);
      expect(inboxLinks[0]!.getAttribute('href')).toBe('/profile/inbox');

      const ambiguousBlocks = root.querySelectorAll('[data-answer-state="ambiguous"]');
      expect(ambiguousBlocks).toHaveLength(1);
      expect(ambiguousBlocks[0]!.querySelector('[data-answer-as-of]')).toBeNull();

      const asOfNodes = Array.from(root.querySelectorAll('[data-answer-as-of]'));
      expect(asOfNodes).toHaveLength(1);
      expect(asOfNodes[0]!.querySelector('time')?.getAttribute('datetime')).toBe(
        '2026-12-28T22:32:00Z'
      );
      expect(asOfNodes[0]!.textContent).toContain('Checked');
    });
  });

  describe('Recall focus clearing on access_changed', () => {
    const ACCESS_CHANGED_TEXT = 'That source is no longer available to you.';
    const EXACT_TEXT = 'Mint for the patio. Keep it in the pot so it does not spread.';

    async function mountFocusedCard(): Promise<{
      el: ScionPageVoice;
      ctrl: VoiceController;
      sock: StubRecallSocket;
    }> {
      const { el, ctrl, sock } = await mount(undefined, ['recall', 'recall_focus_v1']);
      sock.receive({
        type: 'reply.card',
        message_id: 'msg_p',
        sender: 'garden-planner',
        project: 'yard',
        summary: EXACT_TEXT,
        arrival_seq: 1,
        playback_state: 'pending',
      });
      await el.updateComplete;
      const discuss = el.shadowRoot!.querySelector<HTMLButtonElement>('[data-discuss="msg_p"]');
      expect(discuss).not.toBeNull();
      discuss!.click();
      await el.updateComplete;
      expect(ctrl.getState().focusedMessageId).toBe('msg_p');
      expect(el.shadowRoot!.querySelector('[data-focus-bar]')?.textContent).toContain(
        'Using this reply'
      );
      expect(discuss!.getAttribute('aria-pressed')).toBe('true');
      return { el, ctrl, sock };
    }

    it('clears focus bar and aria-pressed on first-terminal access_changed without sources, shows one withdrawal message, sends nothing, and allows reselection', async () => {
      const { el, ctrl, sock } = await mountFocusedCard();
      const sentBefore = sock.sent.length;

      sock.receive({
        type: 'caption.update',
        speaker: 'user',
        span_id: 'sp_u_ac1',
        seq: 1,
        text: 'What exactly did it say?',
        final: true,
        utterance_id: 'utt_ac_first',
      });
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_ac_first',
        request_id: 'r_ac_first',
        state: 'checking',
      });
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_ac_first',
        request_id: 'r_ac_first',
        state: 'access_changed',
        answer_kind: 'recall',
        as_of: '2026-12-22T22:41:00Z',
      });
      // Withdrawal itself emits zero outbound frames.
      expect(sock.sent).toHaveLength(sentBefore);
      sock.receive({
        type: 'playback.start',
        playback_id: 'pb_ac_first',
        stream_id: 2,
        generation: 2,
        kind: 'receipt',
        audio: defaultAudioFormat(),
        total_frames: 0,
        start_seq: 0,
      });
      sock.receive({
        type: 'caption.update',
        speaker: 'assistant',
        span_id: 'sp_a_ac1',
        seq: 2,
        text: ACCESS_CHANGED_TEXT,
        final: true,
        playback_id: 'pb_ac_first',
        generation: 2,
        request_id: 'r_ac_first',
        utterance_id: 'utt_ac_first',
      });
      sock.receive({
        type: 'playback.end',
        playback_id: 'pb_ac_first',
        generation: 2,
        reason: 'generated',
        last_sent_seq: -1,
      });
      await el.updateComplete;

      const root = el.shadowRoot!;
      expect(ctrl.getState().focusedMessageId).toBeNull();
      expect(ctrl.getState().focusNotice).toBeNull();
      expect(root.querySelector('[data-focus-bar]')).toBeNull();
      expect(root.querySelector('[data-in-focus]')).toBeNull();
      expect(root.querySelector('[data-discuss="msg_p"]')?.getAttribute('aria-pressed')).toBe(
        'false'
      );

      // Exactly one withdrawal message shown in the turn; no second notice in focus bar.
      const turn = root.querySelector<HTMLElement>('[data-utterance-id="utt_ac_first"]')!;
      expect(turn.querySelector('[data-answer-copy]')?.textContent?.trim()).toBe(
        ACCESS_CHANGED_TEXT
      );
      expect(turn.textContent!.split(ACCESS_CHANGED_TEXT).length - 1).toBe(1);
      expect(root.querySelectorAll('[data-answer-copy]')).toHaveLength(1);
      // Only playback.ack (from receipt playback.end) may be emitted; zero card.action or other frames.
      const extraSent = sock.sent
        .slice(sentBefore)
        .map((raw) => JSON.parse(raw) as { type: string })
        .filter((m) => m.type !== 'playback.ack');
      expect(extraSent).toEqual([]);

      // Explicit reselection after withdrawal works normally.
      root.querySelector<HTMLButtonElement>('[data-discuss="msg_p"]')!.click();
      await el.updateComplete;
      expect(ctrl.getState().focusedMessageId).toBe('msg_p');
      expect(root.querySelector('[data-focus-bar]')?.textContent).toContain('Using this reply');
      expect(root.querySelector('[data-discuss="msg_p"]')?.getAttribute('aria-pressed')).toBe(
        'true'
      );
      expect(sock.cardActions().at(-1)).toMatchObject({
        type: 'card.action',
        action: 'focus',
        message_id: 'msg_p',
      });
    });

    it('clears focus bar and aria-pressed on mid-playback access_changed with one withdrawal message and zero outbound sends', async () => {
      const { el, ctrl, sock } = await mountFocusedCard();

      sock.receive({
        type: 'caption.update',
        speaker: 'user',
        span_id: 'sp_u_ac2',
        seq: 1,
        text: 'What exactly did it say?',
        final: true,
        utterance_id: 'utt_ac_mid',
      });
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_ac_mid',
        request_id: 'r_ac_mid',
        state: 'verified',
        answer_kind: 'recall',
        as_of: '2026-12-22T22:41:00Z',
        sources: [
          {
            ref: 's_msg_p',
            kind: 'reply',
            label: 'garden-planner · yard',
            agent: 'garden-planner',
            project: 'yard',
            recorded_at: '2026-12-22T22:10:00Z',
            heard: 'unheard',
            card_ref: { message_id: 'msg_p', kind: 'reply' },
          },
        ],
      });
      sock.receive({
        type: 'playback.start',
        playback_id: 'pb_ac_mid',
        stream_id: 2,
        generation: 2,
        kind: 'receipt',
        audio: defaultAudioFormat(),
        total_frames: 0,
        start_seq: 0,
      });
      sock.receive({
        type: 'caption.update',
        speaker: 'assistant',
        span_id: 'sp_a_ac2',
        seq: 2,
        text: EXACT_TEXT,
        final: true,
        playback_id: 'pb_ac_mid',
        generation: 2,
        request_id: 'r_ac_mid',
        utterance_id: 'utt_ac_mid',
      });
      await el.updateComplete;
      expect(ctrl.getState().focusedMessageId).toBe('msg_p');

      const sentBefore = sock.sent.length;
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_ac_mid',
        request_id: 'r_ac_mid',
        state: 'access_changed',
        answer_kind: 'recall',
        as_of: '2026-12-22T22:41:05Z',
      });
      sock.receive({
        type: 'playback.end',
        playback_id: 'pb_ac_mid',
        generation: 2,
        reason: 'cancelled',
        last_sent_seq: -1,
      });
      await el.updateComplete;

      const root = el.shadowRoot!;
      expect(ctrl.getState().focusedMessageId).toBeNull();
      expect(ctrl.getState().focusNotice).toBeNull();
      expect(root.querySelector('[data-focus-bar]')).toBeNull();
      expect(root.querySelector('[data-in-focus]')).toBeNull();
      expect(root.querySelector('[data-discuss="msg_p"]')?.getAttribute('aria-pressed')).toBe(
        'false'
      );
      const turn = root.querySelector<HTMLElement>('[data-utterance-id="utt_ac_mid"]')!;
      expect(turn.querySelector('[data-answer-copy]')?.textContent?.trim()).toBe(
        ACCESS_CHANGED_TEXT
      );
      expect(turn.textContent!.split(ACCESS_CHANGED_TEXT).length - 1).toBe(1);
      expect(root.querySelectorAll('[data-answer-copy]')).toHaveLength(1);
      expect(turn.querySelector('[data-full-read-indicator]')).toBeNull();
      expect(sock.sent).toHaveLength(sentBefore);
    });

    it('keeps focus bar and aria-pressed intact across ordinary verified and unverified_fallback recall turns', async () => {
      const { el, ctrl, sock } = await mountFocusedCard();

      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_v_keep',
        state: 'verified',
        answer_kind: 'recall',
        as_of: '2026-12-22T22:41:00Z',
        sources: [
          {
            ref: 's_msg_p',
            kind: 'reply',
            label: 'garden-planner · yard',
            recorded_at: '2026-12-22T22:10:00Z',
            card_ref: { message_id: 'msg_p', kind: 'reply' },
          },
        ],
      });
      sock.receive({
        type: 'answer.source',
        utterance_id: 'utt_fb_keep',
        state: 'unverified_fallback',
        answer_kind: 'recall',
        as_of: '2026-12-22T22:42:00Z',
        sources: [],
      });
      await el.updateComplete;

      const root = el.shadowRoot!;
      expect(ctrl.getState().focusedMessageId).toBe('msg_p');
      expect(root.querySelector('[data-focus-bar]')?.textContent).toContain('Using this reply');
      expect(root.querySelector('[data-discuss="msg_p"]')?.getAttribute('aria-pressed')).toBe(
        'true'
      );
    });
  });
});
