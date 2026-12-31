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
 * Synthetic recap -> detail -> exact recall chain tests.
 * Drives <scion-page-voice> and its VoiceController with synthetic Hub frames
 * over a fake WebSocket. No network, no providers.
 */

import { afterEach, describe, expect, it } from 'vitest';
import {
  VOICE_WS_RECALL_SUBPROTOCOL,
  defaultAudioFormat,
  type AudioFormat,
} from '../../client/voice-protocol.js';
import type { VoiceAudioCaptureSession, VoiceAudioEngine } from '../../client/voice-audio.js';
import { VoiceController } from '../../client/voice-controller.js';
import { classifyStandaloneTurnRead } from '../../client/voice-recall-presentation.js';
import { hasRenderedCaptionSpan, type VoiceStandaloneTurnItem } from '../../client/voice-feed.js';
import './voice.js';
import type { ScionPageVoice } from './voice.js';

// Spec literals (pkg/voiceproto RecallAccessChangedText, voice.ts FOCUS_UNAVAILABLE_NOTICE).
const ACCESS_CHANGED_TEXT = 'That source is no longer available to you.';
const FOCUS_UNAVAILABLE = "Couldn't use this reply.";

const RECAP_TEXT =
  'The garden planner picked basil for the window, mint for the patio, and thyme for the border.';
const DETAIL_TEXT = 'The second one is about mint: the planner wants it on the shaded patio.';
const EXACT_TEXT = 'Mint for the patio. Keep it in the pot so it does not spread.';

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
    return Promise.resolve({ stop: (): void => {} });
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

class Sock {
  static readonly OPEN = 1;
  static readonly CLOSED = 3;
  binaryType: BinaryType = 'arraybuffer';
  readyState = Sock.OPEN;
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
    if (this.readyState === Sock.CLOSED) return;
    this.readyState = Sock.CLOSED;
    this.onclose?.({ code, reason } as CloseEvent);
  }
  readyFrame(epoch: number, capabilities: string[]): Record<string, unknown> {
    return {
      v: 1,
      type: 'session.ready',
      session_id: 'vs_recall_chain',
      epoch,
      audio: defaultAudioFormat(),
      credit_window_frames: 12,
      idle_timeout_ms: 60000,
      pending_count: 3,
      reconciled: true,
      catchup_recap_v1: true,
      capabilities: ['spoken_confirm_v1', ...capabilities],
    };
  }
  open(epoch: number, capabilities: string[]): void {
    this.onopen?.(new Event('open'));
    this.raw(this.readyFrame(epoch, capabilities));
  }
  raw(o: Record<string, unknown>): void {
    this.onmessage?.({ data: JSON.stringify(o) } as MessageEvent);
  }
  receive(payload: Record<string, unknown>, epoch = 1): void {
    this.raw({ v: 1, epoch, ...payload });
  }
  frames(): Array<Record<string, unknown> & { type: string }> {
    return this.sent.map((s) => JSON.parse(s) as Record<string, unknown> & { type: string });
  }
  cardActions(): Array<{ action?: string; message_id?: string; epoch?: number }> {
    return this.frames()
      .filter((m) => m.type === 'card.action')
      .map((m) => m as { action?: string; message_id?: string; epoch?: number });
  }
}

interface MountedVoicePage {
  el: ScionPageVoice;
  ctrl: VoiceController;
  audio: StubAudioEngine;
  sockets: Sock[];
  sock: Sock;
}

// Any outgoing frame other than these is an unintended dispatch for a read-only chain.
const READ_ONLY_OUTGOING = new Set(['session.hello', 'playback.ack', 'app.readiness']);
const CAPS = ['recall', 'recall_focus_v1'];

const CARDS = [
  { id: 'msg_w', seq: 1, summary: 'Basil for the window.' },
  { id: 'msg_p', seq: 2, summary: EXACT_TEXT },
  { id: 'msg_b', seq: 3, summary: 'Thyme for the border.' },
];

