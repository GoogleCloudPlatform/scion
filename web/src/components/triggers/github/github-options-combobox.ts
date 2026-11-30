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
 * Lazy-loaded combobox for annotated GitHub preset fields (M5.2).
 *
 * Fetches suggestions from `GET /api/v1/projects/{id}/github/options?kind=...`
 * only when `githubTriggersEnabled()` is true, and falls back seamlessly to
 * free text whenever options are unavailable or fail to load.
 *
 * Supports both single-value fields (`multiple = false`, e.g. `command`, `label`)
 * and multi-value list fields (`multiple = true`, e.g. `base_branches`, `labels_any`).
 */

import { LitElement, html, css, nothing, type PropertyValues } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch } from '../../../client/api.js';
import { githubTriggersEnabled } from '../../../utils/feature-flags.js';
import {
  parseGitHubOptionsKind,
  type GitHubOptionsKind,
  type ProjectGitHubOptionsResponse,
} from './types.js';

@customElement('scion-github-options-combobox')
export class ScionGithubOptionsCombobox extends LitElement {
  @property({ type: String })
  projectId = '';

  /** Opaque `options.source` string from preset schema (e.g. `"github.commands_in_use"`). */
  @property({ type: String })
  optionSource = '';

  @property({ type: String })
  label = '';

  @property({ type: String })
  placeholder = '';

  @property({ type: String })
  helpText = '';

  @property({ type: Boolean })
  required = false;

  @property({ type: Boolean })
  disabled = false;

  /** When true, manages a list of string values (`values`) with removable chips. */
  @property({ type: Boolean })
  multiple = false;

  /** Current text value (single mode) or draft input value (multiple mode). */
  @property({ type: String })
  value = '';

  /** Selected values when `multiple` is true. */
  @property({ type: Array })
  values: string[] = [];

  @state() private options: string[] = [];
  @state() private truncated = false;
  @state() private loading = false;
  @state() private unavailable = false;
  @state() private open = false;
  @state() private activeIndex = -1;

  private lastFetchKey = '';
  private fetchSeq = 0;

