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
import { autoResizeTextareaStyles } from '../shared/styles.js';
import './trigger-match-trace.js';
import type {
  ListTriggerFiresResponse,
  SimulateTriggersRequest,
  SimulateTriggersResponse,
  TestSendWebhookEndpointRequest,
  TestSendWebhookEndpointResponse,
  TriggerEventDetail,
  TriggerFire,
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
  @state() private liveSupported = false;
  @state() private samples: WebhookEndpointTestSample[] = [];
  @state() private selectedSample = '';
  @state() private eventType = '';
  @state() private eventSubject = '';
  @state() private payloadText = '{}';
  @state() private running = false;
  @state() private rateLimited = false;
  @state() private error: string | null = null;
  @state() private result: SimulateTriggersResponse | null = null;
  @state() private confirmingLive = false;
  @state() private confirmEffects: string[] = [];
  @state() private sendingLive = false;
  @state() private liveEventId = '';
  @state() private liveEvent: TriggerEventDetail | null = null;
  @state() private liveFires: TriggerFire[] = [];
  @state() private livePolling = false;

  private loadSamplesToken = 0;
  private livePollToken = 0;
  private livePollTimer: number | null = null;
  private rateLimitTimer: number | null = null;

  static override styles = [
    keyboardSafeDialogStyles,
    autoResizeTextareaStyles,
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

      .confirm-panel,
      .live-result-panel {
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        padding: 0.75rem 0.875rem;
        background: var(--scion-surface);
        display: flex;
        flex-direction: column;
        gap: 0.5rem;
      }

      .confirm-panel-title,
      .live-result-header {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        font-weight: 600;
        font-size: 0.875rem;
      }

      .confirm-effects-list,
      .live-fires-list {
        margin: 0;
        padding-left: 1.25rem;
        font-size: 0.8125rem;
      }

      .confirm-actions {
        display: flex;
        gap: 0.5rem;
        justify-content: flex-end;
        margin-top: 0.25rem;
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
    this.stopLivePolling();
    if (this.rateLimitTimer !== null) {
      window.clearTimeout(this.rateLimitTimer);
      this.rateLimitTimer = null;
    }
    this.rateLimited = false;
  }

  private stopLivePolling(): void {
    this.livePollToken++;
    if (this.livePollTimer !== null) {
      window.clearTimeout(this.livePollTimer);
      this.livePollTimer = null;
    }
    this.livePolling = false;
  }

  private resetLiveState(resetCapability = true): void {
    this.stopLivePolling();
    if (resetCapability) {
      this.liveSupported = false;
    }
    this.confirmingLive = false;
    this.confirmEffects = [];
    this.sendingLive = false;
    this.liveEventId = '';
    this.liveEvent = null;
    this.liveFires = [];
  }

  private invalidateLiveConfirm(): void {
    if (this.confirmingLive) {
      this.confirmingLive = false;
      this.confirmEffects = [];
    }
  }

  protected override updated(changed: PropertyValues): void {
    if (changed.has('open')) {
      if (this.open) {
        this.error = null;
        this.result = null;
        this.resetLiveState();
        void this.loadSamples();
      } else {
        this.loadSamplesToken++;
        this.loadingSamples = false;
        this.resetLiveState();
      }
    } else if (this.open && (changed.has('sourceId') || changed.has('projectId'))) {
      this.error = null;
      this.result = null;
      this.resetLiveState();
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
      this.liveSupported = Boolean(ep.test?.live);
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
    this.invalidateLiveConfirm();
    const found = this.samples.find((s) => s.name === name);
    if (found) {
      this.applySample(found);
    }
  }

  private parseCurrentPayload(): Record<string, unknown> | null {
    const trimmed = this.payloadText.trim();
    const byteLen = new TextEncoder().encode(trimmed).length;
    if (byteLen > MAX_DRY_RUN_PAYLOAD_BYTES) {
      this.error = `Payload exceeds maximum size of ${MAX_DRY_RUN_PAYLOAD_BYTES} bytes.`;
      return null;
    }
    let parsed: unknown;
    try {
      parsed = JSON.parse(trimmed || '{}');
    } catch {
      this.error = 'Payload must be valid JSON.';
      return null;
    }
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
      this.error = 'Payload must be a JSON object ({ ... }).';
      return null;
    }
    return parsed as Record<string, unknown>;
  }

  private async runPreview(): Promise<SimulateTriggersResponse | null> {
    this.error = null;
    this.result = null;

    const parsed = this.parseCurrentPayload();
    if (!parsed) {
      return null;
    }

    const reqBody: SimulateTriggersRequest = {
      source: {
        kind: this.sourceKind || 'webhook',
        id: this.sourceId,
      },
      payload: parsed,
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
          return null;
        }
        this.error = await extractApiError(res, 'Dry-run preview failed');
        return null;
      }
      const sim = (await res.json()) as SimulateTriggersResponse;
      this.result = sim;
      return sim;
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Dry-run preview failed';
      return null;
    } finally {
      this.running = false;
    }
  }

  private async startLiveSendConfirm(): Promise<void> {
    this.resetLiveState(false);
    const sim = await this.runPreview();
    if (!sim) {
      return;
    }
    const effects: string[] = [];
    for (const c of sim.candidates ?? []) {
      if (c.outcome !== 'matched') continue;
      if (c.actions && c.actions.length > 0) {
        for (const a of c.actions) {
          const desc = a.note ? `${a.note} (${c.trigger.name})` : `${a.type} (${c.trigger.name})`;
          effects.push(desc);
        }
      } else {
        effects.push(`fire trigger ${c.trigger.name}`);
      }
    }
    this.confirmEffects = effects;
    this.confirmingLive = true;
  }

  private async confirmAndSendLive(): Promise<void> {
    if (this.sendingLive) {
      return;
    }
    this.error = null;
    const parsed = this.parseCurrentPayload();
    if (!parsed) {
      return;
    }

    const reqBody: TestSendWebhookEndpointRequest = {
      payload: parsed,
      confirm: true,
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

    this.sendingLive = true;
    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/webhook-endpoints/${encodeURIComponent(this.sourceId)}/test-send`,
        {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(reqBody),
        }
      );
      if (!res.ok) {
        this.error = await extractApiError(res, 'Live test send failed');
        return;
      }
      const accepted = (await res.json()) as TestSendWebhookEndpointResponse;
      this.confirmingLive = false;
      this.liveEventId = accepted.eventId;
      void this.pollLiveResult(accepted.eventId, 0);
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Live test send failed';
    } finally {
      this.sendingLive = false;
    }
  }

  private async pollLiveResult(eventId: string, attempt: number): Promise<void> {
    const token = attempt === 0 ? ++this.livePollToken : this.livePollToken;
    if (!this.open || !this.projectId || !eventId) {
      return;
    }
    this.livePolling = true;
    try {
      const base = `/api/v1/projects/${encodeURIComponent(this.projectId)}`;
      const [evRes, firesRes] = await Promise.all([
        apiFetch(`${base}/trigger-events/${encodeURIComponent(eventId)}`),
        apiFetch(`${base}/trigger-fires?eventId=${encodeURIComponent(eventId)}&limit=50`),
      ]);
      if (token !== this.livePollToken || !this.open) return;
      if (evRes.ok) {
        this.liveEvent = (await evRes.json()) as TriggerEventDetail;
      }
      if (firesRes.ok) {
        const data = (await firesRes.json()) as ListTriggerFiresResponse;
        this.liveFires = Array.isArray(data.fires) ? data.fires : [];
      }
      const settled =
        this.liveEvent &&
        (this.liveEvent.status === 'processed' || this.liveEvent.status === 'failed');
      if (!settled && attempt < 5) {
        this.livePollTimer = window.setTimeout(() => {
          this.livePollTimer = null;
          void this.pollLiveResult(eventId, attempt + 1);
        }, 1000);
        return;
      }
    } catch {
      // Non-fatal; keep whatever state was fetched.
    }
    if (token === this.livePollToken) {
      this.livePolling = false;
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
                this.invalidateLiveConfirm();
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
                this.invalidateLiveConfirm();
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
              this.invalidateLiveConfirm();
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
          ${this.confirmingLive
            ? html`
                <div class="confirm-panel" data-live-confirm-panel>
                  <div class="confirm-panel-title">
                    <sl-icon name="exclamation-triangle"></sl-icon>
                    <span>Confirm live test send</span>
                  </div>
                  <div class="hint">
                    This sends a real signed delivery marked as TEST through the endpoint and
                    executes matching triggers:
                  </div>
                  ${this.confirmEffects.length > 0
                    ? html`
                        <ul class="confirm-effects-list" data-live-confirm-effects>
                          ${this.confirmEffects.map((eff) => html`<li>${eff}</li>`)}
                        </ul>
                      `
                    : html`
                        <div class="hint" data-live-confirm-no-matches>
                          No triggers currently match; the event will still be recorded as a TEST
                          event.
                        </div>
                      `}
                  <div class="confirm-actions">
                    <sl-button
                      size="small"
                      variant="default"
                      data-cancel-live-send
                      ?disabled=${this.sendingLive}
                      @click=${() => {
                        this.invalidateLiveConfirm();
                      }}
                    >
                      Cancel
                    </sl-button>
                    <sl-button
                      size="small"
                      variant="warning"
                      ?loading=${this.sendingLive}
                      ?disabled=${this.sendingLive}
                      data-confirm-live-send
                      @click=${() => this.confirmAndSendLive()}
                    >
                      <sl-icon slot="prefix" name="send"></sl-icon>
                      Confirm &amp; Send
                    </sl-button>
                  </div>
                </div>
              `
            : nothing}
          ${this.liveEventId
            ? html`
                <div class="live-result-panel" role="status" data-live-send-result>
                  <div class="live-result-header">
                    <sl-badge variant="warning">TEST</sl-badge>
                    <span>Live test event queued</span>
                    <code class="mono">${this.liveEventId.slice(0, 8)}</code>
                    ${this.liveEvent
                      ? html`<sl-badge variant="neutral">${this.liveEvent.status}</sl-badge>`
                      : nothing}
                    ${this.livePolling ? html`<sl-spinner></sl-spinner>` : nothing}
                  </div>
                  ${this.liveFires.length > 0
                    ? html`
                        <ul class="live-fires-list" data-live-send-fires>
                          ${this.liveFires.map(
                            (f) => html`
                              <li>
                                <span class="mono">${f.actionType || 'action'}</span> —
                                <strong>${f.status}</strong>
                                ${f.error ? html` (${f.error})` : nothing}
                              </li>
                            `
                          )}
                        </ul>
                      `
                    : this.liveEvent && this.liveEvent.status === 'processed'
                      ? html`<div class="hint">Processed with 0 fires.</div>`
                      : nothing}
                </div>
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
        ${this.liveSupported && this.triggerIds.length === 0
          ? html`
              <sl-button
                slot="footer"
                variant="warning"
                ?loading=${this.running && !this.confirmingLive}
                ?disabled=${this.running ||
                this.sendingLive ||
                this.loadingSamples ||
                this.rateLimited}
                data-send-live-test
                @click=${() => this.startLiveSendConfirm()}
              >
                <sl-icon slot="prefix" name="send"></sl-icon>
                Send Live Test
              </sl-button>
            `
          : nothing}
        <sl-button
          slot="footer"
          variant="primary"
          ?loading=${this.running}
          ?disabled=${this.running || this.sendingLive || this.loadingSamples || this.rateLimited}
          data-run-preview
          @click=${() => {
            this.invalidateLiveConfirm();
            void this.runPreview();
          }}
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
