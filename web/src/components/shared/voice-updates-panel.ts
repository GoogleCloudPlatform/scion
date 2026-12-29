/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

/**
 * Voice -> Updates view (`<scion-voice-updates-panel>`).
 *
 * Renders proactive agent update cards with explicit text + icon state badges,
 * Play / Play again, Later (1 hour / Next session), Dismiss + Undo, Mute updates
 * from {agent}, Open thread (preserving return location), Review decision,
 * stale-read fallback banner, 409 conflict refetch, and a polite live region
 * that never steals keyboard focus.
 */

import { LitElement, html, css, nothing, type PropertyValues, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { keyed } from 'lit/directives/keyed.js';
import { repeat } from 'lit/directives/repeat.js';
import { buildAgentDMKey, chatConversationPath } from '../../client/chat-routes.js';
import type { VoiceCaptionEntry, VoiceControllerState } from '../../client/voice-controller.js';
import { getLoadedVoiceControllerModule } from '../../client/voice-controller-loader.js';
import {
  AUDIO_UNAVAILABLE_COPY,
  AUDIO_UNLOCK_FAILED_COPY,
  hasValidManualPlayBinding,
  isBusyRefusalReason,
  LEASE_CHANGED_STILL_OWNER_COPY,
  manualPlayBindingsMatch,
  resolveManualPlayBusyRecovery,
  VoiceManualPlayTracker,
  type ManualPlayBusyRecovery,
  type ManualPlayOutputReadyResult,
  type ManualPlayRefusedReason,
  type ManualPlayWakeHandleResult,
  type VoiceManualPlayBinding,
} from '../../client/voice-manual-play.js';
import {
  countUnreadPendingUpdates,
  fetchAllProactiveUpdates,
  fetchProactivePreferences,
  getVoiceProactiveStore,
  postProactiveUpdateAction,
  reconcileFullProactiveSnapshot,
  reconcileProactiveUpdates,
  VoiceProactiveApiError,
  type ProactiveLaterMode,
  type VoiceProactiveCategory,
  type VoiceProactiveChromeState,
  type VoiceProactiveDeliveryMode,
  type VoiceProactiveDeliveryStatus,
  type VoiceProactiveStore,
  type VoiceProactiveUpdate,
} from '../../client/voice-proactive.js';
import { formatInstant } from '../../utils/time.js';

interface StatusBadgeSpec {
  label: string;
  icon: string;
  tone: 'neutral' | 'info' | 'success' | 'warning';
}

/**
 * Current, authoritative evidence about why a pending update has not been
 * announced. Every field is optional; absent, unknown, stale or unloaded
 * evidence must be left undefined so it never produces a reason.
 */
export interface PendingReasonEvidence {
  /** Account preference delivery mode, only when freshly loaded. */
  deliveryMode?: VoiceProactiveDeliveryMode | undefined;
  /** This device is muted; only when the device state is loaded. */
  deviceMuted?: boolean | undefined;
  /** Announcements are off for this device; only when the device state is loaded. */
  announcementsOff?: boolean | undefined;
  /** Quiet hours are authoritatively active right now. */
  quietHoursActive?: boolean | undefined;
}

/** Returns the single most relevant setting for a pending update, or null. */
export function pendingReasonLabel(evidence?: PendingReasonEvidence): string | null {
  if (!evidence) return null;
  if (evidence.deliveryMode === 'cards_only') return 'No auto-announcement';
  if (evidence.deviceMuted === true) return 'Muted on this device';
  if (evidence.announcementsOff === true) return 'Announcements off on this device';
  if (evidence.quietHoursActive === true) return 'Quiet hours active';
  return null;
}

export interface MuteSourceCopy {
  /** Visible text for the one-click mute button. */
  buttonLabel: string;
  /** Accessible name & tooltip including project context when available. */
  buttonAriaLabel: string;
  /** Pre-tap scope hint shared by Dismiss and Mute via aria-describedby. */
  scopeHint: string;
  /** Post-mute confirmation banner text (shown only after server success). */
  successNotice: string;
}

export const CARD_ACTION_SCOPE_HINT =
  'Dismiss hides just this update. Mute stops future cards and announcements from this agent on all your devices.';

export function formatMuteSourceCopy(
  agentSlug?: string | null,
  projectSlug?: string | null
): MuteSourceCopy {
  const agent = agentSlug?.trim() || '';
  const project = projectSlug?.trim() || '';
  const agentTarget = agent || 'this agent';
  const targetWithProject = project ? `${agentTarget} (${project})` : agentTarget;
  return {
    buttonLabel: `Mute updates from ${agentTarget}`,
    buttonAriaLabel: `Mute updates from ${targetWithProject}`,
    scopeHint: CARD_ACTION_SCOPE_HINT,
    successNotice: `Updates from ${targetWithProject} muted on all your devices.`,
  };
}

export function getUpdateStatusBadge(
  status: VoiceProactiveDeliveryStatus,
  evidence?: PendingReasonEvidence
): StatusBadgeSpec {
  switch (status) {
    case 'pending': {
      const reason = pendingReasonLabel(evidence);
      return {
        label: reason ? `Pending · ${reason}` : 'Pending',
        icon: 'clock',
        tone: 'info',
      };
    }
    case 'claiming':
      return { label: 'Playing', icon: 'volume-up', tone: 'info' };
    case 'spoken':
      return { label: 'Played', icon: 'check-circle', tone: 'success' };
    case 'interrupted':
      return { label: 'Interrupted', icon: 'exclamation-circle', tone: 'warning' };
    case 'snoozed':
      return { label: 'Snoozed', icon: 'hourglass-split', tone: 'neutral' };
    case 'resolved':
      return { label: 'Resolved', icon: 'check2-circle', tone: 'success' };
    case 'dismissed':
      return { label: 'Dismissed', icon: 'x-circle', tone: 'neutral' };
    case 'superseded':
      return { label: 'Superseded', icon: 'archive', tone: 'neutral' };
    case 'expired':
      return { label: 'Expired', icon: 'clock-history', tone: 'neutral' };
    case 'card_only':
      return { label: 'No auto-announcement', icon: 'inbox', tone: 'neutral' };
    case 'catch_up':
      return { label: 'Catch-up', icon: 'collection', tone: 'neutral' };
    default:
      // Missing or unrecognized status: never infer a reason from settings.
      return { label: 'Status unknown', icon: 'question-circle', tone: 'neutral' };
  }
}

export interface UpdateSpokenCaptionMeta {
  readonly label: 'Spoken summary' | 'Summary caption' | 'Spoken caption';
  readonly statusLabel: 'Interrupted' | 'Playing' | 'Live' | 'Spoken' | 'Final';
  readonly isSpokenSummary: boolean;
}

/**
 * Labels a spoken caption bound to an Update card.
 * Uses "Spoken summary" strictly when the caption is an actual summary rendition
 * whose playback completed without interruption; never mislabels preview,
 * neutral, or count-only utterances as "Spoken summary".
 */
export function formatUpdateSpokenCaptionMeta(
  caption: VoiceCaptionEntry,
  isActivePlaying: boolean
): UpdateSpokenCaptionMeta {
  const isCompletedSpoken =
    Boolean(caption.playbackId) && caption.playbackCompleted === true && !caption.interrupted;
  const isActualSummary = caption.rendition === 'summary';
  const isSpokenSummary = isActualSummary && isCompletedSpoken;
  const label = isActualSummary
    ? isSpokenSummary
      ? 'Spoken summary'
      : 'Summary caption'
    : 'Spoken caption';

  let statusLabel: UpdateSpokenCaptionMeta['statusLabel'];
  if (caption.interrupted) {
    statusLabel = 'Interrupted';
  } else if (!caption.final) {
    statusLabel = isActivePlaying ? 'Playing' : 'Live';
  } else if (isActivePlaying) {
    statusLabel = 'Playing';
  } else if (isCompletedSpoken) {
    statusLabel = 'Spoken';
  } else {
    statusLabel = 'Final';
  }

  return { label, statusLabel, isSpokenSummary };
}

export function formatCategoryLabel(category: VoiceProactiveCategory): string {
  switch (category) {
    case 'blocker':
      return 'Blocker';
    case 'completion':
      return 'Completion';
    case 'decision':
      return 'Decision';
  }
}

export function buildUpdateThreadHref(
  update: VoiceProactiveUpdate,
  returnPath = '/voice?tab=updates'
): string {
  let basePath: string | null = null;
  if (update.source_conversation_id) {
    basePath = chatConversationPath({
      conversationKey: update.source_conversation_id,
      projectId: update.project_id,
    });
  }
  if (!basePath) {
    const dmKey = buildAgentDMKey(update.sender_agent_id, update.owner_user_id);
    if (dmKey) {
      basePath = chatConversationPath({ conversationKey: dmKey });
    }
  }
  if (!basePath) {
    basePath = `/chat/dm/${encodeURIComponent(update.sender_agent_id || update.id)}`;
  }
  const params = new URLSearchParams();
  if (update.source_message_id) {
    params.set('messageId', update.source_message_id);
  }
  params.set('returnTo', returnPath);
  return `${basePath}?${params.toString()}`;
}

export function buildUpdateDecisionHref(
  update: VoiceProactiveUpdate,
  returnPath = '/voice?tab=updates'
): string {
  const params = new URLSearchParams();
  if (update.decision_id) {
    params.set('decisionId', update.decision_id);
  }
  params.set('returnTo', returnPath);
  return `/projects/${encodeURIComponent(update.project_id)}/decisions?${params.toString()}`;
}

function isActionableStatus(update: VoiceProactiveUpdate): boolean {
  if (update.topic_state !== 'open') return false;
  switch (update.delivery_status) {
    case 'pending':
    case 'claiming':
    case 'catch_up':
    case 'card_only':
    case 'snoozed':
    case 'spoken':
    case 'interrupted':
      return true;
    default:
      return false;
  }
}

function isUpdateCaptionWithheld(update: VoiceProactiveUpdate): boolean {
  return (
    !update.summary?.trim() ||
    update.delivery_status === 'dismissed' ||
    update.delivery_status === 'superseded' ||
    update.delivery_status === 'expired'
  );
}

export interface VoiceManualPlayControllerSeam {
  getManualPlayBinding(): VoiceManualPlayBinding;
  subscribe(listener: (state: VoiceControllerState) => void): () => void;
  stopPlayback?(reason?: string): void;
  clearProactiveUpdateCaptions?(updateIds: readonly string[]): void;
  needsManualPlayOutputUnlock?(): boolean;
  prepareManualPlayOutput?(options?: {
    timeoutMs?: number;
    isStillCurrent?: () => boolean;
  }): Promise<ManualPlayOutputReadyResult>;
}

interface CardPlayNotice {
  readonly message: string;
  readonly reason?: ManualPlayRefusedReason | undefined;
  readonly recovery?: ManualPlayBusyRecovery | undefined;
  readonly sessionId?: string | null | undefined;
  readonly sessionEpoch?: number | undefined;
}

interface DismissedUndoRecord {
  id: string;
  revision: number;
  sender: string;
}

@customElement('scion-voice-updates-panel')
export class ScionVoiceUpdatesPanel extends LitElement {
  /** Injectable proactive store seam for unit tests; defaults to app singleton. */
  @property({ attribute: false })
  store: VoiceProactiveStore | null = null;

  /** Injectable VoiceController seam for manual Play binding & playback tracking. */
  @property({ attribute: false })
  manualPlayController: VoiceManualPlayControllerSeam | null = null;

  /** Optional override for manual Play claim timeout (used by tests). */
  @property({ attribute: false })
  manualPlayTimeoutMs: number | undefined = undefined;

  /** Optional override for post-claim settlement timeout (used by tests). */
  @property({ attribute: false })
  manualPlaySettleTimeoutMs: number | undefined = undefined;

  /** Optional override for suspended-output unlock timeout (used by tests). */
  @property({ attribute: false })
  manualPlayUnlockTimeoutMs: number | undefined = undefined;

  @state() private updates: VoiceProactiveUpdate[] = [];
  @state() private cursor = 0;
  @state() private loading = true;
  @state() private refreshing = false;
  @state() private staleError: string | null = null;
  @state() private actionBusyId: string | null = null;
  @state() private openLaterMenuId: string | null = null;
  @state() private dismissedUndo: DismissedUndoRecord | null = null;
  @state() private mutedNotice: string | null = null;
  @state() private conflictNotice: string | null = null;
  @state() private playNotices: Readonly<Record<string, CardPlayNotice>> = {};
  @state() private proactiveUpdateCaptions: Readonly<Record<string, VoiceCaptionEntry>> = {};
  @state() private activePlaybackId: string | null = null;
  @state() private manualPlayRevision = 0;
  @state() private liveAnnouncement = '';
  @state() private liveAnnouncementSeq = 0;

  private knownUpdateIds = new Set<string>();
  private hasInitialLoad = false;
  private unsubscribeWake: (() => void) | null = null;
  private unsubscribeController: (() => void) | null = null;
  private subscribedControllerRef: VoiceManualPlayControllerSeam | null = null;
  private lastVoiceState: VoiceControllerState | null = null;
  private lastBindingSessionKey: string | null = null;
  private manualPlayTracker: VoiceManualPlayTracker | null = null;
  private unlockingPlayUpdateId: string | null = null;
  private unlockingPlayToken = 0;
  private latestManualPlayAttemptId = new Map<string, string>();
  private earlyRefusedAttemptIdByUpdate = new Map<string, string>();
  private seenAudioUnavailableCaptions = new Set<string>();
  private controllerSeeded = false;
  private deliveryModeSeq = 0;
  private deliveryModeLoading = false;
  private connected = false;
  private unsubscribeStore: (() => void) | null = null;
  @state() private deliveryMode: VoiceProactiveDeliveryMode | null = null;
  @state() private storeState: VoiceProactiveChromeState | null = null;
  private markingSeenIds = new Set<string>();
  private markSeenConflictRevisions = new Map<string, number>();
  private refreshInFlight = false;
  private refreshQueued = false;
  private refreshQueuedFull = false;

  static override styles = css`
    :host {
      display: block;
    }

    .updates-header {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      margin-bottom: 0.875rem;
    }

    .section-heading {
      margin: 0;
      font-size: 0.9375rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .section-note {
      font-size: 0.75rem;
      font-weight: 400;
      color: var(--scion-text-muted);
      margin-left: 0.375rem;
    }

    .stale-banner {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      padding: 0.75rem 1rem;
      margin-bottom: 0.875rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-warning-500);
      background: var(--scion-bg-subtle);
      color: var(--scion-warning-600);
      font-size: 0.875rem;
    }

    .undo-bar,
    .mute-notice,
    .conflict-banner {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      padding: 0.625rem 0.875rem;
      margin-bottom: 0.875rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      color: var(--scion-text);
      font-size: 0.875rem;
      min-width: 0;
      overflow-wrap: anywhere;
    }

    .updates-list {
      display: flex;
      flex-direction: column;
      gap: 0.875rem;
      list-style: none;
      margin: 0;
      padding: 0;
    }

    .update-card {
      padding: 1rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      display: flex;
      flex-direction: column;
      gap: 0.625rem;
      min-width: 0;
    }

    .card-top {
      display: flex;
      flex-wrap: wrap;
      align-items: flex-start;
      justify-content: space-between;
      gap: 0.5rem;
    }

    .update-heading {
      margin: 0;
      font-size: 0.9375rem;
      font-weight: 600;
      color: var(--scion-text);
      overflow-wrap: anywhere;
    }

    .status-badge {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      padding: 0.1875rem 0.625rem;
      border-radius: var(--scion-radius-full);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-size: 0.75rem;
      font-weight: 600;
      white-space: nowrap;
    }

    .status-badge[data-tone='info'] {
      border-color: var(--scion-primary);
      background: var(--scion-badge-primary-bg);
      color: var(--scion-badge-primary-text);
    }

    .status-badge[data-tone='success'] {
      border-color: var(--scion-success-500);
      color: var(--scion-success-600);
    }

    .status-badge[data-tone='warning'] {
      border-color: var(--scion-warning-500);
      color: var(--scion-warning-600);
    }

    .card-summary {
      margin: 0;
      font-size: 0.875rem;
      color: var(--scion-text);
      line-height: 1.5;
      overflow-wrap: anywhere;
    }

    .card-spoken-caption {
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      border-left: 3px solid var(--scion-primary);
      background: var(--scion-surface);
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
      min-width: 0;
    }

    .card-spoken-caption-meta {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .card-spoken-caption-meta strong {
      color: var(--scion-text);
      font-weight: 600;
    }

    .card-spoken-caption-text {
      margin: 0;
      font-size: 0.8125rem;
      color: var(--scion-text);
      line-height: 1.45;
      overflow-wrap: anywhere;
    }

    .card-actions {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
      margin-top: 0.125rem;
      min-width: 0;
    }

    .card-action-scope {
      margin: 0;
      font-size: 0.75rem;
      line-height: 1.4;
      color: var(--scion-text-muted);
      overflow-wrap: anywhere;
    }

    .play-notice {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      margin: 0;
      padding: 0.375rem 0.625rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-warning-500);
      background: var(--scion-surface);
      color: var(--scion-warning-600);
      font-size: 0.8125rem;
      line-height: 1.4;
      overflow-wrap: anywhere;
    }

    .play-notice-text {
      margin: 0;
      flex: 1 1 auto;
      min-width: 0;
    }

    .play-notice-action {
      flex-shrink: 0;
    }

    .later-wrapper {
      position: relative;
      display: inline-flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.375rem;
    }

    .later-menu {
      display: inline-flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.375rem;
      padding: 0.25rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
    }

    .action-btn {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      gap: 0.375rem;
      min-height: 2.25rem;
      max-width: 100%;
      padding: 0.375rem 0.75rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-size: 0.8125rem;
      font-weight: 500;
      text-align: left;
      overflow-wrap: anywhere;
      cursor: pointer;
      transition:
        background 0.15s ease,
        border-color 0.15s ease;
    }

    .action-btn > sl-icon {
      flex-shrink: 0;
    }

    .action-btn:hover:not(:disabled) {
      background: var(--scion-bg-subtle);
      border-color: var(--scion-text-muted);
    }

    .action-btn:disabled {
      opacity: 0.5;
      cursor: not-allowed;
    }

    .card-link {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
      font-size: 0.8125rem;
      font-weight: 500;
      color: var(--scion-badge-primary-text);
      text-decoration: none;
      padding: 0.375rem 0.5rem;
    }

    .card-link:hover {
      text-decoration: underline;
    }

    .empty-note {
      margin: 0;
      font-size: 0.875rem;
      color: var(--scion-text-muted);
    }

    .sr-only {
      position: absolute;
      width: 1px;
      height: 1px;
      margin: -1px;
      padding: 0;
      overflow: hidden;
      clip: rect(0, 0, 0, 0);
      white-space: nowrap;
      border: 0;
    }

    @media (max-width: 640px) {
      .action-btn,
      .card-link {
        min-height: 44px;
        min-width: 44px;
      }
    }

    @media (prefers-reduced-motion: reduce) {
      .action-btn {
        transition: none;
      }
    }
  `;

  private activeStore(): VoiceProactiveStore {
    return this.store ?? getVoiceProactiveStore();
  }

  private activeManualPlayController(): VoiceManualPlayControllerSeam | null {
    return (
      this.manualPlayController ?? getLoadedVoiceControllerModule()?.getVoiceController() ?? null
    );
  }

  private ensureManualPlayTracker(): VoiceManualPlayTracker {
    if (!this.manualPlayTracker) {
      this.manualPlayTracker = new VoiceManualPlayTracker({
        ...(this.manualPlayTimeoutMs !== undefined ? { timeoutMs: this.manualPlayTimeoutMs } : {}),
        ...(this.manualPlaySettleTimeoutMs !== undefined
          ? { settleTimeoutMs: this.manualPlaySettleTimeoutMs }
          : {}),
        onTimeout: (ev) => {
          this.manualPlayRevision++;
          this.setPlayNotice(ev.updateId, ev.feedback);
          this.announceStatus(ev.feedback);
          if (ev.shouldRefetch && this.connected) {
            void this.loadUpdates(true);
          }
        },
      });
    }
    return this.manualPlayTracker;
  }

  private announceStatus(message: string): void {
    this.liveAnnouncement = message;
    if (message) {
      this.liveAnnouncementSeq++;
    }
  }

  private clearObsoleteLiveAnnouncement(clearedMessages: readonly string[]): void {
    if (!this.liveAnnouncement || clearedMessages.length === 0) return;
    if (!clearedMessages.includes(this.liveAnnouncement)) return;
    const stillShown = Object.values(this.playNotices).some(
      (n) => n.message === this.liveAnnouncement
    );
    if (!stillShown) {
      this.liveAnnouncement = '';
    }
  }

  private setPlayNotice(updateId: string, notice: string | CardPlayNotice): void {
    const entry: CardPlayNotice = typeof notice === 'string' ? { message: notice } : notice;
    if (!entry.message) return;
    this.playNotices = { ...this.playNotices, [updateId]: entry };
  }

  private clearPlayNotice(updateId: string): void {
    const removed = this.playNotices[updateId];
    if (!removed) return;
    const next = { ...this.playNotices };
    delete next[updateId];
    this.playNotices = next;
    this.clearObsoleteLiveAnnouncement([removed.message]);
  }

  private isConfirmedLocalPlayback(
    ctrl: VoiceManualPlayControllerSeam | null,
    voiceState: VoiceControllerState | null,
    binding: VoiceManualPlayBinding | null
  ): { readonly active: boolean; readonly playbackId: string | null } {
    if (!ctrl || !voiceState || !binding || typeof ctrl.stopPlayback !== 'function') {
      return { active: false, playbackId: null };
    }
    const playbackId =
      typeof voiceState.activePlaybackId === 'string' ? voiceState.activePlaybackId.trim() : '';
    const matchesLiveSession =
      voiceState.connectionState === 'connected' &&
      voiceState.playbackOwner === true &&
      voiceState.sessionId === binding.sessionId &&
      voiceState.epoch === binding.sessionEpoch;
    if (voiceState.playbackActive === true && playbackId.length > 0 && matchesLiveSession) {
      return { active: true, playbackId };
    }
    return { active: false, playbackId: null };
  }

  private applyPlayRefusal(
    res: Extract<ManualPlayWakeHandleResult, { readonly matched: true }>
  ): void {
    if (!res.suppressAnnouncement) {
      if (isBusyRefusalReason(res.reason)) {
        const ctrl = this.activeManualPlayController();
        const binding = ctrl?.getManualPlayBinding() ?? null;
        const localPlayback = this.isConfirmedLocalPlayback(ctrl, this.lastVoiceState, binding);
        const recovery = resolveManualPlayBusyRecovery({
          binding,
          playbackActive: localPlayback.active,
          activePlaybackId: localPlayback.playbackId,
          canStopPlayback: typeof ctrl?.stopPlayback === 'function',
        });
        this.setPlayNotice(res.updateId, {
          message: recovery.feedback,
          reason: res.reason,
          recovery,
          sessionId: binding?.sessionId ?? null,
          sessionEpoch: binding?.sessionEpoch,
        });
        this.announceStatus(recovery.feedback);
      } else {
        this.setPlayNotice(res.updateId, {
          message: res.feedback,
          reason: res.reason,
        });
        this.announceStatus(res.feedback);
      }
    }
    if (res.shouldRefetch) {
      void this.loadUpdates(true);
    }
  }

  private pruneStaleBusyNotices(
    ctrl: VoiceManualPlayControllerSeam | null,
    voiceState: VoiceControllerState | null,
    binding: VoiceManualPlayBinding | null
  ): void {
    const entries = Object.entries(this.playNotices);
    if (entries.length === 0) return;

    const localPlayback = this.isConfirmedLocalPlayback(ctrl, voiceState, binding);
    const currentSessionKey =
      binding?.connected && binding.sessionId
        ? `${binding.sessionId}:${binding.sessionEpoch}`
        : null;

    let changed = false;
    const clearedMessages: string[] = [];
    const next: Record<string, CardPlayNotice> = {};
    for (const [id, notice] of entries) {
      if (!isBusyRefusalReason(notice.reason)) {
        next[id] = notice;
        continue;
      }
      const noticeSessionKey = notice.sessionId
        ? `${notice.sessionId}:${notice.sessionEpoch ?? 0}`
        : null;
      if (
        noticeSessionKey &&
        currentSessionKey !== noticeSessionKey &&
        this.lastBindingSessionKey !== null
      ) {
        changed = true;
        clearedMessages.push(notice.message);
        continue;
      }
      if (
        notice.recovery?.kind === 'stop_playback' &&
        (!localPlayback.active || localPlayback.playbackId !== notice.recovery.playbackId)
      ) {
        changed = true;
        clearedMessages.push(notice.message);
        continue;
      }
      next[id] = notice;
    }
    if (changed) {
      this.playNotices = next;
      this.clearObsoleteLiveAnnouncement(clearedMessages);
    }
  }

  private focusPlayButton(updateId: string): void {
    void this.updateComplete.then(() => {
      if (!this.connected) return;
      const btn = this.renderRoot.querySelector<HTMLButtonElement>(
        `[data-action-play="${CSS.escape(updateId)}"]`
      );
      btn?.focus();
    });
  }

  private handleBusyStopPlayback(updateId: string): void {
    const notice = this.playNotices[updateId];
    if (notice?.recovery?.kind !== 'stop_playback') {
      this.clearPlayNotice(updateId);
      return;
    }
    const ctrl = this.activeManualPlayController();
    const binding = ctrl?.getManualPlayBinding() ?? null;
    const localPlayback = this.isConfirmedLocalPlayback(ctrl, this.lastVoiceState, binding);
    const stoppedPlaybackId = notice.recovery.playbackId;
    const didStop = localPlayback.active && localPlayback.playbackId === stoppedPlaybackId;

    if (didStop) {
      ctrl?.stopPlayback?.('manual_play_busy_recovery');
    }

    // Clear this card's warning and any sibling cards waiting on the same stopped playback.
    const next: Record<string, CardPlayNotice> = {};
    const clearedMessages: string[] = [];
    let changed = false;
    for (const [id, entry] of Object.entries(this.playNotices)) {
      if (
        id === updateId ||
        (entry.recovery?.kind === 'stop_playback' &&
          entry.recovery.playbackId === stoppedPlaybackId)
      ) {
        changed = true;
        clearedMessages.push(entry.message);
        continue;
      }
      next[id] = entry;
    }
    if (changed) {
      this.playNotices = next;
    }
    if (didStop) {
      this.announceStatus('Playback stopped. Select Play to try again.');
    } else {
      this.clearObsoleteLiveAnnouncement(clearedMessages);
    }
    // Never auto-play after recovery; move focus back to Play for an explicit separate tap.
    this.focusPlayButton(updateId);
  }

  private handleBusyBackToPlay(updateId: string): void {
    this.clearPlayNotice(updateId);
    this.focusPlayButton(updateId);
  }

  private ensureControllerSubscription(): void {
    const ctrl = this.activeManualPlayController();
    if (ctrl === this.subscribedControllerRef) return;
    this.unsubscribeController?.();
    this.unsubscribeController = null;
    this.subscribedControllerRef = ctrl;
    this.lastVoiceState = null;
    this.lastBindingSessionKey = null;
    this.proactiveUpdateCaptions = {};
    this.activePlaybackId = null;
    this.controllerSeeded = false;
    this.seenAudioUnavailableCaptions.clear();
    if (!ctrl) return;
    this.unsubscribeController = ctrl.subscribe((voiceState) => {
      this.handleControllerState(ctrl, voiceState);
    });
  }

  private handleControllerState(
    ctrl: VoiceManualPlayControllerSeam,
    voiceState: VoiceControllerState
  ): void {
    const tracker = this.ensureManualPlayTracker();
    const binding = ctrl.getManualPlayBinding();
    this.lastVoiceState = voiceState;
    this.lastBindingSessionKey =
      binding.connected && binding.sessionId ? `${binding.sessionId}:${binding.sessionEpoch}` : '';
    this.proactiveUpdateCaptions = voiceState.proactiveUpdateCaptions ?? {};
    this.activePlaybackId = voiceState.playbackActive
      ? (voiceState.activePlaybackId ?? null)
      : null;

    this.pruneStaleBusyNotices(ctrl, voiceState, binding);

    const cancelled = tracker.handleBindingChange(binding);
    if (cancelled.length > 0) {
      this.manualPlayRevision++;
      for (const ev of cancelled) {
        this.setPlayNotice(ev.updateId, ev.feedback);
        this.announceStatus(ev.feedback);
      }
    }

    const activeIds = voiceState.activeProactivePlaybackUpdateIds ?? [];
    for (const updateId of activeIds) {
      if (tracker.recordLocalPlaybackStarted(updateId, binding)) {
        this.manualPlayRevision++;
      }
    }

    const captions = voiceState.captions ?? [];
    if (!this.controllerSeeded) {
      this.controllerSeeded = true;
      for (const cap of captions) {
        if (
          cap.speaker === 'assistant' &&
          cap.final &&
          !cap.playbackId &&
          cap.text.trim() === AUDIO_UNAVAILABLE_COPY
        ) {
          this.seenAudioUnavailableCaptions.add(`${cap.epoch}:${cap.spanId}`);
        }
      }
      return;
    }

    for (const cap of captions) {
      if (
        cap.speaker !== 'assistant' ||
        !cap.final ||
        cap.playbackId ||
        cap.text.trim() !== AUDIO_UNAVAILABLE_COPY
      ) {
        continue;
      }
      const key = `${cap.epoch}:${cap.spanId}`;
      if (this.seenAudioUnavailableCaptions.has(key)) continue;
      this.seenAudioUnavailableCaptions.add(key);

      const dedupe = tracker.handleAudioUnavailableCaption(cap.epoch);
      if (dedupe.attributedAttemptId && !dedupe.suppressAnnouncement) {
        const pending = tracker
          .listPending()
          .find((p) => p.attemptId === dedupe.attributedAttemptId);
        if (pending) {
          this.setPlayNotice(pending.updateId, dedupe.feedback);
          this.announceStatus(dedupe.feedback);
        }
      }
    }
  }

  override connectedCallback(): void {
    super.connectedCallback();
    this.connected = true;
    document.addEventListener('visibilitychange', this.onVisibilityChange);
    this.ensureManualPlayTracker();
    this.ensureControllerSubscription();
    const store = this.activeStore();
    this.storeState = store.getState();
    this.unsubscribeStore = store.subscribe((state) => {
      this.storeState = state;
    });
    this.unsubscribeWake = store.subscribeWake((detail) => {
      if (detail.kind === 'update_changed' && detail.action === 'play_refused') {
        const res = this.ensureManualPlayTracker().handleWake(detail);
        if (res.matched) {
          this.earlyRefusedAttemptIdByUpdate.set(res.updateId, res.attemptId);
          this.manualPlayRevision++;
          this.applyPlayRefusal(res);
        }
        return;
      }
      if (detail.kind === 'prefs_changed' || detail.kind === 'visibility') {
        void this.refreshDeliveryMode();
      }
      if (detail.kind !== 'device_changed') {
        void this.loadUpdates(true);
      }
    });
    void this.loadUpdates(false);
  }

  override updated(changed: PropertyValues): void {
    super.updated(changed);
    if (this.connected && changed.has('manualPlayController')) {
      this.ensureControllerSubscription();
    }
  }

  private readonly onVisibilityChange = (): void => {
    if (document.visibilityState === 'visible') {
      void this.refreshDeliveryMode();
    }
  };

  /** Drops the current delivery-mode evidence immediately, then reloads it. */
  private async refreshDeliveryMode(): Promise<void> {
    this.deliveryMode = null;
    await this.loadDeliveryMode();
  }

  /**
   * Loads the delivery mode. Only the latest request while the panel is
   * connected may apply; any failure leaves no evidence so no reason is shown.
   */
  private async loadDeliveryMode(): Promise<void> {
    const seq = ++this.deliveryModeSeq;
    this.deliveryModeLoading = true;
    let mode: VoiceProactiveDeliveryMode | null;
    try {
      mode = (await fetchProactivePreferences()).delivery_mode;
    } catch {
      mode = null;
    }
    if (seq !== this.deliveryModeSeq) return;
    this.deliveryModeLoading = false;
    if (!this.connected) return;
    this.deliveryMode = mode;
  }

  private currentEvidence(): PendingReasonEvidence {
    const s = this.storeState;
    const loaded = Boolean(s?.deviceLoaded);
    return {
      deliveryMode: this.deliveryMode ?? undefined,
      deviceMuted: loaded ? s?.muted : undefined,
      announcementsOff: loaded ? s?.allowAnnouncements === false : undefined,
    };
  }

  override disconnectedCallback(): void {
    this.connected = false;
    this.unlockingPlayUpdateId = null;
    this.unlockingPlayToken++;
    this.deliveryModeSeq++;
    this.deliveryMode = null;
    this.deliveryModeLoading = false;
    document.removeEventListener('visibilitychange', this.onVisibilityChange);
    this.unsubscribeWake?.();
    this.unsubscribeWake = null;
    this.unsubscribeStore?.();
    this.unsubscribeStore = null;
    this.unsubscribeController?.();
    this.unsubscribeController = null;
    this.subscribedControllerRef = null;
    this.lastVoiceState = null;
    this.lastBindingSessionKey = null;
    this.manualPlayTracker?.dispose();
    this.manualPlayTracker = null;
    this.latestManualPlayAttemptId.clear();
    this.earlyRefusedAttemptIdByUpdate.clear();
    this.seenAudioUnavailableCaptions.clear();
    this.markSeenConflictRevisions.clear();
    this.controllerSeeded = false;
    super.disconnectedCallback();
  }

  /**
   * Loads initial updates or reconciles delta updates via cursor.
   * Delta fetches (`cursor > 0`) automatically send `include_archived=true`.
   * Never steals keyboard focus.
   */
  async loadUpdates(isDelta = false): Promise<void> {
    if (this.refreshInFlight) {
      this.refreshQueued = true;
      if (!isDelta) {
        this.refreshQueuedFull = true;
      }
      return;
    }
    this.refreshInFlight = true;
    if (isDelta) {
      this.refreshing = true;
    } else if (!this.hasInitialLoad) {
      this.loading = true;
    } else {
      this.refreshing = true;
    }

    try {
      const useCursor = isDelta && this.cursor > 0 ? this.cursor : 0;
      const res = await fetchAllProactiveUpdates({
        cursor: useCursor,
        limit: 50,
        includeArchived: useCursor > 0,
      });

      const isCompleteFullSnapshot = useCursor === 0 && !res.truncated;
      const merged = isCompleteFullSnapshot
        ? reconcileFullProactiveSnapshot(this.updates, res.updates)
        : reconcileProactiveUpdates(this.updates, res.updates);

      // Announce polite count-only changes for newly arrived updates after initial load.
      let newCount = 0;
      for (const item of merged) {
        if (!this.knownUpdateIds.has(item.id)) {
          this.knownUpdateIds.add(item.id);
          if (this.hasInitialLoad && item.delivery_status !== 'dismissed') {
            newCount++;
          }
        }
      }
      if (newCount > 0) {
        this.announceStatus(
          newCount === 1 ? '1 new agent update' : `${newCount} new agent updates`
        );
      }

      const prevUpdates = this.updates;
      this.updates = merged;
      this.pruneRevokedOrRedactedCaptions(prevUpdates, merged, isCompleteFullSnapshot);
      this.cursor = useCursor > 0 ? Math.max(this.cursor, res.next_cursor) : res.next_cursor;
      this.staleError = null;
      this.hasInitialLoad = true;

      if (this.manualPlayTracker) {
        let trackerChanged = false;
        for (const item of merged) {
          const reconciled = this.manualPlayTracker.reconcileDeliveryStatus(
            item.id,
            item.delivery_status,
            item.revision
          );
          if (reconciled.outcome === 'claiming' || reconciled.clearedPending) {
            trackerChanged = true;
          }
          if (
            reconciled.outcome === 'claiming' ||
            reconciled.settledAsPlayed ||
            !isActionableStatus(item)
          ) {
            this.clearPlayNotice(item.id);
          }
        }
        if (trackerChanged) {
          this.manualPlayRevision++;
        }
      }

      this.activeStore().setUnreadPendingCount(countUnreadPendingUpdates(merged), true);

      void this.markVisibleUnseenCards(merged);
      // Preferences are only needed to explain pending cards; load them lazily.
      // A failed or cleared load is retried on the next refresh.
      if (
        this.connected &&
        this.deliveryMode === null &&
        !this.deliveryModeLoading &&
        merged.some((u) => u.delivery_status === 'pending')
      ) {
        void this.loadDeliveryMode();
      }
    } catch (err) {
      // Retain previously loaded authorized cards with a visible Stale · Retry banner.
      this.staleError = err instanceof Error ? err.message : 'Unable to refresh agent updates.';
    } finally {
      this.loading = false;
      this.refreshing = false;
      this.refreshInFlight = false;
      if (this.refreshQueued) {
        const queuedIsDelta = !this.refreshQueuedFull;
        this.refreshQueued = false;
        this.refreshQueuedFull = false;
        void this.loadUpdates(queuedIsDelta);
      }
    }
  }

  private async markVisibleUnseenCards(items: readonly VoiceProactiveUpdate[]): Promise<void> {
    if (typeof document !== 'undefined' && document.visibilityState === 'hidden') {
      return;
    }
    const itemsById = new Map(items.map((u) => [u.id, u]));
    for (const [id, conflictedRev] of this.markSeenConflictRevisions) {
      const current = itemsById.get(id);
      if (!current || Boolean(current.seen_at) || current.revision !== conflictedRev) {
        this.markSeenConflictRevisions.delete(id);
      }
    }
    const candidates = items.filter(
      (u) =>
        !u.seen_at &&
        (u.delivery_status === 'pending' ||
          u.delivery_status === 'card_only' ||
          u.delivery_status === 'catch_up') &&
        !this.markingSeenIds.has(u.id) &&
        this.markSeenConflictRevisions.get(u.id) !== u.revision
    );
    if (candidates.length === 0) return;

    let needsRefetch = false;
    const results = await Promise.all(
      candidates.map(async (item) => {
        this.markingSeenIds.add(item.id);
        try {
          const res = await postProactiveUpdateAction(item.id, {
            action: 'mark_seen',
            expected_revision: item.revision,
          });
          this.markSeenConflictRevisions.delete(item.id);
          return res.update;
        } catch (err) {
          if (err instanceof VoiceProactiveApiError && err.isConflict) {
            this.markSeenConflictRevisions.set(item.id, item.revision);
            needsRefetch = true;
          }
          return null;
        } finally {
          this.markingSeenIds.delete(item.id);
        }
      })
    );

    if (!this.isConnected) return;

    const successfulUpdates = results.filter((u): u is VoiceProactiveUpdate => u !== null);
    if (successfulUpdates.length > 0) {
      this.updates = reconcileProactiveUpdates(this.updates, successfulUpdates);
      this.activeStore().setUnreadPendingCount(countUnreadPendingUpdates(this.updates), true);
    }

    if (needsRefetch && this.isConnected) {
      void this.loadUpdates(true);
    }
  }

  private async runManualPlay(update: VoiceProactiveUpdate): Promise<void> {
    if (this.staleError || !isActionableStatus(update)) return;
    if (this.unlockingPlayUpdateId !== null) return;
    const tracker = this.ensureManualPlayTracker();
    if (tracker.isInFlight(update.id)) return;

    this.ensureControllerSubscription();
    const ctrl = this.activeManualPlayController();
    let deviceMuted = Boolean(this.storeState?.muted);
    let binding: VoiceManualPlayBinding | null = ctrl?.getManualPlayBinding() ?? null;

    this.conflictNotice = null;
    this.clearPlayNotice(update.id);

    const shouldPrepareOutput =
      !deviceMuted &&
      Boolean(ctrl?.prepareManualPlayOutput) &&
      (hasValidManualPlayBinding(binding) ||
        Boolean(this.lastVoiceState?.reconnectNeedsAccessCheck)) &&
      (ctrl?.needsManualPlayOutputUnlock ? ctrl.needsManualPlayOutputUnlock() : true);

    if (shouldPrepareOutput && ctrl?.prepareManualPlayOutput) {
      const unlockToken = ++this.unlockingPlayToken;
      this.unlockingPlayUpdateId = update.id;
      this.manualPlayRevision++;

      const isUnlockStillCurrent = (): boolean => {
        if (!this.connected || !this.isConnected || this.staleError) return false;
        if (this.manualPlayTracker !== tracker) return false;
        if (this.unlockingPlayToken !== unlockToken) return false;
        if (this.storeState?.muted) return false;
        if (tracker.isInFlight(update.id)) return false;
        if (this.activeManualPlayController() !== ctrl) return false;
        const latest = this.updates.find((u) => u.id === update.id);
        return Boolean(latest && isActionableStatus(latest) && latest.revision === update.revision);
      };

      let prep: ManualPlayOutputReadyResult;
      try {
        prep = await ctrl.prepareManualPlayOutput({
          ...(this.manualPlayUnlockTimeoutMs !== undefined
            ? { timeoutMs: this.manualPlayUnlockTimeoutMs }
            : {}),
          isStillCurrent: isUnlockStillCurrent,
        });
      } catch {
        prep = {
          ok: false,
          reason: 'audio_unlock_failed',
          feedback: AUDIO_UNLOCK_FAILED_COPY,
        };
      } finally {
        if (this.unlockingPlayToken === unlockToken) {
          this.unlockingPlayUpdateId = null;
          this.manualPlayRevision++;
        }
      }

      if (!this.connected || !this.isConnected || this.staleError) return;
      if (this.manualPlayTracker !== tracker) return;
      if (this.unlockingPlayToken !== unlockToken) return;

      const latestUpdate = this.updates.find((u) => u.id === update.id);
      if (
        !latestUpdate ||
        !isActionableStatus(latestUpdate) ||
        latestUpdate.revision !== update.revision
      ) {
        return;
      }

      deviceMuted = Boolean(this.storeState?.muted);
      if (deviceMuted) {
        const mutedCheck = tracker.beginPlay({
          updateId: latestUpdate.id,
          expectedRevision: latestUpdate.revision,
          deviceMuted: true,
          binding: ctrl.getManualPlayBinding(),
        });
        if (!mutedCheck.ok && mutedCheck.feedback) {
          this.setPlayNotice(update.id, mutedCheck.feedback);
          this.announceStatus(mutedCheck.feedback);
        }
        return;
      }

      if (!prep.ok) {
        if (prep.feedback) {
          this.setPlayNotice(update.id, prep.feedback);
          this.announceStatus(prep.feedback);
        }
        return;
      }

      if (tracker.isInFlight(update.id)) return;
      if (this.activeManualPlayController() !== ctrl) return;
      const liveBinding = ctrl.getManualPlayBinding();
      if (!manualPlayBindingsMatch(prep.binding, liveBinding)) {
        const driftFeedback =
          liveBinding.playbackOwner === true
            ? LEASE_CHANGED_STILL_OWNER_COPY
            : 'Voice audio control changed for this tab. Select Listen here, then try again.';
        this.setPlayNotice(update.id, driftFeedback);
        this.announceStatus(driftFeedback);
        return;
      }
      binding = prep.binding;
    }

    const begun = tracker.beginPlay({
      updateId: update.id,
      expectedRevision: update.revision,
      deviceMuted,
      binding,
    });
    if (!begun.ok) {
      if (begun.reason !== 'already_in_flight' && begun.feedback) {
        this.setPlayNotice(update.id, begun.feedback);
        this.announceStatus(begun.feedback);
      }
      return;
    }

    this.latestManualPlayAttemptId.set(update.id, begun.attemptId);
    this.earlyRefusedAttemptIdByUpdate.delete(update.id);
    this.manualPlayRevision++;

    const isCurrentManualPlayAttempt = (): boolean =>
      this.connected &&
      this.manualPlayTracker === tracker &&
      this.latestManualPlayAttemptId.get(update.id) === begun.attemptId;

    try {
      const res = await postProactiveUpdateAction(update.id, begun.request);
      if (!isCurrentManualPlayAttempt()) return;

      const accepted = tracker.recordHttpAccepted(
        update.id,
        begun.attemptId,
        res.update.revision,
        res.update.delivery_status
      );
      const settledByEarlyRefusal =
        !accepted.accepted && this.earlyRefusedAttemptIdByUpdate.get(update.id) === begun.attemptId;
      if (!accepted.accepted && !settledByEarlyRefusal) return;
      if (settledByEarlyRefusal) {
        this.earlyRefusedAttemptIdByUpdate.delete(update.id);
      }

      const prevUpdates = this.updates;
      this.updates = reconcileProactiveUpdates(this.updates, [res.update]);
      this.pruneRevokedOrRedactedCaptions(prevUpdates, this.updates, false);
      this.activeStore().setUnreadPendingCount(countUnreadPendingUpdates(this.updates), true);
      if (!accepted.accepted) return;
      this.manualPlayRevision++;

      if (accepted.earlyRefusal) {
        this.applyPlayRefusal(accepted.earlyRefusal);
      }
      if (
        accepted.earlySettlement?.outcome === 'claiming' ||
        accepted.earlySettlement?.settledAsPlayed
      ) {
        this.clearPlayNotice(update.id);
      }
    } catch (err) {
      if (!this.connected || this.manualPlayTracker !== tracker) return;
      const failedCurrent = tracker.recordHttpFailed(update.id, begun.attemptId);
      if (!failedCurrent || !isCurrentManualPlayAttempt()) return;
      this.manualPlayRevision++;
      if (
        err instanceof VoiceProactiveApiError &&
        (err.isConflict || err.status === 404 || err.code === 'not_found')
      ) {
        await this.handleConflictRefetch(update.id, isCurrentManualPlayAttempt);
      } else {
        this.setPlayNotice(
          update.id,
          err instanceof Error ? err.message : 'Could not update this notice. Try again.'
        );
      }
    }
  }

  private async runCardAction(
    update: VoiceProactiveUpdate,
    action: 'play' | 'later' | 'dismiss' | 'mute_source',
    laterMode?: ProactiveLaterMode
  ): Promise<void> {
    if (action === 'play') {
      await this.runManualPlay(update);
      return;
    }
    if (this.actionBusyId || this.staleError) return;
    this.actionBusyId = update.id;
    this.conflictNotice = null;
    if (action === 'later') {
      this.openLaterMenuId = null;
    }
    if (action === 'mute_source') {
      this.mutedNotice = null;
    }

    try {
      const res = await postProactiveUpdateAction(update.id, {
        action,
        ...(laterMode ? { later_mode: laterMode } : {}),
        expected_revision: update.revision,
      });
      const prevUpdates = this.updates;
      this.updates = reconcileProactiveUpdates(this.updates, [res.update]);
      this.pruneRevokedOrRedactedCaptions(
        prevUpdates,
        this.updates,
        false,
        action === 'dismiss' ? [update.id] : []
      );
      this.activeStore().setUnreadPendingCount(countUnreadPendingUpdates(this.updates), true);

      if (action === 'dismiss') {
        this.dismissedUndo = {
          id: res.update.id,
          revision: res.update.revision,
          sender: res.update.sender_agent_slug || 'Agent',
        };
      } else if (action === 'mute_source') {
        const muteCopy = formatMuteSourceCopy(
          res.update.sender_agent_slug ?? update.sender_agent_slug,
          res.update.project_slug ?? update.project_slug
        );
        this.mutedNotice = muteCopy.successNotice;
        this.announceStatus(muteCopy.successNotice);
      }
    } catch (err) {
      if (
        err instanceof VoiceProactiveApiError &&
        (err.isConflict || err.status === 404 || err.code === 'not_found')
      ) {
        await this.handleConflictRefetch(update.id);
      } else {
        this.conflictNotice =
          err instanceof Error ? err.message : 'Could not update this notice. Try again.';
      }
    } finally {
      this.actionBusyId = null;
    }
  }

  private async handleUndoDismiss(): Promise<void> {
    const rec = this.dismissedUndo;
    if (!rec || this.actionBusyId) return;
    this.actionBusyId = rec.id;
    this.conflictNotice = null;

    try {
      const res = await postProactiveUpdateAction(rec.id, {
        action: 'undo_dismiss',
        expected_revision: rec.revision,
      });
      this.updates = reconcileProactiveUpdates(this.updates, [res.update]);
      this.dismissedUndo = null;
      this.activeStore().setUnreadPendingCount(countUnreadPendingUpdates(this.updates), true);
    } catch (err) {
      if (err instanceof VoiceProactiveApiError && err.isConflict) {
        this.dismissedUndo = null;
        await this.handleConflictRefetch(rec.id);
      } else {
        this.conflictNotice =
          err instanceof Error ? err.message : 'Could not restore dismissed update.';
      }
    } finally {
      this.actionBusyId = null;
    }
  }

  private pruneRevokedOrRedactedCaptions(
    prevUpdates: readonly VoiceProactiveUpdate[],
    nextUpdates: readonly VoiceProactiveUpdate[],
    isCompleteFullSnapshot: boolean,
    explicitClearIds: readonly string[] = []
  ): void {
    const idsToClear = new Set<string>(explicitClearIds);
    const nextIds = new Set<string>();
    for (const item of nextUpdates) {
      nextIds.add(item.id);
      if (isUpdateCaptionWithheld(item)) {
        idsToClear.add(item.id);
      }
    }
    if (isCompleteFullSnapshot) {
      for (const prev of prevUpdates) {
        if (!nextIds.has(prev.id)) {
          idsToClear.add(prev.id);
        }
      }
      for (const id of Object.keys(this.proactiveUpdateCaptions)) {
        if (!nextIds.has(id)) {
          idsToClear.add(id);
        }
      }
    }
    if (idsToClear.size === 0) return;

    const clearList = Array.from(idsToClear);
    this.activeManualPlayController()?.clearProactiveUpdateCaptions?.(clearList);

    let localChanged = false;
    const nextLocal = { ...this.proactiveUpdateCaptions };
    for (const id of clearList) {
      if (id in nextLocal) {
        delete nextLocal[id];
        localChanged = true;
      }
    }
    if (localChanged) {
      this.proactiveUpdateCaptions = nextLocal;
    }
  }

  private async handleConflictRefetch(
    updateId: string,
    canApply: () => boolean = () => this.connected
  ): Promise<void> {
    try {
      const res = await fetchAllProactiveUpdates({
        cursor: 0,
        limit: 50,
        includeArchived: true,
      });
      if (!canApply()) return;
      const prevUpdates = this.updates;
      const isCompleteFullSnapshot = !res.truncated;
      this.updates = res.truncated
        ? reconcileProactiveUpdates(this.updates, res.updates)
        : reconcileFullProactiveSnapshot(this.updates, res.updates);
      this.cursor = res.next_cursor;
      this.staleError = null;
      this.activeStore().setUnreadPendingCount(countUnreadPendingUpdates(this.updates), true);
      const refreshed = res.updates.find((u) => u.id === updateId);
      this.pruneRevokedOrRedactedCaptions(
        prevUpdates,
        this.updates,
        isCompleteFullSnapshot,
        refreshed ? [] : [updateId]
      );
      if (refreshed) {
        const badge = getUpdateStatusBadge(refreshed.delivery_status);
        this.conflictNotice = `Update state changed: ${badge.label}.`;
      } else {
        this.conflictNotice = 'Update is no longer available and was refreshed.';
      }
    } catch {
      if (!canApply()) return;
      this.staleError = 'Could not refresh updated state.';
    }
  }

  private handleLaterKeyDown(e: KeyboardEvent, updateId: string): void {
    if (e.key === 'Escape' && this.openLaterMenuId === updateId) {
      e.preventDefault();
      this.openLaterMenuId = null;
      const trigger = this.renderRoot.querySelector<HTMLButtonElement>(
        `[data-later-trigger="${CSS.escape(updateId)}"]`
      );
      trigger?.focus();
    }
  }

  private renderUpdateCard(update: VoiceProactiveUpdate): TemplateResult {
    const sender = update.sender_agent_slug || 'Agent';
    const project = update.project_slug || 'Project';
    const timeLabel = update.created_at ? formatInstant(update.created_at, 'time') : '';
    const categoryLabel = formatCategoryLabel(update.category);
    const heading = [sender, project, timeLabel, categoryLabel].filter(Boolean).join(' · ');
    const badge = getUpdateStatusBadge(update.delivery_status, this.currentEvidence());
    const summaryText = update.summary?.trim() || 'There is a new update to review.';
    void this.manualPlayRevision;
    const playInFlight = Boolean(this.manualPlayTracker?.isInFlight(update.id));
    const unlockingThisCard = this.unlockingPlayUpdateId === update.id;
    const unlockingAnyPlay = this.unlockingPlayUpdateId !== null;
    const busy = this.actionBusyId === update.id || playInFlight || unlockingThisCard;
    const playNotice = this.playNotices[update.id] ?? null;
    const stale = Boolean(this.staleError);
    const actionable = isActionableStatus(update);
    const disableFreshActions = stale || busy || !actionable;
    const disablePlayAction = disableFreshActions || unlockingAnyPlay;
    const playLabel =
      update.delivery_status === 'spoken' || update.delivery_status === 'interrupted'
        ? 'Play again'
        : 'Play';
    const laterOpen = this.openLaterMenuId === update.id;
    const threadHref = buildUpdateThreadHref(update);
    const decisionHref = update.category === 'decision' ? buildUpdateDecisionHref(update) : null;
    const muteCopy = formatMuteSourceCopy(update.sender_agent_slug, update.project_slug);
    const scopeHintId = `card-action-scope-${update.id}`;
    const rawSpokenCaption = isUpdateCaptionWithheld(update)
      ? undefined
      : this.proactiveUpdateCaptions[update.id];
    const spokenCaption =
      rawSpokenCaption && rawSpokenCaption.text.trim().length > 0 ? rawSpokenCaption : null;
    const spokenCaptionMeta = spokenCaption
      ? formatUpdateSpokenCaptionMeta(
          spokenCaption,
          Boolean(spokenCaption.playbackId && this.activePlaybackId === spokenCaption.playbackId)
        )
      : null;

    return html`
      <li
        class="update-card"
        data-update-card=${update.id}
        data-delivery-status=${update.delivery_status}
        data-category=${update.category}
      >
        <div class="card-top">
          <h3 class="update-heading">${heading}</h3>
          <span
            class="status-badge"
            data-update-status-badge
            data-tone=${badge.tone}
            data-status=${update.delivery_status}
          >
            <sl-icon name=${badge.icon} aria-hidden="true"></sl-icon>
            ${badge.label}
          </span>
        </div>

        <p class="card-summary">${summaryText}</p>

        ${spokenCaption && spokenCaptionMeta
          ? html`
              <div
                class="card-spoken-caption"
                role="status"
                aria-live="polite"
                aria-atomic="true"
                data-update-spoken-caption=${update.id}
                data-caption-span=${spokenCaption.spanId}
                data-caption-status=${spokenCaptionMeta.statusLabel.toLowerCase()}
                ?data-spoken-summary=${spokenCaptionMeta.isSpokenSummary}
              >
                <div class="card-spoken-caption-meta">
                  <strong data-update-spoken-caption-label=${update.id}
                    >${spokenCaptionMeta.label}</strong
                  >
                  <span data-update-spoken-caption-status=${update.id}
                    >${spokenCaptionMeta.statusLabel}</span
                  >
                </div>
                <p class="card-spoken-caption-text" data-update-spoken-caption-text=${update.id}>
                  ${spokenCaption.text}
                </p>
              </div>
            `
          : nothing}

        <div class="card-actions">
          <button
            type="button"
            class="action-btn"
            data-action-play=${update.id}
            ?disabled=${disablePlayAction}
            @click=${(): void => void this.runCardAction(update, 'play')}
          >
            <sl-icon name="play-circle" aria-hidden="true"></sl-icon>
            ${playLabel}
          </button>

          <span
            class="later-wrapper"
            @keydown=${(e: KeyboardEvent): void => this.handleLaterKeyDown(e, update.id)}
          >
            <button
              type="button"
              class="action-btn"
              data-later-trigger=${update.id}
              aria-expanded=${laterOpen ? 'true' : 'false'}
              ?disabled=${disableFreshActions}
              @click=${(): void => {
                this.openLaterMenuId = laterOpen ? null : update.id;
              }}
            >
              <sl-icon name="clock" aria-hidden="true"></sl-icon>
              Later
            </button>
            ${laterOpen
              ? html`
                  <span class="later-menu" role="group" aria-label="Snooze options">
                    <button
                      type="button"
                      class="action-btn"
                      data-later-1h=${update.id}
                      ?disabled=${disableFreshActions}
                      @click=${(): void => void this.runCardAction(update, 'later', '1h')}
                    >
                      1 hour
                    </button>
                    <button
                      type="button"
                      class="action-btn"
                      data-later-next-session=${update.id}
                      ?disabled=${disableFreshActions}
                      @click=${(): void => void this.runCardAction(update, 'later', 'next_session')}
                    >
                      Next session
                    </button>
                  </span>
                `
              : nothing}
          </span>

          <button
            type="button"
            class="action-btn"
            data-action-dismiss=${update.id}
            aria-describedby=${scopeHintId}
            ?disabled=${disableFreshActions}
            @click=${(): void => void this.runCardAction(update, 'dismiss')}
          >
            <sl-icon name="x-circle" aria-hidden="true"></sl-icon>
            Dismiss
          </button>

          <button
            type="button"
            class="action-btn"
            data-action-mute-source=${update.id}
            aria-label=${muteCopy.buttonAriaLabel}
            aria-describedby=${scopeHintId}
            title=${muteCopy.buttonAriaLabel}
            ?disabled=${stale || busy}
            @click=${(): void => void this.runCardAction(update, 'mute_source')}
          >
            <sl-icon name="bell-slash" aria-hidden="true"></sl-icon>
            ${muteCopy.buttonLabel}
          </button>

          ${decisionHref
            ? html`
                <a class="card-link" href=${decisionHref} data-review-decision=${update.id}>
                  Review decision
                </a>
              `
            : nothing}

          <a class="card-link" href=${threadHref} data-open-thread=${update.id}>Open thread</a>
        </div>

        <p class="card-action-scope" id=${scopeHintId} data-card-action-scope=${update.id}>
          ${muteCopy.scopeHint}
        </p>

        ${playNotice
          ? html`
              <div class="play-notice" data-play-notice-container=${update.id}>
                <p class="play-notice-text" data-play-notice=${update.id}>${playNotice.message}</p>
                ${playNotice.recovery?.kind === 'stop_playback'
                  ? html`
                      <button
                        type="button"
                        class="action-btn play-notice-action"
                        data-busy-stop-playback=${update.id}
                        @click=${(): void => this.handleBusyStopPlayback(update.id)}
                      >
                        <sl-icon name="stop-circle" aria-hidden="true"></sl-icon>
                        Stop playback
                      </button>
                    `
                  : playNotice.recovery?.kind === 'neutral'
                    ? html`
                        <button
                          type="button"
                          class="action-btn play-notice-action"
                          data-busy-back-to-play=${update.id}
                          @click=${(): void => this.handleBusyBackToPlay(update.id)}
                        >
                          Return to Play
                        </button>
                      `
                    : nothing}
              </div>
            `
          : nothing}
      </li>
    `;
  }

  override render(): TemplateResult {
    const visibleUpdates = this.updates.filter((u) => u.delivery_status !== 'dismissed');

    return html`
      <div class="updates-header">
        <h2 class="section-heading">
          Updates
          <span class="section-note">Proactive agent notices</span>
        </h2>
        <button
          type="button"
          class="action-btn"
          data-updates-refresh
          aria-disabled=${this.refreshing || this.loading ? 'true' : 'false'}
          @click=${(): void => {
            if (!this.refreshing && !this.loading) {
              void this.loadUpdates(false);
            }
          }}
        >
          <sl-icon name="arrow-clockwise" aria-hidden="true"></sl-icon>
          ${this.refreshing ? 'Refreshing…' : 'Refresh'}
        </button>
      </div>

      <div
        class="sr-only"
        role="status"
        aria-live="polite"
        aria-atomic="true"
        data-updates-live-region
        data-announcement-seq=${this.liveAnnouncementSeq}
      >
        ${this.liveAnnouncement
          ? keyed(this.liveAnnouncementSeq, html`<span>${this.liveAnnouncement}</span>`)
          : nothing}
      </div>

      ${this.staleError
        ? html`
            <div class="stale-banner" role="alert" data-updates-stale-banner>
              <span>Stale · Could not refresh updates. Showing previously loaded items.</span>
              <button
                type="button"
                class="action-btn"
                data-updates-stale-retry
                @click=${(): void => void this.loadUpdates(this.cursor > 0)}
              >
                Retry
              </button>
            </div>
          `
        : nothing}
      ${this.conflictNotice
        ? html`
            <div class="conflict-banner" role="alert" data-updates-conflict-notice>
              <span>${this.conflictNotice}</span>
            </div>
          `
        : nothing}
      ${this.dismissedUndo
        ? html`
            <div class="undo-bar" data-dismiss-toast>
              <span>Update dismissed (this item only)</span>
              <button
                type="button"
                class="action-btn"
                data-undo-dismiss
                ?disabled=${Boolean(this.actionBusyId)}
                @click=${(): void => void this.handleUndoDismiss()}
              >
                Undo
              </button>
            </div>
          `
        : nothing}
      ${this.mutedNotice
        ? html`
            <div class="mute-notice" data-mute-source-notice>
              <span>${this.mutedNotice}</span>
              <a class="card-link" href="/profile/voice" data-mute-manage-link>
                Manage in Profile → Voice
              </a>
            </div>
          `
        : nothing}
      ${this.loading && visibleUpdates.length === 0
        ? html`<p class="empty-note" data-updates-loading>Loading agent updates…</p>`
        : visibleUpdates.length === 0 && !this.staleError
          ? html`<p class="empty-note" data-updates-empty>No agent updates right now.</p>`
          : visibleUpdates.length > 0
            ? html`
                <ul class="updates-list" data-voice-updates-list>
                  ${repeat(
                    visibleUpdates,
                    (u) => u.id,
                    (u) => this.renderUpdateCard(u)
                  )}
                </ul>
              `
            : nothing}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-voice-updates-panel': ScionVoiceUpdatesPanel;
  }
}
