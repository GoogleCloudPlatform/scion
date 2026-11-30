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
 * Per-step synthetic `/test` panel for Message Policies (U2: CEL only).
 *
 * - Runs synthetic dry-run tests via `POST .../message-policies[/policyId]/test`
 *   only when explicitly triggered (never while typing).
 * - Renders chain step results (`through`, `deciding_step`, `verdict`, `steps[]`)
 *   via Base B `<scion-step-trace>` using closed engine label maps (I1),
 *   text-only step IDs (I2), and capped `steps`/`unexecuted` arrays (I3).
 * - Never displays or echoes a sample message body in the result view.
 * - Judgment steps and live provider calls are out of scope in U2.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch } from '../../client/api.js';
import '../shared/step-trace.js';
import {
  DISABLED_CHAIN_CAPABILITIES,
  NEVER_CHAIN_AUTHORABLE_SURFACES,
  sanitizeChainAuthoringCapabilities,
  type ChainAuthoringCapabilities,
} from './capabilities.js';
import {
  MAX_TRACE_STEPS,
  POLICY_TRACE_DIALECT_LABELS,
  POLICY_TRACE_OUTCOME_LABELS,
  POLICY_TRACE_REASON_LABELS,
  POLICY_TRACE_ROLE_LABELS,
  adaptTestResponseToStepTrace,
} from './trace-adapter.js';
import {
  KNOWN_ENFORCED_SURFACES,
  formatSurfaceLabel,
  isLegacyFormatPolicy,
  parsePolicyApiError,
  type MessagePolicy,
  type MessagePolicyInlineSpec,
  type TestMessagePolicyRequest,
  type TestMessagePolicyResponse,
} from './types.js';

@customElement('scion-message-policy-test-panel')
export class ScionMessagePolicyTestPanel extends LitElement {
  @property({ type: String })
  projectId = '';

  /** Saved policy to test (uses `POST .../message-policies/{id}/test`). */
  @property({ type: Object })
  policy: MessagePolicy | null = null;

  /** Unsaved inline policy spec to test (uses `POST .../message-policies/test`). */
  @property({ type: Object })
  inlineSpec: MessagePolicyInlineSpec | null = null;

  /** Admitted chain capabilities from the server CAP contract. */
  @property({ type: Object })
  chainCapabilities: ChainAuthoringCapabilities = DISABLED_CHAIN_CAPABILITIES;

  @state() private sampleSurface = '';
  @state() private sampleBody = '';
  @state() private sampleHasChoices = false;
  @state() private sampleUrgent = false;
  @state() private sampleAttachmentCount = 0;

  @state() private running = false;
  @state() private error: string | null = null;
  @state() private result: TestMessagePolicyResponse | null = null;

  static override styles = css`
    :host {
      display: block;
    }

    .panel {
      display: flex;
      flex-direction: column;
      gap: 1rem;
    }

    .note {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin: 0;
    }

    .field-grid {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(180px, 1fr));
      gap: 0.75rem;
      align-items: end;
    }

    .checkbox-row {
      display: flex;
      gap: 1rem;
      flex-wrap: wrap;
      align-items: center;
    }

    .field-label {
      display: block;
      font-size: 0.8125rem;
      font-weight: 600;
      color: var(--scion-text);
      margin-bottom: 0.25rem;
    }

    .sample-body {
      width: 100%;
      box-sizing: border-box;
      min-height: 5rem;
      padding: 0.5rem 0.625rem;
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
      color: var(--scion-text);
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm);
      resize: vertical;
    }

    .actions {
      display: flex;
      align-items: center;
      gap: 0.5rem;
    }

    .result-card {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
      padding: 0.875rem 1rem;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
    }

    .result-header {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
      font-size: 0.875rem;
    }

    .kv-grid {
      display: grid;
      grid-template-columns: 140px 1fr;
      gap: 0.25rem 0.75rem;
      font-size: 0.8125rem;
    }

    .kv-key {
      color: var(--scion-text-muted);
    }

    .mono {
      font-family: var(--scion-font-mono);
    }

    .trace-heading {
      font-size: 0.8125rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0.25rem 0 0 0;
    }
  `;

