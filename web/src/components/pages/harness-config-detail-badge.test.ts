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

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { applyBranding, getCustomHarnessIconUrl } from '../../client/branding.js';

vi.mock('../../utils/toast.js', () => ({
  showToast: vi.fn(),
}));

const mockApiFetch = vi.fn();
vi.mock('../../client/api.js', () => ({
  apiFetch: (...args: unknown[]) => mockApiFetch(...args),
  extractApiError: (_res: Response, fallback: string) => Promise.resolve(fallback),
}));

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('scion-page-harness-config-detail badge logo section', () => {
  beforeEach(async () => {
    await import('./harness-config-detail.js');
    mockApiFetch.mockReset();
    applyBranding(null);
  });

  afterEach(() => {
    document.body.querySelectorAll('scion-page-harness-config-detail').forEach((n) => n.remove());
    applyBranding(null);
  });

  it('shows Badge Logo card for global config + Hub admin, supports upload override and reset to package default', async () => {
    let hasOverride = false;
    const pkgUrl = '/brand/harness/custom-h?v=11111111';
    const overrideUrl = '/brand/harness/custom-h?v=22222222';
    const fakeDataUrl = 'data:image/png;base64,iVBORw0KGgo=';

    mockApiFetch.mockImplementation((url: string, init?: RequestInit) => {
      const method = (init?.method || 'GET').toUpperCase();
      if (url === '/api/v1/harness-configs/hc-1') {
        return Promise.resolve(
          jsonResponse({
            id: 'hc-1',
            name: 'custom-h',
            slug: 'custom-h',
            harness: 'custom-h',
            scope: 'global',
            status: 'active',
            badgeLogoPath: 'logo.svg',
            files: [],
          })
        );
      }
      if (url === '/api/v1/harness-configs/hc-1/files') {
        return Promise.resolve(jsonResponse({ files: [] }));
      }
      if (url === '/api/v1/admin/branding/harness-icons/custom-h' && method === 'GET') {
        return Promise.resolve(
          jsonResponse({
            key: 'custom-h',
            effectiveSource: hasOverride ? 'override' : 'package',
            effectiveUrl: hasOverride ? overrideUrl : pkgUrl,
            override: hasOverride
              ? { dataUrl: fakeDataUrl, mediaType: 'image/png', bytes: 12, url: overrideUrl }
              : undefined,
            packageDefault: {
              url: pkgUrl,
              configId: 'hc-1',
              configName: 'custom-h',
              configSlug: 'custom-h',
              logoPath: 'logo.svg',
            },
            budget: { usedBytes: 128, maxBytes: 524288, usedCount: 1, maxCount: 64 },
          })
        );
      }
      if (url === '/api/v1/admin/branding/normalize-asset' && method === 'POST') {
        return Promise.resolve(
          jsonResponse({ dataUrl: fakeDataUrl, mediaType: 'image/png', bytes: 12 })
        );
      }
      if (url === '/api/v1/admin/branding/harness-icons/custom-h' && method === 'PUT') {
        hasOverride = true;
        return Promise.resolve(
          jsonResponse({
            key: 'custom-h',
            effectiveSource: 'override',
            effectiveUrl: overrideUrl,
            override: { dataUrl: fakeDataUrl, mediaType: 'image/png', bytes: 12, url: overrideUrl },
            packageDefault: {
              url: pkgUrl,
              configId: 'hc-1',
              configName: 'custom-h',
              configSlug: 'custom-h',
              logoPath: 'logo.svg',
            },
            budget: { usedBytes: 128, maxBytes: 524288, usedCount: 1, maxCount: 64 },
          })
        );
      }
      if (url === '/api/v1/admin/branding/harness-icons/custom-h' && method === 'DELETE') {
        hasOverride = false;
        return Promise.resolve(
          jsonResponse({
            key: 'custom-h',
            effectiveSource: 'package',
            effectiveUrl: pkgUrl,
            packageDefault: {
              url: pkgUrl,
              configId: 'hc-1',
              configName: 'custom-h',
              configSlug: 'custom-h',
              logoPath: 'logo.svg',
            },
            budget: { usedBytes: 128, maxBytes: 524288, usedCount: 1, maxCount: 64 },
          })
        );
      }
      if (url === '/api/v1/admin/branding/harness-icons' && method === 'GET') {
        return Promise.resolve(
          jsonResponse({
            overrides: hasOverride
              ? {
                  'custom-h': {
                    dataUrl: fakeDataUrl,
                    mediaType: 'image/png',
                    bytes: 12,
                    url: overrideUrl,
                  },
                }
              : {},
            packageDefaults: {
              'custom-h': {
                url: pkgUrl,
                configId: 'hc-1',
                configName: 'custom-h',
                configSlug: 'custom-h',
                logoPath: 'logo.svg',
              },
            },
            budget: { usedBytes: 128, maxBytes: 524288, usedCount: 1, maxCount: 64 },
          })
        );
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = document.createElement('scion-page-harness-config-detail') as HTMLElement & {
      harnessConfigId: string;
      updateComplete: Promise<boolean>;
    };
    el.harnessConfigId = 'hc-1';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      const section = el.shadowRoot?.querySelector('[data-badge-logo-section]');
      expect(section).not.toBeNull();
    });

    const preview = el.shadowRoot?.querySelector<HTMLImageElement>('[data-badge-logo-preview]');
    expect(preview?.getAttribute('src')).toBe(pkgUrl);
    expect(preview?.getAttribute('referrerpolicy')).toBe('no-referrer');
    expect(el.shadowRoot?.querySelector('[data-badge-logo-source]')?.textContent).toContain(
      'Package default (logo.svg)'
    );

    // Upload override via file input.
    const fileInput = el.shadowRoot?.querySelector<HTMLInputElement>(
      'input[data-badge-logo-file-input]'
    );
    expect(fileInput).not.toBeNull();
    const file = new File([new Uint8Array([1, 2, 3, 4])], 'override.png', { type: 'image/png' });
    Object.defineProperty(fileInput!, 'files', { value: [file], configurable: true });
    fileInput!.dispatchEvent(new Event('change'));

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-badge-logo-source]')?.textContent).toContain(
        'Admin override'
      );
      expect(getCustomHarnessIconUrl('custom-h')).toBe(overrideUrl);
    });

    const removeBtn = el.shadowRoot?.querySelector<HTMLElement>('[data-badge-logo-remove-btn]');
    expect(removeBtn?.textContent?.trim()).toBe('Reset to package default');
    removeBtn!.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-badge-logo-source]')?.textContent).toContain(
        'Package default (logo.svg)'
      );
      expect(getCustomHarnessIconUrl('custom-h')).toBe(pkgUrl);
    });
  });

  it('hides Badge Logo card when non-admin gets 403', async () => {
    mockApiFetch.mockImplementation((url: string) => {
      if (url === '/api/v1/harness-configs/hc-2') {
        return Promise.resolve(
          jsonResponse({
            id: 'hc-2',
            name: 'custom-h',
            slug: 'custom-h',
            harness: 'custom-h',
            scope: 'global',
            status: 'active',
            files: [],
          })
        );
      }
      if (url === '/api/v1/harness-configs/hc-2/files') {
        return Promise.resolve(jsonResponse({ files: [] }));
      }
      if (url === '/api/v1/admin/branding/harness-icons/custom-h') {
        return Promise.resolve(jsonResponse({ error: { message: 'forbidden' } }, 403));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = document.createElement('scion-page-harness-config-detail') as HTMLElement & {
      harnessConfigId: string;
    };
    el.harnessConfigId = 'hc-2';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('scion-detail-header')).not.toBeNull();
    });
    expect(el.shadowRoot?.querySelector('[data-badge-logo-section]')).toBeNull();
  });

  it('never renders Badge Logo card or fetches admin branding for project-scoped config', async () => {
    mockApiFetch.mockImplementation((url: string) => {
      if (url === '/api/v1/harness-configs/hc-proj') {
        return Promise.resolve(
          jsonResponse({
            id: 'hc-proj',
            name: 'proj-h',
            slug: 'proj-h',
            harness: 'proj-h',
            scope: 'project',
            scopeId: 'proj-1',
            status: 'active',
            files: [],
          })
        );
      }
      if (url === '/api/v1/harness-configs/hc-proj/files') {
        return Promise.resolve(jsonResponse({ files: [] }));
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = document.createElement('scion-page-harness-config-detail') as HTMLElement & {
      harnessConfigId: string;
      projectId: string;
    };
    el.projectId = 'proj-1';
    el.harnessConfigId = 'hc-proj';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('scion-detail-header')).not.toBeNull();
    });
    expect(el.shadowRoot?.querySelector('[data-badge-logo-section]')).toBeNull();
    const calledAdminBranding = mockApiFetch.mock.calls.some(([u]) =>
      String(u).includes('/api/v1/admin/branding/harness-icons')
    );
    expect(calledAdminBranding).toBe(false);
  });
});
