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

import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { describe, expect, it } from 'vitest';
import {
  createInitialVoiceDraftMachineState,
  isTerminalDraftState,
  reduceVoiceDraftState,
  selectActionCounters,
  type VoiceDraftEvent,
  type VoiceDraftMachineState,
} from './voice-draft-reducer.js';
import type { DraftUpdateMessage, ToolResultMessage } from './voice-protocol.js';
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

function assertInvariants(
  state: VoiceDraftMachineState,
  terminalSnapshot: Map<string, VoiceDraftDisplayState>
): void {
  // 1. Timer-pending bijection: every pending draft action + active submitting compose has an active timer.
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

  // 2. Cancel is never locked out on a non-terminal draft with no pending cancel.
  for (const d of state.drafts) {
    if (
      d.state === 'draft' &&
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
    request_id: 'req_1',
    ...over,
  };
}

function stateWithDraft(draft: VoiceDraftRecord): VoiceDraftMachineState {
  const base = createInitialVoiceDraftMachineState();
  const timers: Record<string, 'draft' | 'compose'> = {};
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
  const file = JSON.parse(readFileSync(vectorPath, 'utf8')) as ConformanceFile;

  it('loads version 1 vectors and replays every step while preserving all invariants', () => {
    expect(file.version).toBe(1);
    expect(file.vectors.length).toBeGreaterThanOrEqual(6);

    for (const vec of file.vectors) {
      let state = createInitialVoiceDraftMachineState();
      const terminals = new Map<string, VoiceDraftDisplayState>();
      let nowMs = 1_700_000_000_000;

      for (const step of vec.steps) {
        nowMs += 100;
        const ev = step.event;
        let event: VoiceDraftEvent;
        switch (ev.kind) {
          case 'wire.draft_update':
            event = { kind: 'wire.draft_update', msg: ev.msg as DraftUpdateMessage, nowMs };
            break;
          case 'wire.tool_result':
            event = { kind: 'wire.tool_result', msg: ev.msg as ToolResultMessage };
            break;
          case 'user.send':
            event = {
              kind: 'user.send',
              draftId: String(ev.draftId),
              actionId: String(ev.actionId),
              nowMs,
              connected: true,
              draftGranted: true,
            };
            break;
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
          case 'user.check_status':
            event = {
              kind: 'user.check_status',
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
          case 'user.composer_open':
            event = {
              kind: 'user.composer_open',
              ...(typeof ev.offerDraftId === 'string' ? { offerDraftId: ev.offerDraftId } : {}),
              connected: true,
              draftGranted: true,
            };
            break;
          case 'user.composer_submit':
            event = {
              kind: 'user.composer_submit',
              actionId: String(ev.actionId),
              agentId: String(ev.agentId),
              body: String(ev.body),
              recipientLabel: String(ev.recipientLabel),
              ...(typeof ev.offerDraftId === 'string' ? { offerDraftId: ev.offerDraftId } : {}),
              nowMs,
              connected: true,
              draftGranted: true,
            };
            break;
          case 'user.composer_cancel':
            event = { kind: 'user.composer_cancel' };
            break;
          case 'timer.timeout':
            event = { kind: 'timer.timeout', actionId: String(ev.actionId) };
            break;
          default:
            throw new Error(`Unsupported vector event kind: ${String(ev.kind)}`);
        }

        const res = reduceVoiceDraftState(state, event);
        state = res.state;
        assertInvariants(state, terminals);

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
        if (exp.composer_phase !== undefined) {
          expect(state.composer.phase).toBe(exp.composer_phase);
        }
        const counters = selectActionCounters(state);
        if (exp.drafts !== undefined) expect(counters.drafts).toBe(exp.drafts);
        if (exp.user_composed_sends !== undefined) {
          expect(counters.userComposedSends).toBe(exp.user_composed_sends);
        }
        if (exp.cancellations !== undefined) expect(counters.cancellations).toBe(exp.cancellations);
        if (exp.dispatches !== undefined) expect(counters.dispatches).toBe(exp.dispatches);
      }
    }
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
          ? ['send', 'edit', 'cancel']
          : st === 'delivery_unconfirmed'
            ? ['check_status', 'dismiss']
            : st === 'composer'
              ? ['compose', 'dismiss']
              : [],
      token: st === 'draft' || st === 'sending' ? 'tok_t' : '',
      requestId: st === 'sending' || st === 'delivery_unconfirmed' ? 'req_t' : 'req_t',
      pendingActions:
        st === 'sending'
          ? {
              act_s: {
                actionId: 'act_s',
                action: 'send',
                revision: 1,
                expectedRequestId: 'req_t',
                sentAtMs: 1000,
              },
            }
          : {},
      receivedAtMs: 1000,
      orderSeq: 1,
    };
  }

  it.each(ALL_DRAFT_STATES)('enforces every user and wire event cell for state "%s"', (st) => {
    const base = stateWithDraft(draftInState(st));

    // user.send
    const sendRes = reduceVoiceDraftState(base, {
      kind: 'user.send',
      draftId: 'dr_t',
      actionId: 'act_u_send',
      nowMs: 2000,
      connected: true,
      draftGranted: true,
    });
    if (st === 'draft') {
      expect(sendRes.state.drafts[0].state).toBe('sending');
      expect(sendRes.effects.map((e) => e.kind)).toEqual(['send_draft_action', 'arm_timer']);
    } else {
      expect(sendRes.state).toBe(base);
      expect(sendRes.effects).toHaveLength(0);
    }

    // user.edit
    const editRes = reduceVoiceDraftState(base, {
      kind: 'user.edit',
      draftId: 'dr_t',
      body: 'Updated',
      actionId: 'act_u_edit',
      nowMs: 2000,
      connected: true,
      draftGranted: true,
    });
    if (st === 'draft') {
      expect(editRes.state.drafts[0].pendingActions.act_u_edit).toBeDefined();
      expect(editRes.effects.map((e) => e.kind)).toEqual(['send_draft_action', 'arm_timer']);
    } else {
      expect(editRes.state).toBe(base);
    }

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
      expect(cancelRes.state.drafts[0].pendingActions.act_u_cancel).toBeDefined();
      expect(cancelRes.effects.map((e) => e.kind)).toEqual(['send_draft_action', 'arm_timer']);
    } else {
      expect(cancelRes.state).toBe(base);
    }

    // user.check_status
    const chkRes = reduceVoiceDraftState(base, {
      kind: 'user.check_status',
      draftId: 'dr_t',
      actionId: 'act_u_chk',
      nowMs: 2000,
      connected: true,
      draftGranted: true,
    });
    if (st === 'delivery_unconfirmed') {
      expect(chkRes.state.drafts[0].pendingActions.act_u_chk).toBeDefined();
    } else {
      expect(chkRes.state).toBe(base);
    }

    // user.dismiss
    const disRes = reduceVoiceDraftState(base, {
      kind: 'user.dismiss',
      draftId: 'dr_t',
      actionId: 'act_u_dis',
      connected: true,
      draftGranted: true,
    });
    if (st === 'delivery_unconfirmed' || st === 'composer') {
      expect(disRes.state.drafts[0].dismissed).toBe(true);
    } else {
      expect(disRes.state).toBe(base);
    }

    // stale seq draft.update ignored in all states
    const staleRes = reduceVoiceDraftState(base, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({ draft_id: 'dr_t', seq: 1, state: 'expired', actions: [] }),
      nowMs: 2000,
    });
    expect(staleRes.state.drafts[0].state).toBe(st);

    // transport.close
    const closeRes = reduceVoiceDraftState(base, { kind: 'transport.close' });
    expect(Object.keys(closeRes.state.activeTimerIds)).toHaveLength(0);
    if (st === 'draft' || st === 'composer') {
      expect(closeRes.state.drafts[0].state).toBe('unavailable');
    } else if (st === 'sending') {
      expect(closeRes.state.drafts[0].state).toBe('delivery_unconfirmed');
    } else {
      expect(closeRes.state.drafts[0].state).toBe(st);
    }
  });

  it('settles check_status immediately on delivery_unconfirmed + last_action(ok) without automatic-reconciliation promise', () => {
    const base = stateWithDraft(draftInState('delivery_unconfirmed'));
    const checked = reduceVoiceDraftState(base, {
      kind: 'user.check_status',
      draftId: 'dr_t',
      actionId: 'act_chk_still',
      nowMs: 2000,
      connected: true,
      draftGranted: true,
    });
    expect(Object.keys(checked.state.drafts[0].pendingActions)).toEqual(['act_chk_still']);
    expect(Object.keys(checked.state.activeTimerIds)).toEqual(['act_chk_still']);

    const stillUnc = reduceVoiceDraftState(checked.state, {
      kind: 'wire.draft_update',
      msg: makeDraftUpdate({
        draft_id: 'dr_t',
        seq: 3,
        state: 'delivery_unconfirmed',
        actions: ['check_status', 'dismiss'],
        token: '',
        request_id: 'req_t',
        last_action: { action_id: 'act_chk_still', outcome: 'ok' },
      }),
      nowMs: 2100,
    });
    expect(stillUnc.state.drafts[0].state).toBe('delivery_unconfirmed');
    expect(Object.keys(stillUnc.state.drafts[0].pendingActions)).toHaveLength(0);
    expect(Object.keys(stillUnc.state.activeTimerIds)).toHaveLength(0);
    expect(stillUnc.effects).toContainEqual({ kind: 'clear_timer', actionId: 'act_chk_still' });
    expect(stillUnc.state.drafts[0].inlineRejection).toBe(
      'Still unconfirmed. It may or may not have been sent.'
    );
  });
});

