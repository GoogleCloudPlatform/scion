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
 * Message Policy list, coverage banner, policy detail drawer, authoring drawers
 * (create/edit form + synthetic CEL test panel), and mode/enable/delete
 * confirmation dialogs (U1 + U2).
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch, extractApiError } from '../../client/api.js';
import { DisplayZoneController } from '../../utils/display-zone-controller.js';
import { formatInstantWithZone, formatRelativeTime } from '../../utils/time.js';
import '../shared/step-list-editor.js';
import type {
  StepDialectRenderers,
  StepListStep,
  StepRoleBadge,
} from '../shared/step-list-editor.js';
import './policy-form.js';
import './policy-test-panel.js';
import {
  DISABLED_CHAIN_CAPABILITIES,
  extractChainAuthoringCapabilities,
  sanitizeChainAuthoringCapabilities,
  type ChainAuthoringCapabilities,
} from './capabilities.js';
import {
  formatSurfaceLabel,
  getPolicyStepsView,
  hasSystemOneRule,
  isLegacyFormatPolicy,
  parsePolicyApiError,
  type CoverageInfo,
  type ListMessagePoliciesResponse,
  type MessagePolicy,
  type MessagePolicyInlineSpec,
  type MessagePolicyMode,
  type MessagePolicyStep,
  type ProjectAgentSummary,
} from './types.js';

const PAGE_LIMIT = 50;

const DETAIL_ROLE_BADGES: Record<string, StepRoleBadge> = {
  guard: { label: 'GUARD', variant: 'primary' },
  violation: { label: 'VIOLATION', variant: 'danger' },
  judgment: { label: 'JUDGMENT', variant: 'warning' },
};

const READONLY_STEP_RENDERERS: StepDialectRenderers<StepListStep> = {
  cel: (ctx) => {
    const step = ctx.step as MessagePolicyStep;
    return html`
      <div>
        ${step.id
          ? html`<div class="muted mono" style="margin-bottom: 0.25rem;">id: ${step.id}</div>`
          : nothing}
        <pre class="code-block" data-readonly-step-expr=${ctx.index}>${step.expr ?? ''}</pre>
      </div>
    `;
  },
  system_one: (ctx) => {
    const step = ctx.step as MessagePolicyStep;
    const rawSpec =
      typeof step.system_one === 'string'
        ? step.system_one
        : step.system_one !== undefined
          ? JSON.stringify(step.system_one, null, 2)
          : '';
    const vm = step.verdict_mapping;
    return html`
      <div data-readonly-judgment-step=${ctx.index}>
        ${step.id
          ? html`<div class="muted mono" style="margin-bottom: 0.25rem;">id: ${step.id}</div>`
          : nothing}
        ${vm
          ? html`
              <div
                class="muted mono"
                style="margin-bottom: 0.25rem;"
                data-readonly-step-vm=${ctx.index}
              >
                verdict_mapping: ${vm.question}
                (${vm.answer_match?.choice ?? String(vm.answer_match?.bool ?? '')}) ${vm.metric}
                ${vm.op} ${vm.threshold} →
                ${vm.verdict}${vm.floor
                  ? ` (floor: ${vm.floor.metric} ${vm.floor.op} ${vm.floor.value})`
                  : ''}
              </div>
            `
          : nothing}
        <pre class="code-block" data-readonly-step-spec=${ctx.index}>${rawSpec}</pre>
      </div>
    `;
  },
  '*': (ctx) => {
    const step = ctx.step as MessagePolicyStep;
    return html`<div class="muted mono">
      ${step.role} (${step.dialect})${step.id ? ` — ${step.id}` : ''}
    </div>`;
  },
};

interface ConfirmActionState {
  kind: 'mode' | 'enable' | 'delete';
  policy: MessagePolicy;
  nextMode?: MessagePolicyMode;
  nextEnabled?: boolean;
}

@customElement('scion-message-policy-list')
export class ScionMessagePolicyList extends LitElement {
  private _zone = new DisplayZoneController(this);

  @property({ type: String })
  projectId = '';

  @property({ type: Boolean })
  systemOneEnabled = false;

  @property({ type: Boolean })
  canManage = false;

  @property({ type: Array })
  agents: ProjectAgentSummary[] = [];

  @state() private chainCapabilities: ChainAuthoringCapabilities = DISABLED_CHAIN_CAPABILITIES;

  @state() private policies: MessagePolicy[] = [];
  @state() private coverage: CoverageInfo | null = null;
  @state() private totalCount = 0;
  @state() private nextCursor = '';
  @state() private cursorStack: string[] = [''];
  @state() private pageIndex = 0;

  @state() private modeFilter = '';
  @state() private enabledFilter = '';

  @state() private loading = true;
  @state() private error: string | null = null;
  @state() private forbidden = false;

  @state() private detailOpen = false;
  @state() private detailPolicy: MessagePolicy | null = null;
  @state() private detailLoading = false;
  @state() private detailError: string | null = null;

  @state() private formOpen = false;
  @state() private editingPolicy: MessagePolicy | null = null;

  @state() private testOpen = false;
  @state() private testPolicy: MessagePolicy | null = null;
  @state() private testInlineSpec: MessagePolicyInlineSpec | null = null;

  @state() private confirmAction: ConfirmActionState | null = null;
  @state() private confirmBusy = false;
  @state() private confirmError: string | null = null;
  @state() private confirmConflict: {
    expected?: number | undefined;
    current?: number | undefined;
    message: string;
  } | null = null;

  private loadSeq = 0;
  private detailSeq = 0;

