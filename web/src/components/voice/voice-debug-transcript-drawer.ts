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
 * Lazy-loaded Private Review Drawer & Two-Step Redacted Local Export
 * (`ptone/scion#12597`).
 *
 * Loaded on demand only when the user opens `Review privately` or
 * `Export selected` on `/voice` while `hub.voice_debug_transcript` is enabled.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import {
  getVoiceDebugTranscriptController,
  type VoiceDebugTranscriptController,
} from '../../client/voice-debug-transcript-controller.js';
import {
  EXPORT_NON_EXPIRY_NOTICE,
  type PlaybackOutcomeField,
  type TaggedTextField,
  type VerifyOutcome,
  type VoiceDebugEntryKind,
  type VoiceDebugTranscriptControllerState,
  type VoiceDebugTranscriptEntry,
  type VoiceDebugTranscriptExportPayload,
  type VoiceDebugTranscriptFieldKey,
} from '../../client/voice-debug-transcript-types.js';
import { formatInstant } from '../../utils/time.js';

interface TurnGroup {
  readonly key: string;
  readonly kind: VoiceDebugEntryKind;
  readonly attempts: readonly VoiceDebugTranscriptEntry[];
}

const REDACTABLE_FIELDS: ReadonlyArray<{
  readonly key: VoiceDebugTranscriptFieldKey;
  readonly label: string;
}> = [
  { key: 'user_input_transcription', label: 'Redact user input transcript' },
  { key: 'translation', label: 'Redact translation' },
  { key: 'intended_speech', label: 'Redact intended wording' },
  { key: 'provider_output_transcript', label: 'Redact provider output transcript' },
  { key: 'browser_playback_status', label: 'Redact browser playback status' },
];

function groupEntriesByTurn(entries: readonly VoiceDebugTranscriptEntry[]): TurnGroup[] {
  const byKey = new Map<string, VoiceDebugTranscriptEntry[]>();
  for (const entry of entries) {
    const existing = byKey.get(entry.turn_group_key);
    if (existing) {
      existing.push(entry);
    } else {
      byKey.set(entry.turn_group_key, [entry]);
    }
  }
  const groups: TurnGroup[] = [];
  for (const [key, list] of byKey.entries()) {
    list.sort((a, b) => a.attempt_seq - b.attempt_seq);
    groups.push({ key, kind: list[0].entry_kind, attempts: list });
  }
  return groups;
}

function formatEntryKind(kind: VoiceDebugEntryKind, index: number): string {
  switch (kind) {
    case 'ordinary_turn':
      return `Turn ${index + 1}`;
    case 'direct_clarification':
      return `Clarification (Turn ${index + 1})`;
    case 'recall_turn':
      return `Recall (Turn ${index + 1})`;
    case 'delayed_reply':
      return `Delayed reply (Turn ${index + 1})`;
    case 'catchup_offer':
      return `Catch-up offer (Turn ${index + 1})`;
    case 'remainder_offer':
      return `Remainder offer (Turn ${index + 1})`;
    case 'play_retry':
      return `Play retry (Turn ${index + 1})`;
    case 'reconnect_resume':
      return `Reconnect resume (Turn ${index + 1})`;
  }
}

function formatReason(reason: string | null | undefined): string {
  if (!reason) return '';
  return reason.replace(/_/g, ' ');
}

function formatTaggedStatusBadge(field: TaggedTextField): string {
  const reason = formatReason(field.reason);
  switch (field.status) {
    case 'ok':
      return 'OK';
    case 'partial':
      return reason ? `Partial — ${reason}` : 'Partial';
    case 'empty':
      return reason ? `Empty — ${reason}` : 'Empty';
    case 'skipped':
      return reason ? `Skipped — ${reason}` : 'Skipped';
    case 'unavailable':
      return reason ? `Unavailable — ${reason}` : 'Unavailable';
  }
}

function formatVerifyOutcome(outcome: VerifyOutcome | null | undefined): string | null {
  switch (outcome) {
    case 'ok':
      return 'Verified';
    case 'transcript_mismatch':
      return 'Mismatch — audio withheld';
    case 'transcript_missing':
      return 'Transcript missing';
    case 'transcript_partial':
      return 'Transcript partial';
    case 'transcript_dense':
      return 'Transcript dense';
    case 'skipped':
      return 'Verification skipped';
    case 'unavailable':
      return 'Verification unavailable';
    default:
      return null;
  }
}

