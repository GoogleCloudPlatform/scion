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
import { defaultAudioFormat, type DraftUpdateMessage } from '../../client/voice-protocol.js';
import type { VoiceAudioEngine } from '../../client/voice-audio.js';
import { VoiceController } from '../../client/voice-controller.js';
import type { VoiceDraftRecord } from '../../client/voice-feed.js';
import { resetVoiceEventsStateForTests } from '../../client/voice-events.js';
import './voice-draft-card.js';
import './voice-blank-composer.js';
import type { ScionVoiceDraftCard } from './voice-draft-card.js';
import type { ScionVoiceBlankComposer } from './voice-blank-composer.js';

function makeDraft(overrides: Partial<VoiceDraftRecord> = {}): VoiceDraftRecord {
  return {
    draftId: 'dr_1',
    revision: 1,
    seq: 1,
    state: 'draft',
    recipientLabel: 'Build',
    projectLabel: 'Atlas',
    body: 'The test passed',
    actions: ['send', 'edit', 'cancel'],
    token: 'tok_1',
    requestId: 'req_1',
    pendingActions: {},
    receivedAtMs: 1700000000000,
    orderSeq: 1,
    ...overrides,
  };
}

class MockDraftSocket {
  static readonly OPEN = 1;
  binaryType: BinaryType = 'arraybuffer';
  readyState = MockDraftSocket.OPEN;
  sent: string[] = [];
  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;

  send(data: string | ArrayBuffer): void {
    if (typeof data === 'string') this.sent.push(data);
  }
  close(code = 1000, reason = 'client_exit'): void {
    this.readyState = 3;
    this.onclose?.({ code, reason } as CloseEvent);
  }
  drop(): void {
    this.readyState = 3;
    this.onclose?.({ code: 1006, reason: 'network_drop' } as CloseEvent);
  }
  handshake(
    opts: { draft?: boolean; recall?: boolean; autoTurns?: boolean } = { draft: true }
  ): void {
    this.onopen?.(new Event('open'));
    this.onmessage?.({
      data: JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: 'vs_draft_1',
        epoch: 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        ...(opts.draft !== undefined ? { draft: opts.draft } : {}),
        ...(opts.recall !== undefined ? { recall: opts.recall } : {}),
        ...(opts.autoTurns !== undefined ? { auto_turns: opts.autoTurns } : {}),
      }),
    } as MessageEvent);
  }
  receive(msg: object): void {
    this.onmessage?.({ data: JSON.stringify(msg) } as MessageEvent);
  }
}

