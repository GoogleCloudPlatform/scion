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
import { describe, expect, it } from 'vitest';
import {
  COLD_UNCONFIRMED_NOTICE,
  COMPOSE_LATE_NOT_SENT_NOTICE,
  EDIT_EMPTY_BODY_NOTICE,
  EDIT_TOO_LONG_NOTICE,
  MAX_REMEMBERED_UNCONFIRMED_COMPOSE_SUBMISSIONS,
  NO_RESPONSE_NOTICE,
  STILL_UNCONFIRMED_NOTICE,
  createInitialVoiceDraftMachineState,
  isTerminalDraftState,
  reduceVoiceDraftState,
  selectActionCounters,
  type VoiceDraftEvent,
  type VoiceDraftMachineState,
} from './voice-draft-reducer.js';
import {
  MAX_DRAFT_BODY_BYTES,
  decodeServerMessage,
  type DraftUpdateMessage,
  type ToolResultMessage,
} from './voice-protocol.js';
import type { VoiceDraftDisplayState, VoiceDraftRecord } from './voice-feed.js';

interface ConformanceStep {
  event: Record<string, unknown>;
  expect: {
    draft_id?: string;
    draft_state?: VoiceDraftDisplayState;
    pending_count?: number;
    active_timers?: number;
    composer_phase?: string;
    drafts?: number;
    user_composed_sends?: number;
    cancellations?: number;
    dispatches?: number;
  };
}

interface ConformanceVector {
  name: string;
  steps: ConformanceStep[];
}

interface ConformanceFile {
  version: number;
  vectors: ConformanceVector[];
}

const DEFERRED_CLIENT_EVENTS = new Set([
  'user.send',
  'user.check_status',
  'user.composer_open',
  'user.composer_submit',
  'user.composer_cancel',
]);

function assertInvariants(
  state: VoiceDraftMachineState,
  terminalSnapshot: Map<string, VoiceDraftDisplayState>
): void {
  // 1. Timer-pending bijection: every pending draft action has an active timer.
  const expectedTimers = new Set<string>();
  for (const d of state.drafts) {
    if (isTerminalDraftState(d.state)) {
      expect(Object.keys(d.pendingActions)).toHaveLength(0);
      const prevTerm = terminalSnapshot.get(d.draftId);
      if (prevTerm !== undefined) {
        expect(d.state).toBe(prevTerm);
      } else {
        terminalSnapshot.set(d.draftId, d.state);
      }
    } else {
      expect(terminalSnapshot.has(d.draftId)).toBe(false);
      for (const actionId of Object.keys(d.pendingActions)) {
        expectedTimers.add(actionId);
      }
    }
  }
  if (state.composer.phase === 'submitting' && state.composer.activeActionId) {
    expectedTimers.add(state.composer.activeActionId);
  }
  expect(new Set(Object.keys(state.activeTimerIds))).toEqual(expectedTimers);
  expect(state.unconfirmedComposeSubmissions.length).toBeLessThanOrEqual(
    MAX_REMEMBERED_UNCONFIRMED_COMPOSE_SUBMISSIONS
  );

  // 2. Cancel is never locked out on a non-terminal undismissed draft with token and no pending cancel.
  for (const d of state.drafts) {
    if (
      !d.dismissed &&
      (d.state === 'draft' || d.state === 'sending') &&
      d.token &&
      !Object.values(d.pendingActions).some((p) => p.action === 'cancel')
    ) {
      const probe = reduceVoiceDraftState(state, {
        kind: 'user.cancel',
        draftId: d.draftId,
        actionId: 'probe_cancel',
        nowMs: 1_000,
        connected: true,
        draftGranted: true,
      });
      expect(probe.effects.some((e) => e.kind === 'send_draft_action')).toBe(true);
    }
  }

  // 3. Dismiss is never locked out on any non-terminal undismissed draft (even with pending actions).
  for (const d of state.drafts) {
    if (!isTerminalDraftState(d.state) && !d.dismissed) {
      const probe = reduceVoiceDraftState(state, {
        kind: 'user.dismiss',
        draftId: d.draftId,
        actionId: 'probe_dismiss',
        connected: true,
        draftGranted: true,
      });
      const updated = probe.state.drafts.find((x) => x.draftId === d.draftId)!;
      expect(updated.dismissed).toBe(true);
      expect(Object.keys(updated.pendingActions)).toHaveLength(0);
    }
  }
}

function makeDraftUpdate(over: Partial<DraftUpdateMessage> = {}): DraftUpdateMessage {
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
    ...over,
  };
}

function stateWithDraft(draft: VoiceDraftRecord): VoiceDraftMachineState {
  const base = createInitialVoiceDraftMachineState();
  const timers: Record<string, 'draft'> = {};
  for (const id of Object.keys(draft.pendingActions)) timers[id] = 'draft';
  return {
    ...base,
    drafts: [draft],
    activeTimerIds: timers,
    seenDraftIds: draft.state === 'composer' ? [] : [draft.draftId],
  };
}

describe('shared cross-language conformance vectors (pkg/voiceproto/testdata/draft_conformance_vectors.json)', () => {
  const vectorPath = resolve(
    process.cwd(),
    '../pkg/voiceproto/testdata/draft_conformance_vectors.json'
  );
  const rawBytes = readFileSync(vectorPath);
  const file = JSON.parse(rawBytes.toString('utf8')) as ConformanceFile;

  it('preserves exact shared vector bytes and replays the retained read-only subset', () => {
    // Shared file bytes remain untouched so Hub Go tests and TS stay byte-identical.
    const sha256 = createHash('sha256').update(rawBytes).digest('hex');
    expect(sha256).toBe('0346ef9df153a7ba854084fd707c2a05f2ef8ce3a2584e21d5dc083127b9d543');
    expect(file.version).toBe(1);
    expect(file.vectors).toHaveLength(9);

    // Retained subset replay:
    // - All 9 vectors' wire.draft_update and wire.tool_result frames decode cleanly via
    //   decodeServerMessage(..., { draftGranted: true }).
    // - Client-emitted Send, Edit, Check status, and Blank Composer steps are deferred out of
    //   this read-only slice (see design/vm-pg-web-deferred-send-edit-compose.md) and skipped.
    // - Retained steps (wire.draft_update, wire.tool_result, user.cancel, user.dismiss,
    //   transport.close, timer.timeout) are replayed with full invariant verification.
    let replayedSteps = 0;

    for (const vec of file.vectors) {
      let state = createInitialVoiceDraftMachineState();
      const terminals = new Map<string, VoiceDraftDisplayState>();
      let nowMs = 1_700_000_000_000;
      let skippedDeferred = false;

      for (const step of vec.steps) {
        nowMs += 100;
        const ev = step.event;
        const kind = String(ev.kind);

        if (DEFERRED_CLIENT_EVENTS.has(kind)) {
          skippedDeferred = true;
          continue;
        }

        let event: VoiceDraftEvent;
        switch (kind) {
          case 'wire.draft_update': {
            const decoded = decodeServerMessage(JSON.stringify(ev.msg), {
              draftGranted: true,
            }) as DraftUpdateMessage;
            event = { kind: 'wire.draft_update', msg: decoded, nowMs };
            break;
          }
          case 'wire.tool_result': {
            const decoded = decodeServerMessage(JSON.stringify(ev.msg), {
              draftGranted: true,
            }) as ToolResultMessage;
            event = { kind: 'wire.tool_result', msg: decoded };
            break;
          }
          case 'user.edit':
            event = {
              kind: 'user.edit',
              draftId: String(ev.draftId),
              body: String(ev.body),
              actionId: String(ev.actionId),
              nowMs,
              connected: true,
              draftGranted: true,
            };
            break;
          case 'user.cancel':
            event = {
              kind: 'user.cancel',
              draftId: String(ev.draftId),
              actionId: String(ev.actionId),
              nowMs,
              connected: true,
              draftGranted: true,
            };
            break;
          case 'user.dismiss':
            event = {
              kind: 'user.dismiss',
              draftId: String(ev.draftId),
              actionId: String(ev.actionId),
              connected: true,
              draftGranted: true,
            };
            break;
          case 'transport.close':
            event = { kind: 'transport.close' };
            break;
          case 'timer.timeout':
            event = { kind: 'timer.timeout', actionId: String(ev.actionId) };
            break;
          default:
            throw new Error(`Unsupported vector event kind: ${kind}`);
        }

        const res = reduceVoiceDraftState(state, event);
        state = res.state;
        assertInvariants(state, terminals);
        replayedSteps++;

        // When no deferred client step preceded this step in the vector, assert exact state expectations.
        if (!skippedDeferred) {
          const exp = step.expect;
          if (exp.draft_id) {
            const d = state.drafts.find((x) => x.draftId === exp.draft_id);
            expect(d, `${vec.name}: draft ${exp.draft_id}`).toBeDefined();
            if (exp.draft_state !== undefined) expect(d!.state).toBe(exp.draft_state);
            if (exp.pending_count !== undefined) {
              expect(Object.keys(d!.pendingActions)).toHaveLength(exp.pending_count);
            }
          }
          if (exp.active_timers !== undefined) {
            expect(Object.keys(state.activeTimerIds)).toHaveLength(exp.active_timers);
          }
          const counters = selectActionCounters(state);
          if (exp.drafts !== undefined) expect(counters.drafts).toBe(exp.drafts);
          if (exp.cancellations !== undefined)
            expect(counters.cancellations).toBe(exp.cancellations);
          if (exp.dispatches !== undefined) expect(counters.dispatches).toBe(exp.dispatches);
        }
      }

      // Specific retained end-state assertions on vectors whose retained actions still complete:
      if (vec.name === 'edit_pending_allows_cancel') {
        const d = state.drafts.find((x) => x.draftId === 'dr_4')!;
        expect(d.state).toBe('canceled');
        expect(selectActionCounters(state).cancellations).toBe(1);
      }
      if (vec.name === 'delivery_unconfirmed_reconnect_check_status') {
        const d = state.drafts.find((x) => x.draftId === 'dr_8')!;
        expect(d.state).toBe('delivery_unconfirmed');
      }
      if (vec.name === 'composer_offer_denied_unavailable_rate_limited_and_dismiss') {
        const d = state.drafts.find((x) => x.draftId === 'dr_offer_9')!;
        expect(d.dismissed).toBe(true);
        expect(Object.keys(state.activeTimerIds)).toHaveLength(0);
      }
    }

    expect(replayedSteps).toBeGreaterThanOrEqual(25);
  });
});

describe('exhaustive state x event transition table', () => {
  const ALL_DRAFT_STATES: readonly VoiceDraftDisplayState[] = [
    'draft',
    'composer',
    'sending',
    'delivery_unconfirmed',
    'accepted',
    'canceled',
    'expired',
    'failed',
    'unavailable',
  ];

  function draftInState(st: VoiceDraftDisplayState): VoiceDraftRecord {
    return {
      draftId: 'dr_t',
      revision: 1,
      seq: 2,
      state: st,
      recipientLabel: st === 'composer' ? '' : 'Build',
      projectLabel: st === 'composer' ? '' : 'Atlas',
      body: st === 'composer' ? '' : 'Hello',
      actions:
        st === 'draft'
          ? ['cancel', 'dismiss']
          : st === 'delivery_unconfirmed' || st === 'composer'
            ? ['dismiss']
            : [],
      token: st === 'draft' || st === 'sending' ? 'tok_t' : '',
      requestId: 'req_t',
      pendingActions: {},
      receivedAtMs: 1000,
      orderSeq: 1,
    };
  }

  it.each(ALL_DRAFT_STATES)('enforces every user and wire event cell for state "%s"', (st) => {
    const base = stateWithDraft(draftInState(st));

    // user.cancel
    const cancelRes = reduceVoiceDraftState(base, {
      kind: 'user.cancel',
      draftId: 'dr_t',
      actionId: 'act_u_cancel',
      nowMs: 2000,
      connected: true,
      draftGranted: true,
    });
    if (st === 'draft' || st === 'sending') {
      expect(cancelRes.effects.map((e) => e.kind)).toEqual(['send_draft_action', 'arm_timer']);
      expect(cancelRes.state.drafts[0].pendingActions.act_u_cancel?.action).toBe('cancel');
    } else {
      expect(cancelRes.state).toBe(base);
      expect(cancelRes.effects).toHaveLength(0);
    }

    // user.dismiss — never locked out in any non-terminal state
    const dismissRes = reduceVoiceDraftState(base, {
      kind: 'user.dismiss',
      draftId: 'dr_t',
      actionId: 'act_u_dismiss',
      connected: true,
      draftGranted: true,
    });
    if (!isTerminalDraftState(st)) {
      expect(dismissRes.state.drafts[0].dismissed).toBe(true);
      expect(dismissRes.effects.some((e) => e.kind === 'send_draft_action')).toBe(true);
    } else {
      expect(dismissRes.state).toBe(base);
    }

    // transport.close
    const closeRes = reduceVoiceDraftState(base, { kind: 'transport.close' });
    if (st === 'draft' || st === 'composer') {
      expect(closeRes.state.drafts[0].state).toBe('unavailable');
    } else if (st === 'sending') {
      expect(closeRes.state.drafts[0].state).toBe('delivery_unconfirmed');
    } else {
      expect(closeRes.state.drafts[0].state).toBe(st);
    }
    expect(Object.keys(closeRes.state.activeTimerIds)).toHaveLength(0);

    // session.teardown
    const tdRes = reduceVoiceDraftState(base, { kind: 'session.teardown' });
    expect(tdRes.state.drafts).toHaveLength(0);
    expect(Object.keys(tdRes.state.activeTimerIds)).toHaveLength(0);
  });
});

