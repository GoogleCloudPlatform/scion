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
 * Converted Trajectory Runs & Sessions Section
 *
 * Lists an agent's runs from GET /api/v1/agents/{id}/trajectory/runs with
 * honest conversion status badges (converted | pending | parse_failed |
 * no_converter | unknown), per-run converted sessions tables from
 * GET .../runs/{runId}/sessions with opaque cursor pagination, and signed
 * ATIF view/download actions.
 */

import { LitElement, html, css, nothing } from 'lit';
import type { PropertyValues, TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import type {
  TrajectoryConversionStatus,
  TrajectoryRunSessionsResponse,
  TrajectoryRunSummary,
  TrajectorySessionSummary,
} from '../../shared/types.js';
import {
  TrajectoryApiError,
  buildAtifDownloadFilename,
  fetchTrajectoryRunSessions,
  fetchTrajectoryRuns,
  fetchTrajectorySessionDownload,
  isSafeDownloadUrl,
} from '../../utils/trajectory-atif.js';
import { DisplayZoneController } from '../../utils/display-zone-controller.js';
import { formatInstantWithZone, formatRelative } from '../../utils/time.js';
import { formatNumber } from '../../utils/format-number.js';

export interface TrajectoryViewSessionDetail {
  runId: string;
  session: TrajectorySessionSummary;
  sessions: TrajectorySessionSummary[];
}

interface RunSessionsState {
  expanded: boolean;
  loading: boolean;
  loadingMore: boolean;
  loaded: boolean;
  error: string | null;
  response: TrajectoryRunSessionsResponse | null;
  sessions: TrajectorySessionSummary[];
  nextCursor: string;
}

const MAX_AUTO_FETCH_FAILED_REASONS = 5;

function formatByteSize(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes < 0) {
    return '0 B';
  }
  if (bytes < 1024) {
    return `${bytes} B`;
  }
  const units = ['KB', 'MB', 'GB', 'TB'];
  let value = bytes / 1024;
  let unitIdx = 0;
  while (value >= 1024 && unitIdx < units.length - 1) {
    value /= 1024;
    unitIdx++;
  }
  return `${value >= 100 ? Math.round(value) : value.toFixed(1)} ${units[unitIdx]}`;
}

@customElement('scion-trajectory-runs-section')
export class ScionTrajectoryRunsSection extends LitElement {
  readonly _zone = new DisplayZoneController(this);

  @property({ type: String })
  agentId = '';

  @state()
  private loading = false;

  @state()
  private loadingMore = false;

  @state()
  private error: string | null = null;

  @state()
  private accessUnavailable: 'forbidden' | 'not_found' | null = null;

  @state()
  private actionError: string | null = null;

  @state()
  private runs: TrajectoryRunSummary[] = [];

  @state()
  private nextCursor = '';

  @state()
  private truncated = false;

  @state()
  private runStates: Map<string, RunSessionsState> = new Map();

  @state()
  private downloadingKey: string | null = null;

  private loadGeneration = 0;
  private runSessionGenerations: Map<string, number> = new Map();
  private loadedForAgentId = '';
  private loadingForAgentId = '';
  private hasAttemptedLoad = false;

