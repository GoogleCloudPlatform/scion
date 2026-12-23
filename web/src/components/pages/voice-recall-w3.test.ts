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
  close(): void {
    this.onclose?.({ code: 1000, reason: 'client_exit' } as CloseEvent);
  }
  ready(): void {
    this.onopen?.(new Event('open'));
    this.receive({
      v: 1,
      type: 'session.ready',
      session_id: 'vs_w3_1',
      epoch: 1,
      audio: defaultAudioFormat(),
      credit_window_frames: 12,
      idle_timeout_ms: 60000,
      pending_count: 0,
      reconciled: true,
    });
  }
  receive(payload: Record<string, unknown>): void {
    this.onmessage?.({ data: JSON.stringify({ v: 1, epoch: 1, ...payload }) } as MessageEvent);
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

  async function mount(sourceFetcher?: DelegateSourceFetcher): Promise<{
    el: ScionPageVoice;
    ctrl: VoiceController;
    sock: StubRecallSocket;
  }> {
    let sock!: StubRecallSocket;
    const ctrl = new VoiceController({
      audioEngine: new StubAudioEngine(),
      wsOptions: {
        url: 'ws://localhost/api/v1/voice/ws',
        wsFactory: () => {
          sock = new StubRecallSocket();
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
    sock.ready();
    await connectPromise;
    await el.updateComplete;
    return { el, ctrl, sock };
  }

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
      utterance_id: 'utt_1',
    });
    await el.updateComplete;

    const root = el.shadowRoot!;
    const summaryItems = root.querySelectorAll('[data-spoken-summary]');
    expect(summaryItems).toHaveLength(1);
    expect(summaryItems[0]?.textContent).toContain('Spoken summary');
    expect(summaryItems[0]?.textContent).toContain('The designer expected it by three.');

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
    // Source card serves as visible transcript with playback indicator; no duplicate long block.
    expect(card.querySelector('[data-playback-transcript="source"]')?.textContent?.trim()).toBe(
      'Playing original'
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

    // Inline play status is linked via aria-describedby but has NO role="status" or aria-live,
    // so only [data-card-play-announcer] makes the single polite announcement.
    const inlineStatus = root.querySelector<HTMLElement>('[data-reply-play-status="msg_q1"]')!;
    expect(inlineStatus).not.toBeNull();
    expect(inlineStatus.getAttribute('role')).toBeNull();
    expect(inlineStatus.getAttribute('aria-live')).toBeNull();
    expect(root.querySelector('[data-card-play-announcer]')?.textContent?.trim()).toBe(
      'Preparing audio…'
    );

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
});
