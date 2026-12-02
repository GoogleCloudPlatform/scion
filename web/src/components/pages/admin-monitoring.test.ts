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

import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';

import { clearAdminStatus } from '../../client/admin-status.js';
import { requestUrl } from '../../client/__fixtures__/request-url.js';
import type { AdminStatus } from '../../lib/admin-permissions.js';
import type { ScionPageAdminMonitoring } from './admin-monitoring.js';
import { legacyMonitoringRedirect, parseMonitoringRoute } from './admin-monitoring-tabs.js';

let adminStatusBody: AdminStatus | null = null;
let healthSummaryCalls = 0;

function minimalHealthSummary() {
  return {
    status: 'healthy',
    generated_at: '2026-12-02T00:00:00Z',
    attention: [],
    hub: {
      status: 'healthy',
      version: 'v0.1.0',
      instance_id: 'hub-1',
      connected_brokers: 1,
      active_agents: 0,
      projects: 1,
      instances: { live: 1, healthy: 1, degraded: 0, unhealthy: 0 },
      unhealthy_checks: [],
    },
    runtime_brokers: { brokers: [], truncated: false },
    integrations: [],
    integrations_detail: true,
    integration_counts: { total: 0, healthy: 0, degraded: 0, unhealthy: 0, unknown: 0 },
    agents: { total: 0, active: 0, by_phase: {}, problem_groups: [] },
    dispatch: { stuck_messages: 0, stuck_broker_dispatches: 0, failed_broker_dispatches_1h: 0 },
  };
}

class FakeEventSource {
  static instances: FakeEventSource[] = [];
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSED = 2;

  readonly url: string;
  readyState = FakeEventSource.OPEN;
  closed = false;
  onmessage: ((e: MessageEvent) => void) | null = null;
  onerror: ((e: Event) => void) | null = null;
  onopen: ((e: Event) => void) | null = null;

  constructor(url: string) {
    this.url = url;
    FakeEventSource.instances.push(this);
  }

  addEventListener(): void {
    // no-op
  }

  removeEventListener(): void {
    // no-op
  }

  close(): void {
    this.closed = true;
    this.readyState = FakeEventSource.CLOSED;
  }
}

function makeFetchMock() {
  return vi.fn((input: RequestInfo | URL) => {
    const url = requestUrl(input);
    if (url.includes('/api/v1/auth/admin-status') && adminStatusBody) {
      return Promise.resolve(new Response(JSON.stringify(adminStatusBody), { status: 200 }));
    }
    if (url.includes('/api/v1/admin/health/summary')) {
      healthSummaryCalls++;
      return Promise.resolve(new Response(JSON.stringify(minimalHealthSummary()), { status: 200 }));
    }
    if (url.includes('/healthz')) {
      return Promise.resolve(new Response(JSON.stringify({ status: 'ok' }), { status: 200 }));
    }
    if (url.includes('/api/v1/admin/diagnostics/logs')) {
      return Promise.resolve(
        new Response(JSON.stringify({ gcpProjectId: 'test-gcp-proj', entries: [] }), {
          status: 200,
        })
      );
    }
    if (url.includes('/api/v1/admin/metrics')) {
      return Promise.resolve(
        new Response(
          JSON.stringify({
            periodDays: 7,
            totalSessions: 0,
            totalApiCalls: 0,
            totalTokens: 0,
            uniqueAgents: 0,
          }),
          { status: 200 }
        )
      );
    }
    return Promise.resolve(new Response('{}', { status: 404 }));
  });
}

async function mountMonitoring(
  path: string,
  status: AdminStatus,
  userId = 'u-test'
): Promise<ScionPageAdminMonitoring> {
  adminStatusBody = status;
  window.history.replaceState(null, '', path);
  const el = document.createElement('scion-page-admin-monitoring') as ScionPageAdminMonitoring;
  el.pageData = {
    path,
    title: 'Monitoring',
    user: {
      id: userId,
      email: `${userId}@test.com`,
      name: userId,
      role: status.isSuperAdmin ? 'admin' : 'member',
    },
  };
  document.body.appendChild(el);
  await el.updateComplete;
  return el;
}

