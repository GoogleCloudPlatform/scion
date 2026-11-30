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
 * Project GitHub extra read-only repositories card (M3.3).
 *
 * Lazily loaded by `project-github.ts` only when `hub.github_extra_repos` is
 * enabled so `main.js` stays unaffected and no requests are issued when off.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import type { ProjectGitHubInfo } from '../../shared/types.js';
import { apiFetch } from '../../client/api.js';
import { fetchProjectGitHub } from '../../client/project-github.js';
import { formatInstantWithZone } from '../../utils/time.js';
import { DisplayZoneController } from '../../utils/display-zone-controller.js';

type ExtraReposInfo = NonNullable<ProjectGitHubInfo['extra_repos']>;
type ExtraRepoEntry = ExtraReposInfo['repos'][number];

const REPO_NAME_RE = /^[A-Za-z0-9-]+\/[A-Za-z0-9._-]+$/;

/**
 * Map a Hub API error code + message from PUT/DELETE github-extra-repos to a
 * clear, user-facing explanation.
 */
export function formatExtraReposApiError(
  code: string | undefined,
  fallbackMessage: string,
  accountLogin?: string
): string {
  switch (code) {
    case 'owner_mismatch':
      return accountLogin
        ? `Repository owner must match the installation account (${accountLogin}).`
        : 'Repository owner does not match the project GitHub App installation account.';
    case 'repo_not_in_installation':
      return 'Repository is not accessible by this project’s GitHub App installation. Add it to the installation on GitHub first.';
    case 'creator_no_access':
      return 'The project creator does not have read access to this repository. Have a hub admin bind the installation or grant the creator access.';
    case 'extra_repos_disabled':
      return 'Extra read-only repositories are disabled by hub policy.';
    case 'conflict':
      return 'The extra repositories list was changed elsewhere; the list has been refreshed.';
    default:
      return fallbackMessage || 'Failed to update extra read-only repositories.';
  }
}

export function formatExtraRepoPolicyLabel(policy: string): string {
  switch (policy) {
    case 'project_admin':
      return 'Project admins';
    case 'hub_admin':
      return 'Hub admins only';
    case 'off':
      return 'Disabled by hub policy';
    default:
      return policy || 'Unknown';
  }
}

export function formatExtraRepoStatus(status: string): {
  label: string;
  dotClass: 'ok' | 'warn' | 'error';
} {
  switch (status) {
    case 'ok':
      return { label: 'ok', dotClass: 'ok' };
    case 'removed_from_installation':
      return { label: 'removed from installation', dotClass: 'warn' };
    case 'not_in_installation':
      return { label: 'not in installation', dotClass: 'warn' };
    case 'owner_mismatch':
      return { label: 'owner mismatch', dotClass: 'error' };
    case 'creator_no_access':
      return { label: 'creator lacks access', dotClass: 'error' };
    default:
      return { label: status || 'unknown', dotClass: 'warn' };
  }
}

@customElement('scion-project-github-extra-repos')
export class ScionProjectGithubExtraRepos extends LitElement {
  readonly _zone = new DisplayZoneController(this);

  @property({ type: String })
  projectId = '';

  @property({ type: Object })
  info: ProjectGitHubInfo | null = null;

  @state() private repoInput = '';
  @state() private saving = false;
  @state() private removingRepo: string | null = null;
  @state() private errorMessage: string | null = null;

