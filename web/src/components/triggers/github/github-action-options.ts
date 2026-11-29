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
 * GitHub-local action options and `github.comment` editor integration (M5.3a).
 *
 * Renders:
 * - For `dispatch_agent` actions: `githubToken` select (`installation`,
 *   `user_preferred`, or `''`) and "Acknowledge with a comment" toggle + body.
 * - For `github.comment` actions: `<scion-github-comment-editor>` (GitHub-local
 *   until M5.4 lands `registerActionEditor`).
 * - Action-type switching / adding for `github.comment` alongside P6's generic
 *   `<scion-trigger-action-editor>`.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property } from 'lit/decorators.js';
import type { ProjectAgentOption, TriggerActionSpec } from '../types.js';
import { createDefaultDispatchAction, createDefaultMessageAction } from '../action-editor.js';
import '../action-editor.js';
import './github-comment-editor.js';
import {
  DEFAULT_ACK_COMMENT_BODY,
  GITHUB_COMMENT_ACTION_TYPE,
  createDefaultGitHubCommentAction,
  getActionAckCommentBody,
  getActionGitHubToken,
  setActionAckComment,
  setActionGitHubToken,
  type GitHubTokenPolicy,
} from './types.js';

const MAX_ACTIONS = 8;

export function createDefaultGitHubDispatchAction(): TriggerActionSpec {
  return setActionGitHubToken(createDefaultDispatchAction(), 'installation');
}

@customElement('scion-github-action-options')
export class ScionGithubActionOptions extends LitElement {
  @property({ type: Array })
  actions: TriggerActionSpec[] = [createDefaultGitHubDispatchAction()];

  @property({ type: Array })
  agents: ProjectAgentOption[] = [];

  @property({ type: String })
  subjectMode = 'new';

  @property({ type: Boolean })
  readonly = false;

  /** Default ackComment body from the compiled preset's suggested_action. */
  @property({ type: String })
  suggestedAckBody = '';

  static override styles = css`
    :host {
      display: block;
    }

    .extras-stack {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
      margin-top: 0.75rem;
    }

    .dispatch-extras-card {
      padding: 0.75rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
    }

    .extras-title {
      font-size: 0.8125rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .comment-card {
      padding: 0.75rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
    }

    .comment-card-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
    }

    .comment-card-left {
      display: flex;
      align-items: center;
      gap: 0.5rem;
    }

    .order-badge {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      min-width: 1.5rem;
      height: 1.5rem;
      padding: 0 0.375rem;
      font-size: 0.75rem;
      font-weight: 600;
      font-family: var(--scion-font-mono);
      color: var(--scion-text-muted);
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm);
    }

    .action-mode-bar {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
    }

    .help-text {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .field-error {
      font-size: 0.75rem;
      color: var(--sl-color-danger-700);
    }
  `;

  private emitActions(next: TriggerActionSpec[]): void {
    this.actions = next;
    this.dispatchEvent(
      new CustomEvent<{ actions: TriggerActionSpec[] }>('actions-changed', {
        detail: { actions: next },
        bubbles: true,
        composed: true,
      })
    );
  }

  private replaceAction(index: number, nextAction: TriggerActionSpec): void {
    if (this.readonly) return;
    const next = this.actions.map((a, i) => (i === index ? nextAction : a));
    this.emitActions(next);
  }

  private switchRowType(index: number, nextType: string): void {
    if (this.readonly) return;
    let replacement: TriggerActionSpec;
    if (nextType === GITHUB_COMMENT_ACTION_TYPE) {
      replacement = createDefaultGitHubCommentAction();
    } else if (nextType === 'dispatch_agent') {
      replacement = createDefaultGitHubDispatchAction();
    } else {
      replacement = createDefaultMessageAction();
    }
    this.replaceAction(index, replacement);
  }

  private addCommentAction(): void {
    if (this.readonly || this.actions.length >= MAX_ACTIONS) return;
    this.emitActions([...this.actions, createDefaultGitHubCommentAction()]);
  }

  private removeAction(index: number): void {
    if (this.readonly || this.actions.length <= 1) return;
    this.emitActions(this.actions.filter((_, i) => i !== index));
  }

