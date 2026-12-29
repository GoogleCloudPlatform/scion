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
 * Profile Token Budgets page ("My Budgets").
 *
 * Fetches GET /api/v1/me/usage/budgets and displays the signed-in user's
 * personal (user) and per-project (user_project) raw-token budgets.
 * Gated behind tokenomics.token_budgets (and tokenomics.usage_ledger).
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, state } from 'lit/decorators.js';

import { apiFetch, extractApiError } from '../../client/api.js';
import type { ScopedUsageResponse } from '../../shared/types.js';
import {
  BudgetForegroundPoller,
  computeContextPacingSummary,
  isQuotaBudget,
  type QuotaContributionRevision,
  type UsageBudgetEntry,
  type UsageBudgetsResponse,
} from '../../shared/usage-budgets.js';
import {
  FEATURE_FLAGS_CHANGED_EVENT,
  operationalQuotasEnabled,
  tokenBudgetsEnabled,
  tokenomicsPricingEnabled,
  usageLedgerEnabled,
} from '../../utils/feature-flags.js';
import { formatNumber } from '../../utils/format-number.js';
import {
  formatCompactUsageToken,
  formatUsageCostDisplay,
  formatUsageCostWindowLabel,
  formatUsageWindowLabel,
  hasUsageCostFields,
  isMeasurementPartial,
  summableUnknownEvents,
} from '../../utils/usage-format.js';
import '../shared/measurement-status-badge.js';
import '../shared/token-budgets-panel.js';

@customElement('scion-page-profile-budgets')
export class ScionPageProfileBudgets extends LitElement {
  @state()
  private enabled = tokenBudgetsEnabled();

  @state()
  private usageLedgerOn = usageLedgerEnabled();

  @state()
  private pricingOn = tokenomicsPricingEnabled();

  @state()
  private operationalQuotasOn = operationalQuotasEnabled();

  @state()
  private loading = false;

  @state()
  private error: string | null = null;

  @state()
  private budgets: UsageBudgetEntry[] = [];

  @state()
  private myUsage: ScopedUsageResponse | null = null;

  @state()
  private projects: Array<{ id: string; name: string }> = [];

  @state()
  private contextProjectId = '';

  private readonly poller = new BudgetForegroundPoller({
    onRefresh: () => this.loadBudgets(true),
    getNextWindowEndMs: () => this.getEarliestWindowEndMs(),
  });

  private boundOnFeatureFlagsChanged = (): void => {
    const next = tokenBudgetsEnabled();
    const nextUsage = usageLedgerEnabled();
    const nextPricing = tokenomicsPricingEnabled();
    const nextQuotas = operationalQuotasEnabled();
    if (next !== this.enabled) {
      this.enabled = next;
      if (next) {
        void this.loadBudgets();
        this.poller.start();
      } else {
        this.poller.stop();
        this.budgets = [];
        this.error = null;
      }
    }
    if (nextQuotas !== this.operationalQuotasOn) {
      this.operationalQuotasOn = nextQuotas;
      if (this.enabled) {
        void this.loadBudgets();
        if (nextQuotas && this.projects.length === 0) {
          void this.loadProjects();
        }
      }
    }
    if (nextUsage !== this.usageLedgerOn || nextPricing !== this.pricingOn) {
      this.usageLedgerOn = nextUsage;
      this.pricingOn = nextPricing;
      if (nextUsage && nextPricing) {
        void this.loadMyUsage();
      } else {
        this.myUsage = null;
      }
    }
  };

