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
 * Profile -> Voice -> Agent updates card (`<scion-profile-voice-proactive>`):
 * account preferences plus the per-browser device toggle inside Delivery mode.
 *
 * Gated under existing `hub.voice_mode` (Slice 2 — card-only browser UX).
 * Keeps account-level opt-in strictly separate from per-browser-profile
 * device announcement permission. Never opens the microphone.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { apiFetch } from '../../client/api.js';
import { browserTimeZone, isValidTimeZone } from '../../utils/time.js';
import {
  fetchDevicePermission,
  fetchProactivePreferences,
  formatMinutesToTimeInput,
  getVoiceProactiveStore,
  parseTimeInputToMinutes,
  saveDevicePermission,
  saveProactivePreferences,
  VoiceProactiveApiError,
  type PutProactivePreferencesRequest,
  type VoiceDevicePermission,
  type VoiceProactiveAgentScope,
  type VoiceProactiveCategory,
  type VoiceProactiveDeliveryMode,
  type VoiceProactivePreferences,
  type VoiceProactiveProjectScope,
  type VoiceProactiveStore,
} from '../../client/voice-proactive.js';

interface ScopeOption {
  id: string;
  label: string;
}

interface AgentOption extends ScopeOption {
  slug: string;
  projectId: string;
}

/** Page size and page cap for loading the authorized agent directory. */
const AGENT_PAGE_SIZE = 200;
const AGENT_MAX_PAGES = 25;
/** Maximum suggestions rendered by the Selected agents autocomplete. */
export const AGENT_SUGGESTION_LIMIT = 8;

const ALL_CATEGORIES: readonly { value: VoiceProactiveCategory; label: string }[] = [
  { value: 'blocker', label: 'Blocker' },
  { value: 'completion', label: 'Completion' },
  { value: 'decision', label: 'Decision' },
];

const COMMON_TIMEZONES: readonly string[] = [
  'UTC',
  'America/New_York',
  'America/Chicago',
  'America/Denver',
  'America/Los_Angeles',
  'Europe/London',
  'Europe/Berlin',
  'Asia/Tokyo',
  'Asia/Singapore',
  'Australia/Sydney',
];

function getAvailableTimezones(currentTz: string): string[] {
  const set = new Set<string>(COMMON_TIMEZONES);
  const localTz = browserTimeZone();
  if (localTz && isValidTimeZone(localTz)) {
    set.add(localTz);
  }
  if (currentTz.trim()) {
    set.add(currentTz.trim());
  }
  return [...set].sort();
}

interface AccountDraft {
  enabled: boolean;
  deliveryMode: VoiceProactiveDeliveryMode;
  projectScope: VoiceProactiveProjectScope;
  allowedProjectIds: string[];
  agentScope: VoiceProactiveAgentScope;
  allowedAgentIds: string[];
  mutedAgentIds: string[];
  allowedCategories: VoiceProactiveCategory[];
  quietHoursEnabled: boolean;
  quietStartTime: string;
  quietEndTime: string;
  quietTimezone: string;
}

function draftFromPrefs(prefs: VoiceProactivePreferences): AccountDraft {
  return {
    enabled: prefs.enabled,
    deliveryMode: prefs.delivery_mode || 'cards_only',
    projectScope: prefs.project_scope || 'none',
    allowedProjectIds: [...(prefs.allowed_project_ids ?? [])],
    agentScope: prefs.agent_scope || 'all_in_projects',
    allowedAgentIds: [...(prefs.allowed_agent_ids ?? [])],
    mutedAgentIds: [...(prefs.muted_agent_ids ?? [])],
    allowedCategories: [...(prefs.allowed_categories ?? ['blocker', 'completion', 'decision'])],
    quietHoursEnabled: prefs.quiet_hours_enabled,
    quietStartTime: formatMinutesToTimeInput(prefs.quiet_start_minute),
    quietEndTime: formatMinutesToTimeInput(prefs.quiet_end_minute),
    quietTimezone: prefs.quiet_timezone ?? '',
  };
}

function setsEqual(a: readonly string[], b: readonly string[]): boolean {
  if (a.length !== b.length) return false;
  const setB = new Set(b);
  return a.every((v) => setB.has(v));
}

function draftsEqual(a: AccountDraft, b: AccountDraft): boolean {
  return (
    a.enabled === b.enabled &&
    a.deliveryMode === b.deliveryMode &&
    a.projectScope === b.projectScope &&
    a.agentScope === b.agentScope &&
    a.quietHoursEnabled === b.quietHoursEnabled &&
    a.quietStartTime === b.quietStartTime &&
    a.quietEndTime === b.quietEndTime &&
    a.quietTimezone === b.quietTimezone &&
    setsEqual(a.allowedProjectIds, b.allowedProjectIds) &&
    setsEqual(a.allowedAgentIds, b.allowedAgentIds) &&
    setsEqual(a.mutedAgentIds, b.mutedAgentIds) &&
    setsEqual(a.allowedCategories, b.allowedCategories)
  );
}

@customElement('scion-profile-voice-proactive')
export class ScionProfileVoiceProactive extends LitElement {
  /** Injectable store seam for unit tests; defaults to app singleton. */
  @property({ attribute: false })
  store: VoiceProactiveStore | null = null;

  @state() private loading = true;
  @state() private loadError: string | null = null;

  // Account preferences state
  @state() private savedPrefs: VoiceProactivePreferences | null = null;
  @state() private draft: AccountDraft = {
    enabled: false,
    deliveryMode: 'cards_only',
    projectScope: 'none',
    allowedProjectIds: [],
    agentScope: 'all_in_projects',
    allowedAgentIds: [],
    mutedAgentIds: [],
    allowedCategories: ['blocker', 'completion', 'decision'],
    quietHoursEnabled: false,
    quietStartTime: '',
    quietEndTime: '',
    quietTimezone: '',
  };
  @state() private accountSaving = false;
  @state() private accountSaved = false;
  @state() private accountConflict = false;
  @state() private accountError: string | null = null;

