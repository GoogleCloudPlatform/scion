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
 * A project's artifacts: the artifacts homed in
 * the project, and those other projects shared with it, that the caller can
 * read, newest first, with search, a "Shared with this project" filter,
 * paging and a New artifact button. A shared row is badged and names the
 * project it comes from; a row whose owner was deleted has the Owner
 * deleted badge and its owner struck through. A row opens the artifact's
 * page.
 */

import { LitElement, html, css, nothing } from 'lit';
import type { TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { navigateTo, replaceSearch } from '../../client/navigation.js';
import { formatInstant } from '../../utils/time.js';
import { artifactPagePath, listProjectArtifacts } from '../../client/artifacts.js';
import {
  principalLabel,
  principalName,
  projectName,
  shortId,
} from '../../client/principal-names.js';
import type { ArtifactListItem, ArtifactResponse } from '../../client/artifacts.js';
import {
  getViewSchema,
  hasIsFlagInQuery,
  knownKeysFor,
  parse as parseFilterQuery,
  serverSubset,
  toggleIsFlagInQueryWithNotice,
  validate as validateFilterQuery,
  type ValueSuggestion,
  type ViewSchema,
} from '../../shared/filter-query/index.js';
import {
  ARTIFACTS_REVIEW_DRAFTS_FLAG,
  ARTIFACTS_REVIEW_REQUESTS_FLAG,
  isFeatureEnabled,
} from '../../utils/feature-flags.js';
import type { FilterCommitDetail, FilterInputDetail } from './filter-box/filter-box.js';
import './filter-box/filter-box.js';
import { ownerDeletedBadge, ownerDeletedStyles } from './artifact-owner-deleted.js';
import {
  DEFAULT_ARTIFACT_PAGE_SIZE,
  artifactPaginationStyles,
  parseArtifactPageSize,
  renderArtifactPagination,
  type ArtifactPageSize,
} from './artifact-pagination.js';
import './artifact-publish-dialog.js';

/** Most pages one load follows past empty pages before showing what it has. */
const MAX_EMPTY_FOLLOWS = 10;

const PROJECT_ARTIFACTS_SCHEMA: ViewSchema = getViewSchema('artifacts-project') ?? {
  view: 'artifacts-project',
  keys: [],
  textHelp: 'Matches artifact title or key',
};

@customElement('scion-artifact-list')
export class ScionArtifactList extends LitElement {
  @property({ type: String }) projectId = '';
  /** The signed-in user, shown as "You" in the Owner column. */
  @property({ type: String }) currentUserId = '';
  /** URL query parameter used to persist the filter query (defaults to `q`). */
  @property({ type: String }) urlParam = 'q';

  @state() private items: ArtifactListItem[] = [];
  @state() private pageSize: ArtifactPageSize = DEFAULT_ARTIFACT_PAGE_SIZE;
  @state() private currentCursor = '';
  @state() private nextCursor = '';
  @state() private cursorStack: string[] = [];
  @state() private loading = true;
  @state() private error: string | null = null;
  @state() private filterQueryText = '';
  @state() private filterNotice = '';
  private committedServerQ = '';
  @state() private publishOpen = false;
  /** The caller may publish here: canCreate on the list (ptone/scion#4584). */
  @state() private canCreate = false;
  /** Owner display names by "kind:id"; missing while unknown. */
  @state() private names = new Map<string, string>();

  private abort: AbortController | null = null;

  static override styles = css`
    ${ownerDeletedStyles}
    ${artifactPaginationStyles}
    :host {
      display: block;
    }
    .toolbar {
      display: flex;
      flex-wrap: wrap;
      gap: 0.75rem;
      align-items: center;
      margin-bottom: 0.75rem;
    }
    .toolbar .spacer {
      flex: 1;
    }
    .filter-chip {
      appearance: none;
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text-secondary);
      border-radius: var(--scion-radius);
      padding: 0.3125rem 0.625rem;
      font: inherit;
      font-size: 0.8125rem;
      line-height: 1.25;
      cursor: pointer;
      transition:
        background-color 120ms ease,
        border-color 120ms ease,
        color 120ms ease;
    }
    .filter-chip:hover {
      background: var(--scion-bg-subtle);
      color: var(--scion-text);
    }
    .filter-chip.active {
      background: var(--scion-primary-tint);
      border-color: var(--scion-primary);
      color: var(--scion-primary);
      font-weight: 500;
    }
    table {
      width: 100%;
      border-collapse: collapse;
      font-size: 0.875rem;
      background: var(--scion-surface, #ffffff);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius, 0.5rem);
    }
    th {
      text-align: left;
      font-weight: 600;
      font-size: 0.75rem;
      text-transform: uppercase;
      letter-spacing: 0.03em;
      color: var(--sl-color-neutral-600);
      padding: 0.5rem 0.75rem;
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
    }
    td {
      padding: 0.5rem 0.75rem;
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
      vertical-align: middle;
    }
    tbody tr {
      cursor: pointer;
    }
    tbody tr:hover {
      background: var(--scion-bg-subtle, #f8fafc);
    }
    .title {
      display: inline-flex;
      align-items: center;
      gap: 0.4rem;
      color: inherit;
      text-decoration: none;
      font-weight: 500;
    }
    .key {
      display: block;
      font-family: var(--scion-font-mono, monospace);
      font-size: 0.75rem;
      color: var(--sl-color-neutral-500);
      margin-left: 1.4rem;
    }
    .muted {
      color: var(--sl-color-neutral-600);
    }
    sl-badge.shared {
      margin-left: 0.375rem;
    }
    sl-badge.shared sl-icon {
      vertical-align: -0.125em;
    }
    .from {
      margin-left: 0.25rem;
      font-size: 0.75rem;
      color: var(--sl-color-neutral-500);
    }
    .empty {
      text-align: center;
      padding: 2.5rem 1rem;
      color: var(--sl-color-neutral-600);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius, 0.5rem);
      background: var(--scion-surface, #ffffff);
    }
    .empty > sl-icon {
      font-size: 2.5rem;
      color: var(--sl-color-neutral-400);
    }
    .empty h3 {
      margin: 0.5rem 0 0.25rem;
      color: var(--scion-text, #1e293b);
    }
    .empty p {
      margin: 0 0 1rem;
    }
    .help {
      margin-top: 0.75rem;
      font-size: 0.8125rem;
    }
    .help-panel {
      background: var(--scion-surface, #ffffff);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius, 0.5rem);
      box-shadow: var(--sl-shadow-large);
      padding: 0.75rem 1rem;
      max-width: 26rem;
      text-align: left;
      font-size: 0.8125rem;
    }
    .help-panel pre {
      margin: 0.4rem 0 0;
      white-space: pre-wrap;
      font-family: var(--scion-font-mono, monospace);
      font-size: 0.75rem;
      background: var(--scion-bg-subtle, #f8fafc);
      padding: 0.5rem;
      border-radius: var(--scion-radius-sm);
    }
    .error-state,
    .loading-state {
      text-align: center;
      padding: 2rem;
      color: var(--sl-color-neutral-500);
    }
  `;

  private get reviewRequestsEnabled(): boolean {
    return isFeatureEnabled(ARTIFACTS_REVIEW_REQUESTS_FLAG);
  }

  private get reviewDraftsEnabled(): boolean {
    return isFeatureEnabled(ARTIFACTS_REVIEW_DRAFTS_FLAG);
  }

  override connectedCallback(): void {
    super.connectedCallback();
    const params = new URLSearchParams(window.location.search);
    const reviewParam = params.get('review_on_latest') ?? params.get('review_pending');
    const requestedParam = params.get('requested');
    const hasLegacyReview = reviewParam === '1' || reviewParam === 'true';
    const hasLegacyRequested =
      this.reviewRequestsEnabled && (requestedParam === '1' || requestedParam === 'true');
    const draftsParam = params.get('drafts');
    const hasLegacyDrafts =
      this.reviewDraftsEnabled && (draftsParam === '1' || draftsParam === 'true');
    const ownerParam = params.get('owner');
    const hasLegacyAgentOwner = Boolean(ownerParam && /^agent:\S+$/.test(ownerParam));
    let urlQ = params.get(this.urlParam) ?? '';
    let migratedLegacy = false;
    if (
      !urlQ &&
      (hasLegacyReview || hasLegacyRequested || hasLegacyDrafts || hasLegacyAgentOwner)
    ) {
      const migrated: string[] = [];
      if (hasLegacyReview) migrated.push('is:reviewed');
      if (hasLegacyRequested) migrated.push('is:requested');
      if (hasLegacyDrafts) migrated.push('is:draft');
      if (hasLegacyAgentOwner && ownerParam) migrated.push(`owner:${ownerParam}`);
      urlQ = migrated.join(' ');
      migratedLegacy = true;
    }
    this.pageSize = parseArtifactPageSize(params.get('limit'));
    const urlCursor = params.get('cursor') ?? '';
    if (urlCursor) {
      this.currentCursor = urlCursor;
      this.cursorStack = [''];
    }
    if (urlQ) {
      this.filterQueryText = urlQ;
      const parsed = parseFilterQuery(urlQ, knownKeysFor(PROJECT_ARTIFACTS_SCHEMA));
      if (!parsed.error && parsed.query) {
        const v = validateFilterQuery(parsed.query, PROJECT_ARTIFACTS_SCHEMA, urlQ);
        if (!v.error) {
          this.committedServerQ = serverSubset(parsed.query, PROJECT_ARTIFACTS_SCHEMA);
        }
      }
      if (migratedLegacy) {
        this.syncUrlState();
      }
    }
    void this.load();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.abort?.abort();
  }

  private get pageNumber(): number {
    return this.cursorStack.length + 1;
  }

  private get hasPreviousPage(): boolean {
    return this.cursorStack.length > 0;
  }

  private get hasNextPage(): boolean {
    return this.nextCursor !== '';
  }

  private resetPagination(): void {
    this.currentCursor = '';
    this.nextCursor = '';
    this.cursorStack = [];
  }

  private async load(): Promise<void> {
    if (!this.projectId) return;
    this.abort?.abort();
    const abort = new AbortController();
    this.abort = abort;
    this.loading = true;
    this.nextCursor = '';
    // Until this list answers, New artifact follows no earlier answer.
    this.canCreate = false;
    this.error = null;
    try {
      let items: ArtifactListItem[] = [];
      let cursor = this.currentCursor;
      // A page may be short, even empty, and still have a cursor (the hub
      // examines a bounded number of rows per request), so keep following
      // it until there is a row to show or the walk ends.
      for (let follow = 0; follow < MAX_EMPTY_FOLLOWS; follow++) {
        const page = await listProjectArtifacts(this.projectId, {
          q: this.committedServerQ,
          cursor,
          ...(this.pageSize !== DEFAULT_ARTIFACT_PAGE_SIZE ? { limit: this.pageSize } : {}),
          signal: abort.signal,
        });
        if (abort.signal.aborted) return;
        items = [...items, ...page.artifacts];
        cursor = page.nextCursor ?? '';
        this.canCreate = page.canCreate === true;
        if (page.artifacts.length > 0 || !cursor) break;
      }
      this.items = items;
      this.nextCursor = cursor;
      this.resolveNames(items);
    } catch (err) {
      if (abort.signal.aborted) return;
      this.items = [];
      this.error = err instanceof Error ? err.message : 'Could not load artifacts';
    } finally {
      if (this.abort === abort) {
        this.loading = false;
      }
    }
  }

  private goNextPage(): void {
    if (!this.nextCursor || this.loading) return;
    this.cursorStack = [...this.cursorStack, this.currentCursor];
    this.currentCursor = this.nextCursor;
    this.syncUrlState();
    void this.load();
  }

  private goPreviousPage(): void {
    if (this.cursorStack.length === 0 || this.loading) return;
    const prev = this.cursorStack[this.cursorStack.length - 1] ?? '';
    this.cursorStack = this.cursorStack.slice(0, -1);
    this.currentCursor = prev;
    this.syncUrlState();
    void this.load();
  }

  private onPageSizeChange(size: ArtifactPageSize): void {
    if (size === this.pageSize) return;
    this.pageSize = size;
    this.resetPagination();
    this.syncUrlState();
    void this.load();
  }

  private open(item: ArtifactListItem): void {
    navigateTo(artifactPagePath({ id: item.id, scopeRef: item.scopeRef || this.projectId }));
  }

  private onPublished = (e: CustomEvent<ArtifactResponse>): void => {
    this.publishOpen = false;
    const a = e.detail.artifact;
    navigateTo(artifactPagePath({ id: a.id, scopeRef: a.scopeRef || this.projectId }));
  };

  private syncUrlState(): void {
    const params = new URLSearchParams(window.location.search);
    const trimmed = this.filterQueryText.trim();
    if (trimmed) {
      params.set(this.urlParam, trimmed);
    } else {
      params.delete(this.urlParam);
    }
    if (this.currentCursor) {
      params.set('cursor', this.currentCursor);
    } else {
      params.delete('cursor');
    }
    if (this.pageSize !== DEFAULT_ARTIFACT_PAGE_SIZE) {
      params.set('limit', String(this.pageSize));
    } else {
      params.delete('limit');
    }
    params.delete('review_on_latest');
    params.delete('review_pending');
    params.delete('requested');
    params.delete('drafts');
    const ownerParam = params.get('owner');
    if (ownerParam && ownerParam.startsWith('agent:')) {
      params.delete('owner');
    }
    replaceSearch(params);
  }

  private onFilterInput = (e: CustomEvent<FilterInputDetail>): void => {
    this.filterNotice = '';
    this.filterQueryText = e.detail.value;
  };

  private onFilterCommit = (e: CustomEvent<FilterCommitDetail>): void => {
    this.filterNotice = '';
    this.filterQueryText = e.detail.value;
    if (e.detail.serverQ === this.committedServerQ) {
      this.syncUrlState();
      return;
    }
    this.committedServerQ = e.detail.serverQ;
    this.resetPagination();
    this.syncUrlState();
    void this.load();
  };

  private onFlagChipClick(flag: 'shared' | 'reviewed' | 'requested' | 'draft'): void {
    const edit = toggleIsFlagInQueryWithNotice(
      this.filterQueryText,
      flag,
      [],
      PROJECT_ARTIFACTS_SCHEMA
    );
    const next = edit.value;
    this.filterNotice = edit.notice ?? '';
    if (next === this.filterQueryText) return;
    this.filterQueryText = next;
    const parsed = parseFilterQuery(next, knownKeysFor(PROJECT_ARTIFACTS_SCHEMA));
    if (!parsed.error && parsed.query) {
      const v = validateFilterQuery(parsed.query, PROJECT_ARTIFACTS_SCHEMA, next);
      if (!v.error) {
        const nextQ = serverSubset(parsed.query, PROJECT_ARTIFACTS_SCHEMA);
        if (nextQ !== this.committedServerQ) {
          this.committedServerQ = nextQ;
          this.resetPagination();
          this.syncUrlState();
          void this.load();
          return;
        }
      }
    }
    this.syncUrlState();
  }

  private suggestValues = (key: string): ValueSuggestion[] => {
    if (key.toLowerCase() !== 'owner') return [];
    const seen = new Set<string>();
    const out: ValueSuggestion[] = [];
    for (const a of this.items) {
      if (a.ownerKind !== 'agent' || !a.ownerRef) continue;
      const val = `agent:${a.ownerRef}`;
      if (!seen.has(val)) {
        seen.add(val);
        const label = this.names.get(val) || shortId(a.ownerRef);
        out.push({ value: val, label, help: 'agent' });
      }
    }
    return out;
  };

  private resolveNames(items: ArtifactListItem[]): void {
    for (const item of items) {
      if (item.sharedWithScope && item.scopeRef) {
        const pkey = `project:${item.scopeRef}`;
        if (!this.names.has(pkey)) {
          void projectName(item.scopeRef).then((name) => {
            if (name && this.isConnected && !this.names.has(pkey)) {
              this.names = new Map(this.names).set(pkey, name);
            }
          });
        }
      }
      const key = `${item.ownerKind}:${item.ownerRef}`;
      if (this.names.has(key)) continue;
      // The signed-in user is shown as "You"; no lookup is needed.
      if (item.ownerKind === 'user' && item.ownerRef === this.currentUserId) continue;
      void principalName(item.ownerKind, item.ownerRef).then((name) => {
        if (name && this.isConnected && !this.names.has(key)) {
          this.names = new Map(this.names).set(key, name);
        }
      });
    }
  }

  private owner(item: ArtifactListItem): string {
    const name = this.names.get(`${item.ownerKind}:${item.ownerRef}`) ?? '';
    return principalLabel(item.ownerKind, item.ownerRef, name, this.currentUserId);
  }

  /** A deleted owner: the name struck through, and the "(agent)" tag outside it (mock S1). */
  private goneOwner(item: ArtifactListItem): TemplateResult {
    const name = this.names.get(`${item.ownerKind}:${item.ownerRef}`) || shortId(item.ownerRef);
    return html`<span class="owner-gone">${name}</span>${item.ownerKind === 'agent'
        ? ' (agent)'
        : ''}`;
  }

  /** New artifact, only for a caller the list says may publish here. */
  private newButton(): TemplateResult | typeof nothing {
    if (!this.canCreate) return nothing;
    return html`<sl-button
      size="small"
      variant="primary"
      @click=${(): void => {
        this.publishOpen = true;
      }}
    >
      <sl-icon slot="prefix" name="plus-lg"></sl-icon>
      New artifact
    </sl-button>`;
  }

  private renderEmpty(): TemplateResult {
    if (this.committedServerQ.trim()) {
      return html`<div class="empty">No artifacts match "${this.committedServerQ.trim()}".</div>`;
    }
    return html`
      <div class="empty">
        <sl-icon name="file-earmark-richtext"></sl-icon>
        <h3>No artifacts in this project yet</h3>
        <p>
          Documents, reports and small sites you or your agents publish appear here, with versions.
        </p>
        ${this.newButton()}
        <div class="help">
          <sl-dropdown placement="bottom" distance="6">
            <sl-button slot="trigger" variant="text" size="small">
              <sl-icon slot="prefix" name="question-circle"></sl-icon>
              How agents publish
            </sl-button>
            <div class="help-panel">
              An agent in this project can publish from its workspace:
              <pre>scion artifact publish ./report --title "Weekly report"</pre>
            </div>
          </sl-dropdown>
        </div>
      </div>
    `;
  }

  private renderTable(): TemplateResult {
    return html`
      <table>
        <thead>
          <tr>
            <th>Title</th>
            <th>Owner</th>
            <th>Version</th>
            <th>Updated</th>
            <th>Status</th>
          </tr>
        </thead>
        <tbody>
          ${this.items.map(
            (item) => html`
              <tr @click=${(): void => this.open(item)}>
                <td>
                  <a
                    class="title"
                    href=${artifactPagePath({
                      id: item.id,
                      scopeRef: item.scopeRef || this.projectId,
                    })}
                    @click=${(e: MouseEvent): void => {
                      e.preventDefault();
                      e.stopPropagation();
                      this.open(item);
                    }}
                  >
                    <sl-icon name="file-earmark-richtext"></sl-icon>
                    ${item.title}
                  </a>
                  ${item.sharedWithScope
                    ? html`<sl-badge class="shared" pill variant="success">
                          <sl-icon name="people"></sl-icon> Shared with this project
                        </sl-badge>
                        <span class="from"
                          >from
                          ${this.names.get(`project:${item.scopeRef}`) || 'another project'}</span
                        >`
                    : nothing}
                  ${item.key ? html`<span class="key">${item.key}</span>` : nothing}
                </td>
                <td>${item.ownerDeleted ? this.goneOwner(item) : this.owner(item)}</td>
                <td>v${item.currentSeq}</td>
                <td class="muted">${formatInstant(item.updatedAt)}</td>
                <td>
                  ${item.ownerDeleted ? ownerDeletedBadge(item.ownerKind) : nothing}
                  ${item.reviewOnLatest
                    ? html`<sl-badge pill variant="warning">Review on latest</sl-badge>`
                    : nothing}
                  ${item.reviewRequested
                    ? html`<sl-badge pill variant="primary">Review requested</sl-badge>`
                    : nothing}
                  ${item.reviewInDraft
                    ? html`<sl-badge pill variant="neutral">Review in draft</sl-badge>`
                    : nothing}
                </td>
              </tr>
            `
          )}
        </tbody>
      </table>
      ${this.renderPagination()}
    `;
  }

  private renderPagination(): TemplateResult {
    return renderArtifactPagination({
      pageNumber: this.pageNumber,
      pageSize: this.pageSize,
      hasPrevious: this.hasPreviousPage,
      hasNext: this.hasNextPage,
      loading: this.loading,
      onPrevious: (): void => this.goPreviousPage(),
      onNext: (): void => this.goNextPage(),
      onPageSizeChange: (size: ArtifactPageSize): void => this.onPageSizeChange(size),
    });
  }

  override render(): TemplateResult {
    let body: TemplateResult;
    if (this.loading) {
      body = html`<div class="loading-state"><sl-spinner></sl-spinner></div>`;
    } else if (this.error) {
      body = html`<div class="error-state">
        <p>${this.error}</p>
        <sl-button size="small" @click=${(): void => void this.load()}>Retry</sl-button>
      </div>`;
    } else if (this.items.length === 0 && !this.nextCursor && !this.hasPreviousPage) {
      body = this.renderEmpty();
    } else if (this.items.length === 0) {
      body = html`
        <div class="empty">
          <p>
            ${this.nextCursor
              ? 'Nothing on this page. There may be more artifacts further on.'
              : 'Nothing on this page.'}
          </p>
        </div>
        ${this.renderPagination()}
      `;
    } else {
      body = this.renderTable();
    }
    const sharedActive = hasIsFlagInQuery(this.filterQueryText, 'shared', PROJECT_ARTIFACTS_SCHEMA);
    const reviewedActive = hasIsFlagInQuery(
      this.filterQueryText,
      'reviewed',
      PROJECT_ARTIFACTS_SCHEMA
    );
    const requestedActive = hasIsFlagInQuery(
      this.filterQueryText,
      'requested',
      PROJECT_ARTIFACTS_SCHEMA
    );
    const draftActive = hasIsFlagInQuery(this.filterQueryText, 'draft', PROJECT_ARTIFACTS_SCHEMA);
    return html`
      <div class="toolbar">
        <scion-filter-box
          view="artifacts-project"
          .value=${this.filterQueryText}
          .notice=${this.filterNotice}
          .valueSuggestions=${this.suggestValues}
          placeholder=${this.reviewRequestsEnabled
            ? 'Filter artifacts… (try is:requested)'
            : 'Filter artifacts… (try is:reviewed)'}
          @filter-input=${this.onFilterInput}
          @filter-commit=${this.onFilterCommit}
        ></scion-filter-box>
        <button
          type="button"
          class="filter-chip ${sharedActive ? 'active' : ''}"
          aria-pressed=${sharedActive ? 'true' : 'false'}
          @click=${(): void => this.onFlagChipClick('shared')}
        >
          Shared with this project
        </button>
        <button
          type="button"
          class="filter-chip ${reviewedActive ? 'active' : ''}"
          aria-pressed=${reviewedActive ? 'true' : 'false'}
          @click=${(): void => this.onFlagChipClick('reviewed')}
        >
          Review on latest
        </button>
        ${this.reviewRequestsEnabled
          ? html`<button
              type="button"
              class="filter-chip ${requestedActive ? 'active' : ''}"
              aria-pressed=${requestedActive ? 'true' : 'false'}
              @click=${(): void => this.onFlagChipClick('requested')}
            >
              Requested of me
            </button>`
          : nothing}
        ${this.reviewDraftsEnabled
          ? html`<button
              type="button"
              class="filter-chip ${draftActive ? 'active' : ''}"
              aria-pressed=${draftActive ? 'true' : 'false'}
              @click=${(): void => this.onFlagChipClick('draft')}
            >
              My drafts
            </button>`
          : nothing}
        <span class="spacer"></span>
        ${this.newButton()}
      </div>
      ${body}
      <scion-artifact-publish-dialog
        .projectId=${this.projectId}
        ?open=${this.publishOpen}
        @artifact-published=${this.onPublished}
        @artifact-publish-closed=${(): void => {
          this.publishOpen = false;
        }}
      ></scion-artifact-publish-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-artifact-list': ScionArtifactList;
  }
}