describe('<scion-voice-draft-card>', () => {
  const mounted: HTMLElement[] = [];

  afterEach(() => {
    while (mounted.length > 0) mounted.pop()!.remove();
  });

  async function mountCard(draft: VoiceDraftRecord): Promise<ScionVoiceDraftCard> {
    const el = document.createElement('scion-voice-draft-card') as ScionVoiceDraftCard;
    el.draft = draft;
    document.body.appendChild(el);
    mounted.push(el);
    await el.updateComplete;
    return el;
  }

  it('renders Draft · Not sent with exact recipient, project, body, controls, and polite announcement', async () => {
    const el = await mountCard(makeDraft());
    const root = el.shadowRoot!;
    expect(root.querySelector('[data-draft-heading]')?.textContent).toContain('Draft · Not sent');
    expect(root.querySelector('[data-draft-recipient]')?.textContent).toContain('Build');
    expect(root.querySelector('[data-draft-project]')?.textContent).toContain('Atlas');
    expect(root.querySelector('[data-draft-body]')?.textContent).toContain('The test passed');
    expect(root.querySelector('[data-draft-send]')).not.toBeNull();
    expect(root.querySelector('[data-draft-edit]')).not.toBeNull();
    expect(root.querySelector('[data-draft-cancel]')).not.toBeNull();
    expect(root.querySelector('[data-draft-live-polite]')?.textContent).toContain(
      'Draft to Build in Atlas. Not sent.'
    );
  });

  it('renders all terminal and recovery states with exact copy and appropriate live regions', async () => {
    const el = await mountCard(makeDraft({ state: 'sending' }));
    expect(el.shadowRoot!.querySelector('[data-draft-heading]')?.textContent).toContain('Sending…');
    expect(el.shadowRoot!.querySelector('[data-draft-send]')?.getAttribute('aria-disabled')).toBe(
      'true'
    );

    el.draft = makeDraft({ state: 'accepted', actions: [] });
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-draft-heading]')?.textContent).toContain(
      'Sent to Build · Atlas'
    );
    expect(el.shadowRoot!.querySelector('[data-draft-send]')).toBeNull();

    el.draft = makeDraft({
      state: 'delivery_unconfirmed',
      actions: ['check_status', 'dismiss'],
    });
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-draft-heading]')?.textContent).toContain(
      'Delivery unconfirmed. It may or may not have been sent.'
    );
    expect(el.shadowRoot!.querySelector('[data-draft-live-alert]')?.textContent).toContain(
      'Delivery unconfirmed'
    );
    expect(el.shadowRoot!.querySelector('[data-draft-check-status]')).not.toBeNull();
    expect(el.shadowRoot!.querySelector('[data-draft-dismiss]')).not.toBeNull();

    el.draft = makeDraft({ state: 'canceled', cancelReason: 'superseded', actions: [] });
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-draft-heading]')?.textContent).toContain(
      'Replaced by a newer draft · Not sent'
    );

    el.draft = makeDraft({ state: 'expired', actions: [] });
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-draft-heading]')?.textContent).toContain(
      'Expired · Not sent'
    );
    expect(el.shadowRoot!.querySelector('[data-draft-expired-note]')?.textContent).toContain(
      'Nothing was sent. Ask again by voice.'
    );

    el.draft = makeDraft({ state: 'failed', failureCode: 'rate_limited', actions: [] });
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-draft-heading]')?.textContent).toContain(
      'Not sent · Too many messages, try again shortly'
    );

    el.draft = makeDraft({ state: 'unavailable', actions: [] });
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-draft-heading]')?.textContent).toContain(
      'Not sent · This draft is no longer available'
    );
  });

  it('supports editing, Escape discard, and emitting edit save', async () => {
    const el = await mountCard(makeDraft());
    const edits: string[] = [];
    el.addEventListener('voice-draft-edit', (e: Event) => {
      edits.push((e as CustomEvent<{ body: string }>).detail.body);
    });

    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-draft-edit]')!.click();
    await el.updateComplete;
    const textarea = el.shadowRoot!.querySelector<HTMLTextAreaElement>('[data-draft-edit-input]')!;
    expect(textarea).not.toBeNull();
    textarea.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-draft-edit-input]')).toBeNull();

    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-draft-edit]')!.click();
    await el.updateComplete;
    const ta2 = el.shadowRoot!.querySelector<HTMLTextAreaElement>('[data-draft-edit-input]')!;
    ta2.value = 'Updated body text';
    ta2.dispatchEvent(new Event('input'));
    await el.updateComplete;
    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-draft-save-edit]')!.click();
    expect(edits).toEqual(['Updated body text']);
  });
});

