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
 * Pure deterministic reducer for the Voice Mode Draft card:
 *   reduceVoiceDraftState(state, event) -> { state, effects }
 *
 * Client-emitted actions are restricted to send, cancel, check_status, and dismiss
 * (edit and compose remain unemittable).
 *
 * Invariants:
 * - Zero side effects inside the reducer; all wire sends and timer arm/clear
 *   operations are emitted as explicit effects.
 * - activeTimerIds is always in 1:1 bijection with all pending draft actions.
 * - Non-terminal snapshots with last_action.outcome === "ok" mean
 *   accepted-not-settled for send/cancel, while a delivery_unconfirmed snapshot
 *   with last_action.outcome === "ok" matching a pending check_status settles
 *   that check_status immediately without waiting for timeout.
 * - tool.result settles a pending draft action only when both msg.action_id
 *   matches a pending entry and msg.request_id is non-empty and equals that
 *   entry's non-empty expectedRequestId.
 * - Terminal draft states (accepted, canceled, expired, failed, unavailable)
 *   are immutable and hold zero pending actions.
 * - Same-revision status-only snapshots with empty recipient_label/project_label/
 *   body preserve existing non-empty labels and body without restoring tokens,
 *   send authority, or editable actions; identity change or access loss clears
 *   preserved snapshots.
 * - Cancel and Dismiss are never locked out in any non-terminal state; Dismiss
 *   immediately clears any pending actions and timers on the draft.
 */

import type {
  ClientDraftActionKind,
  DraftActionKind,
  DraftUpdateMessage,
  SessionErrorCode,
  ToolResultMessage,
} from './voice-protocol.js';
import type {
  VoiceDraftDisplayState,
  VoiceDraftRecord,
  VoicePendingDraftAction,
} from './voice-feed.js';

export const PENDING_ACTION_TIMEOUT_MS = 30_000;

export const STILL_UNCONFIRMED_NOTICE =
  'Delivery still unconfirmed. It may or may not have been sent.';
export const COLD_UNCONFIRMED_NOTICE = 'Delivery still unconfirmed.';
export const CHECK_STATUS_RATE_LIMITED_NOTICE =
  'Delivery still unconfirmed. Too many status checks; you can try again shortly.';
export const CHECK_STATUS_DENIED_NOTICE =
  "Delivery still unconfirmed. Couldn't check right now; you can try again.";
export const NO_RESPONSE_NOTICE = 'No response received. You can try again.';

export interface VoiceActionCounters {
  readonly drafts: number;
  readonly cancellations: number;
  readonly dispatches: number;
}

export interface VoiceDraftMachineState {
  readonly drafts: readonly VoiceDraftRecord[];
  readonly activeTimerIds: Readonly<Record<string, 'draft'>>;
  readonly seenDraftIds: readonly string[];
  readonly countedCanceledDraftIds: readonly string[];
  readonly countedDispatchedDraftIds: readonly string[];
  readonly settledActionIds: Readonly<
    Record<string, { readonly outcome: string; readonly code?: string }>
  >;
  readonly nextOrderSeq: number;
  readonly userId?: string | undefined;
  /** Active WS session_id; changing session_id across failover resets per-draft seq watermarks (C3). */
  readonly sessionId?: string | undefined;
}

export type VoiceDraftEffect =
  | {
      readonly kind: 'send_draft_action';
      readonly payload: {
        readonly draftId: string;
        readonly revision: number;
        readonly token?: string;
        readonly actionId: string;
        readonly action: ClientDraftActionKind;
      };
    }
  | {
      readonly kind: 'arm_timer';
      readonly actionId: string;
      readonly scope: 'draft';
      readonly draftId: string;
    }
  | { readonly kind: 'clear_timer'; readonly actionId: string };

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
  | { readonly kind: 'wire.draft_update'; readonly msg: DraftUpdateMessage; readonly nowMs: number }
  | { readonly kind: 'wire.tool_result'; readonly msg: ToolResultMessage }
  | { readonly kind: 'wire.session_error'; readonly code: SessionErrorCode }
  | { readonly kind: 'timer.timeout'; readonly actionId: string }
  | { readonly kind: 'transport.close' }
  | { readonly kind: 'session.ready'; readonly sessionId: string }
  | { readonly kind: 'session.identity_changed'; readonly userId?: string | undefined }
  | { readonly kind: 'session.access_lost'; readonly reason?: string | undefined }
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
    case 'rate_limited':
      return 'Too many requests. You can try again shortly.';
    default:
      return code ? `That action no longer applies: ${code}` : 'That action no longer applies';
  }
}

