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
      initialSourceKind: string;
    };
    expect(eventList.initialSourceKind).toBe('');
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
      initialSourceKind: string;
    };
    expect(eventList.initialSourceKind).toBe('github');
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

    // Flip flag ON -> header button appears.
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    setServerFlags({ 'hub.triggers': true });
    await detail.updateComplete;

    const btn = detail.shadowRoot?.querySelector('[data-triggers-button]');
    expect(btn).toBeTruthy();
    const link = detail.shadowRoot?.querySelector('[data-triggers-link]') as HTMLAnchorElement;
    expect(link?.getAttribute('href')).toBe('/projects/proj-1/triggers');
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
});
