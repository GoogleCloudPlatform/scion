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
 * Trusted interaction state machine for interactive HTML artifact apps
 * (ptone/scion#12159, design §Viewer and message contract).
 *
 * Coordinates:
 * - One negotiated `scion.app.v1` port per document mount
 * - `POST /load` binding resolution & expiry invalidation (binding stays in trusted memory only)
 * - Single-dialog proposal confirmation, cancellation on review gestures/mode changes
 * - `POST /requests` admission + `503 agent_temporarily_unavailable` manual Retry (never auto-replay)
 * - `GET /requests/{id}/wait?after=R` long-polling (continues through terminal state when panel closes; accepted work survives mode switches)
 * - Strict mount/generation/version fencing so stale callbacks are always rejected
 */

import {
  AUTO_CONFIRM_STORAGE_PREFIX,
  clearAllAutoConfirmStorage,
} from '../../client/app-autoconfirm-storage.js';
import { ResumeRefresh } from '../../client/resume-refresh.js';
import {
  APP_ACTION_MODIFY,
  AppApiError,
  MAX_APP_STRING_LENGTH,
  createArtifactAppModifyRequest,
  createArtifactAppRequest,
  generateOperationId,
  getArtifactAppRequest,
  isTerminalAppRequestState,
  loadArtifactApp,
  resolveActionConfirmation,
  safeAppErrorMessage,
  validateAndNormalizeAppInput,
  waitArtifactAppRequest,
  type AppActionContract,
  type AppLoadResponse,
  type AppOwnerAvailability,
  type AppScalarValue,
  type AppViewerRequestProjection,
} from '../../client/artifacts-app.js';
import type { HTMLReviewThemeChoice } from '../artifact-review/html-review-bridge.js';
import type { HTMLReviewBridgeLike } from '../artifact-review/html-review-loader.js';
import {
  ArtifactAppBridge,
  type AppOfferedChannel,
  type AppProposalEvent,
  type AppReadyEvent,
} from './app-bridge.js';
import type { AppPendingProposal } from './app-confirm-dialog.js';

export { clearAllAutoConfirmStorage };

export const AUTO_CONFIRM_BURST_LIMIT = 10;
export const AUTO_CONFIRM_BURST_WINDOW_MS = 60_000;
export const AUTO_CONFIRM_PAUSED_BURST_REASON = 'Confirmation turned back on after rapid requests.';
export const PROMPT_FREE_RATE_LIMIT_MESSAGE =
  'Too many rapid actions. Wait a moment before trying again.';
export const TRANSIENT_SUCCESS_FEEDBACK_MS = 4_000;

const SESSION_EXPIRED_IDLE_MESSAGE =
  'App session expired — no action was sent. Reconnect to refresh saved state before trying again.';
const SESSION_EXPIRED_ACTION_NOT_SENT_MESSAGE =
  'App session expired — action was not sent. Reconnect to refresh saved state before trying again.';
const SESSION_DISCONNECTED_MESSAGE =
  'App session disconnected — no action was sent. Reconnect to refresh saved state before trying again.';

const AUTO_CONFIRM_KEY_V1_PREFIX = `${AUTO_CONFIRM_STORAGE_PREFIX}v1:`;

function buildAutoConfirmStorageKey(
  viewerId: string,
  artifactId: string,
  seq: number,
  manifestDigest: string
): string | null {
  if (!viewerId || !artifactId || seq <= 0 || !manifestDigest) {
    return null;
  }
  return `${AUTO_CONFIRM_KEY_V1_PREFIX}${viewerId}:${artifactId}:${seq}:${manifestDigest}`;
}

function readAutoConfirmStorage(key: string | null): boolean {
  if (!key) return false;
  try {
    return window.sessionStorage.getItem(key) === '1';
  } catch {
    return false;
  }
}

function writeAutoConfirmStorage(key: string | null, enabled: boolean): void {
  if (!key) return;
  try {
    if (enabled) {
      window.sessionStorage.setItem(key, '1');
    } else {
      window.sessionStorage.removeItem(key);
    }
  } catch {
    // sessionStorage unavailable; controller falls back to in-memory state.
  }
}

export function clearAutoConfirmStorageForVersion(
  viewerId: string,
  artifactId: string,
  seq: number
): void {
  if (!viewerId || !artifactId || seq <= 0) return;
  const prefix = `${AUTO_CONFIRM_KEY_V1_PREFIX}${viewerId}:${artifactId}:${seq}:`;
  try {
    const storage = window.sessionStorage;
    for (const k of Object.keys(storage)) {
      if (k.startsWith(prefix)) {
        storage.removeItem(k);
      }
    }
  } catch {
    // ignore unavailable sessionStorage
  }
}

export type AppDiagnosticCode = '' | 'helper_timeout' | 'app_channel_unsupported';

export interface ArtifactAppStateSnapshot {
  mounted: boolean;
  artifactId: string;
  seq: number;
  isCurrentVersion: boolean;
  appVersionDetected: boolean;
  appEnabled: boolean;
  ownerAgentId: string;
  ownerDisplayName: string;
  ownerAvailability: AppOwnerAvailability | '';
  ownerWaking: boolean;
  canResumeOwner: boolean;
  actions: AppActionContract[];
  bridgeReady: boolean;
  bridgeTimedOut: boolean;
  appSupported: boolean;
  reviewSupported: boolean;
  diagnostic: AppDiagnosticCode;
  bindingExpired: boolean;
  sessionRecovering: boolean;
  sessionRecoveryError: string;
  reviewGestureBlocking: boolean;
  pendingProposal: AppPendingProposal | null;
  submitting: boolean;
  unavailableRetry: boolean;
  dialogError: string;
  activeRequest: AppViewerRequestProjection | null;
  completedFeedbackVisible: boolean;
  polling: boolean;
  statusError: string;
  panelOpen: boolean;
  stateDeclared: boolean;
  autoConfirm: boolean;
  autoConfirmPausedReason: string;
  canModify: boolean;
  modifyComposerOpen: boolean;
  modifySubmitting: boolean;
  modifyError: string;
  observedCurrentSeq: number;
}

export interface ArtifactAppMountOptions {
  artifactId: string;
  seq: number;
  isCurrentVersion: boolean;
  allowedFiles: Iterable<string>;
  viewerId?: string | undefined;
  themeChoice?: HTMLReviewThemeChoice | undefined;
  reviewBridge?: HTMLReviewBridgeLike | null | undefined;
  reviewEnabled?: boolean | undefined;
  readyTimeoutMs?: number | undefined;
  /** Previous version seq when remounting across a version change (SEC-12472-2). */
  previousSeq?: number | undefined;
  /** Explanatory notice surfaced in trusted chrome when autoConfirm was reset on version change. */
  autoConfirmResetReason?: string | undefined;
}

export class ArtifactAppController {
  private readonly bridge: ArtifactAppBridge;
  private readonly onStateChange: (snapshot: ArtifactAppStateSnapshot) => void;

  private artifactId = '';
  private seq = 0;
  private isCurrentVersion = true;
  private viewerId = '';
  private manifestDigest = '';
  private mountId = '';
  private generation = 0;

  private appVersionDetected = false;
  private appEnabled = false;
  private ownerAgentId = '';
  private ownerDisplayName = '';
  private ownerAvailability: AppOwnerAvailability | '' = '';
  private ownerWaking = false;
  private canResumeOwner = false;
  private actions: AppActionContract[] = [];
  // Kept strictly in trusted memory; never sent to frame JS, URLs, or logs.
  private binding = '';
  private bindingExpiresAtMs = 0;
  private bindingExpiryTimer: ReturnType<typeof setTimeout> | null = null;

  private bridgeReady = false;
  private bridgeTimedOut = false;
  private appSupported = false;
  private reviewSupported = false;
  private diagnostic: AppDiagnosticCode = '';
  private bindingExpired = false;
  private sessionRecovering = false;
  private sessionRecoveryError = '';
  private sessionRecoveryPromise: Promise<void> | null = null;
  private resumeRefresh: ResumeRefresh | null = null;

  private reviewGestureBlocking = false;
  private pendingProposal: AppPendingProposal | null = null;
  private submitting = false;
  private unavailableRetry = false;
  private dialogError = '';

  private activeRequest: AppViewerRequestProjection | null = null;
  private completedFeedbackVisible = false;
  private completedFeedbackTimer: ReturnType<typeof setTimeout> | null = null;
  private activeCorrelationId = '';
  private activeMountId = '';
  private activeGeneration = 0;
  private activeRequestTracksClosed = false;
  private polling = false;
  private pollAbort: AbortController | null = null;
  private loadAbort: AbortController | null = null;
  private statusError = '';
  private panelOpen = false;
  private autoConfirm = false;
  private autoConfirmPausedReason = '';
  private autoConfirmTimestamps: number[] = [];
  private suppressAutoConfirmRestore = false;
  private pendingAutoConfirmResetReason = '';

  // Trusted-chrome in-app modification state (never accessible from iframe).
  private canModify = false;
  private modifyComposerOpen = false;
  private modifySubmitting = false;
  private modifyError = '';
  private observedCurrentSeq = 0;

  // Hub-managed opt-in state hydration (ptone/scion#12473).
  private stateDeclared = false;
  private latestState: Record<string, AppScalarValue> | null = null;
  private latestStateRevision = 0;
  private lastPushedStateRevision = 0;

  constructor(onStateChange: (snapshot: ArtifactAppStateSnapshot) => void) {
    this.onStateChange = onStateChange;
    this.bridge = new ArtifactAppBridge({
      onReady: (ev) => this.handleBridgeReady(ev),
      onReadyTimeout: (mountId, gen) => this.handleBridgeTimeout(mountId, gen),
      onPropose: (ev) => this.handleBridgePropose(ev),
      onInvalidated: () => this.clearPendingProposalOnly(),
    });
  }

  getSnapshot(): ArtifactAppStateSnapshot {
    return {
      mounted: this.mountId !== '',
      artifactId: this.artifactId,
      seq: this.seq,
      isCurrentVersion: this.isCurrentVersion,
      appVersionDetected: this.appVersionDetected,
      appEnabled: this.appEnabled,
      ownerAgentId: this.ownerAgentId,
      ownerDisplayName: this.ownerDisplayName,
      ownerAvailability: this.ownerAvailability,
      ownerWaking: this.ownerWaking,
      canResumeOwner: this.canResumeOwner,
      actions: this.actions,
      bridgeReady: this.bridgeReady,
      bridgeTimedOut: this.bridgeTimedOut,
      appSupported: this.appSupported,
      reviewSupported: this.reviewSupported,
      diagnostic: this.diagnostic,
      bindingExpired: this.bindingExpired,
      sessionRecovering: this.sessionRecovering,
      sessionRecoveryError: this.sessionRecoveryError,
      reviewGestureBlocking: this.reviewGestureBlocking,
      pendingProposal: this.pendingProposal,
      submitting: this.submitting,
      unavailableRetry: this.unavailableRetry,
      dialogError: this.dialogError,
      activeRequest: this.activeRequest,
      completedFeedbackVisible: this.completedFeedbackVisible,
      polling: this.polling,
      statusError: this.statusError,
      panelOpen: this.panelOpen,
      stateDeclared: this.stateDeclared,
      autoConfirm: this.autoConfirm,
      autoConfirmPausedReason: this.autoConfirmPausedReason,
      canModify: this.canModify,
      modifyComposerOpen: this.modifyComposerOpen,
      modifySubmitting: this.modifySubmitting,
      modifyError: this.modifyError,
      observedCurrentSeq: this.observedCurrentSeq,
    };
  }

  setReviewBridge(bridge: HTMLReviewBridgeLike | null, enabled: boolean): void {
    this.bridge.setReviewBridge(bridge, enabled);
  }

  setTheme(choice: HTMLReviewThemeChoice): void {
    this.bridge.setTheme(choice);
  }

  /**
   * Marks whether an active review selection/arm/draft gesture is blocking
   * app proposals. Cancels any unconfirmed proposal immediately.
   * Reading a review thread alone does not set this flag.
   */
  setReviewGestureBlocking(blocking: boolean, reason = 'review_gesture'): void {
    const changed = this.reviewGestureBlocking !== blocking;
    this.reviewGestureBlocking = blocking;
    if (blocking && this.pendingProposal) {
      this.cancelPendingProposal(reason);
      return;
    }
    if (changed) {
      this.emit();
    }
  }

  /**
   * Cancels an unconfirmed proposal (e.g., on selection, context menu, review
   * pick, drafting, or mode change). Never cancels already-accepted work.
   */
  cancelPendingProposal(reason = 'user_declined'): void {
    const p = this.pendingProposal;
    if (!p) return;
    this.pendingProposal = null;
    this.submitting = false;
    this.unavailableRetry = false;
    this.dialogError = '';
    if (p.mountId === this.mountId && p.generation === this.generation) {
      this.bridge.sendDeclined(p.correlationId, reason);
    }
    this.emit();
  }

  /**
   * Closes the app panel while preserving Confirm: Off (toolbar indicator
   * remains visible with one-tap restore). Keeps long-polling active for any
   * non-terminal request so completion/failure and state updates still settle
   * while the panel is closed.
   */
  closePanel(): void {
    this.panelOpen = false;
    this.modifyComposerOpen = false;
    this.modifyError = '';
    if (this.activeRequest && !isTerminalAppRequestState(this.activeRequest.state)) {
      this.activeRequestTracksClosed = true;
    } else if (!this.autoConfirm) {
      this.activeRequestTracksClosed = false;
      this.stopPolling();
    }
    this.emit();
  }

  /** Opens the trusted-chrome edit-app composer when the viewer holds write grant. */
  openModifyComposer(): void {
    if (!this.canModify || !this.appEnabled || !this.isCurrentVersion) return;
    this.panelOpen = true;
    this.modifyComposerOpen = true;
    this.modifyError = '';
    this.emit();
  }

  /** Closes the trusted-chrome edit-app composer. */
  closeModifyComposer(): void {
    if (!this.modifyComposerOpen && !this.modifyError) return;
    this.modifyComposerOpen = false;
    this.modifyError = '';
    this.emit();
  }

  /**
   * Submits a trusted-chrome in-app modification request to `POST /app/modify`.
   * Always requires an explicit trusted-chrome submit gesture; `autoConfirm`
   * never applies to modification requests.
   */
  async submitModifyRequest(rawInstructions: string): Promise<boolean> {
    if (this.modifySubmitting) return false;
    this.clearCompletedFeedback(false);
    if (!this.canModify || !this.appEnabled || !this.isCurrentVersion) {
      this.modifyError = safeAppErrorMessage('forbidden');
      this.emit();
      return false;
    }
    if (!this.binding || this.isBindingExpiredNow()) {
      this.markBindingExpired(SESSION_EXPIRED_ACTION_NOT_SENT_MESSAGE, false);
      this.modifyError = safeAppErrorMessage('binding_expired');
      this.emit();
      return false;
    }
    const instructions = rawInstructions.trim();
    if (!instructions || Array.from(instructions).length > MAX_APP_STRING_LENGTH) {
      this.modifyError = `Enter edit instructions between 1 and ${MAX_APP_STRING_LENGTH} characters.`;
      this.emit();
      return false;
    }

    const expectedArtifact = this.artifactId;
    const expectedMount = this.mountId;
    const expectedGen = this.generation;
    const opId = generateOperationId();

    this.modifySubmitting = true;
    this.modifyError = '';
    this.statusError = '';
    this.emit();

    try {
      const receipt = await createArtifactAppModifyRequest(expectedArtifact, {
        binding: this.binding,
        mountId: expectedMount,
        operationId: opId,
        instructions,
      });
      if (this.mountId !== expectedMount || this.generation !== expectedGen) {
        return false;
      }
      this.modifySubmitting = false;
      this.modifyComposerOpen = false;
      this.modifyError = '';
      this.activeRequest = {
        id: receipt.id,
        seq: receipt.seq,
        action: APP_ACTION_MODIFY,
        state: receipt.state,
        revision: receipt.revision,
        createdAt: new Date().toISOString(),
        deadline: receipt.deadline,
      };
      this.activeCorrelationId = '';
      this.activeMountId = expectedMount;
      this.activeGeneration = expectedGen;
      this.panelOpen = true;
      if (receipt.state === 'completed') {
        this.showCompletedFeedback();
      }
      this.emit();

      if (!isTerminalAppRequestState(receipt.state)) {
        void this.pollActiveRequest();
      }
      return true;
    } catch (err) {
      if (this.mountId !== expectedMount || this.generation !== expectedGen) {
        return false;
      }
      this.handleApiErrorAutoConfirmReset(err);
      this.modifySubmitting = false;
      const code = err instanceof AppApiError ? err.code : 'request_failed';
      if (code === 'binding_expired') {
        this.markBindingExpired(SESSION_EXPIRED_ACTION_NOT_SENT_MESSAGE, false);
      }
      if (err instanceof AppApiError && err.status === 403 && code === 'forbidden') {
        this.canModify = false;
      }
      this.modifyError = safeAppErrorMessage(code);
      this.emit();
      return false;
    }
  }

  /**
   * Enables or disables skipping confirmation prompts (Confirm: Off / On) for
   * the current artifact version. Turning confirmation off requires the panel
   * to be open; restoring confirmation on also works from the toolbar when the
   * panel is closed.
   */
  setAutoConfirm(enabled: boolean): void {
    if (enabled) {
      if (!this.appEnabled || !this.isCurrentVersion || !this.panelOpen) {
        return;
      }
      this.autoConfirm = true;
      this.autoConfirmPausedReason = '';
      this.autoConfirmTimestamps = [];
      writeAutoConfirmStorage(this.currentAutoConfirmKey(), true);
    } else {
      this.disableAutoConfirm(true, '');
    }
    this.emit();
  }

  openPanel(): void {
    this.panelOpen = true;
    this.emit();
    if (
      this.activeRequest &&
      !isTerminalAppRequestState(this.activeRequest.state) &&
      !this.polling
    ) {
      void this.pollActiveRequest();
    }
  }

  /**
   * Mounts a fresh `scion.app.v1` session for an iframe load / version mount.
   * Invalidates any previous mount, stops polling, and clears unconfirmed proposals.
   * Remount clears active in-memory result view so viewer history must be reopened explicitly.
   */
  async mount(iframe: HTMLIFrameElement, opts: ArtifactAppMountOptions): Promise<void> {
    const priorArtifactId = this.artifactId;
    const priorSeq = this.seq;
    const priorViewerId = this.viewerId;
    const priorAutoConfirm = this.autoConfirm;

    this.invalidate('remount');

    const effectivePrevSeq =
      opts.previousSeq && opts.previousSeq > 0
        ? opts.previousSeq
        : priorArtifactId === opts.artifactId && priorSeq > 0 && priorSeq !== opts.seq
          ? priorSeq
          : 0;
    const isVersionTransition = effectivePrevSeq > 0 && effectivePrevSeq !== opts.seq;
    if (isVersionTransition) {
      const storageViewer = opts.viewerId || priorViewerId;
      clearAutoConfirmStorageForVersion(storageViewer, opts.artifactId, effectivePrevSeq);
      clearAutoConfirmStorageForVersion(storageViewer, opts.artifactId, opts.seq);
      this.suppressAutoConfirmRestore = true;
      this.pendingAutoConfirmResetReason =
        opts.autoConfirmResetReason ||
        (priorAutoConfirm ? `Confirmation turned back on after update to v${opts.seq}.` : '');
      this.autoConfirmPausedReason = this.pendingAutoConfirmResetReason;
    }

    this.artifactId = opts.artifactId;
    this.seq = opts.seq;
    this.isCurrentVersion = opts.isCurrentVersion;
    this.viewerId = opts.viewerId ?? '';
    this.bridge.setAllowedFiles(opts.allowedFiles);
    this.bridge.setReviewBridge(opts.reviewBridge ?? null, Boolean(opts.reviewEnabled));

    const channels: AppOfferedChannel[] = opts.reviewEnabled ? ['app', 'review'] : ['app'];
    const mountId = this.bridge.attach(iframe, {
      themeChoice: opts.themeChoice,
      offeredChannels: channels,
      readyTimeoutMs: opts.readyTimeoutMs,
    });
    if (!mountId) {
      return;
    }

    const gen = this.bridge.currentGeneration;
    this.mountId = mountId;
    this.generation = gen;
    this.startResumeRefresh();
    this.emit();

    const loadCtrl = new AbortController();
    this.loadAbort = loadCtrl;

    try {
      const res = await loadArtifactApp(
        opts.artifactId,
        { seq: opts.seq, mountId, surface: 'web' },
        loadCtrl.signal
      );
      if (loadCtrl.signal.aborted || this.mountId !== mountId || this.generation !== gen) {
        return;
      }
      this.applyLoadResponse(res, mountId, gen);
    } catch (err) {
      if (loadCtrl.signal.aborted || this.mountId !== mountId || this.generation !== gen) {
        return;
      }
      this.handleApiErrorAutoConfirmReset(err);
      // 404 (experiment disabled or inert version) or 403 (no invoke permission)
      // leaves ordinary viewing and authorized review intact without app actions.
      if (err instanceof AppApiError && (err.status === 404 || err.status === 403)) {
        this.appEnabled = false;
        this.binding = '';
        this.actions = [];
        this.emit();
        return;
      }
      this.statusError =
        err instanceof AppApiError ? safeAppErrorMessage(err.code) : 'Could not load app actions.';
      this.emit();
    } finally {
      if (this.loadAbort === loadCtrl) {
        this.loadAbort = null;
      }
    }
  }

  /**
   * Submits the currently confirmed proposal to `POST /requests`.
   * Never auto-called; must only be invoked from an explicit trusted user gesture.
   */
  async confirmProposal(): Promise<void> {
    const p = this.pendingProposal;
    if (!p || this.submitting) return;
    this.clearCompletedFeedback(false);
    if (p.mountId !== this.mountId || p.generation !== this.generation) {
      this.cancelPendingProposal('stale_mount');
      return;
    }
    if (!this.appEnabled || !this.binding || this.isBindingExpiredNow()) {
      this.markBindingExpired(SESSION_EXPIRED_ACTION_NOT_SENT_MESSAGE, false);
      this.dialogError = safeAppErrorMessage('binding_expired');
      this.emit();
      return;
    }

    this.submitting = true;
    this.unavailableRetry = false;
    this.dialogError = '';
    this.emit();

    await this.submitProposalRequest(p);
  }

  /**
   * Manual Retry after `503 agent_temporarily_unavailable` before admission.
   * Performs a fresh `POST /load` check before re-submitting with a fresh
   * operation UUID. Never wakes and never auto-replays.
   */
  async manualRetryProposal(): Promise<void> {
    const p = this.pendingProposal;
    if (!p || this.submitting || !this.unavailableRetry) return;
    this.clearCompletedFeedback(false);
    if (p.mountId !== this.mountId || p.generation !== this.generation) {
      this.cancelPendingProposal('stale_mount');
      return;
    }

    this.submitting = true;
    this.dialogError = '';
    this.emit();

    const expectedMount = p.mountId;
    const expectedGen = p.generation;

    try {
      const freshLoad = await loadArtifactApp(this.artifactId, {
        seq: this.seq,
        mountId: expectedMount,
        surface: 'web',
      });
      if (this.mountId !== expectedMount || this.generation !== expectedGen) {
        return;
      }
      this.applyLoadResponse(freshLoad, expectedMount, expectedGen);
      if (!this.appEnabled || !this.binding) {
        this.submitting = false;
        this.unavailableRetry = false;
        this.dialogError = safeAppErrorMessage('app_disabled');
        this.bridge.sendFailed(p.correlationId, 'app_disabled');
        this.emit();
        return;
      }
    } catch (err) {
      if (this.mountId !== expectedMount || this.generation !== expectedGen) {
        return;
      }
      this.handleApiErrorAutoConfirmReset(err);
      this.submitting = false;
      const code = err instanceof AppApiError ? err.code : 'request_failed';
      this.unavailableRetry = false;
      this.dialogError = safeAppErrorMessage(code);
      this.bridge.sendFailed(p.correlationId, code);
      this.emit();
      return;
    }

    await this.submitProposalRequest(p);
  }

  /**
   * Refreshes an expired app binding via a fresh POST /load without auto-replaying
   * any previous proposal.
   */
  async refreshBinding(): Promise<void> {
    await this.recoverSession();
  }

  /**
   * Single-flight session + saved-state recovery via `POST /app/load`.
   * Never auto-resubmits any earlier proposal.
   */
  private recoverSession(): Promise<void> {
    if (!this.artifactId || !this.mountId || !this.isCurrentVersion) {
      return Promise.resolve();
    }
    if (this.sessionRecoveryPromise) {
      return this.sessionRecoveryPromise;
    }
    const expectedMount = this.mountId;
    const expectedGen = this.generation;
    let run: Promise<void> | null = null;
    run = (async (): Promise<void> => {
      this.sessionRecovering = true;
      this.statusError = '';
      this.emit();
      try {
        const res = await loadArtifactApp(this.artifactId, {
          seq: this.seq,
          mountId: expectedMount,
          surface: 'web',
        });
        if (this.mountId !== expectedMount || this.generation !== expectedGen) return;
        this.sessionRecovering = false;
        this.applyLoadResponse(res, expectedMount, expectedGen);
        if (res.enabled && !this.binding) {
          this.bindingExpired = true;
          this.sessionRecoveryError = SESSION_DISCONNECTED_MESSAGE;
          this.emit();
        }
      } catch (err) {
        if (this.mountId !== expectedMount || this.generation !== expectedGen) return;
        this.sessionRecovering = false;
        this.handleApiErrorAutoConfirmReset(err);
        this.clearCompletedFeedback(false);
        this.clearBindingTimer();
        this.appEnabled = false;
        this.binding = '';
        this.bindingExpired = true;
        if (err instanceof AppApiError && (err.status === 403 || err.status === 404)) {
          this.sessionRecoveryError = `${safeAppErrorMessage(err.code)} No action was sent.`;
        } else {
          this.sessionRecoveryError = SESSION_DISCONNECTED_MESSAGE;
        }
        this.emit();
      } finally {
        if (this.sessionRecoveryPromise === run) {
          this.sessionRecoveryPromise = null;
        }
      }
    })();
    this.sessionRecoveryPromise = run;
    return run;
  }

  /**
   * Manually refreshes the status of an already-accepted request by ID
   * (MR-03: check accepted status before offering a new action) and resumes
   * long-polling if still in progress.
   */
  async refreshActiveRequestStatus(): Promise<void> {
    const req = this.activeRequest;
    if (!req || !this.artifactId) return;
    const expectedArtifact = this.artifactId;
    const expectedReqId = req.id;
    const expectedMount = this.activeMountId || this.mountId;
    const expectedGen = this.activeGeneration || this.generation;
    const corrId = this.activeCorrelationId;
    this.statusError = '';
    this.emit();
    try {
      const latest = await getArtifactAppRequest(expectedArtifact, expectedReqId);
      if (
        this.artifactId !== expectedArtifact ||
        this.activeRequest?.id !== expectedReqId ||
        this.mountId !== expectedMount ||
        this.generation !== expectedGen
      ) {
        return;
      }
      this.activeRequest = latest;
      if (typeof latest.currentSeq === 'number' && latest.currentSeq > this.observedCurrentSeq) {
        this.observedCurrentSeq = latest.currentSeq;
      }
      if (isTerminalAppRequestState(latest.state)) {
        this.stopPolling();
        this.handleTerminalActiveRequest(latest, expectedMount, expectedGen, corrId);
        return;
      }
      this.emit();
      if ((this.panelOpen || this.autoConfirm || this.activeRequestTracksClosed) && !this.polling) {
        void this.pollActiveRequest();
      }
    } catch (err) {
      if (this.mountId !== expectedMount || this.generation !== expectedGen) return;
      this.handleApiErrorAutoConfirmReset(err);
      const code = err instanceof AppApiError ? err.code : 'request_failed';
      this.statusError = safeAppErrorMessage(code);
      if (err instanceof AppApiError && (err.status === 403 || err.status === 404)) {
        this.appEnabled = false;
        this.binding = '';
      }
      this.emit();
    }
  }

  /**
   * Invalidates the active mount, closes the port, clears the binding from
   * trusted memory, stops polling, and clears pending proposals.
   */
  invalidate(reason: string): void {
    this.clearBindingTimer();
    this.clearCompletedFeedback(false);
    this.stopResumeRefresh();
    if (this.loadAbort) {
      this.loadAbort.abort();
      this.loadAbort = null;
    }
    this.stopPolling();
    this.bridge.invalidate(reason);

    this.mountId = '';
    this.viewerId = '';
    this.manifestDigest = '';
    this.appVersionDetected = false;
    this.appEnabled = false;
    this.ownerAgentId = '';
    this.ownerDisplayName = '';
    this.ownerAvailability = '';
    this.ownerWaking = false;
    this.canResumeOwner = false;
    this.actions = [];
    this.binding = '';
    this.bindingExpiresAtMs = 0;
    this.bridgeReady = false;
    this.bridgeTimedOut = false;
    this.appSupported = false;
    this.reviewSupported = false;
    this.diagnostic = '';
    this.bindingExpired = false;
    this.sessionRecovering = false;
    this.sessionRecoveryError = '';
    this.sessionRecoveryPromise = null;
    this.pendingProposal = null;
    this.submitting = false;
    this.unavailableRetry = false;
    this.dialogError = '';
    this.activeRequest = null;
    this.completedFeedbackVisible = false;
    this.activeCorrelationId = '';
    this.activeMountId = '';
    this.activeGeneration = 0;
    this.activeRequestTracksClosed = false;
    this.statusError = '';
    this.autoConfirm = false;
    this.autoConfirmPausedReason = '';
    this.autoConfirmTimestamps = [];
    this.suppressAutoConfirmRestore = false;
    this.pendingAutoConfirmResetReason = '';
    this.canModify = false;
    this.modifyComposerOpen = false;
    this.modifySubmitting = false;
    this.modifyError = '';
    this.observedCurrentSeq = 0;
    this.stateDeclared = false;
    this.latestState = null;
    this.latestStateRevision = 0;
    this.lastPushedStateRevision = 0;
    this.emit();
  }

  destroy(): void {
    this.invalidate('destroy');
    this.bridge.destroy();
  }

  private async submitProposalRequest(
    p: AppPendingProposal,
    fromPromptFree = false
  ): Promise<void> {
    const expectedMount = p.mountId;
    const expectedGen = p.generation;
    const operationId = generateOperationId();

    try {
      const receipt = await createArtifactAppRequest(this.artifactId, {
        binding: this.binding,
        mountId: expectedMount,
        operationId,
        action: p.action.name,
        input: p.normalizedInput,
      });
      if (this.mountId !== expectedMount || this.generation !== expectedGen) {
        return;
      }

      this.pendingProposal = null;
      this.submitting = false;
      this.unavailableRetry = false;
      this.dialogError = '';
      if (!fromPromptFree) {
        this.panelOpen = true;
      }
      this.statusError = '';

      this.activeCorrelationId = p.correlationId;
      this.activeMountId = expectedMount;
      this.activeGeneration = expectedGen;
      this.activeRequestTracksClosed = fromPromptFree && !isTerminalAppRequestState(receipt.state);
      this.activeRequest = {
        id: receipt.id,
        seq: receipt.seq,
        action: p.action.name,
        state: receipt.state,
        revision: receipt.revision,
        createdAt: new Date().toISOString(),
        deadline: receipt.deadline,
      };

      // Never send binding, requestId, credentials, or review data to the frame.
      this.bridge.sendAccepted(p.correlationId);
      if (receipt.state === 'completed') {
        this.showCompletedFeedback();
      }
      this.emit();

      if (!isTerminalAppRequestState(receipt.state)) {
        void this.pollActiveRequest();
      }
    } catch (err) {
      if (this.mountId !== expectedMount || this.generation !== expectedGen) {
        return;
      }
      this.submitting = false;
      this.clearCompletedFeedback(false);
      if (
        err instanceof AppApiError &&
        err.status === 503 &&
        err.code === 'agent_temporarily_unavailable'
      ) {
        // Ensure `<scion-app-confirm-dialog>` renders in manual Retry state
        // even when the failed attempt was prompt-free (never auto-retry).
        this.pendingProposal = p;
        this.unavailableRetry = true;
        this.dialogError = safeAppErrorMessage(err.code);
        this.emit();
        return;
      }
      const code = err instanceof AppApiError ? err.code : 'request_failed';
      this.unavailableRetry = false;
      this.dialogError = safeAppErrorMessage(code);
      if (code === 'binding_expired') {
        this.markBindingExpired(SESSION_EXPIRED_ACTION_NOT_SENT_MESSAGE, false);
      } else {
        this.handleApiErrorAutoConfirmReset(err);
        if (fromPromptFree) {
          this.statusError = safeAppErrorMessage(code);
        }
      }
      this.bridge.sendFailed(p.correlationId, code);
      this.emit();
    }
  }

  private async pollActiveRequest(): Promise<void> {
    this.stopPolling();
    const req = this.activeRequest;
    const canPoll = this.panelOpen || this.autoConfirm || this.activeRequestTracksClosed;
    if (!req || isTerminalAppRequestState(req.state) || !canPoll) {
      return;
    }

    const ctrl = new AbortController();
    this.pollAbort = ctrl;
    this.polling = true;
    this.emit();

    const expectedArtifact = this.artifactId;
    const expectedReqId = req.id;
    const expectedMount = this.activeMountId;
    const expectedGen = this.activeGeneration;
    const corrId = this.activeCorrelationId;

    try {
      while (
        !ctrl.signal.aborted &&
        (this.panelOpen || this.autoConfirm || this.activeRequestTracksClosed)
      ) {
        const current = this.activeRequest;
        if (!current || current.id !== expectedReqId || isTerminalAppRequestState(current.state)) {
          break;
        }
        const next = await waitArtifactAppRequest(
          expectedArtifact,
          expectedReqId,
          current.revision,
          ctrl.signal
        );
        if (
          ctrl.signal.aborted ||
          !(this.panelOpen || this.autoConfirm || this.activeRequestTracksClosed)
        ) {
          break;
        }
        if (next === null) {
          // 204 timeout with no change; continue polling while panel or closed-panel tracking is active.
          continue;
        }
        if (this.activeRequest?.id !== expectedReqId) {
          break;
        }
        this.activeRequest = next;
        if (typeof next.currentSeq === 'number' && next.currentSeq > this.observedCurrentSeq) {
          this.observedCurrentSeq = next.currentSeq;
        }
        if (isTerminalAppRequestState(next.state)) {
          this.handleTerminalActiveRequest(next, expectedMount, expectedGen, corrId);
          break;
        }
        this.emit();
      }
    } catch (err) {
      if (ctrl.signal.aborted) return;
      this.handleApiErrorAutoConfirmReset(err);
      const code = err instanceof AppApiError ? err.code : 'request_failed';
      this.statusError = safeAppErrorMessage(code);
      if (err instanceof AppApiError && (err.status === 403 || err.status === 404)) {
        // Permissions loss invalidates active session.
        this.appEnabled = false;
        this.binding = '';
      }
      this.emit();
    } finally {
      if (this.pollAbort === ctrl) {
        this.pollAbort = null;
      }
      this.polling = false;
      this.emit();
    }
  }

  private handleTerminalActiveRequest(
    req: AppViewerRequestProjection,
    expectedMount: string,
    expectedGen: number,
    corrId: string
  ): void {
    this.activeRequestTracksClosed = false;
    const sameMount = this.mountId === expectedMount && this.generation === expectedGen;
    const unsettledCorrId = corrId && this.activeCorrelationId === corrId ? corrId : '';
    if (unsettledCorrId) {
      this.activeCorrelationId = '';
    }
    if (sameMount && req.state === 'completed') {
      this.showCompletedFeedback();
    } else {
      this.clearCompletedFeedback(false);
    }
    this.emit();

    if (!sameMount) {
      return;
    }
    if (req.state === 'completed') {
      if (unsettledCorrId) {
        // Phase 1: plain-text answer stays in trusted chrome only.
        this.bridge.sendCompleted(unsettledCorrId);
      }
      if (this.stateDeclared && this.appEnabled) {
        void this.refreshStateFromLoad(expectedMount, expectedGen);
      }
    } else if (unsettledCorrId) {
      this.bridge.sendFailed(unsettledCorrId, req.error || req.state);
    }
  }

  private stopPolling(): void {
    if (this.pollAbort) {
      this.pollAbort.abort();
      this.pollAbort = null;
    }
    this.polling = false;
  }

  /**
   * Synchronizes owner readiness fields from an external `/app/load` response
   * (e.g. a Live readiness probe minted for a separate mountId) without
   * overwriting this mount's signed binding, expiry timer, digest, actions,
   * permissions, or state.
   */
  syncLoadResponse(res: AppLoadResponse): void {
    if (!this.mountId) return;
    if (res.seq > 0 && this.seq > 0 && res.seq !== this.seq) return;
    if (res.ownerAgentId) {
      this.ownerAgentId = res.ownerAgentId;
    }
    if (res.ownerDisplayName !== undefined) {
      this.ownerDisplayName = res.ownerDisplayName;
    }
    this.ownerAvailability = res.ownerAvailability ?? '';
    this.ownerWaking = Boolean(res.ownerWaking);
    this.canResumeOwner = Boolean(res.canResumeOwner);
    if (typeof res.currentSeq === 'number' && res.currentSeq > this.observedCurrentSeq) {
      this.observedCurrentSeq = res.currentSeq;
    }
    const ownerUnavailable =
      !this.ownerWaking &&
      (this.ownerAvailability === 'suspended' || this.ownerAvailability === 'unavailable');
    if (ownerUnavailable) {
      this.panelOpen = true;
    }
    this.emit();
  }

  private applyLoadResponse(res: AppLoadResponse, mountId: string, gen: number): void {
    if (this.mountId !== mountId || this.generation !== gen) return;
    const prevDigest = this.manifestDigest;
    this.ownerAgentId = res.ownerAgentId ?? this.ownerAgentId;
    this.ownerDisplayName = res.ownerDisplayName ?? '';
    this.ownerAvailability = res.ownerAvailability ?? '';
    this.ownerWaking = Boolean(res.ownerWaking);
    this.canResumeOwner = Boolean(res.canResumeOwner);
    this.manifestDigest = res.digest ?? '';
    this.actions = Array.isArray(res.actions) ? res.actions : [];
    if (typeof res.currentSeq === 'number' && res.currentSeq > this.observedCurrentSeq) {
      this.observedCurrentSeq = res.currentSeq;
    }
    this.appEnabled = Boolean(
      res.enabled &&
      res.binding &&
      this.isCurrentVersion &&
      !this.bridgeTimedOut &&
      (!this.bridgeReady || this.appSupported)
    );
    this.canModify = Boolean(this.appEnabled && res.canModify);
    if (!this.canModify) {
      this.modifyComposerOpen = false;
      this.modifyError = '';
    }
    this.appVersionDetected =
      Boolean(res.enabled) || this.ownerDisplayName !== '' || this.actions.length > 0;
    this.binding = this.appEnabled && res.binding ? res.binding : '';
    this.bindingExpiresAtMs = 0;
    this.bindingExpired = false;
    this.sessionRecoveryError = '';
    if (!this.appEnabled) {
      this.clearCompletedFeedback(false);
    }
    this.clearBindingTimer();

    if (this.binding && res.expiresAt) {
      const expMs = Date.parse(res.expiresAt);
      if (Number.isFinite(expMs)) {
        this.bindingExpiresAtMs = expMs;
        const delay = Math.max(0, expMs - Date.now());
        this.bindingExpiryTimer = setTimeout(() => {
          this.bindingExpiryTimer = null;
          if (this.mountId !== mountId || this.generation !== gen) return;
          this.markBindingExpired(SESSION_EXPIRED_IDLE_MESSAGE, true);
        }, delay);
      }
    }

    this.stateDeclared = res.stateScope === 'shared' || res.stateScope === 'viewer';
    if (
      this.appEnabled &&
      res.state &&
      typeof res.state === 'object' &&
      !Array.isArray(res.state) &&
      typeof res.stateRevision === 'number' &&
      res.stateRevision > this.latestStateRevision
    ) {
      this.latestState = { ...res.state };
      this.latestStateRevision = res.stateRevision;
    }

    const autoConfirmKey =
      this.appEnabled && this.isCurrentVersion ? this.currentAutoConfirmKey() : null;
    const restoredAutoConfirm =
      !this.suppressAutoConfirmRestore &&
      autoConfirmKey !== null &&
      readAutoConfirmStorage(autoConfirmKey);
    const ownerUnavailable =
      !this.ownerWaking &&
      (this.ownerAvailability === 'suspended' || this.ownerAvailability === 'unavailable');
    const needsImmediateAttention =
      !this.isCurrentVersion ||
      ownerUnavailable ||
      this.bridgeTimedOut ||
      Boolean(this.diagnostic) ||
      Boolean(this.suppressAutoConfirmRestore && this.pendingAutoConfirmResetReason);

    // Stateful apps render their own UI inside the sandboxed frame, so keep
    // the Scion host panel collapsed on a clean load unless attention is needed.
    if (needsImmediateAttention || (this.appEnabled && !this.stateDeclared && !prevDigest)) {
      this.panelOpen = true;
    }
    if (this.appEnabled && this.isCurrentVersion) {
      if (this.suppressAutoConfirmRestore) {
        this.autoConfirm = false;
        this.autoConfirmPausedReason = this.pendingAutoConfirmResetReason;
        writeAutoConfirmStorage(autoConfirmKey, false);
        this.suppressAutoConfirmRestore = false;
        this.pendingAutoConfirmResetReason = '';
      } else if (prevDigest && prevDigest !== this.manifestDigest) {
        const wasAuto = this.autoConfirm;
        this.autoConfirm = false;
        writeAutoConfirmStorage(
          buildAutoConfirmStorageKey(this.viewerId, this.artifactId, this.seq, prevDigest),
          false
        );
        writeAutoConfirmStorage(autoConfirmKey, false);
        if (wasAuto) {
          this.autoConfirmPausedReason = `Confirmation turned back on after app manifest changed on v${this.seq}.`;
        }
      } else if (autoConfirmKey !== null) {
        this.autoConfirm = restoredAutoConfirm;
      }
    } else {
      this.suppressAutoConfirmRestore = false;
      this.pendingAutoConfirmResetReason = '';
      this.disableAutoConfirm(true, '');
    }

    this.maybePushStateToFrame();
    this.emit();
  }

  private maybePushStateToFrame(): void {
    if (
      !this.bridgeReady ||
      !this.appSupported ||
      !this.appEnabled ||
      this.latestState === null ||
      this.latestStateRevision <= this.lastPushedStateRevision
    ) {
      return;
    }
    this.lastPushedStateRevision = this.latestStateRevision;
    this.bridge.sendState(this.latestStateRevision, { ...this.latestState });
  }

  private async refreshStateFromLoad(expectedMount: string, expectedGen: number): Promise<void> {
    const maxAttempts = 2;
    for (let attempt = 1; attempt <= maxAttempts; attempt += 1) {
      if (!this.artifactId || this.mountId !== expectedMount || this.generation !== expectedGen) {
        return;
      }
      try {
        const res = await loadArtifactApp(this.artifactId, {
          seq: this.seq,
          mountId: expectedMount,
          surface: 'web',
        });
        if (this.mountId !== expectedMount || this.generation !== expectedGen) {
          return;
        }
        this.applyLoadResponse(res, expectedMount, expectedGen);
        return;
      } catch (err) {
        if (this.mountId !== expectedMount || this.generation !== expectedGen) {
          return;
        }
        if (
          err instanceof AppApiError &&
          (err.status === 401 || err.status === 403 || err.status === 404)
        ) {
          this.handleApiErrorAutoConfirmReset(err);
          if (err.status === 403 || err.status === 404) {
            this.appEnabled = false;
            this.binding = '';
          }
          this.statusError = safeAppErrorMessage(err.code);
          this.emit();
          return;
        }
        if (attempt < maxAttempts) {
          continue;
        }
        this.handleApiErrorAutoConfirmReset(err);
        const code = err instanceof AppApiError ? err.code : 'request_failed';
        this.statusError = safeAppErrorMessage(code);
        this.emit();
      }
    }
  }

  private isBindingExpiredNow(): boolean {
    return this.bindingExpiresAtMs > 0 && Date.now() >= this.bindingExpiresAtMs;
  }

  private clearBindingTimer(): void {
    if (this.bindingExpiryTimer !== null) {
      clearTimeout(this.bindingExpiryTimer);
      this.bindingExpiryTimer = null;
    }
  }

  private showCompletedFeedback(): void {
    this.clearCompletedFeedback(false);
    this.completedFeedbackVisible = true;
    const expectedMount = this.mountId;
    const expectedGen = this.generation;
    this.completedFeedbackTimer = setTimeout(() => {
      this.completedFeedbackTimer = null;
      if (this.mountId !== expectedMount || this.generation !== expectedGen) return;
      if (this.completedFeedbackVisible) {
        this.completedFeedbackVisible = false;
        this.emit();
      }
    }, TRANSIENT_SUCCESS_FEEDBACK_MS);
  }

  private clearCompletedFeedback(emitIfChanged: boolean): boolean {
    if (this.completedFeedbackTimer !== null) {
      clearTimeout(this.completedFeedbackTimer);
      this.completedFeedbackTimer = null;
    }
    if (!this.completedFeedbackVisible) {
      return false;
    }
    this.completedFeedbackVisible = false;
    if (emitIfChanged) {
      this.emit();
    }
    return true;
  }

  private markBindingExpired(reason: string, shouldEmit: boolean): void {
    this.clearBindingTimer();
    this.clearCompletedFeedback(false);
    this.binding = '';
    this.bindingExpired = true;
    this.appEnabled = false;
    this.sessionRecoveryError = reason;
    this.disableAutoConfirm(true, '');
    if (this.pendingProposal) {
      this.cancelPendingProposal('binding_expired');
    } else if (shouldEmit) {
      this.emit();
    }
  }

  private startResumeRefresh(): void {
    this.stopResumeRefresh();
    if (typeof document === 'undefined' || typeof window === 'undefined') {
      return;
    }
    this.resumeRefresh = new ResumeRefresh(
      () => {
        this.handleForegroundResume();
      },
      { minHiddenMs: 0 }
    );
    this.resumeRefresh.start();
  }

  private stopResumeRefresh(): void {
    if (this.resumeRefresh) {
      this.resumeRefresh.stop();
      this.resumeRefresh = null;
    }
  }

  private handleForegroundResume(): void {
    if (
      !this.artifactId ||
      !this.mountId ||
      !this.isCurrentVersion ||
      this.bridgeTimedOut ||
      Boolean(this.diagnostic) ||
      this.loadAbort !== null
    ) {
      return;
    }
    if (!this.appVersionDetected && !this.appEnabled && !this.bindingExpired) {
      return;
    }
    void this.recoverSession();
  }

  private handleBridgeReady(ev: AppReadyEvent): void {
    if (ev.mountId !== this.mountId || ev.generation !== this.generation) return;
    this.bridgeReady = true;
    this.bridgeTimedOut = false;
    this.appSupported = ev.appSupported;
    this.reviewSupported = ev.reviewSupported;
    if (!ev.appSupported) {
      this.appEnabled = false;
      this.diagnostic = 'app_channel_unsupported';
    } else {
      this.diagnostic = '';
      this.maybePushStateToFrame();
    }
    this.emit();
  }

  private handleBridgeTimeout(mountId: string, gen: number): void {
    if (mountId !== this.mountId || gen !== this.generation) return;
    this.bridgeReady = false;
    this.bridgeTimedOut = true;
    this.appSupported = false;
    this.reviewSupported = false;
    this.appEnabled = false;
    this.diagnostic = 'helper_timeout';
    if (this.appVersionDetected) {
      this.panelOpen = true;
    }
    if (this.pendingProposal) {
      this.cancelPendingProposal('ready_timeout');
    } else {
      this.emit();
    }
  }

  private handleBridgePropose(ev: AppProposalEvent): void {
    if (ev.mountId !== this.mountId || ev.generation !== this.generation) {
      return;
    }
    const clearedDone = this.clearCompletedFeedback(false);
    if (
      !this.isCurrentVersion ||
      !this.appVersionDetected ||
      this.bridgeTimedOut ||
      Boolean(this.diagnostic)
    ) {
      this.bridge.sendFailed(ev.correlationId, 'app_disabled');
      if (clearedDone) this.emit();
      return;
    }
    if (
      this.bindingExpired ||
      this.isBindingExpiredNow() ||
      this.sessionRecovering ||
      (!this.binding && this.sessionRecoveryError !== '')
    ) {
      this.markBindingExpired(SESSION_EXPIRED_ACTION_NOT_SENT_MESSAGE, false);
      this.bridge.sendFailed(ev.correlationId, 'binding_expired');
      this.emit();
      if (!this.sessionRecovering) {
        void this.recoverSession();
      }
      return;
    }
    if (!this.appEnabled || !this.binding) {
      this.bridge.sendFailed(ev.correlationId, 'app_disabled');
      if (clearedDone) this.emit();
      return;
    }
    if (this.reviewGestureBlocking) {
      this.bridge.sendDeclined(ev.correlationId, 'review_active');
      if (clearedDone) this.emit();
      return;
    }
    // Hold at most one confirmation dialog at a time.
    if (this.pendingProposal !== null) {
      this.bridge.sendDeclined(ev.correlationId, 'busy');
      if (clearedDone) this.emit();
      return;
    }
    const action = this.actions.find((a) => a.name === ev.action);
    if (!action) {
      this.bridge.sendFailed(ev.correlationId, 'unknown_action');
      if (clearedDone) this.emit();
      return;
    }
    const validated = validateAndNormalizeAppInput(action, ev.input);
    if (!validated.ok) {
      this.bridge.sendFailed(ev.correlationId, validated.reason);
      if (clearedDone) this.emit();
      return;
    }

    const proposal: AppPendingProposal = {
      mountId: ev.mountId,
      generation: ev.generation,
      correlationId: ev.correlationId,
      ownerDisplayName: this.ownerDisplayName,
      action,
      normalizedInput: validated.normalized,
    };

    const policy = resolveActionConfirmation(action);
    const shouldPromptFree = policy === 'none' || (policy === 'default' && this.autoConfirm);

    if (shouldPromptFree) {
      // Serialize prompt-free actions to 1 in-flight request at a time so
      // rapid loops cannot overwrite activeRequest or saturate server quotas.
      if (
        this.submitting ||
        (this.activeRequest !== null && !isTerminalAppRequestState(this.activeRequest.state))
      ) {
        this.bridge.sendDeclined(ev.correlationId, 'busy');
        return;
      }

      // Foreground visibility gate: never skip confirmation when tab is backgrounded.
      const isVisible = typeof document !== 'undefined' && document.visibilityState === 'visible';
      if (!isVisible) {
        this.openConfirmDialogForProposal(proposal);
        return;
      }

      // Shared client-side burst circuit breaker: >10 rapid prompt-free requests in 60s.
      // - For `confirmation: "none"`, never falls back to a confirmation prompt; instead declines
      //   with `rate_limited` and surfaces a visible cooldown error with no automatic replay.
      // - For `confirmation: "default"` under viewer Confirm: Off, turns confirmation back on,
      //   clears storage, and falls back to the explicit confirmation dialog.
      const now = Date.now();
      this.autoConfirmTimestamps = this.autoConfirmTimestamps.filter(
        (ts) => now - ts < AUTO_CONFIRM_BURST_WINDOW_MS
      );
      if (this.autoConfirmTimestamps.length >= AUTO_CONFIRM_BURST_LIMIT) {
        if (policy === 'none') {
          this.statusError = PROMPT_FREE_RATE_LIMIT_MESSAGE;
          this.bridge.sendDeclined(ev.correlationId, 'rate_limited');
          this.emit();
          return;
        }
        this.disableAutoConfirm(true, AUTO_CONFIRM_PAUSED_BURST_REASON);
        this.openConfirmDialogForProposal(proposal);
        return;
      }
      this.autoConfirmTimestamps.push(now);

      this.submitting = true;
      this.unavailableRetry = false;
      this.dialogError = '';
      this.statusError = '';
      this.emit();
      void this.submitProposalRequest(proposal, true);
      return;
    }

    this.openConfirmDialogForProposal(proposal);
  }

  private openConfirmDialogForProposal(proposal: AppPendingProposal): void {
    this.pendingProposal = proposal;
    this.submitting = false;
    this.unavailableRetry = false;
    this.dialogError = '';
    this.panelOpen = true;
    this.emit();
  }

  private currentAutoConfirmKey(): string | null {
    return buildAutoConfirmStorageKey(
      this.viewerId,
      this.artifactId,
      this.seq,
      this.manifestDigest
    );
  }

  private disableAutoConfirm(clearStorage: boolean, pausedReason: string): void {
    this.autoConfirm = false;
    this.autoConfirmPausedReason = pausedReason;
    if (clearStorage) {
      const key = this.currentAutoConfirmKey();
      if (key !== null) {
        writeAutoConfirmStorage(key, false);
      } else {
        clearAutoConfirmStorageForVersion(this.viewerId, this.artifactId, this.seq);
      }
    }
  }

  private handleApiErrorAutoConfirmReset(err: unknown): void {
    if (!(err instanceof AppApiError)) return;
    if (err.status === 401) {
      this.disableAutoConfirm(false, '');
      clearAllAutoConfirmStorage();
      return;
    }
    if (err.status === 403 || err.status === 404 || err.status === 409 || err.status === 429) {
      this.disableAutoConfirm(true, '');
    }
  }

  private clearPendingProposalOnly(): void {
    this.pendingProposal = null;
    this.submitting = false;
    this.unavailableRetry = false;
    this.dialogError = '';
  }

  private emit(): void {
    this.onStateChange(this.getSnapshot());
  }
}
