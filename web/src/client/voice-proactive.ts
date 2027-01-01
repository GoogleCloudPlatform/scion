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
 * Client state, typed HTTP API, installation_id persistence, output sink
 * detection, and cross-tab BroadcastChannel sync for Voice Mode proactive
 * agent updates (ptone/scion#12549, Slice 2).
 */

import { apiFetch } from './api.js';
import type { SourceRefWire } from './voice-protocol.js';
import { stateManager } from './state.js';
import {
  INSTALLATION_ID_STORAGE_KEY,
  LEGACY_PROACTIVE_INSTALLATION_ID_STORAGE_KEY,
  getOrCreateUnifiedInstallationId,
} from './voice-continuity-storage.js';
import { getLoadedVoiceControllerModule } from './voice-controller-loader.js';
import { voiceModeEnabled } from '../utils/feature-flags.js';

export { INSTALLATION_ID_STORAGE_KEY, LEGACY_PROACTIVE_INSTALLATION_ID_STORAGE_KEY };
export const OUTPUT_SINK_STORAGE_KEY = 'scion:voice:output-sink-id';
export const VOICE_PROACTIVE_BROADCAST_CHANNEL = 'scion-voice-proactive';

export type VoiceProactiveDeliveryMode = 'cards_only' | 'spoken_when_eligible';
export type VoiceProactiveProjectScope = 'none' | 'selected' | 'all';
export type VoiceProactiveAgentScope = 'all_in_projects' | 'selected';
export type VoiceProactiveCategory = 'blocker' | 'completion' | 'decision';
export type VoiceProactiveTopicState = 'open' | 'resolved' | 'superseded';
export type VoiceProactiveDeliveryStatus =
  | 'pending'
  | 'claiming'
  | 'spoken'
  | 'interrupted'
  | 'catch_up'
  | 'card_only'
  | 'snoozed'
  | 'dismissed'
  | 'resolved'
  | 'superseded'
  | 'expired';
export type VoiceProactiveAttemptState =
  | 'none'
  | 'started'
  | 'completed'
  | 'interrupted'
  | 'abandoned';
export type ProactiveUpdateAction =
  | 'mark_seen'
  | 'later'
  | 'dismiss'
  | 'undo_dismiss'
  | 'mute_source'
  | 'play';
export type ProactiveLaterMode = '1h' | 'next_session';

export interface VoiceProactivePreferences {
  owner_user_id: string;
  enabled: boolean;
  delivery_mode: VoiceProactiveDeliveryMode;
  allowed_project_ids: string[];
  project_scope: VoiceProactiveProjectScope;
  allowed_agent_ids: string[];
  agent_scope: VoiceProactiveAgentScope;
  muted_agent_ids: string[];
  allowed_categories: VoiceProactiveCategory[];
  quiet_hours_enabled: boolean;
  quiet_start_minute?: number | null;
  quiet_end_minute?: number | null;
  quiet_timezone: string;
  revision: number;
  updated_at?: string;
  timezone_verified: boolean;
}

export interface PutProactivePreferencesRequest {
  enabled: boolean;
  delivery_mode: VoiceProactiveDeliveryMode;
  allowed_project_ids: string[];
  project_scope: VoiceProactiveProjectScope;
  allowed_agent_ids: string[];
  agent_scope: VoiceProactiveAgentScope;
  muted_agent_ids: string[];
  allowed_categories: VoiceProactiveCategory[];
  quiet_hours_enabled: boolean;
  quiet_start_minute?: number | null;
  quiet_end_minute?: number | null;
  quiet_timezone: string;
  expected_revision: number;
}

export interface VoiceDevicePermission {
  id?: string;
  owner_user_id: string;
  installation_id: string;
  device_label: string;
  allow_announcements: boolean;
  muted: boolean;
  revision: number;
  last_seen_at?: string;
  updated_at?: string;
}

export interface PutDevicePermissionRequest {
  device_label: string;
  allow_announcements: boolean;
  muted: boolean;
  expected_revision: number;
}

export interface VoiceProactiveUpdate {
  id: string;
  owner_user_id: string;
  source_key: string;
  source_message_id: string;
  source_conversation_id: string;
  project_id: string;
  sender_agent_id: string;
  sender_agent_slug: string;
  project_slug: string;
  category: VoiceProactiveCategory;
  topic?: string;
  topic_revision: number;
  topic_state: VoiceProactiveTopicState;
  summary: string;
  decision_id?: string;
  decision_status?: string;
  source_ref?: SourceRefWire;
  idempotency_key?: string;
  delivery_status: VoiceProactiveDeliveryStatus;
  seen_at?: string | null;
  snooze_until?: string | null;
  snooze_next_session: boolean;
  dismissed_at?: string | null;
  acted_on_at?: string | null;
  claimed_lease_gen: number;
  attempt_state: VoiceProactiveAttemptState;
  cursor_seq: number;
  revision: number;
  created_at: string;
  updated_at: string;
  expires_at: string;
}

export interface ListProactiveUpdatesResponse {
  updates: VoiceProactiveUpdate[];
  next_cursor: number;
  server_time: string;
  unread_pending_count: number;
}

export interface PostUpdateActionRequest {
  action: ProactiveUpdateAction;
  later_mode?: ProactiveLaterMode;
  expected_revision: number;
  installation_id?: string;
  device_id?: string;
  session_id?: string;
  session_epoch?: number;
  lease_generation?: number;
}

export interface PostUpdateActionResponse {
  update: VoiceProactiveUpdate;
  preferences_revision?: number;
}

export interface VoiceAudioOutputDevice {
  readonly deviceId: string;
  readonly label: string;
}

export class VoiceProactiveApiError extends Error {
  readonly status: number;
  readonly code: string;

  constructor(status: number, code: string, message: string) {
    super(message);
    this.name = 'VoiceProactiveApiError';
    this.status = status;
    this.code = code;
  }

  get isRevisionConflict(): boolean {
    return this.status === 409 && this.code === 'revision_conflict';
  }

  get isActionConflict(): boolean {
    return this.status === 409 && this.code === 'action_conflict';
  }

  get isConflict(): boolean {
    return this.status === 409;
  }
}

interface RawErrorPayload {
  error?: { code?: string; message?: string } | string;
  code?: string;
  message?: string;
}

async function toApiError(res: Response, fallback: string): Promise<VoiceProactiveApiError> {
  let code = 'http_error';
  let message = fallback;
  try {
    const body = (await res.json()) as RawErrorPayload;
    if (body && typeof body.error === 'object' && body.error !== null) {
      if (typeof body.error.code === 'string' && body.error.code) code = body.error.code;
      if (typeof body.error.message === 'string' && body.error.message) {
        message = body.error.message;
      }
    } else {
      if (typeof body?.code === 'string' && body.code) code = body.code;
      if (typeof body?.message === 'string' && body.message) message = body.message;
      else if (typeof body?.error === 'string' && body.error) message = body.error;
    }
  } catch {
    // Non-JSON error body; keep fallback.
  }
  return new VoiceProactiveApiError(res.status, code, message);
}

function bytesToBase64Url(bytes: Uint8Array): string {
  let binary = '';
  for (let i = 0; i < bytes.length; i++) {
    binary += String.fromCharCode(bytes[i]);
  }
  return btoa(binary).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/g, '');
}

