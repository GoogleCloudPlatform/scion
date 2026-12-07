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
 * Tests for SCIM-managed badges and UI guardrails across:
 * - admin-users.ts
 * - admin-groups.ts
 * - admin-group-detail.ts
 * - group-form-dialog.ts
 * - group-member-editor.ts
 */

import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';
import type { AdminGroup, AdminUser, GroupMember } from '../../shared/types.js';
import { clearAdminStatus } from '../../client/admin-status.js';
import type { AdminStatus } from '../../lib/admin-permissions.js';
import type { ScionGroupFormDialog } from '../shared/group-form-dialog.js';
import type { ScionGroupMemberEditor } from '../shared/group-member-editor.js';

function jsonResponse(body: unknown, status = 200): Promise<Response> {
  return Promise.resolve(
    new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    })
  );
}

function query(el: HTMLElement, selector: string): Element | null {
  return el.shadowRoot?.querySelector(selector) ?? null;
}

function queryAll(el: HTMLElement, selector: string): Element[] {
  return Array.from(el.shadowRoot?.querySelectorAll(selector) ?? []);
}

describe('admin-users SCIM-managed badges and action locks', () => {
  let element: (HTMLElement & { updateComplete: Promise<boolean> }) | null = null;

  beforeAll(async () => {
    await import('./admin-users.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    clearAdminStatus();
    vi.restoreAllMocks();
  });

  function makeUser(overrides: Partial<AdminUser> = {}): AdminUser {
    return {
      id: 'u-1',
      email: 'user@example.com',
      displayName: 'Example User',
      role: 'member',
      status: 'active',
      created: '2026-01-01T00:00:00Z',
      _capabilities: { actions: ['read', 'update', 'promote', 'suspend', 'delete'] },
      ...overrides,
    };
  }

  async function mountUsers(users: AdminUser[]) {
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        if (path.includes('/auth/me')) {
          return jsonResponse({ id: 'u-self', role: 'admin' });
        }
        if (path.includes('/api/v1/auth/admin-status')) {
          return jsonResponse({
            isAdmin: true,
            isSuperAdmin: true,
            permissions: ['user.read', 'user.invite', 'role_binding.read'],
          } satisfies AdminStatus);
        }
        if (path.includes('/api/v1/users')) {
          return jsonResponse({
            users,
            totalCount: users.length,
            _capabilities: { actions: ['list'] },
          });
        }
        return jsonResponse([]);
      })
    );

    const el = document.createElement('scion-page-admin-users') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(queryAll(el, 'tbody tr')).toHaveLength(users.length);
    });
    await el.updateComplete;
    return el;
  }

  it('renders SCIM badge only for scimManaged users and locks reactivation strictly from server scimReactivateBlocked', async () => {
    const users: AdminUser[] = [
      makeUser({
        id: 'u-scim-active',
        email: 'active-scim@example.com',
        displayName: 'Active SCIM',
        role: 'member',
        status: 'active',
        scimManaged: true,
      }),
      makeUser({
        id: 'u-scim-suspended-member',
        email: 'susp-member@example.com',
        displayName: 'Suspended SCIM Member',
        role: 'member',
        status: 'suspended',
        scimManaged: true,
        scimReactivateBlocked: true,
      }),
      makeUser({
        id: 'u-scim-suspended-hub-admin-binding',
        email: 'susp-hubadmin@example.com',
        displayName: 'Suspended SCIM Hub Admin Binding',
        role: 'member',
        status: 'suspended',
        scimManaged: true,
        // Server omits/clears scimReactivateBlocked for privileged targets (e.g. hub-admin binding or admin_emails)
        scimReactivateBlocked: false,
      }),
      makeUser({
        id: 'u-scim-suspended-admin',
        email: 'susp-admin@example.com',
        displayName: 'Suspended SCIM Admin',
        role: 'admin',
        status: 'suspended',
        scimManaged: true,
      }),
      makeUser({
        id: 'u-local-suspended',
        email: 'local@example.com',
        displayName: 'Local User',
        role: 'member',
        status: 'suspended',
        scimManaged: false,
      }),
    ];

    element = await mountUsers(users);
    const rows = queryAll(element, 'tbody tr');

    // Row 0: active SCIM member — badge shown; Change role, Suspend, Revoke Sessions, Delete all enabled
    expect(rows[0].querySelector('[data-scim-managed-badge]')?.textContent?.trim()).toBe('SCIM');
    const activeItems = Array.from(rows[0].querySelectorAll('sl-menu-item')).map((i) => ({
      text: i.textContent?.trim() ?? '',
      disabled: i.hasAttribute('disabled'),
    }));
    expect(activeItems.some((i) => i.text.includes('Change role') && !i.disabled)).toBe(true);
    expect(activeItems.some((i) => i.text.includes('Suspend') && !i.disabled)).toBe(true);
    expect(activeItems.some((i) => i.text.includes('Revoke Sessions') && !i.disabled)).toBe(true);
    expect(activeItems.some((i) => i.text.includes('Delete') && !i.disabled)).toBe(true);

    // Row 1: suspended non-privileged SCIM user (scimReactivateBlocked=true) — Reactivate disabled, Delete enabled
    expect(rows[1].querySelector('[data-scim-managed-badge]')?.textContent?.trim()).toBe('SCIM');
    const disabledReactivate = rows[1].querySelector('sl-menu-item[data-scim-reactivate-disabled]');
    expect(disabledReactivate).not.toBeNull();
    expect(disabledReactivate?.hasAttribute('disabled')).toBe(true);
    const memberDelete = Array.from(rows[1].querySelectorAll('sl-menu-item')).find((i) =>
      i.textContent?.includes('Delete')
    );
    expect(memberDelete?.hasAttribute('disabled')).toBe(false);

    // Row 2: suspended SCIM user with role='member' but scimReactivateBlocked=false (privileged binding/admin_emails) — Reactivate ENABLED
    expect(rows[2].querySelector('[data-scim-managed-badge]')?.textContent?.trim()).toBe('SCIM');
    expect(rows[2].querySelector('sl-menu-item[data-scim-reactivate-disabled]')).toBeNull();
    const hubAdminReactivate = Array.from(rows[2].querySelectorAll('sl-menu-item')).find((i) =>
      i.textContent?.includes('Reactivate')
    );
    expect(hubAdminReactivate).not.toBeUndefined();
    expect(hubAdminReactivate?.hasAttribute('disabled')).toBe(false);

    // Row 3: suspended admin SCIM user — badge shown, Reactivate remains ENABLED
    expect(rows[3].querySelector('[data-scim-managed-badge]')?.textContent?.trim()).toBe('SCIM');
    expect(rows[3].querySelector('sl-menu-item[data-scim-reactivate-disabled]')).toBeNull();
    const adminReactivate = Array.from(rows[3].querySelectorAll('sl-menu-item')).find((i) =>
      i.textContent?.includes('Reactivate')
    );
    expect(adminReactivate).not.toBeUndefined();
    expect(adminReactivate?.hasAttribute('disabled')).toBe(false);

    // Row 4: local suspended user — no SCIM badge, Reactivate enabled
    expect(rows[4].querySelector('[data-scim-managed-badge]')).toBeNull();
    expect(rows[4].querySelector('sl-menu-item[data-scim-reactivate-disabled]')).toBeNull();
  });
});