describe('settlement, preservation, and non-lockout rules', () => {
  it('preserves existing recipient, project, and body when post-reconnect non-draft snapshot omits them', () => {
    let st = createInitialVoiceDraftMachineState();
    st = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_preserve',
        seq: 1,
        state: 'draft',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'Deploy branch v2',
      }),
      nowMs: 1000,
    }).state;

    // Post-reconnect synthesized snapshot with empty labels and body
    st = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_preserve',
        seq: 2,
        state: 'delivery_unconfirmed',
        recipient_label: '',
        project_label: '',
        body: '',
        token: '',
        actions: ['dismiss'],
      }),
      nowMs: 2000,
    }).state;

    const d = st.drafts[0];
    expect(d.state).toBe('delivery_unconfirmed');
    expect(d.recipientLabel).toBe('Build');
    expect(d.projectLabel).toBe('Atlas');
    expect(d.body).toBe('Deploy branch v2');
  });

  it('Dismiss succeeds while a Cancel action is pending and clears its timer', () => {
    let st = createInitialVoiceDraftMachineState();
    st = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({ draft_id: 'dr_dismiss_pending', seq: 1 }),
      nowMs: 1000,
    }).state;

    const cancelRes = reduceVoiceDraftState(st, {
      kind: 'user.cancel',
      draftId: 'dr_dismiss_pending',
      actionId: 'act_can_1',
      nowMs: 1100,
      connected: true,
      draftGranted: true,
    });
    st = cancelRes.state;
    expect(Object.keys(st.drafts[0].pendingActions)).toEqual(['act_can_1']);
    expect(Object.keys(st.activeTimerIds)).toEqual(['act_can_1']);

    // Dismiss while cancel is pending must succeed immediately and clear the pending timer
    const dismissRes = reduceVoiceDraftState(st, {
      kind: 'user.dismiss',
      draftId: 'dr_dismiss_pending',
      actionId: 'act_dis_1',
      connected: true,
      draftGranted: true,
    });
    expect(dismissRes.state.drafts[0].dismissed).toBe(true);
    expect(Object.keys(dismissRes.state.drafts[0].pendingActions)).toHaveLength(0);
    expect(Object.keys(dismissRes.state.activeTimerIds)).toHaveLength(0);
    expect(dismissRes.effects).toContainEqual({ kind: 'clear_timer', actionId: 'act_can_1' });
    expect(dismissRes.effects).toContainEqual({
      kind: 'send_draft_action',
      payload: {
        draftId: 'dr_dismiss_pending',
        revision: 1,
        actionId: 'act_dis_1',
        action: 'dismiss',
      },
    });
  });

  it('non-terminal last_action(ok) keeps pending cancel and timer; rejection clears only that action', () => {
    let st = createInitialVoiceDraftMachineState();
    st = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({ draft_id: 'dr_c1', seq: 1, request_id: '' }),
      nowMs: 1000,
    }).state;

    st = reduceVoiceDraftState(st, {
      kind: 'user.cancel',
      draftId: 'dr_c1',
      actionId: 'act_c1',
      nowMs: 1100,
      connected: true,
      draftGranted: true,
    }).state;

    // Non-terminal snapshot with last_action(ok) must NOT clear pending cancel or timer
    st = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_c1',
        seq: 2,
        state: 'sending',
        request_id: 'req_derived',
        last_action: { action_id: 'act_c1', outcome: 'ok' },
      }),
      nowMs: 1200,
    }).state;
    expect(Object.keys(st.drafts[0].pendingActions)).toEqual(['act_c1']);
    expect(Object.keys(st.activeTimerIds)).toEqual(['act_c1']);

    // tool.result with mismatched request_id does NOT settle
    st = reduceVoiceDraftState(st, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_WRONG',
        action_id: 'act_c1',
        outcome: 'accepted',
      },
    }).state;
    expect(Object.keys(st.drafts[0].pendingActions)).toEqual(['act_c1']);

    // Rejection clears pending cancel and timer and sets inlineRejection
    const rej = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_c1',
        seq: 3,
        state: 'sending',
        last_action: { action_id: 'act_c1', outcome: 'rejected', code: 'already_sending' },
      }),
      nowMs: 1300,
    });
    expect(Object.keys(rej.state.drafts[0].pendingActions)).toHaveLength(0);
    expect(Object.keys(rej.state.activeTimerIds)).toHaveLength(0);
    expect(rej.state.drafts[0].inlineRejection).toContain('already sending');
  });

  it('timer.timeout clears pending cancel and surfaces retryable rejection', () => {
    let st = createInitialVoiceDraftMachineState();
    st = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({ draft_id: 'dr_to', seq: 1 }),
      nowMs: 1000,
    }).state;
    st = reduceVoiceDraftState(st, {
      kind: 'user.cancel',
      draftId: 'dr_to',
      actionId: 'act_to',
      nowMs: 1100,
      connected: true,
      draftGranted: true,
    }).state;

    const toRes = reduceVoiceDraftState(st, { kind: 'timer.timeout', actionId: 'act_to' });
    expect(Object.keys(toRes.state.drafts[0].pendingActions)).toHaveLength(0);
    expect(Object.keys(toRes.state.activeTimerIds)).toHaveLength(0);
    expect(toRes.state.drafts[0].inlineRejection).toContain('No response received');
  });
});

describe('W2 check_status and R3 status-only snapshot preservation', () => {
  const ALL_DRAFT_STATES: readonly VoiceDraftDisplayState[] = [
    'draft',
    'composer',
    'sending',
    'delivery_unconfirmed',
    'accepted',
    'canceled',
    'expired',
    'failed',
    'unavailable',
  ];

  it.each(ALL_DRAFT_STATES)(
    'exhaustive state x event for user.check_status, session.identity_changed, session.access_lost in state=%s',
    (st) => {
      const baseDraft: VoiceDraftRecord = {
        draftId: 'dr_w2_mat',
        revision: 1,
        seq: 1,
        state: st,
        recipientLabel: st === 'composer' ? '' : 'Build',
        projectLabel: st === 'composer' ? '' : 'Atlas',
        body: st === 'composer' ? '' : 'Deploy ready',
        actions:
          st === 'delivery_unconfirmed'
            ? ['check_status', 'dismiss']
            : st === 'draft'
              ? ['cancel', 'dismiss']
              : st === 'composer'
                ? ['dismiss']
                : [],
        token: st === 'draft' ? 'tok_w2' : '',
        requestId: 'req_w2',
        pendingActions: {},
        receivedAtMs: 1000,
        orderSeq: 1,
      };
      const base = { ...stateWithDraft(baseDraft), userId: 'usr_1' };

      // 1. user.check_status
      const chk = reduceVoiceDraftState(base, {
        kind: 'user.check_status',
        draftId: 'dr_w2_mat',
        actionId: 'act_chk_mat',
        nowMs: 2000,
        connected: true,
        draftGranted: true,
      });
      if (st === 'delivery_unconfirmed') {
        expect(chk.effects).toEqual([
          {
            kind: 'send_draft_action',
            payload: {
              draftId: 'dr_w2_mat',
              revision: 1,
              actionId: 'act_chk_mat',
              action: 'check_status',
            },
          },
          { kind: 'arm_timer', actionId: 'act_chk_mat', scope: 'draft', draftId: 'dr_w2_mat' },
        ]);
        expect(chk.state.drafts[0].pendingActions.act_chk_mat?.action).toBe('check_status');
        expect(chk.state.activeTimerIds.act_chk_mat).toBe('draft');
      } else {
        expect(chk.state).toBe(base);
        expect(chk.effects).toHaveLength(0);
      }

      // 2. session.identity_changed (different user)
      const idChg = reduceVoiceDraftState(base, {
        kind: 'session.identity_changed',
        userId: 'usr_2',
      });
      if (isTerminalDraftState(st)) {
        expect(idChg.state.drafts[0].state).toBe(st);
      } else {
        expect(idChg.state.drafts[0].state).toBe('unavailable');
        expect(idChg.state.drafts[0].recipientLabel).toBe('');
        expect(idChg.state.drafts[0].projectLabel).toBe('');
        expect(idChg.state.drafts[0].body).toBe('');
        expect(idChg.state.drafts[0].token).toBe('');
        expect(idChg.state.drafts[0].actions).toEqual([]);
      }

      // 3. session.identity_changed (same user is a no-op)
      const sameId = reduceVoiceDraftState(base, {
        kind: 'session.identity_changed',
        userId: 'usr_1',
      });
      expect(sameId.state).toBe(base);

      // 4. session.access_lost & wire.session_error(forbidden)
      for (const ev of [
        { kind: 'session.access_lost', reason: 'forbidden' } as const,
        { kind: 'wire.session_error', code: 'forbidden' } as const,
        { kind: 'wire.session_error', code: 'unauthorized' } as const,
      ]) {
        const lost = reduceVoiceDraftState(base, ev);
        if (isTerminalDraftState(st)) {
          expect(lost.state.drafts[0].state).toBe(st);
        } else {
          expect(lost.state.drafts[0].state).toBe('unavailable');
          expect(lost.state.drafts[0].recipientLabel).toBe('');
          expect(lost.state.drafts[0].projectLabel).toBe('');
          expect(lost.state.drafts[0].body).toBe('');
          expect(lost.state.drafts[0].token).toBe('');
          expect(lost.state.drafts[0].actions).toEqual([]);
        }
      }
    }
  );

  it('settles still-unconfirmed check_status immediately on matching last_action(ok) and clears timer', () => {
    let st = createInitialVoiceDraftMachineState(1, 'usr_1');
    st = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_chk',
        seq: 1,
        state: 'delivery_unconfirmed',
        actions: ['check_status', 'dismiss'],
        token: '',
        request_id: 'req_chk',
      }),
      nowMs: 1000,
    }).state;

    const issued = reduceVoiceDraftState(st, {
      kind: 'user.check_status',
      draftId: 'dr_chk',
      actionId: 'act_chk_1',
      nowMs: 1100,
      connected: true,
      draftGranted: true,
    });
    expect(issued.state.drafts[0].pendingActions.act_chk_1?.action).toBe('check_status');
    expect(Object.keys(issued.state.activeTimerIds)).toEqual(['act_chk_1']);

    // Duplicate check_status while pending is suppressed (single-flight).
    const dup = reduceVoiceDraftState(issued.state, {
      kind: 'user.check_status',
      draftId: 'dr_chk',
      actionId: 'act_chk_dup',
      nowMs: 1150,
      connected: true,
      draftGranted: true,
    });
    expect(dup.state).toBe(issued.state);
    expect(dup.effects).toHaveLength(0);

    // Unrelated action_id in last_action(ok) must NOT settle act_chk_1.
    const wrongAct = reduceVoiceDraftState(issued.state, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_chk',
        seq: 2,
        state: 'delivery_unconfirmed',
        actions: ['check_status', 'dismiss'],
        token: '',
        request_id: 'req_chk',
        last_action: { action_id: 'act_OTHER', outcome: 'ok' },
      }),
      nowMs: 1200,
    });
    expect(Object.keys(wrongAct.state.drafts[0].pendingActions)).toEqual(['act_chk_1']);
    expect(Object.keys(wrongAct.state.activeTimerIds)).toEqual(['act_chk_1']);

    // Matching last_action(ok) clears pending entry and timer immediately, shows truthful notice.
    const settled = reduceVoiceDraftState(wrongAct.state, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_chk',
        seq: 3,
        state: 'delivery_unconfirmed',
        actions: ['check_status', 'dismiss'],
        token: '',
        request_id: 'req_chk',
        last_action: { action_id: 'act_chk_1', outcome: 'ok' },
      }),
      nowMs: 1300,
    });
    expect(settled.effects).toEqual([{ kind: 'clear_timer', actionId: 'act_chk_1' }]);
    expect(Object.keys(settled.state.drafts[0].pendingActions)).toHaveLength(0);
    expect(Object.keys(settled.state.activeTimerIds)).toHaveLength(0);
    expect(settled.state.drafts[0].statusNotice).toBe(STILL_UNCONFIRMED_NOTICE);
    expect(settled.state.drafts[0].statusNotice).not.toMatch(/automatically/i);
    expect(selectActionCounters(settled.state).dispatches).toBe(0);

    // Re-enables check_status immediately for a subsequent check.
    const retry = reduceVoiceDraftState(settled.state, {
      kind: 'user.check_status',
      draftId: 'dr_chk',
      actionId: 'act_chk_2',
      nowMs: 1400,
      connected: true,
      draftGranted: true,
    });
    expect(retry.effects.map((e) => e.kind)).toEqual(['send_draft_action', 'arm_timer']);
  });

  it('settles check_status on exact tool.result(accepted) and ignores mismatched/replayed receipts', () => {
    let st = createInitialVoiceDraftMachineState(1, 'usr_1');
    st = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_rec_acc',
        seq: 1,
        state: 'delivery_unconfirmed',
        actions: ['check_status', 'dismiss'],
        token: '',
        request_id: 'req_acc_1',
      }),
      nowMs: 1000,
    }).state;
    st = reduceVoiceDraftState(st, {
      kind: 'user.check_status',
      draftId: 'dr_rec_acc',
      actionId: 'act_chk_acc',
      nowMs: 1100,
      connected: true,
      draftGranted: true,
    }).state;

    // Mismatched request_id, empty request_id, or mismatched action_id must NOT settle.
    for (const bad of [
      { request_id: 'req_WRONG', action_id: 'act_chk_acc' },
      { request_id: '', action_id: 'act_chk_acc' },
      { request_id: 'req_acc_1', action_id: 'act_WRONG' },
      { request_id: 'req_acc_1', action_id: '' },
    ]) {
      const ignored = reduceVoiceDraftState(st, {
        kind: 'wire.tool_result',
        msg: {
          v: 1,
          type: 'tool.result',
          epoch: 1,
          outcome: 'accepted',
          message_id: 'msg_1',
          ...bad,
        },
      });
      expect(ignored.state.drafts[0].state).toBe('delivery_unconfirmed');
      expect(Object.keys(ignored.state.drafts[0].pendingActions)).toEqual(['act_chk_acc']);
      expect(selectActionCounters(ignored.state).dispatches).toBe(0);
    }

    // Exact action_id + request_id transitions to accepted and counts dispatch once.
    const accepted = reduceVoiceDraftState(st, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_acc_1',
        action_id: 'act_chk_acc',
        outcome: 'accepted',
        message_id: 'msg_confirmed',
      },
    });
    expect(accepted.state.drafts[0].state).toBe('accepted');
    expect(accepted.state.drafts[0].messageId).toBe('msg_confirmed');
    expect(accepted.effects).toEqual([{ kind: 'clear_timer', actionId: 'act_chk_acc' }]);
    expect(selectActionCounters(accepted.state).dispatches).toBe(1);

    // Replayed tool.result or reordered seq after terminal accepted is ignored (no double-count).
    const replayed = reduceVoiceDraftState(accepted.state, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_acc_1',
        action_id: 'act_chk_acc',
        outcome: 'accepted',
        message_id: 'msg_confirmed',
      },
    });
    expect(replayed.state.drafts[0].state).toBe('accepted');
    expect(selectActionCounters(replayed.state).dispatches).toBe(1);

    const staleSeq = reduceVoiceDraftState(accepted.state, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_rec_acc',
        seq: 1,
        state: 'delivery_unconfirmed',
        actions: ['check_status', 'dismiss'],
      }),
      nowMs: 1500,
    });
    expect(staleSeq.state.drafts[0].state).toBe('accepted');
  });

  it('keeps delivery_unconfirmed non-terminal on denied or ambiguous check_status tool.result across all reasons', () => {
    const cases: Array<{
      outcome: 'denied' | 'ambiguous' | 'unknown';
      reason?: string;
    }> = [
      { outcome: 'denied', reason: 'rate_limited' },
      { outcome: 'denied', reason: 'delegate send rate limited' },
      { outcome: 'denied', reason: 'unavailable' },
      { outcome: 'denied', reason: 'forbidden' },
      { outcome: 'denied' },
      { outcome: 'ambiguous', reason: 'multiple_matches' },
      { outcome: 'unknown', reason: 'delivery unconfirmed' },
    ];

    for (const tc of cases) {
      let st = createInitialVoiceDraftMachineState(1, 'usr_1');
      st = reduceVoiceDraftState(st, {
        kind: 'wire.draft_update',
        msg: makeDraftUpdate({
          draft_id: 'dr_chk_nonterm',
          revision: 2,
          seq: 1,
          state: 'delivery_unconfirmed',
          recipient_label: 'Build',
          project_label: 'Atlas',
          body: 'Deploy ready',
          actions: ['check_status', 'dismiss'],
          token: '',
          request_id: 'req_chk_nonterm',
        }),
        nowMs: 1000,
      }).state;

      st = reduceVoiceDraftState(st, {
        kind: 'user.check_status',
        draftId: 'dr_chk_nonterm',
        actionId: 'act_chk_nt',
        nowMs: 1100,
        connected: true,
        draftGranted: true,
      }).state;

      const res = reduceVoiceDraftState(st, {
        kind: 'wire.tool_result',
        msg: {
          v: 1,
          type: 'tool.result',
          epoch: 1,
          request_id: 'req_chk_nonterm',
          action_id: 'act_chk_nt',
          outcome: tc.outcome,
          ...(tc.reason ? { reason: tc.reason } : {}),
        },
      });

      const d = res.state.drafts[0];
      expect(d.state).toBe('delivery_unconfirmed');
      expect(d.actions).toEqual(['check_status', 'dismiss']);
      expect(d.token).toBe('');
      expect(d.failureCode).toBeUndefined();
      expect(Object.keys(d.pendingActions)).toHaveLength(0);
      expect(Object.keys(res.state.activeTimerIds)).toHaveLength(0);
      expect(res.effects).toEqual([{ kind: 'clear_timer', actionId: 'act_chk_nt' }]);
      expect(d.statusNotice).toBeTruthy();
      expect(d.statusNotice).not.toMatch(/not sent|automatically/i);
      expect(d.recipientLabel).toBe('Build');
      expect(d.body).toBe('Deploy ready');
      expect(selectActionCounters(res.state).dispatches).toBe(0);

      // Re-enables check_status immediately without lockout.
      const retry = reduceVoiceDraftState(res.state, {
        kind: 'user.check_status',
        draftId: 'dr_chk_nonterm',
        actionId: 'act_chk_retry',
        nowMs: 1200,
        connected: true,
        draftGranted: true,
      });
      expect(retry.effects.map((e) => e.kind)).toEqual(['send_draft_action', 'arm_timer']);

      // Stale revision draft.update (revision < current) is ignored even with higher seq.
      const staleRev = reduceVoiceDraftState(res.state, {
        kind: 'wire.draft_update',
        msg: makeDraftUpdate({
          draft_id: 'dr_chk_nonterm',
          revision: 1,
          seq: 5,
          state: 'failed',
          failure_code: 'unavailable',
          actions: [],
        }),
        nowMs: 1300,
      });
      expect(staleRev.state.drafts[0].state).toBe('delivery_unconfirmed');
    }
  });

  it('R3: preserves display snapshot on same-revision empty status-only update without restoring send authority, and handles cold empty snapshot', () => {
    let st = createInitialVoiceDraftMachineState(1, 'usr_1');
    st = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_r3',
        revision: 1,
        seq: 1,
        state: 'sending',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'Deploy ready',
        actions: [],
        token: '',
        request_id: 'req_r3',
      }),
      nowMs: 1000,
    }).state;
    expect(st.drafts[0].token).toBe('');

    // Disconnect -> delivery_unconfirmed with check_status + dismiss, no token.
    st = reduceVoiceDraftState(st, { kind: 'transport.close' }).state;
    expect(st.drafts[0].state).toBe('delivery_unconfirmed');
    expect(st.drafts[0].actions).toEqual(['check_status', 'dismiss']);
    expect(st.drafts[0].token).toBe('');

    // Same-revision post-reconnect status-only update with empty labels/body and attempted send/edit/token injection.
    st = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_r3',
        revision: 1,
        seq: 2,
        state: 'delivery_unconfirmed',
        recipient_label: '',
        project_label: '',
        body: '',
        actions: ['send', 'edit', 'check_status', 'dismiss'],
        token: 'tok_injected',
        request_id: 'req_r3',
      }),
      nowMs: 2000,
    }).state;
    expect(st.drafts[0].recipientLabel).toBe('Build');
    expect(st.drafts[0].projectLabel).toBe('Atlas');
    expect(st.drafts[0].body).toBe('Deploy ready');
    expect(st.drafts[0].token).toBe('');
    expect(st.drafts[0].actions).toEqual(['check_status', 'dismiss']);

    // Same-revision regression attempt back to state='draft' is rejected.
    const regressed = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_r3',
        revision: 1,
        seq: 3,
        state: 'draft',
        actions: ['send', 'edit', 'cancel'],
        token: 'tok_regressed',
      }),
      nowMs: 2100,
    }).state;
    expect(regressed.drafts[0].state).toBe('delivery_unconfirmed');
    expect(regressed.drafts[0].token).toBe('');

    // Different revision with empty fields does NOT carry over stale rev-1 fields.
    const diffRev = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_r3',
        revision: 2,
        seq: 4,
        state: 'delivery_unconfirmed',
        recipient_label: '',
        project_label: '',
        body: '',
        actions: ['check_status', 'dismiss'],
        token: '',
      }),
      nowMs: 2200,
    }).state;
    expect(diffRev.drafts[0].recipientLabel).toBe('');
    expect(diffRev.drafts[0].projectLabel).toBe('');
    expect(diffRev.drafts[0].body).toBe('');
    expect(diffRev.drafts[0].statusNotice).toBe(COLD_UNCONFIRMED_NOTICE);

    // Cold empty status-only snapshot with no prior local snapshot sets generic notice.
    const cold = reduceVoiceDraftState(createInitialVoiceDraftMachineState(1, 'usr_1'), {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_cold',
        revision: 1,
        seq: 1,
        state: 'delivery_unconfirmed',
        recipient_label: '',
        project_label: '',
        body: '',
        actions: ['check_status', 'dismiss'],
        token: '',
        request_id: 'req_cold',
      }),
      nowMs: 3000,
    }).state;
    expect(cold.drafts[0].recipientLabel).toBe('');
    expect(cold.drafts[0].body).toBe('');
    expect(cold.drafts[0].token).toBe('');
    expect(cold.drafts[0].statusNotice).toBe(COLD_UNCONFIRMED_NOTICE);
  });

  it('timer.timeout on pending check_status clears pending and sets statusNotice, while Dismiss stays unlocked', () => {
    let st = createInitialVoiceDraftMachineState(1, 'usr_1');
    st = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_to_chk',
        seq: 1,
        state: 'delivery_unconfirmed',
        actions: ['check_status', 'dismiss'],
        token: '',
        request_id: 'req_to_chk',
      }),
      nowMs: 1000,
    }).state;
    st = reduceVoiceDraftState(st, {
      kind: 'user.check_status',
      draftId: 'dr_to_chk',
      actionId: 'act_chk_to',
      nowMs: 1100,
      connected: true,
      draftGranted: true,
    }).state;

    // Dismiss while check_status is pending succeeds and clears timer.
    const dismissed = reduceVoiceDraftState(st, {
      kind: 'user.dismiss',
      draftId: 'dr_to_chk',
      actionId: 'act_dis_1',
      connected: true,
      draftGranted: true,
    });
    expect(dismissed.state.drafts[0].dismissed).toBe(true);
    expect(Object.keys(dismissed.state.activeTimerIds)).toHaveLength(0);
    expect(
      dismissed.effects.some((e) => e.kind === 'clear_timer' && e.actionId === 'act_chk_to')
    ).toBe(true);

    // Timeout on the undismissed pending check_status clears pending and sets statusNotice.
    const timedOut = reduceVoiceDraftState(st, { kind: 'timer.timeout', actionId: 'act_chk_to' });
    expect(Object.keys(timedOut.state.drafts[0].pendingActions)).toHaveLength(0);
    expect(Object.keys(timedOut.state.activeTimerIds)).toHaveLength(0);
    expect(timedOut.state.drafts[0].statusNotice).toBe(NO_RESPONSE_NOTICE);
    expect(timedOut.state.drafts[0].inlineRejection).toBeUndefined();
  });
});

