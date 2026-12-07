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
import {
  SCIM_PROVISIONING_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
  setServerFlags,
} from '../../utils/feature-flags.js';
import { legacyIntegrationRedirect, parseIntegrationsRoute } from './admin-integrations-tabs.js';
import type { ScionAdminSCIMConfig } from '../admin/admin-scim-config.js';
import type { ScionAdminSCIMTokens } from '../admin/admin-scim-tokens.js';
import type { SCIMConfig, SCIMToken } from '../admin/admin-scim-types.js';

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

function shadowText(el: HTMLElement): string {
  return el.shadowRoot?.textContent ?? '';
}

const SAMPLE_SCIM_CONFIG: SCIMConfig = {
  enabled: true,
  delete_mode: 'deactivate',
  max_tokens: 10,
  token_max_expiry_days: 365,
  rate_limit_per_minute: 120,
};

const SAMPLE_TOKENS: SCIMToken[] = [
  {
    id: 'tok-active',
    name: 'Okta Production',
    prefix: 'scim_abc12345',
    created_by: 'admin@example.com',
    created: '2026-10-01T10:00:00Z',
    expires_at: '2099-10-01T10:00:00Z',
    last_used: '2026-12-06T12:00:00Z',
    revoked: false,
  },
  {
    id: 'tok-expired',
    name: 'Old Entra Sync',
    prefix: 'scim_exp00001',
    created_by: 'admin@example.com',
    created: '2025-01-01T10:00:00Z',
    expires_at: '2025-06-01T10:00:00Z',
    revoked: false,
  },
  {
    id: 'tok-revoked',
    name: 'Compromised Key',
    prefix: 'scim_rev99999',
    created_by: 'admin@example.com',
    created: '2026-01-01T10:00:00Z',
    expires_at: '2099-01-01T10:00:00Z',
    revoked: true,
    revoked_at: '2026-02-01T10:00:00Z',
    revoked_by: 'sec@example.com',
  },
];