  // Scope picker options
  @state() private availableProjects: ScopeOption[] = [];
  @state() private availableAgents: AgentOption[] = [];
  @state() private agentDirStatus: 'loading' | 'ready' | 'error' = 'loading';
  @state() private agentNextCursor = '';
  @state() private agentLoadingMore = false;
  private agentLoadController: AbortController | null = null;
  private agentLoadGen = 0;
  @state() private agentAnnouncement = '';
  @state() private agentPickerOpen = false;
  @state() private agentPickerQuery = '';
  @state() private agentPickerActive = 0;

  // Device permission state
  @state() private devicePerm: VoiceDevicePermission | null = null;
  @state() private deviceAllowDraft = false;
  @state() private deviceMuted = false;
  @state() private deviceSaving = false;
  @state() private deviceSaved = false;
  @state() private deviceConflict = false;
  @state() private deviceError: string | null = null;

  private unsubscribeStore: (() => void) | null = null;

  static override styles = css`
    :host {
      display: block;
    }

    .proactive-stack {
      display: flex;
      flex-direction: column;
      gap: 1.25rem;
      margin-bottom: 1.25rem;
    }

    .section-card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      padding: 1.5rem;
      min-width: 0;
    }

    .card-header {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      margin-bottom: 0.375rem;
    }

    h2 {
      font-size: 1.0625rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0;
    }

    .section-desc {
      font-size: 0.875rem;
      color: var(--scion-text-muted);
      margin: 0 0 1rem 0;
      line-height: 1.5;
    }

    .status-badge {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      padding: 0.25rem 0.625rem;
      border-radius: var(--scion-radius-full);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-size: 0.8125rem;
      font-weight: 600;
    }

    .status-badge[data-state='allowed'] {
      border-color: var(--scion-success-500);
      color: var(--scion-success-600);
    }

    .status-badge[data-state='muted'] {
      border-color: var(--scion-warning-500);
      color: var(--scion-warning-600);
    }

    .toggle-row {
      display: flex;
      align-items: flex-start;
      gap: 0.75rem;
      margin-bottom: 1rem;
      cursor: pointer;
    }

    .toggle-row input[type='checkbox'] {
      margin-top: 0.2rem;
      width: 1.125rem;
      height: 1.125rem;
      flex-shrink: 0;
      accent-color: var(--scion-primary);
      cursor: pointer;
    }

    .toggle-copy {
      display: flex;
      flex-direction: column;
      gap: 0.125rem;
      min-width: 0;
    }

    .toggle-title {
      font-size: 0.9375rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .helper-text {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      line-height: 1.45;
    }

    .field-group {
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      padding: 1rem;
      margin: 0 0 1rem 0;
      background: var(--scion-bg-subtle);
      min-width: 0;
    }

    .field-group legend {
      font-size: 0.875rem;
      font-weight: 600;
      color: var(--scion-text);
      padding: 0 0.375rem;
    }

    .radio-stack,
    .checkbox-grid {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }

    .checkbox-row,
    .radio-row {
      display: inline-flex;
      align-items: center;
      gap: 0.5rem;
      font-size: 0.875rem;
      color: var(--scion-text);
      cursor: pointer;
      min-height: 2rem;
    }

    .checkbox-row input,
    .radio-row input {
      width: 1rem;
      height: 1rem;
      accent-color: var(--scion-primary);
      flex-shrink: 0;
    }

    .scope-list {
      display: flex;
      flex-wrap: wrap;
      gap: 0.5rem 1rem;
      margin-top: 0.625rem;
      padding-top: 0.625rem;
      border-top: 1px solid var(--scion-border);
    }

    .agent-picker {
      min-width: 0;
      max-width: 100%;
      margin-top: 0.625rem;
      padding-top: 0.625rem;
      border-top: 1px solid var(--scion-border);
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      align-items: flex-start;
    }

    .selected-agents,
    .agent-combobox ul {
      list-style: none;
      margin: 0;
      padding: 0;
    }

    .selected-agents {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
      width: 100%;
    }

    .agent-label {
      min-width: 0;
      overflow-wrap: anywhere;
    }

    .icon-btn {
      min-width: 2.75rem;
      min-height: 2.75rem;
      flex-shrink: 0;
    }

    .combobox-row {
      display: flex;
      gap: 0.5rem;
      align-items: stretch;
    }

    .combobox-row input {
      flex: 1;
      min-width: 0;
    }

    .visually-hidden {
      position: absolute;
      width: 1px;
      height: 1px;
      overflow: hidden;
      clip: rect(0 0 0 0);
      white-space: nowrap;
    }

    .selected-agent {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
    }

    .agent-combobox {
      width: 100%;
      max-width: 24rem;
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .agent-combobox input {
      min-height: 2.5rem;
      padding: 0.375rem 0.5rem;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-surface);
      color: var(--scion-text);
      font: inherit;
    }

    .agent-combobox li[role='option'] {
      overflow-wrap: anywhere;
      display: flex;
      justify-content: space-between;
      gap: 0.5rem;
      min-height: 2.5rem;
      align-items: center;
      padding: 0.25rem 0.5rem;
      cursor: pointer;
      border-radius: var(--scion-radius);
    }

    .agent-combobox li[role='option'].active,
    .agent-combobox li[role='option']:hover {
      background: var(--scion-bg-subtle);
    }

    .option-project {
      color: var(--scion-text-muted);
      font-size: 0.8125rem;
    }

    [hidden] {
      display: none !important;
    }

    .muted-sources-list {
      list-style: none;
      margin: 0.625rem 0 0 0;
      padding: 0.625rem 0 0 0;
      border-top: 1px solid var(--scion-border);
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }

    .muted-source-item {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      font-size: 0.8125rem;
      color: var(--scion-text);
    }

    .quiet-grid {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(10rem, 1fr));
      gap: 0.75rem;
      margin-top: 0.75rem;
    }

    .input-field {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
      min-width: 0;
    }

    .input-field label {
      font-size: 0.8125rem;
      font-weight: 500;
      color: var(--scion-text);
    }

    .input-field input,
    .input-field select {
      min-height: 2.25rem;
      padding: 0.375rem 0.625rem;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-size: 0.875rem;
      max-width: 100%;
    }

    .tz-status {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      margin-top: 0.5rem;
      font-size: 0.8125rem;
    }

    .tz-status[data-verified='true'] {
      color: var(--scion-success-600);
    }

    .tz-status[data-verified='false'] {
      color: var(--scion-warning-600);
    }

    .inline-alert {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      padding: 0.75rem 1rem;
      margin-bottom: 1rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-error-border);
      background: var(--scion-error-bg);
      color: var(--scion-error-text);
      font-size: 0.875rem;
    }

    .inline-success {
      padding: 0.625rem 0.875rem;
      margin-bottom: 1rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-success-500);
      background: var(--scion-bg-subtle);
      color: var(--scion-success-600);
      font-size: 0.875rem;
    }

    .actions {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.75rem;
      margin-top: 1rem;
    }

    .btn {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      gap: 0.375rem;
      min-height: 2.375rem;
      padding: 0.5rem 1rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font-size: 0.875rem;
      font-weight: 500;
      cursor: pointer;
      transition:
        background 0.15s ease,
        border-color 0.15s ease;
    }

    .btn:hover:not(:disabled) {
      background: var(--scion-bg-subtle);
    }

    .btn:disabled {
      opacity: 0.55;
      cursor: not-allowed;
    }

    .btn-primary {
      background: var(--scion-primary-active);
      border-color: var(--scion-primary-active);
      color: var(--scion-primary-text);
    }

    .btn-primary:hover:not(:disabled) {
      opacity: 0.92;
      background: var(--scion-primary-active);
    }

    .loading-state {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      font-size: 0.875rem;
      color: var(--scion-text-muted);
      padding: 0.75rem 0;
    }

    @media (max-width: 640px) {
      .section-card {
        padding: 1rem;
      }

      .btn,
      .checkbox-row,
      .radio-row,
      .input-field input,
      .input-field select {
        min-height: 44px;
      }

      .btn {
        min-width: 44px;
      }
    }

    @media (prefers-reduced-motion: reduce) {
      .btn {
        transition: none;
      }
    }
  `;

