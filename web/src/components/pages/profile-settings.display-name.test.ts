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

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  PROFILE_DISPLAY_NAME_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
} from '../../utils/feature-flags.js';
import {
  onCurrentUserUpdated,
  publishCurrentUserUpdated,
  resetCurrentUserChannelForTests,
} from '../../client/current-user.js';
import {
  forgetUser,
  peekUser,
  resetUserDirectory,
  resolveUser,
  updateKnownUser,
} from '../../client/user-directory.js';
import type { ScionPageProfileSettings } from './profile-settings.js';
import type { ScionProfileNav } from '../profile/profile-nav.js';

describe('profile-settings display name UI', () => {
  let fetchMock: ReturnType<typeof vi.fn<typeof fetch>>;
  let el: ScionPageProfileSettings | null = null;

  beforeEach(async () => {
    await import('./profile-settings.js');
    resetServerFlagStateForTests();
    resetCurrentUserChannelForTests();
    resetUserDirectory();
    delete window.__SCION_FEATURES__;
    fetchMock = vi.fn<typeof fetch>();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    el?.remove();
    el = null;
    vi.unstubAllGlobals();
    resetServerFlagStateForTests();
    resetCurrentUserChannelForTests();
    resetUserDirectory();
    delete window.__SCION_FEATURES__;
  });

  function mockAuthAndSystem(authMeBody: Record<string, unknown>, patchResponse?: Response): void {
    fetchMock.mockImplementation((input: unknown, init?: RequestInit): Promise<Response> => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : '';
      if (url.endsWith('/auth/me')) {
        return Promise.resolve(
          new Response(JSON.stringify(authMeBody), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (url.endsWith('/api/v1/system/status')) {
        return Promise.resolve(
          new Response(JSON.stringify({}), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      if (init?.method === 'PATCH' && url.includes('/api/v1/users/')) {
        const parsed =
          typeof init.body === 'string' ? (JSON.parse(init.body) as { displayName?: string }) : {};
        return Promise.resolve(
          patchResponse ??
            new Response(
              JSON.stringify({
                id: authMeBody.id,
                displayName: parsed.displayName ?? '',
              }),
              {
                status: 200,
                headers: { 'Content-Type': 'application/json' },
              }
            )
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });
  }

  async function mountSettings(): Promise<ScionPageProfileSettings> {
    const node = document.createElement('scion-page-profile-settings') as ScionPageProfileSettings;
    document.body.appendChild(node);
    el = node;
    await node.updateComplete;
    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        expect.stringContaining('/auth/me'),
        expect.anything()
      );
    });
    await node.updateComplete;
    return node;
  }

  it('hides the Profile card when web.profile_display_name is off', async () => {
    setFeatureFlag(PROFILE_DISPLAY_NAME_FLAG, false);
    mockAuthAndSystem({ id: 'u-1', displayName: 'Alice' });
    const node = await mountSettings();

    expect(node.shadowRoot?.querySelector('[data-testid="profile-display-name-card"]')).toBeNull();
    expect(node.shadowRoot?.querySelector('h1')?.textContent?.trim()).toBe(
      'Notifications & Settings'
    );
  });

  it('renders the Profile card, validates inline, saves, and publishes current-user update', async () => {
    setFeatureFlag(PROFILE_DISPLAY_NAME_FLAG, true);
    mockAuthAndSystem({ id: 'u-1', displayName: 'Alice Initial', scimManaged: false });
    const node = await mountSettings();

    expect(node.shadowRoot?.querySelector('h1')?.textContent?.trim()).toBe('Profile & Settings');
    const input = node.shadowRoot?.querySelector('[data-testid="display-name-input"]') as
      | (HTMLElement & { value: string })
      | null;
    const saveBtn = node.shadowRoot?.querySelector('[data-testid="display-name-save"]') as
      | (HTMLElement & { disabled: boolean })
      | null;
    expect(input).not.toBeNull();
    expect(saveBtn).not.toBeNull();
    await vi.waitFor(() => {
      expect(input!.value).toBe('Alice Initial');
    });
    expect(saveBtn!.hasAttribute('disabled')).toBe(true);

    // Invalid input with '@' shows inline validation error.
    input!.value = 'alice@example.com';
    input!.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await node.updateComplete;
    const errBanner = node.shadowRoot?.querySelector('[data-testid="display-name-error"]');
    expect(errBanner?.textContent).toContain("cannot contain '@'");

    // Valid new name enables Save and clears error.
    input!.value = '  Alice   Updated  ';
    input!.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await node.updateComplete;
    expect(node.shadowRoot?.querySelector('[data-testid="display-name-error"]')).toBeNull();
    expect(saveBtn!.hasAttribute('disabled')).toBe(false);

    const updates: Array<{ id: string; displayName: string }> = [];
    const unsub = onCurrentUserUpdated((u) => updates.push(u));
    try {
      const form = node.shadowRoot?.querySelector('form') as HTMLFormElement;
      form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));

      await vi.waitFor(() => {
        expect(node.shadowRoot?.querySelector('[data-testid="display-name-saved"]')).not.toBeNull();
      });

      expect(updates).toEqual([{ id: 'u-1', displayName: 'Alice Updated' }]);
      expect(input!.value).toBe('Alice Updated');
      expect(saveBtn!.hasAttribute('disabled')).toBe(true);
    } finally {
      unsub();
    }
  });

  it('renders read-only input with IDP help text for SCIM-managed users', async () => {
    setFeatureFlag(PROFILE_DISPLAY_NAME_FLAG, true);
    mockAuthAndSystem({ id: 'u-scim', displayName: 'SCIM User', scimManaged: true });
    const node = await mountSettings();

    const input = node.shadowRoot?.querySelector('[data-testid="display-name-input"]');
    const saveBtn = node.shadowRoot?.querySelector('[data-testid="display-name-save"]');
    await vi.waitFor(() => {
      expect(input?.hasAttribute('readonly')).toBe(true);
    });
    expect(input?.getAttribute('help-text')).toBe('Managed by your identity provider');
    expect(saveBtn?.hasAttribute('disabled')).toBe(true);
  });

  it('maps Hub validation details.reason to inline error copy', async () => {
    setFeatureFlag(PROFILE_DISPLAY_NAME_FLAG, true);
    mockAuthAndSystem(
      { id: 'u-1', displayName: 'Alice', scimManaged: false },
      new Response(
        JSON.stringify({
          error: {
            code: 'validation_error',
            message: 'bad name',
            details: { field: 'displayName', reason: 'too_long' },
          },
        }),
        { status: 400, headers: { 'Content-Type': 'application/json' } }
      )
    );
    const node = await mountSettings();

    const input = node.shadowRoot?.querySelector('[data-testid="display-name-input"]') as
      | (HTMLElement & { value: string })
      | null;
    input!.value = 'Alice Valid Client';
    input!.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await node.updateComplete;

    const form = node.shadowRoot?.querySelector('form') as HTMLFormElement;
    form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));

    await vi.waitFor(() => {
      const errBanner = node.shadowRoot?.querySelector('[data-testid="display-name-error"]');
      expect(errBanner?.textContent).toContain('128 characters or fewer');
    });
  });

  it('shows handle preview and non-blocking collision hint when another directory member shares the slug', async () => {
    setFeatureFlag(PROFILE_DISPLAY_NAME_FLAG, true);
    updateKnownUser({
      id: 'u-2',
      displayName: 'Alex Kim',
      email: 'alex.other@example.com',
    });
    mockAuthAndSystem({
      id: 'u-1',
      email: 'alice@example.com',
      displayName: 'Alice Smith',
      scimManaged: false,
    });
    const node = await mountSettings();

    await vi.waitFor(() => {
      const preview = node.shadowRoot?.querySelector('[data-testid="display-name-handle-preview"]');
      expect(preview?.textContent).toContain('@alice-smith');
    });
    expect(
      node.shadowRoot?.querySelector('[data-testid="display-name-collision-hint"]')
    ).toBeNull();

    // Typing a colliding name shows advisory hint while leaving Save enabled.
    const input = node.shadowRoot?.querySelector('[data-testid="display-name-input"]') as
      | (HTMLElement & { value: string })
      | null;
    const saveBtn = node.shadowRoot?.querySelector('[data-testid="display-name-save"]');
    input!.value = 'Alex Kim';
    input!.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await node.updateComplete;

    const hint = node.shadowRoot?.querySelector('[data-testid="display-name-collision-hint"]');
    expect(hint?.textContent).toContain('@alice@example.com');
    expect(hint?.textContent).toContain('@alex-kim');
    expect(saveBtn?.hasAttribute('disabled')).toBe(false);

    // Non-mentionable name shows email fallback preview and mentionability hint.
    input!.value = 'José García';
    input!.dispatchEvent(new Event('sl-input', { bubbles: true }));
    await node.updateComplete;

    const updatedPreview = node.shadowRoot?.querySelector(
      '[data-testid="display-name-handle-preview"]'
    );
    const updatedHint = node.shadowRoot?.querySelector(
      '[data-testid="display-name-collision-hint"]'
    );
    expect(updatedPreview?.textContent).toContain('@alice@example.com');
    expect(updatedHint?.textContent).toContain('@josé-garcía');
    expect(saveBtn?.hasAttribute('disabled')).toBe(false);
  });
});

