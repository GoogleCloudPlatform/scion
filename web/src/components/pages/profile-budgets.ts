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
import type { UsageBudgetEntry, UsageBudgetsResponse } from '../../shared/usage-budgets.js';
import {
  FEATURE_FLAGS_CHANGED_EVENT,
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
  private loading = false;

  @state()
  private error: string | null = null;

  @state()
  private budgets: UsageBudgetEntry[] = [];

  @state()
  private myUsage: ScopedUsageResponse | null = null;

  private boundOnFeatureFlagsChanged = (): void => {
    const next = tokenBudgetsEnabled();
    const nextUsage = usageLedgerEnabled();
    const nextPricing = tokenomicsPricingEnabled();
    if (next !== this.enabled) {
      this.enabled = next;
      if (next) {
        void this.loadBudgets();
      } else {
        this.budgets = [];
        this.error = null;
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
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    this.enabled = tokenBudgetsEnabled();
    this.usageLedgerOn = usageLedgerEnabled();
    this.pricingOn = tokenomicsPricingEnabled();
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
    if (this.enabled) {
      void this.loadBudgets();
    }
    if (this.usageLedgerOn && this.pricingOn) {
      void this.loadMyUsage();
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
  }

  private async loadBudgets(): Promise<void> {
    if (!this.enabled) return;
    this.loading = true;
    this.error = null;

    try {
      const res = await apiFetch('/api/v1/me/usage/budgets');
      if (!this.isConnected || !this.enabled) return;
      if (!res.ok) {
        throw new Error(await extractApiError(res, `HTTP ${res.status}`));
      }
      const data = (await res.json()) as UsageBudgetsResponse;
      this.budgets = data.budgets ?? [];
    } catch (err) {
      if (!this.isConnected) return;
      this.error = err instanceof Error ? err.message : 'Failed to load token budgets';
    } finally {
      if (this.isConnected) {
        this.loading = false;
      }
    }
  }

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

    return html`
      <div class="page-header" data-testid="profile-budgets-page">
        <h1>My Token Budgets</h1>
        <p>Current UTC day and month raw-token usage against your personal and per-project caps.</p>
      </div>

      <div class="sections">
        ${usageCard}
        <scion-token-budgets-panel
          heading="Personal Budgets (All Projects)"
          emptyMessage="No personal token budgets configured."
          .budgets=${userBudgets}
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
