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
import { SYSTEM_ONE_FLAG, setFeatureFlag } from '../../utils/feature-flags.js';

const apiFetch = vi.hoisted(() => vi.fn<(path: string, init?: RequestInit) => Promise<Response>>());

vi.mock('../../client/api.js', async () => {
  const actual = await vi.importActual<typeof import('../../client/api.js')>('../../client/api.js');
  return {
    extractApiError: actual.extractApiError,
    apiFetch,
  };
});

const mod = await import('./admin-system-one.js');
const {
  formatElapsedNs,
  formatCredentialStatus,
  instanceAuthMode,
  hasInvalidSecretBinding,
  instanceNeedsProjectSelectorForTest,
  OTHER_MODEL_OPTION,
  KNOWN_MODELS_HELP_TEXT,
  initModelFieldState,
  effectiveModelValue,
  selectModelOption,
  updateCustomModelInput,
  switchModelFieldAdapter,
} = mod;
type Page = import('./admin-system-one.js').ScionPageAdminSystemOne;
type AdapterCap = import('./admin-system-one.js').SystemOneAdapterCapability;
type Instance = import('./admin-system-one.js').SystemOneInstance;

const SAMPLE_ADAPTERS: AdapterCap[] = [
  {
    id: 'gemini_decisions',
    version: '0.1.0',
    displayName: 'Gemini Decisions',
    providerRetention: 'Free tier vs paid tier',
    defaultEndpoint: 'https://generativelanguage.googleapis.com',
    modelRequired: true,
    supportsModelListing: false,
    knownModels: [
      {
        id: 'gemini-decision-1',
        displayName: 'Gemini Decision 1',
        source: 'provider-doc',
      },
    ],
    authModes: [
      {
        mode: 'owned_api_key',
        authKind: 'api_key',
        transportScheme: 'header:x-goog-api-key',
        customEndpointAllowed: true,
      },
      {
        mode: 'secret_ref',
        authKind: 'api_key',
        transportScheme: 'header:x-goog-api-key',
        customEndpointAllowed: false,
      },
      {
        mode: 'google_access_token',
        authKind: 'google_access_token',
        transportScheme: 'google_access_token',
        customEndpointAllowed: false,
        scopesRequired: true,
      },
    ],
    allowedSecretNames: ['GEMINI_API_KEY', 'GEMINI_TEAM_KEY'],
    defaultSecretName: 'GEMINI_API_KEY',
    allowedSecretScopes: ['hub', 'project', 'project_or_hub'],
    defaultSecretScope: 'project_or_hub',
  },
  {
    id: 'typesafe',
    version: '0.1.0',
    displayName: 'TypeSafe',
    defaultEndpoint: 'https://api.typesafe.ai',
    modelRequired: true,
    supportsModelListing: true,
    authModes: [
      {
        mode: 'owned_api_key',
        authKind: 'api_key',
        transportScheme: 'bearer',
        customEndpointAllowed: true,
      },
    ],
  },
];

const SAMPLE_INSTANCES: Instance[] = [
  {
    id: 'inst-1',
    name: 'gemini-named',
    adapter: 'gemini_decisions',
    model: 'gemini-decision-1',
    endpoint: 'https://generativelanguage.googleapis.com',
    auth: {
      kind: 'api_key',
      secretRef: { name: 'GEMINI_API_KEY', scope: 'project_or_hub' },
    },
    enabled: true,
    revision: 1,
    createdAt: '2026-11-20T10:00:00Z',
    updatedAt: '2026-11-20T10:00:00Z',
  },
  {
    id: 'inst-2',
    name: 'gemini-adc',
    adapter: 'gemini_decisions',
    model: 'gemini-decision-1',
    endpoint: 'https://generativelanguage.googleapis.com',
    auth: {
      kind: 'google_access_token',
      scopes: ['https://www.googleapis.com/auth/generative-language'],
      quotaProject: 'implicit (service account association)',
      credentialType: 'unresolved',
    },
    enabled: true,
    revision: 1,
    createdAt: '2026-11-20T11:00:00Z',
    updatedAt: '2026-11-20T11:00:00Z',
  },
  {
    id: 'inst-3',
    name: 'typesafe-owned',
    adapter: 'typesafe',
    model: 'jev-1.14.0',
    endpoint: 'https://custom.typesafe.example',
    auth: {
      kind: 'api_key',
      secretName: 'systemone.instance.inst-3',
    },
    enabled: true,
    revision: 1,
    createdAt: '2026-11-20T12:00:00Z',
    updatedAt: '2026-11-20T12:00:00Z',
  },
];

function json(body: unknown, status = 200): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: () => Promise.resolve(body),
    text: () => Promise.resolve(JSON.stringify(body)),
  } as unknown as Response;
}

async function settle(): Promise<void> {
  for (let i = 0; i < 10; i++) {
    await new Promise((resolve) => setTimeout(resolve, 0));
  }
}

async function mount(): Promise<Page> {
  const el = document.createElement('scion-page-admin-system-one') as Page;
  document.body.appendChild(el);
  await settle();
  return el;
}

function shadowText(el: Page): string {
  return (el.shadowRoot?.textContent ?? '').replace(/\s+/g, ' ');
}

describe('admin-system-one helpers', () => {
  it('formats elapsed nanoseconds cleanly', () => {
    expect(formatElapsedNs(undefined)).toBe('Unavailable');
    expect(formatElapsedNs(0)).toBe('Unavailable');
    expect(formatElapsedNs(-10)).toBe('Unavailable');
    expect(formatElapsedNs(500_000)).toBe('<1 ms');
    expect(formatElapsedNs(42_000_000)).toBe('42 ms');
    expect(formatElapsedNs(1_500_000_000)).toBe('1.50 s');
  });

  it('formats credential status without revealing values', () => {
    expect(formatCredentialStatus(SAMPLE_INSTANCES[0]!)).toEqual({
      modeLabel: 'Named secret',
      statusText: 'Named: GEMINI_API_KEY (project_or_hub)',
    });
    expect(formatCredentialStatus(SAMPLE_INSTANCES[1]!)).toEqual({
      modeLabel: 'ADC (Hub process identity)',
      statusText: 'ADC (unresolved)',
    });
    expect(formatCredentialStatus(SAMPLE_INSTANCES[2]!)).toEqual({
      modeLabel: 'Owned API key',
      statusText: 'Instance key set',
    });
  });

  it('resolves canonical instanceAuthMode for all supported auth modes', () => {
    expect(instanceAuthMode(SAMPLE_INSTANCES[0]!)).toBe('secret_ref');
    expect(instanceAuthMode(SAMPLE_INSTANCES[1]!)).toBe('google_access_token');
    expect(instanceAuthMode(SAMPLE_INSTANCES[2]!)).toBe('owned_api_key');
  });

  it('detects invalid named secret bindings when operator removes an extra name', () => {
    const byId = new Map(SAMPLE_ADAPTERS.map((a) => [a.id, a]));
    expect(hasInvalidSecretBinding(SAMPLE_INSTANCES[0]!, byId)).toBe(false);
    const removed: Instance = {
      ...SAMPLE_INSTANCES[0]!,
      auth: {
        kind: 'api_key',
        secretRef: { name: 'REMOVED_EXTRA_KEY', scope: 'hub' },
      },
    };
    expect(hasInvalidSecretBinding(removed, byId)).toBe(true);
  });

  it('identifies instances requiring project selector for Test', () => {
    expect(instanceNeedsProjectSelectorForTest(SAMPLE_INSTANCES[0]!)).toBe(true);
    expect(instanceNeedsProjectSelectorForTest(SAMPLE_INSTANCES[1]!)).toBe(false);
    expect(instanceNeedsProjectSelectorForTest(SAMPLE_INSTANCES[2]!)).toBe(false);
  });

  it('initializes model field for create and edit (catalog match, custom Other, empty catalog)', () => {
    const gemini = SAMPLE_ADAPTERS[0]!;
    const typesafe = SAMPLE_ADAPTERS[1]!;

    // Fresh create with catalog
    const freshCatalog = initModelFieldState(gemini);
    expect(freshCatalog).toEqual({
      selection: '',
      customValue: '',
      isCustom: false,
      switchHint: null,
    });
    expect(effectiveModelValue(freshCatalog, gemini)).toBe('');

    // Edit with existing value in catalog -> selects catalog option
    const editKnown = initModelFieldState(gemini, 'gemini-decision-1');
    expect(editKnown).toEqual({
      selection: 'gemini-decision-1',
      customValue: '',
      isCustom: false,
      switchHint: null,
    });
    expect(effectiveModelValue(editKnown, gemini)).toBe('gemini-decision-1');

    // Edit with existing custom value NOT in catalog -> shows Other with value filled in
    const editCustom = initModelFieldState(gemini, 'gemini-decision-custom-2');
    expect(editCustom).toEqual({
      selection: OTHER_MODEL_OPTION,
      customValue: 'gemini-decision-custom-2',
      isCustom: true,
      switchHint: null,
    });
    expect(effectiveModelValue(editCustom, gemini)).toBe('gemini-decision-custom-2');

    // Edit with empty catalog -> write-in only with value filled in
    const editEmptyCatalog = initModelFieldState(typesafe, 'jev-1.14.0');
    expect(editEmptyCatalog).toEqual({
      selection: '',
      customValue: 'jev-1.14.0',
      isCustom: true,
      switchHint: null,
    });
    expect(effectiveModelValue(editEmptyCatalog, typesafe)).toBe('jev-1.14.0');
  });

  it('handles adapter switch: clears catalog pick with hint, keeps custom write-in with hint', () => {
    const gemini = SAMPLE_ADAPTERS[0]!;
    const typesafe = SAMPLE_ADAPTERS[1]!;

    // Catalog pick cleared on switch
    const picked = selectModelOption(initModelFieldState(gemini), 'gemini-decision-1');
    const afterClear = switchModelFieldAdapter(picked, gemini, typesafe);
    expect(afterClear.selection).toBe('');
    expect(afterClear.customValue).toBe('');
    expect(afterClear.isCustom).toBe(false);
    expect(afterClear.switchHint).toContain('Cleared "gemini-decision-1"');
    expect(effectiveModelValue(afterClear, typesafe)).toBe('');

    // Custom write-in kept on switch (catalog -> empty catalog)
    const otherTyped = updateCustomModelInput(
      selectModelOption(initModelFieldState(gemini), OTHER_MODEL_OPTION),
      'custom-model-v9',
      true
    );
    const keptOnEmpty = switchModelFieldAdapter(otherTyped, gemini, typesafe);
    expect(keptOnEmpty.selection).toBe('');
    expect(keptOnEmpty.customValue).toBe('custom-model-v9');
    expect(keptOnEmpty.isCustom).toBe(true);
    expect(keptOnEmpty.switchHint).toContain('Kept custom model "custom-model-v9"');
    expect(effectiveModelValue(keptOnEmpty, typesafe)).toBe('custom-model-v9');

    // Custom write-in kept on switch (empty catalog -> catalog) in Other mode
    const keptOnCatalog = switchModelFieldAdapter(keptOnEmpty, typesafe, gemini);
    expect(keptOnCatalog.selection).toBe(OTHER_MODEL_OPTION);
    expect(keptOnCatalog.customValue).toBe('custom-model-v9');
    expect(keptOnCatalog.isCustom).toBe(true);
    expect(keptOnCatalog.switchHint).toContain('Kept custom model "custom-model-v9"');
    expect(effectiveModelValue(keptOnCatalog, gemini)).toBe('custom-model-v9');
  });
});