  static override styles = css`
    :host {
      display: block;
    }

    .section-header {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      margin-bottom: 0.875rem;
    }

    .section-title-group {
      display: flex;
      flex-wrap: wrap;
      align-items: baseline;
      gap: 0.625rem;
    }

    .section-title {
      margin: 0;
      font-size: 1rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .summary-count {
      font-size: 0.875rem;
      color: var(--scion-text-muted);
    }

    .notice-banner {
      display: flex;
      align-items: flex-start;
      gap: 0.625rem;
      padding: 0.75rem 1rem;
      margin-bottom: 1rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      font-size: 0.875rem;
      color: var(--scion-text);
      line-height: 1.45;
    }

    .notice-banner sl-icon {
      flex-shrink: 0;
      margin-top: 0.125rem;
      color: var(--scion-warning-500);
    }

    .run-card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      padding: 1rem 1.25rem;
      margin-bottom: 1rem;
    }

    .run-header {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem 0.75rem;
      padding-bottom: 0.625rem;
      border-bottom: 1px solid var(--scion-border-subtle);
    }

    .run-header-left,
    .run-header-right {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
    }

    .run-title {
      margin: 0;
      font-size: 0.9375rem;
      font-weight: 600;
      color: var(--scion-text);
      font-family: var(--scion-font-mono);
    }

    .run-meta {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      font-variant-numeric: tabular-nums;
    }

    .run-toggle-btn {
      appearance: none;
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      padding: 0.25rem 0.625rem;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-surface);
      color: var(--scion-text-secondary);
      font-size: 0.8125rem;
      font-family: inherit;
      cursor: pointer;
    }

    .run-toggle-btn:hover {
      border-color: var(--scion-border-hover);
      color: var(--scion-text);
    }

    .converted-section {
      padding-top: 0.75rem;
    }

    .converted-meta {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem 0.75rem;
      margin-bottom: 0.625rem;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .status-note {
      display: flex;
      align-items: flex-start;
      gap: 0.5rem;
      padding: 0.625rem 0.875rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border-subtle);
      border-radius: var(--scion-radius);
      font-size: 0.875rem;
      color: var(--scion-text-secondary);
      line-height: 1.45;
    }

    .status-note.danger {
      color: var(--scion-danger-600);
    }

    .failure-reason {
      margin-top: 0.375rem;
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
      color: var(--scion-danger-600);
      word-break: break-word;
    }

    .table-wrap {
      overflow-x: auto;
    }

    table {
      width: 100%;
      border-collapse: collapse;
      font-size: 0.875rem;
    }

    th,
    td {
      text-align: left;
      padding: 0.5rem 0.625rem;
      border-bottom: 1px solid var(--scion-border);
      vertical-align: top;
    }

    th {
      font-size: 0.75rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.04em;
      color: var(--scion-text-muted);
    }

    td.num,
    th.num {
      text-align: right;
      font-variant-numeric: tabular-nums;
      white-space: nowrap;
    }

    tbody tr:last-child td {
      border-bottom: none;
    }

    .session-id-row {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.375rem;
    }

    .mono {
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
    }

    .session-path {
      margin-top: 0.25rem;
      font-family: var(--scion-font-mono);
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      word-break: break-all;
    }

    .parent-link-btn {
      appearance: none;
      padding: 0;
      border: none;
      background: transparent;
      color: var(--scion-primary);
      font-family: var(--scion-font-mono);
      font-size: 0.75rem;
      cursor: pointer;
      text-decoration: underline;
    }

    .status-cell {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .status-badges {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.375rem;
    }

    .first-error {
      font-family: var(--scion-font-mono);
      font-size: 0.75rem;
      color: var(--scion-danger-600);
      word-break: break-word;
      max-width: 28rem;
    }

    .actions-cell {
      display: flex;
      justify-content: flex-end;
      gap: 0.375rem;
      white-space: nowrap;
    }

    .loading-state {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      padding: 1rem 0;
      color: var(--scion-text-muted);
      font-size: 0.875rem;
    }

    .empty-state {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      padding: 1.25rem;
      color: var(--scion-text-muted);
      font-size: 0.875rem;
    }

    .error-state {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 1rem;
      padding: 0.875rem 1rem;
      margin-bottom: 1rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      color: var(--scion-danger-600);
      font-size: 0.875rem;
    }

    .load-more {
      display: flex;
      justify-content: center;
      margin-top: 0.75rem;
    }
  `;

  override updated(changed: PropertyValues): void {
    if (changed.has('agentId')) {
      const prev = changed.get('agentId') as string | undefined;
      if (prev && prev !== this.agentId) {
        this.runs = [];
        this.nextCursor = '';
        this.truncated = false;
        this.error = null;
        this.accessUnavailable = null;
        this.actionError = null;
        this.runStates = new Map();
        this.runSessionGenerations.clear();
        this.loadGeneration++;
        this.loadedForAgentId = '';
        this.loadingForAgentId = '';
        if (this.hasAttemptedLoad && this.agentId) {
          void this.loadRuns();
        }
      }
    }
  }