  static override styles = css`
    :host {
      display: block;
      margin-top: 1.25rem;
    }

    .card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      padding: 1.25rem;
    }

    .card-header {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      margin-bottom: 1rem;
    }

    .card-title-group {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
    }

    .card-title-group h3 {
      margin: 0;
      font-size: 1rem;
      font-weight: 600;
      color: var(--scion-text);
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

    .chip-warn {
      background: var(--sl-color-warning-50);
      color: var(--sl-color-warning-800);
      border-color: var(--sl-color-warning-200);
    }

    .policy-notice {
      display: flex;
      align-items: flex-start;
      gap: 0.5rem;
      padding: 0.75rem 1rem;
      margin-bottom: 1rem;
      border-radius: var(--scion-radius);
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      font-size: 0.875rem;
      color: var(--scion-text-muted);
    }

    .error-banner {
      display: flex;
      align-items: flex-start;
      gap: 0.5rem;
      padding: 0.75rem 1rem;
      margin-bottom: 1rem;
      border-radius: var(--scion-radius);
      background: var(--sl-color-danger-50);
      border: 1px solid var(--sl-color-danger-200);
      color: var(--sl-color-danger-800);
      font-size: 0.875rem;
    }

    .repos-table {
      width: 100%;
      border-collapse: collapse;
      font-size: 0.875rem;
      margin-bottom: 1rem;
    }

    .repos-table th {
      text-align: left;
      font-weight: 600;
      font-size: 0.75rem;
      text-transform: uppercase;
      letter-spacing: 0.03em;
      color: var(--scion-text-muted);
      padding: 0.5rem 0.75rem;
      border-bottom: 1px solid var(--scion-border);
    }

    .repos-table td {
      padding: 0.625rem 0.75rem;
      border-bottom: 1px solid var(--scion-border);
      color: var(--scion-text);
      vertical-align: middle;
    }

    .repos-table tr:last-child td {
      border-bottom: none;
    }

    .repo-name {
      font-family: var(--scion-font-mono);
      font-weight: 500;
    }

    .status-cell {
      display: inline-flex;
      align-items: center;
      gap: 0.5rem;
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

    .status-dot.warn {
      background: var(--sl-color-warning-500);
    }

    .status-dot.error {
      background: var(--sl-color-danger-600);
    }

    .added-cell {
      color: var(--scion-text-muted);
      font-size: 0.8125rem;
    }

    .actions-cell {
      text-align: right;
      white-space: nowrap;
    }

    .empty-state {
      padding: 1rem 0;
      font-size: 0.875rem;
      color: var(--scion-text-muted);
    }

    .add-form {
      display: flex;
      flex-wrap: wrap;
      align-items: flex-end;
      gap: 0.75rem;
      margin-top: 0.75rem;
      margin-bottom: 1rem;
    }

    .add-form sl-input {
      flex: 1 1 16rem;
      max-width: 26rem;
    }

    .hint {
      margin: 0.5rem 0 0 0;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      line-height: 1.5;
    }

    .hint code {
      font-family: var(--scion-font-mono);
      font-size: 0.75rem;
      padding: 0.0625rem 0.25rem;
      border-radius: var(--scion-radius-sm);
      background: var(--scion-bg-subtle);
    }
  `;

  private get extraRepos(): ExtraReposInfo | null {
    return this.info?.extra_repos ?? null;
  }

  private get canEdit(): boolean {
    const extra = this.extraRepos;
    if (!extra || !this.info) return false;
    return (
      Boolean(this.info.can?.edit_extra_repos) &&
      extra.policy !== 'off' &&
      this.info.association?.installation_id != null
    );
  }

  private async extractError(res: Response): Promise<string> {
    const accountLogin = this.info?.association?.account_login || '';
    try {
      const data = (await res.json()) as {
        error?: { code?: string; message?: string } | string;
        message?: string;
      };
      if (data?.error && typeof data.error === 'object') {
        return formatExtraReposApiError(
          data.error.code,
          data.error.message || `HTTP ${res.status}`,
          accountLogin
        );
      }
      if (typeof data?.error === 'string') {
        return formatExtraReposApiError(data.error, data.message || data.error, accountLogin);
      }
      if (typeof data?.message === 'string') {
        return data.message;
      }
    } catch {
      // Non-JSON error body
    }
    return `Request failed (HTTP ${res.status}).`;
  }

  private emitInfoChanged(nextInfo: ProjectGitHubInfo): void {
    this.info = nextInfo;
    this.dispatchEvent(
      new CustomEvent<{ info: ProjectGitHubInfo }>('github-info-changed', {
        detail: { info: nextInfo },
        bubbles: true,
        composed: true,
      })
    );
  }

  private emitUpdated(updated: ExtraReposInfo): void {
    if (!this.info) return;
    this.emitInfoChanged({
      ...this.info,
      extra_repos: updated,
    });
  }

