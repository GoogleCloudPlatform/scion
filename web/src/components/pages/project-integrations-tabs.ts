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

export interface ProjectIntegrationTabContext {
  /** Caller has project owner/admin capabilities (`update`, `delete`, or `manage`). */
  canManageProject: boolean;
  /** Hub GitHub App is configured and the project's remote is on the App host. */
  canShowGitHub: boolean;
}

export interface ProjectIntegrationTab {
  id: string;
  label: string;
  icon: string;
  tag: string;
  load: () => Promise<unknown>;
  visible: (ctx: ProjectIntegrationTabContext) => boolean;
}

/**
 * Client-side registry of Project → Integrations tabs.
 * Tab ids are reserved path segments under /projects/:id/integrations/<id>.
 * Adding an integration tab is one entry here plus one lazily loaded component.
 */
export const PROJECT_INTEGRATION_TABS: readonly ProjectIntegrationTab[] = [
  {
    id: 'github',
    label: 'GitHub',
    icon: 'github',
    tag: 'scion-page-project-github',
    load: () => import('./project-github.js'),
    visible: (ctx) => ctx.canManageProject && ctx.canShowGitHub,
  },
];

export const PROJECT_INTEGRATION_TAB_IDS = new Set(PROJECT_INTEGRATION_TABS.map((t) => t.id));

export function isProjectIntegrationTabId(segment: string): boolean {
  return PROJECT_INTEGRATION_TAB_IDS.has(segment);
}

function safeDecodeURIComponent(value: string): string | null {
  try {
    return decodeURIComponent(value);
  } catch {
    return null;
  }
}

/**
 * Legacy redirect helper for project integration routes:
 * - /projects/:id/github[?tab=...&add=...] -> /projects/:id/integrations/github[?tab=...&add=...]
 *
 * Accepts either a bare pathname (with an optional `search` string) or a full
 * path containing a query string / hash, preserving `?tab=` and `?add=` params.
 */
export function legacyProjectIntegrationRedirect(
  pathOrPathname: string,
  search?: string
): string | null {
  const suffixIdx = pathOrPathname.search(/[?#]/);
  const pathname = suffixIdx >= 0 ? pathOrPathname.slice(0, suffixIdx) : pathOrPathname;
  const embeddedSuffix = suffixIdx >= 0 ? pathOrPathname.slice(suffixIdx) : '';
  const suffix = search !== undefined ? search : embeddedSuffix;

  const match = pathname.match(/^\/projects\/([^/]+)\/github\/?$/);
  if (!match) return null;
  if (safeDecodeURIComponent(match[1]) === null) return null;

  return `/projects/${match[1]}/integrations/github${suffix}`;
}

/**
 * Parses a `/projects/:id/integrations[/:tab]` route into its decoded
 * `projectId` and optional `tabId`.
 */
export function parseProjectIntegrationsRoute(pathOrPathname: string): {
  projectId: string | null;
  tabId: string | null;
} {
  const pathname = pathOrPathname.split(/[?#]/, 1)[0];
  const match = pathname.match(/^\/projects\/([^/]+)\/integrations(?:\/([^/]+))?\/?$/);
  if (!match) {
    return { projectId: null, tabId: null };
  }
  const projectId = safeDecodeURIComponent(match[1]);
  if (projectId === null) {
    return { projectId: null, tabId: null };
  }
  if (!match[2]) {
    return { projectId, tabId: null };
  }
  const tabId = safeDecodeURIComponent(match[2]);
  if (tabId === null) {
    return { projectId, tabId: null };
  }
  return { projectId, tabId };
}
