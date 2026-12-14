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
 * Trigger Events tab (Stage 2 §9.1, GAR G7 per-source column & detail hooks).
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch, extractApiError } from '../../client/api.js';
import { navigateTo } from '../../client/navigation.js';
import { triggersEnabled } from '../../utils/feature-flags.js';
import { DisplayZoneController } from '../../utils/display-zone-controller.js';
import { formatInstantWithZone, formatRelative } from '../../utils/time.js';
import { resourceStyles } from '../shared/resource-styles.js';
import { DialogKeyboardController } from '../shared/dialog-keyboard.js';
import '../shared/filter-box/filter-box.js';
import type { FilterCommitDetail, FilterInputDetail } from '../shared/filter-box/filter-box.js';
import { formatFilterResultCount } from '../shared/filter-box/filter-count.js';
import { setSingleKeyInQuery, type Query } from '../../shared/filter-query/index.js';
import './trigger-match-trace.js';
import { TRIGGER_OUTCOME_LABELS, TRIGGER_REASON_LABELS } from './trigger-match-trace.js';
import { resolveOutcome, type StepTraceOutcomeLabels } from '../shared/step-trace.js';
import {
  TRIGGER_EVENTS_FILTER_SCHEMA,
  buildEventValueSuggestions,
  extractEventServerParams,
  isQueryActive,
  matchTriggerEventQuery,
  parseValidTriggerQuery,
} from './trigger-filter.js';
import {
  fireStatusBadgeVariant,
  type ListTriggerEventsResponse,
  type ListTriggerFiresResponse,
  type SimulateTriggersResponse,
  type TriggerDefinition,
  type TriggerEventDetail,
  type TriggerEventNoMatch,
  type TriggerEventSummary,
  type TriggerFire,
  type WebhookEndpoint,
} from './types.js';
import {
  SOURCE_EXTENSIONS_CHANGED_EVENT,
  ensureExtensionLoaded,
  getEventColumns,
  getEventColumnsRegistration,
  getEventDetail,
  getRegisteredSourceKinds,
  probeRegisteredSourceKinds,
  renderEventColumnCell,
  renderEventDetail,
  type EventColumnDef,
} from './source-extensions.js';

