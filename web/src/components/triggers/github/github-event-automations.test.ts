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
 * M5.3a tests for Event Automations cards (`github.pr_opened`,
 * `github.pr_updated`, `github.issue_opened`, `github.label_added`,
 * `github.review_submitted`):
 * - CLI golden parity for each card-created trigger after hub normalization
 * - Add, edit (minimal PATCH diff), pause/resume, and delete for every event preset card
 * - `ackComment`, `githubToken`, and `github.comment` action editor round-trip
 * - Widening warning shown for fork/bot widening on `dispatch_agent` only (matching CLI)
 * - Flag off -> nothing renders and zero requests
 */

import { readFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { describe, it, expect, beforeAll, beforeEach, afterEach, vi } from 'vitest';

import { clearSourceExtensionsForTests } from '../source-extensions.js';
import type { TriggerDefinition } from '../types.js';
import { resetServerFlagStateForTests, setServerFlags } from '../../../utils/feature-flags.js';
import { registerGitHubExtensions } from './register.js';
import type { CompiledTriggerPreset, GitHubEventPresetId, TriggerPresetSchema } from './types.js';
import type { ScionGithubEventAutomations } from './github-event-automations.js';
import type { ScionGithubAutomationTab } from './github-automation-tab.js';
import type { ScionGithubOptionsCombobox } from './github-options-combobox.js';

const __dirname = dirname(fileURLToPath(import.meta.url));
const PRESETS_TESTDATA_DIR = resolve(
  __dirname,
  '../../../../../pkg/hub/trigger/github/testdata/presets'
);

function readGolden<T>(filename: string): T {
  return JSON.parse(readFileSync(resolve(PRESETS_TESTDATA_DIR, filename), 'utf8')) as T;
}

const COMPILED_GOLDENS: Record<GitHubEventPresetId, CompiledTriggerPreset> = {
  'github.pr_opened': readGolden<CompiledTriggerPreset>('pr_opened__default.golden.json'),
  'github.pr_updated': readGolden<CompiledTriggerPreset>('pr_updated__default.golden.json'),
  'github.issue_opened': readGolden<CompiledTriggerPreset>('issue_opened__default.golden.json'),
  'github.label_added': readGolden<CompiledTriggerPreset>('label_added__default.golden.json'),
  'github.review_submitted': readGolden<CompiledTriggerPreset>(
    'review_submitted__default.golden.json'
  ),
};

const CLI_CREATE_GOLDENS: Record<GitHubEventPresetId, Record<string, unknown>> = {
  'github.pr_opened': readGolden<Record<string, unknown>>(
    'cli_create_request__pr_opened_dispatch_ack.golden.json'
  ),
  'github.pr_updated': readGolden<Record<string, unknown>>(
    'cli_create_request__pr_updated_message.golden.json'
  ),
  'github.issue_opened': readGolden<Record<string, unknown>>(
    'cli_create_request__issue_opened_comment.golden.json'
  ),
  'github.label_added': readGolden<Record<string, unknown>>(
    'cli_create_request__label_added_dispatch_user_token.golden.json'
  ),
  'github.review_submitted': readGolden<Record<string, unknown>>(
    'cli_create_request__review_submitted_dispatch.golden.json'
  ),
};

/**
 * Normalizes a CLI `CreateTriggerRequest` golden (`action: {...}`) to the P9
 * `actions: [{...}]` shape and strips hub-derived `untrustedVars` (recomputed
 * by the Hub on save), mirroring `pkg/hub/handlers_triggers.go`.
 */
function normalizeCliCreateGolden(cliGolden: Record<string, unknown>): Record<string, unknown> {
  const { action, ...rest } = cliGolden;
  const normalizedAction =
    action && typeof action === 'object' ? { ...(action as Record<string, unknown>) } : action;
  if (normalizedAction && typeof normalizedAction === 'object') {
    delete (normalizedAction as Record<string, unknown>)['untrustedVars'];
  }
  return {
    ...rest,
    actions: [normalizedAction],
  };
}

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function bodyToString(body: BodyInit | null | undefined): string {
  return typeof body === 'string' ? body : '';
}

function setSlInputValue(el: Element, value: string): void {
  (el as unknown as { value: string }).value = value;
  el.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
}

function setSlSelectValue(el: Element, value: string): void {
  (el as unknown as { value: string }).value = value;
  el.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
}

function setSlRadioValue(el: Element, value: string): void {
  (el as unknown as { value: string }).value = value;
  el.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
}

function setSlCheckboxChecked(el: Element, checked: boolean): void {
  (el as unknown as { checked: boolean }).checked = checked;
  el.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
}

function makeEventTrigger(
  id: string,
  presetId: GitHubEventPresetId,
  name: string,
  overrides?: Partial<TriggerDefinition>
): TriggerDefinition {
  const compiled = COMPILED_GOLDENS[presetId];
  return {
    id,
    projectId: 'proj-gh-1',
    name,
    source: { kind: 'github', id: '' },
    match: {
      types: [...compiled.match.types],
      rules: compiled.match.rules.map((r) => ({ ...r })),
      form: JSON.parse(JSON.stringify(compiled.form)),
    },
    actions: [
      {
        type: 'dispatch_agent',
        template: 'code-reviewer',
        task: 'Handle event',
        ...({ githubToken: 'installation' } as Record<string, unknown>),
      },
    ],
    subject: {
      mode: compiled.subject.mode,
      ...(compiled.subject.coalesce_window
        ? { coalesce_window: compiled.subject.coalesce_window }
        : {}),
    },
    status: 'active',
    authorizationRevision: 1,
    fireCount: 0,
    errorCount: 0,
    createdAt: '2026-11-28T00:00:00Z',
    updatedAt: '2026-11-28T00:00:00Z',
    ...overrides,
  };
}

describe('ScionGithubEventAutomations (M5.3a)', () => {
  beforeAll(async () => {
    await import('./github-event-automations.js');
    await import('./github-automation-tab.js');
  }, 30_000);

  beforeEach(() => {
    clearSourceExtensionsForTests();
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });
    registerGitHubExtensions();
  });

  afterEach(() => {
    clearSourceExtensionsForTests();
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    vi.restoreAllMocks();
    document.body.innerHTML = '';
  });

  it('produces CLI-golden-equivalent create requests for all 5 event automation presets (with ack, githubToken, and github.comment)', async () => {
    const createdBodies: Array<Record<string, unknown>> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        const method = init?.method || 'GET';
        if (path.includes('/api/v1/trigger-presets/compile') && method === 'POST') {
          const req = JSON.parse(bodyToString(init?.body) || '{}') as {
            preset: GitHubEventPresetId;
          };
          return Promise.resolve(jsonResponse(COMPILED_GOLDENS[req.preset]));
        }
        if (path.includes('/triggers') && method === 'POST') {
          const body = JSON.parse(bodyToString(init?.body) || '{}') as Record<string, unknown>;
          createdBodies.push(body);
          return Promise.resolve(jsonResponse({ id: `tr-${createdBodies.length}` }, 201));
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const el = document.createElement(
      'scion-github-event-automations'
    ) as ScionGithubEventAutomations;
    el.enabled = true;
    el.projectId = 'proj-gh-1';
    el.compileDebounceMs = 0;
    document.body.appendChild(el);
    await el.updateComplete;

    const waitSaveEnabled = async () => {
      await vi.waitFor(() => {
        const btn = el.shadowRoot?.querySelector(
          '[data-testid="save-event-automation-btn"]'
        ) as HTMLElement | null;
        expect(btn).not.toBeNull();
        expect(btn!.hasAttribute('disabled')).toBe(false);
      });
    };

    // 1. github.pr_opened: dispatch_agent + githubToken=installation + ackComment
    el.openAddDialog('github.pr_opened');
    await waitSaveEnabled();

    const actionEditor1 = el.shadowRoot!.querySelector('[data-testid="event-action-editor"]')!;
    await (actionEditor1 as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    setSlInputValue(
      actionEditor1.shadowRoot!.querySelector('[data-action-template="0"]')!,
      'code-reviewer'
    );
    setSlInputValue(
      actionEditor1.shadowRoot!.querySelector('[data-action-task="0"]')!,
      'Review opened PR'
    );
    await el.updateComplete;

    const extras1 = el.shadowRoot!.querySelector('[data-testid="event-github-action-options"]')!;
    await (extras1 as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    setSlCheckboxChecked(
      extras1.shadowRoot!.querySelector('[data-testid="dispatch-ack-toggle"]')!,
      true
    );
    await el.updateComplete;
    await (extras1 as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    setSlInputValue(
      extras1.shadowRoot!.querySelector('[data-testid="dispatch-ack-body"]')!,
      'Started **${result.agent_name}**.'
    );
    await el.updateComplete;

    (
      el.shadowRoot!.querySelector('[data-testid="save-event-automation-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => expect(createdBodies.length).toBe(1));
    expect(createdBodies[0]).toEqual(
      normalizeCliCreateGolden(CLI_CREATE_GOLDENS['github.pr_opened'])
    );

    // 2. github.pr_updated: message action, subject.mode=reuse + coalesce_window=30s
    el.openAddDialog('github.pr_updated');
    await waitSaveEnabled();

    const actionEditor2 = el.shadowRoot!.querySelector('[data-testid="event-action-editor"]')!;
    await (actionEditor2 as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    setSlRadioValue(actionEditor2.shadowRoot!.querySelector('[data-action-type="0"]')!, 'message');
    await (actionEditor2 as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    setSlInputValue(
      actionEditor2.shadowRoot!.querySelector('[data-action-agent="0"]')!,
      'reviewer'
    );
    setSlInputValue(
      actionEditor2.shadowRoot!.querySelector('[data-action-message="0"]')!,
      'New commits pushed'
    );
    setSlCheckboxChecked(actionEditor2.shadowRoot!.querySelector('[data-action-wake="0"]')!, true);
    await el.updateComplete;

    (
      el.shadowRoot!.querySelector('[data-testid="save-event-automation-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => expect(createdBodies.length).toBe(2));
    expect(createdBodies[1]).toEqual(
      normalizeCliCreateGolden(CLI_CREATE_GOLDENS['github.pr_updated'])
    );

    // 3. github.issue_opened: github.comment action via registered action editor (single surface)
    el.openAddDialog('github.issue_opened');
    await waitSaveEnabled();

    const actionEditor3 = el.shadowRoot!.querySelector('[data-testid="event-action-editor"]')!;
    await (actionEditor3 as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    setSlRadioValue(
      actionEditor3.shadowRoot!.querySelector('[data-action-type="0"]')!,
      'github.comment'
    );
    await el.updateComplete;
    await (actionEditor3 as unknown as { updateComplete: Promise<boolean> }).updateComplete;

    // No duplicate comment editor in event-github-action-options
    const extras3 = el.shadowRoot!.querySelector('[data-testid="event-github-action-options"]')!;
    await (extras3 as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    expect(extras3.shadowRoot!.querySelector('scion-github-comment-editor')).toBeNull();

    await vi.waitFor(() => {
      const editor = actionEditor3.shadowRoot!.querySelector('scion-github-comment-editor');
      expect(editor?.shadowRoot?.querySelector('[data-testid="github-comment-body"]')).toBeTruthy();
    });
    const commentEditor = actionEditor3.shadowRoot!.querySelector('scion-github-comment-editor')!;
    setSlInputValue(
      commentEditor.shadowRoot!.querySelector('[data-testid="github-comment-body"]')!,
      'Thanks for opening this issue!'
    );
    await el.updateComplete;

    (
      el.shadowRoot!.querySelector('[data-testid="save-event-automation-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => expect(createdBodies.length).toBe(3));
    expect(createdBodies[2]).toEqual(
      normalizeCliCreateGolden(CLI_CREATE_GOLDENS['github.issue_opened'])
    );

    // 4. github.label_added: dispatch_agent + githubToken=user_preferred
    el.openAddDialog('github.label_added');
    await el.updateComplete;
    setSlInputValue(
      el.shadowRoot!.querySelector('[data-testid="event-label-input"]')!,
      'agent:review'
    );
    await waitSaveEnabled();

    const actionEditor4 = el.shadowRoot!.querySelector('[data-testid="event-action-editor"]')!;
    await (actionEditor4 as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    setSlInputValue(
      actionEditor4.shadowRoot!.querySelector('[data-action-template="0"]')!,
      'reviewer'
    );
    setSlInputValue(
      actionEditor4.shadowRoot!.querySelector('[data-action-task="0"]')!,
      'Handle labeled item'
    );
    await el.updateComplete;
    const extras4 = el.shadowRoot!.querySelector('[data-testid="event-github-action-options"]')!;
    await (extras4 as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    setSlSelectValue(
      extras4.shadowRoot!.querySelector('[data-testid="dispatch-github-token"]')!,
      'user_preferred'
    );
    await el.updateComplete;

    (
      el.shadowRoot!.querySelector('[data-testid="save-event-automation-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => expect(createdBodies.length).toBe(4));
    expect(createdBodies[3]).toEqual(
      normalizeCliCreateGolden(CLI_CREATE_GOLDENS['github.label_added'])
    );

    // 5. github.review_submitted: dispatch_agent + githubToken=installation
    el.openAddDialog('github.review_submitted');
    await waitSaveEnabled();

    const actionEditor5 = el.shadowRoot!.querySelector('[data-testid="event-action-editor"]')!;
    await (actionEditor5 as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    setSlInputValue(
      actionEditor5.shadowRoot!.querySelector('[data-action-template="0"]')!,
      'responder'
    );
    setSlInputValue(
      actionEditor5.shadowRoot!.querySelector('[data-action-task="0"]')!,
      'Address review feedback'
    );
    await el.updateComplete;

    (
      el.shadowRoot!.querySelector('[data-testid="save-event-automation-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => expect(createdBodies.length).toBe(5));
    expect(createdBodies[4]).toEqual(
      normalizeCliCreateGolden(CLI_CREATE_GOLDENS['github.review_submitted'])
    );
  });

  it('supports edit (minimal PATCH diff), pause/resume, and delete across all event automation cards', async () => {
    const triggers: TriggerDefinition[] = [
      makeEventTrigger('tr-pr-open', 'github.pr_opened', 'github-pr-opened'),
      makeEventTrigger('tr-pr-upd', 'github.pr_updated', 'github-pr-updated', { status: 'paused' }),
      makeEventTrigger('tr-iss-open', 'github.issue_opened', 'github-issue-opened'),
      makeEventTrigger('tr-lbl', 'github.label_added', 'github-label-agent-review'),
      makeEventTrigger('tr-rev', 'github.review_submitted', 'github-review-submitted'),
    ];

    const calls: Array<{ method: string; path: string; body?: string }> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        const method = init?.method || 'GET';
        calls.push({ method, path, body: init?.body ? bodyToString(init.body) : undefined });
        if (path.includes('/trigger-presets/compile')) {
          const req = JSON.parse(bodyToString(init?.body) || '{}') as {
            preset: GitHubEventPresetId;
          };
          return Promise.resolve(jsonResponse(COMPILED_GOLDENS[req.preset]));
        }
        if (method === 'DELETE') {
          return Promise.resolve(new Response(null, { status: 204 }));
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const el = document.createElement(
      'scion-github-event-automations'
    ) as ScionGithubEventAutomations;
    el.enabled = true;
    el.projectId = 'proj-gh-1';
    el.triggers = triggers;
    el.compileDebounceMs = 0;
    let changedEvents = 0;
    el.addEventListener('triggers-changed', () => {
      changedEvents++;
    });
    document.body.appendChild(el);
    await el.updateComplete;

    const cards = el.shadowRoot!.querySelectorAll('[data-testid="event-automation-card"]');
    expect(cards.length).toBe(5);

    // Pause active card (pr_opened)
    (cards[0].querySelector('[data-testid="toggle-event-automation-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(
        calls.some((c) => c.method === 'POST' && c.path.endsWith('/triggers/tr-pr-open/pause'))
      ).toBe(true);
    });

    // Resume paused card (pr_updated)
    (cards[1].querySelector('[data-testid="toggle-event-automation-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(
        calls.some((c) => c.method === 'POST' && c.path.endsWith('/triggers/tr-pr-upd/resume'))
      ).toBe(true);
    });

    // Edit each remaining card type: rename sends minimal { name } PATCH
    for (const [idx, id] of [
      [0, 'tr-pr-open'],
      [1, 'tr-pr-upd'],
      [2, 'tr-iss-open'],
      [3, 'tr-lbl'],
      [4, 'tr-rev'],
    ] as const) {
      const card = el.shadowRoot!.querySelectorAll('[data-testid="event-automation-card"]')[idx];
      (card.querySelector('[data-testid="edit-event-automation-btn"]') as HTMLElement).click();
      await el.updateComplete;

      setSlInputValue(
        el.shadowRoot!.querySelector('[data-testid="event-name-input"]')!,
        `${id}-renamed`
      );
      await el.updateComplete;

      (
        el.shadowRoot!.querySelector('[data-testid="save-event-automation-btn"]') as HTMLElement
      ).click();
      await vi.waitFor(() => {
        expect(calls.some((c) => c.method === 'PATCH' && c.path.endsWith(`/triggers/${id}`))).toBe(
          true
        );
        expect(
          el
            .shadowRoot!.querySelector('[data-testid="event-automation-dialog"]')!
            .hasAttribute('open')
        ).toBe(false);
      });
      const patchCall = calls.find(
        (c) => c.method === 'PATCH' && c.path.endsWith(`/triggers/${id}`)
      )!;
      expect(JSON.parse(patchCall.body!)).toEqual({ name: `${id}-renamed` });
      await el.updateComplete;
    }

    // Delete a card
    (cards[3].querySelector('[data-testid="delete-event-automation-btn"]') as HTMLElement).click();
    await el.updateComplete;
    (
      el.shadowRoot!.querySelector(
        '[data-testid="confirm-delete-event-automation-btn"]'
      ) as HTMLElement
    ).click();
    await vi.waitFor(() => {
      expect(calls.some((c) => c.method === 'DELETE' && c.path.endsWith('/triggers/tr-lbl'))).toBe(
        true
      );
      expect(changedEvents).toBe(8);
    });
  });

  it('shows fork/bot widening warning only when action is dispatch_agent (not message or github.comment)', async () => {
    vi.stubGlobal(
      'fetch',
      vi
        .fn()
        .mockImplementation(() =>
          Promise.resolve(jsonResponse(COMPILED_GOLDENS['github.pr_opened']))
        )
    );

    const el = document.createElement(
      'scion-github-event-automations'
    ) as ScionGithubEventAutomations;
    el.enabled = true;
    el.projectId = 'proj-gh-1';
    el.compileDebounceMs = 0;
    document.body.appendChild(el);
    await el.updateComplete;

    el.openAddDialog('github.pr_opened');
    await el.updateComplete;

    // Default action is dispatch_agent; enabling include_forks + allow_bots shows warning
    expect(el.shadowRoot!.querySelector('[data-testid="event-widening-warning"]')).toBeNull();
    setSlCheckboxChecked(
      el.shadowRoot!.querySelector('[data-testid="event-include-forks"]')!,
      true
    );
    setSlCheckboxChecked(el.shadowRoot!.querySelector('[data-testid="event-allow-bots"]')!, true);
    await el.updateComplete;

    const warning = el.shadowRoot!.querySelector('[data-testid="event-widening-warning"]');
    expect(warning).not.toBeNull();
    expect(warning!.textContent).toContain('include_forks');
    expect(warning!.textContent).toContain('allow_bots');

    // Switch action to message -> fork/bot widening warning clears
    const actionEditor = el.shadowRoot!.querySelector('[data-testid="event-action-editor"]')!;
    actionEditor.dispatchEvent(
      new CustomEvent('actions-changed', {
        detail: { actions: [{ type: 'message', agentName: 'lead', message: 'hi' }] },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-testid="event-widening-warning"]')).toBeNull();

    // Switch action to github.comment -> fork/bot widening warning remains absent
    const extras = el.shadowRoot!.querySelector('[data-testid="event-github-action-options"]')!;
    extras.dispatchEvent(
      new CustomEvent('actions-changed', {
        detail: { actions: [{ type: 'github.comment', body: 'Hello', target: 'event' }] },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-testid="event-widening-warning"]')).toBeNull();

    // Untrusted association (CONTRIBUTOR) still warns even for github.comment (matching CLI)
    const contribCb = el.shadowRoot!.querySelector('[data-assoc="CONTRIBUTOR"]')!;
    setSlCheckboxChecked(contribCb, true);
    await el.updateComplete;
    const assocWarning = el.shadowRoot!.querySelector('[data-testid="event-widening-warning"]');
    expect(assocWarning).not.toBeNull();
    expect(assocWarning!.textContent).toContain('CONTRIBUTOR');
  });

  it('renders nothing and makes zero requests when flag is off', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': false });
    const fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);

    // Direct component check
    const eventsEl = document.createElement(
      'scion-github-event-automations'
    ) as ScionGithubEventAutomations;
    eventsEl.enabled = false;
    eventsEl.projectId = 'proj-gh-1';
    document.body.appendChild(eventsEl);
    await eventsEl.updateComplete;
    expect(
      eventsEl.shadowRoot?.querySelector('[data-testid="github-event-automations-section"]')
    ).toBeNull();

    // Parent tab check
    const tabEl = document.createElement('scion-github-automation-tab') as ScionGithubAutomationTab;
    tabEl.projectId = 'proj-gh-1';
    document.body.appendChild(tabEl);
    await tabEl.updateComplete;
    expect(tabEl.shadowRoot?.querySelector('[data-testid="github-event-automations"]')).toBeNull();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it('disables Save and blocks silent ack drop when ack is enabled with a blank body', async () => {
    const postCalls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        const method = init?.method || 'GET';
        if (path.includes('/trigger-presets/compile')) {
          return Promise.resolve(jsonResponse(COMPILED_GOLDENS['github.pr_opened']));
        }
        if (path.includes('/triggers') && method === 'POST') {
          postCalls.push(path);
          return Promise.resolve(jsonResponse({ id: 'tr-new' }, 201));
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const el = document.createElement(
      'scion-github-event-automations'
    ) as ScionGithubEventAutomations;
    el.enabled = true;
    el.projectId = 'proj-gh-1';
    el.compileDebounceMs = 0;
    document.body.appendChild(el);
    await el.updateComplete;

    el.openAddDialog('github.pr_opened');
    await vi.waitFor(() => {
      const btn = el.shadowRoot?.querySelector('[data-testid="save-event-automation-btn"]');
      expect(btn?.hasAttribute('disabled')).toBe(false);
    });

    const extras = el.shadowRoot!.querySelector('[data-testid="event-github-action-options"]')!;
    await (extras as unknown as { updateComplete: Promise<boolean> }).updateComplete;

    // Toggle ack on, then clear body
    setSlCheckboxChecked(
      extras.shadowRoot!.querySelector('[data-testid="dispatch-ack-toggle"]')!,
      true
    );
    await el.updateComplete;
    await (extras as unknown as { updateComplete: Promise<boolean> }).updateComplete;

    setSlInputValue(extras.shadowRoot!.querySelector('[data-testid="dispatch-ack-body"]')!, '');
    await el.updateComplete;
    await (extras as unknown as { updateComplete: Promise<boolean> }).updateComplete;

    expect(extras.shadowRoot!.querySelector('[data-testid="dispatch-ack-error"]')).not.toBeNull();
    const saveBtn = el.shadowRoot!.querySelector(
      '[data-testid="save-event-automation-btn"]'
    ) as HTMLElement;
    expect(saveBtn.hasAttribute('disabled')).toBe(true);

    // Even if invoked, Save must not silently drop the enabled ack
    saveBtn.click();
    await el.updateComplete;
    expect(postCalls).toHaveLength(0);

    // Unchecking ack re-enables Save
    setSlCheckboxChecked(
      extras.shadowRoot!.querySelector('[data-testid="dispatch-ack-toggle"]')!,
      false
    );
    await el.updateComplete;
    expect(saveBtn.hasAttribute('disabled')).toBe(false);
  });

  it('wires lazy options comboboxes into event dialogs when annotated (multiple for lists, single for label), falls back to free text when unavailable, and skips requests without annotations (M5.7)', async () => {
    const annotatedSchemas: TriggerPresetSchema[] = [
      {
        id: 'github.pr_opened',
        version: 1,
        source: 'github',
        title: 'PR opened',
        fields: [
          {
            name: 'base_branches',
            type: 'string_list',
            options: { source: 'github.branches' },
          },
        ],
      },
      {
        id: 'github.pr_updated',
        version: 1,
        source: 'github',
        title: 'PR updated',
        fields: [
          {
            name: 'base_branches',
            type: 'string_list',
            options: { source: 'github.branches' },
          },
        ],
      },
      {
        id: 'github.issue_opened',
        version: 1,
        source: 'github',
        title: 'Issue opened',
        fields: [
          {
            name: 'labels_any',
            type: 'string_list',
            options: { source: 'github.labels' },
          },
        ],
      },
      {
        id: 'github.label_added',
        version: 1,
        source: 'github',
        title: 'Label added',
        fields: [
          {
            name: 'label',
            type: 'string',
            required: true,
            options: { source: 'github.labels' },
          },
        ],
      },
    ];

    let unavailableMode = false;
    const optionRequests: string[] = [];
    const compiledPayloads: Array<{ preset: string; fields: Record<string, unknown> }> = [];

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request, init?: RequestInit) => {
        const path =
          typeof url === 'string' ? url : url instanceof URL ? url.pathname + url.search : url.url;
        const method = init?.method || 'GET';
        if (path.includes('/github/options')) {
          optionRequests.push(path);
          if (unavailableMode) {
            return Promise.resolve(
              jsonResponse({ kind: 'branches', values: [], truncated: false, error: 'unavailable' })
            );
          }
          if (path.includes('kind=branches')) {
            return Promise.resolve(
              jsonResponse({
                kind: 'branches',
                values: ['main', 'release/v1'],
                truncated: false,
              })
            );
          }
          if (path.includes('kind=labels')) {
            return Promise.resolve(
              jsonResponse({
                kind: 'labels',
                values: ['bug', 'agent:review'],
                truncated: false,
              })
            );
          }
        }
        if (path.includes('/trigger-presets/compile') && method === 'POST') {
          const req = JSON.parse(bodyToString(init?.body) || '{}') as {
            preset: GitHubEventPresetId;
            fields: Record<string, unknown>;
          };
          compiledPayloads.push(req);
          return Promise.resolve(jsonResponse(COMPILED_GOLDENS[req.preset]));
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const el = document.createElement(
      'scion-github-event-automations'
    ) as ScionGithubEventAutomations;
    el.enabled = true;
    el.projectId = 'proj-gh-1';
    el.compileDebounceMs = 0;
    el.presetSchemas = annotatedSchemas;
    document.body.appendChild(el);
    await el.updateComplete;

    // 1. pr_opened: base_branches combobox in multiple mode
    el.openAddDialog('github.pr_opened');
    await vi.waitFor(() => {
      const cb = el.shadowRoot!.querySelector(
        'scion-github-options-combobox[data-testid="event-base-branches"]'
      ) as ScionGithubOptionsCombobox | null;
      expect(cb).not.toBeNull();
      expect(cb!.multiple).toBe(true);
      expect(cb!.optionSource).toBe('github.branches');
    });
    const prOpenedCb = el.shadowRoot!.querySelector(
      'scion-github-options-combobox[data-testid="event-base-branches"]'
    ) as ScionGithubOptionsCombobox;
    await vi.waitFor(() => {
      expect(optionRequests.some((u) => u.includes('kind=branches'))).toBe(true);
    });
    prOpenedCb.dispatchEvent(
      new CustomEvent('values-changed', {
        bubbles: true,
        composed: true,
        detail: { values: ['default', 'release/v1'] },
      })
    );
    await vi.waitFor(() => {
      expect(
        compiledPayloads.some(
          (p) =>
            p.preset === 'github.pr_opened' &&
            JSON.stringify(p.fields['base_branches']) === JSON.stringify(['default', 'release/v1'])
        )
      ).toBe(true);
    });

    // 2. pr_updated: base_branches combobox in multiple mode
    el.openAddDialog('github.pr_updated');
    await vi.waitFor(() => {
      const cb = el.shadowRoot!.querySelector(
        'scion-github-options-combobox[data-testid="event-base-branches"]'
      ) as ScionGithubOptionsCombobox | null;
      expect(cb).not.toBeNull();
      expect(cb!.multiple).toBe(true);
      expect(cb!.optionSource).toBe('github.branches');
    });

    // 3. issue_opened: labels_any combobox in multiple mode
    el.openAddDialog('github.issue_opened');
    await vi.waitFor(() => {
      const cb = el.shadowRoot!.querySelector(
        'scion-github-options-combobox[data-testid="event-labels-any"]'
      ) as ScionGithubOptionsCombobox | null;
      expect(cb).not.toBeNull();
      expect(cb!.multiple).toBe(true);
      expect(cb!.optionSource).toBe('github.labels');
    });
    await vi.waitFor(() => {
      expect(optionRequests.some((u) => u.includes('kind=labels'))).toBe(true);
    });

    // 4. label_added: label combobox in single mode
    el.openAddDialog('github.label_added');
    await vi.waitFor(() => {
      const cb = el.shadowRoot!.querySelector(
        'scion-github-options-combobox[data-testid="event-label-input"]'
      ) as ScionGithubOptionsCombobox | null;
      expect(cb).not.toBeNull();
      expect(cb!.multiple).toBe(false);
      expect(cb!.optionSource).toBe('github.labels');
    });
    const labelCb = el.shadowRoot!.querySelector(
      'scion-github-options-combobox[data-testid="event-label-input"]'
    ) as ScionGithubOptionsCombobox;
    labelCb.value = 'agent:review';
    labelCb.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    await vi.waitFor(() => {
      expect(
        compiledPayloads.some(
          (p) => p.preset === 'github.label_added' && p.fields['label'] === 'agent:review'
        )
      ).toBe(true);
    });

    // 5. Unavailable options -> falls back to free text (Enter commits custom chip in multiple mode)
    unavailableMode = true;
    const unavailEl = document.createElement(
      'scion-github-event-automations'
    ) as ScionGithubEventAutomations;
    unavailEl.enabled = true;
    unavailEl.projectId = 'proj-unavail';
    unavailEl.compileDebounceMs = 0;
    unavailEl.presetSchemas = annotatedSchemas;
    document.body.appendChild(unavailEl);
    await unavailEl.updateComplete;
    unavailEl.openAddDialog('github.pr_opened');
    await vi.waitFor(() => {
      const cb = unavailEl.shadowRoot!.querySelector(
        'scion-github-options-combobox[data-testid="event-base-branches"]'
      ) as ScionGithubOptionsCombobox | null;
      expect(
        cb?.shadowRoot?.querySelector('[data-testid="combobox-unavailable-hint"]')
      ).toBeTruthy();
    });
    const unavailCb = unavailEl.shadowRoot!.querySelector(
      'scion-github-options-combobox[data-testid="event-base-branches"]'
    ) as ScionGithubOptionsCombobox;
    const innerInput = unavailCb.shadowRoot!.querySelector(
      '[data-testid="combobox-input"]'
    ) as HTMLInputElement;
    innerInput.value = 'hotfix';
    innerInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    innerInput.dispatchEvent(
      new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, composed: true })
    );
    await vi.waitFor(() => {
      expect(unavailCb.values).toContain('hotfix');
    });

    // 6. When options.source annotation is absent -> plain <sl-input>, zero /github/options requests
    const countBeforeNoAnnotation = optionRequests.length;
    const plainEl = document.createElement(
      'scion-github-event-automations'
    ) as ScionGithubEventAutomations;
    plainEl.enabled = true;
    plainEl.projectId = 'proj-plain';
    plainEl.compileDebounceMs = 0;
    plainEl.presetSchemas = [
      {
        id: 'github.pr_opened',
        version: 1,
        source: 'github',
        title: 'PR opened',
        fields: [{ name: 'base_branches', type: 'string_list' }],
      },
      {
        id: 'github.issue_opened',
        version: 1,
        source: 'github',
        title: 'Issue opened',
        fields: [{ name: 'labels_any', type: 'string_list' }],
      },
      {
        id: 'github.label_added',
        version: 1,
        source: 'github',
        title: 'Label added',
        fields: [{ name: 'label', type: 'string', required: true }],
      },
    ];
    document.body.appendChild(plainEl);
    await plainEl.updateComplete;

    plainEl.openAddDialog('github.pr_opened');
    await plainEl.updateComplete;
    expect(plainEl.shadowRoot!.querySelector('scion-github-options-combobox')).toBeNull();
    expect(
      plainEl.shadowRoot!.querySelector('sl-input[data-testid="event-base-branches"]')
    ).not.toBeNull();

    plainEl.openAddDialog('github.issue_opened');
    await plainEl.updateComplete;
    expect(plainEl.shadowRoot!.querySelector('scion-github-options-combobox')).toBeNull();
    expect(
      plainEl.shadowRoot!.querySelector('sl-input[data-testid="event-labels-any"]')
    ).not.toBeNull();

    plainEl.openAddDialog('github.label_added');
    await plainEl.updateComplete;
    expect(plainEl.shadowRoot!.querySelector('scion-github-options-combobox')).toBeNull();
    expect(
      plainEl.shadowRoot!.querySelector('sl-input[data-testid="event-label-input"]')
    ).not.toBeNull();

    expect(optionRequests.length).toBe(countBeforeNoAnnotation);
  });

  it('R2: commits typed multi-value combobox draft without Enter on Save in both normal and unavailable modes', async () => {
    const prOpenedSchema: TriggerPresetSchema[] = [
      {
        id: 'github.pr_opened',
        version: 1,
        source: 'github',
        title: 'PR opened',
        fields: [
          {
            name: 'base_branches',
            type: 'string_list',
            options: { source: 'github.branches' },
          },
        ],
      },
    ];

    for (const mode of ['normal', 'unavailable'] as const) {
      const createdBodies: Array<Record<string, unknown>> = [];
      vi.stubGlobal(
        'fetch',
        vi.fn().mockImplementation((url: string | URL | Request, init?: RequestInit) => {
          const path =
            typeof url === 'string'
              ? url
              : url instanceof URL
                ? url.pathname + url.search
                : url.url;
          const method = init?.method || 'GET';
          if (path.includes('/github/options')) {
            if (mode === 'unavailable') {
              return Promise.resolve(
                jsonResponse({ kind: 'branches', values: [], error: 'unavailable' })
              );
            }
            return Promise.resolve(
              jsonResponse({ kind: 'branches', values: ['main', 'develop'], truncated: false })
            );
          }
          if (path.includes('/trigger-presets/compile') && method === 'POST') {
            const req = JSON.parse(bodyToString(init?.body) || '{}') as {
              preset: GitHubEventPresetId;
              fields: Record<string, unknown>;
            };
            const base = COMPILED_GOLDENS[req.preset];
            return Promise.resolve(
              jsonResponse({
                ...base,
                form: {
                  ...base.form,
                  fields: { ...base.form.fields, ...req.fields },
                },
              })
            );
          }
          if (path.includes('/triggers') && method === 'POST') {
            const body = JSON.parse(bodyToString(init?.body) || '{}') as Record<string, unknown>;
            createdBodies.push(body);
            return Promise.resolve(jsonResponse({ id: `tr-${mode}` }, 201));
          }
          return Promise.resolve(jsonResponse({}));
        })
      );

      const el = document.createElement(
        'scion-github-event-automations'
      ) as ScionGithubEventAutomations;
      el.enabled = true;
      el.projectId = `proj-r2-${mode}`;
      el.compileDebounceMs = 0;
      el.presetSchemas = prOpenedSchema;
      document.body.appendChild(el);
      await el.updateComplete;

      el.openAddDialog('github.pr_opened');
      await vi.waitFor(() => {
        const cb = el.shadowRoot!.querySelector(
          'scion-github-options-combobox[data-testid="event-base-branches"]'
        ) as ScionGithubOptionsCombobox | null;
        expect(cb).not.toBeNull();
        if (mode === 'unavailable') {
          expect(
            cb!.shadowRoot?.querySelector('[data-testid="combobox-unavailable-hint"]')
          ).toBeTruthy();
        } else {
          expect(cb!.shadowRoot?.querySelector('sl-icon[name="chevron-down"]')).toBeTruthy();
        }
      });

      const cb = el.shadowRoot!.querySelector(
        'scion-github-options-combobox[data-testid="event-base-branches"]'
      ) as ScionGithubOptionsCombobox;

      // Remove the default "default" chip so the list starts empty (the widening hazard case).
      const removeDefaultBtn = cb.shadowRoot!.querySelector(
        '.chip[data-value="default"] .chip-remove'
      ) as HTMLButtonElement | null;
      expect(removeDefaultBtn).not.toBeNull();
      removeDefaultBtn!.click();
      await el.updateComplete;
      await cb.updateComplete;
      expect(cb.values).toEqual([]);

      // Fill required action fields so Save is valid.
      const actionEditor = el.shadowRoot!.querySelector('[data-testid="event-action-editor"]')!;
      await (actionEditor as unknown as { updateComplete: Promise<boolean> }).updateComplete;
      setSlInputValue(
        actionEditor.shadowRoot!.querySelector('[data-action-template="0"]')!,
        'code-reviewer'
      );
      setSlInputValue(
        actionEditor.shadowRoot!.querySelector('[data-action-task="0"]')!,
        'Review PR'
      );
      await el.updateComplete;

      // Type "release" WITHOUT pressing Enter, then click Save directly.
      const innerInput = cb.shadowRoot!.querySelector(
        '[data-testid="combobox-input"]'
      ) as HTMLInputElement;
      innerInput.value = 'release';
      innerInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
      await cb.updateComplete;

      const saveBtn = el.shadowRoot!.querySelector(
        '[data-testid="save-event-automation-btn"]'
      ) as HTMLElement;
      expect(saveBtn.hasAttribute('disabled')).toBe(false);
      saveBtn.click();

      await vi.waitFor(() => expect(createdBodies).toHaveLength(1));
      const matchObj = createdBodies[0]['match'] as {
        form: { fields: { base_branches: string[] } };
      };
      expect(matchObj.form.fields.base_branches).toEqual(['release']);

      el.remove();
    }
  });

  it('waits for a blur-triggered in-flight compile and saves in a single click (nit 2)', async () => {
    const prOpenedSchema: TriggerPresetSchema[] = [
      {
        id: 'github.pr_opened',
        version: 1,
        source: 'github',
        title: 'PR opened',
        fields: [
          {
            name: 'base_branches',
            type: 'string_list',
            options: { source: 'github.branches' },
          },
        ],
      },
    ];

    let holdNextCompile = false;
    let releaseCompile: (() => void) | null = null;
    const createdBodies: Array<Record<string, unknown>> = [];

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request, init?: RequestInit) => {
        const path =
          typeof url === 'string' ? url : url instanceof URL ? url.pathname + url.search : url.url;
        const method = init?.method || 'GET';
        if (path.includes('/github/options')) {
          return Promise.resolve(
            jsonResponse({ kind: 'branches', values: ['main', 'develop'], truncated: false })
          );
        }
        if (path.includes('/trigger-presets/compile') && method === 'POST') {
          const req = JSON.parse(bodyToString(init?.body) || '{}') as {
            preset: GitHubEventPresetId;
            fields: Record<string, unknown>;
          };
          const base = COMPILED_GOLDENS[req.preset];
          const resp = jsonResponse({
            ...base,
            form: {
              ...base.form,
              fields: { ...base.form.fields, ...req.fields },
            },
          });
          if (holdNextCompile) {
            holdNextCompile = false;
            return new Promise<Response>((resolve) => {
              releaseCompile = () => resolve(resp);
            });
          }
          return Promise.resolve(resp);
        }
        if (path.includes('/triggers') && method === 'POST') {
          const body = JSON.parse(bodyToString(init?.body) || '{}') as Record<string, unknown>;
          createdBodies.push(body);
          return Promise.resolve(jsonResponse({ id: 'tr-blur-save' }, 201));
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const el = document.createElement(
      'scion-github-event-automations'
    ) as ScionGithubEventAutomations;
    el.enabled = true;
    el.projectId = 'proj-blur-save';
    el.compileDebounceMs = 0;
    el.presetSchemas = prOpenedSchema;
    document.body.appendChild(el);
    await el.updateComplete;

    el.openAddDialog('github.pr_opened');
    await vi.waitFor(() => {
      const btn = el.shadowRoot!.querySelector(
        '[data-testid="save-event-automation-btn"]'
      ) as HTMLElement | null;
      expect(btn && !btn.hasAttribute('disabled')).toBe(true);
      expect(
        el.shadowRoot!.querySelector(
          'scion-github-options-combobox[data-testid="event-base-branches"]'
        )
      ).not.toBeNull();
    });

    const cb = el.shadowRoot!.querySelector(
      'scion-github-options-combobox[data-testid="event-base-branches"]'
    ) as ScionGithubOptionsCombobox;
    (
      cb.shadowRoot!.querySelector('.chip[data-value="default"] .chip-remove') as HTMLElement
    ).click();
    await vi.waitFor(() => expect(cb.values).toEqual([]));

    const actionEditor = el.shadowRoot!.querySelector('[data-testid="event-action-editor"]')!;
    await (actionEditor as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    setSlInputValue(
      actionEditor.shadowRoot!.querySelector('[data-action-template="0"]')!,
      'code-reviewer'
    );
    setSlInputValue(actionEditor.shadowRoot!.querySelector('[data-action-task="0"]')!, 'Review PR');
    await el.updateComplete;

    // Hold the blur-triggered compile in flight, then click Save immediately (single click).
    holdNextCompile = true;
    const innerInput = cb.shadowRoot!.querySelector(
      '[data-testid="combobox-input"]'
    ) as HTMLInputElement;
    innerInput.value = 'release';
    innerInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    innerInput.dispatchEvent(new CustomEvent('sl-blur', { bubbles: true, composed: true }));
    await el.updateComplete;

    const saveBtn = el.shadowRoot!.querySelector(
      '[data-testid="save-event-automation-btn"]'
    ) as HTMLElement;
    expect(saveBtn.hasAttribute('disabled')).toBe(false);
    saveBtn.click();

    // Release the in-flight compile; Save should proceed automatically without a second click.
    expect(releaseCompile).not.toBeNull();
    releaseCompile!();
    await vi.waitFor(() => expect(createdBodies).toHaveLength(1));
    const matchObj = createdBodies[0]['match'] as {
      form: { fields: { base_branches: string[] } };
    };
    expect(matchObj.form.fields.base_branches).toEqual(['release']);
  });

  it('shows Agent per PR/issue and agent mode meta only when an action is dispatch_agent, and preserves stored subject.mode when hidden', async () => {
    const patchBodies: Array<Record<string, unknown>> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        const method = init?.method || 'GET';
        if (path.includes('/trigger-presets/compile')) {
          return Promise.resolve(jsonResponse(COMPILED_GOLDENS['github.pr_opened']));
        }
        if (path.includes('/triggers/') && method === 'PATCH') {
          patchBodies.push(JSON.parse(bodyToString(init?.body) || '{}') as Record<string, unknown>);
          return Promise.resolve(jsonResponse({ id: 'tr-msg-only' }));
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const dispatchTr = makeEventTrigger('tr-dispatch', 'github.pr_opened', 'Dispatch PR', {
      actions: [{ type: 'dispatch_agent', template: 'code-reviewer', task: 'Review' }],
      subject: { mode: 'reuse', expr: "event.attributes.repo + '#pr:' + event.attributes.number" },
    });
    const messageOnlyTr = makeEventTrigger('tr-msg-only', 'github.pr_opened', 'Notify Planner', {
      actions: [{ type: 'message', agentName: 'planner', message: 'PR opened' }],
      subject: {
        mode: 'reuse',
        expr: "event.attributes.repo + '#pr:' + event.attributes.number",
      },
      lastFireAt: '2026-12-03T04:00:00Z',
    });
    const commentOnlyTr = makeEventTrigger(
      'tr-comment-only',
      'github.pr_opened',
      'Welcome Comment',
      {
        actions: [{ type: 'github.comment', body: 'Thanks!' }],
        subject: { mode: 'new', expr: "event.attributes.repo + '#pr:' + event.attributes.number" },
      }
    );

    const el = document.createElement(
      'scion-github-event-automations'
    ) as ScionGithubEventAutomations;
    el.enabled = true;
    el.projectId = 'proj-gh-1';
    el.compileDebounceMs = 0;
    el.triggers = [dispatchTr, messageOnlyTr, commentOnlyTr];
    document.body.appendChild(el);
    await el.updateComplete;

    // Card meta text checks
    const dispatchCard = el.shadowRoot!.querySelector('[data-trigger-id="tr-dispatch"]')!;
    expect(dispatchCard.querySelector('.automation-meta')?.textContent).toContain('reuse agent');

    const msgCard = el.shadowRoot!.querySelector('[data-trigger-id="tr-msg-only"]')!;
    const msgMeta = msgCard.querySelector('.automation-meta')?.textContent?.trim() ?? '';
    expect(msgMeta).not.toContain('reuse agent');
    expect(msgMeta).not.toContain('new agent');
    expect(msgMeta).toContain('fired');
    expect(msgMeta.startsWith('·')).toBe(false);

    const commentCard = el.shadowRoot!.querySelector('[data-trigger-id="tr-comment-only"]')!;
    expect(commentCard.querySelector('.automation-meta')).toBeNull();

    // Dialog live toggling on add
    el.openAddDialog('github.pr_opened');
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="event-subject-mode"]')).not.toBeNull();
    });

    const actionEditor = el.shadowRoot!.querySelector('[data-testid="event-action-editor"]')!;
    actionEditor.dispatchEvent(
      new CustomEvent('actions-changed', {
        detail: { actions: [{ type: 'message', agentId: 'a1', message: 'hi' }] },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-testid="event-subject-mode"]')).toBeNull();

    actionEditor.dispatchEvent(
      new CustomEvent('actions-changed', {
        detail: { actions: [{ type: 'github.comment', body: 'hello' }] },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-testid="event-subject-mode"]')).toBeNull();

    actionEditor.dispatchEvent(
      new CustomEvent('actions-changed', {
        detail: { actions: [{ type: 'dispatch_agent', template: 'default', task: 'run' }] },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-testid="event-subject-mode"]')).not.toBeNull();

    // Editing a message-only trigger with stored subject.mode='reuse' hides the control and
    // preserves subject.mode unchanged on save
    el.openEditDialog(messageOnlyTr);
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="event-name-input"]')).not.toBeNull();
    });
    expect(el.shadowRoot!.querySelector('[data-testid="event-subject-mode"]')).toBeNull();

    setSlInputValue(
      el.shadowRoot!.querySelector('[data-testid="event-name-input"]')!,
      'Notify Planner Renamed'
    );
    await vi.waitFor(() => {
      const btn = el.shadowRoot!.querySelector('[data-testid="save-event-automation-btn"]')!;
      expect(btn.hasAttribute('disabled')).toBe(false);
    });
    (
      el.shadowRoot!.querySelector('[data-testid="save-event-automation-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => expect(patchBodies).toHaveLength(1));
    expect(patchBodies[0]).toEqual({ name: 'Notify Planner Renamed' });
  });

  it('left-aligns the + Add button next to the event group title with flex-start and wrapping', async () => {
    const tr = makeEventTrigger('tr-align', 'github.pr_opened', 'PR Review');
    const el = document.createElement(
      'scion-github-event-automations'
    ) as ScionGithubEventAutomations;
    el.enabled = true;
    el.projectId = 'proj-gh-1';
    el.triggers = [tr];
    document.body.appendChild(el);
    await el.updateComplete;

    const header = el.shadowRoot!.querySelector('.event-group-header') as HTMLElement | null;
    expect(header).not.toBeNull();
    const children = Array.from(header!.children);
    expect(children[0]?.classList.contains('event-group-title')).toBe(true);
    expect(children[1]?.getAttribute('data-testid')).toBe('add-preset-btn');

    const style = getComputedStyle(header!);
    expect(style.display).toBe('flex');
    expect(style.justifyContent).toBe('flex-start');
    expect(style.flexWrap).toBe('wrap');
  });

  it('preserves stored subject.mode across dispatch -> message -> dispatch toggle and dispatch -> message hidden-then-save', async () => {
    const patchBodies: Array<Record<string, unknown>> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        const method = init?.method || 'GET';
        if (path.includes('/trigger-presets/compile')) {
          return Promise.resolve(jsonResponse(COMPILED_GOLDENS['github.pr_opened']));
        }
        if (path.includes('/triggers/') && method === 'PATCH') {
          patchBodies.push(JSON.parse(bodyToString(init?.body) || '{}') as Record<string, unknown>);
          return Promise.resolve(jsonResponse({ id: 'tr-dispatch-reuse' }));
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const originalAction = {
      type: 'dispatch_agent' as const,
      template: 'code-reviewer',
      task: 'Review',
    };
    const dispatchTr = makeEventTrigger('tr-dispatch-reuse', 'github.pr_opened', 'Dispatch PR', {
      actions: [originalAction],
      subject: { mode: 'reuse', expr: "event.attributes.repo + '#pr:' + event.attributes.number" },
    });

    const el = document.createElement(
      'scion-github-event-automations'
    ) as ScionGithubEventAutomations;
    el.enabled = true;
    el.projectId = 'proj-gh-1';
    el.compileDebounceMs = 0;
    el.triggers = [dispatchTr];
    document.body.appendChild(el);
    await el.updateComplete;

    // 1. Toggle dispatch -> message -> dispatch, then save: subject.mode stays 'reuse' (no subject diff)
    el.openEditDialog(dispatchTr);
    await vi.waitFor(() => {
      const radio = el.shadowRoot!.querySelector('[data-testid="event-subject-mode"]') as
        | (HTMLElement & { value: string })
        | null;
      expect(radio).not.toBeNull();
      expect(radio!.value).toBe('reuse');
    });

    const actionEditor = el.shadowRoot!.querySelector('[data-testid="event-action-editor"]')!;
    actionEditor.dispatchEvent(
      new CustomEvent('actions-changed', {
        detail: { actions: [{ type: 'message', agentName: 'planner', message: 'hi' }] },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-testid="event-subject-mode"]')).toBeNull();

    actionEditor.dispatchEvent(
      new CustomEvent('actions-changed', {
        detail: { actions: [{ ...originalAction }] },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    const restoredRadio = el.shadowRoot!.querySelector('[data-testid="event-subject-mode"]') as
      | (HTMLElement & { value: string })
      | null;
    expect(restoredRadio).not.toBeNull();
    expect(restoredRadio!.value).toBe('reuse');

    setSlInputValue(
      el.shadowRoot!.querySelector('[data-testid="event-name-input"]')!,
      'Dispatch PR Renamed'
    );
    await vi.waitFor(() => {
      expect(
        el
          .shadowRoot!.querySelector('[data-testid="save-event-automation-btn"]')!
          .hasAttribute('disabled')
      ).toBe(false);
    });
    (
      el.shadowRoot!.querySelector('[data-testid="save-event-automation-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => {
      expect(patchBodies).toHaveLength(1);
      expect(
        el
          .shadowRoot!.querySelector('[data-testid="event-automation-dialog"]')
          ?.hasAttribute('open')
      ).toBe(false);
    });
    expect(patchBodies[0]).not.toHaveProperty('subject');
    expect(patchBodies[0]).toEqual({ name: 'Dispatch PR Renamed' });

    // 2. Hidden-then-save: edit dispatch rule with mode='reuse', switch to message, save without rewriting subject
    el.openEditDialog(dispatchTr);
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="event-subject-mode"]')).not.toBeNull();
    });
    const actionEditor2 = el.shadowRoot!.querySelector('[data-testid="event-action-editor"]')!;
    const msgActions = [{ type: 'message', agentName: 'planner', message: 'Notify only' }];
    actionEditor2.dispatchEvent(
      new CustomEvent('actions-changed', {
        detail: { actions: msgActions },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-testid="event-subject-mode"]')).toBeNull();

    await vi.waitFor(() => {
      expect(
        el
          .shadowRoot!.querySelector('[data-testid="save-event-automation-btn"]')!
          .hasAttribute('disabled')
      ).toBe(false);
    });
    (
      el.shadowRoot!.querySelector('[data-testid="save-event-automation-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => expect(patchBodies).toHaveLength(2));
    expect(patchBodies[1]).not.toHaveProperty('subject');
    expect(patchBodies[1]).toEqual({ actions: msgActions });
  });
});