export function createInitialVoiceDraftMachineState(
  nextOrderSeq = 1,
  userId?: string
): VoiceDraftMachineState {
  return {
    drafts: [],
    activeTimerIds: {},
    seenDraftIds: [],
    countedCanceledDraftIds: [],
    countedDispatchedDraftIds: [],
    settledActionIds: {},
    nextOrderSeq,
    ...(userId !== undefined ? { userId } : {}),
  };
}

export function selectActionCounters(state: VoiceDraftMachineState): VoiceActionCounters {
  return {
    drafts: state.seenDraftIds.length,
    cancellations: state.countedCanceledDraftIds.length,
    dispatches: state.countedDispatchedDraftIds.length,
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
  timers: Readonly<Record<string, 'draft'>>,
  actionId: string
): Readonly<Record<string, 'draft'>> {
  return { ...timers, [actionId]: 'draft' };
}

function withTimersCleared(
  timers: Readonly<Record<string, 'draft'>>,
  actionIds: readonly string[],
  effects: VoiceDraftEffect[]
): Readonly<Record<string, 'draft'>> {
  let changed = false;
  const next: Record<string, 'draft'> = { ...timers };
  for (const id of actionIds) {
    if (Object.prototype.hasOwnProperty.call(next, id)) {
      delete next[id];
      effects.push({ kind: 'clear_timer', actionId: id });
      changed = true;
    }
  }
  return changed ? next : timers;
}

function clearDraftsForAccessOrIdentityLoss(
  state: VoiceDraftMachineState,
  effects: VoiceDraftEffect[],
  nextUserId?: string
): VoiceDraftMachineState {
  const timerIdsToClear: string[] = [];
  let changed = nextUserId !== undefined && nextUserId !== state.userId;
  const nextDrafts = state.drafts.map((d): VoiceDraftRecord => {
    const pendingIds = Object.keys(d.pendingActions);
    for (const id of pendingIds) timerIdsToClear.push(id);
    if (isTerminalDraftState(d.state)) {
      return d;
    }
    changed = true;
    return {
      ...d,
      state: 'unavailable',
      recipientLabel: '',
      projectLabel: '',
      body: '',
      token: '',
      cancelToken: undefined,
      actions: [],
      pendingActions: {},
      inlineRejection: undefined,
      statusNotice: undefined,
    };
  });
  const nextTimers = withTimersCleared(state.activeTimerIds, timerIdsToClear, effects);
  if (!changed && nextTimers === state.activeTimerIds) {
    return state;
  }
  return {
    ...state,
    drafts: nextDrafts,
    activeTimerIds: nextTimers,
    ...(nextUserId !== undefined ? { userId: nextUserId } : {}),
  };
}

export function reduceVoiceDraftState(
  state: VoiceDraftMachineState,
  event: VoiceDraftEvent
): VoiceDraftReduceResult {
  const effects: VoiceDraftEffect[] = [];

  switch (event.kind) {
    case 'session.teardown': {
      for (const id of Object.keys(state.activeTimerIds)) {
        effects.push({ kind: 'clear_timer', actionId: id });
      }
      return {
        state: createInitialVoiceDraftMachineState(state.nextOrderSeq),
        effects,
      };
    }

    case 'session.identity_changed': {
      if (
        event.userId !== undefined &&
        state.userId !== undefined &&
        event.userId === state.userId
      ) {
        return { state, effects };
      }
      return {
        state: clearDraftsForAccessOrIdentityLoss(state, effects, event.userId),
        effects,
      };
    }

    case 'session.access_lost': {
      return {
        state: clearDraftsForAccessOrIdentityLoss(state, effects),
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
          return {
            ...d,
            state: 'unavailable',
            token: '',
            cancelToken: undefined,
            actions: [],
            pendingActions: {},
          };
        }
        if (d.state === 'sending') {
          draftsChanged = true;
          return {
            ...d,
            state: 'delivery_unconfirmed',
            token: '',
            cancelToken: undefined,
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

      const nextTimers = withTimersCleared(state.activeTimerIds, timerIdsToClear, effects);
      if (!draftsChanged && nextTimers === state.activeTimerIds) {
        return { state, effects };
      }
      return {
        state: {
          ...state,
          drafts: draftsChanged ? nextDrafts : state.drafts,
          activeTimerIds: nextTimers,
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
        draft.dismissed ||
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
        actions: [],
        token: '',
        cancelToken: draft.token,
        pendingActions: { ...draft.pendingActions, [event.actionId]: pending },
        inlineRejection: undefined,
        statusNotice: undefined,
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
          activeTimerIds: withTimerArmed(state.activeTimerIds, event.actionId),
        },
        effects,
      };
    }

    case 'user.cancel': {
      if (!event.connected || !event.draftGranted) return { state, effects };
      const idx = state.drafts.findIndex((d) => d.draftId === event.draftId);
      if (idx < 0) return { state, effects };
      const draft = state.drafts[idx];
      const cancelToken =
        draft.state === 'sending' ? draft.token || draft.cancelToken || '' : draft.token;
      if (
        draft.dismissed ||
        (draft.state !== 'draft' && draft.state !== 'sending') ||
        hasPendingAction(draft, 'cancel') ||
        !cancelToken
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
          token: cancelToken,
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
          activeTimerIds: withTimerArmed(state.activeTimerIds, event.actionId),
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
        draft.dismissed ||
        draft.state !== 'delivery_unconfirmed' ||
        !draft.actions.includes('check_status') ||
        hasPendingAction(draft, 'check_status')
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
        statusNotice: undefined,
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
          activeTimerIds: withTimerArmed(state.activeTimerIds, event.actionId),
        },
        effects,
      };
    }

    case 'user.dismiss': {
      const idx = state.drafts.findIndex((d) => d.draftId === event.draftId);
      if (idx < 0) return { state, effects };
      const draft = state.drafts[idx];
      if (isTerminalDraftState(draft.state) || draft.dismissed) {
        return { state, effects };
      }
      // Dismiss is never locked out in any non-terminal state, including while another action is pending.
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

    case 'wire.draft_update': {
      const msg = event.msg;
      const existingIdx = state.drafts.findIndex((d) => d.draftId === msg.draft_id);
      const existing = existingIdx >= 0 ? state.drafts[existingIdx] : undefined;

      let nextTimers = state.activeTimerIds;
      let nextSettled = state.settledActionIds;

      if (msg.last_action) {
        nextSettled = {
          ...state.settledActionIds,
          [msg.last_action.action_id]: {
            outcome: msg.last_action.outcome,
            ...(msg.last_action.code ? { code: msg.last_action.code } : {}),
          },
        };
      }

      // Ignore unknown-draft rejection echoes with no labels/body so phantom cards never appear.
      if (
        !existing &&
        isTerminalDraftState(msg.state) &&
        !msg.recipient_label &&
        !msg.body &&
        msg.last_action?.code === 'unknown_draft'
      ) {
        if (nextSettled === state.settledActionIds) {
          return { state, effects };
        }
        return {
          state: {
            ...state,
            settledActionIds: nextSettled,
          },
          effects,
        };
      }

      // Monotonic seq/revision guard, terminal immutability, and no send-authority regression
      // on same-revision status-only responses.
      const regressesSendAuthority =
        existing !== undefined &&
        (existing.state === 'sending' || existing.state === 'delivery_unconfirmed') &&
        msg.state === 'draft' &&
        msg.revision <= existing.revision;
      if (
        existing &&
        (msg.seq < existing.seq ||
          msg.revision < existing.revision ||
          isTerminalDraftState(existing.state) ||
          regressesSendAuthority)
      ) {
        if (nextSettled === state.settledActionIds) {
          return { state, effects };
        }
        return {
          state: {
            ...state,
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
          // Terminal snapshot clears all pending actions.
          if (isTerminal) {
            clearedTimerIds.push(id);
            continue;
          }
          // Rejected last_action settles only that rejected action.
          if (msg.last_action?.action_id === id && msg.last_action.outcome === 'rejected') {
            clearedTimerIds.push(id);
            continue;
          }
          // Read-only check_status answered with delivery_unconfirmed + last_action(ok) settles
          // that check_status immediately so the spinner stops and the button re-enables.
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
          // Newer revision supersedes actions targeting older revisions.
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

      const orderSeq = existing?.orderSeq ?? state.nextOrderSeq;
      const nextOrderSeq = existing ? state.nextOrderSeq : state.nextOrderSeq + 1;

      // Preserve existing non-empty labels and body on same-revision non-draft/non-composer
      // status-only snapshots without ever restoring tokens or send/edit authority.
      const isComposerOffer = msg.state === 'composer';
      const sameRevision = existing !== undefined && msg.revision === existing.revision;
      const preserveExistingFields = msg.state !== 'draft' && !isComposerOffer && sameRevision;
      const recipientLabel = isComposerOffer
        ? ''
        : msg.recipient_label || (preserveExistingFields ? (existing?.recipientLabel ?? '') : '');
      const projectLabel = isComposerOffer
        ? ''
        : msg.project_label || (preserveExistingFields ? (existing?.projectLabel ?? '') : '');
      const body = isComposerOffer
        ? ''
        : msg.body || (preserveExistingFields ? (existing?.body ?? '') : '');
      const token = msg.state === 'draft' ? msg.token : '';
      const cancelToken =
        msg.state === 'sending' && sameRevision
          ? msg.token || existing?.cancelToken || existing?.token || undefined
          : undefined;
      const actions: DraftActionKind[] = isTerminal
        ? []
        : msg.state === 'delivery_unconfirmed'
          ? msg.actions.filter((a) => a === 'check_status' || a === 'dismiss')
          : [...msg.actions];

      const inlineRejection =
        msg.last_action?.outcome === 'rejected'
          ? formatDraftRejectionReason(msg.last_action.code)
          : isTerminal ||
              checkStatusStillUnconfirmed ||
              msg.last_action?.outcome === 'ok' ||
              (existing && msg.revision > existing.revision)
            ? undefined
            : existing?.inlineRejection;

      const coldEmptyUnconfirmed =
        msg.state === 'delivery_unconfirmed' && !recipientLabel && !projectLabel && !body;
      const statusNotice = isTerminal
        ? undefined
        : checkStatusStillUnconfirmed
          ? STILL_UNCONFIRMED_NOTICE
          : coldEmptyUnconfirmed
            ? COLD_UNCONFIRMED_NOTICE
            : msg.last_action?.outcome === 'rejected' ||
                (existing && msg.revision > existing.revision)
              ? undefined
              : existing?.statusNotice;

      const record: VoiceDraftRecord = {
        draftId: msg.draft_id,
        revision: msg.revision,
        seq: msg.seq,
        state: msg.state,
        recipientLabel,
        projectLabel,
        body,
        ...(msg.reason_category ? { reasonCategory: msg.reason_category } : {}),
        ...(msg.expires_at ? { expiresAt: msg.expires_at } : {}),
        actions,
        token,
        ...(cancelToken ? { cancelToken } : {}),
        requestId: msg.request_id || (sameRevision ? (existing?.requestId ?? '') : ''),
        ...(msg.message_id ? { messageId: msg.message_id } : {}),
        ...(msg.failure_code ? { failureCode: msg.failure_code } : {}),
        ...(msg.cancel_reason ? { cancelReason: msg.cancel_reason } : {}),
        ...(msg.last_action ? { lastAction: msg.last_action } : {}),
        pendingActions: nextPending,
        ...(inlineRejection ? { inlineRejection } : {}),
        ...(statusNotice ? { statusNotice } : {}),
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
      let nextDrafts = state.drafts;
      let nextDispatched = state.countedDispatchedDraftIds;

      // Draft pending action settlement requires exact action_id, matching revision,
      // and non-empty matching request_id.
      const matchingIdx = nextDrafts.findIndex((d) => {
        if (isTerminalDraftState(d.state)) return false;
        const pending = d.pendingActions[actionId];
        if (!pending || pending.revision !== d.revision) return false;
        const expectedReqId = pending.expectedRequestId.trim() || d.requestId.trim();
        return expectedReqId !== '' && expectedReqId === reqId;
      });

      if (matchingIdx >= 0) {
        const draft = nextDrafts[matchingIdx];
        const pending = draft.pendingActions[actionId];
        const updatedDrafts = [...nextDrafts];

        if (pending.action === 'send') {
          nextTimers = withTimersCleared(nextTimers, Object.keys(draft.pendingActions), effects);
          if (msg.outcome === 'accepted') {
            nextDispatched = addUnique(nextDispatched, draft.draftId);
            updatedDrafts[matchingIdx] = {
              ...draft,
              state: 'accepted',
              actions: [],
              token: '',
              cancelToken: undefined,
              ...(msg.message_id ? { messageId: msg.message_id } : {}),
              pendingActions: {},
              inlineRejection: undefined,
              statusNotice: undefined,
            };
          } else if (msg.outcome === 'denied') {
            updatedDrafts[matchingIdx] = {
              ...draft,
              state: 'failed',
              actions: [],
              token: '',
              cancelToken: undefined,
              failureCode: isRateLimitReason(msg.reason) ? 'rate_limited' : 'unavailable',
              pendingActions: {},
              inlineRejection: undefined,
              statusNotice: undefined,
            };
          } else if (msg.outcome === 'unknown') {
            updatedDrafts[matchingIdx] = {
              ...draft,
              state: 'delivery_unconfirmed',
              actions: ['check_status', 'dismiss'],
              token: '',
              cancelToken: undefined,
              pendingActions: {},
              inlineRejection: undefined,
              statusNotice: undefined,
            };
          } else {
            updatedDrafts[matchingIdx] = {
              ...draft,
              state: 'failed',
              actions: [],
              token: '',
              cancelToken: undefined,
              failureCode: 'stale_destination',
              pendingActions: {},
              inlineRejection: undefined,
              statusNotice: undefined,
            };
          }
        } else if (pending.action === 'check_status' && msg.outcome === 'accepted') {
          nextTimers = withTimersCleared(nextTimers, Object.keys(draft.pendingActions), effects);
          nextDispatched = addUnique(nextDispatched, draft.draftId);
          updatedDrafts[matchingIdx] = {
            ...draft,
            state: 'accepted',
            actions: [],
            token: '',
            ...(msg.message_id ? { messageId: msg.message_id } : {}),
            pendingActions: {},
            inlineRejection: undefined,
            statusNotice: undefined,
          };
        } else {
          // Non-accepted check_status outcomes (denied, unknown, ambiguous) do not prove
          // non-delivery: clear only this pending check and timer while keeping the card
          // in delivery_unconfirmed with Check again and Dismiss enabled.
          const remainingPending: Record<string, VoicePendingDraftAction> = {
            ...draft.pendingActions,
          };
          delete remainingPending[actionId];
          nextTimers = withTimersCleared(nextTimers, [actionId], effects);
          const checkNotice =
            pending.action !== 'check_status'
              ? undefined
              : msg.outcome === 'denied'
                ? isRateLimitReason(msg.reason)
                  ? CHECK_STATUS_RATE_LIMITED_NOTICE
                  : CHECK_STATUS_DENIED_NOTICE
                : STILL_UNCONFIRMED_NOTICE;
          updatedDrafts[matchingIdx] = {
            ...draft,
            pendingActions: remainingPending,
            ...(checkNotice ? { statusNotice: checkNotice, inlineRejection: undefined } : {}),
          };
        }
        nextDrafts = updatedDrafts;
      }

      return {
        state: {
          ...state,
          drafts: nextDrafts,
          activeTimerIds: nextTimers,
          countedDispatchedDraftIds: nextDispatched,
          settledActionIds: nextSettled,
        },
        effects,
      };
    }

    case 'wire.session_error': {
      if (event.code === 'unauthorized' || event.code === 'forbidden') {
        return {
          state: clearDraftsForAccessOrIdentityLoss(state, effects),
          effects,
        };
      }
      return { state, effects };
    }

    case 'session.ready': {
      if (!event.sessionId || event.sessionId === state.sessionId) {
        return { state, effects };
      }
      // Reset per-draft seq watermarks when a new WS session_id starts (e.g. Hub failover)
      // so reconciled draft.update envelopes starting at seq=1 are not dropped as stale.
      const resetDrafts =
        state.drafts.length > 0 ? state.drafts.map((d) => ({ ...d, seq: 0 })) : state.drafts;
      return {
        state: {
          ...state,
          sessionId: event.sessionId,
          drafts: resetDrafts,
        },
        effects,
      };
    }

    case 'timer.timeout': {
      const actionId = event.actionId;
      if (!Object.prototype.hasOwnProperty.call(state.activeTimerIds, actionId)) {
        return { state, effects };
      }
      const nextTimers: Record<string, 'draft'> = { ...state.activeTimerIds };
      delete nextTimers[actionId];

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
      if (timedOut?.action === 'send') {
        const finalTimers = withTimersCleared(nextTimers, Object.keys(remaining), effects);
        nextDrafts[idx] = {
          ...draft,
          state: 'delivery_unconfirmed',
          token: '',
          cancelToken: undefined,
          actions: ['check_status', 'dismiss'],
          pendingActions: {},
          inlineRejection: undefined,
          statusNotice: undefined,
        };
        return {
          state: {
            ...state,
            drafts: nextDrafts,
            activeTimerIds: finalTimers,
          },
          effects,
        };
      }
      nextDrafts[idx] = {
        ...draft,
        pendingActions: remaining,
        ...(timedOut?.action === 'check_status'
          ? { statusNotice: NO_RESPONSE_NOTICE, inlineRejection: undefined }
          : { inlineRejection: NO_RESPONSE_NOTICE }),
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
  }
}
