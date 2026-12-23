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
  ready(capabilities?: string[]): void {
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
      ...(capabilities !== undefined ? { capabilities } : {}),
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

  async function mount(
    sourceFetcher?: DelegateSourceFetcher,
    capabilities?: string[]
  ): Promise<{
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
    sock.ready(capabilities);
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

  it('offers card-local Stop for a standalone exact-read answer showing "Playing original" without dismissing queue or changing mic state', async () => {
    const { el, ctrl, sock } = await mount();
    const originalBody = 'Exact wording: we chose teal for the primary accent.';
    sock.receive({
      type: 'reply.card',
      message_id: 'msg_exact_stop',
      sender: 'designer',
      project: 'alpha',
      summary: originalBody,
      arrival_seq: 1,
      playback_state: 'completed',
    });
    sock.receive({
      type: 'playback.start',
      playback_id: 'pb_exact_stop',
      stream_id: 1,
      generation: 1,
      kind: 'clarification',
      audio: defaultAudioFormat(),
      start_seq: 1,
    });
    sock.receive({
      type: 'answer.source',
      utterance_id: 'utt_exact_stop',
      state: 'verified',
      answer_kind: 'recall',
      as_of: '2026-12-22T22:41:00Z',
      sources: [
        {
          ref: 's_exact',
          kind: 'reply',
          label: 'Designer · Alpha',
          recorded_at: '2026-12-22T22:10:00Z',
          card_ref: { message_id: 'msg_exact_stop', kind: 'reply' },
        },
      ],
    });
    sock.receive({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_exact_stop',
      seq: 1,
      text: originalBody,
      final: true,
      utterance_id: 'utt_exact_stop',
      playback_id: 'pb_exact_stop',
    });
    await el.updateComplete;

    const root = el.shadowRoot!;
    const card = root.querySelector<HTMLElement>('[data-reply-card="msg_exact_stop"]')!;
    expect(card.querySelector('[data-playback-transcript="source"]')?.textContent?.trim()).toBe(
      'Playing original'
    );
    const stopBtn = card.querySelector<HTMLButtonElement>(
      '[data-reply-stop-button="msg_exact_stop"]'
    );
    expect(stopBtn).not.toBeNull();
    stopBtn!.click();
    await el.updateComplete;

    expect(ctrl.getState().playbackActive).toBe(false);
    expect(ctrl.getState().micState).toBe('mic_off');
    expect(root.querySelector('[data-reply-card="msg_exact_stop"]')).not.toBeNull();
    const cancels = sock.sent
      .map((raw) => JSON.parse(raw) as { type: string })
      .filter((m) => m.type === 'session.cancel');
    expect(cancels).toHaveLength(1);
  });

  it('does not show "Playing original" or Stop on an older completed exact-read card when another card plays, and stopping card B only stops card B', async () => {
    const { el, ctrl, sock } = await mount();
    const oldBody = 'Older completed exact read body.';
    const newBody = 'Newer reply currently playing.';

    // 1. Card A has a completed exact read on pb_old.
    sock.receive({
      type: 'reply.card',
      message_id: 'msg_old',
      sender: 'designer',
      project: 'alpha',
      summary: oldBody,
      arrival_seq: 1,
      playback_state: 'completed',
    });
    sock.receive({
      type: 'playback.start',
      playback_id: 'pb_old',
      stream_id: 1,
      generation: 1,
      kind: 'clarification',
      audio: defaultAudioFormat(),
      start_seq: 1,
    });
    sock.receive({
      type: 'answer.source',
      utterance_id: 'utt_old',
      state: 'verified',
      answer_kind: 'recall',
      as_of: '2026-12-22T22:41:00Z',
      sources: [
        {
          ref: 's_old',
          kind: 'reply',
          label: 'Designer · Alpha',
          recorded_at: '2026-12-22T22:10:00Z',
          card_ref: { message_id: 'msg_old', kind: 'reply' },
        },
      ],
    });
    sock.receive({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_old',
      seq: 1,
      text: oldBody,
      final: true,
      utterance_id: 'utt_old',
      playback_id: 'pb_old',
    });
    sock.receive({
      type: 'playback.end',
      playback_id: 'pb_old',
      generation: 1,
      reason: 'generated',
      last_sent_seq: 0,
    });
    await el.updateComplete;

    // 2. Card B arrives and starts reply playback on pb_new.
    sock.receive({
      type: 'reply.card',
      message_id: 'msg_new',
      sender: 'reviewer',
      project: 'beta',
      summary: newBody,
      arrival_seq: 2,
      playback_state: 'playing',
    });
    sock.receive({
      type: 'playback.start',
      playback_id: 'pb_new',
      stream_id: 2,
      generation: 2,
      message_ids: ['msg_new'],
      kind: 'reply',
      audio: defaultAudioFormat(),
      start_seq: 1,
    });
    await el.updateComplete;

    const root = el.shadowRoot!;
    const cardA = root.querySelector<HTMLElement>('[data-reply-card="msg_old"]')!;
    const cardB = root.querySelector<HTMLElement>('[data-reply-card="msg_new"]')!;

    // Card A must NOT show "Playing original" or a Stop button.
    expect(cardA.querySelector('[data-playback-transcript="source"]')?.textContent?.trim()).toBe(
      'Original transcript'
    );
    expect(cardA.querySelector('[data-reply-stop-button="msg_old"]')).toBeNull();

    // Direct call with stale exact-read playback_id must NOT interrupt Card B's playback.
    ctrl.stopCardPlayback('msg_old', 'user_stop', { exactReadPlaybackId: 'pb_old' });
    expect(ctrl.getState().playbackActive).toBe(true);
    expect(ctrl.getState().activePlaybackId).toBe('pb_new');
    expect(
      sock.sent
        .map((raw) => JSON.parse(raw) as { type: string })
        .filter((m) => m.type === 'session.cancel')
    ).toHaveLength(0);

    // Card B has its own Stop button which stops ONLY pb_new.
    const stopB = cardB.querySelector<HTMLButtonElement>('[data-reply-stop-button="msg_new"]')!;
    expect(stopB).not.toBeNull();
    stopB.click();
    await el.updateComplete;

    expect(ctrl.getState().playbackActive).toBe(false);
    const cancels = sock.sent
      .map((raw) => JSON.parse(raw) as { type: string; playback_id?: string })
      .filter((m) => m.type === 'session.cancel');
    expect(cancels).toHaveLength(1);
    expect(cancels[0]?.playback_id).toBe('pb_new');
  });

  it('binds exact-read playback strictly from caption.playback_id across overlapping, sequential, unbound, rebind, caption-first, and reconnect cases', async () => {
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

    const bodyA = 'Exact reply A verbatim.';
    const bodyB = 'Exact reply B verbatim.';
    const bodyC = 'Exact reply C verbatim.';
    for (const [id, body, seq] of [
      ['msg_a', bodyA, 1],
      ['msg_b', bodyB, 2],
      ['msg_c', bodyC, 3],
    ] as const) {
      s1.receive({
        type: 'reply.card',
        message_id: id,
        sender: 'designer',
        project: 'alpha',
        summary: body,
        arrival_seq: seq,
        playback_state: 'completed',
      });
    }

    // 1. Overlapping exact reads: pb_A plays for utt_a; utt_b arrives WITHOUT playback_id while pb_A is active;
    //    utt_c arrives WITH playback_id: pb_C while pb_A is still active.
    s1.receive({
      type: 'playback.start',
      playback_id: 'pb_A',
      stream_id: 1,
      generation: 1,
      kind: 'clarification',
      audio: defaultAudioFormat(),
      start_seq: 1,
    });
    s1.receive({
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
    s1.receive({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_a',
      seq: 1,
      text: bodyA,
      final: true,
      utterance_id: 'utt_a',
      playback_id: 'pb_A',
    });

    // utt_b arrives with NO playback_id while pb_A is active -> must NOT bind to pb_A.
    s1.receive({
      type: 'answer.source',
      utterance_id: 'utt_b',
      state: 'verified',
      answer_kind: 'recall',
      as_of: '2026-12-22T22:41:01Z',
      sources: [
        {
          ref: 's_b',
          kind: 'reply',
          label: 'Designer · Alpha',
          recorded_at: '2026-12-22T22:11:00Z',
          card_ref: { message_id: 'msg_b', kind: 'reply' },
        },
      ],
    });
    s1.receive({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_b',
      seq: 1,
      text: bodyB,
      final: true,
      utterance_id: 'utt_b',
    });

    // utt_c arrives caption-BEFORE-answer.source with its own playback_id: pb_C while pb_A is active.
    s1.receive({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_c',
      seq: 1,
      text: bodyC,
      final: true,
      utterance_id: 'utt_c',
      playback_id: 'pb_C',
    });
    s1.receive({
      type: 'answer.source',
      utterance_id: 'utt_c',
      state: 'verified',
      answer_kind: 'recall',
      as_of: '2026-12-22T22:41:02Z',
      sources: [
        {
          ref: 's_c',
          kind: 'reply',
          label: 'Designer · Alpha',
          recorded_at: '2026-12-22T22:12:00Z',
          card_ref: { message_id: 'msg_c', kind: 'reply' },
        },
      ],
    });

    // Attempt to rebind utt_a to a different playback_id -> must be ignored.
    s1.receive({
      type: 'caption.update',
      speaker: 'assistant',
      span_id: 'sp_a',
      seq: 2,
      text: bodyA,
      final: true,
      utterance_id: 'utt_a',
      playback_id: 'pb_rebind_attempt',
    });
    await el.updateComplete;

    const root = el.shadowRoot!;
    expect(ctrl.getState().utterancePlaybackIds).toEqual({
      utt_a: 'pb_A',
      utt_c: 'pb_C',
    });
    const cardA = root.querySelector<HTMLElement>('[data-reply-card="msg_a"]')!;
    const cardB = root.querySelector<HTMLElement>('[data-reply-card="msg_b"]')!;
    const cardC = root.querySelector<HTMLElement>('[data-reply-card="msg_c"]')!;

    // Only card A is actively playing pb_A.
    expect(cardA.querySelector('[data-playback-transcript="source"]')?.textContent?.trim()).toBe(
      'Playing original'
    );
    expect(cardA.querySelector('[data-reply-stop-button="msg_a"]')).not.toBeNull();
    expect(cardB.querySelector('[data-playback-transcript="source"]')?.textContent?.trim()).toBe(
      'Original transcript'
    );
    expect(cardB.querySelector('[data-reply-stop-button="msg_b"]')).toBeNull();
    expect(cardC.querySelector('[data-playback-transcript="source"]')?.textContent?.trim()).toBe(
      'Original transcript'
    );
    expect(cardC.querySelector('[data-reply-stop-button="msg_c"]')).toBeNull();

    // Calling stopCardPlayback for B (unbound), C (pb_C not active), or unknown id does NOT cancel pb_A.
    ctrl.stopCardPlayback('msg_b', 'user_stop', { exactReadPlaybackId: null });
    ctrl.stopCardPlayback('msg_c', 'user_stop', { exactReadPlaybackId: 'pb_C' });
    ctrl.stopCardPlayback('msg_a', 'user_stop', { exactReadPlaybackId: 'pb_unknown' });
    expect(ctrl.getState().playbackActive).toBe(true);
    expect(
      s1.sent
        .map((r) => JSON.parse(r) as { type: string })
        .filter((m) => m.type === 'session.cancel')
    ).toHaveLength(0);

    // 2. Sequential transition: pb_A ends, pb_C starts -> only card C has "Playing original" + Stop; Stop on C cancels only pb_C.
    s1.receive({
      type: 'playback.end',
      playback_id: 'pb_A',
      generation: 1,
      reason: 'generated',
      last_sent_seq: 0,
    });
    s1.receive({
      type: 'playback.start',
      playback_id: 'pb_C',
      stream_id: 2,
      generation: 2,
      kind: 'clarification',
      audio: defaultAudioFormat(),
      start_seq: 1,
    });
    await el.updateComplete;

    expect(cardA.querySelector('[data-playback-transcript="source"]')?.textContent?.trim()).toBe(
      'Original transcript'
    );
    expect(cardA.querySelector('[data-reply-stop-button="msg_a"]')).toBeNull();
    expect(cardC.querySelector('[data-playback-transcript="source"]')?.textContent?.trim()).toBe(
      'Playing original'
    );
    const stopC = cardC.querySelector<HTMLButtonElement>('[data-reply-stop-button="msg_c"]')!;
    expect(stopC).not.toBeNull();
    stopC.click();
    await el.updateComplete;
    const cancels1 = s1.sent
      .map((r) => JSON.parse(r) as { type: string; playback_id?: string })
      .filter((m) => m.type === 'session.cancel');
    expect(cancels1).toHaveLength(1);
    expect(cancels1[0]?.playback_id).toBe('pb_C');

    // 3. Reconnect clears utterancePlaybackIds so reusing pb_A in a new session never binds old utt_a.
    s1.close();
    expect(ctrl.getState().utterancePlaybackIds).toEqual({});
    const connect2 = ctrl.connect();
    const s2 = sockets[1]!;
    s2.ready();
    await connect2;
    s2.receive({
      type: 'playback.start',
      playback_id: 'pb_A',
      stream_id: 1,
      generation: 1,
      kind: 'clarification',
      audio: defaultAudioFormat(),
      start_seq: 1,
    });
    await el.updateComplete;
    expect(cardA.querySelector('[data-reply-stop-button="msg_a"]')).toBeNull();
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
});
