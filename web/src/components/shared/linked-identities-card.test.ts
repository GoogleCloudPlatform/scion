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

import {
  MULTI_IDENTITY_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
} from '../../utils/feature-flags.js';
import type { ScionLinkedIdentitiesCard } from './linked-identities-card.js';
import type {
  LinkedIdentityView,
  MergePreviewResponse,
} from '../../shared/multi-identity-types.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function makeIdentity(overrides: Partial<LinkedIdentityView> = {}): LinkedIdentityView {
  return {
    id: 'id-1',
    provider: 'google',
    email: 'alice@example.com',
    emailVerified: true,
    hostedDomain: 'example.com',
    displayName: 'Alice Example',
    isPrimary: true,
    isCurrentSession: true,
    createdAt: '2026-01-10T12:00:00Z',
    lastLoginAt: '2026-12-20T12:00:00Z',
    ...overrides,
  };
}

function makePreview(overrides: Partial<MergePreviewResponse> = {}): MergePreviewResponse {
  return {
    source: {
      id: 'u-src',
      email: 'alice.alt@gmail.com',
      displayName: 'Alice Alt',
      role: 'member',
      status: 'active',
    },
    target: {
      id: 'u-tgt',
      email: 'alice@example.com',
      displayName: 'Alice Example',
      role: 'member',
      status: 'active',
    },
    countsByCategory: {
      identities: 1,
      credentialsRevoked: 2,
      groupMemberships: 1,
      ownedGroups: 0,
      roleBindings: 0,
      policyBindings: 0,
      accessConstraints: 0,
      entitlementBindings: 0,
      usageReservations: 0,
      visitorExclusions: 0,
      agents: 3,
      projects: 1,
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
    keyConflicts: [{ category: 'secret', key: 'API_KEY', defaultResolution: 'keep_target' }],
    singleRowConflicts: [],
    resolutionDefaults: { 'secret:API_KEY': 'keep_target' },
    previewHash: 'sha256-preview-abc123',
    expiresAt: '2026-12-26T02:00:00Z',
    ...overrides,
  };
}

async function settle(el: HTMLElement & { updateComplete: Promise<boolean> }): Promise<void> {
  await el.updateComplete;
  await new Promise((r) => setTimeout(r, 30));
  await el.updateComplete;
}

describe('Profile Settings Linked Identities card', () => {
  beforeAll(async () => {
    await import('./linked-identities-card.js');
    await import('../pages/profile-settings.js');
  });

  afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    window.history.replaceState(null, '', '/profile/settings');
    document.body.innerHTML = '';
  });

  it('hides the Linked Identities card in Profile Settings when hub.multi_identity is off', async () => {
    setFeatureFlag(MULTI_IDENTITY_FLAG, false);
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.endsWith('/auth/me')) {
          return Promise.resolve(jsonResponse({ id: 'u1', email: 'alice@example.com' }));
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const el = document.createElement('scion-page-profile-settings') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(el);
    await settle(el);

    expect(el.shadowRoot?.querySelector('scion-linked-identities-card')).toBeNull();
  });

  it('renders the Linked Identities card in Profile Settings when hub.multi_identity is on', async () => {
    setFeatureFlag(MULTI_IDENTITY_FLAG, true);
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.endsWith('/auth/me')) {
          return Promise.resolve(jsonResponse({ id: 'u1', email: 'alice@example.com' }));
        }
        if (path.endsWith('/api/v1/users/me/identities')) {
          return Promise.resolve(
            jsonResponse({ identities: [makeIdentity()], allowSelfServiceMerge: true })
          );
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const el = document.createElement('scion-page-profile-settings') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(el);
    await settle(el);

    expect(el.shadowRoot?.querySelector('scion-linked-identities-card')).not.toBeNull();
  });

  it('lists identities with badges, disables unlink on sole identity, and hides Merge when allowSelfServiceMerge is false', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.endsWith('/api/v1/users/me/identities')) {
          return Promise.resolve(
            jsonResponse({
              identities: [makeIdentity()],
              allowSelfServiceMerge: false,
            })
          );
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const card = document.createElement(
      'scion-linked-identities-card'
    ) as ScionLinkedIdentitiesCard;
    document.body.appendChild(card);
    await settle(card);

    const rows = card.shadowRoot?.querySelectorAll('[data-testid="linked-identity-row"]');
    expect(rows?.length).toBe(1);
    expect(card.shadowRoot?.querySelector('[data-testid="primary-badge"]')).not.toBeNull();
    expect(card.shadowRoot?.querySelector('[data-testid="verified-badge"]')).not.toBeNull();
    expect(card.shadowRoot?.querySelector('[data-testid="current-session-badge"]')).not.toBeNull();

    const unlinkBtn = card.shadowRoot?.querySelector(
      '[data-testid="unlink-identity-btn"]'
    ) as HTMLElement & { disabled?: boolean };
    expect(unlinkBtn?.hasAttribute('disabled')).toBe(true);

    // "Merge Another Account" must be hidden when allowSelfServiceMerge is false.
    expect(card.shadowRoot?.querySelector('[data-testid="merge-another-account-btn"]')).toBeNull();
  });

  it('supports Link Google Account redirect and step-up reauth handling', async () => {
    let stepUp = true;
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.endsWith('/api/v1/users/me/identities')) {
          return Promise.resolve(
            jsonResponse({ identities: [makeIdentity()], allowSelfServiceMerge: true })
          );
        }
        if (path.endsWith('/api/v1/users/me/identities/link/start') && init?.method === 'POST') {
          if (stepUp) {
            return Promise.resolve(
              jsonResponse(
                {
                  error: {
                    code: 'step_up_required',
                    message: 'recent re-authentication required',
                    details: { reauthUrl: '/auth/login?reauth=1&return_to=%2Fprofile%2Fsettings' },
                  },
                },
                403
              )
            );
          }
          return Promise.resolve(
            jsonResponse({ authorizeUrl: 'https://accounts.google.com/o/oauth2/v2/auth?state=abc' })
          );
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const card = document.createElement(
      'scion-linked-identities-card'
    ) as ScionLinkedIdentitiesCard;
    const navSpy = vi.fn();
    card.navigateToUrl = navSpy;
    document.body.appendChild(card);
    await settle(card);

    // Merge button is visible when allowSelfServiceMerge is true.
    expect(
      card.shadowRoot?.querySelector('[data-testid="merge-another-account-btn"]')
    ).not.toBeNull();

    const linkBtn = card.shadowRoot?.querySelector(
      '[data-testid="link-google-btn"]'
    ) as HTMLElement;
    linkBtn.click();
    await settle(card);

    // Step-up banner & reauth button shown
    const reauthBtn = card.shadowRoot?.querySelector(
      '[data-testid="step-up-reauth-btn"]'
    ) as HTMLElement;
    expect(reauthBtn).not.toBeNull();
    reauthBtn.click();
    expect(navSpy).toHaveBeenCalledWith('/auth/login?reauth=1&return_to=%2Fprofile%2Fsettings');

    // Now simulate fresh auth_time -> redirects to authorizeUrl
    stepUp = false;
    linkBtn.click();
    await settle(card);
    expect(navSpy).toHaveBeenCalledWith('https://accounts.google.com/o/oauth2/v2/auth?state=abc');
  });

  it('promotes a secondary identity to primary and unlinks a primary identity with replacement', async () => {
    const id1 = makeIdentity({ id: 'id-1', email: 'alice@example.com', isPrimary: true });
    const id2 = makeIdentity({
      id: 'id-2',
      email: 'alice@gmail.com',
      hostedDomain: '',
      isPrimary: false,
      isCurrentSession: false,
    });
    let current = [id1, id2];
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
        if (path.endsWith('/api/v1/users/me/identities') && method === 'GET') {
          return Promise.resolve(
            jsonResponse({ identities: current, allowSelfServiceMerge: true })
          );
        }
        if (path.endsWith('/api/v1/users/me/identities/id-2/primary') && method === 'PUT') {
          current = [
            { ...id1, isPrimary: false },
            { ...id2, isPrimary: true },
          ];
          return Promise.resolve(jsonResponse({}));
        }
        if (path.endsWith('/api/v1/users/me/identities/id-2') && method === 'DELETE') {
          current = [{ ...id1, isPrimary: true }];
          return Promise.resolve(
            jsonResponse({ unlinkedIdentityId: 'id-2', newPrimaryIdentityId: 'id-1' })
          );
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const card = document.createElement(
      'scion-linked-identities-card'
    ) as ScionLinkedIdentitiesCard;
    document.body.appendChild(card);
    await settle(card);

    // Promote id-2 to primary
    const setPrimaryBtn = card.shadowRoot?.querySelector(
      '[data-testid="set-primary-btn"]'
    ) as HTMLElement;
    setPrimaryBtn.click();
    await settle(card);
    expect(calls.some((c) => c.method === 'PUT' && c.path.endsWith('/id-2/primary'))).toBe(true);

    // Unlink primary identity id-2 -> dialog pre-selects id-1 as replacement primary
    const rows = card.shadowRoot?.querySelectorAll('[data-testid="linked-identity-row"]');
    const id2Row = Array.from(rows ?? []).find(
      (r) => r.getAttribute('data-identity-id') === 'id-2'
    );
    const unlinkBtn = id2Row?.querySelector('[data-testid="unlink-identity-btn"]') as HTMLElement;
    unlinkBtn.click();
    await settle(card);

    expect(
      card.shadowRoot?.querySelector('[data-testid="unlink-replacement-primary-select"]')
    ).not.toBeNull();

    const confirmBtn = card.shadowRoot?.querySelector(
      '[data-testid="confirm-unlink-btn"]'
    ) as HTMLElement;
    confirmBtn.click();
    await settle(card);

    const delCall = calls.find((c) => c.method === 'DELETE' && c.path.endsWith('/id-2'));
    expect(delCall).toBeDefined();
    expect(delCall?.body).toEqual({ newPrimaryIdentityId: 'id-1' });
  });

  it('consumes ?merge_ticket, loads POST preview, and commits self-service merge with previewHash', async () => {
    window.history.replaceState(null, '', '/profile/settings?merge_ticket=ticket-xyz');
    const preview = makePreview();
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
        if (path.endsWith('/api/v1/users/me/identities')) {
          return Promise.resolve(
            jsonResponse({ identities: [makeIdentity()], allowSelfServiceMerge: true })
          );
        }
        if (path.endsWith('/api/v1/users/me/merge/preview') && method === 'POST') {
          return Promise.resolve(jsonResponse(preview));
        }
        if (path.endsWith('/api/v1/users/me/merge/commit') && method === 'POST') {
          return Promise.resolve(
            jsonResponse({
              mergeId: 'merge-12345678',
              sourceUserId: 'u-src',
              targetUserId: 'u-tgt',
              mode: 'self_service',
              previewHash: preview.previewHash,
              mergedAt: '2026-12-26T01:30:00Z',
            })
          );
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const card = document.createElement(
      'scion-linked-identities-card'
    ) as ScionLinkedIdentitiesCard;
    document.body.appendChild(card);
    await settle(card);

    // Ticket stripped from URL
    expect(window.location.search).toBe('');

    // Preview called with POST + JSON { ticketId }
    const previewCall = calls.find(
      (c) => c.method === 'POST' && c.path.endsWith('/api/v1/users/me/merge/preview')
    );
    expect(previewCall?.body).toEqual({ ticketId: 'ticket-xyz' });

    const dialog = card.shadowRoot?.querySelector('[data-testid="self-service-merge-dialog"]');
    expect(dialog).not.toBeNull();
    expect(dialog?.textContent).toContain('alice.alt@gmail.com');

    const commitBtn = card.shadowRoot?.querySelector(
      '[data-testid="confirm-self-service-merge-btn"]'
    ) as HTMLElement;
    commitBtn.click();
    await settle(card);

    const commitCall = calls.find(
      (c) => c.method === 'POST' && c.path.endsWith('/api/v1/users/me/merge/commit')
    );
    expect(commitCall?.body).toEqual({
      ticketId: 'ticket-xyz',
      previewHash: 'sha256-preview-abc123',
      conflictResolutions: { 'secret:API_KEY': 'keep_target' },
    });

    expect(card.shadowRoot?.querySelector('[data-testid="self-service-merge-dialog"]')).toBeNull();
    expect(card.shadowRoot?.textContent).toContain('Merged alice.alt@gmail.com');
  });

  it('keeps Merge Another Account hidden when loading identities fails', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() => Promise.resolve(jsonResponse({ error: { message: 'boom' } }, 500)))
    );

    const card = document.createElement(
      'scion-linked-identities-card'
    ) as ScionLinkedIdentitiesCard;
    document.body.appendChild(card);
    await settle(card);

    expect(card.shadowRoot?.querySelector('[data-testid="merge-another-account-btn"]')).toBeNull();
    expect(
      card.shadowRoot?.querySelector('[data-testid="linked-identities-load-error"]')
    ).not.toBeNull();
  });
});
