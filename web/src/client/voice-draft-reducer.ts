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
 * Pure deterministic reducer for the Voice Mode Draft card & Blank Composer:
 *   reduceVoiceDraftState(state, event) -> { state, effects }
 *
 * Client-emitted actions cover send, edit, cancel, check_status, dismiss,
 * and compose.
 *
 * Invariants:
 * - Zero side effects inside the reducer; all wire sends and timer arm/clear
 *   operations are emitted as explicit effects.
 * - activeTimerIds is always in 1:1 bijection with all pending draft actions
 *   and any active submitting compose action.
 * - Non-terminal snapshots with last_action.outcome === "ok" mean
 *   accepted-not-settled for send/cancel, while a delivery_unconfirmed snapshot
 *   with last_action.outcome === "ok" matching a pending check_status settles
 *   that check_status immediately without waiting for timeout.
 * - tool.result settles a pending draft action only when both msg.action_id
 *   matches a pending entry and msg.request_id is non-empty and equals that
 *   entry's non-empty expectedRequestId; it settles an active or stopped compose
 *   action only when msg.action_id matches and msg.request_id is non-empty.
 * - Terminal draft states (accepted, canceled, expired, failed, unavailable)
 *   are immutable and hold zero pending actions.
 * - Same-revision status-only snapshots with empty recipient_label/project_label/
 *   body preserve existing non-empty labels and body without restoring tokens,
 *   send authority, or editable actions; identity change or access loss clears
 *   preserved snapshots and closes any open composer.
 * - Cancel, Dismiss, and Stop waiting are never locked out in any non-terminal
 *   state; Dismiss immediately clears any pending actions and timers on the draft.
 * - Blank composer never auto-opens on Hub events, never preselects a recipient
 *   or invents text, enforces MAX_DRAFT_BODY_BYTES UTF-8 bytes with zero silent
 *   truncation, never synthesizes a draft ID for status lookup, and counts
 *   user-composed sends separately from drafts.
 */

