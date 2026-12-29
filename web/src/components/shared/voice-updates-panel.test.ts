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
  getVoiceProactiveStore,
  resetVoiceProactiveStoreForTests,
  VoiceProactiveStore,
  type VoiceProactiveUpdate,
} from '../../client/voice-proactive.js';
import { stateManager } from '../../client/state.js';
import { VoiceController, type VoiceControllerState } from '../../client/voice-controller.js';
import './voice-updates-panel.js';
import {
  formatUpdateSpokenCaptionMeta,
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

  describe('delayed-wake cursor monotonicity for non-Play actions', () => {
    const ARCHIVED_STATUSES = new Set(['dismissed', 'resolved', 'superseded', 'expired']);

    interface SyntheticHub {
      rows: VoiceProactiveUpdate[];
      listRequestCursors: number[];
      actionRequests: Array<{ id: string; body: Record<string, unknown> }>;
      onAction: (id: string, body: Record<string, unknown>) => Response | Promise<Response>;
      emitDelayedWake: (cursorSeq: number) => void;
      mount: () => Promise<ScionVoiceUpdatesPanel>;
    }

    function createSyntheticHub(
      initialRows: VoiceProactiveUpdate[],
      onAction: (id: string, body: Record<string, unknown>) => Response | Promise<Response>,
      options?: {
        onList?: (cursor: number, includeArchived: boolean) => Response | null;
      }
    ): SyntheticHub {
      const hub: SyntheticHub = {
        rows: [...initialRows],
        listRequestCursors: [],
        actionRequests: [],
        onAction,
        emitDelayedWake: (cursorSeq: number) => {
          (
            store as unknown as {
              handleLiveWake(d: { kind: string; cursor_seq?: number }): void;
            }
          ).handleLiveWake({ kind: 'update_changed', cursor_seq: cursorSeq });
        },
        mount: async () => {
          el = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
          el.store = store;
          document.body.appendChild(el);
          await vi.waitFor(() => {
            expect(el.shadowRoot?.querySelector('[data-voice-updates-list]')).toBeTruthy();
          });
          return el;
        },
      };

      fetchMock.mockImplementation(async (input: string, init?: RequestInit) => {
        const url = new URL(input, 'http://localhost');
        if (url.pathname === '/api/v1/voice/updates' && (!init?.method || init.method === 'GET')) {
          const cursor = Number(url.searchParams.get('cursor') ?? '0');
          const includeArchived = url.searchParams.get('include_archived') === 'true';
          hub.listRequestCursors.push(cursor);
          const custom = options?.onList?.(cursor, includeArchived);
          if (custom) {
            return custom;
          }
          const matching = hub.rows
            .filter((u) => u.cursor_seq > cursor)
            .filter((u) => includeArchived || !ARCHIVED_STATUSES.has(u.delivery_status))
            .sort((a, b) => a.cursor_seq - b.cursor_seq);
          const nextCursor = matching.reduce((m, u) => Math.max(m, u.cursor_seq), cursor);
          return jsonRes({
            updates: matching,
            next_cursor: nextCursor,
            server_time: '2026-12-28T20:00:00Z',
            unread_pending_count: matching.filter((u) => !u.seen_at).length,
          });
        }

        const actionMatch = /^\/api\/v1\/voice\/updates\/([^/]+)\/action$/.exec(url.pathname);
        if (actionMatch && init?.method === 'POST') {
          const id = decodeURIComponent(actionMatch[1]!);
          const body = JSON.parse((init.body as string) || '{}') as Record<string, unknown>;
          hub.actionRequests.push({ id, body });
          return await hub.onAction(id, body);
        }

        return jsonRes({ error: { message: `unexpected request: ${input}` } }, 500);
      });

      return hub;
    }

    it('dismiss action returning higher cursor does not skip delayed-wake unseen update B', async () => {
      const a = makeUpdate({
        id: 'upd-a',
        delivery_status: 'card_only',
        cursor_seq: 10,
        revision: 1,
      });
      const b = makeUpdate({
        id: 'upd-b',
        delivery_status: 'card_only',
        cursor_seq: 21,
        revision: 1,
        summary: 'Delayed unseen update B',
      });

      const hub = createSyntheticHub([a], (id, body) => {
        expect(id).toBe('upd-a');
        expect(body.action).toBe('dismiss');
        const updated = makeUpdate({
          ...a,
          delivery_status: 'dismissed',
          revision: 2,
          cursor_seq: 22,
        });
        hub.rows = hub.rows.map((u) => (u.id === id ? updated : u));
        return jsonRes({ update: updated });
      });

      await hub.mount();
      hub.rows.push(b); // Insert B at cursor 21 with delayed SSE wake

      el.shadowRoot!.querySelector<HTMLButtonElement>('[data-action-dismiss="upd-a"]')!.click();
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('[data-dismiss-toast]')).toBeTruthy();
      });

      const cursorsBeforeWake = hub.listRequestCursors.length;
      hub.emitDelayedWake(b.cursor_seq);

      await vi.waitFor(() => {
        expect(hub.listRequestCursors.length).toBeGreaterThan(cursorsBeforeWake);
      });
      expect(hub.listRequestCursors[cursorsBeforeWake]).toBe(10);
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('[data-update-card="upd-b"]')).toBeTruthy();
      });
    });

    it('undo_dismiss action returning higher cursor does not skip delayed-wake unseen update B', async () => {
      const a = makeUpdate({
        id: 'upd-a',
        delivery_status: 'card_only',
        cursor_seq: 10,
        revision: 1,
      });
      const b = makeUpdate({
        id: 'upd-b',
        delivery_status: 'card_only',
        cursor_seq: 21,
        revision: 1,
        summary: 'Delayed unseen update B',
      });

      const hub = createSyntheticHub([a], (id, body) => {
        expect(id).toBe('upd-a');
        if (body.action === 'dismiss') {
          const dismissed = makeUpdate({
            ...a,
            delivery_status: 'dismissed',
            revision: 2,
            cursor_seq: 11,
          });
          hub.rows = hub.rows.map((u) => (u.id === id ? dismissed : u));
          return jsonRes({ update: dismissed });
        }
        expect(body.action).toBe('undo_dismiss');
        const restored = makeUpdate({
          ...a,
          delivery_status: 'card_only',
          revision: 3,
          cursor_seq: 22,
        });
        hub.rows = hub.rows.map((u) => (u.id === id ? restored : u));
        return jsonRes({ update: restored });
      });

      await hub.mount();

      // Dismiss A at cursor 11, then reconcile via delta read so feed cursor legitimately reaches 11.
      el.shadowRoot!.querySelector<HTMLButtonElement>('[data-action-dismiss="upd-a"]')!.click();
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('[data-undo-dismiss]')).toBeTruthy();
      });
      await el.loadUpdates(true);

      // Insert B at cursor 21 with delayed SSE wake, then undo dismiss returning cursor 22.
      hub.rows.push(b);
      el.shadowRoot!.querySelector<HTMLButtonElement>('[data-undo-dismiss]')!.click();
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('[data-update-card="upd-a"]')).toBeTruthy();
      });

      const cursorsBeforeWake = hub.listRequestCursors.length;
      hub.emitDelayedWake(b.cursor_seq);

      await vi.waitFor(() => {
        expect(hub.listRequestCursors.length).toBeGreaterThan(cursorsBeforeWake);
      });
      expect(hub.listRequestCursors[cursorsBeforeWake]).toBe(11);
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('[data-update-card="upd-b"]')).toBeTruthy();
      });
    });

    it('later (1h) action returning higher cursor does not skip delayed-wake unseen update B', async () => {
      const a = makeUpdate({
        id: 'upd-a',
        delivery_status: 'card_only',
        cursor_seq: 10,
        revision: 1,
      });
      const b = makeUpdate({
        id: 'upd-b',
        delivery_status: 'card_only',
        cursor_seq: 21,
        revision: 1,
      });

      const hub = createSyntheticHub([a], (id, body) => {
        expect(id).toBe('upd-a');
        expect(body.action).toBe('later');
        expect(body.later_mode).toBe('1h');
        const snoozed = makeUpdate({
          ...a,
          delivery_status: 'snoozed',
          revision: 2,
          cursor_seq: 22,
        });
        hub.rows = hub.rows.map((u) => (u.id === id ? snoozed : u));
        return jsonRes({ update: snoozed });
      });

      await hub.mount();
      hub.rows.push(b);

      el.shadowRoot!.querySelector<HTMLButtonElement>('[data-later-trigger="upd-a"]')!.click();
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('[data-later-1h="upd-a"]')).toBeTruthy();
      });
      el.shadowRoot!.querySelector<HTMLButtonElement>('[data-later-1h="upd-a"]')!.click();
      await vi.waitFor(() => {
        expect(
          el.shadowRoot
            ?.querySelector('[data-update-card="upd-a"]')
            ?.getAttribute('data-delivery-status')
        ).toBe('snoozed');
      });

      const cursorsBeforeWake = hub.listRequestCursors.length;
      hub.emitDelayedWake(b.cursor_seq);

      await vi.waitFor(() => {
        expect(hub.listRequestCursors.length).toBeGreaterThan(cursorsBeforeWake);
      });
      expect(hub.listRequestCursors[cursorsBeforeWake]).toBe(10);
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('[data-update-card="upd-b"]')).toBeTruthy();
      });
    });

    it('later (next_session) action returning higher cursor does not skip delayed-wake unseen update B', async () => {
      const a = makeUpdate({
        id: 'upd-a',
        delivery_status: 'card_only',
        cursor_seq: 10,
        revision: 1,
      });
      const b = makeUpdate({
        id: 'upd-b',
        delivery_status: 'card_only',
        cursor_seq: 21,
        revision: 1,
      });

      const hub = createSyntheticHub([a], (id, body) => {
        expect(id).toBe('upd-a');
        expect(body.action).toBe('later');
        expect(body.later_mode).toBe('next_session');
        const snoozed = makeUpdate({
          ...a,
          delivery_status: 'snoozed',
          snooze_next_session: true,
          revision: 2,
          cursor_seq: 22,
        });
        hub.rows = hub.rows.map((u) => (u.id === id ? snoozed : u));
        return jsonRes({ update: snoozed });
      });

      await hub.mount();
      hub.rows.push(b);

      el.shadowRoot!.querySelector<HTMLButtonElement>('[data-later-trigger="upd-a"]')!.click();
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('[data-later-next-session="upd-a"]')).toBeTruthy();
      });
      el.shadowRoot!.querySelector<HTMLButtonElement>('[data-later-next-session="upd-a"]')!.click();
      await vi.waitFor(() => {
        expect(
          el.shadowRoot
            ?.querySelector('[data-update-card="upd-a"]')
            ?.getAttribute('data-delivery-status')
        ).toBe('snoozed');
      });

      const cursorsBeforeWake = hub.listRequestCursors.length;
      hub.emitDelayedWake(b.cursor_seq);

      await vi.waitFor(() => {
        expect(hub.listRequestCursors.length).toBeGreaterThan(cursorsBeforeWake);
      });
      expect(hub.listRequestCursors[cursorsBeforeWake]).toBe(10);
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('[data-update-card="upd-b"]')).toBeTruthy();
      });
    });

    it('mute_source action returning higher cursor does not skip delayed-wake unseen update B', async () => {
      const a = makeUpdate({
        id: 'upd-a',
        delivery_status: 'card_only',
        cursor_seq: 10,
        revision: 1,
      });
      const b = makeUpdate({
        id: 'upd-b',
        delivery_status: 'card_only',
        cursor_seq: 21,
        revision: 1,
      });

      const hub = createSyntheticHub([a], (id, body) => {
        expect(id).toBe('upd-a');
        expect(body.action).toBe('mute_source');
        const muted = makeUpdate({
          ...a,
          delivery_status: 'card_only',
          revision: 2,
          cursor_seq: 22,
        });
        hub.rows = hub.rows.map((u) => (u.id === id ? muted : u));
        return jsonRes({ update: muted, preferences_revision: 2 });
      });

      await hub.mount();
      hub.rows.push(b);

      el.shadowRoot!.querySelector<HTMLButtonElement>('[data-action-mute-source="upd-a"]')!.click();
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('[data-mute-source-notice]')).toBeTruthy();
      });

      const cursorsBeforeWake = hub.listRequestCursors.length;
      hub.emitDelayedWake(b.cursor_seq);

      await vi.waitFor(() => {
        expect(hub.listRequestCursors.length).toBeGreaterThan(cursorsBeforeWake);
      });
      expect(hub.listRequestCursors[cursorsBeforeWake]).toBe(10);
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('[data-update-card="upd-b"]')).toBeTruthy();
      });
    });

    it('single-row mark_seen returning higher cursor does not skip delayed-wake unseen update B', async () => {
      const a = makeUpdate({
        id: 'upd-a',
        delivery_status: 'card_only',
        seen_at: null,
        cursor_seq: 10,
        revision: 1,
      });
      const b = makeUpdate({
        id: 'upd-b',
        delivery_status: 'card_only',
        seen_at: '2026-12-28T20:00:00Z',
        cursor_seq: 21,
        revision: 1,
      });

      const hub = createSyntheticHub([a], (id, body) => {
        expect(id).toBe('upd-a');
        expect(body.action).toBe('mark_seen');
        // Concurrent insert of B at cursor 21 before mark_seen commits at cursor 22.
        if (!hub.rows.some((u) => u.id === b.id)) {
          hub.rows.push(b);
        }
        const seen = makeUpdate({
          ...a,
          seen_at: '2026-12-28T20:00:01Z',
          revision: 2,
          cursor_seq: 22,
        });
        hub.rows = hub.rows.map((u) => (u.id === id ? seen : u));
        return jsonRes({ update: seen });
      });

      await hub.mount();
      await vi.waitFor(() => {
        expect(store.getState().unreadPendingCount).toBe(0);
      });

      const cursorsBeforeWake = hub.listRequestCursors.length;
      hub.emitDelayedWake(b.cursor_seq);

      await vi.waitFor(() => {
        expect(hub.listRequestCursors.length).toBeGreaterThan(cursorsBeforeWake);
      });
      expect(hub.listRequestCursors[cursorsBeforeWake]).toBe(10);
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('[data-update-card="upd-b"]')).toBeTruthy();
      });
    });

    it('bulk mark_seen partial success (one succeeds at cursor 22, sibling 409 conflicts) does not skip unseen item B at cursor 21', async () => {
      const a1 = makeUpdate({
        id: 'upd-a1',
        delivery_status: 'card_only',
        seen_at: null,
        cursor_seq: 9,
        revision: 1,
      });
      const a2 = makeUpdate({
        id: 'upd-a2',
        delivery_status: 'card_only',
        seen_at: null,
        cursor_seq: 10,
        revision: 1,
      });
      const b = makeUpdate({
        id: 'upd-b',
        delivery_status: 'card_only',
        seen_at: '2026-12-28T20:00:00Z',
        cursor_seq: 21,
        revision: 1,
      });

      let a2ConflictCount = 0;
      const hub = createSyntheticHub([a1, a2], (id, body) => {
        expect(body.action).toBe('mark_seen');
        if (!hub.rows.some((u) => u.id === b.id)) {
          // Concurrent state changes before bulk mark_seen settles:
          // a2 is resolved at cursor 20, and new unseen item b is inserted at cursor 21.
          hub.rows = [
            ...hub.rows.map((u) =>
              u.id === 'upd-a2'
                ? makeUpdate({
                    ...a2,
                    delivery_status: 'resolved',
                    seen_at: '2026-12-28T20:00:00Z',
                    revision: 2,
                    cursor_seq: 20,
                  })
                : u
            ),
            b,
          ];
        }
        if (id === 'upd-a1') {
          const seenA1 = makeUpdate({
            ...a1,
            seen_at: '2026-12-28T20:00:01Z',
            revision: 2,
            cursor_seq: 22,
          });
          hub.rows = hub.rows.map((u) => (u.id === 'upd-a1' ? seenA1 : u));
          return jsonRes({ update: seenA1 });
        }
        a2ConflictCount++;
        if (a2ConflictCount === 1) {
          return jsonRes({ error: { code: 'action_conflict', message: 'revision changed' } }, 409);
        }
        // Guard against an infinite 409 -> delta(cursor=22) -> mark_seen retry loop when the cursor bug is present.
        return jsonRes({ error: { message: 'loop guard' } }, 500);
      });

      await hub.mount();

      // Wait for the automatic conflict-triggered delta refetch after bulk mark_seen.
      await vi.waitFor(() => {
        expect(hub.listRequestCursors.length).toBeGreaterThanOrEqual(3);
      });

      // Also release B's delayed SSE wake.
      hub.emitDelayedWake(b.cursor_seq);

      // The conflict-triggered delta fetch must use cursor 10 (never 22), picking up both a2 (20) and b (21)
      // without triggering a redundant mark_seen retry storm on a2.
      expect(hub.listRequestCursors[2]).toBe(10);
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('[data-update-card="upd-b"]')).toBeTruthy();
        expect(
          el.shadowRoot
            ?.querySelector('[data-update-card="upd-a2"]')
            ?.getAttribute('data-delivery-status')
        ).toBe('resolved');
      });
      expect(a2ConflictCount).toBe(1);
      expect(hub.actionRequests).toHaveLength(2);
    });

    it('avoids immediate recursive mark_seen retries when a conflict delta returns the exact same unresolved ID/revision', async () => {
      const a = makeUpdate({
        id: 'upd-a',
        delivery_status: 'card_only',
        seen_at: null,
        cursor_seq: 10,
        revision: 1,
      });

      const MAX_SYNTHETIC_ACTION_CALLS = 5;
      let conflictCount = 0;
      let returnUnchangedDelta = true;

      const hub = createSyntheticHub(
        [a],
        (id, body) => {
          expect(id).toBe('upd-a');
          expect(body.action).toBe('mark_seen');
          if (hub.actionRequests.length > MAX_SYNTHETIC_ACTION_CALLS) {
            throw new Error('capped synthetic stub exceeded max mark_seen attempts');
          }
          if (body.expected_revision === 1) {
            conflictCount++;
            return jsonRes(
              { error: { code: 'action_conflict', message: 'revision changed' } },
              409
            );
          }
          expect(body.expected_revision).toBe(2);
          const seen = makeUpdate({
            ...a,
            revision: 3,
            cursor_seq: 13,
            seen_at: '2026-12-28T20:00:02Z',
          });
          hub.rows = [seen];
          return jsonRes({ update: seen });
        },
        {
          onList: (cursor) => {
            if (cursor > 0 && conflictCount > 0 && returnUnchangedDelta) {
              // Simulate a no-progress delta returning the exact same unresolved ID/revision.
              return jsonRes({
                updates: [a],
                next_cursor: cursor,
                server_time: '2026-12-28T20:00:01Z',
                unread_pending_count: 1,
              });
            }
            return null;
          },
        }
      );

      await hub.mount();

      // Wait for the conflict-triggered delta refetch after the initial 409
      // (initial load fetches cursor=0 then cursor=10 to drain pagination; conflict delta fetches cursor=10).
      await vi.waitFor(() => {
        expect(hub.listRequestCursors.length).toBeGreaterThanOrEqual(3);
      });
      // Let any scheduled microtasks settle to confirm no recursive mark_seen retry fires.
      await Promise.resolve();
      await Promise.resolve();

      expect(conflictCount).toBe(1);
      expect(hub.actionRequests).toHaveLength(1);
      expect(hub.listRequestCursors).toEqual([0, 10, 10]);

      // Once a later delta actually advances the revision, mark_seen resumes cleanly.
      returnUnchangedDelta = false;
      hub.rows = [
        makeUpdate({
          ...a,
          revision: 2,
          cursor_seq: 12,
          seen_at: null,
        }),
      ];
      hub.emitDelayedWake(12);

      await vi.waitFor(() => {
        expect(hub.actionRequests).toHaveLength(2);
        expect(store.getState().unreadPendingCount).toBe(0);
      });
      expect(conflictCount).toBe(1);
      expect(hub.actionRequests[1]!.body.expected_revision).toBe(2);
    });

    it('bulk mark_seen partial success (one succeeds at cursor 22, sibling returns 500) does not skip unseen item B at cursor 21 on delayed wake', async () => {
      const a1 = makeUpdate({
        id: 'upd-a1',
        delivery_status: 'card_only',
        seen_at: null,
        cursor_seq: 9,
        revision: 1,
      });
      const a2 = makeUpdate({
        id: 'upd-a2',
        delivery_status: 'card_only',
        seen_at: null,
        cursor_seq: 10,
        revision: 1,
      });
      const b = makeUpdate({
        id: 'upd-b',
        delivery_status: 'card_only',
        seen_at: '2026-12-28T20:00:00Z',
        cursor_seq: 21,
        revision: 1,
      });

      const hub = createSyntheticHub([a1, a2], (id, body) => {
        expect(body.action).toBe('mark_seen');
        if (!hub.rows.some((u) => u.id === b.id)) {
          hub.rows.push(b);
        }
        if (id === 'upd-a1') {
          const seenA1 = makeUpdate({
            ...a1,
            seen_at: '2026-12-28T20:00:01Z',
            revision: 2,
            cursor_seq: 22,
          });
          hub.rows = hub.rows.map((u) => (u.id === 'upd-a1' ? seenA1 : u));
          return jsonRes({ update: seenA1 });
        }
        return jsonRes({ error: { message: 'transient server error' } }, 500);
      });

      await hub.mount();
      await vi.waitFor(() => {
        expect(hub.actionRequests).toHaveLength(2);
        expect(store.getState().unreadPendingCount).toBe(1);
      });

      const cursorsBeforeWake = hub.listRequestCursors.length;
      hub.emitDelayedWake(b.cursor_seq);

      await vi.waitFor(() => {
        expect(hub.listRequestCursors.length).toBeGreaterThan(cursorsBeforeWake);
      });
      expect(hub.listRequestCursors[cursorsBeforeWake]).toBe(10);
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('[data-update-card="upd-b"]')).toBeTruthy();
      });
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

