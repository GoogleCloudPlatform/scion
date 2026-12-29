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
 * supports New Linux Desktop creation (surfacing 403 ineligible-project and
 * 422 agent-only-broker errors cleanly), Watch navigation, and Delete.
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
  @state() private createError: ParsedError | null = null;
  // Opaque client request ID of the current deliberate create. It is kept
  // across transport retries and uncertain results (network error, 502/503/504)
  // for the same payload so the Hub can deduplicate, and replaced for a changed
  // payload, a definitive refusal or a fresh dialog.
  private createRequest: { id: string; key: string; uncertain: boolean } | null = null;

  @state() private deletingId: string | null = null;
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
    `,
  ];

  override willUpdate(changed: PropertyValues): void {
    if (changed.has('pageData')) void this.refreshAdminStatus();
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

  private openCreateDialog(): void {
    this.createName = '';
    this.createBrokerId = '';
    this.createError = null;
    this.createRequest = null;
    this.createDialogOpen = true;
  }

  private closeCreateDialog(): void {
    if (this.creating) return;
    this.createDialogOpen = false;
    this.createError = null;
  }

  private async handleCreateSubmit(e: Event): Promise<void> {
    e.preventDefault();
    const name = this.createName.trim();
    if (!name) {
      this.createError = {
        status: 400,
        code: 'invalid_input',
        message: 'Desktop name is required.',
      };
      return;
    }
    this.creating = true;
    this.createError = null;
    try {
      const payload: { name: string; broker_id?: string; request_id: string } = {
        name,
        request_id: '',
      };
      const brokerId = this.createBrokerId.trim();
      if (brokerId) {
        payload.broker_id = brokerId;
      }
      const key = JSON.stringify([name, brokerId]);
      if (!this.createRequest || this.createRequest.key !== key) {
        this.createRequest = { id: crypto.randomUUID(), key, uncertain: false };
      }
      payload.request_id = this.createRequest.id;
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/desktops`,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(payload),
          authErrors: 'caller',
        }
      );
      if (!res.ok) {
        const parsed = await parseDesktopApiError(res, `Failed to create desktop (${res.status})`);
        const request = this.createRequest;
        const hubRefusal = TERMINAL_CREATE_REFUSAL_CODES.has(parsed.code);
        // A 5xx is ambiguous unless it carries a Hub refusal of the recorded
        // intent (broker_create_failed replays the same answer forever).
        if ((res.status >= 500 && !hubRefusal) || RETRYABLE_4XX.has(res.status)) {
          // Ambiguous: the create may have committed.
          if (request) request.uncertain = true;
        } else if (!request?.uncertain) {
          // Nothing earlier may have committed, so this refusal happened
          // before any side effect and the next deliberate attempt is fresh.
          this.createRequest = null;
        } else if (hubRefusal) {
          // An earlier attempt may have committed. Only a structured Hub
          // refusal of the recorded intent is terminal; 400/401/403/404 and
          // proxy errors say nothing about it, so the ID is kept and a
          // re-authenticated retry resumes the same create.
          this.createRequest = null;
        }
        this.createError = parsed;
        return;
      }
      // The request ID is kept until an authoritative desktop result has been
      // read AND validated: a 2xx whose body is truncated or malformed is an
      // uncertain result, and a retry must resume the same create.
      let created: DesktopSummary;
      try {
        created = (await res.json()) as DesktopSummary;
      } catch {
        if (this.createRequest) this.createRequest.uncertain = true;
        this.createError = {
          status: 0,
          code: 'response_unreadable',
          message:
            'The desktop may have been created but the response was incomplete. Retry to resume.',
        };
        return;
      }
      if (
        !created ||
        typeof created.id !== 'string' ||
        created.id === '' ||
        created.project_id !== this.projectId
      ) {
        if (this.createRequest) this.createRequest.uncertain = true;
        this.createError = {
          status: 0,
          code: 'response_invalid',
          message:
            'The desktop may have been created but the response was invalid. Retry to resume.',
        };
        return;
      }
      this.createRequest = null;
      this.createDialogOpen = false;
      this.createName = '';
      this.createBrokerId = '';
      this.desktops = [created, ...this.desktops.filter((d) => d.id !== created.id)];
      showToast(`Created Linux desktop "${created.name}"`, 'success');
    } catch (err) {
      if (this.createRequest) this.createRequest.uncertain = true;
      this.createError = {
        status: 0,
        code: 'network_error',
        message: err instanceof Error ? err.message : 'Failed to create desktop',
      };
    } finally {
      this.creating = false;
    }
  }

  private async handleDeleteDesktop(desktop: DesktopSummary): Promise<void> {
    if (this.deletingId) return;
    this.deletingId = desktop.id;
    try {
      const res = await apiFetch(`/api/v1/desktops/${encodeURIComponent(desktop.id)}`, {
        method: 'DELETE',
        authErrors: 'caller',
      });
      if (!res.ok && res.status !== 404 && res.status !== 410) {
        const parsed = await parseDesktopApiError(res, `Failed to delete desktop (${res.status})`);
        showToast(parsed.message, 'danger');
        return;
      }
      this.desktops = this.desktops.filter((d) => d.id !== desktop.id);
      showToast(`Deleted desktop "${desktop.name}"`, 'neutral');
    } catch (err) {
      showToast(err instanceof Error ? err.message : 'Failed to delete desktop', 'danger');
    } finally {
      this.deletingId = null;
    }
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
                                Delete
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
          ${this.createError
            ? html`
                <div class="dialog-error" role="alert" data-testid="create-desktop-error">
                  <strong>${this.renderErrorHeading(this.createError)}:</strong>
                  ${this.createError.message}
                </div>
              `
            : nothing}

          <sl-input
            label="Desktop name"
            placeholder="e.g. Linux QA Session"
            required
            data-testid="create-desktop-name"
            .value=${this.createName}
            @sl-input=${(e: Event): void => {
              this.createName = (e.target as HTMLInputElement).value;
            }}
          ></sl-input>

          <sl-input
            label="Runtime Broker ID (optional)"
            help-text="Leave blank for automatic placement on an eligible desktop-enabled broker."
            placeholder="Automatic"
            data-testid="create-desktop-broker"
            .value=${this.createBrokerId}
            @sl-input=${(e: Event): void => {
              this.createBrokerId = (e.target as HTMLInputElement).value;
            }}
          ></sl-input>

          <div class="dialog-footer">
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
              Create Desktop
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
