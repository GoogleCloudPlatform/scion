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
 * Tests for sidebar Admin sub-groups, Directory presentation for non-admins,
 * Hub Resources placement in Orchestration, collapsed rail hairlines, and
 * permission-based visibility.
 */

import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';

import type { User } from '../../shared/types.js';
import { clearAdminStatus } from '../../client/admin-status.js';
import { requestUrl } from '../../client/__fixtures__/request-url.js';
import type { AdminStatus } from '../../lib/admin-permissions.js';
import {
  ACCESS_CONSTRAINTS_FLAG,
  resetServerFlagStateForTests,
  setServerFlags,
  SYSTEM_ONE_FLAG,
} from '../../utils/feature-flags.js';
import type { ScionNav } from './nav.js';

let adminStatusBody: AdminStatus | null = null;

function adminStatusRequested(): boolean {
  return vi
    .mocked(fetch)
    .mock.calls.some(([input]) => requestUrl(input).includes('/api/v1/auth/admin-status'));
}

async function mount(
  user: Pick<User, 'id' | 'role'>,
  opts: { currentPath?: string; collapsed?: boolean } = {}
): Promise<ScionNav> {
  const el = document.createElement('scion-nav') as ScionNav;
  el.currentPath = opts.currentPath ?? '/';
  if (opts.collapsed) el.collapsed = true;
  el.user = { email: `${user.id}@test.com`, name: user.id, ...user };
  document.body.appendChild(el);
  await el.updateComplete;
  await vi.waitFor(() => expect(adminStatusRequested()).toBe(true));
  // Let the admin-status response resolve and the nav re-render.
  await new Promise((r) => setTimeout(r, 0));
  await el.updateComplete;
  await el.updateComplete;
  return el;
}

function sectionByTitle(el: ScionNav, title: string): Element | undefined {
  return Array.from(el.shadowRoot!.querySelectorAll('.nav-section')).find(
    (s) => s.querySelector('.nav-section-title')?.textContent?.trim() === title
  );
}

function managementLinks(el: ScionNav): string[] {
  const section = sectionByTitle(el, 'Orchestration');
  if (!section) return [];
  return Array.from(section.querySelectorAll('a.nav-link')).map((a) => a.getAttribute('href')!);
}

function adminLinks(el: ScionNav): string[] {
  const section = el.shadowRoot!.querySelector('.admin-section');
  if (!section) return [];
  return Array.from(section.querySelectorAll('a.nav-link')).map((a) => a.getAttribute('href')!);
}

function adminSectionTitle(el: ScionNav): string | null {
  return (
    el.shadowRoot!.querySelector('.admin-section .nav-section-title')?.textContent?.trim() ?? null
  );
}

function adminGroups(el: ScionNav): Array<{ id: string; title: string; links: string[] }> {
  const section = el.shadowRoot!.querySelector('.admin-section');
  if (!section) return [];
  return Array.from(section.querySelectorAll('.nav-group')).map((g) => ({
    id: g.getAttribute('data-group') ?? '',
    title: g.querySelector('.nav-subheading')?.textContent?.trim() ?? '',
    links: Array.from(g.querySelectorAll('a.nav-link')).map((a) => a.getAttribute('href')!),
  }));
}

/** Typical built-in hub-admin system permissions (everything except super-admin-only Maintenance). */
const HUB_ADMIN_PERMISSIONS = [
  'hub.env_vars.read',
  'template.list',
  'hub.config.read',
  'hub.integrations.read',
  'system_one_instance.read',
  'hub.scheduler.read',
  'user.read',
  'group.list',
  'role.read',
  'role_binding.read',
  'access_constraint.read',
  'quota.read',
  'hub.health.read',
  'hub.metrics.read',
];

/** Built-in hub-member / hub-viewer system permissions. */
const MEMBER_PERMISSIONS = ['template.list', 'user.read', 'group.list', 'role.read', 'quota.read'];

