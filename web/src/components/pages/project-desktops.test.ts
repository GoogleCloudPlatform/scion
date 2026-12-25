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

import { describe, it, expect, beforeAll, beforeEach, afterEach, vi } from 'vitest';
import { DESKTOPS_FLAG, setFeatureFlag } from '../../utils/feature-flags.js';
import type { ScionPageProjectDesktops } from './project-desktops.js';

vi.mock('../../utils/toast.js', () => ({
  showToast: vi.fn(),
}));

describe('scion-page-project-desktops', () => {
  beforeAll(async () => {
    await import('./project-desktops.js');
  });

  beforeEach(() => {
    vi.restoreAllMocks();
    setFeatureFlag(DESKTOPS_FLAG, false);
  });

  afterEach(() => {
    document.body.innerHTML = '';
    setFeatureFlag(DESKTOPS_FLAG, false);
  });

  it('renders 404 and makes zero API calls when hub.desktops is off', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch');
    const el = document.createElement('scion-page-project-desktops') as ScionPageProjectDesktops;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('scion-page-404')).not.toBeNull();
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('lists project desktops without thumbnails when hub.desktops is on', async () => {
    setFeatureFlag(DESKTOPS_FLAG, true);
    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/api/v1/projects/proj-1/desktops')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              desktops: [
                {
                  id: 'desk-1',
                  project_id: 'proj-1',
                  name: 'Linux QA Box',
                  status: 'paused',
                  control_state: 'paused',
                  session_generation: 1,
                  control_generation: 1,
                  control_paused: true,
                  frame_ready: true,
                  gray_screen_detected: false,
                  viewer_count: 1,
                  stream_path: '/api/v1/desktops/desk-1/stream',
                  participants: [
                    { principal_id: 'user-a', principal_kind: 'human', role: 'owner' },
                  ],
                },
              ],
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(
        new Response(JSON.stringify({ id: 'proj-1', name: 'Demo Project' }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      );
    });

    const el = document.createElement('scion-page-project-desktops') as ScionPageProjectDesktops;
    el.projectId = 'proj-1';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-testid="desktop-row"]').length).toBe(1);
    });

    const row = el.shadowRoot?.querySelector('[data-testid="desktop-row"]');
    expect(row?.textContent).toContain('Linux QA Box');
    expect(row?.textContent).toContain('Control paused');
    // No thumbnails in list by default.
    expect(row?.querySelector('img, canvas')).toBeNull();
  });

  it('surfaces 403 ineligible-project error cleanly', async () => {
    setFeatureFlag(DESKTOPS_FLAG, true);
    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/api/v1/projects/proj-ineligible/desktops')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              error: {
                code: 'project_desktops_not_eligible',
                message: 'project is not eligible for desktops',
              },
            }),
            { status: 403, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(
        new Response(JSON.stringify({ id: 'proj-ineligible' }), { status: 200 })
      );
    });

    const el = document.createElement('scion-page-project-desktops') as ScionPageProjectDesktops;
    el.projectId = 'proj-ineligible';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="desktops-error-banner"]')).not.toBeNull();
    });
    const banner = el.shadowRoot?.querySelector('[data-testid="desktops-error-banner"]');
    expect(banner?.textContent).toContain('Project is not eligible for Desktops');
  });
});
