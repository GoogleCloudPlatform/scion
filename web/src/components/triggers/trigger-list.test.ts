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

import { describe, it, expect, afterEach, vi } from 'vitest';
import './trigger-list.js';
import type { ScionTriggerList } from './trigger-list.js';
import type { TriggerDefinition } from './types.js';
import { registerSourceKind } from './source-extensions.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

const execTrigger: TriggerDefinition = {
  id: 'tr-exec',
  projectId: 'proj-1',
  name: 'exec-rule',
  source: { kind: 'webhook', id: 'ep-1' },
  match: { types: ['webhook.received'], rules: [{ dialect: 'cel', expr: 'true' }] },
  action: {
    type: 'exec',
    command: ['bash', '-c', 'SECRET_EXEC_COMMAND'],
    commandRedacted: true,
    argc: 3,
    commandSha256: 'deadbeef1234567890',
  },
  subject: { mode: 'new' },
  status: 'active',
  revision: 2,
  authorizationRevision: 2,
  fireCount: 5,
  errorCount: 1,
  lastFireStatus: 'fired',
  lastFireAt: '2026-11-20T10:05:00Z',
  createdAt: '2026-11-20T10:00:00Z',
  updatedAt: '2026-11-20T10:00:00Z',
};

describe('scion-trigger-list', () => {
  afterEach(() => {
    vi.restoreAllMocks();
    document.body.innerHTML = '';
  });

  it('renders exec rule with redacted summary (never unredacted argv) and expands details', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(jsonResponse({ triggers: [execTrigger], totalCount: 1 }))
    );

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    const summary = el.shadowRoot?.querySelector('[data-trigger-action-summary="tr-exec"]');
    expect(summary?.textContent).toContain('3 args');
    expect(summary?.textContent).toContain('redacted');
    expect(el.shadowRoot?.textContent).not.toContain('SECRET_EXEC_COMMAND');

    (el.shadowRoot?.querySelector('[data-expand-trigger="tr-exec"]') as HTMLElement).click();
    await el.updateComplete;

    const detail = el.shadowRoot?.querySelector('[data-trigger-detail="tr-exec"]');
    expect(detail).toBeTruthy();
    expect(detail?.textContent).toContain('Rev 2');
  });

  it('previews render against latest event and highlights untrusted variables', async () => {
    const fetchMock = vi.fn().mockImplementation((url: string, init?: RequestInit) => {
      if (url.includes('/trigger-events?')) {
        return Promise.resolve(jsonResponse({ events: [{ id: 'ev-latest' }], totalCount: 1 }));
      }
      if (init?.method === 'POST' && url.includes('/triggers/tr-exec/render?eventId=ev-latest')) {
        return Promise.resolve(
          jsonResponse({
            slots: {
              message: {
                rendered: 'Deploy PR: untrusted-title',
                used: [
                  { path: 'event.type', class: 'trusted' },
                  { path: 'event.attributes.title', class: 'untrusted' },
                ],
              },
            },
            errors: [],
            notes: ['Preview is authority-free'],
          })
        );
      }
      return Promise.resolve(jsonResponse({ triggers: [execTrigger], totalCount: 1 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-preview-trigger="tr-exec"]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 30));
    await el.updateComplete;

    const slot = el.shadowRoot?.querySelector('[data-preview-slot="message"]');
    expect(slot?.textContent).toContain('Deploy PR: untrusted-title');
    const untrustedBadge = slot?.querySelector('[data-var-class="untrusted"]');
    expect(untrustedBadge).toBeTruthy();
    expect(untrustedBadge?.getAttribute('variant')).toBe('warning');
  });

  it('surfaces per-row 400 invalid_rule compile errors onto where-editor', async () => {
    const fetchMock = vi.fn().mockImplementation((url: string, init?: RequestInit) => {
      if (init?.method === 'POST' && url.endsWith('/triggers')) {
        return Promise.resolve(
          jsonResponse(
            {
              error: {
                code: 'invalid_rule',
                message: 'invalid match rule [element 1]',
                details: {
                  field: 'match',
                  elements: [
                    {
                      element: 1,
                      category: 'syntax',
                      message: 'missing operand',
                      line: 1,
                      column: 6,
                    },
                  ],
                },
              },
            },
            400
          )
        );
      }
      return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    el.openCreateDialog('webhook');
    await el.updateComplete;

    const nameInput = el.shadowRoot?.querySelector('[data-trigger-name-input]') as HTMLInputElement;
    nameInput.value = 'bad-rule';
    nameInput.dispatchEvent(new Event('sl-input', { bubbles: true }));

    const srcInput = el.shadowRoot?.querySelector('[data-trigger-source-id]') as HTMLInputElement;
    srcInput.value = 'ep-1';
    srcInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    const whereEl = el.shadowRoot?.querySelector('scion-trigger-where-editor') as HTMLElement & {
      rowErrors: Record<number, { message: string; line?: number; column?: number }>;
    };
    expect(whereEl?.rowErrors[0]?.message).toBe('missing operand');
    expect(whereEl?.rowErrors[0]?.line).toBe(1);
    expect(whereEl?.rowErrors[0]?.column).toBe(6);
  });

  it('sends only changed fields on edit PATCH so rename/description never re-attributes authority (R1, O2)', async () => {
    const existing: TriggerDefinition = {
      id: 'tr-agent',
      projectId: 'proj-1',
      name: 'agent-rule',
      description: 'orig desc',
      source: { kind: 'webhook', id: 'ep-1' },
      match: {
        types: ['webhook.received'],
        rules: [{ dialect: 'cel', expr: 'event.attributes.env == "prod"' }],
      },
      action: { type: 'message', agentId: 'ag-1', message: 'ping' },
      subject: { mode: 'new' },
      maxFiresPerMinute: 30,
      status: 'active',
      revision: 4,
      authorizationRevision: 4,
      fireCount: 0,
      errorCount: 0,
      createdAt: '2026-11-20T10:00:00Z',
      updatedAt: '2026-11-20T10:00:00Z',
    };

    const patchBodies: Array<Record<string, unknown>> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((_url: string, init?: RequestInit) => {
        if (init?.method === 'PATCH') {
          const rawBody = typeof init.body === 'string' ? init.body : '';
          patchBodies.push(JSON.parse(rawBody) as Record<string, unknown>);
          return Promise.resolve(jsonResponse(existing));
        }
        return Promise.resolve(jsonResponse({ triggers: [existing], totalCount: 1 }));
      })
    );

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    // 1. Rename-only edit: must send ONLY { name, expectedRevision }.
    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-agent"]') as HTMLElement).click();
    await el.updateComplete;
    const nameInput = el.shadowRoot?.querySelector('[data-trigger-name-input]') as HTMLInputElement;
    nameInput.value = 'agent-rule-renamed';
    nameInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    expect(patchBodies[0]).toEqual({
      name: 'agent-rule-renamed',
      expectedRevision: 4,
    });

    // 2. Description-only edit: must NOT send source, match, action, or subject.
    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-agent"]') as HTMLElement).click();
    await el.updateComplete;
    const descInput = el.shadowRoot?.querySelector(
      '[data-trigger-description-input]'
    ) as HTMLInputElement;
    descInput.value = 'updated desc';
    descInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    expect(patchBodies[1]).toEqual({
      description: 'updated desc',
      expectedRevision: 4,
    });

    // 3. Edit one CEL row + clear maxFiresPerMinute: sends match and maxFiresPerMinute: 0, NOT action/source/subject.
    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-agent"]') as HTMLElement).click();
    await el.updateComplete;
    const whereEditor = el.shadowRoot?.querySelector('scion-trigger-where-editor');
    whereEditor?.dispatchEvent(
      new CustomEvent('rules-changed', {
        detail: { rules: [{ dialect: 'cel', expr: 'event.attributes.env == "staging"' }] },
        bubbles: true,
        composed: true,
      })
    );
    const fpmInput = el.shadowRoot?.querySelector('[data-trigger-max-fpm]') as HTMLInputElement;
    fpmInput.value = '';
    fpmInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    expect(Object.keys(patchBodies[2]).sort()).toEqual([
      'expectedRevision',
      'match',
      'maxFiresPerMinute',
    ]);
    expect(patchBodies[2]['maxFiresPerMinute']).toBe(0);
    expect(patchBodies[2]['action']).toBeUndefined();
    expect(patchBodies[2]['source']).toBeUndefined();
  });

  it('omits untrustedVars on create and edit so hub derives them (ptone/scion#9776)', async () => {
    const existing: TriggerDefinition = {
      id: 'tr-msg-untrusted',
      projectId: 'proj-1',
      name: 'ci-alert',
      source: { kind: 'webhook', id: 'ep-1' },
      match: { types: ['webhook.received'], rules: [] },
      action: {
        type: 'message',
        agentId: 'ag-1',
        message: 'Old ${event.payload.old}',
        untrustedVars: ['event.payload.old'],
      },
      subject: { mode: 'new' },
      status: 'active',
      revision: 1,
      authorizationRevision: 1,
      fireCount: 0,
      errorCount: 0,
      createdAt: '2026-11-28T05:00:00Z',
      updatedAt: '2026-11-28T05:00:00Z',
    };

    const requests: Array<{ method: string; body: Record<string, unknown> }> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((_url: string, init?: RequestInit) => {
        if (init?.method === 'POST' || init?.method === 'PATCH') {
          const rawBody = typeof init.body === 'string' ? init.body : '';
          requests.push({
            method: init.method,
            body: JSON.parse(rawBody) as Record<string, unknown>,
          });
          return Promise.resolve(jsonResponse(existing, init.method === 'POST' ? 201 : 200));
        }
        return Promise.resolve(jsonResponse({ triggers: [existing], totalCount: 1 }));
      })
    );

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    // 1. Create multi-action trigger with message (${event.payload.commit}) + dispatch_agent:
    //    must send actions[] (not scalar action) and omit untrustedVars on every action.
    el.openCreateDialog('webhook');
    await el.updateComplete;
    const nameInput = el.shadowRoot?.querySelector('[data-trigger-name-input]') as HTMLInputElement;
    nameInput.value = 'web-msg-commit';
    nameInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    const srcInput = el.shadowRoot?.querySelector('[data-trigger-source-id]') as HTMLInputElement;
    srcInput.value = 'ep-1';
    srcInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    const actionEditor = el.shadowRoot?.querySelector('scion-trigger-action-editor');
    actionEditor?.dispatchEvent(
      new CustomEvent('actions-changed', {
        detail: {
          actions: [
            {
              type: 'message',
              agentId: 'ag-1',
              message: 'CI at ${event.payload.commit}',
              offline: 'skip',
            },
            {
              type: 'dispatch_agent',
              template: 'developer',
              task: 'Investigate ${event.attributes.repo}',
            },
          ],
        },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    expect(requests[0]?.method).toBe('POST');
    expect(requests[0]?.body['action']).toBeUndefined();
    const createdActions = requests[0]?.body['actions'] as Array<Record<string, unknown>>;
    expect(createdActions).toHaveLength(2);
    expect(createdActions[0]['message']).toBe('CI at ${event.payload.commit}');
    expect('untrustedVars' in createdActions[0]).toBe(false);
    expect(createdActions[1]['task']).toBe('Investigate ${event.attributes.repo}');
    expect('untrustedVars' in createdActions[1]).toBe(false);

    // 2. Edit legacy single-action message trigger with new placeholder:
    //    round-trips via actions[] and omits stored untrustedVars so hub re-derives.
    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-msg-untrusted"]') as HTMLElement).click();
    await el.updateComplete;
    const editActionEditor = el.shadowRoot?.querySelector('scion-trigger-action-editor');
    editActionEditor?.dispatchEvent(
      new CustomEvent('actions-changed', {
        detail: {
          actions: [
            {
              type: 'message',
              agentId: 'ag-1',
              message: 'CI at ${event.payload.commit}',
              untrustedVars: ['event.payload.old'],
            },
          ],
        },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    expect(requests[1]?.method).toBe('PATCH');
    expect(requests[1]?.body['action']).toBeUndefined();
    const patchedActions = requests[1]?.body['actions'] as Array<Record<string, unknown>>;
    expect(patchedActions).toHaveLength(1);
    expect(patchedActions[0]['message']).toBe('CI at ${event.payload.commit}');
    expect('untrustedVars' in patchedActions[0]).toBe(false);
  });

  it('locks the action list read-only when actions[] contains a read-only row while allowing non-action edits (R1)', async () => {
    const mixed: TriggerDefinition = {
      id: 'tr-mixed',
      projectId: 'proj-1',
      name: 'mixed-rule',
      description: 'orig',
      source: { kind: 'github', id: '' },
      match: { types: ['github.issue_comment.created'], rules: [] },
      actions: [
        { type: 'message', agentId: 'ag-1', message: 'Notify ${event.attributes.repo}' },
        { type: 'github.comment', target: 'event', body: 'Acked' },
      ],
      subject: { mode: 'new' },
      status: 'active',
      revision: 3,
      authorizationRevision: 3,
      fireCount: 0,
      errorCount: 0,
      createdAt: '2026-11-28T05:00:00Z',
      updatedAt: '2026-11-28T05:00:00Z',
    };

    const patchBodies: Array<Record<string, unknown>> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((_url: string, init?: RequestInit) => {
        if (init?.method === 'PATCH') {
          const rawBody = typeof init.body === 'string' ? init.body : '';
          patchBodies.push(JSON.parse(rawBody) as Record<string, unknown>);
          return Promise.resolve(jsonResponse({ ...mixed, name: 'mixed-rule-renamed' }));
        }
        return Promise.resolve(jsonResponse({ triggers: [mixed], totalCount: 1 }));
      })
    );

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-mixed"]') as HTMLElement).click();
    await el.updateComplete;

    // Visible notice explains CLI/API editing requirement.
    const notice = el.shadowRoot?.querySelector('[data-readonly-actions-notice]');
    expect(notice).toBeTruthy();
    expect(notice?.textContent?.replace(/\s+/g, ' ')).toContain(
      'these actions can only be edited with the CLI or API'
    );

    // Action editor is locked read-only: no Add/Remove/Move controls and message input is readonly.
    const editor = el.shadowRoot?.querySelector('scion-trigger-action-editor') as HTMLElement & {
      readonly: boolean;
      updateComplete: Promise<boolean>;
    };
    expect(editor).toBeTruthy();
    expect(editor.readonly).toBe(true);
    await editor.updateComplete;
    expect(editor.shadowRoot?.querySelector('[data-add-action-row]')).toBeNull();
    expect(editor.shadowRoot?.querySelector('[data-remove-action="0"]')).toBeNull();
    expect(editor.shadowRoot?.querySelector('[data-move-action-up="1"]')).toBeNull();
    const msgTextarea = editor.shadowRoot?.querySelector('[data-action-message="0"]');
    expect(msgTextarea?.hasAttribute('readonly')).toBe(true);

    // Non-action fields (name) remain editable and save cleanly without sending or dropping actions.
    const nameInput = el.shadowRoot?.querySelector('[data-trigger-name-input]') as HTMLInputElement;
    nameInput.value = 'mixed-rule-renamed';
    nameInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    expect(patchBodies).toHaveLength(1);
    expect(patchBodies[0]).toEqual({
      name: 'mixed-rule-renamed',
      expectedRevision: 3,
    });
    expect(patchBodies[0]['action']).toBeUndefined();
    expect(patchBodies[0]['actions']).toBeUndefined();
  });

  it('uses canonical deep equality for actions, rules, form, durations, and untrimmed descriptions on rename (O-A, Nit)', async () => {
    const existing: TriggerDefinition = {
      id: 'tr-canon',
      projectId: 'proj-1',
      name: 'canon-rule',
      description: '  has surrounding spaces  ',
      source: { kind: 'webhook', id: 'ep-1' },
      match: {
        types: ['webhook.received'],
        rules: [{ dialect: 'cel', expr: 'true' }],
        form: { b: 2, a: 1 },
      },
      action: { type: 'message', agentId: 'ag-1', message: 'hi' },
      subject: { mode: 'reuse', expr: 'event.subject', coalesce_window: '5m0s' },
      status: 'active',
      revision: 7,
      authorizationRevision: 7,
      fireCount: 0,
      errorCount: 0,
      createdAt: '2026-11-20T10:00:00Z',
      updatedAt: '2026-11-20T10:00:00Z',
    };

    const patchBodies: Array<Record<string, unknown>> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((_url: string, init?: RequestInit) => {
        if (init?.method === 'PATCH') {
          const rawBody = typeof init.body === 'string' ? init.body : '';
          patchBodies.push(JSON.parse(rawBody) as Record<string, unknown>);
          return Promise.resolve(jsonResponse(existing));
        }
        return Promise.resolve(jsonResponse({ triggers: [existing], totalCount: 1 }));
      })
    );

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-canon"]') as HTMLElement).click();
    await el.updateComplete;

    // Re-emit action with reordered keys and empty/false omitempty defaults (e.g. same-agent re-pick).
    const actionEditor = el.shadowRoot?.querySelector('scion-trigger-action-editor');
    actionEditor?.dispatchEvent(
      new CustomEvent('actions-changed', {
        detail: {
          actions: [
            {
              message: 'hi',
              agentId: 'ag-1',
              agentName: '',
              wake: false,
              interrupt: false,
              type: 'message',
            },
          ],
        },
        bubbles: true,
        composed: true,
      })
    );

    // Re-emit rules with reordered keys, form with reordered keys, and equivalent duration '5m' vs '5m0s'.
    const internal = el as unknown as {
      formRules: Array<{ expr: string; dialect: string }>;
      formMatchForm: Record<string, unknown>;
      formCoalesceWindow: string;
    };
    internal.formRules = [{ expr: 'true', dialect: 'cel' }];
    internal.formMatchForm = { a: 1, b: 2, ignored: undefined };
    internal.formCoalesceWindow = '5m';

    // Rename only (leave untrimmed stored description untouched).
    const nameInput = el.shadowRoot?.querySelector('[data-trigger-name-input]') as HTMLInputElement;
    nameInput.value = 'canon-rule-renamed';
    nameInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    expect(patchBodies[0]).toEqual({
      name: 'canon-rule-renamed',
      expectedRevision: 7,
    });
  });

  it('round-trips notify settings on create and PATCH (edit, clear agent, outcomes) and omits notify when unchanged', async () => {
    const stored: TriggerDefinition = {
      id: 'tr-notify',
      projectId: 'proj-1',
      name: 'deploy-rule',
      source: { kind: 'webhook', id: 'ep-1' },
      match: { types: ['webhook.received'], rules: [] },
      actions: [{ type: 'message', agentId: 'ag-1', message: 'hello' }],
      subject: { mode: 'new' },
      notify: {
        onOutcomes: ['failed', 'refused', 'expired', 'skipped'],
        userNotice: false,
        agentId: 'ag-2',
        agentName: 'triage-agent',
      },
      status: 'active',
      revision: 5,
      authorizationRevision: 5,
      fireCount: 0,
      errorCount: 0,
      createdAt: '2026-11-28T05:00:00Z',
      updatedAt: '2026-11-28T05:00:00Z',
    };

    const requests: Array<{ method: string; body: Record<string, unknown> }> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((_url: string, init?: RequestInit) => {
        if (init?.method === 'POST' || init?.method === 'PATCH') {
          const rawBody = typeof init.body === 'string' ? init.body : '';
          requests.push({
            method: init.method,
            body: JSON.parse(rawBody) as Record<string, unknown>,
          });
          return Promise.resolve(jsonResponse(stored, init.method === 'POST' ? 201 : 200));
        }
        return Promise.resolve(jsonResponse({ triggers: [stored], totalCount: 1 }));
      })
    );

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-1';
    el.agents = [
      { id: 'ag-1', name: 'ops-agent' },
      { id: 'ag-2', name: 'triage-agent' },
    ];
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    // 1. Create with custom notify (userNotice false, agent ag-2, skipped enabled).
    el.openCreateDialog('webhook');
    await el.updateComplete;
    const nameInput = el.shadowRoot?.querySelector('[data-trigger-name-input]') as HTMLInputElement;
    nameInput.value = 'deploy-rule';
    nameInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    const srcInput = el.shadowRoot?.querySelector('[data-trigger-source-id]') as HTMLInputElement;
    srcInput.value = 'ep-1';
    srcInput.dispatchEvent(new Event('sl-input', { bubbles: true }));

    const createNotifyEditor = el.shadowRoot?.querySelector('scion-trigger-notify-editor');
    createNotifyEditor?.dispatchEvent(
      new CustomEvent('notify-changed', {
        detail: {
          notify: {
            onOutcomes: ['failed', 'refused', 'expired', 'skipped'],
            userNotice: false,
            agentId: 'ag-2',
            agentName: 'triage-agent',
          },
        },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    expect(requests[0]?.method).toBe('POST');
    expect(requests[0]?.body['notify']).toEqual({
      onOutcomes: ['failed', 'refused', 'expired', 'skipped'],
      userNotice: false,
      agentId: 'ag-2',
      agentName: 'triage-agent',
    });

    // 2. Open edit dialog: stored values are hydrated into notify editor.
    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-notify"]') as HTMLElement).click();
    await el.updateComplete;
    const editNotifyEditor = el.shadowRoot?.querySelector(
      'scion-trigger-notify-editor'
    ) as HTMLElement & {
      notify: { onOutcomes?: string[]; userNotice?: boolean; agentId?: string; agentName?: string };
    };
    expect(editNotifyEditor.notify).toEqual({
      onOutcomes: ['failed', 'refused', 'expired', 'skipped'],
      userNotice: false,
      agentId: 'ag-2',
      agentName: 'triage-agent',
    });

    // 3. Rename only -> PATCH must NOT include notify.
    const editName = el.shadowRoot?.querySelector('[data-trigger-name-input]') as HTMLInputElement;
    editName.value = 'deploy-rule-v2';
    editName.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    expect(requests[1]?.method).toBe('PATCH');
    expect(requests[1]?.body).toEqual({
      name: 'deploy-rule-v2',
      expectedRevision: 5,
    });

    // 4. Clear agent, re-enable userNotice, remove skipped -> PATCH sends explicit empty agentId/agentName.
    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-notify"]') as HTMLElement).click();
    await el.updateComplete;
    const patchNotifyEditor = el.shadowRoot?.querySelector('scion-trigger-notify-editor');
    patchNotifyEditor?.dispatchEvent(
      new CustomEvent('notify-changed', {
        detail: {
          notify: {
            onOutcomes: ['failed', 'refused'],
            userNotice: true,
            agentId: '',
            agentName: '',
          },
        },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    expect(requests[2]?.method).toBe('PATCH');
    expect(requests[2]?.body).toEqual({
      expectedRevision: 5,
      notify: {
        onOutcomes: ['failed', 'refused'],
        userNotice: true,
        agentId: '',
        agentName: '',
      },
    });
  });

  it('shows hub notify refusal inline and keeps the dialog open', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((_url: string, init?: RequestInit) => {
        if (init?.method === 'POST') {
          return Promise.resolve(
            jsonResponse(
              {
                error: {
                  code: 'forbidden',
                  message: 'caller is not allowed to message agent restricted-agent',
                },
              },
              403
            )
          );
        }
        return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
      })
    );

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-1';
    el.agents = [{ id: 'ag-restricted', name: 'restricted-agent' }];
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    el.openCreateDialog('webhook');
    await el.updateComplete;
    const nameInput = el.shadowRoot?.querySelector('[data-trigger-name-input]') as HTMLInputElement;
    nameInput.value = 'forbidden-notify-rule';
    nameInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    const srcInput = el.shadowRoot?.querySelector('[data-trigger-source-id]') as HTMLInputElement;
    srcInput.value = 'ep-1';
    srcInput.dispatchEvent(new Event('sl-input', { bubbles: true }));

    const notifyEditor = el.shadowRoot?.querySelector('scion-trigger-notify-editor');
    notifyEditor?.dispatchEvent(
      new CustomEvent('notify-changed', {
        detail: {
          notify: {
            onOutcomes: ['failed', 'refused', 'expired'],
            userNotice: true,
            agentId: 'ag-restricted',
            agentName: 'restricted-agent',
          },
        },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    const dialog = el.shadowRoot?.querySelector('[data-trigger-dialog]');
    expect(dialog?.hasAttribute('open')).toBe(true);
    const errAlert = el.shadowRoot?.querySelector('[data-trigger-form-error]');
    expect(errAlert?.textContent).toContain(
      'caller is not allowed to message agent restricted-agent'
    );
  });

  it('allows editing and PATCHing notify on rules with read-only action types without sending actions (R1)', async () => {
    const execWithNotify: TriggerDefinition = {
      ...execTrigger,
      notify: {
        onOutcomes: ['failed', 'refused'],
        userNotice: true,
      },
    };
    const patchBodies: Array<Record<string, unknown>> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((_url: string, init?: RequestInit) => {
        if (init?.method === 'PATCH') {
          const rawBody = typeof init.body === 'string' ? init.body : '';
          patchBodies.push(JSON.parse(rawBody) as Record<string, unknown>);
          return Promise.resolve(jsonResponse(execWithNotify));
        }
        return Promise.resolve(jsonResponse({ triggers: [execWithNotify], totalCount: 1 }));
      })
    );

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-1';
    el.agents = [{ id: 'ag-1', name: 'ops-agent' }];
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-exec"]') as HTMLElement).click();
    await el.updateComplete;

    // Action editor stays read-only, while notify editor stays enabled.
    const actionEditor = el.shadowRoot?.querySelector(
      'scion-trigger-action-editor'
    ) as HTMLElement & { readonly: boolean };
    expect(actionEditor.readonly).toBe(true);

    const notifyEditor = el.shadowRoot?.querySelector(
      'scion-trigger-notify-editor'
    ) as HTMLElement & { readonly: boolean; updateComplete: Promise<boolean> };
    expect(notifyEditor).toBeTruthy();
    expect(notifyEditor.readonly).toBe(false);
    await notifyEditor.updateComplete;
    expect(
      notifyEditor.shadowRoot?.querySelector('[data-notify-user-notice]')?.hasAttribute('disabled')
    ).toBe(false);
    expect(
      notifyEditor.shadowRoot?.querySelector('[data-notify-agent-select]')?.hasAttribute('disabled')
    ).toBe(false);

    // Edit notify and save -> PATCH sends only expectedRevision + notify; actions untouched.
    notifyEditor.dispatchEvent(
      new CustomEvent('notify-changed', {
        detail: {
          notify: {
            onOutcomes: ['failed', 'refused', 'skipped'],
            userNotice: false,
            agentId: 'ag-1',
            agentName: 'ops-agent',
          },
        },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    expect(patchBodies).toHaveLength(1);
    expect(patchBodies[0]).toEqual({
      expectedRevision: 2,
      notify: {
        onOutcomes: ['failed', 'refused', 'skipped'],
        userNotice: false,
        agentId: 'ag-1',
        agentName: 'ops-agent',
      },
    });
    expect(patchBodies[0]['action']).toBeUndefined();
    expect(patchBodies[0]['actions']).toBeUndefined();
  });

  it('preserves non-admitted match rules byte-identical across edits, reorders, non-match edits, and supports explicit removal (J16c)', async () => {
    const systemOneRule = {
      dialect: 'system_one',
      expr: 'policy("prod-only") &&  severity >= 3\n',
    };
    const stored: TriggerDefinition = {
      id: 'tr-s1',
      projectId: 'proj-1',
      name: 'mixed-dialect-rule',
      source: { kind: 'webhook', id: 'ep-1' },
      match: {
        types: ['webhook.received'],
        rules: [
          { dialect: 'cel', expr: 'event.attributes.env == "prod"' },
          { ...systemOneRule },
          { dialect: 'cel', expr: 'event.attributes.team == "core"' },
        ],
      },
      actions: [{ type: 'message', agentId: 'ag-1', message: 'ping' }],
      subject: { mode: 'new' },
      maxFiresPerMinute: 10,
      status: 'active',
      revision: 6,
      authorizationRevision: 6,
      fireCount: 0,
      errorCount: 0,
      createdAt: '2026-11-28T10:00:00Z',
      updatedAt: '2026-11-28T10:00:00Z',
    };

    const patchBodies: Array<Record<string, unknown>> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((_url: string, init?: RequestInit) => {
        if (init?.method === 'PATCH') {
          const rawBody = typeof init.body === 'string' ? init.body : '';
          patchBodies.push(JSON.parse(rawBody) as Record<string, unknown>);
          return Promise.resolve(jsonResponse(stored));
        }
        return Promise.resolve(jsonResponse({ triggers: [stored], totalCount: 1 }));
      })
    );

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    // 1. Edit A's expression -> PATCH carries S byte-identical in position 2 (index 1).
    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-s1"]') as HTMLElement).click();
    await el.updateComplete;
    const where1 = el.shadowRoot?.querySelector('scion-trigger-where-editor') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    await where1.updateComplete;
    const exprA = where1.shadowRoot?.querySelector('[data-where-expr="0"]') as HTMLTextAreaElement;
    exprA.value = 'event.attributes.env == "staging"';
    exprA.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    const match1 = patchBodies[0]?.['match'] as {
      rules: Array<{ dialect: string; expr: string }>;
    };
    expect(match1.rules).toEqual([
      { dialect: 'cel', expr: 'event.attributes.env == "staging"' },
      systemOneRule,
      { dialect: 'cel', expr: 'event.attributes.team == "core"' },
    ]);
    expect(match1.rules[1]?.dialect).toBe('system_one');

    // 2. Reorder A/B (move A down twice, then move B up to index 0) -> S remains intact.
    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-s1"]') as HTMLElement).click();
    await el.updateComplete;
    const where2 = el.shadowRoot?.querySelector('scion-trigger-where-editor') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    await where2.updateComplete;
    // Move A (0) down -> [S, A, B]
    (where2.shadowRoot?.querySelector('[data-where-down="0"]') as HTMLElement).click();
    await where2.updateComplete;
    // Move B (2) up -> [S, B, A]
    (where2.shadowRoot?.querySelector('[data-where-up="2"]') as HTMLElement).click();
    await where2.updateComplete;
    // Move B (1) up -> [B, S, A]
    (where2.shadowRoot?.querySelector('[data-where-up="1"]') as HTMLElement).click();
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    const match2 = patchBodies[1]?.['match'] as {
      rules: Array<{ dialect: string; expr: string }>;
    };
    expect(match2.rules).toEqual([
      { dialect: 'cel', expr: 'event.attributes.team == "core"' },
      systemOneRule,
      { dialect: 'cel', expr: 'event.attributes.env == "prod"' },
    ]);
    expect(match2.rules[1]?.dialect).toBe('system_one');

    // 3. Change another field (name + maxFiresPerMinute) -> match is omitted from PATCH.
    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-s1"]') as HTMLElement).click();
    await el.updateComplete;
    const nameInput = el.shadowRoot?.querySelector('[data-trigger-name-input]') as HTMLInputElement;
    nameInput.value = 'mixed-dialect-rule-renamed';
    nameInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    const fpmInput = el.shadowRoot?.querySelector('[data-trigger-max-fpm]') as HTMLInputElement;
    fpmInput.value = '25';
    fpmInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    expect(patchBodies[2]).toEqual({
      name: 'mixed-dialect-rule-renamed',
      maxFiresPerMinute: 25,
      expectedRevision: 6,
    });
    expect(patchBodies[2]['match']).toBeUndefined();

    // 4. Explicitly remove S -> PATCH omits S and keeps [A, B].
    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-s1"]') as HTMLElement).click();
    await el.updateComplete;
    const where4 = el.shadowRoot?.querySelector('scion-trigger-where-editor') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    await where4.updateComplete;
    (where4.shadowRoot?.querySelector('[data-where-remove="1"]') as HTMLElement).click();
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    const match4 = patchBodies[3]?.['match'] as {
      rules: Array<{ dialect: string; expr: string }>;
    };
    expect(match4.rules).toEqual([
      { dialect: 'cel', expr: 'event.attributes.env == "prod"' },
      { dialect: 'cel', expr: 'event.attributes.team == "core"' },
    ]);

    // Sanity check: S's dialect was never coerced to 'cel' in any PATCH payload.
    for (const body of patchBodies) {
      const m = body['match'] as { rules?: Array<{ dialect: string; expr: string }> } | undefined;
      for (const r of m?.rules ?? []) {
        if (r.expr === systemOneRule.expr) {
          expect(r.dialect).toBe('system_one');
        }
      }
    }
  });

  it('wires fetched admitted dialects into where-editor and offers only admitted dialects for new rows', async () => {
    const fetchMock = vi.fn().mockImplementation((url: string) => {
      if (url.includes('/triggers/dialects')) {
        return Promise.resolve(
          jsonResponse([
            { dialect: 'cel', admitted: true },
            { dialect: 'system_one', admitted: true },
          ])
        );
      }
      return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    expect(
      fetchMock.mock.calls.some(
        (call) =>
          typeof call[0] === 'string' &&
          call[0].includes('/api/v1/projects/proj-1/triggers/dialects')
      )
    ).toBe(true);

    el.openCreateDialog('webhook');
    await el.updateComplete;

    const whereEl = el.shadowRoot?.querySelector('scion-trigger-where-editor') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    await whereEl.updateComplete;

    (whereEl.shadowRoot?.querySelector('[data-add-where-rule]') as HTMLElement).click();
    await whereEl.updateComplete;

    const options = Array.from(
      whereEl.shadowRoot?.querySelectorAll('[data-where-dialect="0"] sl-option') ?? []
    ).map((o) => o.getAttribute('value'));
    expect(options).toEqual(['cel', 'system_one']);
  });

  it('falls back to cel-only on dialect fetch failure while keeping stored non-admitted rows read-only and byte-identical', async () => {
    const systemOneRule = {
      dialect: 'system_one',
      expr: '{\n  "question": "is_urgent",\n  "instance": "triage"\n}',
    };
    const stored: TriggerDefinition = {
      ...execTrigger,
      id: 'tr-dial-fallback',
      name: 'dial-fallback-rule',
      action: { type: 'message', agentId: 'ag-1', message: 'hi' },
      match: {
        types: ['webhook.received'],
        rules: [{ dialect: 'cel', expr: 'event.attributes.env == "prod"' }, { ...systemOneRule }],
      },
    };
    const patchBodies: Array<Record<string, unknown>> = [];

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string, init?: RequestInit) => {
        if (url.includes('/triggers/dialects')) {
          return Promise.reject(new Error('network down'));
        }
        if (init?.method === 'PATCH' && url.includes('/triggers/tr-dial-fallback')) {
          const rawBody = typeof init.body === 'string' ? init.body : '';
          patchBodies.push(JSON.parse(rawBody) as Record<string, unknown>);
          return Promise.resolve(jsonResponse(stored));
        }
        return Promise.resolve(jsonResponse({ triggers: [stored], totalCount: 1 }));
      })
    );

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-dial-fallback"]') as HTMLElement).click();
    await el.updateComplete;

    const whereEl = el.shadowRoot?.querySelector('scion-trigger-where-editor') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    await whereEl.updateComplete;

    // Only CEL is offered for admitted rows / new rows after fallback.
    const options = Array.from(
      whereEl.shadowRoot?.querySelectorAll('[data-where-dialect="0"] sl-option') ?? []
    ).map((o) => o.getAttribute('value'));
    expect(options).toEqual(['cel']);

    // Stored system_one row stays read-only and round-trips byte-identically when editing row 0.
    const row1 = whereEl.shadowRoot?.querySelector('[data-where-row="1"]');
    expect(row1?.hasAttribute('data-where-non-admitted')).toBe(true);

    const expr0 = whereEl.shadowRoot?.querySelector('[data-where-expr="0"]') as HTMLTextAreaElement;
    expr0.value = 'event.attributes.env == "staging"';
    expr0.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    const match = patchBodies[0]?.['match'] as {
      rules: Array<{ dialect: string; expr: string }>;
    };
    expect(match.rules).toEqual([
      { dialect: 'cel', expr: 'event.attributes.env == "staging"' },
      systemOneRule,
    ]);
  });

  it('ignores stale dialect responses from a previous project after switching projects', async () => {
    const resolveAQueue: Array<(r: Response) => void> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/projects/proj-a/triggers/dialects')) {
          return new Promise<Response>((r) => {
            resolveAQueue.push(r);
          });
        }
        if (url.includes('/projects/proj-b/triggers/dialects')) {
          return Promise.resolve(jsonResponse([{ dialect: 'cel', admitted: true }]));
        }
        return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
      })
    );

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-a';
    document.body.appendChild(el);
    await el.updateComplete;

    el.projectId = 'proj-b';
    await el.updateComplete;
    await new Promise((r) => setTimeout(r, 20));

    // Resolve all in-flight proj-a requests after proj-b has loaded.
    for (const resolveA of resolveAQueue) {
      resolveA(
        jsonResponse([
          { dialect: 'cel', admitted: true },
          { dialect: 'system_one', admitted: true },
        ])
      );
    }
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    expect((el as unknown as { admittedDialects: unknown }).admittedDialects).toEqual([
      { dialect: 'cel', admitted: true },
    ]);
  });

  it('falls back to cel-only on non-OK dialect response after a prior good list', async () => {
    let call = 0;
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/triggers/dialects')) {
          call++;
          return Promise.resolve(
            call <= 2
              ? jsonResponse([
                  { dialect: 'cel', admitted: true },
                  { dialect: 'system_one', admitted: true },
                ])
              : jsonResponse({ error: 'forbidden' }, 403)
          );
        }
        return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
      })
    );

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    expect((el as unknown as { admittedDialects: unknown }).admittedDialects).toEqual([
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: true },
    ]);

    await el.loadDialects();
    await el.updateComplete;

    expect((el as unknown as { admittedDialects: unknown }).admittedDialects).toEqual([
      { dialect: 'cel', admitted: true },
    ]);
  });

  it('falls back to cel-only on malformed dialect body after a prior good list', async () => {
    let call = 0;
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/triggers/dialects')) {
          call++;
          return Promise.resolve(
            call <= 2
              ? jsonResponse([
                  { dialect: 'cel', admitted: true },
                  { dialect: 'system_one', admitted: true },
                ])
              : jsonResponse({ dialects: [{ dialect: 'system_one', admitted: true }] })
          );
        }
        return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
      })
    );

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    expect((el as unknown as { admittedDialects: unknown }).admittedDialects).toEqual([
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: true },
    ]);

    await el.loadDialects();
    await el.updateComplete;

    expect((el as unknown as { admittedDialects: unknown }).admittedDialects).toEqual([
      { dialect: 'cel', admitted: true },
    ]);
  });

  it('resets admittedDialects to cel-only immediately on project change while next fetch is pending', async () => {
    let resolveB: (r: Response) => void = () => {};
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/projects/proj-a/triggers/dialects')) {
          return Promise.resolve(
            jsonResponse([
              { dialect: 'cel', admitted: true },
              { dialect: 'system_one', admitted: true },
            ])
          );
        }
        if (url.includes('/projects/proj-b/triggers/dialects')) {
          return new Promise<Response>((r) => {
            resolveB = r;
          });
        }
        return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
      })
    );

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-a';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    expect((el as unknown as { admittedDialects: unknown }).admittedDialects).toEqual([
      { dialect: 'cel', admitted: true },
      { dialect: 'system_one', admitted: true },
    ]);

    // Switch to proj-b while its dialect fetch is still pending.
    el.projectId = 'proj-b';
    await el.updateComplete;
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    expect((el as unknown as { admittedDialects: unknown }).admittedDialects).toEqual([
      { dialect: 'cel', admitted: true },
    ]);

    el.openCreateDialog('webhook');
    await el.updateComplete;
    const whereEl = el.shadowRoot?.querySelector('scion-trigger-where-editor') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    await whereEl.updateComplete;
    (whereEl.shadowRoot?.querySelector('[data-add-where-rule]') as HTMLElement).click();
    await whereEl.updateComplete;
    const options = Array.from(
      whereEl.shadowRoot?.querySelectorAll('[data-where-dialect="0"] sl-option') ?? []
    ).map((o) => o.getAttribute('value'));
    expect(options).toEqual(['cel']);

    resolveB(jsonResponse([{ dialect: 'cel', admitted: true }]));
  });

  it('edits, reorders, and saves admitted system_one rows end to end, and does not block save on 403 picker reads (J16-2)', async () => {
    const celRule = { dialect: 'cel', expr: 'event.attributes.env == "prod"' };
    const s1Rule = {
      dialect: 'system_one',
      expr: '{\n  "inputs": ["event.type"],\n  "spec": {\n    "version": 1,\n    "binding": { "instance": "hidden-prod" },\n    "questions": []\n  }\n}',
    };
    const stored: TriggerDefinition = {
      ...execTrigger,
      id: 'tr-j16-2',
      name: 's1-admitted-rule',
      action: { type: 'message', agentId: 'ag-1', message: 'hi' },
      match: {
        types: ['webhook.received'],
        rules: [{ ...celRule }, { ...s1Rule }],
      },
    };

    const patchBodies: Array<Record<string, unknown>> = [];
    const requestedUrls: string[] = [];

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string, init?: RequestInit) => {
        requestedUrls.push(url);
        if (url.includes('/triggers/dialects')) {
          return Promise.resolve(
            jsonResponse([
              { dialect: 'cel', admitted: true },
              { dialect: 'system_one', admitted: true },
            ])
          );
        }
        if (url.includes('/system-one/')) {
          // 403 from instance endpoints must show neutral hint, preserve unseen value, and never block save.
          return Promise.resolve(new Response('{}', { status: 403 }));
        }
        if (init?.method === 'PATCH' && url.includes('/triggers/tr-j16-2')) {
          const rawBody = typeof init.body === 'string' ? init.body : '';
          patchBodies.push(JSON.parse(rawBody) as Record<string, unknown>);
          return Promise.resolve(jsonResponse(stored));
        }
        return Promise.resolve(jsonResponse({ triggers: [stored], totalCount: 1 }));
      })
    );

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    // 1. Open edit dialog: 403 on picker must NOT block saving an edit to the CEL row; unseen S1 row stays byte-identical.
    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-j16-2"]') as HTMLElement).click();
    await el.updateComplete;
    const where1 = el.shadowRoot?.querySelector('scion-trigger-where-editor') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    await where1.updateComplete;
    await new Promise((r) => setTimeout(r, 20));

    const expr0 = where1.shadowRoot?.querySelector('[data-where-expr="0"]') as HTMLTextAreaElement;
    expr0.value = 'event.attributes.env == "staging"';
    expr0.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    expect(patchBodies.length).toBe(1);
    const match1 = patchBodies[0]?.['match'] as {
      rules: Array<{ dialect: string; expr: string }>;
    };
    expect(match1.rules).toEqual([
      { dialect: 'cel', expr: 'event.attributes.env == "staging"' },
      s1Rule,
    ]);

    // 2. Edit the admitted S1 row via spec-editor, reorder it ahead of CEL, and save.
    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-j16-2"]') as HTMLElement).click();
    await el.updateComplete;
    const where2 = el.shadowRoot?.querySelector('scion-trigger-where-editor') as HTMLElement & {
      updateComplete: Promise<boolean>;
    };
    await where2.updateComplete;

    const updatedS1Expr =
      '{"inputs":["event.type"],"spec":{"version":1,"binding":{"instance":"hidden-prod"},"questions":[{"id":"q1"}]}}';
    const specEditor = where2.shadowRoot?.querySelector(
      '[data-where-system-one-spec="1"]'
    ) as HTMLElement;
    specEditor.dispatchEvent(
      new CustomEvent('value-changed', { detail: { value: updatedS1Expr }, bubbles: true })
    );
    await where2.updateComplete;

    (where2.shadowRoot?.querySelector('[data-where-up="1"]') as HTMLElement).click();
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    expect(patchBodies.length).toBe(2);
    const match2 = patchBodies[1]?.['match'] as {
      rules: Array<{ dialect: string; expr: string }>;
    };
    expect(match2.rules).toEqual([{ dialect: 'system_one', expr: updatedS1Expr }, celRule]);

    // No provider/probe calls ever left the browser.
    expect(requestedUrls.some((u) => u.includes('/test') || u.includes('/probe'))).toBe(false);
  });

  it('renders provider-neutral fieldPalette in CEL mode and inserts event types and field paths as text', async () => {
    const unregister = registerSourceKind('custom_palette_src', {
      label: 'Custom Palette Source',
      sourceIdMode: 'none',
      defaultTypes: ['custom.created'],
      fieldPalette: {
        eventTypes: ['custom.created', 'custom.updated'],
        attributes: [{ path: 'event.attributes.status_to', description: 'New status' }],
        lists: [{ path: 'event.lists.labels_added', description: 'Added labels' }],
      },
    });

    vi.spyOn(globalThis, 'fetch').mockImplementation((url) => {
      const u = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
      if (u.includes('/triggers/dialects')) {
        return Promise.resolve(jsonResponse([{ dialect: 'cel', admitted: true }]));
      }
      return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
    });

    try {
      const el = document.createElement('scion-trigger-list') as ScionTriggerList;
      el.projectId = 'proj-1';
      el.pendingCreateSource = 'custom_palette_src';
      document.body.appendChild(el);
      await el.updateComplete;
      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('[data-field-palette]')).not.toBeNull();
      });

      // Clicking an eventTypes chip adds it to formTypes (without duplicates).
      const typeChip = el.shadowRoot?.querySelector(
        '[data-palette-event-type="custom.updated"]'
      ) as HTMLButtonElement;
      expect(typeChip).not.toBeNull();
      typeChip.click();
      await el.updateComplete;
      expect((el as unknown as { formTypes: string[] }).formTypes).toEqual([
        'custom.created',
        'custom.updated',
      ]);

      // Clicking an attribute chip creates a CEL rule when none exists, then list chip appends to it.
      const attrChip = el.shadowRoot?.querySelector(
        '[data-palette-field-path="event.attributes.status_to"]'
      ) as HTMLButtonElement;
      const listChip = el.shadowRoot?.querySelector(
        '[data-palette-field-path="event.lists.labels_added"]'
      ) as HTMLButtonElement;
      attrChip.click();
      await el.updateComplete;
      expect(
        (el as unknown as { formRules: Array<{ dialect: string; expr: string }> }).formRules
      ).toEqual([{ dialect: 'cel', expr: 'event.attributes.status_to' }]);

      listChip.click();
      await el.updateComplete;
      expect(
        (el as unknown as { formRules: Array<{ dialect: string; expr: string }> }).formRules
      ).toEqual([{ dialect: 'cel', expr: 'event.attributes.status_to event.lists.labels_added' }]);

      el.remove();
    } finally {
      unregister();
    }
  });

  it('displays server scope-naming 400 invalid_rule inline with line:column at match rule and subject expression', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      const method = (init?.method ?? 'GET').toUpperCase();
      if (url.includes('/triggers/dialects')) {
        return Promise.resolve(jsonResponse({ dialects: [{ dialect: 'cel', admitted: true }] }));
      }
      if (method === 'GET' && url.includes('/triggers')) {
        return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
      }
      if (method === 'POST' && url.includes('/triggers')) {
        const body = JSON.parse(typeof init?.body === 'string' ? init.body : '{}') as {
          subject?: { expr?: string };
        };
        if (body.subject?.expr) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                error: {
                  code: 'invalid_rule',
                  message:
                    'invalid subject rule at line 1, column 7 (type): event.message.context.conversation.unmentioned_agent_slugs is not visible in trigger_chat (content-only field)',
                  details: {
                    field: 'subject',
                    category: 'type',
                    line: 1,
                    column: 7,
                    path: 'event.message.context.conversation.unmentioned_agent_slugs',
                    message:
                      'event.message.context.conversation.unmentioned_agent_slugs is not visible in trigger_chat (content-only field)',
                  },
                },
              }),
              { status: 400, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(
          new Response(
            JSON.stringify({
              error: {
                code: 'invalid_rule',
                message: 'invalid match rule',
                details: {
                  field: 'match',
                  elements: [
                    {
                      element: 1,
                      category: 'type',
                      line: 2,
                      column: 14,
                      path: 'event.message.context.conversation.unmentioned_agent_slugs',
                      message:
                        'event.message.context.conversation.unmentioned_agent_slugs is not visible in trigger_chat (content-only field)',
                    },
                  ],
                },
              },
            }),
            { status: 400, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(jsonResponse({}));
    });

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-v3';
    el.endpoints = [
      {
        id: 'ep-1',
        projectId: 'proj-v3',
        name: 'deploys',
        url: 'https://hub.example/api/v1/hooks/ep-1',
        auth: 'hmac',
        signatureMode: 'scion_v1',
        maxBodyBytes: 65536,
        replayWindowSeconds: 300,
        secretVersion: 1,
        configVersion: 1,
        status: 'active',
        receiveCount: 0,
        rejectCount: 0,
        createdAt: '2026-12-01T00:00:00Z',
        updatedAt: '2026-12-01T00:00:00Z',
      },
    ];
    el.agents = [{ id: 'ag-1', name: 'lead' }];
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(fetchSpy).toHaveBeenCalled();
    });
    await el.updateComplete;

    // Open create dialog and submit a match rule that triggers a scope-naming 400.
    const internal = el as unknown as {
      openCreateDialog: () => void;
      submitTriggerForm: () => Promise<void>;
      formName: string;
      formSourceId: string;
      formRules: Array<{ dialect: string; expr: string }>;
      formSubjectExpr: string;
      whereRowErrors: Record<number, { line?: number; column?: number; message: string }>;
    };
    internal.openCreateDialog();
    internal.formName = 'scope-err-test';
    internal.formSourceId = 'ep-1';
    internal.formRules = [
      {
        dialect: 'cel',
        expr: '"alice" in event.message.context.conversation.unmentioned_agent_slugs',
      },
    ];
    await el.updateComplete;

    await internal.submitTriggerForm();
    await el.updateComplete;

    // Inline error rendered inside where-editor with line:column and scope-naming message.
    const whereEditor = el.shadowRoot?.querySelector('scion-trigger-where-editor');
    expect(whereEditor).not.toBeNull();
    const rowErr = whereEditor?.shadowRoot?.querySelector('[data-where-error="0"]');
    expect(rowErr).not.toBeNull();
    expect(rowErr?.querySelector('.row-error-pos')?.textContent?.trim()).toBe('2:14');
    expect(rowErr?.textContent).toContain(
      'event.message.context.conversation.unmentioned_agent_slugs is not visible in trigger_chat (content-only field)'
    );
    expect(el.shadowRoot?.querySelector('[data-subject-error]')).toBeNull();

    // Now test a subject CEL scope-naming 400: renders inline at [data-subject-error]
    // with line:column and does NOT leak into whereRowErrors[0].
    internal.formRules = [];
    internal.formSubjectExpr = 'event.message.context.conversation.unmentioned_agent_slugs[0]';
    await el.updateComplete;

    await internal.submitTriggerForm();
    await el.updateComplete;

    const subjErr = el.shadowRoot?.querySelector('[data-subject-error]');
    expect(subjErr).not.toBeNull();
    expect(subjErr?.querySelector('.inline-rule-error-pos')?.textContent?.trim()).toBe('1:7');
    expect(subjErr?.textContent).toContain(
      'event.message.context.conversation.unmentioned_agent_slugs is not visible in trigger_chat (content-only field)'
    );
    expect(Object.keys(internal.whereRowErrors)).toHaveLength(0);

    el.remove();
  });

  it('omits position badge on subject dialect 400 invalid_rule without line/column', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      const method = (init?.method ?? 'GET').toUpperCase();
      if (url.includes('/triggers/dialects')) {
        return Promise.resolve(jsonResponse({ dialects: [{ dialect: 'cel', admitted: true }] }));
      }
      if (method === 'GET' && url.includes('/triggers')) {
        return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
      }
      if (method === 'POST' && url.includes('/triggers')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              error: {
                code: 'invalid_rule',
                message: 'invalid subject dialect: unsupported dialect',
                details: {
                  field: 'subject',
                  category: 'dialect',
                  message: 'unsupported dialect',
                },
              },
            }),
            { status: 400, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(jsonResponse({}));
    });

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-v3';
    el.endpoints = [
      {
        id: 'ep-1',
        projectId: 'proj-v3',
        name: 'deploys',
        url: 'https://hub.example/api/v1/hooks/ep-1',
        auth: 'hmac',
        signatureMode: 'scion_v1',
        maxBodyBytes: 65536,
        replayWindowSeconds: 300,
        secretVersion: 1,
        configVersion: 1,
        status: 'active',
        receiveCount: 0,
        rejectCount: 0,
        createdAt: '2026-12-01T00:00:00Z',
        updatedAt: '2026-12-01T00:00:00Z',
      },
    ];
    el.agents = [{ id: 'ag-1', name: 'lead' }];
    document.body.appendChild(el);
    await el.updateComplete;

    const internal = el as unknown as {
      openCreateDialog: () => void;
      submitTriggerForm: () => Promise<void>;
      formName: string;
      formSourceId: string;
      formSubjectExpr: string;
      subjectError: { line?: number; column?: number; category?: string; message: string } | null;
    };
    internal.openCreateDialog();
    internal.formName = 'bad-subject-dialect';
    internal.formSourceId = 'ep-1';
    internal.formSubjectExpr = 'event.subject';
    await el.updateComplete;

    await internal.submitTriggerForm();
    await el.updateComplete;

    expect(internal.subjectError).toEqual({
      category: 'dialect',
      message: 'unsupported dialect',
    });
    const subjErr = el.shadowRoot?.querySelector('[data-subject-error]');
    expect(subjErr).not.toBeNull();
    expect(subjErr?.querySelector('.inline-rule-error-pos')).toBeNull();
    expect(subjErr?.textContent).toContain('[dialect] unsupported dialect');

    el.remove();
  });

  it('omits position badge on match-rule dialect 400 invalid_rule without line/column', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      const method = (init?.method ?? 'GET').toUpperCase();
      if (url.includes('/triggers/dialects')) {
        return Promise.resolve(jsonResponse({ dialects: [{ dialect: 'cel', admitted: true }] }));
      }
      if (method === 'GET' && url.includes('/triggers')) {
        return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
      }
      if (method === 'POST' && url.includes('/triggers')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              error: {
                code: 'invalid_rule',
                message: 'invalid match rule [element 1]: invalid dialect',
                details: {
                  field: 'match',
                  elements: [
                    {
                      element: 1,
                      category: 'dialect',
                      message: 'invalid dialect',
                    },
                  ],
                },
              },
            }),
            { status: 400, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(jsonResponse({}));
    });

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-v3';
    el.endpoints = [
      {
        id: 'ep-1',
        projectId: 'proj-v3',
        name: 'deploys',
        url: 'https://hub.example/api/v1/hooks/ep-1',
        auth: 'hmac',
        signatureMode: 'scion_v1',
        maxBodyBytes: 65536,
        replayWindowSeconds: 300,
        secretVersion: 1,
        configVersion: 1,
        status: 'active',
        receiveCount: 0,
        rejectCount: 0,
        createdAt: '2026-12-01T00:00:00Z',
        updatedAt: '2026-12-01T00:00:00Z',
      },
    ];
    el.agents = [{ id: 'ag-1', name: 'lead' }];
    document.body.appendChild(el);
    await el.updateComplete;

    const internal = el as unknown as {
      openCreateDialog: () => void;
      submitTriggerForm: () => Promise<void>;
      formName: string;
      formSourceId: string;
      formRules: Array<{ dialect: string; expr: string }>;
      whereRowErrors: Record<
        number,
        { line?: number; column?: number; category?: string; message: string }
      >;
    };
    internal.openCreateDialog();
    internal.formName = 'bad-match-dialect';
    internal.formSourceId = 'ep-1';
    internal.formRules = [{ dialect: 'bad dialect!', expr: 'event.type == "webhook.received"' }];
    await el.updateComplete;

    await internal.submitTriggerForm();
    await el.updateComplete;

    expect(internal.whereRowErrors[0]).toEqual({
      category: 'dialect',
      message: 'invalid dialect',
    });
    const whereEditor = el.shadowRoot?.querySelector('scion-trigger-where-editor');
    const rowErr = whereEditor?.shadowRoot?.querySelector('[data-where-error="0"]');
    expect(rowErr).not.toBeNull();
    expect(rowErr?.querySelector('.row-error-pos')).toBeNull();
    expect(rowErr?.textContent).toContain('[dialect] invalid dialect');

    el.remove();
  });

  it('AC 10 (C-1): sends revision (not authorizationRevision) on edit and form-detach PATCH and displays Rev <revision>', async () => {
    const { registerSourceKind } = await import('./source-extensions.js');
    const unregister = registerSourceKind('demo-ac10', {
      label: 'Demo AC10',
      sourceIdMode: 'none',
      manage: (rule) => {
        if (!rule.match.form) return null;
        return {
          href: `/projects/${rule.projectId}/demo-ac10`,
          label: 'Edit on Demo',
          badge: 'Managed',
          detach: {
            label: 'Detach form',
            confirmText: 'Detach this rule?',
          },
        };
      },
    });

    // Simulate a trigger after a CLI name-only edit: revision=2, authorizationRevision=1.
    const editableRule: TriggerDefinition = {
      id: 'tr-ac10-edit',
      projectId: 'proj-1',
      name: 'ac10-cli-renamed',
      description: 'initial',
      source: { kind: 'webhook', id: 'ep-1' },
      match: { types: ['webhook.received'], rules: [] },
      actions: [{ type: 'message', agentId: 'a1', message: 'hi' }],
      subject: { mode: 'new' },
      status: 'active',
      revision: 2,
      authorizationRevision: 1,
      fireCount: 0,
      errorCount: 0,
      createdAt: '2026-12-08T00:00:00Z',
      updatedAt: '2026-12-08T00:00:00Z',
    };

    const detachRule: TriggerDefinition = {
      ...editableRule,
      id: 'tr-ac10-detach',
      name: 'ac10-managed',
      source: { kind: 'demo-ac10', id: '' },
      match: {
        types: ['demo.event'],
        rules: [{ dialect: 'cel', expr: 'true' }],
        form: { preset: 'demo.preset', version: 1, fields: {} },
      },
      revision: 5,
      authorizationRevision: 1,
    };

    const patchCalls: Array<{ url: string; body: Record<string, unknown> }> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string, init?: RequestInit) => {
        if (init?.method === 'PATCH') {
          const raw = typeof init.body === 'string' ? init.body : '{}';
          const body = JSON.parse(raw) as Record<string, unknown>;
          patchCalls.push({ url, body });
          // Enforce real Hub CAS semantics: reject if expectedRevision != revision.
          const target = url.includes('tr-ac10-detach') ? detachRule : editableRule;
          if (body['expectedRevision'] !== target.revision) {
            return Promise.resolve(
              jsonResponse({ error: { code: 'revision_conflict', message: 'mismatch' } }, 409)
            );
          }
          return Promise.resolve(jsonResponse({ ...target, revision: target.revision + 1 }));
        }
        if (url.includes('/webhook-endpoints')) {
          return Promise.resolve(
            jsonResponse({ endpoints: [{ id: 'ep-1', name: 'hook-1' }], totalCount: 1 })
          );
        }
        if (url.includes('/triggers')) {
          return Promise.resolve(
            jsonResponse({ triggers: [editableRule, detachRule], totalCount: 2 })
          );
        }
        if (url.includes('/rule-dialects')) {
          return Promise.resolve(jsonResponse({ dialects: ['cel'] }));
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const el = document.createElement('scion-trigger-list') as HTMLElement & {
      projectId: string;
      updateComplete: Promise<boolean>;
    };
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await el.updateComplete;

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-edit-trigger="tr-ac10-edit"]')).toBeTruthy();
      expect(el.shadowRoot?.querySelector('[data-detach-trigger="tr-ac10-detach"]')).toBeTruthy();
    });

    // 1. Expanded details must display Rev 2 (revision), not Rev 1 (authorizationRevision).
    const expandBtn = el.shadowRoot?.querySelector(
      '[data-expand-trigger="tr-ac10-edit"]'
    ) as HTMLElement | null;
    expect(expandBtn).toBeTruthy();
    expandBtn?.click();
    await el.updateComplete;
    const detail = el.shadowRoot?.querySelector('[data-trigger-detail="tr-ac10-edit"]');
    expect(detail).toBeTruthy();
    expect(detail?.textContent).toContain('Rev 2');
    expect(detail?.textContent).not.toContain('Rev 1');

    // 2. Web edit PATCH must send expectedRevision=2 (revision), not 1 (authorizationRevision).
    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-ac10-edit"]') as HTMLElement).click();
    await el.updateComplete;
    const descInput = el.shadowRoot?.querySelector(
      '[data-trigger-description-input]'
    ) as HTMLInputElement;
    descInput.value = 'web-updated';
    descInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(patchCalls).toHaveLength(1);
    });
    expect(patchCalls[0]?.url).toContain('/triggers/tr-ac10-edit');
    expect(patchCalls[0]?.body['expectedRevision']).toBe(2);

    // Wait for post-PATCH reload to settle before opening the detach dialog.
    await new Promise((r) => setTimeout(r, 30));
    await el.updateComplete;

    // 3. Web form-detach PATCH must send expectedRevision=5 (revision), not 1 (authorizationRevision).
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-detach-trigger="tr-ac10-detach"]')).toBeTruthy();
    });
    (el.shadowRoot?.querySelector('[data-detach-trigger="tr-ac10-detach"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-confirm-detach-trigger]')).toBeTruthy();
    });
    (el.shadowRoot?.querySelector('[data-confirm-detach-trigger]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(patchCalls).toHaveLength(2);
    });
    expect(patchCalls[1]?.url).toContain('/triggers/tr-ac10-detach');
    expect(patchCalls[1]?.body).toEqual({
      match: { form: null },
      expectedRevision: 5,
    });

    el.remove();
    unregister();
  });

  it('opens Test rule preview dialog from Edit with unsaved-changes note', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/webhook-endpoints/ep-1')) {
          return Promise.resolve(
            jsonResponse({ id: 'ep-1', name: 'deploy-hook', test: { live: false, samples: [] } })
          );
        }
        return Promise.resolve(jsonResponse({ triggers: [execTrigger], totalCount: 1 }));
      })
    );

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-exec"]') as HTMLElement).click();
    await el.updateComplete;

    const testRuleBtn = el.shadowRoot?.querySelector('[data-test-rule]') as HTMLElement | null;
    expect(testRuleBtn).not.toBeNull();
    testRuleBtn!.click();
    await el.updateComplete;

    const preview = el.shadowRoot?.querySelector('scion-trigger-preview-dialog') as
      | (HTMLElement & { open?: boolean; unsavedChanges?: boolean })
      | null;
    expect(preview).not.toBeNull();
    expect(preview!.open).toBe(true);
    expect(preview!.unsavedChanges).toBe(true);

    await vi.waitFor(async () => {
      await (preview as unknown as { updateComplete: Promise<boolean> }).updateComplete;
      const note = preview!.shadowRoot?.querySelector('[data-unsaved-changes-note]');
      expect(note).not.toBeNull();
      expect(note?.textContent).toContain('saved rule revision');
    });
  });

  it('renders non-blocking authoring warnings returned on trigger save', async () => {
    const warnMsg =
      'GitHub App is not subscribed to optional webhook event "push"; triggers matching github.push* will not receive deliveries until Push events are subscribed on the App.';
    let created = false;
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url =
        typeof input === 'string' ? input : input instanceof Request ? input.url : String(input);
      const method = (init?.method ?? 'GET').toUpperCase();
      if (method === 'POST' && url.endsWith('/triggers')) {
        created = true;
        return Promise.resolve(
          new Response(
            JSON.stringify({
              id: 'tr-warn-1',
              projectId: 'proj-warn',
              name: 'gh-push-warn',
              source: { kind: 'webhook', id: 'ep-1' },
              match: { types: ['webhook.received'], rules: [] },
              action: { type: 'message', agentId: 'ag-1', message: 'hi' },
              actions: [{ type: 'message', agentId: 'ag-1', message: 'hi' }],
              subject: { mode: 'new' },
              status: 'active',
              revision: 1,
              authorizationRevision: 1,
              fireCount: 0,
              errorCount: 0,
              warnings: [{ slot: 'match', code: 'optional_event_unsubscribed', message: warnMsg }],
              createdAt: '2026-12-14T00:00:00Z',
              updatedAt: '2026-12-14T00:00:00Z',
            }),
            { status: 201, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      if (url.includes('/webhook-endpoints')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              endpoints: [
                {
                  id: 'ep-1',
                  projectId: 'proj-warn',
                  name: 'ep-one',
                  url: 'https://example.test/h',
                  auth: 'hmac',
                  signatureMode: 'hmac_sha256',
                  maxBodyBytes: 65536,
                  replayWindowSeconds: 300,
                  secretVersion: 1,
                  configVersion: 1,
                  status: 'active',
                  receiveCount: 0,
                  rejectCount: 0,
                  createdAt: '2026-12-14T00:00:00Z',
                  updatedAt: '2026-12-14T00:00:00Z',
                },
              ],
              totalCount: 1,
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      if (url.includes('/agents')) {
        return Promise.resolve(
          new Response(JSON.stringify({ agents: [{ id: 'ag-1', name: 'worker-1' }] }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (url.includes('/triggers')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              triggers: [],
              totalCount: 0,
              _capabilities: { actions: ['create', 'update', 'delete'] },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(
        new Response('{}', { status: 200, headers: { 'Content-Type': 'application/json' } })
      );
    });

    const el = document.createElement('scion-trigger-list') as unknown as {
      projectId: string;
      updateComplete: Promise<boolean>;
      shadowRoot: ShadowRoot | null;
      remove: () => void;
      formName: string;
      formSourceKind: string;
      formSourceId: string;
      formTypes: string[];
      formActions: Array<{ type: string; agentId: string; message: string }>;
      submitTriggerForm: () => Promise<void>;
    };
    el.projectId = 'proj-warn';
    document.body.appendChild(el as unknown as Node);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-create-trigger]')).toBeTruthy();
    });

    el.formName = 'gh-push-warn';
    el.formSourceKind = 'webhook';
    el.formSourceId = 'ep-1';
    el.formTypes = ['webhook.received'];
    el.formActions = [{ type: 'message', agentId: 'ag-1', message: 'hi' }];
    await el.submitTriggerForm();
    await el.updateComplete;

    expect(created).toBe(true);
    const alert = el.shadowRoot?.querySelector('[data-testid="trigger-save-warnings"]');
    expect(alert).not.toBeNull();
    expect(alert?.textContent).toContain(warnMsg);

    el.remove();
  });
});
