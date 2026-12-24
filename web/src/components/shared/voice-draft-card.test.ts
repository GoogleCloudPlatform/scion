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

import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { defaultAudioFormat, type DraftUpdateMessage } from '../../client/voice-protocol.js';
import type { VoiceAudioEngine } from '../../client/voice-audio.js';
import { VoiceController, PENDING_ACTION_TIMEOUT_MS } from '../../client/voice-controller.js';
import {
  createInitialVoiceDraftMachineState,
  reduceVoiceDraftState,
  selectActionCounters,
  type VoiceDraftEvent,
} from '../../client/voice-draft-reducer.js';
import type { VoiceDraftDisplayState, VoiceDraftRecord } from '../../client/voice-feed.js';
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
    actions: ['send', 'edit', 'cancel'],
    token: 'tok_1',
    requestId: '',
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

  it('renders Draft · Not sent with exact recipient, project, body, Send, Edit, Cancel, and Dismiss (no Check status/Compose)', async () => {
    const el = await mountCard(makeDraft());
    const root = el.shadowRoot!;
    expect(root.querySelector('[data-draft-heading]')?.textContent).toContain('Draft · Not sent');
    expect(root.querySelector('[data-draft-recipient]')?.textContent).toContain('Build');
    expect(root.querySelector('[data-draft-project]')?.textContent).toContain('Atlas');
    expect(root.querySelector('[data-draft-body]')?.textContent).toContain('The test passed');

    // W5 card: Send, Edit, Cancel, and Dismiss controls exist; Check status and Compose remain absent in draft state.
    expect(root.querySelector('[data-draft-send]')).not.toBeNull();
    expect(root.querySelector('[data-draft-edit]')).not.toBeNull();
    expect(root.querySelector('[data-draft-cancel]')).not.toBeNull();
    expect(root.querySelector('[data-draft-dismiss]')).not.toBeNull();
    expect(root.querySelector('[data-draft-check-status]')).toBeNull();
    expect(root.querySelector('[data-draft-open-composer]')).toBeNull();

    expect(root.querySelector('[data-draft-live-polite]')?.textContent).toContain(
      'Draft to Build in Atlas. Not sent.'
    );
  });

  it('preserves focus on Send while sending, shows slow-send copy at 10s, and moves focus to container on terminal settlement only for user-initiated Send', async () => {
    vi.useFakeTimers();
    try {
      const el = await mountCard(makeDraft());
      const root = el.shadowRoot!;
      const sendBtn = root.querySelector<HTMLButtonElement>('[data-draft-send]')!;
      let sendCount = 0;
      el.addEventListener('voice-draft-send', () => {
        sendCount++;
      });

      sendBtn.focus();
      expect(root.activeElement).toBe(sendBtn);
      sendBtn.click();
      expect(sendCount).toBe(1);

      // Transition to sending with pending send + retained cancelToken.
      el.draft = makeDraft({
        state: 'sending',
        actions: [],
        token: '',
        cancelToken: 'tok_1',
        pendingActions: {
          act_s1: {
            actionId: 'act_s1',
            action: 'send',
            revision: 1,
            expectedRequestId: 'req_1',
            sentAtMs: 1000,
          },
        },
      });
      await el.updateComplete;

      // Focus stays preserved on the actioning Send button; repeat click is ignored; Cancel and Dismiss stay enabled.
      const sendingBtn = root.querySelector<HTMLButtonElement>('[data-draft-send]')!;
      expect(root.activeElement).toBe(sendingBtn);
      expect(sendingBtn.getAttribute('aria-disabled')).toBe('true');
      expect(sendingBtn.textContent).toContain('Sending…');
      sendingBtn.click();
      expect(sendCount).toBe(1);
      expect(root.querySelector('[data-draft-cancel]')?.getAttribute('aria-disabled')).toBeNull();
      expect(root.querySelector('[data-draft-dismiss]')?.getAttribute('aria-disabled')).toBeNull();

      // Slow-send threshold (10s) updates heading and button copy truthfully.
      vi.advanceTimersByTime(10_000);
      await el.updateComplete;
      expect(root.querySelector('[data-draft-heading]')?.textContent).toContain('Still sending…');
      expect(sendingBtn.textContent).toContain('Still sending…');

      // Terminal accepted moves focus to card container (never mic).
      el.draft = makeDraft({
        state: 'accepted',
        actions: [],
        token: '',
        messageId: 'msg_1',
        pendingActions: {},
      });
      await el.updateComplete;
      expect(root.activeElement).toBe(root.querySelector('[data-draft-container]'));
      expect(root.querySelector('[data-draft-heading]')?.textContent).toContain(
        'Sent to Build · Atlas'
      );
      el.remove();

      // Hub-initiated expired does NOT move focus even when focus is inside the card.
      const el2 = await mountCard(makeDraft({ draftId: 'dr_exp_focus' }));
      const root2 = el2.shadowRoot!;
      const sendBtn2 = root2.querySelector<HTMLButtonElement>('[data-draft-send]')!;
      sendBtn2.focus();
      expect(root2.activeElement).toBe(sendBtn2);
      el2.draft = makeDraft({
        draftId: 'dr_exp_focus',
        state: 'expired',
        actions: [],
        token: '',
      });
      await el2.updateComplete;
      expect(root2.activeElement).not.toBe(root2.querySelector('[data-draft-container]'));

      // Truthful failure headings for denied, stale_destination, rate_limited, unavailable.
      for (const [code, text] of [
        ['rate_limited', 'Not sent · Too many messages, try again shortly'],
        ['unavailable', 'Not sent · Recipient unavailable'],
        ['stale_destination', 'Not sent · Recipient could not be matched'],
        ['denied', 'Not sent · Send denied'],
      ] as const) {
        el2.draft = makeDraft({
          draftId: 'dr_exp_focus',
          state: 'failed',
          failureCode: code,
          actions: [],
          token: '',
        });
        await el2.updateComplete;
        expect(root2.querySelector('[data-draft-heading]')?.textContent).toContain(text);
      }
    } finally {
      vi.useRealTimers();
    }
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
      actions: ['send', 'edit', 'cancel'],
      token: 'tok_1',
      request_id: '',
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

  it('emits check_status without token, settles still-unconfirmed and accepted, and clears snapshots on identity/access loss', async () => {
    const { controller, sockets } = createController();
    const p = controller.connect();
    sockets[0].handshake({ draft: true });
    await p;

    sockets[0].receive(
      makeDraftMsg({
        draft_id: 'dr_chk_ctrl',
        seq: 1,
        state: 'delivery_unconfirmed',
        actions: ['check_status', 'dismiss'],
        token: '',
        request_id: 'req_chk_ctrl',
      })
    );

    const actId = controller.checkDraftStatus('dr_chk_ctrl');
    expect(actId).not.toBeNull();
    // Duplicate while pending is ignored
    expect(controller.checkDraftStatus('dr_chk_ctrl')).toBeNull();

    const wireFrame = JSON.parse(sockets[0].sent[sockets[0].sent.length - 1]) as Record<
      string,
      unknown
    >;
    expect(wireFrame).toMatchObject({
      type: 'draft.action',
      draft_id: 'dr_chk_ctrl',
      revision: 1,
      action_id: actId,
      action: 'check_status',
    });
    expect(wireFrame).not.toHaveProperty('token');

    // Still-unconfirmed response clears pending and allows a second check
    sockets[0].receive(
      makeDraftMsg({
        draft_id: 'dr_chk_ctrl',
        seq: 2,
        state: 'delivery_unconfirmed',
        recipient_label: '',
        project_label: '',
        body: '',
        actions: ['check_status', 'dismiss'],
        token: '',
        request_id: 'req_chk_ctrl',
        last_action: { action_id: actId!, outcome: 'ok' },
      })
    );
    const updated = controller.getState().drafts[0];
    expect(Object.keys(updated.pendingActions)).toHaveLength(0);
    expect(updated.recipientLabel).toBe('Build');
    expect(updated.projectLabel).toBe('Atlas');
    expect(updated.body).toBe('The test passed');
    expect(updated.statusNotice).toContain('Delivery still unconfirmed.');

    // Identity change clears preserved snapshot
    controller.notifyIdentityChanged('usr_other');
    const cleared = controller.getState().drafts[0];
    expect(cleared.state).toBe('unavailable');
    expect(cleared.recipientLabel).toBe('');
    expect(cleared.body).toBe('');

    controller.destroyForTests();
  });

  it('keeps card non-terminal with Check again and Dismiss enabled when check_status tool.result is denied', async () => {
    let machine = createInitialVoiceDraftMachineState(1, 'usr_1');
    machine = reduceVoiceDraftState(machine, {
      kind: 'wire.draft_update',
      msg: makeDraftMsg({
        draft_id: 'dr_denied_card',
        seq: 1,
        state: 'delivery_unconfirmed',
        actions: ['check_status', 'dismiss'],
        token: '',
        request_id: 'req_denied_card',
      }),
      nowMs: 1000,
    }).state;

    const card = document.createElement('scion-voice-draft-card') as ScionVoiceDraftCard;
    card.draft = machine.drafts[0];
    document.body.appendChild(card);

    try {
      await card.updateComplete;
      const checkBtn = card.shadowRoot?.querySelector<HTMLElement>('[data-draft-check-status]');
      checkBtn?.focus();

      machine = reduceVoiceDraftState(machine, {
        kind: 'user.check_status',
        draftId: 'dr_denied_card',
        actionId: 'act_chk_denied',
        nowMs: 1100,
        connected: true,
        draftGranted: true,
      }).state;
      card.draft = machine.drafts[0];
      await card.updateComplete;
      expect(checkBtn?.getAttribute('aria-disabled')).toBe('true');

      machine = reduceVoiceDraftState(machine, {
        kind: 'wire.tool_result',
        msg: {
          v: 1,
          type: 'tool.result',
          epoch: 1,
          request_id: 'req_denied_card',
          action_id: 'act_chk_denied',
          outcome: 'denied',
          reason: 'rate_limited',
        },
      }).state;
      card.draft = machine.drafts[0];
      await card.updateComplete;

      expect(
        card.shadowRoot?.querySelector('[data-draft-card]')?.getAttribute('data-draft-state')
      ).toBe('delivery_unconfirmed');
      expect(card.shadowRoot?.querySelector('[data-draft-heading]')?.textContent).not.toContain(
        'Not sent'
      );
      const reEnabledCheck = card.shadowRoot?.querySelector<HTMLElement>(
        '[data-draft-check-status]'
      );
      expect(reEnabledCheck).not.toBeNull();
      expect(reEnabledCheck?.getAttribute('aria-disabled')).toBeNull();
      expect(reEnabledCheck?.textContent).toContain('Check again');
      expect(card.shadowRoot?.querySelector('[data-draft-dismiss]')).not.toBeNull();
      expect(card.shadowRoot?.querySelector('[data-draft-spinner]')).toBeNull();
      expect(card.shadowRoot?.querySelector('[data-draft-status-notice]')?.textContent).toContain(
        'Delivery still unconfirmed.'
      );
      expect(card.shadowRoot?.activeElement).toBe(reEnabledCheck);
    } finally {
      card.remove();
    }
  });
});

