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
 * Project-wide Trigger Fires History tab (Stage 2 §9.1 / §9.2, GAR G7 carry #20).
 *
 * Renders all fire statuses generically, including `waiting` (with `waitUntil`),
 * `expired`, `coalescing` (with `notBefore`), and `deferred` (with `deferredAt`
 * and `notBefore`).
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch, extractApiError } from '../../client/api.js';
import { DisplayZoneController } from '../../utils/display-zone-controller.js';
import { formatInstantWithZone, formatRelative } from '../../utils/time.js';
import { resourceStyles } from '../shared/resource-styles.js';
import '../shared/filter-box/filter-box.js';
import type { FilterCommitDetail, FilterInputDetail } from '../shared/filter-box/filter-box.js';
import { formatFilterResultCount } from '../shared/filter-box/filter-count.js';
import { setSingleKeyInQueryWithNotice, type Query } from '../../shared/filter-query/index.js';
import {
  TRIGGER_FIRES_FILTER_SCHEMA,
  buildFireValueSuggestions,
  extractFireServerParams,
  getActiveEventIdFromQuery,
  isQueryActive,
  matchTriggerFireQuery,
  parseValidTriggerQuery,
} from './trigger-filter.js';
import {
  fireStatusBadgeVariant,
  type ListTriggerFiresResponse,
  type TriggerDefinition,
  type TriggerEventSummary,
  type TriggerFire,
} from './types.js';
import {
  ensureExtensionLoaded,
  getEventColumns,
  getEventColumnsRegistration,
  renderEventColumnCell,
  type EventColumnDef,
} from './source-extensions.js';

const FIRE_PAGE_LIMIT = 50;
const MAX_CONCURRENT_EVENT_FETCHES = 6;

@customElement('scion-trigger-fire-list')
export class ScionTriggerFireList extends LitElement {
  readonly _zone = new DisplayZoneController(this);

  @property({ type: String })
  projectId = '';

  @property({ type: Array })
  triggers: TriggerDefinition[] = [];

  /**
   * Whether the History tab is currently visible. Event-summary fetches for
   * per-source extension columns are deferred until `active` is true so
   * hidden tab panels do not issue background requests on other tabs.
   */
  @property({ type: Boolean })
  active = true;

  @property({ type: String })
  initialQuery = '';

  @state() private fires: TriggerFire[] = [];
  @state() private nextCursor = '';
  @state() private totalCount = 0;
  @state() private loading = true;
  @state() private loadingMore = false;
  @state() private error: string | null = null;

  // Shared filter-box state
  @state() private filterQueryText = '';
  @state() private filterQuery: Query | null = null;
  @state() private filterNotice = '';
  @state() private filterCommitSeq = 0;
  private committedServerKey = '';
  private lastFetchNowMs = Date.now();

  private loadSeq = 0;
  private firesFetchController: AbortController | null = null;
  private loadedColumnRegistrations = new WeakSet<object>();
  private eventCache = new Map<string, TriggerEventSummary | null>();
  private inflightEventIds = new Set<string>();
  private pendingEventIds: string[] = [];
  private activeEventFetches = 0;
  private eventFetchGen = 0;
  private eventFetchController: AbortController | null = null;

  static override styles = [
    resourceStyles,
    css`
      .filter-bar {
        display: flex;
        flex-wrap: wrap;
        align-items: flex-start;
        gap: 0.75rem;
        margin-bottom: 1rem;
      }

      .filter-bar scion-filter-box {
        flex: 1 1 320px;
        max-width: 640px;
      }

      .active-chips {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.5rem;
        margin-bottom: 0.75rem;
      }

      .filter-chip {
        display: inline-flex;
        align-items: center;
        gap: 0.375rem;
        padding: 0.25rem 0.5rem;
        border-radius: var(--scion-radius);
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        color: var(--scion-text);
        font-size: 0.8125rem;
      }

      .chip-clear {
        appearance: none;
        border: none;
        background: transparent;
        color: var(--scion-text-muted);
        cursor: pointer;
        display: inline-flex;
        align-items: center;
        justify-content: center;
        padding: 0.125rem;
        border-radius: var(--scion-radius-sm, var(--scion-radius));
      }

      .chip-clear:hover {
        color: var(--scion-text);
      }

      .mono {
        font-family: var(--scion-font-mono);
        font-size: 0.8125rem;
      }

      .muted {
        font-size: 0.75rem;
        color: var(--scion-text-muted);
      }

      .link-btn {
        background: none;
        border: none;
        padding: 0;
        color: var(--scion-primary);
        font-family: var(--scion-font-mono);
        font-size: 0.8125rem;
        cursor: pointer;
        text-decoration: underline;
      }

      .agent-link {
        color: var(--scion-primary);
        text-decoration: none;
        font-family: var(--scion-font-mono);
        font-size: 0.8125rem;
      }

      .agent-link:hover {
        text-decoration: underline;
      }

      .status-meta {
        font-size: 0.75rem;
        color: var(--scion-text-muted);
        margin-top: 0.25rem;
      }

      .load-more {
        display: flex;
        justify-content: center;
        padding: 1rem 0;
      }
    `,
  ];