/**
 * Generates an opaque `vi_<32B base64url>` browser-profile installation ID.
 */
export function generateInstallationId(): string {
  const bytes = new Uint8Array(32);
  if (typeof crypto !== 'undefined' && typeof crypto.getRandomValues === 'function') {
    crypto.getRandomValues(bytes);
  } else {
    for (let i = 0; i < bytes.length; i++) {
      bytes[i] = Math.floor(Math.random() * 256);
    }
  }
  return `vi_${bytesToBase64Url(bytes)}`;
}

function safeLocalStorage(storage?: Storage | null): Storage | null {
  if (storage !== undefined) return storage;
  try {
    return typeof window !== 'undefined' && window.localStorage ? window.localStorage : null;
  } catch {
    return null;
  }
}

/**
 * Returns the unified browser-profile `installation_id` persisted under
 * `'scion-voice-installation-id'` (migrating any valid legacy
 * `'scion:voice:installation-id'` value if present).
 */
export function getOrCreateInstallationId(storage?: Storage | null): string {
  return getOrCreateUnifiedInstallationId(storage);
}

export function getSavedOutputSinkId(storage?: Storage | null): string {
  const store = safeLocalStorage(storage);
  if (!store) return '';
  try {
    return store.getItem(OUTPUT_SINK_STORAGE_KEY) ?? '';
  } catch {
    return '';
  }
}

export function saveOutputSinkId(sinkId: string, storage?: Storage | null): void {
  const store = safeLocalStorage(storage);
  if (!store) return;
  try {
    if (!sinkId) {
      store.removeItem(OUTPUT_SINK_STORAGE_KEY);
    } else {
      store.setItem(OUTPUT_SINK_STORAGE_KEY, sinkId);
    }
  } catch {
    // Ignore storage quota/security errors.
  }
}