@customElement('scion-trigger-event-list')
export class ScionTriggerEventList extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);
  readonly _zone = new DisplayZoneController(this);

  @property({ type: String })
  projectId = '';

  @property({ type: Array })
  endpoints: WebhookEndpoint[] = [];

  @property({ type: Array })
  triggers: TriggerDefinition[] = [];

  @property({ type: String })
  initialSourceKind = '';

  @property({ type: String })
  initialQuery = '';

  @state() private events: TriggerEventSummary[] = [];
  @state() private nextCursor = '';
  @state() private totalCount = 0;
  @state() private loading = true;
  @state() private loadingMore = false;
  @state() private error: string | null = null;

  // Shared filter-box state
  @state() private filterQueryText = '';
  @state() private filterQuery: Query | null = null;
  @state() private filterCommitSeq = 0;
  private committedServerKey = '';
  private lastFetchNowMs = Date.now();

  // Event detail dialog
  @state() private detailOpen = false;
  @state() private detailLoading = false;
  @state() private detailError: string | null = null;
  @state() private detailEvent: TriggerEventDetail | null = null;
  @state() private detailFires: TriggerFire[] = [];

  // Explain (dry-run simulate) state
  @state() private explainLoading = false;
  @state() private explainError: string | null = null;
  @state() private explainResult: SimulateTriggersResponse | null = null;

  private loadSeq = 0;
  private detailSeq = 0;
  private explainSeq = 0;
  private detailEventId = '';

  private boundOnSourceExtensionsChanged = (): void => {
    this.requestUpdate();
  };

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

      .mono {
        font-family: var(--scion-font-mono);
        font-size: 0.8125rem;
      }

      .muted {
        font-size: 0.75rem;
        color: var(--scion-text-muted);
      }

      .clickable-row {
        cursor: pointer;
      }

      .matches-fires-cell {
        display: inline-flex;
        align-items: center;
        gap: 0.375rem;
      }

      .fires-link {
        display: inline-flex;
        align-items: center;
        justify-content: center;
        padding: 0.125rem 0.25rem;
        border-radius: var(--scion-radius);
        color: var(--scion-primary);
        text-decoration: none;
        line-height: 1;
      }

      .fires-link:hover {
        background: var(--scion-bg-subtle);
      }

      .load-more {
        display: flex;
        justify-content: center;
        padding: 1rem 0;
      }

      .detail-section {
        margin-bottom: 1rem;
      }

      .detail-title {
        font-size: 0.75rem;
        font-weight: 600;
        text-transform: uppercase;
        letter-spacing: 0.04em;
        color: var(--scion-text-muted);
        margin-bottom: 0.375rem;
      }

      .json-viewer {
        margin: 0;
        padding: 0.75rem;
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        font-family: var(--scion-font-mono);
        font-size: 0.75rem;
        max-height: 20rem;
        overflow: auto;
        white-space: pre-wrap;
        word-break: break-word;
      }

      .kv-table {
        width: 100%;
        border-collapse: collapse;
        font-size: 0.8125rem;
      }

      .kv-table td {
        padding: 0.375rem 0.5rem;
        border-bottom: 1px solid var(--scion-border);
      }

      .explain-header {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.5rem;
        margin-bottom: 0.5rem;
      }

      .explain-header .detail-title {
        margin-bottom: 0;
      }

      .nomatch-box {
        display: flex;
        flex-direction: column;
        gap: 0.5rem;
        padding: 0.625rem 0.75rem;
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
      }

      .nomatch-list {
        list-style: none;
        margin: 0;
        padding: 0;
        display: flex;
        flex-direction: column;
        gap: 0.375rem;
      }

      .nomatch-row {
        display: flex;
        align-items: center;
        flex-wrap: wrap;
        gap: 0.375rem 0.5rem;
        padding: 0.375rem 0.5rem;
        background: var(--scion-surface);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius-sm);
        font-size: 0.8125rem;
      }

      .nomatch-trigger-link {
        color: var(--scion-primary);
        text-decoration: none;
      }

      .nomatch-trigger-link:hover {
        text-decoration: underline;
      }

      .nomatch-chip {
        display: inline-flex;
        align-items: center;
        padding: 0.125rem 0.5rem;
        font-size: 0.75rem;
        font-weight: 600;
        border-radius: var(--scion-radius-sm);
        background: var(--scion-badge-neutral-bg);
        color: var(--scion-badge-neutral-text);
      }

      .nomatch-chip[data-variant='primary'] {
        background: var(--scion-badge-primary-bg);
        color: var(--scion-badge-primary-text);
      }

      .nomatch-chip[data-variant='success'] {
        background: var(--scion-badge-success-bg);
        color: var(--scion-badge-success-text);
      }

      .nomatch-chip[data-variant='warning'] {
        background: var(--scion-badge-warning-bg);
        color: var(--scion-badge-warning-text);
      }

      .nomatch-chip[data-variant='danger'] {
        background: var(--scion-badge-danger-bg);
        color: var(--scion-badge-danger-text);
      }

      .nomatch-explain-bar {
        display: flex;
        align-items: center;
        flex-wrap: wrap;
        gap: 0.5rem 0.75rem;
        padding-top: 0.25rem;
      }
    `,
  ];

  override connectedCallback(): void {
    super.connectedCallback();
    window.addEventListener(SOURCE_EXTENSIONS_CHANGED_EVENT, this.boundOnSourceExtensionsChanged);
    probeRegisteredSourceKinds();
    this.seedInitialFilter(true);
    if (this.projectId) {
      void this.loadEvents(false);
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    window.removeEventListener(
      SOURCE_EXTENSIONS_CHANGED_EVENT,
      this.boundOnSourceExtensionsChanged
    );
  }

  override willUpdate(changed: Map<string, unknown>): void {
    if (changed.has('initialQuery')) {
      const prev = changed.get('initialQuery');
      if (prev !== undefined || this.initialQuery.trim() !== '') {
        this.applyFilterText(this.initialQuery);
        return;
      }
    }
    if (changed.has('initialSourceKind') && !this.initialQuery.trim()) {
      this.seedInitialFilter(true);
    }
  }

  override updated(changed: Map<string, unknown>): void {
    if (changed.has('projectId') && this.projectId) {
      void this.loadEvents(false);
      return;
    }
    if (
      (changed.has('initialQuery') ||
        changed.has('initialSourceKind') ||
        changed.has('endpoints')) &&
      this.projectId
    ) {
      const nextServer = this.computeServerParams();
      if (nextServer.serverKey !== this.committedServerKey) {
        void this.loadEvents(false);
      }
    }
  }

  private applyFilterText(raw: string): void {
    this.filterQueryText = raw;
    this.filterQuery = raw.trim()
      ? parseValidTriggerQuery(raw, TRIGGER_EVENTS_FILTER_SCHEMA)
      : null;
  }

  private seedInitialFilter(allowSourceSeed: boolean): void {
    const raw =
      this.initialQuery.trim() !== ''
        ? this.initialQuery
        : allowSourceSeed && this.initialSourceKind.trim() !== ''
          ? setSingleKeyInQuery(
              '',
              'source',
              this.initialSourceKind.trim(),
              TRIGGER_EVENTS_FILTER_SCHEMA
            )
          : '';
    this.applyFilterText(raw);
  }

  private knownSourceKinds(): Set<string> {
    return new Set(getRegisteredSourceKinds().map(({ sourceKind }) => sourceKind.toLowerCase()));
  }

  private computeServerParams(nowMs = Date.now()) {
    return extractEventServerParams(
      this.filterQuery,
      this.endpoints,
      this.knownSourceKinds(),
      nowMs
    );
  }

  private handleFilterInput(e: CustomEvent<FilterInputDetail>): void {
    this.filterQueryText = e.detail.value;
  }

  private handleFilterCommit(e: CustomEvent<FilterCommitDetail>): void {
    this.filterQueryText = e.detail.value;
    this.filterQuery = e.detail.query;
    this.filterCommitSeq++;
    this.dispatchEvent(
      new CustomEvent<{ value: string }>('filter-query-change', {
        detail: { value: e.detail.value },
        bubbles: true,
        composed: true,
      })
    );
    const nextServer = this.computeServerParams();
    if (nextServer.serverKey !== this.committedServerKey) {
      void this.loadEvents(false);
    }
  }

  private clearFilter(): void {
    this.filterQueryText = '';
    this.filterQuery = null;
    this.filterCommitSeq++;
    this.dispatchEvent(
      new CustomEvent<{ value: string }>('filter-query-change', {
        detail: { value: '' },
        bubbles: true,
        composed: true,
      })
    );
    if (this.committedServerKey !== '') {
      void this.loadEvents(false);
    }
  }

  private filteredEvents(): TriggerEventSummary[] {
    if (!this.filterQuery) return this.events;
    return this.events.filter((ev) =>
      matchTriggerEventQuery(this.filterQuery, ev, this.endpoints, this.lastFetchNowMs)
    );
  }

  async loadEvents(append: boolean): Promise<void> {
    if (!this.projectId) return;
    const seq = ++this.loadSeq;
    const nowMs = Date.now();
    const serverParams = this.computeServerParams(nowMs);
    this.committedServerKey = serverParams.serverKey;
    if (append) {
      this.loadingMore = true;
    } else {
      this.loading = true;
      this.error = null;
    }
    try {
      const params = new URLSearchParams({ limit: '50' });
      if (serverParams.source) params.set('source', serverParams.source);
      if (serverParams.sourceId) params.set('sourceId', serverParams.sourceId);
      if (serverParams.status) params.set('status', serverParams.status);
      if (serverParams.since) params.set('since', serverParams.since);
      if (append && this.nextCursor) params.set('cursor', this.nextCursor);

      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/trigger-events?${params.toString()}`
      );
      if (seq !== this.loadSeq) return;
      if (!res.ok) {
        this.error = await extractApiError(res, `HTTP ${res.status}`);
        return;
      }
      const data = (await res.json()) as ListTriggerEventsResponse;
      if (seq !== this.loadSeq) return;
      const pageItems = Array.isArray(data.events) ? data.events : [];
      this.lastFetchNowMs = nowMs;
      this.events = append ? [...this.events, ...pageItems] : pageItems;
      this.nextCursor = data.nextCursor ?? '';
      this.totalCount = data.totalCount ?? this.events.length;

      // Lazily load any registered column extensions for source kinds in the result.
      const kinds = new Set(this.events.map((e) => e.source.kind));
      for (const k of kinds) {
        const reg = getEventColumnsRegistration(k);
        if (reg?.load) {
          void ensureExtensionLoaded(reg)
            .then(() => this.requestUpdate())
            .catch(() => {
              // Evicted on failure; retryable on next load.
            });
        }
      }
    } catch (err) {
      if (seq !== this.loadSeq) return;
      this.error = err instanceof Error ? err.message : 'Failed to load events';
    } finally {
      if (seq === this.loadSeq) {
        this.loading = false;
        this.loadingMore = false;
      }
    }
  }

  async openEventDetail(eventId: string, opts?: { explain?: boolean }): Promise<void> {
    if (!this.projectId || !eventId) return;
    const seq = ++this.detailSeq;
    this.explainSeq++;
    this.detailEventId = eventId;
    this.detailOpen = true;
    this.detailLoading = true;
    this.detailError = null;
    this.detailEvent = null;
    this.detailFires = [];
    this.explainLoading = false;
    this.explainError = null;
    this.explainResult = null;

    const shouldExplain = Boolean(opts?.explain) && triggersEnabled();
    if (shouldExplain) {
      void this.explainEvent(eventId);
    }

    try {
      const base = `/api/v1/projects/${encodeURIComponent(this.projectId)}`;
      const [evRes, firesRes] = await Promise.all([
        apiFetch(`${base}/trigger-events/${encodeURIComponent(eventId)}`),
        apiFetch(`${base}/trigger-fires?eventId=${encodeURIComponent(eventId)}&limit=50`),
      ]);
      if (seq !== this.detailSeq) return;
      if (!evRes.ok) {
        this.detailError = await extractApiError(evRes, `HTTP ${evRes.status}`);
        return;
      }
      const ev = (await evRes.json()) as TriggerEventDetail;
      if (seq !== this.detailSeq) return;
      this.detailEvent = ev;

      const detailExt = getEventDetail(ev.source.kind);
      if (detailExt?.load) {
        void ensureExtensionLoaded(detailExt)
          .then(() => this.requestUpdate())
          .catch(() => {
            // Evicted on failure; retryable on next open.
          });
      }

      if (firesRes.ok) {
        const firesData = (await firesRes.json()) as ListTriggerFiresResponse;
        if (seq !== this.detailSeq) return;
        this.detailFires = Array.isArray(firesData.fires) ? firesData.fires : [];
      }
    } catch (err) {
      if (seq !== this.detailSeq) return;
      this.detailError = err instanceof Error ? err.message : 'Failed to load event detail';
    } finally {
      if (seq === this.detailSeq) {
        this.detailLoading = false;
      }
    }
  }

  async explainEvent(eventId: string): Promise<void> {
    if (!this.projectId || !eventId || !triggersEnabled()) return;
    const seq = ++this.explainSeq;
    this.explainLoading = true;
    this.explainError = null;
    this.explainResult = null;

    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/triggers/simulate`,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ eventId }),
        }
      );
      if (seq !== this.explainSeq || this.detailEventId !== eventId) return;
      if (!res.ok) {
        const msg = await extractApiError(res, `HTTP ${res.status}`);
        if (seq !== this.explainSeq || this.detailEventId !== eventId) return;
        this.explainError = msg;
        return;
      }
      const data = (await res.json()) as SimulateTriggersResponse;
      if (seq !== this.explainSeq || this.detailEventId !== eventId) return;
      this.explainResult = data;
    } catch (err) {
      if (seq !== this.explainSeq || this.detailEventId !== eventId) return;
      this.explainError =
        err instanceof Error ? err.message : 'Failed to explain trigger evaluation';
    } finally {
      if (seq === this.explainSeq) {
        this.explainLoading = false;
      }
    }
  }

  private eventFiresHref(eventId: string): string {
    return `/projects/${encodeURIComponent(this.projectId)}/triggers?tab=history&eventId=${encodeURIComponent(eventId)}`;
  }

  private rulesTabHref(): string {
    return `/projects/${encodeURIComponent(this.projectId)}/triggers?tab=rules`;
  }

  private handleInspectTriggerClick(e: MouseEvent, triggerId: string): void {
    e.stopPropagation();
    if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey || e.button !== 0) {
      return;
    }
    e.preventDefault();
    this.detailOpen = false;
    const custom = new CustomEvent<{ triggerId: string }>('inspect-trigger', {
      detail: { triggerId },
      bubbles: true,
      composed: true,
      cancelable: true,
    });
    this.dispatchEvent(custom);
    if (!custom.defaultPrevented) {
      navigateTo(this.rulesTabHref());
    }
  }

  private renderNoMatchChip(
    rawToken: unknown,
    labels: Readonly<StepTraceOutcomeLabels>,
    kind: string
  ) {
    const resolved = resolveOutcome(rawToken, labels);
    const tokenAttr = resolved.known && resolved.token ? resolved.token : 'unknown';
    return html`
      <span
        class="nomatch-chip"
        data-variant=${resolved.variant}
        data-token-kind=${kind}
        data-token-value=${tokenAttr}
        ?data-unknown-token=${!resolved.known}
        >${resolved.label}</span
      >
    `;
  }

  private renderNoMatchBlock(ev: TriggerEventDetail, noMatch: TriggerEventNoMatch) {
    const candidates = Array.isArray(noMatch.candidates) ? noMatch.candidates : [];
    const hiddenCount =
      typeof noMatch.hiddenCount === 'number' && noMatch.hiddenCount > 0 ? noMatch.hiddenCount : 0;

    return html`
      <div class="detail-section" data-event-nomatch-section>
        <div class="detail-title">Why nothing fired</div>
        <div class="nomatch-box">
          ${noMatch.sampled
            ? html`
                <div class="muted" data-nomatch-sampled>
                  sampled: rate limit reached after ${noMatch.evaluated} evaluated candidates
                </div>
              `
            : html`
                <div class="muted" data-nomatch-summary>
                  ${noMatch.truncated
                    ? `Evaluated ${noMatch.evaluated} candidates (showing top ${candidates.length})`
                    : `Evaluated ${noMatch.evaluated} ${noMatch.evaluated === 1 ? 'candidate' : 'candidates'}`}
                </div>
                ${candidates.length > 0
                  ? html`
                      <ul class="nomatch-list">
                        ${candidates.map((cand) => {
                          const resolvedTrigger = this.triggers.find(
                            (t) => t.id === cand.trigger_id
                          );
                          const rejClass = cand.rejected_by
                            ? resolveOutcome(cand.rejected_by.class, TRIGGER_OUTCOME_LABELS)
                            : null;
                          const rejReason =
                            cand.rejected_by && cand.rejected_by.reason
                              ? resolveOutcome(cand.rejected_by.reason, TRIGGER_REASON_LABELS)
                              : null;

                          return html`
                            <li class="nomatch-row" data-nomatch-candidate=${cand.trigger_id}>
                              ${resolvedTrigger
                                ? html`
                                    <a
                                      class="mono nomatch-trigger-link"
                                      href=${this.rulesTabHref()}
                                      title=${resolvedTrigger.name}
                                      data-nomatch-trigger-link=${cand.trigger_id}
                                      @click=${(e: MouseEvent) =>
                                        this.handleInspectTriggerClick(e, resolvedTrigger.id)}
                                      >${cand.trigger_id}</a
                                    >
                                  `
                                : html`
                                    <span class="mono" data-nomatch-trigger-id
                                      >${cand.trigger_id}</span
                                    >
                                  `}
                              <span class="muted mono" data-nomatch-rev>rev ${cand.revision}</span>
                              ${this.renderNoMatchChip(
                                cand.outcome,
                                TRIGGER_OUTCOME_LABELS,
                                'nomatch-outcome'
                              )}
                              ${cand.reason
                                ? this.renderNoMatchChip(
                                    cand.reason,
                                    TRIGGER_REASON_LABELS,
                                    'nomatch-reason'
                                  )
                                : nothing}
                              ${cand.rejected_by && rejClass
                                ? html`
                                    <span class="muted" data-nomatch-rejected-by>
                                      rejected at element #${cand.rejected_by.i}
                                      (${rejReason
                                        ? `${rejClass.label}, ${rejReason.label}`
                                        : rejClass.label})
                                    </span>
                                  `
                                : nothing}
                            </li>
                          `;
                        })}
                      </ul>
                    `
                  : nothing}
              `}
          ${hiddenCount > 0
            ? html`
                <div class="muted" data-nomatch-hidden>
                  ${hiddenCount} additional ${hiddenCount === 1 ? 'candidate' : 'candidates'} hidden
                </div>
              `
            : nothing}
          <div class="nomatch-explain-bar">
            <sl-button
              size="small"
              variant="default"
              ?loading=${this.explainLoading}
              data-nomatch-explain-btn
              @click=${() => void this.explainEvent(ev.id)}
            >
              <sl-icon slot="prefix" name="search"></sl-icon>
              Explain against current rules
            </sl-button>
            <span class="muted" data-nomatch-explain-note>
              evaluated against current rules; the block above is as evaluated at delivery time
            </span>
          </div>
        </div>
      </div>
    `;
  }

  private handleViewFiresClick(e: MouseEvent, eventId: string): void {
    e.stopPropagation();
    if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey || e.button !== 0) {
      return;
    }
    e.preventDefault();
    const custom = new CustomEvent<{ eventId: string }>('view-event-fires', {
      detail: { eventId },
      bubbles: true,
      composed: true,
      cancelable: true,
    });
    this.dispatchEvent(custom);
    if (!custom.defaultPrevented) {
      navigateTo(this.eventFiresHref(eventId));
    }
  }

  private collectExtraColumns(): EventColumnDef[] {
    const seen = new Set<string>();
    const cols: EventColumnDef[] = [];
    const kinds = new Set(this.events.map((e) => e.source.kind));
    for (const kind of kinds) {
      for (const col of getEventColumns(kind)) {
        const key = `${kind}:${col.id}`;
        if (!seen.has(key)) {
          seen.add(key);
          cols.push(col);
        }
      }
    }
    return cols;
  }

  private statusVariant(status: string): 'success' | 'danger' | 'warning' | 'neutral' {
    switch (status) {
      case 'processed':
        return 'success';
      case 'failed':
        return 'danger';
      case 'pending':
        return 'warning';
      default:
        return 'neutral';
    }
  }

  private formatPayload(payload: unknown): string {
    if (payload === undefined || payload === null) return '(no inline payload)';
    if (typeof payload === 'string') return payload;
    try {
      return JSON.stringify(payload, null, 2);
    } catch {
      return '(unserializable payload)';
    }
  }

  override render() {
    const visibleEvents = this.filteredEvents();
    const extraCols = this.collectExtraColumns();
    const canExplain = triggersEnabled();
    const filterActive = isQueryActive(this.filterQuery, this.filterQueryText);
    const resultCount = formatFilterResultCount({
      active: filterActive,
      matched: visibleEvents.length,
      matchedApproximate: Boolean(this.nextCursor),
      total: this.totalCount,
      singular: 'event',
      plural: 'events',
    });

    return html`
      <div class="filter-bar">
        <scion-filter-box
          view="trigger_events"
          .value=${this.filterQueryText}
          .valueSuggestions=${buildEventValueSuggestions(this.events, this.endpoints)}
          .resultCount=${resultCount}
          .resultCountCommit=${this.filterCommitSeq}
          .resultCountLoading=${this.loading}
          placeholder="Filter events… (try status:failed source:webhook is:matched)"
          @filter-input=${this.handleFilterInput}
          @filter-commit=${this.handleFilterCommit}
        ></scion-filter-box>

        <sl-button size="small" variant="default" @click=${() => this.loadEvents(false)}>
          <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
          Refresh
        </sl-button>
      </div>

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
              <p>Loading trigger events...</p>
            </div>
          `
        : visibleEvents.length === 0
          ? html`
              <div class="empty-state">
                <sl-icon name="clock-history"></sl-icon>
                <h3>${filterActive ? 'No matching trigger events' : 'No trigger events'}</h3>
                <p>
                  ${filterActive
                    ? 'Try adjusting or clearing your filter query.'
                    : 'Events received on your project sources will appear here.'}
                </p>
                ${filterActive
                  ? html`
                      <sl-button
                        size="small"
                        variant="default"
                        data-clear-event-filter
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
                      <th>Received</th>
                      <th>Type</th>
                      <th>Source</th>
                      <th>Subject</th>
                      <th>Status</th>
                      <th>Matches / Fires</th>
                      ${extraCols.map(
                        (col) => html`<th data-ext-col-header=${col.id}>${col.header}</th>`
                      )}
                      ${canExplain ? html`<th>Actions</th>` : nothing}
                    </tr>
                  </thead>
                  <tbody>
                    ${visibleEvents.map(
                      (ev) => html`
                        <tr
                          class="clickable-row"
                          data-event-row=${ev.id}
                          @click=${() => this.openEventDetail(ev.id)}
                        >
                          <td title=${formatInstantWithZone(ev.receivedAt)}>
                            ${formatRelative(ev.receivedAt)}
                          </td>
                          <td class="mono">
                            ${ev.type}
                            ${ev.attributes?.['test'] === 'true'
                              ? html`<sl-badge
                                  variant="warning"
                                  data-test-event-badge=${ev.id}
                                  style="margin-left: 0.375rem;"
                                  >TEST</sl-badge
                                >`
                              : nothing}
                          </td>
                          <td>
                            <span class="mono">${ev.source.kind}</span>
                            <div class="muted">
                              ${ev.attributes?.['endpoint_name'] || ev.source.id}
                            </div>
                          </td>
                          <td class="mono">${ev.subject || '—'}</td>
                          <td>
                            <sl-badge variant=${this.statusVariant(ev.status)}
                              >${ev.status}</sl-badge
                            >
                          </td>
                          <td>
                            <span class="matches-fires-cell">
                              <span>${ev.matchCount} / ${ev.fireCount}</span>
                              ${ev.matchCount > 0 || ev.fireCount > 0
                                ? html`
                                    <a
                                      class="fires-link"
                                      href=${this.eventFiresHref(ev.id)}
                                      title="View fires in History"
                                      aria-label="View fires for event ${ev.id}"
                                      data-view-event-fires=${ev.id}
                                      @click=${(e: MouseEvent) =>
                                        this.handleViewFiresClick(e, ev.id)}
                                    >
                                      <sl-icon name="clock-history" aria-hidden="true"></sl-icon>
                                    </a>
                                  `
                                : nothing}
                            </span>
                          </td>
                          ${extraCols.map((col) => {
                            const text = renderEventColumnCell(col, ev);
                            return html`<td data-ext-col-cell=${col.id}>${text}</td>`;
                          })}
                          ${canExplain
                            ? html`
                                <td>
                                  <sl-button
                                    size="small"
                                    variant=${ev.matchCount === 0 ? 'primary' : 'default'}
                                    data-explain-event=${ev.id}
                                    ?data-explain-highlighted=${ev.matchCount === 0}
                                    @click=${(e: Event) => {
                                      e.stopPropagation();
                                      void this.openEventDetail(ev.id, { explain: true });
                                    }}
                                  >
                                    <sl-icon slot="prefix" name="search"></sl-icon>
                                    Explain
                                  </sl-button>
                                </td>
                              `
                            : nothing}
                        </tr>
                      `
                    )}
                  </tbody>
                </table>
              </div>
              ${this.nextCursor
                ? html`
                    <div class="load-more">
                      <sl-button
                        size="small"
                        ?loading=${this.loadingMore}
                        data-load-more-events
                        @click=${() => this.loadEvents(true)}
                      >
                        Load more (${this.events.length} of ${this.totalCount})
                      </sl-button>
                    </div>
                  `
                : nothing}
            `}
      ${this.renderDetailDialog()}
    `;
  }

  private renderDetailDialog() {
    const ev = this.detailEvent;
    const canExplain = triggersEnabled();
    const detailExt = ev ? getEventDetail(ev.source.kind) : undefined;
    const detailExtContent =
      ev && detailExt ? renderEventDetail(ev.source.kind, detailExt, ev) : nothing;
    const overflowDownloadUrl = ev
      ? `/api/v1/projects/${encodeURIComponent(this.projectId)}/trigger-events/${encodeURIComponent(ev.id)}?payload=1`
      : '';

    return html`
      <sl-dialog
        label=${ev ? `Event: ${ev.type}` : 'Event Detail'}
        style="--width: 48rem;"
        ?open=${this.detailOpen}
        data-event-detail-dialog
        @sl-after-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.detailSeq++;
          this.explainSeq++;
          this.detailEventId = '';
          this.detailOpen = false;
          this.detailEvent = null;
          this.detailFires = [];
          this.explainLoading = false;
          this.explainError = null;
          this.explainResult = null;
        }}
      >
        ${this.detailLoading
          ? html`
              <div class="loading-state">
                <sl-spinner></sl-spinner>
                <p>Loading event detail...</p>
              </div>
            `
          : this.detailError
            ? html`
                <sl-alert variant="danger" open>
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  ${this.detailError}
                </sl-alert>
              `
            : ev
              ? html`
                  <div class="detail-section">
                    <div class="detail-title">Metadata</div>
                    <table class="kv-table">
                      <tr>
                        <td class="muted">Event ID</td>
                        <td class="mono">
                          ${ev.id}
                          ${ev.attributes?.['test'] === 'true'
                            ? html`<sl-badge
                                variant="warning"
                                data-detail-test-event-badge
                                style="margin-left: 0.375rem;"
                                >TEST</sl-badge
                              >`
                            : nothing}
                        </td>
                      </tr>
                      <tr>
                        <td class="muted">Received</td>
                        <td>${formatInstantWithZone(ev.receivedAt)}</td>
                      </tr>
                      <tr>
                        <td class="muted">Subject</td>
                        <td class="mono">${ev.subject || '—'}</td>
                      </tr>
                      <tr>
                        <td class="muted">Dedup Key</td>
                        <td class="mono">${ev.dedupKey}</td>
                      </tr>
                      <tr>
                        <td class="muted">Payload Size</td>
                        <td>${ev.payloadBytes} bytes</td>
                      </tr>
                    </table>
                  </div>

                  ${detailExtContent !== nothing
                    ? html`
                        <div class="detail-section" data-ext-event-detail>${detailExtContent}</div>
                      `
                    : nothing}
                  ${ev.attributes && Object.keys(ev.attributes).length > 0
                    ? html`
                        <div class="detail-section">
                          <div class="detail-title">Attributes</div>
                          <table class="kv-table">
                            ${Object.entries(ev.attributes).map(
                              ([k, v]) => html`
                                <tr>
                                  <td class="mono">${k}</td>
                                  <td class="mono">${v}</td>
                                </tr>
                              `
                            )}
                          </table>
                        </div>
                      `
                    : nothing}
                  ${ev.headers && Object.keys(ev.headers).length > 0
                    ? html`
                        <div class="detail-section">
                          <div class="detail-title">Headers</div>
                          <table class="kv-table">
                            ${Object.entries(ev.headers).map(
                              ([k, v]) => html`
                                <tr>
                                  <td class="mono">${k}</td>
                                  <td class="mono">${v}</td>
                                </tr>
                              `
                            )}
                          </table>
                        </div>
                      `
                    : nothing}

                  <div class="detail-section">
                    <div class="detail-title">External Payload</div>
                    ${ev.payloadTruncated || ev.payloadRef
                      ? html`
                          <sl-alert variant="warning" open style="margin-bottom: 0.5rem;">
                            Payload exceeds inline display limit.
                            <a
                              href=${overflowDownloadUrl}
                              target="_blank"
                              rel="noopener noreferrer"
                              style="margin-left: 0.5rem;"
                              >Download full payload</a
                            >
                          </sl-alert>
                        `
                      : nothing}
                    <pre class="json-viewer" data-event-payload>
${this.formatPayload(ev.payload)}</pre
                    >
                  </div>

                  <div class="detail-section">
                    <div class="detail-title">Fires Produced (${this.detailFires.length})</div>
                    ${this.detailFires.length === 0
                      ? html`<div class="muted">No fires recorded for this event.</div>`
                      : html`
                          <table class="kv-table">
                            ${this.detailFires.map(
                              (f) => html`
                                <tr>
                                  <td class="mono">${f.triggerId}</td>
                                  <td>
                                    <sl-badge variant=${fireStatusBadgeVariant(f.status)}>
                                      ${f.status}
                                    </sl-badge>
                                  </td>
                                  <td class="muted">${f.error || f.resultRef || '—'}</td>
                                </tr>
                              `
                            )}
                          </table>
                        `}
                  </div>

                  ${ev.noMatch ? this.renderNoMatchBlock(ev, ev.noMatch) : nothing}
                  ${canExplain
                    ? html`
                        <div class="detail-section" data-event-explain-section>
                          <div class="explain-header">
                            <div class="detail-title">Match Explanation</div>
                            <sl-button
                              size="small"
                              variant=${ev.matchCount === 0 ? 'primary' : 'default'}
                              ?loading=${this.explainLoading}
                              data-detail-explain-btn
                              ?data-explain-highlighted=${ev.matchCount === 0}
                              @click=${() => void this.explainEvent(ev.id)}
                            >
                              <sl-icon slot="prefix" name="search"></sl-icon>
                              ${this.explainResult ? 'Re-run Explain' : 'Explain'}
                            </sl-button>
                          </div>
                          ${this.explainLoading
                            ? html`
                                <div class="loading-state" data-explain-loading>
                                  <sl-spinner></sl-spinner>
                                  <p>Explaining trigger evaluation...</p>
                                </div>
                              `
                            : this.explainError
                              ? html`
                                  <sl-alert variant="danger" open data-explain-error>
                                    <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                                    ${this.explainError}
                                  </sl-alert>
                                `
                              : this.explainResult
                                ? html`
                                    <scion-trigger-match-trace
                                      .candidates=${this.explainResult.candidates}
                                      .notes=${this.explainResult.notes ?? []}
                                      .budgetUsedMs=${this.explainResult.budgetUsedMs}
                                      .event=${this.explainResult.event}
                                    ></scion-trigger-match-trace>
                                  `
                                : ev.matchCount === 0
                                  ? html`
                                      <div class="muted" data-explain-nomatch-hint>
                                        No triggers matched this event. Click Explain to see why
                                        each candidate did not match.
                                      </div>
                                    `
                                  : nothing}
                        </div>
                      `
                    : nothing}
                `
              : nothing}

        <sl-button
          slot="footer"
          variant="primary"
          @click=${() => {
            this.detailOpen = false;
          }}
        >
          Close
        </sl-button>
      </sl-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-trigger-event-list': ScionTriggerEventList;
  }
}
