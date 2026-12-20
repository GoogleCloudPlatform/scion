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
 * Agent cloud log viewer component.
 *
 * Fetches and displays structured log entries from the hub's Cloud Logging
 * endpoint. Supports manual refresh, severity-colored rows, expandable JSON
 * detail, and live SSE streaming.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { repeat } from 'lit/directives/repeat.js';
import { apiFetch } from '../../client/api.js';
import { FrameBatcher, SortedLogBuffer } from '../../client/sorted-log-buffer.js';
import './json-browser.js';
import { effectiveTimeZone, formatInstant, formatInstantWithZone } from '../../utils/time.js';
import { DisplayZoneController } from '../../utils/display-zone-controller.js';

interface CloudLogEntry {
  timestamp: string;
  severity: string;
  message: string;
  labels?: Record<string, string>;
  resource?: Record<string, unknown>;
  jsonPayload?: Record<string, unknown>;
  insertId: string;
  sourceLocation?: { file?: string; line?: string; function?: string };
}

interface CloudLogsResponse {
  entries?: CloudLogEntry[] | null;
  nextPageToken?: string;
  hasMore?: boolean;
}

/**
 * A buffered entry plus what its row needs, computed once at ingest: the
 * numeric timestamp (sort key) and the formatted strings. `zone` records the
 * display zone the strings were formatted in; a zone change re-formats them
 * once on the next render.
 */
interface LogRow {
  entry: CloudLogEntry;
  ts: number;
  zone: string;
  date: string;
  time: string;
  subsystem: string;
}

const MAX_BUFFER = 2000;

function toLogRow(entry: CloudLogEntry, zone: string): LogRow {
  const row: LogRow = {
    entry,
    ts: new Date(entry.timestamp).getTime(),
    zone: '',
    date: '',
    time: '',
    subsystem:
      (entry.jsonPayload?.['subsystem'] as string) ||
      entry.labels?.['component'] ||
      entry.labels?.['service.name'] ||
      '',
  };
  formatLogRow(row, zone);
  return row;
}

/** (Re-)formats a row's strings unless they are already in `zone`. */
function formatLogRow(row: LogRow, zone: string): void {
  if (row.zone === zone) return;
  row.zone = zone;
  // Date divider and row time in the effective display zone (24-hour);
  // the divider names the zone.
  row.date = formatInstantWithZone(row.entry.timestamp, 'date');
  row.time = formatInstant(row.entry.timestamp, 'time-millis');
}

/** Google Cloud Logging severity levels in ascending order. */
const SEVERITY_LEVELS = ['DEFAULT', 'DEBUG', 'INFO', 'WARNING', 'ERROR', 'CRITICAL'] as const;

@customElement('scion-agent-log-viewer')
export class ScionAgentLogViewer extends LitElement {
  /** Re-renders timestamps and date dividers when the display zone changes. */
  readonly _zone = new DisplayZoneController(this);

  @property()
  agentId = '';

  /** Whether Cloud Logging is available for this agent. */
  @property({ type: Boolean })
  cloudLogging = true;

  /** Available brokers for filtering (id -> name). */
  @property({ type: Object })
  brokers: Record<string, string> = {};

  /** Entries in ascending timestamp order (rendered newest first). */
  private readonly buffer = new SortedLogBuffer<LogRow>({
    cap: MAX_BUFFER,
    keyOf: (row) => row.entry.insertId,
  });
  /** Streamed lines render at most once per animation frame. */
  private readonly renderBatch = new FrameBatcher(() => this.requestUpdate());
  @state() private loading = false;
  @state() private error: string | null = null;
  @state() private streaming = false;
  @state() private expandedIds = new Set<string>();
  @state() private loaded = false;
  @state() private selectedBrokerId = '';
  @state() private selectedSeverity = '';

  /** Plain-text logs from the broker (fallback when cloud logging is unavailable). */
  @state() private brokerLogs: string | null = null;

  private eventSource: EventSource | null = null;

