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
 * Tests for `<scion-github-advanced-rules>` and `isAdvancedGitHubRule` (M5.3b):
 * - Flag off -> renders nothing
 * - Lists CEL-only GitHub triggers (without `Match.Form`) read-only with CEL preview
 *   and "Edit on Triggers page" link to `/projects/{id}/triggers?tab=rules`
 * - Recent activity link points to `/projects/{id}/triggers?tab=events&source=github`
 * - `isAdvancedGitHubRule` excludes preset-backed GitHub triggers and non-GitHub triggers
 */

import { describe, it, expect, beforeAll, beforeEach, afterEach } from 'vitest';

import { resetServerFlagStateForTests, setServerFlags } from '../../../utils/feature-flags.js';
import type { TriggerDefinition } from '../types.js';
import { isAdvancedGitHubRule } from './source-settings-types.js';
import type { ScionGithubAdvancedRules } from './github-advanced-rules.js';

function makeTrigger(overrides?: Partial<TriggerDefinition>): TriggerDefinition {
  return {
    id: 'tr-cel-1',
    projectId: 'proj-gh-1',
    name: 'nightly-release-label-check',
    status: 'active',
    source: { kind: 'github', id: '' },
    match: {
      types: ['github.pull_request.labeled'],
      rules: [{ dialect: 'cel', expr: 'event.attributes["label"] == "release"' }],
    },
    subject: { mode: 'new' },
    actions: [{ type: 'message', agentName: 'release-bot', text: 'Check release label' }],
    createdAt: '2026-11-28T10:00:00Z',
    updatedAt: '2026-11-28T10:00:00Z',
    ...overrides,
  };
}

describe('ScionGithubAdvancedRules (M5.3b)', () => {
  beforeAll(async () => {
    await import('./github-advanced-rules.js');
  });

  beforeEach(() => {
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('classifies only GitHub triggers without a Match.Form preset as advanced rules', () => {
    const celRule = makeTrigger();
    const emptyFormRule = makeTrigger({
      id: 'tr-cel-empty-form',
      match: {
        types: ['github.pull_request.opened'],
        form: {},
      },
    });
    const noPresetFormRule = makeTrigger({
      id: 'tr-cel-no-preset',
      match: {
        types: ['github.pull_request.opened'],
        form: { fields: { label: 'bug' } },
      },
    });
    const commandRule = makeTrigger({
      id: 'tr-cmd-1',
      name: 'github-review',
      match: {
        types: ['github.issue_comment.created'],
        form: { preset: 'github.command', version: 1, fields: { command: 'review' } },
      },
    });
    const eventPresetRule = makeTrigger({
      id: 'tr-ev-1',
      name: 'github-pr-opened',
      match: {
        types: ['github.pull_request.opened'],
        form: { preset: 'github.pr_opened', version: 1, fields: {} },
      },
    });
    const webhookRule = makeTrigger({
      id: 'tr-wh-1',
      source: { kind: 'webhook', id: 'ep-1' },
    });

    expect(isAdvancedGitHubRule(celRule)).toBe(true);
    expect(isAdvancedGitHubRule(emptyFormRule)).toBe(true);
    expect(isAdvancedGitHubRule(noPresetFormRule)).toBe(true);
    expect(isAdvancedGitHubRule(commandRule)).toBe(false);
    expect(isAdvancedGitHubRule(eventPresetRule)).toBe(false);
    expect(isAdvancedGitHubRule(webhookRule)).toBe(false);
  });

  it('renders nothing when hub.github_triggers is off', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': false });

    const el = document.createElement('scion-github-advanced-rules') as ScionGithubAdvancedRules;
    el.projectId = 'proj-gh-1';
    el.rules = [makeTrigger()];
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('[data-testid="github-advanced-rules"]')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-testid="github-recent-activity"]')).toBeNull();
  });

  it('lists CEL-only GitHub rules read-only with Edit on Triggers page link and Recent activity link', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    const el = document.createElement('scion-github-advanced-rules') as ScionGithubAdvancedRules;
    el.projectId = 'proj-gh-1';
    el.rules = [
      makeTrigger(),
      makeTrigger({
        id: 'tr-cel-2',
        name: 'custom-pr-audit',
        status: 'paused',
        match: {
          types: ['github.pull_request.synchronize'],
          dialect: 'cel',
          expr: 'event.attributes["draft"] == "false"',
        },
        actions: [{ type: 'dispatch_agent', template: 'auditor' }],
      }),
    ];
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('[data-testid="advanced-rules-count"]')?.textContent).toBe(
      '2'
    );
    const rows = el.shadowRoot!.querySelectorAll('[data-testid="advanced-rule-row"]');
    expect(rows.length).toBe(2);
    expect(rows[0].textContent).toContain('nightly-release-label-check');
    expect(rows[0].textContent).toContain('hand-written CEL');
    expect(rows[1].textContent).toContain('custom-pr-audit');

    // Read-only CEL preview uses exported scion-trigger-where-editor
    const whereEditors = el.shadowRoot!.querySelectorAll(
      'scion-trigger-where-editor'
    ) as NodeListOf<HTMLElement & { readonly?: boolean }>;
    expect(whereEditors.length).toBe(2);
    expect(whereEditors[0].readonly).toBe(true);
    expect(whereEditors[1].readonly).toBe(true);

    // Edit links point to Triggers page rules tab
    const editLinks = el.shadowRoot!.querySelectorAll(
      '[data-testid="edit-advanced-rule-link"]'
    ) as NodeListOf<HTMLAnchorElement>;
    expect(editLinks.length).toBe(2);
    expect(editLinks[0].getAttribute('href')).toBe('/projects/proj-gh-1/triggers?tab=rules');

    // Recent activity link points to Triggers -> Events filtered to github
    const activityLink = el.shadowRoot!.querySelector(
      '[data-testid="recent-activity-link"]'
    ) as HTMLAnchorElement;
    expect(activityLink).not.toBeNull();
    expect(activityLink.getAttribute('href')).toBe(
      '/projects/proj-gh-1/triggers?tab=events&source=github'
    );
    expect(activityLink.textContent).toContain('View trigger events');
  });

  it('shows an empty hint when there are no hand-written CEL GitHub rules', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    const el = document.createElement('scion-github-advanced-rules') as ScionGithubAdvancedRules;
    el.projectId = 'proj-gh-1';
    el.rules = [];
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('[data-testid="advanced-rules-count"]')?.textContent).toBe(
      '0'
    );
    expect(el.shadowRoot!.querySelector('[data-testid="advanced-rules-empty"]')).not.toBeNull();
    expect(el.shadowRoot!.querySelector('[data-testid="advanced-rules-table"]')).toBeNull();
  });
});
