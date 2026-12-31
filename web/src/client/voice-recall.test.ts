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
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import {
  VOICE_WS_RECALL_SUBPROTOCOL,
  decodeServerMessage,
  defaultAudioFormat,
  encodeClientMessage,
  type AnswerSourceMessage,
} from './voice-protocol.js';
import type { VoiceAudioEngine } from './voice-audio.js';
import { CHECKING_DEBOUNCE_MS, VoiceController } from './voice-controller.js';
import { formatSourceTime } from './voice-time.js';

const EXAMPLES = join(__dirname, '../../../pkg/voiceproto/examples');
const fixture = (name: string): string => readFileSync(join(EXAMPLES, name), 'utf-8');

describe('answer.source decoder against the Go wire fixtures', () => {
  it('decodes every Go answer_source fixture', () => {
    const verified = decodeServerMessage(fixture('23_answer_source_verified.json'));
    expect(verified).toMatchObject({ type: 'answer.source', state: 'verified' });
    const m = verified as AnswerSourceMessage;
    expect(m.sources?.[0]).toMatchObject({
      kind: 'reply',
      label: 'Designer · Alpha',
      mentions: ['by three'],
      heard: 'played',
      verified_link: true,
    });
    expect(m.ask_update?.action_id).toBe('act_01JANS00000000000000000001');

    const checking = decodeServerMessage(fixture('24_answer_source_checking.json'));
    expect((checking as AnswerSourceMessage).state).toBe('checking');
    expect((checking as AnswerSourceMessage).as_of).toBeUndefined();

    const changed = decodeServerMessage(fixture('25_answer_source_unavailable.json'));
    expect((changed as AnswerSourceMessage).state).toBe('access_changed');
    expect((changed as AnswerSourceMessage).sources).toBeUndefined();

    const fb = decodeServerMessage(fixture('26_answer_source_fallback.json'));
    expect((fb as AnswerSourceMessage).state).toBe('unverified_fallback');
  });

  const verified = (): Record<string, unknown> =>
    JSON.parse(fixture('23_answer_source_verified.json'));
  const reject = (o: Record<string, unknown>, re: RegExp): void =>
    expect(() => decodeServerMessage(JSON.stringify(o))).toThrow(re);

  it('rejects contract violations', () => {
    reject({ ...verified(), extra: 1 }, /unknown field/);
    reject({ ...verified(), state: 'bogus' }, /invalid state/);
    reject({ ...verified(), as_of: undefined }, /as_of required/);
    reject({ ...verified(), utterance_id: '' }, /utterance_id/);
    reject({ ...verified(), epoch: 0 }, /epoch/);
    reject({ ...verified(), answer_kind: 'x' }, /answer_kind/);
    reject({ ...verified(), state: 'access_changed' }, /must not carry sources/);
    reject({ ...verified(), state: 'lookup_timeout' }, /must not carry sources/);
    reject({ ...verified(), state: 'checking' }, /ask_update|must not carry/);
    reject(
      {
        v: 1,
        type: 'answer.source',
        epoch: 1,
        utterance_id: 'u',
        state: 'checking',
        ask_update: { action_id: 'a', label: 'l' },
      },
      /ask_update/
    );
    const src = (verified().sources as Record<string, unknown>[])[0]!;
    const withSrc = (patch: Record<string, unknown>) => ({
      ...verified(),
      sources: [{ ...src, ...patch }],
    });
    reject(withSrc({ kind: 'sent' }), /heard|verified_link/);
    reject(withSrc({ recorded_at: undefined }), /recorded_at/);
    reject(withSrc({ unknown: 1 }), /unknown field/);
    reject(withSrc({ mentions: [''] }), /mention/);
    reject(withSrc({ lifecycle: { phase: 'running' } }), /lifecycle/);
    reject({ ...verified(), sources: [src, src] }, /duplicate/);
  });

  it('encodes recall card actions without a destination and matches Go fixture 27', () => {
    const fixture27 = JSON.parse(fixture('27_card_action_ask_update.json'));
    const ask = JSON.parse(
      encodeClientMessage({
        v: 1,
        type: 'card.action',
        epoch: fixture27.epoch,
        action: 'ask_update',
        action_id: fixture27.action_id,
      })
    );
    expect(ask).toEqual(fixture27);
    expect(() =>
      encodeClientMessage({
        v: 1,
        type: 'card.action',
        epoch: 1,
        action: 'ask_update',
        action_id: 'a1',
        message_id: 'm1',
      })
    ).toThrow(/Invalid card\.action/);
    const clear = JSON.parse(
      encodeClientMessage({ v: 1, type: 'card.action', epoch: 2, action: 'clear_focus' })
    );
    expect(clear).toEqual({ v: 1, type: 'card.action', epoch: 2, action: 'clear_focus' });
  });

  it('decodes Go fixture 28 (tool.result with action_id echo) and rejects malformed action_id', () => {
    const decoded = decodeServerMessage(fixture('28_tool_result_ask_update_accepted.json'));
    expect(decoded).toEqual({
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_ask_act_01JANS00000000000000000001',
      action_id: 'act_01JANS00000000000000000001',
      outcome: 'accepted',
      message_id: 'msg_01JMSG00000000000000000009',
      recipient: 'designer',
      project: 'alpha',
    });

    // Older Hub / speech-initiated tool.result without action_id still decodes.
    const noActionId = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_speech_1',
        outcome: 'accepted',
        message_id: 'msg_1',
      })
    );
    expect(noActionId.type).toBe('tool.result');
    expect('action_id' in noActionId ? noActionId.action_id : undefined).toBeUndefined();

    const base = JSON.parse(fixture('28_tool_result_ask_update_accepted.json'));
    expect(() => decodeServerMessage(JSON.stringify({ ...base, action_id: '' }))).toThrow(
      /invalid action_id/
    );
    expect(() => decodeServerMessage(JSON.stringify({ ...base, action_id: 42 }))).toThrow(
      /invalid action_id/
    );
    expect(() =>
      decodeServerMessage(JSON.stringify({ ...base, action_id: 'a'.repeat(129) }))
    ).toThrow(/invalid action_id/);
  });
});

