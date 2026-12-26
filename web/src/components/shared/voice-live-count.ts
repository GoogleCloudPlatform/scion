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
 * Pending Live updates count for the header's opened mode dropdown. Lazy so the
 * proactive store stays out of the entry bundle. Presentation only: it has no
 * click target and never marks updates read.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, state } from 'lit/decorators.js';

import { getVoiceProactiveStore } from '../../client/voice-proactive.js';

@customElement('scion-voice-live-count')
export class ScionVoiceLiveCount extends LitElement {
  static override styles = css`
    :host([hidden]) {
      display: none;
    }

    :host {
      display: inline-flex;
      align-items: center;
    }

    .hint-pad {
      visibility: hidden;
      margin-left: 0.5rem;
      font-size: 0.75rem;
    }

    .count-badge {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      min-width: 18px;
      height: 18px;
      padding: 0 5px;
      box-sizing: border-box;
      border-radius: var(--scion-radius-full, 9999px);
      background: var(--scion-primary, #3b82f6);
      color: var(--scion-primary-text, #ffffff);
      font-size: 0.6875rem;
      font-weight: 700;
      line-height: 1;
    }
  `;

  @state()
  private count = 0;

  private unsubscribe: (() => void) | null = null;

  override connectedCallback(): void {
    super.connectedCallback();
    this.unsubscribe = getVoiceProactiveStore().subscribe((s) => {
      this.count = Math.max(0, s.unreadPendingCount);
    });
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.unsubscribe?.();
    this.unsubscribe = null;
  }

  protected override render(): TemplateResult | typeof nothing {
    this.toggleAttribute('hidden', this.count <= 0);
    if (this.count <= 0) return nothing;
    const text = this.count > 99 ? '99+' : String(this.count);
    // Chat's shortcut hint follows its badge; reserve the same width so the
    // counts line up in the menu.
    const hint = (this.getRootNode() as ParentNode)
      .querySelector?.('sl-menu-item[value="chat"] .mode-shortcut')
      ?.textContent?.trim();
    return html`<span
        class="count-badge"
        aria-label=${`${this.count} pending Live update${this.count === 1 ? '' : 's'}`}
        >${text}</span
      >${hint ? html`<span class="hint-pad" aria-hidden="true">${hint}</span>` : nothing}`;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-voice-live-count': ScionVoiceLiveCount;
  }
}
