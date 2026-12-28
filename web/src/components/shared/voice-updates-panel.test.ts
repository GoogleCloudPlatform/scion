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
  resetVoiceProactiveStoreForTests,
  VoiceProactiveStore,
  type VoiceProactiveUpdate,
} from '../../client/voice-proactive.js';
import './voice-updates-panel.js';
import {
  getUpdateStatusBadge,
  pendingReasonLabel,
  type PendingReasonEvidence,
  type ScionVoiceUpdatesPanel,
} from './voice-updates-panel.js';

function makeUpdate(over: Partial<VoiceProactiveUpdate> = {}): VoiceProactiveUpdate {
  return {
    id: 'upd-1',
    owner_user_id: 'user-1',
    source_key: 'message:msg-1',
    source_message_id: 'msg-1',
    source_conversation_id: 'dm:agent:agent-1:user:user-1',
    project_id: 'proj-1',
    sender_agent_id: 'agent-1',
    sender_agent_slug: 'Build',
    project_slug: 'Atlas',
    category: 'blocker',
    topic_revision: 1,
    topic_state: 'open',
    summary: 'The release is blocked on a failing test.',
    delivery_status: 'card_only',
    seen_at: '2026-12-23T09:42:30Z',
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

function jsonRes(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('scion-voice-updates-panel', () => {
  let el: ScionVoiceUpdatesPanel;
  let store: VoiceProactiveStore;
  let fetchMock: ReturnType<typeof vi.fn<(input: string, init?: RequestInit) => Promise<Response>>>;

  beforeEach(() => {
    resetVoiceProactiveStoreForTests();
    store = new VoiceProactiveStore({ channel: null, setSinkIdSupported: false });
    fetchMock = vi.fn<(input: string, init?: RequestInit) => Promise<Response>>();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    el?.remove();
    store.dispose();
    resetVoiceProactiveStoreForTests();
    vi.unstubAllGlobals();
  });

  async function mountWithUpdates(
    updates: VoiceProactiveUpdate[]
  ): Promise<ScionVoiceUpdatesPanel> {
    const lastCursor = updates.reduce((m, u) => Math.max(m, u.cursor_seq), 0);
    fetchMock
      .mockResolvedValueOnce(
        jsonRes({
          updates,
          next_cursor: lastCursor,
          server_time: '2026-12-23T09:45:00Z',
          unread_pending_count: updates.length,
        })
      )
      .mockResolvedValueOnce(
        jsonRes({
          updates: [],
          next_cursor: lastCursor,
          server_time: '2026-12-23T09:45:00Z',
          unread_pending_count: 0,
        })
      );
    el = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
    el.store = store;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-voice-updates-list]')).toBeTruthy();
    });
    return el;
  }

  it('renders card heading, explicit text+icon state badge, Open thread with returnTo, and Review decision', async () => {
    await mountWithUpdates([
      makeUpdate({
        id: 'upd-dec',
        category: 'decision',
        decision_id: 'dec-42',
        delivery_status: 'pending',
      }),
    ]);

    const card = el.shadowRoot!.querySelector('[data-update-card="upd-dec"]')!;
    expect(card.querySelector('.update-heading')?.textContent).toContain('Build · Atlas');
    expect(card.querySelector('.update-heading')?.textContent).toContain('Decision');
    expect(card.querySelector('[data-update-status-badge]')?.textContent).toContain('Pending');

    const openThread = card.querySelector<HTMLAnchorElement>('[data-open-thread="upd-dec"]')!;
    expect(openThread.getAttribute('href')).toContain('returnTo=%2Fvoice%3Ftab%3Dupdates');

    const reviewDecision = card.querySelector<HTMLAnchorElement>(
      '[data-review-decision="upd-dec"]'
    )!;
    expect(reviewDecision.getAttribute('href')).toContain('/projects/proj-1/decisions');
    expect(reviewDecision.getAttribute('href')).toContain('decisionId=dec-42');
  });

  it('supports Dismiss + Undo restoring card to card_only without re-announcing', async () => {
    const initial = makeUpdate({ id: 'upd-1', revision: 1 });
    await mountWithUpdates([initial]);

    fetchMock.mockResolvedValueOnce(
      jsonRes({
        update: makeUpdate({
          id: 'upd-1',
          delivery_status: 'dismissed',
          revision: 2,
          cursor_seq: 11,
        }),
      })
    );
    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-action-dismiss="upd-1"]')!.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-dismiss-toast]')).toBeTruthy();
    });
    expect(el.shadowRoot!.querySelector('[data-dismiss-toast]')?.textContent).toContain(
      'Update dismissed (this item only)'
    );
    expect(el.shadowRoot!.querySelectorAll('[role="status"]')).toHaveLength(1);
    expect(el.shadowRoot!.querySelector('[data-update-card="upd-1"]')).toBeNull();

    // Undo restores to card_only.
    fetchMock.mockResolvedValueOnce(
      jsonRes({
        update: makeUpdate({
          id: 'upd-1',
          delivery_status: 'card_only',
          revision: 3,
          cursor_seq: 12,
        }),
      })
    );
    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-undo-dismiss]')!.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-update-card="upd-1"]')).toBeTruthy();
    });
    expect(el.shadowRoot!.querySelector('[data-dismiss-toast]')).toBeNull();
    expect(
      el.shadowRoot!.querySelector('[data-update-card="upd-1"] [data-update-status-badge]')
        ?.textContent
    ).toContain('No auto-announcement');
  });

  it('retains loaded cards with Stale · Retry banner and disables fresh-state actions on refresh error', async () => {
    await mountWithUpdates([makeUpdate({ id: 'upd-1' })]);

    fetchMock.mockResolvedValueOnce(jsonRes({ error: { message: 'server down' } }, 503));
    await el.loadUpdates(true);
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('[data-updates-stale-banner]')?.textContent).toContain(
      'Stale'
    );
    // Previously loaded card is retained.
    expect(el.shadowRoot!.querySelector('[data-update-card="upd-1"]')).toBeTruthy();
    // Fresh-state actions are disabled.
    expect(
      el.shadowRoot!.querySelector<HTMLButtonElement>('[data-action-play="upd-1"]')!.disabled
    ).toBe(true);
    expect(
      el.shadowRoot!.querySelector<HTMLButtonElement>('[data-later-trigger="upd-1"]')!.disabled
    ).toBe(true);
    expect(
      el.shadowRoot!.querySelector<HTMLButtonElement>('[data-action-dismiss="upd-1"]')!.disabled
    ).toBe(true);
    expect(
      el.shadowRoot!.querySelector<HTMLButtonElement>('[data-action-mute-source="upd-1"]')!.disabled
    ).toBe(true);
  });

  it('refetches and announces updated state on 409 action_conflict', async () => {
    await mountWithUpdates([makeUpdate({ id: 'upd-1', revision: 1 })]);

    fetchMock
      .mockResolvedValueOnce(
        jsonRes({ error: { code: 'action_conflict', message: 'already resolved' } }, 409)
      )
      .mockResolvedValueOnce(
        jsonRes({
          updates: [makeUpdate({ id: 'upd-1', delivery_status: 'resolved', revision: 2 })],
          next_cursor: 12,
          server_time: '2026-12-23T09:46:00Z',
          unread_pending_count: 0,
        })
      )
      .mockResolvedValueOnce(
        jsonRes({
          updates: [],
          next_cursor: 12,
          server_time: '2026-12-23T09:46:00Z',
          unread_pending_count: 0,
        })
      );

    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-action-dismiss="upd-1"]')!.click();
    await vi.waitFor(() => {
      const notice = el.shadowRoot?.querySelector('[data-updates-conflict-notice]');
      expect(notice?.getAttribute('role')).toBe('alert');
      expect(notice?.textContent).toContain('Resolved');
    });
  });

  it('announces Status unknown after a conflict refetch returns an unrecognized status', async () => {
    await mountWithUpdates([makeUpdate({ id: 'upd-1', revision: 1 })]);

    fetchMock
      .mockResolvedValueOnce(
        jsonRes({ error: { code: 'action_conflict', message: 'state changed' } }, 409)
      )
      .mockResolvedValueOnce(
        jsonRes({
          updates: [makeUpdate({ id: 'upd-1', delivery_status: 'bogus' as never, revision: 2 })],
          next_cursor: 12,
          server_time: '2026-12-23T09:46:00Z',
          unread_pending_count: 0,
        })
      )
      .mockResolvedValueOnce(
        jsonRes({
          updates: [],
          next_cursor: 12,
          server_time: '2026-12-23T09:46:00Z',
          unread_pending_count: 0,
        })
      );

    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-action-dismiss="upd-1"]')!.click();
    await vi.waitFor(() => {
      const notice = el.shadowRoot?.querySelector('[data-updates-conflict-notice]');
      expect(notice?.getAttribute('role')).toBe('alert');
      expect(notice?.textContent).toContain('Update state changed: Status unknown.');
    });
  });

  it('announces only polite count changes on delta arrival without full summary or stealing focus', async () => {
    await mountWithUpdates([makeUpdate({ id: 'upd-1', cursor_seq: 10 })]);

    const refreshBtn = el.shadowRoot!.querySelector<HTMLButtonElement>('[data-updates-refresh]')!;
    refreshBtn.focus();

    fetchMock
      .mockResolvedValueOnce(
        jsonRes({
          updates: [
            makeUpdate({
              id: 'upd-2',
              summary: 'Secret detailed test output should not be spammed',
              cursor_seq: 11,
              created_at: '2026-12-23T09:44:00Z',
            }),
          ],
          next_cursor: 11,
          server_time: '2026-12-23T09:45:00Z',
          unread_pending_count: 2,
        })
      )
      .mockResolvedValueOnce(
        jsonRes({
          updates: [],
          next_cursor: 11,
          server_time: '2026-12-23T09:45:00Z',
          unread_pending_count: 0,
        })
      );
    await el.loadUpdates(true);
    await el.updateComplete;

    const live = el.shadowRoot!.querySelector('[data-updates-live-region]')!;
    expect(live.textContent?.trim()).toBe('1 new agent update');
    expect(live.textContent).not.toContain('Secret detailed test output');
    expect(el.shadowRoot!.activeElement).toBe(refreshBtn);
  });

  it('sends mark_seen for unseen cards, drops unread count to 0, and keeps a single status region', async () => {
    const unseen = makeUpdate({ id: 'upd-unseen', seen_at: null, revision: 1, cursor_seq: 10 });
    fetchMock
      .mockResolvedValueOnce(
        jsonRes({
          updates: [unseen],
          next_cursor: 10,
          server_time: '2026-12-23T09:45:00Z',
          unread_pending_count: 1,
        })
      )
      .mockResolvedValueOnce(
        jsonRes({
          updates: [],
          next_cursor: 10,
          server_time: '2026-12-23T09:45:00Z',
          unread_pending_count: 0,
        })
      )
      .mockResolvedValueOnce(
        jsonRes({
          update: makeUpdate({
            id: 'upd-unseen',
            seen_at: '2026-12-23T09:45:01Z',
            revision: 2,
            cursor_seq: 11,
          }),
        })
      );

    el = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
    el.store = store;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledTimes(3);
    });
    const [url, init] = fetchMock.mock.calls[2]!;
    expect(url).toBe('/api/v1/voice/updates/upd-unseen/action');
    expect(JSON.parse(init?.body as string)).toEqual({
      action: 'mark_seen',
      expected_revision: 1,
    });
    await vi.waitFor(() => {
      expect(store.getState().unreadPendingCount).toBe(0);
    });
    const statusRegions = el.shadowRoot!.querySelectorAll('[role="status"]');
    expect(statusRegions).toHaveLength(1);
    expect(statusRegions[0]?.textContent?.trim()).toBe('');
  });

  it('suppresses the empty-state note when initial load fails with stale error', async () => {
    fetchMock.mockResolvedValueOnce(jsonRes({ error: { message: 'down' } }, 503));
    el = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
    el.store = store;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-updates-stale-banner]')).toBeTruthy();
    });
    expect(el.shadowRoot!.querySelector('[data-updates-empty]')).toBeNull();
  });

  it('triggers a full refetch on 404 not_found card action so revoked rows disappear', async () => {
    await mountWithUpdates([makeUpdate({ id: 'upd-revoked', revision: 1 })]);

    fetchMock
      .mockResolvedValueOnce(
        jsonRes({ error: { code: 'not_found', message: 'source no longer accessible' } }, 404)
      )
      .mockResolvedValueOnce(
        jsonRes({
          updates: [],
          next_cursor: 10,
          server_time: '2026-12-23T09:47:00Z',
          unread_pending_count: 0,
        })
      );

    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-action-dismiss="upd-revoked"]')!.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-update-card="upd-revoked"]')).toBeNull();
    });
    const alert = el.shadowRoot!.querySelector('[data-updates-conflict-notice]')!;
    expect(alert.getAttribute('role')).toBe('alert');
    expect(alert.textContent).toContain('no longer available');
  });

  it('renders Status unknown neutral badge for unrecognized status with no inferred pending or new actions', async () => {
    await mountWithUpdates([makeUpdate({ id: 'upd-u', delivery_status: 'bogus' as never })]);
    const badge = el.shadowRoot!.querySelector<HTMLElement>(
      '[data-update-card="upd-u"] [data-update-status-badge]'
    )!;
    expect(badge.textContent!.replace(/\s+/g, ' ').trim()).toBe('Status unknown');
    expect(badge.getAttribute('data-tone')).toBe('neutral');
    const card = el.shadowRoot!.querySelector('[data-update-card="upd-u"]')!;
    expect(card.textContent).not.toContain('Pending');
    expect(card.textContent).not.toContain('No auto-announcement');
    expect(card.textContent).not.toContain('Cards only');
    // Unrecognized status is not actionable: no enabled play/later/dismiss actions.
    expect(card.querySelector<HTMLButtonElement>('[data-action-play="upd-u"]')!.disabled).toBe(
      true
    );
    expect(card.querySelector<HTMLButtonElement>('[data-later-trigger="upd-u"]')!.disabled).toBe(
      true
    );
    expect(card.querySelector<HTMLButtonElement>('[data-action-dismiss="upd-u"]')!.disabled).toBe(
      true
    );
  });

  it('renders distinct badges for card_only, catch_up, and unrecognized statuses side by side', async () => {
    await mountWithUpdates([
      makeUpdate({ id: 'upd-card', delivery_status: 'card_only', cursor_seq: 10 }),
      makeUpdate({ id: 'upd-catch', delivery_status: 'catch_up', cursor_seq: 11 }),
      makeUpdate({ id: 'upd-unk', delivery_status: 'bogus' as never, cursor_seq: 12 }),
    ]);

    const badgeOf = (id: string): string =>
      el
        .shadowRoot!.querySelector(`[data-update-card="${id}"] [data-update-status-badge]`)!
        .textContent!.replace(/\s+/g, ' ')
        .trim();

    expect(badgeOf('upd-card')).toBe('No auto-announcement');
    expect(badgeOf('upd-catch')).toBe('Catch-up');
    expect(badgeOf('upd-unk')).toBe('Status unknown');

    expect(
      el.shadowRoot!.querySelector<HTMLButtonElement>('[data-action-dismiss="upd-card"]')!.disabled
    ).toBe(false);
    expect(
      el.shadowRoot!.querySelector<HTMLButtonElement>('[data-action-dismiss="upd-catch"]')!.disabled
    ).toBe(false);
    expect(
      el.shadowRoot!.querySelector<HTMLButtonElement>('[data-action-dismiss="upd-unk"]')!.disabled
    ).toBe(true);
  });

  it('renders one-click Mute button with agent/project context and aria-describedby scope hint', async () => {
    await mountWithUpdates([
      makeUpdate({ id: 'upd-1', sender_agent_slug: 'Build', project_slug: 'Atlas' }),
    ]);

    const card = el.shadowRoot!.querySelector('[data-update-card="upd-1"]')!;
    const muteBtn = card.querySelector<HTMLButtonElement>('[data-action-mute-source="upd-1"]')!;
    const dismissBtn = card.querySelector<HTMLButtonElement>('[data-action-dismiss="upd-1"]')!;
    const scopeHint = card.querySelector<HTMLElement>('[data-card-action-scope="upd-1"]')!;

    expect(muteBtn.textContent?.replace(/\s+/g, ' ').trim()).toBe('Mute updates from Build');
    expect(muteBtn.textContent).not.toContain('Mute this source');
    expect(muteBtn.getAttribute('aria-label')).toBe('Mute updates from Build (Atlas)');
    expect(muteBtn.getAttribute('title')).toBe('Mute updates from Build (Atlas)');

    expect(scopeHint.id).toBe('card-action-scope-upd-1');
    expect(scopeHint.textContent?.replace(/\s+/g, ' ').trim()).toBe(
      'Dismiss hides just this update. Mute stops future cards and announcements from this agent on all your devices.'
    );
    expect(muteBtn.getAttribute('aria-describedby')).toBe(scopeHint.id);
    expect(dismissBtn.getAttribute('aria-describedby')).toBe(scopeHint.id);
  });

  it('falls back to "this agent" cleanly when agent or project metadata is missing', async () => {
    await mountWithUpdates([
      makeUpdate({
        id: 'upd-no-agent',
        sender_agent_slug: '',
        project_slug: 'Atlas',
        cursor_seq: 10,
      }),
      makeUpdate({
        id: 'upd-no-proj',
        sender_agent_slug: 'QA',
        project_slug: '   ',
        cursor_seq: 11,
      }),
      makeUpdate({
        id: 'upd-none',
        sender_agent_slug: '',
        project_slug: '',
        cursor_seq: 12,
      }),
    ]);

    const noAgentBtn = el.shadowRoot!.querySelector<HTMLButtonElement>(
      '[data-action-mute-source="upd-no-agent"]'
    )!;
    expect(noAgentBtn.textContent?.replace(/\s+/g, ' ').trim()).toBe(
      'Mute updates from this agent'
    );
    expect(noAgentBtn.getAttribute('aria-label')).toBe('Mute updates from this agent (Atlas)');

    const noProjBtn = el.shadowRoot!.querySelector<HTMLButtonElement>(
      '[data-action-mute-source="upd-no-proj"]'
    )!;
    expect(noProjBtn.textContent?.replace(/\s+/g, ' ').trim()).toBe('Mute updates from QA');
    expect(noProjBtn.getAttribute('aria-label')).toBe('Mute updates from QA');

    const noneBtn = el.shadowRoot!.querySelector<HTMLButtonElement>(
      '[data-action-mute-source="upd-none"]'
    )!;
    expect(noneBtn.textContent?.replace(/\s+/g, ' ').trim()).toBe('Mute updates from this agent');
    expect(noneBtn.getAttribute('aria-label')).toBe('Mute updates from this agent');
    expect(el.shadowRoot!.textContent).not.toMatch(/undefined|null|\(\)/);
  });

  it('shows post-mute confirmation banner with /profile/voice link and announces once on server success', async () => {
    await mountWithUpdates([
      makeUpdate({
        id: 'upd-1',
        sender_agent_slug: 'Build',
        project_slug: 'Atlas',
        delivery_status: 'pending',
        revision: 1,
      }),
    ]);

    fetchMock.mockResolvedValueOnce(
      jsonRes({
        update: makeUpdate({
          id: 'upd-1',
          sender_agent_slug: 'Build',
          project_slug: 'Atlas',
          delivery_status: 'card_only',
          revision: 2,
          cursor_seq: 11,
        }),
      })
    );

    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-action-mute-source="upd-1"]')!.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-mute-source-notice]')).toBeTruthy();
    });
    const notice = el.shadowRoot!.querySelector('[data-mute-source-notice]')!;
    expect(notice.getAttribute('role')).toBeNull();
    expect(notice.textContent).toContain('Updates from Build (Atlas) muted on all your devices.');
    const manageLink = notice.querySelector<HTMLAnchorElement>('[data-mute-manage-link]')!;
    expect(manageLink.getAttribute('href')).toBe('/profile/voice');
    expect(manageLink.textContent?.trim()).toBe('Manage in Profile → Voice');

    // Card remains visible and transitions to No auto-announcement.
    expect(
      el.shadowRoot!.querySelector('[data-update-card="upd-1"] [data-update-status-badge]')
        ?.textContent
    ).toContain('No auto-announcement');

    // Announced once via the single existing polite live region.
    const statusRegions = el.shadowRoot!.querySelectorAll('[role="status"]');
    expect(statusRegions).toHaveLength(1);
    expect(statusRegions[0]?.textContent?.trim()).toBe(
      'Updates from Build (Atlas) muted on all your devices.'
    );
  });

  it('shows no mute success notice or live announcement on mute conflict or server failure', async () => {
    await mountWithUpdates([makeUpdate({ id: 'upd-1', revision: 1 })]);

    // 409 conflict
    fetchMock
      .mockResolvedValueOnce(
        jsonRes({ error: { code: 'action_conflict', message: 'conflict' } }, 409)
      )
      .mockResolvedValueOnce(
        jsonRes({
          updates: [makeUpdate({ id: 'upd-1', delivery_status: 'resolved', revision: 2 })],
          next_cursor: 12,
          server_time: '2026-12-23T09:46:00Z',
          unread_pending_count: 0,
        })
      )
      .mockResolvedValueOnce(
        jsonRes({
          updates: [],
          next_cursor: 12,
          server_time: '2026-12-23T09:46:00Z',
          unread_pending_count: 0,
        })
      );

    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-action-mute-source="upd-1"]')!.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-updates-conflict-notice]')).toBeTruthy();
    });
    expect(el.shadowRoot!.querySelector('[data-mute-source-notice]')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-updates-live-region]')?.textContent?.trim()).toBe(
      ''
    );

    // 500 failure
    fetchMock.mockResolvedValueOnce(jsonRes({ error: { message: 'server error' } }, 500));
    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-action-mute-source="upd-1"]')!.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-updates-conflict-notice]')?.textContent).toContain(
        'server error'
      );
    });
    expect(el.shadowRoot!.querySelector('[data-mute-source-notice]')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-updates-live-region]')?.textContent?.trim()).toBe(
      ''
    );
  });

  describe('pending reason rendering', () => {
    const badgeText = (id: string): string =>
      el
        .shadowRoot!.querySelector(`[data-update-card="${id}"] [data-update-status-badge]`)!
        .textContent!.replace(/\s+/g, ' ')
        .trim();

    type PrefsHandler = (call: number) => Promise<Response>;
    let prefsCalls = 0;
    const prefsRes = (mode: string): Response => jsonRes({ delivery_mode: mode });
    const wake = (kind: string): void =>
      (store as unknown as { handleLiveWake(d: { kind: string }): void }).handleLiveWake({ kind });

    async function mountPending(deliveryMode?: string | PrefsHandler): Promise<void> {
      prefsCalls = 0;
      const updates = [makeUpdate({ id: 'upd-p', delivery_status: 'pending' })];
      fetchMock.mockImplementation((input: string) => {
        if (input.includes('/preferences')) {
          const call = ++prefsCalls;
          if (typeof deliveryMode === 'function') return deliveryMode(call);
          if (!deliveryMode) return Promise.reject(new Error('prefs unavailable'));
          return Promise.resolve(prefsRes(deliveryMode));
        }
        return Promise.resolve(
          jsonRes({
            updates,
            next_cursor: 10,
            server_time: '2026-12-23T09:45:00Z',
            unread_pending_count: 0,
          })
        );
      });
      el = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
      el.store = store;
      document.body.appendChild(el);
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('[data-update-card="upd-p"]')).toBeTruthy();
      });
    }

    const devicePerm = (over: { allow_announcements: boolean; muted: boolean }) => ({
      owner_user_id: 'user-1',
      installation_id: store.getState().installationId,
      device_label: 'Laptop',
      revision: 1,
      ...over,
    });

    it('ignores a stale slow response that finishes after a newer prefs change', async () => {
      let resolveFirst: (r: Response) => void = () => undefined;
      await mountPending((call) =>
        call === 1
          ? new Promise<Response>((r) => {
              resolveFirst = r;
            })
          : Promise.resolve(prefsRes('spoken_when_eligible'))
      );
      wake('prefs_changed');
      await vi.waitFor(() => expect(prefsCalls).toBe(2));
      resolveFirst(prefsRes('cards_only'));
      await new Promise((r) => setTimeout(r, 20));
      await el.updateComplete;
      expect(badgeText('upd-p')).toBe('Pending');
    });

    it('clears cards-only immediately on invalidation and shows the new mode', async () => {
      let second: (r: Response) => void = () => undefined;
      await mountPending((call) =>
        call === 1
          ? Promise.resolve(prefsRes('cards_only'))
          : new Promise<Response>((r) => {
              second = r;
            })
      );
      await vi.waitFor(() => expect(badgeText('upd-p')).toBe('Pending · No auto-announcement'));
      wake('prefs_changed');
      await vi.waitFor(() => expect(badgeText('upd-p')).toBe('Pending'));
      second(prefsRes('cards_only'));
      await vi.waitFor(() => expect(badgeText('upd-p')).toBe('Pending · No auto-announcement'));
    });

    it('clears evidence when revalidation fails and recovers on a later refresh', async () => {
      await mountPending((call) =>
        call === 1
          ? Promise.resolve(prefsRes('cards_only'))
          : call === 2
            ? Promise.reject(new Error('offline'))
            : Promise.resolve(prefsRes('cards_only'))
      );
      await vi.waitFor(() => expect(badgeText('upd-p')).toBe('Pending · No auto-announcement'));
      wake('prefs_changed');
      await vi.waitFor(() => expect(prefsCalls).toBe(2));
      await vi.waitFor(() => expect(badgeText('upd-p')).toBe('Pending'));
      wake('update_changed');
      await vi.waitFor(() => expect(badgeText('upd-p')).toBe('Pending · No auto-announcement'));
    });

    it('revalidates on return to visibility', async () => {
      await mountPending((call) =>
        Promise.resolve(prefsRes(call === 1 ? 'cards_only' : 'spoken_when_eligible'))
      );
      await vi.waitFor(() => expect(badgeText('upd-p')).toBe('Pending · No auto-announcement'));
      document.dispatchEvent(new Event('visibilitychange'));
      await vi.waitFor(() => expect(badgeText('upd-p')).toBe('Pending'));
    });

    it('drops a response that lands after the panel is removed', async () => {
      let resolve: (r: Response) => void = () => undefined;
      await mountPending(
        () =>
          new Promise<Response>((r) => {
            resolve = r;
          })
      );
      el.remove();
      resolve(prefsRes('cards_only'));
      await new Promise((r) => setTimeout(r, 20));
      expect(badgeText('upd-p')).toBe('Pending');
    });

    it('reloads preferences when the same panel is reattached after a settled load', async () => {
      await mountPending('cards_only');
      await vi.waitFor(() => expect(badgeText('upd-p')).toBe('Pending · No auto-announcement'));
      el.remove();
      const before = prefsCalls;
      document.body.appendChild(el);
      await vi.waitFor(() => expect(prefsCalls).toBe(before + 1));
      await vi.waitFor(() => expect(badgeText('upd-p')).toBe('Pending · No auto-announcement'));
    });

    it('reloads preferences when reattached after detaching mid-request', async () => {
      let resolveFirst: (r: Response) => void = () => undefined;
      await mountPending((call) =>
        call === 1
          ? new Promise<Response>((r) => {
              resolveFirst = r;
            })
          : Promise.resolve(prefsRes('cards_only'))
      );
      await vi.waitFor(() => expect(prefsCalls).toBe(1));
      el.remove();
      resolveFirst(prefsRes('spoken_when_eligible'));
      await new Promise((r) => setTimeout(r, 20));
      document.body.appendChild(el);
      await vi.waitFor(() => expect(prefsCalls).toBe(2));
      await vi.waitFor(() => expect(badgeText('upd-p')).toBe('Pending · No auto-announcement'));
    });

    it('does not keep stale evidence across detach and reattach', async () => {
      let mode = 'cards_only';
      await mountPending(() => Promise.resolve(prefsRes(mode)));
      await vi.waitFor(() => expect(badgeText('upd-p')).toBe('Pending · No auto-announcement'));
      el.remove();
      mode = 'spoken_when_eligible';
      document.body.appendChild(el);
      await vi.waitFor(() => expect(prefsCalls).toBe(2));
      await vi.waitFor(() => expect(badgeText('upd-p')).toBe('Pending'));
    });

    it('shows plain Pending when no evidence is available', async () => {
      await mountPending();
      expect(badgeText('upd-p')).toBe('Pending');
    });

    it('shows the cards-only delivery-mode reason', async () => {
      await mountPending('cards_only');
      await vi.waitFor(() => expect(badgeText('upd-p')).toBe('Pending · No auto-announcement'));
    });

    it('renders device mute, then clears once evidence is cleared', async () => {
      await mountPending();
      store.applyDevicePermissionFromServer(
        devicePerm({ allow_announcements: true, muted: true }) as never,
        false
      );
      await vi.waitFor(() => expect(badgeText('upd-p')).toBe('Pending · Muted on this device'));
      store.applyDevicePermissionFromServer(
        devicePerm({ allow_announcements: true, muted: false }) as never,
        false
      );
      await vi.waitFor(() => expect(badgeText('upd-p')).toBe('Pending'));
    });

    it('renders announcements-off transitions and ignores an unconfirmed holder claim', async () => {
      await mountPending();
      store.setPlaybackOwnerElsewhere(true);
      await el.updateComplete;
      expect(badgeText('upd-p')).toBe('Pending');
      store.applyDevicePermissionFromServer(
        devicePerm({ allow_announcements: false, muted: false }) as never,
        false
      );
      await vi.waitFor(() =>
        expect(badgeText('upd-p')).toBe('Pending · Announcements off on this device')
      );
      store.setPlaybackOwnerElsewhere(false);
      store.applyDevicePermissionFromServer(
        devicePerm({ allow_announcements: true, muted: false }) as never,
        false
      );
      await vi.waitFor(() => expect(badgeText('upd-p')).toBe('Pending'));
    });
  });
});