describe('admin-groups SCIM-managed badge', () => {
  let element: (HTMLElement & { updateComplete: Promise<boolean> }) | null = null;

  beforeAll(async () => {
    await import('./admin-groups.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
  });

  it('renders SCIM badge with tooltip only for scimManaged groups', async () => {
    const groups: AdminGroup[] = [
      {
        id: 'g-scim',
        name: 'Okta Engineers',
        slug: 'okta-engineers',
        groupType: 'explicit',
        created: '2026-01-01T00:00:00Z',
        updated: '2026-01-01T00:00:00Z',
        scimManaged: true,
        _capabilities: { actions: ['read', 'update', 'delete'] },
      },
      {
        id: 'g-local',
        name: 'Local Team',
        slug: 'local-team',
        groupType: 'explicit',
        created: '2026-01-01T00:00:00Z',
        updated: '2026-01-01T00:00:00Z',
        scimManaged: false,
        _capabilities: { actions: ['read', 'update', 'delete'] },
      },
    ];

    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        if (path.includes('/auth/me')) {
          return jsonResponse({ id: 'u-1' });
        }
        if (path.includes('/api/v1/groups')) {
          return jsonResponse({ groups, totalCount: groups.length });
        }
        return jsonResponse({});
      })
    );

    element = document.createElement('scion-page-admin-groups') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(queryAll(element!, 'tbody tr')).toHaveLength(2);
    });

    const rows = queryAll(element, 'tbody tr');
    const scimBadge = rows[0].querySelector('[data-scim-managed-badge]');
    expect(scimBadge?.textContent?.trim()).toBe('SCIM');
    expect(scimBadge?.closest('sl-tooltip')?.getAttribute('content')).toContain('SCIM');
    expect(rows[1].querySelector('[data-scim-managed-badge]')).toBeNull();
  });
});

