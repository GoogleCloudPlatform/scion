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
 * Tests for admin-users.ts: the per-user "Change role" submenu
 * (Admin / Member / Viewer), invited-user display, the role filter and the
 * invite dialog hint.
 */

import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';

import type { AdminUser } from '../../shared/types.js';
import { clearAdminStatus } from '../../client/admin-status.js';
import { stateManager } from '../../client/state.js';
import type { AdminStatus } from '../../lib/admin-permissions.js';
import { requestBodyText, requestUrl } from '../../client/__fixtures__/request-url.js';

vi.mock('../../utils/toast.js', () => ({ showToast: vi.fn() }));
const { showToast } = await import('../../utils/toast.js');

const SELF_ID = 'u-self';

function makeUser(overrides: Partial<AdminUser> = {}): AdminUser {
  return {
    id: 'u-target',
    email: 'target@example.com',
    displayName: 'Target User',
    role: 'member',
    status: 'active',
    created: '2026-01-01T00:00:00Z',
    _capabilities: { actions: ['read', 'update', 'promote', 'suspend', 'delete'] },
    ...overrides,
  } as AdminUser;
}

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function createFetchHandler(users: AdminUser[]) {
  return (url: string | URL | Request, init?: RequestInit): Promise<Response> => {
    const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
    const method = init?.method ?? 'GET';

    if (path.includes('/auth/me')) {
      return Promise.resolve(jsonResponse({ id: SELF_ID, role: 'admin' }));
    }
    if (path.includes('/api/v1/auth/admin-status')) {
      return Promise.resolve(
        jsonResponse({
          isAdmin: true,
          isSuperAdmin: true,
          permissions: ['user.read', 'user.invite'],
        } satisfies AdminStatus)
      );
    }
    if (method === 'PATCH' && path.includes('/api/v1/users/')) {
      const body = JSON.parse(requestBodyText(init?.body ?? '{}')) as { role?: string };
      const id = path.split('/api/v1/users/')[1];
      const u = users.find((x) => x.id === id);
      return Promise.resolve(jsonResponse({ ...u, ...body }));
    }
    if (path.includes('/api/v1/users')) {
      const params = new URL(path, 'http://localhost').searchParams;
      const role = params.get('role');
      const status = params.get('status');
      let filtered = users;
      if (role) {
        filtered = filtered.filter((u) => u.role === role);
        if (!status) {
          filtered = filtered.filter((u) => u.status !== 'invited');
        }
      }
      if (status) {
        filtered = filtered.filter((u) => u.status === status);
      }
      return Promise.resolve(
        jsonResponse({
          users: filtered,
          totalCount: filtered.length,
          _capabilities: { actions: ['list'] },
        })
      );
    }
    return Promise.resolve(jsonResponse([]));
  };
}

// eslint-disable-next-line @typescript-eslint/no-explicit-any
let mod: any;

async function createComponent(users: AdminUser[]) {
  clearAdminStatus();
  vi.stubGlobal('fetch', vi.fn(createFetchHandler(users)));
  const el = document.createElement('scion-page-admin-users') as HTMLElement & {
    updateComplete: Promise<boolean>;
  };
  document.body.appendChild(el);
  await el.updateComplete;
  await new Promise((resolve) => setTimeout(resolve, 100));
  await el.updateComplete;
  return el;
}

function queryAll(el: HTMLElement, selector: string): HTMLElement[] {
  return Array.from(el.shadowRoot?.querySelectorAll<HTMLElement>(selector) ?? []);
}

function roleItems(el: HTMLElement): HTMLElement[] {
  return queryAll(el, '.change-role-menu sl-menu-item');
}

/** Simulates Shoelace's sl-menu selection: toggle a checkbox item, then emit sl-select. */
function selectRole(item: HTMLElement): void {
  const it = item as HTMLElement & { checked: boolean; value: string };
  // Shoelace is not registered under happy-dom; mirror the properties a
  // registered sl-menu-item exposes from its attributes.
  it.value = item.getAttribute('value') ?? '';
  it.checked = !item.hasAttribute('checked');
  item.dispatchEvent(
    new CustomEvent('sl-select', { detail: { item }, bubbles: true, composed: true })
  );
}

function roleOf(item: HTMLElement): string | null {
  return item.getAttribute('value');
}

function patchCalls() {
  return vi
    .mocked(fetch)
    .mock.calls.filter(([, init]) => (init as RequestInit | undefined)?.method === 'PATCH');
}

describe('scion-page-admin-users — Change role submenu', () => {
  let element: HTMLElement | null = null;

  beforeAll(async () => {
    vi.stubGlobal('fetch', vi.fn(createFetchHandler([])));
    mod = await import('./admin-users.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
  });

  it('offers Admin, Member and Viewer in order', async () => {
    element = await createComponent([makeUser({ role: 'member' })]);

    const items = roleItems(element);
    expect(items.map(roleOf)).toEqual(['admin', 'member', 'viewer']);
    expect(items.map((i) => i.textContent?.trim())).toEqual(['Admin', 'Member', 'Viewer']);
    expect(queryAll(element, '.change-role-item').length).toBe(1);
  });

  it('no longer renders the hard-coded Promote/Demote items', async () => {
    element = await createComponent([
      makeUser({ id: 'u-admin', email: 'a@example.com', role: 'admin' }),
      makeUser({ id: 'u-member', email: 'm@example.com', role: 'member' }),
    ]);
    const text = element.shadowRoot?.textContent ?? '';
    expect(text).not.toContain('Demote to Member');
    expect(text).not.toContain('Promote to Admin');
    expect(queryAll(element, '.change-role-item').length).toBe(2);
  });

  for (const current of ['admin', 'member', 'viewer'] as const) {
    it(`marks the current role (${current}) checked and disabled`, async () => {
      element = await createComponent([makeUser({ role: current })]);

      for (const item of roleItems(element)) {
        const isCurrent = roleOf(item) === current;
        expect(item.getAttribute('type'), `${roleOf(item)} type`).toBe('checkbox');
        expect(item.hasAttribute('disabled'), `${roleOf(item)} disabled`).toBe(isCurrent);
        expect(item.hasAttribute('checked'), `${roleOf(item)} checked`).toBe(isCurrent);
        expect(item.hasAttribute('aria-checked')).toBe(false);
      }
    });
  }

  it('hides Change role without the promote capability', async () => {
    element = await createComponent([
      makeUser({ _capabilities: { actions: ['read', 'suspend', 'delete'] } }),
    ]);
    expect(queryAll(element, '.change-role-item').length).toBe(0);
  });

  it('does not render actions for the signed-in user', async () => {
    element = await createComponent([makeUser({ id: SELF_ID, role: 'admin' })]);
    expect(queryAll(element, '.change-role-item').length).toBe(0);
  });

  it('choosing Viewer confirms with the role meaning and sends PATCH role viewer', async () => {
    const user = makeUser({ role: 'member' });
    element = await createComponent([user]);

    const viewer = roleItems(element).find((i) => roleOf(i) === 'viewer')!;
    selectRole(viewer);
    await (element as HTMLElement & { updateComplete: Promise<boolean> }).updateComplete;

    // Nothing is sent until the change is confirmed, and the check mark
    // stays on the current role (the sl-menu toggle is undone).
    expect(patchCalls()).toHaveLength(0);
    expect((viewer as HTMLElement & { checked: boolean }).checked).toBe(false);

    const dialog = element.shadowRoot?.querySelector('sl-dialog');
    expect(dialog).not.toBeNull();
    expect(dialog!.getAttribute('label')).toBe('Change role to Viewer');
    const dialogText = dialog!.textContent ?? '';
    expect(dialogText).toContain('from Member to Viewer');
    expect(dialogText).toContain(mod.HUB_ROLE_DESCRIPTIONS.viewer);
    expect(dialogText).toContain('cannot create projects');

    const confirm = Array.from(dialog!.querySelectorAll('sl-button')).find(
      (b) => b.textContent?.trim() === 'Make Viewer'
    ) as HTMLElement;
    expect(confirm).toBeTruthy();
    confirm.click();
    await new Promise((resolve) => setTimeout(resolve, 50));

    const calls = patchCalls();
    expect(calls).toHaveLength(1);
    const [url, init] = calls[0];
    expect(requestUrl(url)).toContain(`/api/v1/users/${user.id}`);
    expect(JSON.parse(requestBodyText((init as RequestInit).body))).toEqual({ role: 'viewer' });
  });

  it('cancelling the confirmation sends nothing and keeps the current role checked', async () => {
    element = await createComponent([makeUser({ role: 'member' })]);
    const admin = roleItems(element).find((i) => roleOf(i) === 'admin')!;
    selectRole(admin);
    await (element as HTMLElement & { updateComplete: Promise<boolean> }).updateComplete;

    const dialog = element.shadowRoot?.querySelector('sl-dialog');
    expect(dialog).not.toBeNull();
    const cancel = Array.from(dialog!.querySelectorAll('sl-button')).find(
      (b) => b.textContent?.trim() === 'Cancel'
    ) as HTMLElement;
    cancel.click();
    await (element as HTMLElement & { updateComplete: Promise<boolean> }).updateComplete;

    expect(element.shadowRoot?.querySelector('sl-dialog')).toBeNull();
    expect(patchCalls()).toHaveLength(0);
    expect((admin as HTMLElement & { checked: boolean }).checked).toBe(false);
  });

  it('selecting the current role does nothing', async () => {
    element = await createComponent([makeUser({ role: 'viewer' })]);
    const viewer = roleItems(element).find((i) => roleOf(i) === 'viewer')!;
    selectRole(viewer);
    await (element as HTMLElement & { updateComplete: Promise<boolean> }).updateComplete;
    expect(element.shadowRoot?.querySelector('sl-dialog')).toBeNull();
    expect(patchCalls()).toHaveLength(0);
    expect((viewer as HTMLElement & { checked: boolean }).checked).toBe(true);
  });

  it('describes every role', () => {
    for (const role of mod.HUB_ROLE_OPTIONS) {
      expect(mod.HUB_ROLE_DESCRIPTIONS[role]).toBeTruthy();
      expect(mod.HUB_ROLE_LABELS[role]).toBeTruthy();
    }
  });
});

function listCalls(): URL[] {
  return vi
    .mocked(fetch)
    .mock.calls.map(([url, init]) => ({
      url: requestUrl(url),
      method: (init as RequestInit | undefined)?.method ?? 'GET',
    }))
    .filter((c) => c.method === 'GET' && c.url.includes('/api/v1/users?'))
    .map((c) => new URL(c.url, 'http://localhost'));
}

/** Simulates choosing an option in an sl-select (Shoelace is not registered under happy-dom). */
async function chooseSelect(
  el: HTMLElement & { updateComplete: Promise<boolean> },
  select: HTMLElement,
  value: string
): Promise<void> {
  (select as HTMLElement & { value: string }).value = value;
  select.dispatchEvent(new Event('sl-change', { bubbles: true, composed: true }));
  await new Promise((resolve) => setTimeout(resolve, 50));
  await el.updateComplete;
}

type PageEl = HTMLElement & { updateComplete: Promise<boolean> };

describe('scion-page-admin-users — invited users and role filter', () => {
  let element: PageEl | null = null;

  beforeAll(async () => {
    vi.stubGlobal('fetch', vi.fn(createFetchHandler([])));
    mod = await import('./admin-users.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
  });

  const invited = makeUser({
    id: 'u-invited',
    email: 'invited@example.com',
    displayName: '',
    role: 'member', // placeholder stored on invited rows
    status: 'invited',
  });

  it('shows "Assigned at sign-in" instead of a role badge for invited users', async () => {
    element = (await createComponent([invited])) as PageEl;
    const rows = queryAll(element, 'tbody tr');
    expect(rows).toHaveLength(1);
    const pending = rows[0].querySelector('.role-pending');
    expect(pending?.textContent?.trim()).toBe('Assigned at sign-in');
    expect(rows[0].querySelector('.role-badge')).toBeNull();
  });

  it('keeps the role badge for active users', async () => {
    element = (await createComponent([makeUser({ role: 'viewer' })])) as PageEl;
    const row = queryAll(element, 'tbody tr')[0];
    expect(row.querySelector('.role-badge.viewer')?.textContent?.trim()).toBe('viewer');
    expect(row.querySelector('.role-pending')).toBeNull();
  });

  it('offers no Change role for invited users, even with the promote capability', async () => {
    element = (await createComponent([invited])) as PageEl;
    expect(queryAll(element, '.change-role-item')).toHaveLength(0);
    expect(roleItems(element)).toHaveLength(0);
    const text = element.shadowRoot?.textContent ?? '';
    expect(text).toContain('Remove');
  });

  it('renders a role filter with All / Admin / Member / Viewer', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    const select = element.shadowRoot?.querySelector('sl-select.role-filter');
    expect(select).not.toBeNull();
    const options = Array.from(select!.querySelectorAll('sl-option'));
    expect(options.map((o) => o.getAttribute('value'))).toEqual([
      'all',
      'admin',
      'member',
      'viewer',
    ]);
    expect(select!.getAttribute('value')).toBe('all');
    // Initial load sends no role parameter.
    const calls = listCalls();
    expect(calls.length).toBeGreaterThan(0);
    expect(calls[calls.length - 1].searchParams.has('role')).toBe(false);
  });

  it('choosing Viewer sends ?role=viewer', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    const select = element.shadowRoot!.querySelector<HTMLElement>('sl-select.role-filter')!;
    await chooseSelect(element, select, 'viewer');

    const calls = listCalls();
    const last = calls[calls.length - 1];
    expect(last.searchParams.get('role')).toBe('viewer');
  });

  it('excludes invited users from role buckets', async () => {
    const active = makeUser({ id: 'u-active', email: 'active@example.com', role: 'member' });
    element = (await createComponent([active, invited])) as PageEl;
    expect(queryAll(element, 'tbody tr')).toHaveLength(2);

    const select = element.shadowRoot!.querySelector<HTMLElement>('sl-select.role-filter')!;
    await chooseSelect(element, select, 'member');

    const rows = queryAll(element, 'tbody tr');
    expect(rows).toHaveLength(1);
    expect(rows[0].textContent).toContain('active@example.com');
    expect(element.shadowRoot?.textContent).toContain('1 user');
  });

  it('disables the role filter and drops ?role= when the status filter is Invited', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    const roleSelect = element.shadowRoot!.querySelector<HTMLElement>('sl-select.role-filter')!;
    await chooseSelect(element, roleSelect, 'viewer');

    const statusSelect = Array.from(
      element.shadowRoot!.querySelectorAll<HTMLElement>('sl-select')
    ).find((s) => !s.classList.contains('role-filter'))!;
    await chooseSelect(element, statusSelect, 'invited');

    const last = listCalls().at(-1)!;
    expect(last.searchParams.get('status')).toBe('invited');
    expect(last.searchParams.has('role')).toBe(false);
    const roleAfter = element.shadowRoot!.querySelector<HTMLElement>('sl-select.role-filter')!;
    expect(roleAfter.hasAttribute('disabled')).toBe(true);
    expect(roleAfter.getAttribute('value')).toBe('all');
  });

  it('invite dialog explains the role is assigned at first sign-in, with no hub role picker', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    const inviteBtn = Array.from(element.shadowRoot!.querySelectorAll('sl-button')).find(
      (b) => b.textContent?.trim() === 'Invite User'
    ) as HTMLElement;
    expect(inviteBtn).toBeTruthy();
    inviteBtn.click();
    await element.updateComplete;

    const inviteComp = element.shadowRoot!.querySelector('scion-invite-users-dialog') as
      | (HTMLElement & { updateComplete: Promise<boolean> })
      | null;
    expect(inviteComp).not.toBeNull();
    await inviteComp!.updateComplete;
    const dialog = inviteComp!.shadowRoot!.querySelector('sl-dialog');
    expect(dialog).not.toBeNull();
    expect(
      dialog!.querySelector('.invite-role-hint')?.textContent?.replace(/\s+/g, ' ').trim()
    ).toBe('Role is assigned at first sign-in using the hub default (Admin > Access Settings).');
    expect(dialog!.querySelector('sl-select, sl-radio-group')).toBeNull();
    expect(dialog!.textContent).not.toContain('Viewer');
  });
});

