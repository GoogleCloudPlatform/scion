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
 * Agent lifecycle event detail summary rendered inside the shared event detail
 * dialog (`[data-ext-event-detail]`) via `registerEventDetail('agent_lifecycle', ...)`.
 *
 * Renders closed-set hub-assigned lifecycle attributes as plain text only.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property } from 'lit/decorators.js';

import type { TriggerEventDetail } from '../types.js';

interface DetailRow {
  label: string;
  value: string;
  mono?: boolean;
}

@customElement('scion-agent-lifecycle-event-detail')
export class ScionAgentLifecycleEventDetail extends LitElement {
  @property({ type: Object })
  event: TriggerEventDetail | null = null;

  static override styles = css`
    :host {
      display: block;
    }

    .detail-heading {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      font-size: 0.75rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.04em;
      color: var(--scion-text-muted);
      margin-bottom: 0.5rem;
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

    .muted {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      width: 10rem;
    }

    .mono {
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
    }
  `;

  private buildRows(ev: TriggerEventDetail): DetailRow[] {
    const attrs = ev.attributes ?? {};
    const rows: DetailRow[] = [];

    const slug = attrs['agent_slug'];
    const agentId = attrs['agent_id'];
    if (slug && agentId) {
      rows.push({ label: 'Agent', value: `${slug} (${agentId})`, mono: true });
    } else if (slug || agentId) {
      rows.push({ label: 'Agent', value: slug || agentId, mono: true });
    }

    if (attrs['stage']) {
      rows.push({ label: 'Stage', value: attrs['stage'], mono: true });
    }
    if (attrs['transition']) {
      rows.push({ label: 'Transition', value: attrs['transition'], mono: true });
    }
    if (attrs['stop_kind']) {
      rows.push({ label: 'Stop kind', value: attrs['stop_kind'], mono: true });
    }
    if (attrs['activity']) {
      const prev = attrs['previous_activity'];
      rows.push({
        label: 'Activity',
        value: prev ? `${prev} -> ${attrs['activity']}` : attrs['activity'],
        mono: true,
      });
    }
    if (attrs['delete_mode']) {
      rows.push({ label: 'Delete mode', value: attrs['delete_mode'], mono: true });
    }
    if (attrs['error_code']) {
      rows.push({ label: 'Error code', value: attrs['error_code'], mono: true });
    }
    if (attrs['template']) {
      rows.push({ label: 'Template', value: attrs['template'], mono: true });
    }
    if (attrs['parent_agent_id']) {
      rows.push({ label: 'Parent agent', value: attrs['parent_agent_id'], mono: true });
    }

    const causeParts: string[] = [];
    if (attrs['cause_trigger_id']) causeParts.push(`trigger=${attrs['cause_trigger_id']}`);
    if (attrs['cause_fire_id']) causeParts.push(`fire=${attrs['cause_fire_id']}`);
    if (attrs['cause_depth']) causeParts.push(`depth=${attrs['cause_depth']}`);
    if (causeParts.length > 0) {
      rows.push({ label: 'Causal attribution', value: causeParts.join(' · '), mono: true });
    }

    return rows;
  }

  override render() {
    if (!this.event) return nothing;
    const rows = this.buildRows(this.event);
    if (rows.length === 0) return nothing;

    return html`
      <div data-testid="agent-lifecycle-event-detail">
        <div class="detail-heading">
          <sl-icon name="cpu" aria-hidden="true"></sl-icon>
          Agent Lifecycle
        </div>
        <table class="kv-table">
          ${rows.map(
            (row) => html`
              <tr>
                <td class="muted">${row.label}</td>
                <td class=${row.mono ? 'mono' : ''}>${row.value}</td>
              </tr>
            `
          )}
        </table>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-agent-lifecycle-event-detail': ScionAgentLifecycleEventDetail;
  }
}