function formatPlaybackBadge(field: PlaybackOutcomeField): string {
  const reason = formatReason(field.reason);
  switch (field.status) {
    case 'ok':
      return 'Started';
    case 'partial':
      return reason ? `Partial — ${reason}` : 'Partial';
    case 'interrupted':
      return reason ? `Interrupted — ${reason}` : 'Interrupted';
    case 'failed':
      return reason ? `Failed — ${reason}` : 'Failed';
    case 'skipped':
      return reason ? `Skipped — ${reason}` : 'Skipped';
    case 'empty':
      return 'Empty';
    case 'unavailable':
      return reason ? `Unavailable — ${reason}` : 'Unavailable';
  }
}

function formatIntendedSource(source: string | null | undefined): string | null {
  switch (source) {
    case 'synthesis_input':
      return 'Synthesis input';
    case 'caption_only':
      return 'Caption only';
    case 'non_verbal_cue':
      return 'Non-verbal cue';
    default:
      return null;
  }
}

function sanitizeShortId(id: string | null | undefined): string {
  const cleaned = (id ?? 'session').replace(/[^a-zA-Z0-9_-]/g, '').slice(0, 16);
  return cleaned || 'session';
}

@customElement('scion-voice-debug-transcript-drawer')
export class ScionVoiceDebugTranscriptDrawer extends LitElement {
  @property({ type: Boolean })
  open = false;

  @property({ type: String })
  mode: 'review' | 'export' = 'review';

  @property({ attribute: false })
  debugController: VoiceDebugTranscriptController | null = null;

  @state() private debugState: VoiceDebugTranscriptControllerState =
    getVoiceDebugTranscriptController().getState();
  @state() private selectedEntryIds = new Set<string>();
  @state() private redactFields = new Set<VoiceDebugTranscriptFieldKey>();
  @state() private previewPayload: VoiceDebugTranscriptExportPayload | null = null;
  @state() private exportSuccessMessage: string | null = null;

  private unsubscribe: (() => void) | null = null;

