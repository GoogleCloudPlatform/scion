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
 * Project Integrations → System Integrations tab (`<scion-project-system-integrations-tab>`).
 *
 * Hosts:
 * 1. System One instance allowlist (`<scion-project-system-one-instances-panel>`)
 * 2. Standalone System One Evaluation settings (`ptone/scion#11672`), persisted via
 *    `GET`/`PUT /api/v1/projects/{id}/settings`:
 *    - `systemOneEvaluation`: `off` | `users` | `users_and_agents`
 *    - `systemOneEvaluationInstances`: subset of project's allowed, hub-credentialed instances
 *    - `systemOneEvaluationDefaultInstance`: optional default from selected instances
 */

import { LitElement, html, css, nothing, type PropertyValues } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch, extractApiError } from '../../client/api.js';
import '../shared/project-system-one-instances-panel.js';
import type { SystemOneAvailableInstance } from '../shared/system-one/instance-picker.js';

export type SystemOneEvaluationMode = 'off' | 'users' | 'users_and_agents';

/** Extended discovery shape supporting optional credential-scope / eligibility metadata. */
export interface SystemOneEvalDiscoveryInstance extends SystemOneAvailableInstance {
  secret_scope?: string;
  secretScope?: string;
  evaluationEligible?: boolean;
  evaluationIneligibleReason?: string;
}

interface ProjectSettingsEvalResponse {
  systemOneEvaluation?: string;
  systemOneEvaluationInstances?: string[];
  systemOneEvaluationDefaultInstance?: string;
}

interface ProjectAllowlistResponse {
  instances?: string[];
}

interface ProjectAvailableInstancesResponse {
  instances?: SystemOneEvalDiscoveryInstance[];
}

export interface EvalInstanceOption {
  name: string;
  adapter?: string | undefined;
  model?: string | undefined;
  eligible: boolean;
  ineligibleReason?: string | undefined;
}

const VALID_EVAL_MODES = new Set<string>(['off', 'users', 'users_and_agents']);

export function normalizeEvalMode(raw: string | undefined): SystemOneEvaluationMode {
  const trimmed = (raw ?? '').trim();
  if (VALID_EVAL_MODES.has(trimmed)) {
    return trimmed as SystemOneEvaluationMode;
  }
  return 'off';
}

function formatEvaluationIneligibleReason(
  reason: string | undefined,
  enabled: boolean | undefined
): string {
  switch ((reason ?? '').trim()) {
    case 'disabled':
      return 'Instance is disabled on the hub.';
    case 'project_scoped_credential':
      return 'Uses project-scoped credentials; only hub-credentialed instances are eligible for standalone evaluation.';
    default:
      if (enabled === false) {
        return 'Instance is disabled on the hub.';
      }
      return 'Instance is not eligible for standalone evaluation.';
  }
}

/**
 * Computes the list of evaluation instance options from the project's allowlisted
 * instance names and optional hub discovery summaries.
 *
 * Only hub-credentialed, enabled instances are eligible for standalone evaluation;
 * instances with `evaluationEligible === false` (carrying closed-set
 * `evaluationIneligibleReason` of `"disabled"` or `"project_scoped_credential"`),
 * legacy `secret_scope` / `secretScope` of `"project"` or `"project_or_hub"`,
 * or `enabled === false` are marked ineligible with a human-readable reason.
 */
