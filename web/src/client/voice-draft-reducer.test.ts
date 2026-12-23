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
  createInitialVoiceDraftMachineState,
  isTerminalDraftState,
  reduceVoiceDraftState,
  selectActionCounters,
  type VoiceDraftEvent,
  type VoiceDraftMachineState,
} from './voice-draft-reducer.js';
import {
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
  'user.edit',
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
  expect(new Set(Object.keys(state.activeTimerIds))).toEqual(expectedTimers);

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
    actions: ['cancel', 'dismiss'],
    token: 'tok_1',
    request_id: 'req_1',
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
        } else if (roll < 0.55) {
          event = {
            kind: 'user.cancel',
            draftId: pick(['dr_a', 'dr_b']),
            actionId: `act_${actSeq++}`,
            nowMs: 1000 + step * 50,
            connected: rand() < 0.9,
            draftGranted: rand() < 0.9,
          };
        } else if (roll < 0.7) {
          event = {
            kind: 'user.dismiss',
            draftId: pick(['dr_a', 'dr_b']),
            actionId: `act_${actSeq++}`,
            connected: rand() < 0.9,
            draftGranted: rand() < 0.9,
          };
        } else if (roll < 0.85) {
          const timerIds = Object.keys(state.activeTimerIds);
          event = {
            kind: 'timer.timeout',
            actionId: timerIds.length > 0 ? pick(timerIds) : 'act_none',
          };
        } else if (roll < 0.95) {
          event = { kind: 'transport.close' };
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
