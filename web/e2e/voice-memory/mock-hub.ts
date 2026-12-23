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
 * Simulated Hub for the Voice Mode sparse long-term user memory E2E suite
 * (ptone/scion#12551, BM1-BM7).
 *
 * OFFLINE SIMULATOR ONLY: zero paid provider calls, zero live credentials,
 * zero raw chat or microphone audio. Intercepts HTTP (/api/v1/voice/memory*,
 * /auth/me, /api/v1/projects, /api/v1/voice/voices, /api/v1/delegate/*),
 * EventSource SSE (user.user-1.voice.memory), and WebSocket (/api/v1/voice/ws).
 */

import type { Page, Route, WebSocketRoute } from '@playwright/test';
import type { VoiceMemoryEntry } from '../../src/client/voice-memory-api.js';

export const EXT_SUBPROTOCOL = 'scion.voice.v1.ext';
export const NOW = '2026-12-22T22:41:00Z';
export const REPLY_TIME = '2026-12-22T22:10:00Z';
export const USER_ID = 'user-1';
export const ALPHA_PROJECT_ID = 'proj-alpha';

export interface ClientMessage {
  type: string;
  action?: string;
  proposal_id?: string;
  message_id?: string;
  [key: string]: unknown;
}

export interface RecordedRequest {
  method: string;
  path: string;
  body: Record<string, unknown> | null;
}

export interface MockMemoryHubOptions {
  initialEntries?: VoiceMemoryEntry[];
  initialPaused?: boolean;
  initialVersion?: number;
  limit?: number;
  failLoad?: boolean;
  initialWsMemoryState?: 'active' | 'paused' | 'empty' | 'degraded_slow' | 'unavailable';
}

export function makeEntry(overrides: Partial<VoiceMemoryEntry> & { id: string }): VoiceMemoryEntry {
  const scope = overrides.scope ?? 'global';
  const key = overrides.key ?? 'release team';
  const value = overrides.value ?? 'Atlas';
  return {
    id: overrides.id,
    scope,
    project_id: scope === 'project' ? (overrides.project_id ?? ALPHA_PROJECT_ID) : undefined,
    project_label: scope === 'project' ? (overrides.project_label ?? 'Alpha') : undefined,
    scope_label: overrides.scope_label ?? (scope === 'project' ? 'Alpha' : 'Global'),
    kind: overrides.kind ?? 'alias',
    key,
    value,
    display_text: overrides.display_text ?? `${key} → ${value}`,
    ref_kind: overrides.ref_kind ?? 'none',
    ref_id: overrides.ref_id,
    ref_label: overrides.ref_label,
    source_kind: overrides.source_kind ?? 'voice_confirmed',
    pinned: overrides.pinned ?? false,
    expires_at: overrides.expires_at,
    revision: overrides.revision ?? 1,
    access_status: overrides.access_status ?? 'active',
    created_at: overrides.created_at ?? '2026-12-22T20:00:00Z',
    updated_at: overrides.updated_at ?? '2026-12-22T20:00:00Z',
  };
}

/**
 * Shared stateful simulated Hub that can back one or more Chromium tabs in the
 * same BrowserContext (e.g. for BM6 cross-tab SSE sync).
 */
export class MockMemoryHub {
  readonly pages: Page[] = [];
  readonly sockets: WebSocketRoute[] = [];
  readonly receivedWs: ClientMessage[] = [];
  readonly requests: RecordedRequest[] = [];

  entries: VoiceMemoryEntry[] = [];
  paused: boolean;
  memoryVersion: number;
  limit: number;
  failLoad: boolean;
  initialWsMemoryState?: 'active' | 'paused' | 'empty' | 'degraded_slow' | 'unavailable';

  /** Proposal IDs accepted by POST /api/v1/voice/memory (simulates Hub-local verification). */
  readonly validProposals = new Set<string>();
  /** Proposal IDs explicitly canceled via card.action. */
  readonly canceledProposals = new Set<string>();

  /** Optional custom handler for card.action retry_memory (e.g. racing Pause). */
  onRetryMemory?: (ws: WebSocketRoute, msg: ClientMessage) => void;

  /** When true, SSE broadcasts are suppressed to simulate a reconnect gap (BM6). */
  suppressSse = false;

  private sessionCounter = 0;
  private idCounter = 100;

  constructor(opts: MockMemoryHubOptions = {}) {
    this.entries = (opts.initialEntries ?? []).map((e) => ({ ...e }));
    this.paused = opts.initialPaused ?? false;
    this.memoryVersion = opts.initialVersion ?? (this.entries.length > 0 ? 1 : 0);
    this.limit = opts.limit ?? 20;
    this.failLoad = opts.failLoad ?? false;
    this.initialWsMemoryState = opts.initialWsMemoryState;
  }

  wsActions(action: string): ClientMessage[] {
    return this.receivedWs.filter((m) => m.type === 'card.action' && m.action === action);
  }

  sendWs(msg: Record<string, unknown>): void {
    const sock = this.sockets[this.sockets.length - 1];
    if (!sock) throw new Error('no voice socket attached');
    sock.send(JSON.stringify({ v: 1, epoch: 1, ...msg }));
  }

  /** Pushes an SSE update event to every attached tab (unless suppressed). */
  async broadcastSseMemoryChanged(reason: string): Promise<void> {
    if (this.suppressSse) return;
    const payload = JSON.stringify({
      subject: `user.${USER_ID}.voice.memory`,
      data: {
        user_id: USER_ID,
        memory_version: this.memoryVersion,
        reason,
      },
    });
    for (const page of this.pages) {
      if (page.isClosed()) continue;
      await page.evaluate((raw) => {
        const w = window as unknown as { __MOCK_SSE_DISPATCH__?: (data: string) => void };
        w.__MOCK_SSE_DISPATCH__?.(raw);
      }, payload);
    }
  }

  /** Simulates SSE reconnect on a specific page (triggers stateManager catch-up). */
  async triggerSseReconnect(page: Page): Promise<void> {
    const payload = JSON.stringify({
      subject: `user.${USER_ID}.voice.memory`,
      data: {
        user_id: USER_ID,
        memory_version: this.memoryVersion,
        reason: 'reconnect_sync',
      },
    });
    await page.evaluate((raw) => {
      const w = window as unknown as {
        __MOCK_SSE_RECONNECT__?: () => void;
        __MOCK_SSE_DISPATCH__?: (data: string) => void;
      };
      w.__MOCK_SSE_RECONNECT__?.();
      w.__MOCK_SSE_DISPATCH__?.(raw);
    }, payload);
  }

  attachWs(ws: WebSocketRoute): void {
    this.sockets.push(ws);
    const sessionId = `vs_mem_sim_${++this.sessionCounter}`;
    ws.onMessage((raw) => {
      if (typeof raw !== 'string') return;
      const msg = JSON.parse(raw) as ClientMessage;
      this.receivedWs.push(msg);

      if (msg.type === 'session.hello') {
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'session.ready',
            session_id: sessionId,
            epoch: 1,
            audio: {
              encoding: 'pcm16',
              sample_rate_hz: 24000,
              channels: 1,
              frame_duration_ms: 20,
            },
            capabilities: ['continuity', 'memory', 'recall'],
            credit_window_frames: 12,
            idle_timeout_ms: 60000,
            pending_count: 0,
            reconciled: true,
          })
        );
        const state =
          this.initialWsMemoryState ??
          (this.paused ? 'paused' : this.entries.length > 0 ? 'active' : 'empty');
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'memory.status',
            epoch: 1,
            state,
            memory_version: this.memoryVersion,
            loaded_count: state === 'active' ? Math.min(5, this.entries.length) : 0,
            saved_count: this.entries.length,
          })
        );
        return;
      }

      if (msg.type === 'card.action' && msg.action === 'cancel_memory' && msg.proposal_id) {
        this.validProposals.delete(msg.proposal_id);
        this.canceledProposals.add(msg.proposal_id);
        return;
      }

      if (msg.type === 'card.action' && msg.action === 'retry_memory') {
        if (this.onRetryMemory) {
          this.onRetryMemory(ws, msg);
          return;
        }
        const state = this.paused ? 'paused' : this.entries.length > 0 ? 'active' : 'empty';
        ws.send(
          JSON.stringify({
            v: 1,
            type: 'memory.status',
            epoch: 1,
            state,
            memory_version: this.memoryVersion,
            loaded_count: state === 'active' ? Math.min(5, this.entries.length) : 0,
            saved_count: this.entries.length,
          })
        );
      }
    });
  }

  async handleMemoryRoute(route: Route): Promise<void> {
    const req = route.request();
    const method = req.method();
    const url = new URL(req.url());
    const pathname = url.pathname;

    let body: Record<string, unknown> | null = null;
    if (method !== 'GET' && method !== 'DELETE') {
      try {
        body = req.postDataJSON() as Record<string, unknown>;
      } catch {
        body = null;
      }
    }
    this.requests.push({ method, path: pathname, body });

    if (this.failLoad && method === 'GET' && pathname === '/api/v1/voice/memory') {
      await route.fulfill({
        status: 503,
        json: { error: { code: 'memory_unavailable', message: 'memory store unavailable' } },
      });
      return;
    }

    // GET /api/v1/voice/memory
    if (method === 'GET' && pathname === '/api/v1/voice/memory') {
      await route.fulfill({
        status: 200,
        json: {
          memory_version: this.memoryVersion,
          paused: this.paused,
          paused_at: this.paused ? NOW : undefined,
          limit: this.limit,
          startup_limit: 5,
          entries: this.entries,
        },
      });
      return;
    }

    // PUT /api/v1/voice/memory/pause
    if (method === 'PUT' && pathname === '/api/v1/voice/memory/pause') {
      const nextPaused = Boolean(body?.paused);
      this.paused = nextPaused;
      this.memoryVersion += 1;
      await route.fulfill({
        status: 200,
        json: {
          paused: this.paused,
          paused_at: this.paused ? NOW : undefined,
          memory_version: this.memoryVersion,
        },
      });
      await this.broadcastSseMemoryChanged(nextPaused ? 'paused' : 'resumed');
      return;
    }

    // POST /api/v1/voice/memory/clear
    if (method === 'POST' && pathname === '/api/v1/voice/memory/clear') {
      const deletedCount = this.entries.length;
      this.entries = [];
      this.memoryVersion += 1;
      await route.fulfill({
        status: 200,
        json: { deleted_count: deletedCount, memory_version: this.memoryVersion },
      });
      await this.broadcastSseMemoryChanged('cleared');
      return;
    }

    // POST /api/v1/voice/memory
    if (method === 'POST' && pathname === '/api/v1/voice/memory') {
      if (this.paused) {
        await route.fulfill({
          status: 409,
          json: { error: { code: 'memory_paused', message: 'Memory is paused.' } },
        });
        return;
      }

      const proposalId = typeof body?.proposal_id === 'string' ? body.proposal_id : '';
      if (proposalId) {
        if (!this.validProposals.has(proposalId) || this.canceledProposals.has(proposalId)) {
          await route.fulfill({
            status: 409,
            json: {
              error: {
                code: 'proposal_invalidated',
                message: 'This preview expired. Ask Voice to remember it again.',
              },
            },
          });
          return;
        }
      }

      const replaceId = typeof body?.replace_entry_id === 'string' ? body.replace_entry_id : '';
      const replaceRev = typeof body?.replace_revision === 'number' ? body.replace_revision : null;

      if (replaceId) {
        const idx = this.entries.findIndex((e) => e.id === replaceId);
        if (idx === -1) {
          await route.fulfill({
            status: 404,
            json: {
              error: {
                code: 'replace_target_not_found',
                message: 'Replacement target no longer exists.',
              },
              entries: this.entries,
            },
          });
          return;
        }
        if (replaceRev !== this.entries[idx].revision) {
          await route.fulfill({
            status: 409,
            json: {
              error: {
                code: 'version_conflict',
                message: 'Replacement target changed concurrently.',
              },
              entries: this.entries,
            },
          });
          return;
        }
        this.entries.splice(idx, 1);
      } else if (this.entries.length >= this.limit) {
        await route.fulfill({
          status: 409,
          json: {
            error: {
              code: 'memory_limit_reached',
              message: `You've reached the ${this.limit}-memory limit.`,
            },
            entries: this.entries,
          },
        });
        return;
      }

      if (proposalId) {
        this.validProposals.delete(proposalId);
      }

      const scope = body?.scope === 'project' ? 'project' : 'global';
      const key = typeof body?.key === 'string' ? body.key : '';
      const value = typeof body?.value === 'string' ? body.value : '';
      const displayText =
        typeof body?.display_text === 'string' ? body.display_text : `${key} → ${value}`;
      const projectId = typeof body?.project_id === 'string' ? body.project_id : ALPHA_PROJECT_ID;
      const entry = makeEntry({
        id: `mem-${++this.idCounter}`,
        kind: (body?.kind as VoiceMemoryEntry['kind']) ?? 'alias',
        key,
        value,
        display_text: displayText,
        scope,
        project_id: scope === 'project' ? projectId : undefined,
        project_label: scope === 'project' ? 'Alpha' : undefined,
        scope_label: scope === 'project' ? 'Alpha' : 'Global',
        source_kind: proposalId ? 'voice_confirmed' : 'web_manual',
        pinned: Boolean(body?.pinned),
        expires_at: typeof body?.expires_at === 'string' ? body.expires_at : undefined,
        revision: 1,
        created_at: NOW,
        updated_at: NOW,
      });
      this.entries.unshift(entry);
      this.memoryVersion += 1;
      await route.fulfill({
        status: 201,
        json: { entry, memory_version: this.memoryVersion },
      });
      await this.broadcastSseMemoryChanged('created');
      return;
    }

    // PATCH /api/v1/voice/memory/:id
    const idMatch = pathname.match(/^\/api\/v1\/voice\/memory\/([^/]+)$/);
    if (method === 'PATCH' && idMatch) {
      const id = decodeURIComponent(idMatch[1]);
      const idx = this.entries.findIndex((e) => e.id === id);
      if (idx === -1) {
        await route.fulfill({
          status: 404,
          json: { error: { code: 'not_found', message: 'This memory is no longer available.' } },
        });
        return;
      }
      const current = this.entries[idx];
      if (current.access_status === 'inaccessible') {
        await route.fulfill({
          status: 404,
          json: { error: { code: 'not_found', message: 'This memory is no longer available.' } },
        });
        return;
      }
      const expectedRev = Number(body?.expected_revision ?? 0);
      if (expectedRev !== current.revision) {
        await route.fulfill({
          status: 409,
          json: {
            error: {
              code: 'version_conflict',
              message: 'This memory was updated elsewhere.',
            },
            current_entry: current,
          },
        });
        return;
      }
      const nextScope =
        body?.scope === 'project' || body?.scope === 'global' ? body.scope : current.scope;
      const updated: VoiceMemoryEntry = {
        ...current,
        key: typeof body?.key === 'string' ? body.key : current.key,
        value: typeof body?.value === 'string' ? body.value : current.value,
        display_text:
          typeof body?.display_text === 'string' ? body.display_text : current.display_text,
        scope: nextScope,
        project_id:
          nextScope === 'project'
            ? typeof body?.project_id === 'string'
              ? body.project_id
              : (current.project_id ?? ALPHA_PROJECT_ID)
            : undefined,
        project_label: nextScope === 'project' ? 'Alpha' : undefined,
        scope_label: nextScope === 'project' ? 'Alpha' : 'Global',
        pinned: typeof body?.pinned === 'boolean' ? body.pinned : current.pinned,
        expires_at: body?.clear_expires_at
          ? undefined
          : typeof body?.expires_at === 'string'
            ? body.expires_at
            : current.expires_at,
        revision: current.revision + 1,
        updated_at: NOW,
      };
      this.entries[idx] = updated;
      this.memoryVersion += 1;
      await route.fulfill({
        status: 200,
        json: { entry: updated, memory_version: this.memoryVersion },
      });
      await this.broadcastSseMemoryChanged('updated');
      return;
    }

    // DELETE /api/v1/voice/memory/:id
    if (method === 'DELETE' && idMatch) {
      const id = decodeURIComponent(idMatch[1]);
      const idx = this.entries.findIndex((e) => e.id === id);
      if (idx === -1) {
        await route.fulfill({
          status: 404,
          json: { error: { code: 'not_found', message: 'Memory entry not found.' } },
        });
        return;
      }
      this.entries.splice(idx, 1);
      this.memoryVersion += 1;
      await route.fulfill({
        status: 200,
        json: { deleted_id: id, memory_version: this.memoryVersion },
      });
      await this.broadcastSseMemoryChanged('forgotten');
      return;
    }

    await route.fulfill({ status: 404, json: { error: 'not_found' } });
  }
}