  private activeStore(): VoiceProactiveStore {
    return this.store ?? getVoiceProactiveStore();
  }

  override connectedCallback(): void {
    super.connectedCallback();
    const st = this.activeStore();
    this.unsubscribeStore = st.subscribe((snap) => {
      this.deviceMuted = snap.muted;
      if (snap.deviceLoaded && !this.deviceSaving && !this.deviceConflict && !this.deviceError) {
        this.deviceAllowDraft = snap.allowAnnouncements;
        if (this.devicePerm) {
          this.devicePerm = {
            ...this.devicePerm,
            allow_announcements: snap.allowAnnouncements,
            muted: snap.muted,
            revision: snap.deviceRevision,
            device_label: snap.deviceLabel,
          };
        }
      }
    });
    void this.loadAll();
  }

  private cancelAgentLoad(): void {
    this.agentLoadGen++;
    this.agentLoadController?.abort();
    this.agentLoadController = null;
  }

  override disconnectedCallback(): void {
    this.cancelAgentLoad();
    this.agentLoadingMore = false;
    this.unsubscribeStore?.();
    this.unsubscribeStore = null;
    super.disconnectedCallback();
  }

  private async loadAll(): Promise<void> {
    this.loading = true;
    this.loadError = null;
    this.accountConflict = false;
    this.accountError = null;
    this.deviceConflict = false;
    this.deviceError = null;

    const st = this.activeStore();
    const installationId = st.getState().installationId;

    try {
      const [prefs, perm] = await Promise.all([
        fetchProactivePreferences(),
        fetchDevicePermission(installationId),
      ]);
      this.savedPrefs = prefs;
      this.draft = draftFromPrefs(prefs);
      this.devicePerm = perm;
      this.deviceAllowDraft = perm.allow_announcements;
      this.deviceMuted = perm.muted;
      st.applyDevicePermissionFromServer(perm, false);
    } catch (err) {
      this.loadError = err instanceof Error ? err.message : 'Failed to load agent update settings.';
    } finally {
      this.loading = false;
    }

    // Load project/agent lists best-effort for scope pickers.
    void this.loadScopeOptions();
  }

  private loadScopeOptions(): void {
    void this.loadProjectOptions();
    void this.loadAgents(false);
  }

  private async loadProjectOptions(): Promise<void> {
    try {
      const projRes = await apiFetch('/api/v1/projects', { suppressAccessDeniedToast: true });
      if (!projRes.ok) return;
      const body = (await projRes.json()) as {
        projects?: Array<{ id?: string; name?: string; slug?: string }>;
      };
      const items = Array.isArray(body?.projects) ? body.projects : [];
      this.availableProjects = items
        .filter((p): p is { id: string; name?: string; slug?: string } => Boolean(p?.id))
        .map((p) => ({ id: p.id, label: p.name || p.slug || p.id }));
    } catch {
      // Best-effort only; saved IDs still render cleanly.
    }
  }

