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
 * Advanced rules (CEL-only GitHub triggers) and Recent activity link for the
 * Project GitHub Automation tab (M5.3b, M5 design §3.2 & §3.2a).
 *
 * Displays `github` triggers without a `Match.Form` read-only with a link to
 * edit them on the Triggers page, plus a link to Triggers → Events filtered to
 * source `github`.
 *
 * Gated on `githubTriggersEnabled()`: renders nothing while `hub.github_triggers`
 * (or `hub.triggers`) is off.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import {
  FEATURE_FLAGS_CHANGED_EVENT,
  githubTriggersEnabled,
} from '../../../utils/feature-flags.js';
import { DisplayZoneController } from '../../../utils/display-zone-controller.js';
import { formatRelative } from '../../../utils/time.js';
import { resourceStyles } from '../../shared/resource-styles.js';
import { getTriggerActions, type TriggerDefinition, type TriggerMatchRuleSpec } from '../types.js';
import '../where-editor.js';
import { GITHUB_SOURCE_KIND } from './constants.js';

@customElement('scion-github-advanced-rules')
export class ScionGithubAdvancedRules extends LitElement {
  readonly _zone = new DisplayZoneController(this);

  @property({ type: String })
  projectId = '';

  @property({ attribute: false })
  rules: TriggerDefinition[] = [];

  @property({ type: Boolean })
  loading = false;

  @state() private enabled = false;

  private boundOnFlagsChanged = (): void => {
    const next = githubTriggersEnabled();
    if (next !== this.enabled) {
      this.enabled = next;
    }
  };

  static override styles = [
    resourceStyles,
    css`
      :host {
        display: flex;
        flex-direction: column;
        gap: 1rem;
      }

      .section-card {
        background: var(--scion-surface);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius-lg);
        padding: 1.25rem;
      }

      .card-header {
        display: flex;
        align-items: center;
        justify-content: space-between;
        flex-wrap: wrap;
        gap: 0.75rem;
        margin-bottom: 0.75rem;
      }

      .card-header-left {
        display: flex;
        align-items: center;
        flex-wrap: wrap;
        gap: 0.5rem;
      }

      .card-header h2 {
        margin: 0;
        font-size: 1.0625rem;
        font-weight: 600;
        color: var(--scion-text);
      }

      .count-chip {
        font-size: 0.75rem;
        padding: 0.125rem 0.5rem;
        border-radius: var(--scion-radius-full, 9999px);
        background: var(--scion-bg-subtle);
        color: var(--scion-text-muted);
        border: 1px solid var(--scion-border);
      }

      .rule-name {
        font-weight: 600;
        color: var(--scion-text);
      }

      .rule-meta {
        font-size: 0.75rem;
        color: var(--scion-text-muted);
        margin-top: 0.25rem;
      }

      .cel-details {
        margin-top: 0.5rem;
      }

      .status-meta {
        font-size: 0.75rem;
        color: var(--scion-text-muted);
        margin-top: 0.25rem;
      }

      .actions-cell {
        white-space: nowrap;
        text-align: right;
      }

      .triggers-link {
        display: inline-flex;
        align-items: center;
        gap: 0.375rem;
        color: var(--scion-primary);
        text-decoration: none;
        font-size: 0.875rem;
        font-weight: 500;
      }

      .triggers-link:hover {
        text-decoration: underline;
      }

      .empty-hint {
        margin: 0;
        font-size: 0.875rem;
        color: var(--scion-text-muted);
      }

      .recent-activity-card {
        display: flex;
        align-items: center;
        justify-content: space-between;
        flex-wrap: wrap;
        gap: 0.75rem;
        background: var(--scion-surface);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius-lg);
        padding: 1rem 1.25rem;
      }

      .recent-activity-left {
        display: flex;
        align-items: center;
        gap: 0.625rem;
        color: var(--scion-text);
        font-size: 0.875rem;
      }

      .recent-activity-left sl-icon {
        color: var(--scion-text-muted);
        font-size: 1.125rem;
      }
    `,
  ];

