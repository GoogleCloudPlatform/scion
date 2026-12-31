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

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('scion-artifact-build-pack-catalog', () => {
  beforeEach(() => {
    vi.restoreAllMocks();
  });

  it('loads Hub-wide catalog, handles same-ID versions in both scopes, and switches to project scope', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      if (url === '/api/v1/admin/artifact-build-packs') {
        return Promise.resolve(
          jsonResponse({
            scope: 'hub',
            packs: [
              {
                scope: 'hub',
                id: 'review-report',
                version: '1.0.0',
                title: 'Hub Review Report',
                kind: 'review',
                entry: 'index.html',
                digest: 'a'.repeat(64),
                installedAt: new Date().toISOString(),
              },
            ],
          })
        );
      }
      if (url === '/api/v1/projects/proj-123/admin/artifact-build-packs') {
        return Promise.resolve(
          jsonResponse({
            scope: 'project',
            projectId: 'proj-123',
            packs: [
              {
                scope: 'project',
                projectId: 'proj-123',
                id: 'review-report',
                version: '1.0.0',
                title: 'Project Review Report',
                kind: 'review',
                entry: 'index.html',
                digest: 'b'.repeat(64),
                installedAt: new Date().toISOString(),
              },
            ],
          })
        );
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = document.createElement(
      'scion-artifact-build-pack-catalog'
    ) as ScionArtifactBuildPackCatalog;
    el.scope = 'hub';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('Hub Review Report');
    });
    expect(el.shadowRoot?.textContent).toContain(
      'Destination: Hub-wide shared Artifact Kits catalog'
    );
    expect(el.shadowRoot?.textContent).toContain('aaaaaaaaaaaa');

    // Switch to project scope with same pack ID@version: destination banner updates,
    // project endpoint is queried, and project digest/title replace Hub values.
    el.scope = 'project';
    el.projectId = 'proj-123';
    await el.updateComplete;
    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        '/api/v1/projects/proj-123/admin/artifact-build-packs',
        expect.anything()
      );
      expect(el.shadowRoot?.textContent).toContain('Project Review Report');
    });
    expect(el.shadowRoot?.textContent).toContain(
      'Destination: Project-private Artifact Kits catalog'
    );
    expect(el.shadowRoot?.textContent).toContain('proj-123');
    expect(el.shadowRoot?.textContent).toContain('bbbbbbbbbbbb');
    expect(el.shadowRoot?.textContent).not.toContain('Hub Review Report');

    el.remove();
  });

  it('discards an in-flight validation preview when switching projects (no stale data)', async () => {
    let resolveValidateA!: (res: Response) => void;
    const validateAPromise = new Promise<Response>((resolve) => {
      resolveValidateA = resolve;
    });

    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      if (url === '/api/v1/projects/proj-a/admin/artifact-build-packs') {
        return Promise.resolve(jsonResponse({ scope: 'project', projectId: 'proj-a', packs: [] }));
      }
      if (url === '/api/v1/projects/proj-b/admin/artifact-build-packs') {
        return Promise.resolve(jsonResponse({ scope: 'project', projectId: 'proj-b', packs: [] }));
      }
      if (url === '/api/v1/projects/proj-a/admin/artifact-build-packs/validate') {
        return validateAPromise;
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = document.createElement(
      'scion-artifact-build-pack-catalog'
    ) as ScionArtifactBuildPackCatalog;
    el.scope = 'project';
    el.projectId = 'proj-a';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('proj-a');
    });

    // Select a file and kick off validation in proj-a.
    const fileInput = el.shadowRoot!.querySelector<HTMLInputElement>('input[type="file"]')!;
    const file = new File(['archive-bytes'], 'kit.tgz', { type: 'application/gzip' });
    Object.defineProperty(fileInput, 'files', { value: [file], configurable: true });
    fileInput.dispatchEvent(new Event('change'));
    await el.updateComplete;

    const validateBtn = Array.from(el.shadowRoot!.querySelectorAll('sl-button')).find((b) =>
      b.textContent?.includes('Validate Archive')
    );
    expect(validateBtn).toBeDefined();
    validateBtn!.click();
    await el.updateComplete;

    // Switch to proj-b while proj-a validation is still in flight.
    el.projectId = 'proj-b';
    await el.updateComplete;

    // Now resolve proj-a's validation response; proj-b must ignore it completely.
    resolveValidateA(
      jsonResponse({
        valid: true,
        scope: 'project',
        projectId: 'proj-a',
        descriptor: {
          schemaVersion: 1,
          id: 'stale-kit',
          version: '9.9.9',
          title: 'Stale Project A Kit',
          kind: 'html',
          entry: 'index.html',
        },
        digest: 'c'.repeat(64),
        files: [{ path: 'index.html', size: 100 }],
        hasScripts: false,
        officialHelper: false,
        collisionStatus: 'none',
      })
    );
    await new Promise((r) => setTimeout(r, 0));
    await el.updateComplete;

    expect(el.shadowRoot?.textContent).toContain('proj-b');
    expect(el.shadowRoot?.textContent).not.toContain('stale-kit@9.9.9');
    expect(el.shadowRoot?.textContent).not.toContain('Stale Project A Kit');
    expect(el.shadowRoot?.querySelector('.preview-box')).toBeNull();

    el.remove();
  });

  it('shows destination and audience during validation, install, export, and retire', async () => {
    const installed: Array<Record<string, unknown>> = [];
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      if (
        url === '/api/v1/admin/artifact-build-packs' &&
        (!init?.method || init.method === 'GET')
      ) {
        return Promise.resolve(jsonResponse({ scope: 'hub', packs: [...installed] }));
      }
      if (url === '/api/v1/admin/artifact-build-packs/validate') {
        return Promise.resolve(
          jsonResponse({
            valid: true,
            scope: 'hub',
            descriptor: {
              schemaVersion: 1,
              id: 'briefing-kit',
              version: '1.2.0',
              title: 'Briefing Kit',
              kind: 'html',
              entry: 'index.html',
            },
            digest: 'd'.repeat(64),
            files: [{ path: 'index.html', size: 42 }],
            hasScripts: false,
            officialHelper: false,
            collisionStatus: 'none',
          })
        );
      }
      if (url === '/api/v1/admin/artifact-build-packs/install') {
        const pack = {
          scope: 'hub',
          id: 'briefing-kit',
          version: '1.2.0',
          title: 'Briefing Kit',
          kind: 'html',
          entry: 'index.html',
          digest: 'd'.repeat(64),
          installedAt: new Date().toISOString(),
        };
        installed.push(pack);
        return Promise.resolve(jsonResponse({ pack }, 201));
      }
      if (url === '/api/v1/admin/artifact-build-packs/briefing-kit/1.2.0/retire') {
        installed[0] = { ...installed[0], retiredAt: new Date().toISOString() };
        return Promise.resolve(jsonResponse({ pack: installed[0] }));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = document.createElement(
      'scion-artifact-build-pack-catalog'
    ) as ScionArtifactBuildPackCatalog;
    el.scope = 'hub';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('No artifact kits installed');
    });

    // Validate
    const fileInput = el.shadowRoot!.querySelector<HTMLInputElement>('input[type="file"]')!;
    const file = new File(['archive-bytes'], 'kit.tgz', { type: 'application/gzip' });
    Object.defineProperty(fileInput, 'files', { value: [file], configurable: true });
    fileInput.dispatchEvent(new Event('change'));
    await el.updateComplete;

    const validateBtn = Array.from(el.shadowRoot!.querySelectorAll('sl-button')).find((b) =>
      b.textContent?.includes('Validate Archive')
    )!;
    validateBtn.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('.preview-box')).not.toBeNull();
    });

    const previewText = el.shadowRoot!.querySelector('.preview-box')!.textContent!;
    expect(previewText).toContain('briefing-kit@1.2.0');
    expect(previewText).toContain('Hub-wide shared catalog');
    expect(previewText).toContain('all Hub catalog readers');

    // Acknowledge and install
    const ack = el.shadowRoot!.querySelector<HTMLInputElement>('input[type="checkbox"]')!;
    ack.checked = true;
    ack.dispatchEvent(new Event('change'));
    await el.updateComplete;

    const installBtn = Array.from(el.shadowRoot!.querySelectorAll('sl-button')).find((b) =>
      b.textContent?.includes('Confirm & Install')
    )!;
    installBtn.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('Installed briefing-kit@1.2.0');
    });

    // Export link points to unchanged API endpoint + archive filename
    const exportBtn = Array.from(el.shadowRoot!.querySelectorAll('sl-button')).find((b) =>
      b.textContent?.includes('Export')
    );
    expect(exportBtn?.getAttribute('href')).toBe(
      '/api/v1/admin/artifact-build-packs/briefing-kit/1.2.0/export'
    );
    expect(exportBtn?.getAttribute('download')).toBe('briefing-kit-1.2.0.scion-build-pack.tgz');

    // Retire
    const retireBtn = Array.from(el.shadowRoot!.querySelectorAll('sl-button')).find(
      (b) => b.textContent?.trim() === 'Retire'
    )!;
    retireBtn.click();
    await el.updateComplete;
    const confirmRetireBtn = Array.from(el.shadowRoot!.querySelectorAll('sl-button')).find((b) =>
      b.textContent?.includes('Confirm Retire')
    )!;
    confirmRetireBtn.click();
    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledWith(
        '/api/v1/admin/artifact-build-packs/briefing-kit/1.2.0/retire',
        expect.objectContaining({ method: 'POST' })
      );
      expect(el.shadowRoot?.textContent).toContain('Retired');
    });

    el.remove();
  });

  it('hides the catalog and upload controls when the server returns 403', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      jsonResponse({ error: { message: 'Forbidden: project membership required' } }, 403)
    );

    const el = document.createElement(
      'scion-artifact-build-pack-catalog'
    ) as ScionArtifactBuildPackCatalog;
    el.scope = 'project';
    el.projectId = 'proj-999';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain('Forbidden: project membership required');
    });
    expect(el.shadowRoot?.querySelector('input[type="file"]')).toBeNull();
    expect(el.shadowRoot?.querySelector('table')).toBeNull();
    expect(el.shadowRoot?.querySelector('.audience-banner')).toBeNull();

    el.remove();
  });
});
