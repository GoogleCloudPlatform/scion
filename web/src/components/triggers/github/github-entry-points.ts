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
 * GitHub App entry-points section for the Project Triggers page Endpoints tab
 * (ptone/scion#10752).
 *
 * Renders the project's bound GitHub App installation and association status
 * as an entry-point table row alongside webhook endpoints, reusing
 * `fetchProjectGitHubResult` (single-flight deduplicated with
 * `<scion-github-source-card>`) and `resolveGitHubAssociationDisplay`.
 * Configuration remains on `/projects/{id}/github` (M5 §3.2a).
 *
 * Gated on `githubTriggersEnabled()`: renders nothing, sets `hidden`, and
 * makes zero API requests while `hub.github_triggers` (or `hub.triggers`) is off.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import type { ProjectGitHubInfo } from '../../../shared/types.js';
import {
  fetchProjectGitHubResult,
  isProjectGitHubConnected,
  isProjectGitHubVisible,
} from '../../../client/project-github.js';
import {
  resolveGitHubAssociationDisplay,
  type GitHubAssociationDisplay,
} from '../../pages/project-github-tabs.js';
import {
  FEATURE_FLAGS_CHANGED_EVENT,
  githubTriggersEnabled,
} from '../../../utils/feature-flags.js';
import { resourceStyles } from '../../shared/resource-styles.js';

function formatAssociationBasis(basis: ProjectGitHubInfo['association']['basis']): string {
  switch (basis) {
    case 'admin_binding':
      return 'Admin binding';
    case 'creator_push':
      return 'Creator push access';
    case 'creator_pull':
      return 'Creator pull access';
    default:
      return '';
  }
}

function statusBadgeVariant(
  dotClass: GitHubAssociationDisplay['dotClass']
): 'success' | 'warning' | 'danger' | 'neutral' {
  switch (dotClass) {
    case 'ok':
      return 'success';
    case 'degraded':
      return 'warning';
    case 'error':
      return 'danger';
    case 'disconnected':
    default:
      return 'neutral';
  }
}

@customElement('scion-github-entry-points')
export class ScionGithubEntryPoints extends LitElement {
  @property({ type: String })
  projectId = '';

  @state() private enabled = false;
  @state() private githubInfo: ProjectGitHubInfo | null = null;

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
    }
  };

  static override styles = [
    resourceStyles,
    css`
      :host {
        display: block;
      }

      :host([hidden]) {
        display: none;
      }

      .section-header {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.75rem;
        margin-bottom: 0.75rem;
      }

      .section-title {
        display: inline-flex;
        align-items: center;
        gap: 0.5rem;
        font-size: 0.9375rem;
        font-weight: 600;
        color: var(--scion-text);
        margin: 0;
      }

      .meta-stack {
        display: flex;
        flex-direction: column;
        gap: 0.25rem;
      }

      .entry-name {
        font-weight: 600;
        color: var(--scion-text);
      }

      .entry-detail {
        font-size: 0.75rem;
        color: var(--scion-text-muted);
      }

      .entry-mono {
        font-family: var(--scion-font-mono);
        font-size: 0.75rem;
        color: var(--scion-text-muted);
      }

      .badge-row {
        display: flex;
        flex-wrap: wrap;
        gap: 0.25rem;
        align-items: center;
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
    `,
  ];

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

    const res = await fetchProjectGitHubResult(targetProjectId);
    if (seq !== this.loadSeq || !this.isConnected || !this.enabled) return;

    if (!res.ok || !isProjectGitHubVisible(res.info)) {
      this.githubInfo = null;
      return;
    }
    this.githubInfo = res.info;
  }

  override render() {
    const visible = Boolean(this.enabled && this.githubInfo);
    this.hidden = !visible;
    if (!visible || !this.githubInfo) {
      return nothing;
    }

    const info = this.githubInfo;
    const connected = isProjectGitHubConnected(info);
    const assoc = resolveGitHubAssociationDisplay(info);
    const basisLabel = formatAssociationBasis(info.association.basis);
    const repo =
      info.remote?.owner && info.remote?.repo ? `${info.remote.owner}/${info.remote.repo}` : '';
    const installationId = info.association.installation_id;
    const accountLogin = info.association.account_login;
    const githubPageHref = `/projects/${encodeURIComponent(this.projectId)}/github`;

    return html`
      <section data-testid="github-entry-points">
        <div class="section-header">
          <h3 class="section-title">
            <sl-icon name="github"></sl-icon>
            GitHub App
          </h3>
        </div>

        <div class="table-container">
          <table>
            <thead>
              <tr>
                <th>Installation</th>
                <th>Repository</th>
                <th>Association</th>
                <th>Status</th>
                <th>Actions</th>
              </tr>
            </thead>
            <tbody>
              <tr data-testid="github-entry-point-row">
                <td>
                  <div class="meta-stack">
                    ${connected
                      ? html`
                          <span class="entry-name" data-testid="github-entry-point-installation">
                            ${accountLogin
                              ? `${accountLogin} (#${installationId})`
                              : `Installation #${installationId}`}
                          </span>
                        `
                      : html`
                          <span class="entry-name" data-testid="github-entry-point-installation">
                            Not connected
                          </span>
                        `}
                    ${info.app?.slug
                      ? html`<span class="entry-mono" data-testid="github-entry-point-app"
                          >@${info.app.slug}</span
                        >`
                      : nothing}
                  </div>
                </td>
                <td>
                  ${repo
                    ? html`<span class="entry-mono" data-testid="github-entry-point-repo"
                        >${repo}</span
                      >`
                    : html`<span class="entry-detail">—</span>`}
                </td>
                <td>
                  <div class="meta-stack">
                    ${basisLabel
                      ? html`
                          <div class="badge-row">
                            <sl-badge variant="neutral" data-testid="github-entry-point-basis"
                              >${basisLabel}</sl-badge
                            >
                          </div>
                        `
                      : html`<span class="entry-detail">—</span>`}
                    ${!info.association.authorized && info.association.reason
                      ? html`<span class="entry-detail" data-testid="github-entry-point-reason"
                          >${info.association.reason}</span
                        >`
                      : nothing}
                  </div>
                </td>
                <td>
                  <sl-badge
                    variant=${statusBadgeVariant(assoc.dotClass)}
                    data-testid="github-entry-point-status"
                  >
                    ${assoc.statusText}
                  </sl-badge>
                </td>
                <td>
                  <a
                    class="manage-link"
                    href=${githubPageHref}
                    data-testid="github-entry-point-manage-link"
                  >
                    Manage →
                  </a>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </section>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-github-entry-points': ScionGithubEntryPoints;
  }
}