describe('<scion-voice-blank-composer>', () => {
  const mounted: HTMLElement[] = [];

  afterEach(() => {
    while (mounted.length > 0) mounted.pop()!.remove();
    vi.unstubAllGlobals();
  });

  it('starts blank with no preselection and submits via Voice session callback (never REST)', async () => {
    const restPosts: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.includes('/api/v1/agents')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                agents: [
                  {
                    id: '11111111-1111-1111-1111-111111111111',
                    name: 'Build',
                    projectName: 'Atlas',
                  },
                ],
              }),
              { status: 200 }
            )
          );
        }
        if (init?.method === 'POST') {
          restPosts.push(url);
        }
        return Promise.resolve(new Response('{}', { status: 404 }));
      })
    );

    const submitted: unknown[] = [];
    const el = document.createElement('scion-voice-blank-composer') as ScionVoiceBlankComposer;
    el.submitMessage = vi.fn((params) => {
      submitted.push(params);
      return Promise.resolve({
        ok: true as const,
        requestId: 'req_composed_1',
        messageId: 'msg_composed_1',
      });
    });
    document.body.appendChild(el);
    mounted.push(el);
    const sentEvents: unknown[] = [];
    el.addEventListener('voice-composer-sent', (e: Event) => {
      sentEvents.push((e as CustomEvent).detail);
    });

    await vi.waitFor(() => {
      const options = el.shadowRoot!.querySelectorAll('[data-composer-recipient] option');
      expect(options.length).toBe(2);
    });

    const select = el.shadowRoot!.querySelector<HTMLSelectElement>('[data-composer-recipient]')!;
    const textarea = el.shadowRoot!.querySelector<HTMLTextAreaElement>('[data-composer-body]')!;
    const sendBtn = el.shadowRoot!.querySelector<HTMLButtonElement>('[data-composer-send]')!;

    // No preselection, no invented text, Send disabled
    expect(select.value).toBe('');
    expect(textarea.value).toBe('');
    expect(sendBtn.getAttribute('aria-disabled')).toBe('true');

    // Explicit recipient selection + user-entered text enables Send
    select.value = '11111111-1111-1111-1111-111111111111';
    select.dispatchEvent(new Event('change'));
    textarea.value = 'Deploy check please';
    textarea.dispatchEvent(new Event('input'));
    await el.updateComplete;
    expect(sendBtn.getAttribute('aria-disabled')).toBeNull();

    sendBtn.click();
    await vi.waitFor(() => expect(sentEvents).toHaveLength(1));
    expect(restPosts).toHaveLength(0);
    expect(submitted).toEqual([
      {
        agentId: '11111111-1111-1111-1111-111111111111',
        body: 'Deploy check please',
        recipientLabel: 'Build',
        projectLabel: 'Atlas',
      },
    ]);
  });
});