  static override styles = css`
    :host {
      display: block;
    }

    .page-header {
      margin-bottom: 1.5rem;
    }

    .page-header h1 {
      font-size: 1.5rem;
      font-weight: 700;
      color: var(--scion-text);
      margin: 0 0 0.25rem 0;
    }

    .page-header p {
      margin: 0;
      font-size: 0.875rem;
      color: var(--scion-text-muted);
    }

    .sections {
      display: flex;
      flex-direction: column;
      gap: 1.25rem;
    }

    .usage-summary-card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      padding: 1.25rem;
    }

    .usage-summary-header {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      margin-bottom: 1rem;
    }

    .usage-summary-header h2 {
      margin: 0;
      font-size: 1rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .usage-stats {
      display: grid;
      grid-template-columns: repeat(auto-fill, minmax(180px, 1fr));
      gap: 1rem;
    }

    .usage-stat {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .usage-stat-label {
      font-size: 0.75rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.04em;
      color: var(--scion-text-muted);
    }

    .usage-stat-value {
      font-size: 1.125rem;
      font-weight: 600;
      color: var(--scion-text);
      font-variant-numeric: tabular-nums;
    }

    .usage-stat-detail {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      line-height: 1.3;
    }

    .context-toolbar {
      display: flex;
      flex-wrap: wrap;
      align-items: flex-end;
      justify-content: space-between;
      gap: 0.75rem 1rem;
      margin-bottom: 1rem;
    }

    .context-select {
      min-width: 220px;
      max-width: 340px;
      flex: 1;
    }

    .pacing-banner {
      background: var(--scion-surface);
      border: 1px solid var(--sl-color-primary-200);
      border-left: 4px solid var(--sl-color-primary-500);
      border-radius: var(--scion-radius-lg);
      padding: 0.875rem 1.125rem;
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .pacing-banner-line {
      font-size: 0.9375rem;
      font-weight: 600;
      color: var(--scion-text);
      font-variant-numeric: tabular-nums;
    }

    .pacing-banner-caption {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    @media (max-width: 480px) {
      .context-toolbar {
        flex-direction: column;
        align-items: stretch;
      }

      .context-select {
        max-width: none;
      }
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    this.enabled = tokenBudgetsEnabled();
    this.usageLedgerOn = usageLedgerEnabled();
    this.pricingOn = tokenomicsPricingEnabled();
    this.operationalQuotasOn = operationalQuotasEnabled();
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
    if (this.enabled) {
      void this.loadBudgets();
      this.poller.start();
    }
    if (this.enabled && this.operationalQuotasOn) {
      void this.loadProjects();
    }
    if (this.usageLedgerOn && this.pricingOn) {
      void this.loadMyUsage();
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.poller.stop();
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
  }

  private getEarliestWindowEndMs(): number | null {
    let earliest: number | null = null;
    for (const b of this.budgets) {
      const ms = Date.parse(b.window_end_utc);
      if (!Number.isNaN(ms) && (earliest === null || ms < earliest)) {
        earliest = ms;
      }
    }
    return earliest;
  }

  private async loadProjects(): Promise<void> {
    try {
      const res = await apiFetch('/api/v1/projects', { suppressAccessDeniedToast: true });
      if (!this.isConnected || !res.ok) return;
      const data = (await res.json()) as {
        projects?: Array<{ id: string; name: string }>;
        items?: Array<{ id: string; name: string }>;
      };
      this.projects = data.projects ?? data.items ?? [];
    } catch {
      // Optional context picker; ignore transient list errors.
    }
  }

  private async loadBudgets(silent = false): Promise<void> {
    if (!this.enabled) return;
    if (!silent) {
      this.loading = true;
      this.error = null;
    }

    try {
      const params = new URLSearchParams();
      if (this.contextProjectId) {
        params.set('context_project_id', this.contextProjectId);
      }
      const query = params.toString();
      const res = await apiFetch(`/api/v1/me/usage/budgets${query ? `?${query}` : ''}`);
      if (!this.isConnected || !this.enabled) return;
      if (!res.ok) {
        throw new Error(await extractApiError(res, `HTTP ${res.status}`));
      }
      const data = (await res.json()) as UsageBudgetsResponse;
      this.budgets = data.budgets ?? [];
      this.poller.updateWindows();
    } catch (err) {
      if (!this.isConnected) return;
      if (!silent) {
        this.error = err instanceof Error ? err.message : 'Failed to load token budgets';
      }
    } finally {
      if (this.isConnected && !silent) {
        this.loading = false;
      }
    }
  }

  private readonly handleExplainBudget = async (
    budget: UsageBudgetEntry
  ): Promise<QuotaContributionRevision[] | undefined> => {
    const params = new URLSearchParams({ explain_limit: budget.limit_name });
    if (this.contextProjectId) {
      params.set('context_project_id', this.contextProjectId);
    }
    if (budget.project_scope_id) {
      params.set('explain_project_id', budget.project_scope_id);
    }
    const res = await apiFetch(`/api/v1/me/usage/budgets?${params.toString()}`);
    if (!res.ok) {
      throw new Error(await extractApiError(res, `HTTP ${res.status}`));
    }
    const data = (await res.json()) as UsageBudgetsResponse;
    const matched = (data.budgets ?? []).find(
      (b) =>
        b.limit_name === budget.limit_name &&
        b.scope_kind === budget.scope_kind &&
        b.scope_id === budget.scope_id &&
        (b.project_scope_id || '') === (budget.project_scope_id || '')
    );
    const contributions = matched?.contributions ?? [];
    if (this.isConnected) {
      this.budgets = this.budgets.map((b) =>
        b.limit_name === budget.limit_name &&
        b.scope_kind === budget.scope_kind &&
        b.scope_id === budget.scope_id &&
        (b.project_scope_id || '') === (budget.project_scope_id || '')
          ? { ...b, contributions }
          : b
      );
    }
    return contributions;
  };

  private async loadMyUsage(): Promise<void> {
    if (!this.usageLedgerOn || !this.pricingOn) return;
    try {
      const res = await apiFetch('/api/v1/me/usage', { suppressAccessDeniedToast: true });
      if (!this.isConnected || !this.usageLedgerOn || !this.pricingOn) return;
      if (!res.ok) {
        this.myUsage = null;
        return;
      }
      this.myUsage = (await res.json()) as ScopedUsageResponse;
    } catch {
      if (this.isConnected) {
        this.myUsage = null;
      }
    }
  }

  private renderUsageSummaryCard(): TemplateResult | typeof nothing {
    if (!this.usageLedgerOn || !this.pricingOn || !this.myUsage) return nothing;
    if (!hasUsageCostFields(this.myUsage)) return nothing;
    const u = this.myUsage;
    const costDisplay = formatUsageCostDisplay(u, { saturated: Boolean(u.tokens.saturated) });
    if (!costDisplay) return nothing;
    const partialTokens =
      summableUnknownEvents(u.tokens, u.null_token_events) > 0 ||
      isMeasurementPartial({
        status: u.measurement_status,
        unmeasuredAgents: u.unmeasured_agents,
        staleAgents: u.stale_agents,
      });

    return html`
      <div class="usage-summary-card" data-testid="profile-usage-cost-card">
        <div class="usage-summary-header">
          <h2>My Usage &amp; Estimated Cost</h2>
          <scion-measurement-status-badge
            .status=${u.measurement_status}
            .unmeasuredAgents=${u.unmeasured_agents}
            .staleAgents=${u.stale_agents}
          ></scion-measurement-status-badge>
        </div>
        <div class="usage-stats">
          <div class="usage-stat">
            <span class="usage-stat-label">${formatUsageWindowLabel(u.window)}</span>
            <span class="usage-stat-value" data-testid="profile-usage-tokens">
              ${formatCompactUsageToken(
                u.tokens.summable_tokens,
                partialTokens,
                Boolean(u.tokens.saturated)
              )}
            </span>
          </div>
          <div class="usage-stat">
            <span class="usage-stat-label">Calls</span>
            <span class="usage-stat-value" data-testid="profile-usage-calls">
              ${formatNumber(u.calls)}
            </span>
          </div>
          <div class="usage-stat">
            <span class="usage-stat-label">${formatUsageCostWindowLabel(u.window)}</span>
            <span class="usage-stat-value" data-testid="profile-usage-est-cost">
              ${costDisplay.value}
            </span>
            ${costDisplay.detail
              ? html`<span class="usage-stat-detail" data-testid="profile-usage-est-cost-detail">
                  ${costDisplay.detail}
                </span>`
              : nothing}
          </div>
        </div>
      </div>
    `;
  }

  override render(): TemplateResult | typeof nothing {
    const usageCard = this.renderUsageSummaryCard();
    if (!this.enabled) {
      return html`
        <div class="sections">
          ${usageCard}
          <div
            data-testid="profile-budgets-disabled"
            style="padding: 2rem; text-align: center; color: var(--scion-text-muted); font-size: 0.875rem;"
          >
            Token budgets are not enabled on this hub.
          </div>
        </div>
      `;
    }

    const userBudgets = this.budgets.filter((b) => b.scope_kind === 'user');
    const userProjectBudgets = this.budgets.filter((b) => b.scope_kind === 'user_project');
    const sharedProjectBudgets = this.budgets.filter((b) => b.scope_kind === 'project');
    // Deduplicate applicable shared team pools by (limit_name, scope_id, project_scope_id).
    const seenGroupKeys = new Set<string>();
    const sharedTeamBudgets = this.budgets.filter((b) => {
      if (b.scope_kind !== 'group') return false;
      const key = `${b.limit_name}:${b.scope_id}:${b.project_scope_id || ''}`;
      if (seenGroupKeys.has(key)) return false;
      seenGroupKeys.add(key);
      return true;
    });

    const selectedProjectName =
      this.projects.find((p) => p.id === this.contextProjectId)?.name || undefined;

    const personalWeeklyQuota = userBudgets.find(
      (b) => isQuotaBudget(b) && b.limit_name === 'llm_units_per_user_week'
    );
    const pacingSummary =
      this.operationalQuotasOn && personalWeeklyQuota
        ? computeContextPacingSummary(personalWeeklyQuota, this.budgets, {
            contextProjectName: selectedProjectName,
          })
        : null;

    const pageTitle =
      this.operationalQuotasOn || this.pricingOn ? 'My Quotas & Budgets' : 'My Token Budgets';
    const pageSubtitle =
      this.operationalQuotasOn && this.pricingOn
        ? 'Current UTC weekly operational quotas and daily/monthly token and estimated USD budgets.'
        : this.operationalQuotasOn
          ? 'Current UTC weekly operational quotas and daily/monthly raw-token budgets.'
          : this.pricingOn
            ? 'Current UTC day and month raw-token and estimated USD usage against your personal and per-project caps.'
            : 'Current UTC day and month raw-token usage against your personal and per-project caps.';

    return html`
      <div class="page-header" data-testid="profile-budgets-page">
        <h1>${pageTitle}</h1>
        <p>${pageSubtitle}</p>
      </div>

