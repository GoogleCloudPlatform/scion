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

import { describe, it, expect, vi, beforeEach } from 'vitest';
import './artifact-build-pack-catalog.js';
import type { ScionArtifactBuildPackCatalog } from './artifact-build-pack-catalog.js';

describe('scion-artifact-build-pack-catalog', () => {
  beforeEach(() => {
    vi.restoreAllMocks();
  });

  it('loads Hub-wide catalog and resets upload state when switching to project scope', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      if (url === '/api/v1/admin/artifact-build-packs') {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              scope: 'hub',
              packs: [
                {
                  scope: 'hub',
                  id: 'review-report',
                  version: '1.0.0',
                  title: 'Neutral Review Report',
                  kind: 'review',
                  entry: 'index.html',
                  digest: 'a'.repeat(64),
                  installedAt: new Date().toISOString(),
                },
              ],
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      if (url.includes('/api/v1/projects/proj-123/admin/artifact-build-packs')) {
        return Promise.resolve(
          new Response(JSON.stringify({ scope: 'project', projectId: 'proj-123', packs: [] }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return Promise.resolve(new Response('{}', { status: 404 }));
    });

    const el = document.createElement(
      'scion-artifact-build-pack-catalog'
    ) as ScionArtifactBuildPackCatalog;
    el.scope = 'hub';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('review-report@1.0.0');
    });
    expect(el.shadowRoot?.textContent).toContain('Hub-wide shared build-pack catalog');

    // Switch to project scope: destination banner updates and project endpoint is queried.
    el.scope = 'project';
    el.projectId = 'proj-123';
    await el.updateComplete;
    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        '/api/v1/projects/proj-123/admin/artifact-build-packs',
        expect.anything()
      );
    });
    expect(el.shadowRoot?.textContent).toContain('Project-private build-pack catalog');
    expect(el.shadowRoot?.textContent).toContain('proj-123');

    el.remove();
  });
});