describe('W3 Send transitions, settlement, races, timeout, reconnect, and two-tab behavior', () => {
  const allStates: readonly VoiceDraftDisplayState[] = [
    'draft',
    'composer',
    'sending',
    'delivery_unconfirmed',
    'accepted',
    'canceled',
    'expired',
    'failed',
    'unavailable',
  ];

  it.each(allStates)('user.send from state=%s matches the transition table', (stName) => {
    let st = createInitialVoiceDraftMachineState(1, 'usr_1');
    if (stName === 'unavailable') {
      st = reduceVoiceDraftState(st, {
        kind: 'wire.draft_update',
        msg: makeDraftUpdate({ draft_id: 'dr_m', seq: 1, state: 'draft', token: 'tok_m' }),
        nowMs: 1000,
      }).state;
      st = reduceVoiceDraftState(st, { kind: 'transport.close' }).state;
    } else {
      st = reduceVoiceDraftState(st, {
        kind: 'wire.draft_update',
        msg: makeDraftUpdate({
          draft_id: 'dr_m',
          seq: 1,
          state: stName,
          actions: stName === 'draft' ? ['send', 'edit', 'cancel'] : [],
          token: stName === 'draft' ? 'tok_m' : '',
          recipient_label: stName === 'composer' ? '' : 'Build',
          project_label: stName === 'composer' ? '' : 'Atlas',
          body: stName === 'composer' ? '' : 'Run deploy',
        }),
        nowMs: 1000,
      }).state;
    }

    const res = reduceVoiceDraftState(st, {
      kind: 'user.send',
      draftId: 'dr_m',
      actionId: 'act_send_m',
      nowMs: 1100,
      connected: true,
      draftGranted: true,
    });

    if (stName === 'draft') {
      expect(res.state.drafts[0].state).toBe('sending');
      expect(res.state.drafts[0].token).toBe('');
      expect(res.state.drafts[0].cancelToken).toBe('tok_m');
      expect(res.state.drafts[0].actions).toEqual([]);
      expect(Object.keys(res.state.drafts[0].pendingActions)).toEqual(['act_send_m']);
      expect(Object.keys(res.state.activeTimerIds)).toEqual(['act_send_m']);
      expect(res.effects).toEqual([
        {
          kind: 'send_draft_action',
          payload: {
            draftId: 'dr_m',
            revision: 1,
            token: 'tok_m',
            actionId: 'act_send_m',
            action: 'send',
          },
        },
        { kind: 'arm_timer', actionId: 'act_send_m', scope: 'draft', draftId: 'dr_m' },
      ]);
    } else {
      expect(res.state).toBe(st);
      expect(res.effects).toEqual([]);
    }
  });

  it('enforces single-flight per draft: double-tap Send and Send-during-Cancel are no-ops', () => {
    let st = createInitialVoiceDraftMachineState(1, 'usr_1');
    st = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({ draft_id: 'dr_sf', seq: 1, token: 'tok_sf' }),
      nowMs: 1000,
    }).state;

    // First Send succeeds.
    const first = reduceVoiceDraftState(st, {
      kind: 'user.send',
      draftId: 'dr_sf',
      actionId: 'act_s1',
      nowMs: 1100,
      connected: true,
      draftGranted: true,
    });
    expect(first.effects.filter((e) => e.kind === 'send_draft_action')).toHaveLength(1);

    // Double-tap Send is ignored synchronously.
    const dup = reduceVoiceDraftState(first.state, {
      kind: 'user.send',
      draftId: 'dr_sf',
      actionId: 'act_s2',
      nowMs: 1105,
      connected: true,
      draftGranted: true,
    });
    expect(dup.state).toBe(first.state);
    expect(dup.effects).toEqual([]);

    // Send-during-Cancel: pending cancel on draft blocks user.send.
    let st2 = createInitialVoiceDraftMachineState(1, 'usr_1');
    st2 = reduceVoiceDraftState(st2, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({ draft_id: 'dr_sc', seq: 1, token: 'tok_sc' }),
      nowMs: 2000,
    }).state;
    st2 = reduceVoiceDraftState(st2, {
      kind: 'user.cancel',
      draftId: 'dr_sc',
      actionId: 'act_c1',
      nowMs: 2100,
      connected: true,
      draftGranted: true,
    }).state;
    const sendDuringCancel = reduceVoiceDraftState(st2, {
      kind: 'user.send',
      draftId: 'dr_sc',
      actionId: 'act_s_blocked',
      nowMs: 2105,
      connected: true,
      draftGranted: true,
    });
    expect(sendDuringCancel.state).toBe(st2);
    expect(sendDuringCancel.effects).toEqual([]);
  });

  it('treats non-terminal sending(ok) as accepted-not-settled and rejects empty, mismatched, foreign, stale-revision, and duplicate receipts', () => {
    let st = createInitialVoiceDraftMachineState(1, 'usr_1');
    st = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({ draft_id: 'dr_1', revision: 1, seq: 1, token: 'tok_1' }),
      nowMs: 1000,
    }).state;
    st = reduceVoiceDraftState(st, {
      kind: 'user.send',
      draftId: 'dr_1',
      actionId: 'act_s1',
      nowMs: 1100,
      connected: true,
      draftGranted: true,
    }).state;

    // Empty request_id before sending snapshot must NOT settle.
    st = reduceVoiceDraftState(st, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: '',
        action_id: 'act_s1',
        outcome: 'accepted',
        message_id: 'msg_empty',
      },
    }).state;
    expect(st.drafts[0].state).toBe('sending');
    expect(Object.keys(st.drafts[0].pendingActions)).toEqual(['act_s1']);
    expect(selectActionCounters(st).dispatches).toBe(0);

    // Non-terminal sending(ok) captures request_id without clearing pending or timer.
    const ack = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_1',
        revision: 1,
        seq: 2,
        state: 'sending',
        actions: [],
        token: '',
        request_id: 'req_exact',
        last_action: { action_id: 'act_s1', outcome: 'ok' },
      }),
      nowMs: 1200,
    });
    st = ack.state;
    expect(st.drafts[0].state).toBe('sending');
    expect(Object.keys(st.drafts[0].pendingActions)).toEqual(['act_s1']);
    expect(st.drafts[0].pendingActions['act_s1'].expectedRequestId).toBe('req_exact');
    expect(Object.keys(st.activeTimerIds)).toEqual(['act_s1']);
    expect(ack.effects).toEqual([]);

    // Mismatched request_id, mismatched action_id, and reordered draft snapshot must NOT settle or restore authority.
    st = reduceVoiceDraftState(st, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_wrong',
        action_id: 'act_s1',
        outcome: 'accepted',
        message_id: 'msg_wrong',
      },
    }).state;
    st = reduceVoiceDraftState(st, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_exact',
        action_id: 'act_other',
        outcome: 'accepted',
        message_id: 'msg_other',
      },
    }).state;
    st = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_1',
        revision: 1,
        seq: 3,
        state: 'draft',
        token: 'tok_reordered',
      }),
      nowMs: 1250,
    }).state;
    expect(st.drafts[0].state).toBe('sending');
    expect(st.drafts[0].token).toBe('');
    expect(Object.keys(st.drafts[0].pendingActions)).toEqual(['act_s1']);
    expect(selectActionCounters(st).dispatches).toBe(0);

    // Exact action_id + non-empty matching request_id settles once.
    const settled = reduceVoiceDraftState(st, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_exact',
        action_id: 'act_s1',
        outcome: 'accepted',
        message_id: 'msg_ok',
      },
    });
    expect(settled.state.drafts[0].state).toBe('accepted');
    expect(settled.state.drafts[0].messageId).toBe('msg_ok');
    expect(settled.state.drafts[0].token).toBe('');
    expect(settled.state.drafts[0].cancelToken).toBeUndefined();
    expect(Object.keys(settled.state.activeTimerIds)).toHaveLength(0);
    expect(settled.effects).toEqual([{ kind: 'clear_timer', actionId: 'act_s1' }]);
    expect(selectActionCounters(settled.state).dispatches).toBe(1);

    // Duplicate/replayed receipt does not double-count or mutate terminal state.
    const replay = reduceVoiceDraftState(settled.state, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_exact',
        action_id: 'act_s1',
        outcome: 'accepted',
        message_id: 'msg_ok',
      },
    });
    expect(replay.state.drafts[0].state).toBe('accepted');
    expect(selectActionCounters(replay.state).dispatches).toBe(1);
    expect(replay.effects).toEqual([]);
  });

  it('does not leak request_id across revisions and prevents stale-revision receipts from settling', () => {
    let st = createInitialVoiceDraftMachineState(1, 'usr_1');
    st = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_rev',
        revision: 1,
        seq: 1,
        state: 'draft',
        token: 'tok_r1',
        request_id: 'req_r1',
      }),
      nowMs: 1000,
    }).state;
    // Revision 2 arrives with empty request_id; must NOT inherit req_r1.
    st = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_rev',
        revision: 2,
        seq: 2,
        state: 'draft',
        token: 'tok_r2',
        request_id: '',
      }),
      nowMs: 1100,
    }).state;
    expect(st.drafts[0].revision).toBe(2);
    expect(st.drafts[0].requestId).toBe('');

    // Send on rev 2, then stale rev-1 receipt arrives before rev-2 sending snapshot.
    st = reduceVoiceDraftState(st, {
      kind: 'user.send',
      draftId: 'dr_rev',
      actionId: 'act_s_r2',
      nowMs: 1200,
      connected: true,
      draftGranted: true,
    }).state;
    st = reduceVoiceDraftState(st, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_r1',
        action_id: 'act_s_r2',
        outcome: 'accepted',
        message_id: 'msg_stale',
      },
    }).state;
    expect(st.drafts[0].state).toBe('sending');
    expect(selectActionCounters(st).dispatches).toBe(0);

    // Even if a draft record somehow held a pending action from rev 1 while draft is rev 2,
    // wire.tool_result must refuse to settle across mismatched revisions.
    const mismatchedRevState: VoiceDraftMachineState = {
      ...st,
      drafts: [
        {
          ...st.drafts[0],
          revision: 2,
          requestId: 'req_r2',
          pendingActions: {
            act_old_rev: {
              actionId: 'act_old_rev',
              action: 'send',
              revision: 1,
              expectedRequestId: 'req_r2',
              sentAtMs: 1150,
            },
          },
        },
      ],
      activeTimerIds: { act_old_rev: 'draft' },
    };
    const crossRev = reduceVoiceDraftState(mismatchedRevState, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_r2',
        action_id: 'act_old_rev',
        outcome: 'accepted',
        message_id: 'msg_cross_rev',
      },
    });
    expect(crossRev.state.drafts[0].state).toBe('sending');
    expect(Object.keys(crossRev.state.drafts[0].pendingActions)).toEqual(['act_old_rev']);
    expect(selectActionCounters(crossRev.state).dispatches).toBe(0);
  });

  it('maps send tool.result denied(rate_limited, unavailable), unknown, and ambiguous truthfully', () => {
    const cases: Array<{
      outcome: 'denied' | 'unknown' | 'ambiguous';
      reason?: string;
      expectedState: VoiceDraftDisplayState;
      expectedFailureCode?: string;
    }> = [
      {
        outcome: 'denied',
        reason: 'rate_limited',
        expectedState: 'failed',
        expectedFailureCode: 'rate_limited',
      },
      {
        outcome: 'denied',
        reason: 'delegate send rate limited',
        expectedState: 'failed',
        expectedFailureCode: 'rate_limited',
      },
      {
        outcome: 'denied',
        reason: 'unavailable',
        expectedState: 'failed',
        expectedFailureCode: 'unavailable',
      },
      {
        outcome: 'unknown',
        reason: 'delivery unconfirmed',
        expectedState: 'delivery_unconfirmed',
      },
      {
        outcome: 'ambiguous',
        reason: 'multiple matches',
        expectedState: 'failed',
        expectedFailureCode: 'stale_destination',
      },
    ];

    for (const tc of cases) {
      let st = createInitialVoiceDraftMachineState(1, 'usr_1');
      st = reduceVoiceDraftState(st, {
        kind: 'wire.draft_update',
        msg: makeDraftUpdate({ draft_id: 'dr_out', seq: 1, token: 'tok_out' }),
        nowMs: 1000,
      }).state;
      st = reduceVoiceDraftState(st, {
        kind: 'user.send',
        draftId: 'dr_out',
        actionId: 'act_out',
        nowMs: 1100,
        connected: true,
        draftGranted: true,
      }).state;
      st = reduceVoiceDraftState(st, {
        kind: 'wire.draft_update',
        msg: makeDraftUpdate({
          draft_id: 'dr_out',
          seq: 2,
          state: 'sending',
          actions: [],
          token: '',
          request_id: 'req_out',
          last_action: { action_id: 'act_out', outcome: 'ok' },
        }),
        nowMs: 1200,
      }).state;

      const res = reduceVoiceDraftState(st, {
        kind: 'wire.tool_result',
        msg: {
          v: 1,
          type: 'tool.result',
          epoch: 1,
          request_id: 'req_out',
          action_id: 'act_out',
          outcome: tc.outcome,
          ...(tc.reason ? { reason: tc.reason } : {}),
        },
      });
      expect(res.state.drafts[0].state).toBe(tc.expectedState);
      expect(res.state.drafts[0].failureCode).toBe(tc.expectedFailureCode);
      expect(res.state.drafts[0].token).toBe('');
      expect(res.state.drafts[0].cancelToken).toBeUndefined();
      expect(Object.keys(res.state.activeTimerIds)).toHaveLength(0);
      if (tc.expectedState === 'delivery_unconfirmed') {
        expect(res.state.drafts[0].actions).toEqual(['check_status', 'dismiss']);
      }
      expect(selectActionCounters(res.state).dispatches).toBe(0);
    }
  });

  it('keeps Cancel and Dismiss unlocked during sending and settles Send/Cancel races in both orders', () => {
    // Order 1: Send pending, Cancel sent during sending, Cancel rejected (already_sending), Send accepted.
    let st = createInitialVoiceDraftMachineState(1, 'usr_1');
    st = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({ draft_id: 'dr_r1', seq: 1, token: 'tok_r1' }),
      nowMs: 1000,
    }).state;
    st = reduceVoiceDraftState(st, {
      kind: 'user.send',
      draftId: 'dr_r1',
      actionId: 'act_send_1',
      nowMs: 1100,
      connected: true,
      draftGranted: true,
    }).state;
    st = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_r1',
        seq: 2,
        state: 'sending',
        actions: [],
        token: '',
        request_id: 'req_r1',
        last_action: { action_id: 'act_send_1', outcome: 'ok' },
      }),
      nowMs: 1200,
    }).state;

    // Cancel during sending MUST be permitted and carry the retained per-revision token.
    const cancelDuringSend = reduceVoiceDraftState(st, {
      kind: 'user.cancel',
      draftId: 'dr_r1',
      actionId: 'act_cancel_1',
      nowMs: 1250,
      connected: true,
      draftGranted: true,
    });
    expect(cancelDuringSend.effects).toEqual([
      {
        kind: 'send_draft_action',
        payload: {
          draftId: 'dr_r1',
          revision: 1,
          token: 'tok_r1',
          actionId: 'act_cancel_1',
          action: 'cancel',
        },
      },
      { kind: 'arm_timer', actionId: 'act_cancel_1', scope: 'draft', draftId: 'dr_r1' },
    ]);
    expect(Object.keys(cancelDuringSend.state.activeTimerIds).sort()).toEqual([
      'act_cancel_1',
      'act_send_1',
    ]);

    // Cancel times out during sending -> clears ONLY cancel, keeps send pending.
    const cancelTimeout = reduceVoiceDraftState(cancelDuringSend.state, {
      kind: 'timer.timeout',
      actionId: 'act_cancel_1',
    });
    expect(cancelTimeout.state.drafts[0].state).toBe('sending');
    expect(Object.keys(cancelTimeout.state.drafts[0].pendingActions)).toEqual(['act_send_1']);
    expect(Object.keys(cancelTimeout.state.activeTimerIds)).toEqual(['act_send_1']);

    // Order 2: Send pending, Cancel sent during sending, Hub cancels draft -> both timers cleared, 0 dispatches, 1 cancellation.
    const hubCanceled = reduceVoiceDraftState(cancelDuringSend.state, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_r1',
        seq: 3,
        state: 'canceled',
        cancel_reason: 'user',
        actions: [],
        token: '',
        last_action: { action_id: 'act_cancel_1', outcome: 'ok' },
      }),
      nowMs: 1300,
    });
    expect(hubCanceled.state.drafts[0].state).toBe('canceled');
    expect(Object.keys(hubCanceled.state.activeTimerIds)).toHaveLength(0);
    expect(selectActionCounters(hubCanceled.state)).toEqual({
      drafts: 1,
      userComposedSends: 0,
      cancellations: 1,
      dispatches: 0,
    });

    // Order 3: Dismiss during sending clears all pending timers immediately.
    const dismissed = reduceVoiceDraftState(cancelDuringSend.state, {
      kind: 'user.dismiss',
      draftId: 'dr_r1',
      actionId: 'act_dis_1',
      connected: true,
      draftGranted: true,
    });
    expect(dismissed.state.drafts[0].dismissed).toBe(true);
    expect(Object.keys(dismissed.state.activeTimerIds)).toHaveLength(0);
    expect(dismissed.effects.filter((e) => e.kind === 'clear_timer')).toHaveLength(2);
  });

  it('send timer.timeout transitions sending -> delivery_unconfirmed with Check status + Dismiss and zero auto-resend', () => {
    let st = createInitialVoiceDraftMachineState(1, 'usr_1');
    st = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({ draft_id: 'dr_to_s', seq: 1, token: 'tok_to_s' }),
      nowMs: 1000,
    }).state;
    st = reduceVoiceDraftState(st, {
      kind: 'user.send',
      draftId: 'dr_to_s',
      actionId: 'act_to_s',
      nowMs: 1100,
      connected: true,
      draftGranted: true,
    }).state;
    // Also queue a concurrent cancel to verify send timeout clears all timers cleanly.
    st = reduceVoiceDraftState(st, {
      kind: 'user.cancel',
      draftId: 'dr_to_s',
      actionId: 'act_to_c',
      nowMs: 1150,
      connected: true,
      draftGranted: true,
    }).state;

    const toRes = reduceVoiceDraftState(st, { kind: 'timer.timeout', actionId: 'act_to_s' });
    expect(toRes.state.drafts[0].state).toBe('delivery_unconfirmed');
    expect(toRes.state.drafts[0].actions).toEqual(['check_status', 'dismiss']);
    expect(toRes.state.drafts[0].token).toBe('');
    expect(toRes.state.drafts[0].cancelToken).toBeUndefined();
    expect(Object.keys(toRes.state.drafts[0].pendingActions)).toHaveLength(0);
    expect(Object.keys(toRes.state.activeTimerIds)).toHaveLength(0);
    // Zero auto-resend wire effects; clears co-pending cancel timer.
    expect(toRes.effects).toEqual([{ kind: 'clear_timer', actionId: 'act_to_c' }]);
  });

  it('handles two-tab races (already_sending / already_terminal) without double-counting', () => {
    let st = createInitialVoiceDraftMachineState(1, 'usr_1');
    st = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({ draft_id: 'dr_tab', seq: 1, token: 'tok_tab' }),
      nowMs: 1000,
    }).state;
    // Tab 2 clicks Send while Tab 1 already sent -> Hub responds with terminal accepted + already_terminal rejection.
    st = reduceVoiceDraftState(st, {
      kind: 'user.send',
      draftId: 'dr_tab',
      actionId: 'act_tab2_send',
      nowMs: 1100,
      connected: true,
      draftGranted: true,
    }).state;
    const acceptedFromTab1 = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_tab',
        seq: 2,
        state: 'accepted',
        actions: [],
        token: '',
        message_id: 'msg_tab1',
        last_action: { action_id: 'act_tab2_send', outcome: 'rejected', code: 'already_terminal' },
      }),
      nowMs: 1200,
    });
    expect(acceptedFromTab1.state.drafts[0].state).toBe('accepted');
    expect(Object.keys(acceptedFromTab1.state.activeTimerIds)).toHaveLength(0);
    expect(selectActionCounters(acceptedFromTab1.state).dispatches).toBe(1);
  });
});

