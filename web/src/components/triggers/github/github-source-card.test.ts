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
 * Tests for `<scion-github-source-card>` (M5 §3.2a, §8 items 3 & 7):
 * - Flag off -> renders nothing and makes zero requests
 * - Shows association status, repo, App handle, command/event-automation counts,
 *   readiness via shared `<scion-integration-readiness>`, and link to GitHub page
 * - Hides when project GitHub endpoint returns 404 or remote is not on App host
 * - Falls back to `trigger-sources/github` for readiness when omitted from read model
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import type { ProjectGitHubInfo } from '../../../shared/types.js';
import { resetServerFlagStateForTests, setServerFlags } from '../../../utils/feature-flags.js';
import type { TriggerDefinition } from '../types.js';
import './github-source-card.js';
import {
  countGitHubAutomations,
  resolveGitHubAssociationDisplay,
  type ScionGithubSourceCard,
} from './github-source-card.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function makeGitHubInfo(overrides: Partial<ProjectGitHubInfo> = {}): ProjectGitHubInfo {
  return {
    app: {
      configured: true,
      app_id: 123,
      slug: 'scion-bot',
      base_url: 'https://github.com',
      ...overrides.app,
    },
    remote: {
      url: 'https://github.com/acme/api.git',
      owner: 'acme',
      repo: 'api',
      on_app_host: true,
      ...overrides.remote,
    },
    association: {
      installation_id: 42,
      account_login: 'acme',
      authorized: true,
      verified: true,
      ...overrides.association,
    },
    status: {
      state: 'ok',
      ...overrides.status,
    },
    triggers_readiness:
      'triggers_readiness' in overrides
        ? overrides.triggers_readiness
        : {
            ready: true,
            missing_events: [],
            missing_permissions: [],
          },
  };
}

function makeTrigger(id: string, sourceKind: string, preset?: string): TriggerDefinition {
  return {
    id,
    projectId: 'proj-1',
    name: `rule-${id}`,
    source: { kind: sourceKind, id: '' },
    match: {
      types: ['github.issue_comment.created'],
      rules: [{ dialect: 'cel', expr: 'true' }],
      ...(preset
        ? {
            form: {
              preset,
              version: 1,
              fields: preset === 'github.command' ? { command: `cmd-${id}` } : {},
            },
          }
        : {}),
    },
    actions: [{ type: 'dispatch_agent', template: 'developer' }],
    subject: { mode: 'new' },
    status: 'active',
    authorizationRevision: 1,
    fireCount: 0,
    errorCount: 0,
    createdAt: '2026-11-28T10:00:00Z',
    updatedAt: '2026-11-28T10:00:00Z',
  };
}

