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
import { applyBranding } from '../../client/branding.js';

vi.mock('../../client/admin-status.js', () => ({
  loadAdminStatus: vi.fn().mockResolvedValue({ isAdmin: true, mode: 'admin' }),
}));

vi.mock('../../client/server-feature-flags.js', () => ({
  invalidatePublicSettings: vi.fn(),
  getPublicSettings: vi.fn().mockResolvedValue(null),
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

describe('scion-page-admin-branding package-supplied harness defaults', () => {
  beforeEach(async () => {
    await import('./admin-branding.js');
    mockApiFetch.mockReset();
    applyBranding(null);
  });

  afterEach(() => {
    document.body.querySelectorAll('scion-page-admin-branding').forEach((n) => n.remove());
    applyBranding(null);
  });

  it('shows Overrides package default / Reset to package default and renders Package-supplied defaults subsection', async () => {
    const svgDataUrl =
      'data:image/svg+xml;base64,PHN2ZyB4bWxucz0iaHR0cDovL3d3dy53My5vcmcvMjAwMC9zdmciPjwvc3ZnPg==';
    mockApiFetch.mockImplementation((url: string) => {
      if (url === '/api/v1/admin/server-config/schema') {
        return Promise.resolve(jsonResponse({ sections: {} }));
      }
      if (url === '/api/v1/admin/server-config') {
        return Promise.resolve(
          jsonResponse({
            settings_tier: 'db',
            server: {
              hub: {
                branding: {
                  harness_icons: {
                    'shadowed-h': svgDataUrl,
                  },
                },
              },
            },
            section_metadata: {
              branding: { source: 'db', origin: 'managed', revision: 1 },
            },
            env_overrides: [],
            env_values: {},
          })
        );
      }
      if (url === '/api/v1/admin/avatar-packs') {
        return Promise.resolve(jsonResponse({ packs: [] }));
      }
      if (url === '/api/v1/admin/branding/harness-icons') {
        return Promise.resolve(
          jsonResponse({
            overrides: {
              'shadowed-h': {
                dataUrl: svgDataUrl,
                mediaType: 'image/svg+xml',
                bytes: 46,
                url: '/brand/harness/shadowed-h?v=aaaa1111',
              },
            },
            packageDefaults: {
              'shadowed-h': {
                url: '/brand/harness/shadowed-h?v=bbbb2222',
                configId: 'cfg-shadowed',
                configName: 'shadowed-h',
                configSlug: 'shadowed-h',
                logoPath: 'logo.svg',
              },
              'pkg-only-h': {
                url: '/brand/harness/pkg-only-h?v=cccc3333',
                configId: 'cfg-pkg-only',
                configName: 'pkg-only-h',
                configSlug: 'pkg-only-h',
                logoPath: 'logo.png',
              },
            },
            budget: { usedBytes: 92, maxBytes: 524288, usedCount: 2, maxCount: 64 },
          })
        );
      }
      return Promise.resolve(jsonResponse({}, 404));
    });

    const el = document.createElement('scion-page-admin-branding');
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-overrides-package-default="shadowed-h"]')
      ).not.toBeNull();
      expect(
        el.shadowRoot?.querySelector('[data-package-harness-default-row="pkg-only-h"]')
      ).not.toBeNull();
    });

    // Package-supplied defaults live under Custom Images inside the Agent Badges card.
    const customImages = el.shadowRoot?.querySelector(
      '[data-agent-badges-section] [data-custom-harness-icons-section]'
    );
    expect(customImages).not.toBeNull();
    const pkgDefaultsSection = customImages?.querySelector(
      '[data-package-harness-defaults-section]'
    );
    expect(pkgDefaultsSection).not.toBeNull();
    expect(pkgDefaultsSection?.querySelector('h4')?.textContent?.trim()).toBe(
      'Package-supplied defaults'
    );

    // Shadowed key button is labelled "Reset to package default".
    const resetBtn = el.shadowRoot?.querySelector('[data-delete-harness-icon="shadowed-h"]');
    expect(resetBtn?.textContent?.trim()).toBe('Reset to package default');

    // Non-overridden package default renders <img referrerpolicy="no-referrer"> and Override button.
    const pkgRow = el.shadowRoot?.querySelector('[data-package-harness-default-row="pkg-only-h"]');
    const pkgImg = pkgRow?.querySelector<HTMLImageElement>('img.harness-icon-preview');
    expect(pkgImg?.getAttribute('src')).toBe('/brand/harness/pkg-only-h?v=cccc3333');
    expect(pkgImg?.getAttribute('referrerpolicy')).toBe('no-referrer');
    expect(pkgRow?.querySelector('a')?.getAttribute('href')).toBe(
      '/settings/harness-configs/cfg-pkg-only'
    );

    // Clicking "Override" opens the Add dialog pre-selected to pkg-only-h.
    const overrideBtn = pkgRow?.querySelector<HTMLElement>(
      '[data-override-package-default="pkg-only-h"]'
    );
    expect(overrideBtn).not.toBeNull();
    overrideBtn!.click();

    await vi.waitFor(() => {
      const dialog = el.shadowRoot?.querySelector('[data-harness-icon-dialog]');
      expect(dialog?.hasAttribute('open')).toBe(true);
    });
  });
});