describe('model-based seeded random event sequences (invariant verification)', () => {
  it('preserves all reducer invariants across 500 seeded random sequences', () => {
    let seed = 0x51c0_cafe;
    const rand = (): number => {
      seed = (Math.imul(seed, 1664525) + 1013904223) >>> 0;
      return seed / 0x1_0000_0000;
    };
    const pick = <T>(arr: readonly T[]): T => arr[Math.floor(rand() * arr.length)];

    const states: readonly DraftUpdateMessage['state'][] = [
      'draft',
      'sending',
      'delivery_unconfirmed',
      'accepted',
      'canceled',
      'expired',
      'failed',
    ];

    for (let run = 0; run < 500; run++) {
      let state = createInitialVoiceDraftMachineState();
      const terminals = new Map<string, VoiceDraftDisplayState>();
      let seq = 1;
      let actSeq = 1;

      for (let step = 0; step < 25; step++) {
        const roll = rand();
        let event: VoiceDraftEvent;
        if (roll < 0.35) {
          const nextSt = pick(states);
          const pendingIds = Object.keys(state.activeTimerIds);
          const lastAct =
            pendingIds.length > 0 && rand() < 0.5
              ? {
                  action_id: pick(pendingIds),
                  outcome: (rand() < 0.5 ? 'ok' : 'rejected') as 'ok' | 'rejected',
                  ...(rand() < 0.5 ? { code: 'already_sending' } : {}),
                }
              : undefined;
          event = {
            kind: 'wire.draft_update',
            msg: makeDraftUpdate({
              draft_id: pick(['dr_a', 'dr_b']),
              revision: 1 + Math.floor(rand() * 2),
              seq: seq++,
              state: nextSt,
              request_id: rand() < 0.5 ? 'req_rand' : '',
              ...(lastAct ? { last_action: lastAct } : {}),
            }),
            nowMs: 1000 + step * 50,
          };
        } else if (roll < 0.48) {
          event = {
            kind: 'user.send',
            draftId: pick(['dr_a', 'dr_b']),
            actionId: `act_${actSeq++}`,
            nowMs: 1000 + step * 50,
            connected: rand() < 0.9,
            draftGranted: rand() < 0.9,
          };
        } else if (roll < 0.6) {
          event = {
            kind: 'user.cancel',
            draftId: pick(['dr_a', 'dr_b']),
            actionId: `act_${actSeq++}`,
            nowMs: 1000 + step * 50,
            connected: rand() < 0.9,
            draftGranted: rand() < 0.9,
          };
        } else if (roll < 0.72) {
          event = {
            kind: 'user.check_status',
            draftId: pick(['dr_a', 'dr_b']),
            actionId: `act_${actSeq++}`,
            nowMs: 1000 + step * 50,
            connected: rand() < 0.9,
            draftGranted: rand() < 0.9,
          };
        } else if (roll < 0.82) {
          event = {
            kind: 'user.dismiss',
            draftId: pick(['dr_a', 'dr_b']),
            actionId: `act_${actSeq++}`,
            connected: rand() < 0.9,
            draftGranted: rand() < 0.9,
          };
        } else if (roll < 0.9) {
          const timerIds = Object.keys(state.activeTimerIds);
          event = {
            kind: 'timer.timeout',
            actionId: timerIds.length > 0 ? pick(timerIds) : 'act_none',
          };
        } else if (roll < 0.94) {
          event = { kind: 'transport.close' };
        } else if (roll < 0.97) {
          event = { kind: 'session.access_lost', reason: 'forbidden' };
        } else {
          event = { kind: 'session.teardown' };
          terminals.clear();
        }

        const res = reduceVoiceDraftState(state, event);
        state = res.state;
        assertInvariants(state, terminals);
      }
    }
  });
});

