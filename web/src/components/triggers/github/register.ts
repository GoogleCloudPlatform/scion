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
 * GitHub source provider registration for Triggers and Project GitHub page (M5.1).
 *
 * Registers:
 * - `github` source kind (`sourceIdMode: 'none'`)
 * - `github` event columns (`repo#number`, `action`, `sender`, `command`)
 * - `github` event detail section (attributes, lists, enrichment state)
 * - Project GitHub page **Automation** tab (`order: 10`, default once connected)
 *
 * All registrations are gated on `githubTriggersEnabled()` (`hub.triggers` +
 * `hub.github_triggers`), so with the flag off no Automation UI renders and
 * no GitHub trigger requests are made.
 */

import { html, nothing, type TemplateResult } from 'lit';
import { githubTriggersEnabled } from '../../../utils/feature-flags.js';
import {
  registerActionEditor,
  registerEventColumns,
  registerEventDetail,
  registerSourceCard,
  registerSourceEntryPoints,
  registerSourceKind,
  type EventColumnDef,
} from '../source-extensions.js';
import type { TriggerEventDetail, TriggerEventSummary } from '../types.js';
import { registerProjectGitHubTab } from '../../pages/project-github-tabs.js';
import {
  GITHUB_COMMENT_ACTION_TYPE,
  GITHUB_PRESET_IDS,
  GITHUB_SOURCE_KIND,
  getGitHubPageAvailable,
  isGitHubPageManagedTrigger,
  setGitHubPageAvailable,
} from './constants.js';
import { createGitHubCommentActionEditorRegistration } from './github-comment-editor-registration.js';

if (typeof window !== 'undefined') {
  // Event name is kept as a string literal rather than importing
  // PROJECT_GITHUB_VISIBILITY_EVENT from `client/project-github.ts` so Rollup
  // does not emit an extra export binding from the `assets/main.js` entry chunk.
  window.addEventListener('scion:project-github-visibility', (e: Event) => {
    const detail = (e as CustomEvent<{ projectId?: string; visible?: boolean }>).detail;
    if (detail?.projectId && typeof detail.visible === 'boolean') {
      setGitHubPageAvailable(detail.projectId, detail.visible);
    }
  });
}

function formatGitHubRepoNumber(event: TriggerEventSummary): string {
  const repo = event.attributes?.['repo'] || '';
  const num = event.attributes?.['number'] || '';
  if (repo && num) return `${repo}#${num}`;
  if (repo) return repo;
  if (num) return `#${num}`;
  return '—';
}

function renderGitHubEventDetail(event: TriggerEventDetail): TemplateResult | typeof nothing {
  const attrs = event.attributes ?? {};
  const lists = event.lists ?? {};
  const attrEntries = Object.entries(attrs).sort(([a], [b]) => a.localeCompare(b));
  const listEntries = Object.entries(lists).sort(([a], [b]) => a.localeCompare(b));

  // `enriched` ("true" | "failed") is emitted by pkg/hub/trigger/github/enrich.go
  // (ApplyPullRequestEnrichment / ApplyPullRequestEnrichmentFailure) and
  // pkg/hub/trigger/dispatcher.go; `mention_detection` and `stale` by normalize.go.
  const enriched = attrs['enriched'] || '';
  const mentionDetection = attrs['mention_detection'] || '';
  const stale = attrs['stale'] === 'true';

  if (attrEntries.length === 0 && listEntries.length === 0) {
    return nothing;
  }

  return html`
    <div data-testid="github-event-detail">
      ${enriched || mentionDetection || stale
        ? html`
            <div style="display: flex; flex-wrap: wrap; gap: 0.375rem; margin-bottom: 0.5rem;">
              ${enriched
                ? html`<sl-badge
                    variant=${enriched === 'failed' ? 'danger' : 'success'}
                    data-testid="github-event-enriched-badge"
                    >enriched: ${enriched}</sl-badge
                  >`
                : nothing}
              ${mentionDetection
                ? html`<sl-badge variant="warning"
                    >mention_detection: ${mentionDetection}</sl-badge
                  >`
                : nothing}
              ${stale ? html`<sl-badge variant="warning">stale</sl-badge>` : nothing}
            </div>
          `
        : nothing}
      ${attrEntries.length > 0
        ? html`
            <table class="kv-table">
              ${attrEntries.map(
                ([k, v]) => html`
                  <tr>
                    <td class="mono">${k}</td>
                    <td>${v}</td>
                  </tr>
                `
              )}
            </table>
          `
        : nothing}
      ${listEntries.length > 0
        ? html`
            <div style="margin-top: 0.5rem;">
              ${listEntries.map(
                ([k, vals]) => html`
                  <div style="margin-bottom: 0.25rem;">
                    <span class="mono">${k}:</span>
                    ${vals.length > 0 ? vals.join(', ') : '—'}
                  </div>
                `
              )}
            </div>
          `
        : nothing}
    </div>
  `;
}