  public async loadIfNeeded(): Promise<void> {
    if (!this.agentId) return;
    if (this.loadedForAgentId === this.agentId && !this.error) return;
    if (this.loadingForAgentId === this.agentId) return;
    await this.loadRuns();
  }

  public async loadRuns(cursor = ''): Promise<void> {
    if (!this.agentId) return;
    this.hasAttemptedLoad = true;
    const isMore = cursor !== '';
    if (isMore && this.loadingMore) return;
    // Only fresh loads/refreshes advance loadGeneration so paginating runs does
    // not invalidate in-flight per-run sessions requests.
    const gen = isMore ? this.loadGeneration : ++this.loadGeneration;
    const targetAgentId = this.agentId;

    if (isMore) {
      this.loadingMore = true;
    } else {
      this.loading = true;
      this.error = null;
      this.accessUnavailable = null;
      this.runSessionGenerations.clear();
      this.loadingForAgentId = targetAgentId;
    }

    try {
      const data = await fetchTrajectoryRuns(targetAgentId, cursor ? { cursor } : undefined);
      if (gen !== this.loadGeneration) return;
      const incoming = Array.isArray(data.runs) ? data.runs : [];
      this.runs = isMore ? [...this.runs, ...incoming] : incoming;
      this.nextCursor = data.next_cursor ?? '';
      this.truncated = isMore ? this.truncated || Boolean(data.truncated) : Boolean(data.truncated);
      this.loadedForAgentId = targetAgentId;

      if (!isMore) {
        this.runStates = new Map();
        // Auto-expand the first converted run so the user immediately sees sessions.
        const firstConverted = incoming.find((r) => r.conversion_status === 'converted');
        if (firstConverted) {
          this.setRunState(firstConverted.run_id, {
            ...this.emptyRunState(),
            expanded: true,
          });
          void this.loadRunSessions(firstConverted.run_id);
        }
        // Auto-fetch failure reasons for up to MAX_AUTO_FETCH_FAILED_REASONS parse_failed runs.
        let failedFetched = 0;
        for (const r of incoming) {
          if (
            r.conversion_status === 'parse_failed' &&
            failedFetched < MAX_AUTO_FETCH_FAILED_REASONS
          ) {
            failedFetched++;
            void this.loadRunSessions(r.run_id);
          }
        }
      }
    } catch (err) {
      if (gen !== this.loadGeneration) return;
      if (
        err instanceof TrajectoryApiError &&
        (err.kind === 'forbidden' || err.kind === 'not_found')
      ) {
        if (!isMore) {
          this.accessUnavailable = err.kind;
          this.runs = [];
          this.nextCursor = '';
        } else {
          this.actionError = err.message;
        }
      } else {
        const msg = err instanceof Error ? err.message : 'Failed to load converted trajectory runs';
        if (isMore) {
          this.actionError = msg;
        } else {
          this.error = msg;
        }
      }
    } finally {
      if (gen === this.loadGeneration) {
        this.loading = false;
        this.loadingMore = false;
        if (this.loadingForAgentId === targetAgentId) {
          this.loadingForAgentId = '';
        }
      }
    }
  }

  private emptyRunState(): RunSessionsState {
    return {
      expanded: false,
      loading: false,
      loadingMore: false,
      loaded: false,
      error: null,
      response: null,
      sessions: [],
      nextCursor: '',
    };
  }

  private getRunState(runId: string): RunSessionsState {
    return this.runStates.get(runId) ?? this.emptyRunState();
  }

  private setRunState(runId: string, nextState: RunSessionsState): void {
    const next = new Map(this.runStates);
    next.set(runId, nextState);
    this.runStates = next;
  }

  private toggleRunExpanded(runId: string): void {
    const current = this.getRunState(runId);
    const expanded = !current.expanded;
    this.setRunState(runId, { ...current, expanded });
    if (expanded && !current.loaded && !current.loading) {
      void this.loadRunSessions(runId);
    }
  }

