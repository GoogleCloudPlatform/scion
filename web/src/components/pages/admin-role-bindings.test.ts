import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';
import { setPreferredTimeZone } from '../../utils/time.js';
import type { ScionPageAdminRoleBindings } from './admin-role-bindings.js';

// ── Mock API responses ──

const MOCK_ROLES = {
  items: [
    { id: 'role-1', name: 'alpha-role', scopeType: 'system', system: false },
    { id: 'role-2', name: 'beta-role', scopeType: 'project', system: false },
  ],
};

function makeBindings(count = 3) {
  const items = [];
  for (let i = 0; i < count; i++) {
    items.push({
      id: `binding-${i}`,
      roleDefinitionId: `role-${(i % 2) + 1}`,
      principalType: 'user',
      principalId: `user-${String.fromCharCode(65 + i).toLowerCase()}`,
      scopeType: i % 2 === 0 ? 'system' : 'project',
      scopeId: i % 2 === 0 ? '' : `proj-${i}`,
      createdBy: 'admin',
      createdAt: new Date(2026, 0, i + 1).toISOString(),
    });
  }
  return { items, totalCount: count };
}

function makeFetchHandler() {
  const calls: string[] = [];
  const handler = (url: string | URL | Request, _init?: RequestInit): Promise<Response> => {
    const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
    calls.push(path);

    if (path.includes('/api/v1/admin/role-bindings')) {
      return Promise.resolve(
        new Response(JSON.stringify(makeBindings()), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      );
    }
    if (path.includes('/api/v1/admin/roles')) {
      return Promise.resolve(
        new Response(JSON.stringify(MOCK_ROLES), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      );
    }
    return Promise.resolve(new Response('{}', { status: 200 }));
  };
  return { handler, calls };
}

async function createComponent(
  fetchHandler: (url: string | URL | Request, init?: RequestInit) => Promise<Response>
) {
  vi.stubGlobal('fetch', vi.fn(fetchHandler));
  const el = document.createElement('scion-page-admin-role-bindings') as InstanceType<
    typeof ScionPageAdminRoleBindings
  >;
  document.body.appendChild(el);
  await el.updateComplete;
  // Allow async loadData to complete.
  await new Promise((resolve) => setTimeout(resolve, 200));
  await el.updateComplete;
  return el;
}

function queryAll(el: HTMLElement, selector: string): Element[] {
  return Array.from(el.shadowRoot?.querySelectorAll(selector) ?? []);
}

function query(el: HTMLElement, selector: string): Element | null {
  return el.shadowRoot?.querySelector(selector) ?? null;
}

// ── Tests ──

beforeAll(async () => {
  await import('./admin-role-bindings.js');
});

afterEach(() => {
  document.body.innerHTML = '';
  vi.restoreAllMocks();
});

describe('scion-page-admin-role-bindings sorting', () => {
  it('renders sortable column headers with correct classes', async () => {
    const { handler } = makeFetchHandler();
    const el = await createComponent(handler);

    const sortableHeaders = queryAll(el, 'th.sortable');
    expect(sortableHeaders.length).toBe(3); // Principal, Role, Created

    const headerTexts = sortableHeaders.map((h) => h.textContent?.trim());
    expect(headerTexts[0]).toContain('Principal');
    expect(headerTexts[1]).toContain('Role');
    expect(headerTexts[2]).toContain('Created');
  });

  it('marks the default sort column (created) as active', async () => {
    const { handler } = makeFetchHandler();
    const el = await createComponent(handler);

    const activeHeaders = queryAll(el, 'th.sortable.active');
    expect(activeHeaders.length).toBe(1);
    expect(activeHeaders[0].textContent).toContain('Created');
  });

  it('shows descending indicator on default sort column', async () => {
    const { handler } = makeFetchHandler();
    const el = await createComponent(handler);

    const activeHeader = query(el, 'th.sortable.active');
    expect(activeHeader?.textContent).toContain('▼');
  });

  it('passes sort_by and sort_order params in the initial API call', async () => {
    const { handler, calls } = makeFetchHandler();
    await createComponent(handler);

    const bindingsCall = calls.find((c) => c.includes('/api/v1/admin/role-bindings'));
    expect(bindingsCall).toBeDefined();
    expect(bindingsCall).toContain('sort_by=created');
    expect(bindingsCall).toContain('sort_order=desc');
  });

  it('toggles sort direction when clicking the active column', async () => {
    const { handler, calls } = makeFetchHandler();
    const el = await createComponent(handler);

    // Click the Created header (already active with desc).
    const createdHeader = queryAll(el, 'th.sortable')[2] as HTMLElement;
    createdHeader.click();
    await new Promise((resolve) => setTimeout(resolve, 200));
    await el.updateComplete;

    // After click, should request created asc.
    const lastBindingsCall = calls.filter((c) => c.includes('/api/v1/admin/role-bindings')).pop();
    expect(lastBindingsCall).toContain('sort_by=created');
    expect(lastBindingsCall).toContain('sort_order=asc');

    // Header should now show ascending indicator.
    const updatedHeader = query(el, 'th.sortable.active');
    expect(updatedHeader?.textContent).toContain('▲');
  });

  it('switches sort field when clicking a different column', async () => {
    const { handler, calls } = makeFetchHandler();
    const el = await createComponent(handler);

    // Click the Principal header.
    const principalHeader = queryAll(el, 'th.sortable')[0] as HTMLElement;
    principalHeader.click();
    await new Promise((resolve) => setTimeout(resolve, 200));
    await el.updateComplete;

    const lastBindingsCall = calls.filter((c) => c.includes('/api/v1/admin/role-bindings')).pop();
    expect(lastBindingsCall).toContain('sort_by=principal');
    expect(lastBindingsCall).toContain('sort_order=asc'); // default for non-created

    // Principal header should now be active.
    const activeHeaders = queryAll(el, 'th.sortable.active');
    expect(activeHeaders.length).toBe(1);
    expect(activeHeaders[0].textContent).toContain('Principal');
  });

  it('resets to page 1 when sort changes', async () => {
    const { handler, calls } = makeFetchHandler();
    const el = await createComponent(handler);

    // Click the Role header.
    const roleHeader = queryAll(el, 'th.sortable')[1] as HTMLElement;
    roleHeader.click();
    await new Promise((resolve) => setTimeout(resolve, 200));
    await el.updateComplete;

    const lastBindingsCall = calls.filter((c) => c.includes('/api/v1/admin/role-bindings')).pop();
    expect(lastBindingsCall).toContain('offset=0');
  });

  it('non-sortable columns (Scope, Scope ID, Actions) have no sortable class', async () => {
    const { handler } = makeFetchHandler();
    const el = await createComponent(handler);

    const allHeaders = queryAll(el, 'th');
    const nonSortableHeaders = allHeaders.filter((h) => !h.classList.contains('sortable'));
    const nonSortableTexts = nonSortableHeaders.map((h) => h.textContent?.trim());
    expect(nonSortableTexts).toContain('Scope');
    expect(nonSortableTexts).toContain('Actions');
  });
});

// ---------------------------------------------------------------------------
// Assign Role dialog: project picker integration
// ---------------------------------------------------------------------------

describe('scion-page-admin-role-bindings create dialog', () => {
  it('renders Assign Role button', async () => {
    const { handler } = makeFetchHandler();
    const el = await createComponent(handler);

    const btn = query(el, 'sl-button[variant="primary"]');
    expect(btn).not.toBeNull();
    expect(btn?.textContent?.trim()).toContain('Assign Role');
  });

  it('renders shared assignment form with principal picker in the create dialog', async () => {
    const { handler } = makeFetchHandler();
    const el = await createComponent(handler);

    // Open create dialog.
    const btn = query(el, 'sl-button[variant="primary"]') as HTMLElement;
    btn?.click();
    await new Promise((r) => setTimeout(r, 50));

    // Check for the shared assignment form component.
    const form = query(el, 'scion-role-binding-assignment-form');
    expect(form).not.toBeNull();

    // Principal picker is inside the shared form's shadow DOM.
    const picker = form?.shadowRoot?.querySelector('scion-principal-picker');
    expect(picker).not.toBeNull();
  });

  it('renders project picker via shared form when scope is project', async () => {
    const { handler } = makeFetchHandler();
    const el = await createComponent(handler);

    // Open create dialog
    const btn = query(el, 'sl-button[variant="primary"]') as HTMLElement;
    btn?.click();
    await new Promise((r) => setTimeout(r, 50));

    // Set scope to project via the shared form's internal state.
    const form = query(el, 'scion-role-binding-assignment-form') as HTMLElement;
    expect(form).not.toBeNull();
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    (form as any)._scopeType = 'project';
    (form as any).requestUpdate();
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    await (form as any).updateComplete;

    const projectPicker = form?.shadowRoot?.querySelector('scion-project-picker');
    expect(projectPicker).not.toBeNull();
  });

  it('does not render project picker via shared form when scope is system', async () => {
    const { handler } = makeFetchHandler();
    const el = await createComponent(handler);

    // Open create dialog.
    const btn = query(el, 'sl-button[variant="primary"]') as HTMLElement;
    btn?.click();
    await new Promise((r) => setTimeout(r, 50));

    const form = query(el, 'scion-role-binding-assignment-form') as HTMLElement;
    expect(form).not.toBeNull();

    const projectPicker = form?.shadowRoot?.querySelector('scion-project-picker');
    expect(projectPicker).toBeNull();
  });

  it('submits project UUID from project picker', async () => {
    const fetchCalls: Array<{ path: string; body?: string }> = [];
    const handler = (url: string | URL | Request, init?: RequestInit): Promise<Response> => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (init?.method === 'POST') {
        fetchCalls.push({ path, body: init.body as string });
      }
      if (path.includes('/api/v1/admin/role-bindings') && init?.method === 'POST') {
        return Promise.resolve(
          new Response(JSON.stringify({ id: 'rb-new' }), {
            status: 201,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (path.includes('/api/v1/admin/role-bindings')) {
        return Promise.resolve(
          new Response(JSON.stringify(makeBindings()), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (path.includes('/api/v1/admin/roles')) {
        return Promise.resolve(
          new Response(JSON.stringify(MOCK_ROLES), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    };

    const el = await createComponent(handler);
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    const comp = el as any;

    // Set form state directly
    comp.showCreateDialog = true;
    comp.formPrincipalType = 'user';
    comp.formPrincipalId = 'user-test';
    comp.formRoleId = 'role-2'; // project-scoped
    comp.formScopeType = 'project';
    comp.formScopeId = 'proj-uuid-from-picker';
    comp.requestUpdate();
    await comp.updateComplete;

    // Call createBinding directly
    await comp.createBinding();

    // Verify the submitted body contains the project UUID
    const createCall = fetchCalls.find(
      (c) => c.path.includes('/api/v1/admin/role-bindings') && c.body
    );
    expect(createCall).toBeDefined();
    if (createCall?.body) {
      const body = JSON.parse(createCall.body);
      expect(body.scopeId).toBe('proj-uuid-from-picker');
      expect(body.scopeType).toBe('project');
    }
  });
});

describe('scion-page-admin-role-bindings lifecycle zone label (review R4-1)', () => {
  afterEach(() => {
    setPreferredTimeZone('');
  });

  it('updates the "Times in" label when the effective zone changes after mount', async () => {
    const { handler } = makeFetchHandler();
    const el = await createComponent(handler);
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    const comp = el as any;

    comp.showCreateDialog = true;
    comp.showAdvanced = true;
    comp.requestUpdate();
    await comp.updateComplete;

    expect(query(el, '.lifecycle-hint')?.textContent).toContain('UTC');

    setPreferredTimeZone('Asia/Tokyo');
    await comp.updateComplete;

    expect(query(el, '.lifecycle-hint')?.textContent).toContain('Asia/Tokyo');
    expect(query(el, '.lifecycle-hint')?.textContent).not.toContain('UTC');
  });
});

describe('scion-page-admin-role-bindings lifecycle times (tz-refactor task 20)', () => {
  afterEach(() => {
    setPreferredTimeZone('');
  });

  it('renders expiry and activation in the display zone, 24-hour, and re-renders on a zone change', async () => {
    const { handler } = makeFetchHandler();
    const el = await createComponent(handler);
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    const comp = el as any;
    setPreferredTimeZone('Asia/Tokyo');
    comp.bindings = [
      {
        ...makeBindings(1).items[0],
        // Midnight in Tokyo (UTC+9); the browser zone is pinned to UTC.
        notBefore: '2030-01-14T15:00:00Z',
        expiresAt: '2030-02-14T15:00:00Z',
      },
    ];
    await comp.updateComplete;

    const details = () => queryAll(el, '.lifecycle-detail').map((d) => d.textContent?.trim());
    expect(details()).toEqual([
      'Expires Feb 15, 2030, 00:00 (Asia/Tokyo)',
      'Activates Jan 15, 2030, 00:00 (Asia/Tokyo)',
    ]);

    setPreferredTimeZone('UTC');
    await comp.updateComplete;
    expect(details()).toEqual([
      'Expires Feb 14, 2030, 15:00 (UTC)',
      'Activates Jan 14, 2030, 15:00 (UTC)',
    ]);
  });
});

describe('scion-page-admin-role-bindings lifecycle warnings read the display zone (tz-refactor task 20)', () => {
  afterEach(() => {
    setPreferredTimeZone('');
    vi.useRealTimers();
  });

  it('warns about an expiry that is past in the display zone but future in the browser zone', async () => {
    const { handler } = makeFetchHandler();
    const el = await createComponent(handler);
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    const comp = el as any;
    // 05:00Z is 14:00 in Tokyo (UTC+9); the browser zone is pinned to UTC.
    vi.useFakeTimers({ toFake: ['Date'] });
    vi.setSystemTime(new Date('2026-10-01T05:00:00Z'));
    setPreferredTimeZone('Asia/Tokyo');

    comp.showCreateDialog = true;
    comp.showAdvanced = true;
    // 10:00 in Tokyo is 01:00Z, already past; read as UTC it would be future.
    comp.formExpiresAt = '2026-10-01T10:00';
    comp.requestUpdate();
    await comp.updateComplete;
    expect(query(el, '.validation-warning')?.textContent).toContain(
      'This expiration date is in the past'
    );

    // 20:00 in Tokyo is 11:00Z, still in the future: no warning.
    comp.formExpiresAt = '2026-10-01T20:00';
    await comp.updateComplete;
    expect(query(el, '.validation-warning')).toBeNull();
  });

  it('blocks submit when expiry is not after activation, comparing in the display zone', async () => {
    const { handler } = makeFetchHandler();
    const el = await createComponent(handler);
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    const comp = el as any;
    setPreferredTimeZone('Asia/Tokyo');
    comp.formPrincipalId = 'user-a';
    comp.formRoleId = 'role-1';
    comp.formScopeType = 'system';
    comp.formNotBefore = '2030-01-15T00:00';
    comp.formExpiresAt = '2030-01-15T00:00';
    expect(comp.createFormValid).toBe(false);
    comp.formExpiresAt = '2030-01-15T00:01';
    expect(comp.createFormValid).toBe(true);
    // An unparsable value does not block on ordering (submit rejects it).
    comp.formExpiresAt = 'bogus';
    expect(comp.createFormValid).toBe(true);
  });

  it('compares lifecycle ordering in the display zone across a DST gap', async () => {
    const { handler } = makeFetchHandler();
    const el = await createComponent(handler);
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    const comp = el as any;
    setPreferredTimeZone('America/New_York');
    comp.formPrincipalId = 'user-a';
    comp.formRoleId = 'role-1';
    comp.formScopeType = 'system';
    // 02:30 falls in the New York spring-forward gap and resolves to 07:30Z.
    // 03:15 is 07:15Z, so expiry comes before activation. Read in the
    // browser zone (UTC), the two values would compare the other way round.
    comp.formNotBefore = '2030-03-10T02:30';
    comp.formExpiresAt = '2030-03-10T03:15';
    expect(comp.createFormValid).toBe(false);

    // The rendered ordering warning reads the same display-zone values.
    comp.showCreateDialog = true;
    comp.showAdvanced = true;
    comp.requestUpdate();
    await comp.updateComplete;
    expect(query(el, '.validation-warning')?.textContent).toContain(
      'Expiration must be after the activation date'
    );
  });
});

// ---------------------------------------------------------------------------
// Replace Role dialog: atomic endpoint & inline error UX
// ---------------------------------------------------------------------------

describe('scion-page-admin-role-bindings replace dialog', () => {
  beforeAll(async () => {
    await import('./admin-role-bindings.js');
  });

  const REPLACE_ROLES = {
    items: [
      { id: 'rd-sa', name: 'super-admin', scopeType: 'system', system: true },
      { id: 'rd-hm', name: 'hub-member', scopeType: 'system', system: true },
      { id: 'rd-cm', name: 'custom-member', scopeType: 'system', system: false },
      { id: 'rd-pm', name: 'project-member', scopeType: 'project', system: true },
      { id: 'rd-pa', name: 'project-admin', scopeType: 'project', system: true },
      { id: 'rd-pc', name: 'project-custom', scopeType: 'project', system: false },
    ],
  };

  const REPLACE_BINDINGS = {
    items: [
      {
        id: 'binding-sys-group',
        roleDefinitionId: 'rd-hm',
        principalType: 'group',
        principalId: 'grp-hub-members',
        principalDisplayName: 'Hub Members',
        scopeType: 'system',
        scopeId: '',
        createdBy: 'admin',
        createdAt: new Date(2026, 0, 1).toISOString(),
      },
      {
        id: 'binding-proj-builtin',
        roleDefinitionId: 'rd-pm',
        principalType: 'user',
        principalId: 'user-a',
        principalDisplayName: 'Alice',
        scopeType: 'project',
        scopeId: 'proj-1',
        scopeDisplayName: 'Alpha',
        createdBy: 'admin',
        createdAt: new Date(2026, 0, 2).toISOString(),
      },
    ],
    totalCount: 2,
  };

  function makeReplaceFetchHandler(onReplace: (body: Record<string, unknown>) => Response) {
    const replaceRequests: Array<{ url: string; method: string; body: Record<string, unknown> }> =
      [];
    const handler = (url: string | URL | Request, init?: RequestInit): Promise<Response> => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (path.includes('/api/v1/admin/role-bindings/replace') && init?.method === 'POST') {
        const rawBody = typeof init.body === 'string' ? init.body : '{}';
        const body = JSON.parse(rawBody) as Record<string, unknown>;
        replaceRequests.push({ url: path, method: init.method, body });
        return Promise.resolve(onReplace(body));
      }
      if (path.includes('/api/v1/admin/role-bindings')) {
        return Promise.resolve(
          new Response(JSON.stringify(REPLACE_BINDINGS), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (path.includes('/api/v1/admin/roles')) {
        return Promise.resolve(
          new Response(JSON.stringify(REPLACE_ROLES), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    };
    return { handler, replaceRequests };
  }

  it('POSTs to /api/v1/admin/role-bindings/replace and closes dialog on success', async () => {
    const { handler, replaceRequests } = makeReplaceFetchHandler(
      () =>
        new Response(
          JSON.stringify({
            id: 'binding-new',
            roleDefinitionId: 'rd-cm',
            principalType: 'group',
            principalId: 'grp-hub-members',
            scopeType: 'system',
            scopeId: '',
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
    );
    const el = await createComponent(handler);
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    const comp = el as any;

    comp.openReplaceDialog(REPLACE_BINDINGS.items[0]);
    comp.replaceRoleId = 'rd-cm';
    await comp.updateComplete;

    await comp.replaceBinding();
    await comp.updateComplete;

    expect(replaceRequests).toHaveLength(1);
    expect(replaceRequests[0].url).toContain('/api/v1/admin/role-bindings/replace');
    expect(replaceRequests[0].body).toMatchObject({
      existingBindingId: 'binding-sys-group',
      newRoleDefinitionId: 'rd-cm',
      principalType: 'group',
      principalId: 'grp-hub-members',
      scopeType: 'system',
      scopeId: '',
    });
    expect(comp.showReplaceDialog).toBe(false);
    expect(comp.replaceDialogError).toBeNull();
    expect(comp.actionFeedback).toEqual({
      message: 'Role binding replaced',
      variant: 'success',
    });
  });

  it('renders API error inline inside the open Replace dialog instead of hiding it behind the modal', async () => {
    const { handler } = makeReplaceFetchHandler(
      () =>
        new Response(
          JSON.stringify({
            error: { code: 'forbidden', message: 'cannot replace binding: missing permission' },
          }),
          { status: 403, headers: { 'Content-Type': 'application/json' } }
        )
    );
    const el = await createComponent(handler);
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    const comp = el as any;

    comp.openReplaceDialog(REPLACE_BINDINGS.items[0]);
    comp.replaceRoleId = 'rd-cm';
    await comp.updateComplete;

    await comp.replaceBinding();
    await comp.updateComplete;

    expect(comp.showReplaceDialog).toBe(true);
    expect(comp.actionFeedback).toBeNull();
    const inlineAlert = query(
      el,
      'sl-dialog[label="Replace Role Assignment"] .replace-dialog-error'
    );
    expect(inlineAlert).not.toBeNull();
    expect(inlineAlert?.textContent).toContain('cannot replace binding: missing permission');
  });

  it('closes Replace dialog and opens security review dialog on CONSTRAINT_ADMIN_LOCKOUT', async () => {
    const { handler } = makeReplaceFetchHandler(
      () =>
        new Response(
          JSON.stringify({
            error: {
              code: 'CONSTRAINT_ADMIN_LOCKOUT',
              message: 'Cannot remove the last constraint admin',
              details: {
                scopeType: 'system',
                scopeId: '',
                remainingAdminCount: 0,
              },
            },
          }),
          { status: 409, headers: { 'Content-Type': 'application/json' } }
        )
    );
    const el = await createComponent(handler);
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    const comp = el as any;

    comp.openReplaceDialog(REPLACE_BINDINGS.items[0]);
    comp.replaceRoleId = 'rd-cm';
    await comp.updateComplete;

    await comp.replaceBinding();
    await comp.updateComplete;

    expect(comp.showReplaceDialog).toBe(false);
    expect(comp.showSecurityReview).toBe(true);
    expect(comp.securityReviewDetail?.lockout).toBeDefined();
  });

  it('filters out super-admin for system scope and custom roles for built-in project bindings', async () => {
    const { handler } = makeReplaceFetchHandler(() => new Response('{}', { status: 200 }));
    const el = await createComponent(handler);
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    const comp = el as any;

    // System scope: super-admin must not appear as a replacement option.
    comp.openReplaceDialog(REPLACE_BINDINGS.items[0]);
    await comp.updateComplete;
    const sysOptions = queryAll(el, 'sl-dialog[label="Replace Role Assignment"] sl-option').map(
      (o) => o.getAttribute('value')
    );
    expect(sysOptions).toContain('rd-cm');
    expect(sysOptions).not.toContain('rd-sa');
    expect(sysOptions).not.toContain('rd-hm');

    // Built-in project binding: only other built-in project roles appear, not custom project roles.
    comp.openReplaceDialog(REPLACE_BINDINGS.items[1]);
    await comp.updateComplete;
    const projOptions = queryAll(el, 'sl-dialog[label="Replace Role Assignment"] sl-option').map(
      (o) => o.getAttribute('value')
    );
    expect(projOptions).toContain('rd-pa');
    expect(projOptions).not.toContain('rd-pc');
    expect(projOptions).not.toContain('rd-pm');
  });

  it('marks hub-members binding as managed by Default User Role and links to Server Config', async () => {
    const managedBinding = {
      id: 'rb-hub-members',
      roleDefinitionId: 'rd-hm',
      principalType: 'group',
      principalId: 'grp-hub-members',
      principalDisplayName: 'Hub Members',
      scopeType: 'system',
      scopeId: '',
      createdBy: 'system-reconcile',
      createdAt: '2026-04-01T00:00:00Z',
      managedBy: 'default_user_role',
    };
    const handler = (input: RequestInfo | URL): Promise<Response> => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      const path = new URL(url, 'http://localhost').pathname;
      if (path.includes('/api/v1/admin/role-bindings')) {
        return Promise.resolve(
          new Response(JSON.stringify({ items: [managedBinding], totalCount: 1 }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (path.includes('/api/v1/admin/roles')) {
        return Promise.resolve(
          new Response(JSON.stringify(REPLACE_ROLES), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return Promise.resolve(
        new Response(JSON.stringify({ items: [] }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      );
    };
    const el = await createComponent(handler);
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    const comp = el as any;

    const badge = el.shadowRoot?.querySelector('.managed-binding-badge');
    expect(badge?.textContent).toContain('Managed by Default User Role');

    const link = el.shadowRoot?.querySelector('.managed-binding-link') as HTMLAnchorElement | null;
    expect(link).not.toBeNull();
    expect(link?.getAttribute('href')).toBe('/admin/access-settings');

    expect(el.shadowRoot?.querySelector('sl-icon-button[label="Replace role"]')).toBeNull();
    expect(el.shadowRoot?.querySelector('sl-icon-button[label="Delete binding"]')).toBeNull();

    comp.openReplaceDialog(managedBinding);
    expect(comp.showReplaceDialog).toBe(false);
    comp.openDeleteDialog(managedBinding);
    expect(comp.showDeleteDialog).toBe(false);
  });
});
