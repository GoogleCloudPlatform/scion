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

import './artifact-request-review-dialog.js';
import { reviewerAccessHint } from './artifact-request-review-dialog.js';
import type { ScionArtifactRequestReviewDialog } from './artifact-request-review-dialog.js';
import type {
  Artifact,
  ArtifactGrant,
  CreateReviewRequestsResponse,
} from '../../client/artifacts.js';

const ARTIFACT: Artifact = {
  id: '22222222-2222-2222-2222-222222222222',
  ref: 'scion://artifact/22222222-2222-2222-2222-222222222222',
  scopeKind: 'project',
  scopeRef: '11111111-1111-1111-1111-111111111111',
  ownerKind: 'user',
  ownerRef: 'u-alice',
  title: 'Launch Plan',
  currentSeq: 2,
  createdAt: '2026-11-25T00:00:00Z',
  updatedAt: '2026-11-25T00:00:00Z',
};

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

async function settle(el: ScionArtifactRequestReviewDialog): Promise<void> {
  for (let i = 0; i < 4; i++) {
    await new Promise((r) => setTimeout(r, 0));
    await el.updateComplete;
  }
}

describe('scion-artifact-request-review-dialog', () => {
  let fetchMock: ReturnType<typeof vi.fn<typeof fetch>>;

  beforeEach(() => {
    fetchMock = vi.fn<typeof fetch>();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    document.body.innerHTML = '';
  });

  async function mount(): Promise<ScionArtifactRequestReviewDialog> {
    const el = document.createElement(
      'scion-artifact-request-review-dialog'
    ) as ScionArtifactRequestReviewDialog;
    el.artifact = ARTIFACT;
    el.currentUserId = 'u-alice';
    el.open = true;
    document.body.appendChild(el);
    await settle(el);
    return el;
  }

  it('searches users (excluding self), picks reviewers, validates 1000-rune note, and shows per-reviewer results', async () => {
    const responseBody: CreateReviewRequestsResponse = {
      requests: [
        {
          reviewer: 'user:u-bob',
          outcome: 'created',
          access: 'existing',
          notified: true,
          request: {
            id: 'rr-1',
            reviewer: { ref: 'u-bob', displayName: 'Bob' },
            requester: { kind: 'user', ref: 'u-alice', displayName: 'Alice' },
            requestedSeq: 2,
            note: 'Please check section 2',
            access: 'existing',
            state: 'open',
            createdAt: '2026-11-25T10:00:00Z',
          },
        },
        {
          reviewer: 'user:u-carol',
          outcome: 'reminded',
          access: 'existing',
          notified: false,
          notifySkipped: 'rate_limited',
        },
        {
          reviewer: 'user:u-dave',
          outcome: 'unchanged',
          access: 'existing',
          notified: false,
        },
        {
          reviewer: 'user:u-eve',
          outcome: 'refused',
          code: 'reviewer_cannot_review',
          notified: false,
        },
      ],
    };

    fetchMock.mockImplementation((input: string | URL) => {
      const url = String(input);
      if (url.startsWith('/api/v1/users?search=')) {
        return Promise.resolve(
          jsonResponse({
            users: [
              { id: 'u-alice', email: 'alice@example.com', displayName: 'Alice' },
              { id: 'u-bob', email: 'bob@example.com', displayName: 'Bob' },
              { id: 'u-carol', email: 'carol@example.com', displayName: 'Carol' },
              { id: 'u-dave', email: 'dave@example.com', displayName: 'Dave' },
              { id: 'u-eve', email: 'eve@example.com', displayName: 'Eve' },
            ],
          })
        );
      }
      if (url === `/api/v1/artifacts/${ARTIFACT.id}/review-requests`) {
        return Promise.resolve(jsonResponse(responseBody));
      }
      return Promise.resolve(jsonResponse({ error: 'unexpected' }, 500));
    });

    const el = await mount();
    const events: CreateReviewRequestsResponse[] = [];
    el.addEventListener('artifact-review-requested', (e) => {
      events.push((e as CustomEvent<CreateReviewRequestsResponse>).detail);
    });

    // Search for users; Alice (self) must be excluded.
    const searchInput = el.shadowRoot!.querySelector('.reviewer-search') as HTMLElement & {
      value: string;
    };
    searchInput.value = 'example';
    searchInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await new Promise((r) => setTimeout(r, 300));
    await settle(el);

    const suggestionButtons = [
      ...el.shadowRoot!.querySelectorAll('.suggestions button'),
    ] as HTMLButtonElement[];
    expect(suggestionButtons.map((b) => b.textContent?.replace(/\s+/g, ' ').trim())).toEqual([
      'Bob bob@example.com',
      'Carol carol@example.com',
      'Dave dave@example.com',
      'Eve eve@example.com',
    ]);

    // Pick Bob, then search again to pick Carol, Dave, Eve.
    for (let i = 0; i < 4; i++) {
      const first = el.shadowRoot!.querySelector('.suggestions button') as HTMLButtonElement;
      first.click();
      await settle(el);
      if (i < 3) {
        searchInput.value = 'example';
        searchInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
        await new Promise((r) => setTimeout(r, 300));
        await settle(el);
      }
    }

    const selectedRows = [...el.shadowRoot!.querySelectorAll('.selected-list .selected-row')];
    expect(selectedRows).toHaveLength(4);

    // Note > 1000 runes disables Submit (emoji counts as 1 rune each).
    const textarea = el.shadowRoot!.querySelector('.request-note') as HTMLElement & {
      value: string;
    };
    const submitBtn = el.shadowRoot!.querySelector('.submit-request-btn') as HTMLButtonElement;
    textarea.value = '😀'.repeat(1001);
    textarea.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await settle(el);
    expect(el.shadowRoot!.textContent).toContain('1001 / 1000');
    expect(submitBtn.hasAttribute('disabled')).toBe(true);

    // Valid note re-enables Submit.
    textarea.value = 'Please check section 2';
    textarea.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await settle(el);
    expect(el.shadowRoot!.textContent).toContain('22 / 1000');
    expect(submitBtn.hasAttribute('disabled')).toBe(false);

    submitBtn.click();
    await settle(el);

    // Verify POST payload.
    const postCall = fetchMock.mock.calls.find((c) => {
      const u = typeof c[0] === 'string' ? c[0] : c[0] instanceof URL ? c[0].toString() : c[0].url;
      return u === `/api/v1/artifacts/${ARTIFACT.id}/review-requests`;
    });
    expect(postCall).toBeDefined();
    expect(JSON.parse((postCall![1] as RequestInit).body as string)).toEqual({
      reviewers: ['user:u-bob', 'user:u-carol', 'user:u-dave', 'user:u-eve'],
      note: 'Please check section 2',
    });

    // Verify per-reviewer outcomes rendered.
    const rows = [...el.shadowRoot!.querySelectorAll('.result-row')];
    expect(rows).toHaveLength(4);
    expect(rows[0].textContent).toContain('Bob');
    expect(rows[0].textContent).toContain('Requested');
    expect(rows[0].textContent).toContain('Notified');
    expect(rows[1].textContent).toContain('Carol');
    expect(rows[1].textContent).toContain('Reminded');
    expect(rows[1].textContent).toContain('rate limited');
    expect(rows[2].textContent).toContain('Dave');
    expect(rows[2].textContent).toContain('Already requested');
    expect(rows[2].textContent).toContain('24-hour cooldown');
    expect(rows[3].textContent).toContain('Eve');
    expect(rows[3].textContent).toContain('Refused');
    expect(rows[3].textContent).toContain('reviewer_cannot_review');

    expect(events).toHaveLength(1);
    expect(events[0].requests).toHaveLength(4);
  });

  it('shows Reminder sent for reminded+notified, Gave Can review for raised access, and friendly unavailable text', async () => {
    const responseBody: CreateReviewRequestsResponse = {
      requests: [
        {
          reviewer: 'user:u-bob',
          outcome: 'created',
          access: 'raised',
          notified: true,
        },
        {
          reviewer: 'user:u-carol',
          outcome: 'reminded',
          access: 'existing',
          notified: true,
        },
        {
          reviewer: 'user:u-dave',
          outcome: 'refused',
          code: 'unavailable',
          notified: false,
        },
      ],
    };
    fetchMock.mockImplementation((input: string | URL) => {
      const url = String(input);
      if (url.startsWith('/api/v1/users?search=')) {
        return Promise.resolve(
          jsonResponse({
            users: [
              { id: 'u-bob', email: 'bob@example.com', displayName: 'Bob' },
              { id: 'u-carol', email: 'carol@example.com', displayName: 'Carol' },
              { id: 'u-dave', email: 'dave@example.com', displayName: 'Dave' },
            ],
          })
        );
      }
      if (url === `/api/v1/artifacts/${ARTIFACT.id}/review-requests`) {
        return Promise.resolve(jsonResponse(responseBody));
      }
      return Promise.resolve(jsonResponse({ error: 'unexpected' }, 500));
    });

    const el = await mount();
    const searchInput = el.shadowRoot!.querySelector('.reviewer-search') as HTMLElement & {
      value: string;
    };
    for (let i = 0; i < 3; i++) {
      searchInput.value = 'example';
      searchInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
      await new Promise((r) => setTimeout(r, 300));
      await settle(el);
      (el.shadowRoot!.querySelector('.suggestions button') as HTMLButtonElement).click();
      await settle(el);
    }

    (el.shadowRoot!.querySelector('.submit-request-btn') as HTMLButtonElement).click();
    await settle(el);

    const rows = [...el.shadowRoot!.querySelectorAll('.result-row')];
    expect(rows).toHaveLength(3);
    expect(rows[0].textContent).toContain('Requested');
    expect(rows[0].textContent).toContain('Notified');
    expect(rows[0].textContent).toContain('Gave Can review');
    expect(rows[1].textContent).toContain('Reminded');
    expect(rows[1].textContent).toContain('Reminder sent');
    expect(rows[2].textContent).toContain('Refused');
    expect(rows[2].textContent).toContain('Temporarily unavailable — try again');
    expect(rows[2].textContent).toContain('unavailable');
  });

  it('ignores bubbled sl-after-hide from nested elements', async () => {
    const el = await mount();
    const closed = vi.fn();
    el.addEventListener('artifact-request-review-closed', closed);

    const inner = el.shadowRoot!.querySelector('.reviewer-search')!;
    inner.dispatchEvent(new CustomEvent('sl-after-hide', { bubbles: true, composed: true }));
    await settle(el);
    expect(closed).not.toHaveBeenCalled();

    const dialog = el.shadowRoot!.querySelector('sl-dialog')!;
    dialog.dispatchEvent(new CustomEvent('sl-after-hide', { bubbles: true, composed: true }));
    await settle(el);
    expect(closed).toHaveBeenCalledTimes(1);
  });

  it('shows per-user picker access hints for existing, raised (admin), and bounded (agent-owned) grants', async () => {
    const agentArtifact: Artifact = {
      ...ARTIFACT,
      ownerKind: 'agent',
      ownerRef: 'ag-arch',
    };
    fetchMock.mockImplementation((input: string | URL) => {
      const url = String(input);
      if (url === `/api/v1/artifacts/${agentArtifact.id}/grants`) {
        return Promise.resolve(
          jsonResponse({
            crossProjectSharing: false,
            grants: [
              {
                id: 'g-home',
                subjectKind: 'scope',
                subjectRef: agentArtifact.scopeRef,
                permission: 'read',
                home: true,
                createdAt: '2026-11-25T00:00:00Z',
              },
              {
                id: 'g-bob',
                subjectKind: 'principal',
                subjectRef: 'user:u-bob',
                permission: 'review',
                createdAt: '2026-11-25T00:00:00Z',
                createdBy: 'user:u-alice',
              },
              {
                id: 'g-carol',
                subjectKind: 'principal',
                subjectRef: 'user:u-carol',
                permission: 'review',
                createdAt: '2026-11-25T00:00:00Z',
                createdBy: 'system:review_request',
              },
            ],
          })
        );
      }
      if (url.startsWith('/api/v1/users?search=')) {
        return Promise.resolve(
          jsonResponse({
            users: [
              { id: 'u-bob', email: 'bob@example.com', displayName: 'Bob' },
              { id: 'u-carol', email: 'carol@example.com', displayName: 'Carol' },
              { id: 'u-dana', email: 'dana@example.com', displayName: 'Dana' },
            ],
          })
        );
      }
      return Promise.resolve(jsonResponse({ error: 'unexpected' }, 500));
    });

    const el = document.createElement(
      'scion-artifact-request-review-dialog'
    ) as ScionArtifactRequestReviewDialog;
    el.artifact = agentArtifact;
    el.currentUserId = 'u-alice';
    el.canAdminister = true;
    el.open = true;
    document.body.appendChild(el);
    await settle(el);

    const searchInput = el.shadowRoot!.querySelector('.reviewer-search') as HTMLElement & {
      value: string;
    };
    for (let i = 0; i < 3; i++) {
      searchInput.value = 'example';
      searchInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
      await new Promise((r) => setTimeout(r, 300));
      await settle(el);
      (el.shadowRoot!.querySelector('.suggestions button') as HTMLButtonElement).click();
      await settle(el);
    }

    const selectedRows = [...el.shadowRoot!.querySelectorAll('.selected-list .selected-row')];
    expect(selectedRows).toHaveLength(3);
    expect(selectedRows[0].querySelector('.selected-hint')?.textContent?.trim()).toBe(
      'can already review'
    );
    expect(selectedRows[1].querySelector('.selected-hint')?.textContent?.trim()).toBe(
      'can review while they have a project role'
    );
    expect(selectedRows[2].querySelector('.selected-hint')?.textContent?.trim()).toBe(
      'will be given Can review'
    );

    // Removing a picked row drops it from the list.
    (selectedRows[1].querySelector('sl-icon-button') as HTMLElement).click();
    await settle(el);
    expect(el.shadowRoot!.querySelectorAll('.selected-list .selected-row')).toHaveLength(2);
  });

  it('does not fetch grants or guess raised hints when caller cannot administer', async () => {
    fetchMock.mockImplementation((input: string | URL) => {
      const url = String(input);
      if (url.startsWith('/api/v1/users?search=')) {
        return Promise.resolve(
          jsonResponse({
            users: [{ id: 'u-dana', email: 'dana@example.com', displayName: 'Dana' }],
          })
        );
      }
      return Promise.resolve(jsonResponse({ error: 'unexpected' }, 500));
    });

    const el = await mount();
    const searchInput = el.shadowRoot!.querySelector('.reviewer-search') as HTMLElement & {
      value: string;
    };
    searchInput.value = 'dana';
    searchInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await new Promise((r) => setTimeout(r, 300));
    await settle(el);
    (el.shadowRoot!.querySelector('.suggestions button') as HTMLButtonElement).click();
    await settle(el);

    const row = el.shadowRoot!.querySelector('.selected-list .selected-row');
    expect(row).not.toBeNull();
    expect(row!.querySelector('.selected-hint')).toBeNull();
    expect(
      fetchMock.mock.calls.some((c) => {
        const u =
          typeof c[0] === 'string' ? c[0] : c[0] instanceof URL ? c[0].toString() : c[0].url;
        return u.endsWith('/grants');
      })
    ).toBe(false);
  });

  it('omits raised hint when a home or cross-project scope grant is write/admin, keeps raised for read-only home grant, and maps sponsor review grants to bounded', () => {
    const homeRead: ArtifactGrant = {
      id: 'g-home-read',
      subjectKind: 'scope',
      subjectRef: ARTIFACT.scopeRef,
      permission: 'read',
      home: true,
      createdAt: '2026-11-25T00:00:00Z',
    };
    const homeWrite: ArtifactGrant = {
      ...homeRead,
      id: 'g-home-write',
      permission: 'write',
    };
    const crossProjectWrite: ArtifactGrant = {
      id: 'g-other-write',
      subjectKind: 'scope',
      subjectRef: '33333333-3333-3333-3333-333333333333',
      permission: 'write',
      createdAt: '2026-11-25T00:00:00Z',
    };
    const sponsorReview: ArtifactGrant = {
      id: 'g-sponsor',
      subjectKind: 'principal',
      subjectRef: 'user:u-sponsor',
      permission: 'review',
      createdAt: '2026-11-25T00:00:00Z',
      createdBy: 'system:sponsor_review',
    };

    // (a) Home grant is write and picked user has no principal grant -> no hint.
    expect(reviewerAccessHint('user:u-member', ARTIFACT, [homeWrite], true, true)).toBeNull();

    // (b) Cross-project scope grant at write -> no hint.
    expect(
      reviewerAccessHint('user:u-member', ARTIFACT, [homeRead, crossProjectWrite], true, true)
    ).toBeNull();

    // (c) Home grant is read only -> still raised for admin caller.
    expect(reviewerAccessHint('user:u-dana', ARTIFACT, [homeRead], true, true)).toBe('raised');

    // (R2) Sponsor review grant is role-gated -> maps to bounded hint ("can review while they have a project role").
    expect(
      reviewerAccessHint('user:u-sponsor', ARTIFACT, [homeRead, sponsorReview], true, true)
    ).toBe('bounded');

    // (N3) User owner and principal write/admin grants -> existing ("can already review").
    const writeGrant: ArtifactGrant = {
      id: 'g-write',
      subjectKind: 'principal',
      subjectRef: 'user:u-writer',
      permission: 'write',
      createdAt: '2026-11-25T00:00:00Z',
    };
    const adminGrant: ArtifactGrant = {
      id: 'g-admin',
      subjectKind: 'principal',
      subjectRef: 'user:u-admin',
      permission: 'admin',
      createdAt: '2026-11-25T00:00:00Z',
    };
    expect(reviewerAccessHint('user:u-alice', ARTIFACT, [], false, false)).toBe('existing');
    expect(reviewerAccessHint('user:u-writer', ARTIFACT, [homeRead, writeGrant], true, true)).toBe(
      'existing'
    );
    expect(reviewerAccessHint('user:u-admin', ARTIFACT, [homeRead, adminGrant], true, true)).toBe(
      'existing'
    );
  });

  it('includes invited users marked with an Invited badge in suggestions and selected list', async () => {
    const requestedBodies: unknown[] = [];
    fetchMock.mockImplementation((input: string | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.startsWith('/api/v1/users?search=')) {
        return Promise.resolve(
          jsonResponse({
            users: [
              {
                id: 'u-invited',
                email: 'invited@example.com',
                displayName: 'Invited Person',
                status: 'invited',
              },
              {
                id: 'u-bob',
                email: 'bob@example.com',
                displayName: 'Bob',
                status: 'active',
              },
              {
                id: 'u-suspended',
                email: 'suspended@example.com',
                displayName: 'Suspended Person',
                status: 'suspended',
              },
            ],
          })
        );
      }
      if (url === `/api/v1/artifacts/${ARTIFACT.id}/review-requests`) {
        requestedBodies.push(JSON.parse(typeof init?.body === 'string' ? init.body : '{}'));
        return Promise.resolve(
          jsonResponse({
            requests: [
              {
                reviewer: 'user:u-invited',
                outcome: 'created',
                access: 'raised',
                notified: true,
              },
            ],
          })
        );
      }
      return Promise.resolve(jsonResponse({ error: 'unexpected' }, 500));
    });

    const el = await mount();
    const searchInput = el.shadowRoot!.querySelector('.reviewer-search') as HTMLElement & {
      value: string;
    };
    searchInput.value = 'example';
    searchInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await new Promise((r) => setTimeout(r, 300));
    await settle(el);

    const suggestionButtons = [
      ...el.shadowRoot!.querySelectorAll('.suggestions button'),
    ] as HTMLButtonElement[];
    expect(suggestionButtons).toHaveLength(2);

    const suggestionBadge = suggestionButtons[0]!.querySelector('.status-badge.invited');
    expect(suggestionBadge).not.toBeNull();
    expect(suggestionBadge?.textContent?.trim()).toBe('Invited');
    expect(suggestionBadge?.closest('sl-tooltip')?.getAttribute('content')).toBe(
      'Has not signed in yet. Access starts at first sign-in.'
    );
    expect(suggestionButtons[1]!.querySelector('.status-badge.invited')).toBeNull();

    // Pick the invited user; the selected row also marks them as Invited.
    suggestionButtons[0]!.click();
    await settle(el);

    const selectedRow = el.shadowRoot!.querySelector(
      '.selected-row[data-reviewer="user:u-invited"]'
    );
    expect(selectedRow).not.toBeNull();
    const selectedBadge = selectedRow!.querySelector('.status-badge.invited');
    expect(selectedBadge?.textContent?.trim()).toBe('Invited');
    expect(selectedBadge?.closest('sl-tooltip')?.getAttribute('content')).toBe(
      'Has not signed in yet. Access starts at first sign-in.'
    );

    const submitBtn = el.shadowRoot!.querySelector('.submit-request-btn') as HTMLButtonElement;
    submitBtn.click();
    await settle(el);
    expect(requestedBodies).toEqual([{ reviewers: ['user:u-invited'] }]);
  });
});
