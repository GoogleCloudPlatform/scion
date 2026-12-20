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
 * V4: the Configure tab of the Brokers area (broker UI Option A, slice A1),
 * mounted on its own: the Identity PATCH payload for labels and the GCP
 * fields, the refusal text, the capacity PATCH (custom value, inherit, 409),
 * the Kubernetes Service Account Mappings card (visibility, read-only gating,
 * inline validation, PATCH payload, event/toast, 409), the effective-limit
 * source, and the instance-file name line.
 */

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';

vi.mock('../../utils/toast.js', () => ({ showToast: vi.fn() }));

import { showToast } from '../../utils/toast.js';
import {
  ADMIN_MANAGED_BROKERS_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
} from '../../utils/feature-flags.js';
import type { BrokerSettingsResponse, RuntimeBroker } from '../../shared/types.js';
import { FLAT_DOCKER, FLAT_K8S, LEGACY, jsonResponse, settle } from './__fixtures__/broker-area.js';

type Cfg = HTMLElement & {
  broker: RuntimeBroker | null;
  settings: BrokerSettingsResponse | null;
  updateComplete: Promise<boolean>;
  name: string;
  labelsText: string;
  saEmail: string;
  saProject: string;
  capacityMode: 'default' | 'custom';
  capacityValue: string;
};

type SaEditor = HTMLElement & {
  rows: Array<[string, string]>;
  readOnly: boolean;
  disabled: boolean;
  updateComplete: Promise<boolean>;
};

function settings(over: Partial<BrokerSettingsResponse> = {}): BrokerSettingsResponse {
  return {
    brokerId: 'b',
    settings: {},
    effective: {
      maxAgents: {
        value: 30,
        source: 'not_enforced',
        count: 2,
        inherited: { value: 30, source: 'hub_default' },
      },
    },
    revision: 3,
    _capabilities: { update: true },
    ...over,
  } as BrokerSettingsResponse;
}

let fetchMock: ReturnType<typeof vi.fn>;
let patchStatus = 200;
let settingsPatchStatus = 200;
const mounted: HTMLElement[] = [];

async function mount(broker: RuntimeBroker, s: BrokerSettingsResponse | null = settings()) {
  const el = document.createElement('scion-broker-area-configure') as Cfg;
  el.broker = broker;
  el.settings = s;
  document.body.appendChild(el);
  mounted.push(el);
  await el.updateComplete;
  return el;
}

function bodyOf(method: string, urlIncludes?: string): unknown {
  const call = fetchMock.mock.calls.find(([url, init]) => {
    if ((init as RequestInit)?.method !== method) return false;
    if (urlIncludes && !String(url).includes(urlIncludes)) return false;
    return true;
  });
  expect(call, `${method} ${urlIncludes ?? ''}`).toBeDefined();
  return JSON.parse((call![1] as RequestInit).body as string);
}

function click(el: HTMLElement, sel: string): void {
  (el.shadowRoot!.querySelector(sel) as HTMLElement).click();
}