describe('scion-page-admin-users — role filter across pages', () => {
  let element: PageEl | null = null;

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
  });

  function members(prefix: string, n: number): AdminUser[] {
    return Array.from({ length: n }, (_, i) =>
      makeUser({ id: `${prefix}-${i}`, email: `${prefix}-${i}@example.com`, role: 'member' })
    );
  }

  /** Serves two cursor pages using exact server-side counts and cursors. */
  async function createPaged(
    page1: AdminUser[],
    page2: AdminUser[],
    total: number,
    page1Cursor: string | null = 'c2'
  ) {
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        if (path.includes('/auth/me')) {
          return Promise.resolve(jsonResponse({ id: SELF_ID, role: 'admin' }));
        }
        if (path.includes('/api/v1/users?')) {
          const cursor = new URL(path, 'http://localhost').searchParams.get('cursor');
          const body =
            cursor === 'c2'
              ? { users: page2, totalCount: total }
              : { users: page1, totalCount: total, nextCursor: page1Cursor ?? undefined };
          return Promise.resolve(jsonResponse(body));
        }
        return Promise.resolve(jsonResponse([]));
      })
    );
    const el = document.createElement('scion-page-admin-users') as PageEl;
    document.body.appendChild(el);
    await el.updateComplete;
    await new Promise((resolve) => setTimeout(resolve, 100));
    await el.updateComplete;
    return el;
  }

  function nextButton(el: HTMLElement): HTMLElement | undefined {
    return Array.from(
      el.shadowRoot?.querySelectorAll<HTMLElement>('.pagination sl-button') ?? []
    ).find((b) => b.textContent?.trim() === 'Next');
  }

  function text(el: HTMLElement, selector: string): string {
    return el.shadowRoot?.querySelector(selector)?.textContent?.replace(/\s+/g, ' ').trim() ?? '';
  }

  function usersTab(el: HTMLElement): string {
    return text(el, '.tab-btn[aria-controls="panel-users"]');
  }

  it('shows exact server count and "Page a of b" across pages with the role filter', async () => {
    element = await createPaged(members('m1', 50), members('m2', 10), 60);
    expect(nextButton(element)).toBeTruthy();
    expect(text(element, '.user-count')).toBe('60 users');
    expect(usersTab(element)).toBe('Users (60)');

    const select = element.shadowRoot!.querySelector<HTMLElement>('sl-select.role-filter')!;
    await chooseSelect(element, select, 'member');

    expect(queryAll(element, 'tbody tr')).toHaveLength(50);
    const next = nextButton(element);
    expect(next).toBeTruthy();
    expect(next!.hasAttribute('disabled')).toBe(false);
    expect(text(element, '.user-count')).toBe('60 users');
    expect(usersTab(element)).toBe('Users (60)');
    expect(text(element, '.page-indicator')).toBe('Page 1 of 2');
    expect(text(element, '.pagination-info')).toBe('Showing 1-50 of 60');

    next!.click();
    await new Promise((resolve) => setTimeout(resolve, 50));
    await element.updateComplete;

    const last = listCalls().at(-1)!;
    expect(last.searchParams.get('cursor')).toBe('c2');
    expect(last.searchParams.get('role')).toBe('member');
    expect(queryAll(element, 'tbody tr')).toHaveLength(10);
    expect(text(element, '.page-indicator')).toBe('Page 2 of 2');
    expect(text(element, '.pagination-info')).toBe('Showing 51-60 of 60');
  });

  it('shows the exact count and "Page a of b" when both status and role filters are active', async () => {
    element = await createPaged(members('m1', 50), members('m2', 10), 60);
    const statusSelect = Array.from(
      element.shadowRoot!.querySelectorAll<HTMLElement>('sl-select')
    ).find((s) => !s.classList.contains('role-filter'))!;
    await chooseSelect(element, statusSelect, 'active');
    const roleSelect = element.shadowRoot!.querySelector<HTMLElement>('sl-select.role-filter')!;
    await chooseSelect(element, roleSelect, 'member');

    const last = listCalls().at(-1)!;
    expect(last.searchParams.get('status')).toBe('active');
    expect(last.searchParams.get('role')).toBe('member');
    expect(text(element, '.user-count')).toBe('60 users');
    expect(usersTab(element)).toBe('Users (60)');
    expect(text(element, '.page-indicator')).toBe('Page 1 of 2');
    expect(text(element, '.pagination-info')).toBe('Showing 1-50 of 60');
  });

  it('shows the exact server count and "Page a of b" without the role filter', async () => {
    element = await createPaged(members('m1', 50), members('m2', 10), 60);
    expect(text(element, '.user-count')).toBe('60 users');
    expect(text(element, '.page-indicator')).toBe('Page 1 of 2');
    expect(text(element, '.pagination-info')).toBe('Showing 1-50 of 60');
  });
});

