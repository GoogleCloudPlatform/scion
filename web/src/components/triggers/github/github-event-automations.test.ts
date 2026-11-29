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

import type { TriggerDefinition } from '../types.js';
import { resetServerFlagStateForTests, setServerFlags } from '../../../utils/feature-flags.js';
import type { CompiledTriggerPreset, GitHubEventPresetId } from './types.js';
import type { ScionGithubEventAutomations } from './github-event-automations.js';
import type { ScionGithubAutomationTab } from './github-automation-tab.js';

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
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
  });

  afterEach(() => {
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

    // 3. github.issue_opened: github.comment action via GitHub-local comment editor
    el.openAddDialog('github.issue_opened');
    await waitSaveEnabled();

    const extras3 = el.shadowRoot!.querySelector('[data-testid="event-github-action-options"]')!;
    await (extras3 as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    (
      extras3.shadowRoot!.querySelector(
        '[data-testid="switch-to-github-comment-btn"]'
      ) as HTMLElement
    ).click();
    await el.updateComplete;
    await (extras3 as unknown as { updateComplete: Promise<boolean> }).updateComplete;

    const commentEditor = extras3.shadowRoot!.querySelector('scion-github-comment-editor')!;
    await (commentEditor as unknown as { updateComplete: Promise<boolean> }).updateComplete;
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
});