  public async loadRunSessions(runId: string, cursor = ''): Promise<void> {
    if (!this.agentId || !runId) return;
    const isMore = cursor !== '';
    const listGen = this.loadGeneration;
    const runGen = (this.runSessionGenerations.get(runId) ?? 0) + 1;
    this.runSessionGenerations.set(runId, runGen);
    const prev = this.getRunState(runId);

    this.setRunState(runId, {
      ...prev,
      loading: !isMore,
      loadingMore: isMore,
      error: isMore ? prev.error : null,
    });

    try {
      const data = await fetchTrajectoryRunSessions(
        this.agentId,
        runId,
        cursor ? { cursor } : undefined
      );
      if (listGen !== this.loadGeneration || this.runSessionGenerations.get(runId) !== runGen) {
        return;
      }
      const latest = this.getRunState(runId);
      const incoming = Array.isArray(data.sessions) ? data.sessions : [];
      this.setRunState(runId, {
        ...latest,
        loading: false,
        loadingMore: false,
        loaded: true,
        error: null,
        response: data,
        sessions: isMore ? [...latest.sessions, ...incoming] : incoming,
        nextCursor: data.next_cursor ?? '',
      });
    } catch (err) {
      if (listGen !== this.loadGeneration || this.runSessionGenerations.get(runId) !== runGen) {
        return;
      }
      const latest = this.getRunState(runId);
      const msg =
        err instanceof TrajectoryApiError && err.kind === 'forbidden'
          ? 'You do not have permission to view sessions for this run (403).'
          : err instanceof TrajectoryApiError && err.kind === 'not_found'
            ? 'Converted sessions for this run are not available (404).'
            : err instanceof Error
              ? err.message
              : 'Failed to load converted sessions';
      this.setRunState(runId, {
        ...latest,
        loading: false,
        loadingMore: false,
        error: msg,
      });
    }
  }

  private async handleDownloadSession(
    runId: string,
    session: TrajectorySessionSummary
  ): Promise<void> {
    const key = `${runId}:${session.session_id}`;
    if (!this.agentId || this.downloadingKey || !session.has_atif) return;
    this.downloadingKey = key;
    this.actionError = null;
    try {
      const dl = await fetchTrajectorySessionDownload(this.agentId, runId, session.session_id, {
        parserVersion: session.parser_version,
        inventorySeq: session.inventory_seq,
      });
      if (!dl.url || !isSafeDownloadUrl(dl.url)) {
        throw new Error('Download response did not include a valid signed URL');
      }
      this.triggerBrowserDownload(dl.url, buildAtifDownloadFilename(session.session_id, dl));
    } catch (err) {
      this.actionError =
        err instanceof Error ? err.message : 'Failed to download converted ATIF session';
    } finally {
      this.downloadingKey = null;
    }
  }

  private triggerBrowserDownload(signedUrl: string, filename: string): void {
    const link = document.createElement('a');
    link.href = signedUrl;
    link.download = filename;
    link.rel = 'noopener noreferrer';
    link.style.display = 'none';
    document.body.appendChild(link);
    link.click();
    link.remove();
  }

  private emitViewSession(
    runId: string,
    session: TrajectorySessionSummary,
    sessions: TrajectorySessionSummary[]
  ): void {
    if (!session.has_atif) return;
    this.dispatchEvent(
      new CustomEvent<TrajectoryViewSessionDetail>('trajectory-view-session', {
        detail: { runId, session, sessions },
        bubbles: true,
        composed: true,
      })
    );
  }

  private renderStatusBadge(status: TrajectoryConversionStatus): TemplateResult {
    switch (status) {
      case 'converted':
        return html`<sl-badge variant="success" data-testid="run-status-badge"
          >Converted</sl-badge
        >`;
      case 'pending':
        return html`<sl-badge variant="neutral" data-testid="run-status-badge">Pending</sl-badge>`;
      case 'parse_failed':
        return html`<sl-badge variant="danger" data-testid="run-status-badge"
          >Parse failed</sl-badge
        >`;
      case 'no_converter':
        return html`<sl-badge variant="neutral" data-testid="run-status-badge"
          >No converter</sl-badge
        >`;
      case 'unknown':
        return html`<sl-badge variant="warning" data-testid="run-status-badge">Unknown</sl-badge>`;
      default:
        return html`<sl-badge variant="neutral" data-testid="run-status-badge"
          >${status}</sl-badge
        >`;
    }
  }