describe('profile-nav label gating and live user-name updates', () => {
  let nav: ScionProfileNav | null = null;

  beforeEach(async () => {
    await import('../profile/profile-nav.js');
    resetServerFlagStateForTests();
    resetCurrentUserChannelForTests();
    delete window.__SCION_FEATURES__;
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response('{}', { status: 200 })));
  });

  afterEach(() => {
    nav?.remove();
    nav = null;
    vi.unstubAllGlobals();
    resetServerFlagStateForTests();
    resetCurrentUserChannelForTests();
    delete window.__SCION_FEATURES__;
  });

  it('switches /profile/settings nav label with web.profile_display_name and updates user name live', async () => {
    setFeatureFlag(PROFILE_DISPLAY_NAME_FLAG, false);
    nav = document.createElement('scion-profile-nav') as ScionProfileNav;
    nav.user = { id: 'u-1', email: 'alice@example.com', name: 'Alice Old', role: 'member' };
    document.body.appendChild(nav);
    await nav.updateComplete;

    const settingsLink = nav.shadowRoot?.querySelector('a[href="/profile/settings"]');
    expect(settingsLink?.textContent?.trim()).toBe('Notifications & Settings');

    setFeatureFlag(PROFILE_DISPLAY_NAME_FLAG, true);
    await nav.updateComplete;
    expect(settingsLink?.textContent?.trim()).toBe('Profile & Settings');

    const userNameEl = nav.shadowRoot?.querySelector('.user-name');
    expect(userNameEl?.textContent?.trim()).toBe('Alice Old');

    publishCurrentUserUpdated({ id: 'u-1', displayName: 'Alice New' });
    await nav.updateComplete;
    expect(userNameEl?.textContent?.trim()).toBe('Alice New');
  });
});