describe('scion-page-admin-users — invite dialog display name and submit routing', () => {
  let element: PageEl | null = null;

  beforeAll(async () => {
    vi.stubGlobal('fetch', vi.fn(createFetchHandler([])));
    mod = await import('./admin-users.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
  });

  /** Fetch handler that answers the two submit endpoints with the given responses. */
  function withSubmitResponses(inviteRes: () => Response, provisionRes: () => Response) {
    const base = createFetchHandler([makeUser()]);
    return (url: string | URL | Request, init?: RequestInit): Promise<Response> => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
      if (
        init?.method === 'POST' &&
        (path.endsWith('/api/v1/admin/users/invite/bulk') ||
          path.endsWith('/api/v1/admin/users/invite'))
      ) {
        return Promise.resolve(inviteRes());
      }
      if (init?.method === 'POST' && path.endsWith('/api/v1/users')) {
        return Promise.resolve(provisionRes());
      }
      return base(url, init);
    };
  }

  function getInviteDialog(el: PageEl): HTMLElement | null {
    const comp = el.shadowRoot!.querySelector('scion-invite-users-dialog');
    return comp?.shadowRoot?.querySelector('sl-dialog') ?? null;
  }

  async function openDialogAndSubmit(
    el: PageEl,
    fields: { email: string; displayName?: string; note?: string }
  ): Promise<void> {
    const inviteBtn = Array.from(el.shadowRoot!.querySelectorAll('sl-button')).find(
      (b) => b.textContent?.trim() === 'Invite User'
    ) as HTMLElement;
    inviteBtn.click();
    await el.updateComplete;
    const comp = el.shadowRoot!.querySelector('scion-invite-users-dialog') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    await comp.updateComplete;
    const dialog = comp.shadowRoot!.querySelector('sl-dialog')!;
    const ta = dialog.querySelector('sl-textarea[label="Email addresses"]') as HTMLTextAreaElement;
    expect(ta, 'Email addresses').not.toBeNull();
    ta.value = fields.email;
    ta.dispatchEvent(new Event('sl-input'));
    await comp.updateComplete;
    const setInput = (label: string, value: string) => {
      const input = dialog.querySelector(`sl-input[label="${label}"]`) as HTMLInputElement;
      expect(input, label).not.toBeNull();
      input.value = value;
      input.dispatchEvent(new Event('sl-input'));
    };
    if (fields.displayName !== undefined) setInput('Display name (optional)', fields.displayName);
    if (fields.note !== undefined) setInput('Note (optional)', fields.note);
    await comp.updateComplete;
    const submit = Array.from(dialog.querySelectorAll('sl-button')).find(
      (b) => b.textContent?.trim() === 'Invite User'
    ) as HTMLElement;
    submit.click();
    await new Promise((resolve) => setTimeout(resolve, 20));
    await comp.updateComplete;
    await el.updateComplete;
  }

  function postCalls(): Array<{ path: string; body: Record<string, unknown> }> {
    return vi
      .mocked(fetch)
      .mock.calls.filter(([, init]) => (init as RequestInit | undefined)?.method === 'POST')
      .map(([url, init]) => ({
        path: requestUrl(url),
        body: JSON.parse(requestBodyText((init as RequestInit).body)) as Record<string, unknown>,
      }));
  }

  function feedback(el: PageEl): { variant: string | null; text: string } {
    const alert = el.shadowRoot!.querySelector('.feedback-alert');
    return {
      variant: alert?.getAttribute('variant') ?? null,
      text: alert?.textContent?.replace(/\s+/g, ' ').trim() ?? '',
    };
  }

  it('has an optional Display name field', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    const inviteBtn = Array.from(element.shadowRoot!.querySelectorAll('sl-button')).find(
      (b) => b.textContent?.trim() === 'Invite User'
    ) as HTMLElement;
    inviteBtn.click();
    await element.updateComplete;
    const comp = element.shadowRoot!.querySelector('scion-invite-users-dialog') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    await comp.updateComplete;
    const input = comp.shadowRoot!.querySelector('sl-input[label="Display name (optional)"]');
    expect(input).not.toBeNull();
    expect(input!.hasAttribute('required')).toBe(false);
  });

  it('without a display name, submits to the bulk invite endpoint and shows per-address results', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    vi.stubGlobal(
      'fetch',
      vi.fn(
        withSubmitResponses(
          () =>
            jsonResponse({
              batchId: 'b1',
              invited: 1,
              skipped: 0,
              total: 1,
              complete: true,
              counts: {
                created: 1,
                already_invited: 0,
                already_active: 0,
                suspended: 0,
                invalid: 0,
                duplicate: 0,
                failed: 0,
                membership_failed: 0,
              },
              results: [{ index: 0, email: 'a@example.com', status: 'created', userId: 'u1' }],
            }),
          () => jsonResponse({}, 500)
        )
      )
    );
    await openDialogAndSubmit(element, { email: 'A@Example.com', displayName: '   ', note: 'n' });
    const posts = postCalls();
    expect(posts).toHaveLength(1);
    expect(posts[0].path).toContain('/api/v1/admin/users/invite/bulk');
    expect(posts[0].body).toEqual({ emails: [{ email: 'A@Example.com', note: 'n' }] });
    const dialog = getInviteDialog(element);
    expect(dialog).not.toBeNull();
    expect(dialog!.querySelector('scion-invite-batch-results')).not.toBeNull();
  });

  it('with a display name, submits to POST /api/v1/users without a role', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    vi.stubGlobal(
      'fetch',
      vi.fn(
        withSubmitResponses(
          () => jsonResponse({}, 500),
          () =>
            jsonResponse(
              { user: { id: 'u1', email: 'a@example.com', status: 'invited' }, created: true },
              201
            )
        )
      )
    );
    await openDialogAndSubmit(element, { email: 'a@example.com', displayName: ' Alice ' });
    const posts = postCalls();
    expect(posts).toHaveLength(1);
    expect(posts[0].path).toMatch(/\/api\/v1\/users$/);
    expect(posts[0].body).toEqual({ email: 'a@example.com', displayName: 'Alice' });
    expect(feedback(element)).toEqual({ variant: 'success', text: 'Invited a@example.com.' });
    expect(getInviteDialog(element)).toBeNull();
  });

  it('shows provisioning warnings as a non-blocking notice', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    vi.stubGlobal(
      'fetch',
      vi.fn(
        withSubmitResponses(
          () => jsonResponse({}, 500),
          () =>
            jsonResponse(
              {
                user: { id: 'u1', email: 'a@other.example', status: 'invited' },
                created: true,
                warnings: ['domain_not_authorized'],
              },
              201
            )
        )
      )
    );
    await openDialogAndSubmit(element, { email: 'a@other.example', displayName: 'A' });
    const fb = feedback(element);
    expect(fb.variant).toBe('warning');
    expect(fb.text).toContain('Invited a@other.example.');
    expect(fb.text).toContain("outside the hub's authorized domains");
    expect(getInviteDialog(element)).toBeNull();
  });

  it('renders a 200 created:false replay as a notice, not an error', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    vi.stubGlobal(
      'fetch',
      vi.fn(
        withSubmitResponses(
          () => jsonResponse({}, 500),
          () =>
            jsonResponse({ user: { email: 'a@example.com', status: 'invited' }, created: false })
        )
      )
    );
    await openDialogAndSubmit(element, { email: 'a@example.com', displayName: 'A' });
    expect(feedback(element)).toEqual({
      variant: 'primary',
      text: 'a@example.com is already pre-registered with these details.',
    });
  });

  for (const [reason, message] of [
    ['pending_user_exists', 'A pending record for this email exists with different details.'],
    ['user_suspended_exists', 'This email belongs to a suspended user.'],
    ['user_exists', 'User already exists.'],
  ] as const) {
    it(`renders 409 ${reason} with its own message and keeps the dialog open`, async () => {
      element = (await createComponent([makeUser()])) as PageEl;
      vi.stubGlobal(
        'fetch',
        vi.fn(
          withSubmitResponses(
            () => jsonResponse({}, 500),
            () =>
              jsonResponse(
                { error: { code: 'conflict', message: 'x', details: { reason, userId: 'u9' } } },
                409
              )
          )
        )
      );
      await openDialogAndSubmit(element, { email: 'a@example.com', displayName: 'A' });
      expect(feedback(element)).toEqual({ variant: 'danger', text: message });
      expect(getInviteDialog(element)).not.toBeNull();
    });
  }

  it('renders a 409 without a reason with the fallback copy', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    vi.stubGlobal(
      'fetch',
      vi.fn(
        withSubmitResponses(
          () => jsonResponse({}, 500),
          () => jsonResponse({ error: { code: 'conflict', message: 'x' } }, 409)
        )
      )
    );
    await openDialogAndSubmit(element, { email: 'a@example.com', displayName: 'A' });
    expect(feedback(element)).toEqual({ variant: 'danger', text: 'User already exists.' });
    expect(getInviteDialog(element)).not.toBeNull();
  });

  it('sets the alert duration: warnings stay open, other notices close after 5 seconds', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    vi.stubGlobal(
      'fetch',
      vi.fn(
        withSubmitResponses(
          () => jsonResponse({}, 500),
          () =>
            jsonResponse(
              {
                user: { id: 'u1', email: 'a@other.example', status: 'invited' },
                created: true,
                warnings: ['domain_not_authorized'],
              },
              201
            )
        )
      )
    );
    await openDialogAndSubmit(element, { email: 'a@other.example', displayName: 'A' });
    const warning = element.shadowRoot!.querySelector('.feedback-alert') as HTMLElement & {
      duration: number;
    };
    expect(warning.getAttribute('variant')).toBe('warning');
    expect(warning.duration).toBe(Infinity);

    vi.stubGlobal(
      'fetch',
      vi.fn(
        withSubmitResponses(
          () => jsonResponse({}, 500),
          () =>
            jsonResponse(
              { user: { id: 'u2', email: 'b@example.com', status: 'invited' }, created: true },
              201
            )
        )
      )
    );
    await openDialogAndSubmit(element, { email: 'b@example.com', displayName: 'B' });
    const success = element.shadowRoot!.querySelector('.feedback-alert') as HTMLElement & {
      duration: number;
    };
    expect(success.getAttribute('variant')).toBe('success');
    expect(success.duration).toBe(5000);
    expect(success).not.toBe(warning);
  });

  it('a newer notice is not cleared by an earlier notice closing', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    let provisionCalls = 0;
    vi.stubGlobal(
      'fetch',
      vi.fn(
        withSubmitResponses(
          () => jsonResponse({}, 500),
          () => {
            provisionCalls++;
            return provisionCalls === 1
              ? jsonResponse(
                  { error: { code: 'conflict', message: 'x', details: { reason: 'user_exists' } } },
                  409
                )
              : jsonResponse(
                  {
                    user: { id: 'u1', email: 'a@other.example', status: 'invited' },
                    created: true,
                    warnings: ['domain_not_authorized'],
                  },
                  201
                );
          }
        )
      )
    );
    // A 409 danger notice, then a corrected resubmit within 5 s that
    // returns 201 with warnings.
    await openDialogAndSubmit(element, { email: 'a@other.example', displayName: 'A' });
    const danger = element.shadowRoot!.querySelector('.feedback-alert') as HTMLElement;
    expect(danger.getAttribute('variant')).toBe('danger');

    vi.useFakeTimers();
    try {
      const dialog = getInviteDialog(element)!;
      const submit = Array.from(dialog.querySelectorAll('sl-button')).find(
        (b) => b.textContent?.trim() === 'Invite User'
      ) as HTMLElement;
      submit.click();
      await vi.advanceTimersByTimeAsync(50);
      await element.updateComplete;
      const warning = element.shadowRoot!.querySelector('.feedback-alert') as HTMLElement;
      expect(warning.getAttribute('variant')).toBe('warning');
      expect(warning).not.toBe(danger);

      // The earlier notice's alert finishes closing after the newer one is
      // shown; it must not clear the newer notice.
      danger.dispatchEvent(new Event('sl-after-hide'));
      await vi.advanceTimersByTimeAsync(5000);
      await element.updateComplete;
      const still = element.shadowRoot!.querySelector('.feedback-alert') as HTMLElement;
      expect(still).not.toBeNull();
      expect(still.getAttribute('variant')).toBe('warning');
    } finally {
      vi.useRealTimers();
    }
  });

  it('shows an unexpected 422 as a generic error', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    vi.stubGlobal(
      'fetch',
      vi.fn(
        withSubmitResponses(
          () => jsonResponse({}, 500),
          () =>
            jsonResponse(
              { error: { code: 'unprocessable', message: 'role cannot be set at provisioning' } },
              422
            )
        )
      )
    );
    await openDialogAndSubmit(element, { email: 'a@example.com', displayName: 'A' });
    expect(feedback(element)).toEqual({
      variant: 'danger',
      text: 'role cannot be set at provisioning',
    });
  });

  it('forwards a non-empty note on the provisioning path', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    vi.stubGlobal(
      'fetch',
      vi.fn(
        withSubmitResponses(
          () => jsonResponse({}, 500),
          () =>
            jsonResponse(
              { user: { id: 'u1', email: 'a@example.com', status: 'invited' }, created: true },
              201
            )
        )
      )
    );
    await openDialogAndSubmit(element, { email: 'a@example.com', displayName: 'A', note: 'n' });
    const posts = postCalls();
    expect(posts).toHaveLength(1);
    expect(posts[0].body).toEqual({ email: 'a@example.com', displayName: 'A', note: 'n' });
  });

  it('keeps advisory warnings on a 200 created:false replay', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    vi.stubGlobal(
      'fetch',
      vi.fn(
        withSubmitResponses(
          () => jsonResponse({}, 500),
          () =>
            jsonResponse({
              user: { email: 'a@other.example', status: 'invited' },
              created: false,
              warnings: ['domain_not_authorized'],
            })
        )
      )
    );
    await openDialogAndSubmit(element, { email: 'a@other.example', displayName: 'A' });
    const fb = feedback(element);
    expect(fb.variant).toBe('warning');
    expect(fb.text).toContain('a@other.example is already pre-registered with these details.');
    expect(fb.text).toContain("outside the hub's authorized domains");
  });

  it('after success, reloads the user list and resets the form', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    vi.stubGlobal(
      'fetch',
      vi.fn(
        withSubmitResponses(
          () => jsonResponse({}, 500),
          () =>
            jsonResponse(
              { user: { id: 'u1', email: 'a@example.com', status: 'invited' }, created: true },
              201
            )
        )
      )
    );
    await openDialogAndSubmit(element, { email: 'a@example.com', displayName: 'A', note: 'n' });
    const listCalls = vi
      .mocked(fetch)
      .mock.calls.filter(
        ([url, init]) =>
          requestUrl(url).includes('/api/v1/users') &&
          ((init as RequestInit | undefined)?.method ?? 'GET') === 'GET'
      );
    expect(listCalls.length).toBeGreaterThan(0);

    const inviteBtn = Array.from(element.shadowRoot!.querySelectorAll('sl-button')).find(
      (b) => b.textContent?.trim() === 'Invite User'
    ) as HTMLElement;
    inviteBtn.click();
    await element.updateComplete;
    const comp = element.shadowRoot!.querySelector('scion-invite-users-dialog') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    await comp.updateComplete;
    const dialog = comp.shadowRoot!.querySelector('sl-dialog')!;
    expect(
      (dialog.querySelector('sl-textarea[label="Email addresses"]') as HTMLTextAreaElement).value
    ).toBe('');
    for (const label of ['Display name (optional)', 'Note (optional)']) {
      const input = dialog.querySelector(`sl-input[label="${label}"]`) as HTMLInputElement;
      expect(input.value, label).toBe('');
    }
  });

  it('shows a 400 validation error and keeps the dialog open', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    vi.stubGlobal(
      'fetch',
      vi.fn(
        withSubmitResponses(
          () => jsonResponse({}, 500),
          () =>
            jsonResponse(
              {
                error: {
                  code: 'validation_error',
                  message: 'displayName must not contain control characters',
                  details: { field: 'displayName' },
                },
              },
              400
            )
        )
      )
    );
    await openDialogAndSubmit(element, { email: 'a@example.com', displayName: 'A' });
    expect(feedback(element)).toEqual({
      variant: 'danger',
      text: 'displayName must not contain control characters',
    });
    expect(getInviteDialog(element)).not.toBeNull();
  });

  it('shows a network failure and keeps the dialog open', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    const base = createFetchHandler([makeUser()]);
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        if (init?.method === 'POST') return Promise.reject(new Error('network down'));
        return base(url, init);
      })
    );
    await openDialogAndSubmit(element, { email: 'a@example.com', displayName: 'A' });
    expect(feedback(element)).toEqual({ variant: 'danger', text: 'network down' });
    expect(getInviteDialog(element)).not.toBeNull();
  });

  it('reports success when a 2xx body is not JSON', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    vi.stubGlobal(
      'fetch',
      vi.fn(
        withSubmitResponses(
          () => jsonResponse({}, 500),
          () => new Response('not json', { status: 201 })
        )
      )
    );
    await openDialogAndSubmit(element, { email: 'a@example.com', displayName: 'A' });
    expect(feedback(element)).toEqual({ variant: 'success', text: 'Invited a@example.com.' });
  });

  it('explains display-name precedence in the field help text', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    const inviteBtn = Array.from(element.shadowRoot!.querySelectorAll('sl-button')).find(
      (b) => b.textContent?.trim() === 'Invite User'
    ) as HTMLElement;
    inviteBtn.click();
    await element.updateComplete;
    const comp = element.shadowRoot!.querySelector('scion-invite-users-dialog') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    await comp.updateComplete;
    const input = comp.shadowRoot!.querySelector('sl-input[label="Display name (optional)"]');
    expect(input!.getAttribute('help-text')).toBe(
      'Replaced at first sign-in by the name from the sign-in provider, if it supplies one.'
    );
  });

  it('maps every documented warning to readable text', () => {
    expect(mod.provisionWarningText('reserved_identity')).toContain('reserved platform identity');
    expect(mod.provisionWarningText('domain_not_authorized')).toContain('authorized domains');
    expect(mod.provisionWarningText('sign_in_currently_blocked_by_access_mode')).toContain(
      'blocks all sign-ins'
    );
    expect(mod.provisionWarningText('something_new')).toBe('Warning: something_new.');
  });
});