export function buildEvaluationInstanceOptions(
  allowlistedNames: readonly string[],
  available: readonly SystemOneEvalDiscoveryInstance[] | null
): EvalInstanceOption[] {
  const byName = new Map<string, SystemOneEvalDiscoveryInstance>();
  for (const inst of available ?? []) {
    if (inst?.name) {
      byName.set(inst.name, inst);
    }
  }

  const unique = Array.from(new Set(allowlistedNames.map((n) => n.trim()).filter(Boolean))).sort(
    (a, b) => a.localeCompare(b)
  );

  return unique.map((name) => {
    const info = byName.get(name);
    if (!info) {
      return { name, eligible: true };
    }

    if (info.evaluationEligible === false) {
      return {
        name,
        adapter: info.adapter || undefined,
        model: info.model || undefined,
        eligible: false,
        ineligibleReason: formatEvaluationIneligibleReason(
          info.evaluationIneligibleReason,
          info.enabled
        ),
      };
    }

    if (info.evaluationEligible === true) {
      return {
        name,
        adapter: info.adapter || undefined,
        model: info.model || undefined,
        eligible: true,
      };
    }

    const scope = (info.secret_scope ?? info.secretScope ?? '').trim().toLowerCase();
    if (scope === 'project' || scope === 'project_or_hub') {
      return {
        name,
        adapter: info.adapter || undefined,
        model: info.model || undefined,
        eligible: false,
        ineligibleReason: formatEvaluationIneligibleReason(
          'project_scoped_credential',
          info.enabled
        ),
      };
    }

    if (info.enabled === false) {
      return {
        name,
        adapter: info.adapter || undefined,
        model: info.model || undefined,
        eligible: false,
        ineligibleReason: formatEvaluationIneligibleReason('disabled', info.enabled),
      };
    }

    return {
      name,
      adapter: info.adapter || undefined,
      model: info.model || undefined,
      eligible: true,
    };
  });
}

@customElement('scion-project-system-integrations-tab')
export class ScionProjectSystemIntegrationsTab extends LitElement {
  @property({ type: String })
  projectId = '';

  @property({ type: Boolean })
  canEdit = false;

  @state() private evalLoading = false;
  @state() private evalSaving = false;
  @state() private evalLoadError: string | null = null;
  @state() private evalSaveError: string | null = null;
  @state() private evalSaveSuccess = false;

  @state() private evalMode: SystemOneEvaluationMode = 'off';
  @state() private evalInstances: string[] = [];
  @state() private evalDefaultInstance = '';

  @state() private allowlistedInstances: string[] = [];
  @state() private availableInstances: SystemOneEvalDiscoveryInstance[] | null = null;

  private loadSeq = 0;

  static override styles = css`
    :host {
      display: flex;
      flex-direction: column;
      gap: 1.5rem;
    }

    .eval-card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      padding: 1.25rem 1.5rem;
    }

    .eval-header {
      margin-bottom: 1rem;
    }

    .eval-header h3 {
      margin: 0 0 0.25rem 0;
      font-size: 1rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .eval-header p {
      margin: 0;
      font-size: 0.875rem;
      color: var(--scion-text-muted);
      max-width: 44rem;
    }

    .eval-form {
      display: flex;
      flex-direction: column;
      gap: 1rem;
      max-width: 40rem;
    }

    .eval-field {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
    }

    .eval-field-label {
      font-size: 0.875rem;
      font-weight: 500;
      color: var(--scion-text);
    }

    .eval-help {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin: 0;
    }

    .eval-hint-box {
      display: flex;
      align-items: flex-start;
      gap: 0.5rem;
      padding: 0.625rem 0.875rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      font-size: 0.8125rem;
      color: var(--scion-text-secondary);
    }

    .eval-hint-box sl-icon {
      flex-shrink: 0;
      margin-top: 0.125rem;
      color: var(--scion-primary);
    }

    .instance-checklist {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      padding: 0.75rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
    }

    .instance-row {
      display: flex;
      flex-direction: column;
      gap: 0.125rem;
    }

    .instance-meta {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      margin-left: 0.375rem;
    }

    .instance-ineligible-reason {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      margin-left: 1.5rem;
    }

    .eval-actions {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      flex-wrap: wrap;
      padding-top: 0.25rem;
    }

    .status-text {
      font-size: 0.8125rem;
    }

    .status-text.success {
      color: var(--sl-color-success-700);
    }

    .status-text.error {
      color: var(--sl-color-danger-700);
    }

    .eval-loading {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      padding: 1rem 0;
      color: var(--scion-text-muted);
      font-size: 0.875rem;
    }
  `;

  override updated(changed: PropertyValues): void {
    if (changed.has('projectId') && this.projectId) {
      void this.loadEvaluationData();
    }
  }