import {
  MAX_DRAFT_BODY_BYTES,
  utf8ByteLength,
  type ClientDraftActionKind,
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
export const MAX_REMEMBERED_UNCONFIRMED_COMPOSE_SUBMISSIONS = 16;

export const STILL_UNCONFIRMED_NOTICE =
  'Delivery still unconfirmed. It may or may not have been sent.';
export const COLD_UNCONFIRMED_NOTICE = 'Delivery still unconfirmed.';
export const CHECK_STATUS_RATE_LIMITED_NOTICE =
  'Delivery still unconfirmed. Too many status checks; you can try again shortly.';
export const CHECK_STATUS_DENIED_NOTICE =
  "Delivery still unconfirmed. Couldn't check right now; you can try again.";
export const NO_RESPONSE_NOTICE = 'No response received. You can try again.';
export const COMPOSE_STOPPED_WAITING_NOTICE = 'Stopped waiting. The message may still be sent.';
export const COMPOSE_UNCONFIRMED_NOTICE = 'Delivery unconfirmed. It may or may not have been sent.';
export const COMPOSE_LATE_NOT_SENT_NOTICE = 'Not sent.';
export const COMPOSE_RATE_LIMITED_NOTICE = 'Too many messages sent. Wait a moment and try again.';
export const COMPOSE_UNAVAILABLE_NOTICE =
  'Recipient is unavailable. Choose another authorized agent.';
export const COMPOSE_TOO_LONG_NOTICE =
  'Message exceeds the 4,096-byte limit. Shorten the message before sending.';
export const EDIT_EMPTY_BODY_NOTICE = 'Message cannot be empty.';
export const EDIT_TOO_LONG_NOTICE =
  'Message exceeds the 4,096-byte limit. Shorten the message before saving.';

export function formatComposeAcceptedNotice(recipientLabel: string, projectLabel: string): string {
  const recipient = recipientLabel.trim() || 'agent';
  const project = projectLabel.trim();
  return project ? `Message sent to ${recipient} · ${project}.` : `Message sent to ${recipient}.`;
}

export type VoiceComposerPhase = 'closed' | 'open' | 'submitting' | 'unconfirmed';

export type VoiceComposeLateStatus = 'delivery_unconfirmed' | 'sent' | 'not_sent';

export interface VoiceUnconfirmedComposeSubmission {
  readonly actionId: string;
  /** Non-empty request_id once bound (e.g. from an unknown tool.result); empty until bound. */
  readonly boundRequestId: string;
  readonly agentId: string;
  readonly recipientLabel: string;
  readonly projectLabel: string;
  readonly body: string;
  readonly offerDraftId?: string | undefined;
  readonly submittedAtMs: number;
  readonly status: VoiceComposeLateStatus;
  readonly messageId?: string | undefined;
  readonly dismissed: boolean;
  readonly consumed: boolean;
}

export type VoiceComposerErrorCode =
  | 'too_long'
  | 'unavailable'
  | 'rate_limited'
  | 'delivery_unconfirmed'
  | 'unsupported'
  | 'stopped_waiting';

export interface VoiceComposerMachineState {
  readonly phase: VoiceComposerPhase;
  readonly offerDraftId?: string | undefined;
  readonly activeActionId?: string | undefined;
  readonly unconfirmedActionId?: string | undefined;
  readonly lateStatus?: VoiceComposeLateStatus | undefined;
  readonly agentId: string;
  readonly recipientLabel: string;
  readonly projectLabel: string;
  readonly body: string;
  readonly sentAtMs?: number | undefined;
  readonly notice?: string | undefined;
  readonly errorCode?: VoiceComposerErrorCode | undefined;
}

export interface VoiceActionCounters {
  readonly drafts: number;
  readonly userComposedSends: number;
  readonly cancellations: number;
  readonly dispatches: number;
}

export interface VoiceDraftMachineState {
  readonly drafts: readonly VoiceDraftRecord[];
  readonly composer: VoiceComposerMachineState;
  readonly activeTimerIds: Readonly<Record<string, 'draft' | 'compose'>>;
  readonly seenDraftIds: readonly string[];
  readonly countedCanceledDraftIds: readonly string[];
  readonly countedDispatchedDraftIds: readonly string[];
  readonly countedUserComposedActionIds: readonly string[];
  readonly stoppedComposeActionIds: readonly string[];
  readonly unconfirmedComposeSubmissions: readonly VoiceUnconfirmedComposeSubmission[];
  readonly composerNotice?: string | undefined;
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
        readonly draftId?: string;
        readonly revision?: number;
        readonly token?: string;
        readonly actionId: string;
        readonly action: ClientDraftActionKind;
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
      readonly offerDraftId?: string | undefined;
    }
  | {
      readonly kind: 'user.composer_submit';
      readonly actionId: string;
      readonly agentId: string;
      readonly body: string;
      readonly recipientLabel: string;
      readonly projectLabel?: string | undefined;
      readonly offerDraftId?: string | undefined;
      readonly nowMs: number;
      readonly connected: boolean;
      readonly draftGranted: boolean;
    }
  | { readonly kind: 'user.composer_cancel' }
  | { readonly kind: 'wire.draft_update'; readonly msg: DraftUpdateMessage; readonly nowMs: number }
  | { readonly kind: 'wire.tool_result'; readonly msg: ToolResultMessage }
  | { readonly kind: 'wire.session_error'; readonly code: SessionErrorCode }
  | { readonly kind: 'timer.timeout'; readonly actionId: string }
  | { readonly kind: 'transport.close'; readonly sessionEvicted?: boolean | undefined }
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
    case 'invalid_body':
      return 'Message body is invalid. Check the length and try again.';
    case 'rate_limited':
      return 'Too many requests. You can try again shortly.';
    default:
      return code ? `That action no longer applies: ${code}` : 'That action no longer applies';
  }
}

export function createInitialComposerState(): VoiceComposerMachineState {
  return {
    phase: 'closed',
    agentId: '',
    recipientLabel: '',
    projectLabel: '',
    body: '',
  };
}

export function createInitialVoiceDraftMachineState(
  nextOrderSeq = 1,
  userId?: string
): VoiceDraftMachineState {
  return {
    drafts: [],
    composer: createInitialComposerState(),
    activeTimerIds: {},
    seenDraftIds: [],
    countedCanceledDraftIds: [],
    countedDispatchedDraftIds: [],
    countedUserComposedActionIds: [],
    stoppedComposeActionIds: [],
    unconfirmedComposeSubmissions: [],
    settledActionIds: {},
    nextOrderSeq,
    ...(userId !== undefined ? { userId } : {}),
  };
}