describe('scion-page-admin-users — delete dialog blockers', () => {
  let element: PageEl | null = null;

  beforeAll(async () => {
    vi.stubGlobal('fetch', vi.fn(createFetchHandler([])));
    mod = await import('./admin-users.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
  });

  const BLOCKERS = {
    agents: [
      { id: 'a-1', slug: 'worker', projectId: 'p-1', deletionState: '' },
      { id: 'a-2', slug: 'stuck', projectId: 'p-1', deletionState: 'failed' },
    ],
    edges: [
      { id: 'e-1', delegateType: 'agent', delegateId: 'a-9', scopeType: 'project', scopeId: 'p-2' },
    ],
    truncated: true,
  };
  const NONE = { agents: [], edges: [], truncated: false };

  /** Fetch handler answering delete-blockers and DELETE for the target. */
  function withDeleteResponses(
    blockersRes: () => Response,
    deleteRes: () => Response
  ): (url: string | URL | Request, init?: RequestInit) => Promise<Response> {
    const base = createFetchHandler([makeUser()]);
    return (url: string | URL | Request, init?: RequestInit): Promise<Response> => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
      if (path.endsWith('/api/v1/users/u-target/delete-blockers')) {
        return Promise.resolve(blockersRes());
      }
      if (init?.method === 'DELETE' && path.endsWith('/api/v1/users/u-target')) {
        return Promise.resolve(deleteRes());
      }
      return base(url, init);
    };
  }

  async function openDeleteDialog(el: PageEl): Promise<Element> {
    const item = queryAll(el, 'sl-menu-item.menu-item-danger').find(
      (i) => i.textContent?.trim() === 'Delete'
    );
    expect(item).toBeTruthy();
    item!.click();
    await new Promise((resolve) => setTimeout(resolve, 20));
    await el.updateComplete;
    const dialog = el.shadowRoot!.querySelector('sl-dialog[label="Delete user"]');
    expect(dialog).not.toBeNull();
    return dialog!;
  }

  function confirmButton(dialog: Element): HTMLElement {
    return Array.from(dialog.querySelectorAll('sl-button')).find(
      (b) => b.textContent?.trim() === 'Delete'
    ) as HTMLElement;
  }

  function deleteCalls(): unknown[] {
    return vi
      .mocked(fetch)
      .mock.calls.filter(([, init]) => (init as RequestInit | undefined)?.method === 'DELETE');
  }

  it('parses blocker lists and rejects other shapes', () => {
    expect(mod.parseUserDeleteBlockers(BLOCKERS)).toEqual(BLOCKERS);
    expect(mod.parseUserDeleteBlockers({ agents: [{ id: 'a-1' }] })).toEqual({
      agents: [{ id: 'a-1', slug: '', projectId: '', deletionState: '' }],
      edges: [],
      truncated: false,
    });
    expect(mod.parseUserDeleteBlockers(null)).toBeNull();
    expect(mod.parseUserDeleteBlockers({ users: [] })).toBeNull();
  });

  it('lists the blockers when the dialog opens and disables Delete', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    vi.stubGlobal(
      'fetch',
      vi.fn(
        withDeleteResponses(
          () => jsonResponse(BLOCKERS),
          () => new Response(null, { status: 204 })
        )
      )
    );
    const dialog = await openDeleteDialog(element);

    const agents = Array.from(dialog.querySelectorAll('.delete-blockers-agents li'));
    expect(agents).toHaveLength(2);
    expect(agents[0].querySelector('a')!.getAttribute('href')).toBe('/agents/a-1');
    expect(agents[0].textContent).toContain('worker');
    expect(agents[1].textContent).toContain('(delete failed)');
    const edges = Array.from(dialog.querySelectorAll('.delete-blockers-edges li'));
    expect(edges).toHaveLength(1);
    expect(edges[0].querySelector('a')!.getAttribute('href')).toBe('/agents/a-9');
    expect(edges[0].textContent?.replace(/\s+/g, ' ')).toContain('in project p-2');
    expect(dialog.querySelector('.delete-blockers-more')).not.toBeNull();
    expect(dialog.textContent).not.toContain('This action is permanent');
    expect(confirmButton(dialog).hasAttribute('disabled')).toBe(true);
    expect(deleteCalls()).toHaveLength(0);
  });

  it('shows the usual message when nothing blocks', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    vi.stubGlobal(
      'fetch',
      vi.fn(
        withDeleteResponses(
          () => jsonResponse(NONE),
          () => new Response(null, { status: 204 })
        )
      )
    );
    const dialog = await openDeleteDialog(element);
    expect(dialog.querySelector('.delete-blockers')).toBeNull();
    expect(dialog.textContent).toContain('This action is permanent');
    expect(confirmButton(dialog).hasAttribute('disabled')).toBe(false);
  });

  it('keeps the dialog open and lists the blockers on a 409 user_delete_blocked', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    vi.stubGlobal(
      'fetch',
      vi.fn(
        withDeleteResponses(
          () => jsonResponse(NONE),
          () =>
            jsonResponse(
              {
                error: {
                  code: 'user_delete_blocked',
                  message: 'cannot delete a user who owns agents',
                  details: { agents: [BLOCKERS.agents[0]], edges: [], truncated: false },
                },
              },
              409
            )
        )
      )
    );
    const dialog = await openDeleteDialog(element);
    confirmButton(dialog).click();
    await new Promise((resolve) => setTimeout(resolve, 50));
    await element.updateComplete;

    expect(deleteCalls()).toHaveLength(1);
    const open = element.shadowRoot!.querySelector('sl-dialog[label="Delete user"]');
    expect(open).not.toBeNull();
    const agents = Array.from(open!.querySelectorAll('.delete-blockers-agents li'));
    expect(agents).toHaveLength(1);
    expect(agents[0].textContent).toContain('worker');
    expect(confirmButton(open!).hasAttribute('disabled')).toBe(true);
    expect(element.shadowRoot!.querySelector('.feedback-alert')).toBeNull();
  });

  it('shows another 409 as an error, as before', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    vi.stubGlobal(
      'fetch',
      vi.fn(
        withDeleteResponses(
          () => jsonResponse(NONE),
          () =>
            jsonResponse(
              { error: { code: 'last_owner', message: 'last owner', details: { projects: [] } } },
              409
            )
        )
      )
    );
    const dialog = await openDeleteDialog(element);
    confirmButton(dialog).click();
    await new Promise((resolve) => setTimeout(resolve, 50));
    await element.updateComplete;

    expect(element.shadowRoot!.querySelector('sl-dialog[label="Delete user"]')).toBeNull();
    const alert = element.shadowRoot!.querySelector('.feedback-alert');
    expect(alert?.getAttribute('variant')).toBe('danger');
    expect(alert?.textContent).toContain('last owner');
  });
});

