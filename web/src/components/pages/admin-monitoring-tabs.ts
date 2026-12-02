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

export type MonitoringTabId = 'health' | 'metrics' | 'diagnostics';

export interface MonitoringTabContext {
  canReadHealth: boolean;
  canReadMetrics: boolean;
  isSuperAdmin: boolean;
}

export interface MonitoringTab {
  id: MonitoringTabId;
  label: string;
  icon: string;
  tag: string;
  load: () => Promise<unknown>;
  visible: (ctx: MonitoringTabContext) => boolean;
}

/**
 * Client-side registry of Admin → Monitoring tabs.
 * Tab ids are reserved path segments under /admin/monitoring/<id>.
 */
export const MONITORING_TABS: readonly MonitoringTab[] = [
  {
    id: 'health',
    label: 'Health',
    icon: 'heart-pulse',
    tag: 'scion-page-health-dashboard',
    load: () => import('./health-dashboard.js'),
    visible: (ctx) => ctx.canReadHealth,
  },
  {
    id: 'metrics',
    label: 'Metrics',
    icon: 'graph-up',
    tag: 'scion-page-metrics',
    load: () => import('./metrics-dashboard.js'),
    visible: (ctx) => ctx.canReadMetrics,
  },
  {
    id: 'diagnostics',
    label: 'Diagnostics',
    icon: 'journal-text',
    tag: 'scion-page-diagnostics',
    load: () => import('./diagnostics.js'),
    visible: (ctx) => ctx.isSuperAdmin,
  },
];

const MONITORING_TAB_IDS = new Set<string>(MONITORING_TABS.map((t) => t.id));

export function isMonitoringTabId(segment: string): segment is MonitoringTabId {
  return MONITORING_TAB_IDS.has(segment);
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

function safeDecodeURIComponent(value: string): string | null {
  try {
    return decodeURIComponent(value);
  } catch {
    return null;
  }
}

/**
 * Parses an /admin/monitoring route into its tab id, or null for the bare
 * /admin/monitoring path (or an unrecognized segment).
 */
export function parseMonitoringRoute(pathname: string): MonitoringTabId | null {
  const match = pathname.match(/^\/admin\/monitoring\/([^/]+)$/);
  if (!match) return null;
  const seg = safeDecodeURIComponent(match[1]);
  if (seg === null || !isMonitoringTabId(seg)) return null;
  return seg;
}
