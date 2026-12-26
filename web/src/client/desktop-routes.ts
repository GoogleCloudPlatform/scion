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
 * Pure route-parsing and URL-building helpers for Project Desktops
 * (`/projects/:projectId/desktops` and `/projects/:projectId/desktops/:desktopId`).
 *
 * Kept in a zero-dependency leaf module so route helpers never pull lazy
 * desktop viewer chunks into `assets/main.js`.
 */

function safeDecodeURIComponent(value: string): string | null {
  try {
    return decodeURIComponent(value);
  } catch {
    return null;
  }
}

export interface ParsedDesktopRoute {
  projectId: string | null;
  desktopId: string | null;
}

/**
 * Parses `/projects/:projectId/desktops` or
 * `/projects/:projectId/desktops/:desktopId` into decoded IDs.
 */
export function parseProjectDesktopsRoute(pathOrPathname: string): ParsedDesktopRoute {
  const pathname = pathOrPathname.split(/[?#]/, 1)[0];
  const detailMatch = pathname.match(/^\/projects\/([^/]+)\/desktops\/([^/]+)\/?$/);
  if (detailMatch) {
    const projectId = safeDecodeURIComponent(detailMatch[1]);
    const desktopId = safeDecodeURIComponent(detailMatch[2]);
    if (projectId === null || desktopId === null) {
      return { projectId: null, desktopId: null };
    }
    return { projectId, desktopId };
  }

  const listMatch = pathname.match(/^\/projects\/([^/]+)\/desktops\/?$/);
  if (listMatch) {
    const projectId = safeDecodeURIComponent(listMatch[1]);
    if (projectId === null) {
      return { projectId: null, desktopId: null };
    }
    return { projectId, desktopId: null };
  }

  return { projectId: null, desktopId: null };
}

/** Builds the SPA path to a project's Desktops list. */
export function buildProjectDesktopsPath(projectId: string): string {
  return `/projects/${encodeURIComponent(projectId)}/desktops`;
}

/** Builds the SPA path to a specific Desktop viewer page. */
export function buildDesktopViewerPath(projectId: string, desktopId: string): string {
  return `/projects/${encodeURIComponent(projectId)}/desktops/${encodeURIComponent(desktopId)}`;
}

/**
 * Builds the authenticated same-origin Scion WebSocket URL for a desktop
 * stream, always negotiating `scion_obs_marker=1` for correlated render
 * acknowledgments. Never accepts or returns a direct broker/host URL.
 */
export function buildDesktopStreamWebSocketUrl(
  desktopId: string,
  originUrl: string = window.location.origin,
  basePath = ''
): string {
  const parsed = new URL(originUrl);
  const wsProto = parsed.protocol === 'https:' ? 'wss:' : 'ws:';
  const normalizedBase = basePath.replace(/\/+$/, '');
  const streamPath = `${normalizedBase}/api/v1/desktops/${encodeURIComponent(desktopId)}/stream?scion_obs_marker=1`;
  return `${wsProto}//${parsed.host}${streamPath}`;
}