describe('scion-page-admin-users — forced delete and deletion panel', () => {
  const FLAG = 'hub.user_delete_force_cascade';
  let element: PageEl | null = null;

  function setForceFlag(value: boolean | undefined): void {
    const bag = { ...(window.__SCION_FEATURES__ ?? {}) };
    if (value === undefined) delete bag[FLAG];
    else bag[FLAG] = value;
    window.__SCION_FEATURES__ = bag;
  }

  beforeAll(async () => {
    vi.stubGlobal('fetch', vi.fn(createFetchHandler([])));
    mod = await import('./admin-users.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    setForceFlag(undefined);
    vi.restoreAllMocks();
  });

  const BLOCKERS = {
    agents: [{ id: 'a-1', slug: 'worker', projectId: 'p-1', deletionState: '' }],
    edges: [],
    truncated: false,
  };
  const DELETION = {
    deletionId: 'd-1',
    userId: 'u-target',
    state: 'stopping',
    requestedAt: '2026-10-28T10:00:00Z',
    requestedBy: { kind: 'user', id: 'u-self' },
    completedAt: null,
    lastReconciledAt: null,
    lastError: '',
    agents: [
      {
        id: 'a-1',
        slug: 'worker',
        projectId: 'p-1',
        outcome: 'stopped',
        attempts: 1,
        lastError: '',
      },
      {
        id: 'a-2',
        slug: 'stuck',
        projectId: 'p-1',
        outcome: 'failed',
        attempts: 2,
        lastError: 'broker unreachable',
      },
      { id: 'a-3', slug: 'gone', projectId: 'p-1', outcome: 'removed', attempts: 1, lastError: '' },
    ],
    counts: { pending: 0, stopping: 0, failed: 1, stopped: 1, removed: 1 },
    orphanedByRevoke: [],
  };

  /** Fetch handler for the target's blockers, deletes and deletion. */
  function handler(
    users: AdminUser[],
    deleteRes: (path: string) => Response,
    deletionRes: () => Response = () => jsonResponse(DELETION)
  ): (url: string | URL | Request, init?: RequestInit) => Promise<Response> {
    const base = createFetchHandler(users);
    return (url: string | URL | Request, init?: RequestInit): Promise<Response> => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
      if (path.endsWith('/api/v1/users/u-target/delete-blockers')) {
        return Promise.resolve(jsonResponse(BLOCKERS));
      }
      if (path.endsWith('/api/v1/users/u-target/deletion')) {
        return Promise.resolve(deletionRes());
      }
      if (init?.method === 'DELETE' && path.includes('/api/v1/users/u-target')) {
        return Promise.resolve(deleteRes(path));
      }
      return base(url, init);
    };
  }

  /** URLs of the calls to fetch whose URL contains part. */
  function fetchUrls(part: string): string[] {
    return vi
      .mocked(fetch)
      .mock.calls.map(([url]) => requestUrl(url as string | URL | Request))
      .filter((u) => u.includes(part));
  }

  /** Clicks Force delete twice: the first click asks for confirmation. */
  async function confirmForce(el: PageEl, dialog: Element): Promise<void> {
    (dialog.querySelector('.force-delete-button') as HTMLElement).click();
    await settle(el);
    (dialog.querySelector('.force-delete-button') as HTMLElement).click();
    await settle(el);
  }

  function deleteUrls(): string[] {
    return vi
      .mocked(fetch)
      .mock.calls.filter(([, init]) => (init as RequestInit | undefined)?.method === 'DELETE')
      .map(([url]) => requestUrl(url as string | URL | Request));
  }

  async function settle(el: PageEl): Promise<void> {
    await new Promise((resolve) => setTimeout(resolve, 50));
    await el.updateComplete;
  }

  async function openDeleteDialog(el: PageEl): Promise<Element> {
    const item = queryAll(el, 'sl-menu-item.menu-item-danger').find(
      (i) => i.textContent?.trim() === 'Delete'
    );
    item!.click();
    await settle(el);
    return el.shadowRoot!.querySelector('sl-dialog[label="Delete user"]')!;
  }

  it('parses a deletion resource and rejects other shapes', () => {
    const d = mod.parseUserDeletion(DELETION);
    expect(d.deletionId).toBe('d-1');
    expect(d.state).toBe('stopping');
    expect(d.agents).toHaveLength(3);
    expect(d.agents[1]).toEqual({
      id: 'a-2',
      slug: 'stuck',
      projectId: 'p-1',
      outcome: 'failed',
      attempts: 2,
      lastError: 'broker unreachable',
    });
    expect(d.counts).toEqual({ pending: 0, stopping: 0, failed: 1, stopped: 1, removed: 1 });
    expect(mod.parseUserDeletion({ agents: [] })).toBeNull();
    expect(mod.parseUserDeletion(null)).toBeNull();
  });

  it('offers no force delete while the experiment is off', async () => {
    setForceFlag(false);
    element = (await createComponent([makeUser()])) as PageEl;
    vi.stubGlobal('fetch', vi.fn(handler([makeUser()], () => new Response(null, { status: 204 }))));
    const dialog = await openDeleteDialog(element);
    expect(dialog.querySelector('.delete-blockers-agents')).not.toBeNull();
    expect(dialog.querySelector('.force-delete-button')).toBeNull();
    expect(dialog.querySelector('.force-delete-help')).toBeNull();
  });

  it('force-deletes a blocked user and shows the deletion panel', async () => {
    setForceFlag(true);
    element = (await createComponent([makeUser()])) as PageEl;
    vi.stubGlobal(
      'fetch',
      vi.fn(handler([makeUser()], () => jsonResponse({ ...DELETION, agents: [] }, 202)))
    );
    const dialog = await openDeleteDialog(element);
    expect(dialog.querySelector('.force-delete-help')).not.toBeNull();
    const force = dialog.querySelector('.force-delete-button') as HTMLElement;
    expect(force).not.toBeNull();
    expect(force.textContent?.trim()).toBe('Force delete');
    force.click();
    await settle(element);

    // The first click asks for confirmation and sends nothing.
    expect(deleteUrls()).toEqual([]);
    expect(dialog.querySelector('.force-delete-confirm')).not.toBeNull();
    const confirmButton = dialog.querySelector('.force-delete-button') as HTMLElement;
    expect(confirmButton.textContent?.trim()).toBe('Stop 1 agent and delete');
    confirmButton.click();
    await settle(element);

    expect(deleteUrls()).toEqual([expect.stringContaining('/api/v1/users/u-target?force=true')]);
    expect(element.shadowRoot!.querySelector('sl-dialog[label="Delete user"]')).toBeNull();
    const panel = element.shadowRoot!.querySelector('sl-dialog.deletion-panel');
    expect(panel).not.toBeNull();
    expect(panel!.textContent).toContain('Deleting');
  });

  it('shows the agents the caller may not delete on a 403', async () => {
    setForceFlag(true);
    element = (await createComponent([makeUser()])) as PageEl;
    vi.stubGlobal(
      'fetch',
      vi.fn(
        handler([makeUser()], () =>
          jsonResponse(
            {
              error: {
                code: 'user_delete_force_forbidden',
                message: 'cannot force-delete this user',
                details: { agents: [{ id: 'a-1', projectId: 'p-1' }] },
              },
            },
            403
          )
        )
      )
    );
    const denied = vi.fn();
    window.addEventListener('scion:access-denied', denied);
    try {
      const dialog = await openDeleteDialog(element);
      await confirmForce(element, dialog);
    } finally {
      window.removeEventListener('scion:access-denied', denied);
    }
    const alert = element.shadowRoot!.querySelector('.feedback-alert');
    expect(alert?.getAttribute('variant')).toBe('danger');
    expect(alert?.textContent).toContain('worker');
    expect(alert?.textContent).not.toContain('a-1');
    expect(denied).not.toHaveBeenCalled();
    expect(element.shadowRoot!.querySelector('sl-dialog.deletion-panel')).toBeNull();

    // The failed request ends the confirmation: the next click asks again,
    // with the blockers reloaded.
    const dialog = element.shadowRoot!.querySelector('sl-dialog[label="Delete user"]')!;
    expect(dialog.querySelector('.force-delete-confirm')).toBeNull();
    const button = dialog.querySelector('.force-delete-button') as HTMLElement;
    expect(button.textContent?.trim()).toBe('Force delete');
    expect(fetchUrls('/u-target/delete-blockers')).toHaveLength(2);
    button.click();
    await settle(element);
    expect(deleteUrls()).toHaveLength(1);
    expect(dialog.querySelector('.force-delete-confirm')).not.toBeNull();
  });

  it('force-deletes at once on a 204: success, no panel, list reloaded', async () => {
    setForceFlag(true);
    element = (await createComponent([makeUser()])) as PageEl;
    vi.stubGlobal('fetch', vi.fn(handler([makeUser()], () => new Response(null, { status: 204 }))));
    const dialog = await openDeleteDialog(element);
    const listsBefore = fetchUrls('/api/v1/users?').length;
    await confirmForce(element, dialog);
    const alert = element.shadowRoot!.querySelector('.feedback-alert');
    expect(alert?.getAttribute('variant')).toBe('success');
    expect(element.shadowRoot!.querySelector('sl-dialog.deletion-panel')).toBeNull();
    expect(fetchUrls('/api/v1/users?').length).toBeGreaterThan(listsBefore);
  });

  it('shows the hub message when the blockers changed', async () => {
    setForceFlag(true);
    element = (await createComponent([makeUser()])) as PageEl;
    vi.stubGlobal(
      'fetch',
      vi.fn(
        handler([makeUser()], () =>
          jsonResponse(
            {
              error: {
                code: 'user_delete_blockers_changed',
                message: 'the user has agents that were not authorized; retry',
              },
            },
            409
          )
        )
      )
    );
    const dialog = await openDeleteDialog(element);
    await confirmForce(element, dialog);
    const alert = element.shadowRoot!.querySelector('.feedback-alert');
    expect(alert?.getAttribute('variant')).toBe('danger');
    expect(alert?.textContent).toContain('not authorized; retry');
  });

  it('shows a completed deletion with no retry or help', async () => {
    const deleting = makeUser({ status: 'deleting' });
    element = (await createComponent([deleting])) as PageEl;
    const completed = {
      ...DELETION,
      state: 'completed',
      completedAt: '2026-10-28T10:05:00Z',
      agents: [
        { id: 'a-4', slug: 'waiting', projectId: 'p-1', outcome: 'pending', attempts: 0 },
        { id: 'a-5', slug: 'busy', projectId: 'p-1', outcome: 'stopping', attempts: 1 },
      ],
    };
    const notFound = (): Response => new Response(null, { status: 404 });
    vi.stubGlobal('fetch', vi.fn(handler([deleting], notFound, () => jsonResponse(completed))));
    queryAll(element, 'sl-menu-item.menu-item-deletion')[0].click();
    await settle(element);
    const panel = element.shadowRoot!.querySelector('sl-dialog.deletion-panel')!;
    expect(panel.querySelector('.deletion-summary')!.textContent).toContain('Deleted.');
    expect(panel.querySelector('.retry-deletion-button')).toBeNull();
    expect(panel.querySelector('.deletion-help')).toBeNull();
    const rows = Array.from(panel.querySelectorAll('.deletion-agents li'));
    expect(rows[0].textContent).toContain('Waiting');
    expect(rows[1].textContent).toContain('Stopping');
  });

  it('polls a stopping deletion, reloads the list on completion and stops', async () => {
    const deleting = makeUser({ status: 'deleting' });
    element = (await createComponent([deleting])) as PageEl;
    let state = 'stopping';
    const notFound = (): Response => new Response(null, { status: 404 });
    const current = (): Response => jsonResponse({ ...DELETION, state });
    vi.stubGlobal('fetch', vi.fn(handler([deleting], notFound, current)));
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    try {
      const el = element;
      const flush = async (ms: number): Promise<void> => {
        await vi.advanceTimersByTimeAsync(ms);
        await el.updateComplete;
      };
      queryAll(el, 'sl-menu-item.menu-item-deletion')[0].click();
      await flush(50);
      expect(fetchUrls('/u-target/deletion')).toHaveLength(1);
      const listsBefore = fetchUrls('/api/v1/users?').length;

      // A poll while stopping.
      await flush(mod.DELETION_POLL_INTERVAL_MS);
      expect(fetchUrls('/u-target/deletion')).toHaveLength(2);
      expect(fetchUrls('/api/v1/users?').length).toBe(listsBefore);

      // The deletion completes: the panel shows it and the list reloads.
      state = 'completed';
      await flush(mod.DELETION_POLL_INTERVAL_MS);
      expect(fetchUrls('/u-target/deletion')).toHaveLength(3);
      const panel = el.shadowRoot!.querySelector('sl-dialog.deletion-panel')!;
      expect(panel.querySelector('.deletion-summary')!.textContent).toContain('Deleted.');
      expect(fetchUrls('/api/v1/users?').length).toBeGreaterThan(listsBefore);

      // Completed is terminal: no more polls.
      await flush(mod.DELETION_POLL_INTERVAL_MS * 2);
      expect(fetchUrls('/u-target/deletion')).toHaveLength(3);
    } finally {
      vi.useRealTimers();
    }
  });

  it('stops polling when the panel closes', async () => {
    const deleting = makeUser({ status: 'deleting' });
    element = (await createComponent([deleting])) as PageEl;
    vi.stubGlobal('fetch', vi.fn(handler([deleting], () => new Response(null, { status: 404 }))));
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    try {
      const el = element;
      queryAll(el, 'sl-menu-item.menu-item-deletion')[0].click();
      await vi.advanceTimersByTimeAsync(50);
      await el.updateComplete;
      const panel = el.shadowRoot!.querySelector('sl-dialog.deletion-panel')!;
      const close = Array.from(panel.querySelectorAll('sl-button')).find(
        (b) => b.textContent?.trim() === 'Close'
      ) as HTMLElement;
      close.click();
      await el.updateComplete;
      expect(el.shadowRoot!.querySelector('sl-dialog.deletion-panel')).toBeNull();
      await vi.advanceTimersByTimeAsync(mod.DELETION_POLL_INTERVAL_MS * 2);
      expect(fetchUrls('/u-target/deletion')).toHaveLength(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it('refreshes the counts on Refresh', async () => {
    const deleting = makeUser({ status: 'deleting' });
    element = (await createComponent([deleting])) as PageEl;
    let stopped = 1;
    const notFound = (): Response => new Response(null, { status: 404 });
    const current = (): Response =>
      jsonResponse({ ...DELETION, counts: { ...DELETION.counts, stopped } });
    vi.stubGlobal('fetch', vi.fn(handler([deleting], notFound, current)));
    queryAll(element, 'sl-menu-item.menu-item-deletion')[0].click();
    await settle(element);
    const panel = element.shadowRoot!.querySelector('sl-dialog.deletion-panel')!;
    expect(panel.querySelector('.deletion-counts')!.textContent).toContain('Stopped 1');
    stopped = 2;
    const refresh = Array.from(panel.querySelectorAll('sl-button')).find(
      (b) => b.textContent?.trim() === 'Refresh'
    ) as HTMLElement;
    refresh.click();
    await settle(element);
    const counts = element.shadowRoot!.querySelector('sl-dialog.deletion-panel .deletion-counts')!;
    expect(counts.textContent).toContain('Stopped 2');
  });

  it('shows a deletion completed since the panel loaded when Retry answers 404', async () => {
    const deleting = makeUser({ status: 'deleting' });
    element = (await createComponent([deleting])) as PageEl;
    let state = 'stopping';
    const userGone = (): Response =>
      jsonResponse({ error: { code: 'not_found', message: 'User not found' } }, 404);
    const current = (): Response => jsonResponse({ ...DELETION, state });
    vi.stubGlobal('fetch', vi.fn(handler([deleting], userGone, current)));
    queryAll(element, 'sl-menu-item.menu-item-deletion')[0].click();
    await settle(element);
    state = 'completed';
    const panel = element.shadowRoot!.querySelector('sl-dialog.deletion-panel')!;
    (panel.querySelector('.retry-deletion-button') as HTMLElement).click();
    await settle(element);
    const after = element.shadowRoot!.querySelector('sl-dialog.deletion-panel')!;
    expect(after.querySelector('.deletion-summary')!.textContent).toContain('Deleted.');
    expect(after.textContent).not.toContain('User not found');
  });

  it('reloads the panel when Retry answers 204', async () => {
    const deleting = makeUser({ status: 'deleting' });
    element = (await createComponent([deleting])) as PageEl;
    vi.stubGlobal('fetch', vi.fn(handler([deleting], () => new Response(null, { status: 204 }))));
    queryAll(element, 'sl-menu-item.menu-item-deletion')[0].click();
    await settle(element);
    const gets = fetchUrls('/u-target/deletion').length;
    const panel = element.shadowRoot!.querySelector('sl-dialog.deletion-panel')!;
    (panel.querySelector('.retry-deletion-button') as HTMLElement).click();
    await settle(element);
    expect(fetchUrls('/u-target/deletion').length).toBe(gets + 1);
  });

  it('shows a deleting user with its deletion status and retries', async () => {
    setForceFlag(true);
    const deleting = makeUser({ status: 'deleting' });
    element = (await createComponent([deleting])) as PageEl;
    vi.stubGlobal('fetch', vi.fn(handler([deleting], () => jsonResponse(DELETION, 202))));

    expect(queryAll(element, '.status-badge.deleting')).toHaveLength(1);
    expect(queryAll(element, 'sl-menu-item.menu-item-danger')).toHaveLength(0);
    const item = queryAll(element, 'sl-menu-item.menu-item-deletion')[0];
    expect(item).toBeTruthy();
    item.click();
    await settle(element);

    const panel = element.shadowRoot!.querySelector('sl-dialog.deletion-panel')!;
    expect(panel).not.toBeNull();
    const rows = Array.from(panel.querySelectorAll('.deletion-agents li'));
    expect(rows).toHaveLength(3);
    expect(rows[0].querySelector('a')!.getAttribute('href')).toBe('/agents/a-1');
    expect(rows[0].textContent).toContain('Stopped');
    expect(rows[1].textContent).toContain('Failed');
    expect(rows[1].textContent).toContain('broker unreachable');
    expect(rows[2].textContent).toContain('Removed (stop not confirmed)');
    expect(panel.querySelector('.deletion-help')).not.toBeNull();

    (panel.querySelector('.retry-deletion-button') as HTMLElement).click();
    await settle(element);
    expect(deleteUrls()).toEqual([expect.stringContaining('/api/v1/users/u-target?force=true')]);
  });

  it('opens the deletion panel when a plain delete meets a deletion in progress', async () => {
    element = (await createComponent([makeUser()])) as PageEl;
    vi.stubGlobal(
      'fetch',
      vi.fn(
        handler([makeUser()], () =>
          jsonResponse(
            {
              error: {
                code: 'user_deletion_in_progress',
                message: 'a deletion of this user is in progress',
                details: { deletionId: 'd-1', state: 'stopping' },
              },
            },
            409
          )
        )
      )
    );
    // No blockers this time, so the plain Delete is enabled.
    const base = vi.mocked(fetch).getMockImplementation()!;
    vi.mocked(fetch).mockImplementation((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
      if (path.endsWith('/delete-blockers')) {
        return Promise.resolve(jsonResponse({ agents: [], edges: [], truncated: false }));
      }
      return base(url, init);
    });
    const dialog = await openDeleteDialog(element);
    const del = Array.from(dialog.querySelectorAll('sl-button')).find(
      (b) => b.textContent?.trim() === 'Delete'
    ) as HTMLElement;
    del.click();
    await settle(element);
    expect(element.shadowRoot!.querySelector('sl-dialog[label="Delete user"]')).toBeNull();
    expect(element.shadowRoot!.querySelector('sl-dialog.deletion-panel')).not.toBeNull();
  });

  /** A request to hold: the next deletion GET, or the next force DELETE. */
  interface Hold {
    on: boolean;
    what: 'get' | 'delete';
    release?: () => void;
  }

  /**
   * A fetch handler that, while hold.on is set, holds the next request of
   * kind hold.what until hold.release is called.
   */
  function holdingHandler(
    users: AdminUser[],
    hold: Hold
  ): (url: string | URL | Request, init?: RequestInit) => Promise<Response> {
    const base = handler(users, () => jsonResponse(DELETION, 202));
    return (url: string | URL | Request, init?: RequestInit): Promise<Response> => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
      const isDelete = init?.method === 'DELETE' && path.includes('/api/v1/users/u-target');
      const isGet = path.endsWith('/api/v1/users/u-target/deletion');
      if (hold.on && ((hold.what === 'get' && isGet) || (hold.what === 'delete' && isDelete))) {
        hold.on = false;
        return new Promise<Response>((resolve) => {
          hold.release = () => resolve(base(url, init));
        });
      }
      return base(url, init);
    };
  }

  for (const what of ['get', 'delete'] as const) {
    it(`polls no more once the page is removed while a ${what} is in flight`, async () => {
      const deleting = makeUser({ status: 'deleting' });
      element = (await createComponent([deleting])) as PageEl;
      const hold: Hold = { on: false, what };
      vi.stubGlobal('fetch', vi.fn(holdingHandler([deleting], hold)));
      vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
      try {
        const el = element;
        queryAll(el, 'sl-menu-item.menu-item-deletion')[0].click();
        await vi.advanceTimersByTimeAsync(50);
        await el.updateComplete;
        hold.on = true;
        if (what === 'get') {
          // The next poll's GET is held.
          await vi.advanceTimersByTimeAsync(mod.DELETION_POLL_INTERVAL_MS);
        } else {
          const panel = el.shadowRoot!.querySelector('sl-dialog.deletion-panel')!;
          (panel.querySelector('.retry-deletion-button') as HTMLElement).click();
          await vi.advanceTimersByTimeAsync(0);
        }
        expect(hold.release).toBeDefined();
        const calls = vi.mocked(fetch).mock.calls.length;

        el.remove();
        element = null;
        hold.release?.();
        await vi.advanceTimersByTimeAsync(mod.DELETION_POLL_INTERVAL_MS * 3);
        expect(vi.mocked(fetch).mock.calls.length).toBe(calls);
      } finally {
        vi.useRealTimers();
      }
    });
  }

  it('stops polling after a failed load until Refresh succeeds', async () => {
    const deleting = makeUser({ status: 'deleting' });
    element = (await createComponent([deleting])) as PageEl;
    let fail = false;
    const notFound = (): Response => new Response(null, { status: 404 });
    const current = (): Response =>
      fail ? new Response(null, { status: 500 }) : jsonResponse(DELETION);
    vi.stubGlobal('fetch', vi.fn(handler([deleting], notFound, current)));
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    try {
      const el = element;
      const flush = async (ms: number): Promise<void> => {
        await vi.advanceTimersByTimeAsync(ms);
        await el.updateComplete;
      };
      queryAll(el, 'sl-menu-item.menu-item-deletion')[0].click();
      await flush(50);
      expect(fetchUrls('/u-target/deletion')).toHaveLength(1);

      fail = true;
      await flush(mod.DELETION_POLL_INTERVAL_MS);
      expect(fetchUrls('/u-target/deletion')).toHaveLength(2);
      const panel = el.shadowRoot!.querySelector('sl-dialog.deletion-panel')!;
      expect(panel.textContent).toContain('Use Refresh to try again');
      await flush(mod.DELETION_POLL_INTERVAL_MS * 3);
      expect(fetchUrls('/u-target/deletion')).toHaveLength(2);

      fail = false;
      const refresh = Array.from(panel.querySelectorAll('sl-button')).find(
        (b) => b.textContent?.trim() === 'Refresh'
      ) as HTMLElement;
      refresh.click();
      await flush(50);
      expect(fetchUrls('/u-target/deletion')).toHaveLength(3);
      await flush(mod.DELETION_POLL_INTERVAL_MS);
      expect(fetchUrls('/u-target/deletion')).toHaveLength(4);
    } finally {
      vi.useRealTimers();
    }
  });
});

describe('scion-page-admin-users — copy invite link (ptone/scion#7555)', () => {
  type InvitePage = HTMLElement & {
    updateComplete: Promise<boolean>;
    createdInviteResult: { inviteUrl: string } | null;
    inviteCopied: boolean;
    copyInviteLink(): Promise<void>;
  };
  const originalClipboard = Object.getOwnPropertyDescriptor(navigator, 'clipboard');
  const originalExecCommand = Object.getOwnPropertyDescriptor(document, 'execCommand');
  let element: InvitePage | null = null;

  beforeAll(async () => {
    vi.stubGlobal('fetch', vi.fn(createFetchHandler([])));
    mod = await import('./admin-users.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    if (originalClipboard) Object.defineProperty(navigator, 'clipboard', originalClipboard);
    else delete (navigator as unknown as Record<string, unknown>).clipboard;
    if (originalExecCommand) Object.defineProperty(document, 'execCommand', originalExecCommand);
    else delete (document as unknown as Record<string, unknown>).execCommand;
    vi.mocked(showToast).mockClear();
  });

  async function pageWithInvite(): Promise<InvitePage> {
    const el = (await createComponent([])) as InvitePage;
    element = el;
    el.createdInviteResult = { inviteUrl: 'https://hub.example.test/invite/CODE' };
    vi.mocked(showToast).mockClear();
    return el;
  }

  function setExecCommand(result: boolean): ReturnType<typeof vi.fn> {
    const exec = vi.fn(() => result);
    Object.defineProperty(document, 'execCommand', { value: exec, configurable: true });
    return exec;
  }

  it('copies with the Clipboard API and marks the link copied, with no toast', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });
    const el = await pageWithInvite();
    await el.copyInviteLink();
    expect(writeText).toHaveBeenCalledWith('https://hub.example.test/invite/CODE');
    expect(el.inviteCopied).toBe(true);
    expect(showToast).not.toHaveBeenCalled();
  });

  it('falls back to execCommand when the clipboard is unavailable, with no toast', async () => {
    Object.defineProperty(navigator, 'clipboard', { value: undefined, configurable: true });
    const exec = setExecCommand(true);
    const el = await pageWithInvite();
    await el.copyInviteLink();
    expect(exec).toHaveBeenCalledWith('copy');
    expect(el.inviteCopied).toBe(true);
    expect(showToast).not.toHaveBeenCalled();
  });

  it('shows one "Could not copy" toast when the clipboard and the fallback both fail', async () => {
    Object.defineProperty(navigator, 'clipboard', { value: undefined, configurable: true });
    setExecCommand(false);
    const el = await pageWithInvite();
    await expect(el.copyInviteLink()).resolves.toBeUndefined();
    expect(el.inviteCopied).toBe(false);
    expect(showToast).toHaveBeenCalledTimes(1);
    expect(showToast).toHaveBeenCalledWith('Could not copy', 'danger');
  });
});

describe('admin-users Roles menu item (D4a–D4c)', () => {
  let el: (HTMLElement & { updateComplete: Promise<boolean> }) | null = null;

  beforeAll(async () => {
    mod = await import('./admin-users.js');
  });

  afterEach(() => {
    el?.remove();
    el = null;
    clearAdminStatus();
    vi.unstubAllGlobals();
  });

  async function mountWithPermissions(users: AdminUser[], permissions: string[] | null) {
    clearAdminStatus();
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        if (path.includes('/auth/me')) {
          return Promise.resolve(jsonResponse({ id: SELF_ID, role: 'admin' }));
        }
        if (path.includes('/api/v1/auth/admin-status')) {
          if (permissions === null) {
            return Promise.resolve(jsonResponse({ error: { message: 'fail' } }, 500));
          }
          return Promise.resolve(
            jsonResponse({
              isAdmin: permissions.length > 0,
              isSuperAdmin: false,
              permissions,
            })
          );
        }
        if (path.includes('/api/v1/users')) {
          return Promise.resolve(
            jsonResponse({ users, totalCount: users.length, _capabilities: { actions: ['list'] } })
          );
        }
        return Promise.resolve(jsonResponse([]));
      })
    );

    const page = document.createElement('scion-page-admin-users') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(page);
    await page.updateComplete;
    await new Promise((resolve) => setTimeout(resolve, 100));
    await page.updateComplete;
    el = page;
    return page;
  }

  function rowForEmail(page: HTMLElement, email: string): HTMLTableRowElement {
    const rows = Array.from(page.shadowRoot?.querySelectorAll('tbody tr') ?? []);
    const row = rows.find((r) => r.textContent?.includes(email)) as HTMLTableRowElement | undefined;
    expect(row, `expected row for ${email}`).toBeDefined();
    return row!;
  }

  function topLevelMenuLabels(row: HTMLTableRowElement): string[] {
    const menu = row.querySelector('.actions-cell > sl-dropdown > sl-menu');
    if (!menu) return [];
    return Array.from(menu.children)
      .filter((child) => child.tagName.toLowerCase() === 'sl-menu-item')
      .map((item) => item.textContent?.replace(/\s+/g, ' ').trim() ?? '');
  }

  it('D4a: shows "Roles" for role_binding.read holders even without user.* mutation capabilities', async () => {
    const target = makeUser({
      id: 'u-readonly',
      email: 'readonly@example.com',
      status: 'active',
      _capabilities: { actions: ['read'] },
    });
    const page = await mountWithPermissions([target], ['role_binding.read']);
    const row = rowForEmail(page, 'readonly@example.com');

    expect(topLevelMenuLabels(row)).toEqual(['Roles']);
    expect(row.querySelector('.actions-cell sl-divider')).toBeNull();
  });

  it('D4a: omits "Roles" across all row types when caller lacks role_binding.read', async () => {
    const users = [
      makeUser({ id: SELF_ID, email: 'self@example.com', status: 'active' }),
      makeUser({
        id: 'u-active-full',
        email: 'active-full@example.com',
        status: 'active',
        _capabilities: { actions: ['read', 'update', 'promote', 'suspend', 'delete'] },
      }),
      makeUser({
        id: 'u-active-update-only',
        email: 'active-update@example.com',
        status: 'active',
        _capabilities: { actions: ['read', 'update'] },
      }),
      makeUser({
        id: 'u-susp',
        email: 'susp@example.com',
        status: 'suspended',
        _capabilities: { actions: ['read', 'suspend', 'delete'] },
      }),
      makeUser({
        id: 'u-inv',
        email: 'inv@example.com',
        status: 'invited',
        _capabilities: { actions: ['read', 'delete'] },
      }),
      makeUser({
        id: 'u-del',
        email: 'del@example.com',
        status: 'deleting',
        _capabilities: { actions: ['read', 'delete'] },
      }),
    ];
    const page = await mountWithPermissions(users, ['user.read']);

    expect(
      rowForEmail(page, 'self@example.com').querySelector('.actions-cell sl-dropdown')
    ).toBeNull();
    expect(
      rowForEmail(page, 'active-update@example.com').querySelector('.actions-cell sl-dropdown')
    ).toBeNull();

    const activeFullRow = rowForEmail(page, 'active-full@example.com');
    const activeLabels = topLevelMenuLabels(activeFullRow);
    expect(activeLabels).not.toContain('Roles');
    expect(activeLabels).not.toContain('View Roles');
    // First child of sl-menu should not be an orphan divider.
    const firstChildTag = activeFullRow
      .querySelector('.actions-cell > sl-dropdown > sl-menu')
      ?.firstElementChild?.tagName.toLowerCase();
    expect(firstChildTag).toBe('sl-menu-item');

    expect(topLevelMenuLabels(rowForEmail(page, 'susp@example.com'))).toEqual([
      'Reactivate',
      'Delete',
    ]);
    expect(topLevelMenuLabels(rowForEmail(page, 'inv@example.com'))).toEqual(['Remove']);
    expect(topLevelMenuLabels(rowForEmail(page, 'del@example.com'))).toEqual(['Deletion status']);
  });

  it('D4b: renders a minimal Roles-only menu on the caller self row and opens the Roles dialog', async () => {
    const selfUser = makeUser({
      id: SELF_ID,
      email: 'self@example.com',
      displayName: 'Self Admin',
      status: 'active',
      _capabilities: { actions: ['read', 'update', 'promote', 'suspend', 'delete'] },
    });
    const page = await mountWithPermissions([selfUser], ['role_binding.read']);
    const row = rowForEmail(page, 'self@example.com');

    expect(topLevelMenuLabels(row)).toEqual(['Roles']);
    expect(row.querySelector('.actions-cell sl-divider')).toBeNull();

    const rolesItem = row.querySelector<HTMLElement>('.actions-cell sl-menu-item');
    expect(rolesItem).not.toBeNull();
    rolesItem!.click();
    await page.updateComplete;

    const dialog = page.shadowRoot?.querySelector('sl-dialog.roles-dialog');
    expect(dialog).not.toBeNull();
    expect(dialog?.getAttribute('label')).toBe('Roles — Self Admin');
  });

  it('D4c: shows "Roles" on suspended, invited, and deleting rows with or without user.* actions', async () => {
    const users = [
      makeUser({
        id: 'u-susp-actions',
        email: 'susp-actions@example.com',
        status: 'suspended',
        _capabilities: { actions: ['read', 'suspend', 'delete'] },
      }),
      makeUser({
        id: 'u-susp-ro',
        email: 'susp-ro@example.com',
        status: 'suspended',
        _capabilities: { actions: ['read'] },
      }),
      makeUser({
        id: 'u-inv-actions',
        email: 'inv-actions@example.com',
        status: 'invited',
        _capabilities: { actions: ['read', 'delete'] },
      }),
      makeUser({
        id: 'u-inv-ro',
        email: 'inv-ro@example.com',
        status: 'invited',
        _capabilities: { actions: ['read'] },
      }),
      makeUser({
        id: 'u-del-actions',
        email: 'del-actions@example.com',
        status: 'deleting',
        _capabilities: { actions: ['read', 'delete'] },
      }),
      makeUser({
        id: 'u-del-ro',
        email: 'del-ro@example.com',
        status: 'deleting',
        _capabilities: { actions: ['read'] },
      }),
    ];
    const page = await mountWithPermissions(users, ['role_binding.read']);

    const suspActions = rowForEmail(page, 'susp-actions@example.com');
    expect(topLevelMenuLabels(suspActions)).toEqual(['Roles', 'Reactivate', 'Delete']);
    expect(suspActions.querySelectorAll('.actions-cell sl-divider').length).toBe(2);

    const suspRo = rowForEmail(page, 'susp-ro@example.com');
    expect(topLevelMenuLabels(suspRo)).toEqual(['Roles']);
    expect(suspRo.querySelector('.actions-cell sl-divider')).toBeNull();

    const invActions = rowForEmail(page, 'inv-actions@example.com');
    expect(topLevelMenuLabels(invActions)).toEqual(['Roles', 'Remove']);
    expect(invActions.querySelectorAll('.actions-cell sl-divider').length).toBe(1);

    const invRo = rowForEmail(page, 'inv-ro@example.com');
    expect(topLevelMenuLabels(invRo)).toEqual(['Roles']);
    expect(invRo.querySelector('.actions-cell sl-divider')).toBeNull();

    const delActions = rowForEmail(page, 'del-actions@example.com');
    expect(topLevelMenuLabels(delActions)).toEqual(['Roles', 'Deletion status']);
    expect(delActions.querySelectorAll('.actions-cell sl-divider').length).toBe(1);

    const delRo = rowForEmail(page, 'del-ro@example.com');
    expect(topLevelMenuLabels(delRo)).toEqual(['Roles']);
    expect(delRo.querySelector('.actions-cell sl-divider')).toBeNull();
  });
});

