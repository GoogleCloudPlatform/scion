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

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  countUnreadPendingUpdates,
  fetchAllProactiveUpdates,
  fetchProactiveUpdates,
  formatMinutesToTimeInput,
  getOrCreateInstallationId,
  getSavedOutputSinkId,
  INSTALLATION_ID_STORAGE_KEY,
  LEGACY_PROACTIVE_INSTALLATION_ID_STORAGE_KEY,
  parseTimeInputToMinutes,
  reconcileFullProactiveSnapshot,
  reconcileProactiveUpdates,
  resetVoiceProactiveStoreForTests,
  saveOutputSinkId,
  VoiceProactiveStore,
  type VoiceProactiveUpdate,
} from './voice-proactive.js';
import { VoiceContinuityStorage } from './voice-continuity-storage.js';
import { decodeServerMessage, encodeClientMessage } from './voice-protocol.js';
import * as voiceControllerMod from './voice-controller.js';
import { VoiceController } from './voice-controller.js';
import { loadVoiceController, resetVoiceLoaderForTests } from './voice-controller-loader.js';
import type { VoiceAudioEngine } from './voice-audio.js';

class MemoryStorage implements Storage {
  private map = new Map<string, string>();
  get length(): number {
    return this.map.size;
  }
  clear(): void {
    this.map.clear();
  }
  getItem(key: string): string | null {
    return this.map.get(key) ?? null;
  }
  key(index: number): string | null {
    return [...this.map.keys()][index] ?? null;
  }
  removeItem(key: string): void {
    this.map.delete(key);
  }
  setItem(key: string, value: string): void {
    this.map.set(key, value);
  }
}

class FakeBroadcastChannel {
  static peers = new Map<string, Set<FakeBroadcastChannel>>();
  readonly name: string;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  closed = false;

  constructor(name: string) {
    this.name = name;
    let set = FakeBroadcastChannel.peers.get(name);
    if (!set) {
      set = new Set();
      FakeBroadcastChannel.peers.set(name, set);
    }
    set.add(this);
  }

  postMessage(data: unknown): void {
    if (this.closed) return;
    const set = FakeBroadcastChannel.peers.get(this.name);
    if (!set) return;
    for (const peer of set) {
      if (peer !== this && !peer.closed && peer.onmessage) {
        peer.onmessage({ data } as MessageEvent);
      }
    }
  }

  close(): void {
    this.closed = true;
    FakeBroadcastChannel.peers.get(this.name)?.delete(this);
  }
}

function makeUpdate(over: Partial<VoiceProactiveUpdate> = {}): VoiceProactiveUpdate {
  return {
    id: 'upd-1',
    owner_user_id: 'user-1',
    source_key: 'message:msg-1',
    source_message_id: 'msg-1',
    source_conversation_id: 'conv-1',
    project_id: 'proj-1',
    sender_agent_id: 'agent-1',
    sender_agent_slug: 'Build',
    project_slug: 'Atlas',
    category: 'blocker',
    topic_revision: 1,
    topic_state: 'open',
    summary: 'Release is blocked on a failing test.',
    delivery_status: 'pending',
    snooze_next_session: false,
    claimed_lease_gen: 0,
    attempt_state: 'none',
    cursor_seq: 10,
    revision: 1,
    created_at: '2026-12-23T09:42:00Z',
    updated_at: '2026-12-23T09:42:00Z',
    expires_at: '2026-12-30T09:42:00Z',
    ...over,
  };
}

