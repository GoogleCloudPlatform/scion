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
import type { ScionAdminJiraServiceAccounts } from './admin-jira-service-accounts.js';
import { formatJiraAsaErrorCode, formatJiraMcpErrorHint } from './admin-jira-service-accounts.js';
import type { JiraServiceAccount } from './admin-jira-types.js';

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

function shadowText(el: HTMLElement): string {
  return el.shadowRoot?.textContent ?? '';
}

function setInputValue(el: HTMLElement, selector: string, value: string): void {
  const input = query(el, selector) as (HTMLElement & { value: string }) | null;
  expect(input).not.toBeNull();
  input!.value = value;
  input!.dispatchEvent(new Event('sl-input'));
}

function setCheckbox(el: HTMLElement, selector: string, checked: boolean): void {
  const box = query(el, selector) as (HTMLElement & { checked: boolean }) | null;
  expect(box).not.toBeNull();
  box!.checked = checked;
  box!.dispatchEvent(new Event('sl-change'));
}

const SAMPLE_ASA_OK: JiraServiceAccount = {
  id: '11111111-2222-3333-4444-555555555555',
  name: 'eng-agents',
  client_id: 'oauth-client-eng',
  account_id: '712020:asa-eng-1',
  display_name: 'Scion Eng ASA',
  granted_scopes: ['read:jira-work', 'write:jira-work', 'read:jira-user'],
  mcp_key_present: true,
  mcp_read_key_present: false,
  mcp_key_set_at: '2026-11-30T14:00:00Z',
  mcp_read_key_set_at: null,
  status: {
    state: 'ok',
    checked_at: '2026-11-30T14:00:00Z',
    mcp_ok: true,
  },
  assigned_project_count: 0,
  assigned_projects: [],
  created: '2026-11-30T14:00:00Z',
  updated: '2026-11-30T14:00:00Z',
};

const SAMPLE_ASA_MCP_FAIL: JiraServiceAccount = {
  id: '22222222-3333-4444-5555-666666666666',
  name: 'ops-agents',
  client_id: 'oauth-client-ops',
  account_id: '712020:asa-ops-2',
  display_name: 'Scion Ops ASA',
  granted_scopes: ['read:jira-work'],
  mcp_key_present: true,
  mcp_read_key_present: true,
  mcp_key_set_at: '2026-11-29T10:00:00Z',
  mcp_read_key_set_at: '2026-11-30T10:00:00Z',
  status: {
    state: 'ok',
    checked_at: '2026-11-30T15:00:00Z',
    mcp_ok: false,
    mcp_read_ok: true,
    mcp_error_code: 'mcp_api_token_auth_disabled',
  },
  assigned_project_count: 0,
  assigned_projects: [],
  created: '2026-11-29T10:00:00Z',
  updated: '2026-11-30T15:00:00Z',
};

const SAMPLE_ASA_AUTH_FAILED: JiraServiceAccount = {
  id: '33333333-4444-5555-6666-777777777777',
  name: 'broken-agents',
  client_id: 'oauth-client-broken',
  account_id: '712020:asa-broken-3',
  display_name: 'Broken ASA',
  granted_scopes: [],
  mcp_key_present: false,
  mcp_read_key_present: false,
  status: {
    state: 'auth_failed',
    checked_at: '2026-11-30T15:30:00Z',
    last_error_code: 'asa_auth_failed',
  },
  assigned_project_count: 0,
  assigned_projects: [],
  created: '2026-11-28T10:00:00Z',
  updated: '2026-11-30T15:30:00Z',
};