function tabNames(el: ScionPageAdminMonitoring): string[] {
  return Array.from(el.shadowRoot!.querySelectorAll('sl-tab')).map((t) => t.getAttribute('panel')!);
}

function activeTabName(el: ScionPageAdminMonitoring): string | null {
  const active = el.shadowRoot!.querySelector('sl-tab[active]');
  return active ? active.getAttribute('panel') : null;
}

function selectTab(el: ScionPageAdminMonitoring, name: string): void {
  const group = el.shadowRoot!.querySelector('sl-tab-group')!;
  group.dispatchEvent(new CustomEvent('sl-tab-show', { detail: { name } }));
}

describe('admin-monitoring-tabs routing helpers', () => {
  it('redirects legacy Health, Metrics, and Diagnostics paths to /admin/monitoring/<tab>', () => {
    expect(legacyMonitoringRedirect('/health')).toBe('/admin/monitoring/health');
    expect(legacyMonitoringRedirect('/admin/health')).toBe('/admin/monitoring/health');
    expect(legacyMonitoringRedirect('/metrics')).toBe('/admin/monitoring/metrics');
    expect(legacyMonitoringRedirect('/admin/metrics')).toBe('/admin/monitoring/metrics');
    expect(legacyMonitoringRedirect('/admin/diagnostics')).toBe('/admin/monitoring/diagnostics');
  });

  it('does not redirect monitoring routes or project-scoped metrics', () => {
    expect(legacyMonitoringRedirect('/admin/monitoring')).toBeNull();
    expect(legacyMonitoringRedirect('/admin/monitoring/health')).toBeNull();
    expect(legacyMonitoringRedirect('/admin/monitoring/metrics')).toBeNull();
    expect(legacyMonitoringRedirect('/admin/monitoring/diagnostics')).toBeNull();
    expect(legacyMonitoringRedirect('/projects/proj-1/metrics')).toBeNull();
  });

  it('parses valid monitoring tab routes and returns null for bare or unknown segments', () => {
    expect(parseMonitoringRoute('/admin/monitoring')).toBeNull();
    expect(parseMonitoringRoute('/admin/monitoring/health')).toBe('health');
    expect(parseMonitoringRoute('/admin/monitoring/metrics')).toBe('metrics');
    expect(parseMonitoringRoute('/admin/monitoring/diagnostics')).toBe('diagnostics');
    expect(parseMonitoringRoute('/admin/monitoring/unknown')).toBeNull();
    expect(parseMonitoringRoute('/admin/monitoring/%E0')).toBeNull();
  });
});