describe('Admin Integrations SCIM tab visibility and routing', () => {
  let element: HTMLElement | null = null;
  const originalLocation = window.location;

  beforeAll(async () => {
    await import('./admin-integrations.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    clearAdminStatus();
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    Object.defineProperty(window, 'location', {
      value: originalLocation,
      writable: true,
      configurable: true,
    });
    vi.restoreAllMocks();
  });

  function stubLocation(pathname: string) {
    Object.defineProperty(window, 'location', {
      value: { pathname, search: '', origin: 'https://hub.example.com' },
      writable: true,
      configurable: true,
    });
    vi.spyOn(window.history, 'replaceState').mockImplementation((_s, _t, url) => {
      if (typeof url === 'string') {
        (window.location as { pathname: string }).pathname = url;
      }
    });
    vi.spyOn(window.history, 'pushState').mockImplementation((_s, _t, url) => {
      if (typeof url === 'string') {
        (window.location as { pathname: string }).pathname = url;
      }
    });
  }

  function makeShellFetch(opts: { scimStatus?: number; permissions?: string[] }) {
    const requestedPaths: string[] = [];
    const fn = vi.fn((url: string | URL | Request) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      requestedPaths.push(path);
      if (path.endsWith('/api/v1/auth/admin-status')) {
        return jsonResponse({
          isAdmin: true,
          isSuperAdmin: false,
          permissions: opts.permissions ?? ['hub.integrations.read', 'hub.scim.read'],
        });
      }
      if (path.endsWith('/api/v1/github-app')) {
        return jsonResponse({ configured: true, app_id: 42 });
      }
      if (path.endsWith('/api/v1/admin/scim/config')) {
        const status = opts.scimStatus ?? 200;
        if (status >= 400) {
          return jsonResponse({ error: { message: 'denied' } }, status);
        }
        return jsonResponse(SAMPLE_SCIM_CONFIG, status);
      }
      if (path.includes('/api/v1/admin/scim/tokens')) {
        return jsonResponse({ items: [], totalCount: 0 });
      }
      if (path.includes('/api/v1/admin/integrations/available')) {
        return jsonResponse([]);
      }
      if (path.includes('/api/v1/admin/integrations')) {
        return jsonResponse([]);
      }
      return jsonResponse({});
    });
    return { fn, requestedPaths };
  }

  it('recognizes scim as a tab id and does not legacy-redirect it', () => {
    expect(legacyIntegrationRedirect('/admin/integrations/scim')).toBeNull();
    expect(parseIntegrationsRoute('/admin/integrations/scim')).toEqual({
      tabId: 'scim',
      subPath: null,
    });
    expect(parseIntegrationsRoute('/admin/integrations/scim/extra')).toEqual({
      tabId: 'scim',
      subPath: null,
    });
  });

  it('hides the SCIM tab and skips probing /api/v1/admin/scim/config when flag is off', async () => {
    stubLocation('/admin/integrations');
    const { fn, requestedPaths } = makeShellFetch({ scimStatus: 200 });
    vi.stubGlobal('fetch', fn);

    element = document.createElement('scion-page-admin-integrations');
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(queryAll(element!, 'sl-tab').map((t) => t.getAttribute('panel'))).toEqual([
        'chat',
        'github',
      ]);
    });
    expect(requestedPaths.some((p) => p.endsWith('/api/v1/admin/scim/config'))).toBe(false);
  });

  it('hides the SCIM tab and skips probing when hub.scim.read permission is missing', async () => {
    setServerFlags({ [SCIM_PROVISIONING_FLAG]: true });
    stubLocation('/admin/integrations');
    const { fn, requestedPaths } = makeShellFetch({
      scimStatus: 200,
      permissions: ['hub.integrations.read'],
    });
    vi.stubGlobal('fetch', fn);

    element = document.createElement('scion-page-admin-integrations');
    (element as unknown as { pageData: unknown }).pageData = {
      path: '/admin/integrations',
      title: 'Integrations',
      user: { id: 'u-no-scim', email: 'chat@example.com', name: 'Chat', role: 'member' },
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(queryAll(element!, 'sl-tab').map((t) => t.getAttribute('panel'))).toEqual([
        'chat',
        'github',
      ]);
    });
    expect(requestedPaths.some((p) => p.endsWith('/api/v1/admin/scim/config'))).toBe(false);
  });

  async function assertProbeHidesSCIMTab(status: 401 | 403 | 404): Promise<void> {
    setServerFlags({ [SCIM_PROVISIONING_FLAG]: true });
    stubLocation('/admin/integrations/scim');
    const { fn, requestedPaths } = makeShellFetch({
      scimStatus: status,
      permissions: ['hub.integrations.read', 'hub.scim.read'],
    });
    vi.stubGlobal('fetch', fn);

    element = document.createElement('scion-page-admin-integrations');
    (element as unknown as { pageData: unknown }).pageData = {
      path: '/admin/integrations/scim',
      title: 'Integrations',
      user: {
        id: `u-scim-probe-${status}`,
        email: 'admin@example.com',
        name: 'Admin',
        role: 'admin',
      },
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(requestedPaths.some((p) => p.endsWith('/api/v1/admin/scim/config'))).toBe(true);
      expect(window.location.pathname).toBe('/admin/integrations/chat');
      expect(queryAll(element!, 'sl-tab').map((t) => t.getAttribute('panel'))).toEqual([
        'chat',
        'github',
      ]);
    });
  }

  it('hides the SCIM tab and falls back on 401 probe', async () => {
    await assertProbeHidesSCIMTab(401);
  });

  it('hides the SCIM tab and falls back on 403 probe', async () => {
    await assertProbeHidesSCIMTab(403);
  });

  it('hides the SCIM tab and falls back on 404 probe', async () => {
    await assertProbeHidesSCIMTab(404);
  });

  it('shows the SCIM tab and mounts config and tokens sections when flag is on and probe succeeds', async () => {
    setServerFlags({ [SCIM_PROVISIONING_FLAG]: true });
    stubLocation('/admin/integrations/scim');
    const { fn } = makeShellFetch({ scimStatus: 200 });
    vi.stubGlobal('fetch', fn);

    element = document.createElement('scion-page-admin-integrations');
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(queryAll(element!, 'sl-tab').map((t) => t.getAttribute('panel'))).toEqual([
        'chat',
        'github',
        'scim',
      ]);
      expect(query(element!, 'scion-admin-integrations-scim')).not.toBeNull();
    });

    const scimTab = query(element!, 'scion-admin-integrations-scim') as HTMLElement;
    await vi.waitFor(() => {
      expect(query(scimTab, 'scion-admin-scim-config')).not.toBeNull();
      expect(query(scimTab, 'scion-admin-scim-tokens')).not.toBeNull();
    });
  });

  it('re-probes and reveals the SCIM tab when hub.scim_provisioning flag is enabled dynamically', async () => {
    stubLocation('/admin/integrations');
    const { fn } = makeShellFetch({ scimStatus: 200 });
    vi.stubGlobal('fetch', fn);

    element = document.createElement('scion-page-admin-integrations');
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(queryAll(element!, 'sl-tab').map((t) => t.getAttribute('panel'))).toEqual([
        'chat',
        'github',
      ]);
    });

    setFeatureFlag(SCIM_PROVISIONING_FLAG, true);

    await vi.waitFor(() => {
      expect(queryAll(element!, 'sl-tab').map((t) => t.getAttribute('panel'))).toEqual([
        'chat',
        'github',
        'scim',
      ]);
    });
  });
});