  static override styles = css`
    :host {
      display: block;
      position: relative;
    }

    .combobox-wrapper {
      position: relative;
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
    }

    .selected-chips {
      display: flex;
      flex-wrap: wrap;
      gap: 0.25rem;
    }

    .chip {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
      font-size: 0.75rem;
      padding: 0.125rem 0.5rem;
      border-radius: var(--scion-radius-full, 9999px);
      background: var(--scion-bg-subtle);
      color: var(--scion-text);
      border: 1px solid var(--scion-border);
    }

    .chip-remove {
      appearance: none;
      border: none;
      background: transparent;
      color: var(--scion-text-muted);
      cursor: pointer;
      padding: 0;
      font-size: 0.875rem;
      line-height: 1;
    }

    .chip-remove:hover {
      color: var(--scion-text);
    }

    .dropdown {
      position: absolute;
      top: 100%;
      left: 0;
      right: 0;
      z-index: 20;
      margin-top: 0.25rem;
      max-height: 12rem;
      overflow-y: auto;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      box-shadow: var(--scion-shadow-md);
      padding: 0.25rem 0;
    }

    .option-btn {
      display: flex;
      align-items: center;
      width: 100%;
      text-align: left;
      appearance: none;
      border: none;
      background: transparent;
      color: var(--scion-text);
      font-size: 0.8125rem;
      font-family: var(--scion-font-mono);
      padding: 0.375rem 0.75rem;
      cursor: pointer;
    }

    .option-btn:hover,
    .option-btn.active {
      background: var(--scion-bg-subtle);
    }

    .hint-text {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    void this.maybeLoadOptions();
  }

  override updated(changed: PropertyValues): void {
    if (changed.has('projectId') || changed.has('optionSource')) {
      void this.maybeLoadOptions();
    }
  }

  private get optionsKind(): GitHubOptionsKind | null {
    return parseGitHubOptionsKind(this.optionSource);
  }

  private async maybeLoadOptions(): Promise<void> {
    // Never issue options requests when the feature flag is off (M5 §8 item 7).
    const kind = githubTriggersEnabled() ? this.optionsKind : null;
    if (!this.projectId || !kind) {
      if (
        this.options.length > 0 ||
        this.truncated ||
        this.unavailable ||
        this.loading ||
        this.lastFetchKey !== ''
      ) {
        this.options = [];
        this.truncated = false;
        this.unavailable = false;
        this.loading = false;
        this.lastFetchKey = '';
      }
      return;
    }

    const key = `${this.projectId}:${kind}`;
    if (key === this.lastFetchKey) {
      return;
    }
    this.lastFetchKey = key;
    const seq = ++this.fetchSeq;
    this.loading = true;
    this.unavailable = false;

    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/github/options?kind=${encodeURIComponent(kind)}`
      );
      if (seq !== this.fetchSeq) return;
      if (!res.ok) {
        this.options = [];
        this.truncated = false;
        this.unavailable = true;
        return;
      }
      const data = (await res.json()) as ProjectGitHubOptionsResponse;
      if (seq !== this.fetchSeq) return;
      if (data.error) {
        this.options = [];
        this.truncated = false;
        this.unavailable = true;
        return;
      }
      this.options = Array.isArray(data.values)
        ? data.values.filter((v): v is string => typeof v === 'string' && v.trim() !== '')
        : [];
      this.truncated = Boolean(data.truncated);
      this.unavailable = false;
    } catch {
      if (seq !== this.fetchSeq) return;
      this.options = [];
      this.truncated = false;
      this.unavailable = true;
    } finally {
      if (seq === this.fetchSeq) {
        this.loading = false;
      }
    }
  }

  private get filteredOptions(): string[] {
    if (this.unavailable || this.options.length === 0) return [];
    const query = this.value.trim().toLowerCase();
    const selectedSet = this.multiple ? new Set(this.values) : null;
    return this.options.filter((opt) => {
      if (selectedSet && selectedSet.has(opt)) return false;
      if (!query) return true;
      return opt.toLowerCase().includes(query);
    });
  }

  private emitSingleValue(next: string): void {
    this.value = next;
    this.dispatchEvent(
      new CustomEvent('sl-input', {
        bubbles: true,
        composed: true,
        detail: { value: next },
      })
    );
  }

  private emitMultiValues(next: string[]): void {
    this.values = next;
    this.dispatchEvent(
      new CustomEvent('values-changed', {
        bubbles: true,
        composed: true,
        detail: { values: next },
      })
    );
  }

  private selectOption(opt: string): void {
    if (this.multiple) {
      if (!this.values.includes(opt)) {
        this.emitMultiValues([...this.values, opt]);
      }
      this.value = '';
    } else {
      this.emitSingleValue(opt);
    }
    this.open = false;
    this.activeIndex = -1;
  }

  /**
   * Commits any non-empty draft text in multiple mode (splitting comma-separated
   * entries and deduplicating against existing `values`). Returns true if any
   * new value was added. Safe to call on blur or before form submission.
   */
  commitPendingDraft(): boolean {
    if (!this.multiple || this.disabled) return false;
    return this.commitFreeTextMulti();
  }

  private commitFreeTextMulti(): boolean {
    const parts = this.value
      .split(',')
      .map((s) => s.trim())
      .filter((s) => s !== '');
    if (parts.length === 0) {
      this.value = '';
      this.open = false;
      this.activeIndex = -1;
      return false;
    }
    const next = [...this.values];
    let changed = false;
    for (const part of parts) {
      if (!next.includes(part)) {
        next.push(part);
        changed = true;
      }
    }
    this.value = '';
    this.open = false;
    this.activeIndex = -1;
    if (changed) {
      this.emitMultiValues(next);
    }
    return changed;
  }

  private removeMultiValue(target: string): void {
    this.emitMultiValues(this.values.filter((v) => v !== target));
  }

  private handleInput(e: Event): void {
    e.stopPropagation();
    const val = (e.target as HTMLInputElement).value;
    if (this.multiple) {
      this.value = val;
    } else {
      this.emitSingleValue(val);
    }
    if (this.options.length > 0 && !this.unavailable) {
      this.open = true;
      this.activeIndex = -1;
    }
  }

  private handleKeyDown(e: KeyboardEvent): void {
    const filtered = this.filteredOptions;
    if (e.key === 'ArrowDown' && filtered.length > 0) {
      e.preventDefault();
      this.open = true;
      this.activeIndex = (this.activeIndex + 1) % filtered.length;
      return;
    }
    if (e.key === 'ArrowUp' && filtered.length > 0) {
      e.preventDefault();
      this.open = true;
      this.activeIndex = this.activeIndex <= 0 ? filtered.length - 1 : this.activeIndex - 1;
      return;
    }
    if (e.key === 'Escape') {
      this.open = false;
      this.activeIndex = -1;
      return;
    }
    if (e.key === 'Enter') {
      if (this.open && this.activeIndex >= 0 && this.activeIndex < filtered.length) {
        e.preventDefault();
        this.selectOption(filtered[this.activeIndex]);
      } else if (this.multiple && this.value.trim() !== '') {
        e.preventDefault();
        this.commitFreeTextMulti();
      }
    }
  }

  override render() {
    const filtered = this.filteredOptions;
    const showDropdown = !this.disabled && !this.unavailable && this.open && filtered.length > 0;

    return html`
      <div class="combobox-wrapper" data-testid="options-combobox">
        ${this.multiple && this.values.length > 0
          ? html`
              <div class="selected-chips" data-testid="combobox-selected-chips">
                ${this.values.map(
                  (v) => html`
                    <span class="chip" data-value=${v}>
                      ${v}
                      ${!this.disabled
                        ? html`
                            <button
                              type="button"
                              class="chip-remove"
                              aria-label="Remove ${v}"
                              @click=${() => this.removeMultiValue(v)}
                            >
                              ×
                            </button>
                          `
                        : nothing}
                    </span>
                  `
                )}
              </div>
            `
          : nothing}

        <sl-input
          label=${this.label}
          size="small"
          placeholder=${this.placeholder}
          help-text=${this.helpText}
          ?required=${this.required}
          ?disabled=${this.disabled}
          .value=${this.value}
          autocomplete="off"
          data-testid="combobox-input"
          @sl-input=${(e: Event) => this.handleInput(e)}
          @sl-focus=${() => {
            if (!this.unavailable && this.options.length > 0) {
              this.open = true;
            }
          }}
          @sl-blur=${() => {
            if (this.multiple && !this.disabled && this.value.trim() !== '') {
              this.commitFreeTextMulti();
              return;
            }
            // Delay closing slightly so mousedown/click on an option fires first.
            setTimeout(() => {
              this.open = false;
              this.activeIndex = -1;
            }, 120);
          }}
          @keydown=${(e: KeyboardEvent) => this.handleKeyDown(e)}
        >
          ${this.loading
            ? html`<sl-spinner slot="suffix" style="font-size: 0.75rem;"></sl-spinner>`
            : !this.unavailable && this.options.length > 0
              ? html`<sl-icon slot="suffix" name="chevron-down"></sl-icon>`
              : nothing}
        </sl-input>

        ${showDropdown
          ? html`
              <div class="dropdown" role="listbox" data-testid="combobox-listbox">
                ${filtered.map(
                  (opt, idx) => html`
                    <button
                      type="button"
                      role="option"
                      class="option-btn ${idx === this.activeIndex ? 'active' : ''}"
                      data-testid="combobox-option"
                      data-value=${opt}
                      @mousedown=${(e: MouseEvent) => {
                        e.preventDefault();
                        this.selectOption(opt);
                      }}
                    >
                      ${opt}
                    </button>
                  `
                )}
              </div>
            `
          : nothing}
        ${this.truncated && !this.unavailable
          ? html`
              <span class="hint-text" data-testid="combobox-truncated-hint">
                Showing first 200 options — type any value.
              </span>
            `
          : nothing}
        ${this.unavailable
          ? html`
              <span class="hint-text" data-testid="combobox-unavailable-hint">
                Suggestions unavailable — enter a value manually.
              </span>
            `
          : nothing}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-github-options-combobox': ScionGithubOptionsCombobox;
  }
}
