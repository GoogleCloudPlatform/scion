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
 * M5.1 GitHub Automation tab & Commands vertical slice tests:
 * - Byte-identical /review create request parity with `scion trigger preset apply github.command --field command=review`
 * - Commands table list, add, edit (minimal PATCH diff), pause, resume, delete
 * - `reuse` toggle -> `subject.mode = "reuse"` on top of compiled preset
 * - Widening warning (fork/bot widening applies to `dispatch_agent` only, matching CLI)
 * - Flag-off renders nothing and makes zero network requests
 */

import { readFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { describe, it, expect, beforeAll, beforeEach, afterEach, vi } from 'vitest';

import type { ProjectGitHubInfo } from '../../../shared/types.js';
import type { TriggerDefinition } from '../types.js';
import { resetServerFlagStateForTests, setServerFlags } from '../../../utils/feature-flags.js';
import type { CompiledTriggerPreset } from './types.js';
import type { ScionGithubAutomationTab } from './github-automation-tab.js';

const __dirname = dirname(fileURLToPath(import.meta.url));
const PRESETS_TESTDATA_DIR = resolve(
  __dirname,
  '../../../../../pkg/hub/trigger/github/testdata/presets'
);
const COMMAND_DEFAULT_COMPILED = JSON.parse(
  readFileSync(resolve(PRESETS_TESTDATA_DIR, 'command__default.golden.json'), 'utf8')
) as CompiledTriggerPreset;
const CLI_CREATE_DISPATCH_GOLDEN = JSON.parse(
  readFileSync(
    resolve(PRESETS_TESTDATA_DIR, 'cli_create_request__command_review_dispatch.golden.json'),
    'utf8'
  )
) as Record<string, unknown>;
const CLI_CREATE_MESSAGE_GOLDEN = JSON.parse(
  readFileSync(
    resolve(PRESETS_TESTDATA_DIR, 'cli_create_request__command_review_message.golden.json'),
    'utf8'
  )
) as Record<string, unknown>;

/**
 * Normalizes a CLI `CreateTriggerRequest` golden (`action: {...}`) to the P9
 * `actions: [{...}]` shape and mirrors Hub normalization on `source.kind = "github"`
 * (`dispatch_agent` with omitted `githubToken` resolves to `"installation"`,
 * per `pkg/hub/handlers_triggers.go`).
 */
function normalizeCliCreateGoldenToActionsArray(
  cliGolden: Record<string, unknown>
): Record<string, unknown> {
  const { action, ...rest } = cliGolden;
  const normalizedAction =
    action && typeof action === 'object' ? { ...(action as Record<string, unknown>) } : action;
  const sourceKind =
    rest['source'] && typeof rest['source'] === 'object'
      ? (rest['source'] as Record<string, unknown>)['kind']
      : '';
  if (
    sourceKind === 'github' &&
    normalizedAction &&
    typeof normalizedAction === 'object' &&
    (normalizedAction as Record<string, unknown>)['type'] === 'dispatch_agent' &&
    !(normalizedAction as Record<string, unknown>)['githubToken']
  ) {
    (normalizedAction as Record<string, unknown>)['githubToken'] = 'installation';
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

function makeGitHubInfo(): ProjectGitHubInfo {
  return {
    project_id: 'proj-gh-1',
    app: {
      configured: true,
      slug: 'scion-bot',
      web_host: 'github.com',
      installation_url: 'https://github.com/apps/scion-bot/installations/new',
    },
    remote: { owner: 'Acme', repo: 'api', on_app_host: true },
    association: {
      installation_id: 4412,
      account_login: 'acme',
      basis: 'admin_binding',
      write_allowed: true,
      authorized: true,
      verified: true,
      error_code: '',
      reason: '',
    },
    status: { state: 'ok', last_checked: '2026-11-28T10:00:00Z' },
    permissions: {
      mode: 'default',
      app_grant_known: true,
      requested: { contents: 'write', pull_requests: 'write', metadata: 'read' },
      app_granted: { contents: 'write', pull_requests: 'write', metadata: 'read' },
      effective: { contents: 'write', pull_requests: 'write', metadata: 'read' },
      capped: [],
      cap_reasons: {},
    },
    can: {
      bind: true,
      unbind: true,
      check: true,
      edit_permissions: true,
      edit_extra_repos: true,
      discover: true,
    },
  };
}

function makeCommandTrigger(overrides?: Partial<TriggerDefinition>): TriggerDefinition {
  return {
    id: 'tr-review-1',
    projectId: 'proj-gh-1',
    name: 'github-review',
    source: { kind: 'github', id: '' },
    match: {
      types: [...COMMAND_DEFAULT_COMPILED.match.types],
      rules: COMMAND_DEFAULT_COMPILED.match.rules.map((r) => ({ ...r })),
      form: {
        preset: 'github.command',
        version: 1,
        fields: {
          command: 'review',
          on: 'pull_request',
          allowed_associations: ['OWNER', 'MEMBER', 'COLLABORATOR'],
          allow_bots: false,
          include_review_comments: true,
          include_forks: false,
          include_body: false,
        },
      },
    },
    actions: [
      {
        type: 'dispatch_agent',
        template: 'code-reviewer',
        task: 'Review this PR',
      },
    ],
    subject: { mode: 'new' },
    status: 'active',
    authorizationRevision: 1,
    fireCount: 3,
    errorCount: 0,
    createdAt: '2026-11-28T00:00:00Z',
    updatedAt: '2026-11-28T00:00:00Z',
    ...overrides,
  };
}

function setSlInputValue(el: Element, value: string): void {
  (el as unknown as { value: string }).value = value;
  el.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
}

function setSlRadioValue(el: Element, value: string): void {
  (el as unknown as { value: string }).value = value;
  el.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
}

function setSlCheckboxChecked(el: Element, checked: boolean): void {
  (el as unknown as { checked: boolean }).checked = checked;
  el.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
}

describe('ScionGithubAutomationTab (M5.1)', () => {
  beforeAll(async () => {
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

  it('produces a create request equivalent to CLI preset apply after hub normalization for /review (dispatch_agent and message)', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    const compileBodies: Array<Record<string, unknown>> = [];
    const createdBodies: Array<Record<string, unknown>> = [];
    const fetchMock = vi
      .fn()
      .mockImplementation((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        const method = init?.method || 'GET';
        if (path.includes('/api/v1/trigger-presets/compile') && method === 'POST') {
          compileBodies.push(
            JSON.parse(bodyToString(init?.body) || '{}') as Record<string, unknown>
          );
          return Promise.resolve(jsonResponse(COMMAND_DEFAULT_COMPILED));
        }
        if (path.includes('/api/v1/trigger-presets') && method === 'GET') {
          return Promise.resolve(
            jsonResponse([
              {
                id: 'github.command',
                source: 'github',
                version: 1,
                title: 'Slash command mention',
                description: 'Slash command',
                fields: [],
                action_kinds: ['dispatch_agent', 'message', 'github.comment'],
              },
            ])
          );
        }
        if (path.includes('/triggers') && method === 'POST') {
          createdBodies.push(
            JSON.parse(bodyToString(init?.body) || '{}') as Record<string, unknown>
          );
          return Promise.resolve(jsonResponse(makeCommandTrigger(), 201));
        }
        if (path.includes('/triggers') && method === 'GET') {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        if (path.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse({}));
      });
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-github-automation-tab') as ScionGithubAutomationTab;
    el.projectId = 'proj-gh-1';
    el.info = makeGitHubInfo();
    el.compileDebounceMs = 0;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="add-command-btn"]')).not.toBeNull();
    });

    // --- Case 1: dispatch_agent ---
    (el.shadowRoot!.querySelector('[data-testid="add-command-btn"]') as HTMLElement).click();
    await el.updateComplete;

    setSlInputValue(el.shadowRoot!.querySelector('[data-testid="command-input"]')!, 'review');

    const actionEditor = el.shadowRoot!.querySelector('[data-testid="command-action-editor"]')!;
    await (actionEditor as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    setSlInputValue(
      actionEditor.shadowRoot!.querySelector('[data-action-template="0"]')!,
      'code-reviewer'
    );
    setSlInputValue(
      actionEditor.shadowRoot!.querySelector('[data-action-task="0"]')!,
      'Review this PR'
    );

    await vi.waitFor(() => {
      const saveBtn = el.shadowRoot?.querySelector(
        '[data-testid="save-command-btn"]'
      ) as HTMLElement | null;
      expect(saveBtn).not.toBeNull();
      expect(saveBtn!.hasAttribute('disabled')).toBe(false);
    });

    (el.shadowRoot!.querySelector('[data-testid="save-command-btn"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(createdBodies.length).toBe(1);
    });

    // Assert compile request body matches github.command defaults for command=review
    expect(compileBodies[0]).toEqual({
      preset: 'github.command',
      fields: {
        command: 'review',
        on: 'pull_request',
        allowed_associations: ['OWNER', 'MEMBER', 'COLLABORATOR'],
        allow_bots: false,
        include_review_comments: true,
        include_forks: false,
        include_body: false,
      },
    });

    // Compare against the Go-generated CLI golden after normalizing scalar `action` -> `actions[]`
    expect(createdBodies[0]).toEqual(
      normalizeCliCreateGoldenToActionsArray(CLI_CREATE_DISPATCH_GOLDEN)
    );

    // --- Case 2: message ---
    (el.shadowRoot!.querySelector('[data-testid="add-command-btn"]') as HTMLElement).click();
    await el.updateComplete;

    setSlInputValue(el.shadowRoot!.querySelector('[data-testid="command-input"]')!, 'review');

    const msgActionEditor = el.shadowRoot!.querySelector('[data-testid="command-action-editor"]')!;
    await (msgActionEditor as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    setSlRadioValue(
      msgActionEditor.shadowRoot!.querySelector('[data-action-type="0"]')!,
      'message'
    );
    await (msgActionEditor as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    setSlInputValue(msgActionEditor.shadowRoot!.querySelector('[data-action-agent="0"]')!, 'lead');
    setSlInputValue(
      msgActionEditor.shadowRoot!.querySelector('[data-action-message="0"]')!,
      'Handle /review'
    );
    setSlCheckboxChecked(
      msgActionEditor.shadowRoot!.querySelector('[data-action-wake="0"]')!,
      true
    );

    await vi.waitFor(() => {
      const saveBtn = el.shadowRoot?.querySelector(
        '[data-testid="save-command-btn"]'
      ) as HTMLElement | null;
      expect(saveBtn).not.toBeNull();
      expect(saveBtn!.hasAttribute('disabled')).toBe(false);
    });

    (el.shadowRoot!.querySelector('[data-testid="save-command-btn"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(createdBodies.length).toBe(2);
    });

    expect(createdBodies[1]).toEqual(
      normalizeCliCreateGoldenToActionsArray(CLI_CREATE_MESSAGE_GOLDEN)
    );
  });

  it('lists only github.command triggers and supports pause, resume, edit diff, and delete', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    let triggers: TriggerDefinition[] = [
      makeCommandTrigger({ id: 'tr-1', name: 'github-review', status: 'active' }),
      makeCommandTrigger({
        id: 'tr-2',
        name: 'github-plan',
        status: 'paused',
        subject: { mode: 'reuse' },
        match: {
          types: ['github.issue_comment.created'],
          rules: [{ dialect: 'cel', expr: "event.attributes.command == 'plan'" }],
          form: {
            preset: 'github.command',
            version: 1,
            fields: {
              command: 'plan',
              on: 'issue',
              allowed_associations: ['OWNER', 'MEMBER', 'COLLABORATOR'],
              allow_bots: false,
              include_review_comments: false,
              include_forks: false,
              include_body: false,
            },
          },
        },
        actions: [{ type: 'message', agentName: 'planner', message: 'Handle /plan', wake: true }],
      }),
      // Non-command GitHub trigger (must not appear in Commands table)
      {
        id: 'tr-other',
        projectId: 'proj-gh-1',
        name: 'pr-opened-rule',
        source: { kind: 'github', id: '' },
        match: {
          types: ['github.pull_request.opened'],
          rules: [],
          form: { preset: 'github.pr_opened', version: 1, fields: {} },
        },
        actions: [{ type: 'dispatch_agent', template: 'reviewer' }],
        subject: { mode: 'new' },
        status: 'active',
        authorizationRevision: 1,
        fireCount: 0,
        errorCount: 0,
        createdAt: '2026-11-28T00:00:00Z',
        updatedAt: '2026-11-28T00:00:00Z',
      },
    ];

    const calls: Array<{ method: string; path: string; body?: string }> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        const method = init?.method || 'GET';
        calls.push({ method, path, body: init?.body ? bodyToString(init.body) : undefined });

        if (path.includes('/trigger-presets/compile') && method === 'POST') {
          return Promise.resolve(jsonResponse(COMMAND_DEFAULT_COMPILED));
        }
        if (path.includes('/trigger-presets') && method === 'GET') {
          return Promise.resolve(jsonResponse([]));
        }
        if (path.endsWith('/triggers/tr-1/pause') && method === 'POST') {
          triggers = triggers.map((t) => (t.id === 'tr-1' ? { ...t, status: 'paused' } : t));
          return Promise.resolve(jsonResponse(triggers[0]));
        }
        if (path.endsWith('/triggers/tr-1/resume') && method === 'POST') {
          triggers = triggers.map((t) => (t.id === 'tr-1' ? { ...t, status: 'active' } : t));
          return Promise.resolve(jsonResponse(triggers[0]));
        }
        if (path.endsWith('/triggers/tr-1') && method === 'PATCH') {
          const patch = JSON.parse(bodyToString(init?.body) || '{}') as Record<string, unknown>;
          const nextName = typeof patch['name'] === 'string' ? patch['name'] : undefined;
          triggers = triggers.map((t) =>
            t.id === 'tr-1' ? { ...t, name: nextName ?? t.name } : t
          );
          return Promise.resolve(jsonResponse(triggers[0]));
        }
        if (path.endsWith('/triggers/tr-2') && method === 'DELETE') {
          triggers = triggers.filter((t) => t.id !== 'tr-2');
          return Promise.resolve(new Response(null, { status: 204 }));
        }
        if (path.includes('/triggers') && method === 'GET') {
          return Promise.resolve(jsonResponse({ triggers, totalCount: triggers.length }));
        }
        if (path.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const el = document.createElement('scion-github-automation-tab') as ScionGithubAutomationTab;
    el.projectId = 'proj-gh-1';
    el.info = makeGitHubInfo();
    el.compileDebounceMs = 0;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-testid="command-row"]').length).toBe(2);
    });

    const rows = el.shadowRoot!.querySelectorAll('[data-testid="command-row"]');
    expect(rows[0].textContent).toContain('/review');
    expect(rows[0].textContent).toContain('Start agent from code-reviewer');
    expect(rows[0].textContent).toContain('new each time');
    expect(rows[1].textContent).toContain('/plan');
    expect(rows[1].textContent).toContain('Message planner');
    expect(rows[1].textContent).not.toContain('reuse one');
    expect(rows[1].textContent).not.toContain('new each time');
    expect(rows[1].querySelectorAll('td')[4]?.textContent?.trim()).toBe('—');

    // Pause tr-1
    (rows[0].querySelector('[data-testid="toggle-command-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(
        calls.some((c) => c.method === 'POST' && c.path.endsWith('/triggers/tr-1/pause'))
      ).toBe(true);
      const firstRow = el.shadowRoot!.querySelectorAll('[data-testid="command-row"]')[0];
      expect(firstRow?.textContent).toContain('Resume');
    });

    // Resume tr-1
    const pausedRow = el.shadowRoot!.querySelectorAll('[data-testid="command-row"]')[0];
    (pausedRow.querySelector('[data-testid="toggle-command-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(
        calls.some((c) => c.method === 'POST' && c.path.endsWith('/triggers/tr-1/resume'))
      ).toBe(true);
      const firstRow = el.shadowRoot!.querySelectorAll('[data-testid="command-row"]')[0];
      expect(firstRow?.textContent).toContain('Pause');
    });

    // Edit tr-1: change only the trigger name -> PATCH sends only { name }
    await el.updateComplete;
    const activeRow = el.shadowRoot!.querySelectorAll('[data-testid="command-row"]')[0];
    (activeRow.querySelector('[data-testid="edit-command-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      const saveBtn = el.shadowRoot?.querySelector(
        '[data-testid="save-command-btn"]'
      ) as HTMLElement | null;
      expect(saveBtn?.hasAttribute('disabled')).toBe(false);
    });

    const nameInput = el.shadowRoot!.querySelector('[data-testid="command-name-input"]')!;
    setSlInputValue(nameInput, 'github-review-renamed');
    await el.updateComplete;

    (el.shadowRoot!.querySelector('[data-testid="save-command-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(calls.some((c) => c.method === 'PATCH' && c.path.endsWith('/triggers/tr-1'))).toBe(
        true
      );
    });
    const patchCall = calls.find((c) => c.method === 'PATCH' && c.path.endsWith('/triggers/tr-1'))!;
    expect(JSON.parse(patchCall.body!)).toEqual({ name: 'github-review-renamed' });

    // Delete tr-2
    await el.updateComplete;
    const planRow = el.shadowRoot!.querySelectorAll('[data-testid="command-row"]')[1];
    (planRow.querySelector('[data-testid="delete-command-btn"]') as HTMLElement).click();
    await el.updateComplete;
    (
      el.shadowRoot!.querySelector('[data-testid="confirm-delete-command-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => {
      expect(calls.some((c) => c.method === 'DELETE' && c.path.endsWith('/triggers/tr-2'))).toBe(
        true
      );
    });
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-testid="command-row"]').length).toBe(1);
    });
  });

  it('sets subject.mode = "reuse" when the "Reuse one" toggle is selected', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    let postedBody: Record<string, unknown> | null = null;
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        const method = init?.method || 'GET';
        if (path.includes('/trigger-presets/compile') && method === 'POST') {
          return Promise.resolve(jsonResponse(COMMAND_DEFAULT_COMPILED));
        }
        if (path.includes('/triggers') && method === 'POST') {
          postedBody = JSON.parse(bodyToString(init?.body) || '{}') as Record<string, unknown>;
          return Promise.resolve(
            jsonResponse(makeCommandTrigger({ subject: { mode: 'reuse' } }), 201)
          );
        }
        if (path.includes('/triggers') && method === 'GET') {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        return Promise.resolve(jsonResponse([]));
      })
    );

    const el = document.createElement('scion-github-automation-tab') as ScionGithubAutomationTab;
    el.projectId = 'proj-gh-1';
    el.info = makeGitHubInfo();
    el.compileDebounceMs = 0;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="add-command-btn"]')).not.toBeNull();
    });

    (el.shadowRoot!.querySelector('[data-testid="add-command-btn"]') as HTMLElement).click();
    await el.updateComplete;

    setSlInputValue(el.shadowRoot!.querySelector('[data-testid="command-input"]')!, 'fix');
    setSlRadioValue(el.shadowRoot!.querySelector('[data-testid="command-subject-mode"]')!, 'reuse');

    await vi.waitFor(() => {
      const saveBtn = el.shadowRoot?.querySelector(
        '[data-testid="save-command-btn"]'
      ) as HTMLElement | null;
      expect(saveBtn?.hasAttribute('disabled')).toBe(false);
    });

    (el.shadowRoot!.querySelector('[data-testid="save-command-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(postedBody).not.toBeNull();
    });

    expect(postedBody!['subject']).toEqual({ mode: 'reuse' });
  });

  it('shows fork/bot widening warning for dispatch_agent only (matching CLI)', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.includes('/trigger-presets/compile')) {
          return Promise.resolve(jsonResponse(COMMAND_DEFAULT_COMPILED));
        }
        if (path.includes('/triggers')) {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        return Promise.resolve(jsonResponse([]));
      })
    );

    const el = document.createElement('scion-github-automation-tab') as ScionGithubAutomationTab;
    el.projectId = 'proj-gh-1';
    el.info = makeGitHubInfo();
    el.compileDebounceMs = 0;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="add-command-btn"]')).not.toBeNull();
    });

    (el.shadowRoot!.querySelector('[data-testid="add-command-btn"]') as HTMLElement).click();
    await el.updateComplete;

    // Default action is dispatch_agent; enabling include_forks triggers widening warning
    expect(el.shadowRoot!.querySelector('[data-testid="widening-warning"]')).toBeNull();
    setSlCheckboxChecked(
      el.shadowRoot!.querySelector('[data-testid="command-include-forks"]')!,
      true
    );
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-testid="widening-warning"]')).not.toBeNull();

    // Switching action to message clears fork/bot widening warning
    const actionEditor = el.shadowRoot!.querySelector('[data-testid="command-action-editor"]')!;
    actionEditor.dispatchEvent(
      new CustomEvent('actions-changed', {
        detail: { actions: [{ type: 'message', agentName: 'lead', message: 'hi' }] },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-testid="widening-warning"]')).toBeNull();
  });

  it('renders nothing and makes zero requests when hub.github_triggers is off', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': false });
    const fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-github-automation-tab') as ScionGithubAutomationTab;
    el.projectId = 'proj-gh-1';
    el.info = makeGitHubInfo();
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-testid="github-commands-section"]')).toBeNull();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it('ignores stale compile responses when inputs change during an in-flight compile (add and edit paths)', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    const pendingCompiles: Array<{
      fields: Record<string, unknown>;
      resolve: (res: Response) => void;
    }> = [];
    const postedBodies: Array<Record<string, unknown>> = [];
    const patchedBodies: Array<Record<string, unknown>> = [];

    const existingWithNone = makeCommandTrigger({
      id: 'tr-wide',
      name: 'github-review',
      match: {
        types: [...COMMAND_DEFAULT_COMPILED.match.types],
        rules: COMMAND_DEFAULT_COMPILED.match.rules.map((r) => ({ ...r })),
        form: {
          preset: 'github.command',
          version: 1,
          fields: {
            command: 'review',
            on: 'pull_request',
            allowed_associations: ['OWNER', 'MEMBER', 'COLLABORATOR', 'NONE'],
            allow_bots: false,
            include_review_comments: true,
            include_forks: false,
            include_body: false,
          },
        },
      },
    });

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        const method = init?.method || 'GET';
        if (path.includes('/trigger-presets/compile') && method === 'POST') {
          const reqBody = JSON.parse(bodyToString(init?.body) || '{}') as {
            fields?: Record<string, unknown>;
          };
          return new Promise<Response>((resolve) => {
            pendingCompiles.push({ fields: reqBody.fields ?? {}, resolve });
          });
        }
        if (path.includes('/triggers/tr-wide') && method === 'PATCH') {
          patchedBodies.push(
            JSON.parse(bodyToString(init?.body) || '{}') as Record<string, unknown>
          );
          return Promise.resolve(jsonResponse(existingWithNone));
        }
        if (path.includes('/triggers') && method === 'POST') {
          postedBodies.push(
            JSON.parse(bodyToString(init?.body) || '{}') as Record<string, unknown>
          );
          return Promise.resolve(jsonResponse(existingWithNone, 201));
        }
        if (path.includes('/triggers') && method === 'GET') {
          return Promise.resolve(jsonResponse({ triggers: [existingWithNone], totalCount: 1 }));
        }
        return Promise.resolve(jsonResponse([]));
      })
    );

    const el = document.createElement('scion-github-automation-tab') as ScionGithubAutomationTab;
    el.projectId = 'proj-gh-1';
    el.info = makeGitHubInfo();
    el.compileDebounceMs = 30;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="add-command-btn"]')).not.toBeNull();
    });

    // --- Add path race: type "review", wait for compile #1 in-flight, change to "deploy" ---
    (el.shadowRoot!.querySelector('[data-testid="add-command-btn"]') as HTMLElement).click();
    await el.updateComplete;

    setSlInputValue(el.shadowRoot!.querySelector('[data-testid="command-input"]')!, 'review');
    await vi.waitFor(() => {
      expect(pendingCompiles.length).toBe(1);
    });

    // Change command to "deploy" while compile #1 is still in flight
    setSlInputValue(el.shadowRoot!.querySelector('[data-testid="command-input"]')!, 'deploy');
    await el.updateComplete;

    // Resolve stale compile #1 ("review") during the debounce window
    pendingCompiles[0].resolve(jsonResponse(COMMAND_DEFAULT_COMPILED));
    await Promise.resolve();
    await el.updateComplete;

    // Save MUST remain disabled because compile #1 is stale
    const saveBtnAdd = el.shadowRoot!.querySelector('[data-testid="save-command-btn"]')!;
    expect(saveBtnAdd.hasAttribute('disabled')).toBe(true);

    // Wait for compile #2 ("deploy") to fire and resolve it
    await vi.waitFor(() => {
      expect(pendingCompiles.length).toBe(2);
    });
    expect(pendingCompiles[1].fields['command']).toBe('deploy');
    const deployCompiled: CompiledTriggerPreset = {
      ...COMMAND_DEFAULT_COMPILED,
      match: {
        ...COMMAND_DEFAULT_COMPILED.match,
        rules: [{ dialect: 'cel', expr: "event.attributes.command == 'deploy'" }],
      },
      form: {
        ...COMMAND_DEFAULT_COMPILED.form,
        fields: { ...COMMAND_DEFAULT_COMPILED.form.fields, command: 'deploy' },
      },
    };
    pendingCompiles[1].resolve(jsonResponse(deployCompiled));

    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="save-command-btn"]')!.hasAttribute('disabled')
      ).toBe(false);
    });
    (el.shadowRoot!.querySelector('[data-testid="save-command-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(postedBodies.length).toBe(1);
      expect(
        el.shadowRoot!.querySelector('[data-testid="command-dialog"]')!.hasAttribute('open')
      ).toBe(false);
    });
    expect(postedBodies[0]['name']).toBe('github-deploy');
    expect(
      (postedBodies[0]['match'] as { form: { fields: { command: string } } }).form.fields.command
    ).toBe('deploy');

    // --- Edit/PATCH path race: uncheck NONE (compile #3), then toggle include_body while #3 is pending ---
    const editBtn = el.shadowRoot!.querySelector('[data-testid="edit-command-btn"]') as HTMLElement;
    editBtn.click();
    await el.updateComplete;

    // Uncheck NONE to trigger compile #3
    const noneCb = el.shadowRoot!.querySelector('[data-assoc="NONE"]')!;
    setSlCheckboxChecked(noneCb, false);
    await vi.waitFor(() => {
      expect(pendingCompiles.length).toBe(3);
    });

    // Toggle include_body while compile #3 is still in flight
    setSlCheckboxChecked(
      el.shadowRoot!.querySelector('[data-testid="command-include-body"]')!,
      true
    );
    await el.updateComplete;

    // Resolve stale compile #3 (which has include_body: false)
    pendingCompiles[2].resolve(jsonResponse(COMMAND_DEFAULT_COMPILED));
    await Promise.resolve();
    await el.updateComplete;

    // Save MUST remain disabled until compile #4 (with include_body: true) returns
    expect(
      el.shadowRoot!.querySelector('[data-testid="save-command-btn"]')!.hasAttribute('disabled')
    ).toBe(true);

    await vi.waitFor(() => {
      expect(pendingCompiles.length).toBe(4);
    });
    expect(pendingCompiles[3].fields['allowed_associations']).toEqual([
      'OWNER',
      'MEMBER',
      'COLLABORATOR',
    ]);
    expect(pendingCompiles[3].fields['include_body']).toBe(true);
    const narrowedWithBody: CompiledTriggerPreset = {
      ...COMMAND_DEFAULT_COMPILED,
      form: {
        ...COMMAND_DEFAULT_COMPILED.form,
        fields: {
          ...COMMAND_DEFAULT_COMPILED.form.fields,
          include_body: true,
        },
      },
    };
    pendingCompiles[3].resolve(jsonResponse(narrowedWithBody));

    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="save-command-btn"]')!.hasAttribute('disabled')
      ).toBe(false);
    });
    (el.shadowRoot!.querySelector('[data-testid="save-command-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(patchedBodies.length).toBe(1);
    });
    const patchedFields = (
      patchedBodies[0]['match'] as {
        form: { fields: { allowed_associations: string[]; include_body: boolean } };
      }
    ).form.fields;
    expect(patchedFields.allowed_associations).toEqual(['OWNER', 'MEMBER', 'COLLABORATOR']);
    expect(patchedFields.include_body).toBe(true);
  });

  it('closes without PATCH on a no-op edit and omits unchanged actions on a field-only edit', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    const existing = makeCommandTrigger({ id: 'tr-diff', name: 'github-review' });
    const patchCalls: Array<Record<string, unknown>> = [];

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        const method = init?.method || 'GET';
        if (path.includes('/trigger-presets/compile') && method === 'POST') {
          const reqBody = JSON.parse(bodyToString(init?.body) || '{}') as {
            fields?: Record<string, unknown>;
          };
          const includeBody = Boolean(reqBody.fields?.['include_body']);
          return Promise.resolve(
            jsonResponse({
              ...COMMAND_DEFAULT_COMPILED,
              form: {
                ...COMMAND_DEFAULT_COMPILED.form,
                fields: {
                  ...COMMAND_DEFAULT_COMPILED.form.fields,
                  include_body: includeBody,
                },
              },
            })
          );
        }
        if (path.endsWith('/triggers/tr-diff') && method === 'PATCH') {
          patchCalls.push(JSON.parse(bodyToString(init?.body) || '{}') as Record<string, unknown>);
          return Promise.resolve(jsonResponse(existing));
        }
        if (path.includes('/triggers') && method === 'GET') {
          return Promise.resolve(jsonResponse({ triggers: [existing], totalCount: 1 }));
        }
        return Promise.resolve(jsonResponse([]));
      })
    );

    const el = document.createElement('scion-github-automation-tab') as ScionGithubAutomationTab;
    el.projectId = 'proj-gh-1';
    el.info = makeGitHubInfo();
    el.compileDebounceMs = 0;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="edit-command-btn"]')).not.toBeNull();
    });

    // 1. No-op edit: open dialog, wait for compile, click Save -> dialog closes with 0 PATCHes
    (el.shadowRoot!.querySelector('[data-testid="edit-command-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="save-command-btn"]')!.hasAttribute('disabled')
      ).toBe(false);
    });
    (el.shadowRoot!.querySelector('[data-testid="save-command-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="command-dialog"]')!.hasAttribute('open')
      ).toBe(false);
    });
    expect(patchCalls.length).toBe(0);

    // 2. Field-only edit: toggle include_body -> PATCH sends match and omits unchanged actions
    (el.shadowRoot!.querySelector('[data-testid="edit-command-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="save-command-btn"]')!.hasAttribute('disabled')
      ).toBe(false);
    });
    setSlCheckboxChecked(
      el.shadowRoot!.querySelector('[data-testid="command-include-body"]')!,
      true
    );
    await el.updateComplete;
    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="save-command-btn"]')!.hasAttribute('disabled')
      ).toBe(false);
    });
    (el.shadowRoot!.querySelector('[data-testid="save-command-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(patchCalls.length).toBe(1);
    });
    expect(patchCalls[0]['match']).toBeDefined();
    expect(patchCalls[0]['actions']).toBeUndefined();
    expect(patchCalls[0]['name']).toBeUndefined();
  });

  it('paginates project agents across multiple pages for message-action targets (R1)', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    let postedBody: Record<string, unknown> | null = null;
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request, init?: RequestInit) => {
        const path =
          typeof url === 'string' ? url : url instanceof URL ? url.pathname + url.search : url.url;
        const method = init?.method || 'GET';
        if (path.includes('/agents')) {
          if (path.includes('cursor=page-2')) {
            return Promise.resolve(
              jsonResponse({
                agents: [{ id: 'ag-101', name: 'page-two-reviewer', status: 'running' }],
              })
            );
          }
          return Promise.resolve(
            jsonResponse({
              agents: [{ id: 'ag-1', name: 'page-one-agent', status: 'running' }],
              nextCursor: 'page-2',
            })
          );
        }
        if (path.includes('/trigger-presets/compile') && method === 'POST') {
          return Promise.resolve(jsonResponse(COMMAND_DEFAULT_COMPILED));
        }
        if (path.includes('/triggers') && method === 'POST') {
          postedBody = JSON.parse(bodyToString(init?.body) || '{}') as Record<string, unknown>;
          return Promise.resolve(jsonResponse(makeCommandTrigger(), 201));
        }
        if (path.includes('/triggers') && method === 'GET') {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        return Promise.resolve(jsonResponse([]));
      })
    );

    const el = document.createElement('scion-github-automation-tab') as ScionGithubAutomationTab;
    el.projectId = 'proj-gh-1';
    el.info = makeGitHubInfo();
    el.compileDebounceMs = 0;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="add-command-btn"]')).not.toBeNull();
    });

    (el.shadowRoot!.querySelector('[data-testid="add-command-btn"]') as HTMLElement).click();
    await el.updateComplete;

    setSlInputValue(el.shadowRoot!.querySelector('[data-testid="command-input"]')!, 'review');

    const actionEditor = el.shadowRoot!.querySelector('[data-testid="command-action-editor"]')!;
    await (actionEditor as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    setSlRadioValue(actionEditor.shadowRoot!.querySelector('[data-action-type="0"]')!, 'message');
    await (actionEditor as unknown as { updateComplete: Promise<boolean> }).updateComplete;

    const agentSelect = actionEditor.shadowRoot!.querySelector('[data-action-agent="0"]')!;
    const options = Array.from(agentSelect.querySelectorAll('sl-option')).map((o) => ({
      value: o.getAttribute('value'),
      label: o.textContent?.trim(),
    }));
    expect(options).toContainEqual({ value: 'ag-101', label: 'page-two-reviewer' });

    setSlRadioValue(agentSelect, 'ag-101');
    setSlInputValue(
      actionEditor.shadowRoot!.querySelector('[data-action-message="0"]')!,
      'Handle /review'
    );

    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="save-command-btn"]')!.hasAttribute('disabled')
      ).toBe(false);
    });
    (el.shadowRoot!.querySelector('[data-testid="save-command-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(postedBody).not.toBeNull();
    });
    expect(postedBody!['actions']).toEqual([
      {
        type: 'message',
        agentId: 'ag-101',
        agentName: 'page-two-reviewer',
        message: 'Handle /review',
      },
    ]);
  });

  it('loads triggers, preset schema, and agents exactly once on initial mount', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    const counts: Record<string, number> = { triggers: 0, presets: 0, agents: 0 };
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.includes('/trigger-presets')) {
          counts['presets']++;
          return Promise.resolve(jsonResponse([]));
        }
        if (path.includes('/triggers')) {
          counts['triggers']++;
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        if (path.includes('/agents')) {
          counts['agents']++;
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const el = document.createElement('scion-github-automation-tab') as ScionGithubAutomationTab;
    el.projectId = 'proj-gh-1';
    el.info = makeGitHubInfo();
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="commands-empty-state"]')).not.toBeNull();
    });
    await el.updateComplete;

    expect(counts).toEqual({ triggers: 1, presets: 1, agents: 1 });
  });

  it('discards a stale compile error whose body resolves after a newer compile succeeds', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    let markEnteredErrorBranch!: () => void;
    const enteredErrorBranch = new Promise<void>((resolve) => {
      markEnteredErrorBranch = resolve;
    });
    let releaseStaleErrorBody!: () => void;
    const staleBodyGate = new Promise<void>((resolve) => {
      releaseStaleErrorBody = resolve;
    });
    let markStaleErrorFinished!: () => void;
    const staleErrorFinished = new Promise<void>((resolve) => {
      markStaleErrorFinished = resolve;
    });
    let compileCallCount = 0;

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        const method = init?.method || 'GET';
        if (path.includes('/trigger-presets/compile') && method === 'POST') {
          compileCallCount++;
          if (compileCallCount === 1) {
            // Real 400 Response whose cloned body read pauses inside the !res.ok branch
            // until after compile #2 has succeeded, exercising the post-await seq guard.
            const realErrorRes = jsonResponse(
              {
                error: {
                  message: 'invalid command',
                  details: { fields: [{ field: 'command', message: 'invalid syntax' }] },
                },
              },
              400
            );
            const origClone = realErrorRes.clone.bind(realErrorRes);
            realErrorRes.clone = () => {
              const cloned = origClone();
              const origJson = cloned.json.bind(cloned);
              cloned.json = async () => {
                markEnteredErrorBranch();
                await staleBodyGate;
                return origJson();
              };
              return cloned;
            };
            const origText = realErrorRes.text.bind(realErrorRes);
            realErrorRes.text = async () => {
              const txt = await origText();
              queueMicrotask(() => markStaleErrorFinished());
              return txt;
            };
            const origJsonMain = realErrorRes.json.bind(realErrorRes);
            realErrorRes.json = async () => {
              const data = await origJsonMain();
              queueMicrotask(() => markStaleErrorFinished());
              return data;
            };
            return Promise.resolve(realErrorRes);
          }
          return Promise.resolve(jsonResponse(COMMAND_DEFAULT_COMPILED));
        }
        if (path.includes('/triggers') && method === 'GET') {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        return Promise.resolve(jsonResponse([]));
      })
    );

    const el = document.createElement('scion-github-automation-tab') as ScionGithubAutomationTab;
    el.projectId = 'proj-gh-1';
    el.info = makeGitHubInfo();
    el.compileDebounceMs = 0;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="add-command-btn"]')).not.toBeNull();
    });

    (el.shadowRoot!.querySelector('[data-testid="add-command-btn"]') as HTMLElement).click();
    await el.updateComplete;

    // Trigger compile #1 and wait until it has passed the pre-await seq check and entered !res.ok
    setSlInputValue(el.shadowRoot!.querySelector('[data-testid="command-input"]')!, 'bad!');
    await enteredErrorBranch;

    // Trigger compile #2 (succeeds immediately and enables Save)
    setSlInputValue(el.shadowRoot!.querySelector('[data-testid="command-input"]')!, 'review');
    await vi.waitFor(() => {
      expect(compileCallCount).toBe(2);
      expect(
        el.shadowRoot!.querySelector('[data-testid="save-command-btn"]')!.hasAttribute('disabled')
      ).toBe(false);
    });

    // Now release compile #1's suspended 400 body read and wait for runCompile to settle
    releaseStaleErrorBody();
    await staleErrorFinished;
    await new Promise((resolve) => setTimeout(resolve, 0));
    await el.updateComplete;

    // Stale 400 error MUST NOT overwrite compiled state, show error alerts, or disable Save
    expect(el.shadowRoot!.querySelector('[data-testid="compile-error"]')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-testid="command-field-error"]')).toBeNull();
    expect(
      el.shadowRoot!.querySelector('[data-testid="save-command-btn"]')!.hasAttribute('disabled')
    ).toBe(false);
  });

  it('preserves unknown or future fields in stored match.form on a rename-only edit (N2)', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    const existingWithUnknownFormFields = makeCommandTrigger({
      id: 'tr-future-form',
      name: 'github-review',
      match: {
        types: [...COMMAND_DEFAULT_COMPILED.match.types],
        rules: COMMAND_DEFAULT_COMPILED.match.rules.map((r) => ({ ...r })),
        form: {
          preset: 'github.command',
          version: 1,
          extra_meta: { origin: 'future-v1.1' },
          fields: {
            command: 'review',
            on: 'pull_request',
            allowed_associations: ['OWNER', 'MEMBER', 'COLLABORATOR'],
            allow_bots: false,
            include_review_comments: true,
            include_forks: false,
            include_body: false,
            future_option: 'preserve-me',
          },
        },
      },
    });
    const patchCalls: Array<Record<string, unknown>> = [];

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        const method = init?.method || 'GET';
        if (path.endsWith('/triggers/tr-future-form') && method === 'PATCH') {
          patchCalls.push(JSON.parse(bodyToString(init?.body) || '{}') as Record<string, unknown>);
          return Promise.resolve(jsonResponse(existingWithUnknownFormFields));
        }
        if (path.includes('/triggers') && method === 'GET') {
          return Promise.resolve(
            jsonResponse({ triggers: [existingWithUnknownFormFields], totalCount: 1 })
          );
        }
        return Promise.resolve(jsonResponse([]));
      })
    );

    const el = document.createElement('scion-github-automation-tab') as ScionGithubAutomationTab;
    el.projectId = 'proj-gh-1';
    el.info = makeGitHubInfo();
    el.compileDebounceMs = 0;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="edit-command-btn"]')).not.toBeNull();
    });

    (el.shadowRoot!.querySelector('[data-testid="edit-command-btn"]') as HTMLElement).click();
    await el.updateComplete;

    setSlInputValue(
      el.shadowRoot!.querySelector('[data-testid="command-name-input"]')!,
      'github-review-renamed'
    );
    await el.updateComplete;
    (el.shadowRoot!.querySelector('[data-testid="save-command-btn"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(patchCalls.length).toBe(1);
    });
    expect(patchCalls[0]).toEqual({ name: 'github-review-renamed' });
    expect(patchCalls[0]['match']).toBeUndefined();
  });

  it('does not silently migrate a drifted preset on rename, and recompiles when Recompile is clicked', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    let existing = makeCommandTrigger({ id: 'tr-v1', name: 'github-review' });
    const patchCalls: Array<Record<string, unknown>> = [];
    let compileCalls = 0;

    const compiledV2: CompiledTriggerPreset = {
      ...COMMAND_DEFAULT_COMPILED,
      match: {
        ...COMMAND_DEFAULT_COMPILED.match,
        rules: [{ dialect: 'cel', expr: "event.attributes.command == 'review' && true" }],
      },
      form: {
        ...COMMAND_DEFAULT_COMPILED.form,
        version: 2,
      },
    };

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        const method = init?.method || 'GET';
        if (path.includes('/trigger-presets/compile') && method === 'POST') {
          compileCalls++;
          return Promise.resolve(jsonResponse(compiledV2));
        }
        if (path.includes('/trigger-presets') && method === 'GET') {
          return Promise.resolve(
            jsonResponse([
              {
                id: 'github.command',
                source: 'github',
                version: 2,
                title: 'Slash command mention',
                description: 'Slash command',
                fields: [],
                action_kinds: ['dispatch_agent', 'message'],
              },
            ])
          );
        }
        if (path.endsWith('/triggers/tr-v1') && method === 'PATCH') {
          const patch = JSON.parse(bodyToString(init?.body) || '{}') as Record<string, unknown>;
          patchCalls.push(patch);
          if (typeof patch['name'] === 'string') {
            existing = { ...existing, name: patch['name'] };
          }
          return Promise.resolve(jsonResponse(existing));
        }
        if (path.includes('/triggers') && method === 'GET') {
          return Promise.resolve(jsonResponse({ triggers: [existing], totalCount: 1 }));
        }
        return Promise.resolve(jsonResponse([]));
      })
    );

    const el = document.createElement('scion-github-automation-tab') as ScionGithubAutomationTab;
    el.projectId = 'proj-gh-1';
    el.info = makeGitHubInfo();
    el.compileDebounceMs = 0;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="preset-version-drift"]')).not.toBeNull();
    });

    // 1. Open Edit on v1 rule (schema is v2): no compile runs yet, drift alert is visible, rename-only omits match
    (el.shadowRoot!.querySelector('[data-testid="edit-command-btn"]') as HTMLElement).click();
    await el.updateComplete;

    expect(compileCalls).toBe(0);
    expect(
      el.shadowRoot!.querySelector('[data-testid="preset-version-drift-alert"]')
    ).not.toBeNull();

    setSlInputValue(
      el.shadowRoot!.querySelector('[data-testid="command-name-input"]')!,
      'github-review-v1'
    );
    await el.updateComplete;
    (el.shadowRoot!.querySelector('[data-testid="save-command-btn"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(patchCalls.length).toBe(1);
      expect(
        el.shadowRoot!.querySelector('[data-testid="command-dialog"]')!.hasAttribute('open')
      ).toBe(false);
    });
    expect(patchCalls[0]).toEqual({ name: 'github-review-v1' });
    expect(patchCalls[0]['match']).toBeUndefined();

    // 2. Re-open Edit and click Recompile -> calls /compile, updates to v2, hides drift alert, Save sends v2 match
    (el.shadowRoot!.querySelector('[data-testid="edit-command-btn"]') as HTMLElement).click();
    await el.updateComplete;

    (el.shadowRoot!.querySelector('[data-testid="recompile-preset-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(compileCalls).toBe(1);
      expect(el.shadowRoot!.querySelector('[data-testid="preset-version-drift-alert"]')).toBeNull();
    });

    (el.shadowRoot!.querySelector('[data-testid="save-command-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(patchCalls.length).toBe(2);
    });
    expect((patchCalls[1]['match'] as { form: { version: number } }).form.version).toBe(2);
  });

  it('loads trigger-sources/github, renders unmatched settings and partitions CEL-only advanced rules (M5.3b)', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    const commandTr = makeCommandTrigger();
    const celTr: TriggerDefinition = {
      id: 'tr-cel-1',
      projectId: 'proj-gh-1',
      name: 'nightly-release-label-check',
      source: { kind: 'github', id: '' },
      match: {
        types: ['github.pull_request.labeled'],
        rules: [{ dialect: 'cel', expr: 'event.attributes["label"] == "release"' }],
      },
      actions: [{ type: 'message', agentName: 'release-bot', text: 'Check label' }],
      subject: { mode: 'new' },
      status: 'active',
      createdAt: '2026-11-28T00:00:00Z',
      updatedAt: '2026-11-28T00:00:00Z',
    };

    const settingsPayload = {
      unmatched_command_reply: true,
      unmatched_command_text: 'Use /review',
      readiness: { ready: true },
      routing: {
        primary_project: { id: 'proj-gh-1', name: 'api' },
        is_primary: true,
        other_projects: [],
        status: 'ok',
      },
      _capabilities: { actions: ['configure'] },
    };

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.endsWith('/trigger-sources/github')) {
          return Promise.resolve(jsonResponse(settingsPayload));
        }
        if (path.includes('/trigger-presets')) {
          return Promise.resolve(jsonResponse([]));
        }
        if (path.includes('/triggers')) {
          return Promise.resolve(jsonResponse({ triggers: [commandTr, celTr], totalCount: 2 }));
        }
        if (path.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const el = document.createElement('scion-github-automation-tab') as ScionGithubAutomationTab;
    el.projectId = 'proj-gh-1';
    el.info = makeGitHubInfo();
    const settingsEvents: unknown[] = [];
    el.addEventListener('github-trigger-settings-changed', (e) => {
      settingsEvents.push((e as CustomEvent).detail);
    });
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-testid="command-row"]').length).toBe(1);
      expect(settingsEvents.length).toBe(1);
    });
    await el.updateComplete;

    // Unmatched settings child receives loaded settings
    const unmatchedEl = el.shadowRoot!.querySelector(
      'scion-github-unmatched-settings'
    ) as HTMLElement & { settings?: unknown; updateComplete: Promise<boolean> };
    expect(unmatchedEl).not.toBeNull();
    await unmatchedEl.updateComplete;
    expect(unmatchedEl.settings).toEqual(settingsPayload);

    // Advanced rules child receives only the CEL-only GitHub rule (not the command preset rule)
    const advEl = el.shadowRoot!.querySelector('scion-github-advanced-rules') as HTMLElement & {
      rules?: TriggerDefinition[];
      updateComplete: Promise<boolean>;
    };
    expect(advEl).not.toBeNull();
    await advEl.updateComplete;
    expect(advEl.rules?.map((r) => r.id)).toEqual(['tr-cel-1']);
    expect(advEl.shadowRoot!.querySelectorAll('[data-testid="advanced-rule-row"]').length).toBe(1);
  });

  it('consumes ?add=<preset> on load (command or event), clears add via replaceUrl, and ignores unknown values', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    const origHref = window.location.pathname + window.location.search + window.location.hash;
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        if (path.includes('/trigger-presets/compile')) {
          return Promise.resolve(jsonResponse(COMMAND_DEFAULT_COMPILED));
        }
        if (path.includes('/triggers')) {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        if (path.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse([]));
      })
    );

    try {
      // 1. ?add=github.command opens the command add dialog and strips `add` while keeping other params
      window.history.replaceState(
        {},
        '',
        '/projects/proj-gh-1/github?tab=automation&add=github.command'
      );
      const elCmd = document.createElement(
        'scion-github-automation-tab'
      ) as ScionGithubAutomationTab;
      elCmd.projectId = 'proj-gh-1';
      elCmd.info = makeGitHubInfo();
      elCmd.compileDebounceMs = 0;
      document.body.appendChild(elCmd);

      await vi.waitFor(() => {
        const dlg = elCmd.shadowRoot?.querySelector('[data-testid="command-dialog"]');
        expect(dlg?.hasAttribute('open')).toBe(true);
      });
      expect(window.location.pathname + window.location.search).toBe(
        '/projects/proj-gh-1/github?tab=automation'
      );
      elCmd.remove();

      // 2. ?add=github.pr_opened opens the event automation add dialog for that preset and clears `add`
      window.history.replaceState({}, '', '/projects/proj-gh-1/github?add=github.pr_opened');
      const elEvt = document.createElement(
        'scion-github-automation-tab'
      ) as ScionGithubAutomationTab;
      elEvt.projectId = 'proj-gh-1';
      elEvt.info = makeGitHubInfo();
      elEvt.compileDebounceMs = 0;
      document.body.appendChild(elEvt);

      await vi.waitFor(() => {
        const eventsEl = elEvt.shadowRoot?.querySelector(
          '[data-testid="github-event-automations"]'
        );
        const dlg = eventsEl?.shadowRoot?.querySelector('[data-testid="event-automation-dialog"]');
        expect(dlg?.hasAttribute('open')).toBe(true);
      });
      const eventsEl = elEvt.shadowRoot!.querySelector('[data-testid="github-event-automations"]')!;
      const presetSelect = eventsEl.shadowRoot!.querySelector(
        '[data-testid="event-preset-select"]'
      )!;
      expect((presetSelect as unknown as { value: string }).value).toBe('github.pr_opened');
      expect(window.location.pathname + window.location.search).toBe('/projects/proj-gh-1/github');
      elEvt.remove();

      // 3. Unknown ?add=unknown.preset is ignored (no dialog opens, URL unchanged)
      window.history.replaceState({}, '', '/projects/proj-gh-1/github?add=unknown.preset');
      const elUnknown = document.createElement(
        'scion-github-automation-tab'
      ) as ScionGithubAutomationTab;
      elUnknown.projectId = 'proj-gh-1';
      elUnknown.info = makeGitHubInfo();
      elUnknown.compileDebounceMs = 0;
      document.body.appendChild(elUnknown);

      // Wait for initial loadData() -> consumeAddPresetQueryParam() to settle, and
      // invoke loadData() directly so any error or unexpected open from consume is awaited.
      await vi.waitFor(() => {
        expect(
          elUnknown.shadowRoot?.querySelector('[data-testid="commands-empty-state"]')
        ).not.toBeNull();
      });
      await elUnknown.loadData();
      await elUnknown.updateComplete;
      expect(
        elUnknown.shadowRoot?.querySelector('[data-testid="command-dialog"]')?.hasAttribute('open')
      ).toBe(false);
      const unknownEventsEl = elUnknown.shadowRoot?.querySelector(
        '[data-testid="github-event-automations"]'
      );
      expect(
        unknownEventsEl?.shadowRoot
          ?.querySelector('[data-testid="event-automation-dialog"]')
          ?.hasAttribute('open')
      ).toBe(false);
      expect(window.location.search).toBe('?add=unknown.preset');
      elUnknown.remove();
    } finally {
      window.history.replaceState({}, '', origHref);
    }
  });

  it('disables Save and blocks submit on command dialog when ack is enabled with a blank body', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    const postCalls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        const method = init?.method || 'GET';
        if (path.includes('/trigger-presets/compile')) {
          return Promise.resolve(jsonResponse(COMMAND_DEFAULT_COMPILED));
        }
        if (path.includes('/triggers') && method === 'POST') {
          postCalls.push(path);
          return Promise.resolve(jsonResponse(makeCommandTrigger(), 201));
        }
        if (path.includes('/triggers') && method === 'GET') {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        if (path.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse([]));
      })
    );

    const el = document.createElement('scion-github-automation-tab') as ScionGithubAutomationTab;
    el.projectId = 'proj-gh-1';
    el.info = makeGitHubInfo();
    el.compileDebounceMs = 0;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="add-command-btn"]')).not.toBeNull();
    });

    (el.shadowRoot!.querySelector('[data-testid="add-command-btn"]') as HTMLElement).click();
    await el.updateComplete;

    setSlInputValue(el.shadowRoot!.querySelector('[data-testid="command-input"]')!, 'review');
    await vi.waitFor(() => {
      const btn = el.shadowRoot?.querySelector('[data-testid="save-command-btn"]');
      expect(btn?.hasAttribute('disabled')).toBe(false);
    });

    const extras = el.shadowRoot!.querySelector('[data-testid="command-github-action-options"]')!;
    await (extras as unknown as { updateComplete: Promise<boolean> }).updateComplete;

    // Toggle ack on, then clear body to whitespace
    setSlCheckboxChecked(
      extras.shadowRoot!.querySelector('[data-testid="dispatch-ack-toggle"]')!,
      true
    );
    await el.updateComplete;
    await (extras as unknown as { updateComplete: Promise<boolean> }).updateComplete;

    setSlInputValue(extras.shadowRoot!.querySelector('[data-testid="dispatch-ack-body"]')!, '   ');
    await el.updateComplete;
    await (extras as unknown as { updateComplete: Promise<boolean> }).updateComplete;

    expect(extras.shadowRoot!.querySelector('[data-testid="dispatch-ack-error"]')).not.toBeNull();
    const saveBtn = el.shadowRoot!.querySelector('[data-testid="save-command-btn"]') as HTMLElement;
    expect(saveBtn.hasAttribute('disabled')).toBe(true);

    // Clicking disabled button and calling submitForm() directly must both refuse to POST
    saveBtn.click();
    await (el as unknown as { submitForm(): Promise<void> }).submitForm();
    await el.updateComplete;
    expect(postCalls).toHaveLength(0);
    expect(el.shadowRoot!.querySelector('[data-testid="save-error"]')).not.toBeNull();

    // Unchecking ack re-enables Save
    setSlCheckboxChecked(
      extras.shadowRoot!.querySelector('[data-testid="dispatch-ack-toggle"]')!,
      false
    );
    await el.updateComplete;
    expect(saveBtn.hasAttribute('disabled')).toBe(false);
  });

  it('lazily loads commands_in_use options when the Commands dialog opens', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });
    const optionsUrls: string[] = [];

    vi.spyOn(globalThis, 'fetch').mockImplementation(
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        const path =
          typeof input === 'string' ? input : input instanceof URL ? input.pathname : input.url;
        const method = (init?.method || 'GET').toUpperCase();
        if (path.includes('/github/options') && method === 'GET') {
          optionsUrls.push(url);
          return Promise.resolve(
            jsonResponse({
              kind: 'commands_in_use',
              values: ['fix', 'review'],
              truncated: false,
              fetched_at: '2026-11-29T12:00:00Z',
            })
          );
        }
        if (path.includes('/trigger-presets/compile') && method === 'POST') {
          const rawBody = typeof init?.body === 'string' ? init.body : '{}';
          const parsed = JSON.parse(rawBody) as {
            fields?: Record<string, unknown>;
          };
          const rawCmd = parsed.fields?.['command'];
          const cmd = typeof rawCmd === 'string' ? rawCmd : 'review';
          return Promise.resolve(jsonResponse(makeCompiledReview(cmd)));
        }
        if (path.includes('/trigger-presets') && method === 'GET') {
          return Promise.resolve(
            jsonResponse([
              {
                id: 'github.command',
                source: 'github',
                version: 1,
                title: 'Slash command mention',
                description: 'desc',
                fields: [
                  {
                    name: 'command',
                    type: 'string',
                    required: true,
                    help: 'Command word',
                    options: { source: 'github.commands_in_use' },
                  },
                ],
                action_kinds: ['dispatch_agent', 'message'],
              },
            ])
          );
        }
        if (path.includes('/triggers') && method === 'GET') {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        return Promise.resolve(jsonResponse([]));
      })
    );

    const el = document.createElement('scion-github-automation-tab') as ScionGithubAutomationTab;
    el.projectId = 'proj-gh-opt';
    el.info = makeGitHubInfo();
    el.compileDebounceMs = 0;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="add-command-btn"]')).not.toBeNull();
    });
    // No options request before dialog opens.
    expect(optionsUrls).toEqual([]);

    // Open Add dialog -> lazily loads combobox & fetches commands_in_use.
    (el.shadowRoot!.querySelector('[data-testid="add-command-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(optionsUrls).toEqual([
        '/api/v1/projects/proj-gh-opt/github/options?kind=commands_in_use',
      ]);
    });
  });

  it('keeps plain sl-input and makes no options request when schema omits options annotation', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });
    const optionsUrls: string[] = [];
    let presetSchemaFetched = false;

    vi.spyOn(globalThis, 'fetch').mockImplementation(
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        const path =
          typeof input === 'string' ? input : input instanceof URL ? input.pathname : input.url;
        const method = (init?.method || 'GET').toUpperCase();
        if (path.includes('/github/options') && method === 'GET') {
          optionsUrls.push(url);
          return Promise.resolve(jsonResponse({ kind: 'commands_in_use', values: ['review'] }));
        }
        if (path.includes('/trigger-presets') && method === 'GET') {
          presetSchemaFetched = true;
          return Promise.resolve(
            jsonResponse([
              {
                id: 'github.command',
                source: 'github',
                version: 1,
                title: 'Slash command mention',
                description: 'desc',
                fields: [
                  {
                    name: 'command',
                    type: 'string',
                    required: true,
                    help: 'Command word',
                  },
                ],
                action_kinds: ['dispatch_agent', 'message'],
              },
            ])
          );
        }
        if (path.includes('/triggers') && method === 'GET') {
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        }
        return Promise.resolve(jsonResponse([]));
      })
    );

    const el = document.createElement('scion-github-automation-tab') as ScionGithubAutomationTab;
    el.projectId = 'proj-gh-no-opt';
    el.info = makeGitHubInfo();
    el.compileDebounceMs = 0;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(presetSchemaFetched).toBe(true);
      expect(el.shadowRoot?.querySelector('[data-testid="commands-empty-state"]')).not.toBeNull();
    });

    (el.shadowRoot!.querySelector('[data-testid="add-command-btn"]') as HTMLElement).click();
    // Wait for the dialog to open and any lazy dynamic import + Lit update cycle to settle.
    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="command-dialog"]')!.hasAttribute('open')
      ).toBe(true);
    });
    await import('./github-options-combobox.js');
    await el.updateComplete;
    await Promise.resolve();
    await el.updateComplete;

    const cmdInput = el.shadowRoot!.querySelector('[data-testid="command-input"]');
    expect(cmdInput).not.toBeNull();
    expect(cmdInput!.tagName.toLowerCase()).toBe('sl-input');
    expect(el.shadowRoot!.querySelector('scion-github-options-combobox')).toBeNull();
    expect(optionsUrls).toEqual([]);
  });

  it('shows Agent per PR/issue in command table and dialog only for dispatch_agent actions and preserves stored subject.mode', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });
    const patchBodies: Array<Record<string, unknown>> = [];
    const dispatchReuse = makeCommandTrigger({
      id: 'tr-dispatch-reuse',
      name: 'Dispatch reuse',
      subject: { mode: 'reuse', expr: "event.attributes.repo + '#pr:' + event.attributes.number" },
      actions: [{ type: 'dispatch_agent', template: 'code-reviewer', task: 'Review' }],
    });
    const messageOnly = makeCommandTrigger({
      id: 'tr-msg-only',
      name: 'Message only',
      subject: { mode: 'reuse', expr: "event.attributes.repo + '#pr:' + event.attributes.number" },
      actions: [{ type: 'message', agentName: 'planner', message: 'Plan' }],
    });
    const commentOnly = makeCommandTrigger({
      id: 'tr-comment-only',
      name: 'Comment only',
      subject: { mode: 'new', expr: "event.attributes.repo + '#pr:' + event.attributes.number" },
      actions: [{ type: 'github.comment', body: 'pong' }],
    });

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        const method = (init?.method || 'GET').toUpperCase();
        if (path.includes('/trigger-presets/compile')) {
          return Promise.resolve(jsonResponse(COMMAND_DEFAULT_COMPILED));
        }
        if (path.includes('/trigger-presets')) {
          return Promise.resolve(
            jsonResponse([
              {
                id: 'github.command',
                source: 'github',
                version: 1,
                title: 'Slash command mention',
                description: 'desc',
                fields: [{ name: 'command', type: 'string', required: true, help: 'Command word' }],
                action_kinds: ['dispatch_agent', 'message', 'github.comment'],
              },
            ])
          );
        }
        if (path.includes('/triggers/') && method === 'PATCH') {
          patchBodies.push(JSON.parse(bodyToString(init?.body) || '{}') as Record<string, unknown>);
          return Promise.resolve(jsonResponse({ ...messageOnly, name: 'Message only renamed' }));
        }
        if (path.includes('/triggers') && method === 'GET') {
          return Promise.resolve(
            jsonResponse({ triggers: [dispatchReuse, messageOnly, commentOnly], totalCount: 3 })
          );
        }
        if (path.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const el = document.createElement('scion-github-automation-tab') as ScionGithubAutomationTab;
    el.projectId = 'proj-gh-1';
    el.info = makeGitHubInfo();
    el.compileDebounceMs = 0;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-testid="command-row"]').length).toBe(3);
    });

    const rows = el.shadowRoot!.querySelectorAll('[data-testid="command-row"]');
    expect(rows[0].querySelectorAll('td')[4]?.textContent?.trim()).toBe('reuse one');
    expect(rows[1].querySelectorAll('td')[4]?.textContent?.trim()).toBe('—');
    expect(rows[2].querySelectorAll('td')[4]?.textContent?.trim()).toBe('—');

    // Add dialog: shown for dispatch_agent, hidden when switched to message or github.comment, shown again when switched back
    (el.shadowRoot!.querySelector('[data-testid="add-command-btn"]') as HTMLElement).click();
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-testid="command-subject-mode"]')).not.toBeNull();

    const actionEditor = el.shadowRoot!.querySelector('[data-testid="command-action-editor"]')!;
    actionEditor.dispatchEvent(
      new CustomEvent('actions-changed', {
        detail: { actions: [{ type: 'message', agentName: 'planner', message: 'hi' }] },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-testid="command-subject-mode"]')).toBeNull();

    actionEditor.dispatchEvent(
      new CustomEvent('actions-changed', {
        detail: { actions: [{ type: 'github.comment', body: 'hi' }] },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-testid="command-subject-mode"]')).toBeNull();

    actionEditor.dispatchEvent(
      new CustomEvent('actions-changed', {
        detail: { actions: [{ type: 'dispatch_agent', template: 'default', task: 'run' }] },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-testid="command-subject-mode"]')).not.toBeNull();

    // Edit message-only command with stored subject.mode='reuse': control hidden and subject.mode unchanged on save
    (rows[1].querySelector('[data-testid="edit-command-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="command-name-input"]')).not.toBeNull();
    });
    expect(el.shadowRoot!.querySelector('[data-testid="command-subject-mode"]')).toBeNull();

    setSlInputValue(
      el.shadowRoot!.querySelector('[data-testid="command-name-input"]')!,
      'Message only renamed'
    );
    await vi.waitFor(() => {
      const btn = el.shadowRoot!.querySelector('[data-testid="save-command-btn"]')!;
      expect(btn.hasAttribute('disabled')).toBe(false);
    });
    (el.shadowRoot!.querySelector('[data-testid="save-command-btn"]') as HTMLElement).click();
    await vi.waitFor(() => expect(patchBodies).toHaveLength(1));
    expect(patchBodies[0]).toEqual({ name: 'Message only renamed' });
  });

  it('preserves stored subject.mode across dispatch -> message -> dispatch toggle and dispatch -> message hidden-then-save in command dialog', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });
    const patchBodies: Array<Record<string, unknown>> = [];
    const originalAction = {
      type: 'dispatch_agent' as const,
      template: 'code-reviewer',
      task: 'Review',
    };
    const dispatchReuse = makeCommandTrigger({
      id: 'tr-dispatch-reuse',
      name: 'Dispatch reuse',
      subject: { mode: 'reuse', expr: "event.attributes.repo + '#pr:' + event.attributes.number" },
      actions: [originalAction],
    });

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        const method = (init?.method || 'GET').toUpperCase();
        if (path.includes('/trigger-presets/compile')) {
          return Promise.resolve(jsonResponse(COMMAND_DEFAULT_COMPILED));
        }
        if (path.includes('/trigger-presets')) {
          return Promise.resolve(
            jsonResponse([
              {
                id: 'github.command',
                source: 'github',
                version: 1,
                title: 'Slash command mention',
                description: 'desc',
                fields: [{ name: 'command', type: 'string', required: true, help: 'Command word' }],
                action_kinds: ['dispatch_agent', 'message', 'github.comment'],
              },
            ])
          );
        }
        if (path.includes('/triggers/') && method === 'PATCH') {
          patchBodies.push(JSON.parse(bodyToString(init?.body) || '{}') as Record<string, unknown>);
          return Promise.resolve(jsonResponse(dispatchReuse));
        }
        if (path.includes('/triggers') && method === 'GET') {
          return Promise.resolve(jsonResponse({ triggers: [dispatchReuse], totalCount: 1 }));
        }
        if (path.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const el = document.createElement('scion-github-automation-tab') as ScionGithubAutomationTab;
    el.projectId = 'proj-gh-1';
    el.info = makeGitHubInfo();
    el.compileDebounceMs = 0;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-testid="command-row"]').length).toBe(1);
    });

    // 1. Toggle dispatch -> message -> dispatch, then save: subject.mode stays 'reuse' (no subject diff)
    (el.shadowRoot!.querySelector('[data-testid="edit-command-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      const radio = el.shadowRoot!.querySelector('[data-testid="command-subject-mode"]') as
        | (HTMLElement & { value: string })
        | null;
      expect(radio).not.toBeNull();
      expect(radio!.value).toBe('reuse');
    });

    const actionEditor = el.shadowRoot!.querySelector('[data-testid="command-action-editor"]')!;
    actionEditor.dispatchEvent(
      new CustomEvent('actions-changed', {
        detail: { actions: [{ type: 'message', agentName: 'planner', message: 'hi' }] },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-testid="command-subject-mode"]')).toBeNull();

    actionEditor.dispatchEvent(
      new CustomEvent('actions-changed', {
        detail: { actions: [{ ...originalAction }] },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    const restoredRadio = el.shadowRoot!.querySelector('[data-testid="command-subject-mode"]') as
      | (HTMLElement & { value: string })
      | null;
    expect(restoredRadio).not.toBeNull();
    expect(restoredRadio!.value).toBe('reuse');

    setSlInputValue(
      el.shadowRoot!.querySelector('[data-testid="command-name-input"]')!,
      'Dispatch reuse renamed'
    );
    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="save-command-btn"]')!.hasAttribute('disabled')
      ).toBe(false);
    });
    (el.shadowRoot!.querySelector('[data-testid="save-command-btn"]') as HTMLElement).click();
    await vi.waitFor(() => expect(patchBodies).toHaveLength(1));
    expect(patchBodies[0]).not.toHaveProperty('subject');
    expect(patchBodies[0]).toEqual({ name: 'Dispatch reuse renamed' });

    // 2. Hidden-then-save: edit dispatch rule with mode='reuse', switch to message, save without rewriting subject
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="edit-command-btn"]')).not.toBeNull();
    });
    (el.shadowRoot!.querySelector('[data-testid="edit-command-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-testid="command-subject-mode"]')).not.toBeNull();
    });

    const actionEditor2 = el.shadowRoot!.querySelector('[data-testid="command-action-editor"]')!;
    const msgActions = [{ type: 'message', agentName: 'planner', message: 'Notify only' }];
    actionEditor2.dispatchEvent(
      new CustomEvent('actions-changed', {
        detail: { actions: msgActions },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-testid="command-subject-mode"]')).toBeNull();

    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="save-command-btn"]')!.hasAttribute('disabled')
      ).toBe(false);
    });
    (el.shadowRoot!.querySelector('[data-testid="save-command-btn"]') as HTMLElement).click();
    await vi.waitFor(() => expect(patchBodies).toHaveLength(2));
    expect(patchBodies[1]).not.toHaveProperty('subject');
    expect(patchBodies[1]).toEqual({ actions: msgActions });
  });
});
