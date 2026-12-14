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
 * Runtime broker table for the health dashboard (ptone/scion#3582).
 *
 * One compact row per runtime broker from the summary's runtime_brokers
 * list. A null field means the broker did not report it and renders as a
 * neutral value: a dash for runtime, an empty cell for workspace storage,
 * "not reported" for health, "never" for the last heartbeat.
 *
 * Health (ptone/scion#3592) is the broker's own report about itself and is
 * separate from Status (liveness). An offline broker's health is its last
 * report, shown greyed as "last reported".
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property } from 'lit/decorators.js';
import { ifDefined } from 'lit/directives/if-defined.js';

import { formatRelative } from '../../utils/time.js';
import { mismatchLines } from '../../shared/broker-storage.js';
import {
  brokerVersionStyles,
  isSingleKnownHubVersion,
  renderBrokerVersion,
  renderHubVersionNote,
} from '../shared/broker-version.js';

/** One runtime broker row of GET /api/v1/admin/health/summary. */
export interface HealthSummaryBroker {
  id: string;
  name: string;
  /** Empty when the broker never reported a version. */
  version: string;
  /**
   * The version against hub.version, compared by the hub: match, mismatch
   * or unknown. Absent from an older hub (shown as unknown).
   */
  version_status?: string;
  /** Liveness: online, offline or degraded. */
  status: string;
  /** Null when the broker has never sent a heartbeat. */
  last_heartbeat: string | null;
  /** Null when the broker reported no runtime profile. */
  runtime: { type: string; profile?: string } | null;
  /** Null when the broker never reported its workspace storage. */
  workspace_storage: {
    backend: string;
    nfs_healthy?: boolean;
    /**
     * How the broker's reported storage layout differs from the hub's.
     * Absent when the hub lists no difference; that is not a confirmed
     * match (it is also absent when the hub's layout is not shared or could
     * not be read).
     */
    layout_mismatch?: string[];
  } | null;
  /**
   * The broker's self-reported health; null when it never reported one
   * (an older broker). As fresh as last_heartbeat.
   */
  health?: HealthBrokerSelf | null;
  /** Per-broker agent counts: running, and needing attention. */
  agents?: { running?: number; attention?: number };
}

/** A broker's self-reported health. */
export interface HealthBrokerSelf {
  /** healthy, degraded or unhealthy. */
  status: string;
  /**
   * Check name to result, e.g. { runtime: 'unavailable' }. The hub keeps
   * only fixed words (healthy, ok, degraded, unhealthy, available,
   * unavailable, warning, unknown), never free text from the broker.
   */
  checks?: Record<string, string>;
}

/** The summary's runtime_brokers block. */
export interface HealthSummaryBrokerList {
  items: HealthSummaryBroker[];
  /** All runtime brokers, including those past the row cap. */
  total: number;
  truncated: boolean;
  /** True when the hub could not list runtime brokers (items is then empty). */
  not_reported?: boolean;
}

/**
 * Formats a broker heartbeat as a relative age. A null, undefined or
 * empty value, the Go zero time (`0001-01-01T00:00:00Z`), or any other
 * non-positive instant (the Unix epoch itself or any earlier time) means
 * the heartbeat was never reported and renders as "never". An unparsable
 * value renders as "unknown" and a future instant as "just now".
 */
export function formatHeartbeatAge(isoDate: string | null | undefined): string {
  if (!isoDate) return 'never';
  const ms = new Date(isoDate).getTime();
  if (Number.isNaN(ms)) return 'unknown';
  if (ms <= 0) return 'never';
  // A future instant is clock skew between hub and browser.
  if (ms > Date.now()) return 'just now';
  return formatRelative(isoDate, { style: 'narrow' });
}

/**
 * Agents cell: "running / needing attention", or null when the broker row
 * carries no agent counts.
 */
export function agentsCell(
  b: HealthSummaryBroker
): { running: number; attention: number; title: string } | null {
  const a = b.agents;
  if (!a || typeof a.running !== 'number' || typeof a.attention !== 'number') return null;
  return {
    running: a.running,
    attention: a.attention,
    title: `${a.running} running, ${a.attention} needing attention`,
  };
}

/** True when a broker reports itself degraded or unhealthy. */
function healthIsProblem(h: HealthBrokerSelf | null | undefined): boolean {
  return h?.status === 'degraded' || h?.status === 'unhealthy';
}

/**
 * True when the row needs a look: not online, self-reported degraded or
 * unhealthy, an unhealthy NFS share, online with a version that differs
 * from the hub's (broker_version_mismatch), or online reporting no usable
 * version while the hub has a single known version (broker_version_unknown).
 */
export function brokerHasProblem(b: HealthSummaryBroker, hubVersion?: string): boolean {
  return (
    b.status !== 'online' ||
    healthIsProblem(b.health) ||
    b.workspace_storage?.nfs_healthy === false ||
    b.version_status === 'mismatch' ||
    (b.version_status === 'unknown' &&
      (!b.version || b.version === 'unknown') &&
      isSingleKnownHubVersion(hubVersion))
  );
}

/** Problems first, then by display name, then by ID. */
export function sortBrokers(
  items: readonly HealthSummaryBroker[],
  hubVersion?: string
): HealthSummaryBroker[] {
  return [...items].sort((a, b) => {
    const pa = brokerHasProblem(a, hubVersion) ? 0 : 1;
    const pb = brokerHasProblem(b, hubVersion) ? 0 : 1;
    if (pa !== pb) return pa - pb;
    const byName = (a.name || a.id).localeCompare(b.name || b.id);
    return byName !== 0 ? byName : a.id.localeCompare(b.id);
  });
}

/** Workspace storage cell text and tone; empty text when not reported. */
export function storageCell(b: HealthSummaryBroker): {
  text: string;
  tone: 'ok' | 'bad' | 'plain';
} {
  const s = b.workspace_storage;
  if (!s || !s.backend) return { text: '', tone: 'plain' };
  if (s.backend === 'nfs') {
    if (s.nfs_healthy === true) return { text: 'NFS ✓', tone: 'ok' };
    if (s.nfs_healthy === false) return { text: 'NFS ✗', tone: 'bad' };
    return { text: 'NFS', tone: 'plain' };
  }
  return { text: s.backend, tone: 'plain' };
}

/** Check results that do not count as a failing cause (passing, or neutral unknown). */
const NON_FAILING_CHECK_VALUES = new Set(['available', 'healthy', 'ok', 'unknown']);

/** Operator hint shown when the broker's on-disk layout check is degraded. */
const LAYOUT_DEGRADED_HINT = 'Run scion doctor on the broker host';

/**
 * The failing checks of a health report as "name value" phrases, sorted by
 * name, e.g. ["runtime unavailable"]. Passing values ("available", "healthy",
 * "ok") and neutral "unknown" are excluded.
 */
export function healthCauses(h: HealthBrokerSelf | null | undefined): string[] {
  return Object.entries(h?.checks ?? {})
    .filter(([, v]) => !NON_FAILING_CHECK_VALUES.has(v))
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([k, v]) => `${k} ${v}`);
}