  static override styles = css`
    :host {
      display: block;
    }

    sl-drawer::part(panel) {
      width: min(44rem, 100vw);
      max-width: 100vw;
      background: var(--scion-surface);
      color: var(--scion-text);
    }

    .drawer-body {
      display: flex;
      flex-direction: column;
      gap: 1rem;
      min-width: 0;
    }

    .header-notice {
      padding: 0.75rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      line-height: 1.5;
      overflow-wrap: anywhere;
    }

    .alert-box {
      padding: 0.75rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-error-border);
      background: var(--scion-error-bg);
      color: var(--scion-error-text);
      font-size: 0.875rem;
      overflow-wrap: anywhere;
    }

    .success-box {
      padding: 0.75rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-success-500);
      background: var(--scion-bg-subtle);
      color: var(--scion-success-600);
      font-size: 0.875rem;
      overflow-wrap: anywhere;
    }

    .cleared-state {
      padding: 1rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      font-size: 0.875rem;
      color: var(--scion-text);
    }

    .toolbar-row {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
    }

    .action-button {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      gap: 0.375rem;
      min-height: 44px;
      min-width: 44px;
      padding: 0.5rem 0.875rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-size: 0.875rem;
      font-weight: 500;
      cursor: pointer;
      max-width: 100%;
    }

    .action-button:disabled {
      opacity: 0.5;
      cursor: not-allowed;
    }

    .action-button.primary {
      background: var(--scion-primary);
      border-color: var(--scion-primary);
      color: var(--scion-surface);
    }

    .redaction-box {
      padding: 0.75rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
    }

    .redaction-title {
      font-size: 0.8125rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0;
    }

    .checkbox-label {
      display: inline-flex;
      align-items: center;
      gap: 0.5rem;
      min-height: 44px;
      font-size: 0.875rem;
      color: var(--scion-text);
      cursor: pointer;
    }

    .checkbox-label input[type='checkbox'] {
      width: 1.125rem;
      height: 1.125rem;
      flex-shrink: 0;
    }

    .turn-list {
      list-style: none;
      margin: 0;
      padding: 0;
      display: flex;
      flex-direction: column;
      gap: 0.875rem;
    }

    .turn-card {
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-bg-subtle);
      padding: 0.875rem;
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
      min-width: 0;
    }

    .turn-header {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      font-size: 0.875rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .attempt-card {
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-surface);
      padding: 0.75rem;
      display: flex;
      flex-direction: column;
      gap: 0.625rem;
      min-width: 0;
    }

    .attempt-header {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .ref-row {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.375rem;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .ref-pill {
      padding: 0.125rem 0.5rem;
      border-radius: var(--scion-radius-full);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      font-family: monospace;
      overflow-wrap: anywhere;
    }

    .field-list {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      margin: 0;
      padding: 0;
      list-style: none;
    }

    .field-row {
      padding: 0.5rem 0.625rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg-subtle);
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
      min-width: 0;
    }

    .field-head {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.375rem;
      font-size: 0.75rem;
      font-weight: 600;
      color: var(--scion-text-muted);
    }

    .badge-row {
      display: inline-flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.25rem;
    }

    .status-badge {
      display: inline-flex;
      align-items: center;
      padding: 0.125rem 0.5rem;
      border-radius: var(--scion-radius-full);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-size: 0.6875rem;
      font-weight: 600;
    }

    .status-badge[data-tone='ok'] {
      border-color: var(--scion-success-500);
      color: var(--scion-success-600);
    }

    .status-badge[data-tone='warn'] {
      border-color: var(--scion-warning-500);
      color: var(--scion-warning-600);
    }

    .status-badge[data-tone='danger'] {
      border-color: var(--scion-danger-500);
      color: var(--scion-danger-600);
    }

    .field-text {
      margin: 0;
      font-size: 0.875rem;
      color: var(--scion-text);
      overflow-wrap: anywhere;
      white-space: pre-wrap;
    }

    .playback-grid {
      display: flex;
      flex-wrap: wrap;
      gap: 0.5rem;
      font-size: 0.8125rem;
    }

    .preview-card {
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-bg-subtle);
      padding: 0.875rem;
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
      min-width: 0;
    }

    .preview-warning {
      padding: 0.625rem 0.75rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-warning-500);
      background: var(--scion-surface);
      color: var(--scion-warning-600);
      font-size: 0.8125rem;
      font-weight: 600;
      overflow-wrap: anywhere;
    }

    .preview-json {
      margin: 0;
      padding: 0.75rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-size: 0.75rem;
      overflow-x: auto;
      max-height: 18rem;
      white-space: pre-wrap;
      overflow-wrap: anywhere;
    }

    @media (prefers-reduced-motion: reduce) {
      * {
        transition: none !important;
        animation: none !important;
      }
    }
  `;

  private controller(): VoiceDebugTranscriptController {
    return this.debugController ?? getVoiceDebugTranscriptController();
  }

  override connectedCallback(): void {
    super.connectedCallback();
    this.unsubscribe = this.controller().subscribe((next) => {
      this.debugState = next;
      if (next.clearedReason || next.entries.length === 0) {
        this.selectedEntryIds = new Set<string>();
        this.previewPayload = null;
      }
    });
  }

  override disconnectedCallback(): void {
    this.unsubscribe?.();
    this.unsubscribe = null;
    super.disconnectedCallback();
  }

  override updated(changed: Map<string, unknown>): void {
    if (changed.has('open') && this.open) {
      // Every fresh open starts with 0 entries selected and no stale preview.
      this.selectedEntryIds = new Set<string>();
      this.previewPayload = null;
      this.exportSuccessMessage = null;
    }
  }

  private emitClose(): void {
    this.selectedEntryIds = new Set<string>();
    this.previewPayload = null;
    this.exportSuccessMessage = null;
    this.dispatchEvent(new CustomEvent('drawer-close', { bubbles: true, composed: true }));
  }

  private handleDrawerHide(e: Event): void {
    if (e.composedPath()[0] !== e.currentTarget) return;
    this.emitClose();
  }

  private toggleEntrySelection(entryId: string, checked: boolean): void {
    const next = new Set(this.selectedEntryIds);
    if (checked) next.add(entryId);
    else next.delete(entryId);
    this.selectedEntryIds = next;
    this.previewPayload = null;
    this.exportSuccessMessage = null;
  }