/**
 * Detects whether this browser supports selecting an audio output device via
 * `HTMLMediaElement.prototype.setSinkId`.
 */
export function isOutputSinkSelectionSupported(): boolean {
  if (typeof HTMLMediaElement === 'undefined') return false;
  return (
    typeof (HTMLMediaElement.prototype as unknown as { setSinkId?: unknown }).setSinkId ===
    'function'
  );
}

/**
 * Enumerates available audio output devices when supported.
 */
export async function enumerateAudioOutputDevices(): Promise<VoiceAudioOutputDevice[]> {
  if (
    typeof navigator === 'undefined' ||
    !navigator.mediaDevices ||
    typeof navigator.mediaDevices.enumerateDevices !== 'function'
  ) {
    return [];
  }
  try {
    const devices = await navigator.mediaDevices.enumerateDevices();
    const outputs: VoiceAudioOutputDevice[] = [];
    let unnamedIndex = 1;
    for (const dev of devices) {
      if (dev.kind !== 'audiooutput') continue;
      const deviceId = dev.deviceId || 'default';
      const label =
        dev.label?.trim() ||
        (deviceId === 'default' ? 'System default output' : `Speaker ${unnamedIndex++}`);
      outputs.push({ deviceId, label });
    }
    return outputs;
  } catch {
    return [];
  }
}

export function formatMinutesToTimeInput(minutes: number | null | undefined): string {
  if (minutes == null || !Number.isFinite(minutes) || minutes < 0 || minutes > 1439) {
    return '';
  }
  const h = Math.floor(minutes / 60);
  const m = minutes % 60;
  return `${String(h).padStart(2, '0')}:${String(m).padStart(2, '0')}`;
}

export function parseTimeInputToMinutes(value: string): number | null {
  const match = /^(\d{2}):(\d{2})$/.exec(value.trim());
  if (!match) return null;
  const h = Number(match[1]);
  const m = Number(match[2]);
  if (h < 0 || h > 23 || m < 0 || m > 59) return null;
  return h * 60 + m;
}

export async function fetchProactivePreferences(): Promise<VoiceProactivePreferences> {
  const res = await apiFetch('/api/v1/voice/proactive/preferences', {
    suppressAccessDeniedToast: true,
  });
  if (!res.ok) {
    throw await toApiError(res, 'Failed to load agent update preferences.');
  }
  return (await res.json()) as VoiceProactivePreferences;
}

export async function saveProactivePreferences(
  req: PutProactivePreferencesRequest
): Promise<VoiceProactivePreferences> {
  const res = await apiFetch('/api/v1/voice/proactive/preferences', {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
    suppressAccessDeniedToast: true,
  });
  if (!res.ok) {
    throw await toApiError(res, 'Failed to save agent update preferences.');
  }
  return (await res.json()) as VoiceProactivePreferences;
}

export async function fetchDevicePermission(
  installationId: string
): Promise<VoiceDevicePermission> {
  const res = await apiFetch(
    `/api/v1/voice/proactive/devices/${encodeURIComponent(installationId)}`,
    { suppressAccessDeniedToast: true }
  );
  if (!res.ok) {
    throw await toApiError(res, 'Failed to load device announcement permission.');
  }
  return (await res.json()) as VoiceDevicePermission;
}

export async function saveDevicePermission(
  installationId: string,
  req: PutDevicePermissionRequest
): Promise<VoiceDevicePermission> {
  const res = await apiFetch(
    `/api/v1/voice/proactive/devices/${encodeURIComponent(installationId)}`,
    {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(req),
      suppressAccessDeniedToast: true,
    }
  );
  if (!res.ok) {
    throw await toApiError(res, 'Failed to save device announcement permission.');
  }
  return (await res.json()) as VoiceDevicePermission;
}

export interface FetchProactiveUpdatesOptions {
  cursor?: number;
  limit?: number;
  includeArchived?: boolean;
}

/**
 * Lists proactive updates. When `cursor > 0` and `includeArchived` is not
 * explicitly specified, automatically sends `include_archived=true` so delta
 * fetches reconcile dismissed/superseded/resolved transitions across tabs.
 */
