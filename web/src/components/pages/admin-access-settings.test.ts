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

import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { describe, it, expect, beforeAll, afterEach, vi } from 'vitest';
import type { ScionPageAdminAccessSettings } from './admin-access-settings.js';
import type { ScionPageAdminServerConfig } from './admin-server-config.js';
import { SERVER_CONFIG_LAYOUT } from './admin-server-config.js';
import { filterPayloadToScope } from '../../shared/settings-dirty.js';
import { clearAdminStatus } from '../../client/admin-status.js';
import { sectionPathsFromSchema } from '../../shared/settings-save-errors.js';
import {
  NAV_PERMISSION_MAP,
  ROUTE_PERMISSION_MAP,
  hasAnyPermission,
} from '../../lib/admin-permissions.js';
import {
  MULTI_IDENTITY_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
} from '../../utils/feature-flags.js';

/**
 * Schema fixture matching `pkg/config/opsettings/registry.go`:
 * `server.hub.admin_emails` belongs to the `access` section (alongside
 * `user_access_mode`, `default_user_role`, and `authorized_domains`), while
 * `endpoints` owns `public_url`, `hub_name`, `content_url`, `image_registry`,
 * and `monitoring_dashboard_url`.
 */
const SCHEMA_RESPONSE = {
  sections: {
    access: {
      koanf_paths: [
        'server.hub.admin_emails',
        'server.auth.user_access_mode',
        'server.auth.default_user_role',
        'server.auth.authorized_domains',
        'server.auth.allow_self_service_merge',
      ],
    },
    endpoints: {
      koanf_paths: [
        'server.hub.public_url',
        'server.hub.hub_name',
        'server.hub.content_url',
        'server.hub.content_url_allow_same_site',
        'image_registry',
        'server.hub.monitoring_dashboard_url',
      ],
    },
    agent_secrets: {
      koanf_paths: ['agent_secrets.user_scope_only'],
    },
    broker_policy: {
      koanf_paths: ['broker_policy.admin_managed_only'],
    },
    gcp_iam: {
      koanf_paths: ['server.hub.gcp_iam_check_mode', 'server.hub.gcp_iam_deny_unknown_policy'],
    },
    runtimes: { koanf_paths: ['runtimes'] },
    profiles: { koanf_paths: ['profiles'] },
    harness_configs: { koanf_paths: ['harness_configs'] },
  },
  layer1_keys: [
    'server.hub.admin_emails',
    'server.auth.user_access_mode',
    'server.auth.default_user_role',
    'server.auth.authorized_domains',
    'server.auth.allow_self_service_merge',
    'server.hub.public_url',
    'image_registry',
    'agent_secrets.user_scope_only',
    'broker_policy.admin_managed_only',
    'server.hub.gcp_iam_check_mode',
    'server.hub.gcp_iam_deny_unknown_policy',
    'runtimes',
    'profiles',
    'harness_configs',
  ],
};

function makeConfig(overrides: Record<string, unknown> = {}) {
  return {
    schema_version: '1',
    active_profile: 'local',
    image_registry: 'ghcr.io/example',
    scion_version: '0.4.0-test',
    scion_commit: 'abc1234',
    settings_tier: 'db',
    layer0_editable: false,
    section_metadata: {
      access: { source: 'db', origin: 'managed', revision: 4 },
      endpoints: { source: 'db', origin: 'managed', revision: 5 },
      agent_secrets: { source: 'db', revision: 1 },
      broker_policy: { source: 'db', revision: 1 },
      gcp_iam: { source: 'db', revision: 2 },
    },
    server: {
      mode: 'production',
      log_level: 'info',
      hub: {
        port: 9810,
        host: '0.0.0.0',
        public_url: 'https://hub.example.com',
        admin_emails: ['admin@example.com'],
        gcp_iam_check_mode: 'enforce',
        gcp_iam_deny_unknown_policy: 'fail-open',
      },
      auth: {
        user_access_mode: 'domain_restricted',
        default_user_role: 'member',
        authorized_domains: ['example.com'],
        dev_mode: false,
      },
    },
    agent_secrets: { user_scope_only: false },
    broker_policy: { admin_managed_only: false },
    telemetry: {
      enabled: true,
      cloud: { enabled: true, endpoint: 'otel.internal:4317' },
      hub: { enabled: true, report_interval: '30s' },
    },
    runtimes: {},
    profiles: {},
    harness_configs: {},
    ...overrides,
  };
}