describe('scion-page-admin-users — Invite User / Import CSV permission gating (ptone/scion#8179)', () => {
  let element: HTMLElement | null = null;

  beforeAll(async () => {
    vi.stubGlobal('fetch', vi.fn(createFetchHandler([])));
    mod = await import('./admin-users.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    clearAdminStatus();
    vi.restoreAllMocks();
  });

  function buttonLabels(el: HTMLElement): string[] {
    return Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).map(
      (b) => b.textContent?.trim() ?? ''
    );
  }

  async function mountWithStatus(
    users: AdminUser[],
    adminStatusResponse: () => Response,
    authMeRole = 'member'
  ): Promise<HTMLElement> {
    clearAdminStatus();
    const base = createFetchHandler(users);
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = requestUrl(url);
        if (path.includes('/auth/me')) {
          return Promise.resolve(jsonResponse({ id: SELF_ID, role: authMeRole }));
        }
        if (path.includes('/api/v1/auth/admin-status')) {
          return Promise.resolve(adminStatusResponse());
        }
        return base(url, init);
      })
    );
    const el = document.createElement('scion-page-admin-users') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(el);
    await el.updateComplete;
    await new Promise((resolve) => setTimeout(resolve, 100));
    await el.updateComplete;
    return el;
  }

  it('hides Invite User and Import CSV in the toolbar for a hub member without user.invite', async () => {
    element = await mountWithStatus([makeUser({ _capabilities: { actions: ['read'] } })], () =>
      jsonResponse({
        isAdmin: false,
        isSuperAdmin: false,
        permissions: ['user.read'],
      } satisfies AdminStatus)
    );

    const labels = buttonLabels(element);
    expect(labels).not.toContain('Invite User');
    expect(labels).not.toContain('Import CSV');
  });

  it('hides Invite User in the empty state for a hub member without user.invite', async () => {
    element = await mountWithStatus([], () =>
      jsonResponse({
        isAdmin: false,
        isSuperAdmin: false,
        permissions: ['user.read'],
      } satisfies AdminStatus)
    );

    const labels = buttonLabels(element);
    expect(labels).not.toContain('Invite User');
    expect(element.shadowRoot?.querySelector('.empty-state p')?.textContent?.trim()).toBe(
      'There are no users registered in the system.'
    );
  });

  it('shows Invite User and Import CSV when the viewer holds user.invite (even with isAdmin=false)', async () => {
    element = await mountWithStatus([makeUser({ _capabilities: { actions: ['read'] } })], () =>
      jsonResponse({
        isAdmin: false,
        isSuperAdmin: false,
        permissions: ['user.read', 'user.invite'],
      } satisfies AdminStatus)
    );

    const labels = buttonLabels(element);
    expect(labels).toContain('Invite User');
    expect(labels).toContain('Import CSV');
  });

  it('shows Invite User in the empty state when the viewer holds user.invite', async () => {
    element = await mountWithStatus([], () =>
      jsonResponse({
        isAdmin: true,
        isSuperAdmin: false,
        permissions: ['user.read', 'user.invite'],
      } satisfies AdminStatus)
    );

    expect(buttonLabels(element)).toContain('Invite User');
  });

  it('fails closed when admin-status fails', async () => {
    element = await mountWithStatus(
      [makeUser()],
      () => jsonResponse({ error: 'unavailable' }, 500),
      'admin'
    );

    const labels = buttonLabels(element);
    expect(labels).not.toContain('Invite User');
    expect(labels).not.toContain('Import CSV');
  });
});

