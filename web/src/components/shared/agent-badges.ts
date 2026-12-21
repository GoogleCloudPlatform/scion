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
 * Agent badges (ptone/scion#5503, ptone/scion#12252, ptone/scion#12434): a
 * harness vendor mark and/or a model size chip, shown in the upper-left of an
 * agent card, table row or graph node when the Hub Appearance
 * `agent_harness_badge` and/or `agent_model_badge` settings are on. It renders
 * nothing while both settings are off.
 *
 * Kept cheap for long lists: no fetches (it reads only fields already on the
 * list row), no sl-tooltip (a native title carries the tooltip), one
 * cached image per vendor (a content-hashed file, not a data URI), and hosts
 * create it only while the setting is on (see {@link agentBadges}). The
 * row is a flex container, so a second badge (a model vendor) can be added
 * after the size chip later.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property } from 'lit/decorators.js';
import type { Agent } from '../../shared/types.js';
import { agentBadgeView, agentHarnessName } from '../../shared/agent-badges.js';
import {
  agentHarnessBadgeEnabled,
  agentModelBadgeEnabled,
  BRANDING_UPDATED_EVENT,
  getCustomHarnessIconUrl,
} from '../../client/branding.js';

@customElement('scion-agent-badges')
export class ScionAgentBadges extends LitElement {
  /** The hub's `harnessVendor`; empty for a custom or unresolved harness. */
  @property()
  vendor = '';

  /** The hub's `modelSize` alias; empty when the agent has none. */
  @property()
  size = '';

  /** The harness name, when the row carries it (full rows only). */
  @property()
  harness = '';

  static override styles = css`
    :host {
      display: inline-flex;
      flex: none;
      vertical-align: middle;
    }

    :host([hidden]) {
      display: none;
    }

    .badges {
      display: inline-flex;
      align-items: center;
      gap: 3px;
      line-height: 1;
    }

    /* 16 CSS px; the image is 32x32 or 64x64 for HiDPI screens. */
    .mark {
      display: block;
      width: 16px;
      height: 16px;
      object-fit: contain;
      flex: none;
    }

    .size {
      box-sizing: border-box;
      display: inline-flex;
      align-items: center;
      height: 16px;
      padding: 0 4px;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--sl-color-neutral-300, #d4d4d8);
      background: var(--sl-color-neutral-100, #f4f4f5);
      color: var(--sl-color-neutral-700, #3f3f46);
      font-size: 10px;
      font-weight: 600;
      font-family: var(--sl-font-sans, sans-serif);
    }
  `;

  private readonly onBrandingUpdated = (): void => {
    this.requestUpdate();
  };

  override connectedCallback(): void {
    super.connectedCallback();
    if (typeof window !== 'undefined') {
      window.addEventListener(BRANDING_UPDATED_EVENT, this.onBrandingUpdated);
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    if (typeof window !== 'undefined') {
      window.removeEventListener(BRANDING_UPDATED_EVENT, this.onBrandingUpdated);
    }
  }

  override render(): TemplateResult | typeof nothing {
    const showHarness = agentHarnessBadgeEnabled();
    const showModel = agentModelBadgeEnabled();
    if (!showHarness && !showModel) return nothing;
    const customIconUrl = showHarness ? getCustomHarnessIconUrl(this.harness) : undefined;
    const view = agentBadgeView(this.vendor, this.size, this.harness, customIconUrl, {
      showHarness,
      showModel,
    });
    if (!showHarness && !view.size) return nothing;
    const { mark } = view;
    // role="img" with the full label: assistive tech reads it once and treats
    // the children (the mark's alt text, the chip text) as presentational.
    return html`<span class="badges" role="img" aria-label=${view.title} title=${view.title}
      >${showHarness
        ? html`<img
            class="mark"
            src=${mark.src}
            width="16"
            height="16"
            referrerpolicy="no-referrer"
            alt=${mark.label}
          />`
        : nothing}${view.size ? html`<span class="size">${view.size.chip}</span>` : nothing}</span
    >`;
  }
}

/**
 * The badges for `agent`. Hosts call this only while at least one of the
 * Appearance `agent_harness_badge` / `agent_model_badge` settings is on (read
 * once per host render), so a list with both badges off creates no badge
 * elements at all.
 */
export function agentBadges(agent: Agent): TemplateResult {
  return html`<scion-agent-badges
    vendor=${agent.harnessVendor ?? ''}
    size=${agent.modelSize ?? ''}
    harness=${agentHarnessName(agent) ?? ''}
  ></scion-agent-badges>`;
}

/**
 * Composite agent Type display (ptone/scion#12433): renders
 * `[harness badge] [template name] [model size badge]`, honoring the
 * independent Hub Appearance `agent_harness_badge` and `agent_model_badge`
 * settings. When `fallback-icon` is set and the harness badge is off, keeps
 * the `code-square` template icon (used on card and detail views).
 */
@customElement('scion-agent-type')
export class ScionAgentType extends LitElement {
  /** The hub's `harnessVendor`; empty for a custom or unresolved harness. */
  @property()
  vendor = '';

