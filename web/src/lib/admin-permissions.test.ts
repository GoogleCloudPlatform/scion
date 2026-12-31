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
 * admin-permissions — permission mapping tests.
 *
 * Validates the canonical access_constraint.read and access_constraint.admin
 * permission IDs used for Access Constraints routes.
 */

import { describe, it, expect } from 'vitest';
import {
  NAV_PERMISSION_MAP,
  ROUTE_PERMISSION_MAP,
  canAccessHubArtifactKits,
  canEditHubEnvVars,
  canManageExperiments,
  hasAnyPermission,
  TAB_PERMISSION_MAP,
  isSettingsTabVisible,
  type AdminStatus,
} from './admin-permissions.js';

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

function adminWithPermissions(...perms: string[]): AdminStatus {
  return { isAdmin: true, isSuperAdmin: false, permissions: perms };
}

// ---------------------------------------------------------------------------
// Canonical access_constraint.* permissions
// ---------------------------------------------------------------------------

describe('admin-permissions: access_constraint permissions', () => {
  it('NAV_PERMISSION_MAP uses access_constraint.read for the list route', () => {
    const perms = NAV_PERMISSION_MAP['/admin/access-boundaries'];
    expect(perms).toBeDefined();
    expect(perms).toContain('access_constraint.read');
    expect(perms).toContain('access_constraint.admin');
  });

  it('NAV_PERMISSION_MAP does NOT contain access_boundary permissions', () => {
    const perms = NAV_PERMISSION_MAP['/admin/access-boundaries'];
    expect(perms).not.toContain('access_boundary.read');
    expect(perms).not.toContain('access_boundary.admin');
  });

  it('ROUTE_PERMISSION_MAP uses access_constraint.* for list page', () => {
    const perms = ROUTE_PERMISSION_MAP['scion-page-admin-access-boundaries'];
    expect(perms).toBeDefined();
    expect(perms).toContain('access_constraint.read');
    expect(perms).toContain('access_constraint.admin');
    expect(perms).not.toContain('access_boundary.read');
    expect(perms).not.toContain('access_boundary.admin');
  });

  it('ROUTE_PERMISSION_MAP uses access_constraint.* for detail page', () => {
    const perms = ROUTE_PERMISSION_MAP['scion-page-admin-access-boundary-detail'];
    expect(perms).toBeDefined();
    expect(perms).toContain('access_constraint.read');
    expect(perms).toContain('access_constraint.admin');
    expect(perms).not.toContain('access_boundary.read');
    expect(perms).not.toContain('access_boundary.admin');
  });

  it('ROUTE_PERMISSION_MAP uses access_constraint.admin for editor page', () => {
    const perms = ROUTE_PERMISSION_MAP['scion-page-admin-access-boundary-editor'];
    expect(perms).toBeDefined();
    expect(perms).toContain('access_constraint.admin');
    expect(perms).not.toContain('access_boundary.admin');
  });

  it('no permission map entry contains access_boundary prefix', () => {
    const allPerms = [
      ...Object.values(NAV_PERMISSION_MAP).flat(),
      ...Object.values(ROUTE_PERMISSION_MAP).flat(),
    ];
    const wrongPerms = allPerms.filter((p) => p.startsWith('access_boundary.'));
    expect(wrongPerms).toEqual([]);
  });
});

// ---------------------------------------------------------------------------
// hasAnyPermission with access_constraint permissions
// ---------------------------------------------------------------------------

describe('hasAnyPermission: access_constraint permissions', () => {
  it('grants access when user holds access_constraint.read', () => {
    const admin = adminWithPermissions('access_constraint.read');
    const perms = NAV_PERMISSION_MAP['/admin/access-boundaries']!;
    expect(hasAnyPermission(admin, perms)).toBe(true);
  });

  it('grants access when user holds access_constraint.admin', () => {
    const admin = adminWithPermissions('access_constraint.admin');
    const perms = NAV_PERMISSION_MAP['/admin/access-boundaries']!;
    expect(hasAnyPermission(admin, perms)).toBe(true);
  });

  it('denies access when user holds only access_boundary.read (wrong ID)', () => {
    const admin = adminWithPermissions('access_boundary.read');
    const perms = NAV_PERMISSION_MAP['/admin/access-boundaries']!;
    expect(hasAnyPermission(admin, perms)).toBe(false);
  });

  it('super-admin always passes', () => {
    const superAdmin: AdminStatus = {
      isAdmin: true,
      isSuperAdmin: true,
      permissions: [],
    };
    const perms = NAV_PERMISSION_MAP['/admin/access-boundaries']!;
    expect(hasAnyPermission(superAdmin, perms)).toBe(true);
  });

  it('returns false for null admin status', () => {
    const perms = NAV_PERMISSION_MAP['/admin/access-boundaries']!;
    expect(hasAnyPermission(null, perms)).toBe(false);
  });
});