  /**
   * Loads up to AGENT_MAX_PAGES pages of the agent directory. A fresh load
   * replaces the list; `more` continues from the saved cursor. A failure
   * keeps whatever loaded so far and flags an error with Retry.
   */
  private async loadAgents(more: boolean): Promise<void> {
    if (more) {
      if (!this.agentNextCursor || this.agentLoadingMore) return;
      this.agentLoadingMore = true;
    } else {
      // A fresh load supersedes any loop still in flight.
      this.cancelAgentLoad();
      this.agentLoadingMore = false;
      this.agentDirStatus = 'loading';
      this.availableAgents = [];
      this.agentNextCursor = '';
    }
    const gen = ++this.agentLoadGen;
    const controller = new AbortController();
    this.agentLoadController = controller;
    const superseded = (): boolean => gen !== this.agentLoadGen;
    const options = more ? [...this.availableAgents] : [];
    const seen = new Set(options.map((o) => o.id));
    let cursor = more ? this.agentNextCursor : '';
    let failed = false;
    try {
      for (let page = 0; page < AGENT_MAX_PAGES; page++) {
        const qs = new URLSearchParams({ limit: String(AGENT_PAGE_SIZE) });
        if (cursor) qs.set('cursor', cursor);
        const res = await apiFetch(`/api/v1/agents?${qs.toString()}`, {
          suppressAccessDeniedToast: true,
          signal: controller.signal,
        });
        if (superseded()) return;
        if (!res.ok) {
          failed = true;
          break;
        }
        const body = (await res.json()) as {
          agents?: Array<{ id?: string; name?: string; slug?: string; projectId?: string }>;
          nextCursor?: string;
        };
        if (superseded()) return;
        for (const a of Array.isArray(body?.agents) ? body.agents : []) {
          if (!a?.id || seen.has(a.id)) continue;
          seen.add(a.id);
          options.push({
            id: a.id,
            label: a.name || a.slug || a.id,
            slug: a.slug ?? '',
            projectId: a.projectId ?? '',
          });
        }
        cursor = body?.nextCursor ?? '';
        if (!cursor) break;
      }
    } catch {
      // An aborted or superseded loop leaves state to its successor.
      if (superseded()) return;
      failed = true;
    }
    if (superseded()) return;
    this.agentLoadController = null;
    this.availableAgents = options;
    // On failure keep the cursor so Retry/Load more resumes where it stopped.
    this.agentNextCursor = cursor;
    this.agentDirStatus = failed ? 'error' : 'ready';
    this.agentLoadingMore = false;
  }

  private projectLabel(projectId: string): string {
    if (!projectId) return '';
    return this.availableProjects.find((p) => p.id === projectId)?.label ?? '';
  }

  private isDuplicateName(opt: AgentOption): boolean {
    return this.availableAgents.some((a) => a.id !== opt.id && a.label === opt.label);
  }

  /** Project name, or a short stable ID when project metadata is missing. */
  private disambiguator(opt: AgentOption): string {
    return this.projectLabel(opt.projectId) || `ID ${opt.id.slice(0, 8)}`;
  }

  /** Agent label, with a disambiguator appended when the name is not unique. */
  private agentDisplayLabel(opt: AgentOption): string {
    return this.isDuplicateName(opt) ? `${opt.label} (${this.disambiguator(opt)})` : opt.label;
  }

  private agentSuggestions(): AgentOption[] {
    const q = this.agentPickerQuery.trim().toLowerCase();
    const taken = new Set(this.draft.allowedAgentIds);
    const out: AgentOption[] = [];
    for (const a of this.availableAgents) {
      if (taken.has(a.id)) continue;
      if (
        q &&
        !a.label.toLowerCase().includes(q) &&
        !a.slug.toLowerCase().includes(q) &&
        !this.projectLabel(a.projectId).toLowerCase().includes(q)
      ) {
        continue;
      }
      out.push(a);
      if (out.length >= AGENT_SUGGESTION_LIMIT) break;
    }
    return out;
  }

  private async openAgentPicker(): Promise<void> {
    this.agentPickerOpen = true;
    this.agentPickerQuery = '';
    this.agentPickerActive = 0;
    await this.updateComplete;
    this.shadowRoot?.querySelector<HTMLInputElement>('[data-agent-picker-input]')?.focus();
  }

  private resetAgentPicker(): void {
    this.agentPickerOpen = false;
    this.agentPickerQuery = '';
    this.agentPickerActive = 0;
  }

  private closeAgentPicker(): void {
    this.resetAgentPicker();
    void this.updateComplete.then(() =>
      this.shadowRoot?.querySelector<HTMLElement>('[data-agent-add]')?.focus()
    );
  }

  private selectAgent(id: string): void {
    if (this.draft.allowedAgentIds.includes(id)) return;
    this.updateDraft({ allowedAgentIds: [...this.draft.allowedAgentIds, id] });
    const opt = this.availableAgents.find((a) => a.id === id);
    this.agentAnnouncement = `Added ${opt ? this.agentDisplayLabel(opt) : id}`;
    this.closeAgentPicker();
  }

  private async removeSelectedAgent(id: string): Promise<void> {
    const ids = this.draft.allowedAgentIds;
    const idx = ids.indexOf(id);
    if (idx < 0) return;
    const next = ids.filter((x) => x !== id);
    const removed = this.availableAgents.find((a) => a.id === id);
    this.agentAnnouncement = `Removed ${removed ? this.agentDisplayLabel(removed) : `unavailable agent ${id}`}`;
    this.updateDraft({ allowedAgentIds: next });
    await this.updateComplete;
    const buttons = this.shadowRoot?.querySelectorAll<HTMLElement>('[data-agent-remove]');
    const target =
      buttons && buttons.length > 0 ? buttons[Math.min(idx, buttons.length - 1)] : null;
    // With no rows left, focus the open search field (keeping its query) or, when
    // the picker is closed, the visible Add button.
    const fallback = this.agentPickerOpen
      ? this.shadowRoot?.querySelector<HTMLElement>('[data-agent-picker-input]')
      : this.shadowRoot?.querySelector<HTMLElement>('[data-agent-add]');
    (target ?? fallback)?.focus();
  }

  /** Highlighted suggestion index, clamped when the list shrinks. */
  private clampedActive(count: number): number {
    return Math.min(this.agentPickerActive, Math.max(count - 1, 0));
  }

