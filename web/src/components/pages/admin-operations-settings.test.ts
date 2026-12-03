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

import { describe, it, expect, beforeAll, afterEach, vi } from 'vitest';
import type { ScionPageAdminOperationsSettings } from './admin-operations-settings.js';
import type { ScionPageAdminServerConfig } from './admin-server-config.js';
import { SERVER_CONFIG_LAYOUT, type ServerConfigScope } from './admin-server-config.js';
import { clearAdminStatus } from '../../client/admin-status.js';
import { stateManager } from '../../client/state.js';
import { filterPayloadToScope, payloadLeaves } from '../../shared/settings-dirty.js';
import { sectionPathsFromSchema } from '../../shared/settings-save-errors.js';
import { NAV_PERMISSION_MAP, ROUTE_PERMISSION_MAP } from '../../lib/admin-permissions.js';

const SCHEMA_RESPONSE = {
  sections: {
    lifecycle: {
      koanf_paths: [
        'server.hub.auto_suspend_stalled',
        'server.hub.stalled_threshold',
        'server.hub.auto_suspend_idle',
        'server.hub.idle_suspend_after',
        'server.hub.soft_delete_retention',
        'server.hub.soft_delete_retain_files',
        'server.hub.start_claim_lease_ttl',
        'server.hub.start_max_duration',
        'server.hub.start_unconfirmed_hold',
        'server.hub.start_create_unconfirmed_hold',
      ],
    },
    access: {
      koanf_paths: [
        'server.hub.admin_emails',
        'server.auth.user_access_mode',
        'server.auth.default_user_role',
        'server.auth.authorized_domains',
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
    hub_observability: {
      koanf_paths: [
        'server.hub.observability.metrics_enabled',
        'server.hub.observability.tracing_enabled',
      ],
    },
    telemetry: {
      koanf_paths: [
        'telemetry.enabled',
        'telemetry.enforced',
        'telemetry.trajectory.allow_project_opt_out',
        'telemetry.cloud.enabled',
        'telemetry.cloud.endpoint',
        'telemetry.cloud.protocol',
        'telemetry.cloud.provider',
        'telemetry.cloud.gcp_project_id',
        'telemetry.hub.enabled',
        'telemetry.hub.report_interval',
      ],
    },
    runtimes: { koanf_paths: ['runtimes'] },
    profiles: { koanf_paths: ['profiles'] },
    harness_configs: { koanf_paths: ['harness_configs'] },
  },
  layer1_keys: [
    'server.hub.auto_suspend_stalled',
    'server.hub.stalled_threshold',
    'server.hub.auto_suspend_idle',
    'server.hub.idle_suspend_after',
    'server.hub.soft_delete_retention',
    'server.hub.soft_delete_retain_files',
    'server.hub.start_claim_lease_ttl',
    'server.hub.start_max_duration',
    'server.hub.start_unconfirmed_hold',
    'server.hub.start_create_unconfirmed_hold',
    'server.hub.public_url',
    'server.hub.admin_emails',
    'image_registry',
    'server.hub.observability.metrics_enabled',
    'server.hub.observability.tracing_enabled',
    'telemetry.enabled',
    'telemetry.cloud.enabled',
    'telemetry.cloud.endpoint',
    'telemetry.cloud.protocol',
    'telemetry.cloud.provider',
    'telemetry.cloud.gcp_project_id',
    'telemetry.hub.enabled',
    'telemetry.hub.report_interval',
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
      lifecycle: { source: 'db', revision: 2 },
      endpoints: { source: 'db', revision: 5 },
      telemetry: { source: 'db', revision: 3 },
      hub_observability: { source: 'db', revision: 1 },
    },
    server: {
      mode: 'production',
      log_level: 'info',
      hub: {
        port: 9810,
        host: '0.0.0.0',
        public_url: 'https://hub.example.com',
        soft_delete_retention: '72h',
        soft_delete_retain_files: false,
        auto_suspend_stalled: false,
        stalled_threshold: '5m',
        auto_suspend_idle: false,
        idle_suspend_after: '15m',
      },
      auth: {
        user_access_mode: 'open',
        default_user_role: 'member',
      },
    },
    telemetry: {
      enabled: true,
      cloud: { enabled: true, endpoint: 'otel.internal:4317', protocol: 'grpc', provider: 'gcp' },
      hub: { enabled: true, report_interval: '30s' },
    },
    runtimes: {},
    profiles: {},
    harness_configs: {},
    ...overrides,
  };
}

interface FetchOpts {
  adminStatus?: { isAdmin: boolean; isSuperAdmin: boolean; permissions: string[] };
  onPut?: (body: Record<string, unknown>) => { status: number; body: Record<string, unknown> };
  onDeleteSection?: (section: string) => { status: number; body: Record<string, unknown> };
}

function makeFetchHandler(config: Record<string, unknown>, opts: FetchOpts = {}) {
  const adminStatus = opts.adminStatus ?? {
    isAdmin: true,
    isSuperAdmin: true,
    permissions: ['hub.config.read', 'hub.config.update', 'hub.experiments.update'],
  };

  return (url: string | URL | Request, init?: RequestInit): Promise<Response> => {
    const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;

    if (path.includes('/api/v1/auth/admin-status')) {
      return Promise.resolve(
        new Response(JSON.stringify(adminStatus), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      );
    }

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

    if (path.includes('/api/v1/admin/maintenance/update-status')) {
      return Promise.resolve(
        new Response(
          JSON.stringify({
            current: { version: 'v0.4.0-test', commit: 'abc1234', buildTime: '' },
            channel: { effective: 'nightly', configured: 'nightly', source: 'default' },
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );
    }

    if (path.includes('/api/v1/admin/experiments')) {
      return Promise.resolve(
        new Response(JSON.stringify({ experiments: [], revision: 1 }), {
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

describe('SERVER_CONFIG_LAYOUT coverage and filterPayloadToScope', () => {
  it('assigns every section id exactly once across all scopes', () => {
    const seen = new Map<string, ServerConfigScope>();
    for (const [scope, tabs] of Object.entries(SERVER_CONFIG_LAYOUT) as Array<
      [ServerConfigScope, (typeof SERVER_CONFIG_LAYOUT)[ServerConfigScope]]
    >) {
      for (const tab of tabs) {
        for (const section of tab.sections) {
          expect(seen.has(section.id), `duplicate section id: ${section.id}`).toBe(false);
          seen.set(section.id, scope);
        }
      }
    }

    const expectedConfigurationSections = [
      'general.core',
      'hub.api_server',
      'hub.message_broker',
      'hub.native_chat',
      'general.agent_defaults',
      'general.agent_limits',
      'general.project_defaults',
      'general.quotas',
      'broker.config',
      'broker.instances',
      'runtimes_profiles.runtimes',
      'runtimes_profiles.profiles',
      'runtimes_profiles.harness_configs',
      'data.database',
      'data.storage',
      'data.secrets',
      'hub.uploads',
      'hub.artifacts',
    ];
    const expectedAccessSections = [
      'auth.access',
      'auth.admin_emails',
      'auth.oauth',
      'auth.dev',
      'auth.federation_link',
      'general.agent_secrets',
      'hub.cross_project_messaging',
      'general.broker_policy',
      'gcp.iam',
      'gcp.quota',
    ];
    const expectedOperationsSections = [
      'hub.lifecycle',
      'hub.chat_retention',
      'hub.decision_retention',
      'telemetry.cloud',
      'telemetry.hub',
      'hub.observability',
      'experiments',
    ];

    const idsForScope = (scope: ServerConfigScope) =>
      [...seen.entries()].filter(([, s]) => s === scope).map(([id]) => id);

    expect(idsForScope('configuration')).toEqual(expectedConfigurationSections);
    expect(idsForScope('access')).toEqual(expectedAccessSections);
    expect(idsForScope('operations')).toEqual(expectedOperationsSections);
  });

  it('regroups Server Config into the exact five P4 tabs and section assignments', () => {
    const configTabs = SERVER_CONFIG_LAYOUT.configuration.map((tab) => ({
      id: tab.id,
      label: tab.label,
      sections: tab.sections.map((s) => s.id),
    }));

    expect(configTabs).toEqual([
      {
        id: 'general',
        label: 'General',
        sections: ['general.core', 'hub.api_server', 'hub.message_broker', 'hub.native_chat'],
      },
      {
        id: 'agent-defaults',
        label: 'Agent Defaults',
        sections: [
          'general.agent_defaults',
          'general.agent_limits',
          'general.project_defaults',
          'general.quotas',
        ],
      },
      {
        id: 'broker',
        label: 'Runtime Broker',
        sections: ['broker.config', 'broker.instances'],
      },
      {
        id: 'runtimes-profiles',
        label: 'Runtimes & Profiles',
        sections: [
          'runtimes_profiles.runtimes',
          'runtimes_profiles.profiles',
          'runtimes_profiles.harness_configs',
        ],
      },
      {
        id: 'data',
        label: 'Data & Storage',
        sections: ['data.database', 'data.storage', 'data.secrets', 'hub.uploads', 'hub.artifacts'],
      },
    ]);
  });

  it('registers Operations Settings permissions in NAV_PERMISSION_MAP and ROUTE_PERMISSION_MAP', () => {
    expect(NAV_PERMISSION_MAP['/admin/operations-settings']).toEqual(['hub.config.read']);
    expect(ROUTE_PERMISSION_MAP['scion-page-admin-operations-settings']).toEqual([
      'hub.config.read',
    ]);
  });

  it('filters payload keys and expected_revisions to the allowed scope keys', () => {
    const full = {
      active_profile: 'local',
      server: {
        mode: 'production',
        hub: {
          port: 9810,
          soft_delete_retention: '48h',
          observability: { metrics_enabled: true },
        },
      },
      telemetry: {
        enabled: true,
        cloud: { endpoint: 'otel.internal:4317' },
        hub: { report_interval: '1m' },
      },
      runtimes: {},
      expected_revisions: {
        lifecycle: 2,
        endpoints: 5,
        telemetry: 3,
        hub_observability: 1,
        runtimes: 4,
      },
    };

    const opsKeys = SERVER_CONFIG_LAYOUT.operations.flatMap((t) =>
      t.sections.flatMap((s) => s.payloadKeys)
    );
    const filtered = filterPayloadToScope(full, opsKeys, sectionPathsFromSchema(SCHEMA_RESPONSE));

    expect(filtered).toEqual({
      server: {
        hub: {
          soft_delete_retention: '48h',
          observability: { metrics_enabled: true },
        },
      },
      telemetry: {
        cloud: { endpoint: 'otel.internal:4317' },
        hub: { report_interval: '1m' },
      },
      expected_revisions: {
        lifecycle: 2,
        telemetry: 3,
        hub_observability: 1,
      },
    });
  });
});

describe('scion-page-admin-operations-settings', () => {
  let opsEl: ScionPageAdminOperationsSettings | null = null;
  let configEl: ScionPageAdminServerConfig | null = null;

  beforeAll(async () => {
    await import('./admin-operations-settings.js');
  });

  afterEach(() => {
    opsEl?.remove();
    opsEl = null;
    configEl?.remove();
    configEl = null;
    clearAdminStatus();
    vi.restoreAllMocks();
  });

  async function mountOps(
    config: Record<string, unknown> = makeConfig(),
    opts: FetchOpts = {}
  ): Promise<ScionPageAdminOperationsSettings> {
    clearAdminStatus();
    vi.spyOn(stateManager, 'getCurrentUserId').mockReturnValue('u-test');
    vi.stubGlobal('fetch', vi.fn(makeFetchHandler(config, opts)));
    const el = document.createElement(
      'scion-page-admin-operations-settings'
    ) as ScionPageAdminOperationsSettings;
    document.body.appendChild(el);
    await flush(el);
    opsEl = el;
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

  it('renders Operations Settings tabs, version header, and no moved-settings notice', async () => {
    const el = await mountOps();
    const root = el.shadowRoot!;

    expect(root.querySelector('h1')?.textContent?.trim()).toBe('Operations Settings');
    expect(root.querySelector('.version-line')?.textContent?.replace(/\s+/g, ' ').trim()).toBe(
      'Scion version: v0.4.0-test (nightly)'
    );
    expect(root.querySelector('a.manage-updates-link')?.getAttribute('href')).toBe(
      '/admin/maintenance'
    );
    expect(root.querySelector('a.manage-updates-link')?.textContent?.trim()).toBe(
      'Manage updates in Maintenance →'
    );
    expect(root.querySelector('[data-telemetry-shared-note]')?.textContent).toContain(
      'Server Config → Agent Defaults'
    );
    expect(root.querySelector('[data-moved-settings-notice]')).toBeNull();

    const tabs = Array.from(root.querySelectorAll('sl-tab[slot="nav"]')).map((t) =>
      t.getAttribute('panel')
    );
    expect(tabs).toEqual(['lifecycle', 'observability', 'experiments']);
    expect(root.querySelector('scion-admin-chat-retention')).not.toBeNull();
    expect(root.querySelector('scion-admin-decision-retention')).not.toBeNull();
    expect(root.querySelector('scion-admin-experiments')).not.toBeNull();
  });

  it('hides Experiments tab and Manage updates link when user lacks hub.experiments.update and is not super-admin', async () => {
    const el = await mountOps(makeConfig(), {
      adminStatus: {
        isAdmin: true,
        isSuperAdmin: false,
        permissions: ['hub.config.read', 'hub.config.update'],
      },
    });
    const root = el.shadowRoot!;

    const tabs = Array.from(root.querySelectorAll('sl-tab[slot="nav"]')).map((t) =>
      t.getAttribute('panel')
    );
    expect(tabs).toEqual(['lifecycle', 'observability']);
    expect(root.querySelector('sl-tab[panel="experiments"]')).toBeNull();
    expect(root.querySelector('a.manage-updates-link')).toBeNull();
  });

  it('shows Experiments tab when non-super-admin holds hub.experiments.update', async () => {
    const el = await mountOps(makeConfig(), {
      adminStatus: {
        isAdmin: true,
        isSuperAdmin: false,
        permissions: ['hub.config.read', 'hub.config.update', 'hub.experiments.update'],
      },
    });
    const root = el.shadowRoot!;

    const tabs = Array.from(root.querySelectorAll('sl-tab[slot="nav"]')).map((t) =>
      t.getAttribute('panel')
    );
    expect(tabs).toEqual(['lifecycle', 'observability', 'experiments']);
    expect(root.querySelector('a.manage-updates-link')).toBeNull();
  });

  it('only fetches loaders needed by Operations Settings (no harness-configs, brokers, gcp-sa, messaging, project-defaults)', async () => {
    await mountOps();
    const urls = vi
      .mocked(fetch)
      .mock.calls.map(([u]) => (typeof u === 'string' ? u : u instanceof URL ? u.href : u.url));

    expect(urls.some((u) => u.includes('/api/v1/admin/server-config'))).toBe(true);
    expect(urls.some((u) => u.includes('/api/v1/admin/maintenance/update-status'))).toBe(true);
    expect(urls.some((u) => u.includes('/api/v1/admin/project-defaults'))).toBe(false);
    expect(urls.some((u) => u.includes('/api/v1/admin/messaging'))).toBe(false);
    expect(urls.some((u) => u.includes('/api/v1/harness-configs'))).toBe(false);
    expect(urls.some((u) => u.includes('/api/v1/runtime-brokers'))).toBe(false);
    expect(urls.some((u) => u.includes('/api/v1/gcp-service-accounts'))).toBe(false);
  });

  it('sends only Operations Settings keys and expected_revisions on DB-mode save', async () => {
    let sentBody: Record<string, unknown> | null = null;
    const el = await mountOps(makeConfig(), {
      onPut: (body) => {
        sentBody = body;
        return { status: 200, body: { config: makeConfig(), reload: { applied: true } } };
      },
    });

    (el as unknown as { hubSoftDeleteRetention: string }).hubSoftDeleteRetention = '48h';
    await (el as unknown as { handleSave(): Promise<void> }).handleSave();

    expect(sentBody).not.toBeNull();
    expect(Object.keys(sentBody!).sort()).toEqual(['expected_revisions', 'server']);
    expect(sentBody!.expected_revisions).toEqual({ lifecycle: 2 });
    const hub = (sentBody!.server as Record<string, unknown>).hub as Record<string, unknown>;
    expect(hub.soft_delete_retention).toBe('48h');
    expect(hub).not.toHaveProperty('public_url');
    expect(hub).not.toHaveProperty('admin_emails');
    expect(sentBody).not.toHaveProperty('runtimes');
    expect(sentBody).not.toHaveProperty('telemetry');
  });

  it('does not rewrite other pages keys on file-mode save from Operations Settings', async () => {
    let sentBody: Record<string, unknown> | null = null;
    const fileConfig = makeConfig({ settings_tier: 'file' });
    const el = await mountOps(fileConfig, {
      onPut: (body) => {
        sentBody = body;
        return { status: 200, body: { config: fileConfig, reload: { applied: true } } };
      },
    });

    (el as unknown as { telemetryCloudEndpoint: string }).telemetryCloudEndpoint =
      'new-otel.internal:4317';
    await (el as unknown as { handleSave(): Promise<void> }).handleSave();

    expect(sentBody).not.toBeNull();
    expect(sentBody).not.toHaveProperty('active_profile');
    expect(sentBody).not.toHaveProperty('image_registry');
    expect(sentBody).not.toHaveProperty('runtimes');
    expect(sentBody).not.toHaveProperty('profiles');
    expect(sentBody).not.toHaveProperty('harness_configs');

    const server = (sentBody!.server ?? {}) as Record<string, unknown>;
    expect(server).not.toHaveProperty('mode');
    expect(server).not.toHaveProperty('log_level');
    expect(server).not.toHaveProperty('broker');
    expect(server).not.toHaveProperty('database');
    expect(server).not.toHaveProperty('auth');
    expect(server).not.toHaveProperty('storage');
    expect(server).not.toHaveProperty('secrets');

    const hub = (server.hub ?? {}) as Record<string, unknown>;
    expect(hub).not.toHaveProperty('port');
    expect(hub).not.toHaveProperty('host');
    expect(hub).not.toHaveProperty('public_url');
    expect(hub).not.toHaveProperty('admin_emails');

    const telemetry = (sentBody!.telemetry ?? {}) as Record<string, unknown>;
    expect(telemetry).not.toHaveProperty('enabled');
    expect((telemetry.cloud as Record<string, unknown>).endpoint).toBe('new-otel.internal:4317');
  });

  it('does not block Operations Settings save when a harness-config entry has invalid JSON', async () => {
    let saved = false;
    const el = await mountOps(makeConfig(), {
      onPut: () => {
        saved = true;
        return { status: 200, body: { config: makeConfig(), reload: { applied: true } } };
      },
    });

    // Simulate invalid JSON in harness config state (owned by Server Config, not Operations Settings).
    (el as unknown as { harnessConfigErrors: Record<string, string> }).harnessConfigErrors = {
      broken: 'Unexpected token',
    };
    el.requestUpdate();
    await flush(el);

    const saveBtn = el.shadowRoot!.querySelector('.actions sl-button[variant="primary"]');
    expect(saveBtn?.hasAttribute('disabled')).toBe(false);
    expect(el.shadowRoot!.textContent).not.toContain('Cannot save');

    (el as unknown as { hubSoftDeleteRetention: string }).hubSoftDeleteRetention = '24h';
    await (el as unknown as { handleSave(): Promise<void> }).handleSave();
    expect(saved).toBe(true);
  });

  it('allows concurrent saves on Server Config and Operations Settings without collision, and returns 409 on same-section conflict', async () => {
    const revisions: Record<string, number> = { endpoints: 5, lifecycle: 2 };
    const sharedPutHandler = (body: Record<string, unknown>) => {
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
      return { status: 200, body: { config: makeConfig(), reload: { applied: true } } };
    };

    const cfg = await mountServerConfig(makeConfig(), { onPut: sharedPutHandler });
    const ops = document.createElement(
      'scion-page-admin-operations-settings'
    ) as ScionPageAdminOperationsSettings;
    document.body.appendChild(ops);
    await flush(ops);
    opsEl = ops;

    // Browser A saves endpoints on Server Config
    (cfg as unknown as { hubPublicUrl: string }).hubPublicUrl = 'https://new.example.com';
    await (cfg as unknown as { handleSave(): Promise<void> }).handleSave();
    expect(revisions.endpoints).toBe(6);

    // Browser B saves lifecycle on Operations Settings without reloading — succeeds!
    (ops as unknown as { hubSoftDeleteRetention: string }).hubSoftDeleteRetention = '96h';
    await (ops as unknown as { handleSave(): Promise<void> }).handleSave();
    expect(revisions.lifecycle).toBe(3);

    // Another browser saving lifecycle with stale revision 2 gets 409 conflict banner.
    const ops2 = document.createElement(
      'scion-page-admin-operations-settings'
    ) as ScionPageAdminOperationsSettings;
    document.body.appendChild(ops2);
    await flush(ops2);
    try {
      (ops2 as unknown as { hubSoftDeleteRetention: string }).hubSoftDeleteRetention = '12h';
      await (ops2 as unknown as { handleSave(): Promise<void> }).handleSave();
      await flush(ops2);
      expect(ops2.shadowRoot!.querySelector('.conflict-banner')).not.toBeNull();
    } finally {
      ops2.remove();
    }
  });

  it('resets Agent Lifecycle section to bootstrap via DELETE /sections/lifecycle', async () => {
    let resetSection: string | null = null;
    const el = await mountOps(makeConfig(), {
      onDeleteSection: (sec) => {
        resetSection = sec;
        return { status: 200, body: { reset: true } };
      },
    });

    await (el as unknown as { handleResetSection(name: string): Promise<void> }).handleResetSection(
      'lifecycle'
    );
    expect(resetSection).toBe('lifecycle');
  });

  it('shows the moved-settings notice on Server Config linking to Operations Settings and Integrations', async () => {
    const el = await mountServerConfig();
    const notice = el.shadowRoot!.querySelector('[data-moved-settings-notice]');
    expect(notice).not.toBeNull();
    expect(notice!.textContent).toContain('Server Config now covers how the hub is built.');
    expect(notice!.querySelector('a[href="/admin/operations-settings"]')).not.toBeNull();
    expect(notice!.querySelector('a[href="/admin/integrations/github"]')).not.toBeNull();

    const tabs = Array.from(el.shadowRoot!.querySelectorAll('sl-tab[slot="nav"]')).map((t) =>
      t.getAttribute('panel')
    );
    expect(tabs).not.toContain('telemetry');
    expect(tabs).not.toContain('experiments');
    expect(el.shadowRoot!.querySelector('scion-admin-chat-retention')).toBeNull();
    expect(el.shadowRoot!.querySelector('scion-admin-decision-retention')).toBeNull();
    expect(el.shadowRoot!.querySelector('.version-line')).toBeNull();
  });

  it('renders Server Config with the exact five P4 tabs, regrouped sections, and no version block', async () => {
    const el = await mountServerConfig();
    const root = el.shadowRoot!;
    const outerTabGroup = root.querySelector('sl-tab-group')!;
    const topTabs = Array.from(outerTabGroup.querySelectorAll(':scope > sl-tab[slot="nav"]')).map(
      (t) => ({
        panel: t.getAttribute('panel'),
        label: t.textContent?.trim(),
      })
    );

    expect(topTabs).toEqual([
      { panel: 'general', label: 'General' },
      { panel: 'agent-defaults', label: 'Agent Defaults' },
      { panel: 'broker', label: 'Runtime Broker' },
      { panel: 'runtimes-profiles', label: 'Runtimes & Profiles' },
      { panel: 'data', label: 'Data & Storage' },
    ]);

    expect(root.querySelector('sl-tab[panel="hub-server"]')).toBeNull();
    expect(root.querySelector('.version-line')).toBeNull();
    expect(root.querySelector('.version-info')).toBeNull();

    const generalPanel = root.querySelector('sl-tab-panel[name="general"]')!;
    const generalHeadings = Array.from(generalPanel.querySelectorAll('.section-title')).map((h) =>
      h.textContent?.trim()
    );
    expect(generalHeadings).toEqual(['General', 'Hub API Server', 'Message Broker', 'Native Chat']);

    const agentDefaultsPanel = root.querySelector('sl-tab-panel[name="agent-defaults"]')!;
    const agentDefaultsText = agentDefaultsPanel.textContent ?? '';
    expect(agentDefaultsText).toContain('Agent Defaults');
    expect(agentDefaultsText).toContain('Project Default Settings');
    expect(agentDefaultsText).toContain('Quotas');
    expect(agentDefaultsPanel.querySelector('a[href="/admin/quotas"]')).not.toBeNull();

    const dataPanel = root.querySelector('sl-tab-panel[name="data"]')!;
    const dataText = dataPanel.textContent ?? '';
    expect(dataText).toContain('Database');
    expect(dataText).toContain('Storage');
    expect(dataText).toContain('Secrets Backend');
    expect(dataText).toContain('Uploads');
    expect(dataText).toContain('Artifacts');
  });

  it('O1: returns 409 without overwriting when Server Config saves telemetry.enabled and Operations Settings saves telemetry.cloud.endpoint at the old revision', async () => {
    const revisions: Record<string, number> = { telemetry: 3 };
    const storedTelemetry: Record<string, unknown> = {
      enabled: true,
      cloud: { enabled: true, endpoint: 'otel.internal:4317', protocol: 'grpc', provider: 'gcp' },
      hub: { enabled: true, report_interval: '30s' },
    };

    const putHandler = (body: Record<string, unknown>) => {
      const expected = (body.expected_revisions ?? {}) as Record<string, number>;
      if (expected.telemetry !== undefined && expected.telemetry !== revisions.telemetry) {
        return {
          status: 409,
          body: {
            error: {
              code: 'revision_conflict',
              message: 'Section telemetry was modified',
              details: {
                conflicted: {
                  section: 'telemetry',
                  expected: expected.telemetry,
                  current: revisions.telemetry,
                },
                applied: {},
                unchanged_revisions: {},
              },
            },
          },
        };
      }
      if (body.telemetry && typeof body.telemetry === 'object') {
        Object.assign(storedTelemetry, body.telemetry);
        revisions.telemetry += 1;
      }
      return { status: 200, body: { config: makeConfig(), reload: { applied: true } } };
    };

    const cfg = await mountServerConfig(makeConfig(), { onPut: putHandler });
    const ops = document.createElement(
      'scion-page-admin-operations-settings'
    ) as ScionPageAdminOperationsSettings;
    document.body.appendChild(ops);
    await flush(ops);
    opsEl = ops;

    // Browser A saves telemetry.enabled on Server Config (advances telemetry revision 3 -> 4).
    (cfg as unknown as { telemetryEnabled: boolean | null }).telemetryEnabled = false;
    await (cfg as unknown as { handleSave(): Promise<void> }).handleSave();
    expect(revisions.telemetry).toBe(4);
    expect(storedTelemetry.enabled).toBe(false);

    // Browser B saves telemetry.cloud.endpoint on Operations Settings at stale revision 3 -> 409, no overwrite.
    (ops as unknown as { telemetryCloudEndpoint: string }).telemetryCloudEndpoint =
      'otel-new.internal:4317';
    await (ops as unknown as { handleSave(): Promise<void> }).handleSave();
    await flush(ops);

    expect(ops.shadowRoot!.querySelector('.conflict-banner')).not.toBeNull();
    expect(revisions.telemetry).toBe(4);
    expect((storedTelemetry.cloud as Record<string, unknown>).endpoint).toBe('otel.internal:4317');
  });

  it('DB-mode shared telemetry section save filters out the other page keys and sends only telemetry expected_revisions', async () => {
    let opsSent: Record<string, unknown> | null = null;
    const ops = await mountOps(makeConfig(), {
      onPut: (body) => {
        opsSent = body;
        return { status: 200, body: { config: makeConfig(), reload: { applied: true } } };
      },
    });
    (ops as unknown as { telemetryCloudEndpoint: string }).telemetryCloudEndpoint =
      'otel-filtered.internal:4317';
    await (ops as unknown as { handleSave(): Promise<void> }).handleSave();

    expect(opsSent).not.toBeNull();
    expect(opsSent!.expected_revisions).toEqual({ telemetry: 3 });
    const opsTelemetry = opsSent!.telemetry as Record<string, unknown>;
    expect(opsTelemetry).toHaveProperty('cloud');
    expect((opsTelemetry.cloud as Record<string, unknown>).endpoint).toBe(
      'otel-filtered.internal:4317'
    );
    expect(opsTelemetry).not.toHaveProperty('enabled');
    expect(opsTelemetry).not.toHaveProperty('enforced');
    expect(opsTelemetry).not.toHaveProperty('trajectory');

    let scSent: Record<string, unknown> | null = null;
    const sc = await mountServerConfig(makeConfig(), {
      onPut: (body) => {
        scSent = body;
        return { status: 200, body: { config: makeConfig(), reload: { applied: true } } };
      },
    });
    (sc as unknown as { telemetryEnabled: boolean | null }).telemetryEnabled = false;
    await (sc as unknown as { handleSave(): Promise<void> }).handleSave();

    expect(scSent).not.toBeNull();
    expect(scSent!.expected_revisions).toEqual({ telemetry: 3 });
    const scTelemetry = scSent!.telemetry as Record<string, unknown>;
    expect(scTelemetry.enabled).toBe(false);
    expect(scTelemetry).not.toHaveProperty('cloud');
    expect(scTelemetry).not.toHaveProperty('hub');
  });

  it('O2: strips Layer-0 keys on DB-mode save when layer0_editable is true', async () => {
    let sentBody: Record<string, unknown> | null = null;
    const workstationCfg = makeConfig({ settings_tier: 'db', layer0_editable: true });
    const el = await mountOps(workstationCfg, {
      onPut: (body) => {
        sentBody = body;
        return { status: 200, body: { config: workstationCfg, reload: { applied: true } } };
      },
    });

    // Mutate both an in-scope Layer-1 field and out-of-scope Layer-0 fields so
    // buildLayer0Payload() would emit Layer-0 keys without filterPayloadToScope.
    const host = el as unknown as {
      hubSoftDeleteRetention: string;
      serverMode: string;
      hubPort: number;
      activeProfile: string;
      dbDriver: string;
      brokerEnabled: boolean;
      handleSave(): Promise<void>;
    };
    host.hubSoftDeleteRetention = '48h';
    host.serverMode = 'workstation';
    host.hubPort = 9999;
    host.activeProfile = 'other';
    host.dbDriver = 'postgres';
    host.brokerEnabled = true;

    await host.handleSave();

    expect(sentBody).not.toBeNull();
    expect(sentBody).not.toHaveProperty('active_profile');
    const server = (sentBody!.server ?? {}) as Record<string, unknown>;
    expect(server).not.toHaveProperty('mode');
    expect(server).not.toHaveProperty('broker');
    expect(server).not.toHaveProperty('database');
    const hub = (server.hub ?? {}) as Record<string, unknown>;
    expect(hub.soft_delete_retention).toBe('48h');
    expect(hub).not.toHaveProperty('port');
  });

  it('O3: sends explicit empty/false/null values when clearing Operations Settings fields in DB mode', async () => {
    let sentBody: Record<string, unknown> | null = null;
    const cfg = makeConfig({
      settings_tier: 'db',
      server: {
        mode: 'production',
        hub: {
          soft_delete_retention: '72h',
          soft_delete_retain_files: true,
          auto_suspend_stalled: true,
          stalled_threshold: '10m',
        },
      },
      telemetry: {
        enabled: true,
        cloud: {
          enabled: true,
          endpoint: 'otel.internal:4317',
          protocol: 'grpc',
          provider: 'gcp',
          gcp_project_id: 'my-gcp-project',
        },
        hub: { enabled: true, report_interval: '30s' },
      },
    });
    const el = await mountOps(cfg, {
      onPut: (body) => {
        sentBody = body;
        return { status: 200, body: { config: cfg, reload: { applied: true } } };
      },
    });

    const host = el as unknown as {
      hubSoftDeleteRetention: string;
      hubSoftDeleteRetainFiles: boolean;
      hubAutoSuspendStalled: boolean;
      hubStalledThreshold: string;
      telemetryCloudGcpProjectId: string;
      handleSave(): Promise<void>;
    };
    host.hubSoftDeleteRetention = '';
    host.hubSoftDeleteRetainFiles = false;
    host.hubAutoSuspendStalled = false;
    host.hubStalledThreshold = '';
    host.telemetryCloudGcpProjectId = '';

    await host.handleSave();

    expect(sentBody).not.toBeNull();
    const hub = (sentBody!.server as Record<string, Record<string, unknown>>).hub;
    expect(hub).toMatchObject({
      soft_delete_retention: '',
      soft_delete_retain_files: false,
      auto_suspend_stalled: false,
      stalled_threshold: '',
    });
    const telemetry = sentBody!.telemetry as Record<string, Record<string, unknown>>;
    expect(telemetry.cloud).toHaveProperty('gcp_project_id', null);
  });

  it('O5: scopes env-override, superseded, and deprecated-env banners to keys owned by the active page', async () => {
    const cfg = makeConfig({
      env_overrides: ['server.hub.public_url', 'server.hub.soft_delete_retention'],
      superseded_keys: {
        endpoints: [{ key: 'server.hub.public_url', source: 'yaml' }],
        lifecycle: [{ key: 'server.hub.soft_delete_retention', source: 'seed_env' }],
      },
      deprecated_env_keys: [
        {
          env_var: 'SCION_SERVER_HUB_PUBLICURL',
          koanf_key: 'server.hub.public_url',
          seed_equivalent: 'SCION_SEED_SERVER_HUB_PUBLICURL',
        },
        {
          env_var: 'SCION_SERVER_HUB_SOFTDELETERETENTION',
          koanf_key: 'server.hub.soft_delete_retention',
          seed_equivalent: 'SCION_SEED_SERVER_HUB_SOFTDELETERETENTION',
        },
      ],
    });

    const ops = await mountOps(cfg);
    const opsBannerText = ops.shadowRoot!.querySelector('.env-override-banner')?.textContent ?? '';
    expect(opsBannerText).toContain('Soft Delete Retention');
    expect(opsBannerText).not.toContain('Public URL');

    const opsSupersededText = ops.shadowRoot!.querySelector('.superseded-panel')?.textContent ?? '';
    expect(opsSupersededText).toContain('Soft Delete Retention');
    expect(opsSupersededText).not.toContain('Public URL');

    const opsDeprecatedText =
      ops.shadowRoot!.querySelector('.deprecated-notice')?.textContent ?? '';
    expect(opsDeprecatedText).toContain('SCION_SERVER_HUB_SOFTDELETERETENTION');
    expect(opsDeprecatedText).not.toContain('SCION_SERVER_HUB_PUBLICURL');

    const sc = await mountServerConfig(cfg);
    const scBannerText = sc.shadowRoot!.querySelector('.env-override-banner')?.textContent ?? '';
    expect(scBannerText).toContain('Public URL');
    expect(scBannerText).not.toContain('Soft Delete Retention');

    const scSupersededText = sc.shadowRoot!.querySelector('.superseded-panel')?.textContent ?? '';
    expect(scSupersededText).toContain('Public URL');
    expect(scSupersededText).not.toContain('Soft Delete Retention');

    const scDeprecatedText = sc.shadowRoot!.querySelector('.deprecated-notice')?.textContent ?? '';
    expect(scDeprecatedText).toContain('SCION_SERVER_HUB_PUBLICURL');
    expect(scDeprecatedText).not.toContain('SCION_SERVER_HUB_SOFTDELETERETENTION');
  });

  it('O2: claims unowned banner keys (e.g. telemetry.filter.enabled) on Server Config so they appear in exactly one page banner', async () => {
    const cfg = makeConfig({
      env_overrides: ['telemetry.filter.enabled'],
      superseded_keys: {
        telemetry: [{ key: 'telemetry.filter.enabled', source: 'yaml' }],
      },
      deprecated_env_keys: [
        {
          env_var: 'SCION_TELEMETRY_FILTER_ENABLED',
          koanf_key: 'telemetry.filter.enabled',
          seed_equivalent: 'SCION_SEED_TELEMETRY_FILTER_ENABLED',
        },
      ],
    });

    const ops = await mountOps(cfg);
    const sc = await mountServerConfig(cfg);

    const opsHasEnv =
      ops
        .shadowRoot!.querySelector('.env-override-banner')
        ?.textContent?.includes('telemetry.filter.enabled') ?? false;
    const scHasEnv =
      sc
        .shadowRoot!.querySelector('.env-override-banner')
        ?.textContent?.includes('telemetry.filter.enabled') ?? false;
    expect(opsHasEnv).toBe(false);
    expect(scHasEnv).toBe(true);

    const opsHasSuperseded =
      ops
        .shadowRoot!.querySelector('.superseded-panel')
        ?.textContent?.includes('telemetry.filter.enabled') ?? false;
    const scHasSuperseded =
      sc
        .shadowRoot!.querySelector('.superseded-panel')
        ?.textContent?.includes('telemetry.filter.enabled') ?? false;
    expect(opsHasSuperseded).toBe(false);
    expect(scHasSuperseded).toBe(true);

    const opsHasDeprecated =
      ops
        .shadowRoot!.querySelector('.deprecated-notice')
        ?.textContent?.includes('SCION_TELEMETRY_FILTER_ENABLED') ?? false;
    const scHasDeprecated =
      sc
        .shadowRoot!.querySelector('.deprecated-notice')
        ?.textContent?.includes('SCION_TELEMETRY_FILTER_ENABLED') ?? false;
    expect(opsHasDeprecated).toBe(false);
    expect(scHasDeprecated).toBe(true);
  });

  it('O3: every leaf emitted by buildFilePayload, buildLayer1Payload, and buildLayer0Candidate matches some scope payloadKeys', async () => {
    const allScopeKeys = Object.values(SERVER_CONFIG_LAYOUT).flatMap((tabs) =>
      tabs.flatMap((tab) => tab.sections.flatMap((sec) => sec.payloadKeys))
    );
    const matchesAnyScope = (leafPath: string): boolean =>
      allScopeKeys.some((k) => leafPath === k || leafPath.startsWith(`${k}.`));

    const fullConfig = makeConfig({
      settings_tier: 'file',
      default_template: 'default',
      default_harness_config: 'claude',
      default_model: 'sonnet',
      default_thinking_level: 'medium',
      default_runtime_broker: 'broker-1',
      default_timezone: 'UTC',
      default_gcp_identity_mode: 'block',
      workspace_path: '/tmp/ws',
      default_max_turns: 50,
      default_max_model_calls: 100,
      default_max_duration: '1h',
      default_resources: {
        requests: { cpu: '500m', memory: '1Gi' },
        limits: { cpu: '2', memory: '4Gi' },
        disk: '10Gi',
      },
      auto_expose_ports: { enabled: true },
      quotas: { enforce_broker_quotas: true },
      agent_secrets: { user_scope_only: true },
      broker_policy: { admin_managed_only: true },
      server: {
        mode: 'workstation',
        log_level: 'debug',
        hub: {
          port: 9810,
          host: '0.0.0.0',
          public_url: 'https://hub.example.com',
          monitoring_dashboard_url: 'https://dash.example.com',
          read_timeout: '30s',
          write_timeout: '60s',
          admin_emails: ['admin@example.com'],
          soft_delete_retention: '72h',
          soft_delete_retain_files: true,
          auto_suspend_stalled: true,
          stalled_threshold: '10m',
          auto_suspend_idle: true,
          idle_suspend_after: '30m',
          start_max_duration: '15m',
          gcp_iam_check_mode: 'enforce',
          gcp_iam_deny_unknown_policy: 'fail-closed',
          observability: { metrics_enabled: true, tracing_enabled: false },
          uploads: { max_attachment_size: 1024 },
        },
        broker: {
          enabled: true,
          port: 9800,
          host: '127.0.0.1',
          hub_endpoint: 'http://localhost:9810',
          container_hub_endpoint: 'http://host.docker.internal:9810',
          broker_name: 'local',
          broker_nickname: 'Local',
          auto_provide: true,
        },
        database: { driver: 'sqlite', url: '/tmp/db.sqlite' },
        auth: {
          dev_mode: true,
          dev_token: 'tok-123',
          authorized_domains: ['example.com'],
          user_access_mode: 'open',
          default_user_role: 'member',
        },
        storage: { provider: 'local', bucket: 'bkt', local_path: '/tmp/store' },
        secrets: {
          backend: 'gcpsm',
          gcp_project_id: 'proj-1',
          gcp_replication_locations: ['us-east1'],
        },
        message_broker: { enabled: true, type: 'inprocess' },
        native_chat: { enabled: true },
        notification_channels: [{ type: 'webhook', url: 'https://hooks.example.com' }],
        oauth: { web: { google: { client_id: 'cid' } } },
      },
      telemetry: {
        enabled: true,
        cloud: {
          enabled: true,
          endpoint: 'otel.internal:4317',
          protocol: 'grpc',
          provider: 'gcp',
          gcp_project_id: 'proj-1',
          cloud_logging: true,
        },
        hub: { enabled: true, report_interval: '30s' },
        local: { enabled: true },
      },
      runtimes: { docker: { type: 'docker' } },
      profiles: { local: { runtime: 'docker' } },
      harness_configs: { claude: { harness: 'claude' } },
    });

    const el = await mountServerConfig(fullConfig);
    const host = el as unknown as {
      readOnlyReason: (k: string) => unknown;
      monitoringDashboardUrlTouched: boolean;
      hubMonitoringDashboardUrl: string;
      hubMetricsEnabled: boolean | null;
      hubTracingEnabled: boolean | null;
      hubUploads: Record<string, string>;
      hubStartTimings: Record<string, string>;
      hubGcpIamCheckMode: string;
      hubGcpIamDenyUnknownPolicy: string;
      autoExposePortsEnabled: boolean | null;
      enforceBrokerQuotas: boolean | null;
      agentSecretsUserScopeOnly: boolean | null;
      brokerPolicyAdminManagedOnly: boolean | null;
      telemetryEnabled: boolean | null;
      telemetryCloudEnabled: boolean | null;
      telemetryHubEnabled: boolean | null;
      defaultRuntimeBroker: string;
      buildFilePayload(): Record<string, unknown>;
      buildLayer1Payload(): Record<string, unknown>;
      buildLayer0Candidate(): Record<string, unknown>;
    };

    // Allow every key to emit and mark change-gated fields dirty so all builders emit their leaves.
    vi.spyOn(host, 'readOnlyReason').mockReturnValue(null);
    host.monitoringDashboardUrlTouched = true;
    host.hubMonitoringDashboardUrl = 'https://dash2.example.com';
    host.hubMetricsEnabled = false;
    host.hubTracingEnabled = true;
    host.hubUploads = { ...host.hubUploads, max_attachment_size: '2048' };
    host.hubStartTimings = { ...host.hubStartTimings, start_max_duration: '20m' };
    host.hubGcpIamCheckMode = 'off';
    host.hubGcpIamDenyUnknownPolicy = 'fail-open';
    host.autoExposePortsEnabled = false;
    host.enforceBrokerQuotas = false;
    host.agentSecretsUserScopeOnly = false;
    host.brokerPolicyAdminManagedOnly = false;
    host.telemetryEnabled = false;
    host.telemetryCloudEnabled = false;
    host.telemetryHubEnabled = false;
    host.defaultRuntimeBroker = 'broker-2';

    const koanf = new Set(allScopeKeys);
    for (const [name, payload] of [
      ['buildFilePayload', host.buildFilePayload()],
      ['buildLayer1Payload', host.buildLayer1Payload()],
      ['buildLayer0Candidate', host.buildLayer0Candidate()],
    ] as const) {
      const leaves = [...payloadLeaves(payload, koanf).keys()];
      expect(leaves.length, `${name} emitted no leaves`).toBeGreaterThan(0);
      const unowned = leaves.filter((leaf) => !matchesAnyScope(leaf));
      expect(unowned, `${name} emitted leaves not covered by any scope payloadKeys`).toEqual([]);
    }
  });
});
