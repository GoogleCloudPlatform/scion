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

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';
import {
  resetServerFlagStateForTests,
  setServerFlags,
  githubTriggersEnabled,
} from '../../utils/feature-flags.js';
import { GITHUB_ADMIN_SECTIONS } from '../pages/admin-integrations-github-sections.js';
import type { ScionIntegrationReadiness } from '../shared/integration-readiness.js';
import type {
  GitHubTriggersReadiness,
  ScionAdminGitHubReadiness,
} from './admin-github-readiness.js';

function jsonResponse(body: unknown, status = 200): Promise<Response> {
  return Promise.resolve(
    new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    })
  );
}

function query(el: HTMLElement, selector: string): Element | null {
  return el.shadowRoot?.querySelector(selector) ?? null;
}

describe('scion-admin-github-readiness', () => {
  let element: ScionAdminGitHubReadiness | null = null;

  beforeAll(async () => {
    await import('./admin-github-readiness.js');
  });

  beforeEach(() => {
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
  });

  afterEach(() => {
    element?.remove();
    element = null;
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  function enableGitHubTriggers(): void {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });
  }

  async function mountWithTriggers(
    triggers: GitHubTriggersReadiness | undefined
  ): Promise<{ el: ScionAdminGitHubReadiness; fetchMock: ReturnType<typeof vi.fn> }> {
    const fetchMock = vi.fn(() => jsonResponse({ configured: true, triggers }));
    vi.stubGlobal('fetch', fetchMock);
    const el = document.createElement('scion-admin-github-readiness') as ScionAdminGitHubReadiness;
    document.body.appendChild(el);
    await el.updateComplete;
    return { el, fetchMock };
  }

  it('is registered in GITHUB_ADMIN_SECTIONS after installations and before associations', () => {
    const ids = GITHUB_ADMIN_SECTIONS.map((s) => s.id);
    const idxInstallations = ids.indexOf('installations');
    const idxReadiness = ids.indexOf('readiness');
    const idxAssociations = ids.indexOf('associations');

    expect(idxInstallations).toBeGreaterThanOrEqual(0);
    expect(idxReadiness).toBe(idxInstallations + 1);
    expect(idxAssociations).toBe(idxReadiness + 1);
    expect(GITHUB_ADMIN_SECTIONS[idxReadiness]?.tag).toBe('scion-admin-github-readiness');
  });

  it('is hidden and makes no requests when hub.github_triggers is off', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': false });
    expect(githubTriggersEnabled()).toBe(false);

    const fetchMock = vi.fn(() => jsonResponse({ configured: true, triggers: { ready: true } }));
    vi.stubGlobal('fetch', fetchMock);

    element = document.createElement('scion-admin-github-readiness') as ScionAdminGitHubReadiness;
    document.body.appendChild(element);
    await element.updateComplete;

    expect(element.hidden).toBe(true);
    expect(query(element, '.section')).toBeNull();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it('is hidden and makes no requests when hub.triggers is off even if hub.github_triggers is on', async () => {
    setServerFlags({ 'hub.triggers': false, 'hub.github_triggers': true });
    expect(githubTriggersEnabled()).toBe(false);

    const fetchMock = vi.fn(() => jsonResponse({ configured: true, triggers: { ready: true } }));
    vi.stubGlobal('fetch', fetchMock);

    element = document.createElement('scion-admin-github-readiness') as ScionAdminGitHubReadiness;
    document.body.appendChild(element);
    await element.updateComplete;

    expect(element.hidden).toBe(true);
    expect(query(element, '.section')).toBeNull();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it('renders ready state through scion-integration-readiness in full block mode', async () => {
    enableGitHubTriggers();
    const { el, fetchMock } = await mountWithTriggers({
      ready: true,
      webhooks_enabled: true,
      has_webhook_secret: true,
      missing_events: [],
      missing_permissions: [],
      app_slug: 'scion-bot',
      checked_at: '2026-11-28T20:00:00Z',
    });
    element = el;

    await vi.waitFor(() => {
      expect(query(el, 'scion-integration-readiness')).not.toBeNull();
    });

    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(String(fetchMock.mock.calls[0]?.[0])).toBe('/api/v1/github-app');

    const renderer = query(el, 'scion-integration-readiness') as ScionIntegrationReadiness;
    await renderer.updateComplete;
    expect(renderer.compact).toBe(false);

    const block = renderer.shadowRoot?.querySelector('[data-testid="integration-readiness-block"]');
    expect(block?.getAttribute('data-state')).toBe('ready');
    expect(
      renderer.shadowRoot?.querySelector('[data-testid="integration-readiness-badge"]')?.textContent
    ).toContain('Ready');

    expect(query(el, '[data-testid="admin-readiness-hints"]')).toBeNull();
    const meta = query(el, '[data-testid="admin-readiness-meta"]');
    expect(meta?.textContent).toContain('@scion-bot');
    expect(meta?.textContent).toContain('Last checked:');
  });

  it('passes optional missing events and permissions through to scion-integration-readiness when ready', async () => {
    enableGitHubTriggers();
    const { el } = await mountWithTriggers({
      ready: true,
      webhooks_enabled: true,
      has_webhook_secret: true,
      missing_events: [],
      missing_permissions: [],
      optional_missing_events: ['check_suite', 'push'],
      optional_missing_permissions: ['checks:read'],
      app_slug: 'scion-bot',
    });
    element = el;

    await vi.waitFor(() => {
      expect(query(el, 'scion-integration-readiness')).not.toBeNull();
    });

    const renderer = query(el, 'scion-integration-readiness') as ScionIntegrationReadiness;
    await renderer.updateComplete;

    expect(
      renderer.shadowRoot?.querySelector(
        '[data-testid="integration-readiness-optional-missing-events"]'
      )?.textContent
    ).toContain('push');
    expect(
      renderer.shadowRoot?.querySelector(
        '[data-testid="integration-readiness-optional-missing-permissions"]'
      )?.textContent
    ).toContain('checks:read');
  });

  it('renders missing state with missing events, permissions, and admin hints', async () => {
    enableGitHubTriggers();
    const { el } = await mountWithTriggers({
      ready: false,
      webhooks_enabled: false,
      has_webhook_secret: false,
      missing_events: ['issue_comment', 'pull_request'],
      missing_permissions: ['issues:write'],
      app_slug: 'scion-bot',
    });
    element = el;

    await vi.waitFor(() => {
      expect(query(el, 'scion-integration-readiness')).not.toBeNull();
    });

    const renderer = query(el, 'scion-integration-readiness') as ScionIntegrationReadiness;
    await renderer.updateComplete;

    const block = renderer.shadowRoot?.querySelector('[data-testid="integration-readiness-block"]');
    expect(block?.getAttribute('data-state')).toBe('missing');

    const eventsText =
      renderer.shadowRoot?.querySelector('[data-testid="integration-readiness-missing-events"]')
        ?.textContent ?? '';
    expect(eventsText).toContain('issue_comment');
    expect(eventsText).toContain('pull_request');

    const permsText =
      renderer.shadowRoot?.querySelector(
        '[data-testid="integration-readiness-missing-permissions"]'
      )?.textContent ?? '';
    expect(permsText).toContain('issues:write');

    const hintsText = query(el, '[data-testid="admin-readiness-hints"]')?.textContent ?? '';
    expect(hintsText).toContain('Webhooks are disabled');
    expect(hintsText).toContain('Webhook secret is not configured');
    expect(hintsText).toContain('Sync Permissions');
    expect(hintsText).toContain('Installations section above');
    expect(hintsText).toContain('new_permissions_accepted');
  });

  it('renders error state from .triggers.error', async () => {
    enableGitHubTriggers();
    const { el } = await mountWithTriggers({
      ready: false,
      webhooks_enabled: true,
      has_webhook_secret: true,
      missing_events: [],
      missing_permissions: [],
      error: 'GitHub API returned 401 Bad credentials',
    });
    element = el;

    await vi.waitFor(() => {
      expect(query(el, 'scion-integration-readiness')).not.toBeNull();
    });

    const renderer = query(el, 'scion-integration-readiness') as ScionIntegrationReadiness;
    await renderer.updateComplete;

    const block = renderer.shadowRoot?.querySelector('[data-testid="integration-readiness-block"]');
    expect(block?.getAttribute('data-state')).toBe('error');
    expect(
      renderer.shadowRoot?.querySelector('[data-testid="integration-readiness-error"]')?.textContent
    ).toContain('GitHub API returned 401 Bad credentials');
  });

  it('shows an error notice when GET /api/v1/github-app fails', async () => {
    enableGitHubTriggers();
    vi.stubGlobal(
      'fetch',
      vi.fn(() => jsonResponse({ error: { message: 'Internal hub error' } }, 500))
    );

    element = document.createElement('scion-admin-github-readiness') as ScionAdminGitHubReadiness;
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(query(element!, '[data-testid="admin-readiness-error"]')).not.toBeNull();
    });

    expect(query(element, '[data-testid="admin-readiness-error"]')?.textContent).toContain(
      'Internal hub error'
    );
    expect(query(element, 'scion-integration-readiness')).toBeNull();
  });

  it('shows unavailable notice when .triggers is omitted from the response', async () => {
    enableGitHubTriggers();
    const { el } = await mountWithTriggers(undefined);
    element = el;

    await vi.waitFor(() => {
      expect(query(el, '[data-testid="admin-readiness-unavailable"]')).not.toBeNull();
    });

    expect(query(el, 'scion-integration-readiness')).toBeNull();
  });

  it('refreshes on configSaveCounter increment and Refresh button click', async () => {
    enableGitHubTriggers();
    let callCount = 0;
    const fetchMock = vi.fn(() => {
      callCount += 1;
      return jsonResponse({
        configured: true,
        triggers: {
          ready: callCount >= 2,
          webhooks_enabled: callCount >= 2,
          has_webhook_secret: true,
          missing_events: [],
          missing_permissions: [],
        },
      });
    });
    vi.stubGlobal('fetch', fetchMock);

    element = document.createElement('scion-admin-github-readiness') as ScionAdminGitHubReadiness;
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(query(element!, 'scion-integration-readiness')).not.toBeNull();
    });
    expect(fetchMock).toHaveBeenCalledTimes(1);

    // Config saved in App config card (e.g. enabling webhooks) increments configSaveCounter -> triggers reload
    element.configSaveCounter = 1;
    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledTimes(2);
    });

    const renderer = query(element, 'scion-integration-readiness') as ScionIntegrationReadiness;
    await renderer.updateComplete;
    expect(
      renderer.shadowRoot
        ?.querySelector('[data-testid="integration-readiness-block"]')
        ?.getAttribute('data-state')
    ).toBe('ready');

    // Manual Refresh button click re-reads the hub's current readiness view
    (query(element, 'sl-button[data-action="refresh-readiness"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledTimes(3);
    });
  });

  it('ignores stale responses when an earlier request resolves after a newer refresh', async () => {
    enableGitHubTriggers();
    const pending: Array<(res: Response) => void> = [];
    const fetchMock = vi.fn(
      () =>
        new Promise<Response>((resolve) => {
          pending.push(resolve);
        })
    );
    vi.stubGlobal('fetch', fetchMock);

    element = document.createElement('scion-admin-github-readiness') as ScionAdminGitHubReadiness;
    document.body.appendChild(element);
    await element.updateComplete;
    expect(pending).toHaveLength(1);

    // Trigger a newer refresh before the initial load resolves
    element.configSaveCounter = 1;
    await element.updateComplete;
    expect(pending).toHaveLength(2);

    // Resolve the newer refresh first (ready)
    pending[1]!(
      new Response(
        JSON.stringify({
          configured: true,
          triggers: {
            ready: true,
            webhooks_enabled: true,
            has_webhook_secret: true,
            missing_events: [],
            missing_permissions: [],
          },
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );

    await vi.waitFor(() => {
      const renderer = query(
        element!,
        'scion-integration-readiness'
      ) as ScionIntegrationReadiness | null;
      const block = renderer?.shadowRoot?.querySelector(
        '[data-testid="integration-readiness-block"]'
      );
      expect(block?.getAttribute('data-state')).toBe('ready');
    });

    // Now resolve the stale initial request (missing) — must not overwrite the newer state
    pending[0]!(
      new Response(
        JSON.stringify({
          configured: true,
          triggers: {
            ready: false,
            webhooks_enabled: false,
            has_webhook_secret: false,
            missing_events: ['issue_comment'],
            missing_permissions: [],
          },
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );

    await Promise.resolve();
    await element.updateComplete;
    const renderer = query(element, 'scion-integration-readiness') as ScionIntegrationReadiness;
    await renderer.updateComplete;
    expect(
      renderer.shadowRoot
        ?.querySelector('[data-testid="integration-readiness-block"]')
        ?.getAttribute('data-state')
    ).toBe('ready');
    expect(query(element, '[data-testid="admin-readiness-hints"]')).toBeNull();
  });

  it('loads when hub.github_triggers is enabled dynamically after mount', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': false });
    const fetchMock = vi.fn(() =>
      jsonResponse({
        configured: true,
        triggers: { ready: true, missing_events: [], missing_permissions: [] },
      })
    );
    vi.stubGlobal('fetch', fetchMock);

    element = document.createElement('scion-admin-github-readiness') as ScionAdminGitHubReadiness;
    document.body.appendChild(element);
    await element.updateComplete;

    expect(element.hidden).toBe(true);
    expect(fetchMock).not.toHaveBeenCalled();

    // Flip flag on: setServerFlags dispatches FEATURE_FLAGS_CHANGED_EVENT
    enableGitHubTriggers();

    await vi.waitFor(() => {
      expect(query(element!, 'scion-integration-readiness')).not.toBeNull();
    });
    expect(element.hidden).toBe(false);
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });
});