describe('scion-broker-area-configure', () => {
  beforeAll(async () => {
    await import('./broker-area-configure.js');
  }, 60_000);

  beforeEach(() => {
    vi.mocked(showToast).mockClear();
    resetServerFlagStateForTests();
    patchStatus = 200;
    settingsPatchStatus = 200;
    fetchMock = vi.fn((url: string, init?: RequestInit) => {
      if (init?.method === 'PATCH' && String(url).endsWith('/settings')) {
        if (settingsPatchStatus !== 200) {
          return jsonResponse({ error: { message: 'stale' } }, settingsPatchStatus);
        }
        const parsed = JSON.parse(init.body as string) as {
          settings: BrokerSettingsResponse['settings'];
        };
        return jsonResponse(
          settings({
            revision: 4,
            settings: parsed.settings,
          })
        );
      }
      if (init?.method === 'PATCH') {
        if (patchStatus !== 200) {
          return jsonResponse(
            { error: { code: 'conflict', message: 'the name "dup" is already used' } },
            patchStatus
          );
        }
        return jsonResponse(LEGACY);
      }
      return jsonResponse(LEGACY);
    });
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    while (mounted.length) mounted.pop()!.remove();
    resetServerFlagStateForTests();
    vi.unstubAllGlobals();
  });

  it('sends labels and the GCP fields that changed, and nothing else', async () => {
    const el = await mount({ ...LEGACY, _capabilities: { actions: ['read', 'update'] } });
    el.labelsText = 'team=a\nzone = b';
    el.saEmail = 'sa@p.iam.gserviceaccount.com';
    el.saProject = 'proj-1';
    await el.updateComplete;
    click(el, 'sl-button.save-identity');
    await settle(el);
    expect(bodyOf('PATCH')).toEqual({
      labels: { team: 'a', zone: 'b' },
      gcpHostServiceAccountEmail: 'sa@p.iam.gserviceaccount.com',
      gcpHostProjectId: 'proj-1',
    });
  });

  it('shows the hub refusal text', async () => {
    patchStatus = 409;
    const el = await mount({ ...LEGACY, _capabilities: { actions: ['read', 'update'] } });
    el.name = 'dup';
    await el.updateComplete;
    click(el, 'sl-button.save-identity');
    await settle(el);
    expect(el.shadowRoot!.querySelector('.form-error')?.textContent).toContain(
      'the name "dup" is already used'
    );
  });

  it('capacity: PATCH sends custom value and inherited limit (null) with revision without touching mappings', async () => {
    const el = await mount(
      { ...FLAT_K8S, _capabilities: { actions: ['read', 'update'] } },
      settings({
        settings: {
          kubernetesServiceAccountMappings: {
            'agent@proj.iam.gserviceaccount.com': 'agent-ksa',
          },
        },
      })
    );
    el.capacityMode = 'custom';
    el.capacityValue = '7';
    await el.updateComplete;
    click(el, 'sl-button.save-capacity');
    await settle(el);
    const firstBody = bodyOf('PATCH', '/settings') as Record<string, unknown>;
    expect(firstBody).toEqual({ settings: { maxAgents: 7 }, expectedRevision: 3 });

    fetchMock.mockClear();
    el.capacityMode = 'default';
    await el.updateComplete;
    click(el, 'sl-button.save-capacity');
    await settle(el);
    expect(bodyOf('PATCH', '/settings')).toEqual({
      settings: { maxAgents: null },
      expectedRevision: 3,
    });
  });

  it('capacity: a 409 says the settings changed', async () => {
    settingsPatchStatus = 409;
    const el = await mount({ ...LEGACY, _capabilities: { actions: ['read', 'update'] } });
    el.capacityMode = 'custom';
    el.capacityValue = '5';
    await el.updateComplete;
    click(el, 'sl-button.save-capacity');
    await settle(el);
    expect(el.shadowRoot!.querySelector('.capacity-config .form-error')?.textContent).toContain(
      'changed by someone else'
    );
  });

  it('shows the effective limit with its source', async () => {
    const el = await mount({ ...LEGACY, _capabilities: { actions: ['read', 'update'] } });
    const text = el.shadowRoot!.querySelector('.effective-limit')?.textContent ?? '';
    expect(text.replace(/\s+/g, ' ')).toContain(
      'Effective limit: 30 (from not enforced — the quota switch is off)'
    );
  });

  it('shows the instance-file name only when it differs from the row name', async () => {
    const differ = await mount({ ...FLAT_K8S, _capabilities: { actions: ['read', 'update'] } });
    expect(differ.shadowRoot!.querySelector('.instance-file-name')).not.toBeNull();
    const p = FLAT_K8S.runtimeTargetPresentation!;
    const same = await mount({
      ...FLAT_K8S,
      runtimeTargetPresentation: { ...p, name: FLAT_K8S.name },
      _capabilities: { actions: ['read', 'update'] },
    });
    expect(same.shadowRoot!.querySelector('.instance-file-name')).toBeNull();
  });

  it('sa-mappings: hidden on Docker and legacy brokers, visible on Kubernetes broker', async () => {
    const dockerEl = await mount({
      ...FLAT_DOCKER,
      _capabilities: { actions: ['read', 'update'] },
    });
    expect(dockerEl.shadowRoot!.querySelector('.sa-mappings-config')).toBeNull();

    const legacyEl = await mount({
      ...LEGACY,
      _capabilities: { actions: ['read', 'update'] },
    });
    expect(legacyEl.shadowRoot!.querySelector('.sa-mappings-config')).toBeNull();

    const k8sEl = await mount({
      ...FLAT_K8S,
      _capabilities: { actions: ['read', 'update'] },
    });
    const card = k8sEl.shadowRoot!.querySelector('.sa-mappings-config');
    expect(card).not.toBeNull();
    expect(card!.querySelector('h2')?.textContent).toBe('Kubernetes Service Account Mappings');
    expect(card!.querySelector('.sa-mappings-helper')?.textContent).toContain(
      'roles/iam.workloadIdentityUser'
    );
  });

  it('sa-mappings: read-only when caller lacks kubernetesServiceAccountMappings capability', async () => {
    const el = await mount(
      { ...FLAT_K8S, _capabilities: { actions: ['read', 'update'] } },
      settings({
        settings: {
          kubernetesServiceAccountMappings: {
            'agent@proj.iam.gserviceaccount.com': 'agent-ksa',
          },
        },
        _capabilities: {
          update: true,
          keys: { maxAgents: true, kubernetesServiceAccountMappings: false },
        },
      })
    );
    const editor = el.shadowRoot!.querySelector('scion-k8s-sa-mappings-editor') as SaEditor;
    await editor.updateComplete;

    expect(editor.readOnly).toBe(true);
    const inputs = editor.shadowRoot!.querySelectorAll('sl-input');
    expect(inputs.length).toBe(2);
    for (const input of inputs) {
      expect(input.hasAttribute('disabled')).toBe(true);
    }
    expect(editor.shadowRoot!.querySelector('.sa-add')).toBeNull();
    expect(editor.shadowRoot!.querySelector('.sa-mapping-remove')).toBeNull();
    expect(el.shadowRoot!.querySelector('sl-button.save-sa-mappings')).toBeNull();
    expect(el.shadowRoot!.querySelector('.sa-mappings-readonly-note')?.textContent).toContain(
      'Requires broker update permission to edit.'
    );
  });

  it('sa-mappings: inline validation blocks Save on invalid GSA, invalid KSA, duplicate key, and empty key', async () => {
    const el = await mount(
      { ...FLAT_K8S, _capabilities: { actions: ['read', 'update'] } },
      settings({
        _capabilities: {
          update: false,
          keys: { maxAgents: false, kubernetesServiceAccountMappings: true },
        },
      })
    );
    const editor = el.shadowRoot!.querySelector('scion-k8s-sa-mappings-editor') as SaEditor;
    await editor.updateComplete;

    // Add a row with an uppercase/invalid GSA email.
    click(editor, '.sa-add');
    await el.updateComplete;
    await editor.updateComplete;

    const keyInput = editor.shadowRoot!.querySelector('.sa-mapping-key') as HTMLInputElement;
    keyInput.value = 'Bad@proj.iam.gserviceaccount.com';
    keyInput.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    const valInput = editor.shadowRoot!.querySelector('.sa-mapping-value') as HTMLInputElement;
    valInput.value = 'Bad_KSA';
    valInput.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;
    await editor.updateComplete;

    const errorEls = editor.shadowRoot!.querySelectorAll('[data-sa-mapping-error]');
    expect(errorEls.length).toBe(2);
    const saveBtn = el.shadowRoot!.querySelector('sl-button.save-sa-mappings') as HTMLElement;
    expect(saveBtn.hasAttribute('disabled')).toBe(true);

    // Duplicate key check.
    keyInput.value = 'dup@proj.iam.gserviceaccount.com';
    keyInput.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    valInput.value = 'valid-ksa';
    valInput.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;
    await editor.updateComplete;

    click(editor, '.sa-add');
    await el.updateComplete;
    await editor.updateComplete;
    const keys = editor.shadowRoot!.querySelectorAll('.sa-mapping-key');
    const vals = editor.shadowRoot!.querySelectorAll('.sa-mapping-value');
    (vals[1] as HTMLInputElement).value = 'other-ksa';
    vals[1].dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;
    await editor.updateComplete;
    expect(editor.shadowRoot!.textContent).toContain('a row has a value but no key');
    expect(saveBtn.hasAttribute('disabled')).toBe(true);

    (keys[1] as HTMLInputElement).value = 'dup@proj.iam.gserviceaccount.com';
    keys[1].dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;
    await editor.updateComplete;
    expect(editor.shadowRoot!.textContent).toContain('the same key appears twice');
    expect(saveBtn.hasAttribute('disabled')).toBe(true);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it('sa-mappings: sends PATCH with expectedRevision, dispatches broker-settings-updated, shows toast, and handles 409', async () => {
    const el = await mount(
      { ...FLAT_K8S, _capabilities: { actions: ['read', 'update'] } },
      settings({
        revision: 5,
        _capabilities: {
          update: false,
          keys: { maxAgents: false, kubernetesServiceAccountMappings: true },
        },
      })
    );
    const editor = el.shadowRoot!.querySelector('scion-k8s-sa-mappings-editor') as SaEditor;
    await editor.updateComplete;

    click(editor, '.sa-add');
    await el.updateComplete;
    await editor.updateComplete;

    const keyInput = editor.shadowRoot!.querySelector('.sa-mapping-key') as HTMLInputElement;
    const valInput = editor.shadowRoot!.querySelector('.sa-mapping-value') as HTMLInputElement;
    keyInput.value = 'worker@my-proj.iam.gserviceaccount.com';
    keyInput.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    valInput.value = 'worker-ksa';
    valInput.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;
    await editor.updateComplete;

    const updatedEvents: BrokerSettingsResponse[] = [];
    el.addEventListener('broker-settings-updated', ((e: CustomEvent<BrokerSettingsResponse>) => {
      updatedEvents.push(e.detail);
    }) as EventListener);

    click(el, 'sl-button.save-sa-mappings');
    await settle(el);

    expect(bodyOf('PATCH', '/settings')).toEqual({
      settings: {
        kubernetesServiceAccountMappings: {
          'worker@my-proj.iam.gserviceaccount.com': 'worker-ksa',
        },
      },
      expectedRevision: 5,
    });
    expect(updatedEvents.length).toBe(1);
    expect(updatedEvents[0].revision).toBe(4);
    expect(showToast).toHaveBeenCalledWith('Service account mappings saved.', 'success');

    // 409 Conflict shows reload message.
    settingsPatchStatus = 409;
    click(el, 'sl-button.save-sa-mappings');
    await settle(el);
    expect(el.shadowRoot!.querySelector('.sa-mappings-config .form-error')?.textContent).toContain(
      'Settings were changed by someone else. Reload the page.'
    );
  });

  describe('management mode toggle', () => {
    it('is hidden when the experiment is off or caller lacks manage capability', async () => {
      setFeatureFlag(ADMIN_MANAGED_BROKERS_FLAG, false);
      const offEl = await mount({
        ...LEGACY,
        _capabilities: { actions: ['read', 'update', 'manage'] },
      });
      expect(offEl.shadowRoot!.querySelector('[data-testid="broker-management-mode"]')).toBeNull();

      setFeatureFlag(ADMIN_MANAGED_BROKERS_FLAG, true);
      const noCapEl = await mount({
        ...LEGACY,
        _capabilities: { actions: ['read', 'update'] },
      });
      expect(
        noCapEl.shadowRoot!.querySelector('[data-testid="broker-management-mode"]')
      ).toBeNull();
    });

    it('sends PATCH adminManaged on toggle and dispatches broker-updated', async () => {
      setFeatureFlag(ADMIN_MANAGED_BROKERS_FLAG, true);
      const start: RuntimeBroker = {
        ...FLAT_K8S,
        adminManaged: false,
        policyEligible: false,
        _capabilities: { actions: ['read', 'manage'] },
      };
      fetchMock.mockImplementation((url: string, init?: RequestInit) => {
        if (init?.method === 'PATCH' && String(url).endsWith(`/runtime-brokers/${start.id}`)) {
          const parsed = JSON.parse(init.body as string) as { adminManaged: boolean };
          return jsonResponse({
            id: start.id,
            name: start.name,
            adminManaged: parsed.adminManaged,
            policyEligible: parsed.adminManaged,
          });
        }
        return jsonResponse(start);
      });

      const el = await mount(start, null);
      const section = el.shadowRoot!.querySelector('[data-testid="broker-management-mode"]');
      expect(section?.querySelector('h2')?.textContent).toBe('Management mode');

      const updated: RuntimeBroker[] = [];
      el.addEventListener('broker-updated', ((e: CustomEvent<RuntimeBroker>) => {
        updated.push(e.detail);
        el.broker = e.detail;
      }) as EventListener);

      const toggle = el.shadowRoot!.querySelector(
        '[data-testid="broker-approval-toggle"]'
      ) as HTMLElement & { checked: boolean };
      expect(toggle).not.toBeNull();
      expect(toggle.hasAttribute('checked')).toBe(false);

      toggle.checked = true;
      toggle.dispatchEvent(new Event('sl-change', { bubbles: true, composed: true }));
      await settle(el);

      expect(bodyOf('PATCH', `/runtime-brokers/${start.id}`)).toEqual({ adminManaged: true });
      expect(updated).toHaveLength(1);
      expect(updated[0].adminManaged).toBe(true);
      expect(updated[0].hostedByThisServer).toBe(true);

      fetchMock.mockClear();
      toggle.checked = false;
      toggle.dispatchEvent(new Event('sl-change', { bubbles: true, composed: true }));
      await settle(el);

      expect(bodyOf('PATCH', `/runtime-brokers/${start.id}`)).toEqual({ adminManaged: false });
      expect(updated).toHaveLength(2);
      expect(updated[1].adminManaged).toBe(false);
    });

    it('reverts toggle and shows error on PATCH failure', async () => {
      setFeatureFlag(ADMIN_MANAGED_BROKERS_FLAG, true);
      patchStatus = 403;
      const el = await mount(
        {
          ...LEGACY,
          adminManaged: false,
          _capabilities: { actions: ['read', 'manage'] },
        },
        null
      );

      const toggle = el.shadowRoot!.querySelector(
        '[data-testid="broker-approval-toggle"]'
      ) as HTMLElement & { checked: boolean };
      toggle.checked = true;
      toggle.dispatchEvent(new Event('sl-change', { bubbles: true, composed: true }));
      await settle(el);

      expect(toggle.checked).toBe(false);
      expect(
        el.shadowRoot!.querySelector('.management-mode-section .form-error')?.textContent
      ).toContain('the name "dup" is already used');
      expect(showToast).toHaveBeenCalledWith('the name "dup" is already used', 'danger');
    });
  });
});
