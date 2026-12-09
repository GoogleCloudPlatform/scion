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

import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';
import {
  JIRA_INTEGRATION_FLAG,
  JIRA_TRIGGERS_FLAG,
  TRIGGERS_FLAG,
  resetServerFlagStateForTests,
  setServerFlags,
} from '../../../utils/feature-flags.js';
import type { ScionJiraSourceCard } from './jira-source-card.js';

function jsonResponse(body: unknown, status = 200): Promise<Response> {
  return Promise.resolve(
    new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    })
  );
}

function makeReadyJiraInfo(overrides: Record<string, unknown> = {}) {
  return {
    site_configured: true,
    cloud_id_resolved: true,
    site_url: 'https://acme.atlassian.net',
    linked: true,
    effective_ready: true,
    triggers_enabled: false,
    bindings: [],
    shared_with: [],
    shared_with_hidden_count: 0,
    can_bind: true,
    can_assign: true,
    ...overrides,
  };
}

describe('ScionJiraSourceCard', () => {
  let el: ScionJiraSourceCard | null = null;

  beforeAll(async () => {
    await import('./jira-source-card.js');
  });

  afterEach(() => {
    el?.remove();
    el = null;
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    vi.restoreAllMocks();
  });

  function enableAllFlags(): void {
    setServerFlags({
      [TRIGGERS_FLAG]: true,
      [JIRA_INTEGRATION_FLAG]: true,
      [JIRA_TRIGGERS_FLAG]: true,
    });
  }

  it('stays hidden and makes zero API calls when jira triggers flags are off (AC1)', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch');
    el = document.createElement('scion-jira-source-card') as ScionJiraSourceCard;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.hidden).toBe(true);
    expect(el.shadowRoot?.querySelector('[data-testid="jira-source-card"]')).toBeNull();
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('self-hides and skips trigger-source/events/presets calls when site_configured is false', async () => {
    enableAllFlags();
    const paths: string[] = [];
    vi.spyOn(globalThis, 'fetch').mockImplementation((url) => {
      const p = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      paths.push(p);
      return jsonResponse({ site_configured: false, cloud_id_resolved: false, linked: false });
    });

    el = document.createElement('scion-jira-source-card') as ScionJiraSourceCard;
    el.projectId = 'proj-1';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(paths).toEqual(['/api/v1/projects/proj-1/jira']);
    });
    await el.updateComplete;
    expect(el.hidden).toBe(true);
    expect(el.shadowRoot?.querySelector('[data-testid="jira-source-card"]')).toBeNull();
  });

  it('renders readiness line, warnings, top-level array presets, exact ?source=jira&limit=1 query, and toggles Jira triggers via PUT', async () => {
    enableAllFlags();
    const putBodies: unknown[] = [];
    const requestedPaths: string[] = [];
    vi.spyOn(globalThis, 'fetch').mockImplementation((url, init) => {
      const p =
        typeof url === 'string' ? url : url instanceof URL ? url.pathname + url.search : url.url;
      requestedPaths.push(p);
      if (p === '/api/v1/projects/proj-1/jira') {
        return jsonResponse(
          makeReadyJiraInfo({
            service_account: {
              id: 'asa-1',
              name: 'eng-bot',
              display_name: 'Eng Bot',
              account_id: 'acc-1',
              status: { state: 'ok' },
            },
            bindings: [
              {
                id: 'b1',
                cloud_id: 'c1',
                jira_project_id: '10001',
                jira_project_key: 'ENG',
                state: 'ok',
              },
              {
                id: 'b2',
                cloud_id: 'c1',
                jira_project_id: '10002',
                jira_project_key: 'OPS',
                state: 'proof_failed',
              },
            ],
          })
        );
      }
      if (
        p === '/api/v1/projects/proj-1/trigger-sources/jira' &&
        (!init?.method || init.method === 'GET')
      ) {
        return jsonResponse({
          triggers_enabled: false,
          linked: true,
          warnings: ['Mention preset references previous ASA; recompile preset to update.'],
        });
      }
      if (p === '/api/v1/projects/proj-1/trigger-sources/jira' && init?.method === 'PUT') {
        putBodies.push(JSON.parse(typeof init.body === 'string' ? init.body : '{}'));
        return jsonResponse({ triggers_enabled: true, linked: true, warnings: [] });
      }
      if (p === '/api/v1/projects/proj-1/trigger-events?source=jira&limit=1') {
        return jsonResponse({
          events: [{ id: 'ev-1', receivedAt: '2026-12-05T16:00:00Z' }],
          totalCount: 1,
        });
      }
      if (p === '/api/v1/trigger-presets?source=jira') {
        return jsonResponse([
          {
            id: 'jira.asa_mentioned',
            source: 'jira',
            version: 1,
            title: 'ASA Mentioned',
            description: 'Fire when the service account is mentioned in a comment',
            fields: [],
            action_kinds: ['dispatch_agent', 'message'],
          },
        ]);
      }
      return jsonResponse({}, 404);
    });

    const onNavigate = vi.fn();
    el = document.createElement('scion-jira-source-card') as ScionJiraSourceCard;
    el.projectId = 'proj-1';
    el.canCreateTrigger = true;
    el.onNavigateToCreate = onNavigate;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el!.hidden).toBe(false);
      expect(
        el!.shadowRoot?.querySelector('[data-testid="jira-source-card-presets"]')
      ).not.toBeNull();
    });

    expect(requestedPaths).toContain('/api/v1/projects/proj-1/trigger-events?source=jira&limit=1');
    expect(requestedPaths.some((p) => p.includes('source_kind='))).toBe(false);

    expect(el.shadowRoot?.querySelector('[data-testid="jira-source-card-site"]')?.textContent).toBe(
      'https://acme.atlassian.net'
    );
    expect(
      el.shadowRoot?.querySelector('[data-testid="jira-source-card-bindings"]')?.textContent
    ).toContain('ENG, OPS (1 with errors)');
    expect(
      el.shadowRoot?.querySelector('[data-testid="jira-source-card-warnings"]')?.textContent
    ).toContain('recompile preset');

    // Click preset Create trigger button
    const createBtn = el.shadowRoot?.querySelector(
      'sl-button[data-action="create-jira-preset"]'
    ) as HTMLElement;
    createBtn.click();
    expect(onNavigate).toHaveBeenCalledWith({
      sourceKind: 'jira',
      presetId: 'jira.asa_mentioned',
    });

    // Toggle Jira triggers on
    const toggle = el.shadowRoot?.querySelector(
      '[data-testid="jira-triggers-toggle"]'
    ) as HTMLInputElement;
    toggle.checked = true;
    toggle.dispatchEvent(new CustomEvent('sl-change', { bubbles: true }));

    await vi.waitFor(() => {
      expect(putBodies).toEqual([{ triggers_enabled: true }]);
    });
  });

  it('reverts toggle.checked to false on both 403 and 500 PUT failures', async () => {
    for (const status of [403, 500]) {
      el?.remove();
      vi.restoreAllMocks();
      enableAllFlags();
      vi.spyOn(globalThis, 'fetch').mockImplementation((url, init) => {
        const p =
          typeof url === 'string' ? url : url instanceof URL ? url.pathname + url.search : url.url;
        if (p === '/api/v1/projects/proj-1/jira') {
          return jsonResponse(makeReadyJiraInfo());
        }
        if (p === '/api/v1/projects/proj-1/trigger-sources/jira' && init?.method === 'PUT') {
          return jsonResponse({ error: { message: `status ${status}` } }, status);
        }
        if (p === '/api/v1/projects/proj-1/trigger-sources/jira') {
          return jsonResponse({ triggers_enabled: false, linked: true });
        }
        return jsonResponse({}, 404);
      });

      el = document.createElement('scion-jira-source-card') as ScionJiraSourceCard;
      el.projectId = 'proj-1';
      document.body.appendChild(el);

      await vi.waitFor(() => {
        expect(
          el!.shadowRoot?.querySelector('[data-testid="jira-triggers-toggle"]')
        ).not.toBeNull();
      });

      const toggle = el.shadowRoot?.querySelector(
        '[data-testid="jira-triggers-toggle"]'
      ) as HTMLInputElement;
      toggle.checked = true;
      toggle.dispatchEvent(new CustomEvent('sl-change', { bubbles: true }));

      await vi.waitFor(() => {
        expect(
          el!.shadowRoot?.querySelector('[data-testid="jira-source-card-error"]')
        ).not.toBeNull();
      });

      expect(toggle.checked).toBe(false);
      if (status === 403) {
        expect(toggle.hasAttribute('disabled')).toBe(true);
      } else {
        expect(toggle.hasAttribute('disabled')).toBe(false);
      }
    }
  });

  it('renders jira-triggers-toggle disabled immediately when can_bind is false and makes zero PUT requests', async () => {
    enableAllFlags();
    const putCalls: string[] = [];
    vi.spyOn(globalThis, 'fetch').mockImplementation((url, init) => {
      const p =
        typeof url === 'string' ? url : url instanceof URL ? url.pathname + url.search : url.url;
      if (init?.method === 'PUT') {
        putCalls.push(p);
      }
      if (p === '/api/v1/projects/proj-1/jira') {
        return jsonResponse(makeReadyJiraInfo({ can_bind: false }));
      }
      if (p === '/api/v1/projects/proj-1/trigger-sources/jira') {
        return jsonResponse({ triggers_enabled: false, linked: true, warnings: [] });
      }
      if (p === '/api/v1/projects/proj-1/trigger-events?source=jira&limit=1') {
        return jsonResponse({ events: [], totalCount: 0 });
      }
      if (p === '/api/v1/trigger-presets?source=jira') {
        return jsonResponse([]);
      }
      return jsonResponse({}, 404);
    });

    el = document.createElement('scion-jira-source-card') as ScionJiraSourceCard;
    el.projectId = 'proj-1';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el!.shadowRoot?.querySelector('[data-testid="jira-triggers-toggle"]')).not.toBeNull();
    });
    await el.updateComplete;

    const toggle = el.shadowRoot?.querySelector(
      '[data-testid="jira-triggers-toggle"]'
    ) as HTMLInputElement;
    expect(toggle.hasAttribute('disabled')).toBe(true);
    expect(putCalls).toEqual([]);
  });

  it('clears toggleReadOnly, warnings, and lastSeenAt when switching projectId and ignores stale in-flight PUT', async () => {
    enableAllFlags();
    let resolveSlowPut: ((res: Response) => void) | null = null;

    vi.spyOn(globalThis, 'fetch').mockImplementation((url, init) => {
      const p =
        typeof url === 'string' ? url : url instanceof URL ? url.pathname + url.search : url.url;

      if (p === '/api/v1/projects/proj-1/jira') {
        return jsonResponse(makeReadyJiraInfo());
      }
      if (
        p === '/api/v1/projects/proj-1/trigger-sources/jira' &&
        (!init?.method || init.method === 'GET')
      ) {
        return jsonResponse({
          triggers_enabled: false,
          linked: true,
          warnings: ['Stale warning from proj-1'],
        });
      }
      if (p === '/api/v1/projects/proj-1/trigger-sources/jira' && init?.method === 'PUT') {
        return new Promise<Response>((resolve) => {
          resolveSlowPut = resolve;
        });
      }
      if (p === '/api/v1/projects/proj-1/trigger-events?source=jira&limit=1') {
        return jsonResponse({
          events: [{ id: 'ev-p1', receivedAt: '2026-12-05T16:00:00Z' }],
          totalCount: 1,
        });
      }

      // Project 2: no warnings, no events, enabled=false, editable
      if (p === '/api/v1/projects/proj-2/jira') {
        return jsonResponse(makeReadyJiraInfo({ site_url: 'https://proj2.atlassian.net' }));
      }
      if (p === '/api/v1/projects/proj-2/trigger-sources/jira') {
        return jsonResponse({ error: { message: 'not found' } }, 404);
      }
      if (p === '/api/v1/projects/proj-2/trigger-events?source=jira&limit=1') {
        return jsonResponse({ error: { message: 'not found' } }, 404);
      }
      if (p === '/api/v1/trigger-presets?source=jira') {
        return jsonResponse([]);
      }
      return jsonResponse({}, 404);
    });

    el = document.createElement('scion-jira-source-card') as ScionJiraSourceCard;
    el.projectId = 'proj-1';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(
        el!.shadowRoot?.querySelector('[data-testid="jira-source-card-warnings"]')?.textContent
      ).toContain('Stale warning from proj-1');
    });

    // Start slow PUT on proj-1, then switch to proj-2 before it resolves.
    const toggle1 = el.shadowRoot?.querySelector(
      '[data-testid="jira-triggers-toggle"]'
    ) as HTMLInputElement;
    toggle1.checked = true;
    toggle1.dispatchEvent(new CustomEvent('sl-change', { bubbles: true }));
    await vi.waitFor(() => {
      expect(resolveSlowPut).not.toBeNull();
    });

    el.projectId = 'proj-2';
    await vi.waitFor(() => {
      expect(
        el!.shadowRoot?.querySelector('[data-testid="jira-source-card-site"]')?.textContent
      ).toBe('https://proj2.atlassian.net');
    });

    // Stale PUT from proj-1 settles with 403/enabled=true — must NOT mutate proj-2!
    resolveSlowPut!(
      new Response(JSON.stringify({ triggers_enabled: true, linked: true, warnings: ['stale'] }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-testid="jira-source-card-warnings"]')).toBeNull();
    expect(
      el.shadowRoot?.querySelector('[data-testid="jira-source-card-last-seen"]')?.textContent
    ).toContain('No events yet');
    const toggle2 = el.shadowRoot?.querySelector(
      '[data-testid="jira-triggers-toggle"]'
    ) as HTMLInputElement;
    expect(toggle2.hasAttribute('disabled')).toBe(false);
    expect(toggle2.hasAttribute('checked')).toBe(false);
  });

  it('disables preset Create trigger buttons with a read-only tooltip for viewers who cannot create triggers', async () => {
    enableAllFlags();
    vi.spyOn(globalThis, 'fetch').mockImplementation((url) => {
      const p =
        typeof url === 'string' ? url : url instanceof URL ? url.pathname + url.search : url.url;
      if (p === '/api/v1/projects/proj-1/jira') {
        return jsonResponse(makeReadyJiraInfo({ can_bind: false, can_assign: false }));
      }
      if (p === '/api/v1/projects/proj-1/trigger-sources/jira') {
        return jsonResponse({ triggers_enabled: true, linked: true, warnings: [] });
      }
      if (p === '/api/v1/projects/proj-1/trigger-events?source=jira&limit=1') {
        return jsonResponse({ events: [], totalCount: 0 });
      }
      if (p === '/api/v1/trigger-presets?source=jira') {
        return jsonResponse([
          {
            id: 'jira.asa_mentioned',
            source: 'jira',
            version: 1,
            title: 'ASA Mentioned',
            description: 'Fire when the service account is mentioned in a comment',
            fields: [],
            action_kinds: ['dispatch_agent', 'message'],
          },
          {
            id: 'jira.status_transition',
            source: 'jira',
            version: 1,
            title: 'Status Transition',
            description: 'Fire when an issue moves to a target status',
            fields: [],
            action_kinds: ['dispatch_agent', 'message'],
          },
        ]);
      }
      return jsonResponse({}, 404);
    });

    const onNavigate = vi.fn();
    el = document.createElement('scion-jira-source-card') as ScionJiraSourceCard;
    el.projectId = 'proj-1';
    el.canCreateTrigger = false;
    el.onNavigateToCreate = onNavigate;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(
        el!.shadowRoot?.querySelector('[data-testid="jira-source-card-presets"]')
      ).not.toBeNull();
    });
    await el.updateComplete;

    const buttons = Array.from(
      el.shadowRoot?.querySelectorAll('sl-button[data-action="create-jira-preset"]') ?? []
    ) as HTMLElement[];
    expect(buttons).toHaveLength(2);

    for (const btn of buttons) {
      expect(btn.hasAttribute('disabled')).toBe(true);
      const tooltip = btn.closest('sl-tooltip');
      expect(tooltip).not.toBeNull();
      expect(tooltip?.getAttribute('content')).toContain('permission to create triggers');
      btn.click();
    }

    expect(onNavigate).not.toHaveBeenCalled();
  });

  it('keeps preset Create trigger buttons enabled when canCreateTrigger is true even if can_bind is false (project member)', async () => {
    enableAllFlags();
    vi.spyOn(globalThis, 'fetch').mockImplementation((url) => {
      const p =
        typeof url === 'string' ? url : url instanceof URL ? url.pathname + url.search : url.url;
      if (p === '/api/v1/projects/proj-1/jira') {
        return jsonResponse(makeReadyJiraInfo({ can_bind: false, can_assign: false }));
      }
      if (p === '/api/v1/projects/proj-1/trigger-sources/jira') {
        return jsonResponse({ triggers_enabled: true, linked: true, warnings: [] });
      }
      if (p === '/api/v1/projects/proj-1/trigger-events?source=jira&limit=1') {
        return jsonResponse({ events: [], totalCount: 0 });
      }
      if (p === '/api/v1/trigger-presets?source=jira') {
        return jsonResponse([
          {
            id: 'jira.asa_mentioned',
            source: 'jira',
            version: 1,
            title: 'ASA Mentioned',
            description: 'Fire when the service account is mentioned in a comment',
            fields: [],
            action_kinds: ['dispatch_agent', 'message'],
          },
        ]);
      }
      return jsonResponse({}, 404);
    });

    const onNavigate = vi.fn();
    el = document.createElement('scion-jira-source-card') as ScionJiraSourceCard;
    el.projectId = 'proj-1';
    el.canCreateTrigger = true;
    el.onNavigateToCreate = onNavigate;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(
        el!.shadowRoot?.querySelector('[data-testid="jira-source-card-presets"]')
      ).not.toBeNull();
    });
    await el.updateComplete;

    // Toggle stays disabled because can_bind is false (project-member cannot update project Jira settings)
    const toggle = el.shadowRoot?.querySelector(
      '[data-testid="jira-triggers-toggle"]'
    ) as HTMLInputElement;
    expect(toggle.hasAttribute('disabled')).toBe(true);

    // Preset Create trigger button stays enabled because canCreateTrigger is true
    const btn = el.shadowRoot?.querySelector(
      'sl-button[data-action="create-jira-preset"]'
    ) as HTMLElement;
    expect(btn.hasAttribute('disabled')).toBe(false);
    btn.click();
    expect(onNavigate).toHaveBeenCalledWith({
      sourceKind: 'jira',
      presetId: 'jira.asa_mentioned',
    });
  });
});
