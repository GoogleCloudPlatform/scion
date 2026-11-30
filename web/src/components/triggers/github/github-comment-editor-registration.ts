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
 * Lightweight registration descriptor for the `github.comment` action editor.
 *
 * Kept separate from `github-comment-editor.ts` so `register.ts` can register
 * the action editor without statically pulling `<scion-github-comment-editor>`
 * or `<scion-trigger-action-editor>` into the registration chunk; the custom
 * element loads lazily via `load()`.
 */

import { html, type TemplateResult } from 'lit';
import { githubTriggersEnabled } from '../../../utils/feature-flags.js';
import type { ActionEditorContext, ActionEditorRegistration } from '../source-extensions.js';
import type { TriggerActionSpec } from '../types.js';
import {
  GITHUB_COMMENT_ACTION_TYPE,
  GITHUB_COMMENT_DEFAULT_TARGET,
  GITHUB_SOURCE_KIND,
} from './constants.js';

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
    createDefault: () => ({
      type: GITHUB_COMMENT_ACTION_TYPE,
      body: '',
      target: GITHUB_COMMENT_DEFAULT_TARGET,
      replyInThread: false,
    }),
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
