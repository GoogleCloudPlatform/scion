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
 * Status Badge Component
 *
 * Displays status indicators with appropriate colors and icons
 */

import { LitElement, html, css, nothing, type PropertyValues } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { getStateDisplay } from '../../shared/agent-state-display-core.js';
import type { StatusVariant } from '../../shared/agent-state-display-core.js';

/**
 * Supported status types
 */
export type StatusType =
  | 'running'
  | 'stopped'
  | 'provisioning'
  | 'cloning'
  | 'starting'
  | 'stopping'
  | 'error'
  | 'healthy'
  | 'unhealthy'
  | 'pending'
  | 'active'
  | 'inactive'
  | 'success'
  | 'warning'
  | 'danger'
  | 'info'
  | 'neutral'
  // Agent lifecycle phases
  | 'created'
  | 'suspended'
  // Agent activity states
  | 'initializing'
  | 'working'
  | 'thinking'
  | 'executing'
  | 'waiting_for_input'
  | 'blocked'
  | 'idle'
  | 'completed'
  | 'limits_exceeded'
  | 'harness_error'
  | 'quota_exhausted'
  | 'degenerate_output'
  | 'stalled'
  | 'offline';

/**
 * Status configuration with variant and icon
 */
interface StatusConfig {
  variant: StatusVariant;
  icon?: string;
  emoji?: string;
  pulse?: boolean;
  label?: string;
}

/**
 * Statuses that are NOT agent phases/activities (health, semantic, general).
 * These don't have emoji since they aren't agent states.
 */
const NON_AGENT_STATUS_MAP: Partial<Record<StatusType, StatusConfig>> = {
  // Health statuses
  healthy: { variant: 'success', icon: 'check-circle', pulse: false },
  unhealthy: { variant: 'danger', icon: 'x-circle', pulse: false },

  // General statuses
  pending: { variant: 'warning', icon: 'clock', pulse: true },
  active: { variant: 'success', icon: 'circle-fill', pulse: false },
  inactive: { variant: 'neutral', icon: 'circle', pulse: false },

  // Semantic statuses
  success: { variant: 'success', pulse: false },
  warning: { variant: 'warning', pulse: false },
  danger: { variant: 'danger', pulse: false },
  info: { variant: 'primary', pulse: false },
  neutral: { variant: 'neutral', pulse: false },
};

/**
 * Resolve a StatusType to its visual configuration.
 * Agent phases/activities are looked up from the shared definition file;
 * non-agent statuses use the local fallback map.
 */
function resolveStatusConfig(status: StatusType): StatusConfig {
  // Try the shared agent-state definitions first
  const stateDisplay = getStateDisplay(status);
  if (stateDisplay.icon) {
    const config: StatusConfig = {
      variant: stateDisplay.variant,
      icon: stateDisplay.icon,
      emoji: stateDisplay.emoji,
      pulse: stateDisplay.pulse,
    };
    if (stateDisplay.label !== undefined) {
      config.label = stateDisplay.label;
    }
    return config;
  }
  // Fall back to non-agent statuses
  return NON_AGENT_STATUS_MAP[status] || { variant: 'neutral', pulse: false };
}

@customElement('scion-status-badge')
export class ScionStatusBadge extends LitElement {
  /**
   * The status to display
   */
  @property({ type: String })
  status: StatusType = 'neutral';

  /**
   * Optional custom label (defaults to capitalized status)
   */
  @property({ type: String })
  label = '';

  /**
   * Size variant
   */
  @property({ type: String })
  size: 'small' | 'medium' | 'large' = 'medium';

  /**
   * Whether to show the status icon
   */
  @property({ type: Boolean })
  showIcon = true;

  /**
   * Whether to show a pulsing indicator for active states
   */
  @property({ type: Boolean })
  showPulse = true;

  /**
   * Optional accessible tooltip text. When set, makes the badge
   * keyboard-focusable with an aria-label and lazily wraps it in a hoisted
   * sl-tooltip on first pointerenter or focusin.
   */
  @property({ type: String })
  tooltip = '';

  /**
   * Defers mounting sl-tooltip until first hover or focus so pages with many
   * status badges do not pay sl-tooltip's shadow DOM cost on initial render.
   */
  @state()
  private tooltipMounted = false;

  private tooltipTriggerActive = false;
  private mountingTooltip = false;

  protected override willUpdate(changed: PropertyValues<this>): void {
    if (changed.has('tooltip') && !this.tooltip) {
      this.tooltipMounted = false;
      this.tooltipTriggerActive = false;
    }
  }

  private handleTooltipPointerEnter = (): void => {
    this.tooltipTriggerActive = true;
    void this.activateTooltip(false);
  };

  private handleTooltipPointerLeave = (): void => {
    this.tooltipTriggerActive = false;
  };

  private handleTooltipFocusIn = (): void => {
    this.tooltipTriggerActive = true;
    void this.activateTooltip(true);
  };

  private handleTooltipFocusOut = (): void => {
    if (!this.mountingTooltip) {
      this.tooltipTriggerActive = false;
    }
  };

  private async activateTooltip(fromFocus: boolean): Promise<void> {
    if (this.tooltipMounted || this.mountingTooltip || !this.tooltip) {
      return;
    }
    this.mountingTooltip = true;
    this.tooltipMounted = true;
    try {
      await this.updateComplete;
      if (!this.isConnected || !this.tooltip) {
        return;
      }
      if (fromFocus) {
        this.shadowRoot?.querySelector<HTMLElement>('.badge')?.focus();
      }
      const tip = this.shadowRoot?.querySelector('sl-tooltip') as
        | (HTMLElement & { show?: () => Promise<void> | void; updateComplete?: Promise<unknown> })
        | null;
      if (tip) {
        await tip.updateComplete;
        if (
          this.isConnected &&
          this.tooltip &&
          this.tooltipTriggerActive &&
          typeof tip.show === 'function'
        ) {
          void tip.show();
        }
      }
    } finally {
      this.mountingTooltip = false;
    }
  }