export async function fetchProactiveUpdates(
  opts: FetchProactiveUpdatesOptions = {}
): Promise<ListProactiveUpdatesResponse> {
  const params = new URLSearchParams();
  const cursor = opts.cursor ?? 0;
  if (cursor > 0) {
    params.set('cursor', String(cursor));
  }
  if (opts.limit !== undefined) {
    params.set('limit', String(opts.limit));
  }
  const includeArchived = opts.includeArchived !== undefined ? opts.includeArchived : cursor > 0;
  params.set('include_archived', includeArchived ? 'true' : 'false');

  const res = await apiFetch(`/api/v1/voice/updates?${params.toString()}`, {
    suppressAccessDeniedToast: true,
  });
  if (!res.ok) {
    throw await toApiError(res, 'Failed to load agent updates.');
  }
  return (await res.json()) as ListProactiveUpdatesResponse;
}

export interface FetchAllProactiveUpdatesOptions extends FetchProactiveUpdatesOptions {
  maxPages?: number;
}

export interface FetchAllProactiveUpdatesResponse extends ListProactiveUpdatesResponse {
  /**
   * True when `maxPages` was reached while `next_cursor` was still strictly
   * advancing, meaning the returned list is a capped partial snapshot rather
   * than an exhaustive full snapshot.
   */
  truncated: boolean;
}

/**
 * Fetches all pages of proactive updates from `cursor` forward (following the
 * Hub's `cursor_seq ASC LIMIT N` contract) until `next_cursor` stops advancing
 * or `maxPages` is reached, merging pages and computing unread count across
 * the fetched set. Continues paging across empty pages whose `next_cursor`
 * strictly advances (e.g. when access/expiry filtering empties a page).
 */
export async function fetchAllProactiveUpdates(
  opts: FetchAllProactiveUpdatesOptions = {}
): Promise<FetchAllProactiveUpdatesResponse> {
  const startCursor = opts.cursor ?? 0;
  const limit = opts.limit ?? 50;
  const includeArchived =
    opts.includeArchived !== undefined ? opts.includeArchived : startCursor > 0;
  const maxPages = Math.max(1, opts.maxPages ?? 20);

  let currentCursor = startCursor;
  let accumulated: VoiceProactiveUpdate[] = [];
  let serverTime = '';
  let exhausted = false;

  for (let page = 0; page < maxPages; page++) {
    const res = await fetchProactiveUpdates({
      cursor: currentCursor,
      limit,
      includeArchived,
    });
    serverTime = res.server_time;
    if (res.updates.length > 0) {
      accumulated = reconcileProactiveUpdates(accumulated, res.updates);
    }
    if (res.next_cursor <= currentCursor) {
      currentCursor = Math.max(currentCursor, res.next_cursor);
      exhausted = true;
      break;
    }
    currentCursor = res.next_cursor;
  }

  return {
    updates: accumulated,
    next_cursor: currentCursor,
    server_time: serverTime,
    unread_pending_count: countUnreadPendingUpdates(accumulated),
    truncated: !exhausted,
  };
}

export async function postProactiveUpdateAction(
  updateId: string,
  req: PostUpdateActionRequest
): Promise<PostUpdateActionResponse> {
  const res = await apiFetch(`/api/v1/voice/updates/${encodeURIComponent(updateId)}/action`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
    suppressAccessDeniedToast: true,
  });
  if (!res.ok) {
    throw await toApiError(res, 'Failed to update agent notice.');
  }
  return (await res.json()) as PostUpdateActionResponse;
}

/**
 * Reconciles delta updates into an existing list by ID, preserving the newest
 * revision per item and sorting newest `created_at` first.
 */
export function reconcileProactiveUpdates(
  existing: readonly VoiceProactiveUpdate[],
  delta: readonly VoiceProactiveUpdate[]
): VoiceProactiveUpdate[] {
  const byId = new Map<string, VoiceProactiveUpdate>();
  for (const item of existing) {
    byId.set(item.id, item);
  }
  for (const item of delta) {
    const prev = byId.get(item.id);
    if (
      !prev ||
      item.revision > prev.revision ||
      (item.revision === prev.revision && item.cursor_seq >= prev.cursor_seq)
    ) {
      byId.set(item.id, item);
    }
  }
  return [...byId.values()].sort((a, b) => {
    const timeDiff = Date.parse(b.created_at) - Date.parse(a.created_at);
    if (Number.isFinite(timeDiff) && timeDiff !== 0) return timeDiff;
    return b.cursor_seq - a.cursor_seq;
  });
}

/**
 * Reconciles a full `cursor=0` snapshot against the currently loaded list:
 * items absent from the snapshot are dropped (so revoked/removed cards
 * disappear), while items still present never regress below a newer local
 * revision/cursor_seq (so newer Dismiss / mark_seen actions win over a
 * delayed full read).
 */