// ---------------------------------------------------------------------------
// Settings tab gating: each tab is gated on the permission its data needs
// ---------------------------------------------------------------------------

describe('admin-permissions: settings environment variables and hub settings tabs', () => {
  // System-scope permissions of the built-in roles relevant to these tabs.
  const hubAdmin = adminWithPermissions(
    'hub.settings.read',
    'hub.settings.update',
    'hub.env_vars.read'
  );
  const hubMember: AdminStatus = {
    isAdmin: true,
    isSuperAdmin: false,
    permissions: ['hub.settings.read', 'template.read'],
  };
  const hubViewer = adminWithPermissions('hub.settings.read');
  const superAdmin: AdminStatus = { isAdmin: true, isSuperAdmin: true, permissions: [] };

  it('shows the environment variables tab read-only to a hub admin', () => {
    expect(isSettingsTabVisible(hubAdmin, 'env-vars')).toBe(true);
    expect(canEditHubEnvVars(hubAdmin)).toBe(false);
  });

  // The hub settings tab must match its list call, which admits only a
  // legacy admin (isSuperAdmin); hub roles get a 403 from it even though
  // they all hold hub.settings.read.
  it('shows the hub settings tab to a legacy hub admin (super-admin)', () => {
    expect(isSettingsTabVisible(superAdmin, 'secrets')).toBe(true);
  });

  it('hides the hub settings tab from hub-admin, member and viewer roles', () => {
    expect(isSettingsTabVisible(hubAdmin, 'secrets')).toBe(false);
    expect(isSettingsTabVisible(hubMember, 'secrets')).toBe(false);
    expect(isSettingsTabVisible(hubViewer, 'secrets')).toBe(false);
    expect(isSettingsTabVisible(adminWithPermissions('hub.env_vars.read'), 'secrets')).toBe(false);
  });

  it('keeps the environment variables tab visible to the hub roles that hold its permission', () => {
    expect(isSettingsTabVisible(hubAdmin, 'env-vars')).toBe(true);
    expect(isSettingsTabVisible(hubMember, 'env-vars')).toBe(false);
    expect(isSettingsTabVisible(hubViewer, 'env-vars')).toBe(false);
  });

  it('hides the environment variables tab without hub.env_vars.read', () => {
    expect(isSettingsTabVisible(hubMember, 'env-vars')).toBe(false);
  });

  it('shows both tabs, editable, to a super-admin', () => {
    expect(isSettingsTabVisible(superAdmin, 'env-vars')).toBe(true);
    expect(isSettingsTabVisible(superAdmin, 'secrets')).toBe(true);
    expect(canEditHubEnvVars(superAdmin)).toBe(true);
  });

  it('shows the settings nav item to a holder of hub.env_vars.read only', () => {
    const readOnly = adminWithPermissions('hub.env_vars.read');
    expect(hasAnyPermission(readOnly, NAV_PERMISSION_MAP['/settings']!)).toBe(true);
    expect(hasAnyPermission(readOnly, ROUTE_PERMISSION_MAP['scion-page-settings']!)).toBe(true);
  });

  // The Settings nav item (nav.ts) and the settings route guard (main.ts)
  // both check hasAnyPermission against these entries. A permission that
  // shows no settings tab must not show the nav item either.
  const settingsNav = NAV_PERMISSION_MAP['/settings']!;
  const settingsRoute = ROUTE_PERMISSION_MAP['scion-page-settings']!;

  it('hides the Settings nav item and route from a holder of hub.settings.read only', () => {
    expect(hasAnyPermission(hubViewer, settingsNav)).toBe(false);
    expect(hasAnyPermission(hubViewer, settingsRoute)).toBe(false);
  });

  it('shows the Settings nav item and route to a hub member with a tab permission', () => {
    expect(hasAnyPermission(hubMember, settingsNav)).toBe(true);
    expect(hasAnyPermission(hubMember, settingsRoute)).toBe(true);
  });

  it('shows the Settings nav item and route to a super-admin', () => {
    expect(hasAnyPermission(superAdmin, settingsNav)).toBe(true);
    expect(hasAnyPermission(superAdmin, settingsRoute)).toBe(true);
  });

  it('shows the Settings nav item for exactly the permissions that show a tab', () => {
    const tabPerms = [...new Set(Object.values(TAB_PERMISSION_MAP).flat())].sort();
    expect([...settingsNav].sort()).toEqual(tabPerms);
    expect([...settingsRoute].sort()).toEqual(tabPerms);
  });

  it('denies everything for a null admin status', () => {
    expect(isSettingsTabVisible(null, 'env-vars')).toBe(false);
    expect(canEditHubEnvVars(null)).toBe(false);
    expect(canAccessHubArtifactKits(null)).toBe(false);
    expect(isSettingsTabVisible(null, 'artifact-kits')).toBe(false);
  });

  it('gates the artifact-kits tab on real Hub admin / super-admin with hub.config.read and rejects viewAsMember', () => {
    const configHubAdmin = adminWithPermissions('hub.config.read');
    const customConfigMember: AdminStatus = {
      isAdmin: false,
      isSuperAdmin: false,
      permissions: ['hub.config.read'],
    };
    const viewAsMemberAdmin: AdminStatus = {
      isAdmin: true,
      isSuperAdmin: false,
      permissions: ['hub.config.read'],
      viewAsMember: true,
    };

    expect(canAccessHubArtifactKits(superAdmin)).toBe(true);
    expect(isSettingsTabVisible(superAdmin, 'artifact-kits')).toBe(true);
    expect(canAccessHubArtifactKits(configHubAdmin)).toBe(true);
    expect(isSettingsTabVisible(configHubAdmin, 'artifact-kits')).toBe(true);
    expect(canAccessHubArtifactKits(customConfigMember)).toBe(false);
    expect(isSettingsTabVisible(customConfigMember, 'artifact-kits')).toBe(false);
    expect(canAccessHubArtifactKits(viewAsMemberAdmin)).toBe(false);
    expect(isSettingsTabVisible(viewAsMemberAdmin, 'artifact-kits')).toBe(false);
    expect(isSettingsTabVisible(hubMember, 'artifact-kits')).toBe(false);
  });
});

