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

import {
  SCM_MULTI_PROVIDER_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
} from '../../utils/feature-flags.js';
import { INTEGRATION_TABS, parseIntegrationsRoute } from './admin-integrations-tabs.js';
import './admin-integrations-scm-providers.js';
import type {
  SCMProvidersResponse,
  ScionAdminIntegrationsSCMProviders,
} from './admin-integrations-scm-providers.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

const SAMPLE_RESPONSE: SCMProvidersResponse = {
  providers: [
    {
      provider: 'github',
      display_name: 'GitHub',
      web_host: 'github.com',
      git_hosts: ['github.com', 'ssh.github.com'],
    },
    {
      provider: 'gitlab',
      display_name: 'GitLab',
      web_host: 'gitlab.com',
      git_hosts: ['gitlab.com', 'altssh.gitlab.com'],
    },
    {
      provider: 'azuredevops',
      display_name: 'Azure DevOps',
      web_host: 'dev.azure.com',
      web_host_aliases: ['*.visualstudio.com'],
      git_hosts: [
        'dev.azure.com',
        'ssh.dev.azure.com',
        '*.visualstudio.com',
        'vs-ssh.visualstudio.com',
      ],
    },
    {
      provider: 'bitbucket',
      display_name: 'Bitbucket',
      web_host: 'bitbucket.org',
      git_hosts: ['bitbucket.org', 'altssh.bitbucket.org'],
    },
  ],
};

describe('scion-admin-integrations-scm-providers', () => {
  let fetchMock: ReturnType<typeof vi.fn>;
  let el: ScionAdminIntegrationsSCMProviders | null = null;

  beforeEach(() => {
    localStorage.clear();
    resetServerFlagStateForTests();
    fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    el?.remove();
    el = null;
    localStorage.clear();
    resetServerFlagStateForTests();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('renders read-only SaaS provider table from GET /api/v1/scm/providers', async () => {
    fetchMock.mockResolvedValueOnce(jsonResponse(SAMPLE_RESPONSE));

    const node = document.createElement(
      'scion-admin-integrations-scm-providers'
    ) as ScionAdminIntegrationsSCMProviders;
    document.body.appendChild(node);
    el = node;

    await vi.waitFor(async () => {
      await node.updateComplete;
      expect(node.shadowRoot?.querySelector('[data-testid="scm-providers-table"]')).not.toBeNull();
    });

    const sr = node.shadowRoot!;
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(String(fetchMock.mock.calls[0]?.[0])).toBe('/api/v1/scm/providers');

    expect(sr.querySelector('[data-testid="scm-providers-readonly-badge"]')?.textContent).toContain(
      'Read-only'
    );
    expect(sr.querySelector('[data-testid="scm-providers-readonly-note"]')).not.toBeNull();

    // All four providers with hosts, aliases, and default token keys.
    const ghRow = sr.querySelector('[data-testid="scm-provider-row-github"]');
    expect(ghRow?.textContent).toContain('GitHub');
    expect(ghRow?.textContent).toContain('github.com');
    expect(ghRow?.textContent).toContain('GITHUB_TOKEN');

    const glRow = sr.querySelector('[data-testid="scm-provider-row-gitlab"]');
    expect(glRow?.textContent).toContain('GitLab');
    expect(glRow?.textContent).toContain('altssh.gitlab.com');
    expect(glRow?.textContent).toContain('GITLAB_TOKEN');

    const adoRow = sr.querySelector('[data-testid="scm-provider-row-azuredevops"]');
    expect(adoRow?.textContent).toContain('Azure DevOps');
    expect(adoRow?.textContent).toContain('*.visualstudio.com');
    expect(adoRow?.textContent).toContain('AZURE_DEVOPS_EXT_PAT');

    const bbRow = sr.querySelector('[data-testid="scm-provider-row-bitbucket"]');
    expect(bbRow?.textContent).toContain('Bitbucket');
    expect(bbRow?.textContent).toContain('bitbucket.org');
    expect(bbRow?.textContent).toContain('BITBUCKET_TOKEN');

    // Read-only: no inputs, forms, or delete/save buttons.
    expect(sr.querySelectorAll('sl-input, sl-button, input, form')).toHaveLength(0);
  });

  it('shows disabled notice when GET /api/v1/scm/providers returns 404', async () => {
    fetchMock.mockResolvedValueOnce(
      jsonResponse({ error: { code: 'experiment_disabled', message: 'disabled' } }, 404)
    );

    const node = document.createElement(
      'scion-admin-integrations-scm-providers'
    ) as ScionAdminIntegrationsSCMProviders;
    document.body.appendChild(node);
    el = node;

    await vi.waitFor(async () => {
      await node.updateComplete;
      expect(
        node.shadowRoot?.querySelector('[data-testid="scm-providers-disabled"]')
      ).not.toBeNull();
    });
  });

  it('shows error alert with Retry button on 500 failure', async () => {
    fetchMock.mockResolvedValueOnce(
      jsonResponse({ error: { code: 'internal_error', message: 'boom' } }, 500)
    );

    const node = document.createElement(
      'scion-admin-integrations-scm-providers'
    ) as ScionAdminIntegrationsSCMProviders;
    document.body.appendChild(node);
    el = node;

    await vi.waitFor(async () => {
      await node.updateComplete;
      expect(node.shadowRoot?.querySelector('[data-testid="scm-providers-error"]')).not.toBeNull();
    });
  });

  it('gates the Admin -> Integrations Git Providers tab behind scm.multi_provider', () => {
    const tab = INTEGRATION_TABS.find((t) => t.id === 'scm-providers');
    expect(tab).toBeDefined();
    expect(parseIntegrationsRoute('/admin/integrations/scm-providers')).toEqual({
      tabId: 'scm-providers',
      subPath: null,
    });

    const ctx = {
      canReadIntegrations: true,
      canReadGitHubApp: false,
      canReadJira: false,
      canReadSCIM: false,
      canReadSCMProviders: true,
      canRegisterSkills: false,
    };

    // Flag off -> hidden
    expect(tab!.visible(ctx)).toBe(false);

    // Flag on + permitted -> visible
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, true);
    expect(tab!.visible(ctx)).toBe(true);

    // Flag on + probe failed / forbidden -> hidden
    expect(tab!.visible({ ...ctx, canReadSCMProviders: false })).toBe(false);
    expect(tab!.visible({ ...ctx, canReadIntegrations: false })).toBe(false);
  });
});
