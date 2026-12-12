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
 * Project settings > Git access card: verifies that `<scion-page-project-settings>`
 * wires `showSSHKey` and `showProviderTokens` independently from `git.project_ssh_key`
 * and `scm.multi_provider` across all four experiment combinations.
 */

import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';
import type { ScionPageProjectSettings } from './project-settings.js';
import type { ScionProjectGitAccessCard } from '../shared/project-git-access-card.js';
import {
  PROJECT_SSH_KEY_FLAG,
  SCM_MULTI_PROVIDER_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
} from '../../utils/feature-flags.js';

function json(body: unknown, status = 200): Promise<Response> {
  return Promise.resolve(
    new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    })
  );
}

function requestPath(url: string | URL | Request): string {
  return typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
}

function createFetchHandler() {
  return (url: string | URL | Request): Promise<Response> => {
    const path = requestPath(url);
    if (path.match(/\/api\/v1\/projects\/[^/?]+(\?|$)/)) {
      return json({
        id: 'proj-1',
        name: 'Test Project',
        slug: 'test-project',
        gitRemote: 'https://gitlab.com/grp/repo.git',
        _capabilities: { actions: ['read', 'update', 'manage'] },
      });
    }
    if (path.includes('/settings/resolved')) {
      return json({ projectId: 'proj-1', settings: {}, resolvedSettings: {} });
    }
    if (path.includes('/templates')) {
      return json({ templates: [], page: 1, pageSize: 100, total: 0 });
    }
    if (path.includes('/git/ssh-key')) {
      return json({ error: { code: 'not_found', message: 'not configured' } }, 404);
    }
    if (path.includes('/secrets')) {
      return json({ secrets: [] });
    }
    return json({});
  };
}

async function mountSettings(): Promise<HTMLElement> {
  vi.stubGlobal('fetch', vi.fn(createFetchHandler()));
  const el = document.createElement('scion-page-project-settings') as InstanceType<
    typeof ScionPageProjectSettings
  >;
  el.projectId = 'proj-1';
  document.body.appendChild(el);
  await vi.waitFor(async () => {
    await el.updateComplete;
    const h1 = el.shadowRoot?.querySelector('h1');
    expect(h1?.textContent).toContain('Settings');
  });
  await el.updateComplete;
  return el;
}

describe('project-settings: Git access card experiment gate wiring', () => {
  let element: HTMLElement | null = null;

  beforeAll(async () => {
    vi.stubGlobal('fetch', vi.fn(createFetchHandler()));
    await import('./project-settings.js');
    await import('./project-integrations.js');
  }, 30_000);

  afterEach(() => {
    element?.remove();
    element = null;
    resetServerFlagStateForTests();
    localStorage.clear();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('omits the Git access card from project-settings even when both flags are on', async () => {
    setFeatureFlag(PROJECT_SSH_KEY_FLAG, true);
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, true);
    element = await mountSettings();

    const card = element.shadowRoot?.querySelector('scion-project-git-access-card');
    expect(card).toBeNull();
  });

  it('omits the Git access card in project-integrations when both git.project_ssh_key and scm.multi_provider are off', async () => {
    setFeatureFlag(PROJECT_SSH_KEY_FLAG, false);
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, false);
    window.history.replaceState({}, '', '/projects/proj-1/integrations/scm');
    vi.stubGlobal('fetch', vi.fn(createFetchHandler()));
    const el = document.createElement('scion-page-project-integrations') as HTMLElement & {
      projectId: string;
    };
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    element = el;

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('sl-spinner')).toBeNull();
    });
    expect(el.shadowRoot?.querySelector('scion-project-git-access-card')).toBeNull();
  });

  it.each([
    [true, false],
    [false, true],
    [true, true],
  ])(
    'wires showSSHKey=%s and showProviderTokens=%s independently on the scm integrations tab',
    async (sshEnabled, multiProviderEnabled) => {
      setFeatureFlag(PROJECT_SSH_KEY_FLAG, sshEnabled);
      setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, multiProviderEnabled);
      window.history.replaceState({}, '', '/projects/proj-1/integrations/scm');
      vi.stubGlobal('fetch', vi.fn(createFetchHandler()));
      const el = document.createElement('scion-page-project-integrations') as HTMLElement & {
        projectId: string;
      };
      el.projectId = 'proj-1';
      document.body.appendChild(el);
      element = el;

      await vi.waitFor(() => {
        expect(el.shadowRoot?.querySelector('scion-project-git-access-card')).not.toBeNull();
      });

      const card = el.shadowRoot?.querySelector(
        'scion-project-git-access-card'
      ) as ScionProjectGitAccessCard | null;
      expect(card).not.toBeNull();
      expect(card!.showSSHKey).toBe(sshEnabled);
      expect(card!.showProviderTokens).toBe(multiProviderEnabled);
    }
  );
});
