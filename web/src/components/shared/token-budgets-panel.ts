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
 * Shared Token Budgets status panel component.
 *
 * Renders active raw-token budgets (project, user, user_project, or pooled
 * group), including state badges (ok / warn / exhausted), consumed vs cap,
 * UTC window end, breach action, active override status, optional override
 * controls (with state_version / If-Match CAS and 412/428 handling),
 * non-additive pool notices, and per-member breakdowns for group admins.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch, extractApiError } from '../../client/api.js';
import {
  BUDGET_UNIT_QUOTA_MILLIS,
  BUDGET_UNIT_USD_MICROS,
  budgetStateDisplay,
  budgetUsagePercent,
  computeWeeklyQuotaPacing,
  formatBudgetAmount,
  formatBudgetCoverageDetail,
  formatBudgetExact,
  formatInterventionReason,
  formatLimitDisplayName,
  formatNotifiedThresholds,
  formatQuotaMillisToUnits,
  formatTokenAmount,
  formatTokenExact,
  formatUtcTimestamp,
  getCollectionStatus,
  interventionStatusDisplay,
  isBudgetCanBlock,
  isBudgetUnmeasuredDenyActive,
  isOverrideActive,
  isQuotaBudget,
  isUsdBudget,
  tokenActionBadgeVariant,
  tokenActionConsequence,
  tokenActionLabel,
  type GroupBudgetItem,
  type GroupBudgetMemberView,
  type QuotaContributionRevision,
  type QuotaInterventionView,
  type UsageBudgetEntry,
} from '../../shared/usage-budgets.js';
import {
  FEATURE_FLAGS_CHANGED_EVENT,
  operationalQuotasEnabled,
  tokenomicsPricingEnabled,
} from '../../utils/feature-flags.js';
import { DisplayZoneController } from '../../utils/display-zone-controller.js';
import { formatNumber } from '../../utils/format-number.js';
import { formatInstantWithZone } from '../../utils/time.js';
import { formatUsdMicros, UNKNOWN_VALUE_DISPLAY } from '../../utils/usage-format.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from './dialog-keyboard.js';

export type BudgetListItem = UsageBudgetEntry | GroupBudgetItem;

function hasGroupFields(item: BudgetListItem): item is GroupBudgetItem {
  return 'non_additive' in item;
}