  private renderNormalizeBadge(status: string): TemplateResult {
    const variant = status === 'ok' ? 'success' : status === 'partial' ? 'warning' : 'danger';
    return html`<sl-badge variant=${variant}>${status || 'unknown'}</sl-badge>`;
  }

  private renderTimestamp(iso?: string): string {
    if (!iso) return '—';
    return `${formatRelative(iso)} (${formatInstantWithZone(iso)})`;
  }

  private renderConvertedRunBody(run: TrajectoryRunSummary): TemplateResult {
    const st = this.getRunState(run.run_id);
    if (!st.expanded) {
      return nothing as unknown as TemplateResult;
    }

    if (st.loading && st.sessions.length === 0) {
      return html`
        <div class="converted-section">
          <div class="loading-state" data-testid="run-sessions-loading">
            <sl-spinner></sl-spinner>
            <span>Loading converted sessions…</span>
          </div>
        </div>
      `;
    }

    if (st.error) {
      return html`
        <div class="converted-section">
          <div class="error-state" data-testid="run-sessions-error" role="alert">
            <span>${st.error}</span>
            <sl-button
              size="small"
              variant="default"
              @click=${(): void => {
                void this.loadRunSessions(run.run_id);
              }}
            >
              Retry
            </sl-button>
          </div>
        </div>
      `;
    }

    const resp = st.response;
    if (resp && resp.conversion_status && resp.conversion_status !== 'converted') {
      return this.renderNonConvertedStatus(this.resolveEffectiveRun(run, st));
    }

    return html`
      <div class="converted-section" data-testid="run-converted-sessions">
        ${resp
          ? html`
              <div class="converted-meta">
                <span><strong>Converted sessions</strong></span>
                ${resp.atif_schema_version
                  ? html`<sl-badge variant="neutral">${resp.atif_schema_version}</sl-badge>`
                  : nothing}
                ${resp.converted_at
                  ? html`<span>Converted ${this.renderTimestamp(resp.converted_at)}</span>`
                  : nothing}
                ${resp.attribution_conflicts && resp.attribution_conflicts > 0
                  ? html`
                      <sl-badge variant="warning" data-testid="run-attribution-conflicts">
                        ${formatNumber(resp.attribution_conflicts)} attribution
                        ${resp.attribution_conflicts === 1 ? 'conflict' : 'conflicts'}
                      </sl-badge>
                    `
                  : nothing}
                ${resp.attribution_incomplete
                  ? html`
                      <sl-badge variant="warning" data-testid="run-attribution-incomplete">
                        Attribution incomplete
                      </sl-badge>
                    `
                  : nothing}
              </div>
            `
          : nothing}
        ${st.sessions.length === 0
          ? html`
              <div class="status-note" data-testid="run-sessions-empty">
                Conversion completed with no sessions recorded for this run.
              </div>
            `
          : html`
              <div class="table-wrap">
                <table>
                  <thead>
                    <tr>
                      <th>Session</th>
                      <th class="num">Steps</th>
                      <th>Status</th>
                      <th class="num">Actions</th>
                    </tr>
                  </thead>
                  <tbody>
                    ${st.sessions.map((sess) => {
                      const dlKey = `${run.run_id}:${sess.session_id}`;
                      const parentSession = sess.parent_session_id
                        ? st.sessions.find(
                            (s) => s.session_id === sess.parent_session_id && s.has_atif
                          )
                        : undefined;
                      return html`
                        <tr data-testid="trajectory-session-row" data-session-id=${sess.session_id}>
                          <td>
                            <div class="session-id-row">
                              <span class="mono">${sess.session_id}</span>
                              ${sess.is_subagent
                                ? html`<sl-badge variant="primary">Subagent</sl-badge>`
                                : nothing}
                            </div>
                            ${sess.parent_session_id
                              ? html`
                                  <div class="session-path">
                                    ↳ parent:
                                    ${parentSession
                                      ? html`
                                          <button
                                            type="button"
                                            class="parent-link-btn"
                                            @click=${(): void =>
                                              this.emitViewSession(
                                                run.run_id,
                                                parentSession,
                                                st.sessions
                                              )}
                                          >
                                            ${sess.parent_session_id}
                                          </button>
                                        `
                                      : sess.parent_session_id}
                                  </div>
                                `
                              : nothing}
                            <div class="session-path">${sess.native_relative_path}</div>
                          </td>
                          <td class="num">
                            ${!sess.has_atif && sess.step_count === 0
                              ? '—'
                              : formatNumber(sess.step_count)}
                          </td>
                          <td>
                            <div class="status-cell">
                              <div class="status-badges">
                                ${this.renderNormalizeBadge(sess.normalize_status)}
                                ${sess.parse_error_count > 0
                                  ? html`
                                      <sl-badge variant="warning">
                                        ${formatNumber(sess.parse_error_count)}
                                        ${sess.parse_error_count === 1 ? 'error' : 'errors'}
                                      </sl-badge>
                                    `
                                  : nothing}
                              </div>
                              ${sess.first_error
                                ? html`
                                    <div class="first-error" data-testid="session-first-error">
                                      ${sess.first_error}
                                    </div>
                                  `
                                : nothing}
                            </div>
                          </td>
                          <td class="num">
                            <div class="actions-cell">
                              <sl-button
                                size="small"
                                variant="default"
                                ?disabled=${!sess.has_atif}
                                data-testid="session-view-btn"
                                @click=${(): void =>
                                  this.emitViewSession(run.run_id, sess, st.sessions)}
                              >
                                <sl-icon slot="prefix" name="eye"></sl-icon>
                                View
                              </sl-button>
                              <sl-button
                                size="small"
                                variant="default"
                                ?loading=${this.downloadingKey === dlKey}
                                ?disabled=${!sess.has_atif ||
                                (this.downloadingKey !== null && this.downloadingKey !== dlKey)}
                                data-testid="session-download-btn"
                                @click=${(): void => {
                                  void this.handleDownloadSession(run.run_id, sess);
                                }}
                              >
                                <sl-icon slot="prefix" name="download"></sl-icon>
                                Download ATIF
                              </sl-button>
                            </div>
                          </td>
                        </tr>
                      `;
                    })}
                  </tbody>
                </table>
              </div>
              ${st.nextCursor
                ? html`
                    <div class="load-more">
                      <sl-button
                        size="small"
                        variant="default"
                        ?loading=${st.loadingMore}
                        data-testid="run-sessions-load-more-btn"
                        @click=${(): void => {
                          void this.loadRunSessions(run.run_id, st.nextCursor);
                        }}
                      >
                        Load more sessions
                      </sl-button>
                    </div>
                  `
                : nothing}
            `}
      </div>
    `;
  }