export function getGitHubEventColumns(): EventColumnDef[] {
  return [
    {
      id: 'repo_number',
      header: 'Repo / #',
      render: (ev) => formatGitHubRepoNumber(ev),
    },
    {
      id: 'action',
      header: 'Action',
      render: (ev) => ev.attributes?.['action'] || '—',
    },
    {
      id: 'sender',
      header: 'Sender',
      render: (ev) => (ev.attributes?.['sender'] ? `@${ev.attributes['sender']}` : '—'),
    },
    {
      id: 'command',
      header: 'Command',
      render: (ev) => (ev.attributes?.['command'] ? `/${ev.attributes['command']}` : '—'),
    },
  ];
}

/**
 * Registers all GitHub trigger extensions and the Project GitHub Automation tab.
 * Idempotent: safe to re-invoke in tests after clearing registries.
 */
export function registerGitHubExtensions(): void {
  registerSourceKind(GITHUB_SOURCE_KIND, {
    label: 'GitHub',
    sourceIdMode: 'none',
    defaultTypes: ['github.issue_comment.created'],
    presetIds: GITHUB_PRESET_IDS,
    isEnabled: () => githubTriggersEnabled(),
    manage: (rule) => {
      if (!rule.projectId || !isGitHubPageManagedTrigger(rule)) return null;
      return {
        href: `/projects/${encodeURIComponent(rule.projectId)}/integrations/github`,
        label: 'Edit on GitHub page',
        badge: 'Managed on GitHub page',
        detach: {
          label: 'Detach form',
          confirmText:
            'Detach this rule from its GitHub preset form and convert it to a CEL-only rule? Its compiled match rules and actions will stay unchanged, and it will become editable on the Triggers page (and appear under Advanced rules on the GitHub page). This is one-way from the Triggers page — re-attaching a preset form can only be done on the GitHub page.',
        },
      };
    },
    createRedirect: (projectId, presetId) => {
      if (!projectId) return null;
      if (getGitHubPageAvailable(projectId) === false) return null;
      const base = `/projects/${encodeURIComponent(projectId)}/integrations/github`;
      return presetId ? `${base}?add=${encodeURIComponent(presetId)}` : base;
    },
  });

  registerSourceCard(GITHUB_SOURCE_KIND, {
    isEnabled: () => githubTriggersEnabled(),
    load: () => import('./github-source-card.js'),
    render: (ctx) => html`
      <scion-github-source-card
        .projectId=${ctx.projectId}
        .triggers=${ctx.triggers ?? []}
      ></scion-github-source-card>
    `,
  });

  registerSourceEntryPoints(GITHUB_SOURCE_KIND, {
    isEnabled: () => githubTriggersEnabled(),
    load: () => import('./github-entry-points.js'),
    render: (ctx) => html`
      <scion-github-entry-points .projectId=${ctx.projectId}></scion-github-entry-points>
    `,
  });

  registerEventColumns(GITHUB_SOURCE_KIND, {
    isEnabled: () => githubTriggersEnabled(),
    columns: () => getGitHubEventColumns(),
  });

  registerEventDetail(GITHUB_SOURCE_KIND, {
    isEnabled: () => githubTriggersEnabled(),
    render: (ev) => renderGitHubEventDetail(ev),
  });

  registerActionEditor(GITHUB_COMMENT_ACTION_TYPE, createGitHubCommentActionEditorRegistration());

  registerProjectGitHubTab({
    id: 'automation',
    label: 'Automation',
    order: 10,
    requiresConnection: true,
    isEnabled: () => githubTriggersEnabled(),
    render: (ctx) => {
      void import('./github-automation-tab.js');
      return html`
        <scion-github-automation-tab
          .projectId=${ctx.projectId}
          .info=${ctx.info}
        ></scion-github-automation-tab>
      `;
    },
  });
}

registerGitHubExtensions();