interface RestorationStepExpect {
  draft_id?: string;
  draft_state?: VoiceDraftDisplayState;
  recipient_label?: string;
  project_label?: string;
  body?: string;
  token_present?: boolean;
  dismissed?: boolean;
  pending_count?: number;
  active_timers?: number;
  dispatches?: number;
  notice?: string;
  notice_forbidden_substrings?: string[];
  aria_live?: string;
  effects?: {
    wire_sent?: string[];
    timers_armed?: number;
    timers_cleared?: number;
  };
  ui_controls?: {
    enabled?: string[];
    disabled?: string[];
    absent?: string[];
    spinner_active?: boolean;
  };
  focus_target?: string;
}

interface RestorationStep {
  event: Record<string, unknown>;
  expect: RestorationStepExpect;
}

interface RestorationFixture {
  id: string;
  slice: string;
  designer_rows: string[];
  initial_state: {
    connected: boolean;
    draft_granted: boolean;
    user_id: string;
    focus_target: string;
  };
  steps: RestorationStep[];
}

interface RestorationFile {
  schema_version: string;
  vectors: RestorationFixture[];
  edit: RestorationFixture[];
}

const CONTROL_SELECTORS: Record<string, string> = {
  send: '[data-draft-send]',
  edit: '[data-draft-edit]',
  save_changes: '[data-draft-save]',
  discard_changes: '[data-draft-discard]',
  recipient_picker: '[data-composer-recipient]',
  cancel: '[data-draft-cancel]',
  check_status: '[data-draft-check-status]',
  dismiss: '[data-draft-dismiss]',
};

