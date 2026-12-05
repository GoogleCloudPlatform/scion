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
  JIRA_INTEGRATION_FLAG,
  resetServerFlagStateForTests,
  setServerFlags,
} from '../../utils/feature-flags.js';
import { legacyIntegrationRedirect, parseIntegrationsRoute } from './admin-integrations-tabs.js';
import { JIRA_ADMIN_SECTIONS } from './admin-integrations-jira-sections.js';
import type { ScionAdminJiraSiteConfig } from '../admin/admin-jira-site-config.js';
import type { ScionAdminJiraWebhook } from '../admin/admin-jira-webhook.js';
import type { JiraConfigData } from '../admin/admin-jira-types.js';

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

const SAMPLE_JIRA_CONFIG: JiraConfigData = {
  site_url: 'https://acme.atlassian.net',
  cloud_id: '11111111-2222-3333-4444-555555555555',
  webhooks_enabled: true,
  mcp_enabled: true,
  mcp_url: 'https://mcp.atlassian.com/v2/mcp',
  api_base_url: 'https://api.atlassian.com',
  auth_url: 'https://auth.atlassian.com',
  configured: true,
  webhook_secret_set: true,
  previous_secret_expires_at: '2026-11-30T18:00:00Z',
  webhook_url: 'https://hub.example.com/api/v1/webhooks/jira',
  readiness: {
    cloud_id_resolved: true,
  },
};

