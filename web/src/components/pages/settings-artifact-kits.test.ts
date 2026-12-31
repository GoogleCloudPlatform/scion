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
 * Hub Resources (/settings) Artifact Kits tab gating, deep linking, and
 * zero-call behavior when hidden or unauthorized (ptone/scion#13344).
 */

import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';
import {
  ARTIFACT_BUILD_PACKS_FLAG,
  resetServerFlagStateForTests,
  setServerFlags,
} from '../../utils/feature-flags.js';
import type { ScionPageSettings } from './settings.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

async function flush(el: HTMLElement & { updateComplete: Promise<boolean> }): Promise<void> {
  for (let i = 0; i < 6; i++) {
    await new Promise((r) => setTimeout(r, 0));
    await el.updateComplete;
  }
}

describe('Hub Resources Artifact Kits tab', () => {
  let element: ScionPageSettings | null = null;

  beforeAll(async () => {
    await import('./settings.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    window.history.replaceState({}, '', '/');
  });

  async function mountSettings(opts: {
    url: string;
    experimentOn: boolean;
    adminStatus: {
      isAdmin: boolean;
      isSuperAdmin: boolean;
      permissions: string[];
      viewAsMember?: boolean;
    };
  }): Promise<{ el: ScionPageSettings; fetchMock: ReturnType<typeof vi.fn> }> {
    setServerFlags({ [ARTIFACT_BUILD_PACKS_FLAG]: opts.experimentOn });
    window.history.replaceState({}, '', opts.url);
    const fetchMock = vi.fn((input: string | URL | Request) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/api/v1/auth/admin-status')) {
        return Promise.resolve(jsonResponse(opts.adminStatus));
      }
      if (url.includes('/api/v1/admin/artifact-build-packs')) {
        return Promise.resolve(jsonResponse({ scope: 'hub', packs: [] }));
      }
      return Promise.resolve(jsonResponse({}));
    });
    vi.stubGlobal('fetch', fetchMock);
    const el = document.createElement('scion-page-settings') as ScionPageSettings;
    document.body.appendChild(el);
    element = el;
    await flush(el);
    return { el, fetchMock };
  }

  function catalogCalls(fetchMock: ReturnType<typeof vi.fn>): string[] {
    return fetchMock.mock.calls
      .map(([u]) => String(u))
      .filter((u) => u.includes('/artifact-build-packs'));
  }

  it('shows the Artifact Kits tab alongside Templates and loads the catalog on ?tab=artifact-kits', async () => {
    const { el, fetchMock } = await mountSettings({
      url: '/settings?tab=artifact-kits',
      experimentOn: true,
      adminStatus: {
        isAdmin: true,
        isSuperAdmin: false,
        permissions: ['hub.env_vars.read', 'template.list', 'hub.config.read'],
      },
    });

    const tabs = Array.from(el.shadowRoot!.querySelectorAll('sl-tab')).map((t) => ({
      panel: t.getAttribute('panel'),
      label: t.textContent?.trim(),
      active: t.hasAttribute('active'),
    }));
    const templatesIdx = tabs.findIndex((t) => t.panel === 'templates');
    const kitsIdx = tabs.findIndex((t) => t.panel === 'artifact-kits');
    expect(kitsIdx).toBe(templatesIdx + 1);
    expect(tabs[kitsIdx]).toEqual({
      panel: 'artifact-kits',
      label: 'Artifact Kits',
      active: true,
    });

    const catalog = el.shadowRoot!.querySelector('scion-artifact-build-pack-catalog');
    expect(catalog).not.toBeNull();
    expect(catalog?.getAttribute('scope')).toBe('hub');
    expect(catalogCalls(fetchMock)).toEqual(['/api/v1/admin/artifact-build-packs']);
  });

  it('makes zero catalog API calls while the Artifact Kits tab is hidden, then loads when selected', async () => {
    const { el, fetchMock } = await mountSettings({
      url: '/settings?tab=env-vars',
      experimentOn: true,
      adminStatus: {
        isAdmin: true,
        isSuperAdmin: false,
        permissions: ['hub.env_vars.read', 'hub.config.read'],
      },
    });

    expect(el.shadowRoot!.querySelector('sl-tab[panel="artifact-kits"]')).not.toBeNull();
    expect(el.shadowRoot!.querySelector('scion-artifact-build-pack-catalog')).toBeNull();
    expect(catalogCalls(fetchMock)).toEqual([]);

    // Switch to the Artifact Kits tab.
    const tabGroup = el.shadowRoot!.querySelector('sl-tab-group')!;
    tabGroup.dispatchEvent(
      new CustomEvent('sl-tab-show', { detail: { name: 'artifact-kits' }, bubbles: true })
    );
    await flush(el);

    expect(el.shadowRoot!.querySelector('scion-artifact-build-pack-catalog')).not.toBeNull();
    expect(catalogCalls(fetchMock)).toEqual(['/api/v1/admin/artifact-build-packs']);
  });

  it('hides the tab and makes zero catalog calls on direct ?tab=artifact-kits when experiment is off', async () => {
    const { el, fetchMock } = await mountSettings({
      url: '/settings?tab=artifact-kits',
      experimentOn: false,
      adminStatus: {
        isAdmin: true,
        isSuperAdmin: true,
        permissions: ['hub.env_vars.read', 'hub.config.read'],
      },
    });

    expect(el.shadowRoot!.querySelector('sl-tab[panel="artifact-kits"]')).toBeNull();
    expect(el.shadowRoot!.querySelector('scion-artifact-build-pack-catalog')).toBeNull();
    expect(catalogCalls(fetchMock)).toEqual([]);
  });

  it('hides the tab and makes zero catalog calls for non-admin members on ?tab=artifact-kits', async () => {
    const { el, fetchMock } = await mountSettings({
      url: '/settings?tab=artifact-kits',
      experimentOn: true,
      adminStatus: {
        isAdmin: false,
        isSuperAdmin: false,
        permissions: ['template.list', 'hub.config.read'],
      },
    });

    expect(el.shadowRoot!.querySelector('sl-tab[panel="artifact-kits"]')).toBeNull();
    expect(el.shadowRoot!.querySelector('scion-artifact-build-pack-catalog')).toBeNull();
    expect(catalogCalls(fetchMock)).toEqual([]);
  });
});
