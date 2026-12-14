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
 * Dry-run test-event preview dialog (`<scion-trigger-preview-dialog>`).
 *
 * Shared by:
 * - Webhook endpoint rows (**Preview**): evaluates a synthetic payload against
 *   all active triggers on that endpoint.
 * - Rule editor (**Test rule**): evaluates a synthetic payload scoped to one
 *   saved trigger (`triggerIds: [rule.id]`).
 *
 * Reuses `<scion-trigger-match-trace>` (P10-A2) for candidate trace rendering.
 * Never persists events, never triggers actions, and contains no experiment-flag
 * text.
 */

import { LitElement, html, css, nothing, type PropertyValues } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch, extractApiError } from '../../client/api.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../shared/dialog-keyboard.js';
import './trigger-match-trace.js';
import type {
  SimulateTriggersRequest,
  SimulateTriggersResponse,
  WebhookEndpoint,
  WebhookEndpointTestSample,
} from './types.js';

const MAX_DRY_RUN_PAYLOAD_BYTES = 64 * 1024;

@customElement('scion-trigger-preview-dialog')
export class ScionTriggerPreviewDialog extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);

  @property({ type: String })
  projectId = '';

  @property({ type: String })
  sourceKind = 'webhook';

  @property({ type: String })
  sourceId = '';

  @property({ type: String })
  sourceName = '';

  @property({ type: Array })
  triggerIds: string[] = [];

  @property({ type: String })
  triggerName = '';

  @property({ type: Boolean })
  unsavedChanges = false;

  @property({ type: Boolean })
  open = false;

  @state() private loadingSamples = false;
  @state() private samples: WebhookEndpointTestSample[] = [];
  @state() private selectedSample = '';
  @state() private eventType = '';
  @state() private eventSubject = '';
  @state() private payloadText = '{}';
  @state() private running = false;
  @state() private rateLimited = false;
  @state() private error: string | null = null;
  @state() private result: SimulateTriggersResponse | null = null;

  private loadSamplesToken = 0;
  private rateLimitTimer: number | null = null;

  static override styles = [
    keyboardSafeDialogStyles,
    css`
      :host {
        display: block;
      }

      .preview-body {
        display: flex;
        flex-direction: column;
        gap: 0.875rem;
      }

      .field-row {
        display: grid;
        grid-template-columns: 1fr 1fr;
        gap: 0.75rem;
      }

      @media (max-width: 600px) {
        .field-row {
          grid-template-columns: 1fr;
        }
      }

      .hint {
        font-size: 0.8125rem;
        color: var(--scion-text-muted);
      }

      .trace-section {
        border-top: 1px solid var(--scion-border);
        padding-top: 0.875rem;
      }

      .loading-row {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        font-size: 0.875rem;
        color: var(--scion-text-muted);
      }

      sl-textarea::part(textarea) {
        font-family: var(--scion-font-mono);
        font-size: 0.8125rem;
      }
    `,
  ];

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.loadSamplesToken++;
    if (this.rateLimitTimer !== null) {
      window.clearTimeout(this.rateLimitTimer);
      this.rateLimitTimer = null;
    }
    this.rateLimited = false;
  }

  protected override updated(changed: PropertyValues): void {
    if (changed.has('open')) {
      if (this.open) {
        this.error = null;
        this.result = null;
        void this.loadSamples();
      } else {
        this.loadSamplesToken++;
        this.loadingSamples = false;
      }
    } else if (this.open && (changed.has('sourceId') || changed.has('projectId'))) {
      this.error = null;
      this.result = null;
      void this.loadSamples();
    }
  }

  private async loadSamples(): Promise<void> {
    const token = ++this.loadSamplesToken;
    if (!this.projectId || !this.sourceId || this.sourceKind !== 'webhook') {
      this.samples = [];
      this.selectedSample = '';
      this.payloadText = '{}';
      this.loadingSamples = false;
      return;
    }
    this.loadingSamples = true;
    this.error = null;
    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/webhook-endpoints/${encodeURIComponent(this.sourceId)}`
      );
      if (token !== this.loadSamplesToken || !this.open) return;
      if (!res.ok) {
        const msg = await extractApiError(res, 'Failed to load endpoint samples');
        if (token !== this.loadSamplesToken || !this.open) return;
        this.error = msg;
        this.samples = [];
        return;
      }
      const ep = (await res.json()) as WebhookEndpoint;
      if (token !== this.loadSamplesToken || !this.open) return;
      const samples = ep.test?.samples ?? [];
      this.samples = samples;
      if (samples.length > 0) {
        this.applySample(samples[0]);
      } else {
        this.selectedSample = '';
        this.eventType = '';
        this.eventSubject = '';
        this.payloadText = '{\n  "status": "ok"\n}';
      }
    } catch (err) {
      if (token !== this.loadSamplesToken || !this.open) return;
      this.error = err instanceof Error ? err.message : 'Failed to load endpoint samples';
      this.samples = [];
    } finally {
      if (token === this.loadSamplesToken) {
        this.loadingSamples = false;
      }
    }
  }

  private applySample(sample: WebhookEndpointTestSample): void {
    this.selectedSample = sample.name;
    this.eventType = sample.type ?? '';
    this.eventSubject = sample.subject ?? '';
    try {
      this.payloadText = JSON.stringify(sample.payload ?? {}, null, 2);
    } catch {
      this.payloadText = '{}';
    }
  }

  private handleSampleChange(name: string): void {
    const found = this.samples.find((s) => s.name === name);
    if (found) {
      this.applySample(found);
    }
  }

  private async runPreview(): Promise<void> {
    this.error = null;
    this.result = null;

    const trimmed = this.payloadText.trim();
    const byteLen = new TextEncoder().encode(trimmed).length;
    if (byteLen > MAX_DRY_RUN_PAYLOAD_BYTES) {
      this.error = `Payload exceeds maximum size of ${MAX_DRY_RUN_PAYLOAD_BYTES} bytes.`;
      return;
    }

    let parsed: unknown;
    try {
      parsed = JSON.parse(trimmed || '{}');
    } catch {
      this.error = 'Payload must be valid JSON.';
      return;
    }
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
      this.error = 'Payload must be a JSON object ({ ... }).';
      return;
    }

    const reqBody: SimulateTriggersRequest = {
      source: {
        kind: this.sourceKind || 'webhook',
        id: this.sourceId,
      },
      payload: parsed as Record<string, unknown>,
    };
    if (this.selectedSample) {
      reqBody.sample = this.selectedSample;
    }
    if (this.eventType.trim()) {
      reqBody.type = this.eventType.trim();
    }
    if (this.eventSubject.trim()) {
      reqBody.subject = this.eventSubject.trim();
    }
    if (this.triggerIds.length > 0) {
      reqBody.triggerIds = [...this.triggerIds];
    }

    this.running = true;
    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/triggers/simulate`,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(reqBody),
        }
      );
      if (!res.ok) {
        if (res.status === 429) {
          this.error = 'Too many previews. Please wait a moment and try again.';
          this.rateLimited = true;
          if (this.rateLimitTimer !== null) {
            window.clearTimeout(this.rateLimitTimer);
          }
          this.rateLimitTimer = window.setTimeout(() => {
            this.rateLimited = false;
            this.rateLimitTimer = null;
          }, 1000);
          return;
        }
        this.error = await extractApiError(res, 'Dry-run preview failed');
        return;
      }
      this.result = (await res.json()) as SimulateTriggersResponse;
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Dry-run preview failed';
    } finally {
      this.running = false;
    }
  }

  private emitClose(): void {
    this.dispatchEvent(new CustomEvent('preview-closed', { bubbles: true, composed: true }));
  }

  override render() {
    const dialogLabel = this.triggerName
      ? `Test Rule: ${this.triggerName}`
      : `Preview Test Event: ${this.sourceName || this.sourceId}`;

    return html`
      <sl-dialog
        label=${dialogLabel}
        style="--width: 48rem;"
        ?open=${this.open}
        data-trigger-preview-dialog
        @sl-after-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.emitClose();
        }}
      >
        <div class="preview-body">
          <div class="hint">
            Dry run evaluates rules against this payload without storing an event or executing any
            actions.
          </div>

          ${this.unsavedChanges
            ? html`
                <sl-alert variant="warning" open data-unsaved-changes-note>
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  Preview evaluates the saved rule revision. Save any edits first to test updated
                  rule changes.
                </sl-alert>
              `
            : nothing}
          ${this.loadingSamples
            ? html`
                <div class="loading-row">
                  <sl-spinner></sl-spinner>
                  <span>Loading samples…</span>
                </div>
              `
            : nothing}
          ${this.samples.length > 0
            ? html`
                <sl-select
                  label="Sample payload"
                  size="small"
                  hoist
                  .value=${this.selectedSample}
                  data-preview-sample-select
                  @sl-change=${(e: Event) => {
                    this.handleSampleChange((e.target as HTMLSelectElement).value);
                  }}
                >
                  ${this.samples.map(
                    (s) => html`<sl-option value=${s.name}>${s.title}</sl-option>`
                  )}
                </sl-select>
              `
            : nothing}

          <div class="field-row">
            <sl-input
              label="Event type (optional)"
              size="small"
              placeholder="webhook.received"
              .value=${this.eventType}
              data-preview-type
              @sl-input=${(e: Event) => {
                this.eventType = (e.target as HTMLInputElement).value;
              }}
            ></sl-input>
            <sl-input
              label="Subject (optional)"
              size="small"
              placeholder="service/api"
              .value=${this.eventSubject}
              data-preview-subject
              @sl-input=${(e: Event) => {
                this.eventSubject = (e.target as HTMLInputElement).value;
              }}
            ></sl-input>
          </div>

          <sl-textarea
            label="JSON payload (max 64 KiB)"
            rows="7"
            resize="auto"
            .value=${this.payloadText}
            data-preview-payload
            @sl-input=${(e: Event) => {
              this.payloadText = (e.target as HTMLTextAreaElement).value;
            }}
          ></sl-textarea>

          ${this.error
            ? html`
                <sl-alert variant="danger" open data-preview-error>
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  ${this.error}
                </sl-alert>
              `
            : nothing}
          ${this.result
            ? html`
                <div class="trace-section" data-preview-result>
                  <scion-trigger-match-trace
                    .event=${this.result.event}
                    .candidates=${this.result.candidates}
                    .notes=${this.result.notes ?? []}
                    .budgetUsedMs=${this.result.budgetUsedMs}
                  ></scion-trigger-match-trace>
                </div>
              `
            : nothing}
        </div>

        <sl-button slot="footer" variant="default" @click=${() => this.emitClose()}>
          Close
        </sl-button>
        <sl-button
          slot="footer"
          variant="primary"
          ?loading=${this.running}
          ?disabled=${this.running || this.loadingSamples || this.rateLimited}
          data-run-preview
          @click=${() => this.runPreview()}
        >
          <sl-icon slot="prefix" name="lightning-charge"></sl-icon>
          Run Preview
        </sl-button>
      </sl-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-trigger-preview-dialog': ScionTriggerPreviewDialog;
  }
}
