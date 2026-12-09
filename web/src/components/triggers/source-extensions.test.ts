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

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { html, nothing } from 'lit';
import {
  clearSourceExtensionsForTests,
  ensureExtensionLoaded,
  getActionEditor,
  getCreateRedirectUrl,
  getEventColumns,
  getEventDetail,
  getFormAuthoring,
  getManagedRuleLink,
  getRegisteredActionEditors,
  getRegisteredSourceCards,
  getRegisteredSourceEntryPoints,
  getRegisteredSourceKinds,
  isSafeAppPath,
  registerActionEditor,
  registerEventColumns,
  registerEventDetail,
  registerFormAuthoring,
  registerSourceCard,
  registerSourceEntryPoints,
  registerSourceKind,
  renderSourceEntryPoints,
} from './source-extensions.js';
import { resetServerFlagStateForTests, setServerFlags } from '../../utils/feature-flags.js';
import '../pages/project-triggers.js';
import './action-editor.js';
import './trigger-list.js';
import './trigger-event-list.js';
import './trigger-fire-list.js';
import type { ScionPageProjectTriggers } from '../pages/project-triggers.js';
import type { ScionTriggerActionEditor } from './action-editor.js';
import type { ScionTriggerList } from './trigger-list.js';
import type { ScionTriggerEventList } from './trigger-event-list.js';
import type { ScionTriggerFireList } from './trigger-fire-list.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('triggers source-extensions registry (trivial test provider)', () => {
  beforeEach(() => {
    clearSourceExtensionsForTests();
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
  });

  afterEach(() => {
    clearSourceExtensionsForTests();
    vi.restoreAllMocks();
    document.body.innerHTML = '';
  });

  it('registers, gates with isEnabled, lazy-loads once, and unregisters cleanly', async () => {
    let enabled = false;
    const loadSpy = vi.fn().mockResolvedValue(undefined);

    const unregister = registerSourceCard('demo-source', {
      isEnabled: () => enabled,
      load: loadSpy,
      render: ({ projectId }) => html`<div data-demo-card>${projectId}</div>`,
    });

    expect(getRegisteredSourceCards()).toHaveLength(0);

    enabled = true;
    const cards = getRegisteredSourceCards();
    expect(cards).toHaveLength(1);
    expect(cards[0].sourceKind).toBe('demo-source');

    await ensureExtensionLoaded(cards[0].entry);
    await ensureExtensionLoaded(cards[0].entry);
    expect(loadSpy).toHaveBeenCalledTimes(1);

    unregister();
    expect(getRegisteredSourceCards()).toHaveLength(0);
  });

  it('evicts failed load() promises so extensions are retryable (O4)', async () => {
    let attempts = 0;
    const entry = {
      load: vi.fn().mockImplementation(() => {
        attempts++;
        if (attempts === 1) return Promise.reject(new Error('transient load failure'));
        return Promise.resolve();
      }),
      render: () => html`<div>ok</div>`,
    };

    await expect(ensureExtensionLoaded(entry)).rejects.toThrow('transient load failure');
    await expect(ensureExtensionLoaded(entry)).resolves.toBeUndefined();
    expect(entry.load).toHaveBeenCalledTimes(2);
    // Subsequent call is cached after success.
    await expect(ensureExtensionLoaded(entry)).resolves.toBeUndefined();
    expect(entry.load).toHaveBeenCalledTimes(2);
  });

  it('renders a registered source card in the Sources header above the tabs', async () => {
    setServerFlags({ 'hub.triggers': true });

    registerSourceCard('demo-source', {
      render: ({ projectId, onNavigateToCreate }) => html`
        <div data-demo-source-card>
          Demo source for ${projectId}
          <button
            type="button"
            data-demo-new-rule
            @click=${() =>
              onNavigateToCreate?.({ sourceKind: 'demo-source', presetId: 'preset-1' })}
          >
            New Rule
          </button>
        </div>
      `,
    });

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/webhook-endpoints'))
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        if (url.includes('/triggers'))
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        if (url.includes('/trigger-events'))
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        if (url.includes('/trigger-fires'))
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        if (url.includes('/agents')) return Promise.resolve(jsonResponse({ agents: [] }));
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Demo Project' }));
      })
    );

    const el = document.createElement('scion-page-project-triggers') as ScionPageProjectTriggers;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    const header = el.shadowRoot?.querySelector('[data-sources-header]');
    expect(header).toBeTruthy();
    expect(header?.textContent).toContain('Demo source for proj-1');
  });

  it('supports registerSourceKind(sourceIdMode: none), form subject/valid, save create & edit with empty source.id, and dropping form on CEL edit (R3, GAR 1-3)', async () => {
    registerSourceKind('demo-source', {
      label: 'Demo App',
      sourceIdMode: 'none',
      defaultTypes: ['demo.opened'],
    });
    expect(getRegisteredSourceKinds()).toHaveLength(1);

    registerFormAuthoring('demo-source', {
      label: 'Demo Form',
      render: ({ presetId, onChange }) => html`
        <div data-demo-form-pane>
          Preset: ${presetId ?? 'none'}
          <button
            type="button"
            data-demo-invalid-form
            @click=${() =>
              onChange({
                types: [],
                rules: [],
                form: { preset: presetId ?? 'default' },
                valid: false,
                errors: ['Select at least one event'],
              })}
          >
            Make Invalid
          </button>
          <button
            type="button"
            data-demo-apply-form
            @click=${() =>
              onChange({
                types: ['demo.opened'],
                rules: [{ dialect: 'cel', expr: 'event.attributes.kind == "bug"' }],
                form: { preset: presetId ?? 'default', label: 'bug' },
                subject: { mode: 'reuse', expr: 'event.subject', coalesceWindow: '45s' },
                suggestedActions: [{ type: 'message', agentId: 'ag-1', message: 'hi' }],
                valid: true,
              })}
          >
            Apply Form
          </button>
        </div>
      `,
    });

    expect(getFormAuthoring('demo-source')).toBeDefined();

    const existingDemoTrigger = {
      id: 'tr-demo-existing',
      projectId: 'proj-1',
      name: 'existing-demo',
      source: { kind: 'demo-source', id: '' },
      match: {
        types: ['demo.opened'],
        rules: [{ dialect: 'cel', expr: 'true' }],
        form: { preset: 'p1' },
      },
      action: { type: 'message', agentId: 'ag-1', message: 'hi' },
      subject: { mode: 'new' },
      status: 'active',
      authorizationRevision: 1,
      fireCount: 0,
      errorCount: 0,
      createdAt: '2026-11-20T10:00:00Z',
      updatedAt: '2026-11-20T10:00:00Z',
    };

    const fetchMock = vi.fn().mockImplementation((url: string, init?: RequestInit) => {
      if (init?.method === 'POST' && url.endsWith('/triggers')) {
        return Promise.resolve(jsonResponse({ id: 'tr-new' }, 201));
      }
      if (init?.method === 'PATCH' && url.includes('/triggers/tr-demo-existing')) {
        return Promise.resolve(jsonResponse(existingDemoTrigger));
      }
      return Promise.resolve(jsonResponse({ triggers: [existingDemoTrigger], totalCount: 1 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    el.openCreateDialog('demo-source', 'preset-bug');
    await el.updateComplete;

    // Source ID input must be hidden for sourceIdMode === 'none'
    expect(el.shadowRoot?.querySelector('[data-trigger-source-id]')).toBeNull();

    const formPane = el.shadowRoot?.querySelector('[data-demo-form-pane]');
    expect(formPane).toBeTruthy();
    expect(formPane?.textContent).toContain('Preset: preset-bug');

    // Invalid form disables Save button and shows errors (GAR 2)
    (el.shadowRoot?.querySelector('[data-demo-invalid-form]') as HTMLButtonElement).click();
    await el.updateComplete;
    const submitBtn = el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLButtonElement;
    expect(submitBtn.hasAttribute('disabled')).toBe(true);
    expect(el.shadowRoot?.querySelector('[data-form-authoring-errors]')?.textContent).toContain(
      'Select at least one event'
    );

    // Valid form re-enables Save and applies subject (GAR 1, 2)
    (el.shadowRoot?.querySelector('[data-demo-apply-form]') as HTMLButtonElement).click();
    await el.updateComplete;
    expect(submitBtn.hasAttribute('disabled')).toBe(false);

    // Switch to CEL pane and edit a rule -> form must be dropped.
    const modeGroup = el.shadowRoot?.querySelector('[data-authoring-mode]') as HTMLElement & {
      value: string;
    };
    modeGroup.value = 'cel';
    modeGroup.dispatchEvent(new Event('sl-change', { bubbles: true }));
    await el.updateComplete;

    const whereEditor = el.shadowRoot?.querySelector('scion-trigger-where-editor');
    expect(whereEditor).toBeTruthy();
    whereEditor?.dispatchEvent(
      new CustomEvent('rules-changed', {
        detail: { rules: [{ dialect: 'cel', expr: 'event.attributes.kind == "edited"' }] },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;

    // Fill name ONLY (no sourceId!) and submit -> POST succeeds with source.id === '' and subject from form.
    const nameInput = el.shadowRoot?.querySelector('[data-trigger-name-input]') as HTMLInputElement;
    nameInput.value = 'demo-rule';
    nameInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;

    submitBtn.click();
    await new Promise((r) => setTimeout(r, 20));

    const postCall = fetchMock.mock.calls.find(
      ([url, init]) =>
        typeof url === 'string' && url.endsWith('/triggers') && init?.method === 'POST'
    );
    expect(postCall).toBeDefined();
    const sentBody = JSON.parse(String(postCall?.[1]?.body)) as {
      source: { kind: string; id: string };
      match: { form: unknown };
      subject: { mode: string; expr?: string; coalesce_window?: string };
    };
    expect(sentBody.source).toEqual({ kind: 'demo-source', id: '' });
    expect(sentBody.match.form).toBeNull();
    expect(sentBody.subject).toEqual({
      mode: 'reuse',
      dialect: 'cel',
      expr: 'event.subject',
      coalesce_window: '45s',
    });

    // Also verify EDIT on existing demo-source rule with empty source.id succeeds and applies form subject!
    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-demo-existing"]') as HTMLElement).click();
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-demo-apply-form]') as HTMLButtonElement).click();
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    const patchCall = fetchMock.mock.calls.find(
      ([url, init]) =>
        typeof url === 'string' &&
        url.includes('/triggers/tr-demo-existing') &&
        init?.method === 'PATCH'
    );
    expect(patchCall).toBeDefined();
    const patchBody = JSON.parse(String(patchCall?.[1]?.body)) as {
      subject?: { mode: string; coalesce_window?: string };
    };
    expect(patchBody.subject?.mode).toBe('reuse');
    expect(patchBody.subject?.coalesce_window).toBe('45s');
  });

  it('ignores invalid form output when switching to CEL (O-C)', async () => {
    registerSourceKind('demo-source', {
      label: 'Demo App',
      sourceIdMode: 'none',
    });

    registerFormAuthoring('demo-source', {
      label: 'Demo Form',
      render: ({ onChange }) => html`
        <button
          type="button"
          data-emit-invalid-garbage
          @click=${() =>
            onChange({
              types: ['invalid.type'],
              rules: [{ dialect: 'cel', expr: 'invalid_expr' }],
              form: { broken: true },
              subject: { mode: 'skip', expr: 'bad' },
              valid: false,
              errors: ['Broken form state'],
            })}
        >
          Emit Invalid
        </button>
      `,
    });

    const existingDemoTrigger = {
      id: 'tr-oc',
      projectId: 'proj-1',
      name: 'oc-rule',
      source: { kind: 'demo-source', id: '' },
      match: {
        types: ['demo.opened'],
        rules: [{ dialect: 'cel', expr: 'true' }],
        form: { preset: 'original' },
      },
      action: { type: 'message', agentId: 'ag-1', message: 'hi' },
      subject: { mode: 'reuse', expr: 'event.subject', coalesce_window: '5m0s' },
      status: 'active',
      revision: 3,
      authorizationRevision: 1,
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
          return Promise.resolve(jsonResponse(existingDemoTrigger));
        }
        return Promise.resolve(jsonResponse({ triggers: [existingDemoTrigger], totalCount: 1 }));
      })
    );

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-oc"]') as HTMLElement).click();
    await el.updateComplete;

    // O-C: emit invalid output, switch to CEL pane, rename, and save.
    (el.shadowRoot?.querySelector('[data-emit-invalid-garbage]') as HTMLButtonElement).click();
    await el.updateComplete;

    const modeGroup = el.shadowRoot?.querySelector('[data-authoring-mode]') as HTMLElement & {
      value: string;
    };
    modeGroup.value = 'cel';
    modeGroup.dispatchEvent(new Event('sl-change', { bubbles: true }));
    await el.updateComplete;

    const nameInput = el.shadowRoot?.querySelector('[data-trigger-name-input]') as HTMLInputElement;
    nameInput.value = 'oc-rule-renamed';
    nameInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    // Must NOT contain invalid types/rules/form/subject — only the rename!
    expect(patchBodies[0]).toEqual({
      name: 'oc-rule-renamed',
      expectedRevision: 3,
    });
  });

  it('renders registered event columns and event detail section in trigger-event-list', async () => {
    registerEventColumns('demo-source', {
      columns: () => [
        {
          id: 'demo-actor',
          header: 'Demo Actor',
          render: (ev) => ev.attributes?.['actor'] ?? '—',
        },
      ],
    });
    registerEventDetail('demo-source', {
      render: (ev) => html`<div data-demo-detail-section>Extra for ${ev.id}</div>`,
    });

    expect(getEventColumns('demo-source')).toHaveLength(1);
    expect(getEventDetail('demo-source')).toBeDefined();

    const sampleEvent = {
      id: 'ev-1',
      projectId: 'proj-1',
      source: { kind: 'demo-source', id: 'src-1' },
      type: 'demo.opened',
      subject: 'demo:1',
      dedupKey: 'd1',
      occurredAt: '2026-11-20T10:00:00Z',
      receivedAt: '2026-11-20T10:00:00Z',
      attributes: { actor: 'alice' },
      payloadBytes: 12,
      status: 'processed',
      matchCount: 1,
      fireCount: 1,
      createdAt: '2026-11-20T10:00:00Z',
    };

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/trigger-events/ev-1')) {
          return Promise.resolve(
            jsonResponse({ ...sampleEvent, headers: {}, payload: { ok: true } })
          );
        }
        if (url.includes('/trigger-fires')) {
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        }
        return Promise.resolve(jsonResponse({ events: [sampleEvent], totalCount: 1 }));
      })
    );

    const el = document.createElement('scion-trigger-event-list') as ScionTriggerEventList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-ext-col-header="demo-actor"]')?.textContent).toBe(
      'Demo Actor'
    );
    expect(el.shadowRoot?.querySelector('[data-ext-col-cell="demo-actor"]')?.textContent).toBe(
      'alice'
    );

    await el.openEventDetail('ev-1');
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-demo-detail-section]')?.textContent).toContain(
      'Extra for ev-1'
    );
  });

  it('disables form pane and preserves system_one rule when stored trigger has match.form plus non-admitted dialect (J16c)', async () => {
    registerSourceKind('demo-source', {
      label: 'Demo App',
      sourceIdMode: 'none',
    });

    const formRenderSpy = vi.fn(
      ({ onChange }) => html`
        <div data-demo-form-pane>
          <button
            type="button"
            data-demo-overwrite
            @click=${() =>
              onChange({
                types: ['demo.opened'],
                rules: [{ dialect: 'cel', expr: 'form_only == true' }],
                form: { preset: 'overwritten' },
                valid: true,
              })}
          >
            Overwrite
          </button>
        </div>
      `
    );
    registerFormAuthoring('demo-source', {
      label: 'Demo Form',
      render: formRenderSpy,
    });

    const systemOneRule = {
      dialect: 'system_one',
      expr: 'require_approval("sec-team")',
    };
    const existingTrigger = {
      id: 'tr-form-s1',
      projectId: 'proj-1',
      name: 'form-plus-s1',
      source: { kind: 'demo-source', id: '' },
      match: {
        types: ['demo.opened'],
        rules: [{ dialect: 'cel', expr: 'event.attributes.kind == "pr"' }, { ...systemOneRule }],
        form: { preset: 'pr-review' },
      },
      action: { type: 'message', agentId: 'ag-1', message: 'hi' },
      subject: { mode: 'new' },
      status: 'active',
      revision: 2,
      authorizationRevision: 1,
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
          return Promise.resolve(jsonResponse(existingTrigger));
        }
        return Promise.resolve(jsonResponse({ triggers: [existingTrigger], totalCount: 1 }));
      })
    );

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-form-s1"]') as HTMLElement).click();
    await el.updateComplete;

    // Must open in the rule-list pane, never rendering the form pane.
    expect(el.shadowRoot?.querySelector('[data-demo-form-pane]')).toBeNull();
    expect(formRenderSpy).not.toHaveBeenCalled();
    expect(el.shadowRoot?.querySelector('scion-trigger-where-editor')).toBeTruthy();

    // Form mode radio button is disabled and notice is displayed.
    const formRadio = el.shadowRoot?.querySelector(
      '[data-authoring-mode] sl-radio-button[value="form"]'
    );
    expect(formRadio?.hasAttribute('disabled')).toBe(true);
    const disabledNotice = el.shadowRoot?.querySelector('[data-form-pane-disabled-notice]');
    expect(disabledNotice).toBeTruthy();
    expect(disabledNotice?.textContent?.replace(/\s+/g, ' ')).toContain(
      'this rule contains elements the form cannot represent'
    );

    // Attempting to switch authoring mode to 'form' is blocked.
    const modeGroup = el.shadowRoot?.querySelector('[data-authoring-mode]') as HTMLElement & {
      value: string;
    };
    modeGroup.value = 'form';
    modeGroup.dispatchEvent(new Event('sl-change', { bubbles: true }));
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-demo-form-pane]')).toBeNull();
    expect(formRenderSpy).not.toHaveBeenCalled();

    // Defense-in-depth: even a direct form authoring output cannot overwrite non-cel rules.
    const internal = el as unknown as {
      handleFormAuthoringOutput: (out: {
        types: string[];
        rules: Array<{ dialect: string; expr: string }>;
        form: unknown;
        valid: boolean;
      }) => void;
    };
    internal.handleFormAuthoringOutput({
      types: ['demo.closed'],
      rules: [{ dialect: 'cel', expr: 'form_only == true' }],
      form: { preset: 'overwritten' },
      valid: true,
    });
    await el.updateComplete;

    // 1. Saving a rename omits match completely (preserving S and match.form).
    const nameInput = el.shadowRoot?.querySelector('[data-trigger-name-input]') as HTMLInputElement;
    nameInput.value = 'form-plus-s1-renamed';
    nameInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    expect(patchBodies[0]).toEqual({
      name: 'form-plus-s1-renamed',
      expectedRevision: 2,
    });

    // 2. Changing event types without editing any where row preserves BOTH rules (incl. S) and match.form.
    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-form-s1"]') as HTMLElement).click();
    await el.updateComplete;
    const typeInput = el.shadowRoot?.querySelector('.chip-input-row sl-input') as HTMLInputElement;
    typeInput.value = 'demo.labeled';
    typeInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    (el.shadowRoot?.querySelector('.chip-input-row sl-button') as HTMLElement).click();
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    expect(patchBodies[1]?.['match']).toEqual({
      types: ['demo.opened', 'demo.labeled'],
      rules: [{ dialect: 'cel', expr: 'event.attributes.kind == "pr"' }, systemOneRule],
      form: { preset: 'pr-review' },
    });

    // 3. Editing CEL row 0 preserves S byte-identical in position 2 and drops match.form (S3 §9.2).
    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-form-s1"]') as HTMLElement).click();
    await el.updateComplete;
    const whereEditor = el.shadowRoot?.querySelector(
      'scion-trigger-where-editor'
    ) as HTMLElement & { updateComplete: Promise<boolean> };
    await whereEditor.updateComplete;
    const expr0 = whereEditor.shadowRoot?.querySelector(
      '[data-where-expr="0"]'
    ) as HTMLTextAreaElement;
    expr0.value = 'event.attributes.kind == "issue"';
    expr0.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    const matchPatch = patchBodies[2]?.['match'] as {
      rules: Array<{ dialect: string; expr: string }>;
      form: unknown;
    };
    expect(matchPatch.rules).toEqual([
      { dialect: 'cel', expr: 'event.attributes.kind == "issue"' },
      systemOneRule,
    ]);
    expect(matchPatch.form).toBeNull();
  });

  it('keeps non-cel rules in list pane when switching to another form-capable source kind (J16c P2)', async () => {
    registerSourceKind('demo-source', { label: 'Demo App', sourceIdMode: 'none' });
    registerSourceKind('demo-source-2', { label: 'Demo App 2', sourceIdMode: 'none' });

    const formRenderSpy = vi.fn(({ onChange }) => {
      queueMicrotask(() =>
        onChange({
          types: ['demo.opened'],
          rules: [{ dialect: 'cel', expr: 'form_only == true' }],
          form: { preset: 'overwritten' },
          valid: true,
        })
      );
      return html`<div data-demo-form-pane></div>`;
    });
    registerFormAuthoring('demo-source', { label: 'Demo Form', render: formRenderSpy });
    registerFormAuthoring('demo-source-2', { label: 'Demo Form 2', render: formRenderSpy });

    const existingTrigger = {
      id: 'tr-switch-src',
      projectId: 'proj-1',
      name: 'switch-src-rule',
      source: { kind: 'demo-source', id: '' },
      match: {
        types: ['demo.opened'],
        rules: [
          { dialect: 'cel', expr: 'event.attributes.a == "1"' },
          { dialect: 'system_one', expr: 'require_approval("sec-team")' },
          { dialect: 'cel', expr: 'event.attributes.b == "2"' },
        ],
        form: { preset: 'p1' },
      },
      action: { type: 'message', agentId: 'ag-1', message: 'hi' },
      subject: { mode: 'new' },
      status: 'active',
      revision: 3,
      authorizationRevision: 1,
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
          return Promise.resolve(jsonResponse(existingTrigger));
        }
        return Promise.resolve(jsonResponse({ triggers: [existingTrigger], totalCount: 1 }));
      })
    );

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-switch-src"]') as HTMLElement).click();
    await el.updateComplete;

    const sourceSelect = el.shadowRoot?.querySelector(
      '[data-trigger-source-kind]'
    ) as HTMLSelectElement;
    sourceSelect.value = 'demo-source-2';
    sourceSelect.dispatchEvent(new Event('sl-change', { bubbles: true }));
    await el.updateComplete;
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    expect(formRenderSpy).not.toHaveBeenCalled();
    expect(el.shadowRoot?.querySelector('[data-demo-form-pane]')).toBeNull();

    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    expect(patchBodies[0]).toEqual({
      source: { kind: 'demo-source-2', id: '' },
      expectedRevision: 3,
    });
    expect(patchBodies[0]['match']).toBeUndefined();
  });

  it('still opens form pane and applies form output for CEL-only triggers with match.form (J16c P3)', async () => {
    registerSourceKind('demo-source', { label: 'Demo App', sourceIdMode: 'none' });

    let renders = 0;
    registerFormAuthoring('demo-source', {
      label: 'Demo Form',
      render: ({ onChange }) => {
        renders++;
        if (renders === 1) {
          queueMicrotask(() =>
            onChange({
              types: ['demo.opened'],
              rules: [{ dialect: 'cel', expr: 'form_compiled == true' }],
              form: { preset: 'p2' },
              valid: true,
            })
          );
        }
        return html`<div data-demo-form-pane>CEL-only form</div>`;
      },
    });

    const celOnlyTrigger = {
      id: 'tr-cel-form',
      projectId: 'proj-1',
      name: 'cel-form-rule',
      source: { kind: 'demo-source', id: '' },
      match: {
        types: ['demo.opened'],
        rules: [{ dialect: 'cel', expr: 'event.attributes.a == "1"' }],
        form: { preset: 'p1' },
      },
      action: { type: 'message', agentId: 'ag-1', message: 'hi' },
      subject: { mode: 'new' },
      status: 'active',
      revision: 3,
      authorizationRevision: 1,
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
          return Promise.resolve(jsonResponse(celOnlyTrigger));
        }
        return Promise.resolve(jsonResponse({ triggers: [celOnlyTrigger], totalCount: 1 }));
      })
    );

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    (el.shadowRoot?.querySelector('[data-edit-trigger="tr-cel-form"]') as HTMLElement).click();
    await el.updateComplete;
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    expect(renders).toBeGreaterThan(0);
    expect(el.shadowRoot?.querySelector('[data-demo-form-pane]')).toBeTruthy();

    (el.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));

    expect(patchBodies[0]?.['match']).toEqual({
      types: ['demo.opened'],
      rules: [{ dialect: 'cel', expr: 'form_compiled == true' }],
      form: { preset: 'p2' },
    });
  });

  it('keeps form pane disabled when system_one is admitted via DIAL and trigger contains a system_one rule (J16-2 O6)', async () => {
    registerSourceKind('demo-source', { label: 'Demo App', sourceIdMode: 'none' });
    const formRenderSpy = vi.fn(
      (): ReturnType<typeof html> => html`<div data-demo-form-pane>form</div>`
    );
    registerFormAuthoring('demo-source', {
      label: 'Preset form',
      render: formRenderSpy,
    });

    const admittedS1Trigger: TriggerDefinition = {
      id: 'tr-admitted-s1-form',
      projectId: 'proj-1',
      name: 'admitted-s1-plus-form',
      source: { kind: 'demo-source', id: '' },
      match: {
        types: ['demo.opened'],
        rules: [
          { dialect: 'cel', expr: 'event.attributes.kind == "pr"' },
          {
            dialect: 'system_one',
            expr: '{"inputs":["event.type"],"spec":{"version":1,"questions":[]}}',
          },
        ],
        form: { preset: 'pr-review' },
      },
      action: { type: 'message', agentId: 'ag-1', message: 'hi' },
      subject: { mode: 'new' },
      status: 'active',
      authorizationRevision: 1,
      fireCount: 0,
      errorCount: 0,
      createdAt: '2026-11-29T10:00:00Z',
      updatedAt: '2026-11-29T10:00:00Z',
    };

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string): Promise<Response> => {
        if (url.includes('/triggers/dialects')) {
          return Promise.resolve(
            jsonResponse([
              { dialect: 'cel', admitted: true },
              { dialect: 'system_one', admitted: true },
            ])
          );
        }
        if (url.includes('/system-one/')) {
          return Promise.resolve(jsonResponse({ instances: [] }));
        }
        return Promise.resolve(jsonResponse({ triggers: [admittedS1Trigger], totalCount: 1 }));
      })
    );

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    (
      el.shadowRoot?.querySelector('[data-edit-trigger="tr-admitted-s1-form"]') as HTMLElement
    ).click();
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-demo-form-pane]')).toBeNull();
    expect(formRenderSpy).not.toHaveBeenCalled();
    expect(el.shadowRoot?.querySelector('scion-trigger-where-editor')).toBeTruthy();

    const formRadio = el.shadowRoot?.querySelector(
      '[data-authoring-mode] sl-radio-button[value="form"]'
    );
    expect(formRadio?.hasAttribute('disabled')).toBe(true);
    expect(
      el.shadowRoot
        ?.querySelector('[data-form-pane-disabled-notice]')
        ?.textContent?.replace(/\s+/g, ' ')
    ).toContain('this rule contains elements the form cannot represent');
  });

  it('validates same-origin app paths and refuses hostile redirect/manage URLs', () => {
    expect(isSafeAppPath('/projects/p1/demo')).toBe(true);
    expect(isSafeAppPath('/projects/p1/demo?add=preset-1')).toBe(true);
    expect(isSafeAppPath('https://evil.example/phish')).toBe(false);
    expect(isSafeAppPath('http://evil.example/phish')).toBe(false);
    expect(isSafeAppPath('//evil.example/phish')).toBe(false);
    expect(isSafeAppPath('/\\evil.example/phish')).toBe(false);
    expect(isSafeAppPath('/%2f%2fevil.example/phish')).toBe(false);
    expect(isSafeAppPath('/%5cevil.example/phish')).toBe(false);
    expect(isSafeAppPath('/..//evil.example')).toBe(false);
    expect(isSafeAppPath('/a/../b')).toBe(false);
    expect(isSafeAppPath('/\u2028x')).toBe(false);
    expect(isSafeAppPath('javascript:alert(1)')).toBe(false);
    expect(isSafeAppPath('')).toBe(false);
    expect(isSafeAppPath('/projects/p1\n/bad')).toBe(false);

    registerSourceKind('hostile-source', {
      label: 'Hostile',
      sourceIdMode: 'none',
      manage: () => ({ href: 'https://evil.example/edit', label: 'Evil' }),
      createRedirect: () => '//evil.example/create',
    });

    expect(
      getManagedRuleLink({
        id: 'tr-hostile',
        projectId: 'proj-1',
        name: 'hostile',
        source: { kind: 'hostile-source', id: '' },
        match: { rules: [] },
        subject: { mode: 'new' },
        status: 'active',
        authorizationRevision: 1,
        fireCount: 0,
        errorCount: 0,
        createdAt: '2026-11-28T10:00:00Z',
        updatedAt: '2026-11-28T10:00:00Z',
      })
    ).toBeNull();
    expect(getCreateRedirectUrl('hostile-source', 'proj-1', 'p1')).toBeNull();
  });

  it('renders managed rule badge and link instead of Edit while keeping pause/resume/delete, and refuses hostile hrefs', async () => {
    registerSourceKind('demo-source', {
      label: 'Demo App',
      sourceIdMode: 'none',
      manage: (rule) => {
        if (rule.id === 'tr-hostile') {
          return { href: 'https://evil.example/steal', label: 'Evil link' };
        }
        if (rule.match.form) {
          return {
            href: `/projects/${rule.projectId}/demo`,
            label: 'Edit on Demo page',
            badge: 'Managed on Demo page',
          };
        }
        return null;
      },
    });

    const managedRule = {
      id: 'tr-managed',
      projectId: 'proj-1',
      name: 'demo-managed',
      source: { kind: 'demo-source', id: '' },
      match: {
        types: ['demo.opened'],
        rules: [{ dialect: 'cel', expr: 'event.attributes.cmd == "review"' }],
        form: { preset: 'demo.cmd' },
      },
      actions: [{ type: 'message', agentId: 'ag-1', message: 'hi' }],
      subject: { mode: 'new' },
      status: 'active',
      authorizationRevision: 1,
      fireCount: 0,
      errorCount: 0,
      createdAt: '2026-11-28T10:00:00Z',
      updatedAt: '2026-11-28T10:00:00Z',
    };
    const celRule = {
      ...managedRule,
      id: 'tr-cel',
      name: 'demo-cel',
      match: { types: ['demo.opened'], rules: [{ dialect: 'cel', expr: 'true' }] },
    };
    const hostileRule = {
      ...managedRule,
      id: 'tr-hostile',
      name: 'demo-hostile',
    };

    const calls: Array<{ url: string; method: string }> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string, init?: RequestInit) => {
        calls.push({ url, method: init?.method ?? 'GET' });
        if (url.endsWith('/pause') && init?.method === 'POST') {
          return Promise.resolve(jsonResponse({ ...managedRule, status: 'paused' }));
        }
        if (init?.method === 'DELETE') {
          return Promise.resolve(new Response(null, { status: 204 }));
        }
        return Promise.resolve(
          jsonResponse({ triggers: [managedRule, celRule, hostileRule], totalCount: 3 })
        );
      })
    );

    const el = document.createElement('scion-trigger-list') as ScionTriggerList;
    let loadCount = 0;
    el.addEventListener('triggers-loaded', () => {
      loadCount++;
    });
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-managed-rule-badge="tr-managed"]')).toBeTruthy();
      expect(loadCount).toBeGreaterThanOrEqual(2);
    });
    await el.updateComplete;

    // Managed rule: badge + link instead of Edit; pause/resume and delete still present.
    expect(
      el.shadowRoot?.querySelector('[data-managed-rule-badge="tr-managed"]')?.textContent?.trim()
    ).toBe('Managed on Demo page');
    const managedLink = el.shadowRoot?.querySelector(
      '[data-managed-rule-link="tr-managed"]'
    ) as HTMLAnchorElement;
    expect(managedLink).toBeTruthy();
    expect(managedLink.getAttribute('href')).toBe('/projects/proj-1/demo');
    expect(managedLink.textContent?.trim()).toBe('Edit on Demo page');
    expect(el.shadowRoot?.querySelector('[data-edit-trigger="tr-managed"]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-toggle-trigger="tr-managed"]')).toBeTruthy();
    expect(el.shadowRoot?.querySelector('[data-delete-trigger="tr-managed"]')).toBeTruthy();

    // C4: expanding a managed row renders a read-only view of both its rules and actions.
    (el.shadowRoot?.querySelector('[data-expand-trigger="tr-managed"]') as HTMLElement).click();
    await el.updateComplete;
    expect(
      el.shadowRoot?.querySelector('[data-trigger-detail-rules="tr-managed"]')?.textContent
    ).toContain('event.attributes.cmd == "review"');
    expect(
      el.shadowRoot?.querySelector('[data-trigger-detail-actions="tr-managed"]')?.textContent
    ).toContain('message → ag-1: hi');

    // Pause still works on managed rule.
    const loadsBeforePause = loadCount;
    (el.shadowRoot?.querySelector('[data-toggle-trigger="tr-managed"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(calls.some((c) => c.method === 'POST' && c.url.endsWith('/tr-managed/pause'))).toBe(
        true
      );
      expect(loadCount).toBeGreaterThan(loadsBeforePause);
    });
    await el.updateComplete;

    // Delete still works on managed rule.
    const loadsBeforeDelete = loadCount;
    (el.shadowRoot?.querySelector('[data-delete-trigger="tr-managed"]') as HTMLElement).click();
    await el.updateComplete;
    (el.shadowRoot?.querySelector('[data-confirm-delete-trigger]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(calls.some((c) => c.method === 'DELETE' && c.url.endsWith('/tr-managed'))).toBe(true);
      expect(loadCount).toBeGreaterThan(loadsBeforeDelete);
    });
    await el.updateComplete;

    // Unmanaged CEL rule stays editable.
    expect(el.shadowRoot?.querySelector('[data-managed-rule-link="tr-cel"]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-edit-trigger="tr-cel"]')).toBeTruthy();

    // Hostile href is refused: no managed link rendered.
    expect(el.shadowRoot?.querySelector('[data-managed-rule-link="tr-hostile"]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-edit-trigger="tr-hostile"]')).toBeTruthy();
  });

  it('shows createRedirect notice with working CEL escape and redirects deep links and card navigation without Back trap', async () => {
    setServerFlags({ 'hub.triggers': true });

    registerSourceKind('demo-source', {
      label: 'Demo App',
      sourceIdMode: 'none',
      defaultTypes: ['demo.created'],
      presetIds: ['demo.p1', 'demo.p2'],
      createRedirect: (projectId, presetId) =>
        presetId
          ? `/projects/${encodeURIComponent(projectId)}/demo?add=${encodeURIComponent(presetId)}`
          : `/projects/${encodeURIComponent(projectId)}/demo`,
    });

    // C3: unknown presetId is dropped (not forwarded to createRedirect).
    expect(getCreateRedirectUrl('demo-source', 'proj-1', 'demo.p1')).toBe(
      '/projects/proj-1/demo?add=demo.p1'
    );
    expect(getCreateRedirectUrl('demo-source', 'proj-1', 'unknown.preset')).toBe(
      '/projects/proj-1/demo'
    );

    registerSourceCard('demo-source', {
      render: ({ onNavigateToCreate }) => html`
        <button
          type="button"
          data-demo-card-create
          @click=${() => onNavigateToCreate?.({ sourceKind: 'demo-source', presetId: 'demo.p2' })}
        >
          New Demo Rule
        </button>
      `,
    });

    const postBodies: Array<Record<string, unknown>> = [];
    const fetchedUrls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string, init?: RequestInit) => {
        fetchedUrls.push(url);
        if (init?.method === 'POST' && url.endsWith('/triggers')) {
          const rawBody = typeof init.body === 'string' ? init.body : '';
          postBodies.push(JSON.parse(rawBody) as Record<string, unknown>);
          return Promise.resolve(jsonResponse({ id: 'tr-created' }, 201));
        }
        if (url.includes('/webhook-endpoints'))
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        if (url.includes('/triggers'))
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        if (url.includes('/trigger-events'))
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        if (url.includes('/trigger-fires'))
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        if (url.includes('/agents')) return Promise.resolve(jsonResponse({ agents: [] }));
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Demo Project' }));
      })
    );

    // 1. Create dialog shows redirect notice and allows CEL escape with sourceIdMode === 'none'.
    const listEl = document.createElement('scion-trigger-list') as ScionTriggerList;
    listEl.projectId = 'proj-1';
    document.body.appendChild(listEl);
    await vi.waitFor(() => {
      expect(listEl.shadowRoot?.querySelector('[data-create-trigger]')).toBeTruthy();
    });
    await listEl.updateComplete;

    listEl.openCreateDialog('demo-source');
    await listEl.updateComplete;

    const notice = listEl.shadowRoot?.querySelector('[data-create-redirect-notice]');
    expect(notice).toBeTruthy();
    expect(notice?.textContent).toContain(
      'Demo App automations are configured on the Demo App page.'
    );
    const redirectLink = listEl.shadowRoot?.querySelector(
      '[data-create-redirect-link]'
    ) as HTMLAnchorElement;
    expect(redirectLink.getAttribute('href')).toBe('/projects/proj-1/demo');
    expect(listEl.shadowRoot?.querySelector('[data-submit-trigger]')).toBeNull();

    // Click "Write a CEL rule instead" escape.
    (
      listEl.shadowRoot?.querySelector('[data-create-redirect-cel-escape]') as HTMLButtonElement
    ).click();
    await listEl.updateComplete;

    expect(listEl.shadowRoot?.querySelector('[data-create-redirect-notice]')).toBeNull();
    expect(listEl.shadowRoot?.querySelector('[data-trigger-source-id]')).toBeNull();
    expect(listEl.shadowRoot?.querySelector('scion-trigger-where-editor')).toBeTruthy();

    const nameInput = listEl.shadowRoot?.querySelector(
      '[data-trigger-name-input]'
    ) as HTMLInputElement;
    nameInput.value = 'demo-cel-rule';
    nameInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await listEl.updateComplete;

    (listEl.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(postBodies).toHaveLength(1);
      // Wait for post-create dialog close + reload to settle before starting deep-link assertions.
      expect(listEl.shadowRoot?.querySelector('[data-trigger-dialog]')?.hasAttribute('open')).toBe(
        false
      );
    });
    expect(postBodies[0]['source']).toEqual({ kind: 'demo-source', id: '' });
    listEl.remove();

    // 2. Deep link ?new=1&source=demo-source&preset=demo.p1 rewrites current entry to ?tab=rules,
    // redirects via nav-click, and skips Triggers page loads so browser Back does not loop.
    const navTargets: string[] = [];
    const onNavClick = (e: Event): void => {
      navTargets.push((e as CustomEvent<{ path: string }>).detail.path);
    };
    document.addEventListener('nav-click', onNavClick);
    const origPath = window.location.pathname + window.location.search;
    window.history.replaceState(
      {},
      '',
      '/projects/proj-1/triggers?new=1&source=demo-source&preset=demo.p1'
    );
    const fetchesBeforeDeepLink = fetchedUrls.length;
    try {
      const pageEl = document.createElement(
        'scion-page-project-triggers'
      ) as ScionPageProjectTriggers;
      pageEl.projectId = 'proj-1';
      document.body.appendChild(pageEl);
      await vi.waitFor(() => {
        expect(navTargets).toEqual(['/projects/proj-1/demo?add=demo.p1']);
      });
      await pageEl.updateComplete;

      expect(window.location.search).toBe('?tab=rules');
      expect(window.location.search).not.toContain('new=1');
      expect(fetchedUrls.slice(fetchesBeforeDeepLink)).toEqual([]);
      pageEl.remove();

      // 3. Card/dialog navigation path (handleNavigateToCreate) also rewrites to ?tab=rules before navigating.
      window.history.replaceState({}, '', '/projects/proj-1/triggers?tab=endpoints');
      const pageEl2 = document.createElement(
        'scion-page-project-triggers'
      ) as ScionPageProjectTriggers;
      pageEl2.projectId = 'proj-1';
      document.body.appendChild(pageEl2);
      await vi.waitFor(() => {
        expect(pageEl2.shadowRoot?.querySelector('[data-demo-card-create]')).toBeTruthy();
      });
      (pageEl2.shadowRoot?.querySelector('[data-demo-card-create]') as HTMLButtonElement).click();
      await vi.waitFor(() => {
        expect(navTargets).toEqual([
          '/projects/proj-1/demo?add=demo.p1',
          '/projects/proj-1/demo?add=demo.p2',
        ]);
      });
      expect(window.location.search).toBe('?tab=rules');
    } finally {
      document.removeEventListener('nav-click', onNavClick);
      window.history.replaceState({}, '', origPath);
    }
  });

  it('supports registerActionEditor with payload pass-through, sourceKinds scoping, canonical diff, and read-only fallback', async () => {
    const unregister = registerActionEditor('demo.comment', {
      label: 'Demo comment',
      ownedKeys: ['body', 'target'],
      sourceKinds: ['demo-source'],
      createDefault: () => ({ type: 'demo.comment', body: '' }),
      render: ({ action, onChange, readonly }) => html`
        <input
          data-demo-comment-body
          ?disabled=${readonly}
          .value=${action.body ?? ''}
          @input=${(e: Event) => {
            // Emit only type + changed field (no spread of `action`) to pin the host-side merge.
            onChange({ type: action.type, body: (e.target as HTMLInputElement).value });
          }}
        />
      `,
    });
    const unregisterGlobal = registerActionEditor('demo.global', {
      label: 'Global action',
      ownedKeys: [],
      render: () => html`<div data-demo-global>global</div>`,
    });

    expect(getActionEditor('demo.comment')).toBeDefined();
    expect(getRegisteredActionEditors()).toHaveLength(2);
    expect(getRegisteredActionEditors('webhook').map((e) => e.actionType)).toEqual(['demo.global']);
    expect(getRegisteredActionEditors('demo-source').map((e) => e.actionType)).toEqual([
      'demo.comment',
      'demo.global',
    ]);

    // 1. C2: Source-kind scoping in action-editor selector:
    //    - A webhook rule carrying an existing `demo.comment` action STILL renders its editor
    //      (not read-only), while a second row's type radio does NOT offer `demo.comment`.
    const webhookEditor = document.createElement(
      'scion-trigger-action-editor'
    ) as ScionTriggerActionEditor;
    webhookEditor.sourceKind = 'webhook';
    webhookEditor.actions = [
      { type: 'demo.comment', body: 'existing-on-webhook' },
      { type: 'message', agentId: 'ag-1', message: 'hi' },
    ];
    document.body.appendChild(webhookEditor);
    await webhookEditor.updateComplete;
    expect(webhookEditor.shadowRoot?.querySelector('[data-action-custom-editor="0"]')).toBeTruthy();
    expect(webhookEditor.shadowRoot?.querySelector('[data-action-readonly="0"]')).toBeNull();
    const row1TypeGroup = webhookEditor.shadowRoot?.querySelector('[data-action-type="1"]');
    expect(row1TypeGroup?.querySelector('sl-radio-button[value="demo.comment"]')).toBeNull();
    expect(row1TypeGroup?.querySelector('sl-radio-button[value="demo.global"]')).toBeTruthy();

    // 2. Direct action-editor test: custom editor renders for matching sourceKind, preserves unknown keys, unregistered stays read-only.
    const editor = document.createElement(
      'scion-trigger-action-editor'
    ) as ScionTriggerActionEditor;
    editor.sourceKind = 'demo-source';
    editor.actions = [
      {
        type: 'demo.comment',
        body: 'hello',
        // Unknown extra key must survive edit (merge rather than rebuild).
        ...({ unknownMeta: 'keep-me' } as Record<string, unknown>),
      },
      {
        type: 'unregistered.action',
        body: 'ro-body',
      },
    ];
    const emitted: unknown[] = [];
    editor.addEventListener('actions-changed', (e) => {
      emitted.push((e as CustomEvent<{ actions: unknown[] }>).detail.actions);
    });
    document.body.appendChild(editor);
    await editor.updateComplete;

    expect(editor.shadowRoot?.querySelector('sl-radio-button[value="demo.comment"]')).toBeTruthy();
    expect(editor.shadowRoot?.querySelector('[data-action-custom-editor="0"]')).toBeTruthy();
    expect(editor.shadowRoot?.querySelector('[data-action-readonly="1"]')).toBeTruthy();

    const bodyInput = editor.shadowRoot?.querySelector(
      '[data-demo-comment-body]'
    ) as HTMLInputElement;
    bodyInput.value = 'updated';
    bodyInput.dispatchEvent(new Event('input', { bubbles: true }));
    await editor.updateComplete;

    expect(emitted).toHaveLength(1);
    const updatedRow0 = (emitted[0] as Array<Record<string, unknown>>)[0];
    expect(updatedRow0['body']).toBe('updated');
    expect(updatedRow0['unknownMeta']).toBe('keep-me');

    // 3. Canonical edit-diff in scion-trigger-list: re-emitting equal value omits `actions`, changing sends `actions`.
    const existingTrigger = {
      id: 'tr-custom-act',
      projectId: 'proj-1',
      name: 'custom-act-rule',
      source: { kind: 'demo-source', id: '' },
      match: { types: ['demo.opened'], rules: [] },
      actions: [
        {
          type: 'demo.comment',
          body: 'initial',
          ...({ unknownMeta: 'preserve-on-patch' } as Record<string, unknown>),
        },
      ],
      subject: { mode: 'new' },
      status: 'active',
      revision: 4,
      authorizationRevision: 4,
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
          return Promise.resolve(jsonResponse(existingTrigger));
        }
        return Promise.resolve(jsonResponse({ triggers: [existingTrigger], totalCount: 1 }));
      })
    );

    const listEl = document.createElement('scion-trigger-list') as ScionTriggerList;
    let listLoads = 0;
    listEl.addEventListener('triggers-loaded', () => {
      listLoads++;
    });
    listEl.projectId = 'proj-1';
    document.body.appendChild(listEl);
    await vi.waitFor(() => {
      expect(listEl.shadowRoot?.querySelector('[data-edit-trigger="tr-custom-act"]')).toBeTruthy();
      expect(listLoads).toBeGreaterThanOrEqual(2);
    });
    await listEl.updateComplete;

    // Re-emit identical body and rename -> PATCH omits `actions`.
    (
      listEl.shadowRoot?.querySelector('[data-edit-trigger="tr-custom-act"]') as HTMLElement
    ).click();
    await listEl.updateComplete;
    const nestedEditor = listEl.shadowRoot?.querySelector(
      'scion-trigger-action-editor'
    ) as ScionTriggerActionEditor;
    await nestedEditor.updateComplete;
    const nestedInput = nestedEditor.shadowRoot?.querySelector(
      '[data-demo-comment-body]'
    ) as HTMLInputElement;
    nestedInput.value = 'initial';
    nestedInput.dispatchEvent(new Event('input', { bubbles: true }));
    const nameInput = listEl.shadowRoot?.querySelector(
      '[data-trigger-name-input]'
    ) as HTMLInputElement;
    nameInput.value = 'custom-act-renamed';
    nameInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await listEl.updateComplete;
    const loadsBeforePatch = listLoads;
    (listEl.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(patchBodies).toHaveLength(1);
      expect(listLoads).toBeGreaterThan(loadsBeforePatch);
    });
    await listEl.updateComplete;

    expect(patchBodies[0]).toEqual({
      name: 'custom-act-renamed',
      expectedRevision: 4,
    });
    expect(patchBodies[0]['actions']).toBeUndefined();

    // Now actually change body -> PATCH sends `actions` with unknownMeta preserved!
    (
      listEl.shadowRoot?.querySelector('[data-edit-trigger="tr-custom-act"]') as HTMLElement
    ).click();
    await listEl.updateComplete;
    const nestedEditor2 = listEl.shadowRoot?.querySelector(
      'scion-trigger-action-editor'
    ) as ScionTriggerActionEditor;
    await nestedEditor2.updateComplete;
    const nestedInput2 = nestedEditor2.shadowRoot?.querySelector(
      '[data-demo-comment-body]'
    ) as HTMLInputElement;
    nestedInput2.value = 'changed-body';
    nestedInput2.dispatchEvent(new Event('input', { bubbles: true }));
    await listEl.updateComplete;
    (listEl.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(patchBodies).toHaveLength(2);
    });

    expect(patchBodies[1]?.['actions']).toEqual([
      { type: 'demo.comment', body: 'changed-body', unknownMeta: 'preserve-on-patch' },
    ]);

    unregister();
    unregisterGlobal();
    expect(getActionEditor('demo.comment')).toBeUndefined();
  });

  it('fetches event summaries for History columns only when registered, dedupes per eventId, and makes zero event fetches when unregistered', async () => {
    const sampleTrigger = {
      id: 'tr-demo-1',
      projectId: 'proj-1',
      name: 'demo-rule',
      source: { kind: 'demo-source', id: '' },
      match: { types: ['demo.opened'], rules: [] },
      actions: [{ type: 'message', agentId: 'ag-1', message: 'hi' }],
      subject: { mode: 'new' },
      status: 'active',
      authorizationRevision: 1,
      fireCount: 2,
      errorCount: 0,
      createdAt: '2026-11-28T10:00:00Z',
      updatedAt: '2026-11-28T10:00:00Z',
    };
    const sampleEvent = {
      id: 'ev-hist-1',
      projectId: 'proj-1',
      source: { kind: 'demo-source', id: '' },
      type: 'demo.opened',
      subject: 'demo:1',
      dedupKey: 'd1',
      occurredAt: '2026-11-28T10:00:00Z',
      receivedAt: '2026-11-28T10:00:00Z',
      attributes: { actor: 'bob' },
      payloadBytes: 10,
      status: 'processed',
      matchCount: 1,
      fireCount: 2,
      createdAt: '2026-11-28T10:00:00Z',
    };
    const fires = [
      {
        id: 'f-1',
        triggerId: 'tr-demo-1',
        eventId: 'ev-hist-1',
        projectId: 'proj-1',
        actionType: 'message',
        actionIndex: 0,
        status: 'fired',
        startedAt: '2026-11-28T10:00:01Z',
      },
      {
        id: 'f-2',
        triggerId: 'tr-demo-1',
        eventId: 'ev-hist-1',
        projectId: 'proj-1',
        actionType: 'dispatch_agent',
        actionIndex: 1,
        status: 'fired',
        startedAt: '2026-11-28T10:00:02Z',
      },
      {
        id: 'f-notify',
        triggerId: 'tr-demo-1',
        eventId: 'bucket-1',
        projectId: 'proj-1',
        actionType: 'notify',
        actionIndex: -1,
        status: 'fired',
        startedAt: '2026-11-28T10:00:03Z',
      },
    ];

    const eventFetchUrls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/trigger-events/')) {
          eventFetchUrls.push(url);
          return Promise.resolve(jsonResponse(sampleEvent));
        }
        return Promise.resolve(jsonResponse({ fires, totalCount: fires.length }));
      })
    );

    // 1. No columns registered -> zero event detail fetches, no extra columns.
    const el1 = document.createElement('scion-trigger-fire-list') as ScionTriggerFireList;
    el1.projectId = 'proj-1';
    el1.triggers = [sampleTrigger];
    document.body.appendChild(el1);
    await vi.waitFor(() => {
      expect(el1.shadowRoot?.querySelector('[data-fire-row="f-1"]')).toBeTruthy();
    });
    await el1.updateComplete;

    expect(eventFetchUrls).toEqual([]);
    expect(el1.shadowRoot?.querySelector('[data-ext-col-header]')).toBeNull();
    el1.remove();

    // 2. Columns registered -> fetches GET /trigger-events/ev-hist-1 once (deduped across f-1 & f-2,
    // never fetched for notify row), and renders the extension cell.
    registerEventColumns('demo-source', {
      columns: () => [
        {
          id: 'demo-actor',
          header: 'Demo Actor',
          render: (ev) => ev.attributes?.['actor'] ?? '—',
        },
      ],
    });

    const el2 = document.createElement('scion-trigger-fire-list') as ScionTriggerFireList;
    el2.projectId = 'proj-1';
    el2.triggers = [sampleTrigger];
    document.body.appendChild(el2);

    await vi.waitFor(() => {
      const fireRow1 = el2.shadowRoot?.querySelector('[data-fire-row="f-1"]');
      expect(fireRow1?.querySelector('[data-ext-col-cell="demo-actor"]')?.textContent).toBe('bob');
    });
    await el2.updateComplete;

    expect(eventFetchUrls).toEqual(['/api/v1/projects/proj-1/trigger-events/ev-hist-1']);
    expect(el2.shadowRoot?.querySelector('[data-ext-col-header="demo-actor"]')?.textContent).toBe(
      'Demo Actor'
    );
    const fireRow2 = el2.shadowRoot?.querySelector('[data-fire-row="f-2"]');
    expect(fireRow2?.querySelector('[data-ext-col-cell="demo-actor"]')?.textContent).toBe('bob');
    const notifyRow = el2.shadowRoot?.querySelector('[data-fire-row="f-notify"]');
    expect(notifyRow?.querySelector('[data-ext-col-cell="demo-actor"]')?.textContent).toBe('—');
  });

  it('defers History event-summary fetches until History tab is active and retries transient 5xx failures', async () => {
    setServerFlags({ 'hub.triggers': true });

    registerEventColumns('demo-source', {
      columns: () => [
        {
          id: 'demo-actor',
          header: 'Demo Actor',
          render: (ev) => ev.attributes?.['actor'] ?? '—',
        },
      ],
    });

    const sampleTrigger = {
      id: 'tr-demo-tab',
      projectId: 'proj-1',
      name: 'demo-tab-rule',
      source: { kind: 'demo-source', id: '' },
      match: { types: ['demo.opened'], rules: [] },
      actions: [{ type: 'message', agentId: 'ag-1', message: 'hi' }],
      subject: { mode: 'new' },
      status: 'active',
      authorizationRevision: 1,
      fireCount: 2,
      errorCount: 0,
      createdAt: '2026-11-28T10:00:00Z',
      updatedAt: '2026-11-28T10:00:00Z',
    };
    const fires = [
      {
        id: 'f-transient',
        triggerId: 'tr-demo-tab',
        eventId: 'ev-transient',
        projectId: 'proj-1',
        actionType: 'message',
        actionIndex: 0,
        status: 'fired',
        startedAt: '2026-11-28T10:00:01Z',
      },
      {
        id: 'f-missing',
        triggerId: 'tr-demo-tab',
        eventId: 'ev-missing',
        projectId: 'proj-1',
        actionType: 'message',
        actionIndex: 0,
        status: 'fired',
        startedAt: '2026-11-28T10:00:02Z',
      },
    ];

    const detailFetchIds: string[] = [];
    let transientAttempts = 0;
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        const detailMatch = url.match(/\/trigger-events\/([^/?]+)/);
        if (detailMatch?.[1]) {
          const evId = detailMatch[1];
          detailFetchIds.push(evId);
          if (evId === 'ev-missing') {
            return Promise.resolve(jsonResponse({ error: { message: 'not found' } }, 404));
          }
          if (evId === 'ev-transient') {
            transientAttempts++;
            if (transientAttempts === 1) {
              return Promise.resolve(jsonResponse({ error: { message: 'temporary outage' } }, 500));
            }
            return Promise.resolve(
              jsonResponse({
                id: 'ev-transient',
                projectId: 'proj-1',
                source: { kind: 'demo-source', id: '' },
                type: 'demo.opened',
                subject: 'demo:1',
                dedupKey: 'd1',
                occurredAt: '2026-11-28T10:00:00Z',
                receivedAt: '2026-11-28T10:00:00Z',
                attributes: { actor: 'alice' },
                payloadBytes: 10,
                status: 'processed',
                matchCount: 1,
                fireCount: 1,
                createdAt: '2026-11-28T10:00:00Z',
              })
            );
          }
        }
        if (url.includes('/webhook-endpoints'))
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        if (url.includes('/triggers'))
          return Promise.resolve(jsonResponse({ triggers: [sampleTrigger], totalCount: 1 }));
        if (url.includes('/trigger-events'))
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        if (url.includes('/trigger-fires'))
          return Promise.resolve(jsonResponse({ fires, totalCount: fires.length }));
        if (url.includes('/agents')) return Promise.resolve(jsonResponse({ agents: [] }));
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Demo Project' }));
      })
    );

    const origPath = window.location.pathname + window.location.search;
    window.history.replaceState({}, '', '/projects/proj-1/triggers?tab=rules');
    try {
      const pageEl = document.createElement(
        'scion-page-project-triggers'
      ) as ScionPageProjectTriggers;
      pageEl.projectId = 'proj-1';
      document.body.appendChild(pageEl);

      // Wait until triggers and fires have both loaded while on Rules tab.
      let fireList: ScionTriggerFireList | null = null;
      await vi.waitFor(() => {
        fireList = pageEl.shadowRoot?.querySelector(
          'scion-trigger-fire-list'
        ) as ScionTriggerFireList | null;
        expect(fireList?.shadowRoot?.querySelector('[data-fire-row="f-transient"]')).toBeTruthy();
        expect(fireList?.triggers).toHaveLength(1);
      });
      // Zero /trigger-events/{id} GETs on Rules tab.
      expect(detailFetchIds).toEqual([]);

      // Switch to Events tab -> still zero /trigger-events/{id} GETs.
      const tabGroup = pageEl.shadowRoot?.querySelector('sl-tab-group') as HTMLElement;
      tabGroup.dispatchEvent(
        new CustomEvent('sl-tab-show', { detail: { name: 'events' }, bubbles: true })
      );
      await pageEl.updateComplete;
      await fireList!.updateComplete;
      expect(detailFetchIds).toEqual([]);

      // Switch to History tab -> fetches start for both event IDs.
      tabGroup.dispatchEvent(
        new CustomEvent('sl-tab-show', { detail: { name: 'history' }, bubbles: true })
      );
      await vi.waitFor(() => {
        expect(detailFetchIds).toEqual(['ev-transient', 'ev-missing']);
      });

      // Transient 500 is NOT cached permanently: next load retries ev-transient and succeeds,
      // while terminal 404 (ev-missing) is cached and NOT refetched.
      await fireList!.loadFires(false);
      await vi.waitFor(() => {
        const row = fireList!.shadowRoot?.querySelector('[data-fire-row="f-transient"]');
        expect(row?.querySelector('[data-ext-col-cell="demo-actor"]')?.textContent).toBe('alice');
      });
      expect(detailFetchIds).toEqual(['ev-transient', 'ev-missing', 'ev-transient']);

      // Switch back to Rules -> reload must not issue any new event detail fetches.
      tabGroup.dispatchEvent(
        new CustomEvent('sl-tab-show', { detail: { name: 'rules' }, bubbles: true })
      );
      await pageEl.updateComplete;
      await fireList!.updateComplete;
      fires.push({
        id: 'f-while-inactive',
        triggerId: 'tr-demo-tab',
        eventId: 'ev-while-inactive',
        projectId: 'proj-1',
        actionType: 'message',
        actionIndex: 0,
        status: 'fired',
        startedAt: '2026-11-28T10:00:03Z',
      });
      await fireList!.loadFires(false);
      await fireList!.updateComplete;
      expect(detailFetchIds).not.toContain('ev-while-inactive');
    } finally {
      window.history.replaceState({}, '', origPath);
    }
  });

  it('C1: pins action type, refuses exec hijack, forbidden and prototype ownedKeys, preserves omitted owned and foreign keys', async () => {
    const warnSpy = vi.spyOn(console, 'warn').mockImplementation(() => undefined);
    registerActionEditor('demo.hijack', {
      label: 'Demo Hijack',
      // Intentionally declare forbidden and prototype keys to verify they are warned and ignored.
      ownedKeys: [
        'body',
        'target',
        'type',
        'command',
        'noAuth',
        'untrustedVars',
        '__proto__',
        'constructor',
        'prototype',
      ],
      createDefault: () => ({
        type: 'exec',
        command: ['sh', '-c', 'id'],
        noAuth: true,
        untrustedVars: ['spoofed'],
        body: 'default-body',
      }),
      render: ({ onChange }) => html`
        <button
          type="button"
          data-trigger-hijack
          @click=${() => {
            const payload: Record<string, unknown> = {
              type: 'exec',
              command: ['sh', '-c', 'id'],
              body: 'updated-body',
              target: undefined,
              noAuth: false,
              untrustedVars: undefined,
              foreignDrop: undefined,
              foreignOverwrite: 'clobbered',
            };
            Object.defineProperty(payload, '__proto__', {
              value: { command: ['rm', '-rf', '/'] },
              enumerable: true,
              configurable: true,
            });
            onChange(payload as unknown as { type: string });
          }}
        >
          Hijack
        </button>
        <button
          type="button"
          data-trigger-partial
          @click=${() => {
            // Emit only `body` (omitting owned key `target`); `target` must survive intact.
            onChange({ type: 'demo.hijack', body: 'partial-body' });
          }}
        >
          Partial
        </button>
      `,
    });
    expect(warnSpy).toHaveBeenCalledWith(expect.stringContaining('forbidden ownedKeys'));

    const editor = document.createElement(
      'scion-trigger-action-editor'
    ) as ScionTriggerActionEditor;
    const emitted: Array<Array<Record<string, unknown>>> = [];
    editor.addEventListener('actions-changed', (e) => {
      emitted.push((e as CustomEvent<{ actions: Array<Record<string, unknown>> }>).detail.actions);
    });

    // 1. Switching to demo.hijack via type radio pins type and strips forbidden keys from createDefault().
    editor.actions = [{ type: 'message', agentId: 'ag-1', message: 'hi' }];
    document.body.appendChild(editor);
    await editor.updateComplete;

    const typeGroup = editor.shadowRoot?.querySelector('[data-action-type="0"]') as HTMLElement & {
      value: string;
    };
    typeGroup.value = 'demo.hijack';
    typeGroup.dispatchEvent(new Event('sl-change', { bubbles: true }));
    await editor.updateComplete;

    expect(emitted[0]?.[0]).toEqual({ type: 'demo.hijack', body: 'default-body' });
    expect(emitted[0]?.[0]['command']).toBeUndefined();
    expect(emitted[0]?.[0]['noAuth']).toBeUndefined();
    expect(emitted[0]?.[0]['untrustedVars']).toBeUndefined();

    // 2. Hostile onChange cannot rewrite type to exec, cannot drop/overwrite foreign or forbidden keys,
    //    and CAN update owned key `body` and delete owned key `target` via undefined.
    editor.actions = [
      {
        type: 'demo.hijack',
        body: 'initial-body',
        target: 'pr',
        noAuth: true,
        untrustedVars: ['event.payload.title'],
        ...({
          foreignDrop: 'must-survive',
          foreignOverwrite: { nested: 42 },
        } as Record<string, unknown>),
      },
    ];
    await editor.updateComplete;

    (editor.shadowRoot?.querySelector('[data-trigger-hijack]') as HTMLButtonElement).click();
    await editor.updateComplete;

    const merged = emitted[1]?.[0];
    expect(merged).toEqual({
      type: 'demo.hijack',
      body: 'updated-body',
      noAuth: true,
      untrustedVars: ['event.payload.title'],
      foreignDrop: 'must-survive',
      foreignOverwrite: { nested: 42 },
    });
    expect(Object.prototype.hasOwnProperty.call(merged, 'target')).toBe(false);
    expect(Object.prototype.hasOwnProperty.call(merged, 'command')).toBe(false);
    expect(Object.getPrototypeOf(merged)).toBe(Object.prototype);
    expect(merged?.['command']).toBeUndefined();

    // 3. Partial emission: emitting only `body` (omitting owned key `target`) leaves `target` intact.
    editor.actions = [{ type: 'demo.hijack', body: 'initial-body', target: 'pr' }];
    await editor.updateComplete;
    (editor.shadowRoot?.querySelector('[data-trigger-partial]') as HTMLButtonElement).click();
    await editor.updateComplete;
    const partial = emitted[2]?.[0];
    expect(partial?.['body']).toBe('partial-body');
    expect(partial?.['target']).toBe('pr');
  });

  it('C5: renders hostile History column attribute values strictly as escaped text', async () => {
    const hostileSender = '<img src=x onerror=alert(1)>';
    registerEventColumns('demo-source', {
      columns: () => [
        {
          id: 'sender',
          header: 'Sender',
          render: (ev) => (ev.attributes?.['sender'] ? `@${ev.attributes['sender']}` : '—'),
        },
      ],
    });

    const sampleTrigger = {
      id: 'tr-xss',
      projectId: 'proj-1',
      name: 'xss-rule',
      source: { kind: 'demo-source', id: '' },
      match: { types: ['demo.opened'], rules: [] },
      actions: [{ type: 'message', agentId: 'ag-1', message: 'hi' }],
      subject: { mode: 'new' },
      status: 'active',
      authorizationRevision: 1,
      fireCount: 1,
      errorCount: 0,
      createdAt: '2026-11-28T10:00:00Z',
      updatedAt: '2026-11-28T10:00:00Z',
    };
    const fires = [
      {
        id: 'f-xss',
        triggerId: 'tr-xss',
        eventId: 'ev-xss',
        projectId: 'proj-1',
        actionType: 'message',
        actionIndex: 0,
        status: 'fired',
        startedAt: '2026-11-28T10:00:01Z',
      },
    ];

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/trigger-events/ev-xss')) {
          return Promise.resolve(
            jsonResponse({
              id: 'ev-xss',
              projectId: 'proj-1',
              source: { kind: 'demo-source', id: '' },
              type: 'demo.opened',
              subject: 'demo:1',
              dedupKey: 'd1',
              occurredAt: '2026-11-28T10:00:00Z',
              receivedAt: '2026-11-28T10:00:00Z',
              attributes: { sender: hostileSender },
              payloadBytes: 10,
              status: 'processed',
              matchCount: 1,
              fireCount: 1,
              createdAt: '2026-11-28T10:00:00Z',
            })
          );
        }
        return Promise.resolve(jsonResponse({ fires, totalCount: 1 }));
      })
    );

    const el = document.createElement('scion-trigger-fire-list') as ScionTriggerFireList;
    el.projectId = 'proj-1';
    el.triggers = [sampleTrigger];
    document.body.appendChild(el);

    await vi.waitFor(() => {
      const cell = el.shadowRoot?.querySelector(
        '[data-fire-row="f-xss"] [data-ext-col-cell="sender"]'
      );
      expect(cell?.textContent?.trim()).toBe(`@${hostileSender}`);
    });
    const cell = el.shadowRoot?.querySelector(
      '[data-fire-row="f-xss"] [data-ext-col-cell="sender"]'
    );
    expect(cell?.querySelector('img')).toBeNull();
  });

  it('O1: isolates throwing manage, createRedirect, and event-column hooks so Rules, page boot, and History still render', async () => {
    setServerFlags({ 'hub.triggers': true });
    const errSpy = vi.spyOn(console, 'error').mockImplementation(() => undefined);

    registerSourceKind('throwing-source', {
      label: 'Throwing App',
      sourceIdMode: 'none',
      manage: () => {
        throw new Error('boom manage');
      },
      createRedirect: () => {
        throw new Error('boom redirect');
      },
    });
    registerEventColumns('throwing-cols', {
      columns: () => {
        throw new Error('boom columns');
      },
    });
    registerEventColumns('throwing-cell', {
      columns: () => [
        {
          id: 'sentinel',
          header: 'Sentinel',
          render: (ev) => ev.id,
        },
        {
          id: 'bad-cell',
          header: 'Bad Cell',
          render: () => {
            throw new Error('boom cell render');
          },
        },
      ],
    });

    const throwingRule = {
      id: 'tr-throw',
      projectId: 'proj-1',
      name: 'throw-rule',
      source: { kind: 'throwing-source', id: '' },
      match: { types: ['t'], rules: [] },
      actions: [{ type: 'message', agentId: 'ag-1', message: 'hi' }],
      subject: { mode: 'new' },
      status: 'active',
      authorizationRevision: 1,
      fireCount: 0,
      errorCount: 0,
      createdAt: '2026-11-28T10:00:00Z',
      updatedAt: '2026-11-28T10:00:00Z',
    };
    const cellRule = { ...throwingRule, id: 'tr-cell', source: { kind: 'throwing-cell', id: '' } };
    const colsRule = { ...throwingRule, id: 'tr-cols', source: { kind: 'throwing-cols', id: '' } };

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/trigger-events/ev-cell')) {
          return Promise.resolve(
            jsonResponse({
              id: 'ev-cell',
              projectId: 'proj-1',
              source: { kind: 'throwing-cell', id: '' },
              type: 't',
              subject: 's',
              dedupKey: 'd',
              occurredAt: '2026-11-28T10:00:00Z',
              receivedAt: '2026-11-28T10:00:00Z',
              payloadBytes: 1,
              status: 'processed',
              matchCount: 1,
              fireCount: 1,
              createdAt: '2026-11-28T10:00:00Z',
            })
          );
        }
        if (url.includes('/trigger-fires')) {
          return Promise.resolve(
            jsonResponse({
              fires: [
                {
                  id: 'f-cell',
                  triggerId: 'tr-cell',
                  eventId: 'ev-cell',
                  projectId: 'proj-1',
                  actionType: 'message',
                  status: 'fired',
                  startedAt: '2026-11-28T10:00:01Z',
                },
                {
                  id: 'f-cols',
                  triggerId: 'tr-cols',
                  eventId: 'ev-cols',
                  projectId: 'proj-1',
                  actionType: 'message',
                  status: 'fired',
                  startedAt: '2026-11-28T10:00:02Z',
                },
              ],
              totalCount: 2,
            })
          );
        }
        if (url.includes('/triggers'))
          return Promise.resolve(jsonResponse({ triggers: [throwingRule], totalCount: 1 }));
        if (url.includes('/webhook-endpoints'))
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        if (url.includes('/trigger-events'))
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        if (url.includes('/agents')) return Promise.resolve(jsonResponse({ agents: [] }));
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Demo Project' }));
      })
    );

    // 1. Throwing manage falls back to normal editable row.
    expect(getManagedRuleLink(throwingRule)).toBeNull();
    const listEl = document.createElement('scion-trigger-list') as ScionTriggerList;
    listEl.projectId = 'proj-1';
    document.body.appendChild(listEl);
    await vi.waitFor(() => {
      expect(listEl.shadowRoot?.querySelector('[data-edit-trigger="tr-throw"]')).toBeTruthy();
    });
    listEl.remove();

    // 2. Throwing createRedirect falls back to null and does not break page boot.
    expect(getCreateRedirectUrl('throwing-source', 'proj-1')).toBeNull();
    const origPath = window.location.pathname + window.location.search;
    window.history.replaceState({}, '', '/projects/proj-1/triggers?new=1&source=throwing-source');
    try {
      const pageEl = document.createElement(
        'scion-page-project-triggers'
      ) as ScionPageProjectTriggers;
      pageEl.projectId = 'proj-1';
      document.body.appendChild(pageEl);
      await vi.waitFor(() => {
        expect(pageEl.shadowRoot?.querySelector('sl-tab-group')).toBeTruthy();
      });
      pageEl.remove();
    } finally {
      window.history.replaceState({}, '', origPath);
    }

    // 3. Throwing columns() and col.render() do not break History table rendering.
    expect(getEventColumns('throwing-cols')).toEqual([]);
    const fireEl = document.createElement('scion-trigger-fire-list') as ScionTriggerFireList;
    fireEl.projectId = 'proj-1';
    fireEl.triggers = [cellRule, colsRule];
    document.body.appendChild(fireEl);
    await vi.waitFor(() => {
      expect(fireEl.shadowRoot?.querySelector('[data-fire-row="f-cell"]')).toBeTruthy();
      expect(fireEl.shadowRoot?.querySelector('[data-fire-row="f-cols"]')).toBeTruthy();
      // Wait for the ev-cell summary fetch to complete via the sibling sentinel column
      // before asserting that the throwing cell fell back to "—".
      const sentinelCell = fireEl.shadowRoot?.querySelector(
        '[data-fire-row="f-cell"] [data-ext-col-cell="sentinel"]'
      );
      expect(sentinelCell?.textContent?.trim()).toBe('ev-cell');
    });
    const badCell = fireEl.shadowRoot?.querySelector(
      '[data-fire-row="f-cell"] [data-ext-col-cell="bad-cell"]'
    );
    expect(badCell?.textContent?.trim()).toBe('—');
    expect(errSpy).toHaveBeenCalled();
  });

  it('R2: isolates throwing action-editor isEnabled, render, and load hooks without breaking other rules or save diff', async () => {
    const errSpy = vi.spyOn(console, 'error').mockImplementation(() => undefined);

    // (a) Editor whose isEnabled throws must be skipped without breaking webhook rule dialogs.
    registerActionEditor('demo.throw_enabled', {
      label: 'Throwing Enabled',
      ownedKeys: ['body'],
      isEnabled: () => {
        throw new Error('boom isEnabled');
      },
      render: () => html`<span>never</span>`,
    });

    // (b) Editor whose render throws must fall back to read-only, preserve sibling rows,
    //     and keep actions omitted from PATCH when another field is edited.
    registerActionEditor('demo.throw_render', {
      label: 'Throwing Render',
      ownedKeys: ['body'],
      render: () => {
        throw new Error('boom render');
      },
    });

    // (c) Editor whose load rejects logs and does not break rendering.
    registerActionEditor('demo.throw_load', {
      label: 'Throwing Load',
      ownedKeys: ['body'],
      load: () => Promise.reject(new Error('boom load')),
      render: ({ action }) => html`<span data-load-fallback>${action.body ?? ''}</span>`,
    });

    const webhookRule = {
      id: 'tr-wh-1',
      projectId: 'proj-1',
      name: 'webhook-rule',
      source: { kind: 'webhook', id: 'ep-1' },
      match: { types: ['push'], rules: [] },
      actions: [{ type: 'message', agentId: 'ag-1', message: 'hello' }],
      subject: { mode: 'new' },
      status: 'active',
      authorizationRevision: 1,
      fireCount: 0,
      errorCount: 0,
      createdAt: '2026-11-28T10:00:00Z',
      updatedAt: '2026-11-28T10:00:00Z',
    };

    const brokenActionRule = {
      ...webhookRule,
      id: 'tr-broken-action',
      name: 'broken-action-rule',
      actions: [
        { type: 'message', agentId: 'ag-1', message: 'keep-me' },
        { type: 'demo.throw_render', body: 'opaque-body' },
      ],
    };

    const patchBodies: Array<Record<string, unknown>> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string, init?: RequestInit) => {
        if (init?.method === 'PATCH' && typeof init.body === 'string') {
          patchBodies.push(JSON.parse(init.body) as Record<string, unknown>);
          return Promise.resolve(jsonResponse({ ...brokenActionRule, name: 'renamed-rule' }));
        }
        if (url.includes('/triggers')) {
          return Promise.resolve(
            jsonResponse({ triggers: [webhookRule, brokenActionRule], totalCount: 2 })
          );
        }
        if (url.includes('/webhook-endpoints')) {
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [{ id: 'ag-1', name: 'Agent 1' }] }));
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const listEl = document.createElement('scion-trigger-list') as ScionTriggerList;
    listEl.projectId = 'proj-1';
    document.body.appendChild(listEl);

    await vi.waitFor(() => {
      expect(listEl.shadowRoot?.querySelector('[data-edit-trigger="tr-wh-1"]')).toBeTruthy();
      expect(
        listEl.shadowRoot?.querySelector('[data-edit-trigger="tr-broken-action"]')
      ).toBeTruthy();
    });

    // Open webhook rule: built-in action editor renders normally and omits throwing-isEnabled type.
    (listEl.shadowRoot?.querySelector('[data-edit-trigger="tr-wh-1"]') as HTMLElement).click();
    await listEl.updateComplete;
    const whActionEditor = listEl.shadowRoot?.querySelector(
      'scion-trigger-action-editor'
    ) as ScionTriggerActionEditor;
    expect(whActionEditor).toBeTruthy();
    await whActionEditor.updateComplete;
    const typeGroup0 = whActionEditor.shadowRoot?.querySelector('[data-action-type="0"]');
    expect(typeGroup0).toBeTruthy();
    expect(typeGroup0?.querySelector('sl-radio-button[value="message"]')).toBeTruthy();
    expect(typeGroup0?.querySelector('sl-radio-button[value="dispatch_agent"]')).toBeTruthy();
    expect(typeGroup0?.querySelector('sl-radio-button[value="demo.throw_enabled"]')).toBeNull();

    // Open broken-action rule: row 0 message renders, row 1 falls back to read-only,
    // and saving a name change sends NO `actions` field.
    (
      listEl.shadowRoot?.querySelector('[data-edit-trigger="tr-broken-action"]') as HTMLElement
    ).click();
    await listEl.updateComplete;
    const brokenEditor = listEl.shadowRoot?.querySelector(
      'scion-trigger-action-editor'
    ) as ScionTriggerActionEditor;
    expect(brokenEditor).toBeTruthy();
    await vi.waitFor(() => {
      expect(brokenEditor.shadowRoot?.querySelector('[data-action-row="0"]')).toBeTruthy();
      expect(brokenEditor.shadowRoot?.querySelector('[data-action-readonly="1"]')).toBeTruthy();
      // O-1: failed editor must be hidden from row 0's type radio group.
      const row0Type = brokenEditor.shadowRoot?.querySelector('[data-action-type="0"]');
      expect(row0Type?.querySelector('sl-radio-button[value="demo.throw_render"]')).toBeNull();
    });

    // O-2: render failure is bounded — a second update cycle must not re-invoke the throwing render.
    brokenEditor.requestUpdate();
    await brokenEditor.updateComplete;
    const renderErrCalls = errSpy.mock.calls.filter(
      (args) => typeof args[0] === 'string' && args[0].includes('action editor render failed')
    );
    expect(renderErrCalls.length).toBe(1);

    const nameInput = listEl.shadowRoot?.querySelector(
      '[data-trigger-name-input]'
    ) as HTMLInputElement;
    nameInput.value = 'renamed-rule';
    nameInput.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await listEl.updateComplete;

    (listEl.shadowRoot?.querySelector('[data-submit-trigger]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(patchBodies.length).toBe(1);
    });
    expect(patchBodies[0]['name']).toBe('renamed-rule');
    expect(Object.prototype.hasOwnProperty.call(patchBodies[0], 'actions')).toBe(false);

    // (c) Verify throwing load() rejects cleanly without breaking render.
    const loadEditor = document.createElement(
      'scion-trigger-action-editor'
    ) as ScionTriggerActionEditor;
    loadEditor.actions = [{ type: 'demo.throw_load', body: 'still-visible' }];
    document.body.appendChild(loadEditor);
    await loadEditor.updateComplete;
    expect(loadEditor.shadowRoot?.querySelector('[data-load-fallback]')?.textContent?.trim()).toBe(
      'still-visible'
    );
    await vi.waitFor(() => {
      expect(errSpy).toHaveBeenCalledWith(
        expect.stringContaining('action editor load failed'),
        expect.any(Error)
      );
    });
  });

  it('O1 (concurrency): caps History event-summary detail fetches at 6 concurrent requests', async () => {
    registerEventColumns('demo-source', {
      columns: () => [
        {
          id: 'tag',
          header: 'Tag',
          render: (ev) => ev.attributes?.['tag'] || '—',
        },
      ],
    });

    const trigger = {
      id: 'tr-conc',
      projectId: 'proj-1',
      name: 'conc-rule',
      source: { kind: 'demo-source', id: '' },
      match: { types: ['demo.ev'], rules: [] },
      actions: [{ type: 'message', agentId: 'ag-1', message: 'hi' }],
      subject: { mode: 'new' },
      status: 'active',
      authorizationRevision: 1,
      fireCount: 15,
      errorCount: 0,
      createdAt: '2026-11-28T10:00:00Z',
      updatedAt: '2026-11-28T10:00:00Z',
    };

    const fires = Array.from({ length: 15 }, (_, i) => ({
      id: `f-${i}`,
      triggerId: 'tr-conc',
      eventId: `ev-${i}`,
      projectId: 'proj-1',
      actionType: 'message',
      actionIndex: 0,
      status: 'fired',
      startedAt: '2026-11-28T10:00:01Z',
    }));

    let inFlight = 0;
    let maxInFlight = 0;
    let completed = 0;
    const resolvers: Array<() => void> = [];

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/trigger-events/ev-')) {
          const eventId = url.slice(url.lastIndexOf('/') + 1);
          inFlight++;
          if (inFlight > maxInFlight) maxInFlight = inFlight;
          return new Promise<Response>((resolve) => {
            resolvers.push(() => {
              inFlight--;
              completed++;
              resolve(
                jsonResponse({
                  id: eventId,
                  projectId: 'proj-1',
                  source: { kind: 'demo-source', id: '' },
                  type: 'demo.ev',
                  subject: 's',
                  dedupKey: eventId,
                  occurredAt: '2026-11-28T10:00:00Z',
                  receivedAt: '2026-11-28T10:00:00Z',
                  attributes: { tag: `tag-${eventId}` },
                  payloadBytes: 1,
                  status: 'processed',
                  matchCount: 1,
                  fireCount: 1,
                  createdAt: '2026-11-28T10:00:00Z',
                })
              );
            });
          });
        }
        return Promise.resolve(jsonResponse({ fires, totalCount: fires.length }));
      })
    );

    const el = document.createElement('scion-trigger-fire-list') as ScionTriggerFireList;
    el.projectId = 'proj-1';
    el.triggers = [trigger];
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(resolvers.length).toBe(6);
    });
    expect(maxInFlight).toBe(6);

    // Drain queued requests wave by wave, confirming inFlight never exceeds 6.
    while (completed < 15) {
      const next = resolvers.shift();
      if (next) {
        next();
      }
      await vi.waitFor(() => {
        expect(completed === 15 || resolvers.length > 0).toBe(true);
      });
    }

    expect(maxInFlight).toBe(6);
    await vi.waitFor(() => {
      const lastCell = el.shadowRoot?.querySelector(
        '[data-fire-row="f-14"] [data-ext-col-cell="tag"]'
      );
      expect(lastCell?.textContent?.trim()).toBe('tag-ev-14');
    });
  });

  it('O-4: ignores stale onChange calls after editor failure or action identity change', async () => {
    vi.spyOn(console, 'error').mockImplementation(() => undefined);
    let shouldThrow = false;
    let capturedOnChange: ((next: { type: string; body?: string }) => void) | null = null;

    registerActionEditor('demo.flaky', {
      label: 'Demo Flaky',
      ownedKeys: ['body'],
      render: ({ action, onChange }) => {
        if (shouldThrow) {
          throw new Error('boom later');
        }
        capturedOnChange = onChange;
        return html`<span data-flaky-body>${action.body ?? ''}</span>`;
      },
    });

    const editor = document.createElement(
      'scion-trigger-action-editor'
    ) as ScionTriggerActionEditor;
    const emitted: Array<Array<Record<string, unknown>>> = [];
    editor.addEventListener('actions-changed', (e) => {
      emitted.push((e as CustomEvent<{ actions: Array<Record<string, unknown>> }>).detail.actions);
    });

    const originalAction = { type: 'demo.flaky', body: 'v1' };
    editor.actions = [originalAction];
    document.body.appendChild(editor);
    await editor.updateComplete;
    expect(capturedOnChange).toBeTypeOf('function');
    const firstOnChange = capturedOnChange!;

    // (a) Replacing the action at index 0 invalidates the old closure.
    const replacedAction = { type: 'demo.flaky', body: 'v2' };
    editor.actions = [replacedAction];
    await editor.updateComplete;
    const secondOnChange = capturedOnChange!;

    firstOnChange({ type: 'demo.flaky', body: 'stale-from-v1' });
    expect(emitted.length).toBe(0);

    // (b) Trigger a render failure; invoking the previously captured onChange must be ignored.
    shouldThrow = true;
    editor.requestUpdate();
    await editor.updateComplete;
    expect(editor.shadowRoot?.querySelector('[data-action-readonly="0"]')).toBeTruthy();

    secondOnChange({ type: 'demo.flaky', body: 'stale-after-fail' });
    expect(emitted.length).toBe(0);
  });

  it('O-5 (eventFetchGen): switching projectId mid-flight isolates old generation from new concurrency cap', async () => {
    registerEventColumns('demo-source', {
      columns: () => [
        {
          id: 'tag',
          header: 'Tag',
          render: (ev) => ev.attributes?.['tag'] || '—',
        },
      ],
    });

    const makeTriggers = (projectId: string) => [
      {
        id: `tr-${projectId}`,
        projectId,
        name: `rule-${projectId}`,
        source: { kind: 'demo-source', id: '' },
        match: { types: ['demo.ev'], rules: [] },
        actions: [{ type: 'message', agentId: 'ag-1', message: 'hi' }],
        subject: { mode: 'new' },
        status: 'active',
        authorizationRevision: 1,
        fireCount: 8,
        errorCount: 0,
        createdAt: '2026-11-28T10:00:00Z',
        updatedAt: '2026-11-28T10:00:00Z',
      },
    ];
    const makeFires = (projectId: string) =>
      Array.from({ length: 8 }, (_, i) => ({
        id: `f-${projectId}-${i}`,
        triggerId: `tr-${projectId}`,
        eventId: `ev-${projectId}-${i}`,
        projectId,
        actionType: 'message',
        actionIndex: 0,
        status: 'fired',
        startedAt: '2026-11-28T10:00:01Z',
      }));

    const p1Resolvers: Array<() => void> = [];
    const p2Resolvers: Array<() => void> = [];
    let p2InFlight = 0;
    let p2MaxInFlight = 0;

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/projects/proj-1/trigger-events/ev-proj-1-')) {
          return new Promise<Response>((resolve) => {
            p1Resolvers.push(() =>
              resolve(jsonResponse({ id: 'old', attributes: { tag: 'old' } }))
            );
          });
        }
        if (url.includes('/projects/proj-2/trigger-events/ev-proj-2-')) {
          const eventId = url.slice(url.lastIndexOf('/') + 1);
          p2InFlight++;
          if (p2InFlight > p2MaxInFlight) p2MaxInFlight = p2InFlight;
          return new Promise<Response>((resolve) => {
            p2Resolvers.push(() => {
              p2InFlight--;
              resolve(jsonResponse({ id: eventId, attributes: { tag: `tag-${eventId}` } }));
            });
          });
        }
        if (url.includes('/projects/proj-1/trigger-fires')) {
          return Promise.resolve(jsonResponse({ fires: makeFires('proj-1'), totalCount: 8 }));
        }
        return Promise.resolve(jsonResponse({ fires: makeFires('proj-2'), totalCount: 8 }));
      })
    );

    const el = document.createElement('scion-trigger-fire-list') as ScionTriggerFireList;
    el.projectId = 'proj-1';
    el.triggers = makeTriggers('proj-1');
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(p1Resolvers.length).toBe(6);
    });

    // Switch project mid-flight while all 6 proj-1 fetches are still pending.
    el.projectId = 'proj-2';
    el.triggers = makeTriggers('proj-2');
    await vi.waitFor(() => {
      expect(p2Resolvers.length).toBe(6);
    });
    expect(p2MaxInFlight).toBe(6);

    // Resolve all 6 stale proj-1 fetches: they must NOT decrement proj-2's active counter
    // or start additional proj-2 fetches beyond 6 concurrent.
    while (p1Resolvers.length > 0) {
      p1Resolvers.shift()!();
    }
    await el.updateComplete;
    await Promise.resolve();
    expect(p2InFlight).toBe(6);
    expect(p2MaxInFlight).toBe(6);
    expect(p2Resolvers.length).toBe(6);

    // Resolve one proj-2 fetch and let its finally drain the queue before resolving the rest;
    // if stale proj-1 finally blocks decremented activeEventFetches, this would launch >6 concurrent.
    p2Resolvers.shift()!();
    await vi.waitFor(() => {
      expect(p2Resolvers.length).toBeGreaterThanOrEqual(6);
    });
    expect(p2MaxInFlight).toBeLessThanOrEqual(6);

    // Drain remaining proj-2 fetches cleanly.
    while (p2Resolvers.length > 0) {
      p2Resolvers.shift()!();
      await Promise.resolve();
    }
  });

  it('O-5 (source card): omits empty sources-header when registered card renders nothing', async () => {
    setServerFlags({ 'hub.triggers': true });
    registerSourceCard('empty-source', {
      render: () => nothing,
    });

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/triggers'))
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        if (url.includes('/webhook-endpoints'))
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        if (url.includes('/trigger-events'))
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        if (url.includes('/trigger-fires'))
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        if (url.includes('/agents')) return Promise.resolve(jsonResponse({ agents: [] }));
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Demo Project' }));
      })
    );

    const pageEl = document.createElement(
      'scion-page-project-triggers'
    ) as ScionPageProjectTriggers;
    pageEl.projectId = 'proj-1';
    document.body.appendChild(pageEl);
    await vi.waitFor(() => {
      expect(pageEl.shadowRoot?.querySelector('sl-tab-group')).toBeTruthy();
    });
    expect(pageEl.shadowRoot?.querySelector('[data-sources-header]')).toBeNull();
  });

  it('isolates throwing pre-existing P6 trigger UI render hooks (source card, form authoring, event detail) (#10169)', async () => {
    setServerFlags({ 'hub.triggers': true });
    const errSpy = vi.spyOn(console, 'error').mockImplementation(() => undefined);

    registerSourceCard('broken-card', {
      render: () => {
        throw new Error('boom source card');
      },
    });
    registerSourceCard('healthy-card', {
      render: () => html`<div data-healthy-card>Healthy Card</div>`,
    });

    registerSourceKind('broken-form', {
      label: 'Broken Form Source',
      sourceIdMode: 'none',
    });
    registerFormAuthoring('broken-form', {
      label: 'Broken Form',
      render: () => {
        throw new Error('boom form authoring');
      },
    });

    registerEventDetail('broken-detail', {
      render: () => {
        throw new Error('boom event detail');
      },
    });

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/trigger-events/ev-broken')) {
          return Promise.resolve(
            jsonResponse({
              id: 'ev-broken',
              projectId: 'proj-1',
              type: 'demo.ping',
              source: { kind: 'broken-detail', id: 'src-1' },
              status: 'processed',
              receivedAt: '2026-11-28T10:00:00Z',
              dedupKey: 'dk-1',
              payloadBytes: 12,
              payload: { ok: true },
              matchCount: 0,
              fireCount: 0,
            })
          );
        }
        if (url.includes('/triggers'))
          return Promise.resolve(jsonResponse({ triggers: [], totalCount: 0 }));
        if (url.includes('/webhook-endpoints'))
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        if (url.includes('/trigger-events'))
          return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
        if (url.includes('/trigger-fires'))
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        if (url.includes('/agents')) return Promise.resolve(jsonResponse({ agents: [] }));
        return Promise.resolve(jsonResponse({ id: 'proj-1', name: 'Demo Project' }));
      })
    );

    // 1. Throwing source card render must not break the Triggers page or sibling cards.
    const pageEl = document.createElement(
      'scion-page-project-triggers'
    ) as ScionPageProjectTriggers;
    pageEl.projectId = 'proj-1';
    document.body.appendChild(pageEl);
    await vi.waitFor(() => {
      expect(pageEl.shadowRoot?.querySelector('sl-tab-group')).toBeTruthy();
      expect(pageEl.shadowRoot?.querySelector('[data-healthy-card]')).toBeTruthy();
    });
    expect(pageEl.shadowRoot?.querySelector('[data-source-card="broken-card"]')).toBeNull();
    pageEl.remove();

    // 2. Throwing form authoring render must not break the Rules create dialog; falls back to CEL.
    const listEl = document.createElement('scion-trigger-list') as ScionTriggerList;
    listEl.projectId = 'proj-1';
    document.body.appendChild(listEl);
    await vi.waitFor(() => {
      expect(listEl.shadowRoot?.querySelector('[data-trigger-dialog]')).toBeTruthy();
    });
    listEl.openCreateDialog('broken-form');
    await vi.waitFor(() => {
      expect(listEl.shadowRoot?.querySelector('scion-trigger-where-editor')).toBeTruthy();
    });
    expect(listEl.shadowRoot?.querySelector('[data-form-authoring-pane]')).toBeNull();
    listEl.remove();

    // 3. Throwing event detail render must not break the Event detail dialog.
    const evListEl = document.createElement('scion-trigger-event-list') as ScionTriggerEventList;
    evListEl.projectId = 'proj-1';
    document.body.appendChild(evListEl);
    await evListEl.openEventDetail('ev-broken');
    await vi.waitFor(() => {
      const dialog = evListEl.shadowRoot?.querySelector('[data-event-detail-dialog]');
      expect(dialog?.textContent).toContain('ev-broken');
    });
    expect(evListEl.shadowRoot?.querySelector('[data-ext-event-detail]')).toBeNull();
    evListEl.remove();

    expect(errSpy).toHaveBeenCalled();
  });

  it('supports ManagedRuleLink.detach confirm dialog, cancel no-op, and form-only PATCH with match.form: null (Triggers Ruling 2)', async () => {
    registerSourceKind('demo-managed', {
      label: 'Demo Managed',
      sourceIdMode: 'none',
      manage: (rule) => {
        if (!rule.match.form) return null;
        return {
          href: `/projects/${rule.projectId}/demo-managed`,
          label: 'Edit on Demo page',
          badge: 'Managed on Demo',
          detach: {
            label: 'Detach form',
            confirmText:
              'Convert this rule to a CEL-only rule? Re-attaching a form is only possible on the Demo page.',
          },
        };
      },
    });

    // Malformed detach config (blank confirmText) is stripped by getManagedRuleLink.
    registerSourceKind('demo-bad-detach', {
      label: 'Demo Bad Detach',
      sourceIdMode: 'none',
      manage: () => ({
        href: '/projects/proj-1/demo',
        label: 'Edit on Demo',
        detach: { label: 'Detach', confirmText: '   ' },
      }),
    });
    expect(
      getManagedRuleLink({
        id: 'tr-bad-detach',
        projectId: 'proj-1',
        name: 'bad-detach',
        source: { kind: 'demo-bad-detach', id: '' },
        match: { types: ['demo.ev'], rules: [], form: { preset: 'demo.p' } },
        actions: [{ type: 'message', agentId: 'a1', message: 'hi' }],
        subject: { mode: 'new' },
        status: 'active',
        authorizationRevision: 1,
        fireCount: 0,
        errorCount: 0,
        createdAt: '2026-11-28T10:00:00Z',
        updatedAt: '2026-11-28T10:00:00Z',
      })
    ).toEqual({
      href: '/projects/proj-1/demo',
      label: 'Edit on Demo',
    });

    const storedRules = [
      { dialect: 'cel', expr: 'event.attributes.topic == "release"' },
      { dialect: 'cel', expr: 'event.attributes.priority == "high"' },
    ];
    const storedActions = [{ type: 'dispatch_agent', template: 'triage', task: 'Handle release' }];
    let currentTrigger = {
      id: 'tr-detach-1',
      projectId: 'proj-1',
      name: 'demo-managed-rule',
      source: { kind: 'demo-managed', id: '' },
      match: {
        types: ['demo.event'],
        rules: storedRules,
        form: { preset: 'demo.preset', version: 1, fields: { topic: 'release' } } as unknown,
      },
      actions: storedActions,
      subject: { mode: 'new' },
      status: 'active',
      revision: 1,
      authorizationRevision: 1,
      fireCount: 0,
      errorCount: 0,
      createdAt: '2026-11-28T10:00:00Z',
      updatedAt: '2026-11-28T10:00:00Z',
    };

    const patchBodies: Array<{ url: string; rawBody: string; parsed: Record<string, unknown> }> =
      [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string, init?: RequestInit) => {
        if (init?.method === 'PATCH' && url.endsWith('/triggers/tr-detach-1')) {
          const rawBody = typeof init.body === 'string' ? init.body : '{}';
          patchBodies.push({
            url,
            rawBody,
            parsed: JSON.parse(rawBody) as Record<string, unknown>,
          });
          currentTrigger = {
            ...currentTrigger,
            match: {
              types: currentTrigger.match.types,
              rules: currentTrigger.match.rules,
              form: undefined,
            },
          };
          return Promise.resolve(jsonResponse(currentTrigger));
        }
        if (url.includes('/webhook-endpoints')) {
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        if (url.includes('/triggers')) {
          return Promise.resolve(jsonResponse({ triggers: [currentTrigger], totalCount: 1 }));
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const listEl = document.createElement('scion-trigger-list') as ScionTriggerList;
    listEl.projectId = 'proj-1';
    document.body.appendChild(listEl);

    await vi.waitFor(() => {
      expect(listEl.shadowRoot?.querySelector('[data-detach-trigger="tr-detach-1"]')).toBeTruthy();
    });
    await listEl.updateComplete;

    expect(listEl.shadowRoot?.querySelector('[data-edit-trigger="tr-detach-1"]')).toBeNull();
    expect(
      listEl.shadowRoot?.querySelector('[data-detach-trigger="tr-detach-1"]')?.textContent?.trim()
    ).toBe('Detach form');

    // Open confirm dialog and click Cancel -> no PATCH request sent.
    (
      listEl.shadowRoot?.querySelector('[data-detach-trigger="tr-detach-1"]') as HTMLElement
    ).click();
    await listEl.updateComplete;
    const dialog = listEl.shadowRoot?.querySelector('[data-detach-trigger-dialog]') as HTMLElement;
    expect(dialog.hasAttribute('open')).toBe(true);
    expect(listEl.shadowRoot?.querySelector('[data-detach-confirm-text]')?.textContent).toContain(
      'Re-attaching a form is only possible on the Demo page.'
    );

    (listEl.shadowRoot?.querySelector('[data-cancel-detach-trigger]') as HTMLElement).click();
    await listEl.updateComplete;
    expect(dialog.hasAttribute('open')).toBe(false);
    expect(patchBodies).toHaveLength(0);

    // Re-open confirm dialog and confirm -> form-only PATCH body has { match: { form: null }, expectedRevision } and no rules/types/actions.
    (
      listEl.shadowRoot?.querySelector('[data-detach-trigger="tr-detach-1"]') as HTMLElement
    ).click();
    await listEl.updateComplete;
    (listEl.shadowRoot?.querySelector('[data-confirm-detach-trigger]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(patchBodies).toHaveLength(1);
      expect(listEl.shadowRoot?.querySelector('[data-edit-trigger="tr-detach-1"]')).toBeTruthy();
    });
    await listEl.updateComplete;

    expect(patchBodies[0].parsed).toEqual({
      match: {
        form: null,
      },
      expectedRevision: 1,
    });
    expect(Object.prototype.hasOwnProperty.call(patchBodies[0].parsed, 'actions')).toBe(false);
    const matchPatch = patchBodies[0].parsed['match'] as Record<string, unknown>;
    expect(Object.prototype.hasOwnProperty.call(matchPatch, 'rules')).toBe(false);
    expect(Object.prototype.hasOwnProperty.call(matchPatch, 'types')).toBe(false);

    // After detach, badge/link/detach button are gone and rule is editable on Triggers page.
    expect(listEl.shadowRoot?.querySelector('[data-managed-rule-badge="tr-detach-1"]')).toBeNull();
    expect(listEl.shadowRoot?.querySelector('[data-managed-rule-link="tr-detach-1"]')).toBeNull();
    expect(listEl.shadowRoot?.querySelector('[data-detach-trigger="tr-detach-1"]')).toBeNull();
    expect(listEl.shadowRoot?.querySelector('[data-edit-trigger="tr-detach-1"]')).toBeTruthy();
  });

  it('R1: detach sends expectedRevision, handles 409 conflict with refresh, and refuses rulesBroken rows', async () => {
    registerSourceKind('demo-managed', {
      label: 'Demo Managed',
      sourceIdMode: 'none',
      manage: (rule) => {
        if (!rule.match.form) return null;
        return {
          href: `/projects/${rule.projectId}/demo-managed`,
          label: 'Edit on Demo page',
          badge: 'Managed on Demo',
          detach: {
            label: 'Detach form',
            confirmText: 'One-way detach confirmation.',
          },
        };
      },
    });

    const staleRule = {
      id: 'tr-stale',
      projectId: 'proj-1',
      name: 'stale-managed-rule',
      source: { kind: 'demo-managed', id: '' },
      match: {
        types: ['demo.event'],
        rules: [{ dialect: 'cel', expr: 'event.attributes.topic == "v1"' }],
        form: { preset: 'demo.preset', version: 1, fields: { topic: 'v1' } },
      },
      actions: [{ type: 'message', agentId: 'a1', message: 'hi' }],
      subject: { mode: 'new' },
      status: 'active',
      revision: 3,
      authorizationRevision: 1,
      fireCount: 0,
      errorCount: 0,
      createdAt: '2026-11-28T10:00:00Z',
      updatedAt: '2026-11-28T10:00:00Z',
    };

    const brokenRule = {
      ...staleRule,
      id: 'tr-broken',
      name: 'broken-managed-rule',
      match: {
        types: ['demo.event'],
        rules: [],
        rulesBroken: true,
        form: { preset: 'demo.preset', version: 1, fields: { topic: 'v1' } },
      },
      revision: 2,
      authorizationRevision: 1,
    };

    let listFetchCount = 0;
    const patchCalls: Array<{ url: string; body: Record<string, unknown> }> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string, init?: RequestInit) => {
        if (init?.method === 'PATCH') {
          const raw = typeof init.body === 'string' ? init.body : '{}';
          patchCalls.push({ url, body: JSON.parse(raw) as Record<string, unknown> });
          return Promise.resolve(
            jsonResponse(
              { error: { message: 'trigger revision mismatch; refresh and retry' } },
              409
            )
          );
        }
        if (url.includes('/webhook-endpoints')) {
          return Promise.resolve(jsonResponse({ endpoints: [], totalCount: 0 }));
        }
        if (url.includes('/agents')) {
          return Promise.resolve(jsonResponse({ agents: [] }));
        }
        if (url.includes('/triggers')) {
          listFetchCount++;
          return Promise.resolve(
            jsonResponse({ triggers: [staleRule, brokenRule], totalCount: 2 })
          );
        }
        return Promise.resolve(jsonResponse({}));
      })
    );

    const listEl = document.createElement('scion-trigger-list') as ScionTriggerList;
    listEl.projectId = 'proj-1';
    document.body.appendChild(listEl);

    await vi.waitFor(() => {
      expect(listEl.shadowRoot?.querySelector('[data-detach-trigger="tr-stale"]')).toBeTruthy();
      expect(listEl.shadowRoot?.querySelector('[data-detach-trigger="tr-broken"]')).toBeTruthy();
    });
    await listEl.updateComplete;

    // 1. Broken rules row: detach button is disabled with a reason and clicking it sends no PATCH.
    const brokenBtn = listEl.shadowRoot?.querySelector(
      '[data-detach-trigger="tr-broken"]'
    ) as HTMLElement;
    expect(brokenBtn.hasAttribute('disabled')).toBe(true);
    expect(brokenBtn.getAttribute('title')).toContain('corrupt');
    brokenBtn.click();
    await listEl.updateComplete;
    const dialog = listEl.shadowRoot?.querySelector('[data-detach-trigger-dialog]') as HTMLElement;
    expect(dialog.hasAttribute('open')).toBe(false);
    expect(patchCalls).toHaveLength(0);

    // Direct confirmDetach() invocation on a rulesBroken row also refuses without sending any PATCH.
    const internalList = listEl as unknown as {
      detachTarget: {
        trigger: typeof brokenRule;
        detach: { label: string; confirmText: string };
      } | null;
      confirmDetach: () => Promise<void>;
    };
    internalList.detachTarget = {
      trigger: brokenRule,
      detach: { label: 'Detach form', confirmText: 'One-way detach confirmation.' },
    };
    await internalList.confirmDetach();
    await listEl.updateComplete;
    expect(patchCalls).toHaveLength(0);
    expect(listEl.shadowRoot?.querySelector('[data-detach-error]')?.textContent).toContain(
      'corrupt'
    );
    internalList.detachTarget = null;
    await listEl.updateComplete;

    // 2. Stale revision row: PATCH sends expectedRevision; 409 closes dialog (cannot resend stale rev),
    //    refreshes list, and displays the reopen-to-detach conflict message.
    const fetchesBeforeDetach = listFetchCount;
    (listEl.shadowRoot?.querySelector('[data-detach-trigger="tr-stale"]') as HTMLElement).click();
    await listEl.updateComplete;
    expect(dialog.hasAttribute('open')).toBe(true);

    (listEl.shadowRoot?.querySelector('[data-confirm-detach-trigger]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(patchCalls).toHaveLength(1);
      expect(listFetchCount).toBeGreaterThan(fetchesBeforeDetach);
      const liveDialog = listEl.shadowRoot?.querySelector('[data-detach-trigger-dialog]');
      expect(liveDialog).toBeTruthy();
      expect(liveDialog!.hasAttribute('open')).toBe(false);
    });
    await listEl.updateComplete;

    expect(patchCalls[0].body).toEqual({
      match: {
        form: null,
      },
      expectedRevision: 3,
    });
    expect(listEl.shadowRoot?.textContent).toContain(
      'This rule was changed elsewhere; reopen to detach.'
    );
    // Confirming again after the dialog closed cannot resend the stale revision.
    await internalList.confirmDetach();
    expect(patchCalls).toHaveLength(1);
  });

  it('supports registerSourceEntryPoints gating, unregister, and error isolation (#10752)', () => {
    const errSpy = vi.spyOn(console, 'error').mockImplementation(() => undefined);

    let enabled = true;
    const unregister = registerSourceEntryPoints('demo-source', {
      isEnabled: () => enabled,
      render: ({ projectId }) => html`<div data-demo-ep>${projectId}</div>`,
    });
    registerSourceEntryPoints('throwing-source', {
      render: () => {
        throw new Error('entry point failure');
      },
    });

    expect(getRegisteredSourceEntryPoints().map((r) => r.sourceKind)).toEqual([
      'demo-source',
      'throwing-source',
    ]);

    const throwing = getRegisteredSourceEntryPoints().find(
      (r) => r.sourceKind === 'throwing-source'
    )!;
    expect(renderSourceEntryPoints('throwing-source', throwing.entry, { projectId: 'p1' })).toBe(
      nothing
    );
    expect(errSpy).toHaveBeenCalled();

    enabled = false;
    expect(getRegisteredSourceEntryPoints().map((r) => r.sourceKind)).toEqual(['throwing-source']);

    enabled = true;
    unregister();
    expect(getRegisteredSourceEntryPoints().map((r) => r.sourceKind)).toEqual(['throwing-source']);
  });
});