/**
 * Health cell text, tone and detail. Null or "unknown" health is "not
 * reported" (neutral, never healthy or unhealthy). A degraded or unhealthy
 * report names its cause, e.g. "degraded: runtime unavailable". For a broker
 * that is not online the report is stale: it is shown greyed as "last
 * reported". `title` lists every check (plus the layout remediation hint
 * when `checks.layout` is "degraded"), or is undefined when there are none.
 */
export function healthCell(b: HealthSummaryBroker): {
  text: string;
  tone: 'ok' | 'bad' | 'warn' | 'neutral' | 'muted';
  stale: boolean;
  title: string | undefined;
  hint: string | undefined;
} {
  const h = b.health;
  if (!h || !h.status) {
    return {
      text: 'not reported',
      tone: 'muted',
      stale: false,
      title: undefined,
      hint: undefined,
    };
  }
  const checks = Object.entries(h.checks ?? {})
    .sort(([a], [c]) => a.localeCompare(c))
    .map(([k, v]) => `${k}: ${v === 'unknown' ? 'not reported' : v}`);
  const hint = h.checks?.layout === 'degraded' ? LAYOUT_DEGRADED_HINT : undefined;
  const titleLines = hint ? [...checks, hint] : checks;
  const title = titleLines.length > 0 ? titleLines.join('\n') : undefined;
  if (h.status === 'unknown') {
    return { text: 'not reported', tone: 'muted', stale: false, title, hint };
  }
  const causes = healthCauses(h);
  const text =
    healthIsProblem(h) && causes.length > 0 ? `${h.status}: ${causes.join(', ')}` : h.status;
  if (b.status !== 'online') {
    return { text: `last reported: ${text}`, tone: 'muted', stale: true, title, hint };
  }
  let tone: 'ok' | 'bad' | 'warn' | 'neutral' = 'neutral';
  if (h.status === 'healthy') tone = 'ok';
  else if (h.status === 'degraded') tone = 'warn';
  else if (h.status === 'unhealthy') tone = 'bad';
  return { text, tone, stale: false, title, hint };
}