describe('admin-group-detail SCIM-managed badge, alert, delete lock, and member editor wiring', () => {
  let element: (HTMLElement & { updateComplete: Promise<boolean> }) | null = null;
  const originalLocation = window.location;

  beforeAll(async () => {
    await import('./admin-group-detail.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    Object.defineProperty(window, 'location', {
      value: originalLocation,
      writable: true,
      configurable: true,
    });
    vi.restoreAllMocks();
  });

  it('shows SCIM badge and alert, disables Delete, and passes scimManaged to member editor', async () => {
    Object.defineProperty(window, 'location', {
      value: { pathname: '/admin/groups/g-scim', search: '' },
      writable: true,
      configurable: true,
    });

    const scimGroup: AdminGroup = {
      id: 'g-scim',
      name: 'Okta Engineers',
      slug: 'okta-engineers',
      description: 'Synced from Okta',
      groupType: 'explicit',
      ownerId: 'u-owner',
      created: '2026-01-01T00:00:00Z',
      updated: '2026-01-01T00:00:00Z',
      scimManaged: true,
      _capabilities: { actions: ['read', 'update', 'delete', 'addMember', 'removeMember'] },
    };

    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        if (path.endsWith('/api/v1/groups/g-scim')) {
          return jsonResponse(scimGroup);
        }
        if (path.endsWith('/api/v1/groups/g-scim/members')) {
          return jsonResponse({ members: [] });
        }
        if (path.includes('/api/v1/users/u-owner')) {
          return jsonResponse({ displayName: 'Owner User' });
        }
        return jsonResponse({});
      })
    );

    element = document.createElement('scion-page-admin-group-detail') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(query(element!, '[data-scim-managed-badge]')).not.toBeNull();
    });

    expect(query(element, '[data-scim-managed-alert]')).not.toBeNull();
    const deleteItem = query(element, '#delete-group-item');
    expect(deleteItem?.hasAttribute('disabled')).toBe(true);
    expect(deleteItem?.hasAttribute('data-scim-delete-disabled')).toBe(true);

    // Edit button remains available so labels can still be managed
    expect(query(element, '#edit-group-btn')).not.toBeNull();

    const memberEditor = query(element, 'scion-group-member-editor') as ScionGroupMemberEditor;
    expect(memberEditor).not.toBeNull();
    expect(memberEditor.scimManaged).toBe(true);
  });
});

