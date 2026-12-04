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
import { clearAdminStatus } from '../../client/admin-status.js';
import type { ScionAdminJiraLinks } from './admin-jira-links.js';
import type { JiraAdminLinkItem, JiraServiceAccount } from './admin-jira-types.js';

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

function queryAll(el: HTMLElement, selector: string): Element[] {
  return Array.from(el.shadowRoot?.querySelectorAll(selector) ?? []);
}

function setSelectValue(el: HTMLElement, selector: string, value: string): void {
  const sel = query(el, selector) as (HTMLElement & { value: string }) | null;
  expect(sel).not.toBeNull();
  sel!.value = value;
  sel!.dispatchEvent(new Event('sl-change'));
}

const SAMPLE_LINK_OK: JiraAdminLinkItem = {
  project_id: 'proj-alpha',
  project_name: 'Alpha Project',
  project_slug: 'alpha-project',
  service_account_id: 'asa-rw',
  service_account_name: 'eng-rw',
  service_account_display_name: 'Scion Eng RW',
  service_account_account_id: '712020:asa-rw',
  service_account_state: 'ok',
  access_level: 'read_write',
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
  created: '2026-12-01T14:00:00Z',
  updated: '2026-12-01T15:00:00Z',
};

const SAMPLE_LINK_LOST: JiraAdminLinkItem = {
  project_id: 'proj-beta',
  project_name: 'Beta Project',
  project_slug: 'beta-project',
  service_account_id: 'asa-ro',
  service_account_name: 'ops-ro',
  service_account_display_name: 'Scion Ops RO',
  service_account_account_id: '712020:asa-ro',
  service_account_state: 'ok',
  access_level: 'read',
  triggers_enabled: false,
  status: {
    state: 'binding_lost',
    checked_at: '2026-12-01T15:05:00Z',
    bindings: { '10002': 'jira_project_not_visible' },
  },
  effective_ready: false,
  bindings: [
    {
      id: 'bind-2',
      cloud_id: 'cloud-1',
      jira_project_id: '10002',
      jira_project_key: 'SEC',
      error_code: 'jira_project_not_visible',
    },
  ],
  created: '2026-12-01T14:00:00Z',
  updated: '2026-12-01T15:05:00Z',
};

const SAMPLE_ASA_RW: JiraServiceAccount = {
  id: 'asa-rw',
  name: 'eng-rw',
  client_id: 'client-rw',
  account_id: '712020:asa-rw',
  display_name: 'Scion Eng RW',
  granted_scopes: ['read:jira-work', 'write:jira-work'],
  mcp_key_present: true,
  mcp_read_key_present: false,
  status: { state: 'ok', checked_at: '2026-12-01T15:00:00Z', mcp_ok: true },
  assigned_project_count: 1,
  assigned_projects: ['Alpha Project'],
  created: '2026-12-01T14:00:00Z',
  updated: '2026-12-01T15:00:00Z',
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
  status: { state: 'ok', checked_at: '2026-12-01T15:00:00Z' },
  assigned_project_count: 1,
  assigned_projects: ['Beta Project'],
  created: '2026-12-01T14:00:00Z',
  updated: '2026-12-01T15:00:00Z',
};