  private renderNonConvertedStatus(run: TrajectoryRunSummary): TemplateResult {
    const st = this.getRunState(run.run_id);

    switch (run.conversion_status) {
      case 'pending':
        return html`
          <div class="converted-section">
            <div class="status-note" data-testid="run-status-pending">
              <sl-icon name="hourglass-split"></sl-icon>
              <span>
                <strong>Converted sessions:</strong> Conversion pending — raw segments are queued
                for the next conversion pass. Session counts are not yet available.
              </span>
            </div>
          </div>
        `;
      case 'parse_failed': {
        const failureReason = st.response?.failure_reason;
        const releaseLabel = run.parser_version
          ? ` (${run.parser_version}${run.inventory_seq !== undefined ? ` · seq ${run.inventory_seq}` : ''})`
          : '';
        return html`
          <div class="converted-section">
            <div class="status-note danger" data-testid="run-status-parse-failed">
              <sl-icon name="x-circle"></sl-icon>
              <div>
                <div>
                  <strong>Converted sessions:</strong> Conversion failed${releaseLabel}. No
                  converted session index is available for this release.
                </div>
                ${failureReason
                  ? html`
                      <div class="failure-reason" data-testid="run-failure-reason">
                        Reason: ${failureReason}
                      </div>
                    `
                  : st.loading
                    ? html`<div class="run-meta">Loading failure details…</div>`
                    : !st.loaded
                      ? html`
                          <sl-button
                            size="small"
                            variant="default"
                            @click=${(): void => {
                              void this.loadRunSessions(run.run_id);
                            }}
                          >
                            Load failure reason
                          </sl-button>
                        `
                      : nothing}
              </div>
            </div>
          </div>
        `;
      }
      case 'no_converter':
        return html`
          <div class="converted-section">
            <div class="status-note" data-testid="run-status-no-converter">
              <sl-icon name="dash-circle"></sl-icon>
              <span>
                <strong>Converted sessions:</strong> No ATIF converter is registered for harness
                <span class="mono">${run.harness || 'unknown'}</span>. Raw segments remain
                downloadable below.
              </span>
            </div>
          </div>
        `;
      case 'unknown':
        return html`
          <div class="converted-section">
            <div class="status-note" data-testid="run-status-unknown">
              <sl-icon name="question-circle"></sl-icon>
              <span>
                <strong>Converted sessions:</strong> Conversion status could not be determined
                because the storage listing reached its object bound.
              </span>
            </div>
          </div>
        `;
      default:
        return html`
          <div class="converted-section">
            <div class="status-note" data-testid="run-status-other">
              <span>
                <strong>Converted sessions:</strong> Conversion status is
                <span class="mono">${run.conversion_status}</span>.
              </span>
            </div>
          </div>
        `;
    }
  }