  static override styles = css`
    :host {
      display: inline-flex;
      max-width: 100%;
      min-width: 0;
    }

    sl-tooltip::part(body) {
      white-space: pre-line;
      text-align: left;
      max-width: 280px;
    }

    .badge {
      display: inline-block;
      max-width: 100%;
      min-width: 0;
      box-sizing: border-box;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
      vertical-align: middle;
      line-height: 1.25;
      padding: 0.25rem 0.625rem;
      border-radius: 9999px;
      font-weight: 500;
      text-transform: capitalize;
    }

    .badge:focus-visible {
      outline: 2px solid var(--scion-primary, #3b82f6);
      outline-offset: 2px;
    }

    /* Size variants */
    .badge.small {
      font-size: 0.8125rem;
      padding: 0.125rem 0.5rem;
      gap: 0.25rem;
    }

    .badge.medium {
      font-size: 0.875rem;
    }

    .badge.large {
      font-size: 1rem;
      padding: 0.375rem 0.75rem;
    }

    .badge sl-icon {
      display: inline-block;
      font-size: 1.125em;
      vertical-align: -0.15em;
      margin-inline-end: 0.375rem;
    }

    .badge .emoji {
      display: inline-block;
      font-size: 1.125em;
      line-height: 1;
      vertical-align: -0.1em;
      margin-inline-end: 0.375rem;
    }

    .badge.small sl-icon,
    .badge.small .emoji {
      font-size: 1em;
      margin-inline-end: 0.25rem;
    }

    .badge.large sl-icon,
    .badge.large .emoji {
      font-size: 1.25em;
    }

    /* Variant colors */
    .badge.success {
      background: var(--scion-badge-success-bg, #dcfce7);
      color: var(--scion-badge-success-text, #166534);
    }

    .badge.warning {
      background: var(--scion-badge-warning-bg, #fef3c7);
      color: var(--scion-badge-warning-text, #92400e);
    }

    .badge.danger {
      background: var(--scion-badge-danger-bg, #fee2e2);
      color: var(--scion-badge-danger-text, #991b1b);
    }

    .badge.primary {
      background: var(--scion-badge-primary-bg, #dbeafe);
      color: var(--scion-badge-primary-text, #1e40af);
    }

    .badge.neutral {
      background: var(--scion-badge-neutral-bg, #e2e8f0);
      color: var(--scion-badge-neutral-text, #1e293b);
    }

    /* Pulse indicator */
    .pulse {
      position: relative;
    }

    .pulse::before {
      content: '';
      position: absolute;
      left: 0.5rem;
      top: 50%;
      transform: translateY(-50%);
      width: 0.375rem;
      height: 0.375rem;
      border-radius: 50%;
      animation: pulse 2s infinite;
    }

    .pulse.success::before {
      background: var(--scion-success-500, #22c55e);
      box-shadow: 0 0 0 0 var(--scion-success-400, #4ade80);
    }

    .pulse.warning::before {
      background: var(--scion-warning-500, #f59e0b);
      box-shadow: 0 0 0 0 var(--scion-warning-400, #fbbf24);
    }

    .pulse.danger::before {
      background: var(--scion-danger-500, #ef4444);
      box-shadow: 0 0 0 0 var(--scion-danger-400, #f87171);
    }

    @keyframes pulse {
      0% {
        box-shadow:
          0 0 0 0 color-mix(in srgb, var(--scion-status-success, #22c55e) 50%, transparent),
          0 0 0 0 color-mix(in srgb, var(--scion-status-success, #22c55e) 30%, transparent);
      }
      70% {
        box-shadow:
          0 0 0 6px transparent,
          0 0 0 10px transparent;
      }
      100% {
        box-shadow:
          0 0 0 0 transparent,
          0 0 0 0 transparent;
      }
    }
  `;

  override render() {
    const config = resolveStatusConfig(this.status);
    const displayLabel = this.label || config.label || this.status.replace(/_/g, ' ');
    const shouldPulse = this.showPulse && config.pulse;
    const hasTooltip = !!this.tooltip;
    const mountTooltip = hasTooltip && this.tooltipMounted;

    const badge = html`
      <span
        part="badge"
        class="badge ${config.variant} ${this.size} ${shouldPulse ? 'pulse' : ''}"
        tabindex=${hasTooltip ? '0' : nothing}
        title=${hasTooltip ? nothing : displayLabel}
        aria-label=${hasTooltip ? `${displayLabel}: ${this.tooltip}` : nothing}
        @pointerenter=${hasTooltip && !mountTooltip ? this.handleTooltipPointerEnter : nothing}
        @pointerleave=${hasTooltip && !mountTooltip ? this.handleTooltipPointerLeave : nothing}
        @focusin=${hasTooltip && !mountTooltip ? this.handleTooltipFocusIn : nothing}
        @focusout=${hasTooltip && !mountTooltip ? this.handleTooltipFocusOut : nothing}
      >
        ${config.emoji
          ? html`<span class="emoji" aria-hidden="true">${config.emoji}</span>`
          : this.showIcon && config.icon
            ? html`<sl-icon name="${config.icon}" aria-hidden="true"></sl-icon>`
            : ''}${displayLabel}
      </span>
    `;

    if (mountTooltip) {
      return html`<sl-tooltip .content=${this.tooltip} hoist>${badge}</sl-tooltip>`;
    }
    return badge;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-status-badge': ScionStatusBadge;
  }
}
