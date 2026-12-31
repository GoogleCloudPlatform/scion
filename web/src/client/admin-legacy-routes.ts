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
 * Pure legacy redirect helpers for Admin → Integrations and Admin → Monitoring.
 * Kept in a zero-dependency leaf module so `client/main.ts` does not pull
 * `admin-integrations-tabs.ts` or `admin-monitoring-tabs.ts` (and their lazy
 * tab loaders / Vite preload metadata) into the entry chunk.
 */

export const INTEGRATION_TAB_ID_LIST = [
  'chat',
  'github',
  'jira',
  'scim',
  'scm-providers',
  'skill-registries',
] as const;

export type IntegrationTabId = (typeof INTEGRATION_TAB_ID_LIST)[number];

export const INTEGRATION_TAB_IDS: ReadonlySet<string> = new Set(INTEGRATION_TAB_ID_LIST);

export function isIntegrationTabId(segment: string): segment is IntegrationTabId {
  return INTEGRATION_TAB_IDS.has(segment);
}

function safeDecodeURIComponent(value: string): string | null {
  try {
    return decodeURIComponent(value);
  } catch {
    return null;
  }
}

/**
 * Legacy redirect helper:
 * - /admin/skill-registries[/:id] -> /admin/integrations/skill-registries[/:id]
 * - /admin/integrations/{name} where {name} is not a registered tab id -> /admin/integrations/chat/{name}
 */
export function legacyIntegrationRedirect(pathname: string): string | null {
  if (pathname === '/admin/skill-registries') {
    return '/admin/integrations/skill-registries';
  }
  const skillRegMatch = pathname.match(/^\/admin\/skill-registries\/([^/]+)$/);
  if (skillRegMatch) {
    if (safeDecodeURIComponent(skillRegMatch[1]) === null) return null;
    return `/admin/integrations/skill-registries/${skillRegMatch[1]}`;
  }
  const match = pathname.match(/^\/admin\/integrations\/([^/]+)$/);
  if (!match) return null;
  const segment = safeDecodeURIComponent(match[1]);
  if (segment === null || isIntegrationTabId(segment)) return null;
  return `/admin/integrations/chat/${match[1]}`;
}

const LEGACY_MONITORING_REDIRECTS: Record<string, string> = {
  '/health': '/admin/monitoring/health',
  '/admin/health': '/admin/monitoring/health',
  '/metrics': '/admin/monitoring/metrics',
  '/admin/metrics': '/admin/monitoring/metrics',
  '/admin/diagnostics': '/admin/monitoring/diagnostics',
};

/**
 * Client-side redirect helper for legacy Health, Metrics, and Diagnostics URLs.
 * Note: server-side GET /health remains an unauthenticated JSON health check
 * (pkg/hub/web.go); this redirect applies only inside the SPA client router.
 */
export function legacyMonitoringRedirect(pathname: string): string | null {
  return LEGACY_MONITORING_REDIRECTS[pathname] ?? null;
}

/** Legacy Hub Build Packs path moved under Hub Resources → Artifact Kits. */
export const LEGACY_ARTIFACT_BUILD_PACKS_PATH = '/admin/artifact-build-packs';

/** Canonical Hub Resources tab target for the legacy Hub Build Packs path. */
export const HUB_ARTIFACT_KITS_PATH = '/settings?tab=artifact-kits';

/**
 * Guarded redirect helper for the legacy Hub Build Packs admin route.
 * Only redirects when the caller has already verified both the
 * `hub.artifact_build_packs` experiment and Hub admin eligibility.
 */
export function legacyArtifactBuildPacksRedirect(
  pathname: string,
  eligible: boolean
): string | null {
  if (pathname === LEGACY_ARTIFACT_BUILD_PACKS_PATH && eligible) {
    return HUB_ARTIFACT_KITS_PATH;
  }
  return null;
}
