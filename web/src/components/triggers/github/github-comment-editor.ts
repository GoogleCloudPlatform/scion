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
 * GitHub-local action editor for `github.comment` trigger actions (M5.3a).
 *
 * Structured with `{ action, readonly }` + `action-changed` so M5.4 can wire it
 * directly into `registerActionEditor('github.comment', ...)` once that generic
 * hook lands on main.
 */

import { LitElement, html, css, type TemplateResult } from 'lit';
import { customElement, property } from 'lit/decorators.js';
import type { ActionEditorContext, ActionEditorRegistration } from '../source-extensions.js';
import type { TriggerActionSpec } from '../types.js';
import { githubTriggersEnabled } from '../../../utils/feature-flags.js';
import '../action-editor.js';
import { GITHUB_SOURCE_KIND } from './constants.js';
import { GITHUB_COMMENT_DEFAULT_TARGET, createDefaultGitHubCommentAction } from './types.js';

export const GITHUB_COMMENT_OWNED_KEYS = ['body', 'target', 'replyInThread'] as const;

export type GitHubActionEditorRenderContext = ActionEditorContext;

export interface GitHubActionEditorRegistrationShape extends ActionEditorRegistration {
  createDefault: () => TriggerActionSpec;
  isEnabled: () => boolean;
  load: () => Promise<unknown>;
  render: (ctx: ActionEditorContext) => TemplateResult;
}

/**
 * Returns the `registerActionEditor('github.comment', ...)` descriptor wired
 * into M5.4's generic action-editor registry (`ownedKeys` + `sourceKinds`).
 */
export function createGitHubCommentActionEditorRegistration(): GitHubActionEditorRegistrationShape {
  return {
    label: 'Comment',
    ownedKeys: GITHUB_COMMENT_OWNED_KEYS,
    sourceKinds: [GITHUB_SOURCE_KIND],
    createDefault: createDefaultGitHubCommentAction,
    isEnabled: () => githubTriggersEnabled(),
    load: () => import('./github-comment-editor.js'),
    render: ({ action, onChange, readonly }) => html`
      <scion-github-comment-editor
        .action=${action}
        .readonly=${readonly}
        @action-changed=${(e: CustomEvent<{ action: TriggerActionSpec }>) => {
          onChange(e.detail.action);
        }}
      ></scion-github-comment-editor>
    `,
  };
}

@customElement('scion-github-comment-editor')
export class ScionGithubCommentEditor extends LitElement {
  @property({ type: Object })
  action: TriggerActionSpec = createDefaultGitHubCommentAction();

  @property({ type: Boolean })
  readonly = false;

  @property({ type: Number })
  actionIndex = 0;

  static override styles = css`
    :host {
      display: block;
    }

    .comment-fields {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
    }

    .target-row {
      display: grid;
      grid-template-columns: 1fr 1fr;
      gap: 0.75rem;
      align-items: end;
    }

    .checkbox-group {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
      padding-bottom: 0.25rem;
    }

    .help-text {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }
  `;

  private updateAction(patch: Partial<TriggerActionSpec>): void {
    if (this.readonly) return;
    const next: TriggerActionSpec = { ...this.action, ...patch };
    this.action = next;
    this.dispatchEvent(
      new CustomEvent<{ action: TriggerActionSpec }>('action-changed', {
        detail: { action: next },
        bubbles: true,
        composed: true,
      })
    );
  }

  override render() {
    const targetValue = this.action.target || GITHUB_COMMENT_DEFAULT_TARGET;
    const hasCustomTarget = targetValue !== GITHUB_COMMENT_DEFAULT_TARGET;

    return html`
      <div class="comment-fields" data-testid="github-comment-editor">
        <sl-textarea
          label="Comment body"
          size="small"
          rows="3"
          resize="auto"
          required
          placeholder="Thanks @\${event.attributes.sender}, received on #\${event.attributes.number}."
          help-text="Supports \${event.*} placeholders (e.g. \${event.attributes.sender}, \${event.attributes.number}, \${event.attributes.html_url}). Untrusted placeholders are derived by the hub on save. Requires github_trigger.comment permission."
          ?readonly=${this.readonly}
          .value=${this.action.body || ''}
          data-testid="github-comment-body"
          data-action-index=${this.actionIndex}
          @sl-input=${(e: Event) => {
            this.updateAction({ body: (e.target as HTMLTextAreaElement).value });
          }}
        ></sl-textarea>

        <div class="target-row">
          <sl-select
            label="Target"
            size="small"
            hoist
            ?disabled=${this.readonly}
            .value=${targetValue}
            data-testid="github-comment-target"
            data-action-index=${this.actionIndex}
            @sl-change=${(e: Event) => {
              this.updateAction({ target: (e.target as HTMLSelectElement).value });
            }}
          >
            <sl-option value=${GITHUB_COMMENT_DEFAULT_TARGET}>Issue / PR from event</sl-option>
            ${hasCustomTarget
              ? html`<sl-option value=${targetValue}>${targetValue}</sl-option>`
              : ''}
          </sl-select>

          <div class="checkbox-group">
            <sl-checkbox
              size="small"
              ?checked=${Boolean(this.action.replyInThread)}
              ?disabled=${this.readonly}
              data-testid="github-comment-reply-in-thread"
              data-action-index=${this.actionIndex}
              @sl-change=${(e: Event) => {
                this.updateAction({
                  replyInThread: (e.target as HTMLInputElement).checked,
                });
              }}
            >
              Reply in review comment thread
            </sl-checkbox>
            <span class="help-text">
              Only valid when the rule matches pull request review comment events.
            </span>
          </div>
        </div>

        <scion-trigger-untrusted-vars
          .vars=${this.action.untrustedVars ?? []}
          .actionIndex=${this.actionIndex}
        ></scion-trigger-untrusted-vars>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-github-comment-editor': ScionGithubCommentEditor;
  }
}