  /** The hub's `modelSize` alias; empty when the agent has none. */
  @property()
  size = '';

  /** The harness name, when the row carries it. */
  @property()
  harness = '';

  /** The agent's template name. */
  @property()
  template = '';

  /** Whether to show the `code-square` icon when the harness badge is off. */
  @property({ type: Boolean, attribute: 'fallback-icon' })
  fallbackIcon = false;

  static override styles = css`
    :host {
      display: inline-flex;
      align-items: center;
      min-width: 0;
      max-width: 100%;
      vertical-align: middle;
    }

    :host([hidden]) {
      display: none;
    }

    .agent-type {
      display: inline-flex;
      align-items: center;
      gap: 5px;
      min-width: 0;
      max-width: 100%;
      line-height: 1.25;
    }

    /* 16 CSS px; the image is 32x32 or 64x64 for HiDPI screens. */
    .mark {
      display: block;
      width: 16px;
      height: 16px;
      object-fit: contain;
      flex: none;
    }

    sl-icon {
      font-size: 0.875rem;
      opacity: 0.7;
      flex: none;
    }

    .template {
      min-width: 0;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .size {
      box-sizing: border-box;
      display: inline-flex;
      align-items: center;
      height: 16px;
      padding: 0 4px;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--sl-color-neutral-300, #d4d4d8);
      background: var(--sl-color-neutral-100, #f4f4f5);
      color: var(--sl-color-neutral-700, #3f3f46);
      font-size: 10px;
      font-weight: 600;
      font-family: var(--sl-font-sans, sans-serif);
      line-height: 1;
      flex: none;
    }
  `;

  private readonly onBrandingUpdated = (): void => {
    this.requestUpdate();
  };

  override connectedCallback(): void {
    super.connectedCallback();
    if (typeof window !== 'undefined') {
      window.addEventListener(BRANDING_UPDATED_EVENT, this.onBrandingUpdated);
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    if (typeof window !== 'undefined') {
      window.removeEventListener(BRANDING_UPDATED_EVENT, this.onBrandingUpdated);
    }
  }

  override render(): TemplateResult | typeof nothing {
    const showHarness = agentHarnessBadgeEnabled();
    const showModel = agentModelBadgeEnabled();
    const customIconUrl = showHarness ? getCustomHarnessIconUrl(this.harness) : undefined;
    const view = agentBadgeView(this.vendor, this.size, this.harness, customIconUrl, {
      showHarness,
      showModel,
    });
    const hasLeading = showHarness || this.fallbackIcon;
    const hasTemplate = Boolean(this.template);
    const hasSize = Boolean(view.size);
    if (!hasLeading && !hasTemplate && !hasSize) return nothing;
    return html`<span class="agent-type"
      >${showHarness
        ? html`<img
            class="mark"
            src=${view.mark.src}
            width="16"
            height="16"
            referrerpolicy="no-referrer"
            alt=${view.mark.label}
            title=${view.harnessTitle}
          />`
        : this.fallbackIcon
          ? html`<sl-icon name="code-square" aria-hidden="true"></sl-icon>`
          : nothing}${hasTemplate
        ? html`<span class="template">${this.template}</span>`
        : nothing}${view.size
        ? html`<span class="size" title=${view.modelTitle ?? ''}>${view.size.chip}</span>`
        : nothing}</span
    >`;
  }
}

/**
 * The composite Type element for `agent`. Hosts call this only while at least
 * one of the Appearance `agent_harness_badge` / `agent_model_badge` settings
 * is on (read once per host render), so views with both badges off create no
 * extra elements.
 */
export function agentType(agent: Agent, options?: { fallbackIcon?: boolean }): TemplateResult {
  return html`<scion-agent-type
    vendor=${agent.harnessVendor ?? ''}
    size=${agent.modelSize ?? ''}
    harness=${agentHarnessName(agent) ?? ''}
    template=${agent.template ?? ''}
    ?fallback-icon=${options?.fallbackIcon ?? false}
  ></scion-agent-type>`;
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-agent-badges': ScionAgentBadges;
    'scion-agent-type': ScionAgentType;
  }
}
