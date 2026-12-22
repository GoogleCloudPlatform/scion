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
 * Pure deterministic reducer for Voice Mode drafts and blank composer:
 *   reduceVoiceDraftState(state, event) -> { state, effects }
 *
 * Authoritative state x event table:
 *   /scion-volumes/scratchpad/projects/vm-presend-ground/design/vm-pg-web-reducer-table.md
 *
 * Invariants:
 * - Zero side effects inside the reducer; all wire sends, timer arm/clear, and
 *   compose promise resolutions are emitted as explicit effects.
 * - activeTimerIds is always in 1:1 bijection with all pending draft actions
 *   plus any active submitting compose action.
 * - Non-terminal snapshots with last_action.outcome === "ok" mean
 *   accepted-not-settled: they NEVER clear a pending send/cancel/check_status
 *   or its timer, and they capture non-empty msg.request_id onto
 *   expectedRequestId.
 * - tool.result settles a pending draft action ONLY when BOTH msg.action_id
 *   matches a pending entry AND msg.request_id is non-empty AND equals that
 *   entry's non-empty expectedRequestId.
 * - Terminal draft states (accepted, canceled, expired, failed, unavailable)
 *   are immutable and hold zero pending actions.
 * - Cancel, Dismiss, and Escape are never locked out (including during pending
 *   edit and in-flight compose).
 */

import {
  MAX_DRAFT_BODY_BYTES,
  utf8ByteLength,
  type DraftActionKind,
  type DraftUpdateMessage,
  type SessionErrorCode,
  type ToolResultMessage,
} from './voice-protocol.js';
import type {
  VoiceDraftDisplayState,
  VoiceDraftRecord,
  VoicePendingDraftAction,
} from './voice-feed.js';

export const PENDING_ACTION_TIMEOUT_MS = 30_000;

export type ComposedSendFailureCode =
  | 'unavailable'
  | 'rate_limited'
  | 'delivery_unconfirmed'
  | 'unsupported'
  | 'too_long'
  | 'stopped_waiting';

export type ComposedSendResult =
  | { readonly ok: true; readonly requestId: string; readonly messageId: string }
  | { readonly ok: false; readonly code: ComposedSendFailureCode };

export type VoiceComposerPhase = 'closed' | 'open' | 'submitting' | 'unconfirmed';

export interface VoiceComposerState {
  readonly phase: VoiceComposerPhase;
  readonly offerDraftId: string;
  readonly activeActionId: string | null;
  readonly agentId: string | null;
  readonly recipientLabel: string | null;
  readonly projectLabel?: string | undefined;
  readonly lastNotice: string | null;
}

export interface VoiceActionCounters {
  readonly drafts: number;
  readonly userComposedSends: number;
  readonly cancellations: number;
  readonly dispatches: number;
}

export interface VoiceDraftMachineState {
  readonly drafts: readonly VoiceDraftRecord[];
  readonly composer: VoiceComposerState;
  readonly activeTimerIds: Readonly<Record<string, 'draft' | 'compose'>>;
  readonly seenDraftIds: readonly string[];
  readonly countedCanceledDraftIds: readonly string[];
  readonly countedDispatchedDraftIds: readonly string[];
  readonly userComposedSendsCount: number;
  readonly stoppedComposeActionIds: readonly string[];
  readonly settledActionIds: Readonly<
    Record<string, { readonly outcome: string; readonly code?: string }>
  >;
  readonly nextOrderSeq: number;
}

export type VoiceDraftEffect =
  | {
      readonly kind: 'send_draft_action';
      readonly payload: {
        readonly draftId?: string;
        readonly revision?: number;
        readonly token?: string;
        readonly actionId: string;
        readonly action: DraftActionKind;
        readonly agentId?: string;
        readonly body?: string;
      };
    }
  | {
      readonly kind: 'arm_timer';
      readonly actionId: string;
      readonly scope: 'draft' | 'compose';
      readonly draftId?: string;
    }
  | { readonly kind: 'clear_timer'; readonly actionId: string }
  | {
      readonly kind: 'resolve_compose';
      readonly actionId: string;
      readonly result: ComposedSendResult;
    };