function statusTone(status: string): 'ok' | 'bad' | 'warn' | 'neutral' {
  switch (status) {
    case 'online':
      return 'ok';
    case 'offline':
      return 'bad';
    case 'degraded':
      return 'warn';
    default:
      return 'neutral';
  }
}

@customElement('scion-health-broker-table')
export class ScionHealthBrokerTable extends LitElement {
  @property({ attribute: false })
  brokers: HealthSummaryBrokerList | null = null;

  /** The summary's hub.version, which each row's version_status compares with. */
  @property({ attribute: false })
  hubVersion = '';

  static override styles = css`
    ${brokerVersionStyles}

    :host {
      display: block;
    }

    .card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      padding: 1.25rem;
    }

    .card-title {
      font-size: 0.875rem;
      font-weight: 600;
      color: var(--scion-text-muted);
      text-transform: uppercase;
      letter-spacing: 0.05em;
      margin: 0 0 0.75rem 0;
    }

    .empty,
    .note {
      font-size: 0.875rem;
      color: var(--scion-text-muted);
    }

    .note {
      margin-top: 0.5rem;
    }

    .table-wrap {
      overflow-x: auto;
    }

    table {
      width: 100%;
      border-collapse: collapse;
      font-size: 0.875rem;
      color: var(--scion-text);
    }

    th {
      text-align: left;
      font-weight: 600;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      padding: 0.375rem 0.75rem 0.375rem 0;
      border-bottom: 1px solid var(--scion-border);
      white-space: nowrap;
    }

    td {
      padding: 0.375rem 0.75rem 0.375rem 0;
      border-bottom: 1px solid var(--scion-border);
      vertical-align: middle;
      white-space: nowrap;
    }

    tr:last-child td {
      border-bottom: none;
    }

    td.name {
      white-space: normal;
      overflow-wrap: anywhere;
      min-width: 8rem;
    }

    td.health {
      white-space: normal;
      overflow-wrap: anywhere;
      min-width: 6rem;
    }

    td.num {
      font-variant-numeric: tabular-nums;
    }

    a {
      color: var(--scion-text);
      font-weight: 600;
      text-decoration: underline;
      text-decoration-color: var(--scion-border-hover);
      text-underline-offset: 2px;
    }

    a:hover {
      text-decoration-color: currentColor;
    }

    .muted {
      color: var(--scion-text-muted);
    }

    .health-hint {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      margin-top: 0.25rem;
    }

    .health-hint code {
      font-family: var(--scion-font-mono);
    }

    /* Read by screen readers, not shown: the Agents cell's "4 / 1" spelled out. */
    .visually-hidden {
      position: absolute;
      width: 1px;
      height: 1px;
      padding: 0;
      margin: -1px;
      overflow: hidden;
      clip: rect(0, 0, 0, 0);
      white-space: nowrap;
      border: 0;
    }

    .pill {
      display: inline-block;
      padding: 0.0625rem 0.5rem;
      border-radius: 9999px;
      font-size: 0.75rem;
      font-weight: 600;
    }

    .tone-ok {
      background: var(--scion-badge-success-bg);
      color: var(--scion-badge-success-text);
    }

    .tone-bad {
      background: var(--scion-badge-danger-bg);
      color: var(--scion-badge-danger-text);
    }

    .tone-warn {
      background: var(--scion-badge-warning-bg);
      color: var(--scion-badge-warning-text);
    }

    .tone-neutral {
      background: var(--scion-badge-neutral-bg);
      color: var(--scion-badge-neutral-text);
    }

    .card-head {
      display: flex;
      flex-wrap: wrap;
      align-items: baseline;
      justify-content: space-between;
      gap: 0.5rem;
    }
  `;

