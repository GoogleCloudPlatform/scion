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
  ScionPageOAuthConsent,
  ARTIFACT_INVOKE_HELP_TEXT,
  ARTIFACT_INVOKE_TITLE,
  clientKindBadge,
  scopeSummary,
  isSafeRedirectURL,
  type OAuthConsentView,
} from './oauth-consent.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('oauth-consent helpers', () => {
  it('maps client kinds to verification badges', () => {
    expect(clientKindBadge('cimd')).toEqual({
      label: 'Verified CIMD domain',
      variant: 'success',
    });
    expect(clientKindBadge('dcr')).toEqual({
      label: 'Dynamic client',
      variant: 'neutral',
    });
    expect(clientKindBadge('static')).toEqual({
      label: 'Preregistered',
      variant: 'primary',
    });
  });

  it('maps MCP OAuth scopes to plain-language summaries', () => {
    expect(scopeSummary('mcp:messaging:read')).toContain('read conversations and messages');
    expect(scopeSummary('mcp:messaging')).toContain('send messages to agents');
    expect(scopeSummary('mcp:artifact:read')).toBe('Preview artifacts you can read.');
    expect(scopeSummary('mcp:artifact:invoke')).toBe(ARTIFACT_INVOKE_HELP_TEXT);
    expect(scopeSummary('custom:scope')).toBe('custom:scope');
  });

  it('validates redirect_url before navigation', () => {
    expect(isSafeRedirectURL('https://claude.ai/api/mcp/auth_callback?code=abc')).toBe(true);
    expect(isSafeRedirectURL('http://127.0.0.1:41234/callback?code=abc')).toBe(true);
    expect(isSafeRedirectURL('')).toBe(false);
    expect(isSafeRedirectURL('javascript:alert(1)')).toBe(false);
    expect(isSafeRedirectURL(undefined)).toBe(false);
  });
});