describe('Admin Integrations Jira tab visibility and routing', () => {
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
      value: { pathname, search: '' },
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

  function makeShellFetch(opts: {
    jiraStatus?: number;
    jiraBody?: unknown;
    permissions?: string[];
  }) {
    const requestedPaths: string[] = [];
    const fn = vi.fn((url: string | URL | Request) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      requestedPaths.push(path);
      if (path.endsWith('/api/v1/auth/admin-status')) {
        return jsonResponse({
          isAdmin: true,
          isSuperAdmin: false,
          permissions: opts.permissions ?? ['hub.integrations.read', 'hub.jira.read'],
        });
      }
      if (path.endsWith('/api/v1/github-app')) {
        return jsonResponse({ configured: true, app_id: 42 });
      }
      if (path.endsWith('/api/v1/jira/service-accounts')) {
        return jsonResponse({ service_accounts: [], total: 0 });
      }
      if (path.endsWith('/api/v1/jira/links')) {
        return jsonResponse({ links: [], total: 0 });
      }
      if (path.endsWith('/api/v1/jira')) {
        const status = opts.jiraStatus ?? 200;
        if (status >= 400) {
          return jsonResponse({ error: { message: 'denied' } }, status);
        }
        return jsonResponse(opts.jiraBody ?? SAMPLE_JIRA_CONFIG, status);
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

  it('recognizes jira as a tab id and does not legacy-redirect it', () => {
    expect(legacyIntegrationRedirect('/admin/integrations/jira')).toBeNull();
    expect(parseIntegrationsRoute('/admin/integrations/jira')).toEqual({
      tabId: 'jira',
      subPath: null,
    });
    expect(parseIntegrationsRoute('/admin/integrations/jira/extra')).toEqual({
      tabId: 'jira',
      subPath: null,
    });
  });

  it('hides the Jira tab and skips probing /api/v1/jira when hub.jira_integration flag is off', async () => {
    stubLocation('/admin/integrations');
    const { fn, requestedPaths } = makeShellFetch({ jiraStatus: 200 });
    vi.stubGlobal('fetch', fn);

    element = document.createElement('scion-page-admin-integrations');
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(queryAll(element!, 'sl-tab').map((t) => t.getAttribute('panel'))).toEqual([
        'chat',
        'github',
      ]);
    });
    expect(requestedPaths.some((p) => p.endsWith('/api/v1/jira'))).toBe(false);
  });

  it('hides the Jira tab when hub.integrations.read permission is missing even if flag is on', async () => {
    setServerFlags({ [JIRA_INTEGRATION_FLAG]: true });
    stubLocation('/admin/integrations');
    const { fn, requestedPaths } = makeShellFetch({
      jiraStatus: 200,
      permissions: ['hub.github_app.read'],
    });
    vi.stubGlobal('fetch', fn);

    element = document.createElement('scion-page-admin-integrations');
    (element as unknown as { pageData: unknown }).pageData = {
      path: '/admin/integrations',
      title: 'Integrations',
      user: { id: 'u-no-integrations', email: 'gh@example.com', name: 'GH', role: 'member' },
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(queryAll(element!, 'sl-tab').map((t) => t.getAttribute('panel'))).toEqual(['github']);
    });
    expect(requestedPaths.some((p) => p.endsWith('/api/v1/jira'))).toBe(false);
  });

  async function assertProbeHidesJiraTab(status: 401 | 403 | 404): Promise<void> {
    setServerFlags({ [JIRA_INTEGRATION_FLAG]: true });
    stubLocation('/admin/integrations/jira');
    const { fn, requestedPaths } = makeShellFetch({
      jiraStatus: status,
      permissions: ['hub.integrations.read'],
    });
    vi.stubGlobal('fetch', fn);

    element = document.createElement('scion-page-admin-integrations');
    (element as unknown as { pageData: unknown }).pageData = {
      path: '/admin/integrations/jira',
      title: 'Integrations',
      user: {
        id: `u-jira-probe-${status}`,
        email: 'admin@example.com',
        name: 'Admin',
        role: 'admin',
      },
    };
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(requestedPaths.some((p) => p.endsWith('/api/v1/jira'))).toBe(true);
      expect(window.location.pathname).toBe('/admin/integrations/chat');
      expect(queryAll(element!, 'sl-tab').map((t) => t.getAttribute('panel'))).toEqual([
        'chat',
        'github',
      ]);
    });
  }

  it('hides the Jira tab and falls back to chat when GET /api/v1/jira probe returns 401 with flag and permission on', async () => {
    await assertProbeHidesJiraTab(401);
  });

  it('hides the Jira tab and falls back to chat when GET /api/v1/jira probe returns 403 with flag and permission on', async () => {
    await assertProbeHidesJiraTab(403);
  });

  it('hides the Jira tab and falls back to chat when GET /api/v1/jira probe returns 404 with flag and permission on', async () => {
    await assertProbeHidesJiraTab(404);
  });

  it('shows the Jira tab and lazy-loads Site and Webhook sections when flag is on and probe succeeds', async () => {
    setServerFlags({ [JIRA_INTEGRATION_FLAG]: true });
    stubLocation('/admin/integrations/jira');
    const { fn } = makeShellFetch({ jiraStatus: 200 });
    vi.stubGlobal('fetch', fn);

    element = document.createElement('scion-page-admin-integrations');
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(queryAll(element!, 'sl-tab').map((t) => t.getAttribute('panel'))).toEqual([
        'chat',
        'github',
        'jira',
      ]);
      expect(query(element!, 'scion-admin-integrations-jira')).not.toBeNull();
    });

    const jiraTab = query(element!, 'scion-admin-integrations-jira') as HTMLElement;
    await vi.waitFor(() => {
      expect(
        queryAll(jiraTab, '[data-jira-section]').map((n) => n.getAttribute('data-jira-section'))
      ).toEqual(JIRA_ADMIN_SECTIONS.map((s) => s.id));
    });
  });
});

