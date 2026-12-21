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
 * Chat system line component.
 *
 * Renders system/state-change messages in a centered, muted style.
 * Used for agent state transitions and other non-conversational events.
 */

import { LitElement, html, css } from 'lit';
import { customElement, property } from 'lit/decorators.js';
import { formatInstant, formatInstantWithZone } from '../../../utils/time.js';
import { DisplayZoneController } from '../../../utils/display-zone-controller.js';
import { resolveRenderableAvatar } from '../avatars/resolve.js';
import type { ResolvedAgentAvatar } from '../../../shared/types.js';
import '../avatars/agent-avatar.js';
import './chat-avatar.js';

@customElement('scion-chat-system-line')
export class ScionChatSystemLine extends LitElement {
  /**
   * Re-renders this line when the effective display zone changes (review
   * R2-1).
   */
  readonly _zone = new DisplayZoneController(this);

  /** The system message text. */
  @property()
  message = '';

  /** Timestamp for the event. */
  @property()
  timestamp = '';

  /** Optional category icon name (from metadata.system_category). */
  @property()
  category = '';

  /** Layout variant: centered default system line or left-aligned participant event. */
  @property({ reflect: true })
  variant: 'default' | 'participant' = 'default';

  /** Optional resolved avatar for participant-variant agent entries. */
  @property({ attribute: false })
  agentAvatar?: ResolvedAgentAvatar;

  /** Display name / slug for fallback avatar initials in participant variant. */
  @property({ attribute: 'avatar-name' })
  avatarName = '';

  /** Deterministic color seed (principal ID) for fallback avatar in participant variant. */
  @property({ attribute: 'avatar-seed' })
  avatarSeed = '';

  static override styles = css`
    :host {
      display: block;
      padding: 0.25rem 1rem;
    }

    .system-line {
      display: flex;
      align-items: center;
      justify-content: center;
      gap: 0.5rem;
      padding: 0.375rem 0.75rem;
      font-size: var(--chat-fs-base);
      color: var(--scion-text-muted, #64748b);
      text-align: center;
    }

    .system-line.participant {
      justify-content: flex-start;
      text-align: left;
      font-size: var(--chat-fs-sm);
      padding: 0.25rem 0.25rem;
    }

    .participant-avatar {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      flex-shrink: 0;
    }

    .system-line sl-icon {
      font-size: var(--chat-fs-base);
      flex-shrink: 0;
    }

    .system-text {
      line-height: 1.4;
    }

    .system-time {
      font-size: var(--chat-fs-sm);
      opacity: 0.7;
      white-space: nowrap;
    }
  `;

  override render() {
    const timeStr = this.formatTime();

    if (this.variant === 'participant') {
      const resolved = resolveRenderableAvatar(this.agentAvatar);
      const fallbackName = this.avatarName || '?';
      const seed = this.avatarSeed || fallbackName;
      return html`
        <div class="system-line participant">
          <span class="participant-avatar" aria-hidden="true">
            ${resolved
              ? html`<scion-agent-avatar
                  family=${resolved.family}
                  version=${resolved.version ?? ''}
                  body=${resolved.body}
                  finish=${resolved.finish}
                  .manifest=${resolved.manifest ?? null}
                  placement="message"
                  size="20"
                  state="static"
                  phase-seed=${seed}
                ></scion-agent-avatar>`
              : html`<scion-chat-avatar
                  name=${fallbackName}
                  color-seed=${seed}
                  size="20"
                ></scion-chat-avatar>`}
          </span>
          <span class="system-text">${this.message}</span>
          ${timeStr
            ? html`<span class="system-time" title=${this.formatTimeTitle()}>${timeStr}</span>`
            : null}
        </div>
      `;
    }

    const iconName = this.getCategoryIcon();

    return html`
      <div class="system-line">
        ${iconName ? html`<sl-icon name=${iconName}></sl-icon>` : null}
        <span class="system-text">${this.message}</span>
        ${timeStr
          ? html`<span class="system-time" title=${this.formatTimeTitle()}>${timeStr}</span>`
          : null}
      </div>
    `;
  }

  private getCategoryIcon(): string {
    switch (this.category) {
      case 'lifecycle':
        return 'arrow-repeat';
      case 'error':
        return 'exclamation-triangle';
      case 'config':
        return 'gear';
      default:
        return 'info-circle';
    }
  }

  private formatTime(): string {
    if (!this.timestamp) return '';
    return formatInstant(this.timestamp, 'time');
  }

  /** Full instant plus zone label for the `.system-time` tooltip (review R1-3, AC4). */
  private formatTimeTitle(): string {
    if (!this.timestamp) return '';
    return formatInstantWithZone(this.timestamp);
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-chat-system-line': ScionChatSystemLine;
  }
}