      ${this.operationalQuotasOn
        ? html`
            <div class="context-toolbar" data-testid="profile-context-toolbar">
              <sl-select
                class="context-select"
                label="Project context"
                value=${this.contextProjectId}
                data-testid="profile-context-project-select"
                @sl-change=${(e: Event) => {
                  this.contextProjectId = (e.target as HTMLSelectElement).value;
                  void this.loadBudgets();
                }}
              >
                <sl-option value="">All projects (personal only)</sl-option>
                ${this.projects.map((p) => html`<sl-option value=${p.id}>${p.name}</sl-option>`)}
              </sl-select>
            </div>
          `
        : nothing}

      <div class="sections">
        ${pacingSummary
          ? html`
              <div class="pacing-banner" role="status" data-testid="profile-context-pacing-banner">
                <span class="pacing-banner-line" data-testid="profile-pacing-summary-line">
                  ${pacingSummary.summaryLine}
                </span>
                ${pacingSummary.tightestCaption
                  ? html`<span
                      class="pacing-banner-caption"
                      data-testid="profile-pacing-tightest-caption"
                    >
                      ${pacingSummary.tightestCaption}
                    </span>`
                  : nothing}
              </div>
            `
          : nothing}
        ${usageCard}
        <scion-token-budgets-panel
          heading=${this.operationalQuotasOn
            ? 'Personal Quotas & Budgets (All Projects)'
            : 'Personal Budgets (All Projects)'}
          emptyMessage=${this.operationalQuotasOn
            ? 'No personal quotas or token budgets configured.'
            : 'No personal token budgets configured.'}
          .budgets=${userBudgets}
          .explainBudget=${this.operationalQuotasOn ? this.handleExplainBudget : undefined}
          ?loading=${this.loading}
          .error=${this.error}
          @budgets-refresh=${() => this.loadBudgets()}
        ></scion-token-budgets-panel>