describe('pendingReasonLabel / getUpdateStatusBadge', () => {
  const cases: Array<[string, PendingReasonEvidence | undefined, string]> = [
    ['no evidence', undefined, 'Pending'],
    ['empty evidence', {}, 'Pending'],
    ['spoken mode only', { deliveryMode: 'spoken_when_eligible' }, 'Pending'],
    ['cards only', { deliveryMode: 'cards_only' }, 'Pending · No auto-announcement'],
    ['muted', { deviceMuted: true }, 'Pending · Muted on this device'],
    ['announcements off', { announcementsOff: true }, 'Pending · Announcements off on this device'],
    ['quiet hours', { quietHoursActive: true }, 'Pending · Quiet hours active'],
    [
      'false flags',
      { deviceMuted: false, announcementsOff: false, quietHoursActive: false },
      'Pending',
    ],
    [
      'priority: cards only beats all',
      {
        deliveryMode: 'cards_only',
        deviceMuted: true,
        announcementsOff: true,
        quietHoursActive: true,
      },
      'Pending · No auto-announcement',
    ],
    [
      'priority: muted beats later',
      { deviceMuted: true, announcementsOff: true },
      'Pending · Muted on this device',
    ],
  ];
  it.each(cases)('pending with %s', (_name, evidence, label) => {
    expect(getUpdateStatusBadge('pending', evidence).label).toBe(label);
  });

  it('non-pending states ignore evidence', () => {
    const ev: PendingReasonEvidence = { deviceMuted: true, deliveryMode: 'cards_only' };
    for (const st of ['claiming', 'spoken', 'snoozed', 'dismissed', 'expired'] as const) {
      expect(getUpdateStatusBadge(st, ev)).toEqual(getUpdateStatusBadge(st));
    }
    expect(getUpdateStatusBadge('card_only', ev).label).toBe('No auto-announcement');
    expect(getUpdateStatusBadge('catch_up', ev).label).toBe('Catch-up');
  });

  it('distinguishes explicit card_only and catch_up labels', () => {
    expect(getUpdateStatusBadge('card_only')).toEqual({
      label: 'No auto-announcement',
      icon: 'inbox',
      tone: 'neutral',
    });
    expect(getUpdateStatusBadge('catch_up')).toEqual({
      label: 'Catch-up',
      icon: 'collection',
      tone: 'neutral',
    });
  });

  it('missing or unrecognized status is neutral Status unknown, ignoring evidence', () => {
    const ev: PendingReasonEvidence = { deliveryMode: 'cards_only', deviceMuted: true };
    for (const st of ['bogus', '', undefined, null] as const) {
      expect(getUpdateStatusBadge(st as never)).toEqual({
        label: 'Status unknown',
        icon: 'question-circle',
        tone: 'neutral',
      });
      expect(getUpdateStatusBadge(st as never, ev).label).toBe('Status unknown');
    }
  });

  it('exposes null when there is no reason', () => {
    expect(pendingReasonLabel()).toBeNull();
  });
});
