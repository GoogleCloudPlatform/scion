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
  VOICE_WS_EXT_SUBPROTOCOL,
  VOICE_WS_FEED_SUBPROTOCOL,
  VOICE_WS_RECALL_SUBPROTOCOL,
  VOICE_WS_SUBPROTOCOL,
  decodeServerMessage,
  defaultAudioFormat,
} from './voice-protocol.js';
import { buildVoiceFeed, hasRenderedCaptionSpan } from './voice-feed.js';
import type { VoiceAudioEngine } from './voice-audio.js';
import {
  VoiceController,
  type VoiceDispatchGroupItem,
  type VoiceStandaloneReplyItem,
  type VoiceStandaloneTurnItem,
} from './voice-controller.js';
import { resetVoiceEventsStateForTests } from './voice-events.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function deferred<T>() {
  let resolve!: (v: T) => void;
  const promise = new Promise<T>((r) => (resolve = r));
  return { promise, resolve };
}

class FeedMockSocket {
  static readonly OPEN = 1;
  readonly url: string;
  readonly protocols: string[];
  protocol: string;
  binaryType: BinaryType = 'arraybuffer';
  readyState = FeedMockSocket.OPEN;
  sent: Array<string | ArrayBuffer> = [];
  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;

  constructor(url: string, protocols: string[], selectedProtocol = VOICE_WS_FEED_SUBPROTOCOL) {
    this.url = url;
    this.protocols = protocols;
    this.protocol = selectedProtocol;
  }

  send(data: string | ArrayBuffer): void {
    this.sent.push(data);
  }

  close(code = 1000, reason = 'client_exit'): void {
    this.readyState = 3;
    this.onclose?.({ code, reason } as CloseEvent);
  }

  drop(code = 1006, reason = 'network_drop'): void {
    this.readyState = 3;
    this.onclose?.({ code, reason } as CloseEvent);
  }

  handshake(epoch = 1, sessionId = 'vs_feed_1'): void {
    this.onopen?.(new Event('open'));
    this.onmessage?.({
      data: JSON.stringify({
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: sessionId,
        epoch,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
      }),
    } as MessageEvent);
  }

  receive(msg: object): void {
    this.onmessage?.({ data: JSON.stringify(msg) } as MessageEvent);
  }
}