  private resolveEffectiveRun(
    run: TrajectoryRunSummary,
    st: RunSessionsState
  ): TrajectoryRunSummary {
    const resp = st.response;
    if (!resp) {
      return run;
    }
    return {
      ...run,
      ...(resp.conversion_status ? { conversion_status: resp.conversion_status } : {}),
      ...(resp.parser_version !== undefined ? { parser_version: resp.parser_version } : {}),
      ...(resp.inventory_seq !== undefined ? { inventory_seq: resp.inventory_seq } : {}),
      ...(resp.harness !== undefined ? { harness: resp.harness } : {}),
    };
  }

  private renderRunCard(run: TrajectoryRunSummary): TemplateResult {
    const st = this.getRunState(run.run_id);
    const effectiveRun = this.resolveEffectiveRun(run, st);
    const isConverted = effectiveRun.conversion_status === 'converted';
    const releaseText =
      effectiveRun.parser_version && effectiveRun.inventory_seq !== undefined
        ? `${effectiveRun.parser_version} · seq ${effectiveRun.inventory_seq}`
        : effectiveRun.parser_version || '';

    return html`
      <section
        class="run-card"
        data-testid="trajectory-converted-run"
        data-run-id=${effectiveRun.run_id}
        data-conversion-status=${effectiveRun.conversion_status}
      >
        <div class="run-header">
          <div class="run-header-left">
            <h3 class="run-title">Run ${effectiveRun.run_id}</h3>
            ${effectiveRun.harness
              ? html`<sl-badge variant="neutral">${effectiveRun.harness}</sl-badge>`
              : nothing}
            ${this.renderStatusBadge(effectiveRun.conversion_status)}
            ${releaseText ? html`<span class="run-meta mono">${releaseText}</span>` : nothing}
          </div>

          <div class="run-header-right">
            ${effectiveRun.segment_count > 0 || effectiveRun.raw_bytes > 0
              ? html`
                  <span class="run-meta">
                    ${formatNumber(effectiveRun.segment_count)}
                    ${effectiveRun.segment_count === 1 ? 'segment' : 'segments'} ·
                    ${formatByteSize(effectiveRun.raw_bytes)}
                  </span>
                `
              : nothing}
            ${effectiveRun.last_committed_at
              ? html`<span class="run-meta"
                  >${formatRelative(effectiveRun.last_committed_at)}</span
                >`
              : nothing}
            ${isConverted
              ? html`
                  <button
                    type="button"
                    class="run-toggle-btn"
                    aria-expanded=${st.expanded ? 'true' : 'false'}
                    data-testid="run-toggle-sessions-btn"
                    @click=${(): void => this.toggleRunExpanded(effectiveRun.run_id)}
                  >
                    <sl-icon name=${st.expanded ? 'chevron-down' : 'chevron-right'}></sl-icon>
                    ${st.expanded ? 'Hide sessions' : 'Show sessions'}
                  </button>
                `
              : nothing}
          </div>
        </div>

        ${isConverted
          ? this.renderConvertedRunBody(effectiveRun)
          : this.renderNonConvertedStatus(effectiveRun)}
      </section>
    `;
  }