describe('scion-page-admin-users — Invite Codes tab permission gating (ptone/scion#8345)', () => {
  type TabPage = HTMLElement & {
    updateComplete: Promise<boolean>;
    activeTab: 'users' | 'invites';
    loadInvites(): Promise<void>;
  };
  let element: TabPage | null = null;

  beforeAll(async () => {
    vi.stubGlobal('fetch', vi.fn(createFetchHandler([])));
    mod = await import('./admin-users.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    clearAdminStatus();
    vi.restoreAllMocks();
  });

  async function mountWithStatus(
    adminStatusResponse: () => Response,
    authMeRole = 'member',
    invitesResponse: () => Response = () => jsonResponse({ items: [], totalCount: 0 })
  ): Promise<TabPage> {
    clearAdminStatus();
    const base = createFetchHandler([makeUser({ _capabilities: { actions: ['read'] } })]);
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = requestUrl(url);
        if (path.includes('/auth/me')) {
          return Promise.resolve(jsonResponse({ id: SELF_ID, role: authMeRole }));
        }
        if (path.includes('/api/v1/auth/admin-status')) {
          return Promise.resolve(adminStatusResponse());
        }
        if (path.includes('/api/v1/admin/invites')) {
          return Promise.resolve(invitesResponse());
        }
        return base(url, init);
      })
    );
    const el = document.createElement('scion-page-admin-users') as TabPage;
    document.body.appendChild(el);
    await el.updateComplete;
    await new Promise((resolve) => setTimeout(resolve, 100));
    await el.updateComplete;
    return el;
  }

  function inviteRequests(): string[] {
    return vi
      .mocked(fetch)
      .mock.calls.map(([url]) => requestUrl(url))
      .filter((u) => u.includes('/api/v1/admin/invites'));
  }

  function inviteCodesTab(el: HTMLElement): HTMLElement | null {
    return (
      el.shadowRoot?.querySelector<HTMLElement>('.tab-btn[aria-controls="panel-invites"]') ?? null
    );
  }

  it('hides the Invite Codes tab and makes no invite request for a read-only user (user.read only)', async () => {
    element = await mountWithStatus(
      () =>
        jsonResponse({
          isAdmin: false,
          isSuperAdmin: false,
          permissions: ['user.read'],
        } satisfies AdminStatus),
      'member',
      () => jsonResponse({ error: { code: 'forbidden', message: 'forbidden' } }, 403)
    );

    expect(inviteCodesTab(element)).toBeNull();
    expect(inviteRequests()).toEqual([]);
  });

  it('shows the Invite Codes tab and loads invites when the viewer holds user.invite (even with isAdmin=false)', async () => {
    element = await mountWithStatus(
      () =>
        jsonResponse({
          isAdmin: false,
          isSuperAdmin: false,
          permissions: ['user.read', 'user.invite'],
        } satisfies AdminStatus),
      'member',
      () =>
        jsonResponse({
          items: [
            {
              id: 'inv-1',
              codePrefix: 'scn_abc',
              createdBy: SELF_ID,
              createdAt: '2026-01-01T00:00:00Z',
              expiresAt: '2099-01-01T00:00:00Z',
              maxUses: 5,
              useCount: 1,
              revoked: false,
              note: 'team invite',
            },
          ],
          totalCount: 1,
        })
    );

    const tab = inviteCodesTab(element);
    expect(tab).not.toBeNull();
    expect(inviteRequests()).toEqual([]);

    tab!.click();
    await new Promise((resolve) => setTimeout(resolve, 50));
    await element.updateComplete;

    expect(inviteRequests()).toHaveLength(1);
    expect(element.shadowRoot?.textContent).toContain('scn_abc...');
    expect(element.shadowRoot?.textContent).toContain('1 invite code');
  });

  it('shows the Invite Codes tab for a super-admin even with an empty permissions array', async () => {
    element = await mountWithStatus(
      () =>
        jsonResponse({
          isAdmin: true,
          isSuperAdmin: true,
          permissions: [],
        } satisfies AdminStatus),
      'admin'
    );

    const tab = inviteCodesTab(element);
    expect(tab).not.toBeNull();
    tab!.click();
    await new Promise((resolve) => setTimeout(resolve, 50));
    await element.updateComplete;

    expect(inviteRequests()).toHaveLength(1);
    expect(element.shadowRoot?.textContent).toContain('No Invite Codes');
  });

  it('fails closed when admin-status fails', async () => {
    element = await mountWithStatus(() => jsonResponse({ error: 'unavailable' }, 500), 'admin');

    expect(inviteCodesTab(element)).toBeNull();
    expect(inviteRequests()).toEqual([]);
  });

  it('does not render the invites panel or fetch invites if invoked without user.invite', async () => {
    element = await mountWithStatus(() =>
      jsonResponse({
        isAdmin: false,
        isSuperAdmin: false,
        permissions: ['user.read'],
      } satisfies AdminStatus)
    );

    element.activeTab = 'invites';
    await element.loadInvites();
    await element.updateComplete;

    expect(inviteRequests()).toEqual([]);
    expect(element.shadowRoot?.textContent).not.toContain('Create Invite Code');
  });

  it('ignores a stale admin-status response from a previous user after /auth/me resolves a different user', async () => {
    clearAdminStatus();
    vi.spyOn(stateManager, 'getCurrentUserId').mockReturnValue('u-previous');

    let resolvePreviousStatus!: (res: Response) => void;
    let adminStatusCallCount = 0;
    const base = createFetchHandler([makeUser({ _capabilities: { actions: ['read'] } })]);

    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = requestUrl(url);
        if (path.includes('/auth/me')) {
          return Promise.resolve(jsonResponse({ id: SELF_ID, role: 'member' }));
        }
        if (path.includes('/api/v1/auth/admin-status')) {
          adminStatusCallCount++;
          if (adminStatusCallCount === 1) {
            return new Promise<Response>((resolve) => {
              resolvePreviousStatus = resolve;
            });
          }
          return Promise.resolve(
            jsonResponse({
              isAdmin: false,
              isSuperAdmin: false,
              permissions: ['user.read', 'user.invite'],
            } satisfies AdminStatus)
          );
        }
        return base(url, init);
      })
    );

    element = document.createElement('scion-page-admin-users') as TabPage;
    document.body.appendChild(element);
    await element.updateComplete;
    await new Promise((resolve) => setTimeout(resolve, 100));
    await element.updateComplete;

    expect(adminStatusCallCount).toBe(2);
    expect(inviteCodesTab(element)).not.toBeNull();

    // Now resolve the earlier user's superseded request; it must not clobber SELF_ID's permission.
    resolvePreviousStatus(
      jsonResponse({
        isAdmin: false,
        isSuperAdmin: false,
        permissions: ['user.read'],
      } satisfies AdminStatus)
    );
    await new Promise((resolve) => setTimeout(resolve, 50));
    await element.updateComplete;

    expect(inviteCodesTab(element)).not.toBeNull();
  });
});

