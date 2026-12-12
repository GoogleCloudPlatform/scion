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
 * Tests for `triggers/github/register.ts` (M5.1):
 * - Source kind + event columns + event detail + Automation tab registration
 * - Flag-off hides all registrations
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { render } from 'lit';
import {
  clearSourceExtensionsForTests,
  getActionEditor,
  getCreateRedirectUrl,
  getEventColumns,
  getEventDetail,
  getManagedRuleLink,
  getRegisteredSourceCards,
  getRegisteredSourceEntryPoints,
  getSourceKind,
} from '../source-extensions.js';
import {
  clearProjectGitHubTabsForTests,
  getRegisteredProjectGitHubTabs,
} from '../../pages/project-github-tabs.js';
import { setProjectGitHubVisibility } from '../../../client/project-github.js';
import { resetServerFlagStateForTests, setServerFlags } from '../../../utils/feature-flags.js';
import { isGitHubPageManagedTrigger } from './constants.js';
import { isAdvancedGitHubRule } from './source-settings-types.js';
import { registerGitHubExtensions } from './register.js';
import type { TriggerDefinition, TriggerEventDetail } from '../types.js';
import '../trigger-list.js';
import '../../pages/project-triggers.js';
import './github-advanced-rules.js';
import type { ScionTriggerList } from '../trigger-list.js';
import type { ScionPageProjectTriggers } from '../../pages/project-triggers.js';
import type { ScionGithubAdvancedRules } from './github-advanced-rules.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('GitHub trigger extension registration (M5.1)', () => {
  beforeEach(() => {
    clearSourceExtensionsForTests();
    clearProjectGitHubTabsForTests();
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    registerGitHubExtensions();
  });

  afterEach(() => {
    clearSourceExtensionsForTests();
    clearProjectGitHubTabsForTests();
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    vi.restoreAllMocks();
    document.body.innerHTML = '';
  });

  it('hides all GitHub registrations when hub.github_triggers is off', () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': false });
    expect(getSourceKind('github')).toBeUndefined();
    expect(getRegisteredSourceCards()).toEqual([]);
    expect(getRegisteredSourceEntryPoints()).toEqual([]);
    expect(getEventColumns('github')).toEqual([]);
    expect(getEventDetail('github')).toBeUndefined();
    expect(getActionEditor('github.comment')).toBeUndefined();
    expect(getRegisteredProjectGitHubTabs()).toEqual([]);
    expect(getCreateRedirectUrl('github', 'proj-1', 'github.command')).toBeNull();
  });

  it('exposes github source kind, event columns, event detail, and Automation tab when enabled', () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    const kind = getSourceKind('github');
    expect(kind).toBeDefined();
    expect(kind!.label).toBe('GitHub');
    expect(kind!.sourceIdMode).toBe('none');

    const entryPointRegs = getRegisteredSourceEntryPoints();
    expect(entryPointRegs.map((r) => r.sourceKind)).toEqual(['github']);

    const cols = getEventColumns('github');
    expect(cols.map((c) => c.id)).toEqual(['repo_number', 'action', 'sender', 'command']);

    const sampleEvent: TriggerEventDetail = {
      id: 'ev-1',
      projectId: 'proj-1',
      source: { kind: 'github', id: '' },
      type: 'github.issue_comment.created',
      subject: 'github:acme/api#42',
      dedupKey: 'd1',
      occurredAt: '2026-11-28T10:00:00Z',
      receivedAt: '2026-11-28T10:00:01Z',
      payloadBytes: 120,
      status: 'processed',
      matchCount: 1,
      fireCount: 1,
      createdAt: '2026-11-28T10:00:01Z',
      attributes: {
        repo: 'acme/api',
        number: '42',
        action: 'created',
        sender: 'alice',
        command: 'review',
      },
      lists: {
        labels: ['bug', 'priority'],
      },
    };

    expect(cols[0].render(sampleEvent)).toBe('acme/api#42');
    expect(cols[1].render(sampleEvent)).toBe('created');
    expect(cols[2].render(sampleEvent)).toBe('@alice');
    expect(cols[3].render(sampleEvent)).toBe('/review');

    const detailExt = getEventDetail('github');
    expect(detailExt).toBeDefined();

    // Verify enriched badge reads the hub's `enriched` attribute ("true" | "failed")
    const container = document.createElement('div');
    render(
      detailExt!.render({
        ...sampleEvent,
        attributes: { ...sampleEvent.attributes, enriched: 'failed' },
      }),
      container
    );
    const badge = container.querySelector('[data-testid="github-event-enriched-badge"]');
    expect(badge).not.toBeNull();
    expect(badge!.textContent).toContain('enriched: failed');
    expect(badge!.getAttribute('variant')).toBe('danger');

    const commentEditorExt = getActionEditor('github.comment');
    expect(commentEditorExt).toBeDefined();
    expect(commentEditorExt!.ownedKeys).toEqual(['body', 'target', 'replyInThread']);
    expect(commentEditorExt!.sourceKinds).toEqual(['github']);

    const tabs = getRegisteredProjectGitHubTabs();
    expect(tabs.map((t) => t.id)).toEqual(['automation']);
    expect(tabs[0].order).toBe(10);
    expect(tabs[0].requiresConnection).toBe(true);

    expect(getRegisteredSourceCards().map((c) => c.sourceKind)).toEqual(['github']);
    expect(getCreateRedirectUrl('github', 'proj-1')).toBe('/projects/proj-1/integrations/github');
    expect(getCreateRedirectUrl('github', 'proj-1', 'github.command')).toBe(
      '/projects/proj-1/integrations/github?add=github.command'
    );
    expect(getCreateRedirectUrl('github', 'proj-1', 'github.pr_opened')).toBe(
      '/projects/proj-1/integrations/github?add=github.pr_opened'
    );
    expect(getCreateRedirectUrl('github', 'proj-1', 'unknown.preset')).toBe(
      '/projects/proj-1/integrations/github'
    );
  });

  it('enforces M5 §8 item 1a on the Triggers page: form-managed GitHub rules are read-only with link, pause/resume/delete work, CEL-only stays editable, create redirects', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    const formManagedRule: TriggerDefinition = {
      id: 'tr-gh-form',
      projectId: 'proj-1',
      name: 'github-review',
      source: { kind: 'github', id: '' },
      match: {
        types: ['github.issue_comment.created'],
        rules: [{ dialect: 'cel', expr: 'event.attributes.command == "review"' }],
        form: { preset: 'github.command', version: 1, fields: { command: 'review' } },
      },
      actions: [{ type: 'dispatch_agent', template: 'code-reviewer' }],
      subject: { mode: 'new' },
      status: 'active',
      revision: 1,
      authorizationRevision: 1,
      fireCount: 0,
      errorCount: 0,
      createdAt: '2026-11-28T10:00:00Z',
      updatedAt: '2026-11-28T10:00:00Z',
    };

    const celOnlyRule: TriggerDefinition = {
      ...formManagedRule,
      id: 'tr-gh-cel',
      name: 'github-custom-cel',
      match: {
        types: ['github.pull_request.opened'],
        rules: [{ dialect: 'cel', expr: 'event.attributes.draft == "false"' }],
      },
    };

    const cliEventPresetRule: TriggerDefinition = {
      ...formManagedRule,
      id: 'tr-gh-pr-opened',
      name: 'github-pr-opened-cli',
      match: {
        types: ['github.pull_request.opened'],
        rules: [{ dialect: 'cel', expr: 'event.attributes.draft == "false"' }],
        form: { preset: 'github.pr_opened', version: 1, fields: { draft: false } },
      },
    };

    const malformedCommandRule: TriggerDefinition = {
      ...formManagedRule,
      id: 'tr-gh-malformed',
      name: 'github-command-malformed',
      match: {
        types: ['github.issue_comment.created'],
        rules: [{ dialect: 'cel', expr: 'true' }],
        form: { preset: 'github.command', version: 1, fields: { command: '' } },
      },
    };

    expect(getManagedRuleLink(formManagedRule)).toEqual({
      href: '/projects/proj-1/integrations/github',
      label: 'Edit on GitHub page',
      badge: 'Managed on GitHub page',
      detach: {
        label: 'Detach form',
        confirmText: expect.stringContaining('one-way'),
      },
    });
    // CLI-created event-preset rules (github.pr_opened) are now editable on the GitHub page (M5.3a)
    // and therefore managed on the Triggers page.
    expect(getManagedRuleLink(cliEventPresetRule)).toEqual({
      href: '/projects/proj-1/integrations/github',
      label: 'Edit on GitHub page',
      badge: 'Managed on GitHub page',
      detach: {
        label: 'Detach form',
        confirmText: expect.stringContaining('GitHub page'),
      },
    });
    expect(getManagedRuleLink(celOnlyRule)).toBeNull();
    // Malformed github.command forms and whitespace-only presets stay editable on the Triggers page.
    expect(getManagedRuleLink(malformedCommandRule)).toBeNull();
    expect(
      getManagedRuleLink({
        ...formManagedRule,
        match: { ...formManagedRule.match, form: { preset: 'github.command' } },
      })
    ).toBeNull();
    const whitespacePresetRule: TriggerDefinition = {
      ...formManagedRule,
      id: 'tr-gh-ws',
      match: { ...formManagedRule.match, form: { preset: '   ', version: 1, fields: {} } },
    };
    expect(getManagedRuleLink(whitespacePresetRule)).toBeNull();
    // A form object without a non-empty preset is not treated as managed.
    expect(
      getManagedRuleLink({
        ...formManagedRule,
        match: { ...formManagedRule.match, form: {} },
      })
    ).toBeNull();

    // Exact complement invariant: for every GitHub rule, managed and advanced are exact complements;
    // for non-GitHub rules, both are false.
    const ghRules = [
      formManagedRule,
      cliEventPresetRule,
      celOnlyRule,
      malformedCommandRule,
      whitespacePresetRule,
    ];
    for (const r of ghRules) {
      expect(isGitHubPageManagedTrigger(r)).toBe(!isAdvancedGitHubRule(r));
    }
    const webhookRule: TriggerDefinition = {
      ...formManagedRule,
      id: 'tr-wh',
      source: { kind: 'webhook', id: 'ep-1' },
    };
    expect(isGitHubPageManagedTrigger(webhookRule)).toBe(false);
    expect(isAdvancedGitHubRule(webhookRule)).toBe(false);

    const apiCalls: Array<{ url: string; method: string }> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string, init?: RequestInit) => {
        apiCalls.push({ url, method: init?.method ?? 'GET' });
        if (url.endsWith('/pause') && init?.method === 'POST') {
          return Promise.resolve(jsonResponse({ ...formManagedRule, status: 'paused' }));
        }
        if (init?.method === 'DELETE') {
          return Promise.resolve(new Response(null, { status: 204 }));
        }
        if (url.includes('/webhook-endpoints'))
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        if (url.includes('/trigger-events'))
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        if (url.includes('/trigger-fires'))
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        if (url.includes('/agents')) return Promise.resolve(jsonResponse({ agents: [] }));
        if (url.includes('/triggers'))
          return Promise.resolve(
            jsonResponse({
              triggers: [formManagedRule, celOnlyRule, cliEventPresetRule, malformedCommandRule],
              totalCount: 4,
            })
          );
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Acme API' }));
      })
    );

    const listEl = document.createElement('scion-trigger-list') as ScionTriggerList;
    let loadCount = 0;
    listEl.addEventListener('triggers-loaded', () => {
      loadCount++;
    });
    listEl.projectId = 'proj-1';
    document.body.appendChild(listEl);
    await vi.waitFor(() => {
      expect(
        listEl.shadowRoot?.querySelector('[data-managed-rule-badge="tr-gh-form"]')
      ).toBeTruthy();
      expect(loadCount).toBeGreaterThanOrEqual(2);
    });
    await listEl.updateComplete;

    // Form-managed GitHub rule: badge + "Edit on GitHub page" link, no Edit button; pause/resume & delete work.
    expect(
      listEl.shadowRoot
        ?.querySelector('[data-managed-rule-badge="tr-gh-form"]')
        ?.textContent?.trim()
    ).toBe('Managed on GitHub page');
    const editLink = listEl.shadowRoot?.querySelector(
      '[data-managed-rule-link="tr-gh-form"]'
    ) as HTMLAnchorElement;
    expect(editLink.getAttribute('href')).toBe('/projects/proj-1/integrations/github');
    expect(editLink.textContent?.trim()).toBe('Edit on GitHub page');
    expect(listEl.shadowRoot?.querySelector('[data-edit-trigger="tr-gh-form"]')).toBeNull();

    const loadsBeforePause = loadCount;
    (listEl.shadowRoot?.querySelector('[data-toggle-trigger="tr-gh-form"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(apiCalls.some((c) => c.method === 'POST' && c.url.endsWith('/tr-gh-form/pause'))).toBe(
        true
      );
      expect(loadCount).toBeGreaterThan(loadsBeforePause);
    });
    await listEl.updateComplete;

    const loadsBeforeDelete = loadCount;
    (listEl.shadowRoot?.querySelector('[data-delete-trigger="tr-gh-form"]') as HTMLElement).click();
    await listEl.updateComplete;
    (listEl.shadowRoot?.querySelector('[data-confirm-delete-trigger]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(apiCalls.some((c) => c.method === 'DELETE' && c.url.endsWith('/tr-gh-form'))).toBe(
        true
      );
      expect(loadCount).toBeGreaterThan(loadsBeforeDelete);
    });
    await listEl.updateComplete;

    // CLI-created github.pr_opened event preset is managed; CEL-only and malformed command rules stay editable.
    expect(listEl.shadowRoot?.querySelector('[data-managed-rule-link="tr-gh-cel"]')).toBeNull();
    expect(
      listEl.shadowRoot?.querySelector('[data-managed-rule-badge="tr-gh-pr-opened"]')
    ).toBeTruthy();
    expect(listEl.shadowRoot?.querySelector('[data-edit-trigger="tr-gh-pr-opened"]')).toBeNull();
    expect(
      listEl.shadowRoot?.querySelector('[data-managed-rule-badge="tr-gh-malformed"]')
    ).toBeNull();
    expect(listEl.shadowRoot?.querySelector('[data-edit-trigger="tr-gh-malformed"]')).toBeTruthy();
    const celEditBtn = listEl.shadowRoot?.querySelector(
      '[data-edit-trigger="tr-gh-cel"]'
    ) as HTMLElement;
    expect(celEditBtn).toBeTruthy();
    celEditBtn.click();
    await listEl.updateComplete;
    expect(listEl.shadowRoot?.querySelector('scion-trigger-where-editor')).toBeTruthy();

    // Creating a GitHub rule in the dialog shows redirect notice to the GitHub page.
    listEl.openCreateDialog('github');
    await listEl.updateComplete;
    const notice = listEl.shadowRoot?.querySelector('[data-create-redirect-notice]');
    expect(notice?.textContent).toContain('GitHub automations are configured on the GitHub page.');
    expect(
      listEl.shadowRoot?.querySelector('[data-create-redirect-link]')?.getAttribute('href')
    ).toBe('/projects/proj-1/integrations/github');

    // Deep link ?new=1&source=github&preset=github.command rewrites current entry to ?tab=rules,
    // redirects to /projects/proj-1/github?add=github.command, and skips Triggers page loads.
    const callsBeforeDeepLink = apiCalls.length;
    const navTargets: string[] = [];
    const onNav = (e: Event): void => {
      navTargets.push((e as CustomEvent<{ path: string }>).detail.path);
    };
    document.addEventListener('nav-click', onNav);
    const origUrl = window.location.pathname + window.location.search;
    window.history.replaceState(
      {},
      '',
      '/projects/proj-1/triggers?new=1&source=github&preset=github.command'
    );
    try {
      const pageEl = document.createElement(
        'scion-page-project-triggers'
      ) as ScionPageProjectTriggers;
      pageEl.projectId = 'proj-1';
      document.body.appendChild(pageEl);
      await vi.waitFor(() => {
        expect(navTargets).toEqual(['/projects/proj-1/integrations/github?add=github.command']);
      });
      await pageEl.updateComplete;

      expect(window.location.search).toBe('?tab=rules');
      expect(window.location.search).not.toContain('new=1');
      expect(apiCalls.slice(callsBeforeDeepLink)).toEqual([]);
    } finally {
      document.removeEventListener('nav-click', onNav);
      window.history.replaceState({}, '', origUrl);
    }
  });

  it('omits GitHub createRedirect and keeps normal create dialog when GitHub page is unavailable for the project', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });
    setProjectGitHubVisibility('proj-no-gh', false);

    expect(getCreateRedirectUrl('github', 'proj-no-gh')).toBeNull();
    expect(getCreateRedirectUrl('github', 'proj-no-gh', 'github.command')).toBeNull();

    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(jsonResponse({ triggers: [], totalCount: 0 }))
    );

    const listEl = document.createElement('scion-trigger-list') as ScionTriggerList;
    listEl.projectId = 'proj-no-gh';
    document.body.appendChild(listEl);
    await vi.waitFor(() => {
      expect(listEl.shadowRoot?.querySelector('[data-create-trigger]')).toBeTruthy();
    });
    await listEl.updateComplete;

    listEl.openCreateDialog('github');
    await listEl.updateComplete;

    expect(listEl.shadowRoot?.querySelector('[data-create-redirect-notice]')).toBeNull();
    expect(listEl.shadowRoot?.querySelector('[data-trigger-name-input]')).toBeTruthy();
    expect(listEl.shadowRoot?.querySelector('[data-submit-trigger]')).toBeTruthy();
  });

  it('detaches a managed GitHub rule on the Triggers page (form-only PATCH match.form=null, editable on Triggers and listed as advanced on GitHub page)', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    const storedRules = [
      { dialect: 'cel', expr: 'event.attributes.command == "review"' },
      { dialect: 'cel', expr: 'event.attributes.is_pull_request == "true"' },
    ];
    let rule: TriggerDefinition = {
      id: 'tr-gh-detach',
      projectId: 'proj-1',
      name: 'github-review',
      source: { kind: 'github', id: '' },
      match: {
        types: ['github.issue_comment.created'],
        rules: storedRules,
        form: { preset: 'github.command', version: 1, fields: { command: 'review' } },
      },
      actions: [{ type: 'dispatch_agent', template: 'code-reviewer', task: 'Review PR' }],
      subject: { mode: 'new' },
      status: 'active',
      revision: 1,
      authorizationRevision: 1,
      fireCount: 0,
      errorCount: 0,
      createdAt: '2026-11-28T10:00:00Z',
      updatedAt: '2026-11-28T10:00:00Z',
    };

    const patchRequests: Array<{ url: string; body: Record<string, unknown> }> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string, init?: RequestInit) => {
        if (init?.method === 'PATCH' && url.endsWith('/triggers/tr-gh-detach')) {
          const rawBody = typeof init.body === 'string' ? init.body : '{}';
          const body = JSON.parse(rawBody) as Record<string, unknown>;
          patchRequests.push({ url, body });
          rule = {
            ...rule,
            match: {
              types: rule.match.types,
              rules: rule.match.rules,
            },
          };
          return Promise.resolve(jsonResponse(rule));
        }
        if (url.includes('/webhook-endpoints')) {
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        if (url.includes('/triggers')) {
          return Promise.resolve(jsonResponse({ triggers: [rule], totalCount: 1 }));
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const listEl = document.createElement('scion-trigger-list') as ScionTriggerList;
    listEl.projectId = 'proj-1';
    document.body.appendChild(listEl);

    await vi.waitFor(() => {
      expect(listEl.shadowRoot?.querySelector('[data-detach-trigger="tr-gh-detach"]')).toBeTruthy();
    });
    await listEl.updateComplete;

    // Cancel sends no request.
    (
      listEl.shadowRoot?.querySelector('[data-detach-trigger="tr-gh-detach"]') as HTMLElement
    ).click();
    await listEl.updateComplete;
    (listEl.shadowRoot?.querySelector('[data-cancel-detach-trigger]') as HTMLElement).click();
    await listEl.updateComplete;
    expect(patchRequests).toHaveLength(0);

    // Confirm sends form-only PATCH with match.form: null, expectedRevision, and no rules/types/actions.
    (
      listEl.shadowRoot?.querySelector('[data-detach-trigger="tr-gh-detach"]') as HTMLElement
    ).click();
    await listEl.updateComplete;
    (listEl.shadowRoot?.querySelector('[data-confirm-detach-trigger]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(patchRequests).toHaveLength(1);
      expect(listEl.shadowRoot?.querySelector('[data-edit-trigger="tr-gh-detach"]')).toBeTruthy();
    });
    await listEl.updateComplete;

    expect(patchRequests[0].body).toEqual({
      match: {
        form: null,
      },
      expectedRevision: 1,
    });
    expect(Object.prototype.hasOwnProperty.call(patchRequests[0].body, 'actions')).toBe(false);
    const ghMatchPatch = patchRequests[0].body['match'] as Record<string, unknown>;
    expect(Object.prototype.hasOwnProperty.call(ghMatchPatch, 'rules')).toBe(false);
    expect(Object.prototype.hasOwnProperty.call(ghMatchPatch, 'types')).toBe(false);

    // Rule is now editable on the Triggers page and classified as an advanced rule on the GitHub page.
    expect(listEl.shadowRoot?.querySelector('[data-managed-rule-badge="tr-gh-detach"]')).toBeNull();
    expect(isGitHubPageManagedTrigger(rule)).toBe(false);
    expect(isAdvancedGitHubRule(rule)).toBe(true);

    const advEl = document.createElement('scion-github-advanced-rules') as ScionGithubAdvancedRules;
    advEl.projectId = 'proj-1';
    advEl.rules = [rule];
    document.body.appendChild(advEl);
    await advEl.updateComplete;
    expect(
      advEl.shadowRoot?.querySelector(
        '[data-testid="advanced-rule-row"][data-rule-id="tr-gh-detach"]'
      )
    ).toBeTruthy();
  });
});
