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
 * Jira source card for the Project Triggers page Sources header (Phase D1).
 *
 * Self-hides when `jiraTriggersEnabled()` is false or when the Hub's Jira site
 * is not configured (`site_configured === false`).
 *
 * Displays:
 * - Readiness line: site, link/ASA status, bindings summary, webhook last-seen
 * - Enable/disable Jira triggers toggle (`GET/PUT .../trigger-sources/jira`)
 * - Stale-mention / source warnings returned by `GET .../trigger-sources/jira`
 * - Available Jira presets with "Create trigger" buttons
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch, extractApiError } from '../../../client/api.js';
import { FEATURE_FLAGS_CHANGED_EVENT, jiraTriggersEnabled } from '../../../utils/feature-flags.js';
import { formatRelative } from '../../../utils/time.js';
import type { ProjectJiraReadModel } from '../../admin/admin-jira-types.js';
import type { ListTriggerEventsResponse, TriggerDefinition } from '../types.js';
import {
  JIRA_SOURCE_KIND,
  type JiraTriggerPresetSchema,
  type JiraTriggerSourceSettings,
} from './types.js';

interface LinkStatusDisplay {
  dotClass: 'ok' | 'degraded' | 'error' | 'disconnected';
  label: string;
}

function resolveJiraLinkDisplay(info: ProjectJiraReadModel): LinkStatusDisplay {
  if (!info.linked) {
    return { dotClass: 'disconnected', label: 'Not linked' };
  }
  if (info.effective_ready) {
    return { dotClass: 'ok', label: 'Ready' };
  }
  const asaState = info.service_account?.status?.state;
  if (asaState === 'auth_failed') {
    return { dotClass: 'error', label: 'Service account auth failed' };
  }
  const state = info.status?.state;
  switch (state) {
    case 'binding_lost':
      return { dotClass: 'degraded', label: 'Binding lost' };
    case 'site_mismatch':
      return { dotClass: 'error', label: 'Site mismatch' };
    case 'proof_failed':
      return { dotClass: 'error', label: 'Binding proof failed' };
    case 'reproof_required':
      return { dotClass: 'degraded', label: 'Re-verification required' };
    case 'no_bindings':
      return { dotClass: 'degraded', label: 'No Jira projects bound' };
    case 'unverified':
      return { dotClass: 'degraded', label: 'Unverified' };
    case 'ok':
      return { dotClass: 'ok', label: 'Ready' };
    default:
      return { dotClass: 'degraded', label: 'Not ready' };
  }
}

@customElement('scion-jira-source-card')
export class ScionJiraSourceCard extends LitElement {
  @property({ type: String })
  projectId = '';

  @property({ type: Array })
  triggers: TriggerDefinition[] = [];

  @property({ type: Boolean })
  canCreateTrigger = false;

  @property({ attribute: false })
  onNavigateToCreate?: (opts: { sourceKind: string; presetId?: string }) => void;

  @state() private enabled = false;
  @state() private jiraInfo: ProjectJiraReadModel | null = null;
  @state() private triggersEnabled = false;
  @state() private warnings: string[] = [];
  @state() private lastSeenAt: string | null = null;
  @state() private presets: JiraTriggerPresetSchema[] = [];
  @state() private toggling = false;
  @state() private toggleReadOnly = false;
  @state() private toggleError: string | null = null;

  private loadSeq = 0;
  private lastLoadedProjectId = '';

  private boundOnFlagsChanged = (): void => {
    const next = jiraTriggersEnabled();
    if (next === this.enabled) return;
    this.enabled = next;
    if (next && this.projectId && this.projectId !== this.lastLoadedProjectId) {
      void this.loadAll();
    } else if (!next) {
      this.resetState();
    }
  };

