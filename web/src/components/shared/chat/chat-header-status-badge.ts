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
 * Agent activity badge for the conversation header.
 *
 * Shows icon plus state text on desktop/wide headers and collapses to a
 * compact 24×24px icon-only pill when `icon-only` is set (narrow/compact
 * headers).
 *
 * Lives in the lazy chat chunk rather than `scion-status-badge` (which is in
 * `assets/main.js`) so the entry bundle budget stays untouched and no other
 * page's status-badge behavior changes.
 */

import { LitElement, html, css, nothing, type PropertyValues } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { getStateDisplay } from '../../../shared/agent-state-display-core.js';
import type { StatusType } from '../status-badge.js';

/**
 * Emoji overrides applied ONLY in the icon-only conversation header badge so
 * every agent phase and activity state is visually distinguishable without
 * words, without altering `agent-state-display-core.ts` for other pages.
 */
export const ICON_ONLY_EMOJI_OVERRIDES: Partial<Record<StatusType, string>> = {
  initializing: '🌱',
  stopping: '🛑',
  quota_exhausted: '🪫',
};

/**
 * Return the icon or emoji glyph rendered by the icon-only header badge.
 */
export function resolveIconOnlyGlyph(status: StatusType): string {
  const override = ICON_ONLY_EMOJI_OVERRIDES[status];
  if (override) return override;
  const display = getStateDisplay(status);
  return display.emoji || display.icon || '';
}

@customElement('scion-chat-header-status-badge')
export class ScionChatHeaderStatusBadge extends LitElement {
  @property({ type: String })
  status: StatusType = 'neutral';

  @property({ type: String })
  label = '';

  @property({ type: String })
  tooltip = '';

  @property({ type: Boolean })
  showPulse = true;

  @property({ type: Boolean, attribute: 'icon-only', reflect: true })
  iconOnly = false;

  @state()
  private tooltipMounted = false;

  private tooltipTriggerActive = false;
  private mountingTooltip = false;

  protected override willUpdate(changed: PropertyValues<this>): void {
    if (changed.has('status') && !this.status) {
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
    if (this.tooltipMounted || this.mountingTooltip) return;
    this.mountingTooltip = true;
    this.tooltipMounted = true;
    try {
      await this.updateComplete;
      if (!this.isConnected) return;
      if (fromFocus) {
        this.shadowRoot?.querySelector<HTMLElement>('.badge')?.focus();
      }
      const tip = this.shadowRoot?.querySelector('sl-tooltip') as
        | (HTMLElement & { show?: () => Promise<void> | void; updateComplete?: Promise<unknown> })
        | null;
      if (tip) {
        await tip.updateComplete;
        if (this.isConnected && this.tooltipTriggerActive && typeof tip.show === 'function') {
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
      flex: none;
      max-width: 100%;
      min-width: 0;
    }

    sl-tooltip::part(body) {
      white-space: pre-line;
      text-align: left;
      max-width: 280px;
    }

    .badge {
      position: relative;
      display: inline-flex;
      align-items: center;
      justify-content: center;
      gap: 0.25rem;
      box-sizing: border-box;
      height: 24px;
      max-width: 14rem;
      padding: 0 0.5rem;
      border-radius: 9999px;
      font-size: 0.8125rem;
      font-weight: 500;
      line-height: 1;
      text-transform: capitalize;
      flex-shrink: 0;
      overflow: visible;
    }

    .badge.icon-only {
      width: 24px;
      max-width: none;
      padding: 0;
      gap: 0;
    }

    /* Expand interactive hit area to 44×44px around the 24×24px visual pill
       without inflating row 1 height or horizontal spacing. */
    .badge.icon-only::before {
      content: '';
      position: absolute;
      inset: -10px;
      border-radius: 9999px;
    }

    .badge:focus-visible {
      outline: 2px solid var(--scion-primary, #3b82f6);
      outline-offset: 2px;
    }

    .badge .emoji,
    .badge sl-icon {
      display: inline-block;
      flex-shrink: 0;
      font-size: 1em;
      line-height: 1;
    }

    .badge .label {
      min-width: 0;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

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

    .badge.pulse {
      animation: icon-only-pulse 2s infinite;
    }

    .badge.pulse.primary {
      --_pulse-color: var(--scion-primary, #3b82f6);
    }

    .badge.pulse.warning {
      --_pulse-color: var(--scion-warning-500, #f59e0b);
    }

    .badge.pulse.success {
      --_pulse-color: var(--scion-success-500, #22c55e);
    }

    .badge.pulse.danger {
      --_pulse-color: var(--scion-danger-500, #ef4444);
    }

    @keyframes icon-only-pulse {
      0% {
        box-shadow: 0 0 0 0
          color-mix(in srgb, var(--_pulse-color, var(--scion-primary, #3b82f6)) 45%, transparent);
      }
      70% {
        box-shadow: 0 0 0 5px transparent;
      }
      100% {
        box-shadow: 0 0 0 0 transparent;
      }
    }

    @media (prefers-reduced-motion: reduce) {
      .badge.pulse {
        animation: none;
      }
    }
  `;

  override render() {
    const stateDisplay = getStateDisplay(this.status);
    const displayLabel = this.label || stateDisplay.label || this.status.replace(/_/g, ' ');
    const emoji = this.iconOnly
      ? ICON_ONLY_EMOJI_OVERRIDES[this.status] || stateDisplay.emoji
      : stateDisplay.emoji;
    const icon = stateDisplay.icon;
    const shouldPulse = this.showPulse && stateDisplay.pulse;
    const tooltipContent = this.tooltip ? `${displayLabel}: ${this.tooltip}` : displayLabel;
    const ariaLabel = this.iconOnly ? tooltipContent : this.tooltip ? tooltipContent : nothing;

    const badge = html`
      <span
        part="badge"
        class="badge ${stateDisplay.variant} ${this.iconOnly ? 'icon-only' : ''} ${shouldPulse
          ? 'pulse'
          : ''}"
        role=${ariaLabel !== nothing ? 'img' : nothing}
        tabindex="0"
        aria-label=${ariaLabel}
        @pointerenter=${!this.tooltipMounted ? this.handleTooltipPointerEnter : nothing}
        @pointerleave=${!this.tooltipMounted ? this.handleTooltipPointerLeave : nothing}
        @focusin=${!this.tooltipMounted ? this.handleTooltipFocusIn : nothing}
        @focusout=${!this.tooltipMounted ? this.handleTooltipFocusOut : nothing}
      >
        ${emoji
          ? html`<span class="emoji" aria-hidden="true">${emoji}</span>`
          : icon
            ? html`<sl-icon name=${icon} aria-hidden="true"></sl-icon>`
            : nothing}${this.iconOnly ? nothing : html`<span class="label">${displayLabel}</span>`}
      </span>
    `;

    if (this.tooltipMounted) {
      return html`<sl-tooltip .content=${tooltipContent} hoist>${badge}</sl-tooltip>`;
    }
    return badge;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-chat-header-status-badge': ScionChatHeaderStatusBadge;
  }
}