  override render(): TemplateResult {
    return html`
      <div class="section-header">
        <div class="section-title-group">
          <h2 class="section-title">Converted Trajectories</h2>
          ${!this.loading && !this.error && !this.accessUnavailable
            ? html`
                <span class="summary-count" data-testid="trajectory-run-count">
                  ${this.runs.length === 1 ? '1 run' : `${formatNumber(this.runs.length)} runs`}
                </span>
              `
            : nothing}
        </div>
        <sl-button
          size="small"
          variant="default"
          ?loading=${this.loading}
          ?disabled=${this.accessUnavailable !== null}
          data-testid="trajectory-runs-refresh-btn"
          @click=${(): void => {
            void this.loadRuns();
          }}
        >
          <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
          Refresh
        </sl-button>
      </div>

      ${this.truncated
        ? html`
            <div class="notice-banner" data-testid="trajectory-runs-truncated" role="status">
              <sl-icon name="exclamation-triangle"></sl-icon>
              <span>
                Storage listing exceeded the scan bound. Some runs or conversion markers could not
                be inspected and are marked <strong>Unknown</strong>.
              </span>
            </div>
          `
        : nothing}
      ${this.actionError
        ? html`
            <div class="error-state" data-testid="trajectory-runs-action-error" role="alert">
              <span>${this.actionError}</span>
              <sl-button
                size="small"
                variant="default"
                @click=${(): void => {
                  this.actionError = null;
                }}
              >
                Dismiss
              </sl-button>
            </div>
          `
        : nothing}
      ${this.accessUnavailable === 'forbidden'
        ? html`
            <div class="empty-state" data-testid="trajectory-runs-forbidden" role="alert">
              You do not have permission to view converted trajectories for this agent (<span
                class="mono"
                >project.trajectory.read</span
              >
              required).
            </div>
          `
        : this.accessUnavailable === 'not_found'
          ? html`
              <div class="empty-state" data-testid="trajectory-runs-unavailable">
                Converted trajectories are unavailable for this agent (feature disabled or agent not
                found).
              </div>
            `
          : this.loading && this.runs.length === 0
            ? html`
                <div class="loading-state" data-testid="trajectory-runs-loading">
                  <sl-spinner></sl-spinner>
                  <span>Loading converted trajectory runs…</span>
                </div>
              `
            : this.error
              ? html`
                  <div class="error-state" data-testid="trajectory-runs-error" role="alert">
                    <span>${this.error}</span>
                    <sl-button
                      size="small"
                      variant="default"
                      @click=${(): void => {
                        void this.loadRuns();
                      }}
                    >
                      Retry
                    </sl-button>
                  </div>
                `
              : this.runs.length === 0
                ? html`
                    <div class="empty-state" data-testid="trajectory-runs-empty">
                      No trajectory runs have been recorded for this agent yet.
                    </div>
                  `
                : html`
                    ${this.runs.map((run) => this.renderRunCard(run))}
                    ${this.nextCursor
                      ? html`
                          <div class="load-more">
                            <sl-button
                              size="small"
                              variant="default"
                              ?loading=${this.loadingMore}
                              data-testid="trajectory-runs-load-more-btn"
                              @click=${(): void => {
                                void this.loadRuns(this.nextCursor);
                              }}
                            >
                              Load more runs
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
    'scion-trajectory-runs-section': ScionTrajectoryRunsSection;
  }
}
