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
 * Stateful offline mock Hub for the Voice proactive updates Stage 1 suite.
 * Installed at the BrowserContext level so sibling tabs share localStorage,
 * BroadcastChannel('scion-voice-proactive'), and authoritative Hub revisions.
 */

import type { BrowserContext, Page, Route } from '@playwright/test';
import type {
  PutDevicePermissionRequest,
  PutProactivePreferencesRequest,
  PostUpdateActionRequest,
  VoiceDevicePermission,
  VoiceProactivePreferences,
  VoiceProactiveUpdate,
} from '../../src/client/voice-proactive.js';

export const NOW = '2026-12-23T14:42:00Z';

export function makeDefaultPrefs(
  over: Partial<VoiceProactivePreferences> = {}
): VoiceProactivePreferences {
  return {
    owner_user_id: 'user-1',
    enabled: false,
    delivery_mode: 'cards_only',
    allowed_project_ids: [],
    project_scope: 'none',
    allowed_agent_ids: [],
    agent_scope: 'all_in_projects',
    muted_agent_ids: [],
    allowed_categories: ['blocker', 'completion', 'decision'],
    quiet_hours_enabled: false,
    quiet_start_minute: null,
    quiet_end_minute: null,
    quiet_timezone: '',
    revision: 1,
    updated_at: NOW,
    timezone_verified: false,
    ...over,
  };
}

export function makeSampleUpdate(over: Partial<VoiceProactiveUpdate> = {}): VoiceProactiveUpdate {
  return {
    id: '11111111-1111-4111-8111-111111111111',
    owner_user_id: 'user-1',
    source_key: 'message:22222222-2222-4222-8222-222222222222',
    source_message_id: '22222222-2222-4222-8222-222222222222',
    source_conversation_id: 'dm:agent:33333333-3333-4333-8333-333333333333:user:user-1',
    project_id: '44444444-4444-4444-8444-444444444444',
    sender_agent_id: '33333333-3333-4333-8333-333333333333',
    sender_agent_slug: 'Build',
    project_slug: 'Atlas',
    category: 'blocker',
    topic_revision: 1,
    topic_state: 'open',
    summary: 'The release is blocked on a failing integration test.',
    delivery_status: 'card_only',
    snooze_next_session: false,
    claimed_lease_gen: 0,
    attempt_state: 'none',
    cursor_seq: 10,
    revision: 1,
    created_at: NOW,
    updated_at: NOW,
    expires_at: '2026-12-30T14:42:00Z',
    ...over,
  };
}

export class ProactiveMockHub {
  prefs: VoiceProactivePreferences;
  devices = new Map<string, VoiceDevicePermission>();
  updates: VoiceProactiveUpdate[];
  cursorSeq = 20;

  failNextPrefsPutStatus: number | null = null;
  failNextDevicePutStatus: number | null = null;
  failNextUpdatesGetStatus: number | null = null;
  failNextActionPostStatus: { status: number; code: string } | null = null;
  devicePutRequests: Array<{ installationId: string; body: PutDevicePermissionRequest }> = [];
  actionRequests: Array<{ id: string; body: PostUpdateActionRequest }> = [];

  constructor(opts?: {
    prefs?: Partial<VoiceProactivePreferences>;
    updates?: VoiceProactiveUpdate[];
  }) {
    this.prefs = makeDefaultPrefs(opts?.prefs);
    this.updates = opts?.updates ? [...opts.updates] : [makeSampleUpdate()];
  }

  getOrCreateDevice(installationId: string): VoiceDevicePermission {
    let dev = this.devices.get(installationId);
    if (!dev) {
      dev = {
        owner_user_id: 'user-1',
        installation_id: installationId,
        device_label: 'This device',
        allow_announcements: false,
        muted: false,
        revision: 0,
      };
      this.devices.set(installationId, dev);
    }
    return dev;
  }

