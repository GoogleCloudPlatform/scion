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

import { html } from 'lit';
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { resetProjectGitHubRequestsForTests } from '../../client/project-github.js';
import { resetServerFlagStateForTests, setServerFlags } from '../../utils/feature-flags.js';
import {
  clearSourceExtensionsForTests,
  registerSourceEntryPoints,
} from '../triggers/source-extensions.js';
import { registerGitHubExtensions } from '../triggers/github/register.js';
import './project-triggers.js';
import type { ScionPageProjectTriggers } from './project-triggers.js';
import './project-detail.js';
import type { ScionPageProjectDetail } from './project-detail.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('scion-page-project-triggers', () => {
  beforeEach(() => {
    clearSourceExtensionsForTests();
    resetProjectGitHubRequestsForTests();
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    window.history.replaceState({}, '', '/projects/proj-1/triggers');
  });

  afterEach(() => {
    clearSourceExtensionsForTests();
    resetProjectGitHubRequestsForTests();
    vi.restoreAllMocks();
    document.body.innerHTML = '';
  });

  it('renders 404 and makes zero API requests when hub.triggers flag is off', async () => {
    setServerFlags({ 'hub.triggers': false });
    const fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-page-project-triggers') as ScionPageProjectTriggers;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('scion-page-404')).toBeTruthy();
    expect(el.shadowRoot?.querySelector('sl-tab-group')).toBeNull();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it('renders all four tabs when hub.triggers flag is on and honors deep-link params', async () => {
    setServerFlags({ 'hub.triggers': true });
    window.history.replaceState(
      {},
      '',
      '/projects/proj-1/triggers?tab=rules&new=1&source=custom-src&preset=p-1'
    );

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/webhook-endpoints')) {
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        }
        if (url.includes('/triggers')) {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-events')) {
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-fires')) {
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Alpha Project' }));
      })
    );

    const el = document.createElement('scion-page-project-triggers') as ScionPageProjectTriggers;
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 30));
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('scion-page-404')).toBeNull();
    expect(el.shadowRoot?.querySelector('scion-webhook-endpoint-list')).toBeTruthy();
    expect(el.shadowRoot?.querySelector('scion-trigger-list')).toBeTruthy();
    expect(el.shadowRoot?.querySelector('scion-trigger-event-list')).toBeTruthy();
    expect(el.shadowRoot?.querySelector('scion-trigger-fire-list')).toBeTruthy();

    const triggerList = el.shadowRoot?.querySelector('scion-trigger-list') as HTMLElement & {
      pendingCreateSource: string;
      pendingCreatePreset: string;
    };
    expect(triggerList.pendingCreateSource).toBe('custom-src');
    expect(triggerList.pendingCreatePreset).toBe('p-1');

    const eventList = el.shadowRoot?.querySelector('scion-trigger-event-list') as HTMLElement & {
      initialQuery: string;
    };
    expect(eventList.initialQuery).toBe('');
  });

  it('passes source query param to scion-trigger-event-list when deep-linking to Events tab', async () => {
    setServerFlags({ 'hub.triggers': true });
    window.history.replaceState({}, '', '/projects/proj-1/triggers?tab=events&source=github');

    const eventUrls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/webhook-endpoints')) {
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        }
        if (url.includes('/triggers')) {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-events')) {
          eventUrls.push(url);
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-fires')) {
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Alpha Project' }));
      })
    );

    const el = document.createElement('scion-page-project-triggers') as ScionPageProjectTriggers;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('scion-trigger-event-list')).toBeTruthy();
      expect(eventUrls.length).toBeGreaterThan(0);
    });
    await el.updateComplete;

    const eventList = el.shadowRoot?.querySelector('scion-trigger-event-list') as HTMLElement & {
      initialQuery: string;
    };
    expect(eventList.initialQuery).toBe('source:github');
    expect(
      eventUrls.every((u) => new URL(u, 'http://localhost').searchParams.get('source') === 'github')
    ).toBe(true);
  });

  it('shows the Triggers header button on project-detail only when hub.triggers is on (O5)', async () => {
    window.history.replaceState({}, '', '/projects/proj-1');
    class MockEventSource {
      addEventListener(): void {}
      removeEventListener(): void {}
      close(): void {}
    }
    vi.stubGlobal('EventSource', MockEventSource);
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [], totalCount: 0 }));
        }
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Alpha Project' }));
      })
    );

    setServerFlags({ 'hub.triggers': false });
    const detail = document.createElement('scion-page-project-detail') as ScionPageProjectDetail;
    document.body.appendChild(detail);
    await new Promise((r) => setTimeout(r, 40));
    await detail.updateComplete;

    expect(detail.shadowRoot?.querySelector('[data-triggers-button]')).toBeNull();

    // Flip flag ON -> Triggers entry appears in project sidebar nav (not header).
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    setServerFlags({ 'hub.triggers': true });
    await detail.updateComplete;

    expect(detail.shadowRoot?.querySelector('[data-triggers-button]')).toBeNull();

    await import('../shared/nav.js');
    const nav = document.createElement('scion-nav');
    nav.currentPath = '/projects/proj-1';
    document.body.appendChild(nav);
    await nav.updateComplete;

    const link = nav.shadowRoot?.querySelector(
      'a.nav-link[href="/projects/proj-1/triggers"]'
    ) as HTMLAnchorElement | null;
    expect(link).toBeTruthy();
    expect(link?.getAttribute('href')).toBe('/projects/proj-1/triggers');

    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    setServerFlags({ 'hub.triggers': false });
    await nav.updateComplete;
    expect(
      nav.shadowRoot?.querySelector('a.nav-link[href="/projects/proj-1/triggers"]')
    ).toBeNull();
    nav.remove();
  });

  it('renders only webhook endpoints in Endpoints tab when no extra source entry points are enabled', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': false });
    const fetchSpy = vi.fn().mockImplementation((url: string) => {
      if (url.includes('/webhook-endpoints')) {
        return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
      }
      if (url.includes('/triggers')) {
        return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
      }
      if (url.includes('/trigger-events')) {
        return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
      }
      if (url.includes('/trigger-fires')) {
        return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
      }
      if (url.includes('/agents')) {
        return Promise.resolve(jsonResponse({ agents: [] }));
      }
      return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Alpha Project' }));
    });
    vi.stubGlobal('fetch', fetchSpy);

    const el = document.createElement('scion-page-project-triggers') as ScionPageProjectTriggers;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('scion-webhook-endpoint-list')).toBeTruthy();
    });
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-source-entry-points-list]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-source-entry-points]')).toBeNull();
  });

  it('renders webhook endpoints and GitHub entry points in Endpoints tab when hub.github_triggers is on', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });
    registerGitHubExtensions();

    const fetchSpy = vi.fn().mockImplementation((url: string) => {
      if (url.endsWith('/github')) {
        return Promise.resolve(
          jsonResponse({
            project_id: 'proj-1',
            app: { configured: true, slug: 'scion-bot', web_host: 'github.com' },
            remote: { owner: 'acme', repo: 'api', on_app_host: true },
            association: {
              installation_id: 42,
              account_login: 'acme',
              basis: 'admin_binding',
              write_allowed: true,
              authorized: true,
              verified: true,
              error_code: '',
              reason: '',
            },
            status: { state: 'ok' },
            permissions: {
              mode: 'default',
              app_grant_known: true,
              requested: {},
              app_granted: {},
              effective: {},
              capped: [],
              cap_reasons: {},
            },
            can: {
              bind: true,
              unbind: true,
              check: true,
              edit_permissions: true,
              edit_extra_repos: false,
              discover: true,
            },
          })
        );
      }
      if (url.includes('/webhook-endpoints')) {
        return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
      }
      if (url.includes('/triggers')) {
        return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
      }
      if (url.includes('/trigger-events')) {
        return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
      }
      if (url.includes('/trigger-fires')) {
        return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
      }
      if (url.includes('/agents')) {
        return Promise.resolve(jsonResponse({ agents: [] }));
      }
      return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Alpha Project' }));
    });
    vi.stubGlobal('fetch', fetchSpy);

    const el = document.createElement('scion-page-project-triggers') as ScionPageProjectTriggers;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('scion-webhook-endpoint-list')).toBeTruthy();
      const ghEntry = el.shadowRoot?.querySelector(
        '[data-source-entry-points="github"] scion-github-entry-points'
      );
      expect(
        ghEntry?.shadowRoot?.querySelector('[data-testid="github-entry-points"]')
      ).toBeTruthy();
    });
    await el.updateComplete;

    const ghEntry = el.shadowRoot?.querySelector(
      '[data-source-entry-points="github"] scion-github-entry-points'
    );
    expect(
      ghEntry?.shadowRoot?.querySelector('[data-testid="github-entry-point-installation"]')
        ?.textContent
    ).toContain('acme (#42)');
    expect(
      ghEntry?.shadowRoot?.querySelector('[data-testid="github-entry-point-status"]')?.textContent
    ).toContain('Connected');
  });

  it('hides entry-point wrapper and makes zero provider requests when source experiment is off', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': false });
    registerGitHubExtensions();
    const disabledLoader = vi.fn().mockResolvedValue(undefined);
    registerSourceEntryPoints('disabled-provider', {
      isEnabled: () => false,
      load: disabledLoader,
      render: () => html`<div data-disabled-entry-point>Should not render</div>`,
    });

    const requestedUrls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        requestedUrls.push(url);
        if (url.includes('/webhook-endpoints')) {
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        }
        if (url.includes('/triggers')) {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-events')) {
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-fires')) {
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Alpha Project' }));
      })
    );

    const el = document.createElement('scion-page-project-triggers') as ScionPageProjectTriggers;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('scion-webhook-endpoint-list')).toBeTruthy();
    });
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-source-entry-points-list]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-source-entry-points="github"]')).toBeNull();
    expect(
      el.shadowRoot?.querySelector('[data-source-entry-points="disabled-provider"]')
    ).toBeNull();
    expect(disabledLoader).not.toHaveBeenCalled();
    expect(requestedUrls.some((u) => u.includes('/github'))).toBe(false);
  });

  it('isolates a throwing entry-point provider so the webhook list and sibling providers still render', async () => {
    setServerFlags({ 'hub.triggers': true });
    const errSpy = vi.spyOn(console, 'error').mockImplementation(() => undefined);

    registerSourceEntryPoints('broken-provider', {
      render: () => {
        throw new Error('boom entry points');
      },
    });
    registerSourceEntryPoints('healthy-provider', {
      render: ({ projectId }) =>
        html`<div data-healthy-entry-points>Healthy entry points for ${projectId}</div>`,
    });

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/webhook-endpoints')) {
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        }
        if (url.includes('/triggers')) {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-events')) {
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-fires')) {
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Alpha Project' }));
      })
    );

    const el = document.createElement('scion-page-project-triggers') as ScionPageProjectTriggers;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('scion-webhook-endpoint-list')).toBeTruthy();
      expect(el.shadowRoot?.querySelector('[data-healthy-entry-points]')).toBeTruthy();
    });
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-source-entry-points="broken-provider"]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-healthy-entry-points]')?.textContent).toContain(
      'Healthy entry points for proj-1'
    );
    expect(errSpy).toHaveBeenCalled();
  });

  it('isolates an entry-point provider whose lazy load() rejects so webhook list and sibling providers still render', async () => {
    setServerFlags({ 'hub.triggers': true });

    const rejectingLoader = vi.fn().mockRejectedValue(new Error('chunk load failed'));
    registerSourceEntryPoints('failing-loader-provider', {
      load: rejectingLoader,
      render: () => html`<div data-failing-loader-entry>Placeholder</div>`,
    });
    registerSourceEntryPoints('healthy-sibling-provider', {
      render: ({ projectId }) =>
        html`<div data-healthy-sibling-entry>Sibling entry for ${projectId}</div>`,
    });

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/webhook-endpoints')) {
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        }
        if (url.includes('/triggers')) {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-events')) {
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-fires')) {
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Alpha Project' }));
      })
    );

    const el = document.createElement('scion-page-project-triggers') as ScionPageProjectTriggers;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(rejectingLoader).toHaveBeenCalledTimes(1);
      expect(el.shadowRoot?.querySelector('scion-webhook-endpoint-list')).toBeTruthy();
      expect(el.shadowRoot?.querySelector('[data-healthy-sibling-entry]')).toBeTruthy();
    });
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-healthy-sibling-entry]')?.textContent).toContain(
      'Sibling entry for proj-1'
    );
  });

  it('reacts to hub.github_triggers flag flip off -> on -> off by mounting then removing GitHub entry points', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': false });
    registerGitHubExtensions();

    const githubFetches: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.endsWith('/github')) {
          githubFetches.push(url);
          return Promise.resolve(
            jsonResponse({
              project_id: 'proj-1',
              app: { configured: true, slug: 'scion-bot', web_host: 'github.com' },
              remote: { owner: 'acme', repo: 'api', on_app_host: true },
              association: {
                installation_id: 42,
                account_login: 'acme',
                basis: 'admin_binding',
                write_allowed: true,
                authorized: true,
                verified: true,
                error_code: '',
                reason: '',
              },
              status: { state: 'ok' },
              permissions: {
                mode: 'default',
                app_grant_known: true,
                requested: {},
                app_granted: {},
                effective: {},
                capped: [],
                cap_reasons: {},
              },
              can: {
                bind: true,
                unbind: true,
                check: true,
                edit_permissions: true,
                edit_extra_repos: false,
                discover: true,
              },
            })
          );
        }
        if (url.includes('/webhook-endpoints')) {
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        }
        if (url.includes('/triggers')) {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-events')) {
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-fires')) {
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Alpha Project' }));
      })
    );

    const el = document.createElement('scion-page-project-triggers') as ScionPageProjectTriggers;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('scion-webhook-endpoint-list')).toBeTruthy();
    });
    await el.updateComplete;

    // 1. Flag off -> no wrapper, zero /github requests.
    expect(el.shadowRoot?.querySelector('[data-source-entry-points="github"]')).toBeNull();
    expect(githubFetches).toHaveLength(0);

    // 2. Flip flag ON -> GitHub entry points appear.
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });
    await vi.waitFor(() => {
      const ghEntry = el.shadowRoot?.querySelector(
        '[data-source-entry-points="github"] scion-github-entry-points'
      );
      expect(
        ghEntry?.shadowRoot?.querySelector('[data-testid="github-entry-points"]')
      ).toBeTruthy();
    });
    await el.updateComplete;
    expect(githubFetches.length).toBeGreaterThanOrEqual(1);

    // 3. Flip flag OFF -> GitHub entry points wrapper is removed.
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': false });
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-source-entry-points="github"]')).toBeNull();
      expect(el.shadowRoot?.querySelector('[data-source-entry-points-list]')).toBeNull();
    });
  });

  it('navigates from an event row history icon to the History tab filtered by event: and clears the URL param on chip removal', async () => {
    setServerFlags({ 'hub.triggers': true });
    window.history.replaceState({}, '', '/projects/proj-1/triggers?tab=events');

    const eventUuid = '11111111-1111-4111-8111-111111111111';
    const otherEventUuid = '22222222-2222-4222-8222-222222222222';
    const ev1 = {
      id: eventUuid,
      projectId: 'proj-1',
      source: { kind: 'webhook', id: 'ep-1' },
      type: 'webhook.received',
      subject: 'webhook:ep-1',
      dedupKey: 'd-1',
      occurredAt: '2026-11-20T10:00:00Z',
      receivedAt: '2026-11-20T10:00:00Z',
      payloadBytes: 10,
      status: 'processed',
      matchCount: 1,
      fireCount: 1,
      createdAt: '2026-11-20T10:00:00Z',
    };
    const fire1 = {
      id: 'fire-1',
      triggerId: 'tr-1',
      eventId: eventUuid,
      projectId: 'proj-1',
      status: 'fired',
      startedAt: '2026-11-20T10:00:01Z',
    };
    const fire2 = {
      id: 'fire-2',
      triggerId: 'tr-1',
      eventId: otherEventUuid,
      projectId: 'proj-1',
      status: 'fired',
      startedAt: '2026-11-20T09:00:00Z',
    };

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/webhook-endpoints')) {
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        }
        if (url.includes('/triggers')) {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-events')) {
          return Promise.resolve(jsonResponse({ events: [ev1], totalCount: 1 }));
        }
        if (url.includes('/trigger-fires')) {
          const parsed = new URL(url, 'http://localhost');
          const eventId = parsed.searchParams.get('eventId');
          const fires = eventId === eventUuid ? [fire1] : [fire1, fire2];
          return Promise.resolve(jsonResponse({ fires, totalCount: fires.length }));
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Alpha Project' }));
      })
    );

    const el = document.createElement('scion-page-project-triggers') as ScionPageProjectTriggers;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      const eventList = el.shadowRoot?.querySelector('scion-trigger-event-list');
      expect(
        eventList?.shadowRoot?.querySelector(`[data-view-event-fires="${eventUuid}"]`)
      ).toBeTruthy();
    });

    const eventList = el.shadowRoot?.querySelector('scion-trigger-event-list');
    const firesLink = eventList?.shadowRoot?.querySelector(
      `[data-view-event-fires="${eventUuid}"]`
    ) as HTMLAnchorElement | null;
    expect(firesLink).toBeTruthy();
    firesLink?.click();

    await vi.waitFor(() => {
      const fireList = el.shadowRoot?.querySelector('scion-trigger-fire-list');
      expect(
        fireList?.shadowRoot?.querySelector(`[data-event-filter-chip="${eventUuid}"]`)
      ).toBeTruthy();
      expect(fireList?.shadowRoot?.querySelectorAll('[data-fire-row]')).toHaveLength(1);
    });

    expect(window.location.pathname).toBe('/projects/proj-1/triggers');
    const afterClickParams = new URLSearchParams(window.location.search);
    expect(afterClickParams.get('tab')).toBe('history');
    expect(afterClickParams.get('q')).toBe(`event:${eventUuid}`);
    expect(
      el.shadowRoot?.querySelector('sl-tab-panel[name="history"]')?.hasAttribute('active')
    ).toBe(true);

    // Removing the chip drops q/eventId from the URL and restores the full list
    const fireList = el.shadowRoot?.querySelector('scion-trigger-fire-list');
    const clearChipBtn = fireList?.shadowRoot?.querySelector(
      '[data-clear-event-chip]'
    ) as HTMLButtonElement | null;
    expect(clearChipBtn).toBeTruthy();
    clearChipBtn?.click();

    await vi.waitFor(() => {
      expect(fireList?.shadowRoot?.querySelectorAll('[data-fire-row]')).toHaveLength(2);
    });

    expect(fireList?.shadowRoot?.querySelector('[data-event-filter-chip]')).toBeNull();
    const afterClearParams = new URLSearchParams(window.location.search);
    expect(afterClearParams.get('tab')).toBe('history');
    expect(afterClearParams.get('eventId')).toBeNull();
    expect(afterClearParams.get('q')).toBeNull();
  });

  it('deep-links and reloads /projects/:id/triggers?tab=history&eventId=<id> with the active event filter', async () => {
    const deepEventUuid = '33333333-3333-4333-8333-333333333333';
    setServerFlags({ 'hub.triggers': true });
    window.history.replaceState(
      {},
      '',
      `/projects/proj-1/triggers?tab=history&eventId=${deepEventUuid}`
    );

    const fireUrls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/webhook-endpoints')) {
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        }
        if (url.includes('/triggers')) {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-events')) {
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-fires')) {
          fireUrls.push(url);
          const parsed = new URL(url, 'http://localhost');
          const eventId = parsed.searchParams.get('eventId');
          const fires =
            eventId === deepEventUuid
              ? [
                  {
                    id: 'fire-deep',
                    triggerId: 'tr-1',
                    eventId: deepEventUuid,
                    projectId: 'proj-1',
                    status: 'fired',
                    startedAt: '2026-11-20T10:00:00Z',
                  },
                ]
              : [];
          return Promise.resolve(jsonResponse({ fires, totalCount: fires.length }));
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Alpha Project' }));
      })
    );

    const el = document.createElement('scion-page-project-triggers') as ScionPageProjectTriggers;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      const fireList = el.shadowRoot?.querySelector('scion-trigger-fire-list');
      expect(
        fireList?.shadowRoot?.querySelector(`[data-event-filter-chip="${deepEventUuid}"]`)
      ).toBeTruthy();
      expect(fireList?.shadowRoot?.querySelector('[data-fire-row="fire-deep"]')).toBeTruthy();
    });

    expect(
      el.shadowRoot?.querySelector('sl-tab-panel[name="history"]')?.hasAttribute('active')
    ).toBe(true);
    expect(
      fireUrls.every(
        (u) => new URL(u, 'http://localhost').searchParams.get('eventId') === deepEventUuid
      )
    ).toBe(true);

    // Simulate reload by unmounting and remounting with the same URL
    el.remove();
    fireUrls.length = 0;
    const reloaded = document.createElement(
      'scion-page-project-triggers'
    ) as ScionPageProjectTriggers;
    document.body.appendChild(reloaded);

    await vi.waitFor(() => {
      const fireList = reloaded.shadowRoot?.querySelector('scion-trigger-fire-list');
      expect(
        fireList?.shadowRoot?.querySelector(`[data-event-filter-chip="${deepEventUuid}"]`)
      ).toBeTruthy();
      expect(fireList?.shadowRoot?.querySelector('[data-fire-row="fire-deep"]')).toBeTruthy();
    });
    expect(
      fireUrls.every(
        (u) => new URL(u, 'http://localhost').searchParams.get('eventId') === deepEventUuid
      )
    ).toBe(true);
  });

  it('round-trips ?q= per tab on Events and History, seeds ?eventId= on History, and preserves on reload', async () => {
    const eventUuid = '11111111-1111-4111-8111-111111111111';
    setServerFlags({ 'hub.triggers': true });
    window.history.replaceState(
      {},
      '',
      `/projects/proj-1/triggers?tab=history&eventId=${eventUuid}`
    );

    const fireUrls: string[] = [];
    const eventUrls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/webhook-endpoints')) {
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        }
        if (url.includes('/triggers')) {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-events')) {
          eventUrls.push(url);
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-fires')) {
          fireUrls.push(url);
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Alpha Project' }));
      })
    );

    const el = document.createElement('scion-page-project-triggers') as ScionPageProjectTriggers;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('scion-trigger-fire-list')).toBeTruthy();
      expect(fireUrls.length).toBeGreaterThan(0);
    });
    await el.updateComplete;

    // ?eventId= seeded event:<uuid> into History and sent ?eventId= to the API
    const fireList = el.shadowRoot?.querySelector('scion-trigger-fire-list') as HTMLElement & {
      shadowRoot: ShadowRoot | null;
      updateComplete: Promise<boolean>;
    };
    await fireList.updateComplete;
    expect(
      fireUrls.some((u) => new URL(u, 'http://localhost').searchParams.get('eventId') === eventUuid)
    ).toBe(true);
    expect(
      fireList.shadowRoot?.querySelector(`[data-event-filter-chip="${eventUuid}"]`)
    ).toBeTruthy();

    // Clearing the chip removes eventId/q from URL
    const clearChipBtn = fireList.shadowRoot?.querySelector(
      '[data-clear-event-chip]'
    ) as HTMLButtonElement;
    clearChipBtn.click();
    await fireList.updateComplete;
    await el.updateComplete;
    const afterClearSearch = new URLSearchParams(window.location.search);
    expect(afterClearSearch.get('tab')).toBe('history');
    expect(afterClearSearch.get('eventId')).toBeNull();
    expect(afterClearSearch.get('q')).toBeNull();

    // Switch to Events tab and commit a query; verify URL updates to ?tab=events&q=...
    const tabGroup = el.shadowRoot?.querySelector('sl-tab-group') as HTMLElement;
    tabGroup.dispatchEvent(
      new CustomEvent('sl-tab-show', { detail: { name: 'events' }, bubbles: true })
    );
    await el.updateComplete;

    const eventList = el.shadowRoot?.querySelector('scion-trigger-event-list') as HTMLElement & {
      shadowRoot: ShadowRoot | null;
      updateComplete: Promise<boolean>;
    };
    await eventList.updateComplete;
    const eventBox = eventList.shadowRoot?.querySelector('scion-filter-box') as HTMLElement & {
      shadowRoot: ShadowRoot | null;
      updateComplete: Promise<boolean>;
    };
    await eventBox.updateComplete;
    const eventInput = eventBox.shadowRoot?.querySelector('input') as HTMLInputElement;
    eventInput.value = 'status:failed is:matched';
    eventInput.dispatchEvent(new Event('input', { bubbles: true }));
    eventInput.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    await eventBox.updateComplete;
    await eventList.updateComplete;
    await el.updateComplete;

    const afterEventCommit = new URLSearchParams(window.location.search);
    expect(afterEventCommit.get('tab')).toBe('events');
    expect(afterEventCommit.get('q')).toBe('status:failed is:matched');

    // Simulate page reload with the current URL — Events query round-trips
    el.remove();
    eventUrls.length = 0;
    const reloaded = document.createElement(
      'scion-page-project-triggers'
    ) as ScionPageProjectTriggers;
    document.body.appendChild(reloaded);
    await vi.waitFor(() => {
      expect(reloaded.shadowRoot?.querySelector('scion-trigger-event-list')).toBeTruthy();
      expect(eventUrls.length).toBeGreaterThan(0);
    });
    await reloaded.updateComplete;

    const reloadedEventList = reloaded.shadowRoot?.querySelector(
      'scion-trigger-event-list'
    ) as HTMLElement & { shadowRoot: ShadowRoot | null; updateComplete: Promise<boolean> };
    await reloadedEventList.updateComplete;
    const reloadedBox = reloadedEventList.shadowRoot?.querySelector(
      'scion-filter-box'
    ) as HTMLElement & { value: string };
    expect(reloadedBox.value).toBe('status:failed is:matched');
    expect(
      eventUrls.some((u) => new URL(u, 'http://localhost').searchParams.get('status') === 'failed')
    ).toBe(true);

    // Reload History tab with ?q=status:failed — History query round-trips (N1)
    reloaded.remove();
    fireUrls.length = 0;
    window.history.replaceState({}, '', '/projects/proj-1/triggers?tab=history&q=status:failed');
    const reloadedHistory = document.createElement(
      'scion-page-project-triggers'
    ) as ScionPageProjectTriggers;
    document.body.appendChild(reloadedHistory);
    await vi.waitFor(() => {
      expect(reloadedHistory.shadowRoot?.querySelector('scion-trigger-fire-list')).toBeTruthy();
      expect(fireUrls.length).toBeGreaterThan(0);
    });
    await reloadedHistory.updateComplete;

    const reloadedFireList = reloadedHistory.shadowRoot?.querySelector(
      'scion-trigger-fire-list'
    ) as HTMLElement & { shadowRoot: ShadowRoot | null; updateComplete: Promise<boolean> };
    await reloadedFireList.updateComplete;
    const reloadedFireBox = reloadedFireList.shadowRoot?.querySelector(
      'scion-filter-box'
    ) as HTMLElement & { value: string };
    expect(reloadedFireBox.value).toBe('status:failed');
    expect(
      fireUrls.some((u) => new URL(u, 'http://localhost').searchParams.get('status') === 'failed')
    ).toBe(true);
  });

  it('treats ?source= on Events as a one-shot seed that clears cleanly and survives tab switch (R1)', async () => {
    setServerFlags({ 'hub.triggers': true });
    window.history.replaceState({}, '', '/projects/proj-1/triggers?tab=events&source=github');

    const eventUrls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/webhook-endpoints')) {
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        }
        if (url.includes('/triggers')) {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-events')) {
          eventUrls.push(url);
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-fires')) {
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Alpha Project' }));
      })
    );

    const el = document.createElement('scion-page-project-triggers') as ScionPageProjectTriggers;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('scion-trigger-event-list')).toBeTruthy();
      expect(eventUrls.length).toBeGreaterThan(0);
    });
    await el.updateComplete;

    const eventList = el.shadowRoot?.querySelector('scion-trigger-event-list') as HTMLElement & {
      shadowRoot: ShadowRoot | null;
      updateComplete: Promise<boolean>;
    };
    await eventList.updateComplete;
    const eventBox = eventList.shadowRoot?.querySelector('scion-filter-box') as HTMLElement & {
      value: string;
      shadowRoot: ShadowRoot | null;
      updateComplete: Promise<boolean>;
    };
    await eventBox.updateComplete;
    expect(eventBox.value).toBe('source:github');

    // Switching to History and back preserves q=source:github in the URL.
    const tabGroup = el.shadowRoot?.querySelector('sl-tab-group') as HTMLElement;
    tabGroup.dispatchEvent(
      new CustomEvent('sl-tab-show', { detail: { name: 'history' }, bubbles: true })
    );
    await el.updateComplete;
    tabGroup.dispatchEvent(
      new CustomEvent('sl-tab-show', { detail: { name: 'events' }, bubbles: true })
    );
    await el.updateComplete;
    expect(new URLSearchParams(window.location.search).get('q')).toBe('source:github');

    const commit = async (raw: string): Promise<void> => {
      const input = eventBox.shadowRoot?.querySelector('input') as HTMLInputElement;
      input.value = raw;
      input.dispatchEvent(new Event('input', { bubbles: true }));
      input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
      await eventBox.updateComplete;
      await eventList.updateComplete;
      await el.updateComplete;
    };

    // Commit another query, then clear to ''.
    await commit('status:failed');
    expect(new URLSearchParams(window.location.search).get('q')).toBe('status:failed');

    eventUrls.length = 0;
    await commit('');
    await vi.waitFor(() => {
      expect(eventUrls.length).toBeGreaterThan(0);
    });
    await eventBox.updateComplete;

    expect(eventBox.value).toBe('');
    const lastParams = new URL(eventUrls[eventUrls.length - 1], 'http://localhost').searchParams;
    expect(lastParams.get('source')).toBeNull();
    const afterClearSearch = new URLSearchParams(window.location.search);
    expect(afterClearSearch.get('q')).toBeNull();
    expect(afterClearSearch.get('source')).toBeNull();

    // Reload stays cleared.
    el.remove();
    eventUrls.length = 0;
    const reloaded = document.createElement(
      'scion-page-project-triggers'
    ) as ScionPageProjectTriggers;
    document.body.appendChild(reloaded);
    await vi.waitFor(() => {
      expect(reloaded.shadowRoot?.querySelector('scion-trigger-event-list')).toBeTruthy();
      expect(eventUrls.length).toBeGreaterThan(0);
    });
    await reloaded.updateComplete;
    const reloadedList = reloaded.shadowRoot?.querySelector(
      'scion-trigger-event-list'
    ) as HTMLElement & { shadowRoot: ShadowRoot | null; updateComplete: Promise<boolean> };
    await reloadedList.updateComplete;
    const reloadedBox = reloadedList.shadowRoot?.querySelector(
      'scion-filter-box'
    ) as HTMLElement & { value: string };
    expect(reloadedBox.value).toBe('');
    expect(
      eventUrls.every((u) => new URL(u, 'http://localhost').searchParams.get('source') === null)
    ).toBe(true);
  });

  it('gates Jira preset Create trigger buttons and Create Rule on project trigger-create capability (viewer vs member)', async () => {
    setServerFlags({
      'hub.triggers': true,
      'hub.jira_integration': true,
      'hub.jira_triggers': true,
    });
    window.history.replaceState({}, '', '/projects/proj-1/triggers');

    const { registerJiraExtensions } = await import('../triggers/jira/register.js');
    registerJiraExtensions();

    const makeMockFetch = (
      triggersHandler: () => Response
    ): ((url: string | URL | Request) => Promise<Response>) => {
      return (url) => {
        const u = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
        if (u.includes('/webhook-endpoints')) {
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        }
        if (u.includes('/trigger-sources/jira')) {
          return Promise.resolve(
            jsonResponse({ triggers_enabled: true, linked: true, warnings: [] })
          );
        }
        if (u.includes('/trigger-presets?source=jira')) {
          return Promise.resolve(
            jsonResponse([
              {
                id: 'jira.asa_mentioned',
                source: 'jira',
                version: 1,
                title: 'ASA Mentioned',
                description: 'Fire when ASA is mentioned',
                fields: [],
                action_kinds: ['message'],
              },
            ])
          );
        }
        if (u.includes('/trigger-events')) {
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        }
        if (u.includes('/trigger-fires')) {
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        }
        if (u.includes('/triggers')) {
          return Promise.resolve(triggersHandler());
        }
        if (u.includes('/jira')) {
          return Promise.resolve(
            jsonResponse({
              site_configured: true,
              cloud_id_resolved: true,
              site_url: 'https://acme.atlassian.net',
              linked: true,
              effective_ready: true,
              triggers_enabled: true,
              bindings: [],
              shared_with: [],
              shared_with_hidden_count: 0,
              can_bind: false,
              can_assign: false,
            })
          );
        }
        if (u.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Alpha Project' }));
      };
    };

    // Case 1: Read-only viewer (_capabilities lacks 'create').
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation(
        makeMockFetch(() =>
          jsonResponse({
            triggers: [],
            totalCount: 0,
            _capabilities: { actions: ['list'] },
          })
        )
      )
    );

    const viewerEl = document.createElement(
      'scion-page-project-triggers'
    ) as ScionPageProjectTriggers;
    document.body.appendChild(viewerEl);

    await vi.waitFor(() => {
      const card = viewerEl.shadowRoot?.querySelector('scion-jira-source-card') as
        | (HTMLElement & { shadowRoot: ShadowRoot | null })
        | null;
      expect(
        card?.shadowRoot?.querySelector('sl-button[data-action="create-jira-preset"]')
      ).toBeTruthy();
    });
    await viewerEl.updateComplete;

    const viewerCard = viewerEl.shadowRoot?.querySelector(
      'scion-jira-source-card'
    ) as HTMLElement & {
      shadowRoot: ShadowRoot | null;
      updateComplete: Promise<boolean>;
    };
    await viewerCard.updateComplete;
    const viewerPresetBtn = viewerCard.shadowRoot?.querySelector(
      'sl-button[data-action="create-jira-preset"]'
    ) as HTMLElement;
    expect(viewerPresetBtn.hasAttribute('disabled')).toBe(true);
    expect(viewerPresetBtn.closest('sl-tooltip')?.getAttribute('content')).toContain(
      'permission to create triggers'
    );

    const viewerRuleList = viewerEl.shadowRoot?.querySelector(
      'scion-trigger-list'
    ) as HTMLElement & {
      shadowRoot: ShadowRoot | null;
      updateComplete: Promise<boolean>;
    };
    await viewerRuleList.updateComplete;
    const viewerCreateRuleBtn = viewerRuleList.shadowRoot?.querySelector(
      'sl-button[data-create-trigger]'
    ) as HTMLElement;
    expect(viewerCreateRuleBtn.hasAttribute('disabled')).toBe(true);
    viewerEl.remove();

    // Case 2: Built-in project-viewer (GET /triggers returns 403).
    vi.stubGlobal(
      'fetch',
      vi
        .fn()
        .mockImplementation(
          makeMockFetch(() => jsonResponse({ error: { message: 'forbidden' } }, 403))
        )
    );

    const forbiddenEl = document.createElement(
      'scion-page-project-triggers'
    ) as ScionPageProjectTriggers;
    document.body.appendChild(forbiddenEl);

    await vi.waitFor(() => {
      const card = forbiddenEl.shadowRoot?.querySelector('scion-jira-source-card') as
        | (HTMLElement & { shadowRoot: ShadowRoot | null })
        | null;
      expect(
        card?.shadowRoot?.querySelector('sl-button[data-action="create-jira-preset"]')
      ).toBeTruthy();
    });
    await forbiddenEl.updateComplete;

    const forbiddenCard = forbiddenEl.shadowRoot?.querySelector(
      'scion-jira-source-card'
    ) as HTMLElement & {
      shadowRoot: ShadowRoot | null;
      updateComplete: Promise<boolean>;
    };
    await forbiddenCard.updateComplete;
    const forbiddenPresetBtn = forbiddenCard.shadowRoot?.querySelector(
      'sl-button[data-action="create-jira-preset"]'
    ) as HTMLElement;
    expect(forbiddenPresetBtn.hasAttribute('disabled')).toBe(true);
    forbiddenEl.remove();

    // Case 3: Project member (_capabilities includes 'create', even with can_bind: false).
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation(
        makeMockFetch(() =>
          jsonResponse({
            triggers: [],
            totalCount: 0,
            _capabilities: { actions: ['list', 'create'] },
          })
        )
      )
    );

    const memberEl = document.createElement(
      'scion-page-project-triggers'
    ) as ScionPageProjectTriggers;
    document.body.appendChild(memberEl);

    await vi.waitFor(() => {
      const card = memberEl.shadowRoot?.querySelector('scion-jira-source-card') as
        | (HTMLElement & { shadowRoot: ShadowRoot | null })
        | null;
      const btn = card?.shadowRoot?.querySelector('sl-button[data-action="create-jira-preset"]');
      expect(btn).toBeTruthy();
      expect(btn?.hasAttribute('disabled')).toBe(false);
    });
    await memberEl.updateComplete;
    memberEl.remove();
  });

  it('passes loaded triggers to scion-trigger-event-list and switches to rules tab on inspect-trigger', async () => {
    setServerFlags({ 'hub.triggers': true });
    window.history.replaceState({}, '', '/projects/proj-1/triggers?tab=events');

    const loadedTrigger = {
      id: 'tr-1',
      projectId: 'proj-1',
      name: 'Deploy watcher',
      source: { kind: 'webhook', id: 'ep-1' },
      match: { rules: [] },
      subject: {},
      status: 'active',
      revision: 3,
      authorizationRevision: 1,
      fireCount: 0,
      errorCount: 0,
      createdAt: '2026-11-20T09:00:00Z',
      updatedAt: '2026-11-20T09:00:00Z',
    };

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/projects/proj-1/triggers')) {
          return Promise.resolve(jsonResponse({ triggers: [loadedTrigger], totalCount: 1 }));
        }
        if (url.includes('/projects/proj-1/webhook-endpoints')) {
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        }
        if (url.includes('/projects/proj-1/agents')) {
          return Promise.resolve(jsonResponse({ agents: [], totalCount: 0 }));
        }
        if (url.includes('/projects/proj-1/trigger-events')) {
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        }
        if (url.includes('/projects/proj-1/trigger-fires')) {
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        }
        if (url.includes('/projects/proj-1')) {
          return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Alpha', slug: 'alpha' }));
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const el = document.createElement('scion-page-project-triggers') as ScionPageProjectTriggers;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      const evList = el.shadowRoot?.querySelector('scion-trigger-event-list') as
        | (HTMLElement & { triggers?: Array<{ id: string }> })
        | null;
      expect(evList?.triggers?.map((t) => t.id)).toEqual(['tr-1']);
    });

    const evList = el.shadowRoot?.querySelector('scion-trigger-event-list') as HTMLElement;
    evList.dispatchEvent(
      new CustomEvent('inspect-trigger', {
        detail: { triggerId: 'tr-1' },
        bubbles: true,
        composed: true,
        cancelable: true,
      })
    );
    await el.updateComplete;

    expect(new URLSearchParams(window.location.search).get('tab')).toBe('rules');
    const rulesPanel = el.shadowRoot?.querySelector('sl-tab-panel[name="rules"]');
    expect(rulesPanel?.hasAttribute('active')).toBe(true);
    el.remove();
  });

  it('hides the Proposals tab when rule-proposals returns 404 (experiment off) and leaves page identical to 4-tab layout', async () => {
    setServerFlags({ 'hub.triggers': true });
    window.history.replaceState({}, '', '/projects/proj-1/triggers?tab=proposals');

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/rule-proposals')) {
          return Promise.resolve(jsonResponse({ error: { code: 'not_found' } }, 404));
        }
        if (url.includes('/webhook-endpoints')) {
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        }
        if (url.includes('/triggers')) {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-events')) {
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-fires')) {
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Alpha Project' }));
      })
    );

    const el = document.createElement('scion-page-project-triggers') as ScionPageProjectTriggers;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('sl-tab-group')).toBeTruthy();
      expect(
        el.shadowRoot?.querySelector('sl-tab-panel[name="endpoints"]')?.hasAttribute('active')
      ).toBe(true);
    });
    await el.updateComplete;

    const tabs = Array.from(el.shadowRoot?.querySelectorAll('sl-tab') ?? []).map((t) =>
      t.getAttribute('panel')
    );
    expect(tabs).toEqual(['endpoints', 'rules', 'events', 'history']);
    expect(el.shadowRoot?.querySelector('sl-tab-panel[name="proposals"]')).toBeNull();
    expect(el.shadowRoot?.querySelector('scion-rule-proposal-list')).toBeNull();
    expect(el.shadowRoot?.textContent ?? '').not.toContain('hub.rule_proposals');
  });

  it('hides the Proposals tab when rule-proposals returns 403 (user lacks trigger.create)', async () => {
    setServerFlags({ 'hub.triggers': true });

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/rule-proposals')) {
          return Promise.resolve(jsonResponse({ error: { code: 'forbidden' } }, 403));
        }
        if (url.includes('/webhook-endpoints')) {
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        }
        if (url.includes('/triggers')) {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-events')) {
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-fires')) {
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Alpha Project' }));
      })
    );

    const el = document.createElement('scion-page-project-triggers') as ScionPageProjectTriggers;
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 30));
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('sl-tab[panel="proposals"]')).toBeNull();
    expect(el.shadowRoot?.querySelector('scion-rule-proposal-list')).toBeNull();
  });

  it('shows the Proposals tab when rule-proposals returns 200 and refreshes Rules on approval', async () => {
    setServerFlags({ 'hub.triggers': true });
    window.history.replaceState({}, '', '/projects/proj-1/triggers?tab=proposals');

    let triggersFetchCount = 0;
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/rule-proposals')) {
          return Promise.resolve(jsonResponse({ proposals: [], totalCount: 0 }));
        }
        if (url.includes('/webhook-endpoints')) {
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        }
        if (url.includes('/triggers')) {
          triggersFetchCount++;
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-events')) {
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-fires')) {
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Alpha Project' }));
      })
    );

    const el = document.createElement('scion-page-project-triggers') as ScionPageProjectTriggers;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('sl-tab[panel="proposals"]')).toBeTruthy();
      expect(el.shadowRoot?.querySelector('scion-rule-proposal-list')).toBeTruthy();
    });
    await el.updateComplete;

    expect(
      el.shadowRoot?.querySelector('sl-tab-panel[name="proposals"]')?.hasAttribute('active')
    ).toBe(true);
    expect(el.shadowRoot?.textContent ?? '').not.toContain('hub.rule_proposals');

    const beforeCount = triggersFetchCount;
    const proposalList = el.shadowRoot?.querySelector('scion-rule-proposal-list') as HTMLElement;
    proposalList.dispatchEvent(
      new CustomEvent('proposal-decided', {
        detail: { proposalId: 'prop-1', choice: 'approve' },
        bubbles: true,
        composed: true,
      })
    );

    await vi.waitFor(() => {
      expect(triggersFetchCount).toBeGreaterThan(beforeCount);
    });
  });

  it('keeps the Proposals tab visible so errors surface when rule-proposals returns 500', async () => {
    setServerFlags({ 'hub.triggers': true });
    window.history.replaceState({}, '', '/projects/proj-1/triggers?tab=proposals');

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/rule-proposals')) {
          return Promise.resolve(jsonResponse({ error: { message: 'database timeout' } }, 500));
        }
        if (url.includes('/webhook-endpoints')) {
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        }
        if (url.includes('/triggers')) {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-events')) {
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        }
        if (url.includes('/trigger-fires')) {
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Alpha Project' }));
      })
    );

    const el = document.createElement('scion-page-project-triggers') as ScionPageProjectTriggers;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('sl-tab[panel="proposals"]')).toBeTruthy();
      expect(el.shadowRoot?.querySelector('scion-rule-proposal-list')).toBeTruthy();
    });
    await el.updateComplete;

    expect(
      el.shadowRoot?.querySelector('sl-tab-panel[name="proposals"]')?.hasAttribute('active')
    ).toBe(true);
  });
});