describe('scion-page-admin-system-one', () => {
  beforeEach(() => {
    apiFetch.mockReset();
    setFeatureFlag(SYSTEM_ONE_FLAG, false);
  });

  afterEach(() => {
    document.body.innerHTML = '';
    setFeatureFlag(SYSTEM_ONE_FLAG, false);
  });

  it('renders 404 and makes zero API calls when hub.system_one is off', async () => {
    const el = await mount();
    expect(el.shadowRoot?.querySelector('scion-page-404')).not.toBeNull();
    expect(apiFetch).not.toHaveBeenCalled();
  });

  it('renders 404 when the Hub returns 404 even if browser flag is on', async () => {
    setFeatureFlag(SYSTEM_ONE_FLAG, true);
    apiFetch.mockResolvedValue(json({ error: { message: 'not found' } }, 404));
    const el = await mount();
    expect(el.shadowRoot?.querySelector('scion-page-404')).not.toBeNull();
  });

  it('renders Access Denied when the Hub returns 403', async () => {
    setFeatureFlag(SYSTEM_ONE_FLAG, true);
    apiFetch.mockResolvedValue(json({ error: { message: 'forbidden' } }, 403));
    const el = await mount();
    expect(shadowText(el)).toContain('Access Denied');
  });

  it('lists instances with credential status and never calls /probe on load', async () => {
    setFeatureFlag(SYSTEM_ONE_FLAG, true);
    apiFetch.mockImplementation((path: string) => {
      if (path === '/api/v1/admin/system-one/adapters') {
        return Promise.resolve(json({ adapters: SAMPLE_ADAPTERS }));
      }
      if (path === '/api/v1/admin/system-one/instances') {
        return Promise.resolve(
          json({
            instances: [
              ...SAMPLE_INSTANCES,
              {
                ...SAMPLE_INSTANCES[0]!,
                id: 'inst-4',
                name: 'gemini-stale-ref',
                auth: {
                  kind: 'api_key',
                  secretRef: { name: 'REMOVED_KEY', scope: 'hub' },
                },
              },
            ],
            totalCount: 4,
          })
        );
      }
      return Promise.reject(new Error(`Unexpected request: ${path}`));
    });

    const el = await mount();
    const text = shadowText(el);
    expect(text).toContain('gemini-named');
    expect(text).toContain('Named: GEMINI_API_KEY (project_or_hub)');
    expect(text).toContain('gemini-adc');
    expect(text).toContain('ADC (unresolved)');
    expect(text).toContain('typesafe-owned');
    expect(text).toContain('Instance key set');
    expect(text).toContain('gemini-stale-ref');
    expect(text).toContain('REMOVED_KEY');
    expect(text).toContain('Invalid binding');

    // Never calls /probe on load
    const probeCalls = apiFetch.mock.calls.filter(([p]) => p.includes('/probe'));
    expect(probeCalls).toHaveLength(0);
  });

  it('renders Test dialog with cost warning, project selector, and unavailable model/usage', async () => {
    setFeatureFlag(SYSTEM_ONE_FLAG, true);
    apiFetch.mockImplementation((path: string, init?: RequestInit) => {
      if (path === '/api/v1/admin/system-one/adapters') {
        return Promise.resolve(json({ adapters: SAMPLE_ADAPTERS }));
      }
      if (path === '/api/v1/admin/system-one/instances') {
        return Promise.resolve(json({ instances: SAMPLE_INSTANCES, totalCount: 3 }));
      }
      if (path === '/api/v1/projects') {
        return Promise.resolve(
          json({ projects: [{ id: 'proj-1', name: 'Alpha', slug: 'alpha' }] })
        );
      }
      if (
        path === '/api/v1/admin/system-one/instances/gemini-named/probe' &&
        init?.method === 'POST'
      ) {
        return Promise.resolve(
          json({
            class: 'success',
            decision: { kind: 'judgment_bool', bool: true },
            evaluation: {
              eval_id: 'ev-1',
              configured_model: 'gemini-decision-1',
              resolved_model: '',
              class: 'success',
              notes: ['model_unreported', 'usage_unreported'],
              elapsed: 125_000_000,
              auth: {
                auth_kind: 'api_key',
                secret_ref: {
                  name: 'GEMINI_API_KEY',
                  scope: 'project_or_hub',
                  scope_used: 'project',
                },
                secret_version: 2,
              },
            },
          })
        );
      }
      return Promise.reject(new Error(`Unexpected request: ${path}`));
    });

    const el = await mount();
    // Click Test on gemini-named row
    const row = el.shadowRoot?.querySelector('tr[data-instance-name="gemini-named"]');
    const testBtn = Array.from(row?.querySelectorAll('sl-button') ?? []).find((b) =>
      b.textContent?.includes('Test')
    ) as HTMLElement | undefined;
    expect(testBtn).toBeDefined();
    testBtn?.click();
    await settle();

    const dialogText = shadowText(el);
    expect(dialogText).toContain('This sends one request to the provider and may incur charges.');
    expect(dialogText).toContain('project.read');
    expect(dialogText).toContain('project.secret_read');

    const projectSelect = el.shadowRoot?.querySelector('sl-select[name="testProject"]') as
      | (HTMLElement & { value: string })
      | null;
    expect(projectSelect).not.toBeNull();
    expect(projectSelect?.getAttribute('label')).toBe('Project (required)');

    // Run Test must be disabled until a project is chosen for project_or_hub
    const runBtn = Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).find((b) =>
      b.textContent?.includes('Run Test')
    ) as HTMLElement | undefined;
    expect(runBtn).toBeDefined();
    expect(runBtn?.hasAttribute('disabled')).toBe(true);

    // Choose a project -> Run Test becomes enabled
    if (projectSelect) {
      projectSelect.value = 'proj-1';
      projectSelect.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    }
    await settle();
    expect(runBtn?.hasAttribute('disabled')).toBe(false);

    // Click Run Test
    runBtn?.click();
    await settle();

    const resultEl = el.shadowRoot?.querySelector('[data-testid="probe-result"]');
    expect(resultEl).not.toBeNull();
    const resText = resultEl?.textContent ?? '';
    expect(resText).toContain('success');
    expect(resText).toContain('125 ms');
    expect(resText).toContain('gemini-decision-1');
    expect(resText).toContain('Model unreported');
    expect(resText).toContain('Usage unavailable');
    expect(resText).toContain('resolved: project v2');
  });

  it('hides project selector and enables Run Test immediately for ADC and owned-key instances', async () => {
    setFeatureFlag(SYSTEM_ONE_FLAG, true);
    apiFetch.mockImplementation((path: string) => {
      if (path === '/api/v1/admin/system-one/adapters') {
        return Promise.resolve(json({ adapters: SAMPLE_ADAPTERS }));
      }
      if (path === '/api/v1/admin/system-one/instances') {
        return Promise.resolve(json({ instances: SAMPLE_INSTANCES, totalCount: 3 }));
      }
      return Promise.reject(new Error(`Unexpected request: ${path}`));
    });

    const el = await mount();
    const adcRow = el.shadowRoot?.querySelector('tr[data-instance-name="gemini-adc"]');
    const testBtn = Array.from(adcRow?.querySelectorAll('sl-button') ?? []).find((b) =>
      b.textContent?.includes('Test')
    ) as HTMLElement | undefined;
    testBtn?.click();
    await settle();

    expect(el.shadowRoot?.querySelector('sl-select[name="testProject"]')).toBeNull();
    const runBtn = Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).find((b) =>
      b.textContent?.includes('Run Test')
    ) as HTMLElement | undefined;
    expect(runBtn?.hasAttribute('disabled')).toBe(false);
  });

  it('C1 regression: nested sl-select sl-after-hide does not close Create or Test dialog or wipe API key', async () => {
    setFeatureFlag(SYSTEM_ONE_FLAG, true);
    apiFetch.mockImplementation((path: string) => {
      if (path === '/api/v1/admin/system-one/adapters') {
        return Promise.resolve(json({ adapters: SAMPLE_ADAPTERS }));
      }
      if (path === '/api/v1/admin/system-one/instances') {
        return Promise.resolve(json({ instances: SAMPLE_INSTANCES, totalCount: 3 }));
      }
      if (path === '/api/v1/projects') {
        return Promise.resolve(
          json({ projects: [{ id: 'proj-1', name: 'Alpha', slug: 'alpha' }] })
        );
      }
      return Promise.reject(new Error(`Unexpected request: ${path}`));
    });

    const el = await mount();

    // Open Create dialog and enter an API key
    const addBtn = Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).find((b) =>
      b.textContent?.includes('Add Provider Instance')
    ) as HTMLElement | undefined;
    addBtn?.click();
    await settle();

    const createDialog = el.shadowRoot?.querySelector(
      'sl-dialog[label="Add System One Provider Instance"]'
    );
    expect(createDialog?.hasAttribute('open')).toBe(true);

    const apiKeyInput = createDialog?.querySelector('sl-input[name="apiKey"]') as
      | (HTMLElement & { value: string })
      | null;
    expect(apiKeyInput).not.toBeNull();
    if (apiKeyInput) {
      apiKeyInput.value = 'synthetic-secret-key';
      apiKeyInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    }
    await settle();

    // Simulate nested sl-select firing bubbling sl-after-hide when its menu closes
    const adapterSelect = createDialog?.querySelector('sl-select[name="adapter"]');
    adapterSelect?.dispatchEvent(
      new CustomEvent('sl-after-hide', { bubbles: true, composed: true })
    );
    await settle();

    // Dialog must remain open and API key must remain intact
    expect(createDialog?.hasAttribute('open')).toBe(true);
    expect(
      (
        createDialog?.querySelector('sl-input[name="apiKey"]') as
          | (HTMLElement & { value: string })
          | null
      )?.value
    ).toBe('synthetic-secret-key');

    // Close Create dialog legitimately (target === currentTarget)
    createDialog?.dispatchEvent(new CustomEvent('sl-after-hide', { bubbles: false }));
    await settle();
    expect(createDialog?.hasAttribute('open')).toBe(false);

    // Now open Test dialog for gemini-named and dispatch bubbling sl-after-hide from testProject select
    const row = el.shadowRoot?.querySelector('tr[data-instance-name="gemini-named"]');
    const testBtn = Array.from(row?.querySelectorAll('sl-button') ?? []).find((b) =>
      b.textContent?.includes('Test')
    ) as HTMLElement | undefined;
    testBtn?.click();
    await settle();

    const testDialog = el.shadowRoot?.querySelector(
      'sl-dialog[label="Test Provider Instance: gemini-named"]'
    );
    expect(testDialog?.hasAttribute('open')).toBe(true);
    const projectSelect = testDialog?.querySelector('sl-select[name="testProject"]');
    projectSelect?.dispatchEvent(
      new CustomEvent('sl-after-hide', { bubbles: true, composed: true })
    );
    await settle();
    expect(testDialog?.hasAttribute('open')).toBe(true);
  });

  it('creates instances for owned_api_key, secret_ref, and ADC, clearing API key on submit and error', async () => {
    setFeatureFlag(SYSTEM_ONE_FLAG, true);
    const postedBodies: Array<Record<string, unknown>> = [];
    let failNextPost = false;

    apiFetch.mockImplementation((path: string, init?: RequestInit) => {
      if (path === '/api/v1/admin/system-one/adapters') {
        return Promise.resolve(json({ adapters: SAMPLE_ADAPTERS }));
      }
      if (path === '/api/v1/admin/system-one/instances' && !init?.method) {
        return Promise.resolve(json({ instances: SAMPLE_INSTANCES, totalCount: 3 }));
      }
      if (path === '/api/v1/admin/system-one/instances' && init?.method === 'POST') {
        const raw = typeof init.body === 'string' ? init.body : '{}';
        postedBodies.push(JSON.parse(raw) as Record<string, unknown>);
        if (failNextPost) {
          failNextPost = false;
          return Promise.resolve(json({ error: { message: 'validation rejected' } }, 400));
        }
        return Promise.resolve(json(SAMPLE_INSTANCES[0], 201));
      }
      return Promise.reject(new Error(`Unexpected request: ${path}`));
    });

    const el = await mount();
    const openCreate = async (): Promise<Element> => {
      const addBtn = Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).find((b) =>
        b.textContent?.includes('Add Provider Instance')
      ) as HTMLElement;
      addBtn.click();
      await settle();
      return el.shadowRoot!.querySelector('sl-dialog[label="Add System One Provider Instance"]')!;
    };
    const setVal = (parent: Element, selector: string, val: string, event = 'sl-input'): void => {
      const input = parent.querySelector(selector) as HTMLElement & { value: string };
      input.value = val;
      input.dispatchEvent(new CustomEvent(event, { bubbles: true, composed: true }));
    };

    // 1. Owned API key — error path still clears key immediately
    failNextPost = true;
    let dlg = await openCreate();
    setVal(dlg, 'sl-input[name="name"]', 'owned-err');
    setVal(dlg, 'sl-select[name="modelSelect"]', 'gemini-decision-1', 'sl-change');
    setVal(dlg, 'sl-input[name="apiKey"]', 'synthetic-key-error');
    await settle();
    dlg.querySelector('form')?.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle();
    expect(
      (dlg.querySelector('sl-input[name="apiKey"]') as HTMLElement & { value: string }).value
    ).toBe('');
    expect(shadowText(el)).toContain('validation rejected');

    // 2. Owned API key — success path clears key and submits expected payload
    setVal(dlg, 'sl-input[name="apiKey"]', 'synthetic-key-ok');
    await settle();
    dlg.querySelector('form')?.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle();
    expect(postedBodies[1]).toMatchObject({
      name: 'owned-err',
      adapter: 'gemini_decisions',
      model: 'gemini-decision-1',
      auth: { kind: 'api_key', apiKey: 'synthetic-key-ok' },
    });
    expect(dlg.hasAttribute('open')).toBe(false);

    // 3. Named secret_ref
    dlg = await openCreate();
    setVal(dlg, 'sl-radio-group[name="authMode"]', 'secret_ref', 'sl-change');
    await settle();
    setVal(dlg, 'sl-input[name="name"]', 'named-one');
    setVal(dlg, 'sl-select[name="modelSelect"]', 'gemini-decision-1', 'sl-change');
    await settle();
    dlg.querySelector('form')?.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle();
    expect(postedBodies[2]).toMatchObject({
      name: 'named-one',
      adapter: 'gemini_decisions',
      endpoint: 'https://generativelanguage.googleapis.com',
      auth: { kind: 'api_key', secretRef: { name: 'GEMINI_API_KEY', scope: 'project_or_hub' } },
    });

    // 4. ADC (google_access_token)
    dlg = await openCreate();
    setVal(dlg, 'sl-radio-group[name="authMode"]', 'google_access_token', 'sl-change');
    await settle();
    setVal(dlg, 'sl-input[name="name"]', 'adc-one');
    setVal(dlg, 'sl-select[name="modelSelect"]', 'gemini-decision-1', 'sl-change');
    setVal(
      dlg,
      'sl-textarea[name="scopes"]',
      'https://www.googleapis.com/auth/generative-language https://www.googleapis.com/auth/cloud-platform'
    );
    setVal(dlg, 'sl-input[name="quotaProject"]', 'my-gcp-proj');
    await settle();
    dlg.querySelector('form')?.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle();
    expect(postedBodies[3]).toMatchObject({
      name: 'adc-one',
      adapter: 'gemini_decisions',
      endpoint: 'https://generativelanguage.googleapis.com',
      auth: {
        kind: 'google_access_token',
        scopes: [
          'https://www.googleapis.com/auth/generative-language',
          'https://www.googleapis.com/auth/cloud-platform',
        ],
      },
      options: { quota_project: 'my-gcp-proj' },
    });
  });

  it('requires confirmation before sending DELETE and reloads list', async () => {
    setFeatureFlag(SYSTEM_ONE_FLAG, true);
    const deleteCalls: string[] = [];
    apiFetch.mockImplementation((path: string, init?: RequestInit) => {
      if (path === '/api/v1/admin/system-one/adapters') {
        return Promise.resolve(json({ adapters: SAMPLE_ADAPTERS }));
      }
      if (path === '/api/v1/admin/system-one/instances') {
        return Promise.resolve(json({ instances: SAMPLE_INSTANCES, totalCount: 3 }));
      }
      if (path.startsWith('/api/v1/admin/system-one/instances/') && init?.method === 'DELETE') {
        deleteCalls.push(path);
        return Promise.resolve(json({}, 204));
      }
      return Promise.reject(new Error(`Unexpected request: ${path}`));
    });

    const el = await mount();
    const row = el.shadowRoot?.querySelector('tr[data-instance-name="typesafe-owned"]');
    const delBtn = Array.from(row?.querySelectorAll('sl-button') ?? []).find((b) =>
      b.textContent?.includes('Delete')
    ) as HTMLElement;
    delBtn.click();
    await settle();

    // Must not have called DELETE before confirmation
    expect(deleteCalls).toHaveLength(0);

    const confirmBtn = Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).find((b) =>
      b.textContent?.includes('Delete Instance')
    ) as HTMLElement;
    confirmBtn.click();
    await settle();

    expect(deleteCalls).toEqual(['/api/v1/admin/system-one/instances/typesafe-owned']);
  });

  it('sends exact probe payload, deduplicates double-clicks, and ignores stale results on close/reopen (R1)', async () => {
    setFeatureFlag(SYSTEM_ONE_FLAG, true);
    const probeRequests: Array<{ path: string; body: Record<string, unknown> }> = [];
    let resolveFirstProbe!: (res: Response) => void;

    apiFetch.mockImplementation((path: string, init?: RequestInit) => {
      if (path === '/api/v1/admin/system-one/adapters') {
        return Promise.resolve(json({ adapters: SAMPLE_ADAPTERS }));
      }
      if (path === '/api/v1/admin/system-one/instances') {
        return Promise.resolve(json({ instances: SAMPLE_INSTANCES, totalCount: 3 }));
      }
      if (path === '/api/v1/projects') {
        return Promise.resolve(
          json({ projects: [{ id: 'proj-1', name: 'Alpha', slug: 'alpha' }] })
        );
      }
      if (path.endsWith('/probe') && init?.method === 'POST') {
        const raw = typeof init.body === 'string' ? init.body : '{}';
        probeRequests.push({
          path,
          body: JSON.parse(raw) as Record<string, unknown>,
        });
        return new Promise<Response>((resolve) => {
          resolveFirstProbe = resolve;
        });
      }
      return Promise.reject(new Error(`Unexpected request: ${path}`));
    });

    const el = await mount();

    // Open Test on gemini-named and select project
    const rowA = el.shadowRoot?.querySelector('tr[data-instance-name="gemini-named"]');
    Array.from(rowA?.querySelectorAll('sl-button') ?? [])
      .find((b) => b.textContent?.includes('Test'))
      ?.dispatchEvent(new MouseEvent('click', { bubbles: true }));
    await settle();

    const projectSelect = el.shadowRoot?.querySelector(
      'sl-select[name="testProject"]'
    ) as HTMLElement & { value: string };
    projectSelect.value = 'proj-1';
    projectSelect.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await settle();

    // Click Run Test twice rapidly -> must send ONLY ONE probe request
    const runBtn = Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).find((b) =>
      b.textContent?.includes('Run Test')
    ) as HTMLElement;
    runBtn.click();
    runBtn.click();
    await settle();

    expect(probeRequests).toHaveLength(1);
    expect(probeRequests[0]?.path).toBe('/api/v1/admin/system-one/instances/gemini-named/probe');
    expect(probeRequests[0]?.body).toMatchObject({
      project: 'proj-1',
      probe: { text: expect.any(String) as unknown },
      spec: {
        version: 1,
        questions: [
          {
            id: 'q1',
            type: 'binary',
            instructions: expect.any(String) as unknown,
          },
        ],
        output: { question: 'q1' },
      },
    });
    const firstQuestion = ((
      probeRequests[0]?.body.spec as { questions?: Array<Record<string, unknown>> }
    )?.questions ?? [])[0];
    expect(firstQuestion).not.toHaveProperty('question');

    // Close dialog and reopen for gemini-adc BEFORE first probe resolves (R1)
    const closeBtn = Array.from(
      el.shadowRoot
        ?.querySelector('sl-dialog[label="Test Provider Instance: gemini-named"]')
        ?.querySelectorAll('sl-button') ?? []
    ).find((b) => b.textContent?.includes('Close')) as HTMLElement;
    closeBtn.click();
    await settle();

    const rowB = el.shadowRoot?.querySelector('tr[data-instance-name="gemini-adc"]');
    Array.from(rowB?.querySelectorAll('sl-button') ?? [])
      .find((b) => b.textContent?.includes('Test'))
      ?.dispatchEvent(new MouseEvent('click', { bubbles: true }));
    await settle();

    // Now resolve the stale probe for gemini-named
    resolveFirstProbe(
      json({
        class: 'success',
        evaluation: {
          eval_id: 'stale-ev',
          configured_model: 'gemini-decision-1',
          resolved_model: 'stale-model-should-not-appear',
          class: 'success',
          elapsed: 50_000_000,
        },
      })
    );
    await settle();

    // Stale result must NOT appear under gemini-adc
    expect(el.shadowRoot?.querySelector('[data-testid="probe-result"]')).toBeNull();
    expect(shadowText(el)).not.toContain('stale-model-should-not-appear');
  });

  it('follows nextCursor pagination when listing instances', async () => {
    setFeatureFlag(SYSTEM_ONE_FLAG, true);
    apiFetch.mockImplementation((path: string) => {
      if (path === '/api/v1/admin/system-one/adapters') {
        return Promise.resolve(json({ adapters: SAMPLE_ADAPTERS }));
      }
      if (path === '/api/v1/admin/system-one/instances') {
        return Promise.resolve(
          json({ instances: [SAMPLE_INSTANCES[0]], nextCursor: 'page-2', totalCount: 2 })
        );
      }
      if (path === '/api/v1/admin/system-one/instances?cursor=page-2&limit=200') {
        return Promise.resolve(json({ instances: [SAMPLE_INSTANCES[1]], totalCount: 2 }));
      }
      return Promise.reject(new Error(`Unexpected request: ${path}`));
    });

    const el = await mount();
    const text = shadowText(el);
    expect(text).toContain('gemini-named');
    expect(text).toContain('gemini-adc');
  });

  it('scopes decorative 2.5rem icon styling to direct empty/error-state icons, not button prefix icons', async () => {
    setFeatureFlag(SYSTEM_ONE_FLAG, true);
    apiFetch.mockImplementation((path: string) => {
      if (path === '/api/v1/admin/system-one/adapters') {
        return Promise.resolve(json({ adapters: SAMPLE_ADAPTERS }));
      }
      if (path === '/api/v1/admin/system-one/instances') {
        return Promise.resolve(json({ instances: [], totalCount: 0 }));
      }
      return Promise.reject(new Error(`Unexpected request: ${path}`));
    });

    const el = await mount();
    const emptyState = el.shadowRoot?.querySelector('.empty-state');
    expect(emptyState).not.toBeNull();

    const decorativeIcon = emptyState?.querySelector(':scope > sl-icon');
    const buttonPrefixIcon = emptyState?.querySelector('sl-button sl-icon[slot="prefix"]');
    expect(decorativeIcon?.getAttribute('name')).toBe('robot');
    expect(buttonPrefixIcon?.getAttribute('name')).toBe('plus-lg');

    // Verify stylesheet selectors: decorative rule uses child combinator so nested button icons do not match.
    const cssText = (
      Array.isArray(mod.ScionPageAdminSystemOne.styles)
        ? mod.ScionPageAdminSystemOne.styles
        : [mod.ScionPageAdminSystemOne.styles]
    )
      .map((s) => s.cssText)
      .join('\n');
    expect(cssText).toContain('.empty-state > sl-icon');
    expect(cssText).toContain('.error-state > sl-icon');
    expect(cssText).not.toMatch(/\.empty-state\s+sl-icon\b/);
    expect(cssText).not.toMatch(/\.error-state\s+sl-icon\b/);

    expect(decorativeIcon?.matches('.empty-state > sl-icon')).toBe(true);
    expect(buttonPrefixIcon?.matches('.empty-state > sl-icon')).toBe(false);

    // Verify computed styles in shadow root: decorative icon keeps 2.5rem (40px) while button prefix icon does not.
    const decorativeStyle = window.getComputedStyle(decorativeIcon!);
    const buttonIconStyle = window.getComputedStyle(buttonPrefixIcon!);
    expect(decorativeStyle.fontSize).toBe('40px');
    expect(decorativeStyle.opacity).toBe('0.6');
    expect(buttonIconStyle.fontSize).not.toBe('40px');
    expect(buttonIconStyle.opacity).not.toBe('0.6');

    // Error state decorative icon keeps the 2.5rem (40px) rule too.
    el.remove();
    apiFetch.mockImplementation((path: string) => {
      if (path === '/api/v1/admin/system-one/adapters') {
        return Promise.resolve(json({ adapters: SAMPLE_ADAPTERS }));
      }
      if (path === '/api/v1/admin/system-one/instances') {
        return Promise.resolve(json({ error: { message: 'backend unavailable' } }, 500));
      }
      return Promise.reject(new Error(`Unexpected request: ${path}`));
    });
    const errEl = await mount();
    const errorIcon = errEl.shadowRoot?.querySelector('.error-state > sl-icon');
    expect(errorIcon?.getAttribute('name')).toBe('exclamation-triangle');
    expect(errorIcon?.matches('.error-state > sl-icon')).toBe(true);
    expect(window.getComputedStyle(errorIcon!).fontSize).toBe('40px');
  });

  it('renders knownModels dropdown with Other write-in, adapter switch behavior, and empty-catalog fallback', async () => {
    setFeatureFlag(SYSTEM_ONE_FLAG, true);
    const postedBodies: Array<Record<string, unknown>> = [];

    apiFetch.mockImplementation((path: string, init?: RequestInit) => {
      if (path === '/api/v1/admin/system-one/adapters') {
        return Promise.resolve(json({ adapters: SAMPLE_ADAPTERS }));
      }
      if (path === '/api/v1/admin/system-one/instances' && !init?.method) {
        return Promise.resolve(json({ instances: [], totalCount: 0 }));
      }
      if (path === '/api/v1/admin/system-one/instances' && init?.method === 'POST') {
        const raw = typeof init.body === 'string' ? init.body : '{}';
        postedBodies.push(JSON.parse(raw) as Record<string, unknown>);
        return Promise.resolve(json(SAMPLE_INSTANCES[0], 201));
      }
      return Promise.reject(new Error(`Unexpected request: ${path}`));
    });

    const el = await mount();
    const addBtn = Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).find((b) =>
      b.textContent?.includes('Add Provider Instance')
    ) as HTMLElement;
    addBtn.click();
    await settle();

    const dlg = el.shadowRoot!.querySelector(
      'sl-dialog[label="Add System One Provider Instance"]'
    )!;
    const setVal = (selector: string, val: string, event = 'sl-input'): void => {
      const input = dlg.querySelector(selector) as HTMLElement & { value: string };
      input.value = val;
      input.dispatchEvent(new CustomEvent(event, { bubbles: true, composed: true }));
    };

    // 1. Adapter with knownModels shows dropdown + help text + Other option, no write-in input initially.
    const modelSelect = dlg.querySelector('sl-select[name="modelSelect"]');
    expect(modelSelect).not.toBeNull();
    expect(modelSelect?.getAttribute('help-text')).toBe(KNOWN_MODELS_HELP_TEXT);
    const options = Array.from(modelSelect?.querySelectorAll('sl-option') ?? []).map((o) => ({
      value: o.getAttribute('value'),
      text: o.textContent?.trim(),
    }));
    expect(options).toEqual([
      { value: 'gemini-decision-1', text: 'Gemini Decision 1 (gemini-decision-1)' },
      { value: OTHER_MODEL_OPTION, text: 'Other (enter model ID)' },
    ]);
    expect(dlg.querySelector('sl-input[name="model"]')).toBeNull();

    // 2. Pick catalog model, then switch adapter -> clears selection and shows hint; empty catalog is write-in only.
    setVal('sl-select[name="modelSelect"]', 'gemini-decision-1', 'sl-change');
    await settle();
    setVal('sl-select[name="adapter"]', 'typesafe', 'sl-change');
    await settle();

    expect(dlg.querySelector('sl-select[name="modelSelect"]')).toBeNull();
    const tsModelInput = dlg.querySelector('sl-input[name="model"]') as
      | (HTMLElement & { value: string })
      | null;
    expect(tsModelInput).not.toBeNull();
    expect(tsModelInput?.value).toBe('');
    const clearHint = dlg.querySelector('[data-testid="model-switch-hint"]');
    expect(clearHint?.textContent).toContain('Cleared "gemini-decision-1"');

    // 3. Type custom value on empty-catalog adapter, switch to catalog adapter -> keeps custom value in Other mode + hint.
    setVal('sl-input[name="model"]', 'custom-exp-model');
    await settle();
    setVal('sl-select[name="adapter"]', 'gemini_decisions', 'sl-change');
    await settle();

    const gemSelectAfterSwitch = dlg.querySelector('sl-select[name="modelSelect"]') as
      | (HTMLElement & { value: string })
      | null;
    expect(gemSelectAfterSwitch?.value).toBe(OTHER_MODEL_OPTION);
    const gemCustomInput = dlg.querySelector('sl-input[name="model"]') as
      | (HTMLElement & { value: string })
      | null;
    expect(gemCustomInput?.value).toBe('custom-exp-model');
    const keepHint = dlg.querySelector('[data-testid="model-switch-hint"]');
    expect(keepHint?.textContent).toContain('Kept custom model "custom-exp-model"');

    // 4. Submit with Other custom model ID sends the custom value.
    setVal('sl-input[name="name"]', 'custom-gemini');
    setVal('sl-input[name="apiKey"]', 'synthetic-key-custom');
    await settle();
    dlg.querySelector('form')?.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle();

    expect(postedBodies[0]).toMatchObject({
      name: 'custom-gemini',
      adapter: 'gemini_decisions',
      model: 'custom-exp-model',
    });
  });

  it('renders served_version_mismatch note label in probe result', async () => {
    setFeatureFlag(SYSTEM_ONE_FLAG, true);
    apiFetch.mockImplementation((path: string, init?: RequestInit) => {
      if (path === '/api/v1/admin/system-one/adapters') {
        return Promise.resolve(json({ adapters: SAMPLE_ADAPTERS }));
      }
      if (path === '/api/v1/admin/system-one/instances') {
        return Promise.resolve(json({ instances: SAMPLE_INSTANCES, totalCount: 3 }));
      }
      if (path === '/api/v1/projects') {
        return Promise.resolve(
          json({ projects: [{ id: 'proj-1', name: 'Alpha', slug: 'alpha' }] })
        );
      }
      if (
        path === '/api/v1/admin/system-one/instances/gemini-named/probe' &&
        init?.method === 'POST'
      ) {
        return Promise.resolve(
          json({
            class: 'success',
            decision: { kind: 'judgment_bool', bool: true },
            evaluation: {
              eval_id: 'ev-mismatch',
              configured_model: 'jev-1.14.0',
              resolved_model: 'jev-1.15.0',
              class: 'success',
              notes: ['served_version_mismatch'],
              elapsed: 85_000_000,
            },
          })
        );
      }
      return Promise.reject(new Error(`Unexpected request: ${path}`));
    });

    const el = await mount();
    const row = el.shadowRoot?.querySelector('tr[data-instance-name="gemini-named"]');
    const testBtn = Array.from(row?.querySelectorAll('sl-button') ?? []).find((b) =>
      b.textContent?.includes('Test')
    ) as HTMLElement | undefined;
    expect(testBtn).toBeDefined();
    testBtn?.click();
    await settle();

    const projectSelect = el.shadowRoot?.querySelector('sl-select[name="testProject"]') as
      | (HTMLElement & { value: string })
      | null;
    if (projectSelect) {
      projectSelect.value = 'proj-1';
      projectSelect.dispatchEvent(new Event('sl-change', { bubbles: true, composed: true }));
    }
    const runBtn = Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).find((b) =>
      b.textContent?.includes('Run Test')
    ) as HTMLElement | undefined;
    expect(runBtn).toBeDefined();
    runBtn?.click();
    await settle();

    const resultEl = el.shadowRoot?.querySelector('[data-testid="probe-result"]');
    expect(resultEl?.textContent).toContain('jev-1.15.0');
    expect(resultEl?.textContent).toContain('served version mismatch');
  });

  it('edits owned_api_key instance: immutable fields read-only, write-only key optional, clears key on submit/error', async () => {
    setFeatureFlag(SYSTEM_ONE_FLAG, true);
    const patchRequests: Array<{ path: string; body: Record<string, unknown> }> = [];
    let failNextPatch = false;

    apiFetch.mockImplementation((path: string, init?: RequestInit) => {
      if (path === '/api/v1/admin/system-one/adapters') {
        return Promise.resolve(json({ adapters: SAMPLE_ADAPTERS }));
      }
      if (path === '/api/v1/admin/system-one/instances' && !init?.method) {
        return Promise.resolve(json({ instances: SAMPLE_INSTANCES, totalCount: 3 }));
      }
      if (path === '/api/v1/admin/system-one/instances/typesafe-owned' && !init?.method) {
        return Promise.resolve(json({ ...SAMPLE_INSTANCES[2]!, revision: 3 }));
      }
      if (
        path === '/api/v1/admin/system-one/instances/typesafe-owned' &&
        init?.method === 'PATCH'
      ) {
        const raw = typeof init.body === 'string' ? init.body : '{}';
        patchRequests.push({ path, body: JSON.parse(raw) as Record<string, unknown> });
        if (failNextPatch) {
          failNextPatch = false;
          return Promise.resolve(json({ error: { message: 'invalid endpoint' } }, 400));
        }
        return Promise.resolve(json({ ...SAMPLE_INSTANCES[2]!, revision: 4 }));
      }
      return Promise.reject(new Error(`Unexpected request: ${path}`));
    });

    const el = await mount();
    const row = el.shadowRoot?.querySelector('tr[data-instance-name="typesafe-owned"]');
    const editBtn = Array.from(row?.querySelectorAll('sl-button') ?? []).find((b) =>
      b.textContent?.includes('Edit')
    ) as HTMLElement;
    expect(editBtn).toBeDefined();
    editBtn.click();
    await settle();

    const dlg = el.shadowRoot!.querySelector(
      'sl-dialog[label="Edit Provider Instance: typesafe-owned"]'
    )!;
    expect(dlg.hasAttribute('open')).toBe(true);

    // Name, adapter, and auth mode are read-only (no editable controls)
    expect(dlg.querySelector('sl-input[name="name"]')).toBeNull();
    expect(dlg.querySelector('sl-select[name="adapter"]')).toBeNull();
    expect(dlg.querySelector('sl-radio-group[name="authMode"]')).toBeNull();
    const immutable = dlg.querySelector('[data-testid="edit-immutable-fields"]');
    expect(immutable?.textContent).toContain('typesafe-owned');
    expect(immutable?.textContent).toContain('TypeSafe (typesafe)');
    expect(immutable?.textContent).toContain('Instance-owned API key');

    // Write-only API key input starts empty and is optional
    const apiKeyInput = dlg.querySelector('sl-input[name="apiKey"]') as HTMLElement & {
      value: string;
    };
    expect(apiKeyInput).not.toBeNull();
    expect(apiKeyInput.value).toBe('');
    expect(apiKeyInput.hasAttribute('required')).toBe(false);

    // Endpoint is editable for owned_api_key
    const endpointInput = dlg.querySelector('sl-input[name="endpoint"]') as HTMLElement & {
      value: string;
    };
    expect(endpointInput.hasAttribute('disabled')).toBe(false);
    expect(endpointInput.value).toBe('https://custom.typesafe.example');

    // 1. Update model + endpoint without rotating API key -> auth omitted, expectedRevision sent
    const modelInput = dlg.querySelector('sl-input[name="model"]') as HTMLElement & {
      value: string;
    };
    modelInput.value = 'jev-1.15.0';
    modelInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    endpointInput.value = '';
    endpointInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    await settle();

    dlg.querySelector('form')?.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle();

    expect(patchRequests).toHaveLength(1);
    expect(patchRequests[0]?.body).toEqual({
      model: 'jev-1.15.0',
      endpoint: '',
      enabled: true,
      expectedRevision: 3,
    });
    expect(patchRequests[0]?.body).not.toHaveProperty('auth');
    expect(patchRequests[0]?.body).not.toHaveProperty('name');
    expect(patchRequests[0]?.body).not.toHaveProperty('adapter');
    expect(dlg.hasAttribute('open')).toBe(false);

    // 2. Reopen and rotate key: error path still clears key immediately, then success sends auth.apiKey (no kind)
    failNextPatch = true;
    editBtn.click();
    await settle();
    const dlg2 = el.shadowRoot!.querySelector(
      'sl-dialog[label="Edit Provider Instance: typesafe-owned"]'
    )!;
    const keyInput2 = dlg2.querySelector('sl-input[name="apiKey"]') as HTMLElement & {
      value: string;
    };
    keyInput2.value = 'synthetic-rotated-key-err';
    keyInput2.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    await settle();
    dlg2.querySelector('form')?.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle();

    expect(keyInput2.value).toBe('');
    expect(shadowText(el)).toContain('invalid endpoint');

    keyInput2.value = 'synthetic-rotated-key-ok';
    keyInput2.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    await settle();
    dlg2.querySelector('form')?.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle();

    expect(patchRequests[2]?.body).toEqual({
      model: 'jev-1.14.0',
      endpoint: 'https://custom.typesafe.example',
      enabled: true,
      expectedRevision: 3,
      auth: { apiKey: 'synthetic-rotated-key-ok' },
    });
    expect(patchRequests[2]?.body.auth).not.toHaveProperty('kind');
  });

  it('edits secret_ref and google_access_token instances with locked endpoints and in-place credentials', async () => {
    setFeatureFlag(SYSTEM_ONE_FLAG, true);
    const patchRequests: Array<{ path: string; body: Record<string, unknown> }> = [];
    const adcWithOptions: Instance = {
      ...SAMPLE_INSTANCES[1]!,
      options: { quota_project: 'old-gcp-proj', custom_flag: 'keep-me' },
      revision: 2,
    };

    apiFetch.mockImplementation((path: string, init?: RequestInit) => {
      if (path === '/api/v1/admin/system-one/adapters') {
        return Promise.resolve(json({ adapters: SAMPLE_ADAPTERS }));
      }
      if (path === '/api/v1/admin/system-one/instances' && !init?.method) {
        return Promise.resolve(
          json({ instances: [SAMPLE_INSTANCES[0]!, adcWithOptions], totalCount: 2 })
        );
      }
      if (path === '/api/v1/admin/system-one/instances/gemini-named' && !init?.method) {
        return Promise.resolve(json({ ...SAMPLE_INSTANCES[0]!, model: 'gemini-custom-9' }));
      }
      if (path === '/api/v1/admin/system-one/instances/gemini-adc' && !init?.method) {
        return Promise.resolve(json(adcWithOptions));
      }
      if (path.startsWith('/api/v1/admin/system-one/instances/') && init?.method === 'PATCH') {
        const raw = typeof init.body === 'string' ? init.body : '{}';
        patchRequests.push({ path, body: JSON.parse(raw) as Record<string, unknown> });
        return Promise.resolve(json(SAMPLE_INSTANCES[0]));
      }
      return Promise.reject(new Error(`Unexpected request: ${path}`));
    });

    const el = await mount();

    // 1. secret_ref instance: custom model opens in Other mode, endpoint locked, secretRef updated
    const namedRow = el.shadowRoot?.querySelector('tr[data-instance-name="gemini-named"]');
    Array.from(namedRow?.querySelectorAll('sl-button') ?? [])
      .find((b) => b.textContent?.includes('Edit'))
      ?.dispatchEvent(new MouseEvent('click', { bubbles: true }));
    await settle();

    const namedDlg = el.shadowRoot!.querySelector(
      'sl-dialog[label="Edit Provider Instance: gemini-named"]'
    )!;
    const namedEndpoint = namedDlg.querySelector('sl-input[name="endpoint"]')!;
    expect(namedEndpoint.hasAttribute('disabled')).toBe(true);
    expect(namedEndpoint.hasAttribute('readonly')).toBe(true);

    // Unknown model initializes into OTHER_MODEL_OPTION via initModelFieldState
    expect(
      (namedDlg.querySelector('sl-select[name="modelSelect"]') as HTMLElement & { value: string })
        .value
    ).toBe(OTHER_MODEL_OPTION);
    expect(
      (namedDlg.querySelector('sl-input[name="model"]') as HTMLElement & { value: string }).value
    ).toBe('gemini-custom-9');

    // Update secretName and secretScope
    const secName = namedDlg.querySelector('sl-select[name="secretName"]') as HTMLElement & {
      value: string;
    };
    secName.value = 'GEMINI_TEAM_KEY';
    secName.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    const secScope = namedDlg.querySelector('sl-select[name="secretScope"]') as HTMLElement & {
      value: string;
    };
    secScope.value = 'hub';
    secScope.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await settle();

    namedDlg.querySelector('form')?.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle();

    expect(patchRequests[0]).toEqual({
      path: '/api/v1/admin/system-one/instances/gemini-named',
      body: {
        model: 'gemini-custom-9',
        enabled: true,
        expectedRevision: 1,
        auth: {
          secretRef: { name: 'GEMINI_TEAM_KEY', scope: 'hub' },
        },
      },
    });
    expect(patchRequests[0]?.body).not.toHaveProperty('endpoint');

    // 2. google_access_token instance: endpoint locked, quotaProject initialized from options, preserves sibling options
    const adcRow = el.shadowRoot?.querySelector('tr[data-instance-name="gemini-adc"]');
    Array.from(adcRow?.querySelectorAll('sl-button') ?? [])
      .find((b) => b.textContent?.includes('Edit'))
      ?.dispatchEvent(new MouseEvent('click', { bubbles: true }));
    await settle();

    const adcDlg = el.shadowRoot!.querySelector(
      'sl-dialog[label="Edit Provider Instance: gemini-adc"]'
    )!;
    expect(adcDlg.querySelector('sl-input[name="endpoint"]')?.hasAttribute('disabled')).toBe(true);
    const qpInput = adcDlg.querySelector('sl-input[name="quotaProject"]') as HTMLElement & {
      value: string;
    };
    expect(qpInput.value).toBe('old-gcp-proj');

    qpInput.value = 'new-gcp-proj';
    qpInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    const scopesInput = adcDlg.querySelector('sl-textarea[name="scopes"]') as HTMLElement & {
      value: string;
    };
    scopesInput.value =
      'https://www.googleapis.com/auth/generative-language https://www.googleapis.com/auth/cloud-platform';
    scopesInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    await settle();

    adcDlg.querySelector('form')?.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle();

    expect(patchRequests[1]).toEqual({
      path: '/api/v1/admin/system-one/instances/gemini-adc',
      body: {
        model: 'gemini-decision-1',
        enabled: true,
        expectedRevision: 2,
        auth: {
          scopes: [
            'https://www.googleapis.com/auth/generative-language',
            'https://www.googleapis.com/auth/cloud-platform',
          ],
        },
        options: {
          custom_flag: 'keep-me',
          quota_project: 'new-gcp-proj',
        },
      },
    });
  });

  it('handles 409 revision conflict clearly and reloads latest revision on demand', async () => {
    setFeatureFlag(SYSTEM_ONE_FLAG, true);
    let currentRevision = 1;
    const patchRevisions: number[] = [];

    apiFetch.mockImplementation((path: string, init?: RequestInit) => {
      if (path === '/api/v1/admin/system-one/adapters') {
        return Promise.resolve(json({ adapters: SAMPLE_ADAPTERS }));
      }
      if (path === '/api/v1/admin/system-one/instances' && !init?.method) {
        return Promise.resolve(json({ instances: SAMPLE_INSTANCES, totalCount: 3 }));
      }
      if (path === '/api/v1/admin/system-one/instances/typesafe-owned' && !init?.method) {
        return Promise.resolve(json({ ...SAMPLE_INSTANCES[2]!, revision: currentRevision }));
      }
      if (
        path === '/api/v1/admin/system-one/instances/typesafe-owned' &&
        init?.method === 'PATCH'
      ) {
        const body = JSON.parse(typeof init.body === 'string' ? init.body : '{}') as {
          expectedRevision?: number;
        };
        patchRevisions.push(body.expectedRevision ?? -1);
        if (body.expectedRevision !== currentRevision) {
          return Promise.resolve(
            json(
              {
                error: {
                  message:
                    'System One instance "typesafe-owned" was modified concurrently (revision conflict)',
                },
              },
              409
            )
          );
        }
        currentRevision++;
        return Promise.resolve(json({ ...SAMPLE_INSTANCES[2]!, revision: currentRevision }));
      }
      return Promise.reject(new Error(`Unexpected request: ${path}`));
    });

    const el = await mount();
    const row = el.shadowRoot?.querySelector('tr[data-instance-name="typesafe-owned"]');
    Array.from(row?.querySelectorAll('sl-button') ?? [])
      .find((b) => b.textContent?.includes('Edit'))
      ?.dispatchEvent(new MouseEvent('click', { bubbles: true }));
    await settle();

    // Another admin bumps the revision while our Edit dialog is open
    currentRevision = 5;

    const dlg = el.shadowRoot!.querySelector(
      'sl-dialog[label="Edit Provider Instance: typesafe-owned"]'
    )!;
    dlg.querySelector('form')?.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle();

    expect(patchRevisions).toEqual([1]);
    expect(dlg.hasAttribute('open')).toBe(true);
    expect(shadowText(el)).toContain('Revision conflict');
    expect(shadowText(el)).toContain('Reload Latest');

    // Click Reload Latest -> fetches revision 5 and clears conflict
    const reloadBtn = Array.from(dlg.querySelectorAll('sl-button')).find((b) =>
      b.textContent?.includes('Reload Latest')
    ) as HTMLElement;
    expect(reloadBtn).toBeDefined();
    reloadBtn.click();
    await settle();

    expect(shadowText(el)).not.toContain('Revision conflict');

    // Save again -> sends expectedRevision: 5 and succeeds
    dlg.querySelector('form')?.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle();

    expect(patchRevisions).toEqual([1, 5]);
    expect(dlg.hasAttribute('open')).toBe(false);
  });

  it('nested sl-select sl-after-hide does not close Edit dialog', async () => {
    setFeatureFlag(SYSTEM_ONE_FLAG, true);
    apiFetch.mockImplementation((path: string) => {
      if (path === '/api/v1/admin/system-one/adapters') {
        return Promise.resolve(json({ adapters: SAMPLE_ADAPTERS }));
      }
      if (path === '/api/v1/admin/system-one/instances') {
        return Promise.resolve(json({ instances: SAMPLE_INSTANCES, totalCount: 3 }));
      }
      if (path === '/api/v1/admin/system-one/instances/gemini-named') {
        return Promise.resolve(json(SAMPLE_INSTANCES[0]));
      }
      return Promise.reject(new Error(`Unexpected request: ${path}`));
    });

    const el = await mount();
    const row = el.shadowRoot?.querySelector('tr[data-instance-name="gemini-named"]');
    Array.from(row?.querySelectorAll('sl-button') ?? [])
      .find((b) => b.textContent?.includes('Edit'))
      ?.dispatchEvent(new MouseEvent('click', { bubbles: true }));
    await settle();

    const editDlg = el.shadowRoot!.querySelector(
      'sl-dialog[label="Edit Provider Instance: gemini-named"]'
    )!;
    expect(editDlg.hasAttribute('open')).toBe(true);

    const secretSelect = editDlg.querySelector('sl-select[name="secretName"]');
    secretSelect?.dispatchEvent(
      new CustomEvent('sl-after-hide', { bubbles: true, composed: true })
    );
    await settle();
    expect(editDlg.hasAttribute('open')).toBe(true);

    // Legitimate dialog close clears open state
    editDlg.dispatchEvent(new CustomEvent('sl-after-hide', { bubbles: false }));
    await settle();
    expect(editDlg.hasAttribute('open')).toBe(false);
  });

  it('clears write-only edit API key and ignores stale edit GET on disconnect', async () => {
    setFeatureFlag(SYSTEM_ONE_FLAG, true);
    let resolveEditGet!: (res: Response) => void;
    let firstEditGet = true;

    apiFetch.mockImplementation((path: string) => {
      if (path === '/api/v1/admin/system-one/adapters') {
        return Promise.resolve(json({ adapters: SAMPLE_ADAPTERS }));
      }
      if (path === '/api/v1/admin/system-one/instances') {
        return Promise.resolve(json({ instances: SAMPLE_INSTANCES, totalCount: 3 }));
      }
      if (path === '/api/v1/admin/system-one/instances/typesafe-owned') {
        if (firstEditGet) {
          firstEditGet = false;
          return Promise.resolve(json(SAMPLE_INSTANCES[2]));
        }
        return new Promise<Response>((resolve) => {
          resolveEditGet = resolve;
        });
      }
      return Promise.reject(new Error(`Unexpected request: ${path}`));
    });

    const el = await mount();
    const row = el.shadowRoot?.querySelector('tr[data-instance-name="typesafe-owned"]');
    const editBtn = Array.from(row?.querySelectorAll('sl-button') ?? []).find((b) =>
      b.textContent?.includes('Edit')
    ) as HTMLElement;

    // 1. Enter a write-only API key, then disconnect the element -> key must be cleared immediately
    editBtn.click();
    await settle();
    const dlg = el.shadowRoot!.querySelector(
      'sl-dialog[label="Edit Provider Instance: typesafe-owned"]'
    )!;
    const apiKeyInput = dlg.querySelector('sl-input[name="apiKey"]') as HTMLElement & {
      value: string;
    };
    apiKeyInput.value = 'synthetic-disconnect-key';
    apiKeyInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    await settle();
    expect(apiKeyInput.value).toBe('synthetic-disconnect-key');

    el.remove();
    document.body.appendChild(el);
    await settle();

    const apiKeyAfterReconnect = el.shadowRoot!.querySelector(
      'sl-dialog[label="Edit Provider Instance: typesafe-owned"] sl-input[name="apiKey"]'
    ) as (HTMLElement & { value: string }) | null;
    expect(apiKeyAfterReconnect?.value).toBe('');

    // 2. Start a second edit GET, disconnect before it resolves -> stale response must be ignored
    const rowAfter = el.shadowRoot?.querySelector('tr[data-instance-name="typesafe-owned"]');
    Array.from(rowAfter?.querySelectorAll('sl-button') ?? [])
      .find((b) => b.textContent?.includes('Edit'))
      ?.dispatchEvent(new MouseEvent('click', { bubbles: true }));
    await settle();

    el.remove();
    resolveEditGet(json({ ...SAMPLE_INSTANCES[2]!, model: 'stale-after-disconnect' }));
    await settle();

    document.body.appendChild(el);
    await settle();
    const modelInputAfterReconnect = el.shadowRoot!.querySelector(
      'sl-dialog[label="Edit Provider Instance: typesafe-owned"] sl-input[name="model"]'
    ) as (HTMLElement & { value: string }) | null;
    expect(modelInputAfterReconnect?.value).not.toBe('stale-after-disconnect');
  });

  it('blocks editing inputs while initial edit GET is loading', async () => {
    setFeatureFlag(SYSTEM_ONE_FLAG, true);
    let resolveEditGet!: (res: Response) => void;

    apiFetch.mockImplementation((path: string) => {
      if (path === '/api/v1/admin/system-one/adapters') {
        return Promise.resolve(json({ adapters: SAMPLE_ADAPTERS }));
      }
      if (path === '/api/v1/admin/system-one/instances') {
        return Promise.resolve(json({ instances: SAMPLE_INSTANCES, totalCount: 3 }));
      }
      if (path === '/api/v1/admin/system-one/instances/typesafe-owned') {
        return new Promise<Response>((resolve) => {
          resolveEditGet = resolve;
        });
      }
      return Promise.reject(new Error(`Unexpected request: ${path}`));
    });

    const el = await mount();
    const row = el.shadowRoot?.querySelector('tr[data-instance-name="typesafe-owned"]');
    Array.from(row?.querySelectorAll('sl-button') ?? [])
      .find((b) => b.textContent?.includes('Edit'))
      ?.dispatchEvent(new MouseEvent('click', { bubbles: true }));
    await settle();

    const dlg = el.shadowRoot!.querySelector(
      'sl-dialog[label="Edit Provider Instance: typesafe-owned"]'
    )!;
    expect(dlg.hasAttribute('open')).toBe(true);
    expect(dlg.querySelector('[data-testid="edit-loading"]')).not.toBeNull();
    // Form and inputs must not be rendered while initial GET is in flight
    expect(dlg.querySelector('#edit-system-one-form')).toBeNull();
    expect(dlg.querySelector('sl-input[name="model"]')).toBeNull();
    const saveBtn = Array.from(dlg.querySelectorAll('sl-button')).find((b) =>
      b.textContent?.includes('Save Changes')
    );
    expect(saveBtn?.hasAttribute('disabled')).toBe(true);

    // Once GET resolves, loading indicator disappears and form is populated
    resolveEditGet(json({ ...SAMPLE_INSTANCES[2]!, model: 'jev-1.16.0' }));
    await settle();

    expect(dlg.querySelector('[data-testid="edit-loading"]')).toBeNull();
    const modelInput = dlg.querySelector('sl-input[name="model"]') as HTMLElement & {
      value: string;
    };
    expect(modelInput).not.toBeNull();
    expect(modelInput.value).toBe('jev-1.16.0');
    expect(saveBtn?.hasAttribute('disabled')).toBe(false);
  });

  it('omits unchanged auth.scopes on an ADC PATCH when only enabled changes', async () => {
    setFeatureFlag(SYSTEM_ONE_FLAG, true);
    const patchBodies: Array<Record<string, unknown>> = [];

    apiFetch.mockImplementation((path: string, init?: RequestInit) => {
      if (path === '/api/v1/admin/system-one/adapters') {
        return Promise.resolve(json({ adapters: SAMPLE_ADAPTERS }));
      }
      if (path === '/api/v1/admin/system-one/instances' && !init?.method) {
        return Promise.resolve(json({ instances: SAMPLE_INSTANCES, totalCount: 3 }));
      }
      if (path === '/api/v1/admin/system-one/instances/gemini-adc' && !init?.method) {
        return Promise.resolve(json(SAMPLE_INSTANCES[1]));
      }
      if (path === '/api/v1/admin/system-one/instances/gemini-adc' && init?.method === 'PATCH') {
        const raw = typeof init.body === 'string' ? init.body : '{}';
        patchBodies.push(JSON.parse(raw) as Record<string, unknown>);
        return Promise.resolve(json({ ...SAMPLE_INSTANCES[1]!, enabled: false }));
      }
      return Promise.reject(new Error(`Unexpected request: ${path}`));
    });

    const el = await mount();
    const adcRow = el.shadowRoot?.querySelector('tr[data-instance-name="gemini-adc"]');
    Array.from(adcRow?.querySelectorAll('sl-button') ?? [])
      .find((b) => b.textContent?.includes('Edit'))
      ?.dispatchEvent(new MouseEvent('click', { bubbles: true }));
    await settle();

    const adcDlg = el.shadowRoot!.querySelector(
      'sl-dialog[label="Edit Provider Instance: gemini-adc"]'
    )!;
    const enabledSwitch = adcDlg.querySelector('sl-switch[name="enabled"]') as HTMLElement & {
      checked: boolean;
    };
    enabledSwitch.checked = false;
    enabledSwitch.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await settle();

    adcDlg.querySelector('form')?.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle();

    expect(patchBodies).toHaveLength(1);
    expect(patchBodies[0]).toEqual({
      model: 'gemini-decision-1',
      enabled: false,
      expectedRevision: 1,
    });
    expect(patchBodies[0]).not.toHaveProperty('auth');
    expect(patchBodies[0]).not.toHaveProperty('options');
  });
});