describe('scion-github-source-card (M5.4)', () => {
  beforeEach(() => {
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
  });

  afterEach(() => {
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    vi.restoreAllMocks();
    document.body.innerHTML = '';
  });

  it('renders nothing and makes zero requests when hub.github_triggers is off', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': false });
    const fetchSpy = vi.fn();
    vi.stubGlobal('fetch', fetchSpy);

    const el = document.createElement('scion-github-source-card') as ScionGithubSourceCard;
    el.projectId = 'proj-1';
    el.triggers = [makeTrigger('1', 'github', 'github.command')];
    document.body.appendChild(el);
    await el.updateComplete;

    expect(fetchSpy).not.toHaveBeenCalled();
    expect(el.hidden).toBe(true);
    expect(el.shadowRoot?.querySelector('[data-testid="github-source-card"]')).toBeNull();
  });

  it('renders association status, repo, App handle, counts, readiness, and manage link', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    const fetchSpy = vi.fn().mockResolvedValue(jsonResponse(makeGitHubInfo()));
    vi.stubGlobal('fetch', fetchSpy);

    const el = document.createElement('scion-github-source-card') as ScionGithubSourceCard;
    el.projectId = 'proj-1';
    el.triggers = [
      makeTrigger('1', 'github', 'github.command'),
      makeTrigger('2', 'github', 'github.command'),
      makeTrigger('3', 'github', 'github.pr_opened'),
      makeTrigger('4', 'github'), // CEL-only advanced rule — not counted in commands/event automations
      makeTrigger('5', 'webhook'),
    ];
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="github-source-card"]')).toBeTruthy();
    });
    await el.updateComplete;

    expect(
      el.shadowRoot?.querySelector('[data-testid="github-source-card-association"]')?.textContent
    ).toContain('Connected');
    expect(
      el.shadowRoot?.querySelector('[data-testid="github-source-card-repo"]')?.textContent
    ).toBe('acme/api');
    expect(
      el.shadowRoot?.querySelector('[data-testid="github-source-card-app"]')?.textContent
    ).toBe('@scion-bot');

    const countsText = el.shadowRoot
      ?.querySelector('[data-testid="github-source-card-counts"]')
      ?.textContent?.replace(/\s+/g, ' ')
      .trim();
    expect(el.hidden).toBe(false);
    expect(countsText).toBe('2 commands · 1 event automation');

    const readinessEl = el.shadowRoot?.querySelector(
      '[data-testid="github-source-card-readiness"]'
    ) as HTMLElement & { readiness?: { ready: boolean } };
    expect(readinessEl).toBeTruthy();
    expect(readinessEl.readiness?.ready).toBe(true);

    const manageLink = el.shadowRoot?.querySelector(
      '[data-testid="github-source-card-manage-link"]'
    ) as HTMLAnchorElement;
    expect(manageLink).toBeTruthy();
    expect(manageLink.getAttribute('href')).toBe('/projects/proj-1/integrations/github');
    expect(manageLink.textContent).toContain('Manage on GitHub page');
  });

  it('hides when project GitHub endpoint returns 404 or remote is not on App host', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    const fetchSpy = vi
      .fn()
      .mockResolvedValueOnce(jsonResponse({ error: { message: 'not found' } }, 404))
      .mockResolvedValueOnce(
        jsonResponse(
          makeGitHubInfo({
            remote: {
              url: 'https://gitlab.com/a/b.git',
              owner: 'a',
              repo: 'b',
              on_app_host: false,
            },
          })
        )
      );
    vi.stubGlobal('fetch', fetchSpy);

    const el1 = document.createElement('scion-github-source-card') as ScionGithubSourceCard;
    el1.projectId = 'proj-404';
    document.body.appendChild(el1);
    await vi.waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledTimes(1);
    });
    await el1.updateComplete;
    expect(el1.shadowRoot?.querySelector('[data-testid="github-source-card"]')).toBeNull();

    const el2 = document.createElement('scion-github-source-card') as ScionGithubSourceCard;
    el2.projectId = 'proj-off-host';
    document.body.appendChild(el2);
    await vi.waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledTimes(2);
    });
    await el2.updateComplete;
    expect(el2.shadowRoot?.querySelector('[data-testid="github-source-card"]')).toBeNull();
  });

  it('omits readiness and makes no extra trigger-sources request when triggers_readiness is absent (consistent with page header)', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    const fetchSpy = vi
      .fn()
      .mockResolvedValue(jsonResponse(makeGitHubInfo({ triggers_readiness: undefined })));
    vi.stubGlobal('fetch', fetchSpy);

    const el = document.createElement('scion-github-source-card') as ScionGithubSourceCard;
    el.projectId = 'proj-no-readiness';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="github-source-card"]')).toBeTruthy();
    });
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-testid="github-source-card-readiness"]')).toBeNull();
    expect(fetchSpy).toHaveBeenCalledTimes(1);
  });

  it('resolves association display states consistently with the GitHub page header', () => {
    expect(
      resolveGitHubAssociationDisplay(
        makeGitHubInfo({ association: { installation_id: null, authorized: false } })
      )
    ).toEqual({ dotClass: 'disconnected', statusText: 'Not connected' });

    expect(
      resolveGitHubAssociationDisplay(
        makeGitHubInfo({
          association: { installation_id: 1, authorized: false, verified: false },
        })
      )
    ).toEqual({ dotClass: 'disconnected', statusText: 'Unverified' });

    expect(
      resolveGitHubAssociationDisplay(
        makeGitHubInfo({
          association: { installation_id: 1, authorized: false, verified: true },
        })
      )
    ).toEqual({ dotClass: 'error', statusText: 'Not authorized' });

    expect(
      resolveGitHubAssociationDisplay(makeGitHubInfo({ status: { state: 'degraded' } }))
    ).toEqual({ dotClass: 'degraded', statusText: 'Degraded' });

    expect(resolveGitHubAssociationDisplay(makeGitHubInfo({ status: { state: 'error' } }))).toEqual(
      { dotClass: 'error', statusText: 'Error' }
    );

    expect(countGitHubAutomations([])).toEqual({ commands: 0, eventAutomations: 0 });
  });
});