export function reconcileFullProactiveSnapshot(
  existing: readonly VoiceProactiveUpdate[],
  snapshot: readonly VoiceProactiveUpdate[]
): VoiceProactiveUpdate[] {
  const existingById = new Map<string, VoiceProactiveUpdate>();
  for (const item of existing) {
    existingById.set(item.id, item);
  }
  const merged = snapshot.map((item) => {
    const prev = existingById.get(item.id);
    if (
      prev &&
      (prev.revision > item.revision ||
        (prev.revision === item.revision && prev.cursor_seq > item.cursor_seq))
    ) {
      return prev;
    }
    return item;
  });
  return merged.sort((a, b) => {
    const timeDiff = Date.parse(b.created_at) - Date.parse(a.created_at);
    if (Number.isFinite(timeDiff) && timeDiff !== 0) return timeDiff;
    return b.cursor_seq - a.cursor_seq;
  });
}

export function countUnreadPendingUpdates(updates: readonly VoiceProactiveUpdate[]): number {
  let count = 0;
  for (const u of updates) {
    if (
      !u.seen_at &&
      (u.delivery_status === 'pending' ||
        u.delivery_status === 'card_only' ||
        u.delivery_status === 'catch_up')
    ) {
      count++;
    }
  }
  return count;
}

export interface VoiceProactiveChromeState {
  readonly installationId: string;
  readonly deviceLabel: string;
  readonly allowAnnouncements: boolean;
  readonly muted: boolean;
  readonly deviceRevision: number;
  readonly deviceLoaded: boolean;
  readonly muteSyncing: boolean;
  readonly muteSyncFailed: boolean;
  readonly unreadPendingCount: number;
  readonly playbackOwnerElsewhere: boolean;
  readonly setSinkIdSupported: boolean;
  readonly selectedOutputSinkId: string;
  readonly outputDevices: readonly VoiceAudioOutputDevice[];
}

type ProactiveBroadcastMessage =
  | {
      type: 'device_state';
      senderTabId: string;
      installationId: string;
      deviceLabel: string;
      allowAnnouncements: boolean;
      muted: boolean;
      revision: number;
      syncFailed: boolean;
    }
  | {
      type: 'updates_changed';
      senderTabId: string;
      unreadPendingCount: number;
    }
  | {
      type: 'playback_claim';
      senderTabId: string;
      installationId: string;
    };

export interface VoiceProactiveWakeDetail {
  readonly kind?: 'update_changed' | 'device_changed' | 'prefs_changed' | 'visibility';
  readonly cursor_seq?: number;
  readonly installation_id?: string;
  readonly action?: string;
  readonly update_id?: string;
  readonly revision?: number;
  readonly reason?: string;
  readonly topic_state?: string;
  readonly device_id?: string;
  readonly session_id?: string;
  readonly session_epoch?: number;
  readonly lease_generation?: number;
}

export type VoiceProactiveListener = (state: VoiceProactiveChromeState) => void;
export type VoiceProactiveWakeListener = (detail: VoiceProactiveWakeDetail) => void;

export class VoiceProactiveStore {
  private readonly tabId: string;
  private readonly storage: Storage | null;
  private channel: BroadcastChannel | null = null;
  private readonly listeners = new Set<VoiceProactiveListener>();
  private readonly wakeListeners = new Set<VoiceProactiveWakeListener>();
  private state: VoiceProactiveChromeState;
  private muteSeq = 0;
  private readonly onSseWake: (event: Event) => void;
  private readonly onVisibilityChange: () => void;
  private readonly liveListenersAttached: boolean;
  private readonly onSilenceLocalPlayback?: (() => void) | undefined;