  static override styles = css`
    :host {
      display: block;
    }

    :host([hidden]) {
      display: none;
    }

    .card {
      display: flex;
      flex-direction: column;
      gap: 0.625rem;
      padding: 0.875rem 1.125rem;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
    }

    .card-top {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem 1rem;
    }

    .card-title-group {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem 0.75rem;
    }

    .card-title {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      font-size: 0.9375rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .link-status {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      font-size: 0.8125rem;
      font-weight: 500;
      color: var(--scion-text);
    }

    .status-dot {
      display: inline-block;
      width: 0.5rem;
      height: 0.5rem;
      border-radius: var(--scion-radius-full, 9999px);
      flex-shrink: 0;
    }

    .status-dot.ok {
      background: var(--sl-color-success-600);
    }

    .status-dot.degraded {
      background: var(--sl-color-warning-500);
    }

    .status-dot.error {
      background: var(--sl-color-danger-600);
    }

    .status-dot.disconnected {
      background: var(--scion-text-disabled);
    }

    .site-code {
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .card-controls {
      display: flex;
      align-items: center;
      gap: 0.75rem;
    }

    .readiness-line {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.375rem 0.75rem;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .readiness-line strong {
      color: var(--scion-text);
    }

    .sep {
      color: var(--scion-border);
    }

    .error-text {
      color: var(--sl-color-danger-600);
      font-size: 0.8125rem;
    }

    .warnings-list {
      margin: 0;
      padding-left: 1.25rem;
      font-size: 0.8125rem;
    }

    .presets-section {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      padding-top: 0.5rem;
      border-top: 1px solid var(--scion-border);
    }

    .presets-heading {
      font-size: 0.75rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.04em;
      color: var(--scion-text-muted);
    }

    .presets-grid {
      display: grid;
      grid-template-columns: repeat(auto-fill, minmax(15rem, 1fr));
      gap: 0.5rem;
    }

    .preset-item {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      padding: 0.5rem 0.625rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
    }

    .preset-info {
      display: flex;
      flex-direction: column;
      gap: 0.125rem;
      min-width: 0;
    }

    .preset-title {
      font-size: 0.8125rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .preset-desc {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }
  `;

  private resetState(): void {
    this.lastLoadedProjectId = '';
    this.jiraInfo = null;
    this.triggersEnabled = false;
    this.warnings = [];
    this.lastSeenAt = null;
    this.presets = [];
    this.toggleReadOnly = false;
    this.toggleError = null;
  }