export type VoiceDraftEvent =
  | {
      readonly kind: 'user.send';
      readonly draftId: string;
      readonly actionId: string;
      readonly nowMs: number;
      readonly connected: boolean;
      readonly draftGranted: boolean;
    }
  | {
      readonly kind: 'user.edit';
      readonly draftId: string;
      readonly body: string;
      readonly actionId: string;
      readonly nowMs: number;
      readonly connected: boolean;
      readonly draftGranted: boolean;
    }
  | {
      readonly kind: 'user.cancel';
      readonly draftId: string;
      readonly actionId: string;
      readonly nowMs: number;
      readonly connected: boolean;
      readonly draftGranted: boolean;
    }
  | {
      readonly kind: 'user.check_status';
      readonly draftId: string;
      readonly actionId: string;
      readonly nowMs: number;
      readonly connected: boolean;
      readonly draftGranted: boolean;
    }
  | {
      readonly kind: 'user.dismiss';
      readonly draftId: string;
      readonly actionId: string;
      readonly connected: boolean;
      readonly draftGranted: boolean;
    }
  | {
      readonly kind: 'user.composer_open';
      readonly offerDraftId?: string;
      readonly connected: boolean;
      readonly draftGranted: boolean;
    }
  | {
      readonly kind: 'user.composer_submit';
      readonly actionId: string;
      readonly agentId: string;
      readonly body: string;
      readonly recipientLabel: string;
      readonly projectLabel?: string;
      readonly offerDraftId?: string;
      readonly nowMs: number;
      readonly connected: boolean;
      readonly draftGranted: boolean;
    }
  | { readonly kind: 'user.composer_cancel' }
  | { readonly kind: 'wire.draft_update'; readonly msg: DraftUpdateMessage; readonly nowMs: number }
  | { readonly kind: 'wire.tool_result'; readonly msg: ToolResultMessage }
  | { readonly kind: 'wire.session_error'; readonly code: SessionErrorCode }
  | { readonly kind: 'timer.timeout'; readonly actionId: string }
  | { readonly kind: 'transport.close' }
  | { readonly kind: 'session.teardown' };

export interface VoiceDraftReduceResult {
  readonly state: VoiceDraftMachineState;
  readonly effects: readonly VoiceDraftEffect[];
}

export function isTerminalDraftState(state: VoiceDraftDisplayState): boolean {
  return (
    state === 'accepted' ||
    state === 'canceled' ||
    state === 'expired' ||
    state === 'failed' ||
    state === 'unavailable'
  );
}

export function isRateLimitReason(reason: string | undefined): boolean {
  if (!reason) return false;
  const norm = reason.toLowerCase();
  return norm === 'rate_limited' || norm.includes('rate limit');
}

export function formatDraftRejectionReason(code: string | undefined): string {
  switch (code) {
    case 'already_sending':
      return 'That action no longer applies: already sending';
    case 'already_terminal':
      return 'That action no longer applies: already completed';
    case 'expired':
      return 'That action no longer applies: expired';
    case 'stale_revision':
      return 'That action no longer applies: draft was updated';
    case 'unknown_draft':
      return 'That action no longer applies: draft is no longer available';
    case 'not_allowed':
      return 'That action no longer applies: not allowed';
    default:
      return code ? `That action no longer applies: ${code}` : 'That action no longer applies';
  }
}

export function createInitialVoiceDraftMachineState(nextOrderSeq = 1): VoiceDraftMachineState {
  return {
    drafts: [],
    composer: {
      phase: 'closed',
      offerDraftId: '',
      activeActionId: null,
      agentId: null,
      recipientLabel: null,
      lastNotice: null,
    },
    activeTimerIds: {},
    seenDraftIds: [],
    countedCanceledDraftIds: [],
    countedDispatchedDraftIds: [],
    userComposedSendsCount: 0,
    stoppedComposeActionIds: [],
    settledActionIds: {},
    nextOrderSeq,
  };
}

export function selectActionCounters(state: VoiceDraftMachineState): VoiceActionCounters {
  return {
    drafts: state.seenDraftIds.length,
    userComposedSends: state.userComposedSendsCount,
    cancellations: state.countedCanceledDraftIds.length,
    dispatches: state.countedDispatchedDraftIds.length + state.userComposedSendsCount,
  };
}

function addUnique(list: readonly string[], value: string): readonly string[] {
  return list.includes(value) ? list : [...list, value];
}

function hasPendingAction(draft: VoiceDraftRecord, kind?: DraftActionKind): boolean {
  const entries = Object.values(draft.pendingActions);
  if (kind === undefined) return entries.length > 0;
  return entries.some((p) => p.action === kind);
}

function withTimerArmed(
  timers: Readonly<Record<string, 'draft' | 'compose'>>,
  actionId: string,
  scope: 'draft' | 'compose'
): Readonly<Record<string, 'draft' | 'compose'>> {
  return { ...timers, [actionId]: scope };
}

function withTimersCleared(
  timers: Readonly<Record<string, 'draft' | 'compose'>>,
  actionIds: readonly string[],
  effects: VoiceDraftEffect[]
): Readonly<Record<string, 'draft' | 'compose'>> {
  let changed = false;
  const next: Record<string, 'draft' | 'compose'> = { ...timers };
  for (const id of actionIds) {
    if (Object.prototype.hasOwnProperty.call(next, id)) {
      delete next[id];
      effects.push({ kind: 'clear_timer', actionId: id });
      changed = true;
    }
  }
  return changed ? next : timers;
}

