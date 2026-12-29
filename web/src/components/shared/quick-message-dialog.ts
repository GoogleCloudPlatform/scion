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
 * Quick-message dialog component.
 *
 * A modal dialog for sending a quick message to an agent. Opened by message
 * buttons on the agent detail page, agent list view, and graph/tree view.
 * Always sends as formatted, no urgent toggle.
 *
 * When native chat is available, the dialog shows two halves:
 * 1. A target conversation picker with the agent DM selected by default,
 *    followed by the viewer's shared conversations with the agent from
 *    `GET /api/v1/conversations?agent_id=…` (same order and visibility as the
 *    agent detail Messages tab). Each native row includes a popout button that
 *    opens that conversation in chat, carrying any unsent text into its draft.
 * 2. The message box and Cancel / Send actions targeting the selected
 *    conversation.
 *
 * When native chat is unavailable, the dialog falls back to send-only mode.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { apiFetch, extractApiError } from '../../client/api.js';
import { getDenialMessage } from '../../shared/message-mode.js';
import {
  buildAgentDMKey,
  chatConversationPath,
  parseThreadConversationExternalRef,
} from '../../client/chat-routes.js';
import { seedChatDraft } from '../../client/chat-drafts.js';
import { stateManager } from '../../client/state.js';
import { isFeatureEnabled } from '../../utils/feature-flags.js';
import {
  autoDetectedClientTimeZone,
  formatInstantWithZone,
  formatRelative,
} from '../../utils/time.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from './dialog-keyboard.js';

interface QuickMessageConversationSummary {
  id: string;
  projectId?: string;
  kind: string;
  surface: string;
  externalRef?: string;
  displayName?: string;
  threadName?: string;
  dmPeer?: {
    kind: string;
    id: string;
    name?: string;
  };
  lastActivityAt: string;
  createdAt?: string;
}

interface QuickMessageConversationsResponse {
  conversations?: QuickMessageConversationSummary[];
}

interface ChatTarget {
  key: string;
  path: string;
}

function conversationChatTarget(conv: QuickMessageConversationSummary): ChatTarget | null {
  if (!conv || conv.surface !== 'native') return null;

  if (conv.kind === 'direct') {
    const key = conv.externalRef?.trim();
    if (!key || !key.startsWith('dm:')) return null;
    const path = chatConversationPath({ conversationKey: key });
    return path ? { key, path } : null;
  }

  if (conv.kind === 'group') {
    const parsed = parseThreadConversationExternalRef(conv.externalRef);
    if (!parsed) return null;
    const path = chatConversationPath({
      conversationKey: parsed.topicId,
      projectId: parsed.projectId,
    });
    return path ? { key: parsed.topicId, path } : null;
  }

  return null;
}