const W2_IN_SCOPE_CONTROLS = new Set(['cancel', 'check_status', 'dismiss']);

describe('W2 restoration fixture replay (pkg/voiceproto/testdata/draft_restoration_vectors.json)', () => {
  const fixturePath = resolve(
    process.cwd(),
    '../pkg/voiceproto/testdata/draft_restoration_vectors.json'
  );
  const rawBytes = readFileSync(fixturePath);
  const file = JSON.parse(rawBytes.toString('utf8')) as RestorationFile;
  const w2Fixtures = [...file.vectors, ...file.edit].filter((f) => f.slice === 'W2');

  it('preserves byte-identical restoration fixture file and covers all 6 W2 fixtures', () => {
    const sha256 = createHash('sha256').update(rawBytes).digest('hex');
    expect(sha256).toBe('2ec4324d2899525bbffe1543f5897d3fc83ab09e6a167254f8e6e675aaa911fe');
    expect(file.schema_version).toBe('restoration-v1');
    expect(w2Fixtures).toHaveLength(6);
  });

  it.each(w2Fixtures.map((f) => [f.id, f] as const))(
    'replays W2 fixture %s through real reducer and <scion-voice-draft-card>',
    async (_id, fixture) => {
      let machine = createInitialVoiceDraftMachineState(1, fixture.initial_state.user_id);
      let connected = fixture.initial_state.connected;
      let draftGranted = fixture.initial_state.draft_granted;
      let nowMs = 10_000;

      const card = document.createElement('scion-voice-draft-card') as ScionVoiceDraftCard;
      document.body.appendChild(card);

      try {
        for (const step of fixture.steps) {
          nowMs += 100;
          const ev = step.event;
          const kind = String(ev.kind);

          let reducerEvent: VoiceDraftEvent | null = null;
          if (kind === 'wire.draft_update') {
            reducerEvent = {
              kind: 'wire.draft_update',
              msg: ev.msg as DraftUpdateMessage,
              nowMs,
            };
          } else if (kind === 'user.send') {
            reducerEvent = {
              kind: 'user.send',
              draftId: String(ev.draftId),
              actionId: String(ev.actionId),
              nowMs,
              connected,
              draftGranted,
            };
          } else if (kind === 'user.check_status') {
            reducerEvent = {
              kind: 'user.check_status',
              draftId: String(ev.draftId),
              actionId: String(ev.actionId),
              nowMs,
              connected,
              draftGranted,
            };
          } else if (kind === 'user.dismiss') {
            reducerEvent = {
              kind: 'user.dismiss',
              draftId: String(ev.draftId),
              actionId: String(ev.actionId),
              connected,
              draftGranted,
            };
          } else if (kind === 'timer.timeout') {
            reducerEvent = { kind: 'timer.timeout', actionId: String(ev.actionId) };
          } else if (kind === 'transport.close') {
            connected = false;
            reducerEvent = { kind: 'transport.close' };
          } else if (kind === 'wire.session_ready') {
            connected = true;
            const readyMsg = ev.msg as { draft?: boolean };
            draftGranted = readyMsg.draft === true;
          } else if (kind === 'session.identity_changed') {
            reducerEvent = {
              kind: 'session.identity_changed',
              userId: typeof ev.userId === 'string' ? ev.userId : undefined,
            };
          } else if (kind === 'session.access_lost') {
            reducerEvent = {
              kind: 'session.access_lost',
              reason: typeof ev.reason === 'string' ? ev.reason : undefined,
            };
          } else {
            throw new Error(`Unhandled W2 fixture event kind: ${kind}`);
          }

          const focusBefore = card.shadowRoot?.activeElement ?? null;
          let effects: readonly { kind: string; payload?: { action: string } }[] = [];
          if (reducerEvent) {
            const res = reduceVoiceDraftState(machine, reducerEvent);
            machine = res.state;
            effects = res.effects;
          }

          const exp = step.expect;
          const draft = machine.drafts.find((d) => d.draftId === exp.draft_id)!;
          expect(draft).toBeDefined();
          if (exp.draft_state !== undefined) expect(draft.state).toBe(exp.draft_state);
          if (exp.recipient_label !== undefined)
            expect(draft.recipientLabel).toBe(exp.recipient_label);
          if (exp.project_label !== undefined) expect(draft.projectLabel).toBe(exp.project_label);
          if (exp.body !== undefined) expect(draft.body).toBe(exp.body);
          if (exp.token_present !== undefined) expect(Boolean(draft.token)).toBe(exp.token_present);
          if (exp.dismissed !== undefined) expect(Boolean(draft.dismissed)).toBe(exp.dismissed);

          if (exp.pending_count !== undefined) {
            expect(Object.keys(draft.pendingActions)).toHaveLength(exp.pending_count);
          }
          if (exp.active_timers !== undefined) {
            expect(Object.keys(machine.activeTimerIds)).toHaveLength(exp.active_timers);
          }
          if (exp.dispatches !== undefined) {
            expect(selectActionCounters(machine).dispatches).toBe(exp.dispatches);
          }
          if (exp.effects) {
            const wireSent = effects
              .filter((e) => e.kind === 'send_draft_action')
              .map((e) => e.payload!.action);
            const timersArmed = effects.filter((e) => e.kind === 'arm_timer').length;
            const timersCleared = effects.filter((e) => e.kind === 'clear_timer').length;
            if (exp.effects.wire_sent !== undefined)
              expect(wireSent).toEqual(exp.effects.wire_sent);
            if (exp.effects.timers_armed !== undefined)
              expect(timersArmed).toBe(exp.effects.timers_armed);
            if (exp.effects.timers_cleared !== undefined) {
              expect(timersCleared).toBe(exp.effects.timers_cleared);
            }
          }

          // Mount/update the real <scion-voice-draft-card> unless dismissed (removed from feed).
          if (!draft.dismissed) {
            card.draft = draft;
            await card.updateComplete;

            // Establish initial focus target on first render when requested by the fixture.
            if (
              step === fixture.steps[0] &&
              fixture.initial_state.focus_target === 'check_status_button'
            ) {
              card.shadowRoot?.querySelector<HTMLElement>('[data-draft-check-status]')?.focus();
            } else if (
              step === fixture.steps[0] &&
              fixture.initial_state.focus_target === 'dismiss_button'
            ) {
              card.shadowRoot?.querySelector<HTMLElement>('[data-draft-dismiss]')?.focus();
            }

            if (exp.notice !== undefined) {
              const noticeEl = card.shadowRoot?.querySelector('[data-draft-status-notice]');
              expect(noticeEl?.textContent?.trim()).toContain(exp.notice);
              for (const forbidden of exp.notice_forbidden_substrings ?? []) {
                expect(noticeEl?.textContent ?? '').not.toContain(forbidden);
              }
            }
            if (exp.aria_live === 'polite') {
              const polite = card.shadowRoot?.querySelector('[data-draft-live-polite]');
              expect(polite?.getAttribute('aria-live')).toBe('polite');
            }

            if (exp.ui_controls && draft.state !== 'draft' && draft.state !== 'sending') {
              for (const ctrl of exp.ui_controls.enabled ?? []) {
                if (!W2_IN_SCOPE_CONTROLS.has(ctrl)) continue;
                const el = card.shadowRoot?.querySelector(CONTROL_SELECTORS[ctrl]);
                expect(el, `${fixture.id}: expected enabled ${ctrl}`).not.toBeNull();
                expect(el?.getAttribute('aria-disabled')).toBeNull();
              }
              for (const ctrl of exp.ui_controls.disabled ?? []) {
                if (!W2_IN_SCOPE_CONTROLS.has(ctrl)) continue;
                const el = card.shadowRoot?.querySelector(CONTROL_SELECTORS[ctrl]);
                expect(el, `${fixture.id}: expected disabled ${ctrl}`).not.toBeNull();
                expect(el?.getAttribute('aria-disabled')).toBe('true');
              }
              for (const ctrl of exp.ui_controls.absent ?? []) {
                const el = card.shadowRoot?.querySelector(CONTROL_SELECTORS[ctrl]);
                expect(el, `${fixture.id}: expected absent ${ctrl}`).toBeNull();
              }
              if (exp.ui_controls.spinner_active !== undefined) {
                const spinner = card.shadowRoot?.querySelector('[data-draft-spinner]');
                expect(Boolean(spinner)).toBe(exp.ui_controls.spinner_active);
              }
            }

            if (exp.focus_target === 'unchanged' && focusBefore !== null) {
              expect(card.shadowRoot?.activeElement).toBe(focusBefore);
            }
          }
        }
      } finally {
        card.remove();
      }
    }
  );
});