describe('W4 Blank Composer transitions, fixtures, races, timeout, reconnect, and counters', () => {
  const fixturePath = resolve(
    process.cwd(),
    '../pkg/voiceproto/testdata/draft_restoration_vectors.json'
  );
  const restorationFile = JSON.parse(readFileSync(fixturePath, 'utf8')) as {
    vectors: Array<{
      id: string;
      slice: string;
      initial_state: { connected: boolean; draft_granted: boolean; user_id: string };
      steps: Array<{
        event: {
          kind: string;
          msg?: Record<string, unknown>;
          draftId?: string;
          actionId?: string;
          agentId?: string;
          body?: string;
          recipientLabel?: string;
          projectLabel?: string;
          offerDraftId?: string;
        };
        expect: {
          draft_id?: string;
          draft_state?: string;
          recipient_label?: string;
          project_label?: string;
          body?: string;
          selected_agent_id?: string;
          token_present?: boolean;
          active_timers?: number;
          composer_phase?: string;
          dispatches?: number;
          user_composed_sends?: number;
          notice?: string;
          notice_forbidden_substrings?: string[];
          effects: {
            wire_sent: string[];
            timers_armed: number;
            timers_cleared: number;
            auto_retry?: boolean;
          };
        };
      }>;
    }>;
  };
  const w4Fixtures = restorationFile.vectors.filter((v) => v.slice === 'W4');

  it('replays every W4 fixture from draft_restoration_vectors.json verbatim', () => {
    expect(w4Fixtures.length).toBeGreaterThanOrEqual(4);
    for (const fx of w4Fixtures) {
      let state = createInitialVoiceDraftMachineState(1, fx.initial_state.user_id);
      for (let i = 0; i < fx.steps.length; i++) {
        const step = fx.steps[i];
        const ev = step.event;
        let result;
        switch (ev.kind) {
          case 'wire.draft_update':
            result = reduceVoiceDraftState(state, {
              kind: 'wire.draft_update',
              msg: ev.msg as unknown as DraftUpdateMessage,
              nowMs: 1000 + i * 100,
            });
            break;
          case 'wire.tool_result':
            result = reduceVoiceDraftState(state, {
              kind: 'wire.tool_result',
              msg: ev.msg as unknown as ToolResultMessage,
            });
            break;
          case 'user.composer_open':
            result = reduceVoiceDraftState(state, {
              kind: 'user.composer_open',
              ...(ev.offerDraftId ? { offerDraftId: ev.offerDraftId } : {}),
            });
            break;
          case 'user.composer_submit':
            result = reduceVoiceDraftState(state, {
              kind: 'user.composer_submit',
              actionId: ev.actionId!,
              agentId: ev.agentId!,
              body: ev.body!,
              recipientLabel: ev.recipientLabel ?? '',
              ...(ev.projectLabel ? { projectLabel: ev.projectLabel } : {}),
              ...(ev.offerDraftId ? { offerDraftId: ev.offerDraftId } : {}),
              nowMs: 1000 + i * 100,
              connected: fx.initial_state.connected,
              draftGranted: fx.initial_state.draft_granted,
            });
            break;
          case 'user.composer_cancel':
            result = reduceVoiceDraftState(state, { kind: 'user.composer_cancel' });
            break;
          default:
            throw new Error(`Unexpected W4 fixture event kind: ${ev.kind}`);
        }
        state = result.state;
        const exp = step.expect;
        if (exp.composer_phase !== undefined) {
          expect(state.composer.phase, `${fx.id} step ${i}`).toBe(exp.composer_phase);
        }
        if (exp.draft_id !== undefined) {
          const d = state.drafts.find((x) => x.draftId === exp.draft_id);
          expect(d, `${fx.id} step ${i} draft`).toBeDefined();
          if (exp.draft_state !== undefined) expect(d!.state).toBe(exp.draft_state);
          if (exp.recipient_label !== undefined)
            expect(d!.recipientLabel).toBe(exp.recipient_label);
          if (exp.project_label !== undefined) expect(d!.projectLabel).toBe(exp.project_label);
          if (exp.body !== undefined) expect(d!.body).toBe(exp.body);
          if (exp.token_present !== undefined) expect(Boolean(d!.token)).toBe(exp.token_present);
        } else {
          if (exp.selected_agent_id !== undefined) {
            expect(state.composer.agentId).toBe(exp.selected_agent_id);
          }
          if (exp.recipient_label !== undefined) {
            expect(state.composer.recipientLabel).toBe(exp.recipient_label);
          }
          if (exp.project_label !== undefined) {
            expect(state.composer.projectLabel).toBe(exp.project_label);
          }
          if (exp.body !== undefined) {
            expect(state.composer.body).toBe(exp.body);
          }
        }
        if (exp.active_timers !== undefined) {
          expect(Object.keys(state.activeTimerIds)).toHaveLength(exp.active_timers);
        }
        const counters = selectActionCounters(state);
        if (exp.dispatches !== undefined) expect(counters.dispatches).toBe(exp.dispatches);
        if (exp.user_composed_sends !== undefined) {
          expect(counters.userComposedSends).toBe(exp.user_composed_sends);
        }
        // User-composed sends and composer offers are never counted as drafts.
        expect(counters.drafts).toBe(0);
        if (exp.notice !== undefined) {
          const actualNotice = state.composer.notice ?? state.composerNotice ?? '';
          expect(actualNotice).toContain(exp.notice);
          for (const bad of exp.notice_forbidden_substrings ?? []) {
            expect(actualNotice.toLowerCase()).not.toContain(bad.toLowerCase());
          }
        }
        const wireSent = result.effects
          .filter((e) => e.kind === 'send_draft_action')
          .map((e) => (e.kind === 'send_draft_action' ? e.payload.action : ''));
        expect(wireSent).toEqual(exp.effects.wire_sent);
        expect(result.effects.filter((e) => e.kind === 'arm_timer')).toHaveLength(
          exp.effects.timers_armed
        );
        expect(result.effects.filter((e) => e.kind === 'clear_timer')).toHaveLength(
          exp.effects.timers_cleared
        );
      }
    }
  });

  const composerPhases = ['closed', 'open', 'submitting', 'unconfirmed'] as const;

  function stateInComposerPhase(phase: (typeof composerPhases)[number]): VoiceDraftMachineState {
    let st = createInitialVoiceDraftMachineState(1, 'usr_1');
    if (phase === 'closed') return st;
    st = reduceVoiceDraftState(st, { kind: 'user.composer_open' }).state;
    if (phase === 'open') return st;
    st = reduceVoiceDraftState(st, {
      kind: 'user.composer_submit',
      actionId: 'act_c_1',
      agentId: 'agent_1',
      body: 'Hello build',
      recipientLabel: 'Build',
      projectLabel: 'Atlas',
      nowMs: 1000,
      connected: true,
      draftGranted: true,
    }).state;
    if (phase === 'submitting') return st;
    st = reduceVoiceDraftState(st, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_c_1',
        action_id: 'act_c_1',
        outcome: 'unknown',
        reason: 'delivery unconfirmed',
      },
    }).state;
    return st;
  }

  for (const phase of composerPhases) {
    it(`exhaustive composer state x event for phase="${phase}"`, () => {
      const base = stateInComposerPhase(phase);
      expect(base.composer.phase).toBe(phase);

      // user.composer_open
      const opened = reduceVoiceDraftState(base, { kind: 'user.composer_open' });
      expect(opened.state.composer.phase).toBe(phase === 'submitting' ? 'submitting' : 'open');

      // user.composer_submit
      const submitted = reduceVoiceDraftState(base, {
        kind: 'user.composer_submit',
        actionId: 'act_c_new',
        agentId: 'agent_2',
        body: 'Fresh message',
        recipientLabel: 'Ops',
        projectLabel: 'Atlas',
        nowMs: 2000,
        connected: true,
        draftGranted: true,
      });
      if (phase === 'open' || phase === 'unconfirmed') {
        expect(submitted.state.composer.phase).toBe('submitting');
        expect(submitted.effects.filter((e) => e.kind === 'send_draft_action')).toHaveLength(1);
        expect(submitted.effects.filter((e) => e.kind === 'arm_timer')).toHaveLength(1);
      } else {
        expect(submitted.state).toBe(base);
        expect(submitted.effects).toHaveLength(0);
      }

      // user.composer_cancel
      const canceled = reduceVoiceDraftState(base, { kind: 'user.composer_cancel' });
      expect(canceled.state.composer.phase).toBe('closed');
      if (phase === 'submitting') {
        expect(canceled.effects).toEqual([{ kind: 'clear_timer', actionId: 'act_c_1' }]);
        expect(canceled.state.composerNotice).toBe(
          'Stopped waiting. The message may still be sent.'
        );
        expect(canceled.state.stoppedComposeActionIds).toContain('act_c_1');
      } else {
        expect(canceled.effects).toHaveLength(0);
      }

      // timer.timeout
      const timedOut = reduceVoiceDraftState(base, { kind: 'timer.timeout', actionId: 'act_c_1' });
      if (phase === 'submitting') {
        expect(timedOut.state.composer.phase).toBe('unconfirmed');
        expect(Object.keys(timedOut.state.activeTimerIds)).toHaveLength(0);
        expect(timedOut.effects).toHaveLength(0);
      } else {
        expect(timedOut.state).toBe(base);
      }

      // transport.close
      const closed = reduceVoiceDraftState(base, { kind: 'transport.close' });
      if (phase === 'submitting') {
        expect(closed.state.composer.phase).toBe('unconfirmed');
        expect(closed.effects).toEqual([{ kind: 'clear_timer', actionId: 'act_c_1' }]);
      } else {
        expect(closed.state.composer.phase).toBe(phase);
      }
    });
  }

  it('rejects >4096 UTF-8 bytes with zero silent truncation and accepts exact 4096 UTF-8 bytes', () => {
    const open = reduceVoiceDraftState(createInitialVoiceDraftMachineState(1, 'usr_1'), {
      kind: 'user.composer_open',
    }).state;

    // 1025 4-byte emoji = 4100 UTF-8 bytes -> rejected, zero wire send, body preserved verbatim.
    const overBody = '😀'.repeat(1025);
    const rejected = reduceVoiceDraftState(open, {
      kind: 'user.composer_submit',
      actionId: 'act_over',
      agentId: 'agent_1',
      body: overBody,
      recipientLabel: 'Build',
      projectLabel: 'Atlas',
      nowMs: 1000,
      connected: true,
      draftGranted: true,
    });
    expect(rejected.state.composer.phase).toBe('open');
    expect(rejected.state.composer.errorCode).toBe('too_long');
    expect(rejected.state.composer.body).toBe(overBody);
    expect(rejected.effects).toHaveLength(0);

    // Exact 4096 UTF-8 bytes (1024 4-byte emoji) -> accepted for wire send verbatim.
    const exactBody = '😀'.repeat(1024);
    const accepted = reduceVoiceDraftState(open, {
      kind: 'user.composer_submit',
      actionId: 'act_exact',
      agentId: 'agent_1',
      body: exactBody,
      recipientLabel: 'Build',
      projectLabel: 'Atlas',
      nowMs: 1100,
      connected: true,
      draftGranted: true,
    });
    expect(accepted.state.composer.phase).toBe('submitting');
    const wire = accepted.effects.find((e) => e.kind === 'send_draft_action');
    expect(wire?.kind === 'send_draft_action' && wire.payload.body).toBe(exactBody);
    expect(wire?.kind === 'send_draft_action' && wire.payload.draftId).toBeUndefined();
  });

  it('ignores foreign/reordered/replayed/empty-request-id tool.result and handles delegate send rate limited', () => {
    const submitting = stateInComposerPhase('submitting');

    // Foreign action_id -> ignored
    const foreign = reduceVoiceDraftState(submitting, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_other',
        action_id: 'act_other_tab',
        outcome: 'accepted',
        message_id: 'msg_other',
      },
    });
    expect(foreign.state.composer.phase).toBe('submitting');
    expect(Object.keys(foreign.state.activeTimerIds)).toEqual(['act_c_1']);
    expect(selectActionCounters(foreign.state).userComposedSends).toBe(0);

    // Empty request_id -> ignored
    const emptyReq = reduceVoiceDraftState(submitting, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: '',
        action_id: 'act_c_1',
        outcome: 'accepted',
        message_id: 'msg_empty_req',
      },
    });
    expect(emptyReq.state.composer.phase).toBe('submitting');
    expect(selectActionCounters(emptyReq.state).userComposedSends).toBe(0);

    // Denied with "delegate send rate limited" -> returns to open with rate_limited
    const delegateRl = reduceVoiceDraftState(submitting, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_c_1',
        action_id: 'act_c_1',
        outcome: 'denied',
        reason: 'delegate send rate limited',
      },
    });
    expect(delegateRl.state.composer.phase).toBe('open');
    expect(delegateRl.state.composer.errorCode).toBe('rate_limited');
    expect(Object.keys(delegateRl.state.activeTimerIds)).toHaveLength(0);

    // Re-submit and settle accepted; replaying the exact same accepted receipt never double-counts.
    const resubmit = reduceVoiceDraftState(delegateRl.state, {
      kind: 'user.composer_submit',
      actionId: 'act_c_2',
      agentId: 'agent_1',
      body: 'Retry after limit',
      recipientLabel: 'Build',
      projectLabel: 'Atlas',
      nowMs: 3000,
      connected: true,
      draftGranted: true,
    });
    const accepted1 = reduceVoiceDraftState(resubmit.state, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_c_2',
        action_id: 'act_c_2',
        outcome: 'accepted',
        message_id: 'msg_c_2',
      },
    });
    expect(accepted1.state.composer.phase).toBe('closed');
    expect(selectActionCounters(accepted1.state)).toEqual({
      drafts: 0,
      userComposedSends: 1,
      cancellations: 0,
      dispatches: 1,
    });
    const replay = reduceVoiceDraftState(accepted1.state, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_c_2',
        action_id: 'act_c_2',
        outcome: 'accepted',
        message_id: 'msg_c_2',
      },
    });
    expect(selectActionCounters(replay.state)).toEqual({
      drafts: 0,
      userComposedSends: 1,
      cancellations: 0,
      dispatches: 1,
    });
  });

  it('rejects stale, superseded, dismissed, or missing composer offer on user.composer_open(offerDraftId)', () => {
    let st = createInitialVoiceDraftMachineState(1, 'usr_1');

    // Missing offer -> no-op
    const missing = reduceVoiceDraftState(st, {
      kind: 'user.composer_open',
      offerDraftId: 'dr_missing',
    });
    expect(missing.state.composer.phase).toBe('closed');

    // Live offer arrives, then is superseded (canceled) -> stale offer cannot open composer.
    st = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_stale_offer',
        seq: 1,
        state: 'composer',
        recipient_label: '',
        project_label: '',
        body: '',
        actions: ['compose', 'dismiss'],
        token: '',
      }),
      nowMs: 1000,
    }).state;
    st = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_stale_offer',
        seq: 2,
        state: 'canceled',
        cancel_reason: 'superseded',
        recipient_label: '',
        project_label: '',
        body: '',
        actions: [],
        token: '',
      }),
      nowMs: 1100,
    }).state;
    const staleRes = reduceVoiceDraftState(st, {
      kind: 'user.composer_open',
      offerDraftId: 'dr_stale_offer',
    });
    expect(staleRes.state.composer.phase).toBe('closed');

    // Live offer degraded by transport.close -> reconnect alone gives no live offer.
    let st2 = createInitialVoiceDraftMachineState(1, 'usr_1');
    st2 = reduceVoiceDraftState(st2, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_disc_offer',
        seq: 1,
        state: 'composer',
        recipient_label: '',
        project_label: '',
        body: '',
        actions: ['compose', 'dismiss'],
        token: '',
      }),
      nowMs: 1000,
    }).state;
    st2 = reduceVoiceDraftState(st2, { kind: 'transport.close' }).state;
    const afterDisc = reduceVoiceDraftState(st2, {
      kind: 'user.composer_open',
      offerDraftId: 'dr_disc_offer',
    });
    expect(afterDisc.state.composer.phase).toBe('closed');
  });

  it('sets polite sent status using local selected labels on matching acceptance, clears on next open, and never lets late/foreign/replayed receipts close a newer composer or overwrite its notice', () => {
    let st = createInitialVoiceDraftMachineState(1, 'usr_1');
    st = reduceVoiceDraftState(st, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_offer_r1_a',
        seq: 1,
        state: 'composer',
        recipient_label: '',
        project_label: '',
        body: '',
        actions: ['compose', 'dismiss'],
        token: '',
      }),
      nowMs: 1000,
    }).state;
    st = reduceVoiceDraftState(st, {
      kind: 'user.composer_open',
      offerDraftId: 'dr_offer_r1_a',
    }).state;
    st = reduceVoiceDraftState(st, {
      kind: 'user.composer_submit',
      actionId: 'act_r1_1',
      agentId: 'agent_1',
      body: 'Ship it',
      recipientLabel: 'Build',
      projectLabel: 'Atlas',
      offerDraftId: 'dr_offer_r1_a',
      nowMs: 1100,
      connected: true,
      draftGranted: true,
    }).state;

    // Matching acceptance sets visible polite status using local labels (not receipt slugs).
    const accepted = reduceVoiceDraftState(st, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_r1_1',
        action_id: 'act_r1_1',
        outcome: 'accepted',
        message_id: 'msg_r1_1',
        recipient: 'build-slug-ignored',
        project: 'atlas-slug-ignored',
      },
    });
    expect(accepted.state.composer.phase).toBe('closed');
    expect(accepted.state.composerNotice).toBe('Message sent to Build · Atlas.');

    // Foreign and replayed receipts must NOT alter composerNotice.
    const foreign = reduceVoiceDraftState(accepted.state, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_foreign',
        action_id: 'act_foreign',
        outcome: 'accepted',
        message_id: 'msg_foreign',
        recipient: 'Other',
        project: 'OtherProj',
      },
    });
    expect(foreign.state.composerNotice).toBe('Message sent to Build · Atlas.');

    const replay = reduceVoiceDraftState(foreign.state, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_r1_1',
        action_id: 'act_r1_1',
        outcome: 'accepted',
        message_id: 'msg_r1_1',
      },
    });
    expect(replay.state.composerNotice).toBe('Message sent to Build · Atlas.');
    expect(selectActionCounters(replay.state).userComposedSends).toBe(1);

    // Next composer open clears the prior sent status.
    let st2 = reduceVoiceDraftState(replay.state, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_offer_r1_b',
        seq: 2,
        state: 'composer',
        recipient_label: '',
        project_label: '',
        body: '',
        actions: ['compose', 'dismiss'],
        token: '',
      }),
      nowMs: 2000,
    }).state;
    st2 = reduceVoiceDraftState(st2, {
      kind: 'user.composer_open',
      offerDraftId: 'dr_offer_r1_b',
    }).state;
    expect(st2.composerNotice).toBeUndefined();

    // Stop waiting on act_r1_2, then open a newer composer (dr_offer_r1_c); late accepted for act_r1_2
    // must NOT close the newer composer or overwrite its notice.
    st2 = reduceVoiceDraftState(st2, {
      kind: 'user.composer_submit',
      actionId: 'act_r1_2',
      agentId: 'agent_1',
      body: 'Second message',
      recipientLabel: 'Build',
      projectLabel: 'Atlas',
      offerDraftId: 'dr_offer_r1_b',
      nowMs: 2100,
      connected: true,
      draftGranted: true,
    }).state;
    st2 = reduceVoiceDraftState(st2, { kind: 'user.composer_cancel' }).state;
    expect(st2.composerNotice).toBe('Stopped waiting. The message may still be sent.');

    st2 = reduceVoiceDraftState(st2, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_offer_r1_c',
        seq: 3,
        state: 'composer',
        recipient_label: '',
        project_label: '',
        body: '',
        actions: ['compose', 'dismiss'],
        token: '',
      }),
      nowMs: 3000,
    }).state;
    st2 = reduceVoiceDraftState(st2, {
      kind: 'user.composer_open',
      offerDraftId: 'dr_offer_r1_c',
    }).state;
    expect(st2.composer.phase).toBe('open');
    expect(st2.composerNotice).toBeUndefined();

    const lateAccepted = reduceVoiceDraftState(st2, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_r1_2',
        action_id: 'act_r1_2',
        outcome: 'accepted',
        message_id: 'msg_r1_2',
      },
    });
    expect(lateAccepted.state.composer.phase).toBe('open');
    expect(lateAccepted.state.composer.offerDraftId).toBe('dr_offer_r1_c');
    expect(lateAccepted.state.composerNotice).toBeUndefined();
    expect(selectActionCounters(lateAccepted.state).userComposedSends).toBe(2);
  });

  it('closes an open composer on evicted transport.close, preserves it on non-evicted close, and transitions submitting to unconfirmed fail-closed', () => {
    let base = createInitialVoiceDraftMachineState(1, 'usr_1');
    base = reduceVoiceDraftState(base, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_offer_evict_1',
        seq: 1,
        state: 'composer',
        recipient_label: '',
        project_label: '',
        body: '',
        actions: ['compose', 'dismiss'],
        token: '',
      }),
      nowMs: 1000,
    }).state;
    const open = reduceVoiceDraftState(base, {
      kind: 'user.composer_open',
      offerDraftId: 'dr_offer_evict_1',
    }).state;
    expect(open.composer.phase).toBe('open');
    expect(open.composer.offerDraftId).toBe('dr_offer_evict_1');

    // Non-evicted transport.close keeps the open composer intact while revoking offer actions.
    const nonEvicted = reduceVoiceDraftState(open, { kind: 'transport.close' });
    expect(nonEvicted.state.composer.phase).toBe('open');
    expect(nonEvicted.state.composer.offerDraftId).toBe('dr_offer_evict_1');
    expect(nonEvicted.state.drafts[0].state).toBe('unavailable');
    expect(nonEvicted.state.drafts[0].actions).toEqual([]);

    // Evicted transport.close closes the open composer and clears offerDraftId.
    const evicted = reduceVoiceDraftState(open, {
      kind: 'transport.close',
      sessionEvicted: true,
    });
    expect(evicted.state.composer.phase).toBe('closed');
    expect(evicted.state.composer.offerDraftId).toBeUndefined();
    expect(evicted.state.composer.agentId).toBe('');
    expect(evicted.state.composer.body).toBe('');
    expect(evicted.state.drafts[0].state).toBe('unavailable');
    expect(evicted.state.drafts[0].actions).toEqual([]);

    // Submitting + evicted transport.close stays fail-closed as unconfirmed (no Sent claim).
    const submitting = reduceVoiceDraftState(open, {
      kind: 'user.composer_submit',
      actionId: 'act_evict_sub_1',
      agentId: 'agent_1',
      body: 'In-flight message',
      recipientLabel: 'Build',
      projectLabel: 'Atlas',
      offerDraftId: 'dr_offer_evict_1',
      nowMs: 1100,
      connected: true,
      draftGranted: true,
    }).state;
    const evictedSubmitting = reduceVoiceDraftState(submitting, {
      kind: 'transport.close',
      sessionEvicted: true,
    });
    expect(evictedSubmitting.state.composer.phase).toBe('unconfirmed');
    expect(evictedSubmitting.state.composer.errorCode).toBe('delivery_unconfirmed');
    expect(evictedSubmitting.state.composer.activeActionId).toBeUndefined();
    expect(evictedSubmitting.state.composerNotice).toBeUndefined();
    expect(evictedSubmitting.effects).toEqual([
      { kind: 'clear_timer', actionId: 'act_evict_sub_1' },
    ]);
  });

  it('closes an open composer on wire.session_error(voice_config_changed) while leaving submitting fail-closed and non-eviction errors open', () => {
    let base = createInitialVoiceDraftMachineState(1, 'usr_1');
    base = reduceVoiceDraftState(base, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_offer_err_1',
        seq: 1,
        state: 'composer',
        recipient_label: '',
        project_label: '',
        body: '',
        actions: ['compose', 'dismiss'],
        token: '',
      }),
      nowMs: 1000,
    }).state;
    const open = reduceVoiceDraftState(base, {
      kind: 'user.composer_open',
      offerDraftId: 'dr_offer_err_1',
    }).state;

    // Non-eviction session.error leaves open composer open.
    const otherErr = reduceVoiceDraftState(open, {
      kind: 'wire.session_error',
      code: 'provider_error',
    });
    expect(otherErr.state.composer.phase).toBe('open');
    expect(otherErr.state.composer.offerDraftId).toBe('dr_offer_err_1');

    // voice_config_changed closes an open composer immediately.
    const evictedErr = reduceVoiceDraftState(open, {
      kind: 'wire.session_error',
      code: 'voice_config_changed',
    });
    expect(evictedErr.state.composer.phase).toBe('closed');
    expect(evictedErr.state.composer.offerDraftId).toBeUndefined();

    // Submitting composer stays submitting on voice_config_changed until transport.close marks it unconfirmed.
    const submitting = reduceVoiceDraftState(open, {
      kind: 'user.composer_submit',
      actionId: 'act_err_sub_1',
      agentId: 'agent_1',
      body: 'In-flight message',
      recipientLabel: 'Build',
      projectLabel: 'Atlas',
      offerDraftId: 'dr_offer_err_1',
      nowMs: 1100,
      connected: true,
      draftGranted: true,
    }).state;
    const afterErr = reduceVoiceDraftState(submitting, {
      kind: 'wire.session_error',
      code: 'voice_config_changed',
    });
    expect(afterErr.state.composer.phase).toBe('submitting');
    expect(afterErr.state.composerNotice).toBeUndefined();
    const afterClose = reduceVoiceDraftState(afterErr.state, {
      kind: 'transport.close',
      sessionEvicted: true,
    });
    expect(afterClose.state.composer.phase).toBe('unconfirmed');
    expect(afterClose.state.composerNotice).toBeUndefined();
  });
});