describe('scion-admin-jira-site-config', () => {
  let element: ScionAdminJiraSiteConfig | null = null;

  beforeAll(async () => {
    await import('../admin/admin-jira-site-config.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    clearAdminStatus();
    vi.restoreAllMocks();
  });

  async function mountSite(
    handler: (url: string | URL | Request, init?: RequestInit) => Promise<Response>,
    opts?: {
      adminStatus?: { isAdmin: boolean; isSuperAdmin: boolean; permissions: string[] } | null;
      waitLoaded?: boolean;
    }
  ): Promise<ScionAdminJiraSiteConfig> {
    vi.stubGlobal('fetch', vi.fn(handler));
    const el = document.createElement('scion-admin-jira-site-config') as ScionAdminJiraSiteConfig;
    if (opts?.adminStatus !== undefined) {
      el.adminStatus = opts.adminStatus;
    }
    document.body.appendChild(el);
    await el.updateComplete;
    if (opts?.waitLoaded !== false) {
      await vi.waitFor(() => {
        const siteInput = query(el, 'sl-input[data-field="site_url"]') as
          | (HTMLElement & { value: string })
          | null;
        expect(siteInput).not.toBeNull();
        expect(query(el, '[data-jira-site-not-loaded]')).toBeNull();
      });
    }
    await el.updateComplete;
    return el;
  }

  it('sends PUT /api/v1/jira with expected request shape and omits untouched cloud_id and mcp_url', async () => {
    const puts: Array<Record<string, unknown>> = [];
    element = await mountSite((_url, init) => {
      if (init?.method === 'PUT') {
        const body = JSON.parse(init.body as string) as Record<string, unknown>;
        puts.push(body);
        return jsonResponse({
          ...SAMPLE_JIRA_CONFIG,
          site_url: body.site_url,
          mcp_enabled: body.mcp_enabled,
          mcp_url: body.mcp_url ?? SAMPLE_JIRA_CONFIG.mcp_url,
          webhooks_enabled: body.webhooks_enabled,
        });
      }
      return jsonResponse(SAMPLE_JIRA_CONFIG);
    });

    const siteInput = query(element, 'sl-input[data-field="site_url"]') as HTMLElement & {
      value: string;
    };
    siteInput.value = 'https://other.atlassian.net';
    siteInput.dispatchEvent(new Event('sl-input'));

    const mcpSwitch = query(element, 'sl-switch[data-field="mcp_enabled"]') as HTMLElement & {
      checked: boolean;
    };
    mcpSwitch.checked = false;
    mcpSwitch.dispatchEvent(new Event('sl-change'));

    await element.updateComplete;
    (query(element, 'sl-button[data-action="save-jira-site"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(puts).toHaveLength(1);
      expect(query(element!, '[data-jira-site-success]')?.textContent).toContain('saved');
    });
    expect(puts[0]).toEqual({
      site_url: 'https://other.atlassian.net',
      mcp_enabled: false,
      webhooks_enabled: true,
    });
  });

  it('includes mcp_url in PUT payload when explicitly edited', async () => {
    const puts: Array<Record<string, unknown>> = [];
    element = await mountSite((_url, init) => {
      if (init?.method === 'PUT') {
        const body = JSON.parse(init.body as string) as Record<string, unknown>;
        puts.push(body);
        return jsonResponse({ ...SAMPLE_JIRA_CONFIG, mcp_url: body.mcp_url });
      }
      return jsonResponse(SAMPLE_JIRA_CONFIG);
    });

    const mcpUrlInput = query(element, 'sl-input[data-field="mcp_url"]') as HTMLElement & {
      value: string;
    };
    mcpUrlInput.value = 'https://mcp.custom.example/v2/mcp';
    mcpUrlInput.dispatchEvent(new Event('sl-input'));
    await element.updateComplete;

    (query(element, 'sl-button[data-action="save-jira-site"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(puts).toHaveLength(1);
    });
    expect(puts[0]?.mcp_url).toBe('https://mcp.custom.example/v2/mcp');
  });

  it('includes cloud_id in PUT payload when explicitly overridden', async () => {
    const puts: Array<Record<string, unknown>> = [];
    element = await mountSite((_url, init) => {
      if (init?.method === 'PUT') {
        const body = JSON.parse(init.body as string) as Record<string, unknown>;
        puts.push(body);
        return jsonResponse({ ...SAMPLE_JIRA_CONFIG, cloud_id: body.cloud_id });
      }
      return jsonResponse(SAMPLE_JIRA_CONFIG);
    });

    const cloudInput = query(element, 'sl-input[data-field="cloud_id"]') as HTMLElement & {
      value: string;
    };
    cloudInput.value = 'aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee';
    cloudInput.dispatchEvent(new Event('sl-input'));
    await element.updateComplete;

    (query(element, 'sl-button[data-action="save-jira-site"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(puts).toHaveLength(1);
    });
    expect(puts[0]?.cloud_id).toBe('aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee');
  });

  it('renders cloud_id_error inline when tenant_info resolution fails on save', async () => {
    element = await mountSite((_url, init) => {
      if (init?.method === 'PUT') {
        return jsonResponse({
          ...SAMPLE_JIRA_CONFIG,
          cloud_id: '',
          readiness: { cloud_id_resolved: false },
          cloud_id_error: 'tenant_info returned HTTP 404',
        });
      }
      return jsonResponse(SAMPLE_JIRA_CONFIG);
    });

    (query(element, 'sl-button[data-action="save-jira-site"]') as HTMLElement).click();

    await vi.waitFor(() => {
      const errBanner = query(element!, '[data-jira-cloud-id-error]');
      expect(errBanner).not.toBeNull();
      expect(errBanner!.textContent).toContain('tenant_info returned HTTP 404');
    });
  });

  it('renders inline field validation error on 400 response', async () => {
    element = await mountSite((_url, init) => {
      if (init?.method === 'PUT') {
        return jsonResponse(
          {
            error: {
              code: 'validation_error',
              message: 'site_url must use https',
              details: { field: 'site_url' },
            },
          },
          400
        );
      }
      return jsonResponse(SAMPLE_JIRA_CONFIG);
    });

    (query(element, 'sl-button[data-action="save-jira-site"]') as HTMLElement).click();

    await vi.waitFor(() => {
      const fieldErr = query(element!, '[data-field-error="site_url"]');
      expect(fieldErr).not.toBeNull();
      expect(fieldErr!.textContent).toContain('site_url must use https');
    });
  });

  it('renders read-only when adminStatus lacks hub.jira.update', async () => {
    element = await mountSite(() => jsonResponse(SAMPLE_JIRA_CONFIG), {
      adminStatus: {
        isAdmin: true,
        isSuperAdmin: false,
        permissions: ['hub.integrations.read', 'hub.jira.read'],
      },
    });

    expect(query(element, '[data-jira-site-readonly]')).not.toBeNull();
    expect(query(element, 'sl-button[data-action="save-jira-site"]')).toBeNull();
    expect(query(element, 'sl-input[data-field="site_url"]')?.hasAttribute('disabled')).toBe(true);
  });
});

describe('scion-admin-jira-webhook', () => {
  let element: ScionAdminJiraWebhook | null = null;

  beforeAll(async () => {
    await import('../admin/admin-jira-webhook.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    clearAdminStatus();
    vi.restoreAllMocks();
  });

  async function mountWebhook(
    handler: (url: string | URL | Request, init?: RequestInit) => Promise<Response>,
    opts?: {
      adminStatus?: { isAdmin: boolean; isSuperAdmin: boolean; permissions: string[] } | null;
    }
  ): Promise<ScionAdminJiraWebhook> {
    vi.stubGlobal('fetch', vi.fn(handler));
    const el = document.createElement('scion-admin-jira-webhook') as ScionAdminJiraWebhook;
    if (opts?.adminStatus !== undefined) {
      el.adminStatus = opts.adminStatus;
    }
    document.body.appendChild(el);
    await el.updateComplete;
    await vi.waitFor(() => {
      expect(query(el, '[data-jira-webhook-url]')?.textContent?.trim()).not.toBe('—');
    });
    await el.updateComplete;
    return el;
  }

  it('displays webhook URL, secret status, previous-secret expiry, and no deliveries yet when null', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText },
      configurable: true,
    });

    element = await mountWebhook(() => jsonResponse(SAMPLE_JIRA_CONFIG));

    expect(query(element, '[data-jira-webhook-url]')?.textContent?.trim()).toBe(
      'https://hub.example.com/api/v1/webhooks/jira'
    );
    expect(query(element, '[data-jira-secret-status]')?.textContent).toContain('Secret configured');
    expect(query(element, '[data-jira-previous-secret-expiry]')).not.toBeNull();
    expect(query(element, '[data-jira-last-delivery]')?.textContent?.trim()).toBe(
      'No deliveries yet'
    );

    (query(element, 'sl-button[data-action="copy-webhook-url"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(writeText).toHaveBeenCalledWith('https://hub.example.com/api/v1/webhooks/jira');
    });
  });

  it('confirms rotation, shows the returned secret once with checklist, and drops it on dismiss', async () => {
    let rotateCalls = 0;
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText },
      configurable: true,
    });

    element = await mountWebhook((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (path.endsWith('/api/v1/jira/webhook-secret/rotate') && init?.method === 'POST') {
        rotateCalls += 1;
        return jsonResponse({
          secret: 'one-time-jira-secret-xyz',
          previous_secret_expires_at: '2026-12-01T12:00:00Z',
        });
      }
      return jsonResponse({
        ...SAMPLE_JIRA_CONFIG,
        webhook_secret_set: false,
        previous_secret_expires_at: undefined,
      });
    });

    // Clicking Rotate opens confirmation dialog without calling the rotate endpoint yet.
    (query(element, 'sl-button[data-action="rotate-webhook-secret"]') as HTMLElement).click();
    await element.updateComplete;
    expect(query(element, 'sl-dialog[data-dialog="confirm-rotate-secret"]')).not.toBeNull();
    expect(rotateCalls).toBe(0);

    // Confirming calls POST /api/v1/jira/webhook-secret/rotate and reveals the secret once.
    (query(element, 'sl-button[data-action="confirm-rotate-secret"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(rotateCalls).toBe(1);
      expect(query(element!, '[data-jira-rotated-secret-value]')?.textContent?.trim()).toBe(
        'one-time-jira-secret-xyz'
      );
    });

    expect(shadowText(element)).toContain('Paste into Jira → System → Webhooks');
    expect(query(element, '[data-jira-webhook-checklist]')).not.toBeNull();

    // Copy secret button copies the secret.
    (query(element, 'sl-button[data-action="copy-rotated-secret"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(writeText).toHaveBeenCalledWith('one-time-jira-secret-xyz');
    });

    // Dismiss clears the secret from DOM and component state.
    (query(element, 'sl-button[data-action="dismiss-rotated-secret"]') as HTMLElement).click();
    await element.updateComplete;
    expect(query(element, '[data-jira-rotated-secret]')).toBeNull();
    expect(shadowText(element)).not.toContain('one-time-jira-secret-xyz');
    expect((element as unknown as { rotatedSecret: string | null }).rotatedSecret).toBeNull();
  });

  it('drops the rotated secret from component state when disconnected (navigated away)', async () => {
    element = await mountWebhook((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (path.endsWith('/api/v1/jira/webhook-secret/rotate') && init?.method === 'POST') {
        return jsonResponse({ secret: 'ephemeral-secret-abc' });
      }
      return jsonResponse(SAMPLE_JIRA_CONFIG);
    });

    (query(element, 'sl-button[data-action="rotate-webhook-secret"]') as HTMLElement).click();
    await element.updateComplete;
    (query(element, 'sl-button[data-action="confirm-rotate-secret"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(query(element!, '[data-jira-rotated-secret-value]')?.textContent?.trim()).toBe(
        'ephemeral-secret-abc'
      );
    });

    // Simulate navigating away (disconnecting from DOM).
    element.remove();
    expect((element as unknown as { rotatedSecret: string | null }).rotatedSecret).toBeNull();
  });

  it('renders read-only without rotate button when adminStatus lacks hub.jira.update', async () => {
    element = await mountWebhook(() => jsonResponse(SAMPLE_JIRA_CONFIG), {
      adminStatus: {
        isAdmin: true,
        isSuperAdmin: false,
        permissions: ['hub.integrations.read', 'hub.jira.read'],
      },
    });

    expect(query(element, '[data-jira-webhook-readonly]')).not.toBeNull();
    expect(query(element, 'sl-button[data-action="rotate-webhook-secret"]')).toBeNull();
  });

  it('shows webhooks_enabled status badge for both enabled and disabled states', async () => {
    element = await mountWebhook(() =>
      jsonResponse({
        ...SAMPLE_JIRA_CONFIG,
        webhooks_enabled: true,
      })
    );
    const enabledBadge = query(element, '[data-jira-webhooks-enabled-status]');
    expect(enabledBadge?.textContent?.trim()).toBe('Webhooks enabled');
    expect(enabledBadge?.getAttribute('variant')).toBe('success');

    element.remove();
    element = await mountWebhook(() =>
      jsonResponse({
        ...SAMPLE_JIRA_CONFIG,
        webhooks_enabled: false,
      })
    );
    const disabledBadge = query(element, '[data-jira-webhooks-enabled-status]');
    expect(disabledBadge?.textContent?.trim()).toBe('Webhooks disabled');
    expect(disabledBadge?.getAttribute('variant')).toBe('neutral');
  });

  it('renders populated last_delivery_at and semantic last_delivery_result badges (and safe fallback for unknown)', async () => {
    const cases: Array<{ result: string; expectedTag: string; expectedVariant?: string }> = [
      { result: 'queued', expectedTag: 'SL-BADGE', expectedVariant: 'success' },
      { result: 'duplicate', expectedTag: 'SL-BADGE', expectedVariant: 'neutral' },
      { result: 'skipped', expectedTag: 'SL-BADGE', expectedVariant: 'neutral' },
      { result: 'ignored', expectedTag: 'SL-BADGE', expectedVariant: 'neutral' },
      { result: 'unknown_installation', expectedTag: 'SL-BADGE', expectedVariant: 'warning' },
      { result: 'no_project', expectedTag: 'SL-BADGE', expectedVariant: 'warning' },
      { result: 'error', expectedTag: 'SL-BADGE', expectedVariant: 'danger' },
      { result: 'unexpected_custom_code', expectedTag: 'SPAN' },
    ];

    for (const tc of cases) {
      element?.remove();
      element = await mountWebhook(() =>
        jsonResponse({
          ...SAMPLE_JIRA_CONFIG,
          readiness: {
            cloud_id_resolved: true,
            last_delivery_at: '2026-12-05T15:30:00Z',
            last_delivery_result: tc.result,
          },
        })
      );

      const deliveryEl = query(element, '[data-jira-last-delivery]');
      expect(deliveryEl?.textContent).not.toContain('No deliveries yet');
      const resultEl = query(element, '[data-jira-last-delivery-result]');
      expect(resultEl).not.toBeNull();
      expect(resultEl?.tagName).toBe(tc.expectedTag);
      expect(resultEl?.textContent?.trim()).toBe(tc.result);
      if (tc.expectedVariant) {
        expect(resultEl?.getAttribute('variant')).toBe(tc.expectedVariant);
      }
    }
  });

  it('refreshes webhook readiness from GET /api/v1/jira when Refresh is clicked', async () => {
    let fetchCount = 0;
    element = await mountWebhook(() => {
      fetchCount += 1;
      if (fetchCount === 1) {
        return jsonResponse({
          ...SAMPLE_JIRA_CONFIG,
          readiness: { cloud_id_resolved: true },
        });
      }
      return jsonResponse({
        ...SAMPLE_JIRA_CONFIG,
        readiness: {
          cloud_id_resolved: true,
          last_delivery_at: '2026-12-05T16:10:00Z',
          last_delivery_result: 'queued',
        },
      });
    });

    expect(query(element, '[data-jira-last-delivery]')?.textContent?.trim()).toBe(
      'No deliveries yet'
    );
    expect(fetchCount).toBe(1);

    (query(element, 'sl-button[data-action="refresh-webhook-status"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(fetchCount).toBe(2);
      const badge = query(element!, '[data-jira-last-delivery-result]');
      expect(badge?.textContent?.trim()).toBe('queued');
      expect(badge?.getAttribute('variant')).toBe('success');
    });
  });
});
