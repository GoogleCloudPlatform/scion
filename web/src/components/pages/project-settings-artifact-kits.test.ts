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
 * Project Resources (/projects/:id/settings) Artifact Kits tab placement,
 * removal from Configuration, deep linking, and zero-call behavior when hidden
 * or unauthorized (ptone/scion#13344).
 */

import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';
import {
  ARTIFACT_BUILD_PACKS_FLAG,
  resetServerFlagStateForTests,
  setServerFlags,
} from '../../utils/feature-flags.js';
import type { ScionPageProjectSettings } from './project-settings.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

async function flush(el: HTMLElement & { updateComplete: Promise<boolean> }): Promise<void> {
  for (let i = 0; i < 8; i++) {
    await new Promise((r) => setTimeout(r, 0));
    await el.updateComplete;
  }
}

describe('Project Resources Artifact Kits tab', () => {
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
    vi.unstubAllGlobals();
    window.history.replaceState({}, '', '/');
  });

  async function mountProjectSettings(opts: {
    url: string;
    experimentOn: boolean;
    projectStatus?: number;
    actions?: string[];
    catalogStatus?: number;
  }): Promise<{ el: ScionPageProjectSettings; fetchMock: ReturnType<typeof vi.fn> }> {
    setServerFlags({ [ARTIFACT_BUILD_PACKS_FLAG]: opts.experimentOn });
    window.history.replaceState({}, '', opts.url);
    const projectStatus = opts.projectStatus ?? 200;
    const actions = opts.actions ?? ['read', 'update', 'manage'];
    const catalogStatus = opts.catalogStatus ?? 200;

    const fetchMock = vi.fn((input: string | URL | Request) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url === '/api/v1/projects/proj-1') {
        if (projectStatus !== 200) {
          return Promise.resolve(jsonResponse({ error: { message: 'not found' } }, projectStatus));
        }
        return Promise.resolve(
          jsonResponse({
            id: 'proj-1',
            name: 'Alpha Project',
            slug: 'alpha',
            _capabilities: { actions },
          })
        );
      }
      if (url === '/api/v1/projects/proj-1/admin/artifact-build-packs') {
        if (catalogStatus !== 200) {
          return Promise.resolve(
            jsonResponse(
              { error: { message: 'Forbidden: project membership required' } },
              catalogStatus
            )
          );
        }
        return Promise.resolve(jsonResponse({ scope: 'project', projectId: 'proj-1', packs: [] }));
      }
      if (url.includes('/settings/resolved')) {
        return Promise.resolve(jsonResponse({ project: {}, settings: {} }));
      }
      return Promise.resolve(jsonResponse({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-page-project-settings') as ScionPageProjectSettings;
    el.projectId = 'proj-1';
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

  it('places Artifact Kits under Project Resources alongside Templates and removes Build Packs from Configuration', async () => {
    const { el, fetchMock } = await mountProjectSettings({
      url: '/projects/proj-1/settings?tab=artifact-kits',
      experimentOn: true,
      actions: ['read', 'update', 'manage'],
    });

    // Removed from Configuration
    expect(el.shadowRoot!.querySelector('sl-tab[panel="build-packs"]')).toBeNull();
    expect(el.shadowRoot!.querySelector('sl-tab-panel[name="build-packs"]')).toBeNull();

    // Present in Project Resources right after Templates
    const resourcesTabs = Array.from(
      el.shadowRoot!.querySelectorAll('#project-resources-tabs > sl-tab')
    ).map((t) => ({
      panel: t.getAttribute('panel'),
      label: t.textContent?.trim(),
      active: t.hasAttribute('active'),
    }));
    const templatesIdx = resourcesTabs.findIndex((t) => t.panel === 'templates');
    const kitsIdx = resourcesTabs.findIndex((t) => t.panel === 'artifact-kits');
    expect(kitsIdx).toBe(templatesIdx + 1);
    expect(resourcesTabs[kitsIdx]).toEqual({
      panel: 'artifact-kits',
      label: 'Artifact Kits',
      active: true,
    });

    const catalog = el.shadowRoot!.querySelector('scion-artifact-build-pack-catalog');
    expect(catalog).not.toBeNull();
    expect(catalog?.getAttribute('scope')).toBe('project');
    expect(catalog?.getAttribute('project-id')).toBe('proj-1');
    expect(catalogCalls(fetchMock)).toEqual(['/api/v1/projects/proj-1/admin/artifact-build-packs']);
  });

  it('makes zero catalog calls while the Artifact Kits tab is hidden, then loads on tab selection', async () => {
    const { el, fetchMock } = await mountProjectSettings({
      url: '/projects/proj-1/settings?tab=env-vars',
      experimentOn: true,
      actions: ['read', 'update', 'manage'],
    });

    expect(
      el.shadowRoot!.querySelector('#project-resources-tabs > sl-tab[panel="artifact-kits"]')
    ).not.toBeNull();
    expect(el.shadowRoot!.querySelector('scion-artifact-build-pack-catalog')).toBeNull();
    expect(catalogCalls(fetchMock)).toEqual([]);

    const tabGroup = el.shadowRoot!.querySelector('#project-resources-tabs')!;
    tabGroup.dispatchEvent(
      new CustomEvent('sl-tab-show', { detail: { name: 'artifact-kits' }, bubbles: true })
    );
    await flush(el);

    expect(el.shadowRoot!.querySelector('scion-artifact-build-pack-catalog')).not.toBeNull();
    expect(catalogCalls(fetchMock)).toEqual(['/api/v1/projects/proj-1/admin/artifact-build-packs']);
  });

  it('shows no catalog and makes zero catalog calls when experiment is off on ?tab=artifact-kits', async () => {
    const { el, fetchMock } = await mountProjectSettings({
      url: '/projects/proj-1/settings?tab=artifact-kits',
      experimentOn: false,
      actions: ['read', 'update', 'manage'],
    });

    expect(el.shadowRoot!.querySelector('sl-tab[panel="artifact-kits"]')).toBeNull();
    expect(el.shadowRoot!.querySelector('scion-artifact-build-pack-catalog')).toBeNull();
    expect(catalogCalls(fetchMock)).toEqual([]);
  });

  it('shows no catalog and makes zero catalog calls when caller lacks manage capability', async () => {
    const { el, fetchMock } = await mountProjectSettings({
      url: '/projects/proj-1/settings?tab=artifact-kits',
      experimentOn: true,
      actions: ['read', 'update'],
    });

    expect(el.shadowRoot!.querySelector('sl-tab[panel="artifact-kits"]')).toBeNull();
    expect(el.shadowRoot!.querySelector('scion-artifact-build-pack-catalog')).toBeNull();
    expect(catalogCalls(fetchMock)).toEqual([]);
  });

  it('shows no catalog and makes zero catalog calls for a Hub admin who is not a project member (404)', async () => {
    const { el, fetchMock } = await mountProjectSettings({
      url: '/projects/proj-1/settings?tab=artifact-kits',
      experimentOn: true,
      projectStatus: 404,
    });

    expect(el.shadowRoot!.querySelector('scion-artifact-build-pack-catalog')).toBeNull();
    expect(catalogCalls(fetchMock)).toEqual([]);
  });

  it('hides the catalog UI when the project catalog endpoint returns 403 (e.g. non-member super-admin)', async () => {
    const { el } = await mountProjectSettings({
      url: '/projects/proj-1/settings?tab=artifact-kits',
      experimentOn: true,
      actions: ['read', 'update', 'manage'],
      catalogStatus: 403,
    });

    const catalog = el.shadowRoot!.querySelector('scion-artifact-build-pack-catalog');
    expect(catalog).not.toBeNull();
    expect(catalog!.shadowRoot?.querySelector('input[type="file"]')).toBeNull();
    expect(catalog!.shadowRoot?.querySelector('table')).toBeNull();
    expect(catalog!.shadowRoot?.textContent).toContain('Forbidden: project membership required');
  });
});