  private toggleRedactField(field: VoiceDebugTranscriptFieldKey, checked: boolean): void {
    const next = new Set(this.redactFields);
    if (checked) next.add(field);
    else next.delete(field);
    this.redactFields = next;
    if (this.previewPayload) {
      this.previewPayload = this.controller().buildRedactedPreview(
        this.selectedEntryIds,
        this.redactFields
      );
    }
  }

  private handleOpenPreview(): void {
    if (this.selectedEntryIds.size === 0) return;
    this.exportSuccessMessage = null;
    this.controller().clearError();
    this.previewPayload = this.controller().buildRedactedPreview(
      this.selectedEntryIds,
      this.redactFields
    );
  }

  private handleCancelPreview(): void {
    this.previewPayload = null;
  }

  private async handleConfirmExport(): Promise<void> {
    if (this.selectedEntryIds.size === 0) return;
    const ids = Array.from(this.selectedEntryIds);
    const redact = Array.from(this.redactFields);
    const confirmed = await this.controller().confirmExport(ids, redact);
    if (!confirmed) {
      // Server refused (expired / deleted / access changed): clear preview and export nothing.
      this.previewPayload = null;
      this.selectedEntryIds = new Set<string>();
      return;
    }

    this.triggerLocalJsonDownload(confirmed);
    this.previewPayload = null;
    this.exportSuccessMessage = `Exported ${confirmed.entries.length} selected ${confirmed.entries.length === 1 ? 'entry' : 'entries'} locally.`;
    this.dispatchEvent(new CustomEvent('export-confirmed', { bubbles: true, composed: true }));
  }

  private triggerLocalJsonDownload(payload: VoiceDebugTranscriptExportPayload): void {
    const json = JSON.stringify(payload, null, 2);
    try {
      const blob = new Blob([json], { type: 'application/json' });
      const url = URL.createObjectURL(blob);
      const a = document.createElement('a');
      a.href = url;
      a.download = `voice-debug-transcript-${sanitizeShortId(this.debugState.status.log_session_id)}.json`;
      document.body.appendChild(a);
      a.click();
      a.remove();
      setTimeout(() => URL.revokeObjectURL(url), 1000);
    } catch {
      // Fallback: ignore download API issues in non-DOM test environments
    }
  }

  private statusTone(status: string): 'ok' | 'warn' | 'danger' | 'neutral' {
    if (status === 'ok') return 'ok';
    if (status === 'partial' || status === 'interrupted') return 'warn';
    if (status === 'failed') return 'danger';
    return 'neutral';
  }

