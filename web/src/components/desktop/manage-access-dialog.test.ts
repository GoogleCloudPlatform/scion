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

import { describe, it, expect, beforeAll, beforeEach, afterEach, vi } from 'vitest';
import {
  LAST_OWNER_REQUIRED_MESSAGE,
  type ScionDesktopManageAccessDialog,
} from './manage-access-dialog.js';
import type { DesktopSummary } from './types.js';

const ALICE_UUID = '11111111-1111-4111-8111-111111111111';
const BOB_UUID = '22222222-2222-4222-8222-222222222222';
const CAROL_UUID = '33333333-3333-4333-8333-333333333333';
const BLANK_UUID = '44444444-4444-4444-8444-444444444444';
const AGENT_UUID = '55555555-5555-4555-8555-555555555555';

function sampleDesktop(overrides: Partial<DesktopSummary> = {}): DesktopSummary {
  return {
    id: 'desk-1',
    project_id: 'proj-1',
    name: 'Linux QA Session',
    status: 'active',
    control_state: 'active',
    session_generation: 1,
    control_generation: 3,
    active_operator_id: BOB_UUID,
    active_operator_kind: 'human',
    active_operator_display_name: 'Bob Participant',
    control_paused: false,
    frame_ready: true,
    gray_screen_detected: false,
    watch_only: false,
    viewer_count: 2,
    stream_path: '/api/v1/desktops/desk-1/stream',
    participants: [
      {
        principal_id: ALICE_UUID,
        principal_kind: 'human',
        display_name: 'Alice Owner',
        role: 'owner',
        grant_source: 'creator',
      },
      {
        principal_id: BOB_UUID,
        principal_kind: 'human',
        display_name: 'Bob Participant',
        role: 'operator',
        grant_source: 'owner_grant',
      },
      {
        principal_id: BLANK_UUID,
        principal_kind: 'human',
        role: 'viewer',
        grant_source: 'owner_grant',
      },
    ],
    ...overrides,
  };
}