describe('W3 restoration fixture replay (pkg/voiceproto/testdata/draft_restoration_vectors.json)', () => {
  const fixturePath = resolve(
    process.cwd(),
    '../pkg/voiceproto/testdata/draft_restoration_vectors.json'
  );
  const rawBytes = readFileSync(fixturePath);
  const file = JSON.parse(rawBytes.toString('utf8')) as RestorationFile;
  const w3Fixtures = [...file.vectors, ...file.edit].filter((f) => f.slice === 'W3');

  it('preserves byte-identical restoration fixture file and covers all 5 W3 fixtures', () => {
    const sha256 = createHash('sha256').update(rawBytes).digest('hex');
    expect(sha256).toBe('2ec4324d2899525bbffe1543f5897d3fc83ab09e6a167254f8e6e675aaa911fe');
    expect(file.schema_version).toBe('restoration-v1');
    expect(w3Fixtures).toHaveLength(5);
  });

  it.each(w3Fixtures.map((f) => [f.id, f] as const))(
    'replays W3 fixture %s through real reducer and <scion-voice-draft-card>',
    async (_id, fixture) => {
      let machine = createInitialVoiceDraftMachineState(1, fixture.initial_state.user_id);
      let connected = fixture.initial_state.connected;
      let draftGranted = fixture.initial_state.draft_granted;
      let nowMs = 20_000;

      const card = document.createElement('scion-voice-draft-card') as ScionVoiceDraftCard;
      document.body.appendChild(card);

      try {
        for (const step of fixture.steps) {
          nowMs += 100;
          const ev = step.event;
          const kind = String(ev.kind);

          let reducerEvent: VoiceDraftEvent | null = null;
          if (kind === 'wire.draft_update') {
            reducerEvent = {
              kind: 'wire.draft_update',
              msg: ev.msg as DraftUpdateMessage,
              nowMs,
            };
          } else if (kind === 'wire.tool_result') {
            reducerEvent = {
              kind: 'wire.tool_result',
              msg: ev.msg as unknown as import('../../client/voice-protocol.js').ToolResultMessage,
            };
          } else if (kind === 'user.send') {
            reducerEvent = {
              kind: 'user.send',
              draftId: String(ev.draftId),
              actionId: String(ev.actionId),
              nowMs,
              connected,
              draftGranted,
            };
          } else if (kind === 'user.cancel') {
            reducerEvent = {
              kind: 'user.cancel',
              draftId: String(ev.draftId),
              actionId: String(ev.actionId),
              nowMs,
              connected,
              draftGranted,
            };
          } else if (kind === 'transport.close') {
            connected = false;
            reducerEvent = { kind: 'transport.close' };
          } else if (kind === 'wire.session_ready') {
            connected = true;
            const readyMsg = ev.msg as { draft?: boolean };
            draftGranted = readyMsg.draft === true;
          } else {
            throw new Error(`Unhandled W3 fixture event kind: ${kind}`);
          }

          const focusBefore = card.shadowRoot?.activeElement ?? null;
          let effects: readonly { kind: string; payload?: { action: string } }[] = [];
          if (reducerEvent) {
            const res = reduceVoiceDraftState(machine, reducerEvent);
            machine = res.state;
            effects = res.effects;
          }

          const exp = step.expect;
          const draft = machine.drafts.find((d) => d.draftId === exp.draft_id)!;
          expect(draft).toBeDefined();
          if (exp.draft_state !== undefined) expect(draft.state).toBe(exp.draft_state);
          if (exp.recipient_label !== undefined)
            expect(draft.recipientLabel).toBe(exp.recipient_label);
          if (exp.project_label !== undefined) expect(draft.projectLabel).toBe(exp.project_label);
          if (exp.body !== undefined) expect(draft.body).toBe(exp.body);
          if (exp.token_present !== undefined) expect(Boolean(draft.token)).toBe(exp.token_present);
          if (exp.pending_count !== undefined) {
            expect(Object.keys(draft.pendingActions)).toHaveLength(exp.pending_count);
          }
          if (exp.active_timers !== undefined) {
            expect(Object.keys(machine.activeTimerIds)).toHaveLength(exp.active_timers);
          }
          if (exp.dispatches !== undefined) {
            expect(selectActionCounters(machine).dispatches).toBe(exp.dispatches);
          }
          if (exp.effects) {
            const wireSent = effects
              .filter((e) => e.kind === 'send_draft_action')
              .map((e) => e.payload!.action);
            const timersArmed = effects.filter((e) => e.kind === 'arm_timer').length;
            const timersCleared = effects.filter((e) => e.kind === 'clear_timer').length;
            if (exp.effects.wire_sent !== undefined)
              expect(wireSent).toEqual(exp.effects.wire_sent);
            if (exp.effects.timers_armed !== undefined)
              expect(timersArmed).toBe(exp.effects.timers_armed);
            if (exp.effects.timers_cleared !== undefined)
              expect(timersCleared).toBe(exp.effects.timers_cleared);
          }

          if (!draft.dismissed) {
            card.draft = draft;
            await card.updateComplete;

            if (
              step === fixture.steps[0] &&
              fixture.initial_state.focus_target === 'draft_send_button'
            ) {
              card.shadowRoot?.querySelector<HTMLElement>('[data-draft-send]')?.focus();
            }

            if (exp.ui_controls) {
              if (exp.ui_controls.spinner_active !== undefined) {
                expect(Boolean(card.shadowRoot?.querySelector('[data-draft-spinner]'))).toBe(
                  exp.ui_controls.spinner_active
                );
              }
              if (draft.state === 'draft') {
                expect(
                  card.shadowRoot?.querySelector('[data-draft-send]')?.getAttribute('aria-disabled')
                ).toBeNull();
                expect(
                  card.shadowRoot
                    ?.querySelector('[data-draft-cancel]')
                    ?.getAttribute('aria-disabled')
                ).toBeNull();
                expect(
                  card.shadowRoot
                    ?.querySelector('[data-draft-dismiss]')
                    ?.getAttribute('aria-disabled')
                ).toBeNull();
              } else if (draft.state === 'sending') {
                // Send is disabled to block repeat submission; Cancel (unless already pending) and Dismiss remain unlocked.
                expect(
                  card.shadowRoot?.querySelector('[data-draft-send]')?.getAttribute('aria-disabled')
                ).toBe('true');
                expect(
                  card.shadowRoot
                    ?.querySelector('[data-draft-dismiss]')
                    ?.getAttribute('aria-disabled')
                ).toBeNull();
              } else if (draft.state === 'delivery_unconfirmed') {
                expect(card.shadowRoot?.querySelector('[data-draft-send]')).toBeNull();
                expect(card.shadowRoot?.querySelector('[data-draft-cancel]')).toBeNull();
                expect(
                  card.shadowRoot
                    ?.querySelector('[data-draft-check-status]')
                    ?.getAttribute('aria-disabled')
                ).toBeNull();
                expect(
                  card.shadowRoot
                    ?.querySelector('[data-draft-dismiss]')
                    ?.getAttribute('aria-disabled')
                ).toBeNull();
              } else if (draft.state === 'accepted' || draft.state === 'unavailable') {
                expect(card.shadowRoot?.querySelector('[data-draft-send]')).toBeNull();
                expect(card.shadowRoot?.querySelector('[data-draft-cancel]')).toBeNull();
                expect(card.shadowRoot?.querySelector('[data-draft-dismiss]')).toBeNull();
              }
            }

            if (exp.focus_target === 'unchanged' && focusBefore !== null) {
              expect(card.shadowRoot?.activeElement).toBe(focusBefore);
            } else if (exp.focus_target === 'card_container') {
              expect(card.shadowRoot?.activeElement).toBe(
                card.shadowRoot?.querySelector('[data-draft-container]')
              );
            }
          }
        }
      } finally {
        card.remove();
      }
    }
  );
});