  private renderAttempt(entry: VoiceDebugTranscriptEntry, isExportMode: boolean): TemplateResult {
    const verifyLabel = formatVerifyOutcome(entry.provider_output_transcript.verify_outcome);
    const verifyTone =
      entry.provider_output_transcript.verify_outcome === 'transcript_mismatch'
        ? 'danger'
        : entry.provider_output_transcript.verify_outcome === 'ok'
          ? 'ok'
          : 'warn';
    const intendedSource = formatIntendedSource(entry.intended_speech.source);
    const refs = [entry.conn_ref, entry.turn_ref, entry.reply_ref, entry.play_ref].filter(
      (r): r is string => Boolean(r)
    );
    const checked = this.selectedEntryIds.has(entry.entry_id);

    return html`
      <div class="attempt-card" data-debug-entry=${entry.entry_id}>
        <div class="attempt-header">
          <div>
            ${isExportMode
              ? html`
                  <label class="checkbox-label">
                    <input
                      type="checkbox"
                      data-select-entry=${entry.entry_id}
                      .checked=${checked}
                      @change=${(e: Event) =>
                        this.toggleEntrySelection(
                          entry.entry_id,
                          (e.target as HTMLInputElement).checked
                        )}
                    />
                    <span>Attempt ${entry.attempt_seq}</span>
                  </label>
                `
              : html`<strong>Attempt ${entry.attempt_seq}</strong>`}
          </div>
          <span>${formatInstant(entry.created_at, 'time')}</span>
        </div>

        ${refs.length > 0
          ? html`
              <div class="ref-row" data-debug-refs>
                ${refs.map((r) => html`<span class="ref-pill">${r}</span>`)}
                <span>Support references alone grant no access.</span>
              </div>
            `
          : nothing}

        <ul class="field-list">
          <li class="field-row" data-field="user_input_transcription">
            <div class="field-head">
              <span>1. User input transcript</span>
              <span
                class="status-badge"
                data-tone=${this.statusTone(entry.user_input_transcription.status)}
              >
                ${formatTaggedStatusBadge(entry.user_input_transcription)}
              </span>
            </div>
            ${entry.user_input_transcription.text
              ? html`<p class="field-text">${entry.user_input_transcription.text}</p>`
              : nothing}
          </li>

          <li class="field-row" data-field="translation">
            <div class="field-head">
              <span>2. Translation</span>
              <span class="status-badge" data-tone=${this.statusTone(entry.translation.status)}>
                ${formatTaggedStatusBadge(entry.translation)}
              </span>
            </div>
            ${entry.translation.text
              ? html`<p class="field-text">${entry.translation.text}</p>`
              : nothing}
          </li>

          <li class="field-row" data-field="intended_speech">
            <div class="field-head">
              <span>3. Intended wording (sent for speech)</span>
              <span class="badge-row">
                ${intendedSource
                  ? html`<span class="status-badge">${intendedSource}</span>`
                  : nothing}
                <span
                  class="status-badge"
                  data-tone=${this.statusTone(entry.intended_speech.status)}
                >
                  ${formatTaggedStatusBadge(entry.intended_speech)}
                </span>
              </span>
            </div>
            ${entry.intended_speech.text
              ? html`<p class="field-text">${entry.intended_speech.text}</p>`
              : nothing}
          </li>

          <li class="field-row" data-field="provider_output_transcript">
            <div class="field-head">
              <span>4. Provider output transcript (what provider generated)</span>
              <span class="badge-row">
                ${verifyLabel
                  ? html`<span class="status-badge" data-tone=${verifyTone}>${verifyLabel}</span>`
                  : nothing}
                ${entry.provider_output_transcript.invariant_override === 'overridden'
                  ? html`<span class="status-badge" data-tone="warn">Invariant overridden</span>`
                  : nothing}
                <span
                  class="status-badge"
                  data-tone=${this.statusTone(entry.provider_output_transcript.status)}
                >
                  ${formatTaggedStatusBadge(entry.provider_output_transcript)}
                </span>
              </span>
            </div>
            ${entry.provider_output_transcript.text
              ? html`<p class="field-text">${entry.provider_output_transcript.text}</p>`
              : nothing}
          </li>

          <li class="field-row" data-field="browser_playback_status">
            <div class="field-head">
              <span>5. Browser playback status</span>
            </div>
            <div class="playback-grid">
              <span
                class="status-badge"
                data-cue-playback
                data-tone=${this.statusTone(entry.browser_playback_status.cue_playback.status)}
              >
                Cue: ${formatPlaybackBadge(entry.browser_playback_status.cue_playback)}
              </span>
              <span
                class="status-badge"
                data-speech-playback
                data-tone=${this.statusTone(entry.browser_playback_status.speech_playback.status)}
              >
                Spoken reply: ${formatPlaybackBadge(entry.browser_playback_status.speech_playback)}
              </span>
            </div>
          </li>
        </ul>
      </div>
    `;
  }

  private renderExportPreview(preview: VoiceDebugTranscriptExportPayload): TemplateResult {
    const { exporting } = this.debugState;
    return html`
      <div class="preview-card" data-export-preview>
        <strong>Export preview (${preview.entries.length} selected)</strong>
        <p class="field-text">
          <strong>Recipient:</strong> Local download / clipboard — you choose who receives it.
        </p>
        <div class="preview-warning" data-export-non-expiry-notice>${EXPORT_NON_EXPIRY_NOTICE}</div>
        <pre class="preview-json" data-export-preview-json>${JSON.stringify(preview, null, 2)}</pre>
        <div class="toolbar-row">
          <button
            type="button"
            class="action-button"
            data-export-back
            @click=${this.handleCancelPreview}
          >
            Back
          </button>
          <div class="toolbar-row">
            <button
              type="button"
              class="action-button"
              data-export-cancel
              @click=${this.handleCancelPreview}
            >
              Cancel
            </button>
            <button
              type="button"
              class="action-button primary"
              data-export-confirm
              ?disabled=${exporting}
              @click=${() => void this.handleConfirmExport()}
            >
              ${exporting ? 'Exporting…' : 'Export selected'}
            </button>
          </div>
        </div>
      </div>
    `;
  }