  static override styles = css`
    :host {
      display: block;
    }

    /* Toolbar */
    .toolbar {
      display: flex;
      align-items: center;
      justify-content: flex-end;
      gap: 0.75rem;
      margin-bottom: 1rem;
    }
    .toolbar-label {
      font-size: 0.8125rem;
      color: var(--scion-text-muted, #64748b);
      margin-right: 0.25rem;
    }

    /* Log table */
    .log-table {
      width: 100%;
      font-family: var(--scion-font-mono, monospace);
      font-size: 0.8125rem;
      border-collapse: collapse;
    }

    .log-row {
      cursor: pointer;
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
      transition: background 0.1s ease;
    }
    .log-row:hover {
      background: var(--scion-bg-subtle, #f1f5f9);
    }

    .log-row td {
      padding: 0.375rem 0.5rem;
      vertical-align: top;
      white-space: nowrap;
    }
    .log-row td.msg {
      white-space: normal;
      word-break: break-word;
      max-width: 0;
      width: 100%;
    }

    /* Expanded detail row */
    .detail-row td {
      padding: 0.75rem 0.5rem 0.75rem 2.5rem;
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
      background: var(--scion-bg-subtle, #f1f5f9);
    }

    /* Severity badges */
    .sev {
      display: inline-block;
      padding: 0.0625rem 0.375rem;
      border-radius: var(--scion-radius-sm);
      font-size: 0.6875rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.03em;
      line-height: 1.4;
    }
    .sev-DEBUG {
      background: var(--scion-neutral-100, #f1f5f9);
      color: var(--scion-neutral-500, #64748b);
    }
    .sev-INFO {
      background: var(--scion-primary-tint, #eff6ff);
      color: var(--scion-primary-700, #1d4ed8);
    }
    .sev-WARNING {
      background: var(--scion-warning-50, #fffbeb);
      color: var(--scion-warning-700, #b45309);
    }
    .sev-ERROR {
      background: var(--scion-danger-50, #fef2f2);
      color: var(--scion-danger-700, #b91c1c);
    }
    .sev-CRITICAL {
      background: var(--scion-danger-100, #fee2e2);
      color: var(--scion-danger-800, #991b1b);
      font-weight: 700;
    }

    /* Timestamp */
    .ts {
      color: var(--scion-text-muted, #64748b);
      font-size: 0.75rem;
    }

    /* Subsystem */
    .sub {
      color: var(--scion-text-secondary, #475569);
      font-size: 0.75rem;
    }

    /* Empty / Loading / Error */
    .state-msg {
      display: flex;
      flex-direction: column;
      align-items: center;
      justify-content: center;
      padding: 3rem 2rem;
      color: var(--scion-text-muted, #64748b);
      gap: 0.75rem;
    }
    .state-msg sl-spinner {
      font-size: 1.5rem;
    }
    .state-msg sl-icon {
      font-size: 2rem;
      opacity: 0.4;
    }

    /* Date divider */
    .date-divider {
      padding: 0.5rem 0.5rem 0.25rem;
      font-size: 0.6875rem;
      font-weight: 600;
      color: var(--scion-text-muted, #64748b);
      text-transform: uppercase;
      letter-spacing: 0.05em;
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
      background: var(--scion-surface, #ffffff);
    }

    .broker-logs {
      background: var(--scion-bg-subtle, #f1f5f9);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--sl-border-radius-medium, 0.5rem);
      padding: 1rem;
      font-family: var(--scion-font-mono, monospace);
      font-size: 0.8125rem;
      line-height: 1.6;
      white-space: pre-wrap;
      word-break: break-word;
      max-height: 600px;
      overflow-y: auto;
    }

    .stream-indicator {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      font-size: 0.75rem;
      color: var(--scion-success-600, #16a34a);
    }
    .stream-dot {
      width: 6px;
      height: 6px;
      border-radius: 50%;
      background: var(--scion-success-500, #22c55e);
      animation: pulse 1.5s ease-in-out infinite;
    }
    @keyframes pulse {
      0%,
      100% {
        opacity: 1;
      }
      50% {
        opacity: 0.3;
      }
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    // Lit does not re-render on reconnect; show lines whose frame was
    // cancelled by disconnectedCallback.
    if (this.buffer.size > 0) this.requestUpdate();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.stopStream();
    // A frame left pending would keep this detached element (and its buffer)
    // alive until a hidden tab becomes visible; connectedCallback renders
    // anything it skipped.
    this.renderBatch.cancel();
  }

  /** Called by the parent when the logs tab is first shown. */
  loadLogs(): void {
    if (this.loaded) return;
    this.loaded = true;
    if (this.cloudLogging) {
      void this.fetchLogs();
    } else {
      void this.fetchBrokerLogs();
    }
  }

  private async fetchLogs(): Promise<void> {
    if (!this.agentId) return;
    this.loading = true;
    this.error = null;

    try {
      // If we have entries, fetch only newer ones
      const params = new URLSearchParams({ tail: '200' });
      const newest = this.buffer.newest;
      if (newest) {
        params.set('since', newest.entry.timestamp);
      }
      if (this.selectedBrokerId) {
        params.set('broker_id', this.selectedBrokerId);
      }
      if (this.selectedSeverity) {
        params.set('severity', this.selectedSeverity);
      }
      const url = `/api/v1/agents/${this.agentId}/cloud-logs?${params.toString()}`;

      const res = await apiFetch(url);
      if (!res.ok) {
        const errData = (await res.json().catch(() => ({}))) as {
          error?: { message?: string };
          message?: string;
        };
        throw new Error(
          (errData.error as { message?: string })?.message ||
            errData.message ||
            `HTTP ${res.status}`
        );
      }

      const data = (await res.json()) as CloudLogsResponse;
      this.mergeEntries(data.entries ?? []);
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Failed to fetch logs';
    } finally {
      this.loading = false;
    }
  }

  private async fetchBrokerLogs(): Promise<void> {
    if (!this.agentId) return;
    this.loading = true;
    this.error = null;

    try {
      const res = await apiFetch(`/api/v1/agents/${this.agentId}/logs?tail=500`);
      if (!res.ok) {
        const errData = (await res.json().catch(() => ({}))) as {
          error?: { message?: string };
          message?: string;
        };
        throw new Error(
          (errData.error as { message?: string })?.message ||
            errData.message ||
            `HTTP ${res.status}`
        );
      }

      const contentType = res.headers.get('Content-Type') || '';
      if (contentType.includes('application/json')) {
        const data = (await res.json()) as { logs?: string };
        this.brokerLogs = data.logs || '';
      } else {
        this.brokerLogs = await res.text();
      }
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Failed to fetch logs';
    } finally {
      this.loading = false;
    }
  }

  /**
   * Adds entries to the sorted buffer (formatting each new one once) and
   * schedules one render for the next animation frame.
   */
  private mergeEntries(newEntries: CloudLogEntry[] | null | undefined): void {
    if (!Array.isArray(newEntries) || newEntries.length === 0) return;
    const zone = effectiveTimeZone();
    let added = false;
    for (const entry of newEntries) {
      if (!this.buffer.has(entry.insertId)) {
        added = this.buffer.insert(toLogRow(entry, zone)) || added;
      }
      // Auto-discover broker IDs from log entry labels (server logs use
      // broker_id, and sciontool OTel logs use scion.broker.id).
      const brokerId = entry.labels?.['broker_id'] || entry.labels?.['scion.broker.id'];
      if (brokerId && !this.brokers[brokerId]) {
        this.brokers = { ...this.brokers, [brokerId]: brokerId };
      }
    }
    if (added) this.renderBatch.schedule();
  }

  private startStream(): void {
    if (this.eventSource) return;
    this.streaming = true;

    const params = new URLSearchParams();
    if (this.selectedBrokerId) {
      params.set('broker_id', this.selectedBrokerId);
    }
    if (this.selectedSeverity) {
      params.set('severity', this.selectedSeverity);
    }
    const qs = params.toString();
    const url = `/api/v1/agents/${this.agentId}/cloud-logs/stream${qs ? '?' + qs : ''}`;
    this.eventSource = new EventSource(url);

    this.eventSource.addEventListener('log', (event: Event) => {
      try {
        const entry = JSON.parse((event as MessageEvent<string>).data) as CloudLogEntry;
        this.mergeEntries([entry]);
      } catch {
        // Skip unparseable entries
      }
    });

    this.eventSource.addEventListener('timeout', () => {
      // Server timed out, reconnect
      this.stopStream();
      this.startStream();
    });

    this.eventSource.onerror = () => {
      // EventSource will auto-reconnect for transient errors
    };
  }

  private stopStream(): void {
    if (this.eventSource) {
      this.eventSource.close();
      this.eventSource = null;
    }
    this.streaming = false;
  }

  private toggleExpand(insertId: string): void {
    if (this.expandedIds.has(insertId)) {
      this.expandedIds.delete(insertId);
    } else {
      this.expandedIds.add(insertId);
    }
    this.requestUpdate();
  }

  private handleStreamToggle(e: Event): void {
    const checked = (e.target as HTMLInputElement).checked;
    if (checked) {
      this.startStream();
    } else {
      this.stopStream();
    }
  }

  private handleBrokerFilter(e: Event): void {
    this.selectedBrokerId = (e.target as HTMLSelectElement).value;
    // Clear existing entries and re-fetch with the new filter
    this.clearEntries();
    if (this.streaming) {
      this.stopStream();
      this.startStream();
    } else {
      void this.fetchLogs();
    }
  }

  private handleSeverityFilter(e: Event): void {
    this.selectedSeverity = (e.target as HTMLSelectElement).value;
    this.clearEntries();
    if (this.streaming) {
      this.stopStream();
      this.startStream();
    } else {
      void this.fetchLogs();
    }
  }

  private clearEntries(): void {
    this.buffer.clear();
    this.requestUpdate();
  }

  private handleRefresh(): void {
    if (this.cloudLogging) {
      void this.fetchLogs();
    } else {
      void this.fetchBrokerLogs();
    }
  }

  // -------------------------------------------------------------------------
  // Render
  // -------------------------------------------------------------------------

  override render() {
    if (!this.cloudLogging) {
      return html` ${this.renderBrokerToolbar()} ${this.renderBrokerContent()} `;
    }
    return html` ${this.renderToolbar()} ${this.renderContent()} `;
  }

  private renderBrokerToolbar() {
    return html`
      <div class="toolbar">
        <sl-button
          size="small"
          variant="default"
          ?loading=${this.loading}
          ?disabled=${this.loading}
          @click=${this.handleRefresh}
        >
          <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
          Refresh
        </sl-button>
      </div>
    `;
  }

  private renderBrokerContent() {
    if (this.loading && this.brokerLogs === null) {
      return html`
        <div class="state-msg">
          <sl-spinner></sl-spinner>
          <span>Loading logs...</span>
        </div>
      `;
    }

    if (this.error && this.brokerLogs === null) {
      return html`
        <div class="state-msg">
          <sl-icon name="exclamation-triangle"></sl-icon>
          <span>${this.error}</span>
          <sl-button size="small" @click=${this.handleRefresh}>Retry</sl-button>
        </div>
      `;
    }

    if (!this.brokerLogs) {
      return html`
        <div class="state-msg">
          <sl-icon name="file-text"></sl-icon>
          <span>No log entries found</span>
        </div>
      `;
    }

    return html`<pre class="broker-logs">${this.brokerLogs}</pre>`;
  }

  private renderToolbar() {
    const brokerEntries = Object.entries(this.brokers);
    return html`
      <div class="toolbar">
        ${brokerEntries.length > 0
          ? html`
              <sl-select
                size="small"
                placeholder="All brokers"
                clearable
                value=${this.selectedBrokerId}
                @sl-change=${this.handleBrokerFilter}
                style="min-width: 10rem"
              >
                ${brokerEntries.map(
                  ([id, name]) => html`<sl-option value=${id}>${name || id}</sl-option>`
                )}
              </sl-select>
            `
          : nothing}
        <sl-select
          size="small"
          placeholder="All severities"
          clearable
          value=${this.selectedSeverity}
          @sl-change=${this.handleSeverityFilter}
          style="min-width: 9rem"
        >
          ${SEVERITY_LEVELS.map((level) => html`<sl-option value=${level}>${level} +</sl-option>`)}
        </sl-select>
        ${this.streaming
          ? html`<span class="stream-indicator"><span class="stream-dot"></span>Streaming</span>`
          : nothing}
        <sl-button
          size="small"
          variant="default"
          ?loading=${this.loading}
          ?disabled=${this.loading || this.streaming}
          @click=${this.handleRefresh}
        >
          <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
          Refresh
        </sl-button>
        <span class="toolbar-label">Stream</span>
        <sl-switch
          size="small"
          ?checked=${this.streaming}
          @sl-change=${this.handleStreamToggle}
        ></sl-switch>
      </div>
    `;
  }

  private renderContent() {
    if (this.loading && this.buffer.size === 0) {
      return html`
        <div class="state-msg">
          <sl-spinner></sl-spinner>
          <span>Loading logs...</span>
        </div>
      `;
    }

    if (this.error && this.buffer.size === 0) {
      return html`
        <div class="state-msg">
          <sl-icon name="exclamation-triangle"></sl-icon>
          <span>${this.error}</span>
          <sl-button size="small" @click=${this.handleRefresh}>Retry</sl-button>
        </div>
      `;
    }

    if (this.buffer.size === 0) {
      return html`
        <div class="state-msg">
          <sl-icon name="file-text"></sl-icon>
          <span>No log entries found</span>
        </div>
      `;
    }

    return html`<table class="log-table">
      <tbody>
        ${this.renderEntries()}
      </tbody>
    </table>`;
  }

  private renderEntries() {
    // Newest first. Formatting happened at ingest; formatLogRow only redoes
    // it after a display zone change.
    const zone = effectiveTimeZone();
    const items = this.buffer.items;
    const rows: { row: LogRow; divider: boolean }[] = [];
    let lastDate: string | null = null;
    for (let i = items.length - 1; i >= 0; i--) {
      const row = items[i];
      formatLogRow(row, zone);
      rows.push({ row, divider: row.date !== lastDate });
      lastDate = row.date;
    }

    return repeat(
      rows,
      ({ row }) => row.entry.insertId,
      ({ row, divider }) => this.renderRow(row, divider)
    );
  }

  private renderRow(row: LogRow, divider: boolean): TemplateResult {
    const entry = row.entry;
    const isExpanded = this.expandedIds.has(entry.insertId);
    return html`
      ${divider
        ? html`<tr>
            <td colspan="4" class="date-divider">${row.date}</td>
          </tr>`
        : nothing}
      <tr class="log-row" @click=${() => this.toggleExpand(entry.insertId)}>
        <td class="ts">${row.time}</td>
        <td><span class="sev sev-${entry.severity}">${entry.severity}</span></td>
        <td class="sub">${row.subsystem}</td>
        <td class="msg">${entry.message}</td>
      </tr>
      ${isExpanded
        ? html`<tr class="detail-row">
            <td colspan="4">
              <scion-json-browser
                .data=${this.buildDetailObject(entry)}
                expand-first
              ></scion-json-browser>
            </td>
          </tr>`
        : nothing}
    `;
  }

  private buildDetailObject(entry: CloudLogEntry): Record<string, unknown> {
    const obj: Record<string, unknown> = {
      timestamp: entry.timestamp,
      severity: entry.severity,
      message: entry.message,
    };
    if (entry.labels && Object.keys(entry.labels).length > 0) {
      obj['labels'] = entry.labels;
    }
    if (entry.jsonPayload && Object.keys(entry.jsonPayload).length > 0) {
      obj['jsonPayload'] = entry.jsonPayload;
    }
    if (entry.resource && Object.keys(entry.resource).length > 0) {
      obj['resource'] = entry.resource;
    }
    if (entry.sourceLocation) {
      obj['sourceLocation'] = entry.sourceLocation;
    }
    obj['insertId'] = entry.insertId;
    return obj;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-agent-log-viewer': ScionAgentLogViewer;
  }
}