describe('scion-admin-scim-config', () => {
  let element: ScionAdminSCIMConfig | null = null;
  const originalLocation = window.location;

  beforeAll(async () => {
    await import('../admin/admin-scim-config.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    clearAdminStatus();
    Object.defineProperty(window, 'location', {
      value: originalLocation,
      writable: true,
      configurable: true,
    });
    vi.restoreAllMocks();
  });

  async function mountConfig(
    handler: (url: string | URL | Request, init?: RequestInit) => Promise<Response>,
    opts?: {
      adminStatus?: { isAdmin: boolean; isSuperAdmin: boolean; permissions: string[] } | null;
    }
  ): Promise<ScionAdminSCIMConfig> {
    Object.defineProperty(window, 'location', {
      value: {
        pathname: '/admin/integrations/scim',
        search: '',
        origin: 'https://hub.example.com',
      },
      writable: true,
      configurable: true,
    });
    vi.stubGlobal('fetch', vi.fn(handler));
    const el = document.createElement('scion-admin-scim-config') as ScionAdminSCIMConfig;
    if (opts?.adminStatus !== undefined) {
      el.adminStatus = opts.adminStatus;
    }
    document.body.appendChild(el);
    await el.updateComplete;
    await vi.waitFor(() => {
      expect(query(el, '[data-scim-config-not-loaded]')).toBeNull();
      expect(query(el, '[data-scim-enabled-badge]')).not.toBeNull();
    });
    await el.updateComplete;
    return el;
  }

  it('displays SCIM base URL and copies it to clipboard', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText },
      configurable: true,
    });

    element = await mountConfig(() => jsonResponse(SAMPLE_SCIM_CONFIG));
    expect(query(element, '[data-scim-base-url]')?.textContent?.trim()).toBe(
      'https://hub.example.com/scim/v2'
    );

    (query(element, 'sl-button[data-action="copy-scim-base-url"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(writeText).toHaveBeenCalledWith('https://hub.example.com/scim/v2');
      expect(query(element!, 'sl-button[data-action="copy-scim-base-url"]')?.textContent).toContain(
        'Copied'
      );
    });
  });

  it('sends partial PUT /api/v1/admin/scim/config containing only modified fields', async () => {
    const puts: Array<Record<string, unknown>> = [];
    element = await mountConfig((_url, init) => {
      if (init?.method === 'PUT') {
        const body = JSON.parse(init.body as string) as Record<string, unknown>;
        puts.push(body);
        return jsonResponse({ ...SAMPLE_SCIM_CONFIG, ...body });
      }
      return jsonResponse(SAMPLE_SCIM_CONFIG);
    });

    const deleteSelect = query(element, 'sl-select[data-field="delete_mode"]') as HTMLElement & {
      value: string;
    };
    deleteSelect.value = 'safe_delete';
    deleteSelect.dispatchEvent(new Event('sl-change'));

    const maxTokensInput = query(element, 'sl-input[data-field="max_tokens"]') as HTMLElement & {
      value: string;
    };
    maxTokensInput.value = '25';
    maxTokensInput.dispatchEvent(new Event('sl-input'));
    await element.updateComplete;

    (query(element, 'sl-button[data-action="save-scim-config"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(puts).toHaveLength(1);
      expect(query(element!, '[data-scim-config-success]')?.textContent).toContain('saved');
    });

    expect(puts[0]).toEqual({
      delete_mode: 'safe_delete',
      max_tokens: 25,
    });
  });

  it('renders inline field validation error on 400 response', async () => {
    element = await mountConfig((_url, init) => {
      if (init?.method === 'PUT') {
        return jsonResponse(
          {
            error: {
              code: 'validation_error',
              message: 'max_tokens must be between 1 and 50',
              details: { field: 'max_tokens' },
            },
          },
          400
        );
      }
      return jsonResponse(SAMPLE_SCIM_CONFIG);
    });

    (query(element, 'sl-button[data-action="save-scim-config"]') as HTMLElement).click();

    await vi.waitFor(() => {
      const fieldErr = query(element!, '[data-field-error="max_tokens"]');
      expect(fieldErr).not.toBeNull();
      expect(fieldErr!.textContent).toContain('max_tokens must be between 1 and 50');
    });
  });

  it('renders conflict banner with Reload button on 409 revision conflict', async () => {
    let gets = 0;
    element = await mountConfig((_url, init) => {
      if (init?.method === 'PUT') {
        return jsonResponse(
          {
            error: {
              code: 'revision_conflict',
              message: 'The SCIM configuration was modified concurrently.',
            },
          },
          409
        );
      }
      gets += 1;
      return jsonResponse(SAMPLE_SCIM_CONFIG);
    });

    (query(element, 'sl-button[data-action="save-scim-config"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(query(element!, '[data-scim-config-conflict]')).not.toBeNull();
    });

    const getsBefore = gets;
    (query(element, 'sl-button[data-action="reload-scim-config"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(gets).toBe(getsBefore + 1);
      expect(query(element!, '[data-scim-config-conflict]')).toBeNull();
    });
  });

  it('renders warning notice on 501 file-backed operational settings mode', async () => {
    element = await mountConfig((_url, init) => {
      if (init?.method === 'PUT') {
        return jsonResponse(
          {
            error: {
              code: 'not_implemented',
              message: 'Updating SCIM settings requires DB-backed operational settings',
            },
          },
          501
        );
      }
      return jsonResponse(SAMPLE_SCIM_CONFIG);
    });

    (query(element, 'sl-button[data-action="save-scim-config"]') as HTMLElement).click();

    await vi.waitFor(() => {
      const notice = query(element!, '[data-scim-config-not-implemented]');
      expect(notice).not.toBeNull();
      expect(notice!.textContent).toContain('DB-backed operational settings');
    });
  });

  it('renders read-only when adminStatus lacks hub.scim.update', async () => {
    element = await mountConfig(() => jsonResponse(SAMPLE_SCIM_CONFIG), {
      adminStatus: {
        isAdmin: true,
        isSuperAdmin: false,
        permissions: ['hub.scim.read'],
      },
    });

    expect(query(element, '[data-scim-config-readonly]')).not.toBeNull();
    expect(query(element, 'sl-button[data-action="save-scim-config"]')).toBeNull();
    expect(query(element, 'sl-switch[data-field="enabled"]')?.hasAttribute('disabled')).toBe(true);
    expect(query(element, 'sl-select[data-field="delete_mode"]')?.hasAttribute('disabled')).toBe(
      true
    );
    expect(query(element, 'sl-input[data-field="max_tokens"]')?.hasAttribute('disabled')).toBe(
      true
    );
  });
});

