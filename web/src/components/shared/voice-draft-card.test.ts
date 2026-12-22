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
import { VoiceController, PENDING_ACTION_TIMEOUT_MS } from '../../client/voice-controller.js';
import type { VoiceDraftRecord } from '../../client/voice-feed.js';
import { resetVoiceEventsStateForTests } from '../../client/voice-events.js';
import './voice-draft-card.js';
import type { ScionVoiceDraftCard } from './voice-draft-card.js';

function makeDraft(overrides: Partial<VoiceDraftRecord> = {}): VoiceDraftRecord {
  return {
    draftId: 'dr_1',
    revision: 1,
    seq: 1,
    state: 'draft',
    recipientLabel: 'Build',
    projectLabel: 'Atlas',
    body: 'The test passed',
    actions: ['cancel', 'dismiss'],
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

describe('<scion-voice-draft-card> (read-only with Cancel and Dismiss)', () => {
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

  it('renders read-only Draft · Not sent with exact recipient, project, body, Cancel and Dismiss only', async () => {
    const el = await mountCard(makeDraft());
    const root = el.shadowRoot!;
    expect(root.querySelector('[data-draft-heading]')?.textContent).toContain('Draft · Not sent');
    expect(root.querySelector('[data-draft-recipient]')?.textContent).toContain('Build');
    expect(root.querySelector('[data-draft-project]')?.textContent).toContain('Atlas');
    expect(root.querySelector('[data-draft-body]')?.textContent).toContain('The test passed');

    // Read-only card: only Cancel and Dismiss controls exist; no Send, Edit, Check status, or Compose.
    expect(root.querySelector('[data-draft-cancel]')).not.toBeNull();
    expect(root.querySelector('[data-draft-dismiss]')).not.toBeNull();
    expect(root.querySelector('[data-draft-send]')).toBeNull();
    expect(root.querySelector('[data-draft-edit]')).toBeNull();
    expect(root.querySelector('[data-draft-check-status]')).toBeNull();
    expect(root.querySelector('[data-draft-open-composer]')).toBeNull();

    expect(root.querySelector('[data-draft-live-polite]')?.textContent).toContain(
      'Draft to Build in Atlas. Not sent.'
    );
  });

  it('verifies visible and enabled controls across every draft state', async () => {
    const el = await mountCard(makeDraft());
    const root = el.shadowRoot!;

    // 1. draft (idle): Cancel enabled, Dismiss enabled
    expect(root.querySelector('[data-draft-cancel]')?.getAttribute('aria-disabled')).toBeNull();
    expect(root.querySelector('[data-draft-dismiss]')?.getAttribute('aria-disabled')).toBeNull();

    // 2. draft (cancel pending): Cancel aria-disabled="true" ("Canceling…"), Dismiss still enabled
    el.draft = makeDraft({
      pendingActions: {
        act_c: {
          actionId: 'act_c',
          action: 'cancel',
          revision: 1,
          expectedRequestId: '',
          sentAtMs: 1000,
        },
      },
    });
    await el.updateComplete;
    expect(root.querySelector('[data-draft-cancel]')?.getAttribute('aria-disabled')).toBe('true');
    expect(root.querySelector('[data-draft-cancel]')?.textContent).toContain('Canceling…');
    expect(root.querySelector('[data-draft-dismiss]')?.getAttribute('aria-disabled')).toBeNull();
    // Truthful copy: clicking Cancel does not announce "Canceled. Nothing sent." before terminal state.
    expect(root.querySelector('[data-draft-live-polite]')?.textContent).not.toContain('Canceled.');

    // 3. sending (with token): Cancel enabled, Dismiss enabled
    el.draft = makeDraft({ state: 'sending', token: 'tok_1', pendingActions: {} });
    await el.updateComplete;
    expect(root.querySelector('[data-draft-heading]')?.textContent).toContain('Sending…');
    expect(root.querySelector('[data-draft-cancel]')?.getAttribute('aria-disabled')).toBeNull();
    expect(root.querySelector('[data-draft-dismiss]')?.getAttribute('aria-disabled')).toBeNull();

    // 4. sending (without token): Cancel hidden, Dismiss enabled
    el.draft = makeDraft({ state: 'sending', token: '', pendingActions: {} });
    await el.updateComplete;
    expect(root.querySelector('[data-draft-cancel]')).toBeNull();
    expect(root.querySelector('[data-draft-dismiss]')?.getAttribute('aria-disabled')).toBeNull();

    // 5. delivery_unconfirmed: Dismiss enabled, no Cancel / no Check status
    el.draft = makeDraft({ state: 'delivery_unconfirmed', actions: ['dismiss'], token: '' });
    await el.updateComplete;
    expect(root.querySelector('[data-draft-heading]')?.textContent).toContain(
      'Delivery unconfirmed. It may or may not have been sent.'
    );
    expect(root.querySelector('[data-draft-live-alert]')?.textContent).toContain(
      'Delivery unconfirmed'
    );
    expect(root.querySelector('[data-draft-cancel]')).toBeNull();
    expect(root.querySelector('[data-draft-check-status]')).toBeNull();
    expect(root.querySelector('[data-draft-dismiss]')?.getAttribute('aria-disabled')).toBeNull();

    // 6. Terminal states: accepted, canceled (user / superseded / withdrawn), expired, failed, unavailable
    const terminalCases: Array<{ draft: VoiceDraftRecord; heading: string }> = [
      {
        draft: makeDraft({ state: 'accepted', actions: [], token: '' }),
        heading: 'Sent to Build · Atlas',
      },
      {
        draft: makeDraft({ state: 'canceled', cancelReason: 'user', actions: [], token: '' }),
        heading: 'Canceled · Not sent',
      },
      {
        draft: makeDraft({ state: 'canceled', cancelReason: 'superseded', actions: [], token: '' }),
        heading: 'Replaced by a newer draft · Not sent',
      },
      {
        draft: makeDraft({ state: 'canceled', cancelReason: 'withdrawn', actions: [], token: '' }),
        heading: 'Withdrawn · Not sent',
      },
      {
        draft: makeDraft({ state: 'expired', actions: [], token: '' }),
        heading: 'Expired · Not sent',
      },
      {
        draft: makeDraft({
          state: 'failed',
          failureCode: 'rate_limited',
          actions: [],
          token: '',
        }),
        heading: 'Not sent · Too many messages, try again shortly',
      },
      {
        draft: makeDraft({ state: 'unavailable', actions: [], token: '' }),
        heading: 'Not sent · This draft is no longer available',
      },
    ];

    for (const tc of terminalCases) {
      el.draft = tc.draft;
      await el.updateComplete;
      expect(root.querySelector('[data-draft-heading]')?.textContent).toContain(tc.heading);
      expect(root.querySelector('[data-draft-cancel]')).toBeNull();
      expect(root.querySelector('[data-draft-dismiss]')).toBeNull();
    }
  });

  it('never moves focus on Hub-initiated cancel/supersede/withdraw even when focus was inside the card', async () => {
    // 1. Focus outside the card -> Hub superseded -> external input keeps focus
    const externalInput = document.createElement('input');
    document.body.appendChild(externalInput);
    mounted.push(externalInput);
    externalInput.focus();

    const hubCard = await mountCard(makeDraft({ draftId: 'dr_hub_ext' }));
    hubCard.draft = makeDraft({
      draftId: 'dr_hub_ext',
      seq: 2,
      state: 'canceled',
      cancelReason: 'superseded',
      actions: [],
    });
    await hubCard.updateComplete;
    expect(document.activeElement).toBe(externalInput);

    // 2. Focus INSIDE the card (on Cancel) -> Hub superseded -> container must NOT receive focus
    const insideCard = await mountCard(makeDraft({ draftId: 'dr_hub_in' }));
    const cancelBtn =
      insideCard.shadowRoot!.querySelector<HTMLButtonElement>('[data-draft-cancel]')!;
    cancelBtn.focus();
    expect(insideCard.shadowRoot!.activeElement).toBe(cancelBtn);

    insideCard.draft = makeDraft({
      draftId: 'dr_hub_in',
      seq: 2,
      state: 'canceled',
      cancelReason: 'superseded',
      actions: [],
    });
    await insideCard.updateComplete;
    expect(insideCard.shadowRoot!.activeElement).not.toBe(
      insideCard.shadowRoot!.querySelector('[data-draft-container]')
    );

    // 3. Focus INSIDE the card -> Hub withdrawn -> container must NOT receive focus
    const withdrawnCard = await mountCard(makeDraft({ draftId: 'dr_hub_wd' }));
    const dismissBtn =
      withdrawnCard.shadowRoot!.querySelector<HTMLButtonElement>('[data-draft-dismiss]')!;
    dismissBtn.focus();

    withdrawnCard.draft = makeDraft({
      draftId: 'dr_hub_wd',
      seq: 2,
      state: 'canceled',
      cancelReason: 'withdrawn',
      actions: [],
    });
    await withdrawnCard.updateComplete;
    expect(withdrawnCard.shadowRoot!.activeElement).not.toBe(
      withdrawnCard.shadowRoot!.querySelector('[data-draft-container]')
    );

    // 4. User-initiated Cancel with focus inside card -> moves focus to card container (never mic)
    const userCard = await mountCard(makeDraft({ draftId: 'dr_user_can' }));
    const userCancelBtn =
      userCard.shadowRoot!.querySelector<HTMLButtonElement>('[data-draft-cancel]')!;
    userCancelBtn.focus();
    userCancelBtn.click();
    userCard.draft = makeDraft({
      draftId: 'dr_user_can',
      seq: 2,
      state: 'canceled',
      cancelReason: 'user',
      actions: [],
    });
    await userCard.updateComplete;
    expect(userCard.shadowRoot!.activeElement).toBe(
      userCard.shadowRoot!.querySelector('[data-draft-container]')
    );
  });

  it('resets userInitiatedCancel after a cancel rejection so a later Hub supersede does not move focus', async () => {
    const card = await mountCard(makeDraft({ draftId: 'dr_rej_then_sup' }));
    const cancelBtn = card.shadowRoot!.querySelector<HTMLButtonElement>('[data-draft-cancel]')!;
    cancelBtn.focus();
    cancelBtn.click();

    // Cancel rejected -> focus moves to inline rejection, userInitiatedCancel cleared
    card.draft = makeDraft({
      draftId: 'dr_rej_then_sup',
      seq: 2,
      inlineRejection: 'That action no longer applies: draft was updated',
    });
    await card.updateComplete;
    expect(card.shadowRoot!.activeElement).toBe(
      card.shadowRoot!.querySelector('[data-draft-rejection]')
    );

    // Subsequent Hub-initiated supersede must NOT move focus to container
    card.draft = makeDraft({
      draftId: 'dr_rej_then_sup',
      seq: 3,
      state: 'canceled',
      cancelReason: 'superseded',
      actions: [],
    });
    await card.updateComplete;
    expect(card.shadowRoot!.activeElement).not.toBe(
      card.shadowRoot!.querySelector('[data-draft-container]')
    );
  });
});

describe('VoiceController draft capability negotiation, cancel/dismiss, and reconnect', () => {
  afterEach(() => {
    resetVoiceEventsStateForTests();
    vi.restoreAllMocks();
    vi.useRealTimers();
  });

  function createController(): { controller: VoiceController; sockets: MockDraftSocket[] } {
    const sockets: MockDraftSocket[] = [];
    const audio: VoiceAudioEngine = {
      acquireMicrophone: vi.fn().mockRejectedValue(new Error('not used')),
      startCapture: vi.fn().mockRejectedValue(new Error('not used')),
      enqueuePlaybackFrame: vi.fn().mockResolvedValue(undefined),
      flushPlayback: vi.fn(),
      dispose: vi.fn(),
    };
    const controller = new VoiceController({
      audioEngine: audio,
      autoTurnsEnabled: () => false,
      wsOptions: {
        url: 'ws://localhost/api/v1/voice/ws',
        wsFactory: () => {
          const s = new MockDraftSocket();
          sockets.push(s);
          return s as unknown as WebSocket;
        },
      },
    });
    return { controller, sockets };
  }

  function makeDraftMsg(overrides: Partial<DraftUpdateMessage> = {}): DraftUpdateMessage {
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
      actions: ['cancel', 'dismiss'],
      token: 'tok_1',
      request_id: 'req_1',
      ...overrides,
    };
  }

  it('requests draft capability in session.hello, rejects draft.update if ungranted, and emits only cancel/dismiss', async () => {
    const { controller: c1, sockets: s1 } = createController();
    const p1 = c1.connect();
    s1[0].handshake({ draft: false });
    await p1;

    const hello = JSON.parse(s1[0].sent[0]) as { capabilities?: string[] };
    expect(hello.capabilities).toContain('draft');
    expect(c1.getState().draftGranted).toBe(false);

    s1[0].receive(makeDraftMsg());
    expect(c1.getState().error?.kind).toBe('protocol');
    expect(c1.getState().drafts).toHaveLength(0);
    c1.destroyForTests();

    const { controller: c2, sockets: s2 } = createController();
    const p2 = c2.connect();
    s2[0].handshake({ draft: true });
    await p2;
    expect(c2.getState().draftGranted).toBe(true);

    s2[0].receive(makeDraftMsg({ draft_id: 'dr_10' }));
    const act = c2.cancelDraft('dr_10');
    expect(act).not.toBeNull();
    // Duplicate cancel while pending is suppressed
    expect(c2.cancelDraft('dr_10')).toBeNull();

    // Dismiss while cancel is pending succeeds immediately and emits dismiss
    c2.dismissDraft('dr_10');
    const sentActions = s2[0].sent
      .slice(1)
      .map((raw) => JSON.parse(raw) as { type: string; action: string });
    expect(sentActions.map((a) => a.action)).toEqual(['cancel', 'dismiss']);
    expect(c2.getState().drafts[0].dismissed).toBe(true);
    c2.destroyForTests();
  });

  it('preserves labels/body across reconnect snapshot with empty fields and times out hung cancel', async () => {
    vi.useFakeTimers();
    const { controller, sockets } = createController();
    const p = controller.connect();
    sockets[0].handshake({ draft: true });
    await p;

    sockets[0].receive(
      makeDraftMsg({
        draft_id: 'dr_rec',
        seq: 1,
        state: 'sending',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'Deploy branch v2',
      })
    );
    sockets[0].drop();
    expect(controller.getState().drafts[0].state).toBe('delivery_unconfirmed');

    const p2 = controller.connect();
    sockets[1].handshake({ draft: true });
    await p2;
    sockets[1].receive(
      makeDraftMsg({
        draft_id: 'dr_rec',
        seq: 2,
        state: 'delivery_unconfirmed',
        recipient_label: '',
        project_label: '',
        body: '',
        token: '',
        actions: ['dismiss'],
      })
    );
    expect(controller.getState().drafts[0].recipientLabel).toBe('Build');
    expect(controller.getState().drafts[0].projectLabel).toBe('Atlas');
    expect(controller.getState().drafts[0].body).toBe('Deploy branch v2');

    // Hung cancel times out cleanly and re-enables retry
    sockets[1].receive(makeDraftMsg({ draft_id: 'dr_to', seq: 1, state: 'draft' }));
    const act = controller.cancelDraft('dr_to');
    expect(act).not.toBeNull();
    vi.advanceTimersByTime(PENDING_ACTION_TIMEOUT_MS + 10);
    const d = controller.getState().drafts.find((x) => x.draftId === 'dr_to')!;
    expect(Object.keys(d.pendingActions)).toHaveLength(0);
    expect(d.inlineRejection).toContain('No response received');

    controller.destroyForTests();
  });
});