// ---------------------------------------------------------------------------
// Gating reads permissions, not isAdmin
// ---------------------------------------------------------------------------

describe('hasAnyPermission: members with system permissions', () => {
  // isAdmin is true only for hub admins and super admins; a member can hold
  // system-scoped permissions with isAdmin false.
  const member = (...perms: string[]): AdminStatus => ({
    isAdmin: false,
    isSuperAdmin: false,
    permissions: perms,
  });

  it('opens the admin page a member holds a permission for', () => {
    expect(hasAnyPermission(member('quota.read'), NAV_PERMISSION_MAP['/admin/quotas'])).toBe(true);
    expect(
      hasAnyPermission(member('quota.read'), ROUTE_PERMISSION_MAP['scion-page-admin-quotas'])
    ).toBe(true);
  });

  it('keeps other admin pages closed for that member', () => {
    expect(hasAnyPermission(member('quota.read'), NAV_PERMISSION_MAP['/admin/users'])).toBe(false);
    expect(isSettingsTabVisible(member('quota.read'), 'secrets')).toBe(false);
  });

  it('does not open an admin page from isAdmin alone', () => {
    const adminWithoutPermissions: AdminStatus = {
      isAdmin: true,
      isSuperAdmin: false,
      permissions: [],
    };
    expect(hasAnyPermission(adminWithoutPermissions, NAV_PERMISSION_MAP['/admin/quotas'])).toBe(
      false
    );
  });
});

// ---------------------------------------------------------------------------
// Federation page follows the server-config permission it calls
// ---------------------------------------------------------------------------

describe('admin-permissions: federation page', () => {
  it('gates the federation nav item and route on hub.config.read', () => {
    expect(NAV_PERMISSION_MAP['/admin/federation']).toEqual(['hub.config.read']);
    expect(ROUTE_PERMISSION_MAP['scion-page-admin-federation']).toEqual(['hub.config.read']);
  });

  it('opens the federation page to a holder of hub.config.read', () => {
    const hubAdmin = adminWithPermissions('hub.config.read', 'hub.config.update');
    expect(hasAnyPermission(hubAdmin, NAV_PERMISSION_MAP['/admin/federation'])).toBe(true);
    expect(hasAnyPermission(hubAdmin, ROUTE_PERMISSION_MAP['scion-page-admin-federation'])).toBe(
      true
    );
  });

  it('keeps the federation page closed without hub.config.read', () => {
    const other = adminWithPermissions('quota.read');
    expect(hasAnyPermission(other, NAV_PERMISSION_MAP['/admin/federation'])).toBe(false);
  });
});

