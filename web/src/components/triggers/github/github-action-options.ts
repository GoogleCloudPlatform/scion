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
 * GitHub-local dispatch action options (M5.3a / M5.7).
 *
 * Renders `githubToken` select (`installation`, `user_preferred`, or `''`) and
 * "Acknowledge with a comment" toggle + body for `dispatch_agent` actions.
 * `github.comment` rows are edited directly inside `<scion-trigger-action-editor>`
 * through the `registerActionEditor('github.comment', ...)` registry.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property } from 'lit/decorators.js';
import { autoResizeTextareaStyles } from '../../shared/styles.js';
import type { ProjectAgentOption, TriggerActionSpec } from '../types.js';
import { createDefaultDispatchAction } from '../action-editor.js';
import '../action-editor.js';
import {
  DEFAULT_ACK_COMMENT_BODY,
  getActionAckCommentBody,
  getActionGitHubToken,
  setActionAckComment,
  setActionGitHubToken,
  type GitHubTokenPolicy,
} from './types.js';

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

  static override styles = [
    autoResizeTextareaStyles,
    css`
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

      .field-error {
        font-size: 0.75rem;
        color: var(--sl-color-danger-700);
      }
    `,
  ];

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

  override render() {
    const dispatchRows = this.actions
      .map((action, index) => ({ action, index }))
      .filter(({ action }) => action.type === 'dispatch_agent');

    if (dispatchRows.length === 0) {
      return nothing;
    }

    return html`
      <div class="extras-stack" data-testid="github-action-options">
        ${dispatchRows.map(({ action, index }) => this.renderDispatchGitHubControls(action, index))}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-github-action-options': ScionGithubActionOptions;
  }
}