export async function attachMockMemoryHub(page: Page, hub: MockMemoryHub): Promise<void> {
  hub.pages.push(page);
  await page.clock.setFixedTime(new Date(NOW));

  await page.addInitScript(() => {
    window.localStorage.setItem('scion-theme', 'light');
    window.__SCION_FEATURES__ = {
      'hub.voice_mode': true,
      'hub.voice_memory': true,
    };

    // Spy on navigator.mediaDevices.getUserMedia so BM7 can assert 0 mic calls.
    const w = window as unknown as {
      __VOICE_MEMORY_GUM_CALLS__: number;
      __MOCK_SSE_INSTANCES__: Array<EventTarget & { onopen: (() => void) | null }>;
      __MOCK_SSE_DISPATCH__: (data: string) => void;
      __MOCK_SSE_RECONNECT__: () => void;
    };
    w.__VOICE_MEMORY_GUM_CALLS__ = 0;
    if (navigator.mediaDevices && typeof navigator.mediaDevices.getUserMedia === 'function') {
      const orig = navigator.mediaDevices.getUserMedia.bind(navigator.mediaDevices);
      navigator.mediaDevices.getUserMedia = (constraints): Promise<MediaStream> => {
        w.__VOICE_MEMORY_GUM_CALLS__ += 1;
        return orig(constraints);
      };
    }

    // Controllable EventSource mock supporting `event: update` SSE delivery and reconnects.
    w.__MOCK_SSE_INSTANCES__ = [];
    w.__MOCK_SSE_DISPATCH__ = (data: string): void => {
      for (const inst of w.__MOCK_SSE_INSTANCES__) {
        inst.dispatchEvent(new MessageEvent('update', { data }));
      }
    };
    w.__MOCK_SSE_RECONNECT__ = (): void => {
      for (const inst of w.__MOCK_SSE_INSTANCES__) {
        inst.onopen?.();
      }
    };

    window.EventSource = class extends EventTarget {
      onopen: (() => void) | null = null;
      onerror: (() => void) | null = null;
      readyState = 1;
      constructor() {
        super();
        w.__MOCK_SSE_INSTANCES__.push(this);
        queueMicrotask(() => this.onopen?.());
      }
      close(): void {
        this.readyState = 2;
      }
    } as unknown as typeof EventSource;
  });

  await page.route('**/api/**', (route) => route.fulfill({ json: {} }));
  await page.route('**/auth/me', (route) =>
    route.fulfill({
      json: {
        id: USER_ID,
        email: 'owner@example.test',
        displayName: 'Owner',
        role: 'admin',
        preferences: {
          voiceActivationMode: 'hotword',
          voiceHotwordPhrases: ['hey scion', 'wake up'],
          voiceTurnDetection: 'manual',
        },
      },
    })
  );
  await page.route('**/api/v1/settings/public', (route) => route.fulfill({ json: {} }));
  await page.route('**/api/v1/experiments', (route) =>
    route.fulfill({
      json: { experiments: { 'hub.voice_mode': true, 'hub.voice_memory': true } },
    })
  );
  await page.route('**/api/v1/system/status', (route) =>
    route.fulfill({ json: { complete: true } })
  );
  await page.route('**/api/v1/projects', (route) =>
    route.fulfill({
      json: {
        projects: [{ id: ALPHA_PROJECT_ID, name: 'Alpha', slug: 'alpha' }],
      },
    })
  );
  await page.route('**/api/v1/voice/voices', (route) =>
    route.fulfill({
      json: {
        provider: 'gemini',
        effective_voice: 'Puck',
        effective_source: 'provider',
        voices: [
          { id: 'Puck', display_name: 'Puck', description: 'Warm neutral', locale: 'en-US' },
          { id: 'Kore', display_name: 'Kore', description: 'Crisp clear', locale: 'en-US' },
        ],
      },
    })
  );
  await page.route('**/api/v1/delegate/replies', (route) =>
    route.fulfill({ json: { replies: [] } })
  );
  await page.route('**/api/v1/delegate/interactions', (route) =>
    route.fulfill({ json: { dispatches: [], completedReplies: [] } })
  );
  await page.route('**/api/v1/voice/memory**', (route) => hub.handleMemoryRoute(route));
  await page.routeWebSocket('**/api/v1/voice/ws', (ws) => hub.attachWs(ws));
}

