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
 * Jira event detail section rendered inside the shared neutral event detail
 * dialog (`[data-ext-event-detail]`) via `registerEventDetail('jira', ...)`.
 *
 * Builds the external Jira issue URL ONLY from the server-provided `site_url`
 * fetched from `GET /api/v1/projects/{id}/jira` (cached per project), never
 * from a URL field in the event payload.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch } from '../../../client/api.js';
import type { ProjectJiraReadModel } from '../../admin/admin-jira-types.js';
import type { TriggerEventDetail } from '../types.js';
import { buildSafeJiraIssueUrl } from './types.js';

const siteUrlCache = new Map<string, string | null>();
const inflightSiteFetches = new Map<string, Promise<string | null>>();

async function fetchProjectJiraSiteUrl(projectId: string): Promise<string | null> {
  if (!projectId) return null;
  if (siteUrlCache.has(projectId)) {
    return siteUrlCache.get(projectId) ?? null;
  }
  const existing = inflightSiteFetches.get(projectId);
  if (existing) return existing;

  const p = (async () => {
    try {
      const res = await apiFetch(`/api/v1/projects/${encodeURIComponent(projectId)}/jira`, {
        suppressAccessDeniedToast: true,
      });
      if (!res.ok) {
        if (res.status === 403 || res.status === 404) {
          siteUrlCache.set(projectId, null);
        }
        return null;
      }
      const data = (await res.json()) as ProjectJiraReadModel;
      const url = data.site_configured && data.site_url ? data.site_url : null;
      siteUrlCache.set(projectId, url);
      return url;
    } catch {
      return null;
    } finally {
      inflightSiteFetches.delete(projectId);
    }
  })();

  inflightSiteFetches.set(projectId, p);
  return p;
}

/** @internal test-only: clears the per-project Jira site URL cache. */
export function clearJiraSiteUrlCacheForTests(): void {
  siteUrlCache.clear();
  inflightSiteFetches.clear();
}

const DISPLAY_LIST_KEYS = [
  'labels',
  'labels_added',
  'labels_removed',
  'changed_fields',
  'mentions',
] as const;

@customElement('scion-jira-event-detail')
export class ScionJiraEventDetail extends LitElement {
  @property({ type: Object })
  event: TriggerEventDetail | null = null;

  @state() private siteUrl: string | null = null;

  private loadSeq = 0;
  private loadedProjectId = '';

  static override styles = css`
    :host {
      display: block;
    }

    .detail-heading {
      font-size: 0.75rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.04em;
      color: var(--scion-text-muted);
      margin-bottom: 0.5rem;
    }

    .summary-row {
      display: flex;
      flex-wrap: wrap;
      align-items: baseline;
      gap: 0.5rem;
      margin-bottom: 0.5rem;
      font-size: 0.875rem;
      color: var(--scion-text);
    }

    .issue-link {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
      font-family: var(--scion-font-mono);
      font-weight: 600;
      color: var(--scion-primary);
      text-decoration: none;
    }

    .issue-link:hover {
      text-decoration: underline;
    }

    .issue-key-plain {
      font-family: var(--scion-font-mono);
      font-weight: 600;
      color: var(--scion-text);
    }

    .meta-table {
      width: 100%;
      border-collapse: collapse;
      font-size: 0.8125rem;
    }

    .meta-table td {
      padding: 0.25rem 0.5rem 0.25rem 0;
      vertical-align: top;
      color: var(--scion-text);
    }

    .meta-table td.label {
      width: 9rem;
      color: var(--scion-text-muted);
      white-space: nowrap;
    }

    .mono {
      font-family: var(--scion-font-mono);
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    void this.ensureSiteUrl();
  }

  override updated(changed: Map<string, unknown>): void {
    if (changed.has('event')) {
      void this.ensureSiteUrl();
    }
  }

  private async ensureSiteUrl(): Promise<void> {
    const projectId = this.event?.projectId ?? '';
    if (!projectId) {
      this.loadedProjectId = '';
      this.siteUrl = null;
      return;
    }
    if (projectId === this.loadedProjectId && siteUrlCache.has(projectId)) {
      this.siteUrl = siteUrlCache.get(projectId) ?? null;
      return;
    }
    const seq = ++this.loadSeq;
    this.loadedProjectId = projectId;
    this.siteUrl = null;
    const url = await fetchProjectJiraSiteUrl(projectId);
    if (seq !== this.loadSeq || !this.isConnected) return;
    this.siteUrl = url;
  }

  override render() {
    const ev = this.event;
    if (!ev) return nothing;

    const attrs = ev.attributes ?? {};
    const lists = ev.lists ?? {};

    const issueKey = attrs['issue_key'] || '';
    const summary = attrs['summary'] || '';
    const status = attrs['status'] || '';
    const statusFrom = attrs['status_from'] || '';
    const statusTo = attrs['status_to'] || '';
    const issueUrl = buildSafeJiraIssueUrl(this.siteUrl, attrs['site'], issueKey);

    const statusDisplay =
      statusFrom && statusTo ? `${statusFrom} → ${statusTo}` : statusTo ? `→ ${statusTo}` : status;

    const listRows = DISPLAY_LIST_KEYS.filter(
      (k) => Array.isArray(lists[k]) && lists[k].length > 0
    ).map((k) => ({ key: k, values: lists[k] }));

    if (!issueKey && !summary && !statusDisplay && listRows.length === 0) {
      return nothing;
    }

    return html`
      <div data-testid="jira-event-detail">
        <div class="detail-heading">Jira Issue</div>
        ${issueKey || summary
          ? html`
              <div class="summary-row">
                ${issueKey
                  ? issueUrl
                    ? html`
                        <a
                          class="issue-link"
                          href=${issueUrl}
                          target="_blank"
                          rel="noopener noreferrer"
                          data-testid="jira-issue-link"
                        >
                          ${issueKey}
                          <sl-icon name="box-arrow-up-right"></sl-icon>
                        </a>
                      `
                    : html`
                        <span class="issue-key-plain" data-testid="jira-issue-key-plain">
                          ${issueKey}
                        </span>
                      `
                  : nothing}
                ${summary
                  ? html`<span data-testid="jira-issue-summary">${summary}</span>`
                  : nothing}
              </div>
            `
          : nothing}
        ${statusDisplay || listRows.length > 0
          ? html`
              <table class="meta-table">
                ${statusDisplay
                  ? html`
                      <tr>
                        <td class="label">Status</td>
                        <td data-testid="jira-status-display">${statusDisplay}</td>
                      </tr>
                    `
                  : nothing}
                ${listRows.map(
                  (row) => html`
                    <tr>
                      <td class="label mono">${row.key}</td>
                      <td data-testid=${`jira-list-${row.key}`}>${row.values.join(', ')}</td>
                    </tr>
                  `
                )}
              </table>
            `
          : nothing}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-jira-event-detail': ScionJiraEventDetail;
  }
}
