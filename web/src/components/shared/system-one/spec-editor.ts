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
 * Shared consumer-neutral System One spec JSON editor (`<scion-system-one-spec-editor>`).
 *
 * Contract (J16-1 / `j16-system-one-rows-brief.md` §2):
 * - **Props:**
 *   - `.value: string` — raw System One spec JSON string.
 *   - `.errors?: SystemOneSpecError` — `{ path?, line?, column?, message }` server validation error.
 *   - `.readonly: boolean` — disables editing while preserving read-only display.
 *   - `.maxBytes: number` — optional UTF-8 byte cap (default `16384`). Hosts should set this
 *     to their own backend limit: **Triggers** sets `4096` (`triggerrule.MaxMatchRuleBytes`);
 *     **Message Policies** uses `16384` (`messagepolicy.MaxSystemOneRuleBytes`).
 *   - `.placeholder: string` — optional neutral JSON placeholder text.
 * - **Events:**
 *   - `value-changed` (`CustomEvent<{ value: string }>`, `bubbles: true, composed: true`)
 *     emitted on every user input change.
 * - **Validation & Network:**
 *   - Makes **zero** network calls on render, edit, or validation.
 *   - Client checks only that non-empty input is a valid JSON object within `maxBytes`,
 *     with inline parse feedback. No System One schema duplication in the browser.
 *   - Server validation remains authoritative.
 * - **Host error-mapping note:**
 *   - Each host maps its own API error shape into `.errors`:
 *     - **Triggers** returns `400 invalid_rule { index, line?, column?, message }` (no `path`).
 *     - **Message Policies** returns `400 invalid_rule { field, path?, line?, column?, category? }`.
 *   - This component renders whichever of `path`, `line`/`column`, and `message` are supplied.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property } from 'lit/decorators.js';

/**
 * Default maximum spec payload size in UTF-8 bytes (16 KiB).
 * Hosts with tighter per-element limits (e.g. Triggers: 4096 bytes) pass `.maxBytes`.
 */
export const DEFAULT_MAX_SPEC_BYTES = 16 * 1024;

/** Neutral default placeholder with no consumer-specific input paths. */
export const DEFAULT_SPEC_PLACEHOLDER = '{"spec":{"version":1,"questions":[...]}}';

/** Host-mapped server validation error rendered by `<scion-system-one-spec-editor>`. */
export interface SystemOneSpecError {
  path?: string | undefined;
  line?: number | undefined;
  column?: number | undefined;
  message: string;
}

export type SpecParseStatus =
  | { readonly kind: 'empty'; readonly bytes: 0 }
  | { readonly kind: 'ok'; readonly bytes: number }
  | {
      readonly kind: 'too_large';
      readonly bytes: number;
      readonly maxBytes: number;
      readonly message: string;
    }
  | { readonly kind: 'parse_error'; readonly bytes: number; readonly message: string }
  | { readonly kind: 'not_object'; readonly bytes: number; readonly message: string };

const utf8Encoder = new TextEncoder();

/**
 * Pure client-side check: verifies non-empty input is a JSON object within `maxBytes`.
 * Performs no System One schema validation (server is authoritative).
 */
export function checkSpecJson(
  raw: string,
  maxBytes: number = DEFAULT_MAX_SPEC_BYTES
): SpecParseStatus {
  const bytes = utf8Encoder.encode(raw).length;
  const trimmed = raw.trim();
  if (trimmed.length === 0) {
    return { kind: 'empty', bytes: 0 };
  }
  if (bytes > maxBytes) {
    return {
      kind: 'too_large',
      bytes,
      maxBytes,
      message: `Spec JSON is ${bytes} bytes, exceeding the ${maxBytes}-byte limit.`,
    };
  }
  let parsed: unknown;
  try {
    parsed = JSON.parse(trimmed);
  } catch (err) {
    const detail = err instanceof Error ? err.message : 'Invalid JSON syntax';
    return {
      kind: 'parse_error',
      bytes,
      message: `Invalid JSON: ${detail}`,
    };
  }
  if (parsed === null || typeof parsed !== 'object' || Array.isArray(parsed)) {
    return {
      kind: 'not_object',
      bytes,
      message: 'Spec must be a JSON object ({...}).',
    };
  }
  return { kind: 'ok', bytes };
}

/**
 * Shared styled monospace multiline `<textarea>` rules used by both
 * `<scion-system-one-spec-editor>` and message-policy CEL step editors (Item D).
 */
export const specTextareaStyles = css`
  .spec-textarea {
    width: 100%;
    box-sizing: border-box;
    min-height: 7rem;
    padding: 0.5rem 0.625rem;
    font-family: var(--scion-font-mono);
    font-size: 0.8125rem;
    line-height: 1.45;
    color: var(--scion-text);
    background: var(--scion-surface);
    border: 1px solid var(--scion-border);
    border-radius: var(--scion-radius-sm);
    resize: vertical;
  }

  .spec-textarea:focus {
    outline: 2px solid var(--scion-border-active);
    outline-offset: 1px;
  }

  .spec-textarea[readonly] {
    background: var(--scion-bg-subtle);
    color: var(--scion-text-secondary);
  }

  .spec-textarea.has-error {
    border-color: var(--sl-color-danger-500);
  }
`;

@customElement('scion-system-one-spec-editor')
export class ScionSystemOneSpecEditor extends LitElement {
  /** Raw System One spec JSON string. */
  @property({ type: String })
  value = '';