describe('W5 Edit transitions, fixtures, validation, races, timeout, reconnect, and two-tab behavior', () => {
  const fixturePath = resolve(
    process.cwd(),
    '../pkg/voiceproto/testdata/draft_restoration_vectors.json'
  );
  const rawBytes = readFileSync(fixturePath);
  const restorationFile = JSON.parse(rawBytes.toString('utf8')) as {
    edit: Array<{
      id: string;
      slice: string;
      initial_state: { connected: boolean; draft_granted: boolean; user_id: string };
      steps: Array<{
        event: {
          kind: string;
          msg?: Record<string, unknown>;
          draftId?: string;
          actionId?: string;
          body?: string;
        };
        expect: {
          draft_id?: string;
          draft_state?: string;
          revision?: number;
          recipient_label?: string;
          project_label?: string;
          body?: string;
          token_present?: boolean;
          pending_count?: number;
          active_timers?: number;
          cancellations?: number;
          dispatches?: number;
          effects: {
            wire_sent: string[];
            timers_armed: number;
            timers_cleared: number;
          };
        };
      }>;
    }>;
  };

  it('replays every W5 edit-group fixture from draft_restoration_vectors.json verbatim', () => {
    const sha256 = createHash('sha256').update(rawBytes).digest('hex');
    expect(sha256).toBe('2ec4324d2899525bbffe1543f5897d3fc83ab09e6a167254f8e6e675aaa911fe');
    expect(restorationFile.edit).toHaveLength(3);

    for (const fx of restorationFile.edit) {
      let state = createInitialVoiceDraftMachineState(1, fx.initial_state.user_id);
      const terminals = new Map<string, VoiceDraftDisplayState>();

      for (let i = 0; i < fx.steps.length; i++) {
        const step = fx.steps[i];
        const ev = step.event;
        const nowMs = 10_000 + i * 100;
        let result: ReturnType<typeof reduceVoiceDraftState>;

        switch (ev.kind) {
          case 'wire.draft_update':
            result = reduceVoiceDraftState(state, {
              kind: 'wire.draft_update',
              msg: decodeServerMessage(JSON.stringify(ev.msg), {
                draftGranted: true,
              }) as DraftUpdateMessage,
              nowMs,
            });
            break;
          case 'wire.tool_result':
            result = reduceVoiceDraftState(state, {
              kind: 'wire.tool_result',
              msg: ev.msg as unknown as ToolResultMessage,
            });
            break;
          case 'user.edit':
            result = reduceVoiceDraftState(state, {
              kind: 'user.edit',
              draftId: ev.draftId!,
              body: ev.body!,
              actionId: ev.actionId!,
              nowMs,
              connected: fx.initial_state.connected,
              draftGranted: fx.initial_state.draft_granted,
            });
            break;
          case 'user.send':
            result = reduceVoiceDraftState(state, {
              kind: 'user.send',
              draftId: ev.draftId!,
              actionId: ev.actionId!,
              nowMs,
              connected: fx.initial_state.connected,
              draftGranted: fx.initial_state.draft_granted,
            });
            break;
          case 'user.cancel':
            result = reduceVoiceDraftState(state, {
              kind: 'user.cancel',
              draftId: ev.draftId!,
              actionId: ev.actionId!,
              nowMs,
              connected: fx.initial_state.connected,
              draftGranted: fx.initial_state.draft_granted,
            });
            break;
          case 'user.edit_open':
          case 'user.edit_discard':
          case 'user.escape':
            // Purely local card UI state transitions; zero reducer/wire effects.
            result = { state, effects: [] };
            break;
          default:
            throw new Error(`Unexpected W5 fixture event kind: ${ev.kind}`);
        }

        state = result.state;
        assertInvariants(state, terminals);
        const exp = step.expect;
        if (exp.draft_id !== undefined) {
          const d = state.drafts.find((x) => x.draftId === exp.draft_id);
          expect(d, `${fx.id} step ${i}`).toBeDefined();
          if (exp.draft_state !== undefined) expect(d!.state).toBe(exp.draft_state);
          if (exp.revision !== undefined) expect(d!.revision).toBe(exp.revision);
          if (exp.recipient_label !== undefined)
            expect(d!.recipientLabel).toBe(exp.recipient_label);
          if (exp.project_label !== undefined) expect(d!.projectLabel).toBe(exp.project_label);
          if (exp.body !== undefined) expect(d!.body).toBe(exp.body);
          if (exp.token_present !== undefined) expect(Boolean(d!.token)).toBe(exp.token_present);
          if (exp.pending_count !== undefined) {
            expect(Object.keys(d!.pendingActions)).toHaveLength(exp.pending_count);
          }
        }
        if (exp.active_timers !== undefined) {
          expect(Object.keys(state.activeTimerIds)).toHaveLength(exp.active_timers);
        }
        const counters = selectActionCounters(state);
        if (exp.cancellations !== undefined) expect(counters.cancellations).toBe(exp.cancellations);
        if (exp.dispatches !== undefined) expect(counters.dispatches).toBe(exp.dispatches);

        const wireSent = result.effects
          .filter((e) => e.kind === 'send_draft_action')
          .map((e) => (e.kind === 'send_draft_action' ? e.payload.action : ''));
        expect(wireSent, `${fx.id} step ${i} wire`).toEqual(exp.effects.wire_sent);
        expect(
          result.effects.filter((e) => e.kind === 'arm_timer'),
          `${fx.id} step ${i} arm`
        ).toHaveLength(exp.effects.timers_armed);
        expect(
          result.effects.filter((e) => e.kind === 'clear_timer'),
          `${fx.id} step ${i} clear`
        ).toHaveLength(exp.effects.timers_cleared);
      }
    }
  });

  const ALL_STATES: readonly VoiceDraftDisplayState[] = [
    'draft',
    'composer',
    'sending',
    'delivery_unconfirmed',
    'accepted',
    'canceled',
    'expired',
    'failed',
    'unavailable',
  ];

  function draftInState(st: VoiceDraftDisplayState): VoiceDraftMachineState {
    let m = createInitialVoiceDraftMachineState(1, 'usr_1');
    if (st === 'unavailable') {
      m = reduceVoiceDraftState(m, {
        kind: 'wire.draft_update',
        msg: makeDraftUpdate({ draft_id: 'dr_s', state: 'draft', seq: 1 }),
        nowMs: 1000,
      }).state;
      return reduceVoiceDraftState(m, { kind: 'transport.close' }).state;
    }
    return reduceVoiceDraftState(m, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_s',
        state: st,
        seq: 1,
        recipient_label: st === 'composer' ? '' : 'Build',
        project_label: st === 'composer' ? '' : 'Atlas',
        body: st === 'composer' ? '' : 'Body',
        token: st === 'draft' ? 'tok_s1' : '',
        actions:
          st === 'draft'
            ? ['send', 'edit', 'cancel']
            : st === 'delivery_unconfirmed'
              ? ['check_status', 'dismiss']
              : st === 'composer'
                ? ['compose', 'dismiss']
                : [],
        ...(st === 'accepted' ? { message_id: 'msg_s' } : {}),
        ...(st === 'canceled' ? { cancel_reason: 'user' as const } : {}),
        ...(st === 'failed' ? { failure_code: 'unavailable' as const } : {}),
      }),
      nowMs: 1000,
    }).state;
  }

  it.each(ALL_STATES)('exhaustive state x user.edit in %s state', (st) => {
    const initial = draftInState(st);
    const res = reduceVoiceDraftState(initial, {
      kind: 'user.edit',
      draftId: 'dr_s',
      body: 'Edited text',
      actionId: 'act_edit_ex',
      nowMs: 2000,
      connected: true,
      draftGranted: true,
    });
    if (st === 'draft') {
      expect(res.effects).toEqual([
        {
          kind: 'send_draft_action',
          payload: {
            draftId: 'dr_s',
            revision: 1,
            token: 'tok_s1',
            actionId: 'act_edit_ex',
            action: 'edit',
            body: 'Edited text',
          },
        },
        { kind: 'arm_timer', actionId: 'act_edit_ex', scope: 'draft', draftId: 'dr_s' },
      ]);
      expect(res.state.drafts[0].body).toBe('Body'); // Client never mutates body before Hub confirms.
      expect(Object.keys(res.state.drafts[0].pendingActions)).toEqual(['act_edit_ex']);
      expect(res.state.activeTimerIds['act_edit_ex']).toBe('draft');
    } else {
      expect(res.state).toBe(initial);
      expect(res.effects).toEqual([]);
    }
  });

  it('validates empty, whitespace-only, exact 4096-byte multibyte boundary, and oversize bodies with zero silent truncation', () => {
    const initial = draftInState('draft');

    // Empty body rejected with truthful inline notice and zero wire/timer effects.
    const emptyRes = reduceVoiceDraftState(initial, {
      kind: 'user.edit',
      draftId: 'dr_s',
      body: '',
      actionId: 'act_empty',
      nowMs: 2000,
      connected: true,
      draftGranted: true,
    });
    expect(emptyRes.effects).toEqual([]);
    expect(emptyRes.state.drafts[0].inlineRejection).toBe(EDIT_EMPTY_BODY_NOTICE);
    expect(Object.keys(emptyRes.state.activeTimerIds)).toHaveLength(0);

    // Whitespace-only body rejected.
    const wsRes = reduceVoiceDraftState(initial, {
      kind: 'user.edit',
      draftId: 'dr_s',
      body: '   \n\t  ',
      actionId: 'act_ws',
      nowMs: 2000,
      connected: true,
      draftGranted: true,
    });
    expect(wsRes.effects).toEqual([]);
    expect(wsRes.state.drafts[0].inlineRejection).toBe(EDIT_EMPTY_BODY_NOTICE);

    // 4097 ASCII bytes rejected (zero silent truncation).
    const overAscii = reduceVoiceDraftState(initial, {
      kind: 'user.edit',
      draftId: 'dr_s',
      body: 'x'.repeat(MAX_DRAFT_BODY_BYTES + 1),
      actionId: 'act_over_ascii',
      nowMs: 2000,
      connected: true,
      draftGranted: true,
    });
    expect(overAscii.effects).toEqual([]);
    expect(overAscii.state.drafts[0].inlineRejection).toBe(EDIT_TOO_LONG_NOTICE);

    // Multi-byte UTF-8: 1025 * 4-byte emoji = 4100 bytes (> 4096) rejected even though .length === 2050.
    const overEmoji = reduceVoiceDraftState(initial, {
      kind: 'user.edit',
      draftId: 'dr_s',
      body: '🚀'.repeat(1025),
      actionId: 'act_over_emoji',
      nowMs: 2000,
      connected: true,
      draftGranted: true,
    });
    expect(overEmoji.effects).toEqual([]);
    expect(overEmoji.state.drafts[0].inlineRejection).toBe(EDIT_TOO_LONG_NOTICE);

    // Exact 4096 UTF-8 bytes (1024 * 4-byte emoji) accepted untruncated.
    const exactEmoji = '🚀'.repeat(1024);
    const exactRes = reduceVoiceDraftState(initial, {
      kind: 'user.edit',
      draftId: 'dr_s',
      body: exactEmoji,
      actionId: 'act_exact_emoji',
      nowMs: 2000,
      connected: true,
      draftGranted: true,
    });
    expect(exactRes.effects).toHaveLength(2);
    expect(exactRes.effects[0]).toEqual({
      kind: 'send_draft_action',
      payload: {
        draftId: 'dr_s',
        revision: 1,
        token: 'tok_s1',
        actionId: 'act_exact_emoji',
        action: 'edit',
        body: exactEmoji,
      },
    });
  });

  it('blocks Send and double-submit Edit during pending Edit, while allowing Cancel and Dismiss', () => {
    const initial = draftInState('draft');
    const editing = reduceVoiceDraftState(initial, {
      kind: 'user.edit',
      draftId: 'dr_s',
      body: 'New body',
      actionId: 'act_edit_1',
      nowMs: 2000,
      connected: true,
      draftGranted: true,
    }).state;

    // Send during pending Edit MUST NOT send the old body!
    const sendDuringEdit = reduceVoiceDraftState(editing, {
      kind: 'user.send',
      draftId: 'dr_s',
      actionId: 'act_send_race',
      nowMs: 2100,
      connected: true,
      draftGranted: true,
    });
    expect(sendDuringEdit.state).toBe(editing);
    expect(sendDuringEdit.effects).toEqual([]);

    // Second Edit while first Edit is pending is blocked (single-flight).
    const secondEdit = reduceVoiceDraftState(editing, {
      kind: 'user.edit',
      draftId: 'dr_s',
      body: 'Another body',
      actionId: 'act_edit_2',
      nowMs: 2200,
      connected: true,
      draftGranted: true,
    });
    expect(secondEdit.state).toBe(editing);
    expect(secondEdit.effects).toEqual([]);

    // Cancel during pending Edit is ALLOWED and keeps both pending actions & timers.
    const cancelDuringEdit = reduceVoiceDraftState(editing, {
      kind: 'user.cancel',
      draftId: 'dr_s',
      actionId: 'act_cancel_1',
      nowMs: 2300,
      connected: true,
      draftGranted: true,
    });
    expect(Object.keys(cancelDuringEdit.state.drafts[0].pendingActions)).toEqual([
      'act_edit_1',
      'act_cancel_1',
    ]);
    expect(Object.keys(cancelDuringEdit.state.activeTimerIds)).toHaveLength(2);

    // Dismiss during pending Edit + Cancel clears ALL pending timers immediately.
    const dismissDuringEdit = reduceVoiceDraftState(cancelDuringEdit.state, {
      kind: 'user.dismiss',
      draftId: 'dr_s',
      actionId: 'act_dismiss_1',
      connected: true,
      draftGranted: true,
    });
    expect(dismissDuringEdit.state.drafts[0].dismissed).toBe(true);
    expect(Object.keys(dismissDuringEdit.state.activeTimerIds)).toHaveLength(0);
    expect(dismissDuringEdit.effects.filter((e) => e.kind === 'clear_timer')).toHaveLength(2);
  });

  it('rejects reordered, duplicate, replayed, stale-revision, other-draft, and tool.result receipts against pending Edit', () => {
    const initial = reduceVoiceDraftState(createInitialVoiceDraftMachineState(1, 'usr_1'), {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_r',
        revision: 1,
        seq: 2,
        state: 'draft',
        token: 'tok_r1',
        request_id: 'req_r1',
      }),
      nowMs: 1000,
    }).state;

    const pending = reduceVoiceDraftState(initial, {
      kind: 'user.edit',
      draftId: 'dr_r',
      body: 'Edited',
      actionId: 'act_edit_r',
      nowMs: 1100,
      connected: true,
      draftGranted: true,
    }).state;

    // 1. tool.result even with matching action_id + request_id MUST NOT settle pending edit.
    const strayToolResult = reduceVoiceDraftState(pending, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_r1',
        action_id: 'act_edit_r',
        outcome: 'accepted',
        message_id: 'msg_stray',
      },
    });
    expect(Object.keys(strayToolResult.state.drafts[0].pendingActions)).toEqual(['act_edit_r']);
    expect(strayToolResult.state.activeTimerIds['act_edit_r']).toBe('draft');
    expect(selectActionCounters(strayToolResult.state).dispatches).toBe(0);

    // 2. Older seq draft.update ignored.
    const olderSeq = reduceVoiceDraftState(pending, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_r',
        revision: 2,
        seq: 1,
        state: 'draft',
        body: 'Out of order',
        token: 'tok_ooo',
      }),
      nowMs: 1200,
    });
    expect(olderSeq.state.drafts[0].revision).toBe(1);
    expect(Object.keys(olderSeq.state.drafts[0].pendingActions)).toEqual(['act_edit_r']);

    // 3. Other draft update never touches dr_r's pending edit.
    const otherDraft = reduceVoiceDraftState(pending, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_other',
        revision: 2,
        seq: 3,
        state: 'draft',
        body: 'Other',
        token: 'tok_other',
        last_action: { action_id: 'act_edit_r', outcome: 'ok' },
      }),
      nowMs: 1300,
    });
    const drR = otherDraft.state.drafts.find((d) => d.draftId === 'dr_r')!;
    expect(Object.keys(drR.pendingActions)).toEqual(['act_edit_r']);

    // 4. Advance to revision 2 with new token; then replay rev-1 snapshot — rev-1 never restores old token.
    const rev2 = reduceVoiceDraftState(pending, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_r',
        revision: 2,
        seq: 3,
        state: 'draft',
        body: 'Edited',
        token: 'tok_r2',
        last_action: { action_id: 'act_edit_r', outcome: 'ok' },
      }),
      nowMs: 1400,
    });
    expect(rev2.state.drafts[0].revision).toBe(2);
    expect(rev2.state.drafts[0].token).toBe('tok_r2');
    expect(rev2.state.drafts[0].body).toBe('Edited');
    expect(Object.keys(rev2.state.activeTimerIds)).toHaveLength(0);

    const staleRev1 = reduceVoiceDraftState(rev2.state, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_r',
        revision: 1,
        seq: 4,
        state: 'draft',
        body: 'Original',
        token: 'tok_r1',
      }),
      nowMs: 1500,
    });
    expect(staleRev1.state.drafts[0].revision).toBe(2);
    expect(staleRev1.state.drafts[0].token).toBe('tok_r2');
    expect(staleRev1.state.drafts[0].body).toBe('Edited');

    // Sending now uses rev 2 and tok_r2 (never tok_r1).
    const sendRev2 = reduceVoiceDraftState(staleRev1.state, {
      kind: 'user.send',
      draftId: 'dr_r',
      actionId: 'act_send_r2',
      nowMs: 1600,
      connected: true,
      draftGranted: true,
    });
    expect(sendRev2.effects[0]).toEqual({
      kind: 'send_draft_action',
      payload: {
        draftId: 'dr_r',
        revision: 2,
        token: 'tok_r2',
        actionId: 'act_send_r2',
        action: 'send',
      },
    });
  });

  it('handles edit timeout, transport disconnect, and two-tab concurrent edit/cancel cleanly with zero auto-resend', () => {
    const initial = draftInState('draft');
    const pending = reduceVoiceDraftState(initial, {
      kind: 'user.edit',
      draftId: 'dr_s',
      body: 'Edited',
      actionId: 'act_edit_t',
      nowMs: 2000,
      connected: true,
      draftGranted: true,
    }).state;

    // 1. Timeout clears pending edit & timer, sets NO_RESPONSE_NOTICE, zero auto-resend.
    const timedOut = reduceVoiceDraftState(pending, {
      kind: 'timer.timeout',
      actionId: 'act_edit_t',
    });
    expect(timedOut.effects).toEqual([]);
    expect(timedOut.state.drafts[0].state).toBe('draft');
    expect(Object.keys(timedOut.state.drafts[0].pendingActions)).toHaveLength(0);
    expect(Object.keys(timedOut.state.activeTimerIds)).toHaveLength(0);
    expect(timedOut.state.drafts[0].inlineRejection).toBe(NO_RESPONSE_NOTICE);

    // 2. Transport close while edit is pending degrades draft to unavailable and clears timer.
    const disconnected = reduceVoiceDraftState(pending, { kind: 'transport.close' });
    expect(disconnected.state.drafts[0].state).toBe('unavailable');
    expect(disconnected.state.drafts[0].token).toBe('');
    expect(Object.keys(disconnected.state.activeTimerIds)).toHaveLength(0);
    expect(disconnected.effects).toEqual([{ kind: 'clear_timer', actionId: 'act_edit_t' }]);

    // 3. Two tabs: Tab B edits to rev 2 while Tab A has rev-1 edit pending -> Tab A clears stale edit & timer and shows Tab B's Hub snapshot.
    const tabBEdit = reduceVoiceDraftState(pending, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_s',
        revision: 2,
        seq: 2,
        state: 'draft',
        recipient_label: 'Build',
        project_label: 'Atlas',
        body: 'Edited from Tab B',
        token: 'tok_tab_b_r2',
        last_action: { action_id: 'act_tab_b', outcome: 'ok' },
      }),
      nowMs: 2500,
    });
    expect(tabBEdit.state.drafts[0].revision).toBe(2);
    expect(tabBEdit.state.drafts[0].body).toBe('Edited from Tab B');
    expect(tabBEdit.state.drafts[0].token).toBe('tok_tab_b_r2');
    expect(Object.keys(tabBEdit.state.drafts[0].pendingActions)).toHaveLength(0);
    expect(Object.keys(tabBEdit.state.activeTimerIds)).toHaveLength(0);
    expect(tabBEdit.effects).toEqual([{ kind: 'clear_timer', actionId: 'act_edit_t' }]);
  });
});