describe('model-based random event-sequence property tests', () => {
  it('preserves all state-machine invariants across 500 seeded random sequences', () => {
    let seed = 0x51a7c0de;
    const rand = (): number => {
      seed = (seed * 1664525 + 1013904223) >>> 0;
      return seed / 0x100000000;
    };
    const pick = <T>(arr: readonly T[]): T => arr[Math.floor(rand() * arr.length)];

    for (let run = 0; run < 500; run++) {
      let state = createInitialVoiceDraftMachineState();
      const terminals = new Map<string, VoiceDraftDisplayState>();
      let seq = 1;
      let actSeq = 1;
      let nowMs = 1_700_000_000_000;

      // Seed initial draft
      state = reduceVoiceDraftState(state, {
        kind: 'wire.draft_update',
        msg: makeDraftUpdate({ draft_id: 'dr_p', seq: seq++, request_id: '' }),
        nowMs,
      }).state;
      assertInvariants(state, terminals);

      for (let step = 0; step < 25; step++) {
        nowMs += 50;
        const d = state.drafts[0];
        const pendingIds = Object.keys(d.pendingActions);
        const timerIds = Object.keys(state.activeTimerIds);
        const roll = rand();

        let event: VoiceDraftEvent;
        if (roll < 0.12) {
          event = {
            kind: 'user.send',
            draftId: 'dr_p',
            actionId: `a_${actSeq++}`,
            nowMs,
            connected: true,
            draftGranted: true,
          };
        } else if (roll < 0.24) {
          event = {
            kind: 'user.edit',
            draftId: 'dr_p',
            body: `Edit ${step}`,
            actionId: `a_${actSeq++}`,
            nowMs,
            connected: true,
            draftGranted: true,
          };
        } else if (roll < 0.36) {
          event = {
            kind: 'user.cancel',
            draftId: 'dr_p',
            actionId: `a_${actSeq++}`,
            nowMs,
            connected: true,
            draftGranted: true,
          };
        } else if (roll < 0.44) {
          event = {
            kind: 'user.check_status',
            draftId: 'dr_p',
            actionId: `a_${actSeq++}`,
            nowMs,
            connected: true,
            draftGranted: true,
          };
        } else if (roll < 0.52) {
          event = {
            kind: 'wire.draft_update',
            msg: makeDraftUpdate({
              draft_id: 'dr_p',
              seq: seq++,
              state: pick([
                'draft',
                'sending',
                'delivery_unconfirmed',
                'accepted',
                'canceled',
                'expired',
                'failed',
              ]),
              request_id: pick(['', 'req_derived', 'req_other']),
              ...(pendingIds.length > 0
                ? {
                    last_action: {
                      action_id: pick(pendingIds),
                      outcome: pick(['ok', 'rejected'] as const),
                      code: 'already_sending',
                    },
                  }
                : {}),
            }),
            nowMs,
          };
        } else if (roll < 0.68) {
          const aid =
            pendingIds.length > 0 && rand() < 0.7 ? pick(pendingIds) : `a_unknown_${step}`;
          event = {
            kind: 'wire.tool_result',
            msg: {
              v: 1,
              type: 'tool.result',
              epoch: 1,
              request_id: pick(['', 'req_derived', 'req_other']),
              action_id: aid,
              outcome: pick(['accepted', 'denied', 'unknown', 'ambiguous']),
              message_id: `msg_${step}`,
            },
          };
        } else if (roll < 0.78 && timerIds.length > 0) {
          event = { kind: 'timer.timeout', actionId: pick(timerIds) };
        } else if (roll < 0.85) {
          event = { kind: 'user.composer_open', connected: true, draftGranted: true };
        } else if (roll < 0.92) {
          event = {
            kind: 'user.composer_submit',
            actionId: `c_${actSeq++}`,
            agentId: '11111111-1111-1111-1111-111111111111',
            body: `Compose ${step}`,
            recipientLabel: 'Build',
            nowMs,
            connected: true,
            draftGranted: true,
          };
        } else if (roll < 0.97) {
          event = { kind: 'user.composer_cancel' };
        } else {
          event = { kind: 'transport.close' };
        }

        state = reduceVoiceDraftState(state, event).state;
        assertInvariants(state, terminals);
      }
    }
  });
});