describe('VoiceController draft lifecycle, reconnect, and reversed-receipt correlation', () => {
  const controllers: VoiceController[] = [];

  afterEach(() => {
    while (controllers.length > 0) controllers.pop()!.destroyForTests();
    resetVoiceEventsStateForTests();
  });

  function makeController(opts: { draft?: boolean } = { draft: true }) {
    const sockets: MockDraftSocket[] = [];
    const audio = {
      acquireMicrophone: vi.fn(),
      stopMediaStream: vi.fn(),
      startCaptureWorklet: vi.fn(),
      enqueuePlaybackFrame: vi.fn(() => Promise.resolve()),
      flushPlayback: vi.fn(),
      dispose: vi.fn(),
    } as unknown as VoiceAudioEngine;
    const ctrl = new VoiceController({
      audioEngine: audio,
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: () => {
          const s = new MockDraftSocket();
          sockets.push(s);
          queueMicrotask(() => s.handshake(opts));
          return s as unknown as WebSocket;
        },
      },
    });
    controllers.push(ctrl);
    return { ctrl, sockets };
  }

  function serverDraft(over: Partial<DraftUpdateMessage> = {}): DraftUpdateMessage {
    return {
      v: 1,
      type: 'draft.update',
      epoch: 1,
      draft_id: 'dr_1',
      revision: 1,
      seq: 1,
      state: 'draft',
      recipient_label: 'Build',
      project_label: 'Atlas',
      body: 'The test passed',
      actions: ['send', 'edit', 'cancel'],
      token: 'tok_1',
      request_id: 'req_1',
      ...over,
    };
  }

  it('rejects draft.update as a protocol error when draft capability was not granted (B19)', async () => {
    const { ctrl, sockets } = makeController({ draft: false });
    await ctrl.connect();
    expect(ctrl.getState().draftGranted).toBe(false);

    sockets[0].receive(serverDraft());
    expect(ctrl.getState().drafts).toHaveLength(0);
    expect(ctrl.getState().error?.kind).toBe('protocol');
  });

  it('enforces monotonic seq, single send frame on double click, and reconnect degradation', async () => {
    const { ctrl, sockets } = makeController({ draft: true });
    await ctrl.connect();
    sockets[0].receive(serverDraft({ seq: 2, body: 'Newer body' }));
    // Stale lower seq is ignored
    sockets[0].receive(serverDraft({ seq: 1, body: 'Stale body' }));
    expect(ctrl.getState().drafts[0].body).toBe('Newer body');

    // Double-click Send emits exactly one draft.action
    const act1 = ctrl.sendDraft('dr_1');
    const act2 = ctrl.sendDraft('dr_1');
    expect(act1).toBeTruthy();
    expect(act2).toBeNull();
    const sentActions = sockets[0].sent
      .map((s) => JSON.parse(s))
      .filter((m) => m.type === 'draft.action');
    expect(sentActions).toHaveLength(1);

    // Transport drop while sending degrades to delivery_unconfirmed without retry
    sockets[0].drop();
    expect(ctrl.getState().drafts[0].state).toBe('delivery_unconfirmed');
    expect(ctrl.getState().drafts[0].actions).toEqual(['check_status', 'dismiss']);
  });

  it('settles two in-flight actions in reverse order strictly by action_id/request_id (B20 / M-R)', async () => {
    const { ctrl, sockets } = makeController({ draft: true });
    await ctrl.connect();
    sockets[0].receive(serverDraft({ draft_id: 'dr_a', request_id: 'req_a', token: 'tok_a' }));
    sockets[0].receive(serverDraft({ draft_id: 'dr_b', request_id: 'req_b', token: 'tok_b' }));

    const actA = ctrl.sendDraft('dr_a')!;
    const actB = ctrl.sendDraft('dr_b')!;
    expect(actA).not.toBe(actB);

    // Receipt for B arrives first: only B settles; A remains sending
    sockets[0].receive({
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_b',
      action_id: actB,
      outcome: 'accepted',
      message_id: 'msg_b',
    });
    expect(ctrl.getState().drafts.find((d) => d.draftId === 'dr_b')?.state).toBe('accepted');
    expect(ctrl.getState().drafts.find((d) => d.draftId === 'dr_a')?.state).toBe('sending');

    // Receipt for A arrives second: now A settles
    sockets[0].receive({
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_a',
      action_id: actA,
      outcome: 'accepted',
      message_id: 'msg_a',
    });
    expect(ctrl.getState().drafts.find((d) => d.draftId === 'dr_a')?.state).toBe('accepted');
    expect(ctrl.getActionCounters()).toEqual({
      drafts: 2,
      userComposedSends: 0,
      cancellations: 0,
      dispatches: 2,
    });
  });

  it('tracks concurrent Send and Cancel on the same draft independently and settles only exact action_id', async () => {
    const { ctrl, sockets } = makeController({ draft: true });
    await ctrl.connect();
    sockets[0].receive(
      serverDraft({ draft_id: 'dr_same_1', request_id: 'req_same_1', token: 'tok_s1' })
    );

    // Order 1: Send then Cancel; wrong action_id with matching request_id must NOT settle;
    // then Send's exact receipt settles even while Cancel is in flight.
    const sendAct1 = ctrl.sendDraft('dr_same_1')!;
    const cancelAct1 = ctrl.cancelDraft('dr_same_1')!;
    expect(sendAct1).not.toBe(cancelAct1);
    expect(Object.keys(ctrl.getState().drafts[0].pendingActions)).toEqual([sendAct1, cancelAct1]);

    // Wrong action_id with matching request_id does not settle
    sockets[0].receive({
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_same_1',
      action_id: 'act_unrelated',
      outcome: 'accepted',
      message_id: 'msg_wrong',
    });
    expect(ctrl.getState().drafts[0].state).toBe('sending');

    // Exact Send receipt arrives first -> settles draft to accepted
    sockets[0].receive({
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_same_1',
      action_id: sendAct1,
      outcome: 'accepted',
      message_id: 'msg_same_1',
    });
    expect(ctrl.getState().drafts[0].state).toBe('accepted');
    expect(ctrl.getActionCounters().dispatches).toBe(1);

    // Order 2: Send then Cancel; Cancel rejection arrives first (preserving Send's pending action),
    // then Send's exact receipt arrives second and settles to accepted.
    sockets[0].receive(
      serverDraft({ draft_id: 'dr_same_2', request_id: 'req_same_2', token: 'tok_s2' })
    );
    const sendAct2 = ctrl.sendDraft('dr_same_2')!;
    const cancelAct2 = ctrl.cancelDraft('dr_same_2')!;

    sockets[0].receive(
      serverDraft({
        draft_id: 'dr_same_2',
        request_id: 'req_same_2',
        token: 'tok_s2',
        seq: 2,
        state: 'sending',
        actions: [],
        last_action: { action_id: cancelAct2, outcome: 'rejected', code: 'already_sending' },
      })
    );
    const mid = ctrl.getState().drafts.find((d) => d.draftId === 'dr_same_2')!;
    expect(mid.state).toBe('sending');
    expect(mid.inlineRejection).toContain('already sending');
    expect(Object.keys(mid.pendingActions)).toEqual([sendAct2]);

    sockets[0].receive({
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_same_2',
      action_id: sendAct2,
      outcome: 'accepted',
      message_id: 'msg_same_2',
    });
    expect(ctrl.getState().drafts.find((d) => d.draftId === 'dr_same_2')?.state).toBe('accepted');
    expect(ctrl.getActionCounters().dispatches).toBe(2);
  });

  it('submits user-composed messages through Voice session draft.action(compose) and counts separately', async () => {
    const { ctrl, sockets } = makeController({ draft: true });
    await ctrl.connect();

    // Content-free composer offer card does not increment drafts counter
    sockets[0].receive(
      serverDraft({
        draft_id: 'dr_offer',
        state: 'composer',
        recipient_label: '',
        project_label: '',
        body: '',
        reason_category: 'evidence_unavailable',
        actions: ['compose', 'dismiss'],
      })
    );
    expect(ctrl.getActionCounters().drafts).toBe(0);

    const submitPromise = ctrl.submitComposedMessage({
      agentId: '11111111-1111-1111-1111-111111111111',
      body: 'Check status',
      recipientLabel: 'Build',
      projectLabel: 'Atlas',
      offerDraftId: 'dr_offer',
    });

    const composeFrame = sockets[0].sent
      .map((s) => JSON.parse(s) as Record<string, unknown>)
      .find((m) => m.type === 'draft.action' && m.action === 'compose');
    expect(composeFrame).toMatchObject({
      type: 'draft.action',
      action: 'compose',
      agent_id: '11111111-1111-1111-1111-111111111111',
      body: 'Check status',
      draft_id: 'dr_offer',
    });

    sockets[0].receive({
      v: 1,
      type: 'tool.result',
      epoch: 1,
      request_id: 'req_compose_1',
      action_id: composeFrame!.action_id,
      outcome: 'accepted',
      message_id: 'msg_compose_1',
      recipient: 'Build',
      project: 'Atlas',
    });

    const res = await submitPromise;
    expect(res).toEqual({ ok: true, requestId: 'req_compose_1', messageId: 'msg_compose_1' });
    expect(ctrl.getActionCounters()).toEqual({
      drafts: 0,
      userComposedSends: 1,
      cancellations: 0,
      dispatches: 1,
    });
  });
});