describe('scion-page-oauth-consent', () => {
  let el: ScionPageOAuthConsent;
  let fetchMock: ReturnType<typeof vi.fn<typeof fetch>>;

  const sampleConsent: OAuthConsentView = {
    id: 'req-123',
    client_id: 'https://claude.ai/oauth/client.json',
    client_name: 'Claude',
    client_kind: 'cimd',
    redirect_host: 'claude.ai',
    scopes: ['mcp:messaging:read', 'mcp:messaging', 'mcp:artifact:read', 'mcp:artifact:invoke'],
    resource: 'https://mcp.example.com/mcp',
    expires_at: '2026-12-17T12:00:00Z',
  };

  beforeEach(() => {
    fetchMock = vi.fn<typeof fetch>();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    el?.remove();
    vi.restoreAllMocks();
  });

  async function mountConsent(
    consentResp: Response,
    projectsResp: Response = jsonResponse({
      projects: [
        { id: 'proj-1', name: 'Alpha Project' },
        { id: 'proj-2', name: 'Beta Project' },
      ],
    })
  ): Promise<ScionPageOAuthConsent> {
    fetchMock.mockImplementation((input: string | URL | Request) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      if (url.includes('/api/v1/oauth/consent/')) {
        return Promise.resolve(consentResp);
      }
      if (url.includes('/api/v1/projects')) {
        return Promise.resolve(projectsResp);
      }
      return Promise.resolve(new Response(null, { status: 404 }));
    });

    el = document.createElement('scion-page-oauth-consent') as ScionPageOAuthConsent;
    el.requestId = 'req-123';
    el.navigateToRedirect = vi.fn();
    document.body.appendChild(el);

    await vi.waitFor(() => {
      const card = el.shadowRoot?.querySelector('[data-consent-state]');
      expect(card).not.toBeNull();
    });
    await el.updateComplete;
    return el;
  }

  it('renders client metadata, verification badge, redirect host, and plain-language scopes', async () => {
    await mountConsent(jsonResponse(sampleConsent));

    const root = el.shadowRoot!;
    expect(root.querySelector('[data-client-name]')?.textContent?.trim()).toBe('Claude');
    expect(root.querySelector('[data-client-badge]')?.textContent?.trim()).toBe(
      'Verified CIMD domain'
    );
    expect(root.querySelector('[data-client-id]')?.textContent?.trim()).toBe(
      'https://claude.ai/oauth/client.json'
    );
    expect(root.querySelector('[data-redirect-host]')?.textContent?.trim()).toBe('claude.ai');
    const scopeText = root.querySelector('[data-scope-list]')?.textContent || '';
    expect(scopeText).toContain('Read your projects, list agents');
    expect(scopeText).toContain('send messages to agents');
    expect(scopeText).toContain('Preview artifacts you can read.');
    expect(scopeText).toContain('mcp:artifact:read');
    expect(scopeText).toContain(ARTIFACT_INVOKE_TITLE);
    expect(scopeText).toContain(ARTIFACT_INVOKE_HELP_TEXT);
    expect(scopeText).toContain('mcp:artifact:invoke');

    const checkbox = root.querySelector('[data-invoke-checkbox]') as
      | (HTMLElement & { checked: boolean })
      | null;
    expect(checkbox).not.toBeNull();
    expect(checkbox?.checked).toBe(true);
  });

  it('submits approve_artifact_invoke=false when user unchecks Interact with MCP apps', async () => {
    await mountConsent(jsonResponse(sampleConsent));

    fetchMock.mockImplementation((input: string | URL | Request, init?: RequestInit) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      if (url.includes('/api/v1/oauth/consent/req-123') && init?.method === 'POST') {
        return Promise.resolve(
          jsonResponse({
            redirect_url: 'https://claude.ai/api/mcp/auth_callback?code=preview-only&state=s1',
          })
        );
      }
      return Promise.resolve(new Response(null, { status: 404 }));
    });

    const checkbox = el.shadowRoot!.querySelector('[data-invoke-checkbox]') as HTMLElement & {
      checked: boolean;
    };
    expect(checkbox.checked).toBe(true);
    checkbox.checked = false;
    checkbox.dispatchEvent(new Event('sl-change', { bubbles: true }));
    await el.updateComplete;

    const approveBtn = el.shadowRoot!.querySelector('[data-consent-approve]') as HTMLElement;
    approveBtn.click();

    await vi.waitFor(() => {
      expect(el.navigateToRedirect).toHaveBeenCalledWith(
        'https://claude.ai/api/mcp/auth_callback?code=preview-only&state=s1'
      );
    });

    const postCall = fetchMock.mock.calls.find(
      (c) =>
        typeof c[0] === 'string' &&
        c[0].includes('/api/v1/oauth/consent/req-123') &&
        c[1]?.method === 'POST'
    );
    expect(postCall).toBeDefined();
    expect(JSON.parse(postCall![1]?.body as string)).toEqual({
      decision: 'approve',
      boundary_kind: 'hub',
      approve_artifact_invoke: false,
    });
  });

  it('omits invoke checkbox and approve_artifact_invoke when invoke is not requested', async () => {
    await mountConsent(
      jsonResponse({
        ...sampleConsent,
        scopes: ['mcp:messaging', 'mcp:artifact:read'],
      })
    );

    expect(el.shadowRoot!.querySelector('[data-invoke-checkbox]')).toBeNull();

    fetchMock.mockImplementation((input: string | URL | Request, init?: RequestInit) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      if (url.includes('/api/v1/oauth/consent/req-123') && init?.method === 'POST') {
        return Promise.resolve(
          jsonResponse({
            redirect_url: 'https://claude.ai/api/mcp/auth_callback?code=msg-read&state=s1',
          })
        );
      }
      return Promise.resolve(new Response(null, { status: 404 }));
    });

    const approveBtn = el.shadowRoot!.querySelector('[data-consent-approve]') as HTMLElement;
    approveBtn.click();

    await vi.waitFor(() => {
      expect(el.navigateToRedirect).toHaveBeenCalledWith(
        'https://claude.ai/api/mcp/auth_callback?code=msg-read&state=s1'
      );
    });

    const postCall = fetchMock.mock.calls.find(
      (c) =>
        typeof c[0] === 'string' &&
        c[0].includes('/api/v1/oauth/consent/req-123') &&
        c[1]?.method === 'POST'
    );
    expect(JSON.parse(postCall![1]?.body as string)).toEqual({
      decision: 'approve',
      boundary_kind: 'hub',
    });
  });

  it('submits approve with project boundary and navigates to redirect_url', async () => {
    await mountConsent(jsonResponse(sampleConsent));

    fetchMock.mockImplementation((input: string | URL | Request, init?: RequestInit) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      if (url.includes('/api/v1/oauth/consent/req-123') && init?.method === 'POST') {
        return Promise.resolve(
          jsonResponse({
            redirect_url: 'https://claude.ai/api/mcp/auth_callback?code=xyz&state=s1',
          })
        );
      }
      return Promise.resolve(new Response(null, { status: 404 }));
    });

    const radioGroup = el.shadowRoot!.querySelector('[data-boundary-group]') as HTMLElement & {
      value: string;
    };
    radioGroup.value = 'project';
    radioGroup.dispatchEvent(new Event('sl-change', { bubbles: true }));
    await el.updateComplete;

    const projectSelect = el.shadowRoot!.querySelector('[data-project-select]') as HTMLElement & {
      value: string;
    };
    expect(projectSelect).not.toBeNull();
    projectSelect.value = 'proj-2';
    projectSelect.dispatchEvent(new Event('sl-change', { bubbles: true }));
    await el.updateComplete;

    const approveBtn = el.shadowRoot!.querySelector('[data-consent-approve]') as HTMLElement;
    approveBtn.click();

    await vi.waitFor(() => {
      expect(el.navigateToRedirect).toHaveBeenCalledWith(
        'https://claude.ai/api/mcp/auth_callback?code=xyz&state=s1'
      );
    });

    const postCall = fetchMock.mock.calls.find(
      (c) =>
        typeof c[0] === 'string' &&
        c[0].includes('/api/v1/oauth/consent/req-123') &&
        c[1]?.method === 'POST'
    );
    expect(postCall).toBeDefined();
    expect(JSON.parse(postCall![1]?.body as string)).toEqual({
      decision: 'approve',
      boundary_kind: 'project',
      project_id: 'proj-2',
      approve_artifact_invoke: true,
    });
  });

  it('submits deny and navigates to error redirect_url', async () => {
    await mountConsent(jsonResponse(sampleConsent));

    fetchMock.mockImplementation((input: string | URL | Request, init?: RequestInit) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      if (url.includes('/api/v1/oauth/consent/req-123') && init?.method === 'POST') {
        return Promise.resolve(
          jsonResponse({
            redirect_url: 'https://claude.ai/api/mcp/auth_callback?error=access_denied',
          })
        );
      }
      return Promise.resolve(new Response(null, { status: 404 }));
    });

    const denyBtn = el.shadowRoot!.querySelector('[data-consent-deny]') as HTMLElement;
    denyBtn.click();

    await vi.waitFor(() => {
      expect(el.navigateToRedirect).toHaveBeenCalledWith(
        'https://claude.ai/api/mcp/auth_callback?error=access_denied'
      );
    });

    const postCall = fetchMock.mock.calls.find(
      (c) =>
        typeof c[0] === 'string' &&
        c[0].includes('/api/v1/oauth/consent/req-123') &&
        c[1]?.method === 'POST'
    );
    expect(JSON.parse(postCall![1]?.body as string)).toEqual({ decision: 'deny' });
  });

  it('renders clean expired state when consent request returns 410', async () => {
    await mountConsent(
      jsonResponse({ error: 'invalid_request', error_description: 'expired' }, 410)
    );

    const card = el.shadowRoot!.querySelector('[data-consent-state="expired"]');
    expect(card).not.toBeNull();
    expect(card?.textContent).toContain('expired or was already used');
  });
});