@customElement('scion-token-budgets-panel')
export class ScionTokenBudgetsPanel extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);
  readonly _zone = new DisplayZoneController(this);

  @property({ type: Array })
  budgets: BudgetListItem[] = [];

  @property({ type: Array })
  interventions: QuotaInterventionView[] = [];

  @property({ type: String })
  asOf = '';

  @property({ type: Boolean })
  loading = false;

  @property({ type: String })
  error: string | null = null;

  @property({ type: String })
  heading = 'Token Budgets';

  @property({ type: String })
  emptyMessage = 'No token budgets configured for this scope.';

  @property({ type: Boolean })
  nonAdditive = false;

  @property({ type: Boolean })
  canOverride = false;

  /**
   * Base path for overrides, e.g. `/api/v1/projects/${projectId}/usage/budgets`.
   * Calls `POST ${overrideEndpointBase}/${budget.id}:override`.
   */
  @property({ type: String })
  overrideEndpointBase = '';

  @property({ type: Boolean })
  showProjectScope = false;

  /**
   * Optional project unmeasured policy (`allow` | `deny`). When set to `deny`,
   * USD budgets with unpriced metered events display an active launch-block notice.
   */
  @property({ type: String })
  unmeasuredPolicy = '';

  /**
   * Optional callback invoked when a user expands the weighted breakdown on a
   * `quota_millis` budget row that does not already carry `contributions`.
   */
  @property({ attribute: false })
  explainBudget?: (budget: UsageBudgetEntry) => Promise<QuotaContributionRevision[] | undefined>;

  @state()
  private pricingEnabled = tokenomicsPricingEnabled();

  @state()
  private operationalQuotasOn = operationalQuotasEnabled();

  // --- Weighted breakdown expansion state ---
  @state()
  private expandedBreakdowns: Record<string, boolean> = {};

  @state()
  private breakdownLoading: Record<string, boolean> = {};

  @state()
  private breakdownErrors: Record<string, string | null> = {};

  @state()
  private breakdownContributions: Record<string, QuotaContributionRevision[]> = {};

  private readonly boundOnFeatureFlagsChanged = (): void => {
    const nextPricing = tokenomicsPricingEnabled();
    const nextQuotas = operationalQuotasEnabled();
    if (nextPricing !== this.pricingEnabled) {
      this.pricingEnabled = nextPricing;
    }
    if (nextQuotas !== this.operationalQuotasOn) {
      this.operationalQuotasOn = nextQuotas;
    }
  };

  override connectedCallback(): void {
    super.connectedCallback();
    this.pricingEnabled = tokenomicsPricingEnabled();
    this.operationalQuotasOn = operationalQuotasEnabled();
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
  }

  // --- Override dialog state ---
  @state()
  private overrideTarget: BudgetListItem | null = null;

  @state()
  private overrideUntilInput = '';

  @state()
  private overrideReason = '';

  @state()
  private overrideSaving = false;

  @state()
  private overrideError: string | null = null;

  @state()
  private overrideConflict = false;

  // --- Clear override state ---
  @state()
  private clearingBudgetId: string | null = null;

  @state()
  private inlineError: string | null = null;

  static override styles = css`
    ${keyboardSafeDialogStyles}

    :host {
      display: block;
    }

    .panel {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      padding: 1.25rem;
    }

    .panel-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      margin-bottom: 1rem;
      flex-wrap: wrap;
    }

    .panel-title-row {
      display: flex;
      align-items: center;
      gap: 0.5rem;
    }

    .panel-title-row h2,
    .panel-title-row h3 {
      margin: 0;
      font-size: 1rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .panel-title-row sl-icon {
      color: var(--scion-text-muted);
      font-size: 1.125rem;
    }

    .non-additive-notice {
      margin-bottom: 1rem;
    }

    .inline-error {
      margin-bottom: 1rem;
    }

    .loading-state {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      padding: 1.5rem 0;
      color: var(--scion-text-muted);
      font-size: 0.875rem;
    }

    .empty-state {
      padding: 1.5rem;
      text-align: center;
      color: var(--scion-text-muted);
      font-size: 0.875rem;
      background: var(--scion-bg-subtle);
      border-radius: var(--scion-radius);
    }

    .budget-list {
      display: flex;
      flex-direction: column;
      gap: 0.875rem;
    }

    .budget-card {
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      padding: 1rem;
    }

    .budget-top {
      display: flex;
      align-items: flex-start;
      justify-content: space-between;
      gap: 0.75rem;
      flex-wrap: wrap;
      margin-bottom: 0.625rem;
    }

    .budget-heading {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .budget-name-row {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
    }

    .budget-name {
      font-weight: 600;
      font-size: 0.9375rem;
      color: var(--scion-text);
    }

    .budget-sub {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      font-family: var(--scion-font-mono);
    }

    .budget-actions {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
    }

    .usage-row {
      display: flex;
      align-items: baseline;
      justify-content: space-between;
      gap: 0.75rem;
      flex-wrap: wrap;
      margin-bottom: 0.375rem;
      font-size: 0.875rem;
    }

    .usage-figures {
      font-variant-numeric: tabular-nums;
      color: var(--scion-text);
      font-weight: 500;
    }

    .usage-cap-muted {
      color: var(--scion-text-muted);
      font-weight: 400;
    }

    .usage-pct {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      font-variant-numeric: tabular-nums;
    }

    sl-progress-bar {
      --height: 0.5rem;
      margin-bottom: 0.625rem;
    }

    sl-progress-bar.state-warn {
      --indicator-color: var(--sl-color-warning-500);
    }

    sl-progress-bar.state-exhausted {
      --indicator-color: var(--sl-color-danger-500);
    }

    sl-progress-bar.state-ok {
      --indicator-color: var(--sl-color-success-500);
    }

    .budget-meta {
      display: flex;
      flex-wrap: wrap;
      gap: 0.5rem 1.25rem;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      align-items: center;
    }

    .meta-item {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
    }

    .meta-utc {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .pacing-row {
      display: flex;
      flex-wrap: wrap;
      align-items: baseline;
      justify-content: space-between;
      gap: 0.375rem 1rem;
      margin-bottom: 0.5rem;
      font-size: 0.8125rem;
      color: var(--scion-text);
      font-variant-numeric: tabular-nums;
    }

    .pacing-summary {
      font-weight: 500;
    }

    .pacing-next {
      color: var(--scion-text-muted);
    }

    .breakdown-section {
      margin-top: 0.75rem;
      padding-top: 0.625rem;
      border-top: 1px solid var(--scion-border);
    }

    .breakdown-toggle {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      background: transparent;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      padding: 0.3125rem 0.625rem;
      font-size: 0.8125rem;
      font-weight: 500;
      color: var(--scion-text);
      cursor: pointer;
    }

    .breakdown-toggle:hover {
      background: var(--scion-surface);
    }

    .breakdown-toggle:focus-visible {
      outline: 2px solid var(--sl-color-primary-500);
      outline-offset: 2px;
    }

    .breakdown-body {
      margin-top: 0.625rem;
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
    }

    .breakdown-mixed-note {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .breakdown-revision {
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-surface);
      padding: 0.625rem 0.75rem;
    }

    .breakdown-revision-header {
      display: flex;
      flex-wrap: wrap;
      align-items: baseline;
      justify-content: space-between;
      gap: 0.375rem 0.75rem;
      margin-bottom: 0.5rem;
      font-size: 0.8125rem;
    }

    .breakdown-revision-title {
      font-weight: 600;
      color: var(--scion-text);
    }

    .breakdown-revision-sub {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .breakdown-revision-subtotal {
      font-weight: 600;
      color: var(--scion-text);
      font-variant-numeric: tabular-nums;
    }

    .breakdown-table-wrap {
      overflow-x: auto;
    }

    .breakdown-table {
      width: 100%;
      border-collapse: collapse;
      font-size: 0.8125rem;
    }

    .breakdown-table th {
      text-align: left;
      padding: 0.25rem 0.5rem;
      color: var(--scion-text-muted);
      font-weight: 600;
      border-bottom: 1px solid var(--scion-border);
      white-space: nowrap;
    }

    .breakdown-table td {
      padding: 0.25rem 0.5rem;
      color: var(--scion-text);
      border-bottom: 1px solid var(--scion-border);
      font-variant-numeric: tabular-nums;
      white-space: nowrap;
    }

    .breakdown-table tr:last-child td {
      border-bottom: none;
    }

    .breakdown-table .num {
      text-align: right;
    }

    .breakdown-unknown {
      color: var(--scion-text-muted);
      font-style: italic;
    }

    .breakdown-status {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .breakdown-error {
      font-size: 0.8125rem;
      color: var(--sl-color-danger-700);
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
    }

    .override-banner {
      margin-top: 0.625rem;
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius);
      background: var(--sl-color-primary-50);
      border: 1px solid var(--sl-color-primary-200);
      color: var(--scion-text);
      font-size: 0.8125rem;
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      flex-wrap: wrap;
    }

    .coverage-banner {
      margin-top: 0.625rem;
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius);
      background: var(--sl-color-warning-50);
      border: 1px solid var(--sl-color-warning-200);
      color: var(--scion-text);
      font-size: 0.8125rem;
      display: flex;
      align-items: flex-start;
      gap: 0.5rem;
    }

    .coverage-banner sl-icon {
      color: var(--sl-color-warning-600);
      flex-shrink: 0;
      margin-top: 0.125rem;
    }

    .unmeasured-deny-banner {
      margin-top: 0.625rem;
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius);
      background: var(--sl-color-danger-50);
      border: 1px solid var(--sl-color-danger-200);
      color: var(--scion-text);
      font-size: 0.8125rem;
      display: flex;
      align-items: flex-start;
      gap: 0.5rem;
    }

    .unmeasured-deny-banner sl-icon {
      color: var(--sl-color-danger-600);
      flex-shrink: 0;
      margin-top: 0.125rem;
    }

    .collection-banner {
      margin-top: 0.625rem;
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius);
      background: var(--sl-color-neutral-50);
      border: 1px solid var(--sl-color-neutral-200);
      color: var(--scion-text);
      font-size: 0.8125rem;
      display: flex;
      align-items: flex-start;
      gap: 0.5rem;
    }

    .collection-banner sl-icon {
      color: var(--scion-text-muted);
      flex-shrink: 0;
      margin-top: 0.125rem;
    }

    .breakdown-revision-meta {
      display: flex;
      flex-wrap: wrap;
      gap: 0.375rem 0.875rem;
      margin-top: 0.5rem;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      font-variant-numeric: tabular-nums;
    }

    .action-consequence-note {
      margin-top: 0.5rem;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      line-height: 1.4;
    }

    .interventions-section {
      margin-bottom: 1rem;
      padding: 0.875rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
    }

    .interventions-header {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      margin-bottom: 0.625rem;
    }

    .interventions-header h4 {
      margin: 0;
      font-size: 0.875rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .interventions-header sl-icon {
      color: var(--sl-color-warning-600);
      font-size: 1rem;
      flex-shrink: 0;
    }

    .interventions-list {
      list-style: none;
      margin: 0;
      padding: 0;
      display: flex;
      flex-direction: column;
      gap: 0.625rem;
    }

    .intervention-card {
      padding: 0.75rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      min-width: 0;
      overflow-wrap: anywhere;
    }

    .intervention-card.status-pending {
      border-color: var(--sl-color-warning-300);
    }

    .intervention-card.status-failed {
      border-color: var(--sl-color-danger-300);
    }

    .intervention-top {
      display: flex;
      align-items: center;
      justify-content: space-between;
      flex-wrap: wrap;
      gap: 0.5rem;
    }

    .intervention-badges {
      display: flex;
      align-items: center;
      flex-wrap: wrap;
      gap: 0.375rem;
    }

    .intervention-run-meta {
      display: flex;
      align-items: center;
      flex-wrap: wrap;
      gap: 0.375rem;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      font-variant-numeric: tabular-nums;
    }

    .intervention-consequence {
      margin-top: 0.375rem;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      line-height: 1.4;
    }

    .intervention-meta {
      margin-top: 0.5rem;
      display: flex;
      flex-wrap: wrap;
      gap: 0.375rem 0.875rem;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .intervention-reason {
      margin-top: 0.5rem;
      padding: 0.375rem 0.625rem;
      border-radius: var(--scion-radius);
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      font-size: 0.8125rem;
      color: var(--scion-text);
    }

    .intervention-rules {
      margin-top: 0.5rem;
      padding-top: 0.5rem;
      border-top: 1px solid var(--scion-border);
    }

    .intervention-rules-label {
      font-size: 0.75rem;
      font-weight: 600;
      color: var(--scion-text-muted);
      margin-bottom: 0.25rem;
    }

    .intervention-rules-list {
      list-style: none;
      margin: 0;
      padding: 0;
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .intervention-rule-item {
      display: flex;
      align-items: baseline;
      justify-content: space-between;
      flex-wrap: wrap;
      gap: 0.25rem 0.75rem;
      font-size: 0.8125rem;
      color: var(--scion-text);
    }

    .intervention-rule-name {
      font-weight: 500;
    }

    .intervention-rule-meta {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .intervention-rule-hidden {
      justify-content: flex-start;
      color: var(--scion-text-muted);
      font-style: italic;
    }

    @media (max-width: 480px) {
      .panel {
        padding: 0.875rem;
      }

      .budget-card,
      .interventions-section,
      .intervention-card {
        padding: 0.75rem;
      }

      .budget-top,
      .usage-row,
      .pacing-row,
      .intervention-top,
      .intervention-rule-item {
        flex-direction: column;
        align-items: flex-start;
      }
    }

    .member-cost-partial {
      display: block;
      font-size: 0.75rem;
      color: var(--sl-color-warning-700);
    }

    .members-section {
      margin-top: 0.875rem;
      padding-top: 0.75rem;
      border-top: 1px solid var(--scion-border);
    }

    .members-header {
      font-size: 0.75rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.04em;
      color: var(--scion-text-muted);
      margin-bottom: 0.5rem;
    }

    .members-table {
      width: 100%;
      border-collapse: collapse;
      font-size: 0.8125rem;
    }

    .members-table th {
      text-align: left;
      padding: 0.375rem 0.5rem;
      color: var(--scion-text-muted);
      font-weight: 600;
      border-bottom: 1px solid var(--scion-border);
    }

    .members-table td {
      padding: 0.375rem 0.5rem;
      color: var(--scion-text);
      border-bottom: 1px solid var(--scion-border);
      font-variant-numeric: tabular-nums;
    }

    .members-table tr:last-child td {
      border-bottom: none;
    }

    .members-table .num {
      text-align: right;
    }

    .member-sub {
      display: block;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .members-empty {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      padding: 0.25rem 0;
    }

    .preset-row {
      display: flex;
      flex-wrap: wrap;
      gap: 0.5rem;
      margin-bottom: 0.75rem;
    }

    .form-row {
      margin-bottom: 1rem;
    }

    .form-row:last-child {
      margin-bottom: 0;
    }

    .form-row sl-input {
      width: 100%;
    }

    .dialog-alert {
      margin-bottom: 1rem;
    }
  `;

  private requestRefresh(): void {
    this.breakdownContributions = {};
    this.breakdownErrors = {};
    this.dispatchEvent(
      new CustomEvent('budgets-refresh', {
        bubbles: true,
        composed: true,
      })
    );
  }

  private budgetKey(budget: BudgetListItem): string {
    return `${budget.limit_name}:${budget.scope_kind}:${budget.scope_id}:${budget.project_scope_id || ''}`;
  }

  private async toggleBreakdown(budget: BudgetListItem): Promise<void> {
    const key = this.budgetKey(budget);
    const nextExpanded = !this.expandedBreakdowns[key];
    this.expandedBreakdowns = { ...this.expandedBreakdowns, [key]: nextExpanded };
    if (!nextExpanded) return;

    const existing = budget.contributions ?? this.breakdownContributions[key];
    if (existing !== undefined || !this.explainBudget) return;
    await this.loadBreakdown(budget);
  }

  private async loadBreakdown(budget: BudgetListItem): Promise<void> {
    if (!this.explainBudget) return;
    const key = this.budgetKey(budget);
    this.breakdownLoading = { ...this.breakdownLoading, [key]: true };
    this.breakdownErrors = { ...this.breakdownErrors, [key]: null };
    try {
      const result = await this.explainBudget(budget);
      if (!this.isConnected) return;
      this.breakdownContributions = {
        ...this.breakdownContributions,
        [key]: result ?? [],
      };
    } catch (err) {
      if (!this.isConnected) return;
      this.breakdownErrors = {
        ...this.breakdownErrors,
        [key]: err instanceof Error ? err.message : 'Failed to load weighted breakdown',
      };
    } finally {
      if (this.isConnected) {
        this.breakdownLoading = { ...this.breakdownLoading, [key]: false };
      }
    }
  }

  private renderQuotaBreakdown(budget: BudgetListItem): TemplateResult {
    const key = this.budgetKey(budget);
    const expanded = Boolean(this.expandedBreakdowns[key]);
    const loading = Boolean(this.breakdownLoading[key]);
    const error = this.breakdownErrors[key];
    const revisions = budget.contributions ?? this.breakdownContributions[key];
    const panelId = `quota-breakdown-${key.replace(/[^a-zA-Z0-9_-]/g, '-')}`;

    const formatRawCount = (value: number | null): TemplateResult =>
      value === null
        ? html`<span class="breakdown-unknown">Unknown</span>`
        : html`${formatNumber(value)}`;

    return html`
      <div class="breakdown-section" data-testid="quota-breakdown-section">
        <button
          type="button"
          class="breakdown-toggle"
          aria-expanded=${expanded ? 'true' : 'false'}
          aria-controls=${panelId}
          data-testid="quota-breakdown-toggle"
          @click=${() => void this.toggleBreakdown(budget)}
        >
          <sl-icon name=${expanded ? 'chevron-up' : 'chevron-down'}></sl-icon>
          <span>${expanded ? 'Hide weighted breakdown' : 'Show weighted breakdown'}</span>
        </button>

        ${expanded
          ? html`
              <div id=${panelId} class="breakdown-body" data-testid="quota-breakdown-body">
                ${loading
                  ? html`
                      <div class="breakdown-status" data-testid="quota-breakdown-loading">
                        <sl-spinner></sl-spinner>
                        <span>Loading weighted breakdown...</span>
                      </div>
                    `
                  : error
                    ? html`
                        <div class="breakdown-error" data-testid="quota-breakdown-error">
                          <span>${error}</span>
                          <sl-button
                            size="small"
                            variant="text"
                            @click=${() => void this.loadBreakdown(budget)}
                          >
                            Retry
                          </sl-button>
                        </div>
                      `
                    : !revisions || revisions.length === 0
                      ? html`
                          <div class="breakdown-status" data-testid="quota-breakdown-empty">
                            No weighted usage recorded in this window.
                          </div>
                        `
                      : html`
                          ${revisions.length > 1
                            ? html`
                                <div
                                  class="breakdown-mixed-note"
                                  data-testid="quota-breakdown-mixed-revisions"
                                >
                                  Multiple weight schedule revisions applied in this window; each
                                  revision is subtotaled separately.
                                </div>
                              `
                            : nothing}
                          ${revisions.map(
                            (rev) => html`
                              <div
                                class="breakdown-revision"
                                data-testid="quota-breakdown-revision"
                                data-revision=${String(rev.revision)}
                              >
                                <div class="breakdown-revision-header">
                                  <div>
                                    <span class="breakdown-revision-title">
                                      Schedule rev ${rev.revision}
                                    </span>
                                    <span class="breakdown-revision-sub">
                                      · effective ${formatUtcTimestamp(rev.effective_from)}
                                    </span>
                                  </div>
                                  <span
                                    class="breakdown-revision-subtotal"
                                    data-testid="quota-breakdown-subtotal"
                                  >
                                    Subtotal:
                                    ${formatBudgetAmount(
                                      rev.subtotal_millis,
                                      BUDGET_UNIT_QUOTA_MILLIS,
                                      {
                                        saturated: rev.saturated,
                                        exact: rev.subtotal_exact,
                                      }
                                    )}
                                  </span>
                                </div>
                                <div class="breakdown-table-wrap">
                                  <table class="breakdown-table">
                                    <thead>
                                      <tr>
                                        <th>Token bucket</th>
                                        <th class="num">Weight</th>
                                        <th class="num">Raw tokens</th>
                                        <th class="num">Weighted</th>
                                      </tr>
                                    </thead>
                                    <tbody>
                                      <tr data-bucket="input">
                                        <td>Input</td>
                                        <td class="num">${rev.weights.input}×</td>
                                        <td class="num" data-testid="quota-raw-input">
                                          ${formatRawCount(rev.raw.input)}
                                        </td>
                                        <td class="num">
                                          ${formatBudgetAmount(
                                            rev.weighted_millis.input,
                                            BUDGET_UNIT_QUOTA_MILLIS,
                                            { exact: rev.weighted_millis_exact?.input }
                                          )}
                                        </td>
                                      </tr>
                                      <tr data-bucket="output">
                                        <td>Output</td>
                                        <td class="num">${rev.weights.output}×</td>
                                        <td class="num" data-testid="quota-raw-output">
                                          ${formatRawCount(rev.raw.output)}
                                        </td>
                                        <td class="num">
                                          ${formatBudgetAmount(
                                            rev.weighted_millis.output,
                                            BUDGET_UNIT_QUOTA_MILLIS,
                                            { exact: rev.weighted_millis_exact?.output }
                                          )}
                                        </td>
                                      </tr>
                                      <tr data-bucket="cache_read">
                                        <td>Cache read</td>
                                        <td class="num">${rev.weights.cache_read}×</td>
                                        <td class="num" data-testid="quota-raw-cache-read">
                                          ${formatRawCount(rev.raw.cache_read)}
                                        </td>
                                        <td class="num">
                                          ${formatBudgetAmount(
                                            rev.weighted_millis.cache_read,
                                            BUDGET_UNIT_QUOTA_MILLIS,
                                            { exact: rev.weighted_millis_exact?.cache_read }
                                          )}
                                        </td>
                                      </tr>
                                      <tr data-bucket="cache_write">
                                        <td>Cache write</td>
                                        <td class="num">${rev.weights.cache_write}×</td>
                                        <td class="num" data-testid="quota-raw-cache-write">
                                          ${formatRawCount(rev.raw.cache_write)}
                                        </td>
                                        <td class="num">
                                          ${formatBudgetAmount(
                                            rev.weighted_millis.cache_write,
                                            BUDGET_UNIT_QUOTA_MILLIS,
                                            { exact: rev.weighted_millis_exact?.cache_write }
                                          )}
                                        </td>
                                      </tr>
                                    </tbody>
                                  </table>
                                </div>
                                ${rev.event_count !== undefined ||
                                (rev.unmetered_calls ?? 0) > 0 ||
                                (rev.excluded_anomalies ?? 0) > 0 ||
                                rev.saturated
                                  ? html`
                                      <div
                                        class="breakdown-revision-meta"
                                        data-testid="quota-breakdown-meta"
                                      >
                                        ${rev.event_count !== undefined
                                          ? html`<span
                                              >${formatNumber(rev.event_count)} events</span
                                            >`
                                          : nothing}
                                        ${(rev.unmetered_calls ?? 0) > 0
                                          ? html`<span data-testid="quota-breakdown-unmetered-calls"
                                              >${formatNumber(rev.unmetered_calls!)} unmetered
                                              call${rev.unmetered_calls === 1 ? '' : 's'}</span
                                            >`
                                          : nothing}
                                        ${(rev.excluded_anomalies ?? 0) > 0
                                          ? html`<span
                                              data-testid="quota-breakdown-excluded-anomalies"
                                              >${formatNumber(rev.excluded_anomalies!)} excluded
                                              anomal${rev.excluded_anomalies === 1
                                                ? 'y'
                                                : 'ies'}</span
                                            >`
                                          : nothing}
                                        ${rev.saturated
                                          ? html`<sl-badge
                                              variant="warning"
                                              data-testid="quota-breakdown-saturated"
                                              >Saturated</sl-badge
                                            >`
                                          : nothing}
                                      </div>
                                    `
                                  : nothing}
                              </div>
                            `
                          )}
                        `}
              </div>
            `
          : nothing}
      </div>
    `;
  }

  private openOverrideDialog(budget: BudgetListItem): void {
    this.overrideTarget = budget;
    this.overrideError = null;
    this.overrideConflict = false;
    this.overrideReason = '';
    // Default to +1 hour from now, clamped to window_end_utc.
    const defaultUntil = this.computePresetIso(budget, 60);
    this.overrideUntilInput = defaultUntil;
  }

  private closeOverrideDialog(): void {
    this.overrideTarget = null;
    this.overrideError = null;
    this.overrideConflict = false;
    this.overrideSaving = false;
  }

  private computePresetIso(budget: BudgetListItem, minutesFromNow: number): string {
    const asOfMs = budget.as_of ? Date.parse(budget.as_of) : NaN;
    const nowMs = Number.isNaN(asOfMs) ? Date.now() : Math.max(Date.now(), asOfMs);
    const endMs = Date.parse(budget.window_end_utc);
    let targetMs = nowMs + minutesFromNow * 60_000;
    if (!Number.isNaN(endMs) && targetMs > endMs) {
      targetMs = endMs;
    }
    return new Date(targetMs).toISOString();
  }

  private async submitOverride(): Promise<void> {
    const budget = this.overrideTarget;
    if (!budget || !budget.id || !this.overrideEndpointBase) return;

    const rawUntil = this.overrideUntilInput.trim();
    if (!rawUntil) {
      this.overrideError = 'Override expiration timestamp (UTC ISO-8601) is required.';
      return;
    }
    const parsedMs = Date.parse(rawUntil);
    if (Number.isNaN(parsedMs)) {
      this.overrideError =
        'Invalid timestamp. Use ISO-8601 UTC format (e.g. 2026-11-28T23:59:59Z).';
      return;
    }

    this.overrideSaving = true;
    this.overrideError = null;
    this.overrideConflict = false;

    try {
      const payload: {
        override_until: string;
        state_version: number;
        reason?: string;
      } = {
        override_until: new Date(parsedMs).toISOString(),
        state_version: budget.state_version,
      };
      const trimmedReason = this.overrideReason.trim();
      if (trimmedReason) {
        payload.reason = trimmedReason;
      }

      const res = await apiFetch(
        `${this.overrideEndpointBase}/${encodeURIComponent(budget.id)}:override`,
        {
          method: 'POST',
          headers: {
            'Content-Type': 'application/json',
            'If-Match': `"${budget.state_version}"`,
          },
          body: JSON.stringify(payload),
        }
      );

      if (res.status === 412) {
        this.overrideConflict = true;
        this.overrideError =
          'This budget changed concurrently (version conflict). Budgets have been refreshed — close and re-open Override to retry.';
        this.requestRefresh();
        return;
      }
      if (res.status === 428) {
        this.overrideError =
          'Budget state version is required to apply an override. Refreshing budgets.';
        this.requestRefresh();
        return;
      }
      if (!res.ok) {
        throw new Error(await extractApiError(res, `HTTP ${res.status}`));
      }

      this.closeOverrideDialog();
      this.requestRefresh();
    } catch (err) {
      this.overrideError = err instanceof Error ? err.message : 'Failed to apply override';
    } finally {
      this.overrideSaving = false;
    }
  }

  private async clearOverride(budget: BudgetListItem): Promise<void> {
    if (!budget.id || !this.overrideEndpointBase) return;
    this.clearingBudgetId = budget.id;
    this.inlineError = null;

    try {
      const res = await apiFetch(
        `${this.overrideEndpointBase}/${encodeURIComponent(budget.id)}:override`,
        {
          method: 'POST',
          headers: {
            'Content-Type': 'application/json',
            'If-Match': `"${budget.state_version}"`,
          },
          body: JSON.stringify({
            override_until: null,
            state_version: budget.state_version,
          }),
        }
      );

      if (res.status === 412) {
        this.inlineError =
          'Budget version changed while clearing override (412 conflict). Budgets have been refreshed — please retry.';
        this.requestRefresh();
        return;
      }
      if (res.status === 428) {
        this.inlineError =
          'Budget version precondition required (428). Budgets have been refreshed — please retry.';
        this.requestRefresh();
        return;
      }
      if (!res.ok) {
        throw new Error(await extractApiError(res, `HTTP ${res.status}`));
      }

      this.requestRefresh();
    } catch (err) {
      this.inlineError = err instanceof Error ? err.message : 'Failed to clear override';
    } finally {
      this.clearingBudgetId = null;
    }
  }

  private renderMemberBreakdown(
    members: GroupBudgetMemberView[],
    usdMode: boolean
  ): TemplateResult {
    return html`
      <div class="members-section" data-testid="budget-member-breakdown">
        <div class="members-header">
          ${usdMode ? 'Per-Member Spend Breakdown (Est.)' : 'Per-Member Spend Breakdown'}
        </div>
        ${members.length === 0
          ? html`<div class="members-empty">No member usage recorded in this window.</div>`
          : html`
              <table class="members-table">
                <thead>
                  <tr>
                    <th>Member</th>
                    ${usdMode ? html`<th class="num">Est. Cost</th>` : nothing}
                    <th class="num">Tokens</th>
                    <th class="num">API Calls</th>
                    <th class="num">Events</th>
                  </tr>
                </thead>
                <tbody>
                  ${members.map((m) => {
                    const memberPartial =
                      (m.cost_unpriced_events ?? 0) > 0 || (m.unmetered_events ?? 0) > 0;
                    const costText =
                      m.cost_usd_micros !== null && m.cost_usd_micros !== undefined
                        ? `${memberPartial ? '≥ ' : ''}${formatUsdMicros(m.cost_usd_micros)}`
                        : UNKNOWN_VALUE_DISPLAY;
                    return html`
                      <tr>
                        <td>
                          <span>${m.display_name || m.email || m.user_id}</span>
                          ${m.display_name && m.email
                            ? html`<span class="member-sub">${m.email}</span>`
                            : nothing}
                        </td>
                        ${usdMode
                          ? html`
                              <td class="num" data-testid="budget-member-cost">
                                <span>${costText}</span>
                                ${memberPartial
                                  ? html`<span class="member-cost-partial">partial</span>`
                                  : nothing}
                              </td>
                            `
                          : nothing}
                        <td class="num" title=${formatTokenExact(m.tokens_summable)}>
                          ${formatTokenAmount(m.tokens_summable)}
                        </td>
                        <td class="num">${formatNumber(m.calls)}</td>
                        <td class="num">${formatNumber(m.events)}</td>
                      </tr>
                    `;
                  })}
                </tbody>
              </table>
            `}
      </div>
    `;
  }

  private renderBudgetCard(budget: BudgetListItem): TemplateResult {
    const stateInfo = budgetStateDisplay(budget.state);
    const pct = budgetUsagePercent(budget.consumed, budget.cap, {
      consumed_exact: budget.consumed_exact,
      cap_exact: budget.cap_exact,
    });
    const activeOverride = isOverrideActive(budget);
    const isUnlimited = budget.cap === null || budget.cap <= 0;
    const actionVariant = tokenActionBadgeVariant(budget.token_action);
    const actionText = tokenActionLabel(budget.token_action);
    const canModifyOverride =
      this.canOverride && Boolean(this.overrideEndpointBase) && Boolean(budget.id);
    const isClearing = this.clearingBudgetId === budget.id;
    const members = hasGroupFields(budget) ? budget.members : undefined;
    const usd = isUsdBudget(budget);
    const quota = isQuotaBudget(budget);
    const effectiveUnit = usd
      ? BUDGET_UNIT_USD_MICROS
      : quota
        ? BUDGET_UNIT_QUOTA_MILLIS
        : budget.unit || 'tokens';
    const isPartial = (usd || quota) && budget.coverage === 'partial';
    const isSaturated = (usd || quota) && Boolean(budget.saturated);
    const coverageDetail = usd || quota ? formatBudgetCoverageDetail(budget) : null;
    const unmeasuredDeny = isBudgetUnmeasuredDenyActive(budget, this.unmeasuredPolicy);
    const notifiedThresholds =
      usd || quota ? formatNotifiedThresholds(budget.thresholds_notified) : [];
    const pacing = quota ? computeWeeklyQuotaPacing(budget) : null;
    const collectionStatus = quota ? getCollectionStatus(budget) : null;
    const canBlock = isBudgetCanBlock(budget);
    const displayName =
      budget.group_name && budget.scope_kind === 'group'
        ? `${formatLimitDisplayName(budget.limit_name)} — ${budget.group_name}`
        : formatLimitDisplayName(budget.limit_name);

    const consumedFormatted = formatBudgetAmount(budget.consumed, effectiveUnit, {
      saturated: isSaturated,
      partial: isPartial,
      exact: quota ? budget.consumed_exact : undefined,
    });
    const consumedTitle = formatBudgetExact(budget.consumed, effectiveUnit, {
      saturated: isSaturated,
      exact: quota ? budget.consumed_exact : undefined,
    });
    const capFormatted = isUnlimited
      ? 'Unlimited'
      : usd
        ? `${formatBudgetAmount(budget.cap!, effectiveUnit)} Est.`
        : quota
          ? formatBudgetAmount(budget.cap!, effectiveUnit, { exact: budget.cap_exact })
          : `${formatTokenAmount(budget.cap!)} tokens`;
    const capTitle = isUnlimited
      ? 'Unlimited'
      : formatBudgetExact(budget.cap!, effectiveUnit, {
          exact: quota ? budget.cap_exact : undefined,
        });

    return html`
      <div
        class="budget-card"
        data-testid="budget-card"
        data-limit-name=${budget.limit_name}
        data-budget-unit=${effectiveUnit}
        data-budget-state=${budget.state}
      >
        <div class="budget-top">
          <div class="budget-heading">
            <div class="budget-name-row">
              <span class="budget-name">${displayName}</span>
              ${usd
                ? html`<sl-badge variant="neutral" data-testid="budget-estimate-badge"
                    >Est.</sl-badge
                  >`
                : nothing}
              <sl-badge
                variant=${stateInfo.variant}
                data-testid="budget-state-badge"
                data-state=${budget.state}
              >
                ${stateInfo.label}
              </sl-badge>
              ${quota &&
              (budget.token_action === 'stop_and_pause' ||
                budget.token_action === 'suspend_and_pause')
                ? html`
                    <div class="action-consequence-note" data-testid="budget-action-consequence">
                      ${tokenActionConsequence(budget.token_action)}
                    </div>
                  `
                : nothing}
              ${collectionStatus?.collecting
                ? html`<sl-badge variant="neutral" data-testid="budget-collecting-badge">
                    Collecting usage
                  </sl-badge>`
                : nothing}
              ${quota &&
              (budget.token_action === 'stop_and_pause' ||
                budget.token_action === 'suspend_and_pause')
                ? html`
                    <div class="action-consequence-note" data-testid="budget-action-consequence">
                      ${tokenActionConsequence(budget.token_action)}
                    </div>
                  `
                : nothing}
              ${collectionStatus?.hadGap
                ? html`<sl-badge variant="warning" data-testid="budget-gap-badge">
                    Collection gap
                  </sl-badge>`
                : nothing}
              ${isPartial
                ? html`<sl-badge variant="warning" data-testid="budget-coverage-badge">
                    Partial coverage
                  </sl-badge>`
                : nothing}
              ${isSaturated
                ? html`<sl-badge variant="warning" data-testid="budget-saturated-badge">
                    Saturated
                  </sl-badge>`
                : nothing}
              ${unmeasuredDeny
                ? html`<sl-badge variant="danger" data-testid="budget-unmeasured-deny-badge">
                    Unmeasured deny
                  </sl-badge>`
                : nothing}
              ${activeOverride
                ? html`<sl-badge variant="primary" data-testid="budget-override-badge">
                    Override active
                  </sl-badge>`
                : nothing}
            </div>
            <div class="budget-sub">
              ${budget.limit_name}${this.showProjectScope && budget.project_scope_id
                ? ` · project ${budget.project_scope_id}`
                : budget.scope_kind === 'group' && budget.project_scope_id
                  ? ` · project ${budget.project_scope_id}`
                  : budget.scope_kind === 'group'
                    ? ' · hub-wide pool'
                    : ''}
            </div>
          </div>

          <div class="budget-actions">
            <sl-badge
              variant=${actionVariant}
              title=${tokenActionConsequence(budget.token_action)}
              data-testid="budget-action-badge"
            >
              ${actionText}
            </sl-badge>
            ${quota && !isUnlimited
              ? html`<sl-badge
                  variant=${canBlock ? 'warning' : 'neutral'}
                  data-testid="budget-enforcement-badge"
                  data-can-block=${canBlock ? 'true' : 'false'}
                >
                  ${canBlock ? 'Blocks launches at cap' : 'Non-blocking'}
                </sl-badge>`
              : nothing}
            ${canModifyOverride
              ? html`
                  <sl-button
                    size="small"
                    variant="default"
                    data-testid="budget-override-btn"
                    @click=${() => this.openOverrideDialog(budget)}
                  >
                    ${activeOverride ? 'Update Override' : 'Override'}
                  </sl-button>
                `
              : nothing}
          </div>
        </div>

        <div class="usage-row">
          <span class="usage-figures" data-testid="budget-consumption">
            <span title=${consumedTitle}>${consumedFormatted}</span>
            <span class="usage-cap-muted">
              /
              ${isUnlimited
                ? html`<span data-testid="budget-cap-unlimited">Unlimited</span>`
                : html`<span title=${capTitle}>${capFormatted}</span>`}
            </span>
          </span>
          ${pct !== null
            ? html`<span class="usage-pct" data-testid="budget-pct"
                >${isPartial ? '≥ ' : ''}${pct}%${isSaturated ? '+' : ''}</span
              >`
            : nothing}
        </div>

        ${pct !== null
          ? html`
              <sl-progress-bar
                value=${pct}
                class="state-${budget.state === 'exhausted'
                  ? 'exhausted'
                  : budget.state === 'warn'
                    ? 'warn'
                    : 'ok'}"
              ></sl-progress-bar>
            `
          : nothing}
        ${pacing
          ? html`
              <div class="pacing-row" data-testid="quota-pacing-summary">
                <span class="pacing-summary">
                  ${isPartial ? '≥ ' : ''}${pacing.percentUsed}%${isSaturated ? '+' : ''} used ·
                  ${pacing.percentElapsed}% of ${pacing.periodLabel} elapsed ·
                  ${pacing.overMillis > 0n
                    ? `${formatQuotaMillisToUnits(pacing.overMillis)} units over`
                    : `${formatQuotaMillisToUnits(pacing.remainingMillis)} units left`}
                </span>
                <span class="pacing-next" data-testid="quota-pacing-next">
                  ${pacing.nextThresholdPercent !== null
                    ? `Next: ${pacing.nextThresholdConsequence}`
                    : pacing.nextThresholdConsequence}
                </span>
              </div>
            `
          : nothing}

        <div class="budget-meta">
          <span
            class="meta-item"
            data-testid="budget-window-end"
            title=${formatUtcTimestamp(budget.window_end_utc)}
          >
            <sl-icon name="clock"></sl-icon>
            ${quota
              ? html`Resets ${formatInstantWithZone(budget.window_end_utc)}
                  <span class="meta-utc">(${formatUtcTimestamp(budget.window_end_utc)})</span>`
              : html`Resets ${formatUtcTimestamp(budget.window_end_utc)}`}
          </span>
          ${quota
            ? html`
                <span
                  class="meta-item"
                  data-testid="budget-last-receipt"
                  title=${budget.last_receipt_at
                    ? formatUtcTimestamp(budget.last_receipt_at)
                    : 'No usage recorded in this window'}
                >
                  <sl-icon name="clock-history"></sl-icon>
                  ${budget.last_receipt_at
                    ? html`Last receipt ${formatInstantWithZone(budget.last_receipt_at)}`
                    : html`No usage recorded yet`}
                </span>
              `
            : nothing}
          ${notifiedThresholds.length > 0
            ? html`
                <span class="meta-item" data-testid="budget-thresholds-notified">
                  <sl-icon name="bell"></sl-icon>
                  Notified: ${notifiedThresholds.join(', ')}${usd ? ' (Est. USD)' : ''}
                </span>
              `
            : nothing}
        </div>

        ${quota &&
        (budget.token_action === 'stop_and_pause' || budget.token_action === 'suspend_and_pause')
          ? html`
              <div class="action-consequence-note" data-testid="budget-action-consequence">
                ${tokenActionConsequence(budget.token_action)}
              </div>
            `
          : nothing}
        ${collectionStatus
          ? html`
              <div class="collection-banner" data-testid="budget-collection-notice">
                <sl-icon name="info-circle"></sl-icon>
                <span>
                  ${quota &&
                  (budget.token_action === 'stop_and_pause' ||
                    budget.token_action === 'suspend_and_pause')
                    ? html`
                        <div
                          class="action-consequence-note"
                          data-testid="budget-action-consequence"
                        >
                          ${tokenActionConsequence(budget.token_action)}
                        </div>
                      `
                    : nothing}
                  ${collectionStatus.collecting
                    ? html`Collecting
                      usage${collectionStatus.observationStartedAt
                        ? ` since ${formatInstantWithZone(collectionStatus.observationStartedAt)} (${formatUtcTimestamp(collectionStatus.observationStartedAt)})`
                        : ''}
                      — partial window observation.`
                    : nothing}
                  ${quota &&
                  (budget.token_action === 'stop_and_pause' ||
                    budget.token_action === 'suspend_and_pause')
                    ? html`
                        <div
                          class="action-consequence-note"
                          data-testid="budget-action-consequence"
                        >
                          ${tokenActionConsequence(budget.token_action)}
                        </div>
                      `
                    : nothing}
                  ${collectionStatus.hadGap
                    ? html` A prior observation gap occurred before reactivation.`
                    : nothing}
                  ${!isUnlimited
                    ? html` Enforcement status:
                        <strong
                          >${canBlock
                            ? 'can block launches at cap'
                            : 'does not block launches'}</strong
                        >
                        (${actionText}${activeOverride ? ', override active' : ''}).`
                    : nothing}
                </span>
              </div>
            `
          : nothing}
        ${coverageDetail
          ? html`
              <div class="coverage-banner" data-testid="budget-coverage-notice">
                <sl-icon name="exclamation-triangle"></sl-icon>
                <span>${coverageDetail}</span>
              </div>
            `
          : nothing}
        ${unmeasuredDeny
          ? html`
              <div class="unmeasured-deny-banner" data-testid="budget-unmeasured-deny-notice">
                <sl-icon name="shield-exclamation"></sl-icon>
                <span>
                  New launches are blocked by the project's unmeasured policy
                  (<strong>deny</strong>) while unpriced metered events exist in this window.
                </span>
              </div>
            `
          : nothing}
        ${activeOverride
          ? html`
              <div class="override-banner" data-testid="budget-override-banner">
                <span>
                  Override active until
                  <strong>${formatUtcTimestamp(budget.override_until)}</strong>
                </span>
                ${canModifyOverride
                  ? html`
                      <sl-button
                        size="small"
                        variant="text"
                        ?loading=${isClearing}
                        data-testid="budget-clear-override-btn"
                        @click=${() => this.clearOverride(budget)}
                      >
                        Clear override
                      </sl-button>
                    `
                  : nothing}
              </div>
            `
          : nothing}
        ${quota && (this.explainBudget || budget.contributions !== undefined)
          ? this.renderQuotaBreakdown(budget)
          : nothing}
        ${members !== undefined ? this.renderMemberBreakdown(members, usd) : nothing}
      </div>
    `;
  }

  private renderOverrideDialog(): TemplateResult | typeof nothing {
    const budget = this.overrideTarget;
    if (!budget) return nothing;

    return html`
      <sl-dialog
        label="Override Token Budget"
        open
        data-testid="budget-override-dialog"
        @sl-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.closeOverrideDialog();
        }}
      >
        ${this.overrideError
          ? html`
              <sl-alert
                variant="danger"
                open
                class="dialog-alert"
                data-testid="budget-override-error"
              >
                ${this.overrideError}
              </sl-alert>
            `
          : nothing}

        <p style="margin-top: 0; font-size: 0.875rem; color: var(--scion-text-muted);">
          Temporarily allow launches under
          <strong>${formatLimitDisplayName(budget.limit_name)}</strong> until a UTC timestamp within
          the current window (ends ${formatUtcTimestamp(budget.window_end_utc)}).
        </p>

        <div class="preset-row">
          <sl-button
            size="small"
            @click=${() => {
              this.overrideUntilInput = this.computePresetIso(budget, 60);
            }}
          >
            +1 hour
          </sl-button>
          <sl-button
            size="small"
            @click=${() => {
              this.overrideUntilInput = this.computePresetIso(budget, 240);
            }}
          >
            +4 hours
          </sl-button>
          <sl-button
            size="small"
            @click=${() => {
              this.overrideUntilInput = budget.window_end_utc;
            }}
          >
            End of window
          </sl-button>
        </div>

        <div class="form-row">
          <sl-input
            label="Override Until (UTC ISO-8601)"
            placeholder="2026-11-28T23:59:59Z"
            value=${this.overrideUntilInput}
            data-testid="budget-override-until-input"
            @sl-input=${(e: Event) => {
              this.overrideUntilInput = (e.target as HTMLInputElement).value;
            }}
            required
          ></sl-input>
        </div>

        <div class="form-row">
          <sl-input
            label="Reason (optional)"
            placeholder="Recorded in audit log"
            value=${this.overrideReason}
            data-testid="budget-override-reason-input"
            @sl-input=${(e: Event) => {
              this.overrideReason = (e.target as HTMLInputElement).value;
            }}
          ></sl-input>
        </div>

        <sl-button
          slot="footer"
          variant="primary"
          ?loading=${this.overrideSaving}
          ?disabled=${this.overrideConflict}
          data-testid="budget-override-submit-btn"
          @click=${() => this.submitOverride()}
        >
          Apply Override
        </sl-button>
        <sl-button slot="footer" @click=${() => this.closeOverrideDialog()}>Cancel</sl-button>
      </sl-dialog>
    `;
  }

  private formatGraceCountdown(dueAtIso: string): string | null {
    const dueMs = Date.parse(dueAtIso);
    if (Number.isNaN(dueMs)) return null;
    const asOfMs = this.asOf ? Date.parse(this.asOf) : Number.NaN;
    const refMs = Number.isNaN(asOfMs) ? Date.now() : asOfMs;
    const diffSec = Math.ceil((dueMs - refMs) / 1000);
    if (diffSec > 0) {
      return `in ${diffSec}s`;
    }
    return 'due now';
  }

  private renderInterventionCard(iv: QuotaInterventionView): TemplateResult {
    const statusInfo = interventionStatusDisplay(iv.status);
    const actionVariant = tokenActionBadgeVariant(iv.action);
    const actionText = tokenActionLabel(iv.action);
    const actionHint =
      iv.action === 'stop_and_pause'
        ? 'Graceful stop after ~30s grace (loses in-memory state; workspace preserved).'
        : iv.action === 'suspend_and_pause'
          ? 'Resumable suspension after ~30s grace (preserves container state).'
          : tokenActionConsequence(iv.action);
    const isPending = iv.status === 'pending';
    const countdown = isPending && iv.due_at ? this.formatGraceCountdown(iv.due_at) : null;
    const reasonText = formatInterventionReason(iv.reason);
    const visibleRules = iv.rules ?? [];
    const hiddenCount = iv.hidden_rule_count ?? 0;
    const hasHidden = Boolean(iv.has_hidden_rules) || hiddenCount > 0;
    const statusClass =
      iv.status === 'pending' || iv.status === 'failed' || iv.status === 'succeeded'
        ? iv.status
        : 'neutral';

    return html`
      <li
        class="intervention-card status-${statusClass}"
        data-testid="quota-intervention-card"
        data-intervention-id=${iv.id}
        data-intervention-status=${iv.status}
        data-intervention-action=${iv.action}
      >
        <div class="intervention-top">
          <div class="intervention-badges">
            <sl-badge
              variant=${actionVariant}
              title=${actionHint}
              data-testid="intervention-action-badge"
            >
              ${actionText}
            </sl-badge>
            <sl-badge
              variant=${statusInfo.variant}
              data-testid="intervention-status-badge"
              data-status=${iv.status}
            >
              ${statusInfo.label}
            </sl-badge>
          </div>
          <div class="intervention-run-meta">
            <span>Run ${iv.run_id} · gen ${iv.generation}</span>
            ${iv.attempt_count > 0
              ? html`<span
                  >· ${iv.attempt_count} ${iv.attempt_count === 1 ? 'attempt' : 'attempts'}</span
                >`
              : nothing}
          </div>
        </div>

        <div class="intervention-consequence" data-testid="intervention-action-consequence">
          ${actionHint}
        </div>

        <div class="intervention-meta">
          ${isPending && iv.due_at
            ? html`
                <span
                  class="meta-item"
                  data-testid="intervention-due-at"
                  title=${formatUtcTimestamp(iv.due_at)}
                >
                  <sl-icon name="clock" aria-hidden="true"></sl-icon>
                  Grace due ${countdown ? html`<strong>${countdown}</strong> · ` : nothing}
                  ${formatInstantWithZone(iv.due_at)}
                  <span class="meta-utc">(${formatUtcTimestamp(iv.due_at)})</span>
                </span>
              `
            : nothing}
          ${iv.noticed_action
            ? html`
                <span
                  class="meta-item"
                  data-testid="intervention-notice"
                  title=${iv.notice_sent_at ? formatUtcTimestamp(iv.notice_sent_at) : ''}
                >
                  <sl-icon name="bell" aria-hidden="true"></sl-icon>
                  Notice:
                  ${tokenActionLabel(iv.noticed_action)}${iv.notice_sent_at
                    ? html` at ${formatInstantWithZone(iv.notice_sent_at)}`
                    : nothing}
                </span>
              `
            : nothing}
          ${iv.updated_at
            ? html`
                <span
                  class="meta-item"
                  data-testid="intervention-updated-at"
                  title=${formatUtcTimestamp(iv.updated_at)}
                >
                  <sl-icon name="clock-history" aria-hidden="true"></sl-icon>
                  Updated ${formatInstantWithZone(iv.updated_at)}
                </span>
              `
            : nothing}
        </div>

        ${reasonText
          ? html`
              <div class="intervention-reason" data-testid="intervention-reason">
                <strong>Reason:</strong> ${reasonText}
              </div>
            `
          : nothing}
        ${visibleRules.length > 0 || hasHidden
          ? html`
              <div class="intervention-rules" data-testid="intervention-rules">
                <div class="intervention-rules-label">Triggering rules</div>
                <ul class="intervention-rules-list" aria-label="Triggering quota rules">
                  ${visibleRules.map(
                    (r) => html`
                      <li class="intervention-rule-item" data-testid="intervention-rule-item">
                        <span class="intervention-rule-name">
                          ${formatLimitDisplayName(r.limit_name)}
                        </span>
                        <span class="intervention-rule-meta">
                          ${r.scope_kind}${r.project_scope_id
                            ? ` · project ${r.project_scope_id}`
                            : ''}
                          · ${tokenActionLabel(r.action)}
                        </span>
                      </li>
                    `
                  )}
                  ${hasHidden
                    ? html`
                        <li
                          class="intervention-rule-item intervention-rule-hidden"
                          data-testid="intervention-hidden-rules"
                        >
                          <sl-icon name="eye-slash" aria-hidden="true"></sl-icon>
                          <span>
                            ${hiddenCount > 0
                              ? `+ ${hiddenCount} additional hidden ${hiddenCount === 1 ? 'restriction' : 'restrictions'}`
                              : '+ additional hidden restriction'}
                          </span>
                        </li>
                      `
                    : nothing}
                </ul>
              </div>
            `
          : nothing}
      </li>
    `;
  }

  private renderInterventionsSection(): TemplateResult | typeof nothing {
    if (!this.operationalQuotasOn || this.interventions.length === 0) {
      return nothing;
    }
    return html`
      <section
        class="interventions-section"
        role="region"
        aria-label="Quota Interventions"
        data-testid="quota-interventions-section"
      >
        <div class="interventions-header">
          <sl-icon name="shield-exclamation" aria-hidden="true"></sl-icon>
          <h4>Quota Interventions (${this.interventions.length})</h4>
        </div>
        <ul class="interventions-list" role="list">
          ${this.interventions.map((iv) => this.renderInterventionCard(iv))}
        </ul>
      </section>
    `;
  }

  private getVisibleBudgets(): BudgetListItem[] {
    return this.budgets.filter((b) => {
      if (!this.pricingEnabled && isUsdBudget(b)) return false;
      if (!this.operationalQuotasOn && isQuotaBudget(b)) return false;
      return true;
    });
  }

  override render(): TemplateResult {
    const visibleBudgets = this.getVisibleBudgets();
    const showNonAdditive =
      this.nonAdditive || visibleBudgets.some((b) => hasGroupFields(b) && b.non_additive);

    return html`
      <div class="panel" data-testid="token-budgets-panel">
        <div class="panel-header">
          <div class="panel-title-row">
            <sl-icon name="speedometer2"></sl-icon>
            <h3>${this.heading}</h3>
          </div>
          <sl-button
            size="small"
            variant="text"
            ?disabled=${this.loading}
            data-testid="token-budgets-refresh-btn"
            @click=${() => this.requestRefresh()}
          >
            <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
            Refresh
          </sl-button>
        </div>

        ${showNonAdditive
          ? html`
              <sl-alert
                variant="primary"
                open
                class="non-additive-notice"
                data-testid="budget-non-additive-notice"
              >
                <sl-icon slot="icon" name="info-circle"></sl-icon>
                Pooled group budgets are shared across all effective members and are
                <strong>non-additive</strong> across overlapping groups (a member in multiple
                budgeted groups charges each pool independently).
              </sl-alert>
            `
          : nothing}
        ${this.inlineError
          ? html`
              <sl-alert
                variant="danger"
                open
                class="inline-error"
                data-testid="budget-inline-error"
              >
                ${this.inlineError}
              </sl-alert>
            `
          : nothing}
        ${this.loading
          ? html`
              <div class="loading-state">
                <sl-spinner></sl-spinner>
                <span>Loading budgets...</span>
              </div>
            `
          : this.error
            ? html`
                <sl-alert variant="danger" open data-testid="token-budgets-error">
                  ${this.error}
                </sl-alert>
              `
            : visibleBudgets.length === 0 &&
                (!this.operationalQuotasOn || this.interventions.length === 0)
              ? html`<div class="empty-state" data-testid="token-budgets-empty">
                  ${this.emptyMessage}
                </div>`
              : html`
                  ${this.renderInterventionsSection()}
                  ${visibleBudgets.length === 0
                    ? html`<div class="empty-state" data-testid="token-budgets-empty">
                        ${this.emptyMessage}
                      </div>`
                    : html`
                        <div class="budget-list">
                          ${visibleBudgets.map((b) => this.renderBudgetCard(b))}
                        </div>
                      `}
                `}
      </div>
      ${this.renderOverrideDialog()}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-token-budgets-panel': ScionTokenBudgetsPanel;
  }
}