  private async loadEvaluationData(): Promise<void> {
    const projectId = this.projectId;
    if (!projectId) return;

    const seq = ++this.loadSeq;
    this.evalLoading = true;
    this.evalLoadError = null;
    this.evalSaveError = null;
    this.evalSaveSuccess = false;

    const encodedId = encodeURIComponent(projectId);
    try {
      const [settingsRes, allowlistRes, availableRes] = await Promise.all([
        apiFetch(`/api/v1/projects/${encodedId}/settings`, { suppressAccessDeniedToast: true }),
        apiFetch(`/api/v1/projects/${encodedId}/system-one/instances`, {
          suppressAccessDeniedToast: true,
        }),
        apiFetch(`/api/v1/projects/${encodedId}/system-one/available-instances`, {
          suppressAccessDeniedToast: true,
        }),
      ]);

      if (!this.isConnected || seq !== this.loadSeq) return;

      if (!settingsRes.ok) {
        this.evalLoadError = await extractApiError(
          settingsRes,
          `Failed to load evaluation settings (HTTP ${settingsRes.status})`
        );
        return;
      }

      const settings = (await settingsRes.json()) as ProjectSettingsEvalResponse;
      this.evalMode = normalizeEvalMode(settings.systemOneEvaluation);
      this.evalInstances = Array.isArray(settings.systemOneEvaluationInstances)
        ? [...settings.systemOneEvaluationInstances]
        : [];
      this.evalDefaultInstance = (settings.systemOneEvaluationDefaultInstance ?? '').trim();

      if (!allowlistRes.ok) {
        this.evalLoadError = await extractApiError(
          allowlistRes,
          `Failed to load System One allowlist (HTTP ${allowlistRes.status})`
        );
        return;
      }
      const allowData = (await allowlistRes.json()) as ProjectAllowlistResponse;
      this.allowlistedInstances = Array.isArray(allowData.instances)
        ? [...allowData.instances]
        : [];

      if (availableRes.ok) {
        const availData = (await availableRes.json()) as ProjectAvailableInstancesResponse;
        this.availableInstances = Array.isArray(availData.instances) ? availData.instances : [];
      } else if (availableRes.status === 404) {
        this.availableInstances = null;
      } else {
        this.evalLoadError = await extractApiError(
          availableRes,
          `Failed to load available System One instances (HTTP ${availableRes.status})`
        );
        return;
      }
    } catch (err) {
      if (!this.isConnected || seq !== this.loadSeq) return;
      this.evalLoadError =
        err instanceof Error ? err.message : 'Failed to load System One evaluation settings';
    } finally {
      if (seq === this.loadSeq) {
        this.evalLoading = false;
      }
    }
  }

  private async refreshInstancesOnly(): Promise<void> {
    const projectId = this.projectId;
    if (!projectId) return;
    const encodedId = encodeURIComponent(projectId);
    try {
      const [allowlistRes, availableRes] = await Promise.all([
        apiFetch(`/api/v1/projects/${encodedId}/system-one/instances`, {
          suppressAccessDeniedToast: true,
        }),
        apiFetch(`/api/v1/projects/${encodedId}/system-one/available-instances`, {
          suppressAccessDeniedToast: true,
        }),
      ]);
      if (!this.isConnected || this.projectId !== projectId) return;
      if (allowlistRes.ok) {
        const allowData = (await allowlistRes.json()) as ProjectAllowlistResponse;
        this.allowlistedInstances = Array.isArray(allowData.instances)
          ? [...allowData.instances]
          : [];
        const allowSet = new Set(this.allowlistedInstances);
        this.evalInstances = this.evalInstances.filter((n) => allowSet.has(n));
        if (this.evalDefaultInstance && !this.evalInstances.includes(this.evalDefaultInstance)) {
          this.evalDefaultInstance = '';
        }
      }
      if (availableRes.ok) {
        const availData = (await availableRes.json()) as ProjectAvailableInstancesResponse;
        this.availableInstances = Array.isArray(availData.instances) ? availData.instances : [];
      }
    } catch {
      // Non-fatal; allowlist panel already surfaces errors.
    }
  }

