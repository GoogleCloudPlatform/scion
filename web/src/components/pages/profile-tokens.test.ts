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

import './profile-tokens.js';
import type { ScionPageProfileTokens } from './profile-tokens.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('scion-page-profile-tokens', () => {
  let fetchMock: ReturnType<typeof vi.fn>;
  let el: ScionPageProfileTokens | null = null;

  beforeEach(() => {
    localStorage.clear();
    resetServerFlagStateForTests();
    fetchMock = vi.fn().mockImplementation((input: string | URL | Request) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.pathname : input.url;
      if (url.startsWith('/api/v1/github-app')) {
        return Promise.resolve(jsonResponse({ configured: false }));
      }
      if (url.startsWith('/api/v1/projects')) {
        return Promise.resolve(jsonResponse({ projects: [] }));
      }
      if (url.startsWith('/api/v1/auth/tokens')) {
        return Promise.resolve(jsonResponse({ items: [] }));
      }
      if (url.startsWith('/api/v1/auth/scopes')) {
        return Promise.resolve(jsonResponse({ scopes: [] }));
      }
      if (url.startsWith('/api/v1/secrets')) {
        return Promise.resolve(
          jsonResponse({
            secrets: [
              { key: 'GITHUB_TOKEN', value: 'DO_NOT_LEAK_FAKE_TOKEN' },
              { key: 'GL_GROUP__REPO' },
            ],
          })
        );
      }
      return Promise.resolve(jsonResponse({}));
    });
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

  it('hides the Git provider tokens card and skips user secrets fetch when scm.multi_provider is off', async () => {
    const node = document.createElement('scion-page-profile-tokens') as ScionPageProfileTokens;
    document.body.appendChild(node);
    el = node;
    await node.updateComplete;
    await new Promise((r) => setTimeout(r, 20));
    await node.updateComplete;

    expect(node.shadowRoot?.querySelector('[data-testid="profile-provider-tokens"]')).toBeNull();
    const secretCalls = fetchMock.mock.calls.filter(([u]) => String(u).includes('/api/v1/secrets'));
    expect(secretCalls).toHaveLength(0);
  });

  it('shows per-provider default token keys and metadata status when scm.multi_provider is on', async () => {
    setFeatureFlag(SCM_MULTI_PROVIDER_FLAG, true);

    const node = document.createElement('scion-page-profile-tokens') as ScionPageProfileTokens;
    document.body.appendChild(node);
    el = node;

    await vi.waitFor(async () => {
      await node.updateComplete;
      expect(
        node.shadowRoot
          ?.querySelector('[data-testid="profile-provider-badge-github"]')
          ?.textContent?.trim()
      ).toBe('Configured');
    });

    const sr = node.shadowRoot!;
    expect(sr.querySelector('[data-testid="profile-provider-tokens"]')).not.toBeNull();
    expect(sr.textContent).not.toContain('DO_NOT_LEAK_FAKE_TOKEN');
    const desc = sr
      .querySelector('.provider-tokens-desc')
      ?.textContent?.replace(/\s+/g, ' ')
      .trim();
    expect(desc).toContain('user-scope imports');
    expect(desc).toContain('Project-scoped secrets take precedence');
    expect(desc).not.toContain('across your projects');

    // All four provider default keys are labelled per provider.
    expect(
      sr.querySelector('[data-testid="profile-provider-token-github"]')?.textContent
    ).toContain('GITHUB_TOKEN');
    expect(
      sr.querySelector('[data-testid="profile-provider-token-gitlab"]')?.textContent
    ).toContain('GITLAB_TOKEN');
    expect(
      sr.querySelector('[data-testid="profile-provider-token-azuredevops"]')?.textContent
    ).toContain('AZURE_DEVOPS_EXT_PAT');
    expect(
      sr.querySelector('[data-testid="profile-provider-token-bitbucket"]')?.textContent
    ).toContain('BITBUCKET_TOKEN');

    expect(
      sr.querySelector('[data-testid="profile-provider-badge-gitlab"]')?.textContent?.trim()
    ).toBe('1 GL_*');
    expect(
      sr.querySelector('[data-testid="profile-provider-badge-azuredevops"]')?.textContent?.trim()
    ).toBe('Not set');
    expect(
      sr.querySelector('[data-testid="profile-provider-badge-bitbucket"]')?.textContent?.trim()
    ).toBe('Not set');

    // Links to Profile -> Secrets.
    const link = sr.querySelector<HTMLElement>('[data-testid="profile-manage-secrets-link"]');
    expect(link?.getAttribute('href')).toBe('/profile/secrets');
  });

  it('consumes URL prefill params on mount, strips them via replaceSearch, and opens create dialog without auto-submitting', async () => {
    window.history.replaceState(
      null,
      '',
      '/profile/tokens?boundary=hub&name=ci-link&expiry=30&keep=yes'
    );

    const node = document.createElement('scion-page-profile-tokens') as ScionPageProfileTokens;
    document.body.appendChild(node);
    el = node;

    // Consumed allow-listed params are stripped immediately on mount, keeping unrelated params.
    expect(window.location.search).toBe('?keep=yes');

    await vi.waitFor(async () => {
      await node.updateComplete;
      const list = node.shadowRoot?.querySelector('scion-token-list') as
        | (HTMLElement & { updateComplete: Promise<boolean>; shadowRoot: ShadowRoot | null })
        | null;
      expect(list).not.toBeNull();
      await list!.updateComplete;
      expect(
        list!.shadowRoot?.querySelector('[data-testid="prefill-untrusted-notice"]')
      ).not.toBeNull();
    });

    // No POST /api/v1/auth/tokens auto-submit occurred.
    const postCalls = fetchMock.mock.calls.filter(
      ([u, init]) =>
        String(u).includes('/api/v1/auth/tokens') &&
        ((init as RequestInit | undefined)?.method ?? 'GET') === 'POST'
    );
    expect(postCalls).toHaveLength(0);

    // Clean up URL for subsequent tests.
    window.history.replaceState(null, '', '/profile/tokens');
  });

  it('leaves URL untouched and keeps create dialog closed when no allow-listed prefill param is present', async () => {
    window.history.replaceState(null, '', '/profile/tokens?tab=all');

    const node = document.createElement('scion-page-profile-tokens') as ScionPageProfileTokens;
    document.body.appendChild(node);
    el = node;
    await node.updateComplete;
    await new Promise((r) => setTimeout(r, 20));
    await node.updateComplete;

    expect(window.location.search).toBe('?tab=all');
    const list = node.shadowRoot?.querySelector('scion-token-list') as
      | (HTMLElement & { shadowRoot: ShadowRoot | null })
      | null;
    expect(list?.shadowRoot?.querySelector('[data-testid="prefill-untrusted-notice"]')).toBeNull();

    window.history.replaceState(null, '', '/profile/tokens');
  });
});