  override connectedCallback(): void {
    super.connectedCallback();
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFlagsChanged);
    this.enabled = githubTriggersEnabled();
  }

  override disconnectedCallback(): void {
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFlagsChanged);
    super.disconnectedCallback();
  }

  private get triggersRulesHref(): string {
    return `/projects/${encodeURIComponent(this.projectId)}/triggers?tab=rules`;
  }

  private get recentActivityHref(): string {
    return `/projects/${encodeURIComponent(this.projectId)}/triggers?tab=events&source=${encodeURIComponent(GITHUB_SOURCE_KIND)}`;
  }

  private extractCelRules(tr: TriggerDefinition): TriggerMatchRuleSpec[] {
    if (tr.match?.rules && tr.match.rules.length > 0) {
      return tr.match.rules.map((r) => ({ dialect: r.dialect, expr: r.expr }));
    }
    if (tr.match?.expr) {
      return [{ dialect: tr.match.dialect || 'cel', expr: tr.match.expr }];
    }
    return [];
  }

  private formatActionSummary(tr: TriggerDefinition): string {
    const actions = getTriggerActions(tr);
    if (actions.length === 0) return '—';
    const first = actions[0];
    const suffix = actions.length > 1 ? ` (+${actions.length - 1} more)` : '';
    if (first.type === 'dispatch_agent') {
      return `Start agent (${first.template || 'default'})${suffix}`;
    }
    if (first.type === 'message') {
      return `Message ${first.agentName || first.agentId || 'agent'}${suffix}`;
    }
    return `${first.type}${suffix}`;
  }

  override render() {
    if (!this.enabled) {
      return nothing;
    }

    const rules = Array.isArray(this.rules) ? this.rules : [];

    return html`
      <div class="section-card" data-testid="github-advanced-rules">
        <div class="card-header">
          <div class="card-header-left">
            <h2>Advanced rules</h2>
            <span class="count-chip" data-testid="advanced-rules-count">${rules.length}</span>
          </div>
          ${this.projectId
            ? html`
                <a
                  class="triggers-link"
                  href=${this.triggersRulesHref}
                  data-testid="manage-advanced-rules-link"
                >
                  Open Triggers page
                  <sl-icon name="box-arrow-up-right"></sl-icon>
                </a>
              `
            : nothing}
        </div>

        ${this.loading && rules.length === 0
          ? html`
              <div class="loading-state" data-testid="advanced-rules-loading">
                <sl-spinner></sl-spinner>
                <p>Loading advanced rules...</p>
              </div>
            `
          : rules.length === 0
            ? html`
                <p class="empty-hint" data-testid="advanced-rules-empty">
                  No hand-written CEL GitHub rules in this project. Custom CEL rules authored on the
                  Triggers page appear here read-only.
                </p>
              `
            : html`
                <div class="table-container">
                  <table data-testid="advanced-rules-table">
                    <thead>
                      <tr>
                        <th>Rule</th>
                        <th>Action</th>
                        <th>Status</th>
                        <th></th>
                      </tr>
                    </thead>
                    <tbody>
                      ${rules.map((tr) => {
                        const celRules = this.extractCelRules(tr);
                        const typesText =
                          tr.match?.types && tr.match.types.length > 0
                            ? tr.match.types.join(', ')
                            : 'all GitHub events';
                        return html`
                          <tr data-testid="advanced-rule-row" data-rule-id=${tr.id}>
                            <td>
                              <div class="rule-name">${tr.name}</div>
                              <div class="rule-meta">hand-written CEL · ${typesText}</div>
                              ${celRules.length > 0
                                ? html`
                                    <sl-details
                                      class="cel-details"
                                      summary="View CEL"
                                      data-testid="advanced-rule-cel-details"
                                    >
                                      <scion-trigger-where-editor
                                        .rules=${celRules}
                                        .readonly=${true}
                                      ></scion-trigger-where-editor>
                                    </sl-details>
                                  `
                                : nothing}
                            </td>
                            <td>${this.formatActionSummary(tr)}</td>
                            <td>
                              <sl-badge variant=${tr.status === 'active' ? 'success' : 'neutral'}>
                                ${tr.status}
                              </sl-badge>
                              ${tr.lastFireAt
                                ? html`<div class="status-meta">
                                    ${formatRelative(tr.lastFireAt)}
                                  </div>`
                                : nothing}
                            </td>
                            <td class="actions-cell">
                              <a
                                class="triggers-link"
                                href=${this.triggersRulesHref}
                                data-testid="edit-advanced-rule-link"
                              >
                                Edit on Triggers page
                                <sl-icon name="box-arrow-up-right"></sl-icon>
                              </a>
                            </td>
                          </tr>
                        `;
                      })}
                    </tbody>
                  </table>
                </div>
              `}
      </div>

      ${this.projectId
        ? html`
            <div class="recent-activity-card" data-testid="github-recent-activity">
              <div class="recent-activity-left">
                <sl-icon name="clock-history"></sl-icon>
                <span>Recent trigger events and delivery history</span>
              </div>
              <a
                class="triggers-link"
                href=${this.recentActivityHref}
                data-testid="recent-activity-link"
              >
                View trigger events
                <sl-icon name="box-arrow-up-right"></sl-icon>
              </a>
            </div>
          `
        : nothing}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-github-advanced-rules': ScionGithubAdvancedRules;
  }
}
