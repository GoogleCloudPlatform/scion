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
import type { ScionProjectJiraCard } from './project-jira-card.js';
import type { JiraServiceAccount, ProjectJiraReadModel } from '../admin/admin-jira-types.js';

function jsonResponse(body: unknown, status = 200): Promise<Response> {
  return Promise.resolve(
    new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    })
  );
}

function emptyResponse(status = 204): Promise<Response> {
  return Promise.resolve(new Response(null, { status }));
}

function query(el: HTMLElement, selector: string): Element | null {
  return el.shadowRoot?.querySelector(selector) ?? null;
}

function shadowText(el: HTMLElement): string {
  return el.shadowRoot?.textContent ?? '';
}

function setSelectValue(el: HTMLElement, selector: string, value: string): void {
  const sel = query(el, selector) as (HTMLElement & { value: string }) | null;
  expect(sel).not.toBeNull();
  sel!.value = value;
  sel!.dispatchEvent(new Event('sl-change'));
}

function setInputValue(el: HTMLElement, selector: string, value: string): void {
  const input = query(el, selector) as (HTMLElement & { value: string }) | null;
  expect(input).not.toBeNull();
  input!.value = value;
  input!.dispatchEvent(new Event('sl-input'));
}

const SAMPLE_LINKED: ProjectJiraReadModel = {
  site_configured: true,
  cloud_id_resolved: true,
  site_url: 'https://acme.atlassian.net',
  cloud_id: 'cloud-1',
  linked: true,
  service_account: {
    id: 'asa-rw',
    name: 'eng-rw',
    display_name: 'Scion Eng RW',
    account_id: '712020:asa-rw',
    status: {
      state: 'ok',
      checked_at: '2026-12-01T15:00:00Z',
      mcp_ok: true,
    },
  },
  access_level: 'read_write',
  mcp_available: true,
  triggers_enabled: false,
  status: {
    state: 'ok',
    checked_at: '2026-12-01T15:00:00Z',
    bindings: {},
  },
  effective_ready: true,
  bindings: [
    {
      id: 'bind-1',
      cloud_id: 'cloud-1',
      jira_project_id: '10001',
      jira_project_key: 'ENG',
      verified_at: '2026-12-01T15:00:00Z',
    },
  ],
  shared_with: ['project-x', 'project-y'],
  shared_with_hidden_count: 2,
  can_bind: true,
  can_assign: true,
  updated: '2026-12-01T15:00:00Z',
};

const SAMPLE_UNLINKED: ProjectJiraReadModel = {
  site_configured: true,
  cloud_id_resolved: true,
  site_url: 'https://acme.atlassian.net',
  cloud_id: 'cloud-1',
  linked: false,
  mcp_available: false,
  triggers_enabled: false,
  effective_ready: false,
  bindings: [],
  shared_with: [],
  shared_with_hidden_count: 0,
  can_bind: false,
  can_assign: false,
};

const SAMPLE_ASA_RO_NO_MCP: JiraServiceAccount = {
  id: 'asa-ro',
  name: 'ops-ro',
  client_id: 'client-ro',
  account_id: '712020:asa-ro',
  display_name: 'Scion Ops RO',
  granted_scopes: ['read:jira-work'],
  mcp_key_present: false,
  mcp_read_key_present: false,
  status: { state: 'ok' },
  assigned_project_count: 0,
  assigned_projects: [],
  created: '2026-12-01T14:00:00Z',
  updated: '2026-12-01T14:00:00Z',
};