@customElement('scion-quick-message-dialog')
export class ScionQuickMessageDialog extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);
  /** The agent ID to send the message to. */
  @property({ type: String }) agentId = '';

  /** The agent name, used in the dialog title. */
  @property({ type: String }) agentName = '';

  /** Optional project name for cross-project context (shown as "project / agent"). */
  @property({ type: String }) projectName = '';

  /**
   * The signed-in user's id, used to address the agent DM. Hosts that know
   * it should pass it so the Agent DM row appears as soon as the user loads;
   * otherwise the app-wide current user is read on render.
   */
  @property({ type: String }) userId = '';

  /** Whether the dialog is open. */
  @property({ type: Boolean, reflect: true }) open = false;

  @state() private messageText = '';
  @state() private sending = false;
  @state() private sendError: string | null = null;

  /**
   * Selected target conversation key for Send. Empty string (`''`) means the
   * agent DM (sent via `POST /api/v1/agents/{agentId}/message`). A non-empty
   * value is a native chat conversation key sent via
   * `POST /api/v1/chat/conversations/{key}/messages`.
   */
  @state() private selectedKey = '';
  @state() private conversations: QuickMessageConversationSummary[] = [];
  @state() private conversationsLoading = false;
  @state() private conversationsLoaded = false;
  @state() private conversationsError: string | null = null;

  private conversationsReqSeq = 0;

  static styles = [
    keyboardSafeDialogStyles,
    css`
      .dialog-body {
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
      }

      .section-label {
        font-size: 0.75rem;
        font-weight: 600;
        text-transform: uppercase;
        letter-spacing: 0.04em;
        color: var(--scion-text-muted);
        margin-bottom: 0.35rem;
      }

      .conversation-list {
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        overflow-x: hidden;
        overflow-y: auto;
        background: var(--scion-surface);
        max-height: 12.5rem;
      }

      .conversation-row {
        display: flex;
        align-items: center;
        gap: 0.25rem;
        border-bottom: 1px solid var(--scion-border);
        background: transparent;
        transition: background-color 0.12s ease;
      }

      .conversation-row:last-child {
        border-bottom: none;
      }

      .conversation-row--selectable:hover {
        background: var(--scion-bg-subtle);
      }

      .conversation-row--selected {
        background: var(--scion-primary-tint);
        box-shadow: inset 3px 0 0 var(--scion-primary);
      }

      .conversation-row--selected:hover {
        background: var(--scion-primary-tint);
      }

      .conversation-row--readonly {
        opacity: 0.72;
      }

      .conversation-select {
        flex: 1;
        min-width: 0;
        display: flex;
        align-items: center;
        gap: 0.5rem;
        padding: 0.5rem 0.25rem 0.5rem 0.75rem;
        border: none;
        background: transparent;
        color: var(--scion-text);
        text-align: left;
        font: inherit;
        font-size: 0.875rem;
        cursor: pointer;
      }

      .conversation-select:focus-visible {
        outline: 2px solid var(--scion-primary);
        outline-offset: -2px;
      }

      .conversation-select:disabled {
        cursor: default;
      }

      .conversation-row--readonly .conversation-select {
        cursor: default;
        padding-right: 0.75rem;
      }

      .radio-dot {
        width: 0.875rem;
        height: 0.875rem;
        border-radius: var(--scion-radius-full);
        border: 1.5px solid var(--scion-border-hover);
        flex-shrink: 0;
        display: inline-flex;
        align-items: center;
        justify-content: center;
        box-sizing: border-box;
      }

      .conversation-row--selected .radio-dot {
        border-color: var(--scion-primary);
      }

      .conversation-row--selected .radio-dot::after {
        content: '';
        width: 0.4375rem;
        height: 0.4375rem;
        border-radius: var(--scion-radius-full);
        background: var(--scion-primary);
      }

      .conversation-row--readonly .radio-dot {
        opacity: 0.35;
      }

      .conversation-icon {
        flex-shrink: 0;
        display: inline-flex;
        align-items: center;
        justify-content: center;
        width: 1.5rem;
        height: 1.5rem;
        border-radius: var(--scion-radius-sm);
        background: var(--scion-bg-subtle);
        color: var(--scion-text-secondary);
        font-size: 0.875rem;
      }

      .conversation-main {
        flex: 1;
        min-width: 0;
        display: flex;
        align-items: center;
        gap: 0.375rem;
      }

      .conversation-name {
        font-weight: 500;
        color: var(--scion-text);
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
        min-width: 0;
      }

      .conversation-meta {
        flex-shrink: 0;
        font-size: 0.75rem;
        color: var(--scion-text-muted);
        white-space: nowrap;
      }

      .popout-btn {
        appearance: none;
        flex-shrink: 0;
        margin-right: 0.375rem;
        width: 1.875rem;
        height: 1.875rem;
        border-radius: var(--scion-radius-sm);
        border: 1px solid transparent;
        background: transparent;
        color: var(--scion-text-muted);
        display: inline-flex;
        align-items: center;
        justify-content: center;
        cursor: pointer;
        font-size: 0.875rem;
        transition:
          background-color 0.12s ease,
          color 0.12s ease;
      }

      .popout-btn:hover:not(:disabled) {
        background: var(--scion-action-hover-primary-bg);
        color: var(--scion-primary-hover);
      }

      .popout-btn:focus-visible {
        outline: 2px solid var(--scion-primary);
        outline-offset: -1px;
        color: var(--scion-primary-hover);
      }

      .popout-btn:disabled {
        opacity: 0.45;
        cursor: default;
      }

      .conversation-state {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.5rem;
        padding: 0.45rem 0.75rem;
        border-top: 1px solid var(--scion-border);
        background: var(--scion-bg-subtle);
        font-size: 0.78rem;
        color: var(--scion-text-muted);
      }

      .conversation-state--loading {
        justify-content: flex-start;
      }

      .conversation-state--error {
        background: var(--scion-error-bg);
        border-top-color: var(--scion-error-border);
        color: var(--scion-error-text);
      }

      .conversation-state-text {
        min-width: 0;
        overflow-wrap: anywhere;
      }

      .mention-hint {
        margin-top: 0.3rem;
        font-size: 0.75rem;
        color: var(--scion-text-muted);
      }

      .mention-hint code {
        font-family: var(--scion-font-mono);
        font-size: 0.85em;
      }

      sl-textarea::part(textarea) {
        min-height: 92px;
        resize: vertical;
      }

      .dialog-error {
        color: var(--sl-color-danger-600);
        font-size: var(--sl-font-size-small);
      }

      .dialog-footer {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        justify-content: flex-end;
        gap: var(--sl-spacing-x-small);
      }

      sl-dialog::part(title) {
        overflow-wrap: anywhere;
      }

      @media (max-width: 768px), (pointer: coarse) {
        .dialog-body {
          gap: 0.55rem;
        }

        .conversation-list {
          max-height: 8.75rem;
        }

        .conversation-select {
          padding: 0.45rem 0.15rem 0.45rem 0.6rem;
          font-size: 0.8125rem;
          gap: 0.4rem;
        }

        .conversation-icon {
          display: none;
        }

        .popout-btn {
          width: 2rem;
          height: 2rem;
          margin-right: 0.25rem;
        }

        sl-textarea::part(textarea) {
          min-height: 68px;
        }
      }
    `,
  ];

  protected willUpdate(changed: Map<string, unknown>): void {
    const opened = changed.has('open') && this.open;
    const agentChangedWhileOpen = this.open && changed.has('agentId');

    if (opened || agentChangedWhileOpen) {
      this.messageText = '';
      this.sendError = null;
      this.sending = false;
      this.selectedKey = '';
      this.conversations = [];
      this.conversationsLoaded = false;
      this.conversationsError = null;
      this.conversationsLoading = isFeatureEnabled('web.native_chat') && Boolean(this.agentId);
    }
  }

  protected updated(changed: Map<string, unknown>): void {
    const opened = changed.has('open') && this.open;
    const agentChangedWhileOpen = this.open && changed.has('agentId');

    if (opened || agentChangedWhileOpen) {
      this.conversationsReqSeq++;

      if (isFeatureEnabled('web.native_chat') && this.agentId) {
        void this.loadConversations();
      }

      if (opened) {
        // Auto-focus the textarea after the dialog animation completes
        void this.updateComplete.then(() => {
          const textarea = this.shadowRoot?.querySelector('sl-textarea');
          if (textarea) {
            textarea.focus();
          }
        });
      }
    } else if (changed.has('open') && !this.open) {
      this.conversationsReqSeq++;
    }
  }

  private async loadConversations(): Promise<void> {
    const agentId = this.agentId;
    if (!agentId || !isFeatureEnabled('web.native_chat')) return;

    const reqSeq = ++this.conversationsReqSeq;
    this.conversationsLoading = true;
    this.conversationsError = null;

    try {
      const res = await apiFetch(`/api/v1/conversations?agent_id=${encodeURIComponent(agentId)}`);
      if (reqSeq !== this.conversationsReqSeq || agentId !== this.agentId || !this.open) return;
      if (!res.ok) {
        throw new Error(await extractApiError(res, `HTTP ${res.status}: ${res.statusText}`));
      }
      const data = (await res.json()) as QuickMessageConversationsResponse;
      if (reqSeq !== this.conversationsReqSeq || agentId !== this.agentId || !this.open) return;
      this.conversations = data.conversations ?? [];
      this.conversationsLoaded = true;
    } catch (err) {
      if (reqSeq !== this.conversationsReqSeq || agentId !== this.agentId || !this.open) return;
      this.conversationsError = err instanceof Error ? err.message : 'Failed to load conversations';
    } finally {
      if (reqSeq === this.conversationsReqSeq) {
        this.conversationsLoading = false;
      }
    }
  }

  private close(): void {
    this.open = false;
    this.dispatchEvent(new CustomEvent('sl-request-close'));
  }

  private handleDialogRequestClose = (e: Event): void => {
    if (e.target !== e.currentTarget) return;
    this.close();
  };

  /**
   * Path of this agent's DM in chat, or null when chat is unavailable or the
   * signed-in user is not yet known.
   */
  private dmPath(): ChatTarget | null {
    if (!isFeatureEnabled('web.native_chat')) return null;
    const key = buildAgentDMKey(this.agentId, this.userId || stateManager.getCurrentUserId());
    if (!key) return null;
    const path = chatConversationPath({ conversationKey: key });
    return path ? { key, path } : null;
  }

  /** Close the dialog and open the target conversation in chat, keeping any unsent text. */
  private openConversation(target: ChatTarget): void {
    if (this.sending) return;
    seedChatDraft(target.key, this.messageText);
    this.close();
    this.dispatchEvent(
      new CustomEvent('nav-click', {
        detail: { path: target.path },
        bubbles: true,
        composed: true,
      })
    );
  }

  private conversationLabel(conv: QuickMessageConversationSummary): string {
    if (conv.displayName) return conv.displayName;
    if (conv.threadName) return conv.threadName;
    if (conv.kind === 'direct') {
      return conv.dmPeer?.name || this.agentName || 'Direct message';
    }
    return 'Untitled conversation';
  }

  private formatRelativeTime(iso?: string): string {
    if (!iso) return '';
    return formatRelative(iso);
  }

  private formatFullDate(iso?: string): string {
    if (!iso) return '';
    return formatInstantWithZone(iso);
  }

  private selectTarget(key: string): void {
    if (this.sending) return;
    this.selectedKey = key;
    this.sendError = null;
  }

  private handleRadioKeydown = (e: KeyboardEvent): void => {
    if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp' && e.key !== 'Home' && e.key !== 'End') {
      return;
    }
    const radios = Array.from(
      this.shadowRoot?.querySelectorAll<HTMLButtonElement>(
        'button.conversation-select[role="radio"]'
      ) ?? []
    ).filter((btn) => !btn.disabled);
    if (radios.length === 0) return;

    const currentIndex = radios.indexOf(e.target as HTMLButtonElement);
    if (currentIndex === -1) return;

    e.preventDefault();
    let nextIndex = currentIndex;
    if (e.key === 'ArrowDown') {
      nextIndex = (currentIndex + 1) % radios.length;
    } else if (e.key === 'ArrowUp') {
      nextIndex = (currentIndex - 1 + radios.length) % radios.length;
    } else if (e.key === 'Home') {
      nextIndex = 0;
    } else if (e.key === 'End') {
      nextIndex = radios.length - 1;
    }

    const next = radios[nextIndex];
    const nextKey = next.dataset.targetKey ?? '';
    this.selectTarget(nextKey);
    next.focus();
  };

  private async handleSend(): Promise<void> {
    const text = this.messageText.trim();
    if (!text || this.sending) return;

    this.sending = true;
    this.sendError = null;

    try {
      const clientTz = autoDetectedClientTimeZone();

      if (this.selectedKey) {
        const url = `/api/v1/chat/conversations/${encodeURIComponent(this.selectedKey)}/messages`;
        const body: Record<string, unknown> = {
          content: text,
          ...(clientTz ? { client_timezone: clientTz } : {}),
        };

        const res = await apiFetch(url, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(body),
        });

        if (!res.ok) {
          this.sendError = await extractApiError(res, 'Failed to send message');
          return;
        }

        this.dispatchEvent(new CustomEvent('message-accepted', { detail: 'delivered' }));
        this.close();
        return;
      }

      const url = `/api/v1/agents/${this.agentId}/message`;
      const body: Record<string, unknown> = {
        structured_message: { msg: text },
        interrupt: false,
        ...(clientTz ? { client_timezone: clientTz } : {}),
      };

      const res = await apiFetch(url, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
      });

      if (!res.ok) {
        // Try to parse structured rejection error
        try {
          const errorBody = (await res.clone().json()) as {
            error?: { code?: string; details?: { reason?: string } };
          };
          if (errorBody.error?.code === 'message_denied' && errorBody.error?.details?.reason) {
            this.sendError = getDenialMessage(errorBody.error.details.reason, this.agentName);
            return;
          }
        } catch {
          /* fall through to generic */
        }
        this.sendError = await extractApiError(res, 'Failed to send message');
        return;
      }

      // A successful HTTP response may still mean the Hub held the message.
      const result = (await res.json().catch(() => null)) as {
        status?: string;
        held?: boolean;
      } | null;
      const detail = result?.held ? 'held' : result?.status;
      this.dispatchEvent(new CustomEvent('message-accepted', { detail }));
      this.close();
    } catch (err) {
      this.sendError = err instanceof Error ? err.message : 'Failed to send message';
    } finally {
      this.sending = false;
    }
  }

  private handleKeydown(e: KeyboardEvent): void {
    if (e.key === 'Enter' && !e.shiftKey) {
      e.preventDefault();
      void this.handleSend();
    }
  }

  private renderConversationList(dm: ChatTarget | null): TemplateResult {
    const dmMatch = dm
      ? this.conversations.find(
          (c) => c.kind === 'direct' && c.surface === 'native' && c.externalRef?.trim() === dm.key
        )
      : undefined;

    const otherConversations = dmMatch
      ? this.conversations.filter((c) => c !== dmMatch)
      : this.conversations;

    const dmLabel = this.agentName || dmMatch?.dmPeer?.name || 'Direct message';
    const dmSelected = this.selectedKey === '';

    return html`
      <div class="conversation-section" data-testid="conversation-picker">
        <div class="section-label">Conversation</div>
        <div
          class="conversation-list"
          role="radiogroup"
          aria-label="Target conversation"
          data-testid="conversation-list"
          @keydown=${this.handleRadioKeydown}
        >
          ${dm
            ? html`
                <div
                  class="conversation-row conversation-row--selectable ${dmSelected
                    ? 'conversation-row--selected'
                    : ''}"
                  data-testid="conversation-row"
                  data-conversation-kind="direct"
                  data-conversation-key=${dm.key}
                >
                  <button
                    type="button"
                    class="conversation-select"
                    role="radio"
                    aria-checked=${String(dmSelected)}
                    data-target-key=""
                    ?disabled=${this.sending}
                    @click=${() => this.selectTarget('')}
                  >
                    <span class="radio-dot" aria-hidden="true"></span>
                    <span class="conversation-icon" aria-hidden="true">
                      <sl-icon name="chat-dots"></sl-icon>
                    </span>
                    <span class="conversation-main">
                      <span class="conversation-name">${dmLabel}</span>
                      <sl-badge variant="primary">Direct</sl-badge>
                    </span>
                    ${dmMatch?.lastActivityAt
                      ? html`<span
                          class="conversation-meta"
                          title=${this.formatFullDate(dmMatch.lastActivityAt)}
                        >
                          ${this.formatRelativeTime(dmMatch.lastActivityAt)}
                        </span>`
                      : nothing}
                  </button>
                  <button
                    type="button"
                    class="popout-btn"
                    data-testid="conversation-popout"
                    aria-label=${`Open ${dmLabel} DM in chat`}
                    title="Open in chat (keeps draft)"
                    ?disabled=${this.sending}
                    @click=${() => this.openConversation(dm)}
                  >
                    <sl-icon name="box-arrow-up-right"></sl-icon>
                  </button>
                </div>
              `
            : nothing}
          ${otherConversations.map((conv) => {
            const label = this.conversationLabel(conv);
            const isDirect = conv.kind === 'direct';
            const kindLabel = isDirect ? 'Direct' : conv.kind === 'group' ? 'Group' : conv.kind;
            const kindIcon = isDirect ? 'chat-dots' : 'people';
            const target = conversationChatTarget(conv);
            const lastActivity = this.formatRelativeTime(conv.lastActivityAt);
            const fullDate = this.formatFullDate(conv.lastActivityAt);

            if (target) {
              const selected = this.selectedKey === target.key;
              return html`
                <div
                  class="conversation-row conversation-row--selectable ${selected
                    ? 'conversation-row--selected'
                    : ''}"
                  data-testid="conversation-row"
                  data-conversation-id=${conv.id}
                  data-conversation-kind=${conv.kind}
                  data-conversation-key=${target.key}
                >
                  <button
                    type="button"
                    class="conversation-select"
                    role="radio"
                    aria-checked=${String(selected)}
                    data-target-key=${target.key}
                    ?disabled=${this.sending}
                    @click=${() => this.selectTarget(target.key)}
                  >
                    <span class="radio-dot" aria-hidden="true"></span>
                    <span class="conversation-icon" aria-hidden="true">
                      <sl-icon name=${kindIcon}></sl-icon>
                    </span>
                    <span class="conversation-main">
                      <span class="conversation-name">${label}</span>
                      <sl-badge variant=${isDirect ? 'primary' : 'neutral'}>${kindLabel}</sl-badge>
                    </span>
                    ${lastActivity
                      ? html`<span class="conversation-meta" title=${fullDate}>
                          ${lastActivity}
                        </span>`
                      : nothing}
                  </button>
                  <button
                    type="button"
                    class="popout-btn"
                    data-testid="conversation-popout"
                    aria-label=${`Open ${label} in chat`}
                    title="Open in chat (keeps draft)"
                    ?disabled=${this.sending}
                    @click=${() => this.openConversation(target)}
                  >
                    <sl-icon name="box-arrow-up-right"></sl-icon>
                  </button>
                </div>
              `;
            }

            return html`
              <div
                class="conversation-row conversation-row--readonly"
                data-testid="conversation-row"
                data-conversation-id=${conv.id}
                data-conversation-kind=${conv.kind}
                title="External surface — cannot send or open in web chat"
              >
                <div class="conversation-select">
                  <span class="radio-dot" aria-hidden="true"></span>
                  <span class="conversation-icon" aria-hidden="true">
                    <sl-icon name=${kindIcon}></sl-icon>
                  </span>
                  <span class="conversation-main">
                    <span class="conversation-name">${label}</span>
                    <sl-badge variant="neutral">${kindLabel}</sl-badge>
                    ${conv.surface && conv.surface !== 'native'
                      ? html`<sl-badge variant="neutral">${conv.surface}</sl-badge>`
                      : nothing}
                  </span>
                  <span class="conversation-meta" title=${fullDate}>Read-only</span>
                </div>
              </div>
            `;
          })}
          ${this.conversationsLoading && !this.conversationsLoaded
            ? html`
                <div
                  class="conversation-state conversation-state--loading"
                  data-testid="conversations-loading"
                >
                  <sl-spinner></sl-spinner>
                  <span>Loading shared conversations…</span>
                </div>
              `
            : this.conversationsError
              ? html`
                  <div
                    class="conversation-state conversation-state--error"
                    data-testid="conversations-error"
                  >
                    <span class="conversation-state-text">
                      Couldn’t load shared conversations: ${this.conversationsError}
                    </span>
                    <sl-button
                      size="small"
                      variant="default"
                      data-testid="conversations-retry"
                      ?disabled=${this.sending}
                      @click=${() => void this.loadConversations()}
                    >
                      <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
                      Retry
                    </sl-button>
                  </div>
                `
              : this.conversationsLoaded && otherConversations.length === 0
                ? html`
                    <div class="conversation-state" data-testid="conversations-empty">
                      <span>No other shared conversations with this agent.</span>
                    </div>
                  `
                : nothing}
        </div>
      </div>
    `;
  }

  private selectedConversationSummary(): QuickMessageConversationSummary | undefined {
    if (!this.selectedKey) return undefined;
    return this.conversations.find((c) => conversationChatTarget(c)?.key === this.selectedKey);
  }

  render() {
    const displayName =
      this.projectName && this.agentName
        ? `${this.projectName} / ${this.agentName}`
        : this.agentName;
    const label = displayName ? `Message ${displayName}` : 'Send Message';
    const nativeChatEnabled = isFeatureEnabled('web.native_chat');
    const dm = this.dmPath();
    const selectedConv = this.selectedConversationSummary();
    const selectedLabel = selectedConv ? this.conversationLabel(selectedConv) : '';
    const isGroupTarget = selectedConv?.kind === 'group';
    const placeholder = selectedLabel
      ? `Message ${selectedLabel}…`
      : this.agentName
        ? `Message ${this.agentName}…`
        : 'Type your message…';

    return html`
      <sl-dialog
        label=${label}
        ?open=${this.open}
        @sl-request-close=${this.handleDialogRequestClose}
      >
        <div class="dialog-body">
          ${nativeChatEnabled ? this.renderConversationList(dm) : nothing}
          <div>
            <sl-textarea
              placeholder=${placeholder}
              rows="4"
              .value=${this.messageText}
              @sl-input=${(e: Event) => {
                this.messageText = (e.target as HTMLInputElement).value;
              }}
              @keydown=${this.handleKeydown}
              ?disabled=${this.sending}
            ></sl-textarea>
            ${isGroupTarget && this.agentName
              ? html`<div class="mention-hint" data-testid="group-mention-hint">
                  Tip: mention <code>@${this.agentName}</code> to notify this agent in a group
                  thread.
                </div>`
              : nothing}
          </div>
          ${this.sendError ? html`<div class="dialog-error">${this.sendError}</div>` : nothing}
        </div>

        <div slot="footer" class="dialog-footer">
          <sl-button variant="default" @click=${this.close} ?disabled=${this.sending}>
            Cancel
          </sl-button>
          <sl-button
            variant="primary"
            ?loading=${this.sending}
            ?disabled=${this.sending || !this.messageText.trim()}
            @click=${() => void this.handleSend()}
          >
            Send
          </sl-button>
        </div>
      </sl-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-quick-message-dialog': ScionQuickMessageDialog;
  }
}