export async function installMockMemoryHub(
  page: Page,
  opts: MockMemoryHubOptions = {}
): Promise<MockMemoryHub> {
  const hub = new MockMemoryHub(opts);
  await attachMockMemoryHub(page, hub);
  return hub;
}

/** Opens /voice and connects the shared VoiceController without touching the microphone. */
export async function openVoice(page: Page): Promise<void> {
  await page.goto('/voice', { waitUntil: 'domcontentloaded' });
  await page.locator('scion-page-voice').waitFor();
  await connectVoice(page);
}

export async function connectVoice(page: Page): Promise<void> {
  await page.evaluate((negotiated) => {
    const w = window as unknown as { __memoryProtocolPatched?: boolean };
    if (w.__memoryProtocolPatched) return;
    w.__memoryProtocolPatched = true;
    const proto = window.WebSocket.prototype;
    const original = Object.getOwnPropertyDescriptor(proto, 'protocol');
    const assigned = new WeakMap<object, string>();
    Object.defineProperty(proto, 'protocol', {
      configurable: true,
      get(this: WebSocket): string {
        if (String(this.url ?? '').includes('/api/v1/voice/ws')) return negotiated;
        if (assigned.has(this)) return assigned.get(this) ?? '';
        return original?.get ? (original.get.call(this) as string) : '';
      },
      set(this: WebSocket, value: string) {
        assigned.set(this, value);
      },
    });
  }, EXT_SUBPROTOCOL);
  await page.evaluate(
    "import('/src/client/voice-controller.ts').then((m) => m.getVoiceController().connect())"
  );
}

export async function getGumCallCount(page: Page): Promise<number> {
  return page.evaluate(() => {
    const w = window as unknown as { __VOICE_MEMORY_GUM_CALLS__?: number };
    return w.__VOICE_MEMORY_GUM_CALLS__ ?? 0;
  });
}

export const REPLY_SOURCE = {
  ref: 's1',
  kind: 'reply',
  label: 'Atlas · Alpha',
  agent: 'atlas',
  project: 'alpha',
  recorded_at: REPLY_TIME,
  mentions: ['by three'],
  heard: 'played',
  verified_link: true,
  card_ref: { message_id: 'msg_atlas_1', kind: 'reply' },
};