describe('sidebar Admin sub-groups, Directory, and Orchestration', () => {
  beforeAll(async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        if (requestUrl(input).includes('/api/v1/auth/admin-status') && adminStatusBody) {
          return Promise.resolve(new Response(JSON.stringify(adminStatusBody), { status: 200 }));
        }
        return Promise.resolve(new Response('{}', { status: 404 }));
      })
    );
    await import('./nav.js');
  }, 30_000);

  beforeEach(() => {
    clearAdminStatus();
    vi.mocked(fetch).mockClear();
  });

  afterEach(() => {
    document.body.innerHTML = '';
    adminStatusBody = null;
    localStorage.clear();
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
  });

  it('renders three Admin sub-groups in §3.1 order for super-admin (default flags) and puts Hub Resources last in Orchestration', async () => {
    adminStatusBody = { isAdmin: true, isSuperAdmin: true, permissions: [] };
    const el = await mount({ id: 'u-admin', role: 'admin' });

    const mgmt = managementLinks(el);
    expect(mgmt[mgmt.length - 1]).toBe('/settings');

    expect(adminSectionTitle(el)).toBe('Admin');
    const groups = adminGroups(el);
    expect(groups).toEqual([
      {
        id: 'access',
        title: 'Access & Identity',
        links: [
          '/admin/access-settings',
          '/admin/users',
          '/admin/groups',
          '/admin/roles',
          '/admin/role-bindings',
          '/admin/federation',
        ],
      },
      {
        id: 'configuration',
        title: 'Configuration',
        links: [
          '/admin/server-config',
          '/admin/branding',
          '/admin/voice',
          '/admin/integrations',
          '/admin/system-one',
          '/admin/quotas',
        ],
      },
      {
        id: 'operations',
        title: 'Operations',
        links: [
          '/admin/operations-settings',
          '/admin/monitoring',
          '/admin/scheduler',
          '/admin/maintenance',
        ],
      },
    ]);

    const appearanceText = el.shadowRoot!.querySelector('a[href="/admin/branding"] .nav-link-text');
    expect(appearanceText?.textContent?.trim()).toBe('Appearance');

    const links = adminLinks(el);
    expect(links).not.toContain('/settings');
    expect(links).not.toContain('/health');
    expect(links).not.toContain('/metrics');
    expect(links).not.toContain('/admin/diagnostics');
    expect(links).not.toContain('/admin/skill-registries');
    expect(links).not.toContain('/admin/access-boundaries');
  });

  it('includes Access Constraints and shortened System One label when flags are enabled', async () => {
    adminStatusBody = { isAdmin: true, isSuperAdmin: true, permissions: [] };
    setServerFlags({ [ACCESS_CONSTRAINTS_FLAG]: true, [SYSTEM_ONE_FLAG]: true });
    const el = await mount({ id: 'u-admin-flags', role: 'admin' });

    const groups = adminGroups(el);
    expect(groups[0].links).toEqual([
      '/admin/access-settings',
      '/admin/users',
      '/admin/groups',
      '/admin/roles',
      '/admin/role-bindings',
      '/admin/access-boundaries',
      '/admin/federation',
    ]);
    expect(groups[1].links).toEqual([
      '/admin/server-config',
      '/admin/branding',
      '/admin/voice',
      '/admin/integrations',
      '/admin/system-one',
      '/admin/quotas',
    ]);

    const sysOneText = el.shadowRoot!.querySelector('a[href="/admin/system-one"] .nav-link-text');
    expect(sysOneText?.textContent?.trim()).toBe('System One');
  });

  it('shows hub-admin 3 items in Operations (omitting Maintenance)', async () => {
    adminStatusBody = {
      isAdmin: true,
      isSuperAdmin: false,
      permissions: HUB_ADMIN_PERMISSIONS,
    };
    const el = await mount({ id: 'u-hub-admin', role: 'member' });

    expect(managementLinks(el)).toContain('/settings');
    expect(adminSectionTitle(el)).toBe('Admin');
    const groups = adminGroups(el);
    expect(groups.map((g) => g.title)).toEqual([
      'Access & Identity',
      'Configuration',
      'Operations',
    ]);
    expect(groups[2].links).toEqual([
      '/admin/operations-settings',
      '/admin/monitoring',
      '/admin/scheduler',
    ]);
  });

  it.each([
    ['member', { isAdmin: false, isSuperAdmin: false, permissions: MEMBER_PERMISSIONS }],
    ['viewer', { isAdmin: false, isSuperAdmin: false, permissions: MEMBER_PERMISSIONS }],
    [
      'View as member',
      {
        isAdmin: false,
        isSuperAdmin: false,
        permissions: MEMBER_PERMISSIONS,
        viewAsMember: true,
      },
    ],
  ])(
    'shows flat Directory (Users, Groups, Roles, Quotas) and Hub Resources in Orchestration for %s',
    async (_label, status) => {
      adminStatusBody = status;
      const el = await mount({ id: 'u-dir', role: 'member' });

      expect(managementLinks(el)[managementLinks(el).length - 1]).toBe('/settings');
      expect(adminSectionTitle(el)).toBe('Directory');
      expect(adminGroups(el)).toEqual([]);
      expect(el.shadowRoot!.querySelectorAll('.nav-subheading').length).toBe(0);
      expect(adminLinks(el)).toEqual([
        '/admin/users',
        '/admin/groups',
        '/admin/roles',
        '/admin/quotas',
      ]);
    }
  );

  it('shows Directory flat for a member holding only quota.read (even when isAdmin is false)', async () => {
    adminStatusBody = { isAdmin: false, isSuperAdmin: false, permissions: ['quota.read'] };
    const el = await mount({ id: 'u-quota-only', role: 'member' });
    await vi.waitFor(() => expect(adminLinks(el)).toEqual(['/admin/quotas']));
    expect(adminSectionTitle(el)).toBe('Directory');
    expect(adminGroups(el)).toEqual([]);
  });

  it('hides the Admin section and Hub Resources for a member without admin or settings permissions', async () => {
    adminStatusBody = { isAdmin: false, isSuperAdmin: false, permissions: ['inbox.read'] };
    const el = await mount({ id: 'u-member', role: 'member' });
    expect(el.shadowRoot!.querySelector('.admin-section')).toBeNull();
    expect(managementLinks(el)).not.toContain('/settings');
  });

  it('renders Admin flat with no subheading when only one non-empty group is visible', async () => {
    adminStatusBody = {
      isAdmin: false,
      isSuperAdmin: false,
      permissions: ['hub.health.read'],
    };
    const el = await mount({ id: 'u-health-only', role: 'member' });
    expect(adminSectionTitle(el)).toBe('Admin');
    expect(adminGroups(el)).toEqual([]);
    expect(el.shadowRoot!.querySelectorAll('.nav-subheading').length).toBe(0);
    expect(adminLinks(el)).toEqual(['/admin/monitoring']);
  });

  it('shows Monitoring flat for a metrics-only role', async () => {
    adminStatusBody = {
      isAdmin: false,
      isSuperAdmin: false,
      permissions: ['hub.metrics.read'],
    };
    const el = await mount({ id: 'u-metrics', role: 'member' });
    await vi.waitFor(() => expect(adminLinks(el)).toEqual(['/admin/monitoring']));
    expect(adminSectionTitle(el)).toBe('Admin');
    expect(adminGroups(el)).toEqual([]);
  });

  it('shows Integrations flat (and not /admin/skill-registries) for a role with only skill.register', async () => {
    adminStatusBody = { isAdmin: false, isSuperAdmin: false, permissions: ['skill.register'] };
    const el = await mount({ id: 'u-skill-reg', role: 'member' });
    await vi.waitFor(() => expect(adminLinks(el)).toEqual(['/admin/integrations']));
    expect(adminSectionTitle(el)).toBe('Admin');
    expect(adminGroups(el)).toEqual([]);
  });

  it('omits empty groups when a user has items in two of three groups', async () => {
    adminStatusBody = {
      isAdmin: true,
      isSuperAdmin: false,
      permissions: ['user.read', 'group.list', 'role.read', 'hub.health.read'],
    };
    const el = await mount({ id: 'u-two-groups', role: 'member' });
    expect(adminSectionTitle(el)).toBe('Admin');
    expect(adminGroups(el)).toEqual([
      {
        id: 'access',
        title: 'Access & Identity',
        links: ['/admin/users', '/admin/groups', '/admin/roles'],
      },
      {
        id: 'operations',
        title: 'Operations',
        links: ['/admin/monitoring'],
      },
    ]);
  });

  it('renders subheadings as fixed, non-focusable headings with no aria-expanded and writes no localStorage', async () => {
    adminStatusBody = { isAdmin: true, isSuperAdmin: true, permissions: [] };
    const el = await mount({ id: 'u-a11y', role: 'admin' });

    const subheadings = Array.from(el.shadowRoot!.querySelectorAll('.nav-subheading'));
    expect(subheadings).toHaveLength(3);
    for (const heading of subheadings) {
      expect(heading.tagName).toBe('DIV');
      expect(heading.getAttribute('role')).toBe('heading');
      expect(heading.getAttribute('aria-level')).toBe('3');
      expect(heading.hasAttribute('tabindex')).toBe(false);
      expect(heading.hasAttribute('aria-expanded')).toBe(false);
      expect(heading.querySelector('button, a, sl-icon')).toBeNull();
    }
    expect(el.shadowRoot!.querySelectorAll('.nav-group-rule').length).toBe(0);
    expect(localStorage.length).toBe(0);
  });

  it('adds hairline separators between groups and enables tooltips in the collapsed rail', async () => {
    adminStatusBody = { isAdmin: true, isSuperAdmin: true, permissions: [] };
    const el = await mount({ id: 'u-rail', role: 'admin' }, { collapsed: true });

    const rules = el.shadowRoot!.querySelectorAll('.admin-section .nav-group-rule');
    expect(rules).toHaveLength(2);
    for (const rule of rules) {
      expect(rule.getAttribute('aria-hidden')).toBe('true');
    }

    const tooltips = Array.from(el.shadowRoot!.querySelectorAll('.admin-section sl-tooltip'));
    expect(tooltips.length).toBeGreaterThan(0);
    for (const tip of tooltips) {
      expect(tip.hasAttribute('disabled')).toBe(false);
    }
  });

  it('highlights Hub Resources in Orchestration when on /settings/templates/:id', async () => {
    adminStatusBody = { isAdmin: false, isSuperAdmin: false, permissions: MEMBER_PERMISSIONS };
    const el = await mount(
      { id: 'u-tpl', role: 'member' },
      { currentPath: '/settings/templates/tpl-123' }
    );

    const mgmt = sectionByTitle(el, 'Orchestration')!;
    const hubResourcesLink = mgmt.querySelector('a[href="/settings"]');
    expect(hubResourcesLink).not.toBeNull();
    expect(hubResourcesLink!.classList.contains('active')).toBe(true);
  });

  it('keeps the nav container scrollable for tall admin lists on short viewports', async () => {
    const cssText = (await import('./nav.js')).ScionNav.styles.toString();
    expect(cssText).toMatch(/\.nav-container\s*\{[^}]*overflow-y:\s*auto/);
    expect(cssText).toMatch(/:host\(\[collapsed\]\)\s*\.nav-subheading\s*\{[^}]*display:\s*none/);
  });
});