  pushNewUpdate(over: Partial<VoiceProactiveUpdate>): VoiceProactiveUpdate {
    const seq = ++this.cursorSeq;
    const item = makeSampleUpdate({
      id: `99999999-9999-4999-8999-${String(seq).padStart(12, '0')}`,
      source_key: `message:msg-${seq}`,
      source_message_id: `msg-${seq}`,
      cursor_seq: seq,
      revision: 1,
      ...over,
    });
    this.updates = [item, ...this.updates];
    return item;
  }

  async emitSseWake(
    page: Page,
    kind: 'update_changed' | 'device_changed' | 'prefs_changed' = 'update_changed'
  ): Promise<void> {
    await page.evaluate(
      ({ wakeKind, seq }) => {
        const w = window as unknown as {
          __proactiveMockEventSources?: Array<{
            dispatchEvent: (ev: Event) => boolean;
          }>;
        };
        const sources = w.__proactiveMockEventSources ?? [];
        const payload = JSON.stringify({
          subject: 'user.user-1.voice.proactive',
          data: { kind: wakeKind, cursor_seq: seq },
        });
        for (const es of sources) {
          es.dispatchEvent(new MessageEvent('update', { data: payload }));
        }
      },
      { wakeKind: kind, seq: this.cursorSeq }
    );
  }