const replySource = (
  messageId: string,
  extra: Record<string, unknown> = {}
): Record<string, unknown> => ({
  ref: `s_${messageId}`,
  kind: 'reply',
  label: 'garden-planner · yard',
  agent: 'garden-planner',
  project: 'yard',
  recorded_at: '2026-12-22T22:10:00Z',
  heard: 'unheard',
  card_ref: { message_id: messageId, kind: 'reply' },
  ...extra,
});

describe('Voice recall chain: recap -> detail -> exact (synthetic)', () => {
  const cleanups: Array<() => void> = [];
  afterEach(() => {
    while (cleanups.length) cleanups.pop()!();
  });

  async function mount(caps: string[] = CAPS): Promise<MountedVoicePage> {
    const sockets: Sock[] = [];
    const audio = new StubAudioEngine();
    const ctrl = new VoiceController({
      audioEngine: audio,
      autoTurnsEnabled: (): boolean => false,
      wsOptions: {
        url: 'ws://localhost/api/v1/voice/ws',
        wsFactory: (): WebSocket => {
          const s = new Sock();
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
    const p = ctrl.connect();
    sockets[0]!.open(1, caps);
    await p;
    await el.updateComplete;
    return { el, ctrl, audio, sockets, sock: sockets[0]! };
  }

  // card.action "displayed" is the read-only render receipt for a visible card
  // (fixture 12); it is allowed at most once per card and never counts as a dispatch.
  function unintended(s: Sock, allowedCardActions: string[] = []): unknown[] {
    const allowed = [...allowedCardActions];
    const displayed = new Set<string>();
    return s.frames().filter((m) => {
      if (READ_ONLY_OUTGOING.has(m.type)) return false;
      if (m.type === 'card.action' && m.action === 'displayed') {
        const id = m.message_id as string;
        if (displayed.has(id)) return true;
        displayed.add(id);
        return false;
      }
      if (m.type === 'card.action') {
        const i = allowed.indexOf(`${m.action as string}:${(m.message_id as string) ?? ''}`);
        if (i >= 0) {
          allowed.splice(i, 1);
          return false;
        }
      }
      return true;
    });
  }

  function presentRecap(s: Sock, epoch = 1): void {
    for (const c of CARDS) {
      s.receive(
        {
          type: 'reply.card',
          message_id: c.id,
          sender: 'garden-planner',
          project: 'yard',
          summary: c.summary,
          arrival_seq: c.seq,
          playback_state: 'pending',
        },
        epoch
      );
    }
    s.receive(
      {
        type: 'playback.start',
        playback_id: 'pb_recap',
        stream_id: 1,
        generation: 1,
        kind: 'catchup_recap',
        message_ids: CARDS.map((c) => c.id),
        audio: defaultAudioFormat(),
        total_frames: 0,
        start_seq: 0,
      },
      epoch
    );
    s.receive(
      {
        type: 'caption.update',
        speaker: 'assistant',
        span_id: 'cap_recap_1',
        seq: 1,
        text: RECAP_TEXT,
        final: true,
        playback_id: 'pb_recap',
        generation: 1,
        recap_id: 'recap_chain',
        recap_status: 'playing',
        message_ids: CARDS.map((c) => c.id),
      },
      epoch
    );
    s.receive(
      {
        type: 'playback.end',
        playback_id: 'pb_recap',
        generation: 1,
        reason: 'generated',
        last_sent_seq: -1, // zero frames (Go: LastSentSeq -1)
      },
      epoch
    );
    s.receive(
      {
        type: 'caption.update',
        speaker: 'assistant',
        span_id: 'cap_recap_2',
        seq: 2,
        text: RECAP_TEXT,
        final: true,
        recap_id: 'recap_chain',
        recap_status: 'completed',
        message_ids: CARDS.map((c) => c.id),
      },
      epoch
    );
  }

  /** One recall turn: user caption, checking, terminal answer.source, assistant caption on a receipt playback. */
  function recallTurn(
    s: Sock,
    o: {
      utt: string;
      user: string;
      state: string;
      text: string;
      sources?: unknown[];
      gen: number;
      epoch?: number;
      endPlayback?: boolean;
    }
  ): void {
    const epoch = o.epoch ?? 1;
    s.receive(
      {
        type: 'caption.update',
        speaker: 'user',
        span_id: `sp_u_${o.utt}`,
        seq: 1,
        text: o.user,
        final: true,
        utterance_id: o.utt,
      },
      epoch
    );
    s.receive(
      { type: 'answer.source', utterance_id: o.utt, request_id: `r_${o.utt}`, state: 'checking' },
      epoch
    );
    s.receive(
      {
        type: 'answer.source',
        utterance_id: o.utt,
        request_id: `r_${o.utt}`,
        state: o.state,
        answer_kind: 'recall',
        as_of: '2026-12-22T22:41:00Z',
        ...(o.sources ? { sources: o.sources } : {}),
      },
      epoch
    );
    s.receive(
      {
        type: 'playback.start',
        playback_id: `pb_${o.utt}`,
        stream_id: o.gen,
        generation: o.gen,
        kind: 'receipt',
        audio: defaultAudioFormat(),
        total_frames: 0,
        start_seq: 0,
      },
      epoch
    );
    s.receive(
      {
        type: 'caption.update',
        speaker: 'assistant',
        span_id: `sp_a_${o.utt}`,
        seq: 2,
        text: o.text,
        final: true,
        playback_id: `pb_${o.utt}`,
        generation: o.gen,
        request_id: `r_${o.utt}`,
        utterance_id: o.utt,
      },
      epoch
    );
    if (o.endPlayback !== false) {
      s.receive(
        {
          type: 'playback.end',
          playback_id: `pb_${o.utt}`,
          generation: o.gen,
          reason: 'generated',
          last_sent_seq: -1,
        },
        epoch
      );
    }
  }

  const turnItem = (ctrl: VoiceController, utt: string): VoiceStandaloneTurnItem | undefined =>
    ctrl
      .getState()
      .feedItems.find(
        (i): i is VoiceStandaloneTurnItem => i.kind === 'standalone_turn' && i.utteranceId === utt
      );

  const turnEl = (el: ScionPageVoice, utt: string): HTMLElement | null =>
    el.shadowRoot!.querySelector<HTMLElement>(`[data-utterance-id="${utt}"]`);

  // ---------------------------------------------------------------- Case 1
  describe('case 1: positive chain', () => {
    it('C1 recap -> explicit focus on item 2 -> detail summary -> verified exact quote -> clean settlement', async () => {
      const { el, ctrl, sock } = await mount();
      expect(ctrl.getState().recallFocusGranted).toBe(true);

      presentRecap(sock);
      await el.updateComplete;
      let st = ctrl.getState();
      expect(st.catchupRecap?.status).toBe('completed');
      expect(st.catchupRecap?.messageIds).toEqual(['msg_w', 'msg_p', 'msg_b']);
      expect(st.focusedMessageId).toBeNull();
      expect(sock.cardActions().filter((a) => a.action !== 'displayed')).toHaveLength(0);

      // Explicit detail selection: the Use-for-follow-up gesture on the second recap item.
      const discuss = el.shadowRoot!.querySelector<HTMLButtonElement>('[data-discuss="msg_p"]');
      expect(discuss).not.toBeNull();
      discuss!.click();
      await el.updateComplete;
      st = ctrl.getState();
      expect(st.focusedMessageId).toBe('msg_p');
      expect(sock.cardActions().filter((a) => a.action !== 'displayed')).toEqual([
        { v: 1, type: 'card.action', epoch: 1, action: 'focus', message_id: 'msg_p' },
      ]);
      expect(el.shadowRoot!.querySelector('[data-focus-bar]')?.textContent).toContain(
        'Using this reply: garden-planner · yard'
      );

      // Detail turn: verified, spoken summary differs from the card body.
      recallTurn(sock, {
        utt: 'u_detail',
        user: 'Tell me more about the second one.',
        state: 'verified',
        text: DETAIL_TEXT,
        sources: [replySource('msg_p')],
        gen: 2,
      });
      await el.updateComplete;
      const detail = turnItem(ctrl, 'u_detail')!;
      expect(detail.answer?.message.state).toBe('verified');
      expect(detail.answer?.message.sources?.[0]?.card_ref?.message_id).toBe('msg_p');
      expect(classifyStandaloneTurnRead(detail, ctrl.getState().replyCards, false).kind).toBe(
        'spoken_summary'
      );
      const detailEl = turnEl(el, 'u_detail')!;
      expect(detailEl.querySelector('[data-full-read-indicator]')).toBeNull();
      expect(detailEl.textContent).toContain(DETAIL_TEXT);

      // Exact turn: verified, caption equals the card body -> source card is the transcript.
      recallTurn(sock, {
        utt: 'u_exact',
        user: 'What exactly did it say?',
        state: 'verified',
        text: EXACT_TEXT,
        sources: [replySource('msg_p', { heard: 'played', verified_link: true })],
        gen: 3,
      });
      await el.updateComplete;
      const exact = turnItem(ctrl, 'u_exact')!;
      expect(exact.answer?.message.state).toBe('verified');
      expect(exact.answer?.message.sources).toHaveLength(1);
      expect(exact.answer?.message.sources?.[0]?.card_ref?.message_id).toBe('msg_p');
      const mode = classifyStandaloneTurnRead(exact, ctrl.getState().replyCards, false);
      expect(mode).toMatchObject({ kind: 'full_read_in_feed', cardMessageId: 'msg_p' });
      const exactEl = turnEl(el, 'u_exact')!;
      expect(exactEl.querySelector('[data-full-read-indicator="msg_p"]')).not.toBeNull();
      expect(exactEl.querySelector('[data-answer-state="verified"]')).not.toBeNull();
      expect(exactEl.textContent).not.toContain('Summary unavailable');

      // Clean settlement.
      st = ctrl.getState();
      expect(st.playbackActive).toBe(false);
      expect(st.error).toBeNull();
      expect(st.micState).toBe('mic_off');
      expect(st.connectionState).toBe('connected');
      expect(st.focusedMessageId).toBe('msg_p');
      expect(
        st.feedItems.some((i) => i.kind === 'standalone_turn' && i.answer?.checkingVisible)
      ).toBe(false);
      expect(unintended(sock, ['focus:msg_p'])).toEqual([]);
      // Recap source cards stay unplayed (detail/exact are reads, not plays).
      expect(st.replyCards.every((c) => c.playback_state === 'pending')).toBe(true);
    });
  });

  // ---------------------------------------------------------------- Case 2
  describe('case 2: stale selection after reconnect', () => {
    async function focusedWithNotice(): Promise<MountedVoicePage> {
      const m = await mount();
      presentRecap(m.sock);
      m.ctrl.focusCard('msg_w');
      m.sock.receive({
        type: 'session.error',
        code: 'focus_unavailable',
        message: 'refused',
        recoverable: true,
      });
      expect(m.ctrl.getState().focusNotice).toBe(FOCUS_UNAVAILABLE);
      m.ctrl.focusCard('msg_p');
      expect(m.ctrl.getState().focusedMessageId).toBe('msg_p');
      return m;
    }

    it('C2a same-socket session.ready (epoch 2, recall_focus_v1 renewed) clears focus and notice and re-sends nothing', async () => {
      const { el, ctrl, sock } = await focusedWithNotice();
      const before = sock.cardActions().length;
      sock.raw(sock.readyFrame(2, CAPS));
      await el.updateComplete;
      const st = ctrl.getState();
      expect(st.recallFocusGranted).toBe(true);
      expect(st.focusedMessageId).toBeNull();
      expect(st.focusNotice).toBeNull();
      expect(el.shadowRoot!.querySelector('[data-focus-bar]')).toBeNull();
      expect(el.shadowRoot!.querySelector('[data-in-focus]')).toBeNull();
      expect(sock.cardActions()).toHaveLength(before);

      // Late epoch-1 exact answer for the old focus is fenced by the transport.
      recallTurn(sock, {
        utt: 'u_late',
        user: 'What exactly did it say?',
        state: 'verified',
        text: EXACT_TEXT,
        sources: [replySource('msg_p')],
        gen: 4,
        epoch: 1,
      });
      await el.updateComplete;
      expect(turnItem(ctrl, 'u_late')).toBeUndefined();
      expect(ctrl.getState().focusedMessageId).toBeNull();

      // An epoch-2 exact answer renders but never re-establishes client focus or sends a card.action.
      recallTurn(sock, {
        utt: 'u_e2',
        user: 'What exactly did the second one say?',
        state: 'verified',
        text: EXACT_TEXT,
        sources: [replySource('msg_p')],
        gen: 5,
        epoch: 2,
      });
      await el.updateComplete;
      expect(turnItem(ctrl, 'u_e2')?.answer?.message.state).toBe('verified');
      expect(ctrl.getState().focusedMessageId).toBeNull();
      expect(sock.cardActions()).toHaveLength(before);
      expect(sock.cardActions().every((a) => a.epoch === 1)).toBe(true);
      expect(unintended(sock, ['focus:msg_w', 'focus:msg_p'])).toEqual([]);
    });

    it('C2b drop + reconnect with recall_focus_v1 renewed: focus/notice cleared, zero card.action on the new socket', async () => {
      const { el, ctrl, sock, sockets } = await focusedWithNotice();
      sock.close(1006, 'drop');
      expect(ctrl.getState().focusedMessageId).toBeNull();
      const p = ctrl.connect();
      const s2 = sockets[sockets.length - 1]!;
      expect(s2).not.toBe(sock);
      s2.open(2, CAPS);
      await p;
      await el.updateComplete;
      const st = ctrl.getState();
      expect(st.recallFocusGranted).toBe(true);
      expect(st.focusedMessageId).toBeNull();
      expect(st.focusNotice).toBeNull();
      expect(el.shadowRoot!.querySelector('[data-focus-bar]')).toBeNull();
      expect(s2.cardActions()).toHaveLength(0);

      recallTurn(s2, {
        utt: 'u_after',
        user: 'What exactly did the second one say?',
        state: 'verified',
        text: EXACT_TEXT,
        sources: [replySource('msg_p')],
        gen: 2,
        epoch: 2,
      });
      await el.updateComplete;
      expect(ctrl.getState().focusedMessageId).toBeNull();
      expect(s2.cardActions()).toHaveLength(0);
      expect(unintended(s2)).toEqual([]);

      // A fresh explicit focus carries the new epoch.
      ctrl.focusCard('msg_b');
      expect(s2.cardActions().filter((a) => a.action !== 'displayed')).toEqual([
        { v: 1, type: 'card.action', epoch: 2, action: 'focus', message_id: 'msg_b' },
      ]);
    });
  });

  // ---------------------------------------------------------------- Case 3
  describe('case 3: access_changed withdrawal mid-chain', () => {
    async function afterDetail(): Promise<MountedVoicePage> {
      const m = await mount();
      presentRecap(m.sock);
      m.ctrl.focusCard('msg_p');
      recallTurn(m.sock, {
        utt: 'u_detail',
        user: 'Tell me more about the second one.',
        state: 'verified',
        text: DETAIL_TEXT,
        sources: [replySource('msg_p')],
        gen: 2,
      });
      await m.el.updateComplete;
      return m;
    }

    it('C3a exact answered access_changed (pre-emit recheck): copy shown once, quote and sources never rendered, no dispatch', async () => {
      const { el, ctrl, sock } = await afterDetail();
      recallTurn(sock, {
        utt: 'u_exact',
        user: 'What exactly did it say?',
        state: 'access_changed',
        text: ACCESS_CHANGED_TEXT,
        gen: 3,
      });
      await el.updateComplete;
      const item = turnItem(ctrl, 'u_exact')!;
      expect(item.answer?.message.state).toBe('access_changed');
      expect(item.answer?.message.sources).toBeUndefined();
      expect(hasRenderedCaptionSpan(ctrl.getState().feedItems, 'sp_a_u_exact')).toBe(false);
      const t = turnEl(el, 'u_exact')!;
      expect(t.querySelector('[data-answer-state="access_changed"]')).not.toBeNull();
      expect(t.querySelector('[data-answer-copy]')?.textContent?.trim()).toBe(ACCESS_CHANGED_TEXT);
      expect(t.textContent!.split(ACCESS_CHANGED_TEXT).length - 1).toBe(1);
      expect(t.textContent).not.toContain(EXACT_TEXT);
      expect(t.querySelector('[data-full-read-indicator]')).toBeNull();
      expect(t.querySelector('.source-list')).toBeNull();
      expect(unintended(sock, ['focus:msg_p'])).toEqual([]);
    });

    it('C3b access_changed arriving during exact playback replaces the verified quote and withdraws source metadata', async () => {
      const { el, ctrl, sock } = await afterDetail();
      recallTurn(sock, {
        utt: 'u_exact',
        user: 'What exactly did it say?',
        state: 'verified',
        text: EXACT_TEXT,
        sources: [replySource('msg_p')],
        gen: 3,
        endPlayback: false,
      });
      await el.updateComplete;
      expect(
        turnEl(el, 'u_exact')!.querySelector('[data-full-read-indicator="msg_p"]')
      ).not.toBeNull();
      expect(
        el.shadowRoot!.querySelector(
          '[data-reply-card="msg_p"] [data-playback-transcript="source"]'
        )
      ).not.toBeNull();

      sock.receive({
        type: 'answer.source',
        utterance_id: 'u_exact',
        request_id: 'r_u_exact',
        state: 'access_changed',
        answer_kind: 'recall',
        as_of: '2026-12-22T22:41:05Z',
      });
      sock.receive({
        type: 'playback.end',
        playback_id: 'pb_u_exact',
        generation: 3,
        reason: 'cancelled',
        last_sent_seq: -1,
      });
      await el.updateComplete;
      const item = turnItem(ctrl, 'u_exact')!;
      expect(item.answer?.message.state).toBe('access_changed');
      expect(item.answer?.message.sources).toBeUndefined();
      expect(classifyStandaloneTurnRead(item, ctrl.getState().replyCards, false).kind).toBe(
        'spoken_summary'
      );
      expect(hasRenderedCaptionSpan(ctrl.getState().feedItems, 'sp_a_u_exact')).toBe(false);
      const t = turnEl(el, 'u_exact')!;
      expect(t.querySelector('[data-answer-copy]')?.textContent?.trim()).toBe(ACCESS_CHANGED_TEXT);
      expect(t.textContent).not.toContain(EXACT_TEXT);
      expect(t.querySelector('[data-full-read-indicator]')).toBeNull();
      expect(t.querySelector('.source-list')).toBeNull();
      // The source card itself no longer claims to be the exact transcript.
      const card = el.shadowRoot!.querySelector('[data-reply-card="msg_p"]');
      expect(card?.querySelector('[data-playback-transcript="source"]') ?? null).toBeNull();
      // A late verified repeat cannot resurrect it.
      sock.receive({
        type: 'answer.source',
        utterance_id: 'u_exact',
        state: 'verified',
        answer_kind: 'recall',
        as_of: '2026-12-22T22:41:06Z',
        sources: [replySource('msg_p')],
      });
      expect(turnItem(ctrl, 'u_exact')!.answer?.message.state).toBe('access_changed');
      expect(ctrl.getState().playbackActive).toBe(false);
      expect(unintended(sock, ['focus:msg_p'])).toEqual([]);
    });

    it('C3c access_changed withdrawal after detail also withdraws the detail turn sources', async () => {
      const { el, ctrl, sock } = await afterDetail();
      sock.receive({
        type: 'answer.source',
        utterance_id: 'u_detail',
        state: 'access_changed',
        answer_kind: 'recall',
        as_of: '2026-12-22T22:41:05Z',
      });
      await el.updateComplete;
      const item = turnItem(ctrl, 'u_detail')!;
      expect(item.answer?.message.sources).toBeUndefined();
      expect(turnEl(el, 'u_detail')!.textContent).not.toContain(DETAIL_TEXT);
      expect(unintended(sock, ['focus:msg_p'])).toEqual([]);
    });
  });

  // ---------------------------------------------------------------- Case 4
  describe('case 4: exact vs fallback markers', () => {
    it('C4a verified identical caption -> full-read indicator, no fallback badge', async () => {
      const { el, ctrl, sock } = await mount();
      presentRecap(sock);
      recallTurn(sock, {
        utt: 'u_v',
        user: 'What exactly did the second one say?',
        state: 'verified',
        text: EXACT_TEXT,
        sources: [replySource('msg_p')],
        gen: 2,
      });
      await el.updateComplete;
      const t = turnEl(el, 'u_v')!;
      expect(t.querySelector('[data-answer-state="verified"]')).not.toBeNull();
      expect(t.querySelector('[data-full-read-indicator="msg_p"]')).not.toBeNull();
      expect(t.textContent).not.toContain('Summary unavailable');
      expect(
        classifyStandaloneTurnRead(turnItem(ctrl, 'u_v')!, ctrl.getState().replyCards, false).kind
      ).toBe('full_read_in_feed');
    });

    it('C4b unverified_fallback with identical caption text is never shown as the exact transcript', async () => {
      const { el, ctrl, sock } = await mount();
      presentRecap(sock);
      recallTurn(sock, {
        utt: 'u_fb',
        user: 'What exactly did the second one say?',
        state: 'unverified_fallback',
        text: EXACT_TEXT,
        sources: [replySource('msg_p')],
        gen: 2,
      });
      await el.updateComplete;
      const t = turnEl(el, 'u_fb')!;
      expect(t.querySelector('[data-answer-state="unverified_fallback"]')).not.toBeNull();
      expect(t.querySelector('.answer-badge')?.textContent).toBe('Summary unavailable');
      expect(t.querySelector('[data-full-read-indicator]')).toBeNull();
      expect(
        classifyStandaloneTurnRead(turnItem(ctrl, 'u_fb')!, ctrl.getState().replyCards, false).kind
      ).toBe('spoken_summary');
      const card = el.shadowRoot!.querySelector('[data-reply-card="msg_p"]');
      expect(card?.querySelector('[data-playback-transcript="source"]') ?? null).toBeNull();
    });

    it('C4c verified paraphrase is labelled a spoken summary, never the exact transcript', async () => {
      const { el, ctrl, sock } = await mount();
      presentRecap(sock);
      recallTurn(sock, {
        utt: 'u_para',
        user: 'What exactly did the second one say?',
        state: 'verified',
        text: 'Mint goes on the patio, in a pot.',
        sources: [replySource('msg_p')],
        gen: 2,
      });
      await el.updateComplete;
      const t = turnEl(el, 'u_para')!;
      expect(t.querySelector('[data-full-read-indicator]')).toBeNull();
      // Zero rendered frames: the caption is shown as text, not labelled "Spoken summary".
      expect(t.textContent).toContain('Mint goes on the patio, in a pot.');
      expect(t.textContent).not.toContain('Summary unavailable');
      expect(
        classifyStandaloneTurnRead(turnItem(ctrl, 'u_para')!, ctrl.getState().replyCards, false)
          .kind
      ).toBe('spoken_summary');
    });

    it('C4d verified and fallback markers are preserved per turn when both appear in one chain', async () => {
      const { el, sock } = await mount();
      presentRecap(sock);
      recallTurn(sock, {
        utt: 'u_fb',
        user: 'What exactly did the second one say?',
        state: 'unverified_fallback',
        text: EXACT_TEXT,
        sources: [replySource('msg_p')],
        gen: 2,
      });
      recallTurn(sock, {
        utt: 'u_v',
        user: 'Try again, exactly.',
        state: 'verified',
        text: EXACT_TEXT,
        sources: [replySource('msg_p')],
        gen: 3,
      });
      await el.updateComplete;
      expect(turnEl(el, 'u_fb')!.querySelector('.answer-badge')?.textContent).toBe(
        'Summary unavailable'
      );
      expect(turnEl(el, 'u_fb')!.querySelector('[data-full-read-indicator]')).toBeNull();
      expect(turnEl(el, 'u_v')!.querySelector('.answer-badge')).toBeNull();
      expect(turnEl(el, 'u_v')!.querySelector('[data-full-read-indicator="msg_p"]')).not.toBeNull();
      expect(unintended(sock)).toEqual([]);
    });
  });
});
