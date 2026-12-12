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

import './project-system-one-instances-panel.js';
import type { ScionProjectSystemOneInstancesPanel } from './project-system-one-instances-panel.js';
import './system-one/instance-picker.js';
import type {
  InstancesLoadedDetail,
  ScionSystemOneInstancePicker,
  SystemOneAvailableInstance,
} from './system-one/instance-picker.js';
import '../pages/project-settings.js';
import type { ScionPageProjectSettings } from '../pages/project-settings.js';
import { resetServerFlagStateForTests, setServerFlags } from '../../utils/feature-flags.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function makeAvailableFixtures(): SystemOneAvailableInstance[] {
  return [
    { name: 'gemini-fast', adapter: 'gemini', model: 'gemini-2.5-flash', enabled: true },
    { name: 'claude-fast', adapter: 'anthropic', model: 'claude-haiku', enabled: true },
    { name: 'disabled-eval', adapter: 'openai', model: 'gpt-4o-mini', enabled: false },
  ];
}

describe('scion-project-system-one-instances-panel (ptone/scion#10188, MOCK/component)', () => {
  let fetchSpy: ReturnType<typeof vi.spyOn>;

  beforeEach(() => {
    fetchSpy = vi.spyOn(globalThis, 'fetch');
  });

  afterEach(() => {
    fetchSpy.mockRestore();
    resetServerFlagStateForTests();
    window.history.replaceState({}, '', '/');
    document.body.innerHTML = '';
  });

  it('allows an enabled instance via single-instance PUT + refresh and never uses full-list PUT', async () => {
    const allowlist = new Set<string>();
    const calls: Array<{ method: string; url: string }> = [];

    fetchSpy.mockImplementation((input, init) => {
      const url =
        typeof input === 'string' ? input : input instanceof Request ? input.url : String(input);
      const method = (init?.method ?? 'GET').toUpperCase();
      calls.push({ method, url });

      if (url.endsWith('/system-one/available-instances') && method === 'GET') {
        return Promise.resolve(
          jsonResponse({ projectId: 'proj-1', instances: makeAvailableFixtures() })
        );
      }
      if (url.endsWith('/system-one/instances') && method === 'GET') {
        return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [...allowlist] }));
      }
      if (url.endsWith('/system-one/instances/gemini-fast') && method === 'PUT') {
        allowlist.add('gemini-fast');
        return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [...allowlist] }));
      }
      return Promise.resolve(jsonResponse({ error: { message: 'unexpected' } }, 404));
    });

    const panel = document.createElement(
      'scion-project-system-one-instances-panel'
    ) as ScionProjectSystemOneInstancesPanel;
    panel.projectId = 'proj-1';
    document.body.appendChild(panel);

    await vi.waitFor(() => {
      expect(panel.shadowRoot!.querySelector('[data-instance-row="gemini-fast"]')).not.toBeNull();
    });

    const changedEvents: Array<{ instance: string; action: string }> = [];
    panel.addEventListener('system-one-allowlist-changed', (e) => {
      changedEvents.push((e as CustomEvent<{ instance: string; action: string }>).detail);
    });

    const allowBtn = panel.shadowRoot!.querySelector(
      '[data-allow-instance="gemini-fast"]'
    ) as HTMLElement;
    expect(allowBtn).not.toBeNull();
    allowBtn.click();

    await vi.waitFor(() => {
      expect(
        panel.shadowRoot!.querySelector('[data-remove-instance="gemini-fast"]')
      ).not.toBeNull();
    });

    // Single-instance PUT only; NEVER full-list PUT /system-one/instances
    expect(calls.some((c) => c.method === 'PUT' && c.url.endsWith('/system-one/instances'))).toBe(
      false
    );
    expect(
      calls.filter((c) => c.method === 'PUT' && c.url.endsWith('/system-one/instances/gemini-fast'))
    ).toHaveLength(1);
    // Refreshed after write
    expect(
      calls.filter((c) => c.method === 'GET' && c.url.endsWith('/system-one/instances')).length
    ).toBeGreaterThanOrEqual(2);
    expect(changedEvents).toEqual([{ instance: 'gemini-fast', action: 'allowed' }]);
  });

  it('distinguishes enabled, allowed, disabled, and discovery-missing instances and keeps missing entries until explicitly removed', async () => {
    const allowlist = new Set<string>(['gemini-fast', 'removed-from-hub']);
    const calls: Array<{ method: string; url: string }> = [];

    fetchSpy.mockImplementation((input, init) => {
      const url =
        typeof input === 'string' ? input : input instanceof Request ? input.url : String(input);
      const method = (init?.method ?? 'GET').toUpperCase();
      calls.push({ method, url });

      if (url.endsWith('/system-one/available-instances') && method === 'GET') {
        return Promise.resolve(
          jsonResponse({ projectId: 'proj-1', instances: makeAvailableFixtures() })
        );
      }
      if (url.endsWith('/system-one/instances') && method === 'GET') {
        return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [...allowlist] }));
      }
      if (url.endsWith('/system-one/instances/claude-fast') && method === 'PUT') {
        allowlist.add('claude-fast');
        return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [...allowlist] }));
      }
      if (url.endsWith('/system-one/instances/removed-from-hub') && method === 'DELETE') {
        allowlist.delete('removed-from-hub');
        return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [...allowlist] }));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const panel = document.createElement(
      'scion-project-system-one-instances-panel'
    ) as ScionProjectSystemOneInstancesPanel;
    panel.projectId = 'proj-1';
    document.body.appendChild(panel);

    await vi.waitFor(() => {
      expect(
        panel.shadowRoot!.querySelector('[data-instance-row="removed-from-hub"]')
      ).not.toBeNull();
    });

    // Enabled + Allowed
    const geminiRow = panel.shadowRoot!.querySelector('[data-instance-row="gemini-fast"]')!;
    expect(geminiRow.querySelector('[data-badge-enabled]')).not.toBeNull();
    expect(geminiRow.querySelector('[data-badge-allowed]')).not.toBeNull();

    // Enabled + Not allowed
    const claudeRow = panel.shadowRoot!.querySelector('[data-instance-row="claude-fast"]')!;
    expect(claudeRow.querySelector('[data-badge-enabled]')).not.toBeNull();
    expect(claudeRow.querySelector('[data-badge-not-allowed]')).not.toBeNull();

    // Disabled + Unavailable (Allow button disabled)
    const disabledRow = panel.shadowRoot!.querySelector('[data-instance-row="disabled-eval"]')!;
    expect(disabledRow.querySelector('[data-badge-disabled]')).not.toBeNull();
    expect(disabledRow.querySelector('[data-badge-unavailable]')).not.toBeNull();
    expect(
      disabledRow.querySelector('[data-allow-instance="disabled-eval"]')?.hasAttribute('disabled')
    ).toBe(true);

    // Discovery-missing entry: Unavailable + Allowed + note
    const missingRow = panel.shadowRoot!.querySelector('[data-instance-row="removed-from-hub"]')!;
    expect(missingRow.querySelector('[data-badge-unavailable]')).not.toBeNull();
    expect(missingRow.querySelector('[data-badge-allowed]')).not.toBeNull();
    expect(
      missingRow.querySelector('[data-missing-discovery-note="removed-from-hub"]')
    ).not.toBeNull();

    // Allowing another instance preserves the discovery-missing entry
    (panel.shadowRoot!.querySelector('[data-allow-instance="claude-fast"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(
        panel.shadowRoot!.querySelector('[data-remove-instance="claude-fast"]')
      ).not.toBeNull();
    });
    expect(
      panel.shadowRoot!.querySelector('[data-instance-row="removed-from-hub"]')
    ).not.toBeNull();

    // Explicitly removing the discovery-missing entry calls single-instance DELETE
    (
      panel.shadowRoot!.querySelector('[data-remove-instance="removed-from-hub"]') as HTMLElement
    ).click();
    await vi.waitFor(() => {
      expect(panel.shadowRoot!.querySelector('[data-instance-row="removed-from-hub"]')).toBeNull();
    });
    expect(
      calls.some(
        (c) => c.method === 'DELETE' && c.url.endsWith('/system-one/instances/removed-from-hub')
      )
    ).toBe(true);
    expect(allowlist.has('gemini-fast')).toBe(true);
    expect(allowlist.has('claude-fast')).toBe(true);
  });

  it('surfaces failed writes without mutating allowlist state', async () => {
    fetchSpy.mockImplementation((input, init) => {
      const url =
        typeof input === 'string' ? input : input instanceof Request ? input.url : String(input);
      const method = (init?.method ?? 'GET').toUpperCase();

      if (url.endsWith('/system-one/available-instances') && method === 'GET') {
        return Promise.resolve(
          jsonResponse({ projectId: 'proj-1', instances: makeAvailableFixtures() })
        );
      }
      if (url.endsWith('/system-one/instances') && method === 'GET') {
        return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: ['gemini-fast'] }));
      }
      if (url.endsWith('/system-one/instances/claude-fast') && method === 'PUT') {
        return Promise.resolve(
          jsonResponse(
            {
              error: {
                code: 'unknown_instance',
                message: 'System One instance "claude-fast" does not exist',
              },
            },
            422
          )
        );
      }
      return Promise.resolve(jsonResponse({ error: { message: 'server error' } }, 500));
    });

    const panel = document.createElement(
      'scion-project-system-one-instances-panel'
    ) as ScionProjectSystemOneInstancesPanel;
    panel.projectId = 'proj-1';
    document.body.appendChild(panel);

    await vi.waitFor(() => {
      expect(panel.shadowRoot!.querySelector('[data-allow-instance="claude-fast"]')).not.toBeNull();
    });

    (panel.shadowRoot!.querySelector('[data-allow-instance="claude-fast"]') as HTMLElement).click();

    await vi.waitFor(() => {
      const err = panel.shadowRoot!.querySelector('[data-write-error]');
      expect(err).not.toBeNull();
      expect(err!.textContent).toContain('does not exist');
    });

    // Local state unchanged: claude-fast is still Not allowed, gemini-fast is still Allowed
    expect(panel.shadowRoot!.querySelector('[data-allow-instance="claude-fast"]')).not.toBeNull();
    expect(panel.shadowRoot!.querySelector('[data-remove-instance="gemini-fast"]')).not.toBeNull();
  });

  it('preserves concurrent updates to different entries via per-instance writes + refresh', async () => {
    const allowlist = new Set<string>();
    const calls: Array<{ method: string; url: string }> = [];
    let resolveGemini!: () => void;
    let resolveClaude!: () => void;

    fetchSpy.mockImplementation((input, init) => {
      const url =
        typeof input === 'string' ? input : input instanceof Request ? input.url : String(input);
      const method = (init?.method ?? 'GET').toUpperCase();
      calls.push({ method, url });

      if (url.endsWith('/system-one/available-instances') && method === 'GET') {
        return Promise.resolve(
          jsonResponse({ projectId: 'proj-1', instances: makeAvailableFixtures() })
        );
      }
      if (url.endsWith('/system-one/instances') && method === 'GET') {
        return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [...allowlist] }));
      }
      if (url.endsWith('/system-one/instances/gemini-fast') && method === 'PUT') {
        return new Promise<Response>((resolve) => {
          resolveGemini = () => {
            allowlist.add('gemini-fast');
            resolve(jsonResponse({ projectId: 'proj-1', instances: [...allowlist] }));
          };
        });
      }
      if (url.endsWith('/system-one/instances/claude-fast') && method === 'PUT') {
        return new Promise<Response>((resolve) => {
          resolveClaude = () => {
            allowlist.add('claude-fast');
            resolve(jsonResponse({ projectId: 'proj-1', instances: [...allowlist] }));
          };
        });
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const panel = document.createElement(
      'scion-project-system-one-instances-panel'
    ) as ScionProjectSystemOneInstancesPanel;
    panel.projectId = 'proj-1';
    document.body.appendChild(panel);

    await vi.waitFor(() => {
      expect(panel.shadowRoot!.querySelector('[data-allow-instance="gemini-fast"]')).not.toBeNull();
      expect(panel.shadowRoot!.querySelector('[data-allow-instance="claude-fast"]')).not.toBeNull();
    });

    // Trigger both single-instance writes concurrently before either resolves
    const p1 = panel.allowInstance('gemini-fast');
    const p2 = panel.allowInstance('claude-fast');
    await vi.waitFor(() => {
      expect(resolveGemini).toBeTypeOf('function');
      expect(resolveClaude).toBeTypeOf('function');
    });

    // Resolve out of order (claude finishes before gemini)
    resolveClaude();
    resolveGemini();
    await Promise.all([p1, p2]);

    await vi.waitFor(() => {
      expect(
        panel.shadowRoot!.querySelector('[data-remove-instance="gemini-fast"]')
      ).not.toBeNull();
      expect(
        panel.shadowRoot!.querySelector('[data-remove-instance="claude-fast"]')
      ).not.toBeNull();
    });

    expect(calls.some((c) => c.method === 'PUT' && c.url.endsWith('/system-one/instances'))).toBe(
      false
    );
    expect([...allowlist].sort()).toEqual(['claude-fast', 'gemini-fast']);
  });

  it('shows unauthorized state and zero mutation controls on 403', async () => {
    fetchSpy.mockResolvedValue(jsonResponse({ error: { message: 'forbidden' } }, 403));

    const panel = document.createElement(
      'scion-project-system-one-instances-panel'
    ) as ScionProjectSystemOneInstancesPanel;
    panel.projectId = 'proj-1';
    document.body.appendChild(panel);

    await vi.waitFor(() => {
      expect(panel.shadowRoot!.querySelector('[data-unavailable-banner]')).not.toBeNull();
    });
    expect(panel.shadowRoot!.querySelector('[data-instances-table]')).toBeNull();
    expect(panel.shadowRoot!.querySelector('[data-allow-instance]')).toBeNull();
  });

  it('MOCK journey: allowing an instance in settings makes it usable and selectable in the trigger editor instance picker', async () => {
    const allowlist = new Set<string>();

    fetchSpy.mockImplementation((input, init) => {
      const url =
        typeof input === 'string' ? input : input instanceof Request ? input.url : String(input);
      const method = (init?.method ?? 'GET').toUpperCase();

      if (url.endsWith('/system-one/available-instances') && method === 'GET') {
        return Promise.resolve(
          jsonResponse({ projectId: 'proj-1', instances: makeAvailableFixtures() })
        );
      }
      if (url.endsWith('/system-one/instances') && method === 'GET') {
        return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [...allowlist] }));
      }
      if (url.endsWith('/system-one/instances/gemini-fast') && method === 'PUT') {
        allowlist.add('gemini-fast');
        return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [...allowlist] }));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    // 1. Trigger editor's System One instance picker initially sees 0 usable instances
    const pickerBefore = document.createElement(
      'scion-system-one-instance-picker'
    ) as ScionSystemOneInstancePicker;
    let loadedBefore: InstancesLoadedDetail | null = null;
    pickerBefore.addEventListener('instances-loaded', (e) => {
      loadedBefore = (e as CustomEvent<InstancesLoadedDetail>).detail;
    });
    pickerBefore.projectId = 'proj-1';
    document.body.appendChild(pickerBefore);

    await vi.waitFor(() => {
      expect(loadedBefore).not.toBeNull();
    });
    expect(loadedBefore!.usable).toBe(0);
    pickerBefore.remove();

    // 2. Project admin allows gemini-fast in the System One instances panel
    const panel = document.createElement(
      'scion-project-system-one-instances-panel'
    ) as ScionProjectSystemOneInstancesPanel;
    panel.projectId = 'proj-1';
    document.body.appendChild(panel);
    await vi.waitFor(() => {
      expect(panel.shadowRoot!.querySelector('[data-allow-instance="gemini-fast"]')).not.toBeNull();
    });
    (panel.shadowRoot!.querySelector('[data-allow-instance="gemini-fast"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(
        panel.shadowRoot!.querySelector('[data-remove-instance="gemini-fast"]')
      ).not.toBeNull();
    });
    panel.remove();

    // 3. Returning to the trigger editor's instance picker: gemini-fast is now usable and selectable
    const pickerAfter = document.createElement(
      'scion-system-one-instance-picker'
    ) as ScionSystemOneInstancePicker;
    let loadedAfter: InstancesLoadedDetail | null = null;
    let selectedValue: string | undefined;
    pickerAfter.addEventListener('instances-loaded', (e) => {
      loadedAfter = (e as CustomEvent<InstancesLoadedDetail>).detail;
    });
    pickerAfter.addEventListener('value-changed', (e) => {
      selectedValue = (e as CustomEvent<{ value: string | undefined }>).detail.value;
    });
    pickerAfter.projectId = 'proj-1';
    document.body.appendChild(pickerAfter);

    await vi.waitFor(() => {
      expect(loadedAfter).not.toBeNull();
    });
    expect(loadedAfter!.usable).toBe(1);

    const select = pickerAfter.shadowRoot!.querySelector('sl-select') as HTMLSelectElement;
    select.value = 'gemini-fast';
    select.dispatchEvent(new Event('sl-change', { bubbles: true, composed: true }));
    expect(selectedValue).toBe('gemini-fast');
  });

  it('gates the System Integrations tab in project-integrations on hub.system_one AND manage_system_one_instances', async () => {
    await import('../pages/project-integrations.js');
    const makePageFetch = (actions: string[]) => {
      const requested: string[] = [];
      fetchSpy.mockImplementation((input) => {
        const url =
          typeof input === 'string' ? input : input instanceof Request ? input.url : String(input);
        requested.push(url);
        if (url.endsWith('/api/v1/projects/proj-1')) {
          return Promise.resolve(
            jsonResponse({
              id: 'proj-1',
              name: 'Demo Project',
              slug: 'demo-project',
              _capabilities: { actions },
            })
          );
        }
        if (url.endsWith('/api/v1/projects/proj-1/settings')) {
          return Promise.resolve(jsonResponse({ systemOneEvaluation: 'off' }));
        }
        if (url.endsWith('/system-one/available-instances')) {
          return Promise.resolve(
            jsonResponse({ projectId: 'proj-1', instances: makeAvailableFixtures() })
          );
        }
        if (url.endsWith('/system-one/instances')) {
          return Promise.resolve(jsonResponse({ projectId: 'proj-1', instances: [] }));
        }
        return Promise.resolve(
          jsonResponse({ items: [], templates: [], brokers: [], accounts: [] })
        );
      });
      return requested;
    };

    window.history.replaceState({}, '', '/projects/proj-1/integrations/system');

    // 1. hub.system_one OFF -> tab absent, zero /system-one/ API calls
    setServerFlags({ 'hub.system_one': false });
    const reqsFlagOff = makePageFetch(['read', 'update', 'manage_system_one_instances']);
    const pageFlagOff = document.createElement('scion-page-project-integrations') as HTMLElement & {
      projectId: string;
    };
    pageFlagOff.projectId = 'proj-1';
    document.body.appendChild(pageFlagOff);
    await vi.waitFor(() => {
      expect(
        pageFlagOff.shadowRoot!.querySelector('[data-testid="integrations-empty-state"]')
      ).not.toBeNull();
    });
    expect(
      pageFlagOff.shadowRoot!.querySelector('[data-testid="project-integrations-tab-system"]')
    ).toBeNull();
    expect(reqsFlagOff.some((u) => u.includes('/system-one/'))).toBe(false);
    pageFlagOff.remove();

    // 2a. hub.system_one ON, has project update but lacks manage_system_one_instances -> tab absent, zero /system-one/ calls
    setServerFlags({ 'hub.system_one': true });
    const reqsNoCap = makePageFetch(['read', 'update']);
    const pageNoCap = document.createElement('scion-page-project-integrations') as HTMLElement & {
      projectId: string;
    };
    pageNoCap.projectId = 'proj-1';
    document.body.appendChild(pageNoCap);
    await vi.waitFor(() => {
      expect(
        pageNoCap.shadowRoot!.querySelector('[data-testid="integrations-empty-state"]')
      ).not.toBeNull();
    });
    expect(
      pageNoCap.shadowRoot!.querySelector('[data-testid="project-integrations-tab-system"]')
    ).toBeNull();
    expect(reqsNoCap.some((u) => u.includes('/system-one/'))).toBe(false);
    pageNoCap.remove();

    // 2b. hub.system_one ON, read-only user -> permission-required state, zero /system-one/ calls
    const reqsReadOnly = makePageFetch(['read']);
    const pageReadOnly = document.createElement(
      'scion-page-project-integrations'
    ) as HTMLElement & { projectId: string };
    pageReadOnly.projectId = 'proj-1';
    document.body.appendChild(pageReadOnly);
    await vi.waitFor(() => {
      expect(
        pageReadOnly.shadowRoot!.querySelector('[data-testid="integrations-permission-required"]')
      ).not.toBeNull();
    });
    expect(reqsReadOnly.some((u) => u.includes('/system-one/'))).toBe(false);
    pageReadOnly.remove();

    // 3. hub.system_one ON + manage_system_one_instances -> tab active and panel mounts!
    setServerFlags({ 'hub.system_one': true });
    makePageFetch(['read', 'update', 'manage_system_one_instances']);
    const pageAuth = document.createElement('scion-page-project-integrations') as HTMLElement & {
      projectId: string;
    };
    pageAuth.projectId = 'proj-1';
    document.body.appendChild(pageAuth);
    await vi.waitFor(() => {
      const tab = pageAuth.shadowRoot!.querySelector(
        '[data-testid="project-integrations-tab-system"]'
      );
      expect(tab).not.toBeNull();
      expect(tab!.hasAttribute('active')).toBe(true);
      const sysTab = pageAuth.shadowRoot!.querySelector('scion-project-system-integrations-tab');
      expect(sysTab).not.toBeNull();
      expect(
        sysTab!.shadowRoot?.querySelector('scion-project-system-one-instances-panel')
      ).not.toBeNull();
    });
    pageAuth.remove();

    // 4. project-settings no longer renders the System One instances tab
    const settingsPage = document.createElement(
      'scion-page-project-settings'
    ) as ScionPageProjectSettings;
    settingsPage.projectId = 'proj-1';
    document.body.appendChild(settingsPage);
    await vi.waitFor(() => {
      expect(settingsPage.shadowRoot!.textContent).toContain('Project Resources');
    });
    expect(settingsPage.shadowRoot!.querySelector('[data-tab-system-one-instances]')).toBeNull();
    settingsPage.remove();
  });
});
