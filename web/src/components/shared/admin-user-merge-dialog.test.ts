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

import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';

import type { AdminUser } from '../../shared/types.js';
import type { AdminStatus } from '../../lib/admin-permissions.js';
import { clearAdminStatus } from '../../client/admin-status.js';
import {
  MULTI_IDENTITY_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
} from '../../utils/feature-flags.js';
import type { ScionAdminUserMergeDialog } from './admin-user-merge-dialog.js';
import type { ScionAdminUserIdentitiesDialog } from './admin-user-identities-dialog.js';
import type { MergePreviewResponse } from '../../shared/multi-identity-types.js';

vi.mock('../../utils/toast.js', () => ({ showToast: vi.fn() }));

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function makeUser(overrides: Partial<AdminUser> = {}): AdminUser {
  return {
    id: 'u-1',
    email: 'alice@example.com',
    displayName: 'Alice Example',
    role: 'member',
    status: 'active',
    created: '2026-01-01T00:00:00Z',
    _capabilities: { actions: ['read', 'update', 'promote', 'suspend', 'delete'] },
    ...overrides,
  } as AdminUser;
}

function makePreview(overrides: Partial<MergePreviewResponse> = {}): MergePreviewResponse {
  return {
    source: {
      id: 'u-src',
      email: 'alice.dup@example.com',
      displayName: 'Alice Dup',
      role: 'admin',
      status: 'active',
    },
    target: {
      id: 'u-tgt',
      email: 'alice@example.com',
      displayName: 'Alice Primary',
      role: 'member',
      status: 'active',
    },
    countsByCategory: {
      identities: 1,
      credentialsRevoked: 1,
      groupMemberships: 2,
      ownedGroups: 0,
      roleBindings: 1,
      policyBindings: 0,
      accessConstraints: 0,
      entitlementBindings: 0,
      usageReservations: 0,
      visitorExclusions: 0,
      agents: 2,
      projects: 0,
      delegationEdges: 0,
      delegationGrantsRevoked: 0,
      agentHolds: 0,
      automations: 0,
      secrets: 1,
      envVars: 0,
      templates: 0,
      skills: 0,
      harnessConfigs: 0,
      skillInjections: 0,
      conversations: 0,
      messages: 0,
      notifications: 0,
      decisionsAndRequests: 0,
      singleRowTables: 0,
      voiceRecords: 0,
    },
    keyConflicts: [{ category: 'secret', key: 'GITHUB_TOKEN', defaultResolution: 'keep_target' }],
    singleRowConflicts: [],
    resolutionDefaults: { 'secret:GITHUB_TOKEN': 'keep_target' },
    previewHash: 'sha256-admin-preview-999',
    expiresAt: '2026-12-26T03:00:00Z',
    ...overrides,
  };
}

async function settle(el: HTMLElement & { updateComplete: Promise<boolean> }): Promise<void> {
  await el.updateComplete;
  await new Promise((r) => setTimeout(r, 40));
  await el.updateComplete;
}