describe('live WS wake, full paginated Refresh, cursor semantics, and concurrency races', () => {
  const ARCHIVED_STATUSES = new Set(['dismissed', 'resolved', 'superseded', 'expired']);
  let el: ScionVoiceUpdatesPanel;
  let fetchMock: ReturnType<typeof vi.fn<(input: string, init?: RequestInit) => Promise<Response>>>;

  beforeEach(() => {
    resetVoiceProactiveStoreForTests();
    fetchMock = vi.fn<(input: string, init?: RequestInit) => Promise<Response>>();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    el?.remove();
    resetVoiceProactiveStoreForTests();
    vi.unstubAllGlobals();
  });

  function deliverProactiveCardToController(
    controller: VoiceController,
    card: {
      update_id: string;
      cursor_seq: number;
      revision?: number;
      sender?: string;
      summary?: string;
    }
  ): void {
    const internal = controller as unknown as {
      wsClient: { state: string; grantedCapabilities: string[] };
      handleControlMessage(msg: Record<string, unknown>): void;
    };
    internal.wsClient.state = 'connected';
    if (!internal.wsClient.grantedCapabilities.includes('proactive')) {
      internal.wsClient.grantedCapabilities.push('proactive');
    }
    internal.handleControlMessage({
      v: 1,
      type: 'proactive.card',
      epoch: 1,
      update_id: card.update_id,
      cursor_seq: card.cursor_seq,
      revision: card.revision ?? 1,
      sender: card.sender ?? 'RawUntrustedSender',
      project: 'RawProject',
      category: 'blocker',
      topic_state: 'open',
      delivery_status: 'pending',
      summary: card.summary ?? 'UNTRUSTED RAW WS SUMMARY',
      created_at: '2026-12-28T20:01:00Z',
    });
  }

  function createDeferred<T>(): {
    promise: Promise<T>;
    resolve: (value: T) => void;
  } {
    let resolve!: (value: T) => void;
    const promise = new Promise<T>((res) => {
      resolve = res;
    });
    return { promise, resolve };
  }

  it('P5: WS proactive.card wakes mounted panel so sender B is visible BEFORE auto mark_seen and badge updates afterward', async () => {
    const store = getVoiceProactiveStore();
    const controller = new VoiceController();
    const rows: VoiceProactiveUpdate[] = [
      makeUpdate({
        id: 'upd-alpha',
        sender_agent_slug: 'Alpha',
        delivery_status: 'pending',
        seen_at: '2026-12-28T20:00:00Z',
        cursor_seq: 10,
        revision: 2,
        summary: 'Alpha authorized update',
      }),
    ];
    const markSeenGate = createDeferred<void>();
    const markSeenIds: string[] = [];

    fetchMock.mockImplementation(async (input: string, init?: RequestInit) => {
      const url = new URL(input, 'http://localhost');
      if (url.pathname === '/api/v1/voice/proactive/preferences') {
        return jsonRes({ delivery_mode: 'spoken_when_eligible' });
      }
      if (url.pathname === '/api/v1/voice/updates' && (!init?.method || init.method === 'GET')) {
        const cursor = Number(url.searchParams.get('cursor') ?? '0');
        const includeArchived = url.searchParams.get('include_archived') === 'true';
        const matching = rows
          .filter((u) => u.cursor_seq > cursor)
          .filter((u) => includeArchived || !ARCHIVED_STATUSES.has(u.delivery_status))
          .sort((a, b) => a.cursor_seq - b.cursor_seq);
        const nextCursor = matching.reduce((m, u) => Math.max(m, u.cursor_seq), cursor);
        return jsonRes({
          updates: matching,
          next_cursor: nextCursor,
          server_time: '2026-12-28T20:01:00Z',
          unread_pending_count: matching.filter((u) => !u.seen_at).length,
        });
      }
      const actionMatch = /^\/api\/v1\/voice\/updates\/([^/]+)\/action$/.exec(url.pathname);
      if (actionMatch && init?.method === 'POST') {
        const id = decodeURIComponent(actionMatch[1]!);
        const body = JSON.parse((init.body as string) || '{}') as { action?: string };
        if (body.action === 'mark_seen') {
          markSeenIds.push(id);
          await markSeenGate.promise;
          const idx = rows.findIndex((u) => u.id === id);
          const updated = makeUpdate({
            ...rows[idx]!,
            seen_at: '2026-12-28T20:01:05Z',
            revision: rows[idx]!.revision + 1,
            cursor_seq: 13,
          });
          rows[idx] = updated;
          return jsonRes({ update: updated });
        }
      }
      return jsonRes({ error: { message: `unexpected: ${input}` } }, 500);
    });

    try {
      el = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
      el.store = store;
      document.body.appendChild(el);
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('[data-update-card="upd-alpha"]')).toBeTruthy();
      });
      expect(store.getState().unreadPendingCount).toBe(0);

      // Sender B arrives on Hub; ONLY WS proactive.card fires (no SSE voice-proactive-wake).
      rows.push(
        makeUpdate({
          id: 'upd-beta',
          sender_agent_slug: 'BetaAuthorized',
          delivery_status: 'pending',
          seen_at: null,
          cursor_seq: 12,
          revision: 1,
          summary: 'Beta authorized summary from HTTP',
          created_at: '2026-12-28T20:01:00Z',
        })
      );

      deliverProactiveCardToController(controller, {
        update_id: 'upd-beta',
        cursor_seq: 12,
        sender: 'RawUntrustedSender',
        summary: 'RAW UNTRUSTED WS SUMMARY',
      });

      // BEFORE auto mark_seen resolves: sender B card is visible with authorized HTTP content and badge is 1.
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('[data-update-card="upd-beta"]')).toBeTruthy();
      });
      const betaCard = el.shadowRoot!.querySelector('[data-update-card="upd-beta"]')!;
      expect(betaCard.textContent).toContain('BetaAuthorized');
      expect(betaCard.textContent).toContain('Beta authorized summary from HTTP');
      expect(betaCard.textContent).not.toContain('RawUntrustedSender');
      expect(betaCard.textContent).not.toContain('RAW UNTRUSTED WS SUMMARY');
      expect(store.getState().unreadPendingCount).toBe(1);
      expect(markSeenIds).toEqual(['upd-beta']);

      // Release auto mark_seen -> card B remains visible and badge drops to 0.
      markSeenGate.resolve();
      await vi.waitFor(() => {
        expect(store.getState().unreadPendingCount).toBe(0);
      });
      expect(el.shadowRoot?.querySelector('[data-update-card="upd-beta"]')).toBeTruthy();
      expect(el.shadowRoot?.querySelector('[data-update-card="upd-alpha"]')).toBeTruthy();
    } finally {
      controller.destroyForTests();
    }
  });

  it('duplicate WS proactive.card and SSE wake events produce no duplicate announcements or Play actions', async () => {
    const store = getVoiceProactiveStore();
    const controller = new VoiceController();
    const rows: VoiceProactiveUpdate[] = [
      makeUpdate({
        id: 'upd-alpha',
        sender_agent_slug: 'Alpha',
        delivery_status: 'card_only',
        seen_at: '2026-12-28T20:00:00Z',
        cursor_seq: 10,
        revision: 1,
      }),
    ];
    const playActions: string[] = [];

    fetchMock.mockImplementation((input: string, init?: RequestInit) => {
      const url = new URL(input, 'http://localhost');
      if (url.pathname === '/api/v1/voice/updates' && (!init?.method || init.method === 'GET')) {
        const cursor = Number(url.searchParams.get('cursor') ?? '0');
        const includeArchived = url.searchParams.get('include_archived') === 'true';
        const matching = rows
          .filter((u) => u.cursor_seq > cursor)
          .filter((u) => includeArchived || !ARCHIVED_STATUSES.has(u.delivery_status))
          .sort((a, b) => a.cursor_seq - b.cursor_seq);
        const nextCursor = matching.reduce((m, u) => Math.max(m, u.cursor_seq), cursor);
        return Promise.resolve(
          jsonRes({
            updates: matching,
            next_cursor: nextCursor,
            server_time: '2026-12-28T20:01:00Z',
            unread_pending_count: matching.filter((u) => !u.seen_at).length,
          })
        );
      }
      const actionMatch = /^\/api\/v1\/voice\/updates\/([^/]+)\/action$/.exec(url.pathname);
      if (actionMatch && init?.method === 'POST') {
        const id = decodeURIComponent(actionMatch[1]!);
        const body = JSON.parse((init.body as string) || '{}') as { action?: string };
        if (body.action === 'play') {
          playActions.push(id);
        }
        const idx = rows.findIndex((u) => u.id === id);
        const updated = makeUpdate({
          ...rows[idx]!,
          seen_at: '2026-12-28T20:01:05Z',
          revision: rows[idx]!.revision + 1,
          cursor_seq: rows[idx]!.cursor_seq + 1,
        });
        rows[idx] = updated;
        return Promise.resolve(jsonRes({ update: updated }));
      }
      return Promise.resolve(jsonRes({ error: { message: `unexpected: ${input}` } }, 500));
    });

    try {
      el = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
      el.store = store;
      document.body.appendChild(el);
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('[data-update-card="upd-alpha"]')).toBeTruthy();
      });

      rows.push(
        makeUpdate({
          id: 'upd-beta',
          sender_agent_slug: 'Beta',
          delivery_status: 'card_only',
          seen_at: '2026-12-28T20:01:00Z',
          cursor_seq: 12,
          revision: 1,
          created_at: '2026-12-28T20:01:00Z',
        })
      );

      // Deliver duplicate WS proactive.card frames AND an SSE voice-proactive-wake for the same update.
      deliverProactiveCardToController(controller, { update_id: 'upd-beta', cursor_seq: 12 });
      deliverProactiveCardToController(controller, { update_id: 'upd-beta', cursor_seq: 12 });
      stateManager.dispatchEvent(
        new CustomEvent('voice-proactive-wake', {
          detail: { data: { kind: 'update_changed', update_id: 'upd-beta', cursor_seq: 12 } },
        })
      );

      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('[data-update-card="upd-beta"]')).toBeTruthy();
      });
      // Allow any queued refresh to drain.
      await new Promise((r) => setTimeout(r, 20));
      await el.updateComplete;

      expect(el.shadowRoot!.querySelectorAll('[data-update-card="upd-beta"]')).toHaveLength(1);
      const liveRegion = el.shadowRoot!.querySelector('[data-updates-live-region]')!;
      expect(liveRegion.textContent?.trim()).toBe('1 new agent update');
      expect(liveRegion.getAttribute('data-announcement-seq')).toBe('1');
      expect(playActions).toEqual([]);
    } finally {
      controller.destroyForTests();
    }
  });

  it('explicit Refresh button runs full cursor=0 paginated resync and recovers missed cards', async () => {
    const store = getVoiceProactiveStore();
    const listRequests: Array<{ cursor: number; includeArchived: boolean }> = [];
    const allRows: VoiceProactiveUpdate[] = Array.from({ length: 55 }, (_, i) => {
      const seq = i + 1;
      return makeUpdate({
        id: `upd-${seq}`,
        delivery_status: 'card_only',
        seen_at: '2026-12-28T20:00:00Z',
        cursor_seq: seq,
        revision: 1,
        created_at: `2026-12-28T19:${String(Math.floor(i / 60)).padStart(2, '0')}:${String(i % 60).padStart(2, '0')}Z`,
      });
    });

    // Initial mount sees only upd-55 at cursor 55 (simulating an earlier missed gap before 55).
    let fullResyncMode = false;
    fetchMock.mockImplementation((input: string) => {
      const url = new URL(input, 'http://localhost');
      const cursor = Number(url.searchParams.get('cursor') ?? '0');
      const limit = Number(url.searchParams.get('limit') ?? '50');
      const includeArchived = url.searchParams.get('include_archived') === 'true';
      listRequests.push({ cursor, includeArchived });

      if (!fullResyncMode) {
        const initial = cursor === 0 ? [allRows[54]!] : [];
        return Promise.resolve(
          jsonRes({
            updates: initial,
            next_cursor: 55,
            server_time: '2026-12-28T20:00:00Z',
            unread_pending_count: 0,
          })
        );
      }

      const page = allRows.filter((u) => u.cursor_seq > cursor).slice(0, limit);
      const nextCursor = page.reduce((m, u) => Math.max(m, u.cursor_seq), cursor);
      return Promise.resolve(
        jsonRes({
          updates: page,
          next_cursor: nextCursor,
          server_time: '2026-12-28T20:01:00Z',
          unread_pending_count: 0,
        })
      );
    });

    el = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
    el.store = store;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-update-card="upd-55"]')).toBeTruthy();
    });
    expect(el.shadowRoot?.querySelector('[data-update-card="upd-1"]')).toBeNull();

    // Click explicit Refresh button -> must start at cursor=0 (include_archived=false) and paginate all 55 rows.
    fullResyncMode = true;
    const reqsBeforeClick = listRequests.length;
    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-updates-refresh]')!.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-update-card="upd-1"]')).toBeTruthy();
    });
    const refreshReqs = listRequests.slice(reqsBeforeClick);
    expect(refreshReqs[0]).toEqual({ cursor: 0, includeArchived: false });
    expect(refreshReqs[1]).toEqual({ cursor: 50, includeArchived: false });
    expect(el.shadowRoot!.querySelectorAll('[data-update-card]')).toHaveLength(55);
  });

  it('preserves full-resync priority through refreshQueued when delta and full requests overlap in either order', async () => {
    const store = getVoiceProactiveStore();
    const listRequests: Array<{ cursor: number; includeArchived: boolean }> = [];
    const gates: Array<ReturnType<typeof createDeferred<Response>>> = [];
    let holdNext = false;

    const initialRow = makeUpdate({
      id: 'upd-1',
      delivery_status: 'card_only',
      seen_at: '2026-12-28T20:00:00Z',
      cursor_seq: 10,
      revision: 1,
    });

    fetchMock.mockImplementation(async (input: string) => {
      const url = new URL(input, 'http://localhost');
      const cursor = Number(url.searchParams.get('cursor') ?? '0');
      const includeArchived = url.searchParams.get('include_archived') === 'true';
      listRequests.push({ cursor, includeArchived });
      if (holdNext) {
        holdNext = false;
        const gate = createDeferred<Response>();
        gates.push(gate);
        return gate.promise;
      }
      const matching = cursor < 10 ? [initialRow] : [];
      return jsonRes({
        updates: matching,
        next_cursor: 10,
        server_time: '2026-12-28T20:00:00Z',
        unread_pending_count: 0,
      });
    });

    el = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
    el.store = store;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-update-card="upd-1"]')).toBeTruthy();
    });

    // Direction 1: Delta in flight -> full resync queued -> another delta queued -> must drain as FULL (cursor=0).
    const beforeDir1 = listRequests.length;
    holdNext = true;
    const deltaInFlight = el.loadUpdates(true);
    await vi.waitFor(() => expect(gates).toHaveLength(1));

    // Queue full resync, then a subsequent delta wake while the first delta is still in flight.
    void el.loadUpdates(false);
    void el.loadUpdates(true);

    gates[0]!.resolve(
      jsonRes({
        updates: [],
        next_cursor: 10,
        server_time: '2026-12-28T20:01:00Z',
        unread_pending_count: 0,
      })
    );
    await deltaInFlight;
    await vi.waitFor(() => {
      expect(listRequests.length).toBeGreaterThanOrEqual(beforeDir1 + 2);
    });
    expect(listRequests[beforeDir1]).toEqual({ cursor: 10, includeArchived: true });
    expect(listRequests[beforeDir1 + 1]).toEqual({ cursor: 0, includeArchived: false });

    // Wait for full resync pagination to settle.
    await new Promise((r) => setTimeout(r, 10));

    // Direction 2: Full in flight -> delta wake queued -> drains as delta from full snapshot's next_cursor.
    const beforeDir2 = listRequests.length;
    holdNext = true;
    const fullInFlight = el.loadUpdates(false);
    await vi.waitFor(() => expect(gates).toHaveLength(2));

    void el.loadUpdates(true);

    gates[1]!.resolve(
      jsonRes({
        updates: [initialRow],
        next_cursor: 10,
        server_time: '2026-12-28T20:02:00Z',
        unread_pending_count: 0,
      })
    );
    await fullInFlight;
    await vi.waitFor(() => {
      expect(listRequests.slice(beforeDir2)).toContainEqual({
        cursor: 10,
        includeArchived: true,
      });
    });
    expect(listRequests[beforeDir2]).toEqual({ cursor: 0, includeArchived: false });
  });

  it('delayed full resync racing newer Dismiss or mark_seen lets the newer user action win', async () => {
    const store = getVoiceProactiveStore();
    const updA = makeUpdate({
      id: 'upd-a',
      delivery_status: 'card_only',
      seen_at: '2026-12-28T20:00:00Z',
      cursor_seq: 10,
      revision: 1,
    });
    const updB = makeUpdate({
      id: 'upd-b',
      delivery_status: 'pending',
      seen_at: null,
      cursor_seq: 11,
      revision: 1,
    });

    const delayedFullRead = createDeferred<Response>();
    let holdFullRead = false;
    let markSeenCount = 0;

    fetchMock.mockImplementation(async (input: string, init?: RequestInit) => {
      const url = new URL(input, 'http://localhost');
      if (url.pathname === '/api/v1/voice/proactive/preferences') {
        return jsonRes({ delivery_mode: 'spoken_when_eligible' });
      }
      if (url.pathname === '/api/v1/voice/updates' && (!init?.method || init.method === 'GET')) {
        const cursor = Number(url.searchParams.get('cursor') ?? '0');
        if (holdFullRead && cursor === 0) {
          holdFullRead = false;
          return delayedFullRead.promise;
        }
        return jsonRes({
          updates: cursor === 0 ? [updA, updB] : [],
          next_cursor: 11,
          server_time: '2026-12-28T20:00:00Z',
          unread_pending_count: cursor === 0 ? 1 : 0,
        });
      }
      if (url.pathname === '/api/v1/voice/updates/upd-a/action' && init?.method === 'POST') {
        return jsonRes({
          update: makeUpdate({
            ...updA,
            delivery_status: 'dismissed',
            revision: 2,
            cursor_seq: 12,
          }),
        });
      }
      if (url.pathname === '/api/v1/voice/updates/upd-b/action' && init?.method === 'POST') {
        markSeenCount++;
        return jsonRes({
          update: makeUpdate({
            ...updB,
            seen_at: '2026-12-28T20:00:05Z',
            revision: 2,
            cursor_seq: 13,
          }),
        });
      }
      return jsonRes({ error: { message: `unexpected: ${input}` } }, 500);
    });

    el = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
    el.store = store;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-update-card="upd-a"]')).toBeTruthy();
      expect(el.shadowRoot?.querySelector('[data-update-card="upd-b"]')).toBeTruthy();
    });
    // Initial auto mark_seen for upd-b completes (rev 2).
    await vi.waitFor(() => {
      expect(markSeenCount).toBe(1);
      expect(store.getState().unreadPendingCount).toBe(0);
    });

    // Start a full resync whose response is delayed and carries stale rev=1 for both upd-a and upd-b.
    holdFullRead = true;
    const staleFullPromise = el.loadUpdates(false);

    // While the full resync is in flight, user clicks Dismiss on upd-a (rev 2).
    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-action-dismiss="upd-a"]')!.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-update-card="upd-a"]')).toBeNull();
    });

    // Now the delayed full resync resolves with stale rev=1 copies of upd-a (card_only) and upd-b (unseen).
    delayedFullRead.resolve(
      jsonRes({
        updates: [updA, updB],
        next_cursor: 11,
        server_time: '2026-12-28T20:00:01Z',
        unread_pending_count: 1,
      })
    );
    await staleFullPromise;
    await el.updateComplete;

    // Newer Dismiss (rev 2) wins: upd-a stays dismissed and does NOT resurrect.
    expect(el.shadowRoot?.querySelector('[data-update-card="upd-a"]')).toBeNull();
    // Newer mark_seen (rev 2) wins: badge remains 0 and no duplicate mark_seen POST is sent.
    expect(store.getState().unreadPendingCount).toBe(0);
    expect(markSeenCount).toBe(1);
  });

  it('revoked or removed cards disappear on successful full resync via Refresh', async () => {
    const store = getVoiceProactiveStore();
    let rows: VoiceProactiveUpdate[] = [
      makeUpdate({
        id: 'upd-keep',
        delivery_status: 'card_only',
        seen_at: '2026-12-28T20:00:00Z',
        cursor_seq: 10,
      }),
      makeUpdate({
        id: 'upd-revoked',
        delivery_status: 'card_only',
        seen_at: '2026-12-28T20:00:00Z',
        cursor_seq: 11,
      }),
    ];

    fetchMock.mockImplementation((input: string) => {
      const url = new URL(input, 'http://localhost');
      const cursor = Number(url.searchParams.get('cursor') ?? '0');
      const matching = rows.filter((u) => u.cursor_seq > cursor);
      const nextCursor = matching.reduce((m, u) => Math.max(m, u.cursor_seq), cursor);
      return Promise.resolve(
        jsonRes({
          updates: matching,
          next_cursor: nextCursor,
          server_time: '2026-12-28T20:00:00Z',
          unread_pending_count: 0,
        })
      );
    });

    el = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
    el.store = store;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-update-card="upd-keep"]')).toBeTruthy();
      expect(el.shadowRoot?.querySelector('[data-update-card="upd-revoked"]')).toBeTruthy();
    });

    // Server revokes/removes upd-revoked.
    rows = [rows[0]!];
    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-updates-refresh]')!.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-update-card="upd-revoked"]')).toBeNull();
    });
    expect(el.shadowRoot?.querySelector('[data-update-card="upd-keep"]')).toBeTruthy();
  });

  it('resets cursor to full snapshot next_cursor so next delta wake after full resync does not skip intermediate rows', async () => {
    const store = getVoiceProactiveStore();
    const listRequests: Array<{ cursor: number; includeArchived: boolean }> = [];
    const activeRow = makeUpdate({
      id: 'upd-active',
      delivery_status: 'card_only',
      seen_at: '2026-12-28T20:00:00Z',
      cursor_seq: 20,
      revision: 1,
    });
    const rows: VoiceProactiveUpdate[] = [activeRow];
    let phase: 'initial' | 'full' | 'delta_after_full' = 'initial';

    fetchMock.mockImplementation((input: string) => {
      const url = new URL(input, 'http://localhost');
      const cursor = Number(url.searchParams.get('cursor') ?? '0');
      const includeArchived = url.searchParams.get('include_archived') === 'true';
      listRequests.push({ cursor, includeArchived });

      if (phase === 'initial') {
        // Prior state had cursor advanced to 50 (e.g. from an earlier archived/stale cursor).
        return Promise.resolve(
          jsonRes({
            updates: cursor === 0 ? [activeRow] : [],
            next_cursor: 50,
            server_time: '2026-12-28T20:00:00Z',
            unread_pending_count: 0,
          })
        );
      }

      if (phase === 'full') {
        // Full resync (include_archived=false) returns active snapshot ending at next_cursor=20 (< 50).
        return Promise.resolve(
          jsonRes({
            updates: cursor === 0 ? [activeRow] : [],
            next_cursor: 20,
            server_time: '2026-12-28T20:01:00Z',
            unread_pending_count: 0,
          })
        );
      }

      const matching = rows
        .filter((u) => u.cursor_seq > cursor)
        .filter((u) => includeArchived || !ARCHIVED_STATUSES.has(u.delivery_status))
        .sort((a, b) => a.cursor_seq - b.cursor_seq);
      const nextCursor = matching.reduce((m, u) => Math.max(m, u.cursor_seq), cursor);
      return Promise.resolve(
        jsonRes({
          updates: matching,
          next_cursor: nextCursor,
          server_time: '2026-12-28T20:02:00Z',
          unread_pending_count: 0,
        })
      );
    });

    el = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
    el.store = store;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-update-card="upd-active"]')).toBeTruthy();
    });

    // Run explicit full Refresh -> next_cursor is 20 (lower than prior 50).
    phase = 'full';
    const beforeRefresh = listRequests.length;
    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-updates-refresh]')!.click();
    await vi.waitFor(() => {
      expect(listRequests.length).toBeGreaterThan(beforeRefresh);
    });
    // Allow full refresh pagination to finish.
    await new Promise((r) => setTimeout(r, 10));

    // Now an update with cursor_seq=35 (between 20 and stale 50) arrives on next delta wake.
    phase = 'delta_after_full';
    rows.push(
      makeUpdate({
        id: 'upd-after-full',
        delivery_status: 'card_only',
        seen_at: '2026-12-28T20:02:00Z',
        cursor_seq: 35,
        revision: 1,
        created_at: '2026-12-28T20:02:00Z',
      })
    );
    const beforeDelta = listRequests.length;
    stateManager.dispatchEvent(
      new CustomEvent('voice-proactive-wake', {
        detail: { data: { kind: 'update_changed', update_id: 'upd-after-full', cursor_seq: 35 } },
      })
    );

    await vi.waitFor(() => {
      expect(listRequests.length).toBeGreaterThan(beforeDelta);
    });
    // Cursor MUST be 20 (from full snapshot), NOT stale 50 retained by Math.max.
    expect(listRequests[beforeDelta]).toEqual({ cursor: 20, includeArchived: true });
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-update-card="upd-after-full"]')).toBeTruthy();
    });
  });

  it('preserves hidden-panel behavior: WS proactive.card renders card and increments badge without sending mark_seen until visible', async () => {
    const store = getVoiceProactiveStore();
    const controller = new VoiceController();
    const rows: VoiceProactiveUpdate[] = [
      makeUpdate({
        id: 'upd-alpha',
        delivery_status: 'card_only',
        seen_at: '2026-12-28T20:00:00Z',
        cursor_seq: 10,
        revision: 1,
      }),
    ];
    const markSeenCalls: string[] = [];

    fetchMock.mockImplementation((input: string, init?: RequestInit) => {
      const url = new URL(input, 'http://localhost');
      if (url.pathname === '/api/v1/voice/proactive/preferences') {
        return Promise.resolve(jsonRes({ delivery_mode: 'spoken_when_eligible' }));
      }
      if (url.pathname.startsWith('/api/v1/voice/proactive/devices/')) {
        return Promise.resolve(
          jsonRes({
            owner_user_id: 'user-1',
            installation_id: store.getState().installationId,
            device_label: 'This device',
            allow_announcements: true,
            muted: false,
            revision: 1,
          })
        );
      }
      if (url.pathname === '/api/v1/voice/updates' && (!init?.method || init.method === 'GET')) {
        const cursor = Number(url.searchParams.get('cursor') ?? '0');
        const includeArchived = url.searchParams.get('include_archived') === 'true';
        const matching = rows
          .filter((u) => u.cursor_seq > cursor)
          .filter((u) => includeArchived || !ARCHIVED_STATUSES.has(u.delivery_status))
          .sort((a, b) => a.cursor_seq - b.cursor_seq);
        const nextCursor = matching.reduce((m, u) => Math.max(m, u.cursor_seq), cursor);
        return Promise.resolve(
          jsonRes({
            updates: matching,
            next_cursor: nextCursor,
            server_time: '2026-12-28T20:01:00Z',
            unread_pending_count: matching.filter((u) => !u.seen_at).length,
          })
        );
      }
      const actionMatch = /^\/api\/v1\/voice\/updates\/([^/]+)\/action$/.exec(url.pathname);
      if (actionMatch && init?.method === 'POST') {
        const id = decodeURIComponent(actionMatch[1]!);
        markSeenCalls.push(id);
        const idx = rows.findIndex((u) => u.id === id);
        const updated = makeUpdate({
          ...rows[idx]!,
          seen_at: '2026-12-28T20:02:00Z',
          revision: rows[idx]!.revision + 1,
          cursor_seq: 13,
        });
        rows[idx] = updated;
        return Promise.resolve(jsonRes({ update: updated }));
      }
      return Promise.resolve(jsonRes({ error: { message: `unexpected: ${input}` } }, 500));
    });

    const originalVisibility = Object.getOwnPropertyDescriptor(document, 'visibilityState');
    const setVisibility = (state: DocumentVisibilityState): void => {
      Object.defineProperty(document, 'visibilityState', {
        configurable: true,
        get: () => state,
      });
    };

    try {
      el = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
      el.store = store;
      document.body.appendChild(el);
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('[data-update-card="upd-alpha"]')).toBeTruthy();
      });

      // Tab becomes hidden before Sender B arrives.
      setVisibility('hidden');
      rows.push(
        makeUpdate({
          id: 'upd-beta-hidden',
          sender_agent_slug: 'BetaHidden',
          delivery_status: 'pending',
          seen_at: null,
          cursor_seq: 12,
          revision: 1,
          created_at: '2026-12-28T20:01:00Z',
        })
      );

      deliverProactiveCardToController(controller, {
        update_id: 'upd-beta-hidden',
        cursor_seq: 12,
      });

      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('[data-update-card="upd-beta-hidden"]')).toBeTruthy();
      });
      await new Promise((r) => setTimeout(r, 20));
      // While hidden: card is rendered, badge is 1, and NO mark_seen POST was sent.
      expect(store.getState().unreadPendingCount).toBe(1);
      expect(markSeenCalls).toEqual([]);

      // Returning to visible triggers mark_seen and drops badge to 0.
      setVisibility('visible');
      document.dispatchEvent(new Event('visibilitychange'));
      // Also wake via store visibility path if voiceModeEnabled() is false in test env.
      stateManager.dispatchEvent(
        new CustomEvent('voice-proactive-wake', { detail: { data: { kind: 'visibility' } } })
      );

      await vi.waitFor(() => {
        expect(markSeenCalls).toEqual(['upd-beta-hidden']);
        expect(store.getState().unreadPendingCount).toBe(0);
      });
    } finally {
      if (originalVisibility) {
        Object.defineProperty(document, 'visibilityState', originalVisibility);
      } else {
        delete (document as unknown as { visibilityState?: unknown }).visibilityState;
      }
      controller.destroyForTests();
    }
  });

  it('Refresh traverses empty advancing filtered page to render authorized B and never drops existing cards on a capped partial resync', async () => {
    const store = getVoiceProactiveStore();
    const existingA = makeUpdate({
      id: 'upd-existing-a',
      sender_agent_slug: 'Alpha',
      delivery_status: 'card_only',
      seen_at: '2026-12-28T20:00:00Z',
      cursor_seq: 10,
      revision: 1,
    });
    const authorizedB = makeUpdate({
      id: 'upd-authorized-b',
      sender_agent_slug: 'Beta',
      delivery_status: 'pending',
      seen_at: '2026-12-28T20:01:00Z',
      cursor_seq: 60,
      revision: 1,
      created_at: '2026-12-28T20:01:00Z',
    });

    let mode: 'initial' | 'empty_advancing' | 'capped_partial' = 'initial';
    fetchMock.mockImplementation((input: string) => {
      const url = new URL(input, 'http://localhost');
      const cursor = Number(url.searchParams.get('cursor') ?? '0');

      if (mode === 'initial') {
        return Promise.resolve(
          jsonRes({
            updates: cursor === 0 ? [existingA] : [],
            next_cursor: 10,
            server_time: '2026-12-28T20:00:00Z',
            unread_pending_count: 0,
          })
        );
      }

      if (mode === 'empty_advancing') {
        if (cursor === 0) {
          // Page 1: completely filtered by Hub access/expiry; cursor strictly advances to 50.
          return Promise.resolve(
            jsonRes({
              updates: [],
              next_cursor: 50,
              server_time: '2026-12-28T20:01:00Z',
              unread_pending_count: 0,
            })
          );
        }
        if (cursor === 50) {
          return Promise.resolve(
            jsonRes({
              updates: [authorizedB],
              next_cursor: 60,
              server_time: '2026-12-28T20:01:01Z',
              unread_pending_count: 0,
            })
          );
        }
        return Promise.resolve(
          jsonRes({
            updates: [],
            next_cursor: 60,
            server_time: '2026-12-28T20:01:02Z',
            unread_pending_count: 0,
          })
        );
      }

      // capped_partial: 20+ advancing pages so maxPages=20 cap triggers without ever reaching authorizedB.
      const next = cursor + 1;
      return Promise.resolve(
        jsonRes({
          updates: [],
          next_cursor: next,
          server_time: '2026-12-28T20:02:00Z',
          unread_pending_count: 0,
        })
      );
    });

    el = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
    el.store = store;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-update-card="upd-existing-a"]')).toBeTruthy();
    });

    // 1. Refresh crosses empty advancing page and renders authorized B (while dropping removed A).
    mode = 'empty_advancing';
    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-updates-refresh]')!.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-update-card="upd-authorized-b"]')).toBeTruthy();
    });
    expect(el.shadowRoot?.querySelector('[data-update-card="upd-existing-a"]')).toBeNull();

    // 2. Capped partial full resync (maxPages reached while cursor still advancing) must NOT drop authorized B.
    mode = 'capped_partial';
    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-updates-refresh]')!.click();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-updates-refresh]')?.getAttribute('aria-disabled')
      ).toBe('false');
    });
    expect(el.shadowRoot?.querySelector('[data-update-card="upd-authorized-b"]')).toBeTruthy();
  });

  it('action="play" returning higher cursor_seq does not advance panel cursor or skip delayed-wake unseen update B', async () => {
    const store = getVoiceProactiveStore();
    const listRequestCursors: number[] = [];
    const updA = makeUpdate({
      id: 'upd-play-a',
      delivery_status: 'card_only',
      seen_at: '2026-12-28T20:00:00Z',
      cursor_seq: 10,
      revision: 1,
    });
    const updB = makeUpdate({
      id: 'upd-delayed-b',
      delivery_status: 'card_only',
      seen_at: '2026-12-28T20:01:00Z',
      cursor_seq: 21,
      revision: 1,
      summary: 'Delayed unseen update B after play',
      created_at: '2026-12-28T20:01:00Z',
    });
    const rows: VoiceProactiveUpdate[] = [updA];

    fetchMock.mockImplementation((input: string, init?: RequestInit) => {
      const url = new URL(input, 'http://localhost');
      if (url.pathname === '/api/v1/voice/updates' && (!init?.method || init.method === 'GET')) {
        const cursor = Number(url.searchParams.get('cursor') ?? '0');
        listRequestCursors.push(cursor);
        const matching = rows
          .filter((u) => u.cursor_seq > cursor)
          .sort((a, b) => a.cursor_seq - b.cursor_seq);
        const nextCursor = matching.reduce((m, u) => Math.max(m, u.cursor_seq), cursor);
        return Promise.resolve(
          jsonRes({
            updates: matching,
            next_cursor: nextCursor,
            server_time: '2026-12-28T20:01:00Z',
            unread_pending_count: 0,
          })
        );
      }
      if (url.pathname === '/api/v1/voice/updates/upd-play-a/action' && init?.method === 'POST') {
        const body = JSON.parse((init.body as string) || '{}') as { action?: string };
        expect(body.action).toBe('play');
        const updated = makeUpdate({
          ...updA,
          delivery_status: 'claiming',
          revision: 2,
          cursor_seq: 22,
        });
        rows[0] = updated;
        return Promise.resolve(jsonRes({ update: updated }));
      }
      return Promise.resolve(jsonRes({ error: { message: `unexpected: ${input}` } }, 500));
    });

    el = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
    el.store = store;
    el.manualPlayController = {
      getManualPlayBinding: () => ({
        connected: true,
        playbackOwner: true,
        installationId: store.getState().installationId,
        deviceId: 'vd_test_play',
        sessionId: 'vs_test_play',
        sessionEpoch: 1,
        leaseGeneration: 1,
      }),
      subscribe: () => () => {},
    };
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-update-card="upd-play-a"]')).toBeTruthy();
    });

    // B is inserted at cursor_seq 21 before Play on A bumps A to cursor_seq 22.
    rows.push(updB);
    el.shadowRoot!.querySelector<HTMLButtonElement>('[data-action-play="upd-play-a"]')!.click();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-update-card="upd-play-a"] [data-update-status-badge]')
          ?.textContent
      ).toContain('Playing');
    });

    const beforeWake = listRequestCursors.length;
    stateManager.dispatchEvent(
      new CustomEvent('voice-proactive-wake', {
        detail: { data: { kind: 'update_changed', update_id: 'upd-delayed-b', cursor_seq: 21 } },
      })
    );
    await vi.waitFor(() => {
      expect(listRequestCursors.length).toBeGreaterThan(beforeWake);
    });
    // Panel cursor stayed at 10 (not jumped to 22 by action="play"), so B at 21 is fetched and rendered.
    expect(listRequestCursors[beforeWake]).toBe(10);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-update-card="upd-delayed-b"]')).toBeTruthy();
    });
  });

  it('formatUpdateSpokenCaptionMeta labels "Spoken summary" strictly for completed summary renditions', () => {
    const previewCompleted = formatUpdateSpokenCaptionMeta(
      {
        epoch: 1,
        spanId: 'cap-1',
        speaker: 'assistant',
        text: 'Build has a new blocker on Atlas.',
        final: true,
        interrupted: false,
        seq: 1,
        playbackId: 'pb-1',
        playbackCompleted: true,
      },
      false
    );
    expect(previewCompleted).toEqual({
      label: 'Spoken caption',
      statusLabel: 'Spoken',
      isSpokenSummary: false,
    });

    const summaryPlaying = formatUpdateSpokenCaptionMeta(
      {
        epoch: 1,
        spanId: 'cap-2',
        speaker: 'assistant',
        text: 'Release blocked on unit test failure.',
        final: false,
        interrupted: false,
        seq: 2,
        playbackId: 'pb-2',
        rendition: 'summary',
      },
      true
    );
    expect(summaryPlaying).toEqual({
      label: 'Summary caption',
      statusLabel: 'Playing',
      isSpokenSummary: false,
    });

    const summaryCompleted = formatUpdateSpokenCaptionMeta(
      {
        epoch: 1,
        spanId: 'cap-2',
        speaker: 'assistant',
        text: 'Release blocked on unit test failure.',
        final: true,
        interrupted: false,
        seq: 3,
        playbackId: 'pb-2',
        rendition: 'summary',
        playbackCompleted: true,
      },
      false
    );
    expect(summaryCompleted).toEqual({
      label: 'Spoken summary',
      statusLabel: 'Spoken',
      isSpokenSummary: true,
    });

    const summaryInterrupted = formatUpdateSpokenCaptionMeta(
      {
        epoch: 1,
        spanId: 'cap-3',
        speaker: 'assistant',
        text: 'Release blocked...',
        final: true,
        interrupted: true,
        seq: 4,
        playbackId: 'pb-3',
        rendition: 'summary',
      },
      false
    );
    expect(summaryInterrupted).toEqual({
      label: 'Summary caption',
      statusLabel: 'Interrupted',
      isSpokenSummary: false,
    });
  });

  it('renders spoken Update captions on their matching Update card with live a11y, replay replacement, and updateId isolation', async () => {
    const store = new VoiceProactiveStore();
    const upd1 = makeUpdate({
      id: 'upd-cap-1',
      delivery_status: 'spoken',
      summary: 'First card summary.',
      cursor_seq: 10,
      revision: 1,
    });
    const upd2 = makeUpdate({
      id: 'upd-cap-2',
      delivery_status: 'spoken',
      summary: 'Second card summary.',
      cursor_seq: 11,
      revision: 1,
    });

    fetchMock.mockImplementation((input: string) => {
      const url = new URL(input, 'http://localhost');
      if (url.pathname === '/api/v1/voice/updates') {
        return Promise.resolve(
          jsonRes({
            updates: [upd1, upd2],
            next_cursor: 11,
            server_time: '2026-12-28T20:01:00Z',
            unread_pending_count: 0,
          })
        );
      }
      return Promise.resolve(jsonRes({ error: { message: `unexpected: ${input}` } }, 500));
    });

    let listener: ((state: VoiceControllerState) => void) | null = null;
    const emitState = (partial: Partial<VoiceControllerState>): void => {
      listener?.({
        playbackActive: false,
        activePlaybackId: null,
        activeProactivePlaybackUpdateIds: [],
        captions: [],
        proactiveUpdateCaptions: {},
        ...partial,
      } as VoiceControllerState);
    };

    el = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
    el.store = store;
    el.manualPlayController = {
      getManualPlayBinding: () => ({
        connected: true,
        playbackOwner: true,
        installationId: store.getState().installationId,
        deviceId: 'vd_cap',
        sessionId: 'vs_cap',
        sessionEpoch: 1,
        leaseGeneration: 1,
      }),
      subscribe: (cb) => {
        listener = cb;
        return () => {
          listener = null;
        };
      },
    };
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-update-card="upd-cap-1"]')).toBeTruthy();
      expect(el.shadowRoot?.querySelector('[data-update-card="upd-cap-2"]')).toBeTruthy();
    });

    // Live interim non-summary caption on upd-cap-1: preserves aria-live/role and never mislabels as "Spoken summary".
    emitState({
      playbackActive: true,
      activePlaybackId: 'pb_1',
      activeProactivePlaybackUpdateIds: ['upd-cap-1'],
      proactiveUpdateCaptions: {
        'upd-cap-1': {
          epoch: 1,
          spanId: 'cap_1',
          speaker: 'assistant',
          text: 'Build has an update on Atlas.',
          final: false,
          interrupted: false,
          seq: 1,
          playbackId: 'pb_1',
        },
      },
    });
    await el.updateComplete;

    const cap1 = el.shadowRoot!.querySelector('[data-update-spoken-caption="upd-cap-1"]');
    expect(cap1).toBeTruthy();
    expect(cap1?.getAttribute('role')).toBe('status');
    expect(cap1?.getAttribute('aria-live')).toBe('polite');
    expect(cap1?.getAttribute('aria-atomic')).toBe('true');
    expect(cap1?.hasAttribute('data-spoken-summary')).toBe(false);
    expect(
      el.shadowRoot!.querySelector('[data-update-spoken-caption-label="upd-cap-1"]')?.textContent
    ).toBe('Spoken caption');
    expect(
      el.shadowRoot!.querySelector('[data-update-spoken-caption-status="upd-cap-1"]')?.textContent
    ).toBe('Playing');
    expect(el.shadowRoot!.querySelector('[data-update-spoken-caption="upd-cap-2"]')).toBeNull();

    // Replay of upd-cap-1 with actual completed summary rendition replaces in place (1 row, no duplicate),
    // and identical text on upd-cap-2 renders independently on upd-cap-2.
    emitState({
      playbackActive: false,
      activePlaybackId: null,
      activeProactivePlaybackUpdateIds: [],
      proactiveUpdateCaptions: {
        'upd-cap-1': {
          epoch: 1,
          spanId: 'cap_2',
          speaker: 'assistant',
          text: 'Identical spoken text.',
          final: true,
          interrupted: false,
          seq: 2,
          playbackId: 'pb_2',
          rendition: 'summary',
          playbackCompleted: true,
        },
        'upd-cap-2': {
          epoch: 1,
          spanId: 'cap_3',
          speaker: 'assistant',
          text: 'Identical spoken text.',
          final: true,
          interrupted: false,
          seq: 3,
          playbackId: 'pb_3',
          playbackCompleted: true,
        },
      },
    });
    await el.updateComplete;

    expect(
      el.shadowRoot!.querySelectorAll('[data-update-spoken-caption="upd-cap-1"]')
    ).toHaveLength(1);
    expect(
      el.shadowRoot!.querySelectorAll('[data-update-spoken-caption="upd-cap-2"]')
    ).toHaveLength(1);
    const replayed1 = el.shadowRoot!.querySelector('[data-update-spoken-caption="upd-cap-1"]');
    expect(replayed1?.getAttribute('data-caption-span')).toBe('cap_2');
    expect(replayed1?.hasAttribute('data-spoken-summary')).toBe(true);
    expect(
      el.shadowRoot!.querySelector('[data-update-spoken-caption-label="upd-cap-1"]')?.textContent
    ).toBe('Spoken summary');
    expect(
      el.shadowRoot!.querySelector('[data-update-spoken-caption-status="upd-cap-1"]')?.textContent
    ).toBe('Spoken');

    const card2Cap = el.shadowRoot!.querySelector('[data-update-spoken-caption="upd-cap-2"]');
    expect(card2Cap?.hasAttribute('data-spoken-summary')).toBe(false);
    expect(
      el.shadowRoot!.querySelector('[data-update-spoken-caption-label="upd-cap-2"]')?.textContent
    ).toBe('Spoken caption');
  });

  it('clears and withholds cached spoken captions when a card summary is redacted or a card is revoked/removed', async () => {
    const store = new VoiceProactiveStore();
    let currentRows: VoiceProactiveUpdate[] = [
      makeUpdate({
        id: 'upd-sec-1',
        delivery_status: 'spoken',
        summary: 'Initial non-redacted summary.',
        cursor_seq: 10,
        revision: 1,
      }),
      makeUpdate({
        id: 'upd-sec-2',
        delivery_status: 'spoken',
        summary: 'Card that will be revoked.',
        cursor_seq: 11,
        revision: 1,
      }),
    ];

    fetchMock.mockImplementation((input: string) => {
      const url = new URL(input, 'http://localhost');
      if (url.pathname === '/api/v1/voice/updates') {
        return Promise.resolve(
          jsonRes({
            updates: currentRows,
            next_cursor: 12,
            server_time: '2026-12-28T20:02:00Z',
            unread_pending_count: 0,
          })
        );
      }
      return Promise.resolve(jsonRes({ error: { message: `unexpected: ${input}` } }, 500));
    });

    let listener: ((state: VoiceControllerState) => void) | null = null;
    const clearedIds: string[][] = [];
    const emitState = (partial: Partial<VoiceControllerState>): void => {
      listener?.({
        playbackActive: false,
        activePlaybackId: null,
        activeProactivePlaybackUpdateIds: [],
        captions: [],
        proactiveUpdateCaptions: {},
        ...partial,
      } as VoiceControllerState);
    };

    el = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
    el.store = store;
    el.manualPlayController = {
      getManualPlayBinding: () => ({
        connected: true,
        playbackOwner: true,
        installationId: store.getState().installationId,
        deviceId: 'vd_sec',
        sessionId: 'vs_sec',
        sessionEpoch: 1,
        leaseGeneration: 1,
      }),
      clearProactiveUpdateCaptions: (ids) => {
        clearedIds.push([...ids]);
      },
      subscribe: (cb) => {
        listener = cb;
        return () => {
          listener = null;
        };
      },
    };
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-update-card="upd-sec-1"]')).toBeTruthy();
      expect(el.shadowRoot?.querySelector('[data-update-card="upd-sec-2"]')).toBeTruthy();
    });

    emitState({
      proactiveUpdateCaptions: {
        'upd-sec-1': {
          epoch: 1,
          spanId: 'cap_sec_1',
          speaker: 'assistant',
          text: 'Sensitive caption text 1',
          final: true,
          interrupted: false,
          seq: 1,
          playbackId: 'pb_sec_1',
          playbackCompleted: true,
        },
        'upd-sec-2': {
          epoch: 1,
          spanId: 'cap_sec_2',
          speaker: 'assistant',
          text: 'Sensitive caption text 2',
          final: true,
          interrupted: false,
          seq: 2,
          playbackId: 'pb_sec_2',
          playbackCompleted: true,
        },
      },
    });
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-update-spoken-caption="upd-sec-1"]')).toBeTruthy();
    expect(el.shadowRoot!.querySelector('[data-update-spoken-caption="upd-sec-2"]')).toBeTruthy();

    // Full snapshot refresh: upd-sec-1 summary is cleared/redacted, upd-sec-2 is revoked/removed.
    currentRows = [
      makeUpdate({
        id: 'upd-sec-1',
        delivery_status: 'spoken',
        summary: '',
        cursor_seq: 12,
        revision: 2,
      }),
    ];
    await el.loadUpdates(false);
    await el.updateComplete;

    expect(clearedIds.flat()).toEqual(expect.arrayContaining(['upd-sec-1', 'upd-sec-2']));
    expect(el.shadowRoot!.querySelector('[data-update-card="upd-sec-2"]')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-update-spoken-caption="upd-sec-1"]')).toBeNull();
    expect(el.shadowRoot!.textContent).not.toContain('Sensitive caption text 1');
    expect(el.shadowRoot!.textContent).not.toContain('Sensitive caption text 2');
  });
});