describe('scion-desktop-manage-access-dialog', () => {
  beforeAll(async () => {
    await import('./manage-access-dialog.js');
  });

  beforeEach(() => {
    vi.restoreAllMocks();
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  function stubMembersFetch(
    extraHandler?: (url: string, init?: RequestInit) => Response | Promise<Response> | undefined
  ): ReturnType<typeof vi.spyOn> {
    return vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      const custom = extraHandler?.(url, init);
      if (custom) return Promise.resolve(custom);
      if (url.includes('/api/v1/projects/proj-1/members')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              items: [
                {
                  principalType: 'user',
                  principalId: ALICE_UUID,
                  principalDisplayName: 'Alice Owner',
                },
                {
                  principalType: 'user',
                  principalId: BOB_UUID,
                  principalDisplayName: 'Bob Participant',
                },
                {
                  principalType: 'user',
                  principalId: CAROL_UUID,
                  principalDisplayName: 'Carol Engineer',
                },
              ],
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      if (url.includes('/api/v1/projects/proj-1/agents')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              agents: [{ id: AGENT_UUID, slug: 'qa-bot', name: 'QA Bot' }],
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });
  }

  async function mountDialog(
    desktop: DesktopSummary = sampleDesktop(),
    opts: { currentUserId?: string; isAdmin?: boolean } = {}
  ): Promise<ScionDesktopManageAccessDialog> {
    const el = document.createElement(
      'scion-desktop-manage-access-dialog'
    ) as ScionDesktopManageAccessDialog;
    el.projectId = 'proj-1';
    el.desktop = desktop;
    el.currentUserId = opts.currentUserId ?? ALICE_UUID;
    el.isAdmin = opts.isAdmin ?? false;
    el.open = true;
    document.body.appendChild(el);
    await el.updateComplete;
    return el;
  }

  it('opens on Current participants with Invite participant alongside, renders display names with zero raw UUIDs, and keeps ownership out of the role selector', async () => {
    stubMembersFetch();
    const el = await mountDialog();
    await vi.waitFor(() => {
      const rows = el.shadowRoot?.querySelectorAll('[data-testid="manage-access-participant-row"]');
      expect(rows?.length).toBe(3);
    });

    // Opens on Current participants tab, with Invite participant tab alongside.
    expect(
      el.shadowRoot
        ?.querySelector('[data-testid="manage-access-tab-participants"]')
        ?.getAttribute('aria-selected')
    ).toBe('true');
    expect(
      el.shadowRoot
        ?.querySelector('[data-testid="manage-access-tab-invite"]')
        ?.getAttribute('aria-selected')
    ).toBe('false');

    // Zero raw UUIDs anywhere in visible text!
    const text = el.shadowRoot?.textContent ?? '';
    expect(text).not.toContain(ALICE_UUID);
    expect(text).not.toContain(BOB_UUID);
    expect(text).not.toContain(BLANK_UUID);
    expect(text).toContain('Alice Owner');
    expect(text).toContain('Bob Participant');
    expect(text).toContain('Participant');

    // Separates role from current activity.
    const rows = Array.from(
      el.shadowRoot!.querySelectorAll('[data-testid="manage-access-participant-row"]')
    );
    // Alice (Owner, observing while Bob drives): protected owner, zero role selector / remove button.
    expect(
      rows[0].querySelector('[data-testid="manage-access-participant-role"]')?.textContent?.trim()
    ).toBe('Owner');
    expect(
      rows[0]
        .querySelector('[data-testid="manage-access-participant-activity"]')
        ?.textContent?.trim()
    ).toBe('Observing');
    expect(rows[0].querySelector('[data-testid="manage-access-owner-protected"]')).not.toBeNull();
    expect(rows[0].querySelector('[data-testid="manage-access-role-select"]')).toBeNull();
    expect(rows[0].querySelector('[data-testid="manage-access-remove-btn"]')).toBeNull();

    // Bob (Operator, Operating): single Viewer/Operator selector with NO Owner option.
    expect(
      rows[1].querySelector('[data-testid="manage-access-participant-role"]')?.textContent?.trim()
    ).toBe('Operator');
    expect(
      rows[1]
        .querySelector('[data-testid="manage-access-participant-activity"]')
        ?.textContent?.trim()
    ).toBe('Operating');
    const bobSelect = rows[1].querySelector(
      '[data-testid="manage-access-role-select"]'
    ) as HTMLSelectElement;
    expect(Array.from(bobSelect.options).map((o) => o.value)).toEqual(['viewer', 'operator']);
    expect(rows[1].querySelectorAll('input[type="checkbox"]').length).toBe(0);
    // Ownership is a separate explicit action, never a selector value.
    expect(rows[1].querySelector('[data-testid="manage-access-grant-owner-btn"]')).not.toBeNull();
    // The only Owner has no demote/remove ownership action while no other owner exists.
    expect(rows[0].querySelector('[data-testid="manage-access-demote-owner-btn"]')).toBeNull();
  });

  it('grants ownership through a separate confirmed action that names administration rights, then demotes the original owner once another owner exists', async () => {
    const posted: Array<Record<string, unknown>> = [];
    stubMembersFetch((url, init) => {
      if (url.endsWith('/api/v1/desktops/desk-1/participants') && init?.method === 'POST') {
        posted.push(JSON.parse(init.body as string) as Record<string, unknown>);
        return new Response(JSON.stringify({ ok: true }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        });
      }
      return undefined;
    });
    const el = await mountDialog();
    const changed: number[] = [];
    el.addEventListener('desktop-access-changed', () => changed.push(1));

    let rows = Array.from(
      el.shadowRoot!.querySelectorAll('[data-testid="manage-access-participant-row"]')
    );
    (rows[1].querySelector('[data-testid="manage-access-grant-owner-btn"]') as HTMLElement).click();
    await el.updateComplete;
    const confirmBox = el.shadowRoot?.querySelector(
      '[data-testid="manage-access-ownership-confirm"]'
    );
    expect(confirmBox?.getAttribute('data-ownership-action')).toBe('grant');
    expect(confirmBox?.textContent).toContain('administration rights');
    expect(confirmBox?.textContent).toContain('Bob Participant');
    // The Viewer/Operator selector is untouched by the ownership action.
    expect(
      (rows[1].querySelector('[data-testid="manage-access-role-select"]') as HTMLSelectElement)
        .value
    ).toBe('operator');
    expect(el.shadowRoot?.querySelector('[data-testid="manage-access-role-preview"]')).toBeNull();

    (
      el.shadowRoot?.querySelector(
        '[data-testid="manage-access-ownership-confirm-btn"]'
      ) as HTMLElement
    ).click();
    await vi.waitFor(() => expect(posted.length).toBe(1));
    expect(posted[0]).toEqual({ principal_id: BOB_UUID, principal_kind: 'human', role: 'owner' });
    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="manage-access-notice"]')?.textContent
      ).toContain('Granted ownership to Bob Participant');
    });
    expect(changed.length).toBe(1);

    // The authoritative reread now shows two owners: the original owner gains
    // a separate Remove ownership action and the plain Remove button.
    el.desktop = sampleDesktop({
      participants: sampleDesktop().participants.map((p) =>
        p.principal_id === BOB_UUID ? { ...p, role: 'owner' } : p
      ),
    });
    await el.updateComplete;
    rows = Array.from(
      el.shadowRoot!.querySelectorAll('[data-testid="manage-access-participant-row"]')
    );
    expect(rows[0].querySelector('[data-testid="manage-access-owner-protected"]')).toBeNull();
    expect(rows[0].querySelector('[data-testid="manage-access-role-select"]')).toBeNull();
    expect(rows[0].querySelector('[data-testid="manage-access-remove-btn"]')).not.toBeNull();
    (
      rows[0].querySelector('[data-testid="manage-access-demote-owner-btn"]') as HTMLElement
    ).click();
    await el.updateComplete;
    const demoteBox = el.shadowRoot?.querySelector(
      '[data-testid="manage-access-ownership-confirm"]'
    );
    expect(demoteBox?.getAttribute('data-ownership-action')).toBe('demote');
    expect(demoteBox?.textContent).toContain('administration rights');
    (
      el.shadowRoot?.querySelector(
        '[data-testid="manage-access-ownership-confirm-btn"]'
      ) as HTMLElement
    ).click();
    await vi.waitFor(() => expect(posted.length).toBe(2));
    expect(posted[1]).toEqual({
      principal_id: ALICE_UUID,
      principal_kind: 'human',
      role: 'operator',
    });
    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="manage-access-notice"]')?.textContent
      ).toContain('Removed ownership from Alice Owner');
    });
    expect(changed.length).toBe(2);
  });

  it('on a stale roster, 409 last_owner_required rereads the roster, preserves the current Owner, shows the exact guidance and never reports success', async () => {
    // The browser roster still shows Carol as a second owner, but the hub has
    // since demoted her: Alice is the only eligible owner again.
    const staleRoster = sampleDesktop({
      participants: [
        ...sampleDesktop().participants,
        {
          principal_id: CAROL_UUID,
          principal_kind: 'human',
          display_name: 'Carol Engineer',
          role: 'owner',
          grant_source: 'owner_grant',
        },
      ],
    });
    const posted: Array<Record<string, unknown>> = [];
    stubMembersFetch((url, init) => {
      if (url.endsWith('/api/v1/desktops/desk-1/participants') && init?.method === 'POST') {
        posted.push(JSON.parse(init.body as string) as Record<string, unknown>);
        return new Response(
          JSON.stringify({
            error: {
              code: 'last_owner_required',
              message: 'cannot demote the last remaining desktop owner; assign a successor first',
            },
          }),
          { status: 409, headers: { 'Content-Type': 'application/json' } }
        );
      }
      return undefined;
    });
    const el = await mountDialog(staleRoster);
    let rereads = 0;
    el.addEventListener('desktop-access-changed', () => {
      rereads += 1;
    });

    const rows = Array.from(
      el.shadowRoot!.querySelectorAll('[data-testid="manage-access-participant-row"]')
    );
    // Alice (row 0) appears demotable only because the stale roster shows Carol as an owner.
    (
      rows[0].querySelector('[data-testid="manage-access-demote-owner-btn"]') as HTMLElement
    ).click();
    await el.updateComplete;
    (
      el.shadowRoot?.querySelector(
        '[data-testid="manage-access-ownership-confirm-btn"]'
      ) as HTMLElement
    ).click();
    await vi.waitFor(() => expect(posted.length).toBe(1));
    await vi.waitFor(() => {
      const err = el.shadowRoot?.querySelector('[data-testid="manage-access-error"]');
      expect(err?.getAttribute('data-error-code')).toBe('last_owner_required');
      expect(err?.textContent?.trim()).toBe(LAST_OWNER_REQUIRED_MESSAGE);
    });
    // Roster reread requested, no success notice, confirmation gone.
    expect(rereads).toBe(1);
    expect(el.shadowRoot?.querySelector('[data-testid="manage-access-notice"]')).toBeNull();
    expect(
      el.shadowRoot?.querySelector('[data-testid="manage-access-ownership-confirm"]')
    ).toBeNull();

    // The authoritative reread keeps Alice as the Owner and withdraws the action.
    el.desktop = sampleDesktop();
    await el.updateComplete;
    const fresh = Array.from(
      el.shadowRoot!.querySelectorAll('[data-testid="manage-access-participant-row"]')
    );
    expect(
      fresh[0].querySelector('[data-testid="manage-access-participant-role"]')?.textContent?.trim()
    ).toBe('Owner');
    expect(fresh[0].querySelector('[data-testid="manage-access-owner-protected"]')).not.toBeNull();
    expect(fresh[0].querySelector('[data-testid="manage-access-demote-owner-btn"]')).toBeNull();
    expect(
      el.shadowRoot?.querySelector('[data-testid="manage-access-error"]')?.textContent?.trim()
    ).toBe(LAST_OWNER_REQUIRED_MESSAGE);
  });

  it('previews promotion (Viewer -> Operator) without taking control and rereads authoritative state', async () => {
    const postBodies: unknown[] = [];
    stubMembersFetch((url, init) => {
      if (url.endsWith('/api/v1/desktops/desk-1/participants') && init?.method === 'POST') {
        postBodies.push(JSON.parse(typeof init.body === 'string' ? init.body : '{}'));
        return new Response(
          JSON.stringify({
            principal_id: BLANK_UUID,
            principal_kind: 'human',
            role: 'operator',
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        );
      }
      return undefined;
    });

    const el = await mountDialog();
    let changedEvents = 0;
    el.addEventListener('desktop-access-changed', () => {
      changedEvents += 1;
    });

    const rows = Array.from(
      el.shadowRoot!.querySelectorAll('[data-testid="manage-access-participant-row"]')
    );
    const viewerSelect = rows[2].querySelector(
      '[data-testid="manage-access-role-select"]'
    ) as HTMLSelectElement;
    viewerSelect.value = 'operator';
    viewerSelect.dispatchEvent(new Event('change'));
    await el.updateComplete;

    const preview = el.shadowRoot?.querySelector('[data-testid="manage-access-role-preview"]');
    expect(preview?.textContent).toContain('Promotion never takes control automatically');

    (
      el.shadowRoot?.querySelector('[data-testid="manage-access-role-confirm-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => expect(changedEvents).toBe(1));
    expect(postBodies).toHaveLength(1);
    expect(postBodies[0]).toEqual({
      principal_id: BLANK_UUID,
      principal_kind: 'human',
      role: 'operator',
    });
  });

  it('previews demotion (Operator -> Viewer) for active driver, submits, and rereads authoritative state', async () => {
    const postBodies: unknown[] = [];
    stubMembersFetch((url, init) => {
      if (url.endsWith('/api/v1/desktops/desk-1/participants') && init?.method === 'POST') {
        postBodies.push(JSON.parse(typeof init.body === 'string' ? init.body : '{}'));
        return new Response(
          JSON.stringify({
            principal_id: BOB_UUID,
            principal_kind: 'human',
            display_name: 'Bob Participant',
            role: 'viewer',
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        );
      }
      return undefined;
    });

    const el = await mountDialog();
    let changedEvents = 0;
    el.addEventListener('desktop-access-changed', () => {
      changedEvents += 1;
    });

    const rows = Array.from(
      el.shadowRoot!.querySelectorAll('[data-testid="manage-access-participant-row"]')
    );
    const bobSelect = rows[1].querySelector(
      '[data-testid="manage-access-role-select"]'
    ) as HTMLSelectElement;
    bobSelect.value = 'viewer';
    bobSelect.dispatchEvent(new Event('change'));
    await el.updateComplete;

    const preview = el.shadowRoot?.querySelector('[data-testid="manage-access-role-preview"]');
    expect(preview?.textContent).toContain('input will be fenced immediately');
    expect(preview?.textContent).toContain('Watch remains available');

    (
      el.shadowRoot?.querySelector('[data-testid="manage-access-role-confirm-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => expect(changedEvents).toBe(1));
    expect(postBodies).toHaveLength(1);
    expect(postBodies[0]).toEqual({
      principal_id: BOB_UUID,
      principal_kind: 'human',
      role: 'viewer',
    });
  });

  it('requires explicit confirmation for Remove desktop access, states project/conversation membership is unchanged, and rereads', async () => {
    const deletedUrls: string[] = [];
    stubMembersFetch((url, init) => {
      if (url.includes('/api/v1/desktops/desk-1/participants/') && init?.method === 'DELETE') {
        deletedUrls.push(url);
        return new Response(JSON.stringify({ revoked: true }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        });
      }
      return undefined;
    });

    const el = await mountDialog();
    let changedEvents = 0;
    el.addEventListener('desktop-access-changed', () => {
      changedEvents += 1;
    });

    const rows = Array.from(
      el.shadowRoot!.querySelectorAll('[data-testid="manage-access-participant-row"]')
    );
    (rows[1].querySelector('[data-testid="manage-access-remove-btn"]') as HTMLElement).click();
    await el.updateComplete;

    // Must not DELETE before confirmation.
    expect(deletedUrls).toHaveLength(0);
    const confirmBox = el.shadowRoot?.querySelector('[data-testid="manage-access-remove-confirm"]');
    const confirmText = (confirmBox?.textContent ?? '').replace(/\s+/g, ' ');
    expect(confirmText).toContain('without changing project or conversation membership');
    expect(confirmText).toContain('Active control will be paused');

    (
      el.shadowRoot?.querySelector(
        '[data-testid="manage-access-remove-confirm-btn"]'
      ) as HTMLElement
    ).click();
    await vi.waitFor(() => expect(changedEvents).toBe(1));
    expect(deletedUrls).toHaveLength(1);
    expect(deletedUrls[0]).toContain(`/api/v1/desktops/desk-1/participants/${BOB_UUID}`);
  });

  it('invites an eligible project member (Viewer by default, desktop-only wording, zero raw UUIDs) and rereads', async () => {
    const postBodies: unknown[] = [];
    stubMembersFetch((url, init) => {
      if (url.endsWith('/api/v1/desktops/desk-1/participants') && init?.method === 'POST') {
        postBodies.push(JSON.parse(typeof init.body === 'string' ? init.body : '{}'));
        return new Response(
          JSON.stringify({
            principal_id: CAROL_UUID,
            principal_kind: 'human',
            display_name: 'Carol Engineer',
            role: 'viewer',
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        );
      }
      return undefined;
    });

    const el = await mountDialog();
    let changedEvents = 0;
    el.addEventListener('desktop-access-changed', () => {
      changedEvents += 1;
    });

    (
      el.shadowRoot?.querySelector('[data-testid="manage-access-tab-invite"]') as HTMLElement
    ).click();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="manage-access-invite-member-select"]')
      ).not.toBeNull();
    });

    const scopeNote = el.shadowRoot?.querySelector(
      '[data-testid="manage-access-invite-scope-note"]'
    );
    expect(scopeNote?.textContent).toContain('Desktop-only access');

    const memberSelect = el.shadowRoot?.querySelector(
      '[data-testid="manage-access-invite-member-select"]'
    ) as HTMLSelectElement;
    const optionTexts = Array.from(memberSelect.options).map((o) => o.textContent?.trim() ?? '');
    expect(optionTexts.some((t) => t.includes('Carol Engineer'))).toBe(true);
    expect(optionTexts.some((t) => t.includes('qa-bot'))).toBe(true);
    // Existing participants (Alice, Bob) excluded; zero raw UUIDs in option labels.
    expect(optionTexts.some((t) => t.includes('Alice Owner'))).toBe(false);
    expect(optionTexts.some((t) => t.includes(CAROL_UUID))).toBe(false);

    const roleSelect = el.shadowRoot?.querySelector(
      '[data-testid="manage-access-invite-role-select"]'
    ) as HTMLSelectElement;
    expect(roleSelect.value).toBe('viewer');
    expect(Array.from(roleSelect.options).map((o) => o.value)).toEqual(['viewer', 'operator']);

    memberSelect.value = `human:${CAROL_UUID}`;
    memberSelect.dispatchEvent(new Event('change'));
    await el.updateComplete;

    const preview = el.shadowRoot?.querySelector('[data-testid="manage-access-invite-preview"]');
    expect(preview?.textContent).toContain('Grant Carol Engineer desktop-only Viewer access');
    expect(preview?.textContent).toContain('Project and conversation membership will not change');

    const form = el.shadowRoot?.querySelector('form.invite-form') as HTMLFormElement;
    form.dispatchEvent(new Event('submit', { cancelable: true }));
    await vi.waitFor(() => expect(changedEvents).toBe(1));
    expect(postBodies).toHaveLength(1);
    expect(postBodies[0]).toEqual({
      principal_id: CAROL_UUID,
      principal_kind: 'human',
      role: 'viewer',
    });
  });

  it('surfaces 502 host_revocation_unconfirmed, 409 last_owner_required, and 403 honestly', async () => {
    let nextStatus = 502;
    let nextCode = 'host_revocation_unconfirmed';
    let nextMsg = 'desktop host did not confirm the demotion';

    stubMembersFetch((url, init) => {
      if (url.endsWith('/api/v1/desktops/desk-1/participants') && init?.method === 'POST') {
        return new Response(JSON.stringify({ error: { code: nextCode, message: nextMsg } }), {
          status: nextStatus,
          headers: { 'Content-Type': 'application/json' },
        });
      }
      return undefined;
    });

    const el = await mountDialog();
    const rows = Array.from(
      el.shadowRoot!.querySelectorAll('[data-testid="manage-access-participant-row"]')
    );
    const bobSelect = rows[1].querySelector(
      '[data-testid="manage-access-role-select"]'
    ) as HTMLSelectElement;
    bobSelect.value = 'viewer';
    bobSelect.dispatchEvent(new Event('change'));
    await el.updateComplete;

    (
      el.shadowRoot?.querySelector('[data-testid="manage-access-role-confirm-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => {
      const err = el.shadowRoot?.querySelector('[data-testid="manage-access-error"]');
      expect(err?.getAttribute('data-error-status')).toBe('502');
      expect(err?.textContent).toContain('Enforcement pending on desktop host');
    });

    // 409 last_owner_required
    nextStatus = 409;
    nextCode = 'last_owner_required';
    nextMsg = 'cannot demote the last remaining desktop owner';
    (
      el.shadowRoot?.querySelector('[data-testid="manage-access-role-confirm-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => {
      const err = el.shadowRoot?.querySelector('[data-testid="manage-access-error"]');
      expect(err?.getAttribute('data-error-status')).toBe('409');
      expect(err?.textContent?.trim()).toBe(LAST_OWNER_REQUIRED_MESSAGE);
    });
    expect(el.shadowRoot?.querySelector('[data-testid="manage-access-notice"]')).toBeNull();

    // 403 forbidden
    nextStatus = 403;
    nextCode = 'owner_required';
    nextMsg = 'desktop owner role is required';
    (
      el.shadowRoot?.querySelector('[data-testid="manage-access-role-confirm-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => {
      const err = el.shadowRoot?.querySelector('[data-testid="manage-access-error"]');
      expect(err?.getAttribute('data-error-status')).toBe('403');
      expect(err?.textContent).toContain('Permission denied');
    });
  });
});