interface FetchOpts {
  onPut?: (body: Record<string, unknown>) => { status: number; body: Record<string, unknown> };
  onDeleteSection?: (section: string) => { status: number; body: Record<string, unknown> };
}

function makeFetchHandler(config: Record<string, unknown>, opts: FetchOpts = {}) {
  return (url: string | URL | Request, init?: RequestInit): Promise<Response> => {
    const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;

    if (path.includes('/api/v1/admin/server-config/sections/') && init?.method === 'DELETE') {
      const section = path.split('/sections/')[1]?.split('?')[0] ?? '';
      const res = opts.onDeleteSection
        ? opts.onDeleteSection(section)
        : { status: 200, body: { reset: true } };
      return Promise.resolve(
        new Response(JSON.stringify(res.body), {
          status: res.status,
          headers: { 'Content-Type': 'application/json' },
        })
      );
    }

    if (
      init?.method === 'PUT' &&
      path.includes('/api/v1/admin/server-config') &&
      !path.includes('/schema')
    ) {
      const reqBody = JSON.parse(init.body as string) as Record<string, unknown>;
      const res = opts.onPut
        ? opts.onPut(reqBody)
        : { status: 200, body: { config, reload: { applied: true, applied_keys: [] } } };
      return Promise.resolve(
        new Response(JSON.stringify(res.body), {
          status: res.status,
          headers: { 'Content-Type': 'application/json' },
        })
      );
    }

    if (path.includes('/api/v1/admin/server-config/schema')) {
      return Promise.resolve(
        new Response(JSON.stringify(SCHEMA_RESPONSE), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      );
    }

    if (path.includes('/api/v1/admin/server-config')) {
      return Promise.resolve(
        new Response(JSON.stringify(config), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      );
    }

    if (path.includes('/api/v1/admin/messaging')) {
      return Promise.resolve(
        new Response(JSON.stringify({ cross_project_messaging_enabled: false, revision: 2 }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      );
    }

    return Promise.resolve(
      new Response(JSON.stringify({}), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
  };
}

async function flush(el: HTMLElement): Promise<void> {
  for (let i = 0; i < 6; i++) {
    await new Promise((r) => setTimeout(r, 0));
    await (el as unknown as { updateComplete: Promise<boolean> }).updateComplete;
  }
}

describe('Access Settings permissions and filterPayloadToScope', () => {
  it('registers Access Settings permissions in NAV_PERMISSION_MAP and ROUTE_PERMISSION_MAP', () => {
    expect(NAV_PERMISSION_MAP['/admin/access-settings']).toEqual(['hub.config.read']);
    expect(ROUTE_PERMISSION_MAP['scion-page-admin-access-settings']).toEqual(['hub.config.read']);
  });

  it('registers Access Settings route and ADMIN_ROUTES guard in client/main.ts', () => {
    const mainSrc = readFileSync(resolve(process.cwd(), 'src/client/main.ts'), 'utf8');
    expect(mainSrc).toMatch(
      /pattern:\s*\/\^\\\/admin\\\/access-settings\$\/,[\s\S]*?tag:\s*'scion-page-admin-access-settings'/
    );
    const adminRoutesMatch = mainSrc.match(/const ADMIN_ROUTES\s*=\s*new Set\(\[([\s\S]*?)\]\);/);
    expect(adminRoutesMatch).not.toBeNull();
    expect(adminRoutesMatch![1]).toContain("'scion-page-admin-access-settings'");
  });

  it('denies route access to users without hub.config.read and allows holders', () => {
    const required = ROUTE_PERMISSION_MAP['scion-page-admin-access-settings'];
    expect(
      hasAnyPermission(
        {
          isAdmin: false,
          isSuperAdmin: false,
          permissions: ['user.read', 'group.read'],
        },
        required
      )
    ).toBe(false);

    expect(
      hasAnyPermission(
        {
          isAdmin: false,
          isSuperAdmin: false,
          permissions: ['hub.config.read'],
        },
        required
      )
    ).toBe(true);
  });

  it('filters payload keys and expected_revisions to Access Settings keys only', () => {
    const full = {
      active_profile: 'local',
      image_registry: 'ghcr.io/example',
      agent_secrets: { user_scope_only: true },
      broker_policy: { admin_managed_only: false },
      server: {
        mode: 'production',
        hub: {
          port: 9810,
          public_url: 'https://hub.example.com',
          admin_emails: ['ops@example.com'],
          gcp_iam_check_mode: 'enforce',
        },
        auth: {
          user_access_mode: 'invite_only',
          default_user_role: 'viewer',
          authorized_domains: ['example.com'],
        },
      },
      telemetry: {
        enabled: true,
        cloud: { endpoint: 'otel.internal:4317' },
      },
      expected_revisions: {
        access: 4,
        endpoints: 5,
        agent_secrets: 1,
        broker_policy: 1,
        gcp_iam: 2,
      },
    };

    const accessKeys = SERVER_CONFIG_LAYOUT.access.flatMap((t) =>
      t.sections.flatMap((s) => s.payloadKeys)
    );
    const filtered = filterPayloadToScope(
      full,
      accessKeys,
      sectionPathsFromSchema(SCHEMA_RESPONSE)
    );

    expect(filtered).toEqual({
      agent_secrets: { user_scope_only: true },
      broker_policy: { admin_managed_only: false },
      server: {
        hub: {
          admin_emails: ['ops@example.com'],
          gcp_iam_check_mode: 'enforce',
        },
        auth: {
          user_access_mode: 'invite_only',
          default_user_role: 'viewer',
          authorized_domains: ['example.com'],
        },
      },
      expected_revisions: {
        access: 4,
        agent_secrets: 1,
        broker_policy: 1,
        gcp_iam: 2,
      },
    });
  });
});

describe('scion-page-admin-access-settings', () => {
  let accessEl: ScionPageAdminAccessSettings | null = null;
  let configEl: ScionPageAdminServerConfig | null = null;

  beforeAll(async () => {
    await import('./admin-access-settings.js');
  });

  afterEach(() => {
    accessEl?.remove();
    accessEl = null;
    configEl?.remove();
    configEl = null;
    clearAdminStatus();
    vi.restoreAllMocks();
  });

  async function mountAccess(
    config: Record<string, unknown> = makeConfig(),
    opts: FetchOpts = {}
  ): Promise<ScionPageAdminAccessSettings> {
    clearAdminStatus();
    vi.stubGlobal('fetch', vi.fn(makeFetchHandler(config, opts)));
    const el = document.createElement(
      'scion-page-admin-access-settings'
    ) as ScionPageAdminAccessSettings;
    document.body.appendChild(el);
    await flush(el);
    accessEl = el;
    return el;
  }

  async function mountServerConfig(
    config: Record<string, unknown> = makeConfig(),
    opts: FetchOpts = {}
  ): Promise<ScionPageAdminServerConfig> {
    clearAdminStatus();
    vi.stubGlobal('fetch', vi.fn(makeFetchHandler(config, opts)));
    const el = document.createElement(
      'scion-page-admin-server-config'
    ) as ScionPageAdminServerConfig;
    document.body.appendChild(el);
    await flush(el);
    configEl = el;
    return el;
  }

  it('renders Access Settings tabs, sections, Federation link card, and no version header or moved notice', async () => {
    const el = await mountAccess();
    const root = el.shadowRoot!;

    expect(root.querySelector('h1')?.textContent?.trim()).toBe('Access Settings');
    expect(root.querySelector('.version-line')).toBeNull();
    expect(root.querySelector('[data-moved-settings-notice]')).toBeNull();

    const tabs = Array.from(root.querySelectorAll('sl-tab[slot="nav"]')).map((t) =>
      t.getAttribute('panel')
    );
    expect(tabs).toEqual(['signin', 'agent-access', 'gcp-identity']);

    const signinPanel = root.querySelector('sl-tab-panel[name="signin"]')!;
    expect(signinPanel.textContent).toContain('User Access Mode');
    expect(signinPanel.textContent).toContain('Admin Emails');
    expect(signinPanel.textContent).toContain('OAuth Providers');
    expect(signinPanel.textContent).toContain('Development Auth');
    const fedCard = signinPanel.querySelector('[data-federation-link-card]');
    expect(fedCard).not.toBeNull();
    expect(fedCard!.querySelector('sl-button[href="/admin/federation"]')).not.toBeNull();

    const agentPanel = root.querySelector('sl-tab-panel[name="agent-access"]')!;
    expect(agentPanel.textContent).toContain('Agent Secrets');
    expect(agentPanel.textContent).toContain('Cross-Project Agent Messaging');

    const gcpPanel = root.querySelector('sl-tab-panel[name="gcp-identity"]')!;
    expect(gcpPanel.textContent).toContain('IAM Permission Checking');
    expect(gcpPanel.textContent).toContain('GCP Service Account Minting');
  });

  it('removes Access Settings sections from Server Config and shows moved hints/notice', async () => {
    const el = await mountServerConfig();
    const root = el.shadowRoot!;

    const tabs = Array.from(root.querySelectorAll('sl-tab[slot="nav"]')).map((t) =>
      t.getAttribute('panel')
    );
    expect(tabs).not.toContain('auth');
    expect(tabs).not.toContain('gcp-identity');

    const notice = root.querySelector('[data-moved-settings-notice]');
    expect(notice).not.toBeNull();
    expect(notice!.querySelector('a[href="/admin/access-settings"]')).not.toBeNull();

    const adminEmailsHint = root.querySelector('[data-admin-emails-moved-hint]');
    expect(adminEmailsHint).not.toBeNull();
    expect(adminEmailsHint!.querySelector('a[href="/admin/access-settings"]')).not.toBeNull();
    expect(root.textContent).not.toContain('Cross-Project Agent Messaging');
    expect(root.textContent).not.toContain('IAM Permission Checking');
  });

  it('only fetches loaders needed by Access Settings', async () => {
    await mountAccess();
    const urls = vi
      .mocked(fetch)
      .mock.calls.map(([u]) => (typeof u === 'string' ? u : u instanceof URL ? u.href : u.url));

    expect(urls.some((u) => u.includes('/api/v1/admin/server-config'))).toBe(true);
    expect(urls.some((u) => u.includes('/api/v1/admin/messaging'))).toBe(true);
    expect(urls.some((u) => u.includes('/api/v1/admin/maintenance/update-status'))).toBe(false);
    expect(urls.some((u) => u.includes('/api/v1/admin/project-defaults'))).toBe(false);
    expect(urls.some((u) => u.includes('/api/v1/harness-configs'))).toBe(false);
    expect(urls.some((u) => u.includes('/api/v1/runtime-brokers'))).toBe(false);
    expect(urls.some((u) => u.includes('/api/v1/gcp-service-accounts'))).toBe(false);
  });

  it('DB-mode key-level isolation: Access Settings sends only access keys and Server Config sends only endpoints keys', async () => {
    let accessSent: Record<string, unknown> | null = null;
    const access = await mountAccess(makeConfig(), {
      onPut: (body) => {
        accessSent = body;
        return { status: 200, body: { config: makeConfig(), reload: { applied: true } } };
      },
    });
    (access as unknown as { hubAdminEmails: string }).hubAdminEmails =
      'admin@example.com, ops@example.com';
    await (access as unknown as { handleSave(): Promise<void> }).handleSave();

    expect(accessSent).not.toBeNull();
    expect(accessSent!.expected_revisions).toEqual({ access: 4 });
    const accessServer = accessSent!.server as Record<string, Record<string, unknown>>;
    expect(accessServer.hub.admin_emails).toEqual(['admin@example.com', 'ops@example.com']);
    expect(accessServer.hub).not.toHaveProperty('public_url');
    expect(accessServer.hub).not.toHaveProperty('port');
    expect(accessSent).not.toHaveProperty('image_registry');

    let scSent: Record<string, unknown> | null = null;
    const sc = await mountServerConfig(makeConfig(), {
      onPut: (body) => {
        scSent = body;
        return { status: 200, body: { config: makeConfig(), reload: { applied: true } } };
      },
    });
    (sc as unknown as { hubPublicUrl: string }).hubPublicUrl = 'https://hub2.example.com';
    await (sc as unknown as { handleSave(): Promise<void> }).handleSave();

    expect(scSent).not.toBeNull();
    expect(scSent!.expected_revisions).toEqual({ endpoints: 5 });
    const scServer = scSent!.server as Record<string, Record<string, unknown>>;
    expect(scServer.hub.public_url).toBe('https://hub2.example.com');
    expect(scServer.hub).not.toHaveProperty('admin_emails');
    expect(scServer).not.toHaveProperty('auth');
  });

  it('file-mode save on Access Settings does not rewrite telemetry or Server Config keys', async () => {
    let sentBody: Record<string, unknown> | null = null;
    const fileConfig = makeConfig({ settings_tier: 'file' });
    const el = await mountAccess(fileConfig, {
      onPut: (body) => {
        sentBody = body;
        return { status: 200, body: { config: fileConfig, reload: { applied: true } } };
      },
    });

    (el as unknown as { hubAdminEmails: string }).hubAdminEmails = 'new-admin@example.com';
    await (el as unknown as { handleSave(): Promise<void> }).handleSave();

    expect(sentBody).not.toBeNull();
    expect(sentBody).not.toHaveProperty('telemetry');
    expect(sentBody).not.toHaveProperty('active_profile');
    expect(sentBody).not.toHaveProperty('image_registry');
    expect(sentBody).not.toHaveProperty('runtimes');
    expect(sentBody).not.toHaveProperty('profiles');
    expect(sentBody).not.toHaveProperty('harness_configs');

    const server = (sentBody!.server ?? {}) as Record<string, Record<string, unknown>>;
    expect(server).not.toHaveProperty('mode');
    expect(server).not.toHaveProperty('database');
    expect(server).not.toHaveProperty('broker');
    expect(server.hub).not.toHaveProperty('port');
    expect(server.hub).not.toHaveProperty('public_url');
    expect(server.hub.admin_emails).toEqual(['new-admin@example.com']);
  });

  it('does not block Access Settings save when a harness-config entry has invalid JSON', async () => {
    let saved = false;
    const el = await mountAccess(makeConfig(), {
      onPut: () => {
        saved = true;
        return { status: 200, body: { config: makeConfig(), reload: { applied: true } } };
      },
    });

    (el as unknown as { harnessConfigErrors: Record<string, string> }).harnessConfigErrors = {
      broken: 'Unexpected token',
    };
    el.requestUpdate();
    await flush(el);

    const saveBtn = el.shadowRoot!.querySelector('.actions sl-button[variant="primary"]');
    expect(saveBtn?.hasAttribute('disabled')).toBe(false);
    expect(el.shadowRoot!.textContent).not.toContain('Cannot save');

    (el as unknown as { hubAdminEmails: string }).hubAdminEmails = 'a@example.com';
    await (el as unknown as { handleSave(): Promise<void> }).handleSave();
    expect(saved).toBe(true);
  });

  it('resets User Access Mode via the rendered Reset to bootstrap button and warns about Admin Emails before confirming', async () => {
    let resetSection: string | null = null;
    const el = await mountAccess(makeConfig(), {
      onDeleteSection: (sec) => {
        resetSection = sec;
        return { status: 200, body: { reset: true } };
      },
    });

    const root = el.shadowRoot!;
    const signinPanel = root.querySelector('sl-tab-panel[name="signin"]')!;
    const userAccessSection = Array.from(signinPanel.querySelectorAll('.section')).find((s) =>
      s.textContent?.includes('User Access Mode')
    );
    expect(userAccessSection).toBeDefined();

    const resetTrigger = Array.from(userAccessSection!.querySelectorAll('sl-button')).find((b) =>
      b.textContent?.includes('Reset to bootstrap')
    ) as HTMLElement | undefined;
    expect(resetTrigger).toBeDefined();

    resetTrigger!.click();
    await flush(el);

    const dialog = root.querySelector('sl-dialog[label="Reset to Bootstrap"]');
    expect(dialog).not.toBeNull();
    const dialogText = dialog!.querySelector('.reset-confirm-text')?.textContent ?? '';
    expect(dialogText).toContain('User Access Mode');
    expect(dialogText).toContain('Default User Role');
    expect(dialogText).toContain('Admin Emails');
    expect(dialogText).toContain('Authorized Domains');
    expect(resetSection).toBeNull();

    const confirmBtn = Array.from(dialog!.querySelectorAll('sl-button')).find(
      (b) => b.textContent?.trim() === 'Reset'
    ) as HTMLElement | undefined;
    expect(confirmBtn).toBeDefined();
    confirmBtn!.click();
    await flush(el);

    expect(resetSection).toBe('access');
  });

  it('allows concurrent saves of Admin Emails (access) and Hub API Server (endpoints), and returns 409 on concurrent access edits', async () => {
    const revisions: Record<string, number> = { access: 4, endpoints: 5 };
    const storedAccess: Record<string, unknown> = {
      admin_emails: ['admin@example.com'],
      user_access_mode: 'domain_restricted',
    };

    const putHandler = (body: Record<string, unknown>) => {
      const expected = (body.expected_revisions ?? {}) as Record<string, number>;
      for (const [sec, rev] of Object.entries(expected)) {
        if (revisions[sec] !== rev) {
          return {
            status: 409,
            body: {
              error: {
                code: 'revision_conflict',
                message: `Section ${sec} was modified`,
                details: {
                  conflicted: { section: sec, expected: rev, current: revisions[sec] },
                  applied: {},
                  unchanged_revisions: {},
                },
              },
            },
          };
        }
      }
      for (const sec of Object.keys(expected)) {
        revisions[sec] = (revisions[sec] ?? 0) + 1;
      }
      const srv = body.server as Record<string, Record<string, unknown>> | undefined;
      if (srv?.hub?.admin_emails) storedAccess.admin_emails = srv.hub.admin_emails;
      if (srv?.auth?.user_access_mode) storedAccess.user_access_mode = srv.auth.user_access_mode;
      return { status: 200, body: { config: makeConfig(), reload: { applied: true } } };
    };

    const sc = await mountServerConfig(makeConfig(), { onPut: putHandler });
    const accessA = document.createElement(
      'scion-page-admin-access-settings'
    ) as ScionPageAdminAccessSettings;
    document.body.appendChild(accessA);
    await flush(accessA);
    accessEl = accessA;

    const accessB = document.createElement(
      'scion-page-admin-access-settings'
    ) as ScionPageAdminAccessSettings;
    document.body.appendChild(accessB);
    await flush(accessB);

    try {
      // Browser 1 saves Hub API Server on Server Config (endpoints: 5 -> 6).
      (sc as unknown as { hubPublicUrl: string }).hubPublicUrl = 'https://new.example.com';
      await (sc as unknown as { handleSave(): Promise<void> }).handleSave();
      expect(revisions.endpoints).toBe(6);

      // Browser 2 saves Admin Emails on Access Settings (access: 4 -> 5) without colliding with endpoints.
      (accessA as unknown as { hubAdminEmails: string }).hubAdminEmails =
        'admin@example.com, second@example.com';
      await (accessA as unknown as { handleSave(): Promise<void> }).handleSave();
      expect(revisions.access).toBe(5);
      expect(storedAccess.admin_emails).toEqual(['admin@example.com', 'second@example.com']);

      // Browser 3 edits User Access Mode on Access Settings at stale revision 4 -> 409, no overwrite.
      (accessB as unknown as { authUserAccessMode: string }).authUserAccessMode = 'invite_only';
      await (accessB as unknown as { handleSave(): Promise<void> }).handleSave();
      await flush(accessB);

      expect(accessB.shadowRoot!.querySelector('.conflict-banner')).not.toBeNull();
      expect(revisions.access).toBe(5);
      expect(storedAccess.user_access_mode).toBe('domain_restricted');
    } finally {
      accessB.remove();
    }
  });

  it('scopes env-override banners for Admin Emails and Public URL to their respective pages', async () => {
    const cfg = makeConfig({
      env_overrides: ['server.hub.admin_emails', 'server.hub.public_url'],
    });

    const access = await mountAccess(cfg);
    const accessBanner =
      access.shadowRoot!.querySelector('.env-override-banner')?.textContent ?? '';
    expect(accessBanner).toContain('Admin Emails');
    expect(accessBanner).not.toContain('Public URL');

    const sc = await mountServerConfig(cfg);
    const scBanner = sc.shadowRoot!.querySelector('.env-override-banner')?.textContent ?? '';
    expect(scBanner).toContain('Public URL');
    expect(scBanner).not.toContain('Admin Emails');
  });

  it('hides allow_self_service_merge toggle while hub.multi_identity is off and saves when on', async () => {
    try {
      setFeatureFlag(MULTI_IDENTITY_FLAG, false);
      const offEl = await mountAccess(makeConfig());
      expect(
        offEl.shadowRoot!.querySelector('[data-testid="allow-self-service-merge-field"]')
      ).toBeNull();
      offEl.remove();
      accessEl = null;

      setFeatureFlag(MULTI_IDENTITY_FLAG, true);
      let savedBody: Record<string, unknown> | null = null;
      const onEl = await mountAccess(makeConfig(), {
        onPut: (body) => {
          savedBody = body;
          return { status: 200, body: { status: 'saved' } };
        },
      });
      const field = onEl.shadowRoot!.querySelector(
        '[data-testid="allow-self-service-merge-field"]'
      );
      expect(field).not.toBeNull();
      const sw = field!.querySelector('sl-switch') as HTMLElement & { checked: boolean };
      expect(sw).not.toBeNull();
      // Default is true when unset.
      expect(sw.hasAttribute('checked')).toBe(true);

      // Toggle off and save.
      sw.checked = false;
      sw.dispatchEvent(new CustomEvent('sl-change', { bubbles: true }));
      await flush(onEl);
      await (onEl as unknown as { handleSave(): Promise<void> }).handleSave();

      const auth = (savedBody as { server?: { auth?: Record<string, unknown> } } | null)?.server
        ?.auth;
      expect(auth?.allow_self_service_merge).toBe(false);
    } finally {
      resetServerFlagStateForTests();
      delete window.__SCION_FEATURES__;
    }
  });
});
