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
 * Shared permission utilities for admin UI progressive exposure.
 *
 * Centralizes the AdminStatus type, permission checking helper, and
 * static mappings from nav items / routes to gate permissions. All nav,
 * route guard, and settings page changes import from this module.
 */

// ---------------------------------------------------------------------------
// Types
// ---------------------------------------------------------------------------

/**
 * Enhanced admin status returned by GET /api/v1/auth/admin-status.
 * Phase 1 added the `permissions` array to the response.
 */
export interface AdminStatus {
  /**
   * True only for hub admins and super admins. A member can hold
   * system-scoped permissions without being an admin, so UI gating reads
   * `permissions` (via hasAnyPermission), not this flag.
   */
  isAdmin: boolean;
  isSuperAdmin: boolean;
  permissions: string[];
  /** True while the current browser session is in "View as member" mode. */
  viewAsMember?: boolean;
}

// ---------------------------------------------------------------------------
// Permission checker
// ---------------------------------------------------------------------------

/**
 * Check whether the user holds ANY of the specified gate permissions.
 * Super-admin users always pass (they hold all permissions implicitly).
 *
 * @param adminStatus - The user's admin status, or null if unauthenticated.
 * @param requiredPermissions - One or more permission IDs; the check uses
 *   OR logic (any single match is sufficient).
 * @returns true if the user should be granted access.
 */
export function hasAnyPermission(
  adminStatus: AdminStatus | null,
  requiredPermissions: string[]
): boolean {
  if (!adminStatus) return false;
  if (adminStatus.isSuperAdmin) return true;
  return requiredPermissions.some((p) => adminStatus.permissions?.includes(p));
}

// ---------------------------------------------------------------------------
// Settings tab gate permissions (union used for the /settings nav item)
// ---------------------------------------------------------------------------

/**
 * The complete set of permissions that gate individual settings tabs.
 * The `/settings` nav item is visible when the user holds ANY of these.
 */
const SETTINGS_PERMISSIONS: string[] = [
  'hub.env_vars.read',
  'hub.config.read',
  'template.list',
  'template.read',
  'harness_config.list',
  'harness_config.read',
  'hub.lifecycle_hooks.read',
  'gcp_service_account.list',
  'gcp_service_account.read',
  'skill.list',
  'skill.read',
  'hub.project_defaults.read',
];

// ---------------------------------------------------------------------------
// Nav-item-to-permission mapping
// ---------------------------------------------------------------------------

/**
 * Maps each admin-scopeable nav item path to the gate permissions that
 * control its visibility. An item is shown when the user holds ANY of
 * its gate permissions (OR logic).
 */
export const NAV_PERMISSION_MAP: Record<string, string[]> = {
  '/settings': SETTINGS_PERMISSIONS,
  '/admin/access-settings': ['hub.config.read'],
  '/admin/server-config': ['hub.config.read'],
  '/admin/branding': ['hub.config.read'],
  '/admin/voice': ['hub.config.read'],
  '/admin/federation': ['hub.config.read'],
  '/admin/integrations': [
    'hub.integrations.read',
    'hub.github_app.read',
    'hub.scim.read',
    'skill.register',
  ],
  '/admin/system-one': ['system_one_instance.read'],
  '/admin/scheduler': ['hub.scheduler.read'],
  '/admin/users': ['user.read'],
  '/admin/groups': ['group.read', 'group.list'],
  '/admin/roles': ['role.read'],
  '/admin/role-bindings': ['role_binding.read'],
  '/admin/access-boundaries': ['access_constraint.read', 'access_constraint.admin'],
  '/admin/quotas': ['quota.read'],
  '/admin/pricing': ['hub.config.read'],
  '/admin/operations-settings': ['hub.config.read'],
  '/admin/monitoring': ['hub.health.read', 'hub.metrics.read'],
};

// ---------------------------------------------------------------------------
// Route-to-permission mapping (keyed by component tag)
// ---------------------------------------------------------------------------

/**
 * Maps each admin route's component tag to the gate permissions that
 * control access. Mirrors the nav mapping but uses component tags for
 * route-guard integration.
 */