describe('scion-page-admin-monitoring', () => {
  beforeAll(async () => {
    await import('./admin-monitoring.js');
  }, 60_000);

  beforeEach(() => {
    clearAdminStatus();
    healthSummaryCalls = 0;
    FakeEventSource.instances = [];
    vi.stubGlobal('fetch', makeFetchMock());
    vi.stubGlobal('EventSource', FakeEventSource);
  });

  afterEach(() => {
    vi.useRealTimers();
    document.body.innerHTML = '';
    adminStatusBody = null;
    window.history.replaceState(null, '', '/');
  });

  it('opens on Health by default and shows all three tabs for super-admins', async () => {
    const el = await mountMonitoring('/admin/monitoring', {
      isAdmin: true,
      isSuperAdmin: true,
      permissions: [],
    });

    await vi.waitFor(() => {
      expect(tabNames(el)).toEqual(['health', 'metrics', 'diagnostics']);
      expect(activeTabName(el)).toBe('health');
      expect(el.shadowRoot!.querySelector('scion-page-health-dashboard')).not.toBeNull();
    });

    // Embedded health dashboard hides its standalone h1 while keeping status pill.
    const healthEl = el.shadowRoot!.querySelector('scion-page-health-dashboard')!;
    await vi.waitFor(() => {
      expect(healthEl.shadowRoot!.querySelector('[data-role="overall-status"]')).not.toBeNull();
    });
    expect(healthEl.shadowRoot!.querySelector('h1')).toBeNull();
    expect(el.shadowRoot!.querySelector('scion-page-metrics')).toBeNull();
    expect(el.shadowRoot!.querySelector('scion-page-diagnostics')).toBeNull();
  });

  it('shows Health and Metrics only for hub-admins and falls back to Health on /admin/monitoring/diagnostics', async () => {
    const el = await mountMonitoring('/admin/monitoring/diagnostics', {
      isAdmin: true,
      isSuperAdmin: false,
      permissions: ['hub.health.read', 'hub.metrics.read'],
    });

    await vi.waitFor(() => {
      expect(tabNames(el)).toEqual(['health', 'metrics']);
      expect(activeTabName(el)).toBe('health');
      expect(window.location.pathname).toBe('/admin/monitoring/health');
      expect(el.shadowRoot!.querySelector('scion-page-health-dashboard')).not.toBeNull();
    });
    expect(el.shadowRoot!.querySelector('scion-page-diagnostics')).toBeNull();
  });

  it('lands on Metrics for a role with only hub.metrics.read', async () => {
    const el = await mountMonitoring('/admin/monitoring', {
      isAdmin: false,
      isSuperAdmin: false,
      permissions: ['hub.metrics.read'],
    });

    await vi.waitFor(() => {
      expect(tabNames(el)).toEqual(['metrics']);
      expect(activeTabName(el)).toBe('metrics');
      expect(el.shadowRoot!.querySelector('scion-page-metrics')).not.toBeNull();
    });

    // Embedded hub metrics hides its standalone h1 while keeping its four sub-tabs.
    const metricsEl = el.shadowRoot!.querySelector('scion-page-metrics')!;
    await vi.waitFor(() => {
      expect(metricsEl.shadowRoot!.querySelectorAll('sl-tab').length).toBe(4);
    });
    expect(metricsEl.shadowRoot!.querySelector('h1')).toBeNull();
  });

  it('ignores bubbled sl-tab-show events from nested Metrics sub-tabs', async () => {
    const el = await mountMonitoring('/admin/monitoring/metrics', {
      isAdmin: true,
      isSuperAdmin: true,
      permissions: [],
    });

    await vi.waitFor(() => {
      expect(activeTabName(el)).toBe('metrics');
      expect(el.shadowRoot!.querySelector('scion-page-metrics')).not.toBeNull();
    });

    const metricsEl = el.shadowRoot!.querySelector('scion-page-metrics')!;
    metricsEl.dispatchEvent(
      new CustomEvent('sl-tab-show', {
        detail: { name: 'tokens' },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;

    expect(activeTabName(el)).toBe('metrics');
    expect(window.location.pathname).toBe('/admin/monitoring/metrics');
  });

  it('stops Health polling when switching away from the Health tab', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const el = await mountMonitoring('/admin/monitoring/health', {
      isAdmin: true,
      isSuperAdmin: true,
      permissions: [],
    });

    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('scion-page-health-dashboard')).not.toBeNull();
      expect(healthSummaryCalls).toBeGreaterThanOrEqual(1);
    });

    // Switch to Metrics; Health should unmount and stop polling.
    selectTab(el, 'metrics');
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('scion-page-health-dashboard')).toBeNull();
      expect(el.shadowRoot!.querySelector('scion-page-metrics')).not.toBeNull();
    });

    const callsAfterSwitch = healthSummaryCalls;
    await vi.advanceTimersByTimeAsync(90_000);
    expect(healthSummaryCalls).toBe(callsAfterSwitch);
  });

  it('closes the Diagnostics log stream when switching away from the Diagnostics tab', async () => {
    const el = await mountMonitoring('/admin/monitoring/diagnostics', {
      isAdmin: true,
      isSuperAdmin: true,
      permissions: [],
    });

    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('scion-page-diagnostics')).not.toBeNull();
      expect(FakeEventSource.instances.length).toBeGreaterThanOrEqual(1);
    });

    const diagEl = el.shadowRoot!.querySelector('scion-page-diagnostics')!;
    expect(diagEl.shadowRoot!.querySelector('h1')).toBeNull();

    const stream = FakeEventSource.instances[0];
    expect(stream.url).toContain('/api/v1/admin/diagnostics/logs/stream');
    expect(stream.closed).toBe(false);

    // Switch to Health; Diagnostics and its log viewer unmount and close the EventSource.
    selectTab(el, 'health');
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('scion-page-diagnostics')).toBeNull();
      expect(stream.closed).toBe(true);
    });
  });
});