describe('scion-project-jira-card', () => {
  let element: ScionProjectJiraCard | null = null;

  beforeAll(async () => {
    await import('./project-jira-card.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
  });

  async function mountCard(
    handler: (url: string | URL | Request, init?: RequestInit) => Promise<Response>,
    opts?: { expectHidden?: boolean }
  ): Promise<ScionProjectJiraCard> {
    vi.stubGlobal('fetch', vi.fn(handler));
    const el = document.createElement('scion-project-jira-card') as ScionProjectJiraCard;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await el.updateComplete;
    if (opts?.expectHidden) {
      await vi.waitFor(() => {
        expect((el as unknown as { loading: boolean }).loading).toBe(false);
      });
    } else {
      await vi.waitFor(() => {
        expect(query(el, '[data-testid="project-settings-jira-card"]')).not.toBeNull();
      });
    }
    await el.updateComplete;
    return el;
  }

  it('stays hidden when site is not configured and user is not a hub admin', async () => {
    element = await mountCard(
      () =>
        jsonResponse({
          ...SAMPLE_UNLINKED,
          site_configured: false,
          cloud_id_resolved: false,
          can_assign: false,
        }),
      { expectHidden: true }
    );
    expect(query(element, '[data-testid="project-settings-jira-card"]')).toBeNull();
  });

  it('shows Admin → Integrations → Jira note when site is not configured and can_assign is true', async () => {
    element = await mountCard(() =>
      jsonResponse({
        ...SAMPLE_UNLINKED,
        site_configured: false,
        cloud_id_resolved: false,
        can_assign: true,
      })
    );
    const note = query(element, '[data-project-jira-site-unconfigured]');
    expect(note).not.toBeNull();
    expect(note!.querySelector('a')?.getAttribute('href')).toBe('/admin/integrations/jira');
  });

  it('renders unlinked message without inline assign for non-admin', async () => {
    element = await mountCard(() => jsonResponse(SAMPLE_UNLINKED));
    expect(query(element, '[data-project-jira-unlinked]')?.textContent).toContain(
      'Ask a hub admin to link this project to Jira'
    );
    expect(query(element, '[data-project-jira-assign-form]')).toBeNull();
  });

  it('renders inline assign for hub admin with disabled read_write and MCP warning, and calls PUT', async () => {
    const putCalls: Array<Record<string, unknown>> = [];
    element = await mountCard((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (path.endsWith('/api/v1/jira/service-accounts')) {
        return jsonResponse({ service_accounts: [SAMPLE_ASA_RO_NO_MCP], total: 1 });
      }
      if (init?.method === 'PUT' && path.endsWith('/api/v1/projects/proj-1/jira')) {
        putCalls.push(JSON.parse(init.body as string) as Record<string, unknown>);
        return jsonResponse({ ...SAMPLE_LINKED, access_level: 'read', mcp_available: false });
      }
      return jsonResponse({ ...SAMPLE_UNLINKED, can_assign: true });
    });

    await vi.waitFor(() => {
      expect(query(element!, 'sl-option[value="asa-ro"]')).not.toBeNull();
    });

    setSelectValue(element, 'sl-select[data-field="assign_service_account_id"]', 'asa-ro');
    await element.updateComplete;

    expect(query(element, 'sl-option[value="read_write"]')?.hasAttribute('disabled')).toBe(true);
    expect(query(element, '[data-project-jira-rw-disabled]')?.textContent).toContain(
      'write:jira-work'
    );
    expect(query(element, '[data-project-jira-mcp-warning]')?.textContent).toContain(
      'no read-only MCP API key'
    );

    const form = query(element, '[data-project-jira-assign-form]') as HTMLFormElement;
    form.dispatchEvent(new Event('submit', { cancelable: true }));

    await vi.waitFor(() => {
      expect(putCalls).toEqual([{ service_account_id: 'asa-ro', access_level: 'read' }]);
      expect(query(element!, '[data-project-jira-asa-name]')).not.toBeNull();
    });
  });

  it('renders assigned ASA details, shared-with trust boundary, bindings, and never renders credential fields or client_id (rev4-O5)', async () => {
    const seededWithClientId = {
      ...SAMPLE_LINKED,
      service_account: {
        ...SAMPLE_LINKED.service_account!,
        client_id: 'cid-xyz-never-render',
      },
    };
    element = await mountCard(() => jsonResponse(seededWithClientId));

    expect(query(element, '[data-project-jira-asa-name]')?.textContent?.trim()).toBe('eng-rw');
    expect(query(element, '[data-project-jira-asa-account]')?.textContent).toContain(
      'Scion Eng RW'
    );
    expect(query(element, '[data-project-jira-asa-account]')?.textContent).toContain(
      '712020:asa-rw'
    );
    expect(query(element, '[data-project-jira-access-level]')?.textContent?.trim()).toBe(
      'Read-write'
    );
    expect(query(element, '[data-project-jira-mcp]')?.textContent).toContain('Available');
    expect(query(element, '[data-project-jira-status-pill="ok"]')?.textContent?.trim()).toBe('OK');

    const sharedBox = query(element, '[data-project-jira-shared-with]');
    expect(sharedBox).not.toBeNull();
    expect(sharedBox!.textContent).toContain('Shared with:');
    expect(sharedBox!.textContent).toContain('project-x, project-y (+2 more)');
    expect(sharedBox!.textContent).toContain('share its Jira access reach');

    // No credential fields, password inputs, or seeded client_id rendered.
    expect(query(element, 'sl-input[type="password"]')).toBeNull();
    expect(shadowText(element)).not.toContain('cid-xyz-never-render');
  });

  it.each([
    ['binding_lost', 'ok', 'binding_lost', 'Binding lost'],
    ['site_mismatch', 'ok', 'site_mismatch', 'Site mismatch'],
    ['unverified', 'ok', 'unverified', 'Unverified'],
    ['ok', 'auth_failed', 'auth_failed', 'Auth failed'],
  ] as const)(
    'renders status pill and actionable message for link=%s asa=%s',
    async (linkState, asaState, expectedKey, expectedLabel) => {
      element = await mountCard(() =>
        jsonResponse({
          ...SAMPLE_LINKED,
          service_account: {
            ...SAMPLE_LINKED.service_account!,
            status: { state: asaState },
          },
          status: { state: linkState },
        })
      );

      expect(
        query(element, `[data-project-jira-status-pill="${expectedKey}"]`)?.textContent?.trim()
      ).toBe(expectedLabel);
      expect(
        query(element, '[data-project-jira-status-message]')?.textContent?.trim()
      ).toBeTruthy();
    }
  );

  it('calls POST .../jira/verify on Verify click', async () => {
    let verifyCalls = 0;
    element = await mountCard((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (init?.method === 'POST' && path.endsWith('/api/v1/projects/proj-1/jira/verify')) {
        verifyCalls += 1;
        return jsonResponse(SAMPLE_LINKED);
      }
      return jsonResponse(SAMPLE_LINKED);
    });

    (query(element, 'sl-button[data-action="verify-project-jira"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(verifyCalls).toBe(1);
      expect(query(element!, '[data-project-jira-notice]')?.textContent).toContain('verified');
    });
  });

  it('shows inline role guidance on jira_project_not_visible, binds on success, and unbinds via DELETE', async () => {
    const postBodies: Array<Record<string, unknown>> = [];
    const deletePaths: string[] = [];
    let attempt = 0;

    element = await mountCard((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (init?.method === 'POST' && path.endsWith('/api/v1/projects/proj-1/jira/bindings')) {
        attempt += 1;
        postBodies.push(JSON.parse(init.body as string) as Record<string, unknown>);
        if (attempt === 1) {
          return jsonResponse(
            {
              error: {
                code: 'jira_project_not_visible',
                message: 'Jira project SEC is not visible',
              },
            },
            422
          );
        }
        return jsonResponse({ binding: { jira_project_key: 'OPS' }, created: true }, 201);
      }
      if (init?.method === 'DELETE' && path.includes('/jira/bindings/')) {
        deletePaths.push(path);
        return emptyResponse(204);
      }
      return jsonResponse({
        ...SAMPLE_LINKED,
        status: {
          state: 'binding_lost',
          bindings: { '10001': 'jira_project_not_visible' },
        },
      });
    });

    // Per-binding error badge from status.bindings map is shown.
    expect(query(element, '[data-binding-error-badge="jira_project_not_visible"]')).not.toBeNull();

    // Attempt bind -> 422 jira_project_not_visible inline guidance.
    setInputValue(element, 'sl-input[data-field="jira_project_key"]', 'SEC');
    await element.updateComplete;
    const addForm = query(element, '[data-project-jira-add-binding-form]') as HTMLFormElement;
    addForm.dispatchEvent(new Event('submit', { cancelable: true }));

    await vi.waitFor(() => {
      const err = query(element!, '[data-project-jira-binding-error]');
      expect(err).not.toBeNull();
      expect(err!.textContent).toContain('Jira admin');
      expect(err!.textContent).toContain('Atlassian service account');
    });

    // Second attempt succeeds.
    setInputValue(element, 'sl-input[data-field="jira_project_key"]', 'OPS');
    await element.updateComplete;
    addForm.dispatchEvent(new Event('submit', { cancelable: true }));
    await vi.waitFor(() => {
      expect(postBodies).toEqual([{ jira_project_key: 'SEC' }, { jira_project_key: 'OPS' }]);
    });

    // Unbind calls DELETE .../bindings/{jira_project_id}.
    (query(element, 'sl-button[data-action="remove-jira-binding"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(deletePaths).toEqual(['/api/v1/projects/proj-1/jira/bindings/10001']);
    });
  });

  it('renders read-only without verify, add-binding, remove-binding, or assign controls when can_bind and can_assign are false', async () => {
    element = await mountCard(() =>
      jsonResponse({
        ...SAMPLE_LINKED,
        can_bind: false,
        can_assign: false,
      })
    );

    expect(query(element, 'sl-button[data-action="verify-project-jira"]')).toBeNull();
    expect(query(element, '[data-project-jira-add-binding-form]')).toBeNull();
    expect(query(element, 'sl-button[data-action="remove-jira-binding"]')).toBeNull();
    expect(query(element, '[data-project-jira-assign-form]')).toBeNull();
  });

  it('renders per-binding previous-site badge and guidance when binding.site_mismatch is true', async () => {
    element = await mountCard(() =>
      jsonResponse({
        ...SAMPLE_LINKED,
        status: { state: 'site_mismatch', checked_at: '2026-12-01T15:00:00Z', bindings: {} },
        effective_ready: false,
        bindings: [
          {
            id: 'bind-old',
            cloud_id: 'cloud-old',
            jira_project_id: '10001',
            jira_project_key: 'ENG',
            verified_at: '2026-12-01T12:00:00Z',
            site_mismatch: true,
          },
        ],
      })
    );

    expect(query(element, '[data-binding-previous-site]')?.textContent?.trim()).toBe(
      'Previous site'
    );
    expect(query(element, '[data-binding-error-badge="site_mismatch"]')).not.toBeNull();
    expect(query(element, '[data-binding-previous-site-guidance]')?.textContent).toContain(
      'This binding was verified on a previous Jira site. Re-add the key to re-verify it on the current site, or remove it.'
    );
    expect(query(element, '[data-project-jira-status-message]')?.textContent).toContain('Re-add');
  });

  it('distinguishes 201 created, 200 updated (re-verified), and 200 duplicate bind responses, and handles 409 site_changed', async () => {
    let call = 0;
    element = await mountCard((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (init?.method === 'POST' && path.endsWith('/api/v1/projects/proj-1/jira/bindings')) {
        call += 1;
        if (call === 1) {
          return jsonResponse(
            { binding: { jira_project_key: 'OPS' }, created: true, updated: false },
            201
          );
        }
        if (call === 2) {
          return jsonResponse(
            { binding: { jira_project_key: 'ENG' }, created: false, updated: true },
            200
          );
        }
        if (call === 3) {
          return jsonResponse(
            { binding: { jira_project_key: 'ENG' }, created: false, updated: false },
            200
          );
        }
        return jsonResponse(
          { error: { code: 'site_changed', message: 'site changed mid-proof' } },
          409
        );
      }
      return jsonResponse(SAMPLE_LINKED);
    });

    const addForm = query(element, '[data-project-jira-add-binding-form]') as HTMLFormElement;

    // 1. 201 Created
    setInputValue(element, 'sl-input[data-field="jira_project_key"]', 'OPS');
    await element.updateComplete;
    addForm.dispatchEvent(new Event('submit', { cancelable: true }));
    await vi.waitFor(() => {
      expect(query(element!, '[data-project-jira-notice]')?.textContent?.trim()).toBe(
        'Bound Jira project OPS.'
      );
    });

    // 2. 200 Updated (old-site binding re-verified in place)
    setInputValue(element, 'sl-input[data-field="jira_project_key"]', 'ENG');
    await element.updateComplete;
    addForm.dispatchEvent(new Event('submit', { cancelable: true }));
    await vi.waitFor(() => {
      expect(query(element!, '[data-project-jira-notice]')?.textContent?.trim()).toBe(
        'Re-verified Jira project ENG on the current site.'
      );
    });

    // 3. 200 Duplicate (already bound)
    setInputValue(element, 'sl-input[data-field="jira_project_key"]', 'ENG');
    await element.updateComplete;
    addForm.dispatchEvent(new Event('submit', { cancelable: true }));
    await vi.waitFor(() => {
      expect(query(element!, '[data-project-jira-notice]')?.textContent?.trim()).toBe(
        'Jira project ENG is already bound.'
      );
    });

    // 4. 409 site_changed
    setInputValue(element, 'sl-input[data-field="jira_project_key"]', 'ENG');
    await element.updateComplete;
    addForm.dispatchEvent(new Event('submit', { cancelable: true }));
    await vi.waitFor(() => {
      expect(query(element!, '[data-project-jira-binding-error]')?.textContent?.trim()).toBe(
        'The Jira site changed while verifying; try again.'
      );
    });
  });

  it('maps 422 asa_not_found to an inline error in the inline assign form', async () => {
    element = await mountCard((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (path.endsWith('/api/v1/jira/service-accounts')) {
        return jsonResponse({ service_accounts: [SAMPLE_ASA_RO_NO_MCP], total: 1 });
      }
      if (init?.method === 'PUT' && path.endsWith('/api/v1/projects/proj-1/jira')) {
        return jsonResponse(
          { error: { code: 'asa_not_found', message: 'service account not found' } },
          422
        );
      }
      return jsonResponse({ ...SAMPLE_UNLINKED, can_assign: true });
    });

    await vi.waitFor(() => {
      expect(query(element!, 'sl-option[value="asa-ro"]')).not.toBeNull();
    });

    setSelectValue(element, 'sl-select[data-field="assign_service_account_id"]', 'asa-ro');
    await element.updateComplete;

    const form = query(element, '[data-project-jira-assign-form]') as HTMLFormElement;
    form.dispatchEvent(new Event('submit', { cancelable: true }));

    await vi.waitFor(() => {
      const err = query(element!, '[data-project-jira-assign-error]');
      expect(err).not.toBeNull();
      expect(err!.textContent).toContain('Atlassian service account no longer exists');
    });
  });

  it('renders per-binding reproof_required, proof_failed with last_error_code, no_bindings, and mixed-binding OK message', async () => {
    element = await mountCard(() =>
      jsonResponse({
        ...SAMPLE_LINKED,
        status: { state: 'ok', checked_at: '2026-12-02T10:00:00Z' },
        bindings: [
          {
            id: 'bind-ok',
            cloud_id: 'cloud-1',
            jira_project_id: '10001',
            jira_project_key: 'ENG',
            state: 'ok',
            verified_at: '2026-12-02T10:00:00Z',
          },
          {
            id: 'bind-reproof',
            cloud_id: 'cloud-1',
            jira_project_id: '10002',
            jira_project_key: 'OPS',
            state: 'reproof_required',
          },
          {
            id: 'bind-fail',
            cloud_id: 'cloud-1',
            jira_project_id: '10003',
            jira_project_key: 'SEC',
            state: 'proof_failed',
            last_error_code: 'jira_project_not_visible',
          },
        ],
      })
    );

    expect(query(element, '[data-project-jira-status-pill="ok"]')).not.toBeNull();
    expect(query(element, '[data-project-jira-status-message]')?.textContent).toContain(
      '1 of 3 bindings verified on the current site.'
    );
    expect(query(element, '[data-binding-reproof-required]')?.textContent?.trim()).toBe(
      'Re-proof required'
    );
    expect(query(element, '[data-binding-reproof-required-guidance]')?.textContent).toContain(
      'Not yet verified with the currently assigned Atlassian service account — click Verify (or re-add the key).'
    );
    expect(query(element, '[data-binding-error-badge="jira_project_not_visible"]')).not.toBeNull();
  });

  it('renders no_bindings link pill when linked with zero bindings', async () => {
    element = await mountCard(() =>
      jsonResponse({
        ...SAMPLE_LINKED,
        status: { state: 'no_bindings', checked_at: '2026-12-02T10:00:00Z' },
        bindings: [],
      })
    );
    expect(
      query(element, '[data-project-jira-status-pill="no_bindings"]')?.textContent?.trim()
    ).toBe('No bindings');
  });

  it('loads GET .../jira exactly once on mount (rev4-N2)', async () => {
    const getPaths: string[] = [];
    element = await mountCard((url) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      getPaths.push(path);
      return jsonResponse(SAMPLE_LINKED);
    });
    expect(getPaths).toEqual(['/api/v1/projects/proj-1/jira']);
  });

  it('URL-escapes projectId containing / and % in GET, verify, bind, and unbind requests (rev4-O5)', async () => {
    const requested: Array<{ method: string; path: string }> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        const method = init?.method ?? 'GET';
        requested.push({ method, path });
        if (method === 'POST' && path.endsWith('/bindings')) {
          return jsonResponse(
            { binding: { jira_project_key: 'OPS' }, created: true, updated: false },
            201
          );
        }
        if (method === 'DELETE') {
          return emptyResponse(204);
        }
        return jsonResponse(SAMPLE_LINKED);
      })
    );

    const el = document.createElement('scion-project-jira-card') as ScionProjectJiraCard;
    el.projectId = 'org/proj%20name';
    document.body.appendChild(el);
    element = el;
    await vi.waitFor(() => {
      expect(query(el, '[data-testid="project-settings-jira-card"]')).not.toBeNull();
    });

    const encoded = 'org%2Fproj%2520name';
    (query(el, 'sl-button[data-action="verify-project-jira"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(requested.some((r) => r.method === 'POST' && r.path.endsWith('/verify'))).toBe(true);
    });

    setInputValue(el, 'sl-input[data-field="jira_project_key"]', 'OPS');
    await el.updateComplete;
    (query(el, '[data-project-jira-add-binding-form]') as HTMLFormElement).dispatchEvent(
      new Event('submit', { cancelable: true })
    );
    await vi.waitFor(() => {
      expect(requested.some((r) => r.method === 'POST' && r.path.endsWith('/bindings'))).toBe(true);
    });

    (query(el, 'sl-button[data-action="remove-jira-binding"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(requested.some((r) => r.method === 'DELETE')).toBe(true);
    });

    expect(requested.every((r) => r.path.includes(`/api/v1/projects/${encoded}/jira`))).toBe(true);
  });

  it('shows inline conflict guidance on 409 previous_site_binding_conflict', async () => {
    element = await mountCard((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (init?.method === 'POST' && path.endsWith('/api/v1/projects/proj-1/jira/bindings')) {
        return jsonResponse(
          {
            error: {
              code: 'previous_site_binding_conflict',
              message: 'conflicts with previous-site binding ABC',
              details: {
                jira_project_key: 'ABC',
                cloud_id: 'cloud-old',
              },
            },
          },
          409
        );
      }
      return jsonResponse(SAMPLE_LINKED);
    });

    setInputValue(element, 'sl-input[data-field="jira_project_key"]', 'XYZ');
    await element.updateComplete;
    (query(element, '[data-project-jira-add-binding-form]') as HTMLFormElement).dispatchEvent(
      new Event('submit', { cancelable: true })
    );

    await vi.waitFor(() => {
      expect(query(element!, '[data-project-jira-binding-error]')?.textContent?.trim()).toBe(
        'Jira project XYZ has the same project ID as ABC, which was bound on the previous Jira site. Remove ABC first, then add XYZ.'
      );
    });
  });
});