export function selectActionCounters(state: VoiceDraftMachineState): VoiceActionCounters {
  return {
    drafts: state.seenDraftIds.length,
    userComposedSends: state.countedUserComposedActionIds.length,
    cancellations: state.countedCanceledDraftIds.length,
    dispatches: state.countedDispatchedDraftIds.length + state.countedUserComposedActionIds.length,
  };
}

function addUnique(list: readonly string[], value: string): readonly string[] {
  return list.includes(value) ? list : [...list, value];
}

function rememberUnconfirmedComposeSubmission(
  list: readonly VoiceUnconfirmedComposeSubmission[],
  entry: VoiceUnconfirmedComposeSubmission
): readonly VoiceUnconfirmedComposeSubmission[] {
  const existingIdx = list.findIndex((item) => item.actionId === entry.actionId);
  const next =
    existingIdx >= 0
      ? list.map((item, idx) => (idx === existingIdx ? entry : item))
      : [...list, entry];
  if (next.length > MAX_REMEMBERED_UNCONFIRMED_COMPOSE_SUBMISSIONS) {
    return next.slice(next.length - MAX_REMEMBERED_UNCONFIRMED_COMPOSE_SUBMISSIONS);
  }
  return next;
}

function markUnconfirmedComposeDismissed(
  list: readonly VoiceUnconfirmedComposeSubmission[],
  actionId: string | undefined
): readonly VoiceUnconfirmedComposeSubmission[] {
  if (!actionId) return list;
  let changed = false;
  const next = list.map((item) => {
    if (item.actionId !== actionId || item.dismissed) return item;
    changed = true;
    return { ...item, dismissed: true };
  });
  return changed ? next : list;
}

function hasPendingAction(draft: VoiceDraftRecord, kind?: DraftActionKind): boolean {
  const entries = Object.values(draft.pendingActions);
  if (kind === undefined) return entries.length > 0;
  return entries.some((p) => p.action === kind);
}