describe('scion-admin-scim-tokens', () => {
  let element: ScionAdminSCIMTokens | null = null;

  beforeAll(async () => {
    await import('../admin/admin-scim-tokens.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    clearAdminStatus();
    vi.restoreAllMocks();
  });

  async function mountTokens(
    handler: (url: string | URL | Request, init?: RequestInit) => Promise<Response>,
    opts?: {
      adminStatus?: { isAdmin: boolean; isSuperAdmin: boolean; permissions: string[] } | null;
    }
  ): Promise<ScionAdminSCIMTokens> {
    vi.stubGlobal('fetch', vi.fn(handler));
    const el = document.createElement('scion-admin-scim-tokens') as ScionAdminSCIMTokens;
    if (opts?.adminStatus !== undefined) {
      el.adminStatus = opts.adminStatus;
    }
    document.body.appendChild(el);
    await el.updateComplete;
    await vi.waitFor(() => {
      expect(query(el, '.loading-container')).toBeNull();
    });
    await el.updateComplete;
    return el;
  }

  it('lists tokens with Active, Expired, and Revoked badges and toggles include_revoked', async () => {
    const requestedUrls: string[] = [];
    element = await mountTokens((url) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
      requestedUrls.push(path);
      if (path.includes('include_revoked=true')) {
        return jsonResponse({ items: SAMPLE_TOKENS, totalCount: SAMPLE_TOKENS.length });
      }
      const activeAndExpired = SAMPLE_TOKENS.filter((t) => !t.revoked);
      return jsonResponse({ items: activeAndExpired, totalCount: activeAndExpired.length });
    });

    expect(requestedUrls[0]).toContain('/api/v1/admin/scim/tokens?include_revoked=false&limit=100');
    expect(query(element, '[data-token-status="active"]')?.getAttribute('variant')).toBe('success');
    expect(query(element, '[data-token-status="expired"]')?.getAttribute('variant')).toBe(
      'warning'
    );
    expect(query(element, '[data-token-status="revoked"]')).toBeNull();

    const toggle = query(
      element,
      'sl-switch[data-action="toggle-include-revoked"]'
    ) as HTMLElement & {
      checked: boolean;
    };
    toggle.checked = true;
    toggle.dispatchEvent(new Event('sl-change'));

    await vi.waitFor(() => {
      expect(requestedUrls.some((u) => u.includes('include_revoked=true'))).toBe(true);
      expect(query(element!, '[data-token-status="revoked"]')?.getAttribute('variant')).toBe(
        'danger'
      );
    });
  });

  it('creates a token, shows one-time secret with copy and dismiss, and clears it from state', async () => {
    const posts: Array<Record<string, unknown>> = [];
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText },
      configurable: true,
    });

    element = await mountTokens((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (path.endsWith('/api/v1/admin/scim/tokens') && init?.method === 'POST') {
        const body = JSON.parse(init.body as string) as Record<string, unknown>;
        posts.push(body);
        return jsonResponse(
          {
            id: 'tok-new',
            name: body.name,
            prefix: 'scim_new12345',
            created: '2026-12-07T00:00:00Z',
            expires_at: '2027-03-07T00:00:00Z',
            revoked: false,
            token: 'scim_new12345_super_secret_one_time_value',
          },
          201
        );
      }
      return jsonResponse({ items: [SAMPLE_TOKENS[0]], totalCount: 1 });
    });

    (query(element, 'sl-button[data-action="open-create-token"]') as HTMLElement).click();
    await element.updateComplete;
    expect(query(element, 'sl-dialog[data-dialog="create-scim-token"]')).not.toBeNull();

    const nameInput = query(element, 'sl-input[data-field="token_name"]') as HTMLElement & {
      value: string;
    };
    nameInput.value = 'Okta Prod';
    nameInput.dispatchEvent(new Event('sl-input'));

    const daysInput = query(element, 'sl-input[data-field="expires_in_days"]') as HTMLElement & {
      value: string;
    };
    daysInput.value = '90';
    daysInput.dispatchEvent(new Event('sl-input'));
    await element.updateComplete;

    (query(element, 'sl-button[data-action="submit-create-token"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(posts).toHaveLength(1);
      expect(query(element!, '[data-scim-created-token-value]')?.textContent?.trim()).toBe(
        'scim_new12345_super_secret_one_time_value'
      );
    });
    expect(posts[0]).toEqual({ name: 'Okta Prod', expires_in_days: 90 });

    // Copy token secret
    (query(element, 'sl-button[data-action="copy-created-token"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(writeText).toHaveBeenCalledWith('scim_new12345_super_secret_one_time_value');
    });

    // Dismiss clears secret from DOM and component state
    (query(element, 'sl-button[data-action="dismiss-created-token"]') as HTMLElement).click();
    await element.updateComplete;
    expect(query(element, '[data-scim-created-token]')).toBeNull();
    expect(shadowText(element)).not.toContain('scim_new12345_super_secret_one_time_value');
    expect((element as unknown as { createdToken: unknown }).createdToken).toBeNull();
  });

  it('omits expires_in_days when left blank on token creation', async () => {
    const posts: Array<Record<string, unknown>> = [];
    element = await mountTokens((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (path.endsWith('/api/v1/admin/scim/tokens') && init?.method === 'POST') {
        const body = JSON.parse(init.body as string) as Record<string, unknown>;
        posts.push(body);
        return jsonResponse(
          {
            id: 'tok-default-exp',
            name: body.name,
            prefix: 'scim_def12345',
            created: '2026-12-07T00:00:00Z',
            revoked: false,
            token: 'scim_def12345_secret',
          },
          201
        );
      }
      return jsonResponse({ items: [], totalCount: 0 });
    });

    (query(element, 'sl-button[data-action="open-create-token"]') as HTMLElement).click();
    await element.updateComplete;

    const nameInput = query(element, 'sl-input[data-field="token_name"]') as HTMLElement & {
      value: string;
    };
    nameInput.value = 'Default Expiry Token';
    nameInput.dispatchEvent(new Event('sl-input'));
    await element.updateComplete;

    (query(element, 'sl-button[data-action="submit-create-token"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(posts).toHaveLength(1);
    });
    expect(posts[0]).toEqual({ name: 'Default Expiry Token' });
  });

  it('clears createdToken from component state when disconnected (navigated away)', async () => {
    element = await mountTokens((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (path.endsWith('/api/v1/admin/scim/tokens') && init?.method === 'POST') {
        return jsonResponse(
          {
            id: 'tok-ephemeral',
            name: 'Ephemeral',
            prefix: 'scim_eph12345',
            created: '2026-12-07T00:00:00Z',
            revoked: false,
            token: 'scim_eph12345_must_be_wiped',
          },
          201
        );
      }
      return jsonResponse({ items: [], totalCount: 0 });
    });

    (query(element, 'sl-button[data-action="open-create-token"]') as HTMLElement).click();
    await element.updateComplete;
    const nameInput = query(element, 'sl-input[data-field="token_name"]') as HTMLElement & {
      value: string;
    };
    nameInput.value = 'Ephemeral';
    nameInput.dispatchEvent(new Event('sl-input'));
    await element.updateComplete;
    (query(element, 'sl-button[data-action="submit-create-token"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(query(element!, '[data-scim-created-token-value]')?.textContent?.trim()).toBe(
        'scim_eph12345_must_be_wiped'
      );
    });

    // Simulate navigating away (disconnecting from DOM).
    element.remove();
    expect((element as unknown as { createdToken: unknown }).createdToken).toBeNull();
  });

  it('revokes and deletes tokens after confirmation dialogs', async () => {
    const calls: Array<{ method: string; path: string }> = [];
    element = await mountTokens((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      const method = init?.method ?? 'GET';
      calls.push({ method, path });
      if (method === 'POST' && path.endsWith('/revoke')) {
        return Promise.resolve(new Response(null, { status: 204 }));
      }
      if (method === 'DELETE' && path.includes('/api/v1/admin/scim/tokens/')) {
        return Promise.resolve(new Response(null, { status: 204 }));
      }
      return jsonResponse({ items: [SAMPLE_TOKENS[0]], totalCount: 1 });
    });

    // Revoke flow
    (query(element, 'sl-button[data-action="revoke-token"]') as HTMLElement).click();
    await element.updateComplete;
    expect(query(element, 'sl-dialog[data-dialog="confirm-revoke-token"]')).not.toBeNull();
    (query(element, 'sl-button[data-action="confirm-revoke-token"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(
        calls.some(
          (c) =>
            c.method === 'POST' && c.path.endsWith('/api/v1/admin/scim/tokens/tok-active/revoke')
        )
      ).toBe(true);
    });

    // Delete flow
    (query(element, 'sl-button[data-action="delete-token"]') as HTMLElement).click();
    await element.updateComplete;
    expect(query(element, 'sl-dialog[data-dialog="confirm-delete-token"]')).not.toBeNull();
    (query(element, 'sl-button[data-action="confirm-delete-token"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(
        calls.some(
          (c) => c.method === 'DELETE' && c.path.endsWith('/api/v1/admin/scim/tokens/tok-active')
        )
      ).toBe(true);
    });
  });

  it('renders read-only without create, revoke, or delete buttons when hub.scim.update is missing', async () => {
    element = await mountTokens(() => jsonResponse({ items: [SAMPLE_TOKENS[0]], totalCount: 1 }), {
      adminStatus: {
        isAdmin: true,
        isSuperAdmin: false,
        permissions: ['hub.scim.read'],
      },
    });

    expect(query(element, '[data-scim-tokens-readonly]')).not.toBeNull();
    expect(query(element, 'sl-button[data-action="open-create-token"]')).toBeNull();
    expect(query(element, 'sl-button[data-action="revoke-token"]')).toBeNull();
    expect(query(element, 'sl-button[data-action="delete-token"]')).toBeNull();
  });

  it('paginates tokens via nextCursor Load more without duplicating IDs and resets cursor on filter change', async () => {
    const requestedUrls: string[] = [];
    const page1 = [SAMPLE_TOKENS[0], SAMPLE_TOKENS[1]];
    const page2 = [
      SAMPLE_TOKENS[1], // deliberate overlap to verify deduplication
      {
        id: 'tok-page-2',
        name: 'Google Workspace Prod',
        prefix: 'scim_gws55555',
        created_by: 'admin@example.com',
        created: '2026-11-01T10:00:00Z',
        expires_at: '2099-11-01T10:00:00Z',
        revoked: false,
      } satisfies SCIMToken,
    ];

    element = await mountTokens((url) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
      requestedUrls.push(path);
      if (path.includes('include_revoked=true')) {
        return jsonResponse({ items: SAMPLE_TOKENS, totalCount: SAMPLE_TOKENS.length });
      }
      if (path.includes('cursor=cur-page-2')) {
        return jsonResponse({ items: page2, totalCount: 3 });
      }
      return jsonResponse({ items: page1, nextCursor: 'cur-page-2', totalCount: 3 });
    });

    expect(queryAll(element, 'tr[data-scim-token-row]')).toHaveLength(2);
    const loadMoreBtn = query(element, 'sl-button[data-action="load-more-tokens"]') as HTMLElement;
    expect(loadMoreBtn).not.toBeNull();
    expect(loadMoreBtn.textContent?.trim()).toBe('Load more');

    loadMoreBtn.click();

    await vi.waitFor(() => {
      expect(requestedUrls.some((u) => u.includes('cursor=cur-page-2'))).toBe(true);
      expect(queryAll(element!, 'tr[data-scim-token-row]')).toHaveLength(3);
    });

    const rowIds = queryAll(element, 'tr[data-scim-token-row]').map((r) =>
      r.getAttribute('data-scim-token-row')
    );
    expect(rowIds).toEqual(['tok-active', 'tok-expired', 'tok-page-2']);
    expect(query(element, 'sl-button[data-action="load-more-tokens"]')).toBeNull();

    // Toggling include_revoked resets pagination and loads from page 1 without cursor
    const toggle = query(
      element,
      'sl-switch[data-action="toggle-include-revoked"]'
    ) as HTMLElement & { checked: boolean };
    toggle.checked = true;
    toggle.dispatchEvent(new Event('sl-change'));

    await vi.waitFor(() => {
      const lastUrl = requestedUrls[requestedUrls.length - 1];
      expect(lastUrl).toContain('include_revoked=true');
      expect(lastUrl).not.toContain('cursor=');
      expect(query(element!, 'sl-button[data-action="load-more-tokens"]')).toBeNull();
    });
  });
});