  private get availableSurfaces(): readonly string[] {
    const scopeSurfaces = this.policy?.scope?.surfaces ?? this.inlineSpec?.scope?.surfaces ?? [];
    const caps = sanitizeChainAuthoringCapabilities(this.chainCapabilities);
    const isStepsPolicy = Boolean(
      (this.policy && !isLegacyFormatPolicy(this.policy)) ||
      (this.inlineSpec?.steps && this.inlineSpec.steps.length > 0)
    );
    const pool = isStepsPolicy ? caps.surfaces : KNOWN_ENFORCED_SURFACES;
    const merged: string[] = [];
    for (const s of [...scopeSurfaces, ...pool]) {
      if (s && !NEVER_CHAIN_AUTHORABLE_SURFACES.has(s) && !merged.includes(s)) {
        merged.push(s);
      }
    }
    return merged.length > 0 ? merged : ['agent_to_user'];
  }

  override connectedCallback(): void {
    super.connectedCallback();
    if (!this.sampleSurface) {
      this.sampleSurface = this.availableSurfaces[0] ?? 'agent_to_user';
    }
  }

  override willUpdate(changed: Map<string, unknown>): void {
    if (changed.has('policy') || changed.has('inlineSpec')) {
      const surfaces = this.availableSurfaces;
      if (!this.sampleSurface || !surfaces.includes(this.sampleSurface)) {
        this.sampleSurface = surfaces[0] ?? 'agent_to_user';
      }
      this.result = null;
      this.error = null;
    }
  }