describe('W6 late-confirmation status for unconfirmed blank-composer submissions', () => {
  const lateFixturePath = resolve(
    process.cwd(),
    '../pkg/voiceproto/testdata/draft_restoration_late_receipt_vectors.json'
  );
  const lateFile = JSON.parse(readFileSync(lateFixturePath, 'utf8')) as {
    vectors: Array<{
      id: string;
      slice: string;
      initial_state: { connected: boolean; draft_granted: boolean; user_id: string };
      steps: Array<{
        event: {
          kind: string;
          msg?: Record<string, unknown>;
          actionId?: string;
          agentId?: string;
          body?: string;
          recipientLabel?: string;
          projectLabel?: string;
          offerDraftId?: string;
          userId?: string;
        };
        expect: {
          composer_phase?: string;
          submission_action_id?: string;
          submission_status?: string;
          submission_consumed?: boolean;
          submission_dismissed?: boolean;
          remembered_count?: number;
          active_timers?: number;
          user_composed_sends?: number;
          dispatches?: number;
          effects: {
            wire_sent: string[];
            timers_armed: number;
            timers_cleared: number;
          };
        };
      }>;
    }>;
  };

  function submitAndTimeout(
    base: VoiceDraftMachineState,
    actionId: string,
    body = 'Hello',
    recipientLabel = 'Build',
    projectLabel = 'Atlas'
  ): VoiceDraftMachineState {
    let st = reduceVoiceDraftState(base, { kind: 'user.composer_open' }).state;
    st = reduceVoiceDraftState(st, {
      kind: 'user.composer_submit',
      actionId,
      agentId: '11111111-1111-1111-1111-111111111111',
      body,
      recipientLabel,
      projectLabel,
      nowMs: 10_000,
      connected: true,
      draftGranted: true,
    }).state;
    return reduceVoiceDraftState(st, { kind: 'timer.timeout', actionId }).state;
  }

  it('replays every W6 fixture from draft_restoration_late_receipt_vectors.json verbatim', () => {
    expect(lateFile.vectors.length).toBeGreaterThanOrEqual(4);
    for (const fx of lateFile.vectors) {
      let state = createInitialVoiceDraftMachineState(1, fx.initial_state.user_id);
      const terminals = new Map<string, VoiceDraftDisplayState>();

      for (let i = 0; i < fx.steps.length; i++) {
        const step = fx.steps[i];
        const ev = step.event;
        const nowMs = 20_000 + i * 100;
        let result: ReturnType<typeof reduceVoiceDraftState>;

        switch (ev.kind) {
          case 'wire.draft_update':
            result = reduceVoiceDraftState(state, {
              kind: 'wire.draft_update',
              msg: decodeServerMessage(JSON.stringify(ev.msg), {
                draftGranted: true,
              }) as DraftUpdateMessage,
              nowMs,
            });
            break;
          case 'wire.tool_result':
            result = reduceVoiceDraftState(state, {
              kind: 'wire.tool_result',
              msg: ev.msg as unknown as ToolResultMessage,
            });
            break;
          case 'user.composer_open':
            result = reduceVoiceDraftState(state, {
              kind: 'user.composer_open',
              ...(ev.offerDraftId ? { offerDraftId: ev.offerDraftId } : {}),
            });
            break;
          case 'user.composer_submit':
            result = reduceVoiceDraftState(state, {
              kind: 'user.composer_submit',
              actionId: ev.actionId!,
              agentId: ev.agentId!,
              body: ev.body!,
              recipientLabel: ev.recipientLabel ?? '',
              ...(ev.projectLabel ? { projectLabel: ev.projectLabel } : {}),
              ...(ev.offerDraftId ? { offerDraftId: ev.offerDraftId } : {}),
              nowMs,
              connected: fx.initial_state.connected,
              draftGranted: fx.initial_state.draft_granted,
            });
            break;
          case 'user.composer_cancel':
            result = reduceVoiceDraftState(state, { kind: 'user.composer_cancel' });
            break;
          case 'timer.timeout':
            result = reduceVoiceDraftState(state, {
              kind: 'timer.timeout',
              actionId: ev.actionId!,
            });
            break;
          case 'session.identity_changed':
            result = reduceVoiceDraftState(state, {
              kind: 'session.identity_changed',
              userId: ev.userId,
            });
            break;
          default:
            throw new Error(`Unexpected W6 fixture event kind: ${ev.kind}`);
        }

        state = result.state;
        assertInvariants(state, terminals);
        const exp = step.expect;
        if (exp.composer_phase !== undefined) {
          expect(state.composer.phase, `${fx.id} step ${i}`).toBe(exp.composer_phase);
        }
        if (exp.submission_action_id !== undefined) {
          const entry = state.unconfirmedComposeSubmissions.find(
            (s) => s.actionId === exp.submission_action_id
          );
          expect(entry, `${fx.id} step ${i} entry`).toBeDefined();
          if (exp.submission_status !== undefined) {
            expect(entry!.status, `${fx.id} step ${i} status`).toBe(exp.submission_status);
          }
          if (exp.submission_consumed !== undefined) {
            expect(entry!.consumed, `${fx.id} step ${i} consumed`).toBe(exp.submission_consumed);
          }
          if (exp.submission_dismissed !== undefined) {
            expect(entry!.dismissed, `${fx.id} step ${i} dismissed`).toBe(exp.submission_dismissed);
          }
        }
        if (exp.remembered_count !== undefined) {
          expect(state.unconfirmedComposeSubmissions).toHaveLength(exp.remembered_count);
        }
        if (exp.active_timers !== undefined) {
          expect(Object.keys(state.activeTimerIds)).toHaveLength(exp.active_timers);
        }
        const counters = selectActionCounters(state);
        if (exp.user_composed_sends !== undefined) {
          expect(counters.userComposedSends, `${fx.id} step ${i}`).toBe(exp.user_composed_sends);
        }
        if (exp.dispatches !== undefined) {
          expect(counters.dispatches, `${fx.id} step ${i}`).toBe(exp.dispatches);
        }
        const wireSent = result.effects.flatMap((e) =>
          e.kind === 'send_draft_action' ? [e.payload.action] : []
        );
        expect(wireSent, `${fx.id} step ${i} wire_sent`).toEqual(exp.effects.wire_sent);
        expect(result.effects.filter((e) => e.kind === 'arm_timer')).toHaveLength(
          exp.effects.timers_armed
        );
        expect(result.effects.filter((e) => e.kind === 'clear_timer')).toHaveLength(
          exp.effects.timers_cleared
        );
      }
    }
  });

  it('keeps Delivery unconfirmed when confirmation never arrives and prevents resend after late accepted', () => {
    const timedOut = submitAndTimeout(
      createInitialVoiceDraftMachineState(1, 'usr_1'),
      'act_never',
      'Check logs'
    );
    expect(timedOut.composer.phase).toBe('unconfirmed');
    expect(timedOut.composer.lateStatus).toBe('delivery_unconfirmed');
    expect(timedOut.unconfirmedComposeSubmissions[0].status).toBe('delivery_unconfirmed');
    expect(selectActionCounters(timedOut).userComposedSends).toBe(0);

    // Late accepted transitions to sent with zero wire resend.
    const lateAcc = reduceVoiceDraftState(timedOut, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_never',
        action_id: 'act_never',
        outcome: 'accepted',
        message_id: 'msg_never',
      },
    });
    expect(lateAcc.effects).toEqual([]);
    expect(lateAcc.state.composer.phase).toBe('unconfirmed');
    expect(lateAcc.state.composer.lateStatus).toBe('sent');
    expect(lateAcc.state.composer.notice).toBe('Message sent to Build · Atlas.');
    expect(selectActionCounters(lateAcc.state).userComposedSends).toBe(1);

    // Attempting user.composer_submit while lateStatus === 'sent' is a no-op (never resends).
    const resendAttempt = reduceVoiceDraftState(lateAcc.state, {
      kind: 'user.composer_submit',
      actionId: 'act_resend',
      agentId: '11111111-1111-1111-1111-111111111111',
      body: 'Check logs',
      recipientLabel: 'Build',
      projectLabel: 'Atlas',
      nowMs: 12_000,
      connected: true,
      draftGranted: true,
    });
    expect(resendAttempt.effects).toEqual([]);
    expect(resendAttempt.state).toBe(lateAcc.state);
  });

  it('ignores foreign, other-submission, empty request_id, conflicting request_id, and duplicate receipts; handles denied and ambiguous as Not sent', () => {
    let st = submitAndTimeout(
      createInitialVoiceDraftMachineState(1, 'usr_1'),
      'act_sub_a',
      'Msg A'
    );
    // Second submission opens directly from unconfirmed (so act_sub_a is NOT marked dismissed) and times out.
    st = submitAndTimeout(st, 'act_sub_b', 'Msg B');

    // Late receipt for act_sub_a must NOT mark act_sub_b (currently visible) as Sent!
    const lateA = reduceVoiceDraftState(st, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_sub_a',
        action_id: 'act_sub_a',
        outcome: 'accepted',
        message_id: 'msg_sub_a',
      },
    });
    expect(lateA.effects).toEqual([]);
    expect(lateA.state.composer.unconfirmedActionId).toBe('act_sub_b');
    expect(lateA.state.composer.lateStatus).toBe('delivery_unconfirmed');
    expect(
      lateA.state.unconfirmedComposeSubmissions.find((s) => s.actionId === 'act_sub_a')?.status
    ).toBe('sent');
    expect(
      lateA.state.unconfirmedComposeSubmissions.find((s) => s.actionId === 'act_sub_b')?.status
    ).toBe('delivery_unconfirmed');

    // Empty request_id for act_sub_b is ignored.
    const emptyReq = reduceVoiceDraftState(lateA.state, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: '   ',
        action_id: 'act_sub_b',
        outcome: 'accepted',
        message_id: 'msg_empty',
      },
    });
    expect(emptyReq.state.composer.lateStatus).toBe('delivery_unconfirmed');
    expect(selectActionCounters(emptyReq.state).userComposedSends).toBe(1);

    // Late denied for act_sub_b sets Not sent and consumes entry; replay accepted does nothing.
    const deniedB = reduceVoiceDraftState(emptyReq.state, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_sub_b',
        action_id: 'act_sub_b',
        outcome: 'denied',
        reason: 'unavailable',
      },
    });
    expect(deniedB.effects).toEqual([]);
    expect(deniedB.state.composer.lateStatus).toBe('not_sent');
    expect(deniedB.state.composer.notice).toBe(COMPOSE_LATE_NOT_SENT_NOTICE);
    expect(selectActionCounters(deniedB.state).userComposedSends).toBe(1);

    const replayAccB = reduceVoiceDraftState(deniedB.state, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_sub_b',
        action_id: 'act_sub_b',
        outcome: 'accepted',
        message_id: 'msg_sub_b_replay',
      },
    });
    expect(replayAccB.state.composer.lateStatus).toBe('not_sent');
    expect(selectActionCounters(replayAccB.state).userComposedSends).toBe(1);
  });

  it('enforces bounded memory cap with FIFO eviction and resets remembered entries on identity change and access loss', () => {
    let st = createInitialVoiceDraftMachineState(1, 'usr_1');
    const total = MAX_REMEMBERED_UNCONFIRMED_COMPOSE_SUBMISSIONS + 3;
    for (let i = 1; i <= total; i++) {
      st = submitAndTimeout(st, `act_cap_${i}`, `Message ${i}`);
      st = reduceVoiceDraftState(st, { kind: 'user.composer_cancel' }).state;
    }

    expect(st.unconfirmedComposeSubmissions).toHaveLength(
      MAX_REMEMBERED_UNCONFIRMED_COMPOSE_SUBMISSIONS
    );
    // Oldest 3 entries (1, 2, 3) were evicted; entry 4 is oldest retained, entry `total` is newest.
    expect(st.unconfirmedComposeSubmissions[0].actionId).toBe('act_cap_4');
    expect(
      st.unconfirmedComposeSubmissions[MAX_REMEMBERED_UNCONFIRMED_COMPOSE_SUBMISSIONS - 1].actionId
    ).toBe(`act_cap_${total}`);

    // Late receipt for an evicted submission is ignored.
    const evictedLate = reduceVoiceDraftState(st, {
      kind: 'wire.tool_result',
      msg: {
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_evicted',
        action_id: 'act_cap_1',
        outcome: 'accepted',
        message_id: 'msg_evicted',
      },
    });
    expect(selectActionCounters(evictedLate.state).userComposedSends).toBe(0);

    // Identity change clears all remembered entries.
    const afterIdChange = reduceVoiceDraftState(st, {
      kind: 'session.identity_changed',
      userId: 'usr_2',
    });
    expect(afterIdChange.state.unconfirmedComposeSubmissions).toHaveLength(0);

    // Access loss and unauthorized session.error also clear remembered entries.
    const afterAccessLoss = reduceVoiceDraftState(st, { kind: 'session.access_lost' });
    expect(afterAccessLoss.state.unconfirmedComposeSubmissions).toHaveLength(0);

    const afterUnauthorized = reduceVoiceDraftState(st, {
      kind: 'wire.session_error',
      code: 'unauthorized',
    });
    expect(afterUnauthorized.state.unconfirmedComposeSubmissions).toHaveLength(0);

    // Transport close remembers active submitting compose without clearing prior entries for same user.
    let discSt = submitAndTimeout(createInitialVoiceDraftMachineState(1, 'usr_1'), 'act_disc_1');
    discSt = reduceVoiceDraftState(discSt, { kind: 'user.composer_cancel' }).state;
    discSt = reduceVoiceDraftState(discSt, { kind: 'user.composer_open' }).state;
    discSt = reduceVoiceDraftState(discSt, {
      kind: 'user.composer_submit',
      actionId: 'act_disc_2',
      agentId: '11111111-1111-1111-1111-111111111111',
      body: 'Mid-flight disconnect',
      recipientLabel: 'Build',
      projectLabel: 'Atlas',
      nowMs: 10_000,
      connected: true,
      draftGranted: true,
    }).state;
    discSt = reduceVoiceDraftState(discSt, { kind: 'transport.close' }).state;
    expect(discSt.unconfirmedComposeSubmissions.map((s) => s.actionId)).toEqual([
      'act_disc_1',
      'act_disc_2',
    ]);
    expect(discSt.composer.phase).toBe('unconfirmed');
    expect(discSt.composer.unconfirmedActionId).toBe('act_disc_2');
  });
});
