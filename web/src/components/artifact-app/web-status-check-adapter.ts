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
 * Web adapter wrapping the shared <scion-status-check-card> kit element
 * (ptone/scion#12369, ptone/scion#12776).
 *
 * Connects the host-agnostic custom element to Scion Web's /api/v1/artifacts/{id}/app/*
 * client (surface="web"), keeping mount-only allow-skip confirmation strictly
 * local to this card mount and independent of Scion Web's autoConfirm setting.
 */

import { LitElement, html } from 'lit';
import { customElement, property } from 'lit/decorators.js';
import {
  AppApiError,
  createArtifactAppRequest,
  generateOperationId,
  listArtifactAppRequests,
  loadArtifactApp,
  resolveActionConfirmation,
  safeAppErrorMessage,
  waitArtifactAppRequest,
  type AppActionConfirmation,
  type AppActionContract,
  type AppOwnerAvailability,
  type AppViewerRequestProjection,
} from '../../client/artifacts-app.js';
import {
  matchZeroInputStatusAction,
  validateStatusCheckOutput,
  type ScionStatusCheckCardElement,
  type StatusCheckCardModel,
  type StatusCheckRecentRow,
  type StatusCheckSelectedResult,
} from './kit/index.js';

interface RecentRowMeta {
  id: string;
  seq: number;
  action: string;
  state: string;
  revision: number;
  createdAt: string;
}

@customElement('scion-web-status-check-adapter')
export class ScionWebStatusCheckAdapter extends LitElement {
  @property({ type: String }) artifactId = '';
  @property({ type: String }) artifactTitle = '';
  @property({ type: Number }) viewedSeq = 0;
  @property({ type: Boolean }) isCurrentVersion = true;
  @property({ type: String }) ownerDisplayName = '';
  @property({ type: String }) ownerAvailability: AppOwnerAvailability | '' = '';
  @property({ attribute: false }) actions: AppActionContract[] = [];
  @property({ type: Boolean }) appEnabled = false;

  private generation = 0;
  private listSeq = 0;
  private selectSeq = 0;
  private mountId = '';
  // Signed web binding kept strictly in adapter memory; never passed to the kit element.
  private binding = '';
  private expiresAtMs = 0;
  private expiryTimer: ReturnType<typeof setTimeout> | null = null;
  private waitTimer: ReturnType<typeof setTimeout> | null = null;
  private abortCtrl: AbortController | null = null;

  private matchedAction: AppActionContract | null = null;
  private phase: StatusCheckCardModel['phase'] = 'idle';
  private reviewOpen = false;
  // Mount-only allow-skip preference, independent of Web autoConfirm.
  private skipConfirmationActive = false;
  private submitting = false;
  private recentChecks: StatusCheckRecentRow[] = [];
  private recentByKey = new Map<string, RecentRowMeta>();
  private recentChecksLoaded = false;
  private recentChecksLoading = false;
  private recentChecksError = '';
  private selectedCheckKey = '';
  private selectedResult: StatusCheckSelectedResult | null = null;
  private statusMessage = '';
  private liveAnnouncement = '';
  private accessDenied = false;
  private reauthMessage = '';

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.resetAll();
  }

  override updated(changed: Map<string, unknown>): void {
    if (
      changed.has('artifactId') ||
      changed.has('viewedSeq') ||
      changed.has('actions') ||
      changed.has('appEnabled') ||
      changed.has('isCurrentVersion')
    ) {
      const nextAction = matchZeroInputStatusAction(this.actions);
      const needsReset =
        changed.has('artifactId') ||
        changed.has('viewedSeq') ||
        this.matchedAction?.name !== nextAction?.name;
      if (needsReset) {
        this.resetAll();
        this.matchedAction = nextAction;
        if (this.matchedAction && this.artifactId && this.viewedSeq > 0) {
          void this.loadWebBinding();
        }
      } else if (nextAction && this.matchedAction?.confirmation !== nextAction.confirmation) {
        this.matchedAction = nextAction;
        if (resolveActionConfirmation(nextAction) !== 'default') {
          this.skipConfirmationActive = false;
        }
      }
    }
    this.syncCardModel();
  }

  private resetAll(): void {
    this.generation++;
    this.listSeq++;
    this.selectSeq++;
    this.clearTimers();
    if (this.abortCtrl) {
      this.abortCtrl.abort();
      this.abortCtrl = null;
    }
    this.mountId = '';
    this.binding = '';
    this.expiresAtMs = 0;
    this.phase = 'idle';
    this.reviewOpen = false;
    this.skipConfirmationActive = false;
    this.submitting = false;
    this.recentChecks = [];
    this.recentByKey.clear();
    this.recentChecksLoaded = false;
    this.recentChecksLoading = false;
    this.recentChecksError = '';
    this.selectedCheckKey = '';
    this.selectedResult = null;
    this.statusMessage = '';
    this.liveAnnouncement = '';
    this.accessDenied = false;
    this.reauthMessage = '';
  }

  private clearTimers(): void {
    if (this.expiryTimer !== null) {
      clearTimeout(this.expiryTimer);
      this.expiryTimer = null;
    }
    if (this.waitTimer !== null) {
      clearTimeout(this.waitTimer);
      this.waitTimer = null;
    }
  }

  private async loadWebBinding(): Promise<void> {
    if (!this.artifactId || this.viewedSeq <= 0 || !this.appEnabled || !this.isCurrentVersion) {
      return;
    }
    const gen = this.generation;
    const mountId = generateOperationId();
    this.mountId = mountId;
    const ctrl = new AbortController();
    this.abortCtrl = ctrl;

    try {
      const loaded = await loadArtifactApp(
        this.artifactId,
        { seq: this.viewedSeq, mountId, surface: 'web' },
        ctrl.signal
      );
      if (gen !== this.generation || ctrl.signal.aborted) return;
      if (loaded.seq !== this.viewedSeq) return;
      const expMs = loaded.expiresAt ? Date.parse(loaded.expiresAt) : NaN;
      if (
        loaded.enabled &&
        loaded.binding &&
        loaded.binding.startsWith('ab1.') &&
        Number.isFinite(expMs) &&
        expMs > Date.now()
      ) {
        this.binding = loaded.binding;
        this.expiresAtMs = expMs;
        this.scheduleExpiry(gen, expMs);
      }
      this.syncCardModel();
    } catch (err) {
      if (gen !== this.generation || ctrl.signal.aborted) return;
      if (
        err instanceof AppApiError &&
        (err.status === 401 || err.status === 403 || err.status === 404)
      ) {
        this.handleAccessLoss();
      }
    }
  }

  private scheduleExpiry(gen: number, expMs: number): void {
    if (this.expiryTimer !== null) {
      clearTimeout(this.expiryTimer);
      this.expiryTimer = null;
    }
    const delay = Math.max(0, expMs - Date.now());
    this.expiryTimer = setTimeout(() => {
      if (gen !== this.generation) return;
      this.binding = '';
      this.expiresAtMs = 0;
      this.skipConfirmationActive = false;
      this.reviewOpen = false;
      this.statusMessage = 'Session binding expired. Reload to run a new check.';
      this.liveAnnouncement = this.statusMessage;
      this.syncCardModel();
    }, delay);
  }

  private handleAccessLoss(): void {
    this.clearTimers();
    this.listSeq++;
    this.selectSeq++;
    this.binding = '';
    this.expiresAtMs = 0;
    this.skipConfirmationActive = false;
    this.reviewOpen = false;
    this.submitting = false;
    this.recentChecks = [];
    this.recentByKey.clear();
    this.recentChecksLoaded = false;
    this.recentChecksLoading = false;
    this.recentChecksError = '';
    this.selectedCheckKey = '';
    this.selectedResult = null;
    this.accessDenied = true;
    this.phase = 'denied';
    this.reauthMessage =
      'Access or resource is currently unavailable. Reauthorize or check permissions to continue.';
    this.liveAnnouncement = this.reauthMessage;
    this.syncCardModel();
  }

  private canRunNow(): boolean {
    return Boolean(
      !this.accessDenied &&
      this.matchedAction &&
      this.appEnabled &&
      this.isCurrentVersion &&
      this.binding &&
      this.expiresAtMs > Date.now() &&
      this.ownerAvailability === 'available'
    );
  }

  private matchedActionConfirmation(): AppActionConfirmation {
    return resolveActionConfirmation(this.matchedAction);
  }

  private syncCardModel(): void {
    const card =
      this.renderRoot.querySelector<ScionStatusCheckCardElement>('scion-status-check-card');
    if (!card || !this.matchedAction) return;
    const policy = this.matchedActionConfirmation();
    const allowSkipConfirmation = policy !== 'always';
    card.model = {
      title: this.artifactTitle || 'Status check',
      version: this.viewedSeq,
      owner: this.ownerDisplayName,
      actionLabel: this.matchedAction.label,
      availability: this.ownerAvailability,
      phase: this.phase,
      canRun: this.canRunNow(),
      canRecover: !this.accessDenied && Boolean(this.matchedAction),
      allowSkipConfirmation,
      skipConfirmationActive: policy === 'default' && this.skipConfirmationActive,
      reviewOpen: this.reviewOpen,
      reviewInputSummary: '{}',
      recentChecks: this.recentChecks,
      recentChecksLoaded: this.recentChecksLoaded,
      recentChecksLoading: this.recentChecksLoading,
      recentChecksEmptyMessage: 'No matching check in the last five requests for this version',
      recentChecksError: this.recentChecksError,
      recentChecksNotice: 'Showing up to 5 recent checks for this version.',
      selectedCheckKey: this.selectedCheckKey,
      selectedResult: this.selectedResult,
      statusMessage: this.statusMessage,
      liveAnnouncement: this.liveAnnouncement,
      accessDenied: this.accessDenied,
      reauthMessage: this.reauthMessage,
    };
  }

  private onRun = (): void => {
    if (this.submitting || !this.canRunNow()) return;
    const policy = this.matchedActionConfirmation();
    if (policy === 'none') {
      void this.submitAction(false);
      return;
    }
    if (policy === 'default' && this.skipConfirmationActive) {
      void this.submitAction(true);
      return;
    }
    this.reviewOpen = true;
    this.phase = 'review';
    this.syncCardModel();
  };

  private onCancel = (): void => {
    this.reviewOpen = false;
    this.phase = 'idle';
    this.syncCardModel();
  };

  private onConfirm = (ev: CustomEvent<{ skipConfirmation?: boolean }>): void => {
    if (this.submitting || !this.canRunNow()) return;
    const policy = this.matchedActionConfirmation();
    const wantSkip = policy === 'default' && Boolean(ev.detail?.skipConfirmation);
    this.reviewOpen = false;
    void this.submitAction(wantSkip);
  };

  private onRestoreReview = (): void => {
    this.skipConfirmationActive = false;
    this.reviewOpen = false;
    this.statusMessage = 'Confirmation restored for this action.';
    this.liveAnnouncement = this.statusMessage;
    this.syncCardModel();
  };

  private async submitAction(wantSkip: boolean): Promise<void> {
    if (this.submitting || !this.canRunNow() || !this.matchedAction) return;
    const gen = this.generation;
    const opId = generateOperationId();
    const actionName = this.matchedAction.name;

    this.submitting = true;
    this.phase = 'submitting';
    this.statusMessage = 'Submitting check…';
    this.liveAnnouncement = 'Submitting check.';
    this.syncCardModel();

    try {
      const receipt = await createArtifactAppRequest(this.artifactId, {
        binding: this.binding,
        mountId: this.mountId,
        operationId: opId,
        action: actionName,
        input: {},
      });
      if (gen !== this.generation) return;
      this.submitting = false;
      this.listSeq++;
      this.recentChecksLoaded = false;

      if (!receipt.id || receipt.seq !== this.viewedSeq || receipt.revision <= 0) {
        this.skipConfirmationActive = false;
        this.phase = 'unknown';
        this.statusMessage =
          'Submission outcome is unknown. Refresh recent checks to verify before trying again.';
        this.liveAnnouncement = this.statusMessage;
        this.syncCardModel();
        return;
      }

      if (wantSkip && this.matchedActionConfirmation() === 'default') {
        this.skipConfirmationActive = true;
      }
      this.phase = 'pending';
      this.statusMessage = 'Check accepted. Waiting for owner response…';
      this.liveAnnouncement = 'Check accepted. Waiting for owner response.';
      const deadlineMs = Date.parse(receipt.deadline);
      this.syncCardModel();
      void this.observeRequest(
        gen,
        receipt.id,
        actionName,
        receipt.revision,
        Number.isFinite(deadlineMs) ? deadlineMs : Date.now() + 60_000,
        true
      );
    } catch (err) {
      if (gen !== this.generation) return;
      this.submitting = false;
      this.skipConfirmationActive = false;
      this.listSeq++;
      this.recentChecksLoaded = false;
      if (
        err instanceof AppApiError &&
        (err.status === 401 || err.status === 403 || err.status === 404)
      ) {
        this.handleAccessLoss();
        return;
      }
      this.phase = err instanceof AppApiError ? 'failed' : 'unknown';
      this.statusMessage =
        err instanceof AppApiError
          ? safeAppErrorMessage(err.code)
          : 'Submission outcome is unknown. Refresh recent checks to verify.';
      this.liveAnnouncement = this.statusMessage;
      this.syncCardModel();
    }
  }

  private onRefresh = (): void => {
    void this.refreshRecentChecks();
  };

  private async refreshRecentChecks(): Promise<void> {
    if (this.accessDenied || !this.matchedAction || !this.artifactId || this.viewedSeq <= 0) return;
    const gen = this.generation;
    const myListSeq = ++this.listSeq;
    this.recentChecksLoading = true;
    this.recentChecksError = '';
    this.syncCardModel();

    try {
      const res = await listArtifactAppRequests(this.artifactId, this.viewedSeq, { limit: 5 });
      if (gen !== this.generation || myListSeq !== this.listSeq) return;
      this.recentChecksLoading = false;

      const actionName = this.matchedAction.name;
      const filtered: StatusCheckRecentRow[] = [];
      const byKey = new Map<string, RecentRowMeta>();
      for (const r of res.requests) {
        if (filtered.length >= 5) break;
        if (!r.id || r.seq !== this.viewedSeq || r.action !== actionName) continue;
        const key = `row-${filtered.length}`;
        byKey.set(key, {
          id: r.id,
          seq: r.seq,
          action: r.action,
          state: r.state,
          revision: r.revision,
          createdAt: r.createdAt,
        });
        filtered.push({
          key,
          label: `${this.matchedAction.label} #${filtered.length + 1}`,
          state: r.state,
          createdAtText: r.createdAt,
        });
      }
      this.recentChecks = filtered;
      this.recentByKey = byKey;
      this.recentChecksLoaded = true;
      this.syncCardModel();
    } catch (err) {
      if (gen !== this.generation || myListSeq !== this.listSeq) return;
      this.recentChecksLoading = false;
      if (
        err instanceof AppApiError &&
        (err.status === 401 || err.status === 403 || err.status === 404)
      ) {
        this.handleAccessLoss();
        return;
      }
      this.recentChecksError =
        err instanceof AppApiError
          ? safeAppErrorMessage(err.code)
          : 'Could not load recent checks.';
      this.syncCardModel();
    }
  }

  private onInspect = (ev: CustomEvent<{ key?: string }>): void => {
    if (this.accessDenied || !this.matchedAction) return;
    const key = ev.detail?.key ?? '';
    const row = key ? this.recentByKey.get(key) : undefined;
    if (!row) return;
    this.selectedCheckKey = key;
    this.selectedResult = {
      label: this.matchedAction.label,
      state: row.state,
      statusText: 'Loading check details…',
      fields: [],
      timedOut: false,
      canInspectAgain: false,
    };
    this.syncCardModel();
    void this.observeRequest(this.generation, row.id, row.action, 0, Date.now() + 60_000, false);
  };

  private async observeRequest(
    gen: number,
    requestId: string,
    actionName: string,
    initialAfter: number,
    deadlineMs: number,
    isActiveSubmit: boolean
  ): Promise<void> {
    if (this.waitTimer !== null) {
      clearTimeout(this.waitTimer);
      this.waitTimer = null;
    }
    const mySelectSeq = ++this.selectSeq;
    const startedAt = Date.now();
    let cursor = initialAfter;
    let backoffMs = 250;
    let knownDeadlineMs = deadlineMs;

    const pollOnce = async (): Promise<void> => {
      if (gen !== this.generation || mySelectSeq !== this.selectSeq) return;
      try {
        const res: AppViewerRequestProjection | null = await waitArtifactAppRequest(
          this.artifactId,
          requestId,
          cursor
        );
        if (gen !== this.generation || mySelectSeq !== this.selectSeq) return;

        if (res === null) {
          const now = Date.now();
          const stopAt = Math.min(knownDeadlineMs, startedAt + 60_000);
          if (now >= stopAt) {
            this.selectedResult = {
              label: this.matchedAction?.label ?? actionName,
              state: 'pending',
              statusText: 'Still waiting for owner response (wait timed out).',
              fields: [],
              timedOut: true,
              canInspectAgain: Boolean(this.selectedCheckKey),
            };
            if (isActiveSubmit) {
              this.phase = 'timeout';
              this.statusMessage = 'Wait timed out. Refresh recent checks to inspect again.';
              this.liveAnnouncement = this.statusMessage;
            }
            this.syncCardModel();
            return;
          }
          const delay = Math.min(backoffMs, Math.max(0, stopAt - now));
          backoffMs = Math.min(4000, backoffMs * 2);
          this.waitTimer = setTimeout(() => void pollOnce(), delay);
          return;
        }

        if (
          res.id !== requestId ||
          res.seq !== this.viewedSeq ||
          res.action !== actionName ||
          res.revision <= 0 ||
          res.revision <= cursor
        ) {
          this.selectedResult = {
            label: this.matchedAction?.label ?? actionName,
            state: 'unknown',
            fields: [],
            errorMessage: 'Received an unexpected response for this check.',
            timedOut: false,
            canInspectAgain: Boolean(this.selectedCheckKey),
          };
          this.syncCardModel();
          return;
        }

        cursor = res.revision;
        const parsedDeadline = Date.parse(res.deadline);
        if (Number.isFinite(parsedDeadline)) knownDeadlineMs = parsedDeadline;

        if (res.state === 'queued' || res.state === 'claimed' || res.state === 'sent') {
          this.selectedResult = {
            label: this.matchedAction?.label ?? actionName,
            state: res.state,
            statusText: 'Waiting for owner response…',
            fields: [],
            timedOut: false,
            canInspectAgain: false,
          };
          if (isActiveSubmit) {
            this.phase = 'pending';
            this.statusMessage = `Check is ${res.state}. Waiting for owner response…`;
            this.liveAnnouncement = this.statusMessage;
          }
          this.syncCardModel();
          backoffMs = 250;
          await pollOnce();
          return;
        }

        if (res.state === 'completed') {
          const fields = this.matchedAction
            ? validateStatusCheckOutput(res.result, this.matchedAction.output)
            : null;
          this.selectedResult = fields
            ? {
                label: this.matchedAction?.label ?? actionName,
                state: 'completed',
                statusText: 'Completed.',
                fields,
                timedOut: false,
                canInspectAgain: false,
              }
            : {
                label: this.matchedAction?.label ?? actionName,
                state: 'completed',
                fields: [],
                errorMessage: 'Completed response did not match the declared output contract.',
                timedOut: false,
                canInspectAgain: false,
              };
          if (isActiveSubmit) {
            this.phase = 'completed';
            this.statusMessage = fields
              ? 'Check completed.'
              : (this.selectedResult.errorMessage ?? 'Check completed.');
            this.liveAnnouncement = this.statusMessage;
          }
          this.syncCardModel();
          return;
        }

        const errMsg = safeAppErrorMessage(res.error || res.state);
        this.selectedResult = {
          label: this.matchedAction?.label ?? actionName,
          state: res.state,
          fields: [],
          errorMessage: errMsg,
          timedOut: false,
          canInspectAgain: false,
        };
        if (isActiveSubmit) {
          this.phase = res.state;
          this.statusMessage = errMsg;
          this.liveAnnouncement = errMsg;
        }
        this.syncCardModel();
      } catch (err) {
        if (gen !== this.generation || mySelectSeq !== this.selectSeq) return;
        if (
          err instanceof AppApiError &&
          (err.status === 401 || err.status === 403 || err.status === 404)
        ) {
          this.handleAccessLoss();
          return;
        }
        this.selectedResult = {
          label: this.matchedAction?.label ?? actionName,
          state: 'unknown',
          fields: [],
          errorMessage: 'Connection interrupted while waiting. Inspect again to recheck.',
          timedOut: true,
          canInspectAgain: Boolean(this.selectedCheckKey),
        };
        this.syncCardModel();
      }
    };

    await pollOnce();
  }

  override render() {
    if (!matchZeroInputStatusAction(this.actions)) {
      return html``;
    }
    return html`
      <scion-status-check-card
        @scion-check-run=${this.onRun}
        @scion-check-cancel=${this.onCancel}
        @scion-check-confirm=${this.onConfirm}
        @scion-check-restore-review=${this.onRestoreReview}
        @scion-check-refresh=${this.onRefresh}
        @scion-check-inspect=${this.onInspect}
      ></scion-status-check-card>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-web-status-check-adapter': ScionWebStatusCheckAdapter;
  }
}