  private onAgentPickerKeydown(e: KeyboardEvent): void {
    const items = this.agentSuggestions();
    const cur = this.clampedActive(items.length);
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      if (items.length) this.agentPickerActive = (cur + 1) % items.length;
    } else if (e.key === 'ArrowUp') {
      e.preventDefault();
      if (items.length) this.agentPickerActive = (cur - 1 + items.length) % items.length;
    } else if (e.key === 'Enter') {
      if (e.isComposing) return;
      e.preventDefault();
      const pick = items[cur];
      if (pick) this.selectAgent(pick.id);
    } else if (e.key === 'Escape') {
      e.preventDefault();
      e.stopPropagation();
      this.closeAgentPicker();
    }
  }

  private renderAgentDirectoryStatus(suggestionCount: number): TemplateResult | typeof nothing {
    if (this.agentDirStatus === 'loading') {
      return html`<span class="helper-text" role="status" data-agent-loading
        >Loading agents…</span
      >`;
    }
    const parts: TemplateResult[] = [];
    if (this.agentDirStatus === 'error') {
      parts.push(html`
        <span class="helper-text" role="alert" data-agent-error
          >Could not load all
          agents.${this.availableAgents.length > 0
            ? ` Showing ${this.availableAgents.length} loaded so far.`
            : ''}</span
        >
        <button
          type="button"
          class="btn"
          data-agent-retry
          @click=${(): void => void this.loadAgents(this.availableAgents.length > 0)}
        >
          Retry
        </button>
      `);
    } else if (suggestionCount === 0) {
      parts.push(html`<span class="helper-text" data-agent-no-match>No matching agents.</span>`);
    }
    if (this.agentNextCursor && this.agentDirStatus === 'ready') {
      parts.push(html`
        <span class="helper-text" data-agent-truncated
          >Only the first ${this.availableAgents.length} agents are searchable.</span
        >
        <button
          type="button"
          class="btn"
          data-agent-load-more
          ?disabled=${this.agentLoadingMore}
          @click=${(): void => void this.loadAgents(true)}
        >
          ${this.agentLoadingMore ? 'Loading…' : 'Load more agents'}
        </button>
      `);
    }
    return html`${parts}`;
  }

  private renderAgentPicker(): TemplateResult {
    const suggestions = this.agentSuggestions();
    const selected = this.draft.allowedAgentIds;
    const active = this.clampedActive(suggestions.length);
    return html`
      <div class="agent-picker" data-proactive-agent-picker>
        <span class="visually-hidden" role="status" aria-live="polite" data-agent-announce
          >${this.agentAnnouncement}</span
        >
        ${selected.length === 0
          ? html`<span class="helper-text" data-agent-empty
              >No agents selected. You will not receive agent updates until you add one.</span
            >`
          : html`
              <ul class="selected-agents" aria-label="Selected agents">
                ${selected.map((id) => {
                  const opt = this.availableAgents.find((a) => a.id === id);
                  const label = opt ? this.agentDisplayLabel(opt) : `Unavailable agent (${id})`;
                  return html`
                    <li class="selected-agent" data-agent-id=${id}>
                      <span class="agent-label">${label}</span>
                      <button
                        type="button"
                        class="btn icon-btn"
                        data-agent-remove
                        aria-label=${`Remove ${label}`}
                        @click=${(): Promise<void> => this.removeSelectedAgent(id)}
                      >
                        <sl-icon name="trash" aria-hidden="true"></sl-icon>
                      </button>
                    </li>
                  `;
                })}
              </ul>
            `}
        ${this.agentPickerOpen
          ? html`
              <div class="agent-combobox">
                <div class="combobox-row">
                  <input
                    type="text"
                    data-agent-picker-input
                    role="combobox"
                    autocomplete="off"
                    aria-label="Search agents to add"
                    aria-expanded=${suggestions.length > 0 ? 'true' : 'false'}
                    aria-controls="agent-suggestions"
                    aria-autocomplete="list"
                    aria-activedescendant=${suggestions.length > 0
                      ? `agent-opt-${active}`
                      : nothing}
                    .value=${this.agentPickerQuery}
                    @input=${(e: Event): void => {
                      this.agentPickerQuery = (e.target as HTMLInputElement).value;
                      this.agentPickerActive = 0;
                    }}
                    @keydown=${(e: KeyboardEvent): void => this.onAgentPickerKeydown(e)}
                  />
                  <button
                    type="button"
                    class="btn"
                    data-agent-picker-cancel
                    aria-label="Cancel adding agent"
                    @click=${(): void => this.closeAgentPicker()}
                  >
                    Cancel
                  </button>
                </div>
                <ul id="agent-suggestions" role="listbox" aria-label="Matching agents">
                  ${suggestions.map(
                    (a, i) => html`
                      <li
                        id=${`agent-opt-${i}`}
                        role="option"
                        data-agent-option=${a.id}
                        aria-selected=${i === active ? 'true' : 'false'}
                        class=${i === active ? 'active' : ''}
                        @mousedown=${(e: Event): void => e.preventDefault()}
                        @click=${(): void => this.selectAgent(a.id)}
                      >
                        <span class="agent-label">${a.label}</span>
                        ${this.isDuplicateName(a) || this.projectLabel(a.projectId)
                          ? html`<span class="option-project">${this.disambiguator(a)}</span>`
                          : nothing}
                      </li>
                    `
                  )}
                </ul>
                ${this.renderAgentDirectoryStatus(suggestions.length)}
              </div>
            `
          : nothing}
        <button
          type="button"
          class="btn"
          data-agent-add
          ?hidden=${this.agentPickerOpen}
          @click=${(): Promise<void> => this.openAgentPicker()}
        >
          + Add agent
        </button>
      </div>
    `;
  }

  private updateDraft(patch: Partial<AccountDraft>): void {
    this.draft = { ...this.draft, ...patch };
    this.accountSaved = false;
    this.accountError = null;
  }

  private toggleListId(list: readonly string[], id: string, checked: boolean): string[] {
    if (checked) {
      return list.includes(id) ? [...list] : [...list, id];
    }
    return list.filter((item) => item !== id);
  }

  private toggleCategory(cat: VoiceProactiveCategory, checked: boolean): void {
    const next = checked
      ? this.draft.allowedCategories.includes(cat)
        ? [...this.draft.allowedCategories]
        : [...this.draft.allowedCategories, cat]
      : this.draft.allowedCategories.filter((c) => c !== cat);
    this.updateDraft({ allowedCategories: next });
  }

  private isAccountDirty(): boolean {
    if (!this.savedPrefs) return false;
    return !draftsEqual(this.draft, draftFromPrefs(this.savedPrefs));
  }

  private isDraftTimezoneVerified(): boolean {
    const tz = this.draft.quietTimezone.trim();
    if (!tz) return false;
    if (this.savedPrefs && this.savedPrefs.quiet_timezone === tz) {
      return this.savedPrefs.timezone_verified;
    }
    return isValidTimeZone(tz);
  }

  private handleAccountCancel(): void {
    if (!this.savedPrefs) return;
    this.draft = draftFromPrefs(this.savedPrefs);
    this.resetAgentPicker();
    this.accountSaved = false;
    this.accountConflict = false;
    this.accountError = null;
  }

  private async handleAccountReload(): Promise<void> {
    this.accountSaving = true;
    this.accountConflict = false;
    this.accountError = null;
    try {
      const prefs = await fetchProactivePreferences();
      this.savedPrefs = prefs;
      this.draft = draftFromPrefs(prefs);
      this.accountSaved = false;
    } catch (err) {
      this.accountError =
        err instanceof Error ? err.message : 'Failed to reload agent update settings.';
    } finally {
      this.accountSaving = false;
    }
  }

  private async handleAccountSave(): Promise<void> {
    if (!this.savedPrefs || this.accountSaving) return;
    this.resetAgentPicker();
    this.accountSaving = true;
    this.accountSaved = false;
    this.accountConflict = false;
    this.accountError = null;

    const payload: PutProactivePreferencesRequest = {
      enabled: this.draft.enabled,
      delivery_mode: this.draft.deliveryMode,
      allowed_project_ids: this.draft.allowedProjectIds,
      project_scope: this.draft.projectScope,
      allowed_agent_ids: this.draft.allowedAgentIds,
      agent_scope: this.draft.agentScope,
      muted_agent_ids: this.draft.mutedAgentIds,
      allowed_categories: this.draft.allowedCategories,
      quiet_hours_enabled: this.draft.quietHoursEnabled,
      quiet_start_minute: parseTimeInputToMinutes(this.draft.quietStartTime),
      quiet_end_minute: parseTimeInputToMinutes(this.draft.quietEndTime),
      quiet_timezone: this.draft.quietTimezone.trim(),
      expected_revision: this.savedPrefs.revision,
    };

    try {
      const saved = await saveProactivePreferences(payload);
      this.savedPrefs = saved;
      this.draft = draftFromPrefs(saved);
      this.accountSaved = true;
    } catch (err) {
      if (err instanceof VoiceProactiveApiError && err.isRevisionConflict) {
        this.accountConflict = true;
      } else {
        this.accountError =
          err instanceof Error ? err.message : 'Failed to save agent update settings.';
      }
    } finally {
      this.accountSaving = false;
    }
  }

  private async handleDeviceToggle(nextAllowed: boolean): Promise<void> {
    if (this.deviceSaving) return;
    const st = this.activeStore();
    const installationId = st.getState().installationId;
    const expectedRevision = this.devicePerm?.revision ?? st.getState().deviceRevision;
    const label = this.devicePerm?.device_label || 'This device';

    this.deviceAllowDraft = nextAllowed;
    this.deviceSaving = true;
    this.deviceSaved = false;
    this.deviceConflict = false;
    this.deviceError = null;

    try {
      const saved = await saveDevicePermission(installationId, {
        device_label: label,
        allow_announcements: nextAllowed,
        muted: this.deviceMuted,
        expected_revision: expectedRevision,
      });
      this.devicePerm = saved;
      this.deviceAllowDraft = saved.allow_announcements;
      this.deviceMuted = saved.muted;
      st.applyDevicePermissionFromServer(saved, true);
      this.deviceSaved = true;
    } catch (err) {
      if (err instanceof VoiceProactiveApiError && err.isRevisionConflict) {
        this.deviceConflict = true;
      } else {
        this.deviceError =
          err instanceof Error ? err.message : 'Failed to save device announcement setting.';
      }
    } finally {
      this.deviceSaving = false;
    }
  }

  private async handleDeviceReload(): Promise<void> {
    this.deviceSaving = true;
    this.deviceConflict = false;
    this.deviceError = null;
    const st = this.activeStore();
    try {
      const perm = await fetchDevicePermission(st.getState().installationId);
      this.devicePerm = perm;
      this.deviceAllowDraft = perm.allow_announcements;
      this.deviceMuted = perm.muted;
      st.applyDevicePermissionFromServer(perm, true);
    } catch (err) {
      this.deviceError =
        err instanceof Error ? err.message : 'Failed to reload device announcement setting.';
    } finally {
      this.deviceSaving = false;
    }
  }

  private renderDeviceBadge(): TemplateResult {
    if (this.deviceMuted) {
      return html`
        <span class="status-badge" data-device-status-badge data-state="muted">
          <sl-icon name="volume-mute" aria-hidden="true"></sl-icon>
          Muted on this device
        </span>
      `;
    }
    const allowed = this.devicePerm?.allow_announcements ?? false;
    if (allowed) {
      const label = this.devicePerm?.device_label?.trim() || 'This device';
      return html`
        <span class="status-badge" data-device-status-badge data-state="allowed">
          <sl-icon name="volume-up" aria-hidden="true"></sl-icon>
          ${label} · Allowed
        </span>
      `;
    }
    return html`
      <span class="status-badge" data-device-status-badge data-state="cards_only">
        <sl-icon name="inbox" aria-hidden="true"></sl-icon>
        This device · Cards only
      </span>
    `;
  }

  private mergedScopeOptions(
    available: readonly ScopeOption[],
    selectedIds: readonly string[]
  ): ScopeOption[] {
    const map = new Map<string, ScopeOption>();
    for (const opt of available) {
      map.set(opt.id, opt);
    }
    for (const id of selectedIds) {
      if (!map.has(id)) {
        map.set(id, { id, label: id });
      }
    }
    return [...map.values()];
  }

  override render(): TemplateResult {
    if (this.loading) {
      return html`
        <div class="section-card" data-section="proactive-account">
          <h2>Agent updates</h2>
          <div class="loading-state">
            <sl-spinner></sl-spinner>
            <span>Loading agent update settings…</span>
          </div>
        </div>
      `;
    }

    if (this.loadError) {
      return html`
        <div class="section-card" data-section="proactive-account">
          <h2>Agent updates</h2>
          <div class="inline-alert" role="alert" data-proactive-load-error>
            <span>${this.loadError}</span>
            <button type="button" class="btn" @click=${(): void => void this.loadAll()}>
              Retry
            </button>
          </div>
        </div>
      `;
    }

    const tzVerified = this.isDraftTimezoneVerified();
    const tzOptions = getAvailableTimezones(this.draft.quietTimezone);
    const projectOptions = this.mergedScopeOptions(
      this.availableProjects,
      this.draft.allowedProjectIds
    );
    const dirty = this.isAccountDirty();

    return html`
      <div class="proactive-stack">
        <section
          class="section-card"
          data-section="proactive-account"
          aria-label="Account agent update settings"
        >
          <div class="card-header">
            <h2>Agent updates</h2>
          </div>
          <p class="section-desc">
            Control whether authorized agents can send you proactive updates across your account.
          </p>

          ${this.accountConflict
            ? html`
                <div class="inline-alert" role="alert" data-proactive-account-conflict>
                  <span>
                    Agent update settings were updated elsewhere. Reload settings before saving so
                    newer changes are not overwritten.
                  </span>
                  <button
                    type="button"
                    class="btn"
                    ?disabled=${this.accountSaving}
                    @click=${(): void => void this.handleAccountReload()}
                  >
                    Reload settings
                  </button>
                </div>
              `
            : nothing}
          ${this.accountError
            ? html`
                <div class="inline-alert" role="alert" data-proactive-account-error>
                  <span>${this.accountError}</span>
                  <button
                    type="button"
                    class="btn"
                    ?disabled=${this.accountSaving}
                    @click=${(): void => void this.handleAccountSave()}
                  >
                    Retry
                  </button>
                </div>
              `
            : nothing}
          ${this.accountSaved
            ? html`
                <div class="inline-success" role="status" data-proactive-account-saved>
                  Agent update settings saved.
                </div>
              `
            : nothing}

          <label class="toggle-row">
            <input
              type="checkbox"
              role="switch"
              data-proactive-enabled
              .checked=${this.draft.enabled}
              @change=${(e: Event): void =>
                this.updateDraft({ enabled: (e.target as HTMLInputElement).checked })}
            />
            <span class="toggle-copy">
              <span class="toggle-title">Allow proactive updates</span>
              <span class="helper-text">
                Agents you allow can send you updates even if you haven’t spoken before.
              </span>
            </span>
          </label>

          <fieldset class="field-group">
            <legend>Delivery mode</legend>
            <div class="radio-stack">
              <label class="radio-row">
                <input
                  type="radio"
                  name="proactive-delivery-mode"
                  value="cards_only"
                  .checked=${this.draft.deliveryMode === 'cards_only'}
                  @change=${(): void => this.updateDraft({ deliveryMode: 'cards_only' })}
                />
                <span>Cards only</span>
              </label>
              <label class="radio-row">
                <input
                  type="radio"
                  name="proactive-delivery-mode"
                  value="spoken_when_eligible"
                  .checked=${this.draft.deliveryMode === 'spoken_when_eligible'}
                  @change=${(): void => this.updateDraft({ deliveryMode: 'spoken_when_eligible' })}
                />
                <span>Spoken on allowed devices</span>
              </label>
              <div class="device-allow" data-section="proactive-device">
                ${this.renderDeviceBadge()}
                ${this.deviceConflict
                  ? html`
                      <div class="inline-alert" role="alert" data-proactive-device-conflict>
                        <span>
                          This device’s setting changed in another tab. Reload settings before
                          saving.
                        </span>
                        <button
                          type="button"
                          class="btn"
                          ?disabled=${this.deviceSaving}
                          @click=${(): void => void this.handleDeviceReload()}
                        >
                          Reload settings
                        </button>
                      </div>
                    `
                  : nothing}
                ${this.deviceError
                  ? html`
                      <div class="inline-alert" role="alert" data-proactive-device-error>
                        <span>${this.deviceError}</span>
                        <button
                          type="button"
                          class="btn"
                          ?disabled=${this.deviceSaving}
                          @click=${(): void => void this.handleDeviceToggle(this.deviceAllowDraft)}
                        >
                          Retry
                        </button>
                      </div>
                    `
                  : nothing}
                ${this.deviceSaved
                  ? html`
                      <div class="inline-success" role="status" data-proactive-device-saved>
                        Device announcement permission updated.
                      </div>
                    `
                  : nothing}

                <label class="toggle-row">
                  <input
                    type="checkbox"
                    role="switch"
                    data-device-allow-announcements
                    .checked=${this.deviceAllowDraft}
                    ?disabled=${this.deviceSaving ||
                    this.draft.deliveryMode !== 'spoken_when_eligible'}
                    @change=${(e: Event): void =>
                      void this.handleDeviceToggle((e.target as HTMLInputElement).checked)}
                  />
                  <span class="toggle-copy">
                    <span class="toggle-title">Allow announcements on this device</span>
                    <span class="helper-text">
                      Applies only to this browser on this device. Never copied to other devices or
                      accounts.
                    </span>
                  </span>
                </label>
              </div>
            </div>
          </fieldset>

          <fieldset class="field-group">
            <legend>Projects</legend>
            <div class="radio-stack">
              <label class="radio-row">
                <input
                  type="radio"
                  name="proactive-project-scope"
                  value="none"
                  .checked=${this.draft.projectScope === 'none'}
                  @change=${(): void => this.updateDraft({ projectScope: 'none' })}
                />
                <span>No projects</span>
              </label>
              <label class="radio-row">
                <input
                  type="radio"
                  name="proactive-project-scope"
                  value="selected"
                  .checked=${this.draft.projectScope === 'selected'}
                  @change=${(): void => this.updateDraft({ projectScope: 'selected' })}
                />
                <span>Selected projects</span>
              </label>
              <label class="radio-row">
                <input
                  type="radio"
                  name="proactive-project-scope"
                  value="all"
                  .checked=${this.draft.projectScope === 'all'}
                  @change=${(): void => this.updateDraft({ projectScope: 'all' })}
                />
                <span>All projects</span>
              </label>
            </div>
            ${this.draft.projectScope === 'selected'
              ? html`
                  <div class="scope-list" data-proactive-project-picker>
                    ${projectOptions.length === 0
                      ? html`<span class="helper-text">No projects available to select.</span>`
                      : projectOptions.map(
                          (proj) => html`
                            <label class="checkbox-row">
                              <input
                                type="checkbox"
                                .checked=${this.draft.allowedProjectIds.includes(proj.id)}
                                @change=${(e: Event): void =>
                                  this.updateDraft({
                                    allowedProjectIds: this.toggleListId(
                                      this.draft.allowedProjectIds,
                                      proj.id,
                                      (e.target as HTMLInputElement).checked
                                    ),
                                  })}
                              />
                              <span>${proj.label}</span>
                            </label>
                          `
                        )}
                  </div>
                `
              : nothing}
          </fieldset>

          <fieldset class="field-group">
            <legend>Agents</legend>
            <div class="radio-stack">
              <label class="radio-row">
                <input
                  type="radio"
                  name="proactive-agent-scope"
                  value="all_in_projects"
                  .checked=${this.draft.agentScope === 'all_in_projects'}
                  @change=${(): void => {
                    this.resetAgentPicker();
                    this.updateDraft({ agentScope: 'all_in_projects' });
                  }}
                />
                <span>All agents in allowed projects</span>
              </label>
              <label class="radio-row">
                <input
                  type="radio"
                  name="proactive-agent-scope"
                  value="selected"
                  .checked=${this.draft.agentScope === 'selected'}
                  @change=${(): void => this.updateDraft({ agentScope: 'selected' })}
                />
                <span>Selected agents</span>
              </label>
            </div>
            ${this.draft.agentScope === 'selected' ? html` ${this.renderAgentPicker()} ` : nothing}
            ${this.draft.mutedAgentIds.length > 0
              ? html`
                  <ul class="muted-sources-list" aria-label="Muted sources">
                    ${this.draft.mutedAgentIds.map((agentId) => {
                      const matched = this.availableAgents.find((a) => a.id === agentId);
                      return html`
                        <li class="muted-source-item">
                          <span>Muted source: ${matched?.label ?? agentId}</span>
                          <button
                            type="button"
                            class="btn"
                            @click=${(): void =>
                              this.updateDraft({
                                mutedAgentIds: this.draft.mutedAgentIds.filter(
                                  (id) => id !== agentId
                                ),
                              })}
                          >
                            Unmute
                          </button>
                        </li>
                      `;
                    })}
                  </ul>
                `
              : nothing}
          </fieldset>

          <fieldset class="field-group">
            <legend>Categories</legend>
            <div class="checkbox-grid">
              ${ALL_CATEGORIES.map(
                (cat) => html`
                  <label class="checkbox-row">
                    <input
                      type="checkbox"
                      value=${cat.value}
                      .checked=${this.draft.allowedCategories.includes(cat.value)}
                      @change=${(e: Event): void =>
                        this.toggleCategory(cat.value, (e.target as HTMLInputElement).checked)}
                    />
                    <span>${cat.label}</span>
                  </label>
                `
              )}
            </div>
          </fieldset>

          <fieldset class="field-group">
            <legend>Quiet hours</legend>
            <label class="checkbox-row">
              <input
                type="checkbox"
                role="switch"
                data-proactive-quiet-enabled
                .checked=${this.draft.quietHoursEnabled}
                @change=${(e: Event): void =>
                  this.updateDraft({ quietHoursEnabled: (e.target as HTMLInputElement).checked })}
              />
              <span>Enable quiet hours</span>
            </label>

            <div class="quiet-grid">
              <div class="input-field">
                <label for="proactive-quiet-start">Start time</label>
                <input
                  id="proactive-quiet-start"
                  type="time"
                  .value=${this.draft.quietStartTime}
                  @input=${(e: Event): void =>
                    this.updateDraft({ quietStartTime: (e.target as HTMLInputElement).value })}
                />
              </div>

              <div class="input-field">
                <label for="proactive-quiet-end">End time</label>
                <input
                  id="proactive-quiet-end"
                  type="time"
                  .value=${this.draft.quietEndTime}
                  @input=${(e: Event): void =>
                    this.updateDraft({ quietEndTime: (e.target as HTMLInputElement).value })}
                />
              </div>

              <div class="input-field">
                <label for="proactive-quiet-tz">Time zone</label>
                <select
                  id="proactive-quiet-tz"
                  .value=${this.draft.quietTimezone}
                  @change=${(e: Event): void =>
                    this.updateDraft({ quietTimezone: (e.target as HTMLSelectElement).value })}
                >
                  <option value="">Unset (unverified)</option>
                  ${tzOptions.map(
                    (tz) =>
                      html`<option value=${tz} ?selected=${this.draft.quietTimezone === tz}>
                        ${tz}
                      </option>`
                  )}
                </select>
              </div>
            </div>

            ${tzVerified
              ? html`
                  <div class="tz-status" data-verified="true" data-proactive-tz-status>
                    <sl-icon name="check-circle" aria-hidden="true"></sl-icon>
                    <span>Verified time zone (${this.draft.quietTimezone})</span>
                  </div>
                `
              : html`
                  <div class="tz-status" data-verified="false" data-proactive-tz-status>
                    <sl-icon name="exclamation-triangle" aria-hidden="true"></sl-icon>
                    <span>Select a verified time zone to enable quiet hours</span>
                  </div>
                `}
          </fieldset>

          <div class="actions">
            <button
              type="button"
              class="btn btn-primary"
              data-proactive-save
              ?disabled=${this.accountSaving || !dirty}
              @click=${(): void => void this.handleAccountSave()}
            >
              ${this.accountSaving ? 'Saving…' : 'Save'}
            </button>
            <button
              type="button"
              class="btn"
              data-proactive-cancel
              ?disabled=${this.accountSaving || !dirty}
              @click=${(): void => this.handleAccountCancel()}
            >
              Cancel
            </button>
          </div>
        </section>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-profile-voice-proactive': ScionProfileVoiceProactive;
  }
}