  private renderDispatchGitHubControls(action: TriggerActionSpec, index: number) {
    const tokenPolicy = getActionGitHubToken(action);
    const ackBody = getActionAckCommentBody(action);
    const ackEnabled = ackBody !== null;
    const multi = this.actions.length > 1;

    return html`
      <div
        class="dispatch-extras-card"
        data-testid="dispatch-github-options"
        data-action-index=${index}
      >
        <div class="extras-title">
          ${multi ? `Action #${index + 1} — GitHub dispatch options` : 'GitHub dispatch options'}
        </div>

        <sl-select
          label="GitHub token"
          size="small"
          hoist
          ?disabled=${this.readonly}
          .value=${tokenPolicy}
          help-text="Installation token authenticates the agent as the GitHub App; user token preferred uses the author's token when available."
          data-testid="dispatch-github-token"
          data-action-index=${index}
          @sl-change=${(e: Event) => {
            const val = (e.target as HTMLSelectElement).value as GitHubTokenPolicy;
            this.replaceAction(index, setActionGitHubToken(action, val));
          }}
        >
          <sl-option value="installation">Installation token</sl-option>
          <sl-option value="user_preferred">User token preferred</sl-option>
          <sl-option value="">Default (Hub installation token)</sl-option>
        </sl-select>

        <sl-checkbox
          size="small"
          ?checked=${ackEnabled}
          ?disabled=${this.readonly}
          data-testid="dispatch-ack-toggle"
          data-action-index=${index}
          @sl-change=${(e: Event) => {
            const checked = (e.target as HTMLInputElement).checked;
            const defaultBody = this.suggestedAckBody || DEFAULT_ACK_COMMENT_BODY;
            this.replaceAction(index, setActionAckComment(action, checked ? defaultBody : null));
          }}
        >
          Acknowledge with a comment
        </sl-checkbox>

        ${ackEnabled
          ? html`
              <sl-textarea
                label="Acknowledgement comment body"
                size="small"
                rows="2"
                resize="auto"
                required
                help-text="Posted after the agent is dispatched. Supports \${result.agent_name}, \${result.agent_url}, and \${event.*} placeholders. Requires github_trigger.comment permission."
                ?readonly=${this.readonly}
                .value=${ackBody}
                data-testid="dispatch-ack-body"
                data-action-index=${index}
                @sl-input=${(e: Event) => {
                  this.replaceAction(
                    index,
                    setActionAckComment(action, (e.target as HTMLTextAreaElement).value)
                  );
                }}
              ></sl-textarea>
              ${ackBody.trim() === ''
                ? html`
                    <div
                      class="field-error"
                      data-testid="dispatch-ack-error"
                      data-action-index=${index}
                    >
                      Acknowledgement comment body is required while enabled. Enter a comment body
                      or uncheck this option.
                    </div>
                  `
                : nothing}
            `
          : nothing}
      </div>
    `;
  }

  private renderCommentRow(action: TriggerActionSpec, index: number, isMixedList: boolean) {
    const multi = this.actions.length > 1;
    return html`
      <div class="comment-card" data-testid="github-comment-row" data-action-index=${index}>
        ${multi
          ? html`<div class="extras-title">Action #${index + 1} — GitHub comment</div>`
          : nothing}
        ${isMixedList
          ? html`
              <div class="help-text" data-testid="github-comment-mixed-hint">
                Edit action #${index + 1} here (the read-only summary in the list above reflects
                these settings).
              </div>
            `
          : nothing}
        <div class="comment-card-header">
          <div class="comment-card-left">
            ${multi ? html`<span class="order-badge">${index + 1}</span>` : nothing}
            <sl-radio-group
              label="Action type"
              size="small"
              .value=${GITHUB_COMMENT_ACTION_TYPE}
              data-testid="github-comment-type-switch"
              data-action-index=${index}
              @sl-change=${(e: Event) => {
                const val = (e.target as HTMLInputElement).value;
                this.switchRowType(index, val);
              }}
            >
              <sl-radio-button value="dispatch_agent" ?disabled=${this.readonly}
                >Dispatch agent</sl-radio-button
              >
              <sl-radio-button value="message" ?disabled=${this.readonly}>Message</sl-radio-button>
              <sl-radio-button value=${GITHUB_COMMENT_ACTION_TYPE} ?disabled=${this.readonly}
                >Comment</sl-radio-button
              >
            </sl-radio-group>
          </div>
          ${!this.readonly && multi
            ? html`
                <sl-icon-button
                  name="trash"
                  label="Remove comment action"
                  data-testid="remove-github-comment-btn"
                  data-action-index=${index}
                  @click=${() => this.removeAction(index)}
                ></sl-icon-button>
              `
            : nothing}
        </div>

        <scion-github-comment-editor
          .action=${action}
          .readonly=${this.readonly}
          .actionIndex=${index}
          @action-changed=${(e: CustomEvent<{ action: TriggerActionSpec }>) => {
            this.replaceAction(index, e.detail.action);
          }}
        ></scion-github-comment-editor>
      </div>
    `;
  }

  override render() {
    const dispatchRows = this.actions
      .map((action, index) => ({ action, index }))
      .filter(({ action }) => action.type === 'dispatch_agent');
    const commentRows = this.actions
      .map((action, index) => ({ action, index }))
      .filter(({ action }) => action.type === GITHUB_COMMENT_ACTION_TYPE);
    const allComments =
      this.actions.length > 0 && this.actions.every((a) => a.type === GITHUB_COMMENT_ACTION_TYPE);
    const isMixedList = !allComments && commentRows.length > 0;

    return html`
      <div class="extras-stack" data-testid="github-action-options">
        ${commentRows.map(({ action, index }) => this.renderCommentRow(action, index, isMixedList))}
        ${dispatchRows.map(({ action, index }) => this.renderDispatchGitHubControls(action, index))}
        ${!this.readonly
          ? html`
              <div class="action-mode-bar">
                ${!allComments && this.actions.length === 1
                  ? html`
                      <sl-button
                        size="small"
                        variant="default"
                        data-testid="switch-to-github-comment-btn"
                        @click=${() => this.switchRowType(0, GITHUB_COMMENT_ACTION_TYPE)}
                      >
                        <sl-icon slot="prefix" name="chat-left-text"></sl-icon>
                        Use GitHub comment instead
                      </sl-button>
                    `
                  : nothing}
                ${this.actions.length < MAX_ACTIONS
                  ? html`
                      <sl-button
                        size="small"
                        variant="default"
                        data-testid="add-github-comment-btn"
                        @click=${() => this.addCommentAction()}
                      >
                        <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                        Add GitHub comment action
                      </sl-button>
                    `
                  : nothing}
              </div>
            `
          : nothing}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-github-action-options': ScionGithubActionOptions;
  }
}
