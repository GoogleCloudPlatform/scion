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

  function enableAllFlags() {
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

  it('renders readiness line, warnings, presets, and toggles Jira triggers via PUT', async () => {
    enableAllFlags();
    const putBodies: unknown[] = [];
    vi.spyOn(globalThis, 'fetch').mockImplementation((url, init) => {
      const p =
        typeof url === 'string' ? url : url instanceof URL ? url.pathname + url.search : url.url;
      if (p === '/api/v1/projects/proj-1/jira') {
        return jsonResponse({
          site_configured: true,
          cloud_id_resolved: true,
          site_url: 'https://acme.atlassian.net',
          linked: true,
          effective_ready: true,
          triggers_enabled: false,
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
          shared_with: [],
          shared_with_hidden_count: 0,
          can_bind: true,
          can_assign: true,
        });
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
      if (p.startsWith('/api/v1/projects/proj-1/trigger-events')) {
        return jsonResponse({
          events: [{ id: 'ev-1', receivedAt: '2026-12-05T16:00:00Z' }],
          totalCount: 1,
        });
      }
      if (p === '/api/v1/trigger-presets?source=jira') {
        return jsonResponse({
          presets: [
            {
              id: 'jira.asa_mentioned',
              source: 'jira',
              version: 1,
              title: 'ASA Mentioned',
              description: 'Fire when the service account is mentioned in a comment',
              fields: [],
              action_kinds: ['dispatch_agent', 'message'],
            },
          ],
        });
      }
      return jsonResponse({}, 404);
    });

    const onNavigate = vi.fn();
    el = document.createElement('scion-jira-source-card') as ScionJiraSourceCard;
    el.projectId = 'proj-1';
    el.onNavigateToCreate = onNavigate;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el!.hidden).toBe(false);
      expect(
        el!.shadowRoot?.querySelector('[data-testid="jira-source-card-presets"]')
      ).not.toBeNull();
    });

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

  it('handles 403 on toggle gracefully by disabling the switch and displaying an error', async () => {
    enableAllFlags();
    vi.spyOn(globalThis, 'fetch').mockImplementation((url, init) => {
      const p =
        typeof url === 'string' ? url : url instanceof URL ? url.pathname + url.search : url.url;
      if (p === '/api/v1/projects/proj-1/jira') {
        return jsonResponse({
          site_configured: true,
          cloud_id_resolved: true,
          site_url: 'https://acme.atlassian.net',
          linked: true,
          effective_ready: true,
          triggers_enabled: false,
          bindings: [],
          shared_with: [],
          shared_with_hidden_count: 0,
          can_bind: false,
          can_assign: false,
        });
      }
      if (p === '/api/v1/projects/proj-1/trigger-sources/jira' && init?.method === 'PUT') {
        return jsonResponse({ error: { message: 'forbidden' } }, 403);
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
      expect(el!.shadowRoot?.querySelector('[data-testid="jira-triggers-toggle"]')).not.toBeNull();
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
      expect(toggle.hasAttribute('disabled')).toBe(true);
    });
  });
});
