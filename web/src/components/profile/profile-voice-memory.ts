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
 * Profile -> Voice -> Memory lazy tab (`<scion-profile-voice-memory>`, ptone/scion#12551).
 *
 * Manages user-confirmed personal Voice Mode memories (aliases, preferences,
 * facts): list, pause/resume, add, edit with optimistic concurrency conflict
 * resolution, forget, clear all, 20-entry limit replacement, deep-link
 * highlighting, and debounced cross-tab SSE sync via `user.<id>.voice.memory`.
 *
 * Never starts microphone capture. All interactive controls use native
 * `<button>`/`<a>`/`<input>` elements for full accessibility-tree exposure.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { apiFetch } from '../../client/api.js';
import { stateManager } from '../../client/state.js';
import {
  clearVoiceMemory,
  createVoiceMemory,
  deleteVoiceMemory,
  isVoiceMemoryApiError,
  listVoiceMemory,
  setVoiceMemoryPaused,
  updateVoiceMemory,
  type CreateVoiceMemoryInput,
  type VoiceMemoryEntry,
  type VoiceMemoryKind,
  type VoiceMemoryScope,
} from '../../client/voice-memory-api.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../shared/dialog-keyboard.js';
import { formatInstant } from '../../utils/time.js';

type ExpiryMode = 'never' | '30d' | '90d' | 'custom';

interface ProjectOption {
  readonly id: string;
  readonly name: string;
}

interface EditorDraft {
  kind: VoiceMemoryKind;
  key: string;
  value: string;
  displayText: string;
  scope: VoiceMemoryScope;
  projectId: string;
  pinned: boolean;
  expiryMode: ExpiryMode;
  customExpiryDate: string;
}

export interface VoiceMemoryCountDetail {
  readonly count: number;
  readonly limit: number;
  readonly paused: boolean;
}

const DEFAULT_MEMORY_LIMIT = 20;
const SSE_REFETCH_DEBOUNCE_MS = 150;

function formatScopeLabel(
  entry: Pick<VoiceMemoryEntry, 'scope' | 'project_label' | 'scope_label' | 'access_status'>
): string {
  if (entry.scope === 'global') return 'Global';
  if (entry.access_status === 'inaccessible') return 'Unavailable project';
  const label = entry.project_label || entry.scope_label;
  return label ? `Project · ${label}` : 'Project';
}

function formatEntryLabel(entry: Pick<VoiceMemoryEntry, 'key' | 'value' | 'display_text'>): string {
  if (entry.key && entry.value) {
    return `${entry.key} → ${entry.value}`;
  }
  return entry.display_text || entry.key;
}

function formatSourceLabel(sourceKind: VoiceMemoryEntry['source_kind']): string {
  return sourceKind === 'voice_confirmed' ? 'Saved from Voice' : 'Added in Profile';
}

function toDateInputValue(iso: string | undefined): string {
  if (!iso) return '';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '';
  const yyyy = d.getUTCFullYear();
  const mm = String(d.getUTCMonth() + 1).padStart(2, '0');
  const dd = String(d.getUTCDate()).padStart(2, '0');
  return `${yyyy}-${mm}-${dd}`;
}

function computeExpiresAt(mode: ExpiryMode, customDate: string): string | undefined {
  if (mode === 'never') return undefined;
  const now = Date.now();
  if (mode === '30d') {
    return new Date(now + 30 * 24 * 60 * 60 * 1000).toISOString();
  }
  if (mode === '90d') {
    return new Date(now + 90 * 24 * 60 * 60 * 1000).toISOString();
  }
  if (mode === 'custom' && customDate.trim()) {
    const parsed = new Date(`${customDate.trim()}T23:59:59Z`);
    if (!Number.isNaN(parsed.getTime())) {
      return parsed.toISOString();
    }
  }
  return undefined;
}

function emptyDraft(): EditorDraft {
  return {
    kind: 'alias',
    key: '',
    value: '',
    displayText: '',
    scope: 'global',
    projectId: '',
    pinned: false,
    expiryMode: 'never',
    customExpiryDate: '',
  };
}

function draftFromEntry(entry: VoiceMemoryEntry): EditorDraft {
  return {
    kind: entry.kind,
    key: entry.key,
    value: entry.value,
    displayText: entry.display_text,
    scope: entry.scope,
    projectId: entry.project_id ?? '',
    pinned: entry.pinned,
    expiryMode: entry.expires_at ? 'custom' : 'never',
    customExpiryDate: toDateInputValue(entry.expires_at),
  };
}

@customElement('scion-profile-voice-memory')
export class ScionProfileVoiceMemory extends LitElement {
  /** Optional deep-linked entry ID from `/profile/voice?tab=memory&entry=<id>`. */
  @property({ type: String })
  focusedEntryId = '';

  readonly _dialogKeyboard = new DialogKeyboardController(this);

  @state() private loading = true;
  @state() private loadSucceeded = false;
  @state() private entries: readonly VoiceMemoryEntry[] = [];
  @state() private paused = false;
  @state() private limit = DEFAULT_MEMORY_LIMIT;
  @state() private startupLimit = 5;
  @state() private latestSeenVersion = 0;

  @state() private deepLinkMissing = false;
  @state() private highlightedEntryId = '';
  @state() private liveAnnouncement = '';
  @state() private actionError: string | null = null;
  @state() private pauseSubmitting = false;

  // Projects list for project-scoped entries
  @state() private projects: readonly ProjectOption[] = [];
  @state() private projectsLoaded = false;
  private projectsLoading = false;

  // Add / Edit dialog state
  @state() private editorOpen = false;
  @state() private editingEntry: VoiceMemoryEntry | null = null;
  @state() private draft: EditorDraft = emptyDraft();
  @state() private editorSubmitting = false;
  @state() private editorError: string | null = null;
  @state() private conflictCurrentEntry: VoiceMemoryEntry | null = null;
  @state() private editorUnavailable = false;

  // Forget single entry dialog state
  @state() private forgetTarget: VoiceMemoryEntry | null = null;
  @state() private forgetSubmitting = false;
  @state() private forgetError: string | null = null;

  // Clear all dialog state
  @state() private clearOpen = false;
  @state() private clearSubmitting = false;
  @state() private clearError: string | null = null;

  // 20-entry limit replacement dialog state
  @state() private replaceOpen = false;
  @state() private replaceCandidates: readonly VoiceMemoryEntry[] = [];
  @state() private replaceSelectedId = '';
  @state() private replacePendingInput: CreateVoiceMemoryInput | null = null;
  @state() private replaceSubmitting = false;
  @state() private replaceError: string | null = null;

  private lastFocusTrigger: HTMLElement | null = null;
  private sseDebounceTimer: ReturnType<typeof setTimeout> | null = null;
  private fetchSeq = 0;
  private deepLinkHandledForId = '';

  private readonly onSseMemoryUpdated = (): void => {
    if (this.sseDebounceTimer !== null) {
      clearTimeout(this.sseDebounceTimer);
    }
    this.sseDebounceTimer = setTimeout(() => {
      this.sseDebounceTimer = null;
      void this.loadMemory({ background: true });
    }, SSE_REFETCH_DEBOUNCE_MS);
  };

  static override styles = [
    keyboardSafeDialogStyles,
    css`
      :host {
        display: block;
        color: var(--scion-text);
      }

      .memory-card {
        background: var(--scion-surface);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius-lg);
        padding: 1.5rem;
      }

      .memory-header {
        display: flex;
        flex-wrap: wrap;
        align-items: flex-start;
        justify-content: space-between;
        gap: 1rem;
        margin-bottom: 1rem;
      }

      .memory-heading-group {
        flex: 1 1 16rem;
        min-width: 0;
      }

      .memory-heading-group h2 {
        margin: 0 0 0.25rem 0;
        font-size: 1.0625rem;
        font-weight: 600;
        color: var(--scion-text);
      }

      .memory-heading-group p {
        margin: 0;
        font-size: 0.875rem;
        color: var(--scion-text-muted);
        line-height: 1.5;
      }

      .header-actions {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.5rem;
      }

      .native-btn {
        display: inline-flex;
        align-items: center;
        justify-content: center;
        gap: 0.375rem;
        min-height: 44px;
        padding: 0.5rem 0.875rem;
        border-radius: var(--scion-radius);
        border: 1px solid var(--scion-border);
        background: var(--scion-surface);
        color: var(--scion-text);
        font-size: 0.875rem;
        font-weight: 500;
        font-family: inherit;
        cursor: pointer;
        white-space: nowrap;
      }

      .native-btn:hover:not(:disabled) {
        border-color: var(--scion-border-hover);
        background: var(--scion-bg-subtle);
      }

      .native-btn:focus-visible {
        outline: 2px solid var(--scion-primary);
        outline-offset: 2px;
      }

      .native-btn:disabled {
        opacity: 0.55;
        cursor: not-allowed;
      }

      .native-btn.primary {
        background: var(--scion-primary-600);
        border-color: var(--scion-primary-600);
        color: var(--scion-primary-text);
      }

      .native-btn.primary:hover:not(:disabled) {
        background: var(--scion-primary-hover);
        border-color: var(--scion-primary-hover);
      }

      .native-btn.danger {
        border-color: var(--scion-danger-500);
        color: var(--scion-danger-600);
      }

      .native-btn.danger:hover:not(:disabled) {
        background: var(--scion-action-hover-danger-bg);
      }

      .native-btn[aria-pressed='true'] {
        border-color: var(--scion-warning-500);
        background: var(--scion-badge-warning-bg);
        color: var(--scion-badge-warning-text);
      }

      .banner {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        justify-content: space-between;
        gap: 0.75rem;
        padding: 0.875rem 1rem;
        border-radius: var(--scion-radius);
        margin-bottom: 1rem;
        font-size: 0.875rem;
        line-height: 1.5;
      }

      .banner.paused {
        border: 1px solid var(--scion-warning-500);
        background: var(--scion-badge-warning-bg);
        color: var(--scion-badge-warning-text);
      }

      .banner.error {
        border: 1px solid var(--scion-error-border);
        background: var(--scion-error-bg);
        color: var(--scion-error-text);
      }

      .empty-state {
        padding: 1.5rem;
        border: 1px dashed var(--scion-border);
        border-radius: var(--scion-radius);
        background: var(--scion-bg-subtle);
        display: flex;
        flex-direction: column;
        align-items: flex-start;
        gap: 0.875rem;
      }

      .empty-state p {
        margin: 0;
        font-size: 0.875rem;
        color: var(--scion-text-muted);
      }

      .loading-state {
        display: flex;
        align-items: center;
        gap: 0.75rem;
        padding: 1.5rem 0;
        color: var(--scion-text-muted);
        font-size: 0.875rem;
      }

      .entry-list {
        list-style: none;
        margin: 0;
        padding: 0;
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
      }

      .entry-item {
        display: flex;
        flex-wrap: wrap;
        align-items: flex-start;
        justify-content: space-between;
        gap: 0.75rem;
        padding: 1rem;
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        background: var(--scion-surface);
      }

      .entry-item.highlighted {
        border-color: var(--scion-primary);
        background: var(--scion-primary-tint);
      }

      .entry-body {
        flex: 1 1 16rem;
        min-width: 0;
        display: flex;
        flex-direction: column;
        gap: 0.375rem;
      }

      .entry-title-row {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.5rem;
      }

      .entry-title {
        font-size: 0.9375rem;
        font-weight: 600;
        color: var(--scion-text);
        overflow-wrap: anywhere;
      }

      .entry-display {
        margin: 0;
        font-size: 0.875rem;
        color: var(--scion-text);
        overflow-wrap: anywhere;
      }

      .entry-meta {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.375rem 0.75rem;
        font-size: 0.8125rem;
        color: var(--scion-text-muted);
      }

      .badge {
        display: inline-flex;
        align-items: center;
        padding: 0.125rem 0.5rem;
        border-radius: var(--scion-radius-full);
        font-size: 0.75rem;
        font-weight: 600;
      }

      .badge.pinned {
        background: var(--scion-badge-primary-bg);
        color: var(--scion-badge-primary-text);
      }

      .badge.inaccessible {
        background: var(--scion-badge-warning-bg);
        color: var(--scion-badge-warning-text);
      }

      .badge.neutral {
        background: var(--scion-badge-neutral-bg);
        color: var(--scion-badge-neutral-text);
      }

      .entry-actions {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.5rem;
      }

      .dialog-form {
        display: flex;
        flex-direction: column;
        gap: 0.875rem;
      }

      .field-group {
        display: flex;
        flex-direction: column;
        gap: 0.25rem;
      }

      .field-group label {
        font-size: 0.8125rem;
        font-weight: 600;
        color: var(--scion-text);
      }

      .native-input,
      .native-select {
        min-height: 44px;
        padding: 0.5rem 0.75rem;
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        background: var(--scion-surface);
        color: var(--scion-text);
        font-size: 0.875rem;
        font-family: inherit;
        width: 100%;
        box-sizing: border-box;
      }

      .checkbox-row {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        min-height: 44px;
        font-size: 0.875rem;
        color: var(--scion-text);
      }

      .checkbox-row input[type='checkbox'] {
        width: 1.125rem;
        height: 1.125rem;
      }

      .conflict-panel {
        padding: 0.875rem 1rem;
        border: 1px solid var(--scion-error-border);
        border-radius: var(--scion-radius);
        background: var(--scion-error-bg);
        color: var(--scion-error-text);
        display: flex;
        flex-direction: column;
        gap: 0.5rem;
        font-size: 0.875rem;
      }

      .conflict-panel p {
        margin: 0;
      }

      .conflict-compare {
        display: flex;
        flex-direction: column;
        gap: 0.375rem;
        padding: 0.625rem 0.75rem;
        border-radius: var(--scion-radius-sm);
        background: var(--scion-surface);
        color: var(--scion-text);
        border: 1px solid var(--scion-border);
      }

      .dialog-footer {
        display: flex;
        flex-wrap: wrap;
        justify-content: flex-end;
        gap: 0.5rem;
      }

      .replace-list {
        list-style: none;
        margin: 0.5rem 0 0 0;
        padding: 0;
        display: flex;
        flex-direction: column;
        gap: 0.5rem;
      }

      .replace-option {
        display: flex;
        align-items: flex-start;
        gap: 0.625rem;
        padding: 0.625rem 0.75rem;
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        background: var(--scion-bg-subtle);
        min-height: 44px;
        box-sizing: border-box;
        cursor: pointer;
      }

      .replace-option input[type='radio'] {
        margin-top: 0.25rem;
      }

      .sr-only {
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

      @media (max-width: 480px) {
        .memory-card {
          padding: 1rem;
        }

        .header-actions {
          width: 100%;
        }

        .header-actions .native-btn {
          flex: 1 1 auto;
        }

        .entry-actions {
          width: 100%;
        }

        .entry-actions .native-btn {
          flex: 1 1 0;
        }
      }

      @media (prefers-reduced-motion: reduce) {
        *,
        *::before,
        *::after {
          animation-duration: 0.01ms !important;
          animation-iteration-count: 1 !important;
          transition-duration: 0.01ms !important;
          scroll-behavior: auto !important;
        }
      }
    `,
  ];

  override connectedCallback(): void {
    super.connectedCallback();
    stateManager.addEventListener('voice-memory-updated', this.onSseMemoryUpdated);
    void this.loadMemory();
  }

  override disconnectedCallback(): void {
    stateManager.removeEventListener('voice-memory-updated', this.onSseMemoryUpdated);
    if (this.sseDebounceTimer !== null) {
      clearTimeout(this.sseDebounceTimer);
      this.sseDebounceTimer = null;
    }
    super.disconnectedCallback();
  }

  override updated(changed: Map<string, unknown>): void {
    if (changed.has('focusedEntryId') && this.focusedEntryId && this.loadSucceeded) {
      this.applyDeepLink();
    }
  }

  private emitCountChanged(): void {
    this.dispatchEvent(
      new CustomEvent<VoiceMemoryCountDetail>('voice-memory-count-changed', {
        detail: {
          count: this.entries.length,
          limit: this.limit,
          paused: this.paused,
        },
        bubbles: true,
        composed: true,
      })
    );
  }

  private announce(message: string): void {
    this.liveAnnouncement = '';
    queueMicrotask(() => {
      this.liveAnnouncement = message;
    });
  }

  private restoreFocus(fallbackSelector = '[data-memory-heading]'): void {
    const trigger = this.lastFocusTrigger;
    this.lastFocusTrigger = null;
    void this.updateComplete.then(() => {
      if (trigger && trigger.isConnected) {
        trigger.focus();
        return;
      }
      const fallback = this.renderRoot.querySelector<HTMLElement>(fallbackSelector);
      fallback?.focus();
    });
  }

  async loadMemory(options: { background?: boolean } = {}): Promise<void> {
    const seq = ++this.fetchSeq;
    if (!options.background) {
      this.loading = true;
    }
    try {
      const resp = await listVoiceMemory();
      if (seq !== this.fetchSeq) return;
      // Discard stale out-of-order responses with a lower memory_version.
      if (resp.memory_version < this.latestSeenVersion) {
        return;
      }
      this.latestSeenVersion = resp.memory_version;
      this.entries = resp.entries;
      this.paused = resp.paused;
      this.limit = resp.limit || DEFAULT_MEMORY_LIMIT;
      this.startupLimit = resp.startup_limit || 5;
      this.loadSucceeded = true;
      this.emitCountChanged();
      this.reconcileOpenEditorAfterRefresh();
      if (this.focusedEntryId) {
        this.applyDeepLink();
      }
    } catch {
      if (seq !== this.fetchSeq) return;
      if (!options.background || !this.loadSucceeded) {
        this.loadSucceeded = false;
      }
    } finally {
      if (seq === this.fetchSeq) {
        this.loading = false;
      }
    }
  }

  private reconcileOpenEditorAfterRefresh(): void {
    if (!this.editorOpen || !this.editingEntry) return;
    const match = this.entries.find((e) => e.id === this.editingEntry?.id);
    if (!match || match.access_status === 'inaccessible') {
      this.markEditorUnavailable();
    }
  }

  private markEditorUnavailable(): void {
    this.editorUnavailable = true;
    this.conflictCurrentEntry = null;
    this.editorError = null;
    this.draft = emptyDraft();
    void this.updateComplete.then(() => {
      const alertEl = this.renderRoot.querySelector<HTMLElement>('[data-editor-unavailable]');
      alertEl?.focus();
    });
  }

  private applyDeepLink(): void {
    const targetId = this.focusedEntryId.trim();
    if (!targetId || this.deepLinkHandledForId === targetId) return;
    this.deepLinkHandledForId = targetId;
    const match = this.entries.find((e) => e.id === targetId);
    if (!match) {
      this.deepLinkMissing = true;
      this.highlightedEntryId = '';
      return;
    }
    this.deepLinkMissing = false;
    this.highlightedEntryId = match.id;
    void this.updateComplete.then(() => {
      const row = this.renderRoot.querySelector<HTMLElement>(
        `[data-memory-entry="${CSS.escape(match.id)}"]`
      );
      if (row) {
        const reduced =
          typeof window !== 'undefined' &&
          typeof window.matchMedia === 'function' &&
          window.matchMedia('(prefers-reduced-motion: reduce)').matches;
        row.scrollIntoView?.({ behavior: reduced ? 'auto' : 'smooth', block: 'center' });
        row.focus();
      }
    });
  }

  private async ensureProjectsLoaded(): Promise<void> {
    if (this.projectsLoaded || this.projectsLoading) return;
    this.projectsLoading = true;
    try {
      const res = await apiFetch('/api/v1/projects', { suppressAccessDeniedToast: true });
      if (!res.ok) return;
      const body = (await res.json()) as { projects?: Array<{ id?: string; name?: string }> };
      const list = Array.isArray(body?.projects) ? body.projects : [];
      this.projects = list
        .filter((p): p is { id: string; name: string } => Boolean(p?.id && p?.name))
        .map((p) => ({ id: p.id, name: p.name }));
    } catch {
      // Optional enhancement for project picker.
    } finally {
      this.projectsLoading = false;
      this.projectsLoaded = true;
    }
  }

  private async handleTogglePause(nextPaused: boolean): Promise<void> {
    if (this.pauseSubmitting) return;
    this.pauseSubmitting = true;
    this.actionError = null;
    try {
      const resp = await setVoiceMemoryPaused(nextPaused);
      if (resp.memory_version >= this.latestSeenVersion) {
        this.latestSeenVersion = resp.memory_version;
        this.paused = resp.paused;
      }
      this.emitCountChanged();
      this.announce(resp.paused ? 'Personal memory paused.' : 'Personal memory resumed.');
    } catch (err) {
      this.actionError = isVoiceMemoryApiError(err)
        ? err.message
        : 'Unable to update memory pause state right now.';
    } finally {
      this.pauseSubmitting = false;
    }
  }

  private openAddDialog(e: Event): void {
    this.lastFocusTrigger = e.currentTarget as HTMLElement | null;
    this.editingEntry = null;
    this.draft = emptyDraft();
    this.editorError = null;
    this.conflictCurrentEntry = null;
    this.editorUnavailable = false;
    this.editorOpen = true;
    void this.ensureProjectsLoaded();
  }

  private openEditDialog(entry: VoiceMemoryEntry, e: Event): void {
    this.lastFocusTrigger = e.currentTarget as HTMLElement | null;
    this.editingEntry = entry;
    this.draft = draftFromEntry(entry);
    this.editorError = null;
    this.conflictCurrentEntry = null;
    this.editorUnavailable = entry.access_status === 'inaccessible';
    this.editorOpen = true;
    void this.ensureProjectsLoaded();
  }

  private closeEditorDialog(restoreToHeading = false): void {
    this.editorOpen = false;
    this.editingEntry = null;
    this.conflictCurrentEntry = null;
    this.editorUnavailable = false;
    this.editorError = null;
    if (restoreToHeading) {
      this.lastFocusTrigger = null;
    }
    this.restoreFocus('[data-memory-heading]');
  }

  private handleEditorDialogHide(e: Event): void {
    if (e.target !== e.currentTarget) return;
    if (this.editorOpen) {
      this.closeEditorDialog(this.editorUnavailable);
    }
  }

  private async submitEditor(expectedRevisionOverride?: number): Promise<void> {
    if (this.editorSubmitting || this.editorUnavailable) return;
    const key = this.draft.key.trim();
    const value = this.draft.value.trim();
    const displayText = this.draft.displayText.trim() || `${key} → ${value}`;
    if (!key || !value) {
      this.editorError = 'Key and value are required.';
      return;
    }
    if (this.draft.scope === 'project' && !this.draft.projectId.trim()) {
      this.editorError = 'Select a project for project-scoped memory.';
      return;
    }
    const expiresAt = computeExpiresAt(this.draft.expiryMode, this.draft.customExpiryDate);
    if (this.draft.expiryMode === 'custom' && !expiresAt) {
      this.editorError = 'Please enter a valid expiry date.';
      return;
    }

    this.editorSubmitting = true;
    this.editorError = null;

    try {
      if (this.editingEntry) {
        const expectedRevision = expectedRevisionOverride ?? this.editingEntry.revision;
        const resp = await updateVoiceMemory(this.editingEntry.id, {
          expected_revision: expectedRevision,
          key,
          value,
          display_text: displayText,
          scope: this.draft.scope,
          ...(this.draft.scope === 'project' ? { project_id: this.draft.projectId.trim() } : {}),
          pinned: this.draft.pinned,
          ...(this.draft.expiryMode === 'never'
            ? { clear_expires_at: true }
            : expiresAt
              ? { expires_at: expiresAt }
              : {}),
        });
        this.applyMutationSuccess(resp.entry, resp.memory_version);
        this.closeEditorDialog();
        this.announce('Memory updated.');
      } else {
        const createInput: CreateVoiceMemoryInput = {
          kind: this.draft.kind,
          key,
          value,
          display_text: displayText,
          scope: this.draft.scope,
          ...(this.draft.scope === 'project' ? { project_id: this.draft.projectId.trim() } : {}),
          pinned: this.draft.pinned,
          ...(expiresAt ? { expires_at: expiresAt } : {}),
        };
        const resp = await createVoiceMemory(createInput);
        this.applyMutationSuccess(resp.entry, resp.memory_version);
        this.closeEditorDialog();
        this.announce('Saved to personal memory.');
      }
    } catch (err) {
      if (isVoiceMemoryApiError(err)) {
        if (err.code === 'version_conflict' && err.currentEntry) {
          this.conflictCurrentEntry = err.currentEntry;
          this.editorError = null;
          void this.updateComplete.then(() => {
            const panel = this.renderRoot.querySelector<HTMLElement>('[data-conflict-panel]');
            panel?.focus();
          });
          return;
        }
        if (err.code === 'not_found') {
          this.entries = this.entries.filter((item) => item.id !== this.editingEntry?.id);
          this.emitCountChanged();
          this.markEditorUnavailable();
          return;
        }
        if (err.code === 'memory_limit_reached' && !this.editingEntry) {
          const createInput: CreateVoiceMemoryInput = {
            kind: this.draft.kind,
            key,
            value,
            display_text: displayText,
            scope: this.draft.scope,
            ...(this.draft.scope === 'project' ? { project_id: this.draft.projectId.trim() } : {}),
            pinned: this.draft.pinned,
            ...(expiresAt ? { expires_at: expiresAt } : {}),
          };
          this.editorOpen = false;
          this.replacePendingInput = createInput;
          this.replaceCandidates = err.entries ?? this.entries;
          this.replaceSelectedId = '';
          this.replaceError = null;
          this.replaceOpen = true;
          return;
        }
        this.editorError = err.message;
      } else {
        this.editorError = 'Unable to save memory right now.';
      }
    } finally {
      this.editorSubmitting = false;
    }
  }

  private handleReloadLatest(): void {
    if (!this.conflictCurrentEntry) return;
    if (this.conflictCurrentEntry.access_status === 'inaccessible') {
      this.markEditorUnavailable();
      return;
    }
    this.editingEntry = this.conflictCurrentEntry;
    this.draft = draftFromEntry(this.conflictCurrentEntry);
    this.conflictCurrentEntry = null;
    this.editorError = null;
  }

  private async handleOverwriteConflict(): Promise<void> {
    if (!this.conflictCurrentEntry) return;
    await this.submitEditor(this.conflictCurrentEntry.revision);
  }

  private applyMutationSuccess(entry: VoiceMemoryEntry, memoryVersion: number): void {
    if (memoryVersion >= this.latestSeenVersion) {
      this.latestSeenVersion = memoryVersion;
    }
    const existingIdx = this.entries.findIndex((e) => e.id === entry.id);
    if (existingIdx >= 0) {
      const next = [...this.entries];
      next[existingIdx] = entry;
      this.entries = next;
    } else {
      this.entries = [entry, ...this.entries];
    }
    this.emitCountChanged();
  }

  private openForgetDialog(entry: VoiceMemoryEntry, e: Event): void {
    this.lastFocusTrigger = e.currentTarget as HTMLElement | null;
    this.forgetTarget = entry;
    this.forgetError = null;
    void this.updateComplete.then(() => {
      const cancelBtn = this.renderRoot.querySelector<HTMLElement>('[data-forget-cancel]');
      cancelBtn?.focus();
    });
  }

  private closeForgetDialog(forgotten = false): void {
    this.forgetTarget = null;
    this.forgetError = null;
    if (forgotten) {
      this.lastFocusTrigger = null;
    }
    this.restoreFocus('[data-memory-heading]');
  }

  private handleForgetDialogHide(e: Event): void {
    if (e.target !== e.currentTarget) return;
    if (this.forgetTarget) {
      this.closeForgetDialog(false);
    }
  }

  private async confirmForget(): Promise<void> {
    if (!this.forgetTarget || this.forgetSubmitting) return;
    const targetId = this.forgetTarget.id;
    this.forgetSubmitting = true;
    this.forgetError = null;
    try {
      const resp = await deleteVoiceMemory(targetId);
      if (resp.memory_version >= this.latestSeenVersion) {
        this.latestSeenVersion = resp.memory_version;
      }
      this.entries = this.entries.filter((e) => e.id !== targetId);
      if (this.highlightedEntryId === targetId) {
        this.highlightedEntryId = '';
      }
      this.emitCountChanged();
      this.closeForgetDialog(true);
      this.announce('Memory forgotten.');
    } catch (err) {
      if (isVoiceMemoryApiError(err) && err.code === 'not_found') {
        this.entries = this.entries.filter((e) => e.id !== targetId);
        this.emitCountChanged();
        this.closeForgetDialog(true);
        this.announce('Memory forgotten.');
        return;
      }
      this.forgetError = isVoiceMemoryApiError(err)
        ? err.message
        : 'Unable to forget memory right now.';
    } finally {
      this.forgetSubmitting = false;
    }
  }

  private openClearDialog(e: Event): void {
    this.lastFocusTrigger = e.currentTarget as HTMLElement | null;
    this.clearError = null;
    this.clearOpen = true;
    void this.updateComplete.then(() => {
      const cancelBtn = this.renderRoot.querySelector<HTMLElement>('[data-clear-cancel]');
      cancelBtn?.focus();
    });
  }

  private closeClearDialog(cleared = false): void {
    this.clearOpen = false;
    this.clearError = null;
    if (cleared) {
      this.lastFocusTrigger = null;
    }
    this.restoreFocus('[data-memory-heading]');
  }

  private handleClearDialogHide(e: Event): void {
    if (e.target !== e.currentTarget) return;
    if (this.clearOpen) {
      this.closeClearDialog(false);
    }
  }

  private async confirmClearAll(): Promise<void> {
    if (this.clearSubmitting) return;
    this.clearSubmitting = true;
    this.clearError = null;
    try {
      const resp = await clearVoiceMemory();
      if (resp.memory_version >= this.latestSeenVersion) {
        this.latestSeenVersion = resp.memory_version;
      }
      this.entries = [];
      this.highlightedEntryId = '';
      this.emitCountChanged();
      this.closeClearDialog(true);
      this.announce('All saved memories cleared.');
    } catch (err) {
      this.clearError = isVoiceMemoryApiError(err)
        ? err.message
        : 'Unable to clear memory right now.';
    } finally {
      this.clearSubmitting = false;
    }
  }

  private closeReplaceDialog(): void {
    this.replaceOpen = false;
    this.replaceCandidates = [];
    this.replaceSelectedId = '';
    this.replacePendingInput = null;
    this.replaceError = null;
    this.restoreFocus('[data-memory-heading]');
  }

  private handleReplaceDialogHide(e: Event): void {
    if (e.target !== e.currentTarget) return;
    if (this.replaceOpen) {
      this.closeReplaceDialog();
    }
  }

  private async confirmReplace(): Promise<void> {
    if (!this.replacePendingInput || !this.replaceSelectedId || this.replaceSubmitting) return;
    const target = this.replaceCandidates.find((c) => c.id === this.replaceSelectedId);
    if (!target) return;

    this.replaceSubmitting = true;
    this.replaceError = null;
    try {
      const resp = await createVoiceMemory({
        ...this.replacePendingInput,
        replace_entry_id: target.id,
        replace_revision: target.revision,
      });
      if (resp.memory_version >= this.latestSeenVersion) {
        this.latestSeenVersion = resp.memory_version;
      }
      this.entries = [resp.entry, ...this.entries.filter((e) => e.id !== target.id)];
      this.emitCountChanged();
      this.closeReplaceDialog();
      this.announce('Saved to personal memory.');
    } catch (err) {
      if (
        isVoiceMemoryApiError(err) &&
        (err.code === 'version_conflict' || err.code === 'replace_target_not_found')
      ) {
        if (err.entries) {
          this.replaceCandidates = err.entries;
        }
        this.replaceSelectedId = '';
        this.replaceError = err.message;
        return;
      }
      this.replaceError = isVoiceMemoryApiError(err)
        ? err.message
        : 'Unable to replace memory right now.';
    } finally {
      this.replaceSubmitting = false;
    }
  }

  private renderDraftScopeLabel(): string {
    if (this.draft.scope === 'global') return 'Global';
    const proj = this.projects.find((p) => p.id === this.draft.projectId);
    if (proj) return `Project · ${proj.name}`;
    if (this.editingEntry?.project_id === this.draft.projectId && this.editingEntry.project_label) {
      return `Project · ${this.editingEntry.project_label}`;
    }
    return this.draft.projectId ? `Project · ${this.draft.projectId}` : 'Project';
  }

  private renderEntryItem(entry: VoiceMemoryEntry): TemplateResult {
    const isHighlighted = this.highlightedEntryId === entry.id;
    const isInaccessible = entry.access_status === 'inaccessible';
    const savedDate = formatInstant(entry.created_at, 'date');
    const expiryLabel = entry.expires_at ? formatInstant(entry.expires_at, 'date') : 'Never';
    const label = formatEntryLabel(entry);

    return html`
      <li
        class="entry-item ${isHighlighted ? 'highlighted' : ''}"
        data-memory-entry=${entry.id}
        tabindex="-1"
      >
        <div class="entry-body">
          <div class="entry-title-row">
            <span class="entry-title">${label}</span>
            ${entry.pinned ? html`<span class="badge pinned">Pinned</span>` : nothing}
            ${isInaccessible
              ? html`<span class="badge inaccessible" data-access-unavailable>
                  Access unavailable — not used in Voice Mode
                </span>`
              : nothing}
          </div>
          ${entry.display_text && entry.display_text !== label
            ? html`<p class="entry-display">${entry.display_text}</p>`
            : nothing}
          <div class="entry-meta">
            <span>Scope: ${formatScopeLabel(entry)}</span>
            <span>Source: ${formatSourceLabel(entry.source_kind)}</span>
            <span>Saved ${savedDate}</span>
            <span>Expires: ${expiryLabel}</span>
          </div>
        </div>
        <div class="entry-actions">
          <button
            type="button"
            class="native-btn"
            data-edit-entry=${entry.id}
            @click=${(e: Event): void => this.openEditDialog(entry, e)}
          >
            Edit
          </button>
          <button
            type="button"
            class="native-btn danger"
            data-forget-entry=${entry.id}
            @click=${(e: Event): void => this.openForgetDialog(entry, e)}
          >
            Forget
          </button>
        </div>
      </li>
    `;
  }

  private renderEditorDialog(): TemplateResult {
    const title = this.editingEntry ? 'Edit memory' : 'Add memory';
    const draftDisplay =
      this.draft.displayText.trim() || `${this.draft.key.trim()} → ${this.draft.value.trim()}`;

    return html`
      <sl-dialog
        label=${title}
        ?open=${this.editorOpen}
        @sl-hide=${this.handleEditorDialogHide}
        data-memory-editor-dialog
      >
        ${this.editorUnavailable
          ? html`
              <div class="conflict-panel" role="alert" tabindex="-1" data-editor-unavailable>
                <p>This memory is no longer available.</p>
              </div>
              <div slot="footer" class="dialog-footer">
                <button
                  type="button"
                  class="native-btn primary"
                  data-editor-unavailable-close
                  @click=${(): void => this.closeEditorDialog(true)}
                >
                  Close
                </button>
              </div>
            `
          : html`
              <div class="dialog-form">
                ${this.conflictCurrentEntry
                  ? html`
                      <div class="conflict-panel" role="alert" tabindex="-1" data-conflict-panel>
                        <p>
                          This memory was updated elsewhere. Review the latest saved version below
                          before reloading or overwriting.
                        </p>
                        <div class="conflict-compare">
                          <div data-conflict-latest>
                            <strong>Latest saved:</strong>
                            “${this.conflictCurrentEntry.display_text}” · Scope:
                            ${formatScopeLabel(this.conflictCurrentEntry)}
                          </div>
                          <div data-conflict-draft>
                            <strong>Your draft:</strong>
                            “${draftDisplay}” · Scope: ${this.renderDraftScopeLabel()}
                          </div>
                        </div>
                        <div class="dialog-footer">
                          <button
                            type="button"
                            class="native-btn"
                            data-conflict-reload
                            ?disabled=${this.editorSubmitting}
                            @click=${this.handleReloadLatest}
                          >
                            Reload latest
                          </button>
                          <button
                            type="button"
                            class="native-btn primary"
                            data-conflict-overwrite
                            ?disabled=${this.editorSubmitting}
                            @click=${(): void => {
                              void this.handleOverwriteConflict();
                            }}
                          >
                            Overwrite with my changes
                          </button>
                        </div>
                      </div>
                    `
                  : nothing}
                ${this.editorError
                  ? html`<div class="banner error" role="alert">${this.editorError}</div>`
                  : nothing}
                ${!this.editingEntry
                  ? html`
                      <div class="field-group">
                        <label for="vm-kind">Type</label>
                        <select
                          id="vm-kind"
                          class="native-select"
                          .value=${this.draft.kind}
                          @change=${(e: Event): void => {
                            const val = (e.target as HTMLSelectElement).value as VoiceMemoryKind;
                            this.draft = { ...this.draft, kind: val };
                          }}
                        >
                          <option value="alias">Alias</option>
                          <option value="preference">Preference</option>
                          <option value="fact">Fact</option>
                        </select>
                      </div>
                    `
                  : nothing}

                <div class="field-group">
                  <label for="vm-key">Key</label>
                  <input
                    id="vm-key"
                    type="text"
                    class="native-input"
                    maxlength="80"
                    placeholder="e.g. release team"
                    .value=${this.draft.key}
                    @input=${(e: Event): void => {
                      this.draft = { ...this.draft, key: (e.target as HTMLInputElement).value };
                    }}
                  />
                </div>

                <div class="field-group">
                  <label for="vm-value">Value</label>
                  <input
                    id="vm-value"
                    type="text"
                    class="native-input"
                    maxlength="160"
                    placeholder="e.g. Atlas"
                    .value=${this.draft.value}
                    @input=${(e: Event): void => {
                      this.draft = { ...this.draft, value: (e.target as HTMLInputElement).value };
                    }}
                  />
                </div>

                <div class="field-group">
                  <label for="vm-display">Summary</label>
                  <input
                    id="vm-display"
                    type="text"
                    class="native-input"
                    maxlength="160"
                    placeholder="e.g. By release team I mean Atlas"
                    .value=${this.draft.displayText}
                    @input=${(e: Event): void => {
                      this.draft = {
                        ...this.draft,
                        displayText: (e.target as HTMLInputElement).value,
                      };
                    }}
                  />
                </div>

                <div class="field-group">
                  <label for="vm-scope">Scope</label>
                  <select
                    id="vm-scope"
                    class="native-select"
                    .value=${this.draft.scope}
                    @change=${(e: Event): void => {
                      const val = (e.target as HTMLSelectElement).value as VoiceMemoryScope;
                      this.draft = {
                        ...this.draft,
                        scope: val,
                        projectId: val === 'global' ? '' : this.draft.projectId,
                      };
                    }}
                  >
                    <option value="global">Global (all projects)</option>
                    <option value="project">Project</option>
                  </select>
                </div>

                ${this.draft.scope === 'project'
                  ? html`
                      <div class="field-group">
                        <label for="vm-project">Project</label>
                        ${!this.projectsLoaded
                          ? html`
                              <select id="vm-project" class="native-select" disabled>
                                <option>Loading projects…</option>
                              </select>
                            `
                          : this.projects.length > 0
                            ? html`
                                <select
                                  id="vm-project"
                                  class="native-select"
                                  .value=${this.draft.projectId}
                                  @change=${(e: Event): void => {
                                    this.draft = {
                                      ...this.draft,
                                      projectId: (e.target as HTMLSelectElement).value,
                                    };
                                  }}
                                >
                                  <option value="">Select a project…</option>
                                  ${this.projects.map(
                                    (p) => html`<option value=${p.id}>${p.name}</option>`
                                  )}
                                </select>
                              `
                            : html`
                                <input
                                  id="vm-project"
                                  type="text"
                                  class="native-input"
                                  placeholder="Project UUID"
                                  .value=${this.draft.projectId}
                                  @input=${(e: Event): void => {
                                    this.draft = {
                                      ...this.draft,
                                      projectId: (e.target as HTMLInputElement).value,
                                    };
                                  }}
                                />
                              `}
                      </div>
                    `
                  : nothing}

                <div class="field-group">
                  <label for="vm-expiry">Expires</label>
                  <select
                    id="vm-expiry"
                    class="native-select"
                    .value=${this.draft.expiryMode}
                    @change=${(e: Event): void => {
                      const val = (e.target as HTMLSelectElement).value as ExpiryMode;
                      this.draft = { ...this.draft, expiryMode: val };
                    }}
                  >
                    <option value="never">Never</option>
                    <option value="30d">30 days</option>
                    <option value="90d">90 days</option>
                    <option value="custom">Custom date</option>
                  </select>
                </div>

                ${this.draft.expiryMode === 'custom'
                  ? html`
                      <div class="field-group">
                        <label for="vm-expiry-date">Expiry date</label>
                        <input
                          id="vm-expiry-date"
                          type="date"
                          class="native-input"
                          .value=${this.draft.customExpiryDate}
                          @input=${(e: Event): void => {
                            this.draft = {
                              ...this.draft,
                              customExpiryDate: (e.target as HTMLInputElement).value,
                            };
                          }}
                        />
                      </div>
                    `
                  : nothing}

                <label class="checkbox-row">
                  <input
                    type="checkbox"
                    .checked=${this.draft.pinned}
                    @change=${(e: Event): void => {
                      this.draft = {
                        ...this.draft,
                        pinned: (e.target as HTMLInputElement).checked,
                      };
                    }}
                  />
                  <span
                    >Pin at session start (prioritized in the ${this.startupLimit}-entry startup
                    budget)</span
                  >
                </label>
              </div>

              <div slot="footer" class="dialog-footer">
                <button
                  type="button"
                  class="native-btn"
                  ?disabled=${this.editorSubmitting}
                  @click=${(): void => this.closeEditorDialog()}
                >
                  Cancel
                </button>
                ${!this.conflictCurrentEntry
                  ? html`
                      <button
                        type="button"
                        class="native-btn primary"
                        data-editor-save
                        ?disabled=${this.editorSubmitting}
                        @click=${(): void => {
                          void this.submitEditor();
                        }}
                      >
                        ${this.editorSubmitting ? 'Saving…' : 'Save'}
                      </button>
                    `
                  : nothing}
              </div>
            `}
      </sl-dialog>
    `;
  }

  private renderForgetDialog(): TemplateResult {
    const label = this.forgetTarget ? formatEntryLabel(this.forgetTarget) : '';
    return html`
      <sl-dialog
        label="Forget this memory?"
        ?open=${Boolean(this.forgetTarget)}
        @sl-hide=${this.handleForgetDialogHide}
        data-forget-dialog
      >
        <p>
          Voice Mode will stop using “${label}” immediately across all devices. Forgetting a memory
          does not delete the original conversation message or retroactively erase data already sent
          to a voice provider.
        </p>
        ${this.forgetError
          ? html`<div class="banner error" role="alert">${this.forgetError}</div>`
          : nothing}
        <div slot="footer" class="dialog-footer">
          <button
            type="button"
            class="native-btn"
            data-forget-cancel
            ?disabled=${this.forgetSubmitting}
            @click=${(): void => this.closeForgetDialog(false)}
          >
            Cancel
          </button>
          <button
            type="button"
            class="native-btn danger"
            data-forget-confirm
            ?disabled=${this.forgetSubmitting}
            @click=${(): void => {
              void this.confirmForget();
            }}
          >
            ${this.forgetSubmitting ? 'Forgetting…' : 'Forget memory'}
          </button>
        </div>
      </sl-dialog>
    `;
  }

  private renderClearDialog(): TemplateResult {
    const count = this.entries.length;
    return html`
      <sl-dialog
        label="Clear all saved memory?"
        ?open=${this.clearOpen}
        @sl-hide=${this.handleClearDialogHide}
        data-clear-dialog
      >
        <p>
          This permanently removes all ${count} saved memories from Voice Mode across all devices.
          Clearing memory does not delete original conversation messages or retroactively erase data
          already sent to a voice provider.
        </p>
        ${this.clearError
          ? html`<div class="banner error" role="alert">${this.clearError}</div>`
          : nothing}
        <div slot="footer" class="dialog-footer">
          <button
            type="button"
            class="native-btn"
            data-clear-cancel
            ?disabled=${this.clearSubmitting}
            @click=${(): void => this.closeClearDialog(false)}
          >
            Cancel
          </button>
          <button
            type="button"
            class="native-btn danger"
            data-clear-confirm
            ?disabled=${this.clearSubmitting}
            @click=${(): void => {
              void this.confirmClearAll();
            }}
          >
            ${this.clearSubmitting ? 'Clearing…' : 'Clear all memories'}
          </button>
        </div>
      </sl-dialog>
    `;
  }

  private renderReplaceDialog(): TemplateResult {
    return html`
      <sl-dialog
        label="Memory limit reached"
        ?open=${this.replaceOpen}
        @sl-hide=${this.handleReplaceDialogHide}
        data-replace-dialog
      >
        <p>You've reached the ${this.limit}-memory limit. Choose an entry to replace, or cancel.</p>
        ${this.replaceError
          ? html`<div class="banner error" role="alert">${this.replaceError}</div>`
          : nothing}
        <fieldset>
          <legend class="sr-only">Choose a memory entry to replace</legend>
          <ul class="replace-list">
            ${this.replaceCandidates.map(
              (entry) => html`
                <li>
                  <label class="replace-option">
                    <input
                      type="radio"
                      name="replace-memory-entry"
                      .value=${entry.id}
                      .checked=${this.replaceSelectedId === entry.id}
                      @change=${(): void => {
                        this.replaceSelectedId = entry.id;
                      }}
                    />
                    <span>
                      <strong>${formatEntryLabel(entry)}</strong>
                      ${entry.pinned ? html` <span class="badge pinned">Pinned</span>` : nothing}
                      <br />
                      <span>${formatScopeLabel(entry)}</span>
                    </span>
                  </label>
                </li>
              `
            )}
          </ul>
        </fieldset>
        <div slot="footer" class="dialog-footer">
          <button
            type="button"
            class="native-btn"
            ?disabled=${this.replaceSubmitting}
            @click=${this.closeReplaceDialog}
          >
            Cancel
          </button>
          <button
            type="button"
            class="native-btn primary"
            data-replace-confirm
            ?disabled=${this.replaceSubmitting || !this.replaceSelectedId}
            @click=${(): void => {
              void this.confirmReplace();
            }}
          >
            ${this.replaceSubmitting ? 'Replacing…' : 'Replace selected'}
          </button>
        </div>
      </sl-dialog>
    `;
  }

  override render(): TemplateResult {
    const count = this.entries.length;
    const isEmptyActive = this.loadSucceeded && !this.paused && count === 0;

    return html`
      <div class="sr-only" role="status" aria-live="polite" data-memory-live-region>
        ${this.liveAnnouncement}
      </div>

      <section class="memory-card" aria-label="Personal memory">
        <div class="memory-header">
          <div class="memory-heading-group">
            <h2 tabindex="-1" data-memory-heading>Personal memory</h2>
            <p>
              Saved facts Voice Mode uses across your devices and providers. Up to
              ${this.startupLimit} load at session start (pinned global entries first).
            </p>
          </div>
          <div class="header-actions">
            <button
              type="button"
              class="native-btn"
              data-pause-toggle
              aria-pressed=${this.paused ? 'true' : 'false'}
              ?disabled=${this.pauseSubmitting || !this.loadSucceeded}
              @click=${(): void => {
                void this.handleTogglePause(!this.paused);
              }}
            >
              ${this.paused ? 'Resume memory' : 'Pause memory'}
            </button>
            <button
              type="button"
              class="native-btn primary"
              data-add-memory
              ?disabled=${!this.loadSucceeded || this.paused}
              @click=${this.openAddDialog}
            >
              + Add memory
            </button>
            ${count > 0
              ? html`
                  <button
                    type="button"
                    class="native-btn danger"
                    data-clear-all
                    ?disabled=${!this.loadSucceeded}
                    @click=${this.openClearDialog}
                  >
                    Clear all
                  </button>
                `
              : nothing}
          </div>
        </div>

        ${this.deepLinkMissing
          ? html`
              <div class="banner error" role="alert" data-deep-link-missing>
                <span>This memory is no longer available.</span>
              </div>
            `
          : nothing}
        ${this.actionError
          ? html`<div class="banner error" role="alert">${this.actionError}</div>`
          : nothing}
        ${this.loading
          ? html`
              <div class="loading-state" role="status">
                <sl-spinner></sl-spinner>
                <span>Loading saved memory…</span>
              </div>
            `
          : !this.loadSucceeded
            ? html`
                <div class="banner error" role="alert" data-memory-state="error">
                  <span>Couldn't load saved memory right now.</span>
                  <button
                    type="button"
                    class="native-btn"
                    data-memory-retry
                    @click=${(): void => {
                      void this.loadMemory();
                    }}
                  >
                    Retry
                  </button>
                </div>
              `
            : html`
                ${this.paused
                  ? html`
                      <div class="banner paused" role="status" data-memory-state="paused">
                        <span>
                          Memory is paused. Voice Mode will not load or save personal memories until
                          you resume. Your ${count} saved entries are kept.
                        </span>
                        <button
                          type="button"
                          class="native-btn"
                          data-resume-memory
                          ?disabled=${this.pauseSubmitting}
                          @click=${(): void => {
                            void this.handleTogglePause(false);
                          }}
                        >
                          Resume memory
                        </button>
                      </div>
                    `
                  : nothing}
                ${isEmptyActive
                  ? html`
                      <div class="empty-state" data-memory-state="empty">
                        <p>
                          No saved memories yet. Ask Voice Mode to remember an alias or preference,
                          or add one here.
                        </p>
                        <button
                          type="button"
                          class="native-btn primary"
                          data-empty-add-memory
                          @click=${this.openAddDialog}
                        >
                          + Add memory
                        </button>
                      </div>
                    `
                  : count > 0
                    ? html`
                        <ul class="entry-list" data-memory-state="active">
                          ${this.entries.map((entry) => this.renderEntryItem(entry))}
                        </ul>
                      `
                    : nothing}
              `}
      </section>

      ${this.renderEditorDialog()} ${this.renderForgetDialog()} ${this.renderClearDialog()}
      ${this.renderReplaceDialog()}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-profile-voice-memory': ScionProfileVoiceMemory;
  }
}