export function reduceVoiceDraftState(
  state: VoiceDraftMachineState,
  event: VoiceDraftEvent
): VoiceDraftReduceResult {
  const effects: VoiceDraftEffect[] = [];

  switch (event.kind) {
    case 'session.teardown': {
      const allTimerIds = Object.keys(state.activeTimerIds);
      for (const id of allTimerIds) {
        effects.push({ kind: 'clear_timer', actionId: id });
      }
      if (state.composer.phase === 'submitting' && state.composer.activeActionId) {
        effects.push({
          kind: 'resolve_compose',
          actionId: state.composer.activeActionId,
          result: { ok: false, code: 'delivery_unconfirmed' },
        });
      }
      return {
        state: createInitialVoiceDraftMachineState(state.nextOrderSeq),
        effects,
      };
    }

    case 'transport.close': {
      const timerIdsToClear: string[] = [];
      let draftsChanged = false;
      const nextDrafts = state.drafts.map((d): VoiceDraftRecord => {
        const pendingIds = Object.keys(d.pendingActions);
        for (const id of pendingIds) timerIdsToClear.push(id);
        if (d.state === 'draft' || d.state === 'composer') {
          draftsChanged = true;
          return { ...d, state: 'unavailable', actions: [], pendingActions: {} };
        }
        if (d.state === 'sending') {
          draftsChanged = true;
          return {
            ...d,
            state: 'delivery_unconfirmed',
            actions: ['check_status', 'dismiss'],
            pendingActions: {},
          };
        }
        if (pendingIds.length > 0) {
          draftsChanged = true;
          return { ...d, pendingActions: {} };
        }
        return d;
      });

      let nextComposer = state.composer;
      if (state.composer.phase === 'submitting' && state.composer.activeActionId) {
        timerIdsToClear.push(state.composer.activeActionId);
        effects.push({
          kind: 'resolve_compose',
          actionId: state.composer.activeActionId,
          result: { ok: false, code: 'delivery_unconfirmed' },
        });
        nextComposer = {
          ...state.composer,
          phase: 'unconfirmed',
          activeActionId: null,
          lastNotice: 'Delivery unconfirmed. It may or may not have been sent.',
        };
      }

      const nextTimers = withTimersCleared(state.activeTimerIds, timerIdsToClear, effects);
      if (
        !draftsChanged &&
        nextComposer === state.composer &&
        nextTimers === state.activeTimerIds &&
        state.stoppedComposeActionIds.length === 0
      ) {
        return { state, effects };
      }
      return {
        state: {
          ...state,
          drafts: draftsChanged ? nextDrafts : state.drafts,
          composer: nextComposer,
          activeTimerIds: nextTimers,
          stoppedComposeActionIds: [],
        },
        effects,
      };
    }

    case 'user.send': {
      if (!event.connected || !event.draftGranted) return { state, effects };
      const idx = state.drafts.findIndex((d) => d.draftId === event.draftId);
      if (idx < 0) return { state, effects };
      const draft = state.drafts[idx];
      if (
        draft.state !== 'draft' ||
        hasPendingAction(draft) ||
        !draft.actions.includes('send') ||
        !draft.token
      ) {
        return { state, effects };
      }
      const pending: VoicePendingDraftAction = {
        actionId: event.actionId,
        action: 'send',
        revision: draft.revision,
        expectedRequestId: draft.requestId.trim(),
        sentAtMs: event.nowMs,
      };
      const nextDrafts = [...state.drafts];
      nextDrafts[idx] = {
        ...draft,
        state: 'sending',
        pendingActions: { ...draft.pendingActions, [event.actionId]: pending },
        inlineRejection: undefined,
      };
      effects.push({
        kind: 'send_draft_action',
        payload: {
          draftId: draft.draftId,
          revision: draft.revision,
          token: draft.token,
          actionId: event.actionId,
          action: 'send',
        },
      });
      effects.push({
        kind: 'arm_timer',
        actionId: event.actionId,
        scope: 'draft',
        draftId: draft.draftId,
      });
      return {
        state: {
          ...state,
          drafts: nextDrafts,
          activeTimerIds: withTimerArmed(state.activeTimerIds, event.actionId, 'draft'),
        },
        effects,
      };
    }

    case 'user.edit': {
      if (!event.connected || !event.draftGranted) return { state, effects };
      const trimmed = event.body.trim();
      if (!trimmed || utf8ByteLength(trimmed) > MAX_DRAFT_BODY_BYTES) return { state, effects };
      const idx = state.drafts.findIndex((d) => d.draftId === event.draftId);
      if (idx < 0) return { state, effects };
      const draft = state.drafts[idx];
      if (
        draft.state !== 'draft' ||
        hasPendingAction(draft) ||
        !draft.actions.includes('edit') ||
        !draft.token
      ) {
        return { state, effects };
      }
      const pending: VoicePendingDraftAction = {
        actionId: event.actionId,
        action: 'edit',
        revision: draft.revision,
        expectedRequestId: '',
        sentAtMs: event.nowMs,
      };
      const nextDrafts = [...state.drafts];
      nextDrafts[idx] = {
        ...draft,
        pendingActions: { ...draft.pendingActions, [event.actionId]: pending },
        inlineRejection: undefined,
      };
      effects.push({
        kind: 'send_draft_action',
        payload: {
          draftId: draft.draftId,
          revision: draft.revision,
          token: draft.token,
          actionId: event.actionId,
          action: 'edit',
          body: trimmed,
        },
      });
      effects.push({
        kind: 'arm_timer',
        actionId: event.actionId,
        scope: 'draft',
        draftId: draft.draftId,
      });
      return {
        state: {
          ...state,
          drafts: nextDrafts,
          activeTimerIds: withTimerArmed(state.activeTimerIds, event.actionId, 'draft'),
        },
        effects,
      };
    }

    case 'user.cancel': {
      if (!event.connected || !event.draftGranted) return { state, effects };
      const idx = state.drafts.findIndex((d) => d.draftId === event.draftId);
      if (idx < 0) return { state, effects };
      const draft = state.drafts[idx];
      // Cancel is permitted on draft (including while edit is pending) and sending, unless a cancel is already in flight.
      if (
        (draft.state !== 'draft' && draft.state !== 'sending') ||
        hasPendingAction(draft, 'cancel') ||
        !draft.token
      ) {
        return { state, effects };
      }
      const pending: VoicePendingDraftAction = {
        actionId: event.actionId,
        action: 'cancel',
        revision: draft.revision,
        expectedRequestId: '',
        sentAtMs: event.nowMs,
      };
      const nextDrafts = [...state.drafts];
      nextDrafts[idx] = {
        ...draft,
        pendingActions: { ...draft.pendingActions, [event.actionId]: pending },
        inlineRejection: undefined,
      };
      effects.push({
        kind: 'send_draft_action',
        payload: {
          draftId: draft.draftId,
          revision: draft.revision,
          token: draft.token,
          actionId: event.actionId,
          action: 'cancel',
        },
      });
      effects.push({
        kind: 'arm_timer',
        actionId: event.actionId,
        scope: 'draft',
        draftId: draft.draftId,
      });
      return {
        state: {
          ...state,
          drafts: nextDrafts,
          activeTimerIds: withTimerArmed(state.activeTimerIds, event.actionId, 'draft'),
        },
        effects,
      };
    }

    case 'user.check_status': {
      if (!event.connected || !event.draftGranted) return { state, effects };
      const idx = state.drafts.findIndex((d) => d.draftId === event.draftId);
      if (idx < 0) return { state, effects };
      const draft = state.drafts[idx];
      if (
        draft.state !== 'delivery_unconfirmed' ||
        hasPendingAction(draft, 'check_status') ||
        !draft.actions.includes('check_status')
      ) {
        return { state, effects };
      }
      const pending: VoicePendingDraftAction = {
        actionId: event.actionId,
        action: 'check_status',
        revision: draft.revision,
        expectedRequestId: draft.requestId.trim(),
        sentAtMs: event.nowMs,
      };
      const nextDrafts = [...state.drafts];
      nextDrafts[idx] = {
        ...draft,
        pendingActions: { ...draft.pendingActions, [event.actionId]: pending },
        inlineRejection: undefined,
      };
      effects.push({
        kind: 'send_draft_action',
        payload: {
          draftId: draft.draftId,
          revision: draft.revision,
          actionId: event.actionId,
          action: 'check_status',
        },
      });
      effects.push({
        kind: 'arm_timer',
        actionId: event.actionId,
        scope: 'draft',
        draftId: draft.draftId,
      });
      return {
        state: {
          ...state,
          drafts: nextDrafts,
          activeTimerIds: withTimerArmed(state.activeTimerIds, event.actionId, 'draft'),
        },
        effects,
      };
    }

    case 'user.dismiss': {
      const idx = state.drafts.findIndex((d) => d.draftId === event.draftId);
      if (idx < 0) return { state, effects };
      const draft = state.drafts[idx];
      if (draft.state !== 'delivery_unconfirmed' && draft.state !== 'composer') {
        return { state, effects };
      }
      const pendingIds = Object.keys(draft.pendingActions);
      const nextTimers = withTimersCleared(state.activeTimerIds, pendingIds, effects);
      if (event.connected && event.draftGranted) {
        effects.push({
          kind: 'send_draft_action',
          payload: {
            draftId: draft.draftId,
            revision: draft.revision,
            actionId: event.actionId,
            action: 'dismiss',
          },
        });
      }
      const nextDrafts = [...state.drafts];
      nextDrafts[idx] = {
        ...draft,
        dismissed: true,
        pendingActions: {},
      };
      return {
        state: {
          ...state,
          drafts: nextDrafts,
          activeTimerIds: nextTimers,
        },
        effects,
      };
    }

    case 'user.composer_open': {
      if (event.connected && !event.draftGranted) return { state, effects };
      if (state.composer.phase === 'submitting') return { state, effects };
      return {
        state: {
          ...state,
          composer: {
            phase: 'open',
            offerDraftId: event.offerDraftId ?? '',
            activeActionId: null,
            agentId: null,
            recipientLabel: null,
            lastNotice: null,
          },
        },
        effects,
      };
    }

    case 'user.composer_submit': {
      const agentId = event.agentId.trim();
      const body = event.body.trim();
      if (!agentId || !body) {
        effects.push({
          kind: 'resolve_compose',
          actionId: event.actionId,
          result: { ok: false, code: 'unavailable' },
        });
        return { state, effects };
      }
      if (utf8ByteLength(body) > MAX_DRAFT_BODY_BYTES) {
        effects.push({
          kind: 'resolve_compose',
          actionId: event.actionId,
          result: { ok: false, code: 'too_long' },
        });
        return { state, effects };
      }
      if (!event.connected) {
        effects.push({
          kind: 'resolve_compose',
          actionId: event.actionId,
          result: { ok: false, code: 'delivery_unconfirmed' },
        });
        return {
          state: {
            ...state,
            composer: {
              ...state.composer,
              phase: 'unconfirmed',
              lastNotice: 'Delivery unconfirmed. It may or may not have been sent.',
            },
          },
          effects,
        };
      }
      if (!event.draftGranted) {
        effects.push({
          kind: 'resolve_compose',
          actionId: event.actionId,
          result: { ok: false, code: 'unsupported' },
        });
        return { state, effects };
      }
      if (state.composer.phase === 'submitting') {
        effects.push({
          kind: 'resolve_compose',
          actionId: event.actionId,
          result: { ok: false, code: 'unavailable' },
        });
        return { state, effects };
      }

      const offerId = event.offerDraftId || state.composer.offerDraftId || '';
      const offerExists = offerId !== '' && state.drafts.some((d) => d.draftId === offerId);

      effects.push({
        kind: 'send_draft_action',
        payload: {
          actionId: event.actionId,
          action: 'compose',
          agentId,
          body,
          ...(offerExists ? { draftId: offerId } : {}),
        },
      });
      effects.push({
        kind: 'arm_timer',
        actionId: event.actionId,
        scope: 'compose',
      });
      return {
        state: {
          ...state,
          composer: {
            phase: 'submitting',
            offerDraftId: offerExists ? offerId : '',
            activeActionId: event.actionId,
            agentId,
            recipientLabel: event.recipientLabel,
            ...(event.projectLabel ? { projectLabel: event.projectLabel } : {}),
            lastNotice: null,
          },
          activeTimerIds: withTimerArmed(state.activeTimerIds, event.actionId, 'compose'),
        },
        effects,
      };
    }

    case 'user.composer_cancel': {
      if (state.composer.phase === 'closed') return { state, effects };
      if (state.composer.phase === 'submitting' && state.composer.activeActionId) {
        const actionId = state.composer.activeActionId;
        const nextTimers = withTimersCleared(state.activeTimerIds, [actionId], effects);
        effects.push({
          kind: 'resolve_compose',
          actionId,
          result: { ok: false, code: 'stopped_waiting' },
        });
        return {
          state: {
            ...state,
            composer: {
              phase: 'closed',
              offerDraftId: '',
              activeActionId: null,
              agentId: null,
              recipientLabel: null,
              lastNotice: 'Stopped waiting. The message may still be sent.',
            },
            activeTimerIds: nextTimers,
            stoppedComposeActionIds: addUnique(state.stoppedComposeActionIds, actionId),
          },
          effects,
        };
      }
      return {
        state: {
          ...state,
          composer: {
            phase: 'closed',
            offerDraftId: '',
            activeActionId: null,
            agentId: null,
            recipientLabel: null,
            lastNotice: null,
          },
        },
        effects,
      };
    }

    case 'wire.draft_update': {
      const msg = event.msg;
      const existingIdx = state.drafts.findIndex((d) => d.draftId === msg.draft_id);
      const existing = existingIdx >= 0 ? state.drafts[existingIdx] : undefined;

      let nextTimers = state.activeTimerIds;
      let nextComposer = state.composer;
      let nextSettled = state.settledActionIds;

      if (msg.last_action) {
        nextSettled = {
          ...state.settledActionIds,
          [msg.last_action.action_id]: {
            outcome: msg.last_action.outcome,
            ...(msg.last_action.code ? { code: msg.last_action.code } : {}),
          },
        };
        if (
          state.composer.phase === 'submitting' &&
          state.composer.activeActionId === msg.last_action.action_id &&
          msg.last_action.outcome === 'rejected'
        ) {
          nextTimers = withTimersCleared(nextTimers, [msg.last_action.action_id], effects);
          effects.push({
            kind: 'resolve_compose',
            actionId: msg.last_action.action_id,
            result: {
              ok: false,
              code: isRateLimitReason(msg.last_action.code) ? 'rate_limited' : 'unavailable',
            },
          });
          nextComposer = {
            ...state.composer,
            phase: 'open',
            activeActionId: null,
            lastNotice: null,
          };
        }
      }

      // Ignore unknown-draft rejection echoes with no labels/body so phantom cards never appear.
      if (
        !existing &&
        isTerminalDraftState(msg.state) &&
        !msg.recipient_label &&
        !msg.body &&
        msg.last_action?.code === 'unknown_draft'
      ) {
        if (
          nextTimers === state.activeTimerIds &&
          nextComposer === state.composer &&
          nextSettled === state.settledActionIds
        ) {
          return { state, effects };
        }
        return {
          state: {
            ...state,
            activeTimerIds: nextTimers,
            composer: nextComposer,
            settledActionIds: nextSettled,
          },
          effects,
        };
      }

      // Monotonic seq guard and terminal immutability.
      if (existing && (msg.seq < existing.seq || isTerminalDraftState(existing.state))) {
        if (
          nextTimers === state.activeTimerIds &&
          nextComposer === state.composer &&
          nextSettled === state.settledActionIds
        ) {
          return { state, effects };
        }
        return {
          state: {
            ...state,
            activeTimerIds: nextTimers,
            composer: nextComposer,
            settledActionIds: nextSettled,
          },
          effects,
        };
      }

      const nextSeen =
        msg.state !== 'composer' ? addUnique(state.seenDraftIds, msg.draft_id) : state.seenDraftIds;
      const nextCanceled =
        msg.state === 'canceled'
          ? addUnique(state.countedCanceledDraftIds, msg.draft_id)
          : state.countedCanceledDraftIds;
      const nextDispatched =
        msg.state === 'accepted'
          ? addUnique(state.countedDispatchedDraftIds, msg.draft_id)
          : state.countedDispatchedDraftIds;

      const isTerminal = isTerminalDraftState(msg.state);
      const nextPending: Record<string, VoicePendingDraftAction> = {};
      const clearedTimerIds: string[] = [];
      let checkStatusStillUnconfirmed = false;

      if (existing) {
        for (const [id, pending] of Object.entries(existing.pendingActions)) {
          // Rule 2: terminal snapshot clears all pending actions.
          if (isTerminal) {
            clearedTimerIds.push(id);
            continue;
          }
          // Rejected last_action settles ONLY that rejected action.
          if (msg.last_action?.action_id === id && msg.last_action.outcome === 'rejected') {
            clearedTimerIds.push(id);
            continue;
          }
          // Read-only check_status answered with delivery_unconfirmed + last_action(ok) settles
          // that check_status immediately so the button re-enables with truthful still-unconfirmed copy.
          if (
            msg.state === 'delivery_unconfirmed' &&
            pending.action === 'check_status' &&
            msg.last_action?.action_id === id &&
            msg.last_action.outcome === 'ok'
          ) {
            clearedTimerIds.push(id);
            checkStatusStillUnconfirmed = true;
            continue;
          }
          // Newer revision supersedes actions targeting older revisions (e.g. completed edit).
          if (msg.revision > pending.revision) {
            clearedTimerIds.push(id);
            continue;
          }
          // Non-terminal last_action(outcome === "ok") on send/cancel means accepted-not-settled:
          // keep pending action and its timer, and capture the derived non-empty request_id.
          const derivedReqId = msg.request_id.trim();
          nextPending[id] =
            derivedReqId && !pending.expectedRequestId
              ? { ...pending, expectedRequestId: derivedReqId }
              : pending;
        }
      }

      nextTimers = withTimersCleared(nextTimers, clearedTimerIds, effects);

      const inlineRejection =
        msg.last_action?.outcome === 'rejected'
          ? formatDraftRejectionReason(msg.last_action.code)
          : checkStatusStillUnconfirmed
            ? 'Still unconfirmed. It may or may not have been sent.'
            : msg.last_action?.outcome === 'ok' || (existing && msg.revision > existing.revision)
              ? undefined
              : existing?.inlineRejection;

      const orderSeq = existing?.orderSeq ?? state.nextOrderSeq;
      const nextOrderSeq = existing ? state.nextOrderSeq : state.nextOrderSeq + 1;

      const record: VoiceDraftRecord = {
        draftId: msg.draft_id,
        revision: msg.revision,
        seq: msg.seq,
        state: msg.state,
        recipientLabel: msg.state === 'composer' ? '' : msg.recipient_label,
        projectLabel: msg.state === 'composer' ? '' : msg.project_label,
        body: msg.state === 'composer' ? '' : msg.body,
        ...(msg.reason_category ? { reasonCategory: msg.reason_category } : {}),
        ...(msg.expires_at ? { expiresAt: msg.expires_at } : {}),
        actions: [...msg.actions],
        token: msg.token,
        requestId: msg.request_id,
        ...(msg.message_id ? { messageId: msg.message_id } : {}),
        ...(msg.failure_code ? { failureCode: msg.failure_code } : {}),
        ...(msg.cancel_reason ? { cancelReason: msg.cancel_reason } : {}),
        ...(msg.last_action ? { lastAction: msg.last_action } : {}),
        pendingActions: nextPending,
        ...(inlineRejection ? { inlineRejection } : {}),
        ...(existing?.dismissed ? { dismissed: true } : {}),
        receivedAtMs: existing?.receivedAtMs ?? event.nowMs,
        orderSeq,
      };

      const nextDrafts = [...state.drafts];
      if (existingIdx >= 0) {
        nextDrafts[existingIdx] = record;
      } else {
        nextDrafts.unshift(record);
      }

      return {
        state: {
          ...state,
          drafts: nextDrafts,
          composer: nextComposer,
          activeTimerIds: nextTimers,
          seenDraftIds: nextSeen,
          countedCanceledDraftIds: nextCanceled,
          countedDispatchedDraftIds: nextDispatched,
          settledActionIds: nextSettled,
          nextOrderSeq,
        },
        effects,
      };
    }

    case 'wire.tool_result': {
      const msg = event.msg;
      const actionId = msg.action_id?.trim() ?? '';
      const reqId = msg.request_id?.trim() ?? '';
      if (!actionId || !reqId) return { state, effects };

      const nextSettled = {
        ...state.settledActionIds,
        [actionId]: {
          outcome: msg.outcome,
          ...(msg.reason ? { code: msg.reason } : {}),
        },
      };

      let nextTimers = state.activeTimerIds;
      let nextComposer = state.composer;
      let nextUserComposed = state.userComposedSendsCount;
      let nextStoppedCompose = state.stoppedComposeActionIds;
      let nextDrafts = state.drafts;
      let nextDispatched = state.countedDispatchedDraftIds;

      // 1a. Active submitting compose matching exact action_id (with non-empty request_id).
      if (state.composer.phase === 'submitting' && state.composer.activeActionId === actionId) {
        nextTimers = withTimersCleared(nextTimers, [actionId], effects);
        if (msg.outcome === 'accepted') {
          nextUserComposed++;
          if (state.composer.offerDraftId) {
            const offerId = state.composer.offerDraftId;
            nextDrafts = nextDrafts.map((d) =>
              d.draftId === offerId ? { ...d, dismissed: true, pendingActions: {} } : d
            );
          }
          effects.push({
            kind: 'resolve_compose',
            actionId,
            result: {
              ok: true,
              requestId: reqId,
              messageId: msg.message_id || reqId,
            },
          });
          nextComposer = {
            phase: 'closed',
            offerDraftId: '',
            activeActionId: null,
            agentId: null,
            recipientLabel: null,
            lastNotice: null,
          };
        } else if (msg.outcome === 'denied') {
          const code = isRateLimitReason(msg.reason) ? 'rate_limited' : 'unavailable';
          effects.push({ kind: 'resolve_compose', actionId, result: { ok: false, code } });
          nextComposer = { ...state.composer, phase: 'open', activeActionId: null };
        } else if (msg.outcome === 'unknown') {
          effects.push({
            kind: 'resolve_compose',
            actionId,
            result: { ok: false, code: 'delivery_unconfirmed' },
          });
          nextComposer = {
            ...state.composer,
            phase: 'unconfirmed',
            activeActionId: null,
            lastNotice: 'Delivery unconfirmed. It may or may not have been sent.',
          };
        } else {
          effects.push({
            kind: 'resolve_compose',
            actionId,
            result: { ok: false, code: 'unavailable' },
          });
          nextComposer = { ...state.composer, phase: 'open', activeActionId: null };
        }
      } else if (state.stoppedComposeActionIds.includes(actionId)) {
        // 1b. Late receipt for a compose the user stopped waiting on: account truthfully once.
        nextStoppedCompose = state.stoppedComposeActionIds.filter((id) => id !== actionId);
        if (msg.outcome === 'accepted') {
          nextUserComposed++;
        }
      }

      // 2. Draft pending action settlement: requires BOTH exact action_id AND non-empty matching request_id.
      const matchingIdx = nextDrafts.findIndex((d) => {
        if (isTerminalDraftState(d.state)) return false;
        const pending = d.pendingActions[actionId];
        if (!pending) return false;
        const expectedReqId = pending.expectedRequestId.trim() || d.requestId.trim();
        return expectedReqId !== '' && expectedReqId === reqId;
      });

      if (matchingIdx >= 0) {
        const draft = nextDrafts[matchingIdx];
        const settledPending = draft.pendingActions[actionId];
        const remainingPending: Record<string, VoicePendingDraftAction> = {
          ...draft.pendingActions,
        };
        delete remainingPending[actionId];
        const timersToClear = [actionId];

        let nextState: VoiceDraftDisplayState = draft.state;
        let nextActions = draft.actions;
        let nextFailureCode = draft.failureCode;
        let nextMessageId = draft.messageId;

        if (settledPending.action === 'send') {
          if (msg.outcome === 'accepted') {
            nextState = 'accepted';
            nextActions = [];
            if (msg.message_id) nextMessageId = msg.message_id;
            nextDispatched = addUnique(nextDispatched, draft.draftId);
          } else if (msg.outcome === 'denied') {
            nextState = 'failed';
            nextActions = [];
            nextFailureCode = isRateLimitReason(msg.reason) ? 'rate_limited' : 'unavailable';
          } else if (msg.outcome === 'unknown') {
            nextState = 'delivery_unconfirmed';
            nextActions = ['check_status', 'dismiss'];
          } else if (msg.outcome === 'ambiguous') {
            nextState = 'failed';
            nextActions = [];
            nextFailureCode = 'stale_destination';
          }
        } else if (settledPending.action === 'check_status' && msg.outcome === 'accepted') {
          nextState = 'accepted';
          nextActions = [];
          if (msg.message_id) nextMessageId = msg.message_id;
          nextDispatched = addUnique(nextDispatched, draft.draftId);
        }

        // Terminal transition clears all remaining pending actions & timers on that draft.
        let finalPending: Readonly<Record<string, VoicePendingDraftAction>> = remainingPending;
        if (isTerminalDraftState(nextState)) {
          for (const remId of Object.keys(remainingPending)) {
            timersToClear.push(remId);
          }
          finalPending = {};
        }

        nextTimers = withTimersCleared(nextTimers, timersToClear, effects);
        const updatedDrafts = [...nextDrafts];
        updatedDrafts[matchingIdx] = {
          ...draft,
          state: nextState,
          actions: nextActions,
          pendingActions: finalPending,
          ...(nextMessageId ? { messageId: nextMessageId } : {}),
          ...(nextFailureCode ? { failureCode: nextFailureCode } : {}),
        };
        nextDrafts = updatedDrafts;
      }

      return {
        state: {
          ...state,
          drafts: nextDrafts,
          composer: nextComposer,
          activeTimerIds: nextTimers,
          countedDispatchedDraftIds: nextDispatched,
          userComposedSendsCount: nextUserComposed,
          stoppedComposeActionIds: nextStoppedCompose,
          settledActionIds: nextSettled,
        },
        effects,
      };
    }

    case 'wire.session_error': {
      if (
        state.composer.phase === 'submitting' &&
        state.composer.activeActionId &&
        (event.code === 'invalid_message' ||
          event.code === 'policy_violation' ||
          event.code === 'forbidden' ||
          event.code === 'unauthorized')
      ) {
        const actionId = state.composer.activeActionId;
        const nextTimers = withTimersCleared(state.activeTimerIds, [actionId], effects);
        effects.push({
          kind: 'resolve_compose',
          actionId,
          result: { ok: false, code: 'unavailable' },
        });
        return {
          state: {
            ...state,
            composer: { ...state.composer, phase: 'open', activeActionId: null },
            activeTimerIds: nextTimers,
          },
          effects,
        };
      }
      return { state, effects };
    }

    case 'timer.timeout': {
      const actionId = event.actionId;
      if (!Object.prototype.hasOwnProperty.call(state.activeTimerIds, actionId)) {
        return { state, effects };
      }
      const nextTimers: Record<string, 'draft' | 'compose'> = { ...state.activeTimerIds };
      delete nextTimers[actionId];

      // 1. Compose timeout
      if (state.composer.phase === 'submitting' && state.composer.activeActionId === actionId) {
        effects.push({
          kind: 'resolve_compose',
          actionId,
          result: { ok: false, code: 'delivery_unconfirmed' },
        });
        return {
          state: {
            ...state,
            composer: {
              ...state.composer,
              phase: 'unconfirmed',
              activeActionId: null,
              lastNotice: 'Delivery unconfirmed. It may or may not have been sent.',
            },
            activeTimerIds: nextTimers,
          },
          effects,
        };
      }

      // 2. Draft action timeout
      const idx = state.drafts.findIndex((d) =>
        Object.prototype.hasOwnProperty.call(d.pendingActions, actionId)
      );
      if (idx < 0) {
        return { state: { ...state, activeTimerIds: nextTimers }, effects };
      }
      const draft = state.drafts[idx];
      const timedOut = draft.pendingActions[actionId];
      const remaining: Record<string, VoicePendingDraftAction> = { ...draft.pendingActions };
      delete remaining[actionId];
      const nextDrafts = [...state.drafts];
      if (timedOut.action === 'send' && draft.state === 'sending') {
        nextDrafts[idx] = {
          ...draft,
          state: 'delivery_unconfirmed',
          actions: ['check_status', 'dismiss'],
          pendingActions: remaining,
        };
      } else {
        nextDrafts[idx] = {
          ...draft,
          pendingActions: remaining,
          inlineRejection: 'No response received. You can try again.',
        };
      }
      return {
        state: {
          ...state,
          drafts: nextDrafts,
          activeTimerIds: nextTimers,
        },
        effects,
      };
    }
  }
}