export const ROUTE_PERMISSION_MAP: Record<string, string[]> = {
  'scion-page-settings': SETTINGS_PERMISSIONS,
  'scion-page-admin-server-config': ['hub.config.read'],
  'scion-page-admin-access-settings': ['hub.config.read'],
  'scion-page-admin-operations-settings': ['hub.config.read'],
  'scion-page-admin-branding': ['hub.config.read'],
  'scion-page-admin-voice': ['hub.config.read'],
  'scion-page-admin-federation': ['hub.config.read'],
  'scion-page-admin-integrations': [
    'hub.integrations.read',
    'hub.github_app.read',
    'hub.scim.read',
    'skill.register',
  ],
  'scion-page-admin-system-one': ['system_one_instance.read'],
  'scion-page-admin-scheduler': ['hub.scheduler.read'],
  'scion-page-admin-users': ['user.read'],
  'scion-page-admin-groups': ['group.read', 'group.list'],
  'scion-page-admin-group-detail': ['group.read', 'group.list'],
  'scion-page-admin-roles': ['role.read'],
  'scion-page-admin-role-detail': ['role.read'],
  'scion-page-admin-role-bindings': ['role_binding.read'],
  'scion-page-admin-access-boundaries': ['access_constraint.read', 'access_constraint.admin'],
  'scion-page-admin-access-boundary-detail': ['access_constraint.read', 'access_constraint.admin'],
  'scion-page-admin-access-boundary-editor': ['access_constraint.admin'],
  'scion-page-admin-quotas': ['quota.read'],
  'scion-page-admin-pricing': ['hub.config.read'],
  'scion-page-admin-monitoring': ['hub.health.read', 'hub.metrics.read'],
};

// ---------------------------------------------------------------------------
// Settings tab gate permissions
// ---------------------------------------------------------------------------

/**
 * Maps each settings tab panel name to the gate permissions that control
 * its visibility. A tab is shown when the user holds ANY of its gate
 * permissions (OR logic). Super-admin users see all tabs.
 */
export const TAB_PERMISSION_MAP: Record<string, string[]> = {
  // The hub-level environment variable list needs its own read permission;
  // hub.settings.read alone does not grant it.
  'env-vars': ['hub.env_vars.read'],
  // The hub settings tab lists hub-scoped entries, and that list call
  // returns 403 for anyone but a legacy admin (user role 'admin'), so
  // hub.settings.read is not enough: every hub role holds it. No gate
  // permission means the tab is shown to super-admins only.
  secrets: [],
  templates: ['template.list', 'template.read'],
  'artifact-kits': ['hub.config.read'],
  'harness-configs': ['harness_config.list', 'harness_config.read'],
  'pre-start-hooks': ['hub.lifecycle_hooks.read'],
  'service-accounts': ['gcp_service_account.list', 'gcp_service_account.read'],
  skills: ['skill.list', 'skill.read'],
  'project-templates': ['hub.project_defaults.read'],
};

/**
 * Whether the user is eligible to administer the Hub-wide Artifact Kits
 * catalog (matches pkg/hub/deps_artifactpacks.go requireArtifactPackHubAdmin:
 * real Hub admin or super-admin, not in View as member mode, holding
 * hub.config.read).
 */
export function canAccessHubArtifactKits(adminStatus: AdminStatus | null): boolean {
  if (!adminStatus || adminStatus.viewAsMember) return false;
  if (!adminStatus.isAdmin && !adminStatus.isSuperAdmin) return false;
  return hasAnyPermission(adminStatus, ['hub.config.read']);
}

/**
 * Whether a settings tab is visible to the user. A tab with no entry in
 * TAB_PERMISSION_MAP is visible only to super-admins.
 */
export function isSettingsTabVisible(adminStatus: AdminStatus | null, tab: string): boolean {
  if (tab === 'artifact-kits') {
    return canAccessHubArtifactKits(adminStatus);
  }
  return hasAnyPermission(adminStatus, TAB_PERMISSION_MAP[tab] ?? []);
}

/**
 * Whether the user may add, edit or delete hub-level environment variables.
 * The hub only accepts these writes from super-admins; holders of
 * hub.env_vars.read alone get the read-only list.
 */
export function canEditHubEnvVars(adminStatus: AdminStatus | null): boolean {
  return adminStatus?.isSuperAdmin === true;
}

/**
 * Whether the user may run the bulk scope re-issue (reset-auth-all with
 * reissue_scopes). The hub accepts it from super-admins only and stays the
 * authority; this only decides whether the control is shown.
 */
export function canReissueAllScopes(adminStatus: AdminStatus | null): boolean {
  return adminStatus?.isSuperAdmin === true;
}

/**
 * Whether the user may view and toggle hub experiments in the Experiments tab.
 * Super-admins pass implicitly via hasAnyPermission; holders of
 * hub.experiments.update also pass.
 */
export function canManageExperiments(adminStatus: AdminStatus | null): boolean {
  return hasAnyPermission(adminStatus, ['hub.experiments.update']);
}

// ---------------------------------------------------------------------------
// Super-admin-only routes
// ---------------------------------------------------------------------------

/**
 * Routes that require super-admin (`user.role === 'admin'`).
 * These are not gated by the permissions array — only super-admins
 * may access them.
 */
export const SUPERADMIN_ROUTES = new Set(['scion-page-admin-maintenance']);