  constructor(options?: {
    storage?: Storage | null;
    channel?: BroadcastChannel | null;
    setSinkIdSupported?: boolean;
    attachLiveListeners?: boolean;
    onSilenceLocalPlayback?: () => void;
  }) {
    this.tabId = generateInstallationId();
    this.storage = options?.storage !== undefined ? options.storage : safeLocalStorage();
    this.onSilenceLocalPlayback = options?.onSilenceLocalPlayback;
    const installationId = getOrCreateInstallationId(this.storage);
    const setSinkIdSupported =
      options?.setSinkIdSupported !== undefined
        ? options.setSinkIdSupported
        : isOutputSinkSelectionSupported();

    this.state = Object.freeze({
      installationId,
      deviceLabel: 'This device',
      allowAnnouncements: false,
      muted: false,
      deviceRevision: 0,
      deviceLoaded: false,
      muteSyncing: false,
      muteSyncFailed: false,
      unreadPendingCount: 0,
      playbackOwnerElsewhere: false,
      setSinkIdSupported,
      selectedOutputSinkId: getSavedOutputSinkId(this.storage),
      outputDevices: Object.freeze([]),
    });

    if (options?.channel !== undefined) {
      this.channel = options.channel;
    } else if (typeof BroadcastChannel !== 'undefined') {
      try {
        this.channel = new BroadcastChannel(VOICE_PROACTIVE_BROADCAST_CHANNEL);
      } catch {
        this.channel = null;
      }
    }
    if (this.channel) {
      this.channel.onmessage = (event: MessageEvent): void => {
        this.handleBroadcast(event.data as ProactiveBroadcastMessage);
      };
    }

    this.onSseWake = (event: Event): void => {
      const custom = event as CustomEvent<{ data?: VoiceProactiveWakeDetail }>;
      const detail: VoiceProactiveWakeDetail = custom.detail?.data ?? { kind: 'update_changed' };
      this.handleLiveWake(detail);
    };
    this.onVisibilityChange = (): void => {
      if (typeof document !== 'undefined' && document.visibilityState === 'visible') {
        if (!voiceModeEnabled()) return;
        this.handleLiveWake({ kind: 'visibility' });
      }
    };

    this.liveListenersAttached = options?.attachLiveListeners ?? true;
    if (this.liveListenersAttached) {
      stateManager.addEventListener('voice-proactive-wake', this.onSseWake);
      if (typeof document !== 'undefined') {
        document.addEventListener('visibilitychange', this.onVisibilityChange);
      }
    }
  }

  getState(): VoiceProactiveChromeState {
    return this.state;
  }

  subscribe(listener: VoiceProactiveListener): () => void {
    this.listeners.add(listener);
    listener(this.state);
    return () => {
      this.listeners.delete(listener);
    };
  }

  subscribeWake(listener: VoiceProactiveWakeListener): () => void {
    this.wakeListeners.add(listener);
    return () => {
      this.wakeListeners.delete(listener);
    };
  }

  /**
   * Routes a live proactive update signal (such as a WS `session.ready`,
   * `proactive.card`, or `proactive.digest` notification) through the existing
   * authorized wake path so mounted panels refresh authorized cards while
   * unmounted sessions optionally fall back to badge hydration. Never exposes
   * raw WS payload fields.
   */
  notifyLiveUpdateWake(updateId?: string, options?: { hydrateWhenUnmounted?: boolean }): void {
    this.handleLiveWake(
      {
        kind: 'update_changed',
        ...(updateId ? { update_id: updateId } : {}),
      },
      options
    );
  }

  private handleLiveWake(
    detail: VoiceProactiveWakeDetail,
    options?: { hydrateWhenUnmounted?: boolean }
  ): void {
    if (detail.kind === 'device_changed' || detail.kind === 'visibility') {
      void this.hydrateDevicePermission();
    }
    if (this.wakeListeners.size > 0) {
      for (const listener of this.wakeListeners) {
        listener(detail);
      }
    } else if (detail.kind !== 'device_changed' && options?.hydrateWhenUnmounted !== false) {
      void this.hydrateUnreadCount();
    }
  }

  dispose(): void {
    this.listeners.clear();
    this.wakeListeners.clear();
    if (this.liveListenersAttached) {
      stateManager.removeEventListener('voice-proactive-wake', this.onSseWake);
      if (typeof document !== 'undefined') {
        document.removeEventListener('visibilitychange', this.onVisibilityChange);
      }
    }
    if (this.channel) {
      this.channel.onmessage = null;
      try {
        this.channel.close();
      } catch {
        // Ignore already-closed channel.
      }
      this.channel = null;
    }
  }

  private setState(patch: Partial<VoiceProactiveChromeState>): void {
    this.state = Object.freeze({ ...this.state, ...patch });
    for (const listener of this.listeners) {
      listener(this.state);
    }
  }

  private postBroadcast(msg: ProactiveBroadcastMessage): void {
    try {
      this.channel?.postMessage(msg);
    } catch {
      // Ignore closed or unavailable BroadcastChannel.
    }
  }

