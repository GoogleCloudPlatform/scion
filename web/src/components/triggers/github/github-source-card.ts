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
 * Compact GitHub reference card for the Project Triggers page Sources header
 * (M5 §3.2a, §8 item 3).
 *
 * Displays association status, command/event-automation counts, triggers
 * readiness (shared `<scion-integration-readiness>` renderer), and a link to
 * `/projects/{id}/github`. Contains no configuration controls.
 *
 * Gated on `githubTriggersEnabled()`: renders nothing and makes zero requests
 * while `hub.github_triggers` (or `hub.triggers`) is off.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import type { ProjectGitHubInfo } from '../../../shared/types.js';
import { apiFetch } from '../../../client/api.js';
import {
  fetchProjectGitHubResult,
  isProjectGitHubConnected,
  isProjectGitHubVisible,
} from '../../../client/project-github.js';
import {
  FEATURE_FLAGS_CHANGED_EVENT,
  githubTriggersEnabled,
} from '../../../utils/feature-flags.js';
import '../../shared/integration-readiness.js';
import type { IntegrationReadiness } from '../../shared/integration-readiness.js';
import type { TriggerDefinition } from '../types.js';
import { GITHUB_COMMAND_PRESET_ID, GITHUB_SOURCE_KIND } from './constants.js';

interface GitHubTriggerSourceSettings {
  readiness?: IntegrationReadiness | null;
}

export interface GitHubAssociationDisplay {
  dotClass: 'ok' | 'degraded' | 'error' | 'disconnected';
  statusText: string;
}

/**
 * Resolves the association status dot and text from `ProjectGitHubInfo`,
 * matching `scion-page-project-github`'s status header (M5 §8 item 3).
 */
export function resolveGitHubAssociationDisplay(info: ProjectGitHubInfo): GitHubAssociationDisplay {
  if (!isProjectGitHubConnected(info)) {
    return { dotClass: 'disconnected', statusText: 'Not connected' };
  }
  if (!info.association.authorized) {
    if (info.association.verified === false) {
      return { dotClass: 'disconnected', statusText: 'Unverified' };
    }
    return { dotClass: 'error', statusText: 'Not authorized' };
  }
  switch (info.status?.state) {
    case 'ok':
      return { dotClass: 'ok', statusText: 'Connected' };
    case 'degraded':
      return { dotClass: 'degraded', statusText: 'Degraded' };
    case 'error':
      return { dotClass: 'error', statusText: 'Error' };
    case 'unchecked':
    default:
      return { dotClass: 'disconnected', statusText: 'Unchecked' };
  }
}

/**
 * Counts form-managed GitHub commands (`github.command`) and event automations
 * (all other GitHub presets) from the project's trigger list.
 */
export function countGitHubAutomations(triggers: readonly TriggerDefinition[]): {
  commands: number;
  eventAutomations: number;
} {
  let commands = 0;
  let eventAutomations = 0;
  for (const tr of triggers) {
    if (tr.source?.kind !== GITHUB_SOURCE_KIND) continue;
    const form = tr.match?.form;
    if (!form || typeof form !== 'object') continue;
    const preset = (form as Record<string, unknown>)['preset'];
    if (typeof preset !== 'string' || preset.length === 0) continue;
    if (preset === GITHUB_COMMAND_PRESET_ID) {
      commands++;
    } else {
      eventAutomations++;
    }
  }
  return { commands, eventAutomations };
}

@customElement('scion-github-source-card')
export class ScionGithubSourceCard extends LitElement {
  @property({ type: String })
  projectId = '';

  @property({ type: Array })
  triggers: TriggerDefinition[] = [];

  @state() private enabled = false;
  @state() private githubInfo: ProjectGitHubInfo | null = null;
  @state() private fallbackReadiness: IntegrationReadiness | null = null;

  private loadSeq = 0;
  private lastLoadedProjectId = '';

  private boundOnFlagsChanged = (): void => {
    const next = githubTriggersEnabled();
    if (next === this.enabled) return;
    this.enabled = next;
    if (next && this.projectId && this.projectId !== this.lastLoadedProjectId) {
      void this.loadInfo();
    } else if (!next) {
      this.lastLoadedProjectId = '';
      this.githubInfo = null;
      this.fallbackReadiness = null;
    }
  };