  /** Host-mapped server validation error (`{ path?, line?, column?, message }`). */
  @property({ type: Object })
  errors?: SystemOneSpecError | undefined;

  /** Read-only display mode (disables editing). */
  @property({ type: Boolean })
  readonly = false;

  /** Maximum allowed UTF-8 byte length for client-side size check (Triggers sets 4096). */
  @property({ type: Number })
  maxBytes = DEFAULT_MAX_SPEC_BYTES;

  /** Optional neutral placeholder text for the JSON textarea. */
  @property({ type: String })
  placeholder = DEFAULT_SPEC_PLACEHOLDER;

  static override styles = [
    specTextareaStyles,
    css`
      :host {
        display: block;
      }

      .editor-wrap {
        display: flex;
        flex-direction: column;
        gap: 0.375rem;
      }

      .editor-label {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.5rem;
        font-size: 0.75rem;
        font-weight: 600;
        color: var(--scion-text-secondary);
      }

      .byte-count {
        font-family: var(--scion-font-mono);
        font-weight: 500;
        color: var(--scion-text-muted);
      }

      .status-line {
        display: flex;
        align-items: center;
        gap: 0.375rem;
        font-size: 0.75rem;
        color: var(--scion-text-muted);
      }

      .status-line.status-ok {
        color: var(--scion-success-text);
      }

      .error-box {
        display: flex;
        align-items: flex-start;
        gap: 0.375rem;
        font-size: 0.75rem;
        color: var(--sl-color-danger-700);
        background: var(--sl-color-danger-50);
        border: 1px solid var(--sl-color-danger-200);
        border-radius: var(--scion-radius-sm);
        padding: 0.375rem 0.5rem;
        white-space: pre-wrap;
        word-break: break-word;
      }

      .error-loc {
        font-family: var(--scion-font-mono);
        font-weight: 600;
        flex-shrink: 0;
      }
    `,
  ];

  private handleInput(e: Event): void {
    if (this.readonly) return;
    const nextValue = (e.target as HTMLTextAreaElement).value;
    this.value = nextValue;
    this.dispatchEvent(
      new CustomEvent<{ value: string }>('value-changed', {
        detail: { value: nextValue },
        bubbles: true,
        composed: true,
      })
    );
  }

  private renderClientFeedback(status: SpecParseStatus): TemplateResult {
    switch (status.kind) {
      case 'empty':
        return html`
          <div
            id="spec-client-feedback"
            class="status-line"
            role="status"
            aria-live="polite"
            data-spec-parse-status="empty"
          >
            <sl-icon name="info-circle"></sl-icon>
            <span>Enter a System One spec JSON object. Validated on save by the server.</span>
          </div>
        `;
      case 'ok':
        return html`
          <div
            id="spec-client-feedback"
            class="status-line status-ok"
            role="status"
            aria-live="polite"
            data-spec-parse-status="ok"
          >
            <sl-icon name="check-circle"></sl-icon>
            <span>Valid JSON object (${status.bytes} bytes). Server validates schema on save.</span>
          </div>
        `;
      case 'parse_error':
      case 'not_object':
      case 'too_large':
        return html`
          <div
            id="spec-client-feedback"
            class="error-box"
            role="status"
            aria-live="polite"
            data-spec-parse-status=${status.kind}
            data-spec-client-error
          >
            <sl-icon name="exclamation-triangle"></sl-icon>
            <span>${status.message}</span>
          </div>
        `;
    }
  }

  private renderServerError(): TemplateResult | typeof nothing {
    const err = this.errors;
    if (!err || !err.message) return nothing;

    const hasPos = typeof err.line === 'number';
    const posText = hasPos
      ? `${err.line}${typeof err.column === 'number' ? `:${err.column}` : ''}`
      : '';

    return html`
      <div id="spec-server-error" class="error-box" role="alert" data-spec-server-error>
        <sl-icon name="exclamation-triangle"></sl-icon>
        <div>
          ${err.path
            ? html`<span class="error-loc" data-spec-error-path>${err.path}</span> `
            : nothing}
          ${posText
            ? html`<span class="error-loc" data-spec-error-pos>${posText}</span> `
            : nothing}
          <span data-spec-error-message>${err.message}</span>
        </div>
      </div>
    `;
  }

  override render(): TemplateResult {
    const status = checkSpecJson(this.value ?? '', this.maxBytes);
    const hasClientError =
      status.kind === 'parse_error' || status.kind === 'not_object' || status.kind === 'too_large';
    const hasServerError = Boolean(this.errors?.message);
    const hasError = hasClientError || hasServerError;
    const describedBy = hasServerError
      ? 'spec-client-feedback spec-server-error'
      : 'spec-client-feedback';

    return html`
      <div class="editor-wrap" data-system-one-spec-editor>
        <div class="editor-label">
          <span>System One spec (JSON)</span>
          <span class="byte-count" data-spec-byte-count>${status.bytes} / ${this.maxBytes} B</span>
        </div>
        <textarea
          class="spec-textarea ${hasError ? 'has-error' : ''}"
          aria-label="System One spec JSON"
          aria-invalid=${hasError ? 'true' : 'false'}
          aria-describedby=${describedBy}
          spellcheck="false"
          ?readonly=${this.readonly}
          placeholder=${this.placeholder}
          .value=${this.value ?? ''}
          data-spec-textarea
          @input=${(e: Event): void => this.handleInput(e)}
        ></textarea>
        ${this.renderClientFeedback(status)} ${this.renderServerError()}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-system-one-spec-editor': ScionSystemOneSpecEditor;
  }
}