describe('scion-admin-jira-service-accounts', () => {
  let element: ScionAdminJiraServiceAccounts | null = null;

  beforeAll(async () => {
    await import('./admin-jira-service-accounts.js');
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
  ): Promise<ScionAdminJiraServiceAccounts> {
    vi.stubGlobal('fetch', vi.fn(handler));
    const el = document.createElement(
      'scion-admin-jira-service-accounts'
    ) as ScionAdminJiraServiceAccounts;
    if (opts?.adminStatus !== undefined) {
      el.adminStatus = opts.adminStatus;
    }
    document.body.appendChild(el);
    await el.updateComplete;
    await vi.waitFor(() => {
      expect(query(el, '.loading-state')).toBeNull();
    });
    await el.updateComplete;
    return el;
  }

  it('renders empty state when pool has no Atlassian service accounts', async () => {
    element = await mountSection(() => jsonResponse({ service_accounts: [], total: 0 }));

    expect(query(element, '[data-jira-asa-empty]')?.textContent).toContain(
      'No Atlassian service accounts registered'
    );
    expect(query(element, '[data-jira-asa-count]')?.textContent?.trim()).toBe('0');
    expect(query(element, '[data-jira-asa-table]')).toBeNull();
  });

  it('renders table columns, scopes, MCP keys with age, status pills, and mcp_ok hint', async () => {
    element = await mountSection(() =>
      jsonResponse({
        service_accounts: [SAMPLE_ASA_OK, SAMPLE_ASA_MCP_FAIL, SAMPLE_ASA_AUTH_FAILED],
        total: 3,
      })
    );

    const rows = queryAll(element, 'tr[data-asa-row]');
    expect(rows).toHaveLength(3);

    // Row 1: healthy with RW MCP key
    const row1 = rows[0]!;
    expect(row1.querySelector('[data-asa-name]')?.textContent?.trim()).toBe('eng-agents');
    expect(row1.querySelector('[data-asa-display-name]')?.textContent?.trim()).toBe(
      'Scion Eng ASA'
    );
    expect(row1.querySelector('[data-asa-account-id]')?.textContent?.trim()).toBe(
      '712020:asa-eng-1'
    );
    expect(row1.querySelector('[data-asa-scopes]')?.textContent).toContain('read:jira-work');
    expect(row1.querySelector('[data-asa-scopes]')?.textContent).toContain('write:jira-work');
    expect(row1.querySelector('[data-asa-mcp-keys]')?.textContent).toContain('Read-write');
    expect(row1.querySelector('[data-asa-mcp-keys]')?.textContent).toContain('set ');
    expect(row1.querySelector('[data-asa-status-pill]')?.textContent?.trim()).toBe('OK');
    expect(row1.querySelector('[data-asa-mcp-badge]')?.textContent?.trim()).toBe('MCP OK');
    expect(row1.querySelector('[data-asa-assigned-count]')?.textContent?.trim()).toBe('0');

    // Row 2: mcp_ok=false with mcp_api_token_auth_disabled actionable hint
    const row2 = rows[1]!;
    expect(row2.querySelector('[data-asa-mcp-keys]')?.textContent).toContain('Read-write');
    expect(row2.querySelector('[data-asa-mcp-keys]')?.textContent).toContain('Read-only');
    expect(row2.querySelector('[data-asa-mcp-badge]')?.textContent?.trim()).toBe('MCP failed');
    expect(row2.querySelector('[data-asa-mcp-hint]')?.textContent).toContain(
      'Authentication via API token'
    );

    // Row 3: auth_failed with no MCP keys
    const row3 = rows[2]!;
    expect(row3.querySelector('[data-asa-mcp-keys]')?.textContent?.trim()).toBe('Not set');
    expect(row3.querySelector('[data-asa-status-pill]')?.textContent?.trim()).toBe('Auth failed');
    expect(row3.querySelector('[data-asa-status-error]')?.textContent).toContain(
      'Atlassian rejected the OAuth credentials'
    );
  });

  it('renders read-only without mutating buttons when adminStatus lacks hub.jira.update', async () => {
    element = await mountSection(
      () => jsonResponse({ service_accounts: [SAMPLE_ASA_OK], total: 1 }),
      {
        adminStatus: {
          isAdmin: true,
          isSuperAdmin: false,
          permissions: ['hub.integrations.read', 'hub.jira.read'],
        },
      }
    );

    expect(query(element, '[data-jira-asa-readonly]')).not.toBeNull();
    expect(query(element, 'sl-button[data-action="open-add-asa"]')).toBeNull();
    expect(query(element, 'sl-button[data-action="verify-asa"]')).toBeNull();
    expect(query(element, 'sl-button[data-action="edit-asa"]')).toBeNull();
    expect(query(element, 'sl-button[data-action="remove-asa"]')).toBeNull();
  });

  it('adds an Atlassian service account and clears secret state after submit and close', async () => {
    const posts: Array<Record<string, unknown>> = [];
    element = await mountSection((_url, init) => {
      if (init?.method === 'POST') {
        const body = JSON.parse(init.body as string) as Record<string, unknown>;
        posts.push(body);
        return jsonResponse(SAMPLE_ASA_OK, 201);
      }
      return jsonResponse({ service_accounts: [], total: 0 });
    });

    (query(element, 'sl-button[data-action="open-add-asa"]') as HTMLElement).click();
    await element.updateComplete;
    expect(query(element, 'sl-dialog[data-dialog="asa-form"]')).not.toBeNull();

    setInputValue(element, 'sl-input[data-field="name"]', 'eng-agents');
    setInputValue(element, 'sl-input[data-field="client_id"]', 'oauth-client-eng');
    setInputValue(element, 'sl-input[data-field="client_secret"]', 'super-secret-oauth');
    setInputValue(element, 'sl-input[data-field="mcp_api_key"]', 'super-secret-mcp-rw');
    await element.updateComplete;

    (query(element, 'sl-button[data-action="submit-asa-form"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(posts).toHaveLength(1);
      expect(query(element!, 'sl-dialog[data-dialog="asa-form"]')).toBeNull();
    });

    expect(posts[0]).toEqual({
      name: 'eng-agents',
      client_id: 'oauth-client-eng',
      client_secret: 'super-secret-oauth',
      mcp_api_key: 'super-secret-mcp-rw',
    });

    // Secrets must not persist in component state or DOM after submit.
    const internal = element as unknown as {
      formClientSecret: string;
      formMcpApiKey: string;
      formMcpReadApiKey: string;
    };
    expect(internal.formClientSecret).toBe('');
    expect(internal.formMcpApiKey).toBe('');
    expect(internal.formMcpReadApiKey).toBe('');
    expect(shadowText(element)).not.toContain('super-secret-oauth');
    expect(shadowText(element)).not.toContain('super-secret-mcp-rw');
    expect(queryAll(element, 'tr[data-asa-row]')).toHaveLength(1);
  });

  it('clears typed secrets from component state when Add dialog is cancelled', async () => {
    element = await mountSection(() => jsonResponse({ service_accounts: [], total: 0 }));

    (query(element, 'sl-button[data-action="open-add-asa"]') as HTMLElement).click();
    await element.updateComplete;

    setInputValue(element, 'sl-input[data-field="client_secret"]', 'ephemeral-client-secret');
    setInputValue(element, 'sl-input[data-field="mcp_api_key"]', 'ephemeral-mcp-key');
    setInputValue(element, 'sl-input[data-field="mcp_read_api_key"]', 'ephemeral-mcp-ro-key');
    await element.updateComplete;

    (query(element, 'sl-button[data-action="cancel-asa-form"]') as HTMLElement).click();
    await element.updateComplete;

    const internal = element as unknown as {
      formClientSecret: string;
      formMcpApiKey: string;
      formMcpReadApiKey: string;
    };
    expect(internal.formClientSecret).toBe('');
    expect(internal.formMcpApiKey).toBe('');
    expect(internal.formMcpReadApiKey).toBe('');
  });

  it('shows write-only secret status badges in Edit dialog, never prefills secrets, and sends partial PUT with clear flags', async () => {
    const puts: Array<{ url: string; body: Record<string, unknown> }> = [];
    element = await mountSection((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (init?.method === 'PUT') {
        const body = JSON.parse(init.body as string) as Record<string, unknown>;
        puts.push({ url: path, body });
        return jsonResponse({
          ...SAMPLE_ASA_OK,
          name: 'eng-agents-v2',
          mcp_key_present: false,
          mcp_key_set_at: null,
          mcp_read_key_present: true,
          mcp_read_key_set_at: '2026-11-30T16:00:00Z',
          updated: '2026-11-30T16:00:00Z',
        });
      }
      return jsonResponse({ service_accounts: [SAMPLE_ASA_OK], total: 1 });
    });

    (query(element, 'sl-button[data-action="edit-asa"]') as HTMLElement).click();
    await element.updateComplete;

    // Secret badges show "Set" / "Not set" and inputs are empty (never prefilled).
    expect(query(element, '[data-secret-state="client_secret"]')?.textContent?.trim()).toBe('Set');
    expect(query(element, '[data-secret-state="mcp_api_key"]')?.textContent?.trim()).toBe('Set');
    expect(query(element, '[data-secret-state="mcp_read_api_key"]')?.textContent?.trim()).toBe(
      'Not set'
    );
    expect(
      (query(element, 'sl-input[data-field="client_secret"]') as HTMLElement & { value: string })
        .value
    ).toBe('');
    expect(
      (query(element, 'sl-input[data-field="mcp_api_key"]') as HTMLElement & { value: string })
        .value
    ).toBe('');
    expect(
      (query(element, 'sl-input[data-field="mcp_read_api_key"]') as HTMLElement & { value: string })
        .value
    ).toBe('');

    // Rename, type a new RW key then check "Clear stored MCP API key" (must clear typed value),
    // and set a new read-only MCP key.
    setInputValue(element, 'sl-input[data-field="name"]', 'eng-agents-v2');
    setInputValue(element, 'sl-input[data-field="mcp_api_key"]', 'will-be-cleared');
    setCheckbox(element, 'sl-checkbox[data-field="clear_mcp_api_key"]', true);
    setInputValue(element, 'sl-input[data-field="mcp_read_api_key"]', 'new-ro-mcp-key');
    await element.updateComplete;

    (query(element, 'sl-button[data-action="submit-asa-form"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(puts).toHaveLength(1);
      expect(query(element!, 'sl-dialog[data-dialog="asa-form"]')).toBeNull();
    });

    expect(puts[0]!.url).toBe(`/api/v1/jira/service-accounts/${SAMPLE_ASA_OK.id}`);
    expect(puts[0]!.body).toEqual({
      name: 'eng-agents-v2',
      clear_mcp_api_key: true,
      mcp_read_api_key: 'new-ro-mcp-key',
      updated: SAMPLE_ASA_OK.updated,
    });
    expect(puts[0]!.body.mcp_api_key).toBeUndefined();
    expect(puts[0]!.body.client_secret).toBeUndefined();

    // Secret inputs cleared after submit.
    const internal = element as unknown as {
      formClientSecret: string;
      formMcpApiKey: string;
      formMcpReadApiKey: string;
    };
    expect(internal.formClientSecret).toBe('');
    expect(internal.formMcpApiKey).toBe('');
    expect(internal.formMcpReadApiKey).toBe('');
  });

  it('calls POST /verify and updates row status and notice', async () => {
    const verifyCalls: string[] = [];
    element = await mountSection((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (path.endsWith('/verify') && init?.method === 'POST') {
        verifyCalls.push(path);
        return jsonResponse({
          ...SAMPLE_ASA_AUTH_FAILED,
          status: {
            state: 'ok',
            checked_at: '2026-11-30T16:00:00Z',
          },
          granted_scopes: ['read:jira-work'],
        });
      }
      return jsonResponse({ service_accounts: [SAMPLE_ASA_AUTH_FAILED], total: 1 });
    });

    (query(element, 'sl-button[data-action="verify-asa"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(verifyCalls).toEqual([
        `/api/v1/jira/service-accounts/${SAMPLE_ASA_AUTH_FAILED.id}/verify`,
      ]);
      expect(query(element!, '[data-asa-status-pill]')?.textContent?.trim()).toBe('OK');
    });
    expect(query(element, '[data-jira-asa-notice]')?.textContent).toContain('Verified');
  });

  it('shows warning notice and row error hint when verify returns unverified with atlassian_network_error', async () => {
    element = await mountSection((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (path.endsWith('/verify') && init?.method === 'POST') {
        return jsonResponse({
          ...SAMPLE_ASA_OK,
          status: {
            state: 'unverified',
            checked_at: '2026-11-30T16:05:00Z',
            last_error_code: 'atlassian_network_error',
          },
        });
      }
      return jsonResponse({ service_accounts: [SAMPLE_ASA_OK], total: 1 });
    });

    (query(element, 'sl-button[data-action="verify-asa"]') as HTMLElement).click();

    await vi.waitFor(() => {
      const notice = query(element!, '[data-jira-asa-notice]');
      expect(notice).not.toBeNull();
      expect(notice!.classList.contains('warning')).toBe(true);
      expect(notice!.classList.contains('success')).toBe(false);
      expect(notice!.textContent).toContain('Could not reach Atlassian over the network');
    });

    expect(query(element, '[data-asa-status-pill]')?.textContent?.trim()).toBe('Unverified');
    const rowErr = query(element, '[data-asa-status-error]');
    expect(rowErr).not.toBeNull();
    expect(rowErr!.classList.contains('warning')).toBe(true);
    expect(rowErr!.textContent).toContain('Could not reach Atlassian over the network');
  });

  it('shows error notice and row error hint when verify returns auth_failed', async () => {
    element = await mountSection((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (path.endsWith('/verify') && init?.method === 'POST') {
        return jsonResponse({
          ...SAMPLE_ASA_OK,
          status: {
            state: 'auth_failed',
            checked_at: '2026-11-30T16:10:00Z',
            last_error_code: 'asa_auth_failed',
          },
        });
      }
      return jsonResponse({ service_accounts: [SAMPLE_ASA_OK], total: 1 });
    });

    (query(element, 'sl-button[data-action="verify-asa"]') as HTMLElement).click();

    await vi.waitFor(() => {
      const notice = query(element!, '[data-jira-asa-notice]');
      expect(notice).not.toBeNull();
      expect(notice!.classList.contains('error')).toBe(true);
      expect(notice!.classList.contains('success')).toBe(false);
      expect(notice!.textContent).toContain('Atlassian rejected the OAuth credentials');
    });

    expect(query(element, '[data-asa-status-pill]')?.textContent?.trim()).toBe('Auth failed');
    const rowErr = query(element, '[data-asa-status-error]');
    expect(rowErr).not.toBeNull();
    expect(rowErr!.classList.contains('error')).toBe(true);
    expect(rowErr!.textContent).toContain('Atlassian rejected the OAuth credentials');
  });

  it('removes an unassigned account via DELETE without force', async () => {
    const deleteCalls: string[] = [];
    element = await mountSection((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (init?.method === 'DELETE') {
        deleteCalls.push(path);
        return emptyResponse(204);
      }
      return jsonResponse({ service_accounts: [SAMPLE_ASA_OK], total: 1 });
    });

    (query(element, 'sl-button[data-action="remove-asa"]') as HTMLElement).click();
    await element.updateComplete;
    expect(query(element, 'sl-dialog[data-dialog="asa-remove"]')).not.toBeNull();
    expect(query(element, '[data-asa-remove-assigned]')).toBeNull();

    (query(element, 'sl-button[data-action="confirm-asa-remove"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(deleteCalls).toEqual([`/api/v1/jira/service-accounts/${SAMPLE_ASA_OK.id}`]);
      expect(query(element!, '[data-jira-asa-empty]')).not.toBeNull();
    });
  });

  it('lists assigned projects and uses ?force=true when removing an assigned account', async () => {
    const deleteCalls: string[] = [];
    const assignedAccount: JiraServiceAccount = {
      ...SAMPLE_ASA_OK,
      assigned_project_count: 2,
      assigned_projects: ['alpha-proj', 'beta-proj'],
    };
    element = await mountSection((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (init?.method === 'DELETE') {
        deleteCalls.push(path);
        return emptyResponse(204);
      }
      return jsonResponse({ service_accounts: [assignedAccount], total: 1 });
    });

    const row = query(element, `tr[data-asa-row="${SAMPLE_ASA_OK.id}"]`)!;
    expect(row.querySelector('[data-asa-assigned-count]')?.textContent?.trim()).toBe('2');
    expect(row.querySelector('[data-asa-assigned-projects]')?.textContent).toContain('alpha-proj');
    expect(row.querySelector('[data-asa-assigned-projects]')?.textContent).toContain('beta-proj');

    (query(element, 'sl-button[data-action="remove-asa"]') as HTMLElement).click();
    await element.updateComplete;

    const assignedBox = query(element, '[data-asa-remove-assigned]');
    expect(assignedBox).not.toBeNull();
    expect(assignedBox!.textContent).toContain('alpha-proj');
    expect(assignedBox!.textContent).toContain('beta-proj');

    (query(element, 'sl-button[data-action="confirm-asa-remove"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(deleteCalls).toEqual([`/api/v1/jira/service-accounts/${SAMPLE_ASA_OK.id}?force=true`]);
    });
  });

  it('surfaces actionable inline errors for asa_auth_failed, duplicate account 409, and jira_site_not_configured', async () => {
    let attempt = 0;
    element = await mountSection((_url, init) => {
      if (init?.method === 'POST') {
        attempt += 1;
        if (attempt === 1) {
          return jsonResponse(
            {
              error: {
                code: 'asa_auth_failed',
                message: 'invalid_client',
              },
            },
            422
          );
        }
        if (attempt === 2) {
          return jsonResponse(
            {
              error: {
                code: 'asa_account_id_conflict',
                message: 'duplicate',
                details: { field: 'account_id', existing_name: 'existing-pool-asa' },
              },
            },
            409
          );
        }
        return jsonResponse(
          {
            error: {
              code: 'jira_site_not_configured',
              message: 'site not configured',
            },
          },
          422
        );
      }
      return jsonResponse({ service_accounts: [], total: 0 });
    });

    (query(element, 'sl-button[data-action="open-add-asa"]') as HTMLElement).click();
    await element.updateComplete;

    setInputValue(element, 'sl-input[data-field="name"]', 'eng-agents');
    setInputValue(element, 'sl-input[data-field="client_id"]', 'cid');
    setInputValue(element, 'sl-input[data-field="client_secret"]', 'csec');
    await element.updateComplete;

    // 1. asa_auth_failed
    (query(element, 'sl-button[data-action="submit-asa-form"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(query(element!, '[data-asa-form-error]')?.textContent).toContain(
        'Atlassian rejected the OAuth credentials'
      );
    });

    // 2. asa_account_id_conflict (409) with existing_name
    (query(element, 'sl-button[data-action="submit-asa-form"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(query(element!, '[data-asa-form-error]')?.textContent).toContain('existing-pool-asa');
    });

    // 3. jira_site_not_configured (422)
    (query(element, 'sl-button[data-action="submit-asa-form"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(query(element!, '[data-asa-form-error]')?.textContent).toContain(
        'Configure the Jira Site section above first'
      );
    });
  });

  it('maps stable API and MCP error codes to actionable messages', () => {
    expect(formatJiraAsaErrorCode('asa_account_id_mismatch')).toContain(
      'different Atlassian service account'
    );
    expect(formatJiraAsaErrorCode('version_conflict')).toContain('modified concurrently');
    expect(formatJiraAsaErrorCode('invalid_scope')).toContain('OAuth scope');
    expect(formatJiraAsaErrorCode('atlassian_timeout')).toContain('Timed out contacting Atlassian');
    expect(formatJiraMcpErrorHint('mcp_api_token_auth_disabled')).toContain(
      'Atlassian Administration → Rovo → Rovo MCP server'
    );
    expect(formatJiraMcpErrorHint('mcp_forbidden')).toContain('403 Forbidden');
  });
});