  async handleRoute(route: Route): Promise<void> {
    const req = route.request();
    const url = new URL(req.url());
    const path = url.pathname;
    const method = req.method();

    if (path === '/auth/me') {
      await route.fulfill({
        json: {
          id: 'user-1',
          email: 'owner@example.test',
          displayName: 'Owner',
          role: 'admin',
          preferences: { voiceMode: 'toggle_talk' },
        },
      });
      return;
    }

    if (path === '/api/v1/experiments') {
      await route.fulfill({ json: { experiments: { 'hub.voice_mode': true } } });
      return;
    }

    if (path === '/api/v1/system/status') {
      await route.fulfill({ json: { complete: true } });
      return;
    }

    if (path === '/api/v1/voice/voices') {
      await route.fulfill({
        json: {
          provider: 'gemini',
          status: 'ready',
          hub_default_voice: 'Kore',
          effective_voice: 'Kore',
          effective_source: 'hub',
          voices: [{ id: 'Kore', display_name: 'Kore' }],
        },
      });
      return;
    }

    if (path === '/api/v1/projects') {
      await route.fulfill({
        json: {
          projects: [
            { id: '44444444-4444-4444-8444-444444444444', name: 'Atlas', slug: 'atlas' },
            { id: '55555555-5555-4555-8555-555555555555', name: 'Orion', slug: 'orion' },
          ],
        },
      });
      return;
    }

    if (path === '/api/v1/agents') {
      await route.fulfill({
        json: {
          agents: [
            { id: '33333333-3333-4333-8333-333333333333', name: 'Build', slug: 'build' },
            { id: '66666666-6666-4666-8666-666666666666', name: 'Design', slug: 'design' },
          ],
        },
      });
      return;
    }

    if (path === '/api/v1/delegate/replies') {
      await route.fulfill({ json: { replies: [] } });
      return;
    }

    if (path === '/api/v1/delegate/interactions') {
      await route.fulfill({ json: { dispatches: [], completedReplies: [] } });
      return;
    }

    // GET / PUT /api/v1/voice/proactive/preferences
    if (path === '/api/v1/voice/proactive/preferences') {
      if (method === 'GET') {
        await route.fulfill({ json: this.prefs });
        return;
      }
      if (method === 'PUT') {
        if (this.failNextPrefsPutStatus !== null) {
          const status = this.failNextPrefsPutStatus;
          this.failNextPrefsPutStatus = null;
          await route.fulfill({
            status,
            json: { error: { code: 'internal_error', message: 'Temporary server error' } },
          });
          return;
        }
        const body = req.postDataJSON() as PutProactivePreferencesRequest;
        if (body.expected_revision !== this.prefs.revision) {
          await route.fulfill({
            status: 409,
            json: {
              error: {
                code: 'revision_conflict',
                message: 'preferences were modified concurrently; reload and retry',
              },
            },
          });
          return;
        }
        this.prefs = {
          ...this.prefs,
          enabled: body.enabled,
          delivery_mode: body.delivery_mode,
          allowed_project_ids: body.allowed_project_ids,
          project_scope: body.project_scope,
          allowed_agent_ids: body.allowed_agent_ids,
          agent_scope: body.agent_scope,
          muted_agent_ids: body.muted_agent_ids,
          allowed_categories: body.allowed_categories,
          quiet_hours_enabled: body.quiet_hours_enabled,
          quiet_start_minute: body.quiet_start_minute ?? null,
          quiet_end_minute: body.quiet_end_minute ?? null,
          quiet_timezone: body.quiet_timezone,
          timezone_verified:
            Boolean(body.quiet_timezone && body.quiet_timezone.includes('/')) ||
            body.quiet_timezone === 'UTC',
          revision: this.prefs.revision + 1,
          updated_at: NOW,
        };
        await route.fulfill({ json: this.prefs });
        return;
      }
    }

    // GET / PUT /api/v1/voice/proactive/devices/{installationId}
    const devMatch = /^\/api\/v1\/voice\/proactive\/devices\/([^/]+)$/.exec(path);
    if (devMatch) {
      const installationId = decodeURIComponent(devMatch[1]);
      if (method === 'GET') {
        await route.fulfill({ json: this.getOrCreateDevice(installationId) });
        return;
      }
      if (method === 'PUT') {
        const body = req.postDataJSON() as PutDevicePermissionRequest;
        this.devicePutRequests.push({ installationId, body });
        if (this.failNextDevicePutStatus !== null) {
          const status = this.failNextDevicePutStatus;
          this.failNextDevicePutStatus = null;
          await route.fulfill({
            status,
            json: { error: { code: 'internal_error', message: 'Device sync failed' } },
          });
          return;
        }
        const current = this.getOrCreateDevice(installationId);
        if (body.expected_revision !== current.revision) {
          await route.fulfill({
            status: 409,
            json: {
              error: {
                code: 'revision_conflict',
                message: 'device permission was modified concurrently',
              },
            },
          });
          return;
        }
        const saved: VoiceDevicePermission = {
          ...current,
          device_label: body.device_label || current.device_label,
          allow_announcements: body.allow_announcements,
          muted: body.muted,
          revision: current.revision + 1,
          updated_at: NOW,
        };
        this.devices.set(installationId, saved);
        await route.fulfill({ json: saved });
        return;
      }
    }

    // GET /api/v1/voice/updates
    if (path === '/api/v1/voice/updates' && method === 'GET') {
      if (this.failNextUpdatesGetStatus !== null) {
        const status = this.failNextUpdatesGetStatus;
        this.failNextUpdatesGetStatus = null;
        await route.fulfill({
          status,
          json: { error: { code: 'internal_error', message: 'Failed to load updates' } },
        });
        return;
      }
      const cursor = Number(url.searchParams.get('cursor') ?? '0');
      const rawLimit = Number(url.searchParams.get('limit') ?? '50');
      const limit =
        Number.isFinite(rawLimit) && rawLimit > 0 ? Math.min(200, Math.floor(rawLimit)) : 50;
      const includeArchived = url.searchParams.get('include_archived') === 'true';
      const filtered = this.updates
        .filter((u) => {
          if (cursor > 0 && u.cursor_seq <= cursor) return false;
          if (
            !includeArchived &&
            (u.delivery_status === 'dismissed' ||
              u.delivery_status === 'resolved' ||
              u.delivery_status === 'superseded' ||
              u.delivery_status === 'expired')
          ) {
            return false;
          }
          return true;
        })
        .sort((a, b) => a.cursor_seq - b.cursor_seq)
        .slice(0, limit);
      const nextCursor = filtered.reduce((m, u) => Math.max(m, u.cursor_seq), cursor);
      await route.fulfill({
        json: {
          updates: filtered,
          next_cursor: nextCursor,
          server_time: NOW,
          unread_pending_count: filtered.filter(
            (u) =>
              !u.seen_at &&
              (u.delivery_status === 'pending' ||
                u.delivery_status === 'card_only' ||
                u.delivery_status === 'catch_up')
          ).length,
        },
      });
      return;
    }

    // POST /api/v1/voice/updates/{id}/action
    const actionMatch = /^\/api\/v1\/voice\/updates\/([^/]+)\/action$/.exec(path);
    if (actionMatch && method === 'POST') {
      const id = decodeURIComponent(actionMatch[1]);
      const body = req.postDataJSON() as PostUpdateActionRequest;
      this.actionRequests.push({ id, body });

      if (this.failNextActionPostStatus !== null) {
        const fail = this.failNextActionPostStatus;
        this.failNextActionPostStatus = null;
        await route.fulfill({
          status: fail.status,
          json: { error: { code: fail.code, message: 'Conflict' } },
        });
        return;
      }

      const idx = this.updates.findIndex((u) => u.id === id);
      if (idx === -1) {
        await route.fulfill({
          status: 404,
          json: { error: { code: 'not_found', message: 'not found' } },
        });
        return;
      }
      const existing = this.updates[idx];
      if (body.expected_revision !== existing.revision) {
        await route.fulfill({
          status: 409,
          json: { error: { code: 'revision_conflict', message: 'stale revision' } },
        });
        return;
      }

      const next: VoiceProactiveUpdate = {
        ...existing,
        revision: existing.revision + 1,
        cursor_seq: ++this.cursorSeq,
        updated_at: NOW,
      };
      if (body.action === 'mark_seen') {
        next.seen_at = NOW;
      } else if (body.action === 'later') {
        next.delivery_status = 'snoozed';
        next.snooze_next_session = body.later_mode === 'next_session';
      } else if (body.action === 'dismiss') {
        next.delivery_status = 'dismissed';
        next.dismissed_at = NOW;
      } else if (body.action === 'undo_dismiss') {
        next.delivery_status = 'card_only';
        next.dismissed_at = null;
      } else if (body.action === 'mute_source') {
        next.acted_on_at = NOW;
        if (!this.prefs.muted_agent_ids.includes(existing.sender_agent_id)) {
          this.prefs = {
            ...this.prefs,
            muted_agent_ids: [...this.prefs.muted_agent_ids, existing.sender_agent_id],
            revision: this.prefs.revision + 1,
          };
        }
      } else if (body.action === 'play') {
        next.acted_on_at = NOW;
      }

      this.updates[idx] = next;
      await route.fulfill({
        json: {
          update: next,
          ...(body.action === 'mute_source' ? { preferences_revision: this.prefs.revision } : {}),
        },
      });
      return;
    }

    await route.fulfill({ json: {} });
  }
}

