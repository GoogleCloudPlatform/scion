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
 * Project Desktops list page (`/projects/:projectId/desktops`).
 *
 * Gated on `hub.desktops`: renders `<scion-page-404>` and makes zero API
 * requests while the flag is off. Lists project desktops without thumbnails,
 * supports New Linux Desktop creation (typed, actionable create errors and a
 * same-action retry that survives closing the dialog), Watch navigation, and
 * Delete (announced only on a validated terminal reply).
 */

import { LitElement, html, css, nothing, type PropertyValues, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import type { PageData } from '../../shared/types.js';
import { apiFetch } from '../../client/api.js';
import { current, projectTrail, type Named } from '../../client/crumbs.js';
import { buildDesktopViewerPath, parseProjectDesktopsRoute } from '../../client/desktop-routes.js';
import { dispatchPageTitle } from '../../client/page-title.js';
import { projectLabelNow } from '../../client/project-label.js';
import {
  DESKTOPS_FLAG,
  FEATURE_FLAGS_CHANGED_EVENT,
  isFeatureEnabled,
} from '../../utils/feature-flags.js';
import { isDesktopOwner, isHubAdmin } from '../desktop/delete-access.js';
import { showToast } from '../../utils/toast.js';
import { describeCreateError } from '../desktop/create-errors.js';
import {
  classifyDeleteResponse,
  deleteOutcomeMessage,
  isConfirmedDelete,
  lostReplyOutcome,
  masksDesktop,
  offersDeleteRetry,
  type DeleteOutcome,
  type DeleteOutcomeKind,
} from '../desktop/delete-outcome.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../shared/dialog-keyboard.js';
import '../shared/breadcrumb.js';
import './not-found.js';
import './desktop-viewer.js';
import {
  formatActiveOperatorName,
  type DesktopApiErrorBody,
  type DesktopListResponse,
  type DesktopSummary,
} from '../desktop/types.js';

/** 4xx statuses that say nothing about whether the create was committed. */
const RETRYABLE_4XX = new Set([408, 425, 429]);

/**
 * Error codes the Hub itself returns for a recorded desktop create
 * (pkg/hub/desktops). After an uncertain attempt only these are terminal for
 * the request ID; any other structured code (for example from an intermediary)
 * says nothing about the recorded intent.
 */
const TERMINAL_CREATE_REFUSAL_CODES = new Set([
  'request_id_conflict',
  'desktop_deleted',
  'desktop_capacity_exhausted',
  'desktop_budget_exhausted',
  'broker_create_failed',
  'desktop_isolated_provider_required',
  'desktop_source_unverified',
  'desktop_workload_unsupported',
  'desktop_workload_disabled',
  'project_binding_mismatch',
  'binding_retired',
]);

interface ParsedError {
  status: number;
  code: string;
  message: string;
}

interface CreateRequest {
  id: string;
  key: string;
  name: string;
  brokerId: string;
  uncertain: boolean;
}

interface CreateError extends ParsedError {
  /** True when the attempt may have committed and retrying the same request resumes it. */
  uncertain: boolean;
}

async function parseDesktopApiError(res: Response, fallback: string): Promise<ParsedError> {
  try {
    const body = (await res.json()) as DesktopApiErrorBody;
    return {
      status: res.status,
      code: body.error?.code ?? '',
      message: body.error?.message || fallback,
    };
  } catch {
    return { status: res.status, code: '', message: fallback };
  }
}

@customElement('scion-page-project-desktops')
export class ScionPageProjectDesktops extends LitElement {
  @property({ type: Object })
  pageData: PageData | null = null;

  @property({ type: String })
  projectId = '';

  @state() private desktopId: string | null = null;
  @state() private enabled = false;
  @state() private projectName = '';
  @state() private desktops: DesktopSummary[] = [];
  @state() private loading = true;
  @state() private listError: ParsedError | null = null;

  @state() private createDialogOpen = false;
  @state() private createName = '';
  @state() private createBrokerId = '';
  @state() private creating = false;
  @state() private createError: CreateError | null = null;
  // Opaque client request ID of the current deliberate create. It is kept
  // across transport retries and uncertain results (network error, 502/503/504)
  // for the same payload so the Hub can deduplicate, and replaced for a changed
  // payload, a definitive outcome or a deliberate new desktop. Closing and
  // reopening the dialog keeps it, so the same action stays retryable.
  // While `uncertain` is set the create may have committed: the fields are
  // locked and every submit (Retry button or Enter) resends the original
  // normalized `name`/`brokerId` with the original ID. Only "Start a new
  // desktop" discards it.
  @state() private createRequest: CreateRequest | null = null;
  // The signed-in actor and project the unresolved create belongs to. Create
  // state lives in page memory only and is discarded when either changes, so
  // a previous actor's request or result is never reused or shown.
  private createScope: { actorId: string; projectId: string } | null = null;
  // Bumped whenever create state is discarded; an in-flight answer for an
  // older epoch is dropped.
  private createEpoch = 0;

  @state() private deletingId: string | null = null;
  /** Unresolved Delete outcome per desktop that still offers an explicit retry. */
  @state() private deleteNotices: Record<string, DeleteOutcomeKind> = {};
  @state() private isAdmin = false;
  private adminCheckUserId = '';

  readonly _dialogKeyboard = new DialogKeyboardController(this);

  private readonly boundOnFlagsChanged = (): void => {
    const next = isFeatureEnabled(DESKTOPS_FLAG);
    if (next === this.enabled) return;
    this.enabled = next;
    if (next) {
      void this.bootWhenEnabled();
    }
  };

  static override styles = [
    keyboardSafeDialogStyles,
    css`
      :host {
        display: block;
      }

      .page-header {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        justify-content: space-between;
        gap: 1rem;
        margin-bottom: 1.5rem;
      }

      .page-title-block h1 {
        margin: 0;
        font-size: 1.5rem;
        color: var(--scion-text);
      }

      .page-subtitle {
        margin: 0.25rem 0 0;
        font-size: 0.875rem;
        color: var(--scion-text-muted);
      }

      .header-actions {
        display: flex;
        align-items: center;
        gap: 0.5rem;
      }

      .error-banner {
        display: flex;
        align-items: flex-start;
        gap: 0.75rem;
        padding: 1rem 1.25rem;
        margin-bottom: 1.25rem;
        background: var(--scion-danger-50);
        border: 1px solid var(--scion-danger-200);
        border-radius: var(--scion-radius);
        color: var(--scion-danger-800);
      }

      .error-banner sl-icon {
        flex-shrink: 0;
        font-size: 1.25rem;
        margin-top: 0.125rem;
      }

      .error-banner-title {
        font-weight: 600;
        margin-bottom: 0.25rem;
      }

      .error-banner-detail {
        font-size: 0.875rem;
      }

      .loading-state,
      .empty-state {
        display: flex;
        flex-direction: column;
        align-items: center;
        justify-content: center;
        gap: 0.75rem;
        padding: 3rem 1.5rem;
        text-align: center;
        background: var(--scion-surface);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius-lg);
        color: var(--scion-text-muted);
      }

      .empty-state sl-icon {
        font-size: 2.5rem;
        color: var(--scion-text-muted);
      }

      .empty-state h2 {
        margin: 0;
        font-size: 1.125rem;
        color: var(--scion-text);
      }

      .empty-state p {
        margin: 0;
        max-width: 30rem;
        font-size: 0.875rem;
      }

      .desktop-list {
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
      }

      .desktop-row {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        justify-content: space-between;
        gap: 1rem;
        padding: 1rem 1.25rem;
        background: var(--scion-surface);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius-lg);
      }

      .desktop-main {
        display: flex;
        flex-direction: column;
        gap: 0.375rem;
        min-width: 0;
      }

      .desktop-title-line {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.5rem;
      }

      .desktop-name {
        font-size: 1rem;
        font-weight: 600;
        color: var(--scion-text);
        text-decoration: none;
      }

      .desktop-name:hover {
        color: var(--scion-primary);
        text-decoration: underline;
      }

      .desktop-meta {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 1rem;
        font-size: 0.8125rem;
        color: var(--scion-text-muted);
      }

      .meta-item {
        display: inline-flex;
        align-items: center;
        gap: 0.375rem;
      }

      .desktop-actions {
        display: flex;
        align-items: center;
        gap: 0.5rem;
      }

      .watch-link {
        display: inline-flex;
        align-items: center;
        gap: 0.375rem;
        padding: 0.375rem 0.75rem;
        font-size: 0.875rem;
        font-weight: 500;
        color: var(--scion-text);
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        text-decoration: none;
      }

      .watch-link:hover {
        border-color: var(--scion-primary);
        color: var(--scion-primary);
      }

      .dialog-form {
        display: flex;
        flex-direction: column;
        gap: 1rem;
      }

      .dialog-error {
        padding: 0.75rem 1rem;
        background: var(--scion-danger-50);
        border: 1px solid var(--scion-danger-200);
        border-radius: var(--scion-radius);
        color: var(--scion-danger-800);
        font-size: 0.875rem;
      }

      .dialog-footer {
        display: flex;
        justify-content: flex-end;
        gap: 0.5rem;
      }

      .retry-notice {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        justify-content: space-between;
        gap: 0.75rem;
        padding: 0.75rem 1rem;
        margin-bottom: 1.25rem;
        background: var(--scion-warning-50);
        border: 1px solid var(--scion-warning-200);
        border-radius: var(--scion-radius);
        color: var(--scion-warning-800);
        font-size: 0.875rem;
      }

      .locked-note {
        font-size: 0.8125rem;
        color: var(--scion-text-muted);
      }

      .row-notice {
        font-size: 0.8125rem;
        color: var(--scion-warning-800);
      }
    `,
  ];

  override willUpdate(changed: PropertyValues): void {
    if (changed.has('pageData')) void this.refreshAdminStatus();
    if (changed.has('pageData') || changed.has('projectId')) this.enforceCreateScope();
  }

  private currentActorId(): string {
    return this.pageData?.user?.id ?? '';
  }

  /** Discards create state that belongs to a different actor or project. */
  private enforceCreateScope(): void {
    const scope = this.createScope;
    if (!scope) return;
    if (scope.actorId === this.currentActorId() && scope.projectId === this.projectId) return;
    this.resetCreateState();
    this.createDialogOpen = false;
  }

  private resetCreateState(): void {
    this.createEpoch += 1;
    this.createName = '';
    this.createBrokerId = '';
    this.createError = null;
    this.createRequest = null;
    this.createScope = null;
  }

  private async refreshAdminStatus(): Promise<void> {
    const uid = this.pageData?.user?.id ?? '';
    if (uid === this.adminCheckUserId) return;
    this.adminCheckUserId = uid;
    this.isAdmin = false;
    const admin = await isHubAdmin(uid);
    if (this.adminCheckUserId === uid) this.isAdmin = admin;
  }

  override connectedCallback(): void {
    super.connectedCallback();
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFlagsChanged);
    this.resolveProjectId();
    this.enabled = isFeatureEnabled(DESKTOPS_FLAG);
    if (this.enabled) {
      void this.bootWhenEnabled();
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFlagsChanged);
  }

  private resolveProjectId(): void {
    const path = this.pageData?.path || window.location.pathname;
    const parsed = parseProjectDesktopsRoute(path);
    if (!this.projectId && parsed.projectId) {
      this.projectId = parsed.projectId;
    }
    this.desktopId = parsed.desktopId;
  }

  private async bootWhenEnabled(): Promise<void> {
    this.resolveProjectId();
    if (this.desktopId) {
      return;
    }
    if (!this.projectId) {
      this.loading = false;
      this.listError = {
        status: 400,
        code: 'missing_project',
        message: 'Project ID could not be resolved from the route.',
      };
      return;
    }
    const cached = projectLabelNow(this.projectId);
    this.projectName = cached?.label || this.projectId;
    dispatchPageTitle(this, 'Desktops', this.projectName);
    await this.loadDesktops();
  }

  private async loadDesktops(): Promise<void> {
    if (!this.projectId || !isFeatureEnabled(DESKTOPS_FLAG)) return;
    this.loading = true;
    this.listError = null;
    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/desktops`,
        { authErrors: 'caller' }
      );
      if (!res.ok) {
        this.desktops = [];
        this.listError = await parseDesktopApiError(res, `Failed to load desktops (${res.status})`);
        return;
      }
      const data = (await res.json()) as DesktopListResponse;
      this.desktops = Array.isArray(data.desktops) ? data.desktops : [];
    } catch (err) {
      this.desktops = [];
      this.listError = {
        status: 0,
        code: 'network_error',
        message: err instanceof Error ? err.message : 'Failed to load desktops',
      };
    } finally {
      this.loading = false;
    }
  }

  /**
   * Opens the create dialog. After a create error in the same actor and
   * project, it reopens on that same action (payload, request ID and error)
   * as an explicit retry; nothing is submitted automatically.
   */
  private openCreateDialog(): void {
    this.enforceCreateScope();
    if (!this.createError) this.resetCreateState();
    this.createDialogOpen = true;
  }

  /** A deliberate new desktop: drops the earlier action so the next submit gets a fresh request ID. */
  private startNewCreate(): void {
    if (this.creating) return;
    this.resetCreateState();
  }

  private closeCreateDialog(): void {
    if (this.creating) return;
    this.createDialogOpen = false;
    if (this.createError?.code === 'invalid_input') this.createError = null;
  }

  private async handleCreateSubmit(e: Event): Promise<void> {
    e.preventDefault();
    if (this.creating) return;
    this.enforceCreateScope();
    // A create that may have committed is retried exactly as first sent;
    // whatever the fields hold is ignored and restored to the original.
    const locked = this.createRequest?.uncertain ? this.createRequest : null;
    if (locked) {
      this.createName = locked.name;
      this.createBrokerId = locked.brokerId;
    }
    const name = locked ? locked.name : this.createName.trim();
    const brokerId = locked ? locked.brokerId : this.createBrokerId.trim();
    if (!name) {
      this.createError = {
        status: 400,
        code: 'invalid_input',
        message: 'Desktop name is required.',
        uncertain: false,
      };
      return;
    }
    const epoch = this.createEpoch;
    const projectId = this.projectId;
    this.createScope = { actorId: this.currentActorId(), projectId };
    this.creating = true;
    this.createError = null;
    try {
      const payload: { name: string; broker_id?: string; request_id: string } = {
        name,
        request_id: '',
      };
      if (brokerId) {
        payload.broker_id = brokerId;
      }
      const key = JSON.stringify([name, brokerId]);
      if (!this.createRequest || (!locked && this.createRequest.key !== key)) {
        this.createRequest = { id: crypto.randomUUID(), key, name, brokerId, uncertain: false };
      }
      const request = this.createRequest;
      payload.request_id = request.id;
      // An answer that arrives after the actor or project changed belongs to
      // discarded state and is never applied or shown.
      const stale = (): boolean => epoch !== this.createEpoch;
      let res: Response;
      try {
        res = await apiFetch(`/api/v1/projects/${encodeURIComponent(projectId)}/desktops`, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(payload),
          authErrors: 'caller',
        });
      } catch (err) {
        if (stale()) return;
        this.markCreateUncertain(request, {
          status: 0,
          code: 'network_error',
          message: err instanceof Error ? err.message : 'Failed to create desktop',
        });
        return;
      }
      if (!res.ok) {
        const parsed = await parseDesktopApiError(res, `Failed to create desktop (${res.status})`);
        if (stale()) return;
        const hubRefusal = TERMINAL_CREATE_REFUSAL_CODES.has(parsed.code);
        // A 5xx is ambiguous unless it carries a Hub refusal of the recorded
        // intent (broker_create_failed replays the same answer forever).
        if ((res.status >= 500 && !hubRefusal) || RETRYABLE_4XX.has(res.status)) {
          // Ambiguous: the create may have committed.
          this.markCreateUncertain(request, parsed);
          return;
        }
        if (!request.uncertain || hubRefusal) {
          // Either nothing earlier may have committed, so this refusal
          // happened before any side effect, or a structured Hub refusal of
          // the recorded intent is terminal. The next deliberate attempt is
          // fresh.
          this.createRequest = null;
        }
        // Otherwise an earlier attempt may have committed: 400/401/403/404 and
        // proxy errors say nothing about it, so the ID is kept and a
        // re-authenticated retry resumes the same create.
        this.createError = { ...parsed, uncertain: false };
        return;
      }
      // The request ID is kept until an authoritative desktop result has been
      // read AND validated: a 2xx whose body is truncated or malformed is an
      // uncertain result, and a retry must resume the same create.
      let created: DesktopSummary;
      try {
        created = (await res.json()) as DesktopSummary;
      } catch {
        if (stale()) return;
        this.markCreateUncertain(request, {
          status: 0,
          code: 'response_unreadable',
          message: 'The desktop may have been created but the response was incomplete.',
        });
        return;
      }
      if (stale()) return;
      if (
        !created ||
        typeof created.id !== 'string' ||
        created.id === '' ||
        created.project_id !== projectId
      ) {
        this.markCreateUncertain(request, {
          status: 0,
          code: 'response_invalid',
          message: 'The desktop may have been created but the response was invalid.',
        });
        return;
      }
      this.resetCreateState();
      this.createDialogOpen = false;
      this.desktops = [created, ...this.desktops.filter((d) => d.id !== created.id)];
      showToast(`Created Linux desktop "${created.name}"`, 'success');
    } finally {
      this.creating = false;
    }
  }

  private markCreateUncertain(request: CreateRequest, err: ParsedError): void {
    request.uncertain = true;
    this.createError = { ...err, uncertain: true };
  }

  private async handleDeleteDesktop(desktop: DesktopSummary): Promise<void> {
    if (this.deletingId) return;
    this.deletingId = desktop.id;
    let outcome: DeleteOutcome;
    try {
      const res = await apiFetch(`/api/v1/desktops/${encodeURIComponent(desktop.id)}`, {
        method: 'DELETE',
        authErrors: 'caller',
      });
      outcome = await classifyDeleteResponse(res, desktop.id);
    } catch {
      outcome = lostReplyOutcome();
    } finally {
      this.deletingId = null;
    }
    this.applyDeleteOutcome(desktop, outcome.kind);
  }

  /**
   * Applies a Delete outcome to the list. Only a validated terminal reply
   * removes the row as deleted; a masking outcome hides the row without
   * naming it and lets a fresh list decide; anything else keeps the row with
   * an explicit Retry Delete for callers who still hold authority.
   */
  private applyDeleteOutcome(desktop: DesktopSummary, kind: DeleteOutcomeKind): void {
    const { [desktop.id]: _previous, ...rest } = this.deleteNotices;
    const message = deleteOutcomeMessage(kind, desktop.name);
    if (isConfirmedDelete(kind)) {
      this.deleteNotices = rest;
      this.desktops = this.desktops.filter((d) => d.id !== desktop.id);
      showToast(message, 'neutral');
      return;
    }
    if (masksDesktop(kind)) {
      this.deleteNotices = rest;
      this.desktops = this.desktops.filter((d) => d.id !== desktop.id);
      showToast(message, 'warning');
      void this.loadDesktops();
      return;
    }
    if (offersDeleteRetry(kind)) {
      this.deleteNotices = { ...rest, [desktop.id]: kind };
    }
    showToast(message, kind === 'pending_cleanup' ? 'warning' : 'danger');
  }

  private renderControlStateBadge(desktop: DesktopSummary): TemplateResult {
    switch (desktop.control_state) {
      case 'active':
        return html`<sl-badge variant="success">Active</sl-badge>`;
      case 'transferring':
        return html`<sl-badge variant="warning">Transferring</sl-badge>`;
      case 'unavailable':
        return html`<sl-badge variant="danger">Unavailable</sl-badge>`;
      case 'paused':
      default:
        return html`<sl-badge variant="neutral">Control paused</sl-badge>`;
    }
  }

  private renderErrorHeading(err: ParsedError): string {
    if (err.status === 403 || err.code === 'project_desktops_not_eligible') {
      return 'Project is not eligible for Desktops';
    }
    if (
      err.status === 422 ||
      err.code === 'desktop_workload_unsupported' ||
      err.code === 'desktop_workload_disabled'
    ) {
      return 'Runtime Broker does not accept Desktops';
    }
    return 'Unable to load Project Desktops';
  }

  private renderCreateError(err: CreateError): TemplateResult {
    const copy = describeCreateError(err);
    // A denied or refused retry cannot disprove an earlier attempt that may
    // have committed; say so while the same request is still kept.
    const earlierMayHaveCommitted = !err.uncertain && this.createRequest?.uncertain === true;
    return html`
      <div class="dialog-error" role="alert" data-testid="create-desktop-error">
        <strong>${copy.heading}.</strong> ${copy.detail}
        ${earlierMayHaveCommitted
          ? html`<div data-testid="create-desktop-earlier-uncertain">
              An earlier attempt may already have created this desktop. Retrying this request never
              creates a second one.
            </div>`
          : nothing}
      </div>
    `;
  }

  override render(): TemplateResult {
    if (!this.enabled) {
      return html`<scion-page-404 data-gated-by=${DESKTOPS_FLAG}></scion-page-404>`;
    }

    if (this.desktopId) {
      return html`
        <scion-page-desktop-viewer
          .projectId=${this.projectId}
          .desktopId=${this.desktopId}
          .pageData=${this.pageData}
        ></scion-page-desktop-viewer>
      `;
    }

    const projectCrumb: Named = { id: this.projectId, label: this.projectName || this.projectId };
    const crumbs = [...projectTrail(projectCrumb), current('Desktops')];
    // A create that may have committed: fields are locked and only the same
    // request can be retried until "Start a new desktop".
    const locked = this.createRequest?.uncertain === true;

    return html`
      <scion-breadcrumb .items=${crumbs}></scion-breadcrumb>

      <div class="page-header">
        <div class="page-title-block">
          <h1>Desktops</h1>
          <p class="page-subtitle">Authenticated Linux desktop sessions scoped to this project.</p>
        </div>
        <div class="header-actions">
          <sl-button
            variant="default"
            size="small"
            ?loading=${this.loading}
            @click=${(): void => {
              void this.loadDesktops();
            }}
          >
            <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
            Refresh
          </sl-button>
          <sl-button
            variant="primary"
            size="small"
            data-testid="new-linux-desktop-btn"
            @click=${(): void => this.openCreateDialog()}
          >
            <sl-icon slot="prefix" name="plus-lg"></sl-icon>
            New Linux Desktop
          </sl-button>
        </div>
      </div>

      ${this.createError && !this.createDialogOpen && this.createError.code !== 'invalid_input'
        ? html`
            <div class="retry-notice" role="status" data-testid="create-retry-notice">
              <span
                ><strong>Desktop not created yet:</strong> ${describeCreateError(this.createError)
                  .heading}</span
              >
              <sl-button
                size="small"
                variant="default"
                data-testid="create-retry-review"
                @click=${(): void => this.openCreateDialog()}
              >
                ${locked ? 'Review and retry' : 'Review'}
              </sl-button>
            </div>
          `
        : nothing}
      ${this.listError
        ? html`
            <div class="error-banner" role="alert" data-testid="desktops-error-banner">
              <sl-icon name="exclamation-triangle"></sl-icon>
              <div>
                <div class="error-banner-title">${this.renderErrorHeading(this.listError)}</div>
                <div class="error-banner-detail">${this.listError.message}</div>
              </div>
            </div>
          `
        : nothing}
      ${this.loading
        ? html`
            <div class="loading-state" data-testid="desktops-loading">
              <sl-spinner></sl-spinner>
              <span>Loading project desktops…</span>
            </div>
          `
        : this.desktops.length === 0 && !this.listError
          ? html`
              <div class="empty-state" data-testid="desktops-empty">
                <sl-icon name="window"></sl-icon>
                <h2>No desktops in this project</h2>
                <p>
                  Provision a Linux desktop on an opted-in Runtime Broker to watch, take control,
                  and hand off sessions with project participants.
                </p>
              </div>
            `
          : html`
              <div class="desktop-list" data-testid="desktops-list">
                ${this.desktops.map((desktop) => {
                  const viewerPath = buildDesktopViewerPath(this.projectId, desktop.id);
                  const activeOp = desktop.active_operator_id
                    ? `${formatActiveOperatorName(desktop)}${desktop.active_operator_kind ? ` (${desktop.active_operator_kind})` : ''}`
                    : 'None (paused)';
                  return html`
                    <div
                      class="desktop-row"
                      data-testid="desktop-row"
                      data-desktop-id=${desktop.id}
                    >
                      <div class="desktop-main">
                        <div class="desktop-title-line">
                          <a class="desktop-name" href=${viewerPath}>${desktop.name}</a>
                          ${this.renderControlStateBadge(desktop)}
                          ${!desktop.frame_ready || desktop.gray_screen_detected
                            ? html`<sl-badge variant="warning">Capture unready</sl-badge>`
                            : nothing}
                        </div>
                        ${this.deleteNotices[desktop.id]
                          ? html`<div
                              class="row-notice"
                              role="status"
                              data-testid="desktop-row-delete-notice"
                            >
                              ${deleteOutcomeMessage(this.deleteNotices[desktop.id], desktop.name)}
                            </div>`
                          : nothing}
                        <div class="desktop-meta">
                          <span class="meta-item">
                            <sl-icon name="person"></sl-icon>
                            Active operator: ${activeOp}
                          </span>
                          <span class="meta-item">
                            <sl-icon name="eye"></sl-icon>
                            ${desktop.viewer_count} watching
                          </span>
                          <span class="meta-item">
                            <sl-icon name="people"></sl-icon>
                            ${desktop.participants?.length ?? 0} participants
                          </span>
                        </div>
                      </div>
                      <div class="desktop-actions">
                        <a class="watch-link" href=${viewerPath} data-testid="desktop-row-watch">
                          <sl-icon name="eye"></sl-icon>
                          Watch
                        </a>
                        ${this.isAdmin ||
                        isDesktopOwner(this.pageData?.user?.id, desktop.participants)
                          ? html`
                              <sl-button
                                variant="danger"
                                outline
                                size="small"
                                data-testid="desktop-row-delete"
                                ?loading=${this.deletingId === desktop.id}
                                @click=${(): void => {
                                  void this.handleDeleteDesktop(desktop);
                                }}
                              >
                                <sl-icon slot="prefix" name="trash"></sl-icon>
                                ${this.deleteNotices[desktop.id] ? 'Retry Delete' : 'Delete'}
                              </sl-button>
                            `
                          : nothing}
                      </div>
                    </div>
                  `;
                })}
              </div>
            `}

      <sl-dialog
        label="New Linux Desktop"
        data-testid="create-desktop-dialog"
        ?open=${this.createDialogOpen}
        @sl-hide=${(e: Event): void => {
          if (e.target !== e.currentTarget) return;
          this.closeCreateDialog();
        }}
      >
        <form
          class="dialog-form"
          @submit=${(e: Event): void => {
            void this.handleCreateSubmit(e);
          }}
        >
          ${this.createError ? this.renderCreateError(this.createError) : nothing}

          <sl-input
            label="Desktop name"
            placeholder="e.g. Linux QA Session"
            required
            data-testid="create-desktop-name"
            ?readonly=${locked}
            .value=${this.createName}
            @sl-input=${(e: Event): void => {
              if (this.createRequest?.uncertain) return;
              this.createName = (e.target as HTMLInputElement).value;
            }}
          ></sl-input>

          <sl-input
            label="Runtime Broker ID (optional)"
            help-text="Leave blank for automatic placement on an eligible desktop-enabled broker."
            placeholder="Automatic"
            data-testid="create-desktop-broker"
            ?readonly=${locked}
            .value=${this.createBrokerId}
            @sl-input=${(e: Event): void => {
              if (this.createRequest?.uncertain) return;
              this.createBrokerId = (e.target as HTMLInputElement).value;
            }}
          ></sl-input>
          ${locked
            ? html`<div class="locked-note" data-testid="create-desktop-locked-note">
                Retry sends this same request, so it cannot create a second desktop. To change the
                name or broker, choose Start a new desktop; the earlier desktop may already exist.
              </div>`
            : nothing}

          <div class="dialog-footer">
            ${locked
              ? html`
                  <sl-button
                    variant="text"
                    type="button"
                    data-testid="create-desktop-new-intent"
                    ?disabled=${this.creating}
                    @click=${(): void => this.startNewCreate()}
                  >
                    Start a new desktop
                  </sl-button>
                `
              : nothing}
            <sl-button
              variant="default"
              type="button"
              ?disabled=${this.creating}
              @click=${(): void => this.closeCreateDialog()}
            >
              Cancel
            </sl-button>
            <sl-button
              variant="primary"
              type="submit"
              data-testid="create-desktop-submit"
              ?loading=${this.creating}
            >
              ${locked ? 'Retry' : 'Create Desktop'}
            </sl-button>
          </div>
        </form>
      </sl-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-project-desktops': ScionPageProjectDesktops;
  }
}