  private async refreshAfterConflict(): Promise<void> {
    const fresh = await fetchProjectGitHub(this.projectId);
    if (fresh) {
      this.emitInfoChanged(fresh);
    }
  }

  private async handleAdd(e?: Event): Promise<void> {
    e?.preventDefault();
    const extra = this.extraRepos;
    if (!extra || !this.canEdit || this.saving) return;

    const repo = this.repoInput.trim();
    if (!repo) return;

    if (!REPO_NAME_RE.test(repo)) {
      this.errorMessage = `Invalid repository "${repo}": expected owner/name.`;
      return;
    }

    if (extra.repos.some((r) => r.repo.toLowerCase() === repo.toLowerCase())) {
      this.errorMessage = `Repository "${repo}" is already listed.`;
      return;
    }

    this.saving = true;
    this.errorMessage = null;
    try {
      const nextRepos = [...extra.repos.map((r) => r.repo), repo];
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/github-extra-repos`,
        {
          method: 'PUT',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            repos: nextRepos,
            expected_version: extra.version,
          }),
        }
      );
      if (!res.ok) {
        const msg = await this.extractError(res);
        if (res.status === 409) {
          await this.refreshAfterConflict();
        }
        this.errorMessage = msg;
        return;
      }
      const updated = (await res.json()) as ExtraReposInfo;
      this.repoInput = '';
      this.emitUpdated(updated);
    } catch (err) {
      this.errorMessage = err instanceof Error ? err.message : 'Network error';
    } finally {
      this.saving = false;
    }
  }

  private async handleRemove(repoToRemove: string): Promise<void> {
    const extra = this.extraRepos;
    if (!extra || !this.canEdit || this.saving) return;

    this.saving = true;
    this.removingRepo = repoToRemove;
    this.errorMessage = null;
    try {
      const remaining = extra.repos
        .filter((r) => r.repo.toLowerCase() !== repoToRemove.toLowerCase())
        .map((r) => r.repo);

      let res: Response;
      if (remaining.length === 0) {
        const qs = extra.version ? `?expected_version=${encodeURIComponent(extra.version)}` : '';
        res = await apiFetch(
          `/api/v1/projects/${encodeURIComponent(this.projectId)}/github-extra-repos${qs}`,
          { method: 'DELETE' }
        );
      } else {
        res = await apiFetch(
          `/api/v1/projects/${encodeURIComponent(this.projectId)}/github-extra-repos`,
          {
            method: 'PUT',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
              repos: remaining,
              expected_version: extra.version,
            }),
          }
        );
      }
      if (!res.ok) {
        const msg = await this.extractError(res);
        if (res.status === 409) {
          await this.refreshAfterConflict();
        }
        this.errorMessage = msg;
        return;
      }
      const updated = (await res.json()) as ExtraReposInfo;
      this.emitUpdated(updated);
    } catch (err) {
      this.errorMessage = err instanceof Error ? err.message : 'Network error';
    } finally {
      this.saving = false;
      this.removingRepo = null;
    }
  }

  private formatAdded(entry: ExtraRepoEntry): string {
    const parts: string[] = [];
    if (entry.added_by) {
      parts.push(entry.added_by);
    }
    if (entry.added_at) {
      const formatted = formatInstantWithZone(entry.added_at);
      if (formatted) {
        parts.push(formatted);
      }
    }
    return parts.join(' · ') || '—';
  }

  override render(): TemplateResult | typeof nothing {
    const extra = this.extraRepos;
    if (!this.info || !extra) {
      return nothing;
    }

    const repos = extra.repos ?? [];
    const max = extra.max ?? 20;
    const atLimit = repos.length >= max;
    const accountLogin = this.info.association?.account_login || '';
    const policyOff = extra.policy === 'off';

    return html`
      <div class="card" data-testid="extra-repos-card">
        <div class="card-header">
          <div class="card-title-group">
            <h3>Extra read-only repositories</h3>
            <span class="chip" data-testid="extra-repos-count">${repos.length} of ${max}</span>
            <span class="chip ${policyOff ? 'chip-warn' : ''}" data-testid="extra-repos-policy">
              Policy: ${formatExtraRepoPolicyLabel(extra.policy)}
            </span>
          </div>
        </div>

        ${policyOff
          ? html`
              <div class="policy-notice" role="status" data-testid="extra-repos-policy-off">
                <sl-icon name="info-circle"></sl-icon>
                <span>
                  Extra read-only repositories are disabled by hub policy. Agents will not receive
                  extra-read tokens until a hub admin re-enables this policy.
                </span>
              </div>
            `
          : !this.canEdit && extra.policy === 'hub_admin'
            ? html`
                <div class="policy-notice" data-testid="extra-repos-hub-admin-notice">
                  <sl-icon name="info-circle"></sl-icon>
                  <span>
                    Only hub admins may edit extra read-only repositories under the current hub
                    policy.
                  </span>
                </div>
              `
            : nothing}
        ${this.errorMessage
          ? html`
              <div class="error-banner" role="alert" data-testid="extra-repos-error">
                <sl-icon name="exclamation-triangle"></sl-icon>
                <span>${this.errorMessage}</span>
              </div>
            `
          : nothing}
        ${repos.length > 0
          ? html`
              <table class="repos-table" data-testid="extra-repos-table">
                <thead>
                  <tr>
                    <th>Repository</th>
                    <th>Status</th>
                    <th>Added</th>
                    ${this.canEdit ? html`<th></th>` : nothing}
                  </tr>
                </thead>
                <tbody>
                  ${repos.map((entry) => {
                    const st = formatExtraRepoStatus(entry.status);
                    return html`
                      <tr data-testid="extra-repo-row" data-repo=${entry.repo}>
                        <td class="repo-name">${entry.repo}</td>
                        <td>
                          <span class="status-cell" data-testid="extra-repo-status">
                            <span class="status-dot ${st.dotClass}"></span>
                            ${st.label}
                          </span>
                        </td>
                        <td class="added-cell">${this.formatAdded(entry)}</td>
                        ${this.canEdit
                          ? html`
                              <td class="actions-cell">
                                <sl-button
                                  size="small"
                                  variant="danger"
                                  outline
                                  ?disabled=${this.saving}
                                  ?loading=${this.removingRepo === entry.repo}
                                  data-testid="extra-repo-remove"
                                  @click=${(): void => {
                                    void this.handleRemove(entry.repo);
                                  }}
                                >
                                  Remove
                                </sl-button>
                              </td>
                            `
                          : nothing}
                      </tr>
                    `;
                  })}
                </tbody>
              </table>
            `
          : html`
              <div class="empty-state" data-testid="extra-repos-empty">
                No extra read-only repositories configured.
              </div>
            `}
        ${this.canEdit
          ? html`
              <form
                class="add-form"
                data-testid="extra-repos-add-form"
                @submit=${(e: Event): void => {
                  void this.handleAdd(e);
                }}
              >
                <sl-input
                  label="Add repository"
                  placeholder=${accountLogin ? `${accountLogin}/repo-name` : 'owner/repo-name'}
                  .value=${this.repoInput}
                  ?disabled=${this.saving || atLimit}
                  data-testid="extra-repo-input"
                  @sl-input=${(e: Event): void => {
                    this.repoInput = (e.target as HTMLInputElement).value;
                    if (this.errorMessage) this.errorMessage = null;
                  }}
                ></sl-input>
                <sl-button
                  type="submit"
                  variant="primary"
                  ?disabled=${this.saving || atLimit || !this.repoInput.trim()}
                  ?loading=${this.saving && this.removingRepo === null}
                  data-testid="extra-repo-add-btn"
                >
                  <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                  Add repository
                </sl-button>
              </form>
            `
          : nothing}

        <p class="hint">
          Agents can <code>git clone</code>/<code>fetch</code> these, and hub-side
          <code>gh://</code> skills can load from them, with a <strong>read-only</strong> token. The
          token is never stored in the agent's env or
          files.${accountLogin ? ` Same installation account (${accountLogin}) only.` : ''}
        </p>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-project-github-extra-repos': ScionProjectGithubExtraRepos;
  }
}