  override render(): TemplateResult {
    const list = this.brokers;
    const items = list?.items ?? [];
    if (items.length === 0) {
      return html`
        <div class="card">
          <div class="card-title">Runtime brokers</div>
          <div class="empty">No runtime brokers registered</div>
        </div>
      `;
    }
    return html`
      <div class="card">
        <div class="card-head">
          <div class="card-title">Runtime brokers</div>
          ${renderHubVersionNote(this.hubVersion)}
        </div>
        <div class="table-wrap">
          <table>
            <thead>
              <tr>
                <th scope="col">Name</th>
                <th scope="col">Status</th>
                <th scope="col">Runtime</th>
                <th scope="col">Health</th>
                <th scope="col">Workspace storage</th>
                <th scope="col" title="Running / needing attention">Agents</th>
                <th scope="col">Version</th>
                <th scope="col">Last heartbeat</th>
              </tr>
            </thead>
            <tbody>
              ${sortBrokers(items, this.hubVersion).map((b) => this.renderRow(b))}
            </tbody>
          </table>
        </div>
        ${list?.truncated
          ? html`<div class="note">Showing ${items.length} of ${list.total}</div>`
          : nothing}
      </div>
    `;
  }

  /**
   * A "layout mismatch" pill when the hub reports that the broker's storage
   * layout differs from its own; the differences are its title and are read
   * out by screen readers.
   */
  private renderLayoutMismatch(b: HealthSummaryBroker): TemplateResult | typeof nothing {
    const lines = mismatchLines(b.workspace_storage?.layout_mismatch);
    if (lines.length === 0) return nothing;
    return html`<span class="pill tone-warn layout-mismatch" title=${lines.join('\n')}
        >layout mismatch</span
      ><span class="visually-hidden">: ${lines.join('; ')}</span>`;
  }

  private renderRow(b: HealthSummaryBroker): TemplateResult {
    const storage = storageCell(b);
    const health = healthCell(b);
    const runtime = b.runtime?.type;
    const profile = b.runtime?.profile;
    const agents = agentsCell(b);
    return html`
      <tr data-broker-id=${b.id}>
        <td class="name"><a href="/brokers/${encodeURIComponent(b.id)}">${b.name || b.id}</a></td>
        <td class="status">
          <span class="pill tone-${statusTone(b.status)}">${b.status || 'unknown'}</span>
        </td>
        <td
          class="runtime"
          title=${ifDefined(profile && profile !== runtime ? `profile ${profile}` : undefined)}
        >
          ${runtime ? runtime : html`<span class="muted">—</span>`}
        </td>
        <td class="health" title=${ifDefined(health.title)}>
          ${health.tone === 'muted'
            ? html`<span class="muted${health.stale ? ' stale' : ''}">${health.text}</span>`
            : html`<span class="pill tone-${health.tone}">${health.text}</span>`}
          ${health.hint
            ? html`<div class="health-hint">Run <code>scion doctor</code> on the broker host</div>`
            : nothing}
        </td>
        <td class="storage">
          ${storage.tone === 'plain'
            ? storage.text
            : html`<span class="pill tone-${storage.tone}">${storage.text}</span>`}
          ${this.renderLayoutMismatch(b)}
        </td>
        <td class="agents num" title=${ifDefined(agents?.title)}>
          ${agents
            ? html`<span class="counts" aria-hidden="true"
                  >${agents.running} /
                  <span class=${agents.attention > 0 ? 'pill tone-warn attention' : 'attention'}
                    >${agents.attention}</span
                  ></span
                ><span class="visually-hidden">${agents.title}</span>`
            : html`<span class="muted">—</span>`}
        </td>
        <td class="version">
          ${renderBrokerVersion(b.version, b.version_status, this.hubVersion)}
        </td>
        <td class="heartbeat" title=${ifDefined(b.last_heartbeat || undefined)}>
          ${formatHeartbeatAge(b.last_heartbeat)}
        </td>
      </tr>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-health-broker-table': ScionHealthBrokerTable;
  }
}