describe('Admin Users multi-identity UI', () => {
  beforeAll(async () => {
    await import('./admin-user-merge-dialog.js');
    await import('./admin-user-identities-dialog.js');
    await import('../pages/admin-users.js');
  });

  afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    clearAdminStatus();
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    document.body.innerHTML = '';
  });

  it('hides Merge Users button, Merge History tab, and menu items on Admin Users when flag is off', async () => {
    setFeatureFlag(MULTI_IDENTITY_FLAG, false);
    const users = [
      makeUser({ id: 'u-self', email: 'admin@example.com', role: 'admin' }),
      makeUser({ id: 'u-other', email: 'other@example.com', role: 'member' }),
    ];

    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.includes('/auth/me'))
          return Promise.resolve(jsonResponse({ id: 'u-self', role: 'admin' }));
        if (path.includes('/api/v1/auth/admin-status')) {
          return Promise.resolve(
            jsonResponse({
              isAdmin: true,
              isSuperAdmin: true,
              permissions: ['user.read', 'user.update', 'user.invite', 'user.merge'],
            } satisfies AdminStatus)
          );
        }
        if (path.includes('/api/v1/users')) {
          return Promise.resolve(jsonResponse({ users, totalCount: users.length }));
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const page = document.createElement('scion-page-admin-users') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(page);
    await settle(page);

    expect(page.shadowRoot?.querySelector('[data-testid="open-merge-users-btn"]')).toBeNull();
    expect(page.shadowRoot?.querySelector('[data-testid="merge-history-tab"]')).toBeNull();
    expect(page.shadowRoot?.querySelector('[data-testid="view-identities-menu-item"]')).toBeNull();
    expect(page.shadowRoot?.querySelector('[data-testid="merge-user-menu-item"]')).toBeNull();
  });

  it('shows Merge Users button and Merge History tab when hub.multi_identity is on', async () => {
    setFeatureFlag(MULTI_IDENTITY_FLAG, true);
    const users = [
      makeUser({ id: 'u-self', email: 'admin@example.com', role: 'admin' }),
      makeUser({ id: 'u-other', email: 'other@example.com', role: 'member' }),
    ];

    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.includes('/auth/me'))
          return Promise.resolve(jsonResponse({ id: 'u-self', role: 'admin' }));
        if (path.includes('/api/v1/auth/admin-status')) {
          return Promise.resolve(
            jsonResponse({
              isAdmin: true,
              isSuperAdmin: true,
              permissions: ['user.read', 'user.update', 'user.invite', 'user.merge'],
            } satisfies AdminStatus)
          );
        }
        if (path.includes('/api/v1/admin/users/merges')) {
          return Promise.resolve(
            jsonResponse({
              merges: [
                {
                  id: 'm-1',
                  sourceUserId: 'u-old',
                  targetUserId: 'u-other',
                  initiatedByUserId: 'u-self',
                  mode: 'admin',
                  status: 'completed',
                  sourceEmailSnapshot: 'old@example.com',
                  targetEmailSnapshot: 'other@example.com',
                  previewHash: 'h1',
                  manifestJson: '{}',
                  mergedAt: '2026-12-25T10:00:00Z',
                },
              ],
              totalCount: 1,
            })
          );
        }
        if (path.includes('/api/v1/users')) {
          return Promise.resolve(jsonResponse({ users, totalCount: users.length }));
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const page = document.createElement('scion-page-admin-users') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(page);
    await settle(page);

    expect(page.shadowRoot?.querySelector('[data-testid="open-merge-users-btn"]')).not.toBeNull();
    const mergesTab = page.shadowRoot?.querySelector(
      '[data-testid="merge-history-tab"]'
    ) as HTMLButtonElement;
    expect(mergesTab).not.toBeNull();

    mergesTab.click();
    await settle(page);
    const table = page.shadowRoot?.querySelector('[data-testid="merge-history-table"]');
    expect(table).not.toBeNull();
    expect(table?.textContent).toContain('old@example.com');
    expect(table?.textContent).toContain('other@example.com');
  });

  it('runs two-step admin merge (preview -> admin promotion warning -> conflict resolution -> commit)', async () => {
    const src = makeUser({ id: 'u-src', email: 'alice.dup@example.com', role: 'admin' });
    const tgt = makeUser({ id: 'u-tgt', email: 'alice@example.com', role: 'member' });
    const preview = makePreview({ adminPromotionExpected: true });
    const calls: Array<{ method: string; path: string; body?: unknown }> = [];

    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        const method = init?.method ?? 'GET';
        calls.push({
          method,
          path,
          body: typeof init?.body === 'string' ? JSON.parse(init.body) : undefined,
        });
        if (path.endsWith('/api/v1/admin/users/merge/preview')) {
          return Promise.resolve(jsonResponse(preview));
        }
        if (path.endsWith('/api/v1/admin/users/merge/commit')) {
          return Promise.resolve(
            jsonResponse({
              mergeId: 'merge-admin-1',
              sourceUserId: src.id,
              targetUserId: tgt.id,
              mode: 'admin',
              previewHash: preview.previewHash,
              adminPromoted: true,
              mergedAt: '2026-12-26T02:00:00Z',
            })
          );
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const dialog = document.createElement(
      'scion-admin-user-merge-dialog'
    ) as ScionAdminUserMergeDialog;
    dialog.users = [src, tgt];
    dialog.initialSourceUserId = src.id;
    dialog.open = true;
    const mergedSpy = vi.fn();
    dialog.addEventListener('user-merged', mergedSpy);
    document.body.appendChild(dialog);
    await settle(dialog);

    // Select target user
    const targetSelect = dialog.shadowRoot?.querySelector(
      '[data-testid="merge-target-select"]'
    ) as HTMLElement & { value: string };
    targetSelect.value = tgt.id;
    targetSelect.dispatchEvent(new CustomEvent('sl-change', { bubbles: true }));
    await settle(dialog);

    // Step 1 -> Preview
    const previewBtn = dialog.shadowRoot?.querySelector(
      '[data-testid="admin-merge-preview-btn"]'
    ) as HTMLElement;
    previewBtn.click();
    await settle(dialog);

    expect(
      calls.some(
        (c) =>
          c.method === 'POST' &&
          c.path.endsWith('/api/v1/admin/users/merge/preview') &&
          JSON.stringify(c.body) === JSON.stringify({ sourceUserId: src.id, targetUserId: tgt.id })
      )
    ).toBe(true);

    // Admin promotion warning is shown
    expect(
      dialog.shadowRoot?.querySelector('[data-testid="admin-promotion-warning"]')
    ).not.toBeNull();

    // Change conflict resolution to rename_source
    const conflictSelect = dialog.shadowRoot?.querySelector(
      '[data-testid="conflict-resolution-select"]'
    ) as HTMLElement & { value: string };
    conflictSelect.value = 'rename_source';
    conflictSelect.dispatchEvent(new CustomEvent('sl-change', { bubbles: true }));
    await settle(dialog);

    // Step 2 -> Commit
    const commitBtn = dialog.shadowRoot?.querySelector(
      '[data-testid="admin-merge-commit-btn"]'
    ) as HTMLElement;
    commitBtn.click();
    await settle(dialog);

    const commitCall = calls.find(
      (c) => c.method === 'POST' && c.path.endsWith('/api/v1/admin/users/merge/commit')
    );
    expect(commitCall?.body).toEqual({
      sourceUserId: src.id,
      targetUserId: tgt.id,
      previewHash: 'sha256-admin-preview-999',
      conflictResolutions: { 'secret:GITHUB_TOKEN': 'rename_source' },
    });
    expect(mergedSpy).toHaveBeenCalledTimes(1);
  });

  it('blocks commit when running agents are present on source user', async () => {
    const src = makeUser({ id: 'u-src', email: 'alice.dup@example.com' });
    const tgt = makeUser({ id: 'u-tgt', email: 'alice@example.com' });
    const preview = makePreview({ runningAgentIds: ['agent-running-1', 'agent-running-2'] });

    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.endsWith('/api/v1/admin/users/merge/preview')) {
          return Promise.resolve(jsonResponse(preview));
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const dialog = document.createElement(
      'scion-admin-user-merge-dialog'
    ) as ScionAdminUserMergeDialog;
    dialog.users = [src, tgt];
    dialog.initialSourceUserId = src.id;
    dialog.open = true;
    document.body.appendChild(dialog);
    await settle(dialog);

    const targetSelect = dialog.shadowRoot?.querySelector(
      '[data-testid="merge-target-select"]'
    ) as HTMLElement & { value: string };
    targetSelect.value = tgt.id;
    targetSelect.dispatchEvent(new CustomEvent('sl-change', { bubbles: true }));
    await settle(dialog);

    const previewBtn = dialog.shadowRoot?.querySelector(
      '[data-testid="admin-merge-preview-btn"]'
    ) as HTMLElement;
    previewBtn.click();
    await settle(dialog);

    const blocker = dialog.shadowRoot?.querySelector(
      '[data-testid="admin-merge-running-agents-blocker"]'
    );
    expect(blocker).not.toBeNull();
    expect(blocker?.textContent).toContain('agent-running-1');

    const commitBtn = dialog.shadowRoot?.querySelector(
      '[data-testid="admin-merge-commit-btn"]'
    ) as HTMLElement;
    expect(commitBtn.hasAttribute('disabled')).toBe(true);
  });

  it('displays user linked identities and supports admin unlink in identities dialog', async () => {
    const user = makeUser({ id: 'u-1', email: 'alice@example.com' });
    let identities = [
      {
        id: 'id-1',
        provider: 'google',
        email: 'alice@example.com',
        emailVerified: true,
        isPrimary: true,
        createdAt: '2026-01-01T00:00:00Z',
      },
      {
        id: 'id-2',
        provider: 'google',
        email: 'alice@gmail.com',
        emailVerified: true,
        isPrimary: false,
        createdAt: '2026-01-02T00:00:00Z',
      },
    ];
    let deletedPath = '';

    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (
          path.endsWith('/api/v1/admin/users/u-1/identities') &&
          (!init?.method || init.method === 'GET')
        ) {
          return Promise.resolve(jsonResponse({ identities }));
        }
        if (path.endsWith('/api/v1/admin/users/u-1/identities/id-2') && init?.method === 'DELETE') {
          deletedPath = path;
          identities = [identities[0]];
          return Promise.resolve(jsonResponse({ unlinkedIdentityId: 'id-2' }));
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const dialog = document.createElement(
      'scion-admin-user-identities-dialog'
    ) as ScionAdminUserIdentitiesDialog;
    dialog.canUnlink = true;
    dialog.user = user;
    document.body.appendChild(dialog);
    await settle(dialog);

    const rows = dialog.shadowRoot?.querySelectorAll('[data-testid="admin-identity-row"]');
    expect(rows?.length).toBe(2);

    const unlinkBtns = dialog.shadowRoot?.querySelectorAll('[data-testid="admin-unlink-btn"]');
    (unlinkBtns?.[1] as HTMLElement).click();
    await settle(dialog);

    const confirmBtn = dialog.shadowRoot?.querySelector(
      '[data-testid="admin-confirm-unlink-btn"]'
    ) as HTMLElement;
    confirmBtn.click();
    await settle(dialog);

    expect(deletedPath).toBe('/api/v1/admin/users/u-1/identities/id-2');
    expect(dialog.shadowRoot?.querySelectorAll('[data-testid="admin-identity-row"]').length).toBe(
      1
    );
  });

  it('hides Linked Identities action and Merge History tab when viewer lacks user.update', async () => {
    setFeatureFlag(MULTI_IDENTITY_FLAG, true);
    const users = [
      makeUser({ id: 'u-self', email: 'admin@example.com', role: 'admin' }),
      makeUser({ id: 'u-other', email: 'other@example.com', role: 'member' }),
    ];
    const requestedPaths: string[] = [];

    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        requestedPaths.push(path);
        if (path.includes('/auth/me')) {
          return Promise.resolve(jsonResponse({ id: 'u-self', role: 'admin' }));
        }
        if (path.includes('/api/v1/auth/admin-status')) {
          return Promise.resolve(
            jsonResponse({
              isAdmin: true,
              isSuperAdmin: false,
              permissions: ['user.read', 'user.merge'],
            } satisfies AdminStatus)
          );
        }
        if (path.includes('/api/v1/users')) {
          return Promise.resolve(jsonResponse({ users, totalCount: users.length }));
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const page = document.createElement('scion-page-admin-users') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(page);
    await settle(page);

    expect(page.shadowRoot?.querySelector('[data-testid="view-identities-menu-item"]')).toBeNull();
    expect(page.shadowRoot?.querySelector('[data-testid="merge-history-tab"]')).toBeNull();
    expect(requestedPaths.some((p) => p.includes('/identities') || p.includes('/merges'))).toBe(
      false
    );
  });
});