  static override styles = css`
    :host {
      display: block;
    }

    .card {
      display: flex;
      flex-direction: column;
      gap: 0.625rem;
      padding: 0.875rem 1.125rem;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
    }

    .card-top {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem 1rem;
    }

    .card-title-group {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem 0.75rem;
    }

    .card-title {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      font-size: 0.9375rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .assoc-status {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      font-size: 0.8125rem;
      font-weight: 500;
      color: var(--scion-text);
    }

    .status-dot {
      display: inline-block;
      width: 8px;
      height: 8px;
      border-radius: var(--scion-radius-full, 9999px);
      flex-shrink: 0;
    }

    .status-dot.ok {
      background: var(--sl-color-success-600);
    }

    .status-dot.degraded {
      background: var(--sl-color-yellow-500);
    }

    .status-dot.error {
      background: var(--sl-color-danger-600);
    }

    .status-dot.disconnected {
      background: var(--scion-text-disabled);
    }

    .chip {
      font-size: 0.75rem;
      padding: 0.125rem 0.5rem;
      border-radius: var(--scion-radius-full, 9999px);
      background: var(--scion-bg-subtle);
      color: var(--scion-text-muted);
      border: 1px solid var(--scion-border);
      white-space: nowrap;
    }

    .repo-code {
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .manage-link {
      color: var(--scion-primary);
      font-size: 0.8125rem;
      font-weight: 500;
      text-decoration: none;
      white-space: nowrap;
    }

    .manage-link:hover {
      text-decoration: underline;
    }

    .card-summary {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem 0.75rem;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .card-summary strong {
      color: var(--scion-text);
    }

    .sep {
      color: var(--scion-border);
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFlagsChanged);
    this.enabled = githubTriggersEnabled();
    if (this.enabled && this.projectId) {
      void this.loadInfo();
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFlagsChanged);
  }

  override updated(changed: Map<string, unknown>): void {
    if (changed.has('projectId') && this.enabled && this.projectId) {
      if (this.projectId !== this.lastLoadedProjectId) {
        void this.loadInfo();
      }
    }
  }

  private async loadInfo(): Promise<void> {
    if (!this.enabled || !this.projectId) return;
    const seq = ++this.loadSeq;
    const targetProjectId = this.projectId;
    this.lastLoadedProjectId = targetProjectId;
    this.fallbackReadiness = null;

    const res = await fetchProjectGitHubResult(targetProjectId);
    if (seq !== this.loadSeq || !this.isConnected || !this.enabled) return;

    if (!res.ok || !isProjectGitHubVisible(res.info)) {
      this.githubInfo = null;
      return;
    }
    this.githubInfo = res.info;

    // If the project GitHub read model didn't include triggers_readiness,
    // fall back to trigger-sources/github (best-effort, silent on 404/403).
    if (!res.info.triggers_readiness && isProjectGitHubConnected(res.info)) {
      try {
        const srcRes = await apiFetch(
          `/api/v1/projects/${encodeURIComponent(targetProjectId)}/trigger-sources/github`,
          { suppressAccessDeniedToast: true }
        );
        if (seq !== this.loadSeq || !this.isConnected || !this.enabled) return;
        if (srcRes.ok) {
          const data = (await srcRes.json()) as GitHubTriggerSourceSettings;
          if (data.readiness) {
            this.fallbackReadiness = data.readiness;
          }
        }
      } catch {
        // Non-blocking fallback.
      }
    }
  }

  override render() {
    if (!this.enabled || !this.githubInfo) {
      return nothing;
    }

    const info = this.githubInfo;
    const assoc = resolveGitHubAssociationDisplay(info);
    const repo =
      info.remote?.owner && info.remote?.repo ? `${info.remote.owner}/${info.remote.repo}` : '';
    const readiness = info.triggers_readiness ?? this.fallbackReadiness;
    const counts = countGitHubAutomations(this.triggers);
    const githubPageHref = `/projects/${encodeURIComponent(this.projectId)}/github`;

    return html`
      <div class="card" data-testid="github-source-card">
        <div class="card-top">
          <div class="card-title-group">
            <span class="card-title">
              <sl-icon name="github"></sl-icon>
              GitHub
            </span>
            <span class="assoc-status" data-testid="github-source-card-association">
              <span class="status-dot ${assoc.dotClass}" aria-hidden="true"></span>
              ${assoc.statusText}
            </span>
            ${repo
              ? html`<code class="repo-code" data-testid="github-source-card-repo">${repo}</code>`
              : nothing}
            ${info.app?.slug
              ? html`<span class="chip" data-testid="github-source-card-app"
                  >@${info.app.slug}</span
                >`
              : nothing}
          </div>
          <a
            class="manage-link"
            href=${githubPageHref}
            data-testid="github-source-card-manage-link"
          >
            Manage on GitHub page →
          </a>
        </div>

        <div class="card-summary" data-testid="github-source-card-summary">
          <span data-testid="github-source-card-counts">
            <strong>${counts.commands}</strong> ${counts.commands === 1 ? 'command' : 'commands'} ·
            <strong>${counts.eventAutomations}</strong>
            ${counts.eventAutomations === 1 ? 'event automation' : 'event automations'}
          </span>
          ${readiness
            ? html`
                <span class="sep" aria-hidden="true">·</span>
                <scion-integration-readiness
                  compact
                  label="Readiness"
                  .readiness=${readiness}
                  data-testid="github-source-card-readiness"
                ></scion-integration-readiness>
              `
            : nothing}
        </div>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-github-source-card': ScionGithubSourceCard;
  }
}
