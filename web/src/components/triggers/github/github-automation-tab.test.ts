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
const COMMAND_DEFAULT_GOLDEN_PATH = resolve(
  __dirname,
  '../../../../../pkg/hub/trigger/github/testdata/presets/command__default.golden.json'
);
const COMMAND_DEFAULT_COMPILED = JSON.parse(
  readFileSync(COMMAND_DEFAULT_GOLDEN_PATH, 'utf8')
) as CompiledTriggerPreset;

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

  it('produces a byte-identical create request to CLI preset apply for /review (dispatch_agent and message)', async () => {
    setServerFlags({ 'hub.triggers': true, 'hub.github_triggers': true });

    const createdBodies: string[] = [];
    const fetchMock = vi
      .fn()
      .mockImplementation((url: string | URL | Request, init?: RequestInit) => {
        const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
        const method = init?.method || 'GET';
        if (path.includes('/api/v1/trigger-presets/compile') && method === 'POST') {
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
          createdBodies.push(bodyToString(init?.body));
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

    // Open Add command dialog
    (el.shadowRoot!.querySelector('[data-testid="add-command-btn"]') as HTMLElement).click();
    await el.updateComplete;

    // Enter command "review" (auto-names trigger "github-review")
    const cmdInput = el.shadowRoot!.querySelector('[data-testid="command-input"]')!;
    setSlInputValue(cmdInput, 'review');

    // Fill dispatch_agent action fields in the embedded ScionTriggerActionEditor
    const actionEditor = el.shadowRoot!.querySelector('[data-testid="command-action-editor"]')!;
    await (actionEditor as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    const tmplInput = actionEditor.shadowRoot!.querySelector('[data-action-template="0"]')!;
    setSlInputValue(tmplInput, 'code-reviewer');
    const taskInput = actionEditor.shadowRoot!.querySelector('[data-action-task="0"]')!;
    setSlInputValue(taskInput, 'Review this PR');

    // Wait for compile to complete and Save button to enable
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

    // Expected CLI CreateTriggerRequest built from the exact same compile golden
    // using the P9 actions[] API shape (matching cmd/trigger_preset.go:buildTriggerCreateRequestFromPreset).
    const expectedCliRequest = {
      name: 'github-review',
      source: {
        kind: 'github',
        id: '',
      },
      match: {
        types: COMMAND_DEFAULT_COMPILED.match.types,
        rules: COMMAND_DEFAULT_COMPILED.match.rules,
        form: COMMAND_DEFAULT_COMPILED.form,
      },
      actions: [
        {
          type: 'dispatch_agent',
          template: 'code-reviewer',
          task: 'Review this PR',
        },
      ],
      subject: {
        mode: COMMAND_DEFAULT_COMPILED.subject.mode,
      },
    };

    expect(createdBodies[0]).toBe(JSON.stringify(expectedCliRequest));
    expect(JSON.parse(createdBodies[0])).toEqual(expectedCliRequest);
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
    expect(rows[1].textContent).toContain('reuse one');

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
});