describe('admin-users avatar error fallback', () => {
  let element: (HTMLElement & { updateComplete: Promise<boolean> }) | undefined;

  beforeAll(async () => {
    vi.stubGlobal('fetch', vi.fn(createFetchHandler([])));
    mod = await import('./admin-users.js');
  });

  afterEach(() => {
    element?.remove();
    element = undefined;
    vi.restoreAllMocks();
    clearAdminStatus();
  });

  it('falls back to initials in the table row and confirm dialog when an avatar image fails', async () => {
    const user = makeUser({
      id: 'u-entra',
      displayName: 'Entra User',
      email: 'entra@example.com',
      avatarUrl: 'https://graph.microsoft.com/v1.0/me/photo/$value',
    });
    element = await createComponent([user]);

    const rowAvatar = element.shadowRoot?.querySelector<HTMLElement>('tbody .user-avatar');
    const rowImg = rowAvatar?.querySelector('img');
    expect(rowImg).not.toBeNull();
    expect(rowImg?.getAttribute('src')).toBe('https://graph.microsoft.com/v1.0/me/photo/$value');
    expect(rowImg?.getAttribute('referrerpolicy')).toBe('no-referrer');

    rowImg?.dispatchEvent(new Event('error'));
    await element.updateComplete;

    expect(rowAvatar?.querySelector('img')).toBeNull();
    expect(rowAvatar?.textContent?.trim()).toBe('EU');

    // Opening the confirm dialog for the same user should also show initials instead of a broken image.
    const deleteItem = queryAll(element, 'sl-menu-item').find((item) =>
      item.textContent?.includes('Delete')
    );
    expect(deleteItem).toBeDefined();
    deleteItem?.click();
    await element.updateComplete;

    const confirmAvatar = element.shadowRoot?.querySelector<HTMLElement>(
      '.confirm-user .user-avatar'
    );
    expect(confirmAvatar?.querySelector('img')).toBeNull();
    expect(confirmAvatar?.textContent?.trim()).toBe('EU');
  });

  it('renders a new avatar image when the user avatarUrl changes after a previous error', async () => {
    const brokenUrl = 'https://graph.microsoft.com/v1.0/me/photo/$value';
    const workingUrl = 'https://cdn.example.com/entra.png';
    const user = makeUser({
      id: 'u-entra',
      displayName: 'Entra User',
      email: 'entra@example.com',
      avatarUrl: brokenUrl,
    });
    element = await createComponent([user]);

    element.shadowRoot?.querySelector('tbody .user-avatar img')?.dispatchEvent(new Event('error'));
    await element.updateComplete;
    expect(element.shadowRoot?.querySelector('tbody .user-avatar img')).toBeNull();

    // Update the user's avatarUrl and trigger a re-render.
    (element as unknown as { users: AdminUser[] }).users = [{ ...user, avatarUrl: workingUrl }];
    await element.updateComplete;

    const img = element.shadowRoot?.querySelector<HTMLImageElement>('tbody .user-avatar img');
    expect(img).not.toBeNull();
    expect(img?.getAttribute('src')).toBe(workingUrl);
  });
});

describe('scion-page-admin-users — sorting', () => {
  let element: (HTMLElement & { updateComplete: Promise<boolean> }) | undefined;

  beforeAll(async () => {
    vi.stubGlobal('fetch', vi.fn(createFetchHandler([])));
    mod = await import('./admin-users.js');
  });

  afterEach(() => {
    element?.remove();
    element = undefined;
    vi.restoreAllMocks();
    clearAdminStatus();
  });

  function userListRequests(): URL[] {
    return vi
      .mocked(fetch)
      .mock.calls.map(([url]) => new URL(requestUrl(url), 'http://localhost'))
      .filter((u) => u.pathname === '/api/v1/users');
  }

  function renderedNames(el: HTMLElement): string[] {
    return queryAll(el, 'tbody .user-name').map((node) => node.textContent?.trim() ?? '');
  }

  function sortHeaders(el: HTMLElement): { userHeader: HTMLElement; createdHeader: HTMLElement } {
    const headers = queryAll(el, 'thead th.sortable');
    expect(headers).toHaveLength(2);
    return { userHeader: headers[0], createdHeader: headers[1] };
  }

  function createSortingFetchHandler(users: AdminUser[]) {
    return (url: string | URL | Request, init?: RequestInit): Promise<Response> => {
      const path = requestUrl(url);
      if (path.includes('/api/v1/users') && (init?.method ?? 'GET') === 'GET') {
        const params = new URL(path, 'http://localhost').searchParams;
        const role = params.get('role');
        const status = params.get('status');
        const sort = params.get('sort') ?? 'created';
        const dir = params.get('dir') ?? (sort === 'name' ? 'asc' : 'desc');

        let filtered = [...users];
        if (role) {
          filtered = filtered.filter((u) => u.role === role);
          if (!status) {
            filtered = filtered.filter((u) => u.status !== 'invited');
          }
        }
        if (status) {
          filtered = filtered.filter((u) => u.status === status);
        }

        filtered.sort((a, b) => {
          if (sort === 'name') {
            const ka = (a.displayName?.trim() || a.email).toLowerCase();
            const kb = (b.displayName?.trim() || b.email).toLowerCase();
            const cmp = ka.localeCompare(kb);
            if (cmp !== 0) return dir === 'desc' ? -cmp : cmp;
            return a.id.localeCompare(b.id);
          }
          const cmp = a.created.localeCompare(b.created);
          if (cmp !== 0) return dir === 'asc' ? cmp : -cmp;
          return a.id.localeCompare(b.id);
        });

        return Promise.resolve(
          jsonResponse({
            users: filtered,
            totalCount: filtered.length,
            _capabilities: { actions: ['list'] },
          })
        );
      }
      return createFetchHandler(users)(url, init);
    };
  }

  it('re-fetches with updated sort and dir on header clicks and renders in returned order', async () => {
    const users = [
      makeUser({
        id: 'u-1',
        displayName: 'alice',
        email: 'z@example.com',
        created: '2026-01-01T00:00:00Z',
      }),
      makeUser({
        id: 'u-2',
        displayName: '',
        email: 'bob@example.com',
        status: 'invited',
        created: '2026-01-03T00:00:00Z',
      }),
      makeUser({
        id: 'u-3',
        displayName: 'Charlie',
        email: 'a@example.com',
        created: '2026-01-02T00:00:00Z',
      }),
    ];

    clearAdminStatus();
    vi.stubGlobal('fetch', vi.fn(createSortingFetchHandler(users)));
    element = document.createElement('scion-page-admin-users') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);
    await element.updateComplete;
    await new Promise((resolve) => setTimeout(resolve, 100));
    await element.updateComplete;

    // Initial load: sort=name&dir=asc
    expect(userListRequests().at(-1)?.searchParams.get('sort')).toBe('name');
    expect(userListRequests().at(-1)?.searchParams.get('dir')).toBe('asc');
    expect(renderedNames(element)).toEqual(['alice', 'bob@example.com', 'Charlie']);

    // Click User header -> sort=name&dir=desc
    sortHeaders(element).userHeader.click();
    await new Promise((resolve) => setTimeout(resolve, 50));
    await element.updateComplete;

    expect(userListRequests().at(-1)?.searchParams.get('sort')).toBe('name');
    expect(userListRequests().at(-1)?.searchParams.get('dir')).toBe('desc');
    expect(renderedNames(element)).toEqual(['Charlie', 'bob@example.com', 'alice']);

    // Click Created header -> sort=created&dir=desc
    sortHeaders(element).createdHeader.click();
    await new Promise((resolve) => setTimeout(resolve, 50));
    await element.updateComplete;

    expect(userListRequests().at(-1)?.searchParams.get('sort')).toBe('created');
    expect(userListRequests().at(-1)?.searchParams.get('dir')).toBe('desc');
    expect(renderedNames(element)).toEqual(['bob@example.com', 'Charlie', 'alice']);

    // Click Created header again -> sort=created&dir=asc
    sortHeaders(element).createdHeader.click();
    await new Promise((resolve) => setTimeout(resolve, 50));
    await element.updateComplete;

    expect(userListRequests().at(-1)?.searchParams.get('sort')).toBe('created');
    expect(userListRequests().at(-1)?.searchParams.get('dir')).toBe('asc');
    expect(renderedNames(element)).toEqual(['alice', 'Charlie', 'bob@example.com']);
  });

  it('preserves active sort and dir across status and role filter changes', async () => {
    const users = [
      makeUser({ id: 'u-1', displayName: 'Alice', role: 'admin', status: 'active' }),
      makeUser({ id: 'u-2', displayName: 'Bob', role: 'member', status: 'active' }),
      makeUser({ id: 'u-3', displayName: 'Zoe', role: 'admin', status: 'suspended' }),
    ];

    clearAdminStatus();
    vi.stubGlobal('fetch', vi.fn(createSortingFetchHandler(users)));
    element = document.createElement('scion-page-admin-users') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);
    await element.updateComplete;
    await new Promise((resolve) => setTimeout(resolve, 100));
    await element.updateComplete;

    // Toggle to name desc
    sortHeaders(element).userHeader.click();
    await new Promise((resolve) => setTimeout(resolve, 50));
    await element.updateComplete;
    expect(renderedNames(element)).toEqual(['Zoe', 'Bob', 'Alice']);

    // Apply role filter = admin -> must retain sort=name&dir=desc
    const roleSelect = element.shadowRoot?.querySelector<HTMLElement & { value: string }>(
      'sl-select.role-filter'
    );
    expect(roleSelect).not.toBeNull();
    roleSelect!.value = 'admin';
    roleSelect!.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await new Promise((resolve) => setTimeout(resolve, 50));
    await element.updateComplete;

    const afterRole = userListRequests().at(-1);
    expect(afterRole?.searchParams.get('role')).toBe('admin');
    expect(afterRole?.searchParams.get('sort')).toBe('name');
    expect(afterRole?.searchParams.get('dir')).toBe('desc');
    expect(renderedNames(element)).toEqual(['Zoe', 'Alice']);

    // Apply status filter = active -> must retain sort=name&dir=desc and role=admin
    const statusSelect = element.shadowRoot?.querySelector<HTMLElement & { value: string }>(
      '.users-toolbar-left sl-select:not(.role-filter)'
    );
    expect(statusSelect).not.toBeNull();
    statusSelect!.value = 'active';
    statusSelect!.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await new Promise((resolve) => setTimeout(resolve, 50));
    await element.updateComplete;

    const afterStatus = userListRequests().at(-1);
    expect(afterStatus?.searchParams.get('status')).toBe('active');
    expect(afterStatus?.searchParams.get('role')).toBe('admin');
    expect(afterStatus?.searchParams.get('sort')).toBe('name');
    expect(afterStatus?.searchParams.get('dir')).toBe('desc');
    expect(renderedNames(element)).toEqual(['Alice']);
  });

  it('ignores a stale user-list response that resolves after a newer sort request', async () => {
    const ascUsers = [
      makeUser({ id: 'u-1', displayName: 'Alice', email: 'alice@example.com' }),
      makeUser({ id: 'u-2', displayName: 'Zoe', email: 'zoe@example.com' }),
    ];
    const descUsers = [...ascUsers].reverse();

    let resolveFirst!: (res: Response) => void;
    let listCallCount = 0;
    const base = createFetchHandler(ascUsers);

    clearAdminStatus();
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = requestUrl(url);
        if (path.includes('/api/v1/users') && (init?.method ?? 'GET') === 'GET') {
          listCallCount++;
          if (listCallCount === 1) {
            return new Promise<Response>((resolve) => {
              resolveFirst = resolve;
            });
          }
          return Promise.resolve(
            jsonResponse({
              users: descUsers,
              totalCount: descUsers.length,
              _capabilities: { actions: ['list'] },
            })
          );
        }
        return base(url, init);
      })
    );

    element = document.createElement('scion-page-admin-users') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    document.body.appendChild(element);
    await element.updateComplete;
    await new Promise((resolve) => setTimeout(resolve, 20));

    // Trigger a newer sort request before the initial request finishes.
    (element as unknown as { toggleSort: (f: 'name' | 'created') => void }).toggleSort('name');
    await new Promise((resolve) => setTimeout(resolve, 50));
    await element.updateComplete;

    expect(listCallCount).toBe(2);
    expect(renderedNames(element)).toEqual(['Zoe', 'Alice']);

    // Now the stale initial response arrives; it must not overwrite the newer sort order.
    resolveFirst(
      jsonResponse({
        users: ascUsers,
        totalCount: ascUsers.length,
        _capabilities: { actions: ['list'] },
      })
    );
    await new Promise((resolve) => setTimeout(resolve, 50));
    await element.updateComplete;

    expect(renderedNames(element)).toEqual(['Zoe', 'Alice']);
  });
});
