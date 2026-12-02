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
  resetServerFlagStateForTests,
  setServerFlags,
} from '../../utils/feature-flags.js';
import type { ScionPageProjectSettings } from './project-settings.js';

const PROJECT_RESPONSE = {
  id: 'proj-1',
  name: 'Test Project',
  slug: 'test-project',
  _capabilities: { actions: ['update', 'manage'] },
};

function makeFetch(requestedPaths: string[]) {
  return vi.fn((url: string | URL | Request): Promise<Response> => {
    const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
    requestedPaths.push(path);

    if (path.endsWith('/api/v1/projects/proj-1/jira')) {
      return Promise.resolve(
        new Response(
          JSON.stringify({
            site_configured: true,
            cloud_id_resolved: true,
            linked: false,
            mcp_available: false,
            triggers_enabled: false,
            effective_ready: false,
            bindings: [],
            shared_with: [],
            shared_with_hidden_count: 0,
            can_bind: false,
            can_assign: false,
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );
    }

    if (path.match(/\/api\/v1\/projects\/[^/]+$/) || path.match(/\/api\/v1\/projects\/[^/]+\?/)) {
      return Promise.resolve(
        new Response(JSON.stringify(PROJECT_RESPONSE), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      );
    }

    if (path.includes('/settings/resolved')) {
      return Promise.resolve(
        new Response(
          JSON.stringify({
            projectId: 'proj-1',
            project: {},
            settings: {},
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );
    }

    return Promise.resolve(
      new Response(JSON.stringify({}), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    );
  });
}

describe('project-settings: Jira card experiment gating (rev4-O5)', () => {
  let element: ScionPageProjectSettings | null = null;

  beforeAll(async () => {
    await import('./project-settings.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    vi.restoreAllMocks();
  });

  it('does not mount scion-project-jira-card or fetch /jira when hub.jira_integration is off', async () => {
    const requestedPaths: string[] = [];
    vi.stubGlobal('fetch', makeFetch(requestedPaths));

    element = document.createElement('scion-page-project-settings') as ScionPageProjectSettings;
    element.projectId = 'proj-1';
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(element!.shadowRoot?.querySelector('h1')?.textContent).toContain('Test Project');
    });

    expect(element.shadowRoot?.querySelector('scion-project-jira-card')).toBeNull();
    expect(requestedPaths.some((p) => p.endsWith('/jira'))).toBe(false);
  });

  it('lazily loads and mounts scion-project-jira-card when hub.jira_integration is on', async () => {
    setServerFlags({ [JIRA_INTEGRATION_FLAG]: true });
    const requestedPaths: string[] = [];
    vi.stubGlobal('fetch', makeFetch(requestedPaths));

    element = document.createElement('scion-page-project-settings') as ScionPageProjectSettings;
    element.projectId = 'proj-1';
    document.body.appendChild(element);

    await vi.waitFor(() => {
      expect(element!.shadowRoot?.querySelector('scion-project-jira-card')).not.toBeNull();
    });
    await vi.waitFor(() => {
      expect(requestedPaths.filter((p) => p.endsWith('/api/v1/projects/proj-1/jira'))).toHaveLength(
        1
      );
    });
  });
});