  override connectedCallback(): void {
    super.connectedCallback();
    this.seedInitialFilter();
    if (this.projectId) {
      void this.loadFires(false);
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.cancelFiresFetch();
    this.cancelEventFetches();
  }

  override willUpdate(changed: Map<string, unknown>): void {
    if (changed.has('initialQuery')) {
      this.seedInitialFilter();
    }
  }

  override updated(changed: Map<string, unknown>): void {
    if (changed.has('projectId')) {
      this.cancelFiresFetch();
      this.cancelEventFetches();
      this.eventCache.clear();
      if (this.projectId) {
        void this.loadFires(false);
      }
      return;
    }
    if (changed.has('initialQuery') && this.projectId) {
      const nextServer = extractFireServerParams(this.filterQuery, this.triggers);
      if (nextServer.serverKey !== this.committedServerKey) {
        void this.loadFires(false);
      }
      return;
    }
    if (changed.has('triggers') && this.projectId && this.filterQuery) {
      const nextServer = extractFireServerParams(this.filterQuery, this.triggers);
      if (nextServer.serverKey !== this.committedServerKey) {
        void this.loadFires(false);
        return;
      }
    }
    if (changed.has('active') && !this.active) {
      this.cancelEventFetches();
      return;
    }
    if (
      this.active &&
      (changed.has('active') || changed.has('triggers')) &&
      this.fires.length > 0
    ) {
      this.fetchMissingEventSummaries(this.filteredFires());
    }
  }

  private seedInitialFilter(): void {
    const raw = this.initialQuery;
    this.filterQueryText = raw;
    this.filterQuery = raw.trim() ? parseValidTriggerQuery(raw, TRIGGER_FIRES_FILTER_SCHEMA) : null;
  }

  private emitFilterQueryChange(value: string): void {
    this.dispatchEvent(
      new CustomEvent<{ value: string }>('filter-query-change', {
        detail: { value },
        bubbles: true,
        composed: true,
      })
    );
  }

  private handleFilterInput(e: CustomEvent<FilterInputDetail>): void {
    this.filterNotice = '';
    this.filterQueryText = e.detail.value;
  }

  private handleFilterCommit(e: CustomEvent<FilterCommitDetail>): void {
    this.filterNotice = '';
    this.filterQueryText = e.detail.value;
    this.filterQuery = e.detail.query;
    this.filterCommitSeq++;
    this.emitFilterQueryChange(e.detail.value);
    const nextServer = extractFireServerParams(this.filterQuery, this.triggers);
    if (nextServer.serverKey !== this.committedServerKey || this.error) {
      void this.loadFires(false);
    }
  }

  private clearEventFilterChip(): void {
    const edit = setSingleKeyInQueryWithNotice(
      this.filterQueryText,
      'event',
      '',
      TRIGGER_FIRES_FILTER_SCHEMA
    );
    this.filterNotice = edit.notice ?? '';
    this.filterQueryText = edit.value;
    this.filterQuery = edit.value.trim()
      ? parseValidTriggerQuery(edit.value, TRIGGER_FIRES_FILTER_SCHEMA)
      : null;
    this.filterCommitSeq++;
    this.emitFilterQueryChange(edit.value);
    const nextServer = extractFireServerParams(this.filterQuery, this.triggers);
    if (nextServer.serverKey !== this.committedServerKey || this.error) {
      void this.loadFires(false);
    }
  }

  private clearFilter(): void {
    this.filterNotice = '';
    this.filterQueryText = '';
    this.filterQuery = null;
    this.filterCommitSeq++;
    this.emitFilterQueryChange('');
    if (this.committedServerKey !== '') {
      void this.loadFires(false);
    }
  }

  private cancelFiresFetch(): void {
    this.firesFetchController?.abort();
    this.firesFetchController = null;
  }

  private cancelEventFetches(): void {
    this.eventFetchController?.abort();
    this.eventFetchController = null;
    this.inflightEventIds.clear();
    this.pendingEventIds = [];
    this.activeEventFetches = 0;
    this.eventFetchGen++;
  }

  async loadFires(append: boolean): Promise<void> {
    if (!this.projectId) return;
    const seq = ++this.loadSeq;
    const nowMs = Date.now();
    const serverParams = extractFireServerParams(this.filterQuery, this.triggers, nowMs);
    this.committedServerKey = serverParams.serverKey;
    this.cancelFiresFetch();
    const controller = new AbortController();
    this.firesFetchController = controller;
    if (append) {
      this.loadingMore = true;
    } else {
      this.loading = true;
      this.error = null;
    }
    try {
      const params = new URLSearchParams({ limit: String(FIRE_PAGE_LIMIT) });
      if (serverParams.triggerId) params.set('triggerId', serverParams.triggerId);
      if (serverParams.eventId) params.set('eventId', serverParams.eventId);
      if (serverParams.status) params.set('status', serverParams.status);
      if (serverParams.since) params.set('since', serverParams.since);
      if (append && this.nextCursor) params.set('cursor', this.nextCursor);

      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/trigger-fires?${params.toString()}`,
        { signal: controller.signal }
      );
      if (seq !== this.loadSeq || controller.signal.aborted) return;
      if (!res.ok) {
        this.error = await extractApiError(res, `HTTP ${res.status}`);
        return;
      }
      const data = (await res.json()) as ListTriggerFiresResponse;
      if (seq !== this.loadSeq || controller.signal.aborted) return;
      const pageItems = Array.isArray(data.fires) ? data.fires : [];
      this.lastFetchNowMs = nowMs;
      this.fires = append ? [...this.fires, ...pageItems] : pageItems;
      this.nextCursor = data.nextCursor ?? '';
      this.totalCount = data.totalCount ?? this.fires.length;
      if (this.active) {
        this.fetchMissingEventSummaries(this.filteredFires());
      }
    } catch (err) {
      if (seq !== this.loadSeq || controller.signal.aborted) return;
      this.error = err instanceof Error ? err.message : 'Failed to load fire history';
    } finally {
      if (this.firesFetchController === controller) {
        this.firesFetchController = null;
      }
      if (seq === this.loadSeq) {
        this.loading = false;
        this.loadingMore = false;
      }
    }
  }

  private triggerNameFor(triggerId: string): string {
    const found = this.triggers.find((t) => t.id === triggerId);
    return found ? found.name : triggerId.slice(0, 8);
  }

  private isNotifyFire(fire: TriggerFire): boolean {
    return fire.actionType === 'notify' || (fire.actionIndex !== undefined && fire.actionIndex < 0);
  }

  private eventForFire(fire: TriggerFire): TriggerEventSummary | undefined {
    if (this.isNotifyFire(fire) || !fire.eventId) return undefined;
    return this.eventCache.get(fire.eventId) ?? undefined;
  }

  private sourceKindForFire(fire: TriggerFire, ev?: TriggerEventSummary): string {
    if (ev?.source?.kind) return ev.source.kind;
    const found = this.triggers.find((t) => t.id === fire.triggerId);
    return found?.source?.kind ?? '';
  }

  /**
   * Fetches missing event summaries via `GET /projects/{id}/trigger-events/{eventId}`
   * only for visible non-notify fires whose trigger source kind has a registered
   * `EventColumnsRegistration`. Results are cached per project, deduped across
   * concurrent fires sharing an eventId, capped at `FIRE_PAGE_LIMIT`, and
   * limited to `MAX_CONCURRENT_EVENT_FETCHES` in-flight requests at once.
   */
  private fetchMissingEventSummaries(visibleFires: TriggerFire[]): void {
    const projectId = this.projectId;
    if (!this.active || !projectId) return;

    let queued = 0;
    const seen = new Set<string>();
    for (const fire of visibleFires) {
      if (queued >= FIRE_PAGE_LIMIT) break;
      if (this.isNotifyFire(fire) || !fire.eventId) continue;
      if (seen.has(fire.eventId)) continue;
      if (this.eventCache.has(fire.eventId) || this.inflightEventIds.has(fire.eventId)) continue;
      const kind = this.sourceKindForFire(fire);
      if (!kind || !getEventColumnsRegistration(kind)) continue;
      seen.add(fire.eventId);
      this.inflightEventIds.add(fire.eventId);
      this.pendingEventIds.push(fire.eventId);
      queued++;
    }

    if (queued > 0) {
      this.drainEventFetchQueue(projectId, this.eventFetchGen);
    }
  }

  private drainEventFetchQueue(projectId: string, gen: number): void {
    while (
      this.activeEventFetches < MAX_CONCURRENT_EVENT_FETCHES &&
      this.pendingEventIds.length > 0
    ) {
      if (
        this.eventFetchGen !== gen ||
        this.projectId !== projectId ||
        !this.isConnected ||
        !this.active
      ) {
        return;
      }
      if (!this.eventFetchController) {
        this.eventFetchController = new AbortController();
      }
      const { signal } = this.eventFetchController;
      const eventId = this.pendingEventIds.shift()!;
      this.activeEventFetches++;
      void apiFetch(
        `/api/v1/projects/${encodeURIComponent(projectId)}/trigger-events/${encodeURIComponent(eventId)}`,
        { suppressAccessDeniedToast: true, signal }
      )
        .then(async (res) => {
          if (
            signal.aborted ||
            this.eventFetchGen !== gen ||
            this.projectId !== projectId ||
            !this.isConnected ||
            !this.active
          ) {
            return;
          }
          if (!res.ok) {
            // Cache terminal 404/403 misses; leave transient 5xx failures uncached for retry.
            if (res.status === 404 || res.status === 403) {
              this.eventCache.set(eventId, null);
            }
            return;
          }
          const summary = (await res.json()) as TriggerEventSummary;
          if (
            signal.aborted ||
            this.eventFetchGen !== gen ||
            this.projectId !== projectId ||
            !this.isConnected ||
            !this.active
          ) {
            return;
          }
          this.eventCache.set(eventId, summary);
          this.requestUpdate();
        })
        .catch(() => {
          // Transient network errors and aborts are left uncached so subsequent reloads can retry.
        })
        .finally(() => {
          if (this.eventFetchGen !== gen) return;
          this.inflightEventIds.delete(eventId);
          this.activeEventFetches = Math.max(0, this.activeEventFetches - 1);
          if (!signal.aborted && this.projectId === projectId && this.isConnected && this.active) {
            this.drainEventFetchQueue(projectId, gen);
          }
        });
    }
  }

  private collectExtraColumns(
    visibleFires: TriggerFire[]
  ): Array<{ kind: string; col: EventColumnDef }> {
    const kinds = new Set<string>();
    for (const fire of visibleFires) {
      if (this.isNotifyFire(fire)) continue;
      const ev = this.eventForFire(fire);
      const kind = this.sourceKindForFire(fire, ev);
      if (kind) kinds.add(kind);
    }

    const seen = new Set<string>();
    const cols: Array<{ kind: string; col: EventColumnDef }> = [];
    for (const kind of kinds) {
      const reg = getEventColumnsRegistration(kind);
      if (reg?.load && !this.loadedColumnRegistrations.has(reg)) {
        this.loadedColumnRegistrations.add(reg);
        void ensureExtensionLoaded(reg)
          .then(() => this.requestUpdate())
          .catch(() => {
            this.loadedColumnRegistrations.delete(reg);
          });
      }
      for (const col of getEventColumns(kind)) {
        const key = `${kind}:${col.id}`;
        if (!seen.has(key)) {
          seen.add(key);
          cols.push({ kind, col });
        }
      }
    }
    return cols;
  }

  private filteredFires(): TriggerFire[] {
    if (!this.filterQuery) return this.fires;
    return this.fires.filter((f) => {
      const trigger = this.triggers.find((t) => t.id === f.triggerId);
      const event = this.eventForFire(f);
      const sourceKind = this.sourceKindForFire(f, event);
      return matchTriggerFireQuery(
        this.filterQuery,
        f,
        {
          ...(trigger ? { trigger } : {}),
          ...(event ? { event } : {}),
          ...(sourceKind ? { sourceKind } : {}),
        },
        this.lastFetchNowMs
      );
    });
  }

  private renderStatusDetails(fire: TriggerFire) {
    return html`
      <sl-badge variant=${fireStatusBadgeVariant(fire.status)} data-fire-status=${fire.status}>
        ${fire.status}
      </sl-badge>
      ${fire.waitUntil
        ? html`
            <div class="status-meta" data-fire-wait-until=${fire.id}>
              Wait until: ${formatInstantWithZone(fire.waitUntil)}
            </div>
          `
        : nothing}
      ${fire.notBefore
        ? html`
            <div class="status-meta" data-fire-not-before=${fire.id}>
              Not before: ${formatInstantWithZone(fire.notBefore)}
            </div>
          `
        : nothing}
      ${fire.deferredAt
        ? html`
            <div class="status-meta" data-fire-deferred-at=${fire.id}>
              Deferred at: ${formatInstantWithZone(fire.deferredAt)}
            </div>
          `
        : nothing}
    `;
  }

  private renderOutcome(fire: TriggerFire) {
    return html`
      <div>
        ${fire.resultRef
          ? fire.actionType === 'dispatch_agent'
            ? html`
                <a
                  class="agent-link"
                  href="/agents/${encodeURIComponent(fire.resultRef)}"
                  data-fire-agent-link=${fire.resultRef}
                >
                  Agent ${fire.resultRef.slice(0, 8)}
                </a>
              `
            : html`<span class="mono" data-fire-result-ref=${fire.id}>${fire.resultRef}</span>`
          : nothing}
        ${fire.execSummary
          ? html`
              <div class="muted" data-fire-exec-summary=${fire.id}>
                exec: ${fire.execSummary.outcome}
                ${fire.execSummary.exitCode !== undefined
                  ? ` (exit ${fire.execSummary.exitCode})`
                  : ''}
                · ${fire.execSummary.durationMs}ms
              </div>
            `
          : nothing}
        ${fire.error
          ? html`<div class="muted" data-fire-error=${fire.id}>${fire.error}</div>`
          : nothing}
        ${fire.matchedThrough
          ? html`
              <div class="muted">
                Matched:
                ${fire.matchedThrough}${fire.decidedDialect ? ` (${fire.decidedDialect})` : ''}
              </div>
            `
          : nothing}
      </div>
    `;
  }

  override render() {
    const visibleFires = this.filteredFires();
    const extraCols = this.collectExtraColumns(visibleFires);
    const activeEventId = getActiveEventIdFromQuery(this.filterQuery);
    const filterActive = isQueryActive(this.filterQuery, this.filterQueryText);
    const resultCount = formatFilterResultCount({
      active: filterActive,
      matched: visibleFires.length,
      matchedApproximate: Boolean(this.nextCursor),
      total: this.totalCount,
      singular: 'fire',
      plural: 'fires',
    });

    return html`
      <div class="filter-bar">
        <scion-filter-box
          view="trigger_fires"
          .value=${this.filterQueryText}
          .notice=${this.filterNotice}
          .valueSuggestions=${buildFireValueSuggestions(this.fires, this.triggers)}
          .resultCount=${resultCount}
          .resultCountCommit=${this.filterCommitSeq}
          .resultCountLoading=${this.loading}
          placeholder="Filter history… (try status:failed rule:deploy since:24h)"
          @filter-input=${this.handleFilterInput}
          @filter-commit=${this.handleFilterCommit}
        ></scion-filter-box>

        <sl-button size="small" variant="default" @click=${() => this.loadFires(false)}>
          <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
          Refresh
        </sl-button>
      </div>

      ${activeEventId
        ? html`
            <div class="active-chips" data-active-filter-chips>
              <span
                class="filter-chip"
                data-event-filter-chip=${activeEventId}
                title=${activeEventId}
              >
                <sl-icon name="funnel" aria-hidden="true"></sl-icon>
                <span
                  >Event:
                  <code class="mono"
                    >${activeEventId.length > 12 ? activeEventId.slice(0, 8) : activeEventId}</code
                  ></span
                >
                <button
                  type="button"
                  class="chip-clear"
                  aria-label="Clear event filter"
                  data-clear-event-chip
                  @click=${() => this.clearEventFilterChip()}
                >
                  <sl-icon name="x-lg"></sl-icon>
                </button>
              </span>
            </div>
          `
        : nothing}
      ${this.error
        ? html`
            <sl-alert variant="danger" open style="margin-bottom: 1rem;">
              <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
              ${this.error}
            </sl-alert>
          `
        : nothing}
      ${this.loading
        ? html`
            <div class="loading-state">
              <sl-spinner></sl-spinner>
              <p>Loading fire history...</p>
            </div>
          `
        : visibleFires.length === 0
          ? html`
              <div class="empty-state">
                <sl-icon name="clock-history"></sl-icon>
                <h3>${filterActive ? 'No matching trigger fires' : 'No trigger fires'}</h3>
                <p>
                  ${filterActive
                    ? 'Try adjusting or clearing your filter query.'
                    : 'Recorded trigger executions across this project will appear here.'}
                </p>
                ${filterActive
                  ? html`
                      <sl-button
                        size="small"
                        variant="default"
                        data-clear-fire-filter
                        @click=${() => this.clearFilter()}
                      >
                        Clear filter
                      </sl-button>
                    `
                  : nothing}
              </div>
            `
          : html`
              <div class="table-container">
                <table>
                  <thead>
                    <tr>
                      <th>Started</th>
                      <th>Rule</th>
                      <th>Event</th>
                      <th>Status</th>
                      <th>Outcome / Result</th>
                      ${extraCols.map(
                        ({ col }) => html`<th data-ext-col-header=${col.id}>${col.header}</th>`
                      )}
                    </tr>
                  </thead>
                  <tbody>
                    ${visibleFires.map((fire) => {
                      const isNotify = this.isNotifyFire(fire);
                      const fireEvent = this.eventForFire(fire);
                      const fireKind = this.sourceKindForFire(fire, fireEvent);
                      return html`
                        <tr data-fire-row=${fire.id}>
                          <td title=${formatInstantWithZone(fire.startedAt)}>
                            ${formatRelative(fire.startedAt)}
                          </td>
                          <td>
                            <div>${this.triggerNameFor(fire.triggerId)}</div>
                            ${isNotify
                              ? html`
                                  <div class="muted" data-fire-action-label=${fire.id}>
                                    notification (agent sink)
                                  </div>
                                `
                              : fire.actionType
                                ? html`
                                    <div class="muted" data-fire-action-label=${fire.id}>
                                      ${fire.actionType}${fire.actionIndex !== undefined
                                        ? ` #${fire.actionIndex + 1}`
                                        : ''}
                                    </div>
                                  `
                                : nothing}
                          </td>
                          <td>
                            ${isNotify
                              ? html`<span class="muted" data-fire-no-event=${fire.id}>—</span>`
                              : html`
                                  <button
                                    type="button"
                                    class="link-btn"
                                    data-inspect-event=${fire.eventId}
                                    @click=${() => {
                                      this.dispatchEvent(
                                        new CustomEvent<{ eventId: string }>('inspect-event', {
                                          detail: { eventId: fire.eventId },
                                          bubbles: true,
                                          composed: true,
                                        })
                                      );
                                    }}
                                  >
                                    ${fire.eventId.slice(0, 8)}
                                  </button>
                                  ${fire.test
                                    ? html`<sl-badge
                                        variant="warning"
                                        data-test-fire-badge=${fire.id}
                                        style="margin-left: 0.375rem;"
                                        >TEST</sl-badge
                                      >`
                                    : nothing}
                                `}
                          </td>
                          <td>${this.renderStatusDetails(fire)}</td>
                          <td>${this.renderOutcome(fire)}</td>
                          ${extraCols.map(({ kind, col }) => {
                            const text =
                              fireEvent && fireKind === kind
                                ? renderEventColumnCell(col, fireEvent)
                                : '—';
                            return html`<td data-ext-col-cell=${col.id}>${text}</td>`;
                          })}
                        </tr>
                      `;
                    })}
                  </tbody>
                </table>
              </div>
              ${this.nextCursor
                ? html`
                    <div class="load-more">
                      <sl-button
                        size="small"
                        ?loading=${this.loadingMore}
                        data-load-more-fires
                        @click=${() => this.loadFires(true)}
                      >
                        Load more (${this.fires.length} of ${this.totalCount})
                      </sl-button>
                    </div>
                  `
                : nothing}
            `}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-trigger-fire-list': ScionTriggerFireList;
  }
}