describe('scion-group-form-dialog SCIM-managed edit restrictions', () => {
  let element: ScionGroupFormDialog | null = null;

  beforeAll(async () => {
    await import('../shared/group-form-dialog.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
  });

  it('disables Name, Description, and Owner while keeping Labels editable and omitting locked fields from PATCH', async () => {
    const scimGroup: AdminGroup = {
      id: 'g-scim',
      name: 'Okta Engineers',
      slug: 'okta-engineers',
      description: 'Synced description',
      ownerId: 'u-owner',
      labels: { env: 'prod' },
      groupType: 'explicit',
      created: '2026-01-01T00:00:00Z',
      updated: '2026-01-01T00:00:00Z',
      scimManaged: true,
    };

    element = document.createElement('scion-group-form-dialog') as ScionGroupFormDialog;
    element.mode = 'edit';
    element.group = scimGroup;
    document.body.appendChild(element);
    element.show();
    await element.updateComplete;

    expect(query(element, '#name-input')?.hasAttribute('disabled')).toBe(true);
    expect(query(element, 'sl-textarea')?.hasAttribute('disabled')).toBe(true);
    expect(query(element, 'scion-principal-picker')?.hasAttribute('disabled')).toBe(true);

    // Label inputs remain enabled
    const labelInputs = queryAll(element, '.label-row sl-input');
    expect(labelInputs.length).toBeGreaterThan(0);
    expect(labelInputs.every((i) => !i.hasAttribute('disabled'))).toBe(true);

    // Even if locked state were mutated programmatically, buildPatch only includes labels
    (element as unknown as { formName: string }).formName = 'Mutated Name';
    (element as unknown as { formDescription: string }).formDescription = 'Mutated Desc';
    (element as unknown as { editOwnerId: string }).editOwnerId = 'u-other';
    (element as unknown as { formLabels: Array<{ key: string; value: string }> }).formLabels = [
      { key: 'env', value: 'staging' },
    ];
    expect(element.buildPatch()).toEqual({ labels: { env: 'staging' } });
  });
});

describe('scion-group-member-editor SCIM-managed membership locks', () => {
  let element: ScionGroupMemberEditor | null = null;

  beforeAll(async () => {
    await import('../shared/group-member-editor.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
  });

  it('disables Remove for user members and disables User option in Add Member dialog while keeping group/agent working', async () => {
    const members: GroupMember[] = [
      {
        groupId: 'g-scim',
        memberType: 'user',
        memberId: 'u-alice',
        displayName: 'Alice',
        role: 'member',
        addedAt: '2026-01-01T00:00:00Z',
      },
      {
        groupId: 'g-scim',
        memberType: 'group',
        memberId: 'g-nested',
        displayName: 'Nested Team',
        role: 'member',
        addedAt: '2026-01-01T00:00:00Z',
      },
      {
        groupId: 'g-scim',
        memberType: 'agent',
        memberId: 'a-bot',
        displayName: 'deploy-bot',
        role: 'member',
        addedAt: '2026-01-01T00:00:00Z',
      },
    ];

    vi.stubGlobal(
      'fetch',
      vi.fn(() => jsonResponse({ members }))
    );

    element = document.createElement('scion-group-member-editor') as ScionGroupMemberEditor;
    element.groupId = 'g-scim';
    element.scimManaged = true;
    element.capabilities = { actions: ['read', 'addMember', 'removeMember'] };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(queryAll(element!, 'tbody tr')).toHaveLength(3);
    });

    const rows = queryAll(element, 'tbody tr');

    // User row: Remove disabled with SCIM tooltip
    const userRemove = rows[0].querySelector('sl-icon-button[data-scim-managed-remove-disabled]');
    expect(userRemove).not.toBeNull();
    expect(userRemove?.hasAttribute('disabled')).toBe(true);
    expect(userRemove?.closest('sl-tooltip')?.getAttribute('content')).toBe(
      'Human user memberships are managed by SCIM'
    );

    // Group row: Remove remains enabled
    const groupRemove = rows[1].querySelector('sl-icon-button');
    expect(groupRemove).not.toBeNull();
    expect(groupRemove?.hasAttribute('disabled')).toBe(false);

    // Agent row: Remove remains enabled
    const agentRemove = rows[2].querySelector('sl-icon-button');
    expect(agentRemove).not.toBeNull();
    expect(agentRemove?.hasAttribute('disabled')).toBe(false);

    // Open Add Member dialog -> defaults to 'group', disables 'user' option, shows inline hint
    const addBtn = query(element, '.list-header sl-button') as HTMLElement;
    addBtn.click();
    await element.updateComplete;

    const userOption = query(element, 'sl-dialog sl-option[value="user"]');
    const groupOption = query(element, 'sl-dialog sl-option[value="group"]');
    const agentOption = query(element, 'sl-dialog sl-option[value="agent"]');
    expect(userOption?.hasAttribute('disabled')).toBe(true);
    expect(groupOption?.hasAttribute('disabled')).toBe(false);
    expect(agentOption?.hasAttribute('disabled')).toBe(false);
    expect(query(element, '[data-scim-member-hint]')).not.toBeNull();
    expect((element as unknown as { addMemberType: string }).addMemberType).toBe('group');
  });
});