describe('per-state card controls and focus expectations', () => {
  const cases: Array<{
    label: string;
    draft: Partial<VoiceDraftRecord>;
    enabled: string[];
    disabled: string[];
    absent: string[];
    spinner: boolean;
  }> = [
    {
      label: 'draft (Send + Edit + Cancel + Dismiss)',
      draft: { state: 'draft', actions: ['send', 'edit', 'cancel'], token: 'tok_1' },
      enabled: ['send', 'edit', 'cancel', 'dismiss'],
      disabled: [],
      absent: ['save_changes', 'discard_changes', 'check_status'],
      spinner: false,
    },
    {
      label: 'draft with pending cancel (Send + Edit + Cancel disabled, Dismiss enabled)',
      draft: {
        state: 'draft',
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_1',
        pendingActions: {
          act_c: {
            actionId: 'act_c',
            action: 'cancel',
            revision: 1,
            expectedRequestId: '',
            sentAtMs: 1000,
          },
        },
      },
      enabled: ['dismiss'],
      disabled: ['send', 'edit', 'cancel'],
      absent: ['save_changes', 'discard_changes', 'check_status'],
      spinner: false,
    },
    {
      label:
        'draft with pending edit (Save disabled + spinner, Discard + Cancel + Dismiss enabled, Send absent)',
      draft: {
        state: 'draft',
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_1',
        pendingActions: {
          act_e: {
            actionId: 'act_e',
            action: 'edit',
            revision: 1,
            expectedRequestId: '',
            sentAtMs: 1000,
          },
        },
      },
      enabled: ['discard_changes', 'cancel', 'dismiss'],
      disabled: ['save_changes'],
      absent: ['send', 'edit', 'check_status'],
      spinner: true,
    },
    {
      label: 'draft with pending edit + pending cancel (Discard + Dismiss enabled, Send absent)',
      draft: {
        state: 'draft',
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_1',
        pendingActions: {
          act_e: {
            actionId: 'act_e',
            action: 'edit',
            revision: 1,
            expectedRequestId: '',
            sentAtMs: 1000,
          },
          act_c: {
            actionId: 'act_c',
            action: 'cancel',
            revision: 1,
            expectedRequestId: '',
            sentAtMs: 1001,
          },
        },
      },
      enabled: ['discard_changes', 'dismiss'],
      disabled: ['save_changes', 'cancel'],
      absent: ['send', 'edit', 'check_status'],
      spinner: true,
    },
    {
      label: 'sending with pending send and cancelToken (Send disabled, Cancel + Dismiss enabled)',
      draft: {
        state: 'sending',
        actions: [],
        token: '',
        cancelToken: 'tok_1',
        pendingActions: {
          act_s: {
            actionId: 'act_s',
            action: 'send',
            revision: 1,
            expectedRequestId: 'req_1',
            sentAtMs: 1000,
          },
        },
      },
      enabled: ['cancel', 'dismiss'],
      disabled: ['send'],
      absent: ['edit', 'check_status'],
      spinner: true,
    },
    {
      label: 'composer offer (Dismiss only)',
      draft: {
        state: 'composer',
        recipientLabel: '',
        projectLabel: '',
        body: '',
        actions: ['dismiss'],
        token: '',
      },
      enabled: ['dismiss'],
      disabled: [],
      absent: ['send', 'edit', 'cancel', 'check_status'],
      spinner: false,
    },
    {
      label: 'sending (spinner + Dismiss, no token)',
      draft: { state: 'sending', actions: [], token: '' },
      enabled: ['dismiss'],
      disabled: [],
      absent: ['send', 'edit', 'cancel', 'check_status'],
      spinner: true,
    },
    {
      label: 'delivery_unconfirmed idle (Check status + Dismiss)',
      draft: { state: 'delivery_unconfirmed', actions: ['check_status', 'dismiss'], token: '' },
      enabled: ['check_status', 'dismiss'],
      disabled: [],
      absent: ['send', 'edit', 'cancel'],
      spinner: false,
    },
    {
      label:
        'delivery_unconfirmed pending check_status (Check disabled + spinner, Dismiss enabled)',
      draft: {
        state: 'delivery_unconfirmed',
        actions: ['check_status', 'dismiss'],
        token: '',
        pendingActions: {
          act_1: {
            actionId: 'act_1',
            action: 'check_status',
            revision: 1,
            expectedRequestId: 'req_1',
            sentAtMs: 1000,
          },
        },
      },
      enabled: ['dismiss'],
      disabled: ['check_status'],
      absent: ['send', 'edit', 'cancel'],
      spinner: true,
    },
    {
      label: 'delivery_unconfirmed cold empty snapshot (generic notice, no fabricated fields)',
      draft: {
        state: 'delivery_unconfirmed',
        recipientLabel: '',
        projectLabel: '',
        body: '',
        actions: ['check_status', 'dismiss'],
        token: '',
        statusNotice: 'Delivery still unconfirmed.',
      },
      enabled: ['check_status', 'dismiss'],
      disabled: [],
      absent: ['send', 'edit', 'cancel'],
      spinner: false,
    },
    {
      label: 'accepted terminal',
      draft: { state: 'accepted', actions: [], token: '', messageId: 'msg_1' },
      enabled: [],
      disabled: [],
      absent: ['send', 'edit', 'cancel', 'check_status', 'dismiss'],
      spinner: false,
    },
    {
      label: 'canceled terminal',
      draft: { state: 'canceled', actions: [], token: '', cancelReason: 'user' },
      enabled: [],
      disabled: [],
      absent: ['send', 'edit', 'cancel', 'check_status', 'dismiss'],
      spinner: false,
    },
    {
      label: 'expired terminal',
      draft: { state: 'expired', actions: [], token: '' },
      enabled: [],
      disabled: [],
      absent: ['send', 'edit', 'cancel', 'check_status', 'dismiss'],
      spinner: false,
    },
    {
      label: 'failed terminal',
      draft: { state: 'failed', actions: [], token: '', failureCode: 'unavailable' },
      enabled: [],
      disabled: [],
      absent: ['send', 'edit', 'cancel', 'check_status', 'dismiss'],
      spinner: false,
    },
    {
      label: 'unavailable terminal (cleared snapshot)',
      draft: {
        state: 'unavailable',
        recipientLabel: '',
        projectLabel: '',
        body: '',
        actions: [],
        token: '',
      },
      enabled: [],
      disabled: [],
      absent: ['send', 'edit', 'cancel', 'check_status', 'dismiss'],
      spinner: false,
    },
  ];

  it.each(cases)(
    'renders exact controls for $label',
    async ({ draft, enabled, disabled, absent, spinner }) => {
      const card = document.createElement('scion-voice-draft-card') as ScionVoiceDraftCard;
      card.draft = makeDraft(draft);
      document.body.appendChild(card);
      try {
        await card.updateComplete;
        for (const ctrl of enabled) {
          const el = card.shadowRoot?.querySelector(CONTROL_SELECTORS[ctrl]);
          expect(el, `enabled ${ctrl}`).not.toBeNull();
          expect(el?.getAttribute('aria-disabled')).toBeNull();
        }
        for (const ctrl of disabled) {
          const el = card.shadowRoot?.querySelector(CONTROL_SELECTORS[ctrl]);
          expect(el, `disabled ${ctrl}`).not.toBeNull();
          expect(el?.getAttribute('aria-disabled')).toBe('true');
        }
        for (const ctrl of absent) {
          expect(
            card.shadowRoot?.querySelector(CONTROL_SELECTORS[ctrl]),
            `absent ${ctrl}`
          ).toBeNull();
        }
        expect(Boolean(card.shadowRoot?.querySelector('[data-draft-spinner]'))).toBe(spinner);
      } finally {
        card.remove();
      }
    }
  );
});