describe('user-directory updateKnownUser, forgetUser, and current-user subscription', () => {
  beforeEach(() => {
    resetUserDirectory();
    resetCurrentUserChannelForTests();
  });

  afterEach(() => {
    resetUserDirectory();
    resetCurrentUserChannelForTests();
  });

  it('updates and forgets cached users and reacts to publishCurrentUserUpdated', () => {
    updateKnownUser({ id: 'u-1', displayName: 'Alice Old', email: 'alice@example.com' });
    expect(peekUser('u-1')?.displayName).toBe('Alice Old');

    publishCurrentUserUpdated({ id: 'u-1', displayName: 'Alice New' });
    expect(peekUser('u-1')).toEqual({
      id: 'u-1',
      displayName: 'Alice New',
      email: 'alice@example.com',
    });

    forgetUser('u-1');
    expect(peekUser('u-1')).toBeUndefined();
  });

  it('does not cache an email-less partial row before directory load so resolveUser still returns email (P1-Opt-2)', async () => {
    const fetchSpy = vi.fn<typeof fetch>().mockResolvedValue(
      new Response(
        JSON.stringify({
          id: 'u-fresh',
          displayName: 'Alice Renamed',
          email: 'alice@example.com',
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    vi.stubGlobal('fetch', fetchSpy);
    try {
      // Publish update before directory has ever cached u-fresh.
      publishCurrentUserUpdated({ id: 'u-fresh', displayName: 'Alice Renamed' });
      expect(peekUser('u-fresh')).toBeUndefined();

      const resolved = await resolveUser('u-fresh');
      expect(fetchSpy).toHaveBeenCalledWith(
        expect.stringContaining('/api/v1/users/u-fresh'),
        expect.anything()
      );
      expect(resolved).toEqual({
        id: 'u-fresh',
        displayName: 'Alice Renamed',
        email: 'alice@example.com',
      });
    } finally {
      vi.unstubAllGlobals();
    }
  });
});