describe('scion-admin-jira-links', () => {
  let element: ScionAdminJiraLinks | null = null;

  beforeAll(async () => {
    await import('./admin-jira-links.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    clearAdminStatus();
    vi.restoreAllMocks();
  });

  async function mountSection(
    handler: (url: string | URL | Request, init?: RequestInit) => Promise<Response>,
    opts?: {
      adminStatus?: { isAdmin: boolean; isSuperAdmin: boolean; permissions: string[] } | null;
    }
  ): Promise<ScionAdminJiraLinks> {
    vi.stubGlobal('fetch', vi.fn(handler));
    const el = document.createElement('scion-admin-jira-links') as ScionAdminJiraLinks;
    if (opts?.adminStatus !== undefined) {
      el.adminStatus = opts.adminStatus;
    }
    document.body.appendChild(el);
    await el.updateComplete;
    await vi.waitFor(() => {
      expect(
        query(el, '[data-jira-links-table]') ||
          query(el, '[data-jira-links-empty]') ||
          query(el, '[data-jira-links-error]')
      ).not.toBeNull();
    });
    await el.updateComplete;
    return el;
  }

  it('renders linked projects table with project, ASA, access level, bindings, status pill, and last checked', async () => {
    element = await mountSection(() =>
      jsonResponse({ links: [SAMPLE_LINK_OK, SAMPLE_LINK_LOST], total: 2 })
    );

    const rows = queryAll(element, 'tbody tr[data-link-row]');
    expect(rows).toHaveLength(2);

    const row1 = rows[0]!;
    expect(row1.querySelector('[data-link-project-name]')?.textContent?.trim()).toBe(
      'Alpha Project'
    );
    expect(row1.querySelector('[data-link-asa-name]')?.textContent?.trim()).toBe('eng-rw');
    expect(row1.querySelector('[data-link-access-level]')?.textContent?.trim()).toBe('Read-write');
    expect(row1.querySelector('[data-binding-key="ENG"]')).not.toBeNull();
    expect(row1.querySelector('[data-link-status-pill="ok"]')?.textContent?.trim()).toBe('OK');
    expect(row1.querySelector('[data-link-checked]')?.textContent?.trim()).not.toBe('Never');

    const row2 = rows[1]!;
    expect(row2.querySelector('[data-link-access-level]')?.textContent?.trim()).toBe('Read');
    expect(row2.querySelector('[data-binding-error="jira_project_not_visible"]')).not.toBeNull();
    expect(row2.querySelector('[data-link-status-pill="binding_lost"]')?.textContent?.trim()).toBe(
      'Binding lost'
    );
  });

  it('renders read-only without add/edit/unlink actions when adminStatus lacks hub.jira.update', async () => {
    element = await mountSection(() => jsonResponse({ links: [SAMPLE_LINK_OK], total: 1 }), {
      adminStatus: {
        isAdmin: true,
        isSuperAdmin: false,
        permissions: ['hub.integrations.read', 'hub.jira.read'],
      },
    });

    expect(query(element, '[data-jira-links-readonly]')).not.toBeNull();
    expect(query(element, 'sl-button[data-action="open-add-jira-link"]')).toBeNull();
    expect(query(element, 'sl-button[data-action="edit-jira-link"]')).toBeNull();
    expect(query(element, 'sl-button[data-action="unlink-jira-link"]')).toBeNull();
  });

  it('disables read_write when selected ASA lacks write:jira-work and warns when read lacks mcp_read_key_present', async () => {
    const putCalls: Array<{ path: string; body: Record<string, unknown> }> = [];
    element = await mountSection((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (path.endsWith('/api/v1/jira/links')) {
        return jsonResponse({ links: [SAMPLE_LINK_OK], total: 1 });
      }
      if (path.endsWith('/api/v1/jira/service-accounts')) {
        return jsonResponse({
          service_accounts: [SAMPLE_ASA_RW, SAMPLE_ASA_RO_NO_MCP],
          total: 2,
        });
      }
      if (path.endsWith('/api/v1/projects')) {
        return jsonResponse({
          projects: [
            { id: 'proj-alpha', name: 'Alpha Project' },
            { id: 'proj-gamma', name: 'Gamma Project' },
          ],
        });
      }
      if (path.endsWith('/api/v1/projects/proj-gamma/jira') && init?.method === 'PUT') {
        putCalls.push({ path, body: JSON.parse(init.body as string) as Record<string, unknown> });
        return jsonResponse({
          site_configured: true,
          cloud_id_resolved: true,
          linked: true,
          status: { state: 'unverified' },
          bindings: [],
          shared_with: [],
          shared_with_hidden_count: 0,
          can_bind: true,
          can_assign: true,
        });
      }
      return jsonResponse({});
    });

    (query(element, 'sl-button[data-action="open-add-jira-link"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(query(element!, 'sl-select[data-field="project_id"]')).not.toBeNull();
      expect(query(element!, 'sl-option[value="proj-gamma"]')).not.toBeNull();
    });
    // Already-linked project is filtered out of the add dropdown.
    expect(query(element, 'sl-option[value="proj-alpha"]')).toBeNull();

    setSelectValue(element, 'sl-select[data-field="project_id"]', 'proj-gamma');
    setSelectValue(element, 'sl-select[data-field="service_account_id"]', 'asa-ro');
    await element.updateComplete;

    // read_write option is disabled with explanation.
    const rwOption = query(element, 'sl-option[value="read_write"]');
    expect(rwOption?.hasAttribute('disabled')).toBe(true);
    expect(query(element, '[data-jira-link-rw-disabled]')?.textContent).toContain(
      'write:jira-work'
    );

    // read access level + mcp_read_key_present=false triggers MCP warning.
    expect(query(element, '[data-jira-link-mcp-warning]')?.textContent).toContain(
      'no read-only MCP API key'
    );

    (query(element, 'sl-button[data-action="submit-jira-link-form"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(putCalls).toHaveLength(1);
    });
    expect(putCalls[0]).toEqual({
      path: '/api/v1/projects/proj-gamma/jira',
      body: { service_account_id: 'asa-ro', access_level: 'read' },
    });
  });

  it('sends updated OCC timestamp on edit and surfaces re-proof binding_lost warning after ASA change', async () => {
    const putCalls: Array<Record<string, unknown>> = [];
    element = await mountSection((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (path.endsWith('/api/v1/jira/links')) {
        return jsonResponse({ links: [SAMPLE_LINK_OK], total: 1 });
      }
      if (path.endsWith('/api/v1/jira/service-accounts')) {
        return jsonResponse({
          service_accounts: [SAMPLE_ASA_RW, SAMPLE_ASA_RO_NO_MCP],
          total: 2,
        });
      }
      if (path.endsWith('/api/v1/projects/proj-alpha/jira') && init?.method === 'PUT') {
        putCalls.push(JSON.parse(init.body as string) as Record<string, unknown>);
        return jsonResponse({
          site_configured: true,
          cloud_id_resolved: true,
          linked: true,
          access_level: 'read',
          mcp_available: false,
          triggers_enabled: false,
          status: {
            state: 'binding_lost',
            checked_at: '2026-12-01T16:00:00Z',
            bindings: { '10001': 'jira_project_not_visible' },
          },
          effective_ready: false,
          bindings: [
            {
              id: 'bind-1',
              cloud_id: 'cloud-1',
              jira_project_id: '10001',
              jira_project_key: 'ENG',
              error_code: 'jira_project_not_visible',
            },
          ],
          shared_with: [],
          shared_with_hidden_count: 0,
          can_bind: true,
          can_assign: true,
        });
      }
      return jsonResponse({});
    });

    (query(element, 'sl-button[data-action="edit-jira-link"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(query(element!, 'sl-select[data-field="service_account_id"]')).not.toBeNull();
      expect(query(element!, 'sl-option[value="asa-ro"]')).not.toBeNull();
    });

    // Switch from asa-rw (read_write) to asa-ro (lacks write:jira-work) — auto-falls back to read.
    setSelectValue(element, 'sl-select[data-field="service_account_id"]', 'asa-ro');
    await element.updateComplete;

    (query(element, 'sl-button[data-action="submit-jira-link-form"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(putCalls).toHaveLength(1);
      expect(query(element!, '[data-jira-links-notice]')?.textContent).toContain('ENG');
    });
    expect(putCalls[0]).toEqual({
      service_account_id: 'asa-ro',
      access_level: 'read',
      updated: SAMPLE_LINK_OK.updated,
    });
    expect(query(element, '[data-jira-links-notice]')?.className).toContain('warning');
  });

  it('confirms unlink and sends DELETE /api/v1/projects/{id}/jira', async () => {
    const deleteCalls: string[] = [];
    let unlinked = false;
    element = await mountSection((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (init?.method === 'DELETE' && path.endsWith('/api/v1/projects/proj-alpha/jira')) {
        deleteCalls.push(path);
        unlinked = true;
        return emptyResponse(204);
      }
      return jsonResponse({ links: unlinked ? [] : [SAMPLE_LINK_OK], total: unlinked ? 0 : 1 });
    });

    (query(element, 'sl-button[data-action="unlink-jira-link"]') as HTMLElement).click();
    await element.updateComplete;
    expect(query(element, 'sl-dialog[data-dialog="jira-link-unlink"]')).not.toBeNull();
    expect(deleteCalls).toHaveLength(0);

    (query(element, 'sl-button[data-action="confirm-jira-link-unlink"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(deleteCalls).toEqual(['/api/v1/projects/proj-alpha/jira']);
      expect(query(element!, '[data-jira-links-empty]')).not.toBeNull();
    });
  });

  it('renders per-binding previous-site badge and guidance when binding.site_mismatch is true', async () => {
    const linkWithPrevSite: JiraAdminLinkItem = {
      ...SAMPLE_LINK_OK,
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
    };
    element = await mountSection(() => jsonResponse({ links: [linkWithPrevSite], total: 1 }));

    const row = query(element, 'tr[data-link-row="proj-alpha"]')!;
    expect(row.querySelector('[data-binding-previous-site]')?.textContent?.trim()).toBe(
      'Previous site'
    );
    expect(row.querySelector('[data-binding-error="site_mismatch"]')).not.toBeNull();
    expect(row.querySelector('[data-link-previous-site-guidance]')?.textContent).toContain(
      'This binding was verified on a previous Jira site. Re-add the key to re-verify it on the current site, or remove it.'
    );
    expect(row.querySelector('[data-link-status-pill="site_mismatch"]')).not.toBeNull();
    expect(row.querySelector('[data-link-status]')?.textContent).toContain('Re-add');
  });

  it('maps 422 asa_not_found to an inline error in the assign dialog', async () => {
    element = await mountSection((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (path.endsWith('/api/v1/jira/links')) {
        return jsonResponse({ links: [], total: 0 });
      }
      if (path.endsWith('/api/v1/jira/service-accounts')) {
        return jsonResponse({ service_accounts: [SAMPLE_ASA_RW], total: 1 });
      }
      if (path.endsWith('/api/v1/projects')) {
        return jsonResponse({ projects: [{ id: 'proj-gamma', name: 'Gamma Project' }] });
      }
      if (path.endsWith('/api/v1/projects/proj-gamma/jira') && init?.method === 'PUT') {
        return jsonResponse(
          { error: { code: 'asa_not_found', message: 'service account not found' } },
          422
        );
      }
      return jsonResponse({});
    });

    (query(element, 'sl-button[data-action="open-add-jira-link"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(query(element!, 'sl-option[value="proj-gamma"]')).not.toBeNull();
      expect(query(element!, 'sl-option[value="asa-rw"]')).not.toBeNull();
    });

    setSelectValue(element, 'sl-select[data-field="project_id"]', 'proj-gamma');
    setSelectValue(element, 'sl-select[data-field="service_account_id"]', 'asa-rw');
    await element.updateComplete;

    (query(element, 'sl-button[data-action="submit-jira-link-form"]') as HTMLElement).click();
    await vi.waitFor(() => {
      const err = query(element!, '[data-jira-link-form-error]');
      expect(err).not.toBeNull();
      expect(err!.textContent).toContain('Atlassian service account no longer exists');
    });
  });

  it('renders per-binding reproof_required, no_bindings link state, and accurate mixed-binding OK pill text', async () => {
    const mixedLink: JiraAdminLinkItem = {
      ...SAMPLE_LINK_OK,
      status: { state: 'ok', checked_at: '2026-12-02T10:00:00Z', bindings: {} },
      effective_ready: true,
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
      ],
    };
    const noBindingsLink: JiraAdminLinkItem = {
      ...SAMPLE_LINK_LOST,
      project_id: 'proj-empty',
      project_name: 'Empty Project',
      status: { state: 'no_bindings', checked_at: '2026-12-02T10:00:00Z', bindings: {} },
      effective_ready: true,
      bindings: [],
    };
    element = await mountSection(() =>
      jsonResponse({ links: [mixedLink, noBindingsLink], total: 2 })
    );

    const row1 = query(element, 'tr[data-link-row="proj-alpha"]')!;
    expect(row1.querySelector('[data-binding-reproof-required]')?.textContent?.trim()).toBe(
      'Re-proof required'
    );
    expect(row1.querySelector('[data-link-reproof-required-guidance]')?.textContent).toContain(
      'Not yet verified with the currently assigned Atlassian service account — click Verify (or re-add the key).'
    );
    expect(row1.querySelector('[data-link-status]')?.textContent).toContain(
      '1 of 2 bindings verified on the current site.'
    );
    expect(row1.querySelector('[data-link-status]')?.textContent).not.toContain(
      'all bound Jira projects are reachable'
    );

    const row2 = query(element, 'tr[data-link-row="proj-empty"]')!;
    expect(row2.querySelector('[data-link-status-pill="no_bindings"]')?.textContent?.trim()).toBe(
      'No bindings'
    );
  });

  it('does not label site_mismatch or unverified reproof_required bindings as role failures after admin edit (rev4-O4)', async () => {
    element = await mountSection((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (path.endsWith('/api/v1/jira/links')) {
        return jsonResponse({ links: [SAMPLE_LINK_OK], total: 1 });
      }
      if (path.endsWith('/api/v1/jira/service-accounts')) {
        return jsonResponse({
          service_accounts: [SAMPLE_ASA_RW, SAMPLE_ASA_RO_NO_MCP],
          total: 2,
        });
      }
      if (path.endsWith('/api/v1/projects/proj-alpha/jira') && init?.method === 'PUT') {
        return jsonResponse({
          site_configured: true,
          cloud_id_resolved: true,
          linked: true,
          access_level: 'read',
          mcp_available: false,
          triggers_enabled: false,
          status: { state: 'site_mismatch', checked_at: '2026-12-02T10:00:00Z' },
          effective_ready: false,
          bindings: [
            {
              id: 'bind-old',
              cloud_id: 'cloud-old',
              jira_project_id: '10001',
              jira_project_key: 'OLD',
              state: 'site_mismatch',
              site_mismatch: true,
            },
            {
              id: 'bind-pend',
              cloud_id: 'cloud-1',
              jira_project_id: '10002',
              jira_project_key: 'PEND',
              state: 'reproof_required',
            },
          ],
          shared_with: [],
          shared_with_hidden_count: 0,
          can_bind: true,
          can_assign: true,
        });
      }
      return jsonResponse({});
    });

    (query(element, 'sl-button[data-action="edit-jira-link"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(query(element!, 'sl-option[value="asa-ro"]')).not.toBeNull();
    });
    setSelectValue(element, 'sl-select[data-field="service_account_id"]', 'asa-ro');
    await element.updateComplete;

    (query(element, 'sl-button[data-action="submit-jira-link-form"]') as HTMLElement).click();
    await vi.waitFor(() => {
      const notice = query(element!, '[data-jira-links-notice]');
      expect(notice).not.toBeNull();
      expect(notice!.textContent).toContain('OLD');
      expect(notice!.textContent).toContain('re-add the keys on the current site');
      expect(notice!.textContent).toContain('PEND');
      expect(notice!.textContent).toContain('click Verify or re-add the keys');
      expect(notice!.textContent).not.toContain('re-proving failed');
      expect(notice!.textContent).not.toContain(
        'grant the assigned Atlassian service account a role'
      );
    });
  });
});