describe('Voice interaction feed correlation, hydration, and failure scoping', () => {
  const controllers: VoiceController[] = [];

  function createHarness(selectedProtocol = VOICE_WS_FEED_SUBPROTOCOL) {
    const sockets: FeedMockSocket[] = [];
    const audio = {
      acquireMicrophone: vi.fn(),
      stopMediaStream: vi.fn(),
      startCaptureWorklet: vi.fn(),
      enqueuePlaybackFrame: vi.fn(() => Promise.resolve()),
      flushPlayback: vi.fn(),
      dispose: vi.fn(),
    } as unknown as VoiceAudioEngine;
    const controller = new VoiceController({
      audioEngine: audio,
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: (url, protocols) => {
          const s = new FeedMockSocket(url, protocols, selectedProtocol);
          sockets.push(s);
          queueMicrotask(() => s.handshake(sockets.length, 'vs_feed_1'));
          return s as unknown as WebSocket;
        },
      },
    });
    controllers.push(controller);
    return { controller, sockets, audio };
  }

  afterEach(() => {
    while (controllers.length > 0) controllers.pop()!.destroyForTests();
    vi.unstubAllGlobals();
    resetVoiceEventsStateForTests();
  });

  it('1. correlates reversed replies to the same agent strictly by reply_to_message_id without reordering dispatch groups', async () => {
    const { controller, sockets } = createHarness();
    await controller.connect();

    // Two dispatches to the exact same agent in the same project.
    sockets[0].receive({
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_1',
      utterance_id: 'utt_1',
      outcome: 'accepted',
      message_id: 'dispatch_1',
      recipient: 'builder',
      project: 'alpha',
    });
    sockets[0].receive({
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_2',
      utterance_id: 'utt_2',
      outcome: 'accepted',
      message_id: 'dispatch_2',
      recipient: 'builder',
      project: 'alpha',
    });

    // Reply for dispatch_2 arrives FIRST, then late reply for dispatch_1 arrives SECOND.
    sockets[0].receive({
      v: 1,
      type: 'reply.card',
      epoch: 1,
      message_id: 'reply_for_2',
      reply_to_message_id: 'dispatch_2',
      sender: 'builder',
      project: 'alpha',
      summary: 'Answer for request 2',
      arrival_seq: 1,
      playback_state: 'pending',
    });
    sockets[0].receive({
      v: 1,
      type: 'reply.card',
      epoch: 1,
      message_id: 'reply_for_1',
      reply_to_message_id: 'dispatch_1',
      sender: 'builder',
      project: 'alpha',
      summary: 'Late answer for request 1',
      arrival_seq: 2,
      playback_state: 'pending',
    });

    const items = controller.getState().feedItems;
    expect(items).toHaveLength(2);
    // Newest dispatch first: dispatch_2 stays first even though dispatch_1 got a later reply.
    expect(items.map((i) => i.id)).toEqual(['req_2', 'req_1']);

    const group2 = items[0] as VoiceDispatchGroupItem;
    const group1 = items[1] as VoiceDispatchGroupItem;
    expect(group2.kind).toBe('dispatch');
    expect(group2.messageId).toBe('dispatch_2');
    expect(group2.replies.map((r) => r.card.message_id)).toEqual(['reply_for_2']);

    expect(group1.kind).toBe('dispatch');
    expect(group1.messageId).toBe('dispatch_1');
    expect(group1.replies.map((r) => r.card.message_id)).toEqual(['reply_for_1']);
  });

  it('2. hydrates parent groups across reload, deduplicates against WS, renders missing/unaccepted parents standalone, and never regresses completed/dismissed state', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          jsonResponse({
            replies: [
              {
                id: 'pr_1',
                messageId: 'reply_old_1',
                senderAgentSlug: 'builder',
                projectId: 'proj-uuid-1',
                projectSlug: 'alpha',
                body: 'Hydrated reply for dispatch A',
                state: 'pending',
                createdAt: '2026-01-01T10:05:00Z',
                replyToMessageId: 'dispatch_a',
                parent: {
                  messageId: 'dispatch_a',
                  dispatchedAt: '2026-01-01T10:00:00Z',
                  recipientSlug: 'builder',
                  projectId: 'proj-uuid-1',
                  projectSlug: 'alpha',
                  accepted: true,
                },
              },
              {
                id: 'pr_2',
                messageId: 'reply_no_parent',
                senderAgentSlug: 'builder',
                projectSlug: 'alpha',
                body: 'Reply without parent metadata',
                state: 'presented',
                createdAt: '2026-01-01T10:02:00Z',
              },
              {
                id: 'pr_3',
                messageId: 'reply_unaccepted_parent',
                senderAgentSlug: 'builder',
                projectSlug: 'alpha',
                body: 'Reply whose parent is not accepted',
                state: 'pending',
                createdAt: '2026-01-01T10:01:00Z',
                replyToMessageId: 'dispatch_bad',
                parent: {
                  messageId: 'dispatch_bad',
                  dispatchedAt: '2026-01-01T09:59:00Z',
                  recipientSlug: 'builder',
                  projectSlug: 'alpha',
                  accepted: false,
                },
              },
            ],
          })
        )
      )
    );

    const { controller, sockets } = createHarness();
    await controller.hydratePendingReplies();

    const afterHydrate = controller.getState().feedItems;
    // One hydrated dispatch group (dispatch_a) + two standalone replies (missing parent & unaccepted parent).
    const dispatchGroups = afterHydrate.filter(
      (i): i is VoiceDispatchGroupItem => i.kind === 'dispatch'
    );
    const standaloneReplies = afterHydrate.filter(
      (i): i is VoiceStandaloneReplyItem => i.kind === 'standalone_reply'
    );
    expect(dispatchGroups).toHaveLength(1);
    expect(dispatchGroups[0].source).toBe('hydrated');
    expect(dispatchGroups[0].messageId).toBe('dispatch_a');
    expect(dispatchGroups[0].project).toBe('alpha');
    expect(dispatchGroups[0].replies.map((r) => r.card.message_id)).toEqual(['reply_old_1']);
    expect(dispatchGroups[0].replies[0].card.project).toBe('alpha');
    expect(standaloneReplies.map((r) => r.reply.card.message_id).sort()).toEqual([
      'reply_no_parent',
      'reply_unaccepted_parent',
    ]);

    // Connect WS: live tool.result for dispatch_a deduplicates against the hydrated parent,
    // and live reply.card for reply_old_1 updates in place without duplicating.
    await controller.connect();
    sockets[0].receive({
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_a',
      outcome: 'accepted',
      message_id: 'dispatch_a',
      recipient: 'builder',
      project: 'alpha',
    });
    sockets[0].receive({
      v: 1,
      type: 'reply.card',
      epoch: 1,
      message_id: 'reply_old_1',
      reply_to_message_id: 'dispatch_a',
      sender: 'builder',
      project: 'alpha',
      summary: 'Hydrated reply for dispatch A',
      arrival_seq: 1,
      playback_state: 'completed',
    });

    const afterWs = controller.getState();
    expect(afterWs.feedItems.filter((i) => i.kind === 'dispatch')).toHaveLength(1);
    const mergedGroup = afterWs.feedItems.find(
      (i): i is VoiceDispatchGroupItem => i.kind === 'dispatch'
    )!;
    expect(mergedGroup.source).toBe('live');
    expect(mergedGroup.replies).toHaveLength(1);
    expect(mergedGroup.replies[0].card.playback_state).toBe('completed');

    // Dismiss reply_no_parent, then a late HTTP response returns both reply_old_1 (pending)
    // and reply_no_parent (pending): neither completed nor dismissed state can regress.
    void controller.dismissCard('reply_no_parent');
    const lateHttp = deferred<Response>();
    vi.stubGlobal(
      'fetch',
      vi.fn(() => lateHttp.promise)
    );
    const rehydratePromise = controller.hydratePendingReplies();
    lateHttp.resolve(
      jsonResponse({
        replies: [
          {
            id: 'pr_1',
            messageId: 'reply_old_1',
            senderAgentSlug: 'builder',
            projectSlug: 'alpha',
            body: 'Stale pending copy',
            state: 'pending',
            createdAt: '2026-01-01T10:05:00Z',
            replyToMessageId: 'dispatch_a',
          },
          {
            id: 'pr_2',
            messageId: 'reply_no_parent',
            senderAgentSlug: 'builder',
            projectSlug: 'alpha',
            body: 'Stale dismissed copy',
            state: 'pending',
            createdAt: '2026-01-01T10:02:00Z',
          },
        ],
      })
    );
    await rehydratePromise;

    const finalState = controller.getState();
    expect(finalState.replyCards.find((c) => c.message_id === 'reply_old_1')?.playback_state).toBe(
      'completed'
    );
    expect(finalState.replyCards.find((c) => c.message_id === 'reply_no_parent')).toBeUndefined();
  });

  it('3. appends multiple replies to a single dispatch chronologically in place with independent state, reply captions, and actions', async () => {
    const { controller, sockets } = createHarness();
    await controller.connect();

    sockets[0].receive({
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_multi',
      utterance_id: 'utt_multi',
      outcome: 'accepted',
      message_id: 'dispatch_multi',
      recipient: 'builder',
      project: 'alpha',
    });

    // Receipt caption bound by request_id.
    sockets[0].receive({
      v: 1,
      type: 'caption.update',
      epoch: 1,
      speaker: 'assistant',
      span_id: 'cap_receipt_1',
      seq: 1,
      text: 'Sent to builder in alpha.',
      final: true,
      playback_id: 'pb_receipt',
      generation: 1,
      request_id: 'req_multi',
      utterance_id: 'utt_multi',
    });

    // Two correlated replies to the same dispatch.
    sockets[0].receive({
      v: 1,
      type: 'reply.card',
      epoch: 1,
      message_id: 'reply_1',
      reply_to_message_id: 'dispatch_multi',
      sender: 'builder',
      project: 'alpha',
      summary: 'First update: build started.',
      arrival_seq: 1,
      playback_state: 'completed',
    });
    sockets[0].receive({
      v: 1,
      type: 'reply.card',
      epoch: 1,
      message_id: 'reply_2',
      reply_to_message_id: 'dispatch_multi',
      sender: 'builder',
      project: 'alpha',
      summary: 'Second update: all 42 tests passed.',
      arrival_seq: 2,
      playback_state: 'playing',
    });

    // Reply playback + caption joined strictly via playback_id -> playback.message_ids.
    sockets[0].receive({
      v: 1,
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_reply_2',
      stream_id: 2,
      generation: 2,
      message_ids: ['reply_2'],
      kind: 'reply',
      audio: defaultAudioFormat(),
      start_seq: 0,
    });
    sockets[0].receive({
      v: 1,
      type: 'caption.update',
      epoch: 1,
      speaker: 'assistant',
      span_id: 'cap_reply_2',
      seq: 1,
      text: 'Reply from builder in alpha: Second update: all 42 tests passed.',
      final: true,
      playback_id: 'pb_reply_2',
      generation: 2,
    });

    const items = controller.getState().feedItems;
    expect(items).toHaveLength(1);
    const group = items[0] as VoiceDispatchGroupItem;
    expect(group.captions.map((c) => c.spanId)).toEqual(['cap_receipt_1']);
    expect(group.replies.map((r) => [r.card.message_id, r.card.playback_state])).toEqual([
      ['reply_1', 'completed'],
      ['reply_2', 'playing'],
    ]);
    expect(group.replies[0].captions).toHaveLength(0);
    expect(group.replies[1].captions.map((c) => c.spanId)).toEqual(['cap_reply_2']);

    // Dismissing pending reply_2 via HTTP ack leaves completed reply_1 intact under the same dispatch group.
    const prevFetch = globalThis.fetch;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.includes('/ack')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                id: 'rep-2',
                message_id: 'reply_2',
                state: 'acknowledged',
                outcome: 'dismissed',
                revision: 2,
              }),
              { status: 200 }
            )
          );
        }
        return Promise.resolve(
          new Response(
            JSON.stringify({
              revision: 1,
              total_pending_count: 1,
              replies: [
                {
                  id: 'rep-2',
                  messageId: 'reply_2',
                  senderAgentSlug: 'build-agent',
                  body: 'Second reply',
                  state: 'pending',
                  createdAt: '2026-06-01T10:01:00Z',
                },
              ],
            }),
            { status: 200 }
          )
        );
      })
    );
    await controller.dismissCard('reply_2');
    vi.stubGlobal('fetch', prevFetch);
    const afterDismiss = controller
      .getState()
      .feedItems.find((item): item is VoiceDispatchGroupItem => item.kind === 'dispatch')!;
    expect(afterDismiss.replies.map((r) => r.card.message_id)).toEqual(['reply_1']);
  });

  it('4. scopes receipt and reply speech failures to their items and leaves no stale global banner across Chat -> Voice', async () => {
    const { controller, sockets } = createHarness();
    await controller.connect();

    // Turn 1: accepted dispatch followed by receipt speech_synthesis warning.
    sockets[0].receive({
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_warn',
      utterance_id: 'utt_warn',
      outcome: 'accepted',
      message_id: 'dispatch_warn',
      recipient: 'builder',
      project: 'alpha',
    });
    sockets[0].receive({
      v: 1,
      type: 'session.error',
      epoch: 1,
      code: 'provider_error',
      stage: 'speech_synthesis',
      request_id: 'req_warn',
      message: 'tts backend timeout',
      recoverable: true,
    });

    // Warning is scoped to req_warn, NOT stuck in page-wide error banner.
    expect(controller.getState().error).toBeNull();
    const warnedGroup = controller.getState().feedItems[0] as VoiceDispatchGroupItem;
    expect(warnedGroup.warning?.requestId).toBe('req_warn');
    expect(warnedGroup.warning?.message.toLowerCase()).toContain('already sent');

    // Reply 1 fails TTS (session.error speech_failed + reply.card speech_failed).
    sockets[0].receive({
      v: 1,
      type: 'session.error',
      epoch: 1,
      code: 'speech_failed',
      message: 'speech synthesis failed',
      recoverable: true,
    });
    sockets[0].receive({
      v: 1,
      type: 'reply.card',
      epoch: 1,
      message_id: 'reply_failed_tts',
      reply_to_message_id: 'dispatch_warn',
      sender: 'builder',
      project: 'alpha',
      summary: 'First reply text preserved',
      arrival_seq: 1,
      playback_state: 'speech_failed',
    });
    // Failure is scoped to the reply card; no stale global banner.
    expect(controller.getState().error).toBeNull();

    // Later (while user is viewing Chat), a second reply arrives and plays to Completed.
    sockets[0].receive({
      v: 1,
      type: 'reply.card',
      epoch: 1,
      message_id: 'reply_ok',
      reply_to_message_id: 'dispatch_warn',
      sender: 'builder',
      project: 'alpha',
      summary: 'Delayed reply played cleanly',
      arrival_seq: 2,
      playback_state: 'completed',
    });

    const finalState = controller.getState();
    expect(finalState.error).toBeNull();
    const finalGroup = finalState.feedItems[0] as VoiceDispatchGroupItem;
    expect(finalGroup.warning?.requestId).toBe('req_warn');
    expect(finalGroup.replies.map((r) => [r.card.message_id, r.card.playback_state])).toEqual([
      ['reply_failed_tts', 'speech_failed'],
      ['reply_ok', 'completed'],
    ]);
  });

  it('5. renders ambiguous or unattributed replies standalone even when dispatches to the same agent exist (zero heuristics)', async () => {
    const { controller, sockets } = createHarness();
    await controller.connect();

    sockets[0].receive({
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_same_agent',
      outcome: 'accepted',
      message_id: 'dispatch_same_agent',
      recipient: 'builder',
      project: 'alpha',
    });

    // Reply from exact same agent & project, but missing reply_to_message_id.
    sockets[0].receive({
      v: 1,
      type: 'reply.card',
      epoch: 1,
      message_id: 'reply_unattributed',
      sender: 'builder',
      project: 'alpha',
      summary: 'Unsolicited or unattributed update.',
      arrival_seq: 1,
      playback_state: 'pending',
    });

    // Reply with an unmatched reply_to_message_id.
    sockets[0].receive({
      v: 1,
      type: 'reply.card',
      epoch: 1,
      message_id: 'reply_unmatched',
      reply_to_message_id: 'dispatch_unknown_id',
      sender: 'builder',
      project: 'alpha',
      summary: 'Reply to unknown dispatch.',
      arrival_seq: 2,
      playback_state: 'pending',
    });

    const items = controller.getState().feedItems;
    const dispatch = items.find((i): i is VoiceDispatchGroupItem => i.kind === 'dispatch')!;
    const standalones = items.filter(
      (i): i is VoiceStandaloneReplyItem => i.kind === 'standalone_reply'
    );
    expect(dispatch.replies).toHaveLength(0);
    expect(standalones.map((s) => s.reply.card.message_id).sort()).toEqual([
      'reply_unattributed',
      'reply_unmatched',
    ]);
  });

  it('6. preserves backwards compatibility when new Web connects to an old Hub selecting scion.voice.v1', async () => {
    const { controller, sockets } = createHarness(VOICE_WS_SUBPROTOCOL);
    await controller.connect();

    // Offered all subprotocols (ext first for continuity, then legacy fallbacks); old Hub selected scion.voice.v1.
    expect(sockets[0].protocols).toEqual([
      VOICE_WS_EXT_SUBPROTOCOL,
      VOICE_WS_RECALL_SUBPROTOCOL,
      VOICE_WS_FEED_SUBPROTOCOL,
      VOICE_WS_SUBPROTOCOL,
    ]);
    expect(sockets[0].protocol).toBe(VOICE_WS_SUBPROTOCOL);

    // Old Hub emits standard v1 envelopes without reply_to_message_id / request_id / utterance_id.
    const oldReceipt = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_v1',
        outcome: 'accepted',
        message_id: 'msg_v1',
        recipient: 'builder',
        project: 'alpha',
      })
    );
    const oldCaption = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_v1',
        seq: 1,
        text: 'Delivered to builder.',
        final: true,
        playback_id: 'pb_v1',
        generation: 1,
      })
    );
    const oldReply = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'reply_v1',
        sender: 'builder',
        project: 'alpha',
        summary: 'Done.',
        arrival_seq: 1,
        playback_state: 'pending',
      })
    );

    sockets[0].receive(oldReceipt);
    sockets[0].receive(oldCaption);
    sockets[0].receive(oldReply);

    const state = controller.getState();
    expect(state.error).toBeNull();
    expect(state.feedItems.some((i) => i.kind === 'dispatch' && i.id === 'req_v1')).toBe(true);
    expect(
      state.feedItems.some(
        (i) => i.kind === 'standalone_reply' && i.reply.card.message_id === 'reply_v1'
      )
    ).toBe(true);
    expect(
      state.feedItems.some(
        (i) => i.kind === 'standalone_turn' && i.captions.some((c) => c.spanId === 'cap_v1')
      )
    ).toBe(true);
  });

  it('7. binds clarification/no-dispatch captions by utterance_id without inventing a receipt and renders multi-receipt turns cleanly', async () => {
    const { controller, sockets } = createHarness();
    await controller.connect();

    // Clarification-only / no-dispatch turn: no tool.result, caption updated in place by span_id.
    sockets[0].receive({
      v: 1,
      type: 'caption.update',
      epoch: 1,
      speaker: 'assistant',
      span_id: 'cap_clarify_1',
      seq: 1,
      text: 'Which project did you mean?',
      final: false,
      playback_id: 'pb_clarify',
      generation: 1,
      utterance_id: 'utt_clarify',
    });
    sockets[0].receive({
      v: 1,
      type: 'caption.update',
      epoch: 1,
      speaker: 'assistant',
      span_id: 'cap_clarify_1',
      seq: 2,
      text: 'Which project did you mean: alpha or beta?',
      final: true,
      playback_id: 'pb_clarify',
      generation: 1,
      utterance_id: 'utt_clarify',
    });

    // Retain epoch, playbackId, generation, spanId, utteranceId on VoiceCaptionEntry.
    const retainedCaption = controller.getState().captions[0];
    expect(retainedCaption).toMatchObject({
      epoch: 1,
      spanId: 'cap_clarify_1',
      playbackId: 'pb_clarify',
      generation: 1,
      utteranceId: 'utt_clarify',
      text: 'Which project did you mean: alpha or beta?',
      final: true,
    });

    // Multi-receipt turn: one utterance_id produces two receipts, each with its own request_id caption.
    sockets[0].receive({
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_multi_a',
      utterance_id: 'utt_two_receipts',
      outcome: 'accepted',
      message_id: 'dispatch_multi_a',
      recipient: 'builder',
      project: 'alpha',
    });
    sockets[0].receive({
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_multi_b',
      utterance_id: 'utt_two_receipts',
      outcome: 'accepted',
      message_id: 'dispatch_multi_b',
      recipient: 'tester',
      project: 'beta',
    });
    sockets[0].receive({
      v: 1,
      type: 'caption.update',
      epoch: 1,
      speaker: 'assistant',
      span_id: 'cap_ra',
      seq: 1,
      text: 'Sent to builder in alpha.',
      final: true,
      request_id: 'req_multi_a',
      utterance_id: 'utt_two_receipts',
    });
    sockets[0].receive({
      v: 1,
      type: 'caption.update',
      epoch: 1,
      speaker: 'assistant',
      span_id: 'cap_rb',
      seq: 2,
      text: 'Sent to tester in beta.',
      final: true,
      request_id: 'req_multi_b',
      utterance_id: 'utt_two_receipts',
    });

    const items = controller.getState().feedItems;
    const standaloneTurns = items.filter(
      (i): i is VoiceStandaloneTurnItem => i.kind === 'standalone_turn'
    );
    const dispatchGroups = items.filter((i): i is VoiceDispatchGroupItem => i.kind === 'dispatch');

    // Clarification turn rendered standalone without inventing a receipt.
    expect(standaloneTurns).toHaveLength(1);
    expect(standaloneTurns[0].utteranceId).toBe('utt_clarify');
    expect(standaloneTurns[0].captions).toHaveLength(1);
    expect(standaloneTurns[0].captions[0].text).toBe('Which project did you mean: alpha or beta?');

    // Both receipts from the same utterance rendered separately with their own bound captions.
    expect(dispatchGroups).toHaveLength(2);
    const groupA = dispatchGroups.find((g) => g.requestId === 'req_multi_a')!;
    const groupB = dispatchGroups.find((g) => g.requestId === 'req_multi_b')!;
    expect(groupA.captions.map((c) => c.spanId)).toEqual(['cap_ra']);
    expect(groupB.captions.map((c) => c.spanId)).toEqual(['cap_rb']);
  });

  it('8. never duplicates catch-up or remainder offer captions onto reply cards or standalone turns', async () => {
    const { controller, sockets } = createHarness();
    await controller.connect();

    sockets[0].receive({
      v: 1,
      type: 'reply.card',
      epoch: 1,
      message_id: 'reply_offer_1',
      sender: 'build-red',
      project: 'alpha',
      summary: 'Synthetic backlog reply.',
      arrival_seq: 1,
      playback_state: 'pending',
    });

    // Spoken catch-up offer referencing reply_offer_1.
    sockets[0].receive({
      v: 1,
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_offer_feed',
      stream_id: 1,
      generation: 1,
      kind: 'catchup_offer',
      message_ids: ['reply_offer_1'],
      audio: defaultAudioFormat(),
      start_seq: 0,
    });
    sockets[0].receive({
      v: 1,
      type: 'caption.update',
      epoch: 1,
      speaker: 'assistant',
      span_id: 'cap_offer_feed',
      seq: 1,
      text: 'You have 1 reply waiting. Select a reply to play it.',
      final: true,
      playback_id: 'pb_offer_feed',
      generation: 1,
      offer_kind: 'catchup_offer',
      message_ids: ['reply_offer_1'],
    });

    const items = controller.getState().feedItems;
    const standaloneReply = items.find(
      (i): i is VoiceStandaloneReplyItem =>
        i.kind === 'standalone_reply' && i.reply.card.message_id === 'reply_offer_1'
    )!;
    expect(standaloneReply.reply.captions).toHaveLength(0);
    expect(items.filter((i) => i.kind === 'standalone_turn')).toHaveLength(0);
    expect(controller.getState().catchupNotice?.text).toBe(
      'You have 1 reply waiting. Select a reply to play it.'
    );
  });

  it('9. attaches answer.source.memory_used only when non-empty and marks invalidated chips without dropping dated sources', async () => {
    const { controller, sockets } = createHarness();
    await controller.connect();

    sockets[0].receive({
      v: 1,
      type: 'caption.update',
      epoch: 1,
      speaker: 'assistant',
      span_id: 'cap_recall',
      seq: 1,
      text: 'Atlas said the report is due by three.',
      final: true,
      utterance_id: 'utt_recall',
    });
    sockets[0].receive({
      v: 1,
      type: 'answer.source',
      epoch: 1,
      utterance_id: 'utt_recall',
      state: 'verified',
      answer_kind: 'recall',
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
    });

    let turn = controller
      .getState()
      .feedItems.find(
        (i): i is VoiceStandaloneTurnItem =>
          i.kind === 'standalone_turn' && i.utteranceId === 'utt_recall'
      );
    expect(turn?.memoryUsed).toHaveLength(1);
    expect(turn?.memoryUsed?.[0].invalidated).toBe(false);
    expect(turn?.answer?.message.sources).toHaveLength(1);

    // Forget e-91 -> chip becomes invalidated while dated source stays intact
    sockets[0].receive({
      v: 1,
      type: 'memory.invalidated',
      epoch: 1,
      memory_version: 2,
      invalidated_entry_ids: ['e-91'],
      reason: 'forgotten',
    });
    turn = controller
      .getState()
      .feedItems.find(
        (i): i is VoiceStandaloneTurnItem =>
          i.kind === 'standalone_turn' && i.utteranceId === 'utt_recall'
      );
    expect(turn?.memoryUsed?.[0].invalidated).toBe(true);
    expect(turn?.answer?.message.sources).toHaveLength(1);
  });

  it('10. preserves outcomeKind, playbackCompleted, and verifies rendered caption spans via hasRenderedCaptionSpan', () => {
    const items = buildVoiceFeed({
      receipts: [],
      hydratedParents: {},
      replyCards: [],
      replyMeta: {},
      captions: [
        {
          epoch: 1,
          spanId: 'sp_spoken',
          speaker: 'assistant',
          text: 'An hour and a half.',
          final: true,
          interrupted: false,
          seq: 1,
          playbackId: 'pb_1',
          utteranceId: 'utt_1',
          outcomeKind: 'direct_answer',
        },
        {
          epoch: 1,
          spanId: 'sp_written',
          speaker: 'assistant',
          text: 'I can’t check your project count from here.',
          final: true,
          interrupted: false,
          seq: 2,
          utteranceId: 'utt_2',
          outcomeKind: 'limitation',
        },
        {
          epoch: 1,
          spanId: 'sp_withheld',
          speaker: 'assistant',
          text: 'Revoked text',
          final: true,
          interrupted: false,
          seq: 3,
          utteranceId: 'utt_3',
          outcomeKind: 'direct_answer',
        },
      ],
      captionMeta: {
        sp_spoken: { receivedAtMs: 1000, orderSeq: 1 },
        sp_written: { receivedAtMs: 2000, orderSeq: 2 },
        sp_withheld: { receivedAtMs: 3000, orderSeq: 3 },
      },
      playbackMessageIds: {},
      receiptWarnings: {},
      answerSources: {
        utt_3: {
          utteranceId: 'utt_3',
          checkingVisible: false,
          receivedAtMs: 3000,
          orderSeq: 3,
          message: {
            v: 1,
            type: 'answer.source',
            epoch: 1,
            utterance_id: 'utt_3',
            state: 'access_changed',
            as_of: '2026-12-22T22:15:00Z',
          },
        },
      },
      completedPlaybackIds: new Set(['pb_1']),
    });

    expect(items.filter((i) => i.kind === 'dispatch')).toHaveLength(0);
    const spokenTurn = items.find(
      (i): i is VoiceStandaloneTurnItem => i.kind === 'standalone_turn' && i.utteranceId === 'utt_1'
    )!;
    expect(spokenTurn.outcomeKind).toBe('direct_answer');
    expect(spokenTurn.captions[0].playbackCompleted).toBe(true);

    const writtenTurn = items.find(
      (i): i is VoiceStandaloneTurnItem => i.kind === 'standalone_turn' && i.utteranceId === 'utt_2'
    )!;
    expect(writtenTurn.outcomeKind).toBe('limitation');
    expect(writtenTurn.captions[0].playbackCompleted).toBeUndefined();

    expect(hasRenderedCaptionSpan(items, 'sp_spoken')).toBe(true);
    expect(hasRenderedCaptionSpan(items, 'sp_written')).toBe(true);
    // Disconnected-before-render span is never in the feed.
    expect(hasRenderedCaptionSpan(items, 'sp_never_rendered')).toBe(false);
    // Assistant caption withheld by access_changed is not treated as rendered.
    expect(hasRenderedCaptionSpan(items, 'sp_withheld')).toBe(false);
  });

  it('splits Pending and Previously played without duplication while preserving linked questions, captions, and send warnings', async () => {
    const { controller, sockets } = createHarness();
    await controller.connect();

    // Unrelated send warning on a separate dispatch.
    sockets[0].receive({
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_unrelated_warn',
      outcome: 'accepted',
      message_id: 'disp_warn',
      recipient: 'ops-agent',
      project: 'infra',
    });
    sockets[0].receive({
      v: 1,
      type: 'session.error',
      epoch: 1,
      code: 'provider_error',
      stage: 'speech_synthesis',
      request_id: 'req_unrelated_warn',
      message: 'Receipt audio failed',
      recoverable: true,
    });

    // Correlated dispatch with two replies: one completed (Played), one still Pending.
    sockets[0].receive({
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_split',
      outcome: 'accepted',
      message_id: 'disp_split',
      recipient: 'garden-planner',
      project: 'yard',
    });
    sockets[0].receive({
      v: 1,
      type: 'reply.card',
      epoch: 1,
      message_id: 'rep_played',
      reply_to_message_id: 'disp_split',
      sender: 'garden-planner',
      project: 'yard',
      summary: 'Basil is planted.',
      link: '/projects/yard/conversations/c1#rep_played',
      arrival_seq: 1,
      playback_state: 'completed',
    });
    sockets[0].receive({
      v: 1,
      type: 'reply.card',
      epoch: 1,
      message_id: 'rep_pending',
      reply_to_message_id: 'disp_split',
      sender: 'garden-planner',
      project: 'yard',
      summary: 'Mint is next.',
      link: '/projects/yard/conversations/c1#rep_pending',
      arrival_seq: 2,
      playback_state: 'queued',
    });

    const state = controller.getState();
    expect(state.pendingItems.map((e) => e.card.message_id)).toEqual(['rep_pending']);
    expect(state.previouslyPlayedItems.map((e) => e.card.message_id)).toEqual(['rep_played']);

    // Both split cards retain their linked question and source link.
    expect(state.pendingItems[0].linkedQuestion?.messageId).toBe('disp_split');
    expect(state.pendingItems[0].card.link).toBe('/projects/yard/conversations/c1#rep_pending');
    expect(state.previouslyPlayedItems[0].linkedQuestion?.messageId).toBe('disp_split');
    expect(state.previouslyPlayedItems[0].card.link).toBe(
      '/projects/yard/conversations/c1#rep_played'
    );

    // Unrelated send warning remains visible in activityItems with zero duplicated reply cards.
    const warnItem = state.activityItems.find(
      (i) => i.kind === 'dispatch' && i.requestId === 'req_unrelated_warn'
    );
    expect(warnItem).toBeDefined();
    expect(warnItem?.kind === 'dispatch' && warnItem.warning?.requestId).toBe('req_unrelated_warn');
    for (const item of state.activityItems) {
      if (item.kind === 'dispatch') {
        expect(item.replies).toHaveLength(0);
      }
    }
  });
});