  static override styles = css`
    :host {
      display: block;
    }

    .coverage-card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      padding: 1rem 1.25rem;
      margin-bottom: 1.25rem;
    }

    .coverage-header {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      margin-bottom: 0.75rem;
      flex-wrap: wrap;
    }

    .coverage-title {
      font-size: 0.9375rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0;
    }

    .coverage-grid {
      display: grid;
      grid-template-columns: 150px 1fr;
      gap: 0.5rem 0.75rem;
      font-size: 0.8125rem;
      align-items: start;
    }

    .coverage-label {
      color: var(--scion-text-muted);
      font-weight: 500;
      padding-top: 0.125rem;
    }

    .chip-row {
      display: flex;
      flex-wrap: wrap;
      gap: 0.375rem;
    }

    .chip {
      display: inline-flex;
      align-items: center;
      padding: 0.125rem 0.5rem;
      border-radius: var(--scion-radius-sm);
      font-size: 0.75rem;
      font-family: var(--scion-font-mono);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      color: var(--scion-text);
    }

    .chip-covered {
      background: var(--scion-success-bg);
      border-color: var(--scion-success-border);
      color: var(--scion-success-text);
    }

    .chip-uncovered {
      background: var(--scion-surface);
      border-style: dashed;
      color: var(--scion-text-muted);
    }

    .toolbar {
      display: flex;
      align-items: flex-end;
      justify-content: space-between;
      gap: 0.75rem;
      margin-bottom: 1rem;
      flex-wrap: wrap;
    }

    .filters {
      display: flex;
      align-items: flex-end;
      gap: 0.75rem;
      flex-wrap: wrap;
    }

    .filters sl-select {
      width: 160px;
    }

    .readonly-banner {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      padding: 0.375rem 0.625rem;
    }

    .table-wrap {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      overflow-x: auto;
    }

    table {
      width: 100%;
      border-collapse: collapse;
      font-size: 0.875rem;
    }

    th {
      text-align: left;
      font-size: 0.75rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.03em;
      color: var(--scion-text-muted);
      padding: 0.625rem 0.875rem;
      border-bottom: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      white-space: nowrap;
    }

    td {
      padding: 0.75rem 0.875rem;
      border-bottom: 1px solid var(--scion-border-subtle);
      vertical-align: top;
      color: var(--scion-text);
    }

    tbody tr:last-child td {
      border-bottom: none;
    }

    tbody tr:hover td {
      background: var(--scion-bg);
    }

    .policy-name-btn {
      background: transparent;
      border: none;
      padding: 0;
      margin: 0;
      font: inherit;
      font-weight: 600;
      color: var(--scion-primary);
      cursor: pointer;
      text-align: left;
    }

    .policy-name-btn:hover {
      text-decoration: underline;
    }

    .policy-desc {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin-top: 0.125rem;
    }

    .badge-row {
      display: flex;
      flex-wrap: wrap;
      gap: 0.25rem;
    }

    .mono {
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
    }

    .muted {
      color: var(--scion-text-muted);
    }

    .pagination {
      display: flex;
      align-items: center;
      justify-content: space-between;
      margin-top: 0.875rem;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      flex-wrap: wrap;
      gap: 0.5rem;
    }

    .pagination-controls {
      display: flex;
      align-items: center;
      gap: 0.5rem;
    }

    .loading-state,
    .empty-state,
    .forbidden-state {
      text-align: center;
      padding: 3rem 1.5rem;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      color: var(--scion-text-muted);
    }

    .empty-state > sl-icon,
    .forbidden-state > sl-icon {
      font-size: 2.5rem;
      margin-bottom: 0.75rem;
      color: var(--scion-text-muted);
    }

    .forbidden-state > sl-icon {
      color: var(--scion-status-danger);
    }

    .empty-state h3,
    .forbidden-state h3 {
      margin: 0 0 0.5rem 0;
      font-size: 1.0625rem;
      color: var(--scion-text);
    }

    .empty-state p,
    .forbidden-state p {
      margin: 0 auto;
      max-width: 520px;
      font-size: 0.875rem;
    }

    .alert-wrap {
      margin-bottom: 1rem;
    }

    .drawer-section {
      margin-bottom: 1.25rem;
    }

    .drawer-section h4 {
      margin: 0 0 0.5rem 0;
      font-size: 0.8125rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.03em;
      color: var(--scion-text-muted);
    }

    .kv-grid {
      display: grid;
      grid-template-columns: 140px 1fr;
      gap: 0.375rem 0.75rem;
      font-size: 0.875rem;
    }

    .kv-key {
      color: var(--scion-text-muted);
    }

    .code-block {
      margin: 0;
      padding: 0.75rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
      white-space: pre-wrap;
      word-break: break-word;
      overflow-x: auto;
      color: var(--scion-text);
    }

    .row-actions-cell {
      white-space: nowrap;
    }

    .row-actions-group {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
    }

    .drawer-footer-actions {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
    }

    .confirm-body {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
      font-size: 0.875rem;
      color: var(--scion-text);
    }

    .confirm-body p {
      margin: 0;
    }

    .dialog-footer-actions {
      display: flex;
      align-items: center;
      justify-content: flex-end;
      gap: 0.5rem;
    }

    @media (max-width: 640px) {
      .coverage-grid,
      .kv-grid {
        grid-template-columns: 1fr;
      }
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    if (this.projectId) {
      void this.loadPolicies();
    }
  }

  override updated(changed: Map<string, unknown>): void {
    const prevProjectId = changed.get('projectId');
    if (changed.has('projectId') && prevProjectId !== undefined && this.projectId) {
      this.cursorStack = [''];
      this.pageIndex = 0;
      void this.loadPolicies();
    }
  }

  public async loadPolicies(): Promise<void> {
    if (!this.projectId) return;

    const seq = ++this.loadSeq;
    this.loading = true;
    this.error = null;
    this.forbidden = false;

    const params = new URLSearchParams();
    params.set('limit', String(PAGE_LIMIT));
    if (this.modeFilter) params.set('mode', this.modeFilter);
    if (this.enabledFilter) params.set('enabled', this.enabledFilter);
    const cursor = this.cursorStack[this.pageIndex];
    if (cursor) params.set('cursor', cursor);

    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/message-policies?${params.toString()}`
      );
      if (!this.isConnected || seq !== this.loadSeq) return;
      if (res.status === 403) {
        this.forbidden = true;
        this.policies = [];
        return;
      }
      if (!res.ok) {
        this.error = await extractApiError(res, `HTTP ${res.status}`);
        return;
      }

      const data = (await res.json()) as ListMessagePoliciesResponse;
      if (!this.isConnected || seq !== this.loadSeq) return;

      this.policies = Array.isArray(data.policies) ? data.policies : [];
      this.coverage = data.coverage ?? null;
      // Read CAP `chain_authoring` from GET list response; absent -> disabled (older hub).
      this.chainCapabilities = extractChainAuthoringCapabilities(data);
      this.totalCount =
        typeof data.total_count === 'number' ? data.total_count : this.policies.length;
      this.nextCursor = data.next_cursor ?? '';

      this.dispatchEvent(
        new CustomEvent('policies-loaded', {
          detail: {
            policies: this.policies,
            filtered: Boolean(this.modeFilter || this.enabledFilter || this.pageIndex > 0),
          },
          bubbles: true,
          composed: true,
        })
      );
    } catch (err) {
      if (!this.isConnected || seq !== this.loadSeq) return;
      this.error = err instanceof Error ? err.message : 'Failed to load message policies';
    } finally {
      if (this.isConnected && seq === this.loadSeq) {
        this.loading = false;
      }
    }
  }

  private handleFilterChange(kind: 'mode' | 'enabled', value: string): void {
    if (kind === 'mode') {
      this.modeFilter = value;
    } else {
      this.enabledFilter = value;
    }
    this.cursorStack = [''];
    this.pageIndex = 0;
    void this.loadPolicies();
  }

  private handleNextPage(): void {
    if (!this.nextCursor) return;
    const nextIndex = this.pageIndex + 1;
    this.cursorStack = [...this.cursorStack.slice(0, nextIndex), this.nextCursor];
    this.pageIndex = nextIndex;
    void this.loadPolicies();
  }

  private handlePrevPage(): void {
    if (this.pageIndex <= 0) return;
    this.pageIndex -= 1;
    void this.loadPolicies();
  }

  private async openDetail(policy: MessagePolicy): Promise<void> {
    const seq = ++this.detailSeq;
    this.detailPolicy = policy;
    this.detailOpen = true;
    this.detailError = null;
    this.detailLoading = true;

    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/message-policies/${encodeURIComponent(policy.id)}`
      );
      if (!this.isConnected || !this.detailOpen || seq !== this.detailSeq) return;
      if (!res.ok) {
        this.detailError = await extractApiError(res, `HTTP ${res.status}`);
        return;
      }
      const fresh = (await res.json()) as MessagePolicy;
      if (!this.isConnected || !this.detailOpen || seq !== this.detailSeq) return;
      this.detailPolicy = fresh;
      this.chainCapabilities = extractChainAuthoringCapabilities(fresh);
    } catch (err) {
      if (!this.isConnected || !this.detailOpen || seq !== this.detailSeq) return;
      this.detailError = err instanceof Error ? err.message : 'Failed to load policy details';
    } finally {
      if (this.isConnected && seq === this.detailSeq) {
        this.detailLoading = false;
      }
    }
  }

  private resolveAgentName(id: string): string {
    const found = this.agents.find((a) => a.id === id);
    return found ? `${found.name} (${id})` : id;
  }

  private handleViewOutcomes(policyId: string): void {
    this.detailOpen = false;
    this.dispatchEvent(
      new CustomEvent('view-policy-outcomes', {
        detail: { policyId },
        bubbles: true,
        composed: true,
      })
    );
  }

  private get effectiveCapabilities(): ChainAuthoringCapabilities {
    return sanitizeChainAuthoringCapabilities(this.chainCapabilities);
  }

  private get canAuthorPolicies(): boolean {
    const caps = this.effectiveCapabilities;
    return (
      caps.enabled &&
      caps.max_steps > 0 &&
      caps.surfaces.length > 0 &&
      caps.modes.length > 0 &&
      caps.step_kinds.some(
        (pair) => pair.dialect === 'cel' && (pair.role === 'guard' || pair.role === 'violation')
      )
    );
  }

  private canSwitchModeForPolicy(policy: MessagePolicy): boolean {
    // R-A: legacy-format rows are read-only (only enable/disable, delete, and Replace with steps).
    if (isLegacyFormatPolicy(policy)) {
      return false;
    }
    const targetMode: MessagePolicyMode = policy.mode === 'enforce' ? 'shadow' : 'enforce';
    const caps = this.effectiveCapabilities;
    return caps.enabled && caps.modes.includes(targetMode);
  }

  public openCreateForm(): void {
    if (!this.canManage || !this.canAuthorPolicies) return;
    this.editingPolicy = null;
    this.formOpen = true;
  }

  public openEditForm(policy: MessagePolicy): void {
    if (!this.canManage || !this.canAuthorPolicies) return;
    this.detailOpen = false;
    this.editingPolicy = policy;
    this.formOpen = true;
  }

  public openTestForPolicy(policy: MessagePolicy): void {
    this.testPolicy = policy;
    this.testInlineSpec = null;
    this.testOpen = true;
  }

  public openTestForInlineSpec(spec: MessagePolicyInlineSpec): void {
    this.testPolicy = null;
    this.testInlineSpec = spec;
    this.testOpen = true;
  }

  public requestModeSwitch(policy: MessagePolicy): void {
    if (!this.canManage || !this.canSwitchModeForPolicy(policy)) return;
    const nextMode: MessagePolicyMode = policy.mode === 'enforce' ? 'shadow' : 'enforce';
    this.confirmError = null;
    this.confirmConflict = null;
    this.confirmAction = { kind: 'mode', policy, nextMode };
  }

  public requestEnableToggle(policy: MessagePolicy): void {
    if (!this.canManage) return;
    this.confirmError = null;
    this.confirmConflict = null;
    this.confirmAction = { kind: 'enable', policy, nextEnabled: !policy.enabled };
  }

  public requestDelete(policy: MessagePolicy): void {
    if (!this.canManage) return;
    this.confirmError = null;
    this.confirmConflict = null;
    this.confirmAction = { kind: 'delete', policy };
  }

  private notifyMutated(): void {
    this.dispatchEvent(new CustomEvent('policy-mutated', { bubbles: true, composed: true }));
  }

  private async executeConfirmAction(): Promise<void> {
    const act = this.confirmAction;
    if (!act || this.confirmBusy || !this.projectId) return;

    this.confirmBusy = true;
    this.confirmError = null;
    this.confirmConflict = null;

    const url = `/api/v1/projects/${encodeURIComponent(this.projectId)}/message-policies/${encodeURIComponent(act.policy.id)}`;

    try {
      let res: Response;
      if (act.kind === 'delete') {
        res = await apiFetch(url, { method: 'DELETE' });
      } else if (act.kind === 'mode') {
        res = await apiFetch(url, {
          method: 'PATCH',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            mode: act.nextMode,
            expected_revision: act.policy.revision,
          }),
        });
      } else {
        res = await apiFetch(url, {
          method: 'PATCH',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            enabled: act.nextEnabled,
            expected_revision: act.policy.revision,
          }),
        });
      }

      if (!this.isConnected) return;

      if (!res.ok) {
        const parsed = await parsePolicyApiError(res, `HTTP ${res.status}`);
        if (
          parsed.status === 409 &&
          (parsed.code === 'revision_conflict' || parsed.details?.current_revision !== undefined)
        ) {
          this.confirmConflict = {
            expected: parsed.details?.expected_revision,
            current: parsed.details?.current_revision,
            message: parsed.message,
          };
          return;
        }
        this.confirmError = parsed.message;
        return;
      }

      if (act.kind === 'delete' && this.detailPolicy?.id === act.policy.id) {
        this.detailOpen = false;
        this.detailPolicy = null;
      }
      if (this.confirmAction === act) {
        this.confirmAction = null;
      }
      this.notifyMutated();
      await this.loadPolicies();
    } catch (err) {
      if (!this.isConnected) return;
      this.confirmError = err instanceof Error ? err.message : 'Action failed';
    } finally {
      if (this.isConnected) {
        this.confirmBusy = false;
      }
    }
  }

  private async handleConfirmConflictReload(): Promise<void> {
    this.confirmAction = null;
    this.confirmConflict = null;
    this.confirmError = null;
    await this.loadPolicies();
  }

  private renderCoverageBanner() {
    if (!this.coverage) return nothing;
    const enforced = this.coverage.enforced_surfaces ?? [];
    const uncovered = this.coverage.uncovered_agent_paths ?? [];

    return html`
      <section class="coverage-card" data-coverage-banner aria-label="Coverage on this Hub">
        <div class="coverage-header">
          <sl-icon name="info-circle"></sl-icon>
          <h2 class="coverage-title">Coverage on this Hub</h2>
        </div>
        <div class="coverage-grid">
          <div class="coverage-label">Evaluated</div>
          <div class="chip-row" data-coverage-enforced>
            ${enforced.length > 0
              ? enforced.map(
                  (s) => html`<span class="chip chip-covered" data-surface=${s}>${s}</span>`
                )
              : html`<span class="muted">None</span>`}
          </div>
          <div class="coverage-label">NOT evaluated (agent)</div>
          <div class="chip-row" data-coverage-uncovered>
            ${uncovered.length > 0
              ? uncovered.map(
                  (s) => html`<span class="chip chip-uncovered" data-uncovered=${s}>${s}</span>`
                )
              : html`<span class="muted">None</span>`}
          </div>
        </div>
      </section>
    `;
  }

  private renderDetailDrawer() {
    const p = this.detailPolicy;
    return html`
      <sl-drawer
        label=${p ? `Policy: ${p.name}` : 'Policy details'}
        ?open=${this.detailOpen}
        style="--size: 34rem;"
        data-policy-detail-drawer
        @sl-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.detailOpen = false;
        }}
      >
        ${this.detailError
          ? html`
              <div class="alert-wrap">
                <sl-alert variant="danger" open>
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  ${this.detailError}
                </sl-alert>
              </div>
            `
          : nothing}
        ${this.detailLoading && !p
          ? html`<div class="loading-state"><sl-spinner></sl-spinner></div>`
          : p
            ? html`
                <div class="drawer-section">
                  <h4>Overview</h4>
                  <div class="kv-grid">
                    <span class="kv-key">Name</span>
                    <span class="mono">${p.name}</span>
                    <span class="kv-key">ID</span>
                    <span class="mono">${p.id}</span>
                    ${p.description
                      ? html`
                          <span class="kv-key">Description</span>
                          <span>${p.description}</span>
                        `
                      : nothing}
                    <span class="kv-key">Mode</span>
                    <span>
                      <sl-badge variant=${p.mode === 'enforce' ? 'danger' : 'neutral'}>
                        ${p.mode}
                      </sl-badge>
                    </span>
                    <span class="kv-key">Enabled</span>
                    <span>
                      <sl-badge variant=${p.enabled ? 'success' : 'neutral'}>
                        ${p.enabled ? 'on' : 'off'}
                      </sl-badge>
                    </span>
                    <span class="kv-key">Revision</span>
                    <span class="mono">${p.revision}</span>
                    <span class="kv-key">Updated</span>
                    <span>${formatInstantWithZone(p.updated_at)}</span>
                    <span class="kv-key">Created</span>
                    <span>${formatInstantWithZone(p.created_at)}</span>
                    ${p.updated_by
                      ? html`
                          <span class="kv-key">Updated by</span>
                          <span class="mono">${p.updated_by}</span>
                        `
                      : nothing}
                    ${p.created_by
                      ? html`
                          <span class="kv-key">Created by</span>
                          <span class="mono">${p.created_by}</span>
                        `
                      : nothing}
                  </div>
                </div>

                <sl-divider></sl-divider>

                <div class="drawer-section">
                  <h4>Scope</h4>
                  <div class="kv-grid">
                    <span class="kv-key">Surfaces</span>
                    <div class="chip-row">
                      ${(p.scope?.surfaces ?? []).map(
                        (s) => html`<span class="chip">${formatSurfaceLabel(s)}</span>`
                      )}
                    </div>
                    <span class="kv-key">Senders</span>
                    <span>
                      ${p.scope?.sender?.all_agents || !p.scope?.sender?.agent_ids?.length
                        ? 'All project agents'
                        : p.scope.sender.agent_ids
                            .map((id) => this.resolveAgentName(id))
                            .join(', ')}
                    </span>
                    <span class="kv-key">Recipient kinds</span>
                    <span>
                      ${p.scope?.recipient?.kinds?.length
                        ? p.scope.recipient.kinds.join(', ')
                        : 'Any'}
                    </span>
                    ${p.scope?.recipient?.agent_ids?.length
                      ? html`
                          <span class="kv-key">Recipient agents</span>
                          <span>
                            ${p.scope.recipient.agent_ids
                              .map((id) => this.resolveAgentName(id))
                              .join(', ')}
                          </span>
                        `
                      : nothing}
                  </div>
                </div>

                <sl-divider></sl-divider>

                ${!isLegacyFormatPolicy(p)
                  ? html`
                      <div class="drawer-section" data-detail-chain-steps>
                        <h4>Policy steps</h4>
                        <scion-step-list-editor
                          heading="Steps"
                          .steps=${getPolicyStepsView(p)}
                          .admittedDialects=${[{ dialect: 'cel', admitted: true, label: 'CEL' }]}
                          .readonly=${true}
                          .roles=${DETAIL_ROLE_BADGES}
                          .renderers=${READONLY_STEP_RENDERERS}
                        ></scion-step-list-editor>
                      </div>
                    `
                  : html`
                      <div class="drawer-section" data-detail-legacy-notice>
                        <sl-alert variant="warning" open>
                          <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                          <div>
                            <strong>Legacy-format policy (read-only)</strong>
                            <div>
                              Legacy-format policies still present at the cleanup upgrade
                              <strong>will be deleted</strong>. This policy cannot be edited
                              directly — use <strong>Replace with steps</strong> to replace it in
                              place with a complete steps rule.
                            </div>
                          </div>
                        </sl-alert>
                      </div>
                      <div class="drawer-section" data-detail-legacy-chain-view>
                        <h4>Mapped steps (read-only)</h4>
                        <scion-step-list-editor
                          heading="Mapped steps"
                          .steps=${getPolicyStepsView(p)}
                          .admittedDialects=${[{ dialect: 'cel', admitted: true, label: 'CEL' }]}
                          .readonly=${true}
                          .roles=${DETAIL_ROLE_BADGES}
                          .renderers=${READONLY_STEP_RENDERERS}
                        ></scion-step-list-editor>
                      </div>
                    `}
                ${this.systemOneEnabled && hasSystemOneRule(p)
                  ? html`
                      <sl-divider></sl-divider>
                      <div class="drawer-section" data-detail-system-one-section>
                        <h4>System One</h4>
                        <div class="kv-grid" style="margin-bottom: 0.75rem;">
                          ${p.system_one_refs?.length
                            ? html`
                                <span class="kv-key">Referenced instances</span>
                                <div class="chip-row">
                                  ${p.system_one_refs.map(
                                    (ref) => html`<span class="chip">${ref}</span>`
                                  )}
                                </div>
                              `
                            : nothing}
                          ${p.on_uncertain
                            ? html`
                                <span class="kv-key">On uncertain</span>
                                <span>
                                  <sl-badge
                                    variant=${p.on_uncertain === 'reject' ? 'warning' : 'neutral'}
                                  >
                                    ${p.on_uncertain}
                                  </sl-badge>
                                </span>
                              `
                            : nothing}
                        </div>
                        ${p.system_one_rule
                          ? html`<pre class="code-block" data-detail-system-one-rule>
${p.system_one_rule}</pre
                            >`
                          : nothing}
                      </div>
                    `
                  : nothing}

                <sl-divider></sl-divider>

                <div class="drawer-section">
                  <h4>Failure & rejection handling</h4>
                  <div class="kv-grid">
                    <span class="kv-key">On failed</span>
                    <span>
                      <sl-badge variant=${p.on_failed === 'reject' ? 'warning' : 'neutral'}>
                        ${p.on_failed}
                      </sl-badge>
                    </span>
                    ${p.on_failed_reasons && Object.keys(p.on_failed_reasons).length > 0
                      ? html`
                          <span class="kv-key">Per-reason overrides</span>
                          <div class="chip-row">
                            ${Object.entries(p.on_failed_reasons).map(
                              ([reason, outcome]) =>
                                html`<span class="chip">${reason} → ${outcome}</span>`
                            )}
                          </div>
                        `
                      : nothing}
                    ${p.reject_reason
                      ? html`
                          <span class="kv-key">Reject reason</span>
                          <span>${p.reject_reason}</span>
                        `
                      : nothing}
                    ${p.reject_remediation
                      ? html`
                          <span class="kv-key">Reject remediation</span>
                          <span>${p.reject_remediation}</span>
                        `
                      : nothing}
                  </div>
                </div>

                ${this.canManage
                  ? html`
                      <div slot="footer" class="drawer-footer-actions">
                        ${isLegacyFormatPolicy(p)
                          ? this.canAuthorPolicies
                            ? html`
                                <sl-button
                                  size="small"
                                  variant="primary"
                                  data-detail-replace-steps
                                  @click=${() => this.openEditForm(p)}
                                >
                                  <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
                                  Replace with steps
                                </sl-button>
                              `
                            : nothing
                          : this.canAuthorPolicies
                            ? html`
                                <sl-button
                                  size="small"
                                  variant="primary"
                                  data-detail-edit-policy
                                  @click=${() => this.openEditForm(p)}
                                >
                                  <sl-icon slot="prefix" name="pencil"></sl-icon>
                                  Edit
                                </sl-button>
                              `
                            : nothing}
                        <sl-button
                          size="small"
                          data-detail-test-policy
                          @click=${() => this.openTestForPolicy(p)}
                        >
                          <sl-icon slot="prefix" name="play-circle"></sl-icon>
                          Test (synthetic)
                        </sl-button>
                        <sl-button
                          size="small"
                          data-view-policy-outcomes
                          @click=${() => this.handleViewOutcomes(p.id)}
                        >
                          <sl-icon slot="prefix" name="clock-history"></sl-icon>
                          View policy outcomes
                        </sl-button>
                      </div>
                    `
                  : nothing}
              `
            : nothing}
      </sl-drawer>
    `;
  }

  private renderFormDrawer() {
    if (!this.canManage) return nothing;
    const formTitle = this.editingPolicy
      ? isLegacyFormatPolicy(this.editingPolicy)
        ? `Replace with steps: ${this.editingPolicy.name}`
        : `Edit policy: ${this.editingPolicy.name}`
      : 'New message policy';
    return html`
      <sl-drawer
        label=${formTitle}
        ?open=${this.formOpen}
        style="--size: 46rem;"
        data-policy-form-drawer
        @sl-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.formOpen = false;
        }}
      >
        ${this.formOpen
          ? html`
              <scion-message-policy-form
                .projectId=${this.projectId}
                .policy=${this.editingPolicy}
                .coverage=${this.coverage}
                .chainCapabilities=${this.effectiveCapabilities}
                .agents=${this.agents}
                .systemOneEnabled=${this.systemOneEnabled}
                @policy-saved=${(e: CustomEvent<{ policy: MessagePolicy }>) => {
                  this.formOpen = false;
                  this.editingPolicy = null;
                  if (this.detailPolicy?.id === e.detail.policy.id) {
                    this.detailPolicy = e.detail.policy;
                  }
                  this.notifyMutated();
                  void this.loadPolicies();
                }}
                @policy-reloaded=${(e: CustomEvent<{ policy: MessagePolicy }>) => {
                  this.editingPolicy = e.detail.policy;
                  this.chainCapabilities = extractChainAuthoringCapabilities(e.detail.policy);
                  void this.loadPolicies();
                }}
                @form-cancel=${() => {
                  this.formOpen = false;
                }}
                @test-inline-policy=${(e: CustomEvent<{ spec: MessagePolicyInlineSpec }>) => {
                  this.openTestForInlineSpec(e.detail.spec);
                }}
              ></scion-message-policy-form>
            `
          : nothing}
      </sl-drawer>
    `;
  }

  private renderTestDrawer() {
    return html`
      <sl-drawer
        label=${this.testPolicy
          ? `Synthetic test: ${this.testPolicy.name}`
          : 'Synthetic test: Draft policy'}
        ?open=${this.testOpen}
        style="--size: 42rem;"
        data-policy-test-drawer
        @sl-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.testOpen = false;
        }}
      >
        ${this.testOpen
          ? html`
              <scion-message-policy-test-panel
                .projectId=${this.projectId}
                .policy=${this.testPolicy}
                .inlineSpec=${this.testInlineSpec}
                .chainCapabilities=${this.effectiveCapabilities}
                .systemOneEnabled=${this.systemOneEnabled}
              ></scion-message-policy-test-panel>
            `
          : nothing}
      </sl-drawer>
    `;
  }

  private renderConfirmDialog() {
    const act = this.confirmAction;
    if (!this.canManage) return nothing;

    let title = 'Confirm action';
    let description = '';
    let confirmLabel = 'Confirm';
    let confirmVariant: 'primary' | 'warning' | 'danger' = 'primary';

    if (act) {
      if (act.kind === 'mode') {
        const toEnforce = act.nextMode === 'enforce';
        title = toEnforce
          ? `Switch "${act.policy.name}" to ENFORCE?`
          : `Switch "${act.policy.name}" to shadow?`;
        description = toEnforce
          ? 'Matching agent sends will be REJECTED (HTTP 422) before they are stored or delivered. Senders will see the reject reason.'
          : 'Matching agent sends will be recorded in shadow mode only and will not be rejected.';
        confirmLabel = toEnforce ? 'Switch to enforce' : 'Switch to shadow';
        confirmVariant = toEnforce ? 'danger' : 'warning';
      } else if (act.kind === 'enable') {
        title = act.nextEnabled ? `Enable "${act.policy.name}"?` : `Disable "${act.policy.name}"?`;
        description = act.nextEnabled
          ? 'This policy will resume evaluating matching agent sends.'
          : 'Disabling stops evaluation for this policy immediately.';
        confirmLabel = act.nextEnabled ? 'Enable policy' : 'Disable policy';
        confirmVariant = act.nextEnabled ? 'primary' : 'warning';
      } else {
        title = `Delete "${act.policy.name}"?`;
        description =
          'This permanently deletes the policy. Past policy outcomes are retained until retention trims them.';
        confirmLabel = 'Delete policy';
        confirmVariant = 'danger';
      }
    }

    return html`
      <sl-dialog
        label=${title}
        ?open=${Boolean(act)}
        data-policy-confirm-dialog
        data-confirm-kind=${act?.kind ?? ''}
        @sl-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          if (!this.confirmBusy) {
            this.confirmAction = null;
            this.confirmError = null;
            this.confirmConflict = null;
          }
        }}
      >
        <div class="confirm-body">
          <p data-confirm-description>${description}</p>
          ${this.confirmConflict
            ? html`
                <sl-alert variant="warning" open data-confirm-revision-conflict>
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  <div>
                    <strong>Changed elsewhere — reload and re-apply.</strong>
                    <div>${this.confirmConflict.message}</div>
                  </div>
                  <sl-button
                    size="small"
                    variant="warning"
                    style="margin-top: 0.5rem;"
                    data-confirm-reload
                    @click=${() => void this.handleConfirmConflictReload()}
                  >
                    <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
                    Reload policies
                  </sl-button>
                </sl-alert>
              `
            : nothing}
          ${this.confirmError
            ? html`
                <sl-alert variant="danger" open data-confirm-error>
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  ${this.confirmError}
                </sl-alert>
              `
            : nothing}
        </div>
        <div slot="footer" class="dialog-footer-actions">
          <sl-button
            size="small"
            variant="default"
            ?disabled=${this.confirmBusy}
            data-confirm-cancel
            @click=${() => {
              this.confirmAction = null;
              this.confirmError = null;
              this.confirmConflict = null;
            }}
          >
            Cancel
          </sl-button>
          <sl-button
            size="small"
            variant=${confirmVariant}
            ?loading=${this.confirmBusy}
            data-confirm-submit
            @click=${() => void this.executeConfirmAction()}
          >
            ${confirmLabel}
          </sl-button>
        </div>
      </sl-dialog>
    `;
  }

  override render() {
    void this._zone;

    if (this.forbidden) {
      return html`
        <div class="forbidden-state" role="alert" data-policies-forbidden>
          <sl-icon name="shield-x"></sl-icon>
          <h3>Access Denied</h3>
          <p>
            You do not have permission to view message policies for this project (<code
              >project.read_message_policies</code
            >
            required).
          </p>
        </div>
      `;
    }

    const hasFilters = Boolean(this.modeFilter || this.enabledFilter);

    return html`
      ${this.renderCoverageBanner()}

      <div class="toolbar">
        <div class="filters">
          <sl-select
            label="Mode"
            size="small"
            value=${this.modeFilter}
            data-filter-mode
            @sl-change=${(e: Event) => {
              const target = e.target as HTMLSelectElement;
              this.handleFilterChange('mode', target.value);
            }}
          >
            <sl-option value="">All modes</sl-option>
            <sl-option value="shadow">Shadow</sl-option>
            <sl-option value="enforce">Enforce</sl-option>
          </sl-select>

          <sl-select
            label="Enabled"
            size="small"
            value=${this.enabledFilter}
            data-filter-enabled
            @sl-change=${(e: Event) => {
              const target = e.target as HTMLSelectElement;
              this.handleFilterChange('enabled', target.value);
            }}
          >
            <sl-option value="">All</sl-option>
            <sl-option value="true">Enabled</sl-option>
            <sl-option value="false">Disabled</sl-option>
          </sl-select>
        </div>

        ${this.canManage
          ? this.canAuthorPolicies
            ? html`
                <sl-button
                  size="small"
                  variant="primary"
                  data-new-policy-btn
                  @click=${() => this.openCreateForm()}
                >
                  <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                  New policy
                </sl-button>
              `
            : nothing
          : html`
              <div class="readonly-banner" data-readonly-indicator>
                <sl-icon name="eye"></sl-icon>
                <span>Read-only access</span>
              </div>
            `}
      </div>

      ${!this.loading && !this.error && this.canManage && !this.canAuthorPolicies
        ? html`
            <div class="alert-wrap" data-authoring-unavailable-banner>
              <sl-alert variant="warning" open>
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                <div>
                  <strong>Policy authoring is unavailable on this hub.</strong>
                  <div>
                    Policy authoring is disabled or not advertised by this hub. Existing policies
                    remain readable and can still be disabled or deleted.
                  </div>
                </div>
              </sl-alert>
            </div>
          `
        : nothing}
      ${this.error
        ? html`
            <div class="alert-wrap" data-policies-error>
              <sl-alert variant="danger" open>
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                <div>${this.error}</div>
                <sl-button
                  size="small"
                  style="margin-top: 0.5rem;"
                  @click=${() => this.loadPolicies()}
                >
                  <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
                  Retry
                </sl-button>
              </sl-alert>
            </div>
          `
        : nothing}
      ${this.loading
        ? html`
            <div class="loading-state">
              <sl-spinner></sl-spinner>
              <p>Loading message policies...</p>
            </div>
          `
        : !this.error && this.policies.length === 0
          ? html`
              <div class="empty-state" data-policies-empty>
                <sl-icon name="shield-check"></sl-icon>
                <h3>
                  ${hasFilters ? 'No matching message policies' : 'No message policies configured'}
                </h3>
                <p>
                  ${hasFilters
                    ? 'Try clearing or adjusting the mode and enabled filters.'
                    : 'Message policies evaluate outbound agent sends on covered surfaces before they are stored or delivered.'}
                </p>
                ${!hasFilters && this.canManage && this.canAuthorPolicies
                  ? html`
                      <sl-button
                        size="small"
                        variant="primary"
                        style="margin-top: 1rem;"
                        data-empty-new-policy-btn
                        @click=${() => this.openCreateForm()}
                      >
                        <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                        Create first policy
                      </sl-button>
                    `
                  : nothing}
              </div>
            `
          : !this.error
            ? html`
                <div class="table-wrap">
                  <table data-policies-table>
                    <thead>
                      <tr>
                        <th>Name</th>
                        <th>Mode</th>
                        <th>Enabled</th>
                        <th>Surfaces</th>
                        ${this.systemOneEnabled
                          ? html`<th data-col-engines>Rule engines</th>`
                          : nothing}
                        <th>Rev</th>
                        <th>Updated</th>
                        ${this.canManage ? html`<th>Actions</th>` : nothing}
                      </tr>
                    </thead>
                    <tbody>
                      ${this.policies.map(
                        (p) => html`
                          <tr data-policy-row=${p.id}>
                            <td>
                              <button
                                type="button"
                                class="policy-name-btn"
                                data-policy-name=${p.name}
                                @click=${() => void this.openDetail(p)}
                              >
                                ${p.name}
                              </button>
                              ${isLegacyFormatPolicy(p)
                                ? html`<sl-badge
                                    variant="warning"
                                    data-legacy-format-badge
                                    style="margin-left: 0.375rem;"
                                    >legacy format</sl-badge
                                  >`
                                : nothing}
                              ${p.description
                                ? html`<div class="policy-desc">${p.description}</div>`
                                : nothing}
                            </td>
                            <td>
                              <sl-badge variant=${p.mode === 'enforce' ? 'danger' : 'neutral'}>
                                ${p.mode}
                              </sl-badge>
                            </td>
                            <td>
                              <sl-badge variant=${p.enabled ? 'success' : 'neutral'}>
                                ${p.enabled ? 'on' : 'off'}
                              </sl-badge>
                            </td>
                            <td>
                              <div class="chip-row">
                                ${(p.scope?.surfaces ?? []).map(
                                  (s) => html`<span class="chip">${formatSurfaceLabel(s)}</span>`
                                )}
                              </div>
                            </td>
                            ${this.systemOneEnabled
                              ? html`
                                  <td data-cell-engines>
                                    <div class="badge-row">
                                      <sl-badge variant="primary">CEL</sl-badge>
                                      ${hasSystemOneRule(p)
                                        ? html`<sl-badge variant="warning" data-system-one-badge
                                            >System One</sl-badge
                                          >`
                                        : nothing}
                                    </div>
                                  </td>
                                `
                              : nothing}
                            <td class="mono">${p.revision}</td>
                            <td class="muted" title=${formatInstantWithZone(p.updated_at)}>
                              ${formatRelativeTime(p.updated_at)}
                            </td>
                            ${this.canManage
                              ? html`
                                  <td class="row-actions-cell">
                                    <div class="row-actions-group">
                                      ${isLegacyFormatPolicy(p)
                                        ? this.canAuthorPolicies
                                          ? html`
                                              <sl-icon-button
                                                name="arrow-clockwise"
                                                label=${`Replace ${p.name} with steps`}
                                                data-policy-replace-steps=${p.id}
                                                @click=${() => this.openEditForm(p)}
                                              ></sl-icon-button>
                                            `
                                          : nothing
                                        : this.canAuthorPolicies
                                          ? html`
                                              <sl-icon-button
                                                name="pencil"
                                                label=${`Edit ${p.name}`}
                                                data-policy-edit=${p.id}
                                                @click=${() => this.openEditForm(p)}
                                              ></sl-icon-button>
                                            `
                                          : nothing}
                                      <sl-icon-button
                                        name="play-circle"
                                        label=${`Test ${p.name}`}
                                        data-policy-test=${p.id}
                                        @click=${() => this.openTestForPolicy(p)}
                                      ></sl-icon-button>
                                      ${this.canSwitchModeForPolicy(p)
                                        ? html`
                                            <sl-icon-button
                                              name="arrow-left-right"
                                              label=${p.mode === 'enforce'
                                                ? `Switch ${p.name} to shadow`
                                                : `Switch ${p.name} to enforce`}
                                              data-policy-mode-toggle=${p.id}
                                              @click=${() => this.requestModeSwitch(p)}
                                            ></sl-icon-button>
                                          `
                                        : nothing}
                                      <sl-icon-button
                                        name=${p.enabled ? 'pause-circle' : 'play-circle'}
                                        label=${p.enabled
                                          ? `Disable ${p.name}`
                                          : `Enable ${p.name}`}
                                        data-policy-enable-toggle=${p.id}
                                        @click=${() => this.requestEnableToggle(p)}
                                      ></sl-icon-button>
                                      <sl-icon-button
                                        name="trash"
                                        label=${`Delete ${p.name}`}
                                        data-policy-delete=${p.id}
                                        @click=${() => this.requestDelete(p)}
                                      ></sl-icon-button>
                                    </div>
                                  </td>
                                `
                              : nothing}
                          </tr>
                        `
                      )}
                    </tbody>
                  </table>
                </div>

                <div class="pagination" data-policies-pagination>
                  <span>
                    Showing ${this.policies.length} of ${this.totalCount}
                    ${this.totalCount === 1 ? 'policy' : 'policies'}
                  </span>
                  <div class="pagination-controls">
                    <sl-button
                      size="small"
                      ?disabled=${this.pageIndex === 0}
                      data-prev-page
                      @click=${() => this.handlePrevPage()}
                    >
                      <sl-icon slot="prefix" name="chevron-left"></sl-icon>
                      Previous
                    </sl-button>
                    <sl-button
                      size="small"
                      ?disabled=${!this.nextCursor}
                      data-next-page
                      @click=${() => this.handleNextPage()}
                    >
                      Next
                      <sl-icon slot="suffix" name="chevron-right"></sl-icon>
                    </sl-button>
                  </div>
                </div>
              `
            : nothing}
      ${this.renderDetailDrawer()} ${this.renderFormDrawer()} ${this.renderTestDrawer()}
      ${this.renderConfirmDialog()}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-message-policy-list': ScionMessagePolicyList;
  }
}