  private handleBroadcast(msg: ProactiveBroadcastMessage | null | undefined): void {
    if (!msg || typeof msg !== 'object' || msg.senderTabId === this.tabId) return;
    if (msg.type === 'device_state') {
      if (msg.installationId !== this.state.installationId) return;
      if (msg.muted) {
        this.silenceLocalPlayback();
      }
      this.setState({
        deviceLabel: msg.deviceLabel || this.state.deviceLabel,
        allowAnnouncements: msg.allowAnnouncements,
        muted: msg.muted,
        deviceRevision: Math.max(this.state.deviceRevision, msg.revision),
        deviceLoaded: true,
        muteSyncFailed: msg.syncFailed,
      });
    } else if (msg.type === 'updates_changed') {
      this.setState({ unreadPendingCount: Math.max(0, msg.unreadPendingCount) });
    } else if (msg.type === 'playback_claim') {
      this.silenceLocalPlayback();
      this.setState({ playbackOwnerElsewhere: true });
    }
  }

  private silenceLocalPlayback(): void {
    if (this.onSilenceLocalPlayback) {
      this.onSilenceLocalPlayback();
      return;
    }
    getLoadedVoiceControllerModule()?.getVoiceController().stopPlayback('device_muted');
  }

  async hydrateDevicePermission(): Promise<VoiceDevicePermission | null> {
    try {
      const perm = await fetchDevicePermission(this.state.installationId);
      // Do not overwrite an un-synced local mute with stale server state.
      if (!this.state.muteSyncFailed && !this.state.muteSyncing) {
        this.setState({
          deviceLabel: perm.device_label || this.state.deviceLabel,
          allowAnnouncements: perm.allow_announcements,
          muted: perm.muted,
          deviceRevision: perm.revision,
          deviceLoaded: true,
        });
      } else {
        this.setState({
          deviceRevision: Math.max(this.state.deviceRevision, perm.revision),
          deviceLoaded: true,
        });
      }
      return perm;
    } catch {
      return null;
    }
  }

  async hydrateUnreadCount(): Promise<number | null> {
    try {
      const res = await fetchAllProactiveUpdates({ cursor: 0, limit: 50, includeArchived: false });
      this.setState({ unreadPendingCount: res.unread_pending_count });
      return res.unread_pending_count;
    } catch {
      return null;
    }
  }

  applyDevicePermissionFromServer(perm: VoiceDevicePermission, broadcast = true): void {
    if (perm.installation_id !== this.state.installationId) return;
    if (perm.muted || !perm.allow_announcements) {
      this.silenceLocalPlayback();
    }
    this.setState({
      deviceLabel: perm.device_label || this.state.deviceLabel,
      allowAnnouncements: perm.allow_announcements,
      muted: perm.muted,
      deviceRevision: perm.revision,
      deviceLoaded: true,
      muteSyncing: false,
      muteSyncFailed: false,
    });
    if (broadcast) {
      this.postBroadcast({
        type: 'device_state',
        senderTabId: this.tabId,
        installationId: this.state.installationId,
        deviceLabel: this.state.deviceLabel,
        allowAnnouncements: this.state.allowAnnouncements,
        muted: this.state.muted,
        revision: this.state.deviceRevision,
        syncFailed: false,
      });
    }
  }

  setUnreadPendingCount(count: number, broadcast = true): void {
    const clamped = Math.max(0, count);
    if (clamped === this.state.unreadPendingCount) return;
    this.setState({ unreadPendingCount: clamped });
    if (broadcast) {
      this.postBroadcast({
        type: 'updates_changed',
        senderTabId: this.tabId,
        unreadPendingCount: clamped,
      });
    }
  }

  setPlaybackOwnerElsewhere(elsewhere: boolean): void {
    if (elsewhere === this.state.playbackOwnerElsewhere) return;
    this.setState({ playbackOwnerElsewhere: elsewhere });
  }

  /**
   * Claims playback ownership for this tab via VoiceController's continuity
   * lease and notifies sibling tabs so they yield audio without ever
   * activating the microphone.
   */
  claimListenHere(invokeController = true): void {
    this.setState({ playbackOwnerElsewhere: false });
    this.postBroadcast({
      type: 'playback_claim',
      senderTabId: this.tabId,
      installationId: this.state.installationId,
    });
    if (invokeController) {
      void getLoadedVoiceControllerModule()?.getVoiceController().claimPlaybackHere();
    }
  }