export async function installProactiveMockHub(
  context: BrowserContext,
  opts?: {
    prefs?: Partial<VoiceProactivePreferences>;
    updates?: VoiceProactiveUpdate[];
    disableSetSinkId?: boolean;
  }
): Promise<ProactiveMockHub> {
  const hub = new ProactiveMockHub(opts);

  await context.addInitScript(
    ({ disableSetSinkId }) => {
      window.localStorage.setItem('scion-theme', 'light');
      window.__SCION_FEATURES__ = { 'hub.voice_mode': true };
      const mockSources: EventTarget[] = [];
      (
        window as unknown as { __proactiveMockEventSources?: EventTarget[] }
      ).__proactiveMockEventSources = mockSources;
      window.EventSource = class extends EventTarget {
        onopen: (() => void) | null = null;
        onerror: (() => void) | null = null;
        readyState = 1;
        constructor() {
          super();
          mockSources.push(this);
          queueMicrotask(() => this.onopen?.());
        }
        close(): void {
          const idx = mockSources.indexOf(this);
          if (idx >= 0) mockSources.splice(idx, 1);
        }
      } as unknown as typeof EventSource;

      if (disableSetSinkId) {
        Object.defineProperty(HTMLMediaElement.prototype, 'setSinkId', {
          value: undefined,
          configurable: true,
        });
      }
    },
    { disableSetSinkId: Boolean(opts?.disableSetSinkId) }
  );

  await context.route('**/auth/me', (route) => hub.handleRoute(route));
  await context.route('**/api/**', (route) => hub.handleRoute(route));
  return hub;
}