describe('scion-invite-users-dialog single-provision 409 scim_enabled handling', () => {
  let element: (HTMLElement & { open: boolean; updateComplete: Promise<boolean> }) | null = null;

  beforeAll(async () => {
    await import('../shared/invite-users-dialog.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
  });

  it('displays server SCIM message (and fallback when empty) instead of "User already exists." on 409 scim_enabled', async () => {
    let callCount = 0;
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        if (init?.method === 'POST' && path.includes('/api/v1/users')) {
          callCount += 1;
          if (callCount === 1) {
            return jsonResponse(
              {
                error: {
                  code: 'conflict',
                  message:
                    'Manual user provisioning is disabled while SCIM 2.0 provisioning is active.',
                  details: { reason: 'scim_enabled' },
                },
              },
              409
            );
          }
          return jsonResponse(
            {
              error: {
                code: 'conflict',
                details: { reason: 'scim_enabled' },
              },
            },
            409
          );
        }
        return jsonResponse({});
      })
    );

    const feedbackMessages: string[] = [];
    element = document.createElement('scion-invite-users-dialog') as HTMLElement & {
      open: boolean;
      updateComplete: Promise<boolean>;
    };
    element.open = true;
    element.addEventListener('invite-feedback', (e: Event) => {
      const detail = (e as CustomEvent<{ message: string }>).detail;
      feedbackMessages.push(detail.message);
    });
    document.body.appendChild(element);
    await element.updateComplete;

    // Enter a single email + display name to route through POST /api/v1/users (submitSingleProvision)
    const textarea = query(element, 'sl-textarea') as HTMLElement & { value: string };
    textarea.value = 'alice@example.com';
    textarea.dispatchEvent(new Event('sl-input'));
    await element.updateComplete;

    const displayNameInput = query(
      element,
      'sl-input[label="Display name (optional)"]'
    ) as HTMLElement & { value: string };
    displayNameInput.value = 'Alice Smith';
    displayNameInput.dispatchEvent(new Event('sl-input'));
    await element.updateComplete;

    const submitBtn = queryAll(element, 'sl-button').find((b) =>
      b.textContent?.includes('Invite User')
    ) as HTMLElement;
    expect(submitBtn).toBeTruthy();

    // First submit: server provides explicit message
    submitBtn.click();
    await vi.waitFor(() => {
      expect(callCount).toBe(1);
      const alert = query(element!, '.submit-error-alert');
      expect(alert?.textContent).toContain(
        'Manual user provisioning is disabled while SCIM 2.0 provisioning is active.'
      );
    });
    expect(query(element, '.submit-error-alert')?.textContent).not.toContain(
      'User already exists.'
    );
    expect(feedbackMessages[0]).toBe(
      'Manual user provisioning is disabled while SCIM 2.0 provisioning is active.'
    );

    // Second submit: server omits message -> fallback SCIM message is used
    submitBtn.click();
    await vi.waitFor(() => {
      expect(callCount).toBe(2);
      const alert = query(element!, '.submit-error-alert');
      expect(alert?.textContent).toContain(
        'Manual user provisioning is disabled while SCIM provisioning is enabled.'
      );
    });
    expect(feedbackMessages[1]).toBe(
      'Manual user provisioning is disabled while SCIM provisioning is enabled.'
    );
  });
});
