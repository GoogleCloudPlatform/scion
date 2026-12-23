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
  fetchProactiveUpdates,
  formatMinutesToTimeInput,
  getOrCreateInstallationId,
  getSavedOutputSinkId,
  INSTALLATION_ID_STORAGE_KEY,
  parseTimeInputToMinutes,
  reconcileProactiveUpdates,
  resetVoiceProactiveStoreForTests,
  saveOutputSinkId,
  VoiceProactiveStore,
  type VoiceProactiveUpdate,
} from './voice-proactive.js';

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
});