        ${!this.loading && !this.error && userProjectBudgets.length > 0
          ? html`
              <scion-token-budgets-panel
                heading="Per-Project Personal Budgets"
                emptyMessage="No per-project token budgets apply."
                .budgets=${userProjectBudgets}
                .explainBudget=${this.operationalQuotasOn ? this.handleExplainBudget : undefined}
                showProjectScope
                @budgets-refresh=${() => this.loadBudgets()}
              ></scion-token-budgets-panel>
            `
          : nothing}
        ${!this.loading && !this.error && sharedProjectBudgets.length > 0
          ? html`
              <scion-token-budgets-panel
                heading=${selectedProjectName
                  ? `Shared Project Pool — ${selectedProjectName}`
                  : 'Shared Project Pool'}
                emptyMessage="No shared project pool budgets apply."
                .budgets=${sharedProjectBudgets}
                .explainBudget=${this.operationalQuotasOn ? this.handleExplainBudget : undefined}
                @budgets-refresh=${() => this.loadBudgets()}
              ></scion-token-budgets-panel>
            `
          : nothing}
        ${!this.loading && !this.error && sharedTeamBudgets.length > 0
          ? html`
              <scion-token-budgets-panel
                heading="Applicable Shared Team Pools"
                emptyMessage="No shared team pool budgets apply."
                .budgets=${sharedTeamBudgets}
                .explainBudget=${this.operationalQuotasOn ? this.handleExplainBudget : undefined}
                nonAdditive
                showProjectScope
                @budgets-refresh=${() => this.loadBudgets()}
              ></scion-token-budgets-panel>
            `
          : nothing}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-profile-budgets': ScionPageProfileBudgets;
  }
}