  private handleToggleEvalInstance(name: string, checked: boolean): void {
    this.evalSaveSuccess = false;
    this.evalSaveError = null;
    if (checked) {
      if (!this.evalInstances.includes(name)) {
        this.evalInstances = [...this.evalInstances, name].sort((a, b) => a.localeCompare(b));
      }
    } else {
      this.evalInstances = this.evalInstances.filter((n) => n !== name);
      if (this.evalDefaultInstance === name) {
        this.evalDefaultInstance = '';
      }
    }
  }

  private async handleSaveEvaluation(): Promise<void> {
    if (!this.projectId || !this.canEdit || this.evalSaving) return;
    this.evalSaving = true;
    this.evalSaveError = null;
    this.evalSaveSuccess = false;

    const options = buildEvaluationInstanceOptions(
      this.allowlistedInstances,
      this.availableInstances
    );
    const eligibleNames = new Set(options.filter((o) => o.eligible).map((o) => o.name));
    const selected = this.evalInstances.filter((n) => eligibleNames.has(n));
    const defaultInst = selected.includes(this.evalDefaultInstance) ? this.evalDefaultInstance : '';

    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/settings`,
        {
          method: 'PUT',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            systemOneEvaluation: this.evalMode,
            systemOneEvaluationInstances: selected,
            systemOneEvaluationDefaultInstance: defaultInst,
          }),
        }
      );

      if (!this.isConnected) return;

      if (!res.ok) {
        this.evalSaveError = await extractApiError(
          res,
          `Failed to save evaluation settings (HTTP ${res.status})`
        );
        return;
      }

      const saved = (await res.json()) as ProjectSettingsEvalResponse;
      this.evalMode = normalizeEvalMode(saved.systemOneEvaluation ?? this.evalMode);
      this.evalInstances = Array.isArray(saved.systemOneEvaluationInstances)
        ? [...saved.systemOneEvaluationInstances]
        : selected;
      this.evalDefaultInstance = (saved.systemOneEvaluationDefaultInstance ?? defaultInst).trim();
      this.evalSaveSuccess = true;
    } catch (err) {
      if (!this.isConnected) return;
      this.evalSaveError =
        err instanceof Error ? err.message : 'Failed to save System One evaluation settings';
    } finally {
      this.evalSaving = false;
    }
  }

  private renderEvaluationSection() {
    if (this.evalLoading) {
      return html`
        <div class="eval-loading">
          <sl-spinner></sl-spinner>
          <span>Loading evaluation settings...</span>
        </div>
      `;
    }

    if (this.evalLoadError) {
      return html`
        <div class="status-text error" role="alert">${this.evalLoadError}</div>
        <div class="eval-actions">
          <sl-button size="small" @click=${() => void this.loadEvaluationData()}>
            <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
            Retry
          </sl-button>
        </div>
      `;
    }

    const options = buildEvaluationInstanceOptions(
      this.allowlistedInstances,
      this.availableInstances
    );
    const eligibleNames = new Set(options.filter((o) => o.eligible).map((o) => o.name));
    const selectedEligible = this.evalInstances.filter((n) => eligibleNames.has(n));

    return html`
      <div class="eval-form">
        <div class="eval-field">
          <sl-select
            label="Standalone Evaluation Access"
            data-testid="system-one-eval-mode"
            value=${this.evalMode}
            ?disabled=${!this.canEdit || this.evalSaving}
            @sl-change=${(e: Event) => {
              this.evalMode = normalizeEvalMode((e.target as HTMLSelectElement).value);
              this.evalSaveSuccess = false;
              this.evalSaveError = null;
            }}
          >
            <sl-option value="off">Off (disabled)</sl-option>
            <sl-option value="users">Users only</sl-option>
            <sl-option value="users_and_agents">Users and agents</sl-option>
          </sl-select>
          <p class="eval-help">
            Controls who may invoke standalone System One evaluations in this project.
          </p>
        </div>

        <div class="eval-field">
          <span class="eval-field-label">Evaluation Instances</span>
          ${options.length === 0
            ? html`
                <p class="eval-help" data-testid="system-one-eval-no-instances">
                  Allow at least one System One instance above to make it selectable for standalone
                  evaluation.
                </p>
              `
            : html`
                <div class="instance-checklist" data-testid="system-one-eval-instances">
                  ${options.map((opt) => {
                    const checked = this.evalInstances.includes(opt.name);
                    const disabled = !this.canEdit || this.evalSaving || !opt.eligible;
                    const meta = [opt.adapter, opt.model].filter(Boolean).join(' / ');
                    return html`
                      <div class="instance-row" data-eval-instance=${opt.name}>
                        <sl-checkbox
                          ?checked=${checked}
                          ?disabled=${disabled}
                          @sl-change=${(e: Event) => {
                            const target = e.target as HTMLElement & { checked: boolean };
                            this.handleToggleEvalInstance(opt.name, Boolean(target.checked));
                          }}
                        >
                          <span>${opt.name}</span>
                          ${meta ? html`<span class="instance-meta">${meta}</span>` : nothing}
                        </sl-checkbox>
                        ${!opt.eligible && opt.ineligibleReason
                          ? html`<span
                              class="instance-ineligible-reason"
                              data-ineligible-reason=${opt.name}
                              >${opt.ineligibleReason}</span
                            >`
                          : nothing}
                      </div>
                    `;
                  })}
                </div>
              `}
          ${this.evalMode !== 'off' && selectedEligible.length === 0
            ? html`
                <p class="eval-help" data-testid="system-one-eval-empty-warning">
                  With no evaluation instances selected, callers will see "No System One instances
                  are enabled".
                </p>
              `
            : nothing}
        </div>

        <div class="eval-field">
          <sl-select
            label="Default Evaluation Instance (optional)"
            data-testid="system-one-eval-default"
            placeholder="None (caller must specify)"
            clearable
            value=${selectedEligible.includes(this.evalDefaultInstance)
              ? this.evalDefaultInstance
              : ''}
            ?disabled=${!this.canEdit || this.evalSaving || selectedEligible.length === 0}
            @sl-change=${(e: Event) => {
              this.evalDefaultInstance = (e.target as HTMLSelectElement).value;
              this.evalSaveSuccess = false;
              this.evalSaveError = null;
            }}
          >
            ${selectedEligible.map((name) => html`<sl-option value=${name}>${name}</sl-option>`)}
          </sl-select>
          <p class="eval-help">
            Used when a caller omits <code>--instance</code> and the rule spec has no binding.
          </p>
        </div>

        <div class="eval-hint-box" data-testid="system-one-eval-token-hint">
          <sl-icon name="info-circle"></sl-icon>
          <span>
            Agent tokens minted before the <code>system_one:evaluate</code> scope existed remain
            <code>403</code> until re-minted.
          </span>
        </div>

        <div class="eval-actions">
          <sl-button
            variant="primary"
            size="small"
            data-testid="system-one-eval-save"
            ?loading=${this.evalSaving}
            ?disabled=${!this.canEdit || this.evalSaving}
            @click=${() => void this.handleSaveEvaluation()}
          >
            Save Evaluation Settings
          </sl-button>
          ${this.evalSaveSuccess
            ? html`<span class="status-text success" data-testid="system-one-eval-saved"
                >Saved.</span
              >`
            : nothing}
          ${this.evalSaveError
            ? html`<span class="status-text error" role="alert" data-testid="system-one-eval-error"
                >${this.evalSaveError}</span
              >`
            : nothing}
        </div>
      </div>
    `;
  }

  override render() {
    return html`
      <scion-project-system-one-instances-panel
        .projectId=${this.projectId}
        @system-one-allowlist-changed=${() => void this.refreshInstancesOnly()}
      ></scion-project-system-one-instances-panel>

      <section class="eval-card" data-testid="system-one-evaluation-section">
        <div class="eval-header">
          <h3>Standalone Evaluation</h3>
          <p>
            Opt this project in to standalone System One evaluations and choose which
            hub-credentialed instances may be used.
          </p>
        </div>
        ${this.renderEvaluationSection()}
      </section>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-project-system-integrations-tab': ScionProjectSystemIntegrationsTab;
  }
}