  /**
   * Applies server-driven proactive state from `session.ready` without
   * overwriting an unsynced local mute.
   */
  applySessionReadyProactive(info: {
    deviceAnnouncementsAllowed?: boolean;
    deviceMuted?: boolean;
    pendingCount?: number;
  }): void {
    const canUpdateDevice = !this.state.muteSyncFailed && !this.state.muteSyncing;
    const patch: Partial<VoiceProactiveChromeState> = {
      ...(typeof info.pendingCount === 'number' && info.pendingCount >= 0
        ? { unreadPendingCount: info.pendingCount }
        : {}),
      ...(canUpdateDevice && typeof info.deviceAnnouncementsAllowed === 'boolean'
        ? { allowAnnouncements: info.deviceAnnouncementsAllowed }
        : {}),
      ...(canUpdateDevice && typeof info.deviceMuted === 'boolean'
        ? { muted: info.deviceMuted }
        : {}),
    };
    if (Object.keys(patch).length > 0) {
      this.setState(patch);
    }
  }

  /**
   * Immediately toggles local mute across all tabs of this browser profile via
   * BroadcastChannel before the HTTP PUT resolves. On HTTP failure, keeps the
   * local mute active and sets `muteSyncFailed: true` for "Muted here · Retry sync".
   */
  async toggleLocalMute(): Promise<boolean> {
    const nextMuted = !this.state.muted;
    return this.syncLocalMute(nextMuted);
  }

  async retryMuteSync(): Promise<boolean> {
    return this.syncLocalMute(this.state.muted);
  }

  private async syncLocalMute(nextMuted: boolean): Promise<boolean> {
    const seq = ++this.muteSeq;
    if (nextMuted) {
      this.silenceLocalPlayback();
    }
    this.setState({
      muted: nextMuted,
      muteSyncing: true,
      muteSyncFailed: false,
    });
    this.postBroadcast({
      type: 'device_state',
      senderTabId: this.tabId,
      installationId: this.state.installationId,
      deviceLabel: this.state.deviceLabel,
      allowAnnouncements: this.state.allowAnnouncements,
      muted: nextMuted,
      revision: this.state.deviceRevision,
      syncFailed: false,
    });

    try {
      const saved = await this.saveMuteWithConflictRetry(nextMuted);
      if (seq !== this.muteSeq) return true;
      this.applyDevicePermissionFromServer(saved, true);
      return true;
    } catch {
      if (seq !== this.muteSeq) return false;
      this.setState({
        muteSyncing: false,
        muteSyncFailed: true,
      });
      this.postBroadcast({
        type: 'device_state',
        senderTabId: this.tabId,
        installationId: this.state.installationId,
        deviceLabel: this.state.deviceLabel,
        allowAnnouncements: this.state.allowAnnouncements,
        muted: nextMuted,
        revision: this.state.deviceRevision,
        syncFailed: true,
      });
      return false;
    }
  }

  private async saveMuteWithConflictRetry(nextMuted: boolean): Promise<VoiceDevicePermission> {
    try {
      return await saveDevicePermission(this.state.installationId, {
        device_label: this.state.deviceLabel,
        allow_announcements: this.state.allowAnnouncements,
        muted: nextMuted,
        expected_revision: this.state.deviceRevision,
      });
    } catch (err) {
      if (err instanceof VoiceProactiveApiError && err.isRevisionConflict) {
        const latest = await fetchDevicePermission(this.state.installationId);
        return await saveDevicePermission(this.state.installationId, {
          device_label: latest.device_label || this.state.deviceLabel,
          allow_announcements: latest.allow_announcements,
          muted: nextMuted,
          expected_revision: latest.revision,
        });
      }
      throw err;
    }
  }

  async refreshOutputDevices(): Promise<readonly VoiceAudioOutputDevice[]> {
    if (!this.state.setSinkIdSupported) {
      this.setState({ outputDevices: Object.freeze([]) });
      return [];
    }
    const devices = await enumerateAudioOutputDevices();
    this.setState({ outputDevices: Object.freeze(devices) });
    return devices;
  }

  selectOutputSink(sinkId: string): void {
    saveOutputSinkId(sinkId, this.storage);
    this.setState({ selectedOutputSinkId: sinkId });
    void getLoadedVoiceControllerModule()?.getVoiceController().setOutputSink(sinkId);
  }
}

let singletonStore: VoiceProactiveStore | null = null;

export function getVoiceProactiveStore(): VoiceProactiveStore {
  singletonStore ??= new VoiceProactiveStore();
  return singletonStore;
}

/** @internal test-only: resets the proactive store singleton. */
export function resetVoiceProactiveStoreForTests(): void {
  singletonStore?.dispose();
  singletonStore = null;
}