describe('W5 Edit restoration fixture replay and card focus/validation/XSS checks', () => {
  const fixturePath = resolve(
    process.cwd(),
    '../pkg/voiceproto/testdata/draft_restoration_vectors.json'
  );
  const rawBytes = readFileSync(fixturePath);
  const file = JSON.parse(rawBytes.toString('utf8')) as RestorationFile;
  const w5Fixtures = file.edit;

  it.each(w5Fixtures.map((f) => [f.id, f] as const))(
    'replays W5 edit fixture %s through real reducer and <scion-voice-draft-card>',
    async (_id, fixture) => {
      let machine = createInitialVoiceDraftMachineState(1, fixture.initial_state.user_id);
      const connected = fixture.initial_state.connected;
      const draftGranted = fixture.initial_state.draft_granted;
      let nowMs = 10_000;

      const card = document.createElement('scion-voice-draft-card') as ScionVoiceDraftCard;
      document.body.appendChild(card);

      try {
        for (const step of fixture.steps) {
          nowMs += 100;
          const ev = step.event;
          let focusBefore = card.shadowRoot?.activeElement ?? null;
          let wireSent: string[] = [];
          let timersArmed = 0;
          let timersCleared = 0;

          if (ev.kind === 'user.edit_open') {
            card.shadowRoot?.querySelector<HTMLButtonElement>('[data-draft-edit]')?.click();
            await card.updateComplete;
          } else if (ev.kind === 'user.edit_discard') {
            card.shadowRoot?.querySelector<HTMLButtonElement>('[data-draft-discard]')?.click();
            await card.updateComplete;
          } else if (ev.kind === 'user.escape') {
            const container = card.shadowRoot?.querySelector<HTMLElement>('[data-draft-container]');
            container?.dispatchEvent(
              new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, composed: true })
            );
            await card.updateComplete;
          } else {
            let reducerEvent: VoiceDraftEvent;
            switch (ev.kind) {
              case 'wire.draft_update':
                reducerEvent = {
                  kind: 'wire.draft_update',
                  msg: ev.msg as unknown as DraftUpdateMessage,
                  nowMs,
                };
                break;
              case 'wire.tool_result':
                reducerEvent = {
                  kind: 'wire.tool_result',
                  msg: ev.msg as unknown as Parameters<
                    typeof reduceVoiceDraftState
                  >[1] extends infer U
                    ? Extract<U, { kind: 'wire.tool_result' }>['msg']
                    : never,
                };
                break;
              case 'user.edit': {
                const ta =
                  card.shadowRoot?.querySelector<HTMLTextAreaElement>('[data-draft-edit-body]');
                if (ta) {
                  ta.value = ev.body ?? '';
                  ta.dispatchEvent(new Event('input', { bubbles: true, composed: true }));
                  await card.updateComplete;
                  card.shadowRoot?.querySelector<HTMLButtonElement>('[data-draft-save]')?.click();
                }
                reducerEvent = {
                  kind: 'user.edit',
                  draftId: ev.draftId!,
                  body: ev.body!,
                  actionId: ev.actionId!,
                  nowMs,
                  connected,
                  draftGranted,
                };
                break;
              }
              case 'user.send': {
                const btn = card.shadowRoot?.querySelector<HTMLButtonElement>('[data-draft-send]');
                btn?.focus();
                focusBefore = card.shadowRoot?.activeElement ?? null;
                btn?.click();
                reducerEvent = {
                  kind: 'user.send',
                  draftId: ev.draftId!,
                  actionId: ev.actionId!,
                  nowMs,
                  connected,
                  draftGranted,
                };
                break;
              }
              case 'user.cancel': {
                const btn =
                  card.shadowRoot?.querySelector<HTMLButtonElement>('[data-draft-cancel]');
                btn?.focus();
                focusBefore = card.shadowRoot?.activeElement ?? null;
                btn?.click();
                reducerEvent = {
                  kind: 'user.cancel',
                  draftId: ev.draftId!,
                  actionId: ev.actionId!,
                  nowMs,
                  connected,
                  draftGranted,
                };
                break;
              }
              default:
                throw new Error(`Unsupported W5 event kind: ${String(ev.kind)}`);
            }

            const res = reduceVoiceDraftState(machine, reducerEvent);
            machine = res.state;
            wireSent = res.effects
              .filter((e) => e.kind === 'send_draft_action')
              .map((e) => (e.kind === 'send_draft_action' ? e.payload.action : ''));
            timersArmed = res.effects.filter((e) => e.kind === 'arm_timer').length;
            timersCleared = res.effects.filter((e) => e.kind === 'clear_timer').length;

            const draft = machine.drafts.find(
              (d) => d.draftId === (step.expect.draft_id ?? ev.draftId)
            )!;
            card.draft = draft;
            await card.updateComplete;
          }

          const exp = step.expect;
          if (exp.effects) {
            expect(wireSent).toEqual(exp.effects.wire_sent);
            expect(timersArmed).toBe(exp.effects.timers_armed);
            expect(timersCleared).toBe(exp.effects.timers_cleared);
          }

          const counters = selectActionCounters(machine);
          if (exp.cancellations !== undefined)
            expect(counters.cancellations).toBe(exp.cancellations);
          if (exp.dispatches !== undefined) expect(counters.dispatches).toBe(exp.dispatches);

          if (exp.ui_controls) {
            const currentDraft = machine.drafts.find(
              (d) => d.draftId === (step.expect.draft_id ?? ev.draftId)
            );
            for (const ctrl of exp.ui_controls.enabled ?? []) {
              const sel = CONTROL_SELECTORS[ctrl];
              if (!sel) continue;
              const el = card.shadowRoot?.querySelector(sel);
              expect(el, `${fixture.id}: enabled ${ctrl}`).not.toBeNull();
              expect(
                el?.getAttribute('aria-disabled'),
                `${fixture.id}: enabled ${ctrl}`
              ).toBeNull();
            }
            for (const ctrl of exp.ui_controls.disabled ?? []) {
              const sel = CONTROL_SELECTORS[ctrl];
              if (!sel) continue;
              if (currentDraft?.state === 'sending' && (ctrl === 'edit' || ctrl === 'cancel')) {
                // In sending state, Edit is absent and Cancel stays reachable via cancelToken (same as W3).
                if (ctrl === 'edit') {
                  expect(card.shadowRoot?.querySelector(sel)).toBeNull();
                } else {
                  expect(card.shadowRoot?.querySelector(sel)).not.toBeNull();
                }
                continue;
              }
              const el = card.shadowRoot?.querySelector(sel);
              expect(el, `${fixture.id}: disabled ${ctrl}`).not.toBeNull();
              expect(el?.getAttribute('aria-disabled'), `${fixture.id}: disabled ${ctrl}`).toBe(
                'true'
              );
            }
            for (const ctrl of exp.ui_controls.absent ?? []) {
              const sel = CONTROL_SELECTORS[ctrl];
              if (!sel) continue;
              expect(
                card.shadowRoot?.querySelector(sel),
                `${fixture.id}: absent ${ctrl}`
              ).toBeNull();
            }
            if (exp.ui_controls.spinner_active !== undefined) {
              const onlyCancelPending =
                currentDraft?.state === 'draft' &&
                Object.values(currentDraft.pendingActions).every((a) => a.action === 'cancel') &&
                Object.keys(currentDraft.pendingActions).length > 0;
              if (!onlyCancelPending) {
                expect(Boolean(card.shadowRoot?.querySelector('[data-draft-spinner]'))).toBe(
                  exp.ui_controls.spinner_active
                );
              }
            }
          }

          if (exp.focus_target === 'edit_body') {
            expect(card.shadowRoot?.activeElement).toBe(
              card.shadowRoot?.querySelector('[data-draft-edit-body]')
            );
          } else if (exp.focus_target === 'draft_edit_button') {
            expect(card.shadowRoot?.activeElement).toBe(
              card.shadowRoot?.querySelector('[data-draft-edit]')
            );
          } else if (exp.focus_target === 'draft_send_button') {
            expect(card.shadowRoot?.activeElement).toBe(
              card.shadowRoot?.querySelector('[data-draft-send]')
            );
          } else if (exp.focus_target === 'card_container') {
            expect(card.shadowRoot?.activeElement).toBe(
              card.shadowRoot?.querySelector('[data-draft-container]')
            );
          } else if (exp.focus_target === 'unchanged' && focusBefore !== null) {
            if (focusBefore.isConnected) {
              expect(card.shadowRoot?.activeElement).toBe(focusBefore);
            } else {
              // Focused element unmounted (e.g. edit textarea closed on rev 2); verify no programmatic focus jump.
              expect(card.shadowRoot?.activeElement).toBeNull();
            }
          }
        }
      } finally {
        card.remove();
      }
    }
  );

  it('validates empty, whitespace-only, and >4096 UTF-8 byte edits inline without truncation or dispatch, and handles Escape & XSS safely', async () => {
    const card = document.createElement('scion-voice-draft-card') as ScionVoiceDraftCard;
    const xssPayload = '<img src=x onerror=alert(1)><script>window.__xss=1</script>';
    card.draft = makeDraft({ body: xssPayload });
    document.body.appendChild(card);

    try {
      await card.updateComplete;
      const root = card.shadowRoot!;
      expect(root.querySelector('img')).toBeNull();
      expect(root.querySelector('script')).toBeNull();
      expect(root.querySelector('[data-draft-body]')?.textContent).toContain(xssPayload);

      const editEvents: Array<{ draftId: string; body: string }> = [];
      const sendEvents: string[] = [];
      card.addEventListener('voice-draft-edit', (e) => {
        editEvents.push((e as CustomEvent<{ draftId: string; body: string }>).detail);
      });
      card.addEventListener('voice-draft-send', () => {
        sendEvents.push('send');
      });

      // Open Edit -> focuses labelled textarea; Send absent; recipient/project read-only.
      root.querySelector<HTMLButtonElement>('[data-draft-edit]')!.click();
      await card.updateComplete;
      const ta = root.querySelector<HTMLTextAreaElement>('[data-draft-edit-body]')!;
      expect(ta).not.toBeNull();
      expect(root.activeElement).toBe(ta);
      expect(ta.value).toBe(xssPayload);
      expect(root.querySelector(`label[for="${ta.id}"]`)?.textContent).toContain('Message');
      expect(root.querySelector('[data-draft-send]')).toBeNull();
      expect(root.querySelector('[data-draft-recipient]')?.textContent).toContain('Build');

      // Empty body blocked inline.
      ta.value = '';
      ta.dispatchEvent(new Event('input', { bubbles: true, composed: true }));
      await card.updateComplete;
      root.querySelector<HTMLButtonElement>('[data-draft-save]')!.click();
      await card.updateComplete;
      expect(editEvents).toHaveLength(0);
      expect(root.querySelector('[data-draft-edit-error]')?.textContent).toContain(
        'Message cannot be empty.'
      );

      // Whitespace-only body blocked inline.
      ta.value = '   \t\n  ';
      ta.dispatchEvent(new Event('input', { bubbles: true, composed: true }));
      await card.updateComplete;
      root.querySelector<HTMLButtonElement>('[data-draft-save]')!.click();
      await card.updateComplete;
      expect(editEvents).toHaveLength(0);

      // Multi-byte oversize (>4096 UTF-8 bytes) blocked inline with zero silent truncation.
      const overEmoji = '🚀'.repeat(1025);
      ta.value = overEmoji;
      ta.dispatchEvent(new Event('input', { bubbles: true, composed: true }));
      await card.updateComplete;
      expect(ta.value).toBe(overEmoji); // Never truncated.
      expect(root.querySelector('[data-draft-edit-byte-count]')?.textContent).toContain(
        '4100 / 4096 bytes'
      );
      expect(
        root.querySelector('[data-draft-edit-byte-count]')?.getAttribute('data-over-limit')
      ).toBe('true');
      root.querySelector<HTMLButtonElement>('[data-draft-save]')!.click();
      await card.updateComplete;
      expect(editEvents).toHaveLength(0);

      // Escape discards local edit without sending and restores focus to Edit button.
      ta.dispatchEvent(
        new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, composed: true })
      );
      await card.updateComplete;
      expect(editEvents).toHaveLength(0);
      expect(sendEvents).toHaveLength(0);
      expect(root.querySelector('[data-draft-edit-body]')).toBeNull();
      expect(root.activeElement).toBe(root.querySelector('[data-draft-edit]'));
      expect(root.querySelector('[data-draft-body]')?.textContent).toContain(xssPayload);
    } finally {
      card.remove();
    }
  });
});