  public async runTest(): Promise<void> {
    if (this.running || !this.projectId) return;

    this.running = true;
    this.error = null;

    const reqBody: TestMessagePolicyRequest = {
      ...(this.inlineSpec && !this.policy ? { policy: this.inlineSpec } : {}),
      sample: {
        surface: this.sampleSurface || this.availableSurfaces[0],
        body: this.sampleBody,
        has_choices: this.sampleHasChoices,
        urgent: this.sampleUrgent,
        attachment_count: Math.max(0, Math.floor(this.sampleAttachmentCount || 0)),
      },
    };

    const url = this.policy
      ? `/api/v1/projects/${encodeURIComponent(this.projectId)}/message-policies/${encodeURIComponent(this.policy.id)}/test`
      : `/api/v1/projects/${encodeURIComponent(this.projectId)}/message-policies/test`;

    try {
      const res = await apiFetch(url, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(reqBody),
      });
      if (!this.isConnected) return;

      if (!res.ok) {
        const parsed = await parsePolicyApiError(res, `HTTP ${res.status}`);
        this.error = parsed.message;
        return;
      }

      const data = (await res.json()) as TestMessagePolicyResponse;
      if (!this.isConnected) return;
      this.result = data;
    } catch (err) {
      if (!this.isConnected) return;
      this.error = err instanceof Error ? err.message : 'Synthetic test failed';
    } finally {
      if (this.isConnected) {
        this.running = false;
      }
    }
  }

  private renderResult() {
    const r = this.result;
    if (!r) return nothing;

    const hasSteps = Array.isArray(r.steps) && r.steps.length > 0;
    const adapted = hasSteps ? adaptTestResponseToStepTrace(r) : null;

    return html`
      <div class="result-card" data-test-result>
        <div class="result-header">
          <sl-badge variant=${r.scope_matched ? 'primary' : 'neutral'} data-test-scope-matched>
            ${r.scope_matched ? 'Scope matched' : 'Scope not matched'}
          </sl-badge>
          <sl-badge
            variant=${r.class === 'violation'
              ? 'danger'
              : r.class === 'failed'
                ? 'warning'
                : 'success'}
            data-test-class
          >
            ${r.class}
          </sl-badge>
          <sl-badge variant=${r.outcome === 'reject' ? 'danger' : 'success'} data-test-outcome>
            ${r.outcome}
          </sl-badge>
          <span class="mono" data-test-action>${r.action}</span>
          <span class="note" data-test-elapsed>${r.elapsed_ms} ms</span>
        </div>

        <div class="kv-grid">
          <span class="kv-key">Surface</span>
          <span class="mono">${formatSurfaceLabel(r.surface)}</span>
          <span class="kv-key">Body size</span>
          <span class="mono" data-test-body-bytes>
            ${r.body_bytes} bytes${r.body_truncated ? ' (truncated)' : ''}
          </span>
          ${r.verdict
            ? html`
                <span class="kv-key">Chain verdict</span>
                <span class="mono" data-test-verdict>${r.verdict}</span>
              `
            : nothing}
          ${typeof r.through === 'number'
            ? html`
                <span class="kv-key">Through step</span>
                <span class="mono" data-test-through>${r.through}</span>
              `
            : nothing}
          ${r.deciding_step
            ? html`
                <span class="kv-key">Deciding step</span>
                <span class="mono" data-test-deciding-step>
                  ${r.deciding_step.id} (${r.deciding_step.role})
                </span>
              `
            : nothing}
          ${r.reason
            ? html`
                <span class="kv-key">Reject reason</span>
                <span data-test-reason>${r.reason}</span>
              `
            : nothing}
          ${r.remediation
            ? html`
                <span class="kv-key">Remediation</span>
                <span data-test-remediation>${r.remediation}</span>
              `
            : nothing}
        </div>

        ${adapted
          ? html`
              <h4 class="trace-heading">Per-step trace</h4>
              ${adapted.truncated
                ? html`
                    <sl-alert variant="warning" open data-trace-truncated-notice>
                      <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                      Showing the first ${MAX_TRACE_STEPS} of ${adapted.totalStepCount} steps.
                    </sl-alert>
                  `
                : nothing}
              <scion-step-trace
                data-test-step-trace
                .steps=${adapted.steps}
                .through=${adapted.through}
                .decidingIndex=${adapted.decidingIndex}
                .unexecuted=${adapted.unexecuted}
                .verdict=${adapted.verdict}
                .outcomeLabels=${POLICY_TRACE_OUTCOME_LABELS}
                .reasonLabels=${POLICY_TRACE_REASON_LABELS}
                .roleLabels=${POLICY_TRACE_ROLE_LABELS}
                .dialectLabels=${POLICY_TRACE_DIALECT_LABELS}
                mode="expanded"
              ></scion-step-trace>
            `
          : nothing}
      </div>
    `;
  }

  override render() {
    const targetName = this.policy?.name ?? this.inlineSpec?.name ?? 'Draft policy';
    const surfaces = this.availableSurfaces;

    return html`
      <div class="panel" data-policy-test-panel>
        <p class="note">
          Synthetic CEL dry-run for <strong>${targetName}</strong>. Nothing is stored, no provider
          calls are made, and sample bodies are never echoed in results.
        </p>

        <div class="field-grid">
          <sl-select
            size="small"
            label="Sample surface"
            hoist
            .value=${this.sampleSurface || surfaces[0]}
            data-test-surface-select
            @sl-change=${(e: Event) => {
              this.sampleSurface = (e.target as HTMLSelectElement).value;
            }}
          >
            ${surfaces.map((s) => html`<sl-option value=${s}>${formatSurfaceLabel(s)}</sl-option>`)}
          </sl-select>

          <sl-input
            size="small"
            type="number"
            min="0"
            label="Attachment count"
            .value=${String(this.sampleAttachmentCount)}
            data-test-attachment-count
            @sl-input=${(e: Event) => {
              const n = Number.parseInt((e.target as HTMLInputElement).value, 10);
              this.sampleAttachmentCount = Number.isFinite(n) && n >= 0 ? n : 0;
            }}
          ></sl-input>
        </div>

        <div class="checkbox-row">
          <sl-checkbox
            ?checked=${this.sampleHasChoices}
            data-test-has-choices
            @sl-change=${(e: Event) => {
              this.sampleHasChoices = (e.target as HTMLInputElement).checked;
            }}
          >
            has_choices
          </sl-checkbox>
          <sl-checkbox
            ?checked=${this.sampleUrgent}
            data-test-urgent
            @sl-change=${(e: Event) => {
              this.sampleUrgent = (e.target as HTMLInputElement).checked;
            }}
          >
            urgent
          </sl-checkbox>
        </div>

        <div>
          <label class="field-label" for="test-sample-body">Sample message body</label>
          <textarea
            id="test-sample-body"
            class="sample-body"
            placeholder="Enter sample text to evaluate against CEL rules..."
            .value=${this.sampleBody}
            data-test-sample-body
            @input=${(e: Event) => {
              this.sampleBody = (e.target as HTMLTextAreaElement).value;
            }}
          ></textarea>
        </div>

        <div class="actions">
          <sl-button
            size="small"
            variant="primary"
            ?loading=${this.running}
            data-run-synthetic-test
            @click=${() => void this.runTest()}
          >
            <sl-icon slot="prefix" name="play-circle"></sl-icon>
            Run synthetic test
          </sl-button>
        </div>

        ${this.error
          ? html`
              <sl-alert variant="danger" open data-test-error>
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                ${this.error}
              </sl-alert>
            `
          : nothing}
        ${this.renderResult()}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-message-policy-test-panel': ScionMessagePolicyTestPanel;
  }
}
