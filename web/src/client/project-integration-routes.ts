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
 * Pure route parsing and legacy redirect helpers for Project → Integrations.
 * Kept in a zero-dependency leaf module so `client/main.ts` does not pull
 * `project-integrations-tabs.ts` (and its lazy tab loaders) into the entry chunk.
 */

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
 * - /projects/:id/settings?tab=system-one-instances -> /projects/:id/integrations/system
 *
 * Accepts either a bare pathname (with an optional `search` string) or a full
 * path containing a query string / hash, preserving `?tab=` and `?add=` params
 * for `/github` while leaving other `/settings?tab=...` routes (like `?tab=secrets`) untouched.
 */
export function legacyProjectIntegrationRedirect(
  pathOrPathname: string,
  search?: string
): string | null {
  const suffixIdx = pathOrPathname.search(/[?#]/);
  const pathname = suffixIdx >= 0 ? pathOrPathname.slice(0, suffixIdx) : pathOrPathname;
  const embeddedSuffix = suffixIdx >= 0 ? pathOrPathname.slice(suffixIdx) : '';
  const suffix = search !== undefined ? search : embeddedSuffix;

  const ghMatch = pathname.match(/^\/projects\/([^/]+)\/github\/?$/);
  if (ghMatch) {
    if (safeDecodeURIComponent(ghMatch[1]) === null) return null;
    return `/projects/${ghMatch[1]}/integrations/github${suffix}`;
  }

  const settingsMatch = pathname.match(/^\/projects\/([^/]+)\/settings\/?$/);
  if (settingsMatch && suffix) {
    if (safeDecodeURIComponent(settingsMatch[1]) === null) return null;
    const hashIdx = suffix.indexOf('#');
    const queryPart = hashIdx >= 0 ? suffix.slice(0, hashIdx) : suffix;
    const hashPart = hashIdx >= 0 ? suffix.slice(hashIdx) : '';
    if (queryPart.startsWith('?')) {
      const params = new URLSearchParams(queryPart.slice(1));
      if (params.get('tab') === 'system-one-instances') {
        params.delete('tab');
        const remaining = params.toString();
        const nextQuery = remaining ? `?${remaining}` : '';
        return `/projects/${settingsMatch[1]}/integrations/system${nextQuery}${hashPart}`;
      }
    }
  }

  return null;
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