class MockSocket {
  static readonly OPEN = 1;
  static readonly CLOSED = 3;
  binaryType: BinaryType = 'arraybuffer';
  readyState = MockSocket.OPEN;
  protocol = VOICE_WS_RECALL_SUBPROTOCOL;
  sent: string[] = [];
  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;
  send(data: string | ArrayBuffer): void {
    if (typeof data === 'string') this.sent.push(data);
  }
  close(code = 1000, reason = ''): void {
    this.readyState = MockSocket.CLOSED;
    this.onclose?.({ code, reason } as CloseEvent);
  }
  ready(sessionId = 'vs_1', capabilities?: string[]): void {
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
  receive(o: unknown): void {
    this.onmessage?.({ data: JSON.stringify(o) } as MessageEvent);
  }
  actions(): Array<{ action: string; action_id?: string; message_id?: string }> {
    return this.sent
      .map((s) => JSON.parse(s) as { type: string; action: string })
      .filter((m) => m.type === 'card.action');
  }
}

const audio = {
  dispose: () => {},
  flushPlayback: () => {},
  setUnderrunListener: () => {},
} as unknown as VoiceAudioEngine;

const answer = (state: string, extra: Record<string, unknown> = {}) => ({
  v: 1,
  type: 'answer.source',
  epoch: 1,
  utterance_id: 'u1',
  request_id: 'r1',
  state,
  ...(state === 'checking' ? {} : { as_of: '2026-12-22T22:41:00Z' }),
  ...extra,
});

describe('VoiceController recall behaviour', () => {
  const controllers: VoiceController[] = [];
  let sockets: MockSocket[];
  let protocol: string;

  function harness(): VoiceController {
    const c = new VoiceController({
      audioEngine: audio,
      wsOptions: {
        url: 'ws://localhost/api/v1/voice/ws',
        wsFactory: () => {
          const s = new MockSocket();
          s.protocol = protocol;
          sockets.push(s);
          return s as unknown as WebSocket;
        },
      },
    });
    controllers.push(c);
    return c;
  }

  async function connect(c: VoiceController, capabilities?: string[]): Promise<MockSocket> {
    const p = c.connect();
    const s = sockets[sockets.length - 1]!;
    s.ready(`vs_${sockets.length}`, capabilities);
    await p;
    return s;
  }

  beforeEach(() => {
    sockets = [];
    protocol = VOICE_WS_RECALL_SUBPROTOCOL;
    vi.useFakeTimers();
  });
  afterEach(() => {
    vi.useRealTimers();
    while (controllers.length) controllers.pop()!.destroyForTests();
  });

  const turn = (c: VoiceController) =>
    c.getState().feedItems.find((i) => i.kind === 'standalone_turn' && i.answer);

  it('debounces checking and keeps a terminal state final', async () => {
    const c = harness();
    const s = await connect(c);
    s.receive(answer('checking'));
    let item = turn(c);
    expect(item?.kind === 'standalone_turn' && item.answer?.checkingVisible).toBe(false);
    vi.advanceTimersByTime(CHECKING_DEBOUNCE_MS + 1);
    item = turn(c);
    expect(item?.kind === 'standalone_turn' && item.answer?.checkingVisible).toBe(true);

    s.receive(answer('access_changed'));
    s.receive(answer('verified', { sources: [] }));
    s.receive(answer('checking'));
    item = turn(c);
    expect(item?.kind === 'standalone_turn' && item.answer?.message.state).toBe('access_changed');
  });

  it('never shows checking for a read that finishes inside the debounce', async () => {
    const c = harness();
    const s = await connect(c);
    s.receive(answer('checking'));
    s.receive(answer('verified'));
    vi.advanceTimersByTime(1000);
    const item = turn(c);
    expect(item?.kind === 'standalone_turn' && item.answer?.message.state).toBe('verified');
    expect(item?.kind === 'standalone_turn' && item.answer?.checkingVisible).toBe(false);
  });

  it('exposes no ask-for-update action and never emits an ask_update frame', async () => {
    const c = harness();
    const s = await connect(c);
    s.receive(
      answer('verified', {
        sources: [
          {
            ref: 's1',
            kind: 'reply',
            label: 'Designer · Alpha',
            recorded_at: '2026-12-22T22:10:00Z',
          },
        ],
        ask_update: { action_id: 'a1', label: 'Designer · Alpha' },
      })
    );
    expect((c as unknown as Record<string, unknown>).askForUpdate).toBeUndefined();
    expect('askUpdates' in c.getState()).toBe(false);
    expect(s.actions().filter((a) => a.action === 'ask_update')).toHaveLength(0);
  });

  it('access_changed after verified withdraws the source details', async () => {
    const c = harness();
    const s = await connect(c);
    s.receive(
      answer('verified', {
        sources: [
          {
            ref: 's1',
            kind: 'reply',
            label: 'Designer · Alpha',
            recorded_at: '2026-12-22T22:10:00Z',
          },
        ],
        ask_update: { action_id: 'a1', label: 'Designer · Alpha' },
      })
    );
    s.receive(answer('access_changed'));
    const item = turn(c);
    expect(item?.kind === 'standalone_turn' && item.answer?.message.state).toBe('access_changed');
    expect(item?.kind === 'standalone_turn' && item.answer?.message.sources).toBeUndefined();
    expect(item?.kind === 'standalone_turn' && item.answer?.message.ask_update).toBeUndefined();
    s.receive(answer('verified', { sources: [] }));
    const again = turn(c);
    expect(again?.kind === 'standalone_turn' && again.answer?.message.state).toBe('access_changed');
  });

  it('requests recall_focus_v1 in session.hello and blocks focus when Hub does not echo it', async () => {
    const c = harness();
    const s = await connect(c);
    const hello = JSON.parse(s.sent[0]!) as { type: string; capabilities?: string[] };
    expect(hello.type).toBe('session.hello');
    expect(hello.capabilities).toContain('recall_focus_v1');
    // The Hub grants the inbox kind only to an ext session that asked for both.
    expect(hello.capabilities).toContain('recall');
    expect(hello.capabilities).toContain('inbox_read_v1');

    expect(c.getState().recallNegotiated).toBe(true);
    expect(c.getState().recallFocusGranted).toBe(false);

    s.receive({
      v: 1,
      type: 'reply.card',
      epoch: 1,
      message_id: 'm1',
      sender: 'designer',
      project: 'alpha',
      summary: 's',
      arrival_seq: 1,
      playback_state: 'pending',
    });
    const sentBefore = s.sent.length;
    c.focusCard('m1');
    c.clearFocus();

    expect(s.sent).toHaveLength(sentBefore);
    expect(s.actions()).toHaveLength(0);
    expect(c.getState().focusedMessageId).toBeNull();
    expect(c.getState().focusNotice).toBeNull();
    expect(c.getState().micState).toBe('mic_off');
    expect(c.getState().playbackActive).toBe(false);
  });

  it('focuses only on a gesture when recall_focus_v1 is echoed and resets on focus_unavailable', async () => {
    const c = harness();
    const s = await connect(c, ['recall_focus_v1']);
    expect(c.getState().recallFocusGranted).toBe(true);
    s.receive({
      v: 1,
      type: 'reply.card',
      epoch: 1,
      message_id: 'm1',
      sender: 'designer',
      project: 'alpha',
      summary: 's',
      arrival_seq: 1,
      playback_state: 'pending',
    });
    expect(c.getState().focusedMessageId).toBeNull();
    c.focusCard('m1');
    expect(c.getState().focusedMessageId).toBe('m1');
    expect(s.actions().at(-1)).toMatchObject({ action: 'focus', message_id: 'm1' });
    s.receive({
      v: 1,
      type: 'session.error',
      code: 'focus_unavailable',
      message: 'x',
      recoverable: true,
    });
    expect(c.getState().focusedMessageId).toBeNull();
    expect(c.getState().focusNotice).toBe("Couldn't use this reply.");
    expect(c.getState().error).toBeNull();
    expect(c.getState().connectionState).toBe('connected');
    expect(c.getState().playbackActive).toBe(false);
    expect(c.getState().micState).toBe('mic_off');
    const sentTypes = s.sent.map((raw) => (JSON.parse(raw) as { type: string }).type);
    expect(sentTypes.filter((t) => t === 'input.start' || t === 'playback.ack')).toHaveLength(0);
    const actionsBeforeDismiss = s.actions().length;
    c.clearFocus();
    expect(c.getState().focusNotice).toBeNull();
    expect(s.actions()).toHaveLength(actionsBeforeDismiss);
  });

  it('clears stale focus state and notice when reconnecting without recall_focus_v1', async () => {
    const c = harness();
    const s1 = await connect(c, ['recall_focus_v1']);
    c.focusCard('m1');
    expect(c.getState().focusedMessageId).toBe('m1');
    expect(s1.actions()).toHaveLength(1);

    // Also set a focusNotice via Hub refusal on the first session.
    s1.receive({
      v: 1,
      type: 'session.error',
      code: 'focus_unavailable',
      message: 'x',
      recoverable: true,
    });
    expect(c.getState().focusNotice).toBe("Couldn't use this reply.");

    // Focus another card so focusedMessageId is active right before drop.
    c.focusCard('m2');
    expect(c.getState().focusedMessageId).toBe('m2');

    // Drop and reconnect to a Hub that does not echo recall_focus_v1.
    s1.close(1006, 'drop');
    expect(c.getState().recallFocusGranted).toBe(false);
    expect(c.getState().focusedMessageId).toBeNull();

    const s2 = await connect(c, []);
    expect(c.getState().recallFocusGranted).toBe(false);
    expect(c.getState().focusedMessageId).toBeNull();
    expect(c.getState().focusNotice).toBeNull();

    // Subsequent focus/clearFocus attempts emit nothing.
    c.focusCard('m2');
    c.clearFocus();
    expect(s2.actions()).toHaveLength(0);
    expect(c.getState().focusedMessageId).toBeNull();
  });

  it('clears stale focusNotice on disconnect when reconnecting with recall_focus_v1 still granted', async () => {
    const c = harness();
    const s1 = await connect(c, ['recall_focus_v1']);
    c.focusCard('m1');
    s1.receive({
      v: 1,
      type: 'session.error',
      code: 'focus_unavailable',
      message: 'refused',
      recoverable: true,
    });
    expect(c.getState().focusedMessageId).toBeNull();
    expect(c.getState().focusNotice).toBe("Couldn't use this reply.");

    s1.close(1006, 'drop');
    expect(c.getState().focusNotice).toBeNull();

    const s2 = await connect(c, ['recall_focus_v1']);
    expect(c.getState().recallFocusGranted).toBe(true);
    expect(c.getState().focusedMessageId).toBeNull();
    expect(c.getState().focusNotice).toBeNull();

    // A genuine new focus_unavailable error on the new session still surfaces.
    c.focusCard('m1');
    s2.receive({
      v: 1,
      type: 'session.error',
      code: 'focus_unavailable',
      message: 'refused again',
      recoverable: true,
    });
    expect(c.getState().focusedMessageId).toBeNull();
    expect(c.getState().focusNotice).toBe("Couldn't use this reply.");
  });

  describe('focus is scoped to the session.ready epoch', () => {
    const readyAgain = (s: MockSocket, epoch: number, capabilities: string[]) =>
      s.receive({
        v: 1,
        type: 'session.ready',
        session_id: 'vs_1',
        epoch,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        capabilities: ['spoken_confirm_v1', ...capabilities],
      });

    const refuseFocus = (s: MockSocket) =>
      s.receive({
        v: 1,
        type: 'session.error',
        code: 'focus_unavailable',
        message: 'refused',
        recoverable: true,
      });

    it('clears epoch-1 focus on a new session.ready that renews recall_focus_v1', async () => {
      const c = harness();
      const s = await connect(c, ['recall_focus_v1']);
      c.focusCard('m1');
      expect(c.getState().focusedMessageId).toBe('m1');

      readyAgain(s, 2, ['recall_focus_v1']);
      expect(c.getState().recallFocusGranted).toBe(true);
      expect(c.getState().focusedMessageId).toBeNull();
      expect(c.getState().focusNotice).toBeNull();
    });

    it('clears an epoch-1 focus notice on a new session.ready that renews recall_focus_v1', async () => {
      const c = harness();
      const s = await connect(c, ['recall_focus_v1']);
      c.focusCard('m1');
      refuseFocus(s);
      expect(c.getState().focusNotice).toBe("Couldn't use this reply.");

      readyAgain(s, 2, ['recall_focus_v1']);
      expect(c.getState().recallFocusGranted).toBe(true);
      expect(c.getState().focusNotice).toBeNull();
    });

    it('clears epoch-1 focus and notice on a new session.ready without recall_focus_v1', async () => {
      const c = harness();
      const s = await connect(c, ['recall_focus_v1']);
      c.focusCard('m1');
      refuseFocus(s);
      c.focusCard('m2');
      expect(c.getState().focusedMessageId).toBe('m2');

      readyAgain(s, 2, []);
      expect(c.getState().recallFocusGranted).toBe(false);
      expect(c.getState().focusedMessageId).toBeNull();
      expect(c.getState().focusNotice).toBeNull();
    });

    it('keeps focus cleared across drop and reconnect with recall_focus_v1 renewed', async () => {
      const c = harness();
      const s1 = await connect(c, ['recall_focus_v1']);
      c.focusCard('m1');
      expect(c.getState().focusedMessageId).toBe('m1');

      s1.close(1006, 'drop');
      const s2 = await connect(c, ['recall_focus_v1']);
      expect(c.getState().recallFocusGranted).toBe(true);
      expect(c.getState().focusedMessageId).toBeNull();
      expect(c.getState().focusNotice).toBeNull();
      // No focus is re-sent on the new connection.
      expect(s2.actions()).toHaveLength(0);
    });

    it('accepts a fresh explicit focus after the new session.ready', async () => {
      const c = harness();
      const s = await connect(c, ['recall_focus_v1']);
      c.focusCard('m1');
      readyAgain(s, 2, ['recall_focus_v1']);
      expect(c.getState().focusedMessageId).toBeNull();

      const actionsBefore = s.actions().length;
      c.focusCard('m2');
      expect(c.getState().focusedMessageId).toBe('m2');
      expect(s.actions()).toHaveLength(actionsBefore + 1);
      expect(s.actions().at(-1)).toMatchObject({ action: 'focus', message_id: 'm2' });

      c.clearFocus();
      expect(c.getState().focusedMessageId).toBeNull();
      expect(s.actions().at(-1)).toMatchObject({ action: 'clear_focus' });
    });

    it('does not clear active focus on non-session.ready messages', async () => {
      const c = harness();
      const s = await connect(c, ['recall_focus_v1']);
      c.focusCard('m1');
      s.receive({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'm2',
        sender: 'designer',
        project: 'alpha',
        summary: 's',
        arrival_seq: 2,
        playback_state: 'pending',
      });
      s.receive(answer('checking'));
      s.receive(answer('verified', { sources: [] }));
      s.receive({
        v: 1,
        type: 'session.error',
        code: 'rate_limited',
        message: 'x',
        recoverable: true,
      });
      expect(c.getState().connectionState).toBe('connected');
      expect(c.getState().focusedMessageId).toBe('m1');
    });
  });

  describe('focus clears on accepted access_changed', () => {
    const readyAgain = (s: MockSocket, epoch: number, capabilities: string[]) =>
      s.receive({
        v: 1,
        type: 'session.ready',
        session_id: 'vs_1',
        epoch,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        capabilities: ['spoken_confirm_v1', ...capabilities],
      });

    it('clears focusedMessageId and focusNotice on first-terminal access_changed without sources and emits no frame', async () => {
      const c = harness();
      const s = await connect(c, ['recall_focus_v1']);
      c.focusCard('m1');
      expect(c.getState().focusedMessageId).toBe('m1');

      const sentBefore = s.sent.length;
      s.receive(answer('checking', { utterance_id: 'u_first' }));
      s.receive(answer('access_changed', { utterance_id: 'u_first', answer_kind: 'recall' }));

      expect(c.getState().focusedMessageId).toBeNull();
      expect(c.getState().focusNotice).toBeNull();
      expect(s.sent).toHaveLength(sentBefore);

      // Also clears an existing focusNotice without adding a second notice or emitting frames.
      c.focusCard('m1');
      s.receive({
        v: 1,
        type: 'session.error',
        code: 'focus_unavailable',
        message: 'refused',
        recoverable: true,
      });
      expect(c.getState().focusNotice).toBe("Couldn't use this reply.");
      const sentBeforeNoticeClear = s.sent.length;
      s.receive(answer('access_changed', { utterance_id: 'u_notice', answer_kind: 'recall' }));
      expect(c.getState().focusedMessageId).toBeNull();
      expect(c.getState().focusNotice).toBeNull();
      expect(s.sent).toHaveLength(sentBeforeNoticeClear);
    });

    it('clears focusedMessageId and focusNotice on mid-playback access_changed replacing verified without emitting frames', async () => {
      const c = harness();
      const s = await connect(c, ['recall_focus_v1']);
      c.focusCard('m1');
      s.receive(
        answer('verified', {
          utterance_id: 'u_mid',
          answer_kind: 'recall',
          sources: [
            {
              ref: 's1',
              kind: 'reply',
              label: 'Designer · Alpha',
              recorded_at: '2026-12-22T22:10:00Z',
              card_ref: { message_id: 'm1', kind: 'reply' },
            },
          ],
        })
      );
      expect(c.getState().focusedMessageId).toBe('m1');

      const sentBefore = s.sent.length;
      s.receive(answer('access_changed', { utterance_id: 'u_mid', answer_kind: 'recall' }));

      expect(c.getState().focusedMessageId).toBeNull();
      expect(c.getState().focusNotice).toBeNull();
      expect(s.sent).toHaveLength(sentBefore);
    });

    it('does not clear a fresh selection on stale-epoch, superseded, or duplicate access_changed', async () => {
      const c = harness();
      const s = await connect(c, ['recall_focus_v1']);

      // 1. Superseded checking lookup: user stops checking, selects m1, then late access_changed arrives.
      s.receive(answer('checking', { utterance_id: 'u_superseded', answer_kind: 'recall' }));
      c.stopAllCardAndCheckingActivity('user_stop');
      c.focusCard('m1');
      expect(c.getState().focusedMessageId).toBe('m1');
      s.receive(answer('access_changed', { utterance_id: 'u_superseded', answer_kind: 'recall' }));
      expect(c.getState().focusedMessageId).toBe('m1');

      // 2. Duplicate access_changed: first clears m1, user explicitly reselects m2, duplicate for same utterance cannot clear m2.
      s.receive(answer('access_changed', { utterance_id: 'u_dup', answer_kind: 'recall' }));
      expect(c.getState().focusedMessageId).toBeNull();
      const actionsBeforeReselect = s.actions().length;
      c.focusCard('m2');
      expect(c.getState().focusedMessageId).toBe('m2');
      expect(s.actions()).toHaveLength(actionsBeforeReselect + 1);
      expect(s.actions().at(-1)).toMatchObject({ action: 'focus', message_id: 'm2' });

      const sentBeforeDup = s.sent.length;
      s.receive(answer('access_changed', { utterance_id: 'u_dup', answer_kind: 'recall' }));
      expect(c.getState().focusedMessageId).toBe('m2');
      expect(s.sent).toHaveLength(sentBeforeDup);

      // 3. Stale-epoch access_changed: advance to epoch 2, select m3, then epoch-1 access_changed arrives.
      readyAgain(s, 2, ['recall_focus_v1']);
      c.focusCard('m3');
      expect(c.getState().focusedMessageId).toBe('m3');
      s.receive(
        answer('access_changed', { utterance_id: 'u_stale_e1', epoch: 1, answer_kind: 'recall' })
      );
      expect(c.getState().focusedMessageId).toBe('m3');
    });

    it('keeps focus intact on ordinary verified and unverified_fallback answers', async () => {
      const c = harness();
      const s = await connect(c, ['recall_focus_v1']);
      c.focusCard('m1');
      s.receive(
        answer('verified', {
          utterance_id: 'u_v',
          answer_kind: 'recall',
          sources: [
            {
              ref: 's1',
              kind: 'reply',
              label: 'Designer · Alpha',
              recorded_at: '2026-12-22T22:10:00Z',
              card_ref: { message_id: 'm1', kind: 'reply' },
            },
          ],
        })
      );
      expect(c.getState().focusedMessageId).toBe('m1');

      s.receive(
        answer('unverified_fallback', {
          utterance_id: 'u_fb',
          answer_kind: 'recall',
          sources: [],
        })
      );
      expect(c.getState().focusedMessageId).toBe('m1');
      expect(c.getState().focusNotice).toBeNull();
    });
  });

  it('stopAllCardAndCheckingActivity cancels pending checking lookups without starting capture while stopPlayback remains audio-only', async () => {
    const c = harness();
    const s = await connect(c);
    s.receive(answer('checking'));
    vi.advanceTimersByTime(CHECKING_DEBOUNCE_MS + 1);
    expect(turn(c)).toBeDefined();

    // Audio-only stopPlayback (e.g. device mute) must not abort pending recall checking.
    c.stopPlayback('device_muted');
    expect(turn(c)).toBeDefined();
    expect(
      s.sent
        .map((raw) => JSON.parse(raw) as { type: string })
        .filter((m) => m.type === 'session.cancel')
    ).toHaveLength(0);

    c.stopAllCardAndCheckingActivity('user_stop');
    expect(turn(c)).toBeUndefined();
    const cancels = s.sent
      .map((raw) => JSON.parse(raw) as { type: string; reason?: string })
      .filter((m) => m.type === 'session.cancel');
    expect(cancels).toHaveLength(1);
    expect(cancels[0]?.reason).toBe('user_stop');
    expect(c.getState().micState).toBe('mic_off');
  });

  it('stopAllCardAndCheckingActivity supersedes stopped checking lookups so late answer.source does not resurrect them', async () => {
    const c = harness();
    const s = await connect(c);

    // 1. Checking-row Stop path (playbackWasStopped = false): late verified / unverified_fallback discarded.
    s.receive(answer('checking', { utterance_id: 'utt_stop_check', answer_kind: 'projects' }));
    vi.advanceTimersByTime(CHECKING_DEBOUNCE_MS + 1);
    expect(turn(c)).toBeDefined();

    c.stopAllCardAndCheckingActivity('user_stop');
    expect(turn(c)).toBeUndefined();

    s.receive(
      answer('verified', {
        utterance_id: 'utt_stop_check',
        answer_kind: 'projects',
        sources: [{ ref: 'h1', kind: 'hub', label: 'Hub' }],
      })
    );
    s.receive(answer('unverified_fallback', { utterance_id: 'utt_stop_check' }));
    expect(turn(c)).toBeUndefined();

    // 2. Toolbar Stop path (playbackWasStopped = true): late verified also discarded.
    s.receive(answer('checking', { utterance_id: 'utt_toolbar_stop', answer_kind: 'projects' }));
    vi.advanceTimersByTime(CHECKING_DEBOUNCE_MS + 1);
    expect(turn(c)).toBeDefined();

    c.stopAllCardAndCheckingActivity('user_stop', true);
    expect(turn(c)).toBeUndefined();

    s.receive(
      answer('verified', {
        utterance_id: 'utt_toolbar_stop',
        answer_kind: 'projects',
        sources: [{ ref: 'h2', kind: 'hub', label: 'Hub' }],
      })
    );
    expect(turn(c)).toBeUndefined();

    // 3. A fresh utterance still renders normally.
    s.receive(
      answer('verified', {
        utterance_id: 'utt_fresh',
        answer_kind: 'projects',
        sources: [{ ref: 'h3', kind: 'hub', label: 'Hub' }],
      })
    );
    const fresh = turn(c);
    expect(fresh?.kind === 'standalone_turn' ? fresh.answer?.utteranceId : undefined).toBe(
      'utt_fresh'
    );
  });
});

describe('formatSourceTime', () => {
  it('uses today / yesterday phrases in the display zone', () => {
    const now = new Date('2026-12-22T12:00:00Z');
    expect(formatSourceTime('2026-12-22T09:10:00Z', now)).toMatch(/^today at \d{2}:\d{2}$/);
    expect(formatSourceTime('2026-12-21T09:10:00Z', now)).toMatch(/^yesterday at \d{2}:\d{2}$/);
    expect(formatSourceTime('2026-12-10T09:10:00Z', now)).not.toMatch(/today|yesterday/);
    expect(formatSourceTime('nope', now)).toBe('');
  });
});