  override connectedCallback(): void {
    super.connectedCallback();
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFlagsChanged);
    this.enabled = jiraTriggersEnabled();
    if (this.enabled && this.projectId) {
      void this.loadAll();
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFlagsChanged);
  }

  override updated(changed: Map<string, unknown>): void {
    if (changed.has('projectId') && this.enabled && this.projectId) {
      if (this.projectId !== this.lastLoadedProjectId) {
        void this.loadAll();
      }
    }
  }

  private async loadAll(): Promise<void> {
    if (!this.enabled || !this.projectId) return;
    const seq = ++this.loadSeq;
    const pid = this.projectId;
    this.lastLoadedProjectId = pid;
    this.jiraInfo = null;
    this.triggersEnabled = false;
    this.warnings = [];
    this.lastSeenAt = null;
    this.presets = [];
    this.toggling = false;
    this.toggleReadOnly = false;
    this.toggleError = null;

    try {
      const infoRes = await apiFetch(`/api/v1/projects/${encodeURIComponent(pid)}/jira`, {
        suppressAccessDeniedToast: true,
      });
      if (seq !== this.loadSeq || !this.isConnected || !this.enabled) return;

      if (!infoRes.ok) {
        this.jiraInfo = null;
        return;
      }
      const info = (await infoRes.json()) as ProjectJiraReadModel;
      if (seq !== this.loadSeq || !this.isConnected || !this.enabled) return;

      if (!info.site_configured) {
        this.jiraInfo = null;
        return;
      }

      this.jiraInfo = info;
      this.triggersEnabled = Boolean(info.triggers_enabled);

      // Fetch trigger-source settings, latest Jira event, and presets in parallel.
      const encodedPid = encodeURIComponent(pid);
      const [settingsRes, eventsRes, presetsRes] = await Promise.all([
        apiFetch(`/api/v1/projects/${encodedPid}/trigger-sources/jira`, {
          suppressAccessDeniedToast: true,
        }).catch(() => null),
        apiFetch(`/api/v1/projects/${encodedPid}/trigger-events?source=jira&limit=1`, {
          suppressAccessDeniedToast: true,
        }).catch(() => null),
        apiFetch('/api/v1/trigger-presets?source=jira', {
          suppressAccessDeniedToast: true,
        }).catch(() => null),
      ]);
      if (seq !== this.loadSeq || !this.isConnected || !this.enabled) return;

      if (settingsRes?.ok) {
        try {
          const settings = (await settingsRes.json()) as JiraTriggerSourceSettings;
          this.triggersEnabled = Boolean(settings.triggers_enabled);
          this.warnings = Array.isArray(settings.warnings)
            ? settings.warnings.filter((w): w is string => typeof w === 'string' && w.trim() !== '')
            : [];
        } catch {
          this.warnings = [];
        }
      } else {
        this.warnings = [];
      }

      if (eventsRes?.ok) {
        try {
          const evData = (await eventsRes.json()) as ListTriggerEventsResponse;
          const latest =
            Array.isArray(evData.events) && evData.events.length > 0 ? evData.events[0] : null;
          this.lastSeenAt = latest?.receivedAt || null;
        } catch {
          this.lastSeenAt = null;
        }
      } else {
        this.lastSeenAt = null;
      }

      if (presetsRes?.ok) {
        try {
          const pData = (await presetsRes.json()) as unknown;
          this.presets = Array.isArray(pData) ? (pData as JiraTriggerPresetSchema[]) : [];
        } catch {
          this.presets = [];
        }
      } else {
        this.presets = [];
      }
    } catch {
      if (seq !== this.loadSeq || !this.isConnected) return;
      this.jiraInfo = null;
    }
  }

  private async handleToggleTriggers(
    nextEnabled: boolean,
    switchEl?: HTMLInputElement | null
  ): Promise<void> {
    if (!this.jiraInfo || this.toggling || this.toggleReadOnly) {
      if (switchEl) switchEl.checked = this.triggersEnabled;
      return;
    }
    if (!this.jiraInfo.linked || !this.jiraInfo.effective_ready || !this.jiraInfo.can_bind) {
      if (switchEl) switchEl.checked = this.triggersEnabled;
      return;
    }

    const seq = this.loadSeq;
    const pid = this.projectId;
    this.toggling = true;
    this.toggleError = null;
    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(pid)}/trigger-sources/jira`,
        {
          method: 'PUT',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ triggers_enabled: nextEnabled }),
          suppressAccessDeniedToast: true,
        }
      );
      if (seq !== this.loadSeq || pid !== this.projectId || !this.isConnected) return;

      if (!res.ok) {
        if (res.status === 403) {
          this.toggleReadOnly = true;
          this.toggleError = await extractApiError(
            res,
            'Read-only: you do not have permission to update Jira trigger settings'
          );
        } else {
          this.toggleError = await extractApiError(res, 'Failed to update Jira triggers setting');
        }
        if (switchEl) switchEl.checked = this.triggersEnabled;
        return;
      }
      const data = (await res.json()) as JiraTriggerSourceSettings;
      if (seq !== this.loadSeq || pid !== this.projectId || !this.isConnected) return;

      this.triggersEnabled = Boolean(data.triggers_enabled);
      if (switchEl) switchEl.checked = this.triggersEnabled;
      if (Array.isArray(data.warnings)) {
        this.warnings = data.warnings.filter(
          (w): w is string => typeof w === 'string' && w.trim() !== ''
        );
      }
    } catch {
      if (seq !== this.loadSeq || pid !== this.projectId || !this.isConnected) return;
      this.toggleError = 'Failed to update Jira triggers setting';
      if (switchEl) switchEl.checked = this.triggersEnabled;
    } finally {
      if (seq === this.loadSeq && pid === this.projectId) {
        this.toggling = false;
      }
    }
  }

  private renderBindingsSummary(info: ProjectJiraReadModel): string {
    const bindings = Array.isArray(info.bindings) ? info.bindings : [];
    if (bindings.length === 0) return 'No bindings';
    const keys = bindings.map((b) => b.jira_project_key).filter((k): k is string => Boolean(k));
    const errorCount = bindings.filter(
      (b) => (b.state && b.state !== 'ok') || Boolean(b.error_code) || Boolean(b.last_error_code)
    ).length;
    const keyPart = keys.length > 0 ? keys.join(', ') : `${bindings.length} bound`;
    const errPart = errorCount > 0 ? ` (${errorCount} with errors)` : '';
    return `${keyPart}${errPart}`;
  }

  override render() {
    const visible = Boolean(this.enabled && this.jiraInfo && this.jiraInfo.site_configured);
    this.hidden = !visible;
    if (!visible || !this.jiraInfo) {
      return nothing;
    }

    const info = this.jiraInfo;
    const linkDisplay = resolveJiraLinkDisplay(info);
    const canToggle = Boolean(
      info.linked && info.effective_ready && info.can_bind && !this.toggleReadOnly
    );
    const lastSeenDisplay = this.lastSeenAt
      ? formatRelative(this.lastSeenAt) || this.lastSeenAt
      : 'No events yet';

    return html`
      <div class="card" data-testid="jira-source-card">
        <div class="card-top">
          <div class="card-title-group">
            <span class="card-title">
              <sl-icon name="link-45deg"></sl-icon>
              Jira
            </span>
            <span class="link-status" data-testid="jira-source-card-status">
              <span class="status-dot ${linkDisplay.dotClass}" aria-hidden="true"></span>
              ${linkDisplay.label}
            </span>
            ${info.site_url
              ? html`<code class="site-code" data-testid="jira-source-card-site"
                  >${info.site_url}</code
                >`
              : nothing}
          </div>

          <div class="card-controls">
            <sl-switch
              size="small"
              data-testid="jira-triggers-toggle"
              ?checked=${this.triggersEnabled}
              ?disabled=${!canToggle || this.toggling}
              @sl-change=${(e: Event) => {
                const switchEl = e.target as HTMLInputElement;
                void this.handleToggleTriggers(switchEl.checked, switchEl);
              }}
            >
              Jira triggers
            </sl-switch>
          </div>
        </div>

        <div class="readiness-line" data-testid="jira-source-card-readiness">
          ${info.service_account?.name
            ? html`
                <span>
                  ASA: <strong>${info.service_account.name}</strong>
                  ${info.service_account.status?.state
                    ? ` (${info.service_account.status.state})`
                    : ''}
                </span>
                <span class="sep" aria-hidden="true">·</span>
              `
            : nothing}
          <span data-testid="jira-source-card-bindings">
            Bindings: <strong>${this.renderBindingsSummary(info)}</strong>
          </span>
          <span class="sep" aria-hidden="true">·</span>
          <span data-testid="jira-source-card-last-seen">
            Webhook last seen: <strong>${lastSeenDisplay}</strong>
          </span>
        </div>

        ${this.toggleError
          ? html`<div class="error-text" data-testid="jira-source-card-error">
              ${this.toggleError}
            </div>`
          : nothing}
        ${this.warnings.length > 0
          ? html`
              <sl-alert variant="warning" open data-testid="jira-source-card-warnings">
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                <ul class="warnings-list">
                  ${this.warnings.map((w) => html`<li>${w}</li>`)}
                </ul>
              </sl-alert>
            `
          : nothing}
        ${this.presets.length > 0
          ? html`
              <div class="presets-section" data-testid="jira-source-card-presets">
                <div class="presets-heading">Presets</div>
                <div class="presets-grid">
                  ${this.presets.map(
                    (preset) => html`
                      <div class="preset-item" data-jira-preset-card=${preset.id}>
                        <div class="preset-info">
                          <span class="preset-title">${preset.title || preset.id}</span>
                          ${preset.description
                            ? html`<span class="preset-desc" title=${preset.description}
                                >${preset.description}</span
                              >`
                            : nothing}
                        </div>
                        ${this.canCreateTrigger
                          ? html`
                              <sl-button
                                size="small"
                                variant="default"
                                data-action="create-jira-preset"
                                data-preset-id=${preset.id}
                                @click=${() => {
                                  if (!this.canCreateTrigger) return;
                                  this.onNavigateToCreate?.({
                                    sourceKind: JIRA_SOURCE_KIND,
                                    presetId: preset.id,
                                  });
                                }}
                              >
                                <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                                Create trigger
                              </sl-button>
                            `
                          : html`
                              <sl-tooltip
                                content="Read-only: you do not have permission to create triggers"
                              >
                                <span style="display: inline-flex">
                                  <sl-button
                                    size="small"
                                    variant="default"
                                    data-action="create-jira-preset"
                                    data-preset-id=${preset.id}
                                    disabled
                                  >
                                    <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                                    Create trigger
                                  </sl-button>
                                </span>
                              </sl-tooltip>
                            `}
                      </div>
                    `
                  )}
                </div>
              </div>
            `
          : nothing}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-jira-source-card': ScionJiraSourceCard;
  }
}