  override render(): TemplateResult {
    const { status, entries, loadingEntries, clearedReason, error } = this.debugState;
    const isExportMode = this.mode === 'export';
    const groups = groupEntriesByTurn(entries);
    const expiryLabel = status.expires_at
      ? formatInstant(status.expires_at, 'datetime')
      : (status.retention_window_label ?? 'policy-configured expiry');

    return html`
      <sl-drawer
        label="Private debug transcript"
        data-debug-review-drawer
        ?open=${this.open}
        @sl-hide=${this.handleDrawerHide}
      >
        <div class="drawer-body">
          <div class="header-notice">
            Private to you · Expires at ${expiryLabel} · Note: playback started cannot confirm what
            was heard. Support references alone grant no access.
          </div>

          ${error
            ? html`<div class="alert-box" role="alert" data-drawer-error>${error}</div>`
            : nothing}
          ${this.exportSuccessMessage
            ? html`<div class="success-box" role="status" data-export-success>
                ${this.exportSuccessMessage}
              </div>`
            : nothing}
          ${clearedReason
            ? html`
                <div class="cleared-state" data-drawer-cleared=${clearedReason}>
                  This transcript log has expired or been deleted.
                </div>
              `
            : loadingEntries && entries.length === 0
              ? html`<p class="field-text" role="status">Loading debug transcript entries…</p>`
              : entries.length === 0
                ? html`<p class="field-text">
                    No captured turns yet for this debug transcript log.
                  </p>`
                : this.previewPayload
                  ? this.renderExportPreview(this.previewPayload)
                  : html`
                      <div class="toolbar-row">
                        <div class="toolbar-row">
                          <button
                            type="button"
                            class="action-button"
                            data-switch-mode-review
                            ?disabled=${!isExportMode}
                            @click=${() => {
                              this.mode = 'review';
                            }}
                          >
                            Review privately
                          </button>
                          <button
                            type="button"
                            class="action-button"
                            data-switch-mode-export
                            ?disabled=${isExportMode}
                            @click=${() => {
                              this.mode = 'export';
                            }}
                          >
                            Export selected
                          </button>
                        </div>

                        ${isExportMode
                          ? html`
                              <button
                                type="button"
                                class="action-button primary"
                                data-preview-export
                                ?disabled=${this.selectedEntryIds.size === 0}
                                @click=${this.handleOpenPreview}
                              >
                                Preview export (${this.selectedEntryIds.size})
                              </button>
                            `
                          : nothing}
                      </div>

                      ${isExportMode
                        ? html`
                            <div class="redaction-box" data-redaction-controls>
                              <p class="redaction-title">
                                Select entries below (0 selected by default) and optionally redact
                                fields before previewing:
                              </p>
                              ${REDACTABLE_FIELDS.map(
                                (f) => html`
                                  <label class="checkbox-label">
                                    <input
                                      type="checkbox"
                                      data-redact-field=${f.key}
                                      .checked=${this.redactFields.has(f.key)}
                                      @change=${(e: Event) =>
                                        this.toggleRedactField(
                                          f.key,
                                          (e.target as HTMLInputElement).checked
                                        )}
                                    />
                                    <span>${f.label}</span>
                                  </label>
                                `
                              )}
                            </div>
                          `
                        : nothing}

                      <ul class="turn-list" data-debug-turn-list>
                        ${groups.map(
                          (group, idx) => html`
                            <li class="turn-card" data-turn-group=${group.key}>
                              <div class="turn-header">
                                <span>${formatEntryKind(group.kind, idx)}</span>
                                <span>${group.attempts.length} attempt(s)</span>
                              </div>
                              ${group.attempts.map((attempt) =>
                                this.renderAttempt(attempt, isExportMode)
                              )}
                            </li>
                          `
                        )}
                      </ul>
                    `}
        </div>
      </sl-drawer>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-voice-debug-transcript-drawer': ScionVoiceDebugTranscriptDrawer;
  }
}