describe('voice-proactive client state and API', () => {
  let fetchMock: ReturnType<typeof vi.fn<(input: string, init?: RequestInit) => Promise<Response>>>;

  beforeEach(() => {
    FakeBroadcastChannel.peers.clear();
    resetVoiceProactiveStoreForTests();
    fetchMock = vi.fn<(input: string, init?: RequestInit) => Promise<Response>>();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    resetVoiceProactiveStoreForTests();
    resetVoiceLoaderForTests();
    vi.unstubAllGlobals();
  });

  it('generates and persists an opaque vi_<32B base64url> installation_id', () => {
    const storage = new MemoryStorage();
    const first = getOrCreateInstallationId(storage);
    expect(first).toMatch(/^vi_[A-Za-z0-9_-]{43}$/);
    expect(storage.getItem(INSTALLATION_ID_STORAGE_KEY)).toBe(first);

    // Reuses persisted ID across calls/tabs.
    expect(getOrCreateInstallationId(storage)).toBe(first);

    // Replaces corrupted values.
    storage.setItem(INSTALLATION_ID_STORAGE_KEY, 'bad id with spaces');
    const regenerated = getOrCreateInstallationId(storage);
    expect(regenerated).toMatch(/^vi_[A-Za-z0-9_-]{43}$/);
    expect(regenerated).not.toBe(first);
  });

  it('persists output sink ID and converts quiet hours minutes', () => {
    const storage = new MemoryStorage();
    expect(getSavedOutputSinkId(storage)).toBe('');
    saveOutputSinkId('speaker-usb-1', storage);
    expect(getSavedOutputSinkId(storage)).toBe('speaker-usb-1');
    saveOutputSinkId('', storage);
    expect(getSavedOutputSinkId(storage)).toBe('');

    expect(formatMinutesToTimeInput(22 * 60 + 30)).toBe('22:30');
    expect(parseTimeInputToMinutes('07:15')).toBe(7 * 60 + 15);
    expect(parseTimeInputToMinutes('bad')).toBeNull();
  });

  it('passes include_archived=true on delta cursor fetches so transitions reconcile', async () => {
    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          updates: [],
          next_cursor: 5,
          server_time: '2026-12-23T09:45:00Z',
          unread_pending_count: 0,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    await fetchProactiveUpdates({ cursor: 0, limit: 50 });
    expect(fetchMock.mock.calls[0]?.[0]).toBe(
      '/api/v1/voice/updates?limit=50&include_archived=false'
    );

    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          updates: [
            makeUpdate({ id: 'upd-1', delivery_status: 'resolved', revision: 2, cursor_seq: 12 }),
          ],
          next_cursor: 12,
          server_time: '2026-12-23T09:46:00Z',
          unread_pending_count: 0,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    await fetchProactiveUpdates({ cursor: 10, limit: 50 });
    expect(fetchMock.mock.calls[1]?.[0]).toBe(
      '/api/v1/voice/updates?cursor=10&limit=50&include_archived=true'
    );
  });

  it('reconciles delta updates by ID and computes unread pending count', () => {
    const existing = [
      makeUpdate({ id: 'upd-1', delivery_status: 'pending', revision: 1, cursor_seq: 10 }),
      makeUpdate({
        id: 'upd-2',
        delivery_status: 'card_only',
        revision: 1,
        cursor_seq: 11,
        created_at: '2026-12-23T09:43:00Z',
      }),
    ];
    const delta = [
      makeUpdate({ id: 'upd-1', delivery_status: 'dismissed', revision: 2, cursor_seq: 15 }),
      makeUpdate({ id: 'upd-2', delivery_status: 'resolved', revision: 0, cursor_seq: 99 }),
    ];
    const merged = reconcileProactiveUpdates(existing, delta);
    expect(merged.map((u) => `${u.id}:${u.delivery_status}`)).toEqual([
      'upd-2:card_only',
      'upd-1:dismissed',
    ]);
    expect(countUnreadPendingUpdates(merged)).toBe(1);
  });

  it('mutes sibling tabs immediately via BroadcastChannel before HTTP resolves and shows Retry sync on 500', async () => {
    const storage = new MemoryStorage();
    const chA = new FakeBroadcastChannel('scion-voice-proactive') as unknown as BroadcastChannel;
    const chB = new FakeBroadcastChannel('scion-voice-proactive') as unknown as BroadcastChannel;
    const tabA = new VoiceProactiveStore({ storage, channel: chA, setSinkIdSupported: false });
    const tabB = new VoiceProactiveStore({ storage, channel: chB, setSinkIdSupported: false });

    let resolveHttp!: (res: Response) => void;
    fetchMock.mockImplementationOnce(
      () =>
        new Promise<Response>((resolve) => {
          resolveHttp = resolve;
        })
    );

    const pending = tabA.toggleLocalMute();

    // Both tabs are muted immediately before HTTP resolves.
    expect(tabA.getState().muted).toBe(true);
    expect(tabB.getState().muted).toBe(true);
    expect(tabA.getState().muteSyncFailed).toBe(false);

    // HTTP fails with 500 -> both tabs remain muted locally and surface Retry sync.
    resolveHttp(new Response(JSON.stringify({ error: { message: 'boom' } }), { status: 500 }));
    const ok = await pending;
    expect(ok).toBe(false);
    expect(tabA.getState().muted).toBe(true);
    expect(tabA.getState().muteSyncFailed).toBe(true);
    expect(tabB.getState().muted).toBe(true);
    expect(tabB.getState().muteSyncFailed).toBe(true);

    // Retry sync succeeds -> clears muteSyncFailed across tabs.
    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          owner_user_id: 'user-1',
          installation_id: tabA.getState().installationId,
          device_label: 'This device',
          allow_announcements: false,
          muted: true,
          revision: 2,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    const retried = await tabA.retryMuteSync();
    expect(retried).toBe(true);
    expect(tabA.getState().muteSyncFailed).toBe(false);
    expect(tabA.getState().deviceRevision).toBe(2);
    expect(tabB.getState().muteSyncFailed).toBe(false);

    tabA.dispose();
    tabB.dispose();
  });

  it('transfers Listen here playback ownership across tabs via BroadcastChannel', () => {
    const storage = new MemoryStorage();
    const chA = new FakeBroadcastChannel('scion-voice-proactive') as unknown as BroadcastChannel;
    const chB = new FakeBroadcastChannel('scion-voice-proactive') as unknown as BroadcastChannel;
    const tabA = new VoiceProactiveStore({ storage, channel: chA, setSinkIdSupported: true });
    const tabB = new VoiceProactiveStore({ storage, channel: chB, setSinkIdSupported: true });

    expect(tabA.getState().playbackOwnerElsewhere).toBe(false);
    tabB.claimListenHere();
    expect(tabA.getState().playbackOwnerElsewhere).toBe(true);
    expect(tabB.getState().playbackOwnerElsewhere).toBe(false);

    tabA.claimListenHere();
    expect(tabA.getState().playbackOwnerElsewhere).toBe(false);
    expect(tabB.getState().playbackOwnerElsewhere).toBe(true);

    tabA.dispose();
    tabB.dispose();
  });

  it('paginates cursor_seq ASC LIMIT 50 across >50 rows so newest unseen rows are included and counted', async () => {
    const allRows: VoiceProactiveUpdate[] = Array.from({ length: 55 }, (_, i) => {
      const n = i + 1;
      return makeUpdate({
        id: `upd-${n}`,
        sender_agent_slug: `Build-${n}`,
        cursor_seq: n,
        created_at: new Date(Date.UTC(2026, 11, 23, 9, 0, n)).toISOString(),
        seen_at: n <= 50 ? '2026-12-23T09:00:00Z' : null,
        delivery_status: 'card_only',
      });
    });

    fetchMock.mockImplementation((input: string) => {
      const url = new URL(input, 'http://localhost');
      const cursor = Number(url.searchParams.get('cursor') ?? '0');
      const limit = Number(url.searchParams.get('limit') ?? '50');
      const page = allRows
        .filter((u) => u.cursor_seq > cursor)
        .sort((a, b) => a.cursor_seq - b.cursor_seq)
        .slice(0, limit);
      const nextCursor = page.reduce((m, u) => Math.max(m, u.cursor_seq), cursor);
      return Promise.resolve(
        new Response(
          JSON.stringify({
            updates: page,
            next_cursor: nextCursor,
            server_time: '2026-12-23T09:45:00Z',
            unread_pending_count: page.filter((u) => !u.seen_at).length,
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );
    });

    const result = await fetchAllProactiveUpdates({ cursor: 0, limit: 50, includeArchived: false });
    expect(result.updates).toHaveLength(55);
    expect(result.updates[0]?.id).toBe('upd-55');
    expect(result.next_cursor).toBe(55);
    expect(result.unread_pending_count).toBe(5);

    const store = new VoiceProactiveStore({
      storage: new MemoryStorage(),
      channel: null,
      setSinkIdSupported: false,
      attachLiveListeners: false,
    });
    const hydrated = await store.hydrateUnreadCount();
    expect(hydrated).toBe(5);
    expect(store.getState().unreadPendingCount).toBe(5);
    store.dispose();
  });

  it('real VoiceController.stopPlayback flushes playback with mic off and mute silences active playback', async () => {
    const flushPlayback = vi.fn();
    const fakeAudioEngine: VoiceAudioEngine = {
      acquireMicrophone: vi.fn(),
      startCapture: vi.fn(),
      stopCapture: vi.fn(),
      ensurePlayback: vi.fn(),
      enqueuePlaybackFrame: vi.fn(),
      flushPlayback,
      dispose: vi.fn(),
    } as unknown as VoiceAudioEngine;
    const realController = new VoiceController({ audioEngine: fakeAudioEngine });
    await loadVoiceController(() =>
      Promise.resolve({
        ...voiceControllerMod,
        getVoiceController: () => realController,
      })
    );

    const internal = realController as unknown as {
      playbackActive: boolean;
      activePlaybackGeneration: number;
      activePlaybackId: string | null;
    };

    // (a) Stop while playing with mic off flushes playback and clears playbackActive.
    internal.playbackActive = true;
    internal.activePlaybackGeneration = 1;
    internal.activePlaybackId = 'pb-1';
    expect(realController.getState().micState).toBe('mic_off');
    expect(realController.getState().playbackActive).toBe(true);

    realController.stopPlayback('user_stop');
    expect(flushPlayback).toHaveBeenCalledTimes(1);
    expect(flushPlayback).toHaveBeenCalledWith(2);
    expect(realController.getState().playbackActive).toBe(false);
    expect(realController.getState().micState).toBe('mic_off');

    // (b) Toggling mute while playing stops playback via real VoiceController.stopPlayback.
    internal.playbackActive = true;
    internal.activePlaybackGeneration = 2;
    internal.activePlaybackId = 'pb-2';
    fetchMock.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          owner_user_id: 'user-1',
          installation_id: 'vi_test',
          device_label: 'This device',
          allow_announcements: true,
          muted: true,
          revision: 1,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    const store = new VoiceProactiveStore({
      storage: new MemoryStorage(),
      channel: null,
      setSinkIdSupported: false,
      attachLiveListeners: false,
    });
    await store.toggleLocalMute();
    expect(flushPlayback).toHaveBeenCalledTimes(2);
    expect(flushPlayback).toHaveBeenCalledWith(3);
    expect(realController.getState().playbackActive).toBe(false);

    store.dispose();
    realController.teardown('unload');
  });

  it('unifies installation_id onto scion-voice-installation-id and migrates legacy key', () => {
    const storage = new MemoryStorage();
    const legacyId = 'vi_legacy1234567890abcdef';
    storage.setItem(LEGACY_PROACTIVE_INSTALLATION_ID_STORAGE_KEY, legacyId);

    const resolved = getOrCreateInstallationId(storage);
    expect(INSTALLATION_ID_STORAGE_KEY).toBe('scion-voice-installation-id');
    expect(resolved).toBe(legacyId);
    expect(storage.getItem(INSTALLATION_ID_STORAGE_KEY)).toBe(legacyId);
    expect(storage.getItem(LEGACY_PROACTIVE_INSTALLATION_ID_STORAGE_KEY)).toBeNull();

    const continuity = new VoiceContinuityStorage({
      sessionStorage: new MemoryStorage(),
      localStorage: storage,
    });
    expect(continuity.getInstallationId()).toBe(legacyId);
    continuity.destroy();
  });

  it('encodes proactive capability & activity.update hesitation and decodes proactive.card / proactive.digest', () => {
    const helloRaw = encodeClientMessage({
      v: 1,
      type: 'session.hello',
      client_kind: 'web',
      audio: { encoding: 'pcm16', sample_rate_hz: 16000, channels: 1, frame_duration_ms: 20 },
      capabilities: ['continuity', 'draft', 'proactive'],
      installation_id: 'vi_1234567890abcdef1234',
      visible: true,
      audio_ready: true,
    });
    expect(JSON.parse(helloRaw).capabilities).toContain('proactive');

    const activityRaw = encodeClientMessage({
      v: 1,
      type: 'activity.update',
      epoch: 1,
      presence: 'talking',
      mic_state: 'sending',
      visible: true,
      audio_ready: true,
      user_hesitating: true,
    });
    const activityParsed = JSON.parse(activityRaw);
    expect(activityParsed.visible).toBe(true);
    expect(activityParsed.audio_ready).toBe(true);
    expect(activityParsed.user_hesitating).toBe(true);

    const card = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'proactive.card',
        epoch: 1,
        update_id: 'upd-1',
        cursor_seq: 7,
        revision: 2,
        sender: 'Build',
        project: 'Atlas',
        category: 'blocker',
        topic_state: 'open',
        delivery_status: 'spoken',
        summary: 'Release is blocked.',
        created_at: '2026-12-24T10:00:00Z',
      })
    );
    expect(card.type).toBe('proactive.card');

    const digest = decodeServerMessage(
      JSON.stringify({
        v: 1,
        type: 'proactive.digest',
        epoch: 1,
        digest_id: 'dig-1',
        update_ids: ['upd-1', 'upd-2'],
        update_count: 2,
        project_count: 1,
        prompt: 'You have 2 updates from 1 project. Want the highlights?',
      })
    );
    expect(digest.type).toBe('proactive.digest');
  });

  it('reconcileFullProactiveSnapshot drops absent revoked items while preserving newer local revisions', () => {
    const existing = [
      makeUpdate({
        id: 'upd-dismissed',
        delivery_status: 'dismissed',
        revision: 2,
        cursor_seq: 12,
      }),
      makeUpdate({ id: 'upd-revoked', delivery_status: 'pending', revision: 1, cursor_seq: 11 }),
      makeUpdate({ id: 'upd-keep', delivery_status: 'pending', revision: 1, cursor_seq: 10 }),
    ];
    const snapshot = [
      makeUpdate({ id: 'upd-dismissed', delivery_status: 'pending', revision: 1, cursor_seq: 9 }),
      makeUpdate({ id: 'upd-keep', delivery_status: 'spoken', revision: 2, cursor_seq: 13 }),
    ];

    const merged = reconcileFullProactiveSnapshot(existing, snapshot);
    expect(merged.map((u) => u.id)).toEqual(['upd-keep', 'upd-dismissed']);
    expect(merged.find((u) => u.id === 'upd-revoked')).toBeUndefined();
    expect(merged.find((u) => u.id === 'upd-dismissed')?.delivery_status).toBe('dismissed');
    expect(merged.find((u) => u.id === 'upd-keep')?.delivery_status).toBe('spoken');
  });

  it('notifyLiveUpdateWake wakes mounted listeners and falls back to hydrateUnreadCount when unmounted', async () => {
    const store = new VoiceProactiveStore({
      storage: new MemoryStorage(),
      channel: null,
      setSinkIdSupported: false,
      attachLiveListeners: false,
    });
    const received: Array<Record<string, unknown>> = [];
    const unsubscribe = store.subscribeWake((detail) => {
      received.push(detail as Record<string, unknown>);
    });

    store.notifyLiveUpdateWake('upd-42');
    expect(received).toEqual([{ kind: 'update_changed', update_id: 'upd-42' }]);
    expect(fetchMock).not.toHaveBeenCalled();

    unsubscribe();
    fetchMock
      .mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            updates: [makeUpdate({ id: 'upd-42', delivery_status: 'pending', seen_at: null })],
            next_cursor: 10,
            server_time: '2026-12-28T20:00:00Z',
            unread_pending_count: 1,
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      )
      .mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            updates: [],
            next_cursor: 10,
            server_time: '2026-12-28T20:00:00Z',
            unread_pending_count: 0,
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );

    store.notifyLiveUpdateWake('upd-42');
    await vi.waitFor(() => {
      expect(store.getState().unreadPendingCount).toBe(1);
    });
    store.dispose();
  });

  it('continues paging across empty advancing pages to reach authorized B and stops on stationary cursor', async () => {
    const requestedCursors: number[] = [];
    const authorizedB = makeUpdate({
      id: 'upd-b-after-filtered-page',
      sender_agent_slug: 'Beta',
      delivery_status: 'pending',
      seen_at: null,
      cursor_seq: 60,
      revision: 1,
    });

    fetchMock.mockImplementation((input: string) => {
      const url = new URL(input, 'http://localhost');
      const cursor = Number(url.searchParams.get('cursor') ?? '0');
      requestedCursors.push(cursor);
      if (cursor === 0) {
        // Page 1: Hub filtered all rows (access/expiry) after advancing next_cursor to 50.
        return Promise.resolve(
          new Response(
            JSON.stringify({
              updates: [],
              next_cursor: 50,
              server_time: '2026-12-28T20:00:00Z',
              unread_pending_count: 0,
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      if (cursor === 50) {
        // Page 2: Contains authorized B at cursor_seq 60.
        return Promise.resolve(
          new Response(
            JSON.stringify({
              updates: [authorizedB],
              next_cursor: 60,
              server_time: '2026-12-28T20:00:01Z',
              unread_pending_count: 1,
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      // Page 3: Stationary cursor (no progress).
      return Promise.resolve(
        new Response(
          JSON.stringify({
            updates: [],
            next_cursor: 60,
            server_time: '2026-12-28T20:00:02Z',
            unread_pending_count: 0,
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );
    });

    const result = await fetchAllProactiveUpdates({ cursor: 0, limit: 50, includeArchived: false });
    expect(requestedCursors).toEqual([0, 50, 60]);
    expect(result.updates.map((u) => u.id)).toEqual(['upd-b-after-filtered-page']);
    expect(result.next_cursor).toBe(60);
    expect(result.unread_pending_count).toBe(1);

    // Badge hydration also traverses the empty advancing page to count authorized B.
    requestedCursors.length = 0;
    const store = new VoiceProactiveStore({
      storage: new MemoryStorage(),
      channel: null,
      setSinkIdSupported: false,
      attachLiveListeners: false,
    });
    const hydrated = await store.hydrateUnreadCount();
    expect(requestedCursors).toEqual([0, 50, 60]);
    expect(hydrated).toBe(1);
    expect(store.getState().unreadPendingCount).toBe(1);
    store.dispose();
  });

  it('reports truncated=true when maxPages cap is reached while next_cursor is still advancing', async () => {
    fetchMock.mockImplementation((input: string) => {
      const url = new URL(input, 'http://localhost');
      const cursor = Number(url.searchParams.get('cursor') ?? '0');
      const next = cursor + 10;
      return Promise.resolve(
        new Response(
          JSON.stringify({
            updates: [makeUpdate({ id: `upd-${next}`, cursor_seq: next })],
            next_cursor: next,
            server_time: '2026-12-28T20:00:00Z',
            unread_pending_count: 1,
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );
    });

    const result = await fetchAllProactiveUpdates({
      cursor: 0,
      limit: 1,
      includeArchived: false,
      maxPages: 2,
    });
    expect(result.updates).toHaveLength(2);
    expect(result.next_cursor).toBe(20);
    expect((result as { truncated?: boolean }).truncated).toBe(true);
  });
});