function withTimerArmed(
  timers: Readonly<Record<string, 'draft' | 'compose'>>,
  actionId: string,
  scope: 'draft' | 'compose' = 'draft'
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
  if (state.composer.activeActionId) {
    timerIdsToClear.push(state.composer.activeActionId);
  }
  const composerChanged = state.composer.phase !== 'closed';
  const stoppedChanged = state.stoppedComposeActionIds.length > 0;
  const unconfirmedChanged = state.unconfirmedComposeSubmissions.length > 0;
  const noticeChanged = state.composerNotice !== undefined;
  const nextTimers = withTimersCleared(state.activeTimerIds, timerIdsToClear, effects);
  if (
    !changed &&
    !composerChanged &&
    !stoppedChanged &&
    !unconfirmedChanged &&
    !noticeChanged &&
    nextTimers === state.activeTimerIds
  ) {
    return state;
  }
  return {
    ...state,
    drafts: nextDrafts,
    composer: composerChanged ? createInitialComposerState() : state.composer,
    stoppedComposeActionIds: stoppedChanged ? [] : state.stoppedComposeActionIds,
    unconfirmedComposeSubmissions: unconfirmedChanged ? [] : state.unconfirmedComposeSubmissions,
    composerNotice: undefined,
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

      if (state.composer.phase === 'submitting' && state.composer.activeActionId) {
        timerIdsToClear.push(state.composer.activeActionId);
      }

      const nextTimers = withTimersCleared(state.activeTimerIds, timerIdsToClear, effects);
      let nextUnconfirmed = state.unconfirmedComposeSubmissions;
      const nextComposer: VoiceComposerMachineState =
        state.composer.phase === 'submitting'
          ? {
              ...state.composer,
              phase: 'unconfirmed',
              activeActionId: undefined,
              unconfirmedActionId: state.composer.activeActionId,
              lateStatus: 'delivery_unconfirmed',
              errorCode: 'delivery_unconfirmed',
              notice: COMPOSE_UNCONFIRMED_NOTICE,
            }
          : event.sessionEvicted && state.composer.phase === 'open'
            ? createInitialComposerState()
            : state.composer;
      if (state.composer.phase === 'submitting' && state.composer.activeActionId) {
        nextUnconfirmed = rememberUnconfirmedComposeSubmission(nextUnconfirmed, {
          actionId: state.composer.activeActionId,
          boundRequestId: '',
          agentId: state.composer.agentId,
          recipientLabel: state.composer.recipientLabel,
          projectLabel: state.composer.projectLabel,
          body: state.composer.body,
          ...(state.composer.offerDraftId ? { offerDraftId: state.composer.offerDraftId } : {}),
          submittedAtMs: state.composer.sentAtMs ?? 0,
          status: 'delivery_unconfirmed',
          dismissed: false,
          consumed: false,
        });
      }
      const stoppedChanged = state.stoppedComposeActionIds.length > 0;
      if (
        !draftsChanged &&
        nextComposer === state.composer &&
        nextUnconfirmed === state.unconfirmedComposeSubmissions &&
        !stoppedChanged &&
        nextTimers === state.activeTimerIds
      ) {
        return { state, effects };
      }
      return {
        state: {
          ...state,
          drafts: draftsChanged ? nextDrafts : state.drafts,
          composer: nextComposer,
          stoppedComposeActionIds: stoppedChanged ? [] : state.stoppedComposeActionIds,
          unconfirmedComposeSubmissions: nextUnconfirmed,
          activeTimerIds: nextTimers,
        },
        effects,
      };
    }

    case 'user.composer_open': {
      if (state.composer.phase === 'submitting') {
        return { state, effects };
      }
      if (event.offerDraftId !== undefined) {
        const offer = state.drafts.find((d) => d.draftId === event.offerDraftId);
        if (
          !offer ||
          offer.dismissed ||
          offer.state !== 'composer' ||
          !offer.actions.includes('compose')
        ) {
          return { state, effects };
        }
      }
      if (state.composer.phase === 'open') {
        if (event.offerDraftId && !state.composer.offerDraftId) {
          return {
            state: {
              ...state,
              composer: { ...state.composer, offerDraftId: event.offerDraftId },
            },
            effects,
          };
        }
        return { state, effects };
      }
      return {
        state: {
          ...state,
          composer: {
            phase: 'open',
            ...(event.offerDraftId ? { offerDraftId: event.offerDraftId } : {}),
            agentId: '',
            recipientLabel: '',
            projectLabel: '',
            body: '',
          },
          composerNotice: undefined,
        },
        effects,
      };
    }

    case 'user.composer_submit': {
      if (
        (state.composer.phase !== 'open' && state.composer.phase !== 'unconfirmed') ||
        (state.composer.phase === 'unconfirmed' && state.composer.lateStatus === 'sent')
      ) {
        return { state, effects };
      }
      const agentId = event.agentId.trim();
      const body = event.body;
      if (!agentId || !body.trim()) {
        return { state, effects };
      }
      if (!event.connected) {
        return {
          state: {
            ...state,
            composer: {
              ...state.composer,
              phase: 'open',
              agentId,
              recipientLabel: event.recipientLabel,
              projectLabel: event.projectLabel ?? '',
              body,
              errorCode: 'delivery_unconfirmed',
              notice: 'Not connected. Activate the microphone to connect before sending.',
            },
          },
          effects,
        };
      }
      if (!event.draftGranted) {
        return {
          state: {
            ...state,
            composer: {
              ...state.composer,
              phase: 'open',
              agentId,
              recipientLabel: event.recipientLabel,
              projectLabel: event.projectLabel ?? '',
              body,
              errorCode: 'unsupported',
              notice:
                "Draft review isn't available here. Sending from the composer requires an updated Hub.",
            },
          },
          effects,
        };
      }
      if (utf8ByteLength(body) > MAX_DRAFT_BODY_BYTES) {
        return {
          state: {
            ...state,
            composer: {
              ...state.composer,
              phase: 'open',
              agentId,
              recipientLabel: event.recipientLabel,
              projectLabel: event.projectLabel ?? '',
              body,
              errorCode: 'too_long',
              notice: COMPOSE_TOO_LONG_NOTICE,
            },
          },
          effects,
        };
      }
      const effectiveOfferDraftId = event.offerDraftId ?? state.composer.offerDraftId;
      effects.push({
        kind: 'send_draft_action',
        payload: {
          ...(effectiveOfferDraftId ? { draftId: effectiveOfferDraftId } : {}),
          actionId: event.actionId,
          action: 'compose',
          agentId,
          body,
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
            ...(effectiveOfferDraftId ? { offerDraftId: effectiveOfferDraftId } : {}),
            activeActionId: event.actionId,
            agentId,
            recipientLabel: event.recipientLabel,
            projectLabel: event.projectLabel ?? '',
            body,
            sentAtMs: event.nowMs,
            notice: undefined,
            errorCode: undefined,
          },
          composerNotice: undefined,
          activeTimerIds: withTimerArmed(state.activeTimerIds, event.actionId, 'compose'),
        },
        effects,
      };
    }

    case 'user.composer_cancel': {
      if (state.composer.phase === 'closed') {
        return { state, effects };
      }
      if (state.composer.phase === 'submitting' && state.composer.activeActionId) {
        const actionId = state.composer.activeActionId;
        const nextTimers = withTimersCleared(state.activeTimerIds, [actionId], effects);
        return {
          state: {
            ...state,
            composer: createInitialComposerState(),
            stoppedComposeActionIds: addUnique(state.stoppedComposeActionIds, actionId),
            composerNotice: COMPOSE_STOPPED_WAITING_NOTICE,
            activeTimerIds: nextTimers,
          },
          effects,
        };
      }
      return {
        state: {
          ...state,
          composer: createInitialComposerState(),
          unconfirmedComposeSubmissions:
            state.composer.phase === 'unconfirmed'
              ? markUnconfirmedComposeDismissed(
                  state.unconfirmedComposeSubmissions,
                  state.composer.unconfirmedActionId
                )
              : state.unconfirmedComposeSubmissions,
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

    case 'user.edit': {
      if (!event.connected || !event.draftGranted) return { state, effects };
      const idx = state.drafts.findIndex((d) => d.draftId === event.draftId);
      if (idx < 0) return { state, effects };
      const draft = state.drafts[idx];
      if (
        draft.dismissed ||
        draft.state !== 'draft' ||
        hasPendingAction(draft) ||
        !draft.actions.includes('edit') ||
        !draft.token
      ) {
        return { state, effects };
      }
      if (!event.body.trim()) {
        if (draft.inlineRejection === EDIT_EMPTY_BODY_NOTICE) {
          return { state, effects };
        }
        const nextDrafts = [...state.drafts];
        nextDrafts[idx] = { ...draft, inlineRejection: EDIT_EMPTY_BODY_NOTICE };
        return { state: { ...state, drafts: nextDrafts }, effects };
      }
      if (utf8ByteLength(event.body) > MAX_DRAFT_BODY_BYTES) {
        if (draft.inlineRejection === EDIT_TOO_LONG_NOTICE) {
          return { state, effects };
        }
        const nextDrafts = [...state.drafts];
        nextDrafts[idx] = { ...draft, inlineRejection: EDIT_TOO_LONG_NOTICE };
        return { state: { ...state, drafts: nextDrafts }, effects };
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
          body: event.body,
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
      let nextComposer = state.composer;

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
          const rateLimited = isRateLimitReason(msg.last_action.code);
          nextComposer = {
            ...state.composer,
            phase: 'open',
            activeActionId: undefined,
            errorCode: rateLimited ? 'rate_limited' : 'unavailable',
            notice: rateLimited ? COMPOSE_RATE_LIMITED_NOTICE : COMPOSE_UNAVAILABLE_NOTICE,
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
          nextSettled === state.settledActionIds &&
          nextComposer === state.composer &&
          nextTimers === state.activeTimerIds
        ) {
          return { state, effects };
        }
        return {
          state: {
            ...state,
            composer: nextComposer,
            activeTimerIds: nextTimers,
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
        if (
          nextSettled === state.settledActionIds &&
          nextComposer === state.composer &&
          nextTimers === state.activeTimerIds
        ) {
          return { state, effects };
        }
        return {
          state: {
            ...state,
            composer: nextComposer,
            activeTimerIds: nextTimers,
            settledActionIds: nextSettled,
          },
          effects,
        };
      }

      const wasComposerOffer = existing?.state === 'composer';
      const nextSeen =
        msg.state !== 'composer' && !wasComposerOffer
          ? addUnique(state.seenDraftIds, msg.draft_id)
          : state.seenDraftIds;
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
      let nextDrafts = state.drafts;
      let nextComposer = state.composer;
      let nextComposerNotice = state.composerNotice;
      let nextDispatched = state.countedDispatchedDraftIds;
      let nextUserComposed = state.countedUserComposedActionIds;
      let nextStoppedCompose = state.stoppedComposeActionIds;
      let nextUnconfirmedCompose = state.unconfirmedComposeSubmissions;

      // Active submitting compose settles strictly on matching action_id + non-empty request_id.
      if (state.composer.phase === 'submitting' && state.composer.activeActionId === actionId) {
        nextTimers = withTimersCleared(nextTimers, [actionId], effects);
        if (msg.outcome === 'accepted') {
          nextUserComposed = addUnique(nextUserComposed, actionId);
          nextComposerNotice = formatComposeAcceptedNotice(
            state.composer.recipientLabel,
            state.composer.projectLabel
          );
          const offerDraftId = state.composer.offerDraftId;
          nextComposer = createInitialComposerState();
          if (offerDraftId) {
            const offerIdx = nextDrafts.findIndex((d) => d.draftId === offerDraftId);
            if (offerIdx >= 0 && !nextDrafts[offerIdx].dismissed) {
              const offerPendingIds = Object.keys(nextDrafts[offerIdx].pendingActions);
              nextTimers = withTimersCleared(nextTimers, offerPendingIds, effects);
              const updatedDrafts = [...nextDrafts];
              updatedDrafts[offerIdx] = {
                ...nextDrafts[offerIdx],
                dismissed: true,
                pendingActions: {},
              };
              nextDrafts = updatedDrafts;
            }
          }
        } else if (msg.outcome === 'denied') {
          const rateLimited = isRateLimitReason(msg.reason);
          nextComposer = {
            ...state.composer,
            phase: 'open',
            activeActionId: undefined,
            errorCode: rateLimited ? 'rate_limited' : 'unavailable',
            notice: rateLimited ? COMPOSE_RATE_LIMITED_NOTICE : COMPOSE_UNAVAILABLE_NOTICE,
          };
        } else if (msg.outcome === 'unknown') {
          nextComposer = {
            ...state.composer,
            phase: 'unconfirmed',
            activeActionId: undefined,
            unconfirmedActionId: actionId,
            lateStatus: 'delivery_unconfirmed',
            errorCode: 'delivery_unconfirmed',
            notice: COMPOSE_UNCONFIRMED_NOTICE,
          };
          nextUnconfirmedCompose = rememberUnconfirmedComposeSubmission(nextUnconfirmedCompose, {
            actionId,
            boundRequestId: reqId,
            agentId: state.composer.agentId,
            recipientLabel: state.composer.recipientLabel,
            projectLabel: state.composer.projectLabel,
            body: state.composer.body,
            ...(state.composer.offerDraftId ? { offerDraftId: state.composer.offerDraftId } : {}),
            submittedAtMs: state.composer.sentAtMs ?? 0,
            status: 'delivery_unconfirmed',
            dismissed: false,
            consumed: false,
          });
        } else {
          nextComposer = {
            ...state.composer,
            phase: 'open',
            activeActionId: undefined,
            errorCode: 'unavailable',
            notice: COMPOSE_UNAVAILABLE_NOTICE,
          };
        }
      } else if (state.stoppedComposeActionIds.includes(actionId)) {
        nextStoppedCompose = state.stoppedComposeActionIds.filter((id) => id !== actionId);
        if (msg.outcome === 'accepted') {
          nextUserComposed = addUnique(nextUserComposed, actionId);
        }
      } else {
        const unconfirmedIdx = nextUnconfirmedCompose.findIndex(
          (entry) => entry.actionId === actionId
        );
        if (unconfirmedIdx >= 0) {
          const entry = nextUnconfirmedCompose[unconfirmedIdx];
          const requestMatches = entry.boundRequestId === '' || entry.boundRequestId === reqId;
          if (!entry.consumed && entry.status === 'delivery_unconfirmed' && requestMatches) {
            if (msg.outcome === 'accepted') {
              const updatedEntry: VoiceUnconfirmedComposeSubmission = {
                ...entry,
                boundRequestId: entry.boundRequestId || reqId,
                status: 'sent',
                consumed: true,
                ...(msg.message_id ? { messageId: msg.message_id } : {}),
              };
              nextUnconfirmedCompose = nextUnconfirmedCompose.map((item, idx) =>
                idx === unconfirmedIdx ? updatedEntry : item
              );
              nextUserComposed = addUnique(nextUserComposed, actionId);
              if (
                state.composer.phase === 'unconfirmed' &&
                state.composer.unconfirmedActionId === actionId &&
                !entry.dismissed
              ) {
                nextComposer = {
                  ...state.composer,
                  lateStatus: 'sent',
                  errorCode: undefined,
                  notice: formatComposeAcceptedNotice(entry.recipientLabel, entry.projectLabel),
                };
              }
            } else if (msg.outcome === 'denied' || msg.outcome === 'ambiguous') {
              const updatedEntry: VoiceUnconfirmedComposeSubmission = {
                ...entry,
                boundRequestId: entry.boundRequestId || reqId,
                status: 'not_sent',
                consumed: true,
              };
              nextUnconfirmedCompose = nextUnconfirmedCompose.map((item, idx) =>
                idx === unconfirmedIdx ? updatedEntry : item
              );
              if (
                state.composer.phase === 'unconfirmed' &&
                state.composer.unconfirmedActionId === actionId &&
                !entry.dismissed
              ) {
                nextComposer = {
                  ...state.composer,
                  lateStatus: 'not_sent',
                  errorCode: isRateLimitReason(msg.reason) ? 'rate_limited' : 'unavailable',
                  notice: COMPOSE_LATE_NOT_SENT_NOTICE,
                };
              }
            } else if (msg.outcome === 'unknown' && entry.boundRequestId === '') {
              const updatedEntry: VoiceUnconfirmedComposeSubmission = {
                ...entry,
                boundRequestId: reqId,
              };
              nextUnconfirmedCompose = nextUnconfirmedCompose.map((item, idx) =>
                idx === unconfirmedIdx ? updatedEntry : item
              );
            }
          }
        }
      }

      // Draft pending action settlement requires exact action_id, matching revision,
      // and non-empty matching request_id, and applies only to send/check_status actions
      // (never edit or cancel).
      const matchingIdx = nextDrafts.findIndex((d) => {
        if (isTerminalDraftState(d.state)) return false;
        const pending = d.pendingActions[actionId];
        if (
          !pending ||
          pending.revision !== d.revision ||
          (pending.action !== 'send' && pending.action !== 'check_status')
        ) {
          return false;
        }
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
          composer: nextComposer,
          composerNotice: nextComposerNotice,
          activeTimerIds: nextTimers,
          countedDispatchedDraftIds: nextDispatched,
          countedUserComposedActionIds: nextUserComposed,
          stoppedComposeActionIds: nextStoppedCompose,
          unconfirmedComposeSubmissions: nextUnconfirmedCompose,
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
      if (event.code === 'voice_config_changed' && state.composer.phase === 'open') {
        return {
          state: {
            ...state,
            composer: createInitialComposerState(),
          },
          effects,
        };
      }
      if (
        state.composer.phase === 'submitting' &&
        state.composer.activeActionId &&
        (event.code === 'invalid_message' ||
          event.code === 'policy_violation' ||
          event.code === 'experiment_disabled' ||
          event.code === 'session_not_found')
      ) {
        const nextTimers = withTimersCleared(
          state.activeTimerIds,
          [state.composer.activeActionId],
          effects
        );
        return {
          state: {
            ...state,
            composer: {
              ...state.composer,
              phase: 'open',
              activeActionId: undefined,
              errorCode: 'unavailable',
              notice: 'Unable to send message. Try again or check your connection.',
            },
            activeTimerIds: nextTimers,
          },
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
      const scope = state.activeTimerIds[actionId];
      const nextTimers: Record<string, 'draft' | 'compose'> = { ...state.activeTimerIds };
      delete nextTimers[actionId];

      if (scope === 'compose') {
        if (state.composer.phase === 'submitting' && state.composer.activeActionId === actionId) {
          const nextUnconfirmed = rememberUnconfirmedComposeSubmission(
            state.unconfirmedComposeSubmissions,
            {
              actionId,
              boundRequestId: '',
              agentId: state.composer.agentId,
              recipientLabel: state.composer.recipientLabel,
              projectLabel: state.composer.projectLabel,
              body: state.composer.body,
              ...(state.composer.offerDraftId ? { offerDraftId: state.composer.offerDraftId } : {}),
              submittedAtMs: state.composer.sentAtMs ?? 0,
              status: 'delivery_unconfirmed',
              dismissed: false,
              consumed: false,
            }
          );
          return {
            state: {
              ...state,
              composer: {
                ...state.composer,
                phase: 'unconfirmed',
                activeActionId: undefined,
                unconfirmedActionId: actionId,
                lateStatus: 'delivery_unconfirmed',
                errorCode: 'delivery_unconfirmed',
                notice: COMPOSE_UNCONFIRMED_NOTICE,
              },
              unconfirmedComposeSubmissions: nextUnconfirmed,
              activeTimerIds: nextTimers,
            },
            effects,
          };
        }
        return { state: { ...state, activeTimerIds: nextTimers }, effects };
      }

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