describe('admin-permissions: integrations page (M2.1)', () => {
  it('admits hub.integrations.read, hub.github_app.read, hub.scim.read, or skill.register on nav and route', () => {
    expect(NAV_PERMISSION_MAP['/admin/integrations']).toEqual([
      'hub.integrations.read',
      'hub.github_app.read',
      'hub.scim.read',
      'skill.register',
    ]);
    expect(ROUTE_PERMISSION_MAP['scion-page-admin-integrations']).toEqual([
      'hub.integrations.read',
      'hub.github_app.read',
      'hub.scim.read',
      'skill.register',
    ]);
    expect(NAV_PERMISSION_MAP['/admin/skill-registries']).toBeUndefined();
    expect(ROUTE_PERMISSION_MAP['scion-page-admin-skill-registries']).toBeUndefined();
    expect(ROUTE_PERMISSION_MAP['scion-page-admin-skill-registry-detail']).toBeUndefined();
  });

  it('admits a scim-only role (hub.scim.read only)', () => {
    const scimOnly = adminWithPermissions('hub.scim.read');
    expect(hasAnyPermission(scimOnly, NAV_PERMISSION_MAP['/admin/integrations'])).toBe(true);
    expect(hasAnyPermission(scimOnly, ROUTE_PERMISSION_MAP['scion-page-admin-integrations'])).toBe(
      true
    );
  });

  it('admits a skill-registries-only role (skill.register only)', () => {
    const skillsOnly = adminWithPermissions('skill.register');
    expect(hasAnyPermission(skillsOnly, NAV_PERMISSION_MAP['/admin/integrations'])).toBe(true);
    expect(
      hasAnyPermission(skillsOnly, ROUTE_PERMISSION_MAP['scion-page-admin-integrations'])
    ).toBe(true);
  });

  it('admits a github-only role (hub.github_app.read without hub.integrations.read)', () => {
    const ghOnly = adminWithPermissions('hub.github_app.read', 'hub.github_app.update');
    expect(hasAnyPermission(ghOnly, NAV_PERMISSION_MAP['/admin/integrations'])).toBe(true);
    expect(hasAnyPermission(ghOnly, ROUTE_PERMISSION_MAP['scion-page-admin-integrations'])).toBe(
      true
    );
  });

  it('admits an integrations-only role (hub.integrations.read without hub.github_app.read)', () => {
    const chatOnly = adminWithPermissions('hub.integrations.read');
    expect(hasAnyPermission(chatOnly, NAV_PERMISSION_MAP['/admin/integrations'])).toBe(true);
    expect(hasAnyPermission(chatOnly, ROUTE_PERMISSION_MAP['scion-page-admin-integrations'])).toBe(
      true
    );
  });

  it('denies a role with neither hub.integrations.read nor hub.github_app.read', () => {
    const neither = adminWithPermissions('quota.read');
    expect(hasAnyPermission(neither, NAV_PERMISSION_MAP['/admin/integrations'])).toBe(false);
    expect(hasAnyPermission(neither, ROUTE_PERMISSION_MAP['scion-page-admin-integrations'])).toBe(
      false
    );
  });
});

describe('admin-permissions: canManageExperiments', () => {
  it('returns false when admin status is null', () => {
    expect(canManageExperiments(null)).toBe(false);
  });

  it('returns false for a hub admin without hub.experiments.update', () => {
    const hubAdmin = adminWithPermissions('hub.config.read', 'hub.config.update');
    expect(canManageExperiments(hubAdmin)).toBe(false);
  });

  it('returns true for a super-admin', () => {
    expect(canManageExperiments({ isAdmin: true, isSuperAdmin: true, permissions: [] })).toBe(true);
  });

  it('returns true for a holder of hub.experiments.update', () => {
    const holder = adminWithPermissions('hub.config.read', 'hub.experiments.update');
    expect(canManageExperiments(holder)).toBe(true);
  });
});

describe('admin-permissions: monitoring page (P6)', () => {
  it('admits hub.health.read, hub.metrics.read, or super-admin on nav and route', () => {
    expect(NAV_PERMISSION_MAP['/admin/monitoring']).toEqual([
      'hub.health.read',
      'hub.metrics.read',
    ]);
    expect(ROUTE_PERMISSION_MAP['scion-page-admin-monitoring']).toEqual([
      'hub.health.read',
      'hub.metrics.read',
    ]);
    expect(
      hasAnyPermission(
        adminWithPermissions('hub.health.read'),
        NAV_PERMISSION_MAP['/admin/monitoring']
      )
    ).toBe(true);
    expect(
      hasAnyPermission(
        adminWithPermissions('hub.metrics.read'),
        NAV_PERMISSION_MAP['/admin/monitoring']
      )
    ).toBe(true);
    expect(
      hasAnyPermission(
        { isAdmin: true, isSuperAdmin: true, permissions: [] },
        NAV_PERMISSION_MAP['/admin/monitoring']
      )
    ).toBe(true);
    expect(
      hasAnyPermission(adminWithPermissions('quota.read'), NAV_PERMISSION_MAP['/admin/monitoring'])
    ).toBe(false);
  });

  it('removes scion-page-diagnostics from SUPERADMIN_ROUTES', async () => {
    const { SUPERADMIN_ROUTES } = await import('./admin-permissions.js');
    expect(SUPERADMIN_ROUTES.has('scion-page-diagnostics')).toBe(false);
    expect(SUPERADMIN_ROUTES.has('scion-page-admin-maintenance')).toBe(true);
  });
});
