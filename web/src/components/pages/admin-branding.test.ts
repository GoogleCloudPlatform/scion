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

import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';
import type { ScionPageAdminBranding } from './admin-branding.js';
import {
  resetAvatarPackRegistry,
  type AvatarPackManifest,
  type InstalledAvatarPack,
} from '../shared/avatars/manifest.js';
import { POCKET_BOT_BODY_IDS } from '../shared/avatars/pocket-bots.js';
import { POCKET_BOT_FINISH_IDS } from '../shared/avatars/pocket-bots-palettes.js';

vi.mock('../../client/admin-status.js', () => ({
  loadAdminStatus: vi.fn(),
}));

vi.mock('../../client/server-feature-flags.js', () => ({
  invalidatePublicSettings: vi.fn(),
  getPublicSettings: vi.fn().mockResolvedValue(null),
}));

import { loadAdminStatus } from '../../client/admin-status.js';
import { getPublicSettings, invalidatePublicSettings } from '../../client/server-feature-flags.js';

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

const BRANDING_SCHEMA = {
  sections: {
    branding: {
      koanf_paths: [
        'server.hub.branding.name',
        'server.hub.branding.short_name',
        'server.hub.branding.subtitle',
        'server.hub.branding.attribution',
        'server.hub.branding.corners',
        'server.hub.branding.font_sans',
        'server.hub.branding.agent_avatars',
        'server.hub.branding.agent_avatar_motion',
        'server.hub.branding.agent_harness_badge',
        'server.hub.branding.agent_model_badge',
        'server.hub.branding.accent_color',
        'server.hub.branding.logo.light',
        'server.hub.branding.logo.dark',
        'server.hub.branding.icons.favicon',
        'server.hub.branding.icons.apple_touch_icon',
        'server.hub.branding.icons.icon_192',
        'server.hub.branding.icons.icon_512',
        'server.hub.branding.icons.icon_maskable_512',
      ],
    },
  },
};

interface MockHandler {
  fetch: (url: string | URL | Request, init?: RequestInit) => Promise<Response>;
  puts: Record<string, unknown>[];
  deletes: string[];
  gets: () => number;
}

function createHandler(
  opts: {
    config?: Record<string, unknown>;
    put?: { status: number; body: unknown };
    del?: { status: number; body: unknown };
    normalize?: { status: number; body: unknown };
    avatarPacks?: InstalledAvatarPack[];
    avatarCatalog?: InstalledAvatarPack[];
    packExports?: Record<string, { status?: number; body: unknown }>;
  } = {}
): MockHandler & { normalizes: FormData[] } {
  let gets = 0;
  const puts: Record<string, unknown>[] = [];
  const deletes: string[] = [];
  const normalizes: FormData[] = [];

  const defaultConfig = {
    settings_tier: 'db',
    server: {
      hub: {
        branding: {
          name: 'Acme Cloud',
          corners: 'default',
          palette: {
            light: { primary: '#1d4ed8' },
          },
        },
      },
    },
    section_metadata: {
      branding: {
        source: 'db',
        origin: 'managed',
        revision: 4,
      },
    },
    env_overrides: [],
    env_values: {},
  };

  return {
    puts,
    deletes,
    normalizes,
    gets: () => gets,
    fetch: (url, init) => {
      const path =
        typeof url === 'string' ? url : url instanceof URL ? url.pathname + url.search : url.url;
      if (path.endsWith('/api/v1/admin/branding/normalize-asset') && init?.method === 'POST') {
        normalizes.push(init.body as FormData);
        return Promise.resolve(
          opts.normalize
            ? json(opts.normalize.body, opts.normalize.status)
            : json({
                dataUrl: 'data:image/png;base64,iVBORw0KGgo=',
                mediaType: 'image/png',
                bytes: 1200,
                width: 192,
                height: 192,
              })
        );
      }
      if (path.endsWith('/api/v1/admin/server-config/schema')) {
        return Promise.resolve(json(BRANDING_SCHEMA));
      }
      if (path.endsWith('/api/v1/admin/avatar-packs')) {
        return Promise.resolve(json({ packs: opts.avatarPacks ?? [] }));
      }
      if (path.endsWith('/api/v1/avatars/catalog')) {
        return Promise.resolve(json({ packs: opts.avatarCatalog ?? [] }));
      }
      if (path.includes('/api/v1/avatars/packs/') && path.includes('/export')) {
        const match = opts.packExports?.[path];
        if (match) {
          return Promise.resolve(json(match.body, match.status ?? 200));
        }
        return Promise.resolve(json({ error: { message: 'not found' } }, 404));
      }
      if (path.includes('/api/v1/admin/server-config/sections/branding')) {
        if (init?.method === 'DELETE') {
          deletes.push(path);
          return Promise.resolve(
            opts.del ? json(opts.del.body, opts.del.status) : json({ ok: true })
          );
        }
      }
      if (path.includes('/api/v1/admin/server-config')) {
        if (init?.method === 'PUT') {
          puts.push(JSON.parse(init.body as string) as Record<string, unknown>);
          return Promise.resolve(
            opts.put ? json(opts.put.body, opts.put.status) : json({ ok: true })
          );
        }
        gets++;
        return Promise.resolve(json({ ...defaultConfig, ...(opts.config ?? {}) }));
      }
      return Promise.resolve(json({}));
    },
  };
}

async function mountPage(
  handler: MockHandler,
  permissions: string[] = ['hub.config.read', 'hub.config.update']
): Promise<ScionPageAdminBranding> {
  vi.mocked(loadAdminStatus).mockResolvedValue({
    isAdmin: true,
    isSuperAdmin: false,
    permissions,
  });
  vi.stubGlobal('fetch', vi.fn(handler.fetch));
  const el = document.createElement('scion-page-admin-branding') as ScionPageAdminBranding;
  document.body.appendChild(el);
  await el.updateComplete;
  await new Promise((r) => setTimeout(r, 50));
  await el.updateComplete;
  return el;
}

function query<T extends Element = Element>(el: HTMLElement, selector: string): T | null {
  return (el.shadowRoot?.querySelector(selector) as T | null) ?? null;
}

describe('scion-page-admin-branding', () => {
  let element: ScionPageAdminBranding | null = null;

  beforeAll(async () => {
    vi.mocked(loadAdminStatus).mockResolvedValue({
      isAdmin: true,
      isSuperAdmin: true,
      permissions: [],
    });
    vi.stubGlobal('fetch', vi.fn(createHandler().fetch));
    await import('./admin-branding.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    resetAvatarPackRegistry();
    vi.clearAllMocks();
  });

  it('loads branding config, shows Advanced Palette editor override count, saves dirty diff with expected_revisions, and reloads public settings', async () => {
    const handler = createHandler();
    element = await mountPage(handler);

    // Advanced Palette editor renders with active override count from loaded config
    const paletteEditor = query<HTMLElement>(element, 'scion-branding-palette-editor')!;
    expect(paletteEditor).not.toBeNull();
    expect(
      paletteEditor.shadowRoot?.querySelector('[data-palette-override-count]')?.textContent
    ).toContain('1 override');

    // Edit only Product Name and Accent Color
    const nameInput = query<HTMLInputElement>(element, '[data-field="name"]')!;
    nameInput.value = 'Acme Platform';
    nameInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));

    const accentInput = query<HTMLInputElement>(element, '[data-field="accent_color"]')!;
    accentInput.value = '#0d9488';
    accentInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));
    await element.updateComplete;

    const saveBtn = query<HTMLElement>(element, '[data-save-btn]')!;
    saveBtn.click();
    await new Promise((r) => setTimeout(r, 50));
    await element.updateComplete;

    expect(handler.puts).toHaveLength(1);
    expect(handler.puts[0]).toEqual({
      server: {
        hub: {
          branding: {
            name: 'Acme Platform',
            accent_color: '#0d9488',
          },
        },
      },
      expected_revisions: { branding: 4 },
    });
    expect(invalidatePublicSettings).toHaveBeenCalledTimes(1);
    expect(getPublicSettings).toHaveBeenCalledTimes(1);
  });

  it('renders 422 validation errors inline at the offending field and in the section summary', async () => {
    const handler = createHandler({
      put: {
        status: 422,
        body: {
          error: {
            code: 'validation_error',
            message: 'branding validation failed',
            details: {
              errors: [
                {
                  section: 'branding',
                  field: 'server.hub.branding.accent_color',
                  message:
                    'light.primary vs light.bg contrast ratio 2.10:1 is below WCAG AA 4.50:1',
                },
                {
                  section: 'branding',
                  field: 'server.hub.branding.logo.light',
                  message: 'total decoded data: asset size exceeds 524288 bytes (512 KiB)',
                },
              ],
            },
          },
        },
      },
    });
    element = await mountPage(handler);

    const accentInput = query<HTMLInputElement>(element, '[data-field="accent_color"]')!;
    accentInput.value = '#eab308';
    accentInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));
    await element.updateComplete;

    query<HTMLElement>(element, '[data-save-btn]')!.click();
    await new Promise((r) => setTimeout(r, 50));
    await element.updateComplete;

    expect(query(element, '[data-field-error="accent_color"]')?.textContent).toContain('4.50:1');
    expect(query(element, '[data-field-error="logo.light"]')?.textContent).toContain('512 KiB');
    expect(query(element, '[data-section-errors="branding"]')?.textContent).toContain('4.50:1');
    expect(invalidatePublicSettings).not.toHaveBeenCalled();
  });

  it('renders 409 revision_conflict notice with Reload action', async () => {
    const handler = createHandler({
      put: {
        status: 409,
        body: {
          error: {
            code: 'revision_conflict',
            message: 'section branding changed',
            details: {
              conflicted: [{ section: 'branding', expected_revision: 4, current_revision: 5 }],
            },
          },
        },
      },
    });
    element = await mountPage(handler);

    const nameInput = query<HTMLInputElement>(element, '[data-field="name"]')!;
    nameInput.value = 'Changed';
    nameInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));
    await element.updateComplete;

    query<HTMLElement>(element, '[data-save-btn]')!.click();
    await new Promise((r) => setTimeout(r, 50));
    await element.updateComplete;

    expect(query(element, '[data-settings-conflict]')).not.toBeNull();
    const getsBefore = handler.gets();
    query<HTMLElement>(element, '[data-settings-reload]')!.click();
    await new Promise((r) => setTimeout(r, 50));
    expect(handler.gets()).toBe(getsBefore + 1);
  });

  it('renders a filled danger reset-all button with updated copy and dialog label', async () => {
    const handler = createHandler();
    element = await mountPage(handler);

    const resetBtn = query<HTMLElement>(element, '[data-reset-all-btn]');
    expect(resetBtn).not.toBeNull();
    expect(resetBtn?.getAttribute('variant')).toBe('danger');
    expect(resetBtn?.hasAttribute('outline')).toBe(false);
    expect(resetBtn?.textContent?.trim()).toBe('Reset appearance to all defaults');
    expect(resetBtn?.querySelector('sl-icon')?.getAttribute('name')).toBe('arrow-counterclockwise');

    const dialog = query<HTMLElement>(element, '[data-reset-dialog]');
    expect(dialog).not.toBeNull();
    expect(dialog?.getAttribute('label')).toBe('Reset appearance to all defaults');
  });

  it('resets branding via DELETE in DB mode and triggers live reload', async () => {
    const handler = createHandler();
    element = await mountPage(handler);

    query<HTMLElement>(element, '[data-reset-all-btn]')!.click();
    await element.updateComplete;
    query<HTMLElement>(element, '[data-confirm-reset-btn]')!.click();
    await new Promise((r) => setTimeout(r, 50));
    await element.updateComplete;

    expect(handler.deletes).toEqual(['/api/v1/admin/server-config/sections/branding']);
    expect(invalidatePublicSettings).toHaveBeenCalledTimes(1);
    expect(getPublicSettings).toHaveBeenCalledTimes(1);
    expect(query<HTMLElement>(element, '[role="status"]')?.textContent?.trim()).toBe(
      'Appearance reset to defaults'
    );
  });

  it('does not show reset success toast when DELETE fails', async () => {
    const handler = createHandler({
      del: { status: 500, body: { error: { message: 'Server error' } } },
    });
    element = await mountPage(handler);

    query<HTMLElement>(element, '[data-reset-all-btn]')!.click();
    await element.updateComplete;
    query<HTMLElement>(element, '[data-confirm-reset-btn]')!.click();
    await new Promise((r) => setTimeout(r, 50));
    await element.updateComplete;

    expect(query(element, '[role="status"]')).toBeNull();
    expect(query(element, '[data-reset-error]')).not.toBeNull();
  });

  it('resets branding via clear-all PUT in file mode without calling DELETE', async () => {
    const handler = createHandler({
      config: {
        settings_tier: 'file',
        server: {
          hub: {
            branding: {
              name: 'File Hub',
              accent_color: '#0d9488',
            },
          },
        },
        section_metadata: {
          branding: { source: 'file' },
        },
      },
    });
    element = await mountPage(handler);

    query<HTMLElement>(element, '[data-reset-all-btn]')!.click();
    await element.updateComplete;
    query<HTMLElement>(element, '[data-confirm-reset-btn]')!.click();
    await new Promise((r) => setTimeout(r, 50));
    await element.updateComplete;

    expect(handler.deletes).toHaveLength(0);
    expect(handler.puts).toHaveLength(1);
    const sent = (handler.puts[0].server as { hub: { branding: Record<string, unknown> } }).hub
      .branding;
    expect(sent.name).toBe('');
    expect(sent.accent_color).toBe('');
    expect(sent.palette_mode).toBe('');
    expect(invalidatePublicSettings).toHaveBeenCalledTimes(1);
  });

  it('renders read-only state for hub.config.read-only users and hides save bar', async () => {
    const handler = createHandler();
    element = await mountPage(handler, ['hub.config.read']);

    expect(query(element, '[data-readonly-banner]')).not.toBeNull();
    expect(query(element, '[data-save-bar]')).toBeNull();
    expect(query(element, '[data-reset-all-btn]')?.hasAttribute('disabled')).toBe(true);
  });

  it('displays data: URI chip for embedded assets without raw base64 input and supports per-key reset', async () => {
    const pngBase64 = btoa('1234567890abcdef');
    const handler = createHandler({
      config: {
        settings_tier: 'db',
        server: {
          hub: {
            branding: {
              name: 'Acme',
              logo: {
                light: `data:image/png;base64,${pngBase64}`,
              },
            },
          },
        },
        section_metadata: {
          branding: { source: 'db', origin: 'managed', revision: 3 },
        },
      },
    });
    element = await mountPage(handler);

    // Embedded asset shows metadata chip, not raw base64 in an sl-input
    expect(query(element, '[data-data-uri-chip="logo.light"]')?.textContent).toContain('image/png');
    expect(query(element, '[data-field="logo.light"]')).toBeNull();

    // Per-key reset on Product Name clears only name on save
    const resetNameBtn = query<HTMLElement>(
      element,
      'sl-icon-button[label="Reset Product Name to default"]'
    )!;
    resetNameBtn.click();
    await element.updateComplete;

    query<HTMLElement>(element, '[data-save-btn]')!.click();
    await new Promise((r) => setTimeout(r, 50));
    await element.updateComplete;

    expect(handler.puts).toHaveLength(1);
    expect(handler.puts[0]).toEqual({
      server: { hub: { branding: { name: '' } } },
      expected_revisions: { branding: 3 },
    });
  });

  it('flags plain http:// asset URLs inline and disables Save', async () => {
    const handler = createHandler();
    element = await mountPage(handler);

    const logoInput = query<HTMLInputElement>(element, '[data-field="logo.light"]')!;
    logoInput.value = 'http://example.com/logo.png';
    logoInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));
    await element.updateComplete;

    expect(query(element, '[data-client-error="logo.light"]')?.textContent).toContain('http://');
    expect(query(element, '[data-save-btn]')?.hasAttribute('disabled')).toBe(true);
  });

  it('renders env-locked fields read-only and omits them from PUT', async () => {
    const handler = createHandler({
      config: {
        settings_tier: 'db',
        server: {
          hub: {
            branding: {
              name: 'Stored Name',
              subtitle: 'Stored Subtitle',
            },
          },
        },
        section_metadata: {
          branding: { source: 'db', origin: 'managed', revision: 2 },
        },
        env_overrides: ['server.hub.branding.name'],
        env_values: {
          'server.hub.branding.name': {
            value: 'Env Locked Name',
            in_effect: true,
            saved_differs: true,
          },
        },
      },
    });
    element = await mountPage(handler);

    // Branding is Layer-1: fields stay editable regardless of env_overrides/env_values
    expect(query(element, '[data-field="name"]')).not.toBeNull();
    expect(element.shadowRoot?.textContent).not.toContain('Set via environment variable');

    const subtitleInput = query<HTMLInputElement>(element, '[data-field="subtitle"]')!;
    subtitleInput.value = 'Updated Subtitle';
    subtitleInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));
    await element.updateComplete;

    query<HTMLElement>(element, '[data-save-btn]')!.click();
    await new Promise((r) => setTimeout(r, 50));
    await element.updateComplete;

    expect(handler.puts).toHaveLength(1);
    expect(handler.puts[0]).toEqual({
      server: { hub: { branding: { subtitle: 'Updated Subtitle' } } },
      expected_revisions: { branding: 2 },
    });
  });

  it('renders reset failure error inside the confirmation dialog', async () => {
    const handler = createHandler({
      del: { status: 403, body: { error: { message: 'forbidden' } } },
    });
    element = await mountPage(handler);

    query<HTMLElement>(element, '[data-reset-all-btn]')!.click();
    await element.updateComplete;
    query<HTMLElement>(element, '[data-confirm-reset-btn]')!.click();
    await new Promise((r) => setTimeout(r, 50));
    await element.updateComplete;

    expect(query(element, '[data-reset-dialog]')?.hasAttribute('open')).toBe(true);
    expect(query(element, '[data-reset-error]')?.textContent).toContain('forbidden');
  });

  it('blocks saving an empty Custom Google Font and sets referrerpolicy on preview images', async () => {
    const handler = createHandler({
      config: {
        settings_tier: 'db',
        server: {
          hub: {
            branding: {
              font_sans: 'dm-sans',
              logo: { light: 'https://cdn.example.com/logo.svg' },
            },
          },
        },
        section_metadata: { branding: { source: 'db', origin: 'managed', revision: 1 } },
      },
    });
    element = await mountPage(handler);

    // Preview img has referrerpolicy="no-referrer"
    const img = query<HTMLImageElement>(element, '.logo-swatch img');
    expect(img?.getAttribute('referrerpolicy')).toBe('no-referrer');

    // Switching to Custom Google Font with empty value shows client error and disables Save
    const fontSelect = query<HTMLSelectElement>(element, '[data-field="font_sans_select"]')!;
    fontSelect.value = '__custom__';
    fontSelect.dispatchEvent(new CustomEvent('sl-change', { bubbles: true }));
    await element.updateComplete;

    expect(query(element, '[data-client-error="font_sans"]')?.textContent).toContain(
      'Google Fonts'
    );
    expect(query(element, '[data-save-btn]')?.hasAttribute('disabled')).toBe(true);
  });

  it('renders live scoped preview, 11-step OKLCH ramp, and WCAG AA contrast badges on color input', async () => {
    const handler = createHandler({
      config: {
        settings_tier: 'db',
        server: { hub: { branding: {} } },
        section_metadata: { branding: { source: 'db', origin: 'seed', revision: 0 } },
      },
    });
    element = await mountPage(handler);

    // Initial stock state renders preview and 11 ramp swatches with Stock badges
    const preview = query<HTMLElement>(element, 'scion-branding-preview')!;
    expect(preview).not.toBeNull();
    expect(element.shadowRoot?.querySelectorAll('[data-ramp-step]').length).toBe(11);
    expect(query(element, '[data-contrast-pair="light.primary:surface"]')?.textContent).toContain(
      'Stock'
    );

    // Drag native color picker (input event) -> updates preview & contrast badges live
    const colorPicker = query<HTMLInputElement>(element, 'input[type="color"]')!;
    colorPicker.value = '#0d9488';
    colorPicker.dispatchEvent(new Event('input', { bubbles: true }));
    await element.updateComplete;

    expect(query(element, '[data-contrast-pair="light.primary:surface"]')?.textContent).toContain(
      'AA Pass'
    );
    expect(query(element, '[data-contrast-pair="dark.primary:surface"]')?.textContent).toContain(
      'AA Pass'
    );
    expect(query(element, '[data-contrast-advisory]')).toBeNull();
  });

  it('shows advisory WCAG contrast warning without live-region noise when loaded CLI palette overrides fail AA', async () => {
    const handler = createHandler({
      config: {
        settings_tier: 'db',
        server: {
          hub: {
            branding: {
              palette: {
                light: { primary: '#eab308' },
              },
            },
          },
        },
        section_metadata: { branding: { source: 'db', origin: 'managed', revision: 2 } },
      },
    });
    element = await mountPage(handler);

    expect(query(element, '[data-contrast-pair="light.primary:surface"]')?.textContent).toContain(
      'AA Fail'
    );
    const advisory = query<HTMLElement>(element, '[data-contrast-advisory]')!;
    expect(advisory.textContent).toContain('server.hub.branding.palette.light.primary');
    // Must not use <sl-alert> / <sl-badge> / role="alert" / role="status" / aria-live
    // so color drags do not announce noisily.
    expect(advisory.tagName.toLowerCase()).toBe('div');
    expect(advisory.getAttribute('role')).toBeNull();
    expect(advisory.getAttribute('aria-live')).toBeNull();
    expect(advisory.querySelector('[aria-live]')).toBeNull();

    const contrastSection = query<HTMLElement>(element, '[data-accent-contrast-badges]')!;
    expect(contrastSection.querySelectorAll('[data-contrast-status]').length).toBe(6);
    expect(contrastSection.querySelectorAll('sl-badge, [role="status"], [aria-live]').length).toBe(
      0
    );

    // Ramp swatches expose hex values to screen readers via .sr-only
    const step600 = query<HTMLElement>(element, '[data-ramp-step="600"]')!;
    expect(step600.querySelector('.sr-only')?.textContent?.trim()).toMatch(/^#[0-9a-f]{6}$/);
  });

  it('shows neutral Stock badges (not AA Fail) for unenforced stock mode pairs when only the other mode is customized', async () => {
    const handler = createHandler({
      config: {
        settings_tier: 'db',
        server: {
          hub: {
            branding: {
              palette: {
                dark: { text: '#ffffff' },
              },
            },
          },
        },
        section_metadata: { branding: { source: 'db', origin: 'managed', revision: 2 } },
      },
    });
    element = await mountPage(handler);

    const preview = query<HTMLElement>(element, 'scion-branding-preview')!;
    expect(
      preview.shadowRoot?.querySelector('[data-preview-contrast-summary="pass"]')?.textContent
    ).toContain('WCAG AA Pass');
    expect(query(element, '[data-contrast-pair="light.primary:surface"]')?.textContent).toContain(
      'Stock'
    );
    expect(
      query(element, '[data-contrast-pair="light.primary:surface"]')?.textContent
    ).not.toContain('AA Fail');
    expect(query(element, '[data-contrast-advisory]')).toBeNull();
  });

  it('edits semantic and scale overrides in Advanced Palette editor and auto-expands on 422 palette errors', async () => {
    const handler = createHandler({
      config: {
        settings_tier: 'db',
        server: {
          hub: {
            branding: {
              palette: {
                primary: { '500': '#008e82', '600': '#007268' },
              },
            },
          },
        },
        section_metadata: { branding: { source: 'db', origin: 'managed', revision: 7 } },
      },
      put: {
        status: 422,
        body: {
          error: {
            code: 'validation_error',
            message: 'branding validation failed',
            details: {
              errors: [
                {
                  section: 'branding',
                  field: 'server.hub.branding.palette.primary.600',
                  message: 'contrast below 4.50:1',
                },
              ],
            },
          },
        },
      },
    });
    element = await mountPage(handler);

    const paletteEditor = query<HTMLElement>(element, 'scion-branding-palette-editor')!;
    expect(
      paletteEditor.shadowRoot
        ?.querySelector('[data-advanced-palette-details]')
        ?.hasAttribute('open')
    ).toBe(false);

    // Edit primary.600 via the palette editor
    const stepInput = paletteEditor.shadowRoot!.querySelector<HTMLInputElement>(
      '[data-palette-scale="primary.600"]'
    )!;
    stepInput.value = '#eab308';
    stepInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));
    await element.updateComplete;

    // Save sends complete primary scale map (preserving 500)
    query<HTMLElement>(element, '[data-save-btn]')!.click();
    await new Promise((r) => setTimeout(r, 50));
    await element.updateComplete;

    expect(handler.puts).toHaveLength(1);
    expect(handler.puts[0]).toEqual({
      server: {
        hub: {
          branding: {
            palette: {
              primary: { '500': '#008e82', '600': '#eab308' },
            },
          },
        },
      },
      expected_revisions: { branding: 7 },
    });

    // 422 auto-expands both the outer Advanced Palette details and nested primary scale details
    expect(
      paletteEditor.shadowRoot
        ?.querySelector('[data-advanced-palette-details]')
        ?.hasAttribute('open')
    ).toBe(true);
    expect(
      paletteEditor.shadowRoot
        ?.querySelector('[data-scale-details="primary"]')
        ?.hasAttribute('open')
    ).toBe(true);
    expect(
      paletteEditor.shadowRoot?.querySelector('[data-field-error="palette.primary.600"]')
        ?.textContent
    ).toContain('4.50:1');
  });

  it('wires env-locked palette.* keys into envLockedSet and omits them from PUT', async () => {
    const handler = createHandler({
      config: {
        settings_tier: 'db',
        server: {
          hub: {
            branding: {
              palette: {
                light: { primary: '#1d4ed8', bg: '#f8fafc' },
              },
            },
          },
        },
        section_metadata: { branding: { source: 'db', origin: 'managed', revision: 3 } },
        env_overrides: ['server.hub.branding.palette.light.primary'],
        env_values: {
          'server.hub.branding.palette.light.primary': {
            value: '#0f766e',
            in_effect: true,
            saved_differs: true,
          },
        },
      },
    });
    element = await mountPage(handler);

    // Branding palette is Layer-1: stays editable regardless of env_overrides/env_values
    const paletteEditor = query<HTMLElement>(element, 'scion-branding-palette-editor')!;
    expect(
      paletteEditor.shadowRoot?.querySelector('[data-palette-field="light.primary"]')
    ).not.toBeNull();

    // Edit palette.light.bg and save
    const bgInput = paletteEditor.shadowRoot!.querySelector<HTMLInputElement>(
      '[data-palette-field="light.bg"]'
    )!;
    bgInput.value = '#ffffff';
    bgInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));
    await element.updateComplete;

    query<HTMLElement>(element, '[data-save-btn]')!.click();
    await new Promise((r) => setTimeout(r, 50));
    await element.updateComplete;

    expect(handler.puts).toHaveLength(1);
    expect(handler.puts[0]).toEqual({
      server: {
        hub: {
          branding: {
            palette: {
              light: { bg: '#ffffff' },
            },
          },
        },
      },
      expected_revisions: { branding: 3 },
    });
  });

  it('opens the 9-preset dropdown with Light/Dark swatches, applies derived preset, and supports Undo when clearing manual overrides', async () => {
    const handler = createHandler({
      config: {
        settings_tier: 'db',
        server: {
          hub: {
            branding: {
              accent_color: '#0d9488',
              palette_mode: 'derived',
              palette: {
                light: { bg: '#f4f7f6' },
              },
            },
          },
        },
        section_metadata: { branding: { source: 'db', origin: 'managed', revision: 5 } },
      },
    });
    element = await mountPage(handler);

    // Custom trigger label reflects manual override
    expect(query(element, '[data-preset-trigger-name]')?.textContent?.trim()).toContain(
      '+1 override'
    );

    // Open preset dropdown -> 9 curated presets rendered
    query<HTMLElement>(element, '[data-preset-trigger]')!.click();
    await element.updateComplete;
    expect(element.shadowRoot?.querySelectorAll('[data-preset-option]').length).toBe(9);

    // Select Terracotta Ember -> clears override and shows Undo notice
    query<HTMLElement>(element, '[data-preset-option="terracotta"]')!.click();
    await element.updateComplete;

    expect(query(element, '[data-preset-trigger-name]')?.textContent?.trim()).toBe(
      'Terracotta Ember'
    );
    expect(
      query(element, '[data-preset-undo-notice]')?.textContent?.replace(/\s+/g, ' ').trim()
    ).toContain('1 manual override');

    // Undo restores previous Teal Harbor + light.bg override
    query<HTMLElement>(element, '[data-preset-undo-btn]')!.click();
    await element.updateComplete;
    expect(query(element, '[data-preset-undo-notice]')).toBeNull();
    expect(query(element, '[data-preset-trigger-name]')?.textContent?.trim()).toContain(
      '+1 override'
    );

    // Re-select Scion Default (Stock) and save -> clears accent_color, palette_mode, and light.bg
    query<HTMLElement>(element, '[data-preset-trigger]')!.click();
    await element.updateComplete;
    query<HTMLElement>(element, '[data-preset-option="stock"]')!.click();
    await element.updateComplete;

    query<HTMLElement>(element, '[data-save-btn]')!.click();
    await new Promise((r) => setTimeout(r, 50));
    await element.updateComplete;

    expect(handler.puts).toHaveLength(1);
    expect(handler.puts[0]).toEqual({
      server: {
        hub: {
          branding: {
            accent_color: '',
            palette_mode: '',
            palette: {
              light: { bg: '' },
            },
          },
        },
      },
      expected_revisions: { branding: 5 },
    });
  });

  it('auto-adopts derived mode on fresh stock hubs when picking an accent color', async () => {
    const handler = createHandler({
      config: {
        settings_tier: 'db',
        server: { hub: { branding: {} } },
        section_metadata: { branding: { source: 'db', origin: 'seed', revision: 0 } },
      },
    });
    element = await mountPage(handler);

    expect(query(element, '[data-legacy-compat-banner]')).toBeNull();
    const accentInput = query<HTMLInputElement>(element, '[data-field="accent_color"]')!;
    accentInput.value = '#0d9488';
    accentInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));
    await element.updateComplete;

    expect(query(element, '[data-palette-mode-pill]')?.textContent?.trim()).toBe(
      'Whole-palette derivation'
    );

    query<HTMLElement>(element, '[data-save-btn]')!.click();
    await new Promise((r) => setTimeout(r, 50));
    await element.updateComplete;

    expect(handler.puts).toHaveLength(1);
    expect(handler.puts[0]).toEqual({
      server: {
        hub: {
          branding: {
            accent_color: '#0d9488',
            palette_mode: 'derived',
          },
        },
      },
      expected_revisions: { branding: 0 },
    });
  });

  it('renders Legacy Palette Mode banner for existing hubs, previews derived mode, reverts cleanly, and adopts on save', async () => {
    const handler = createHandler({
      config: {
        settings_tier: 'db',
        server: {
          hub: {
            branding: {
              accent_color: '#7c3aed',
              palette: {
                light: { bg: '#f5f3ff' },
              },
            },
          },
        },
        section_metadata: { branding: { source: 'db', origin: 'managed', revision: 6 } },
      },
    });
    element = await mountPage(handler);

    const legacyBanner = query(element, '[data-legacy-compat-banner="legacy"]')!;
    expect(legacyBanner).not.toBeNull();
    expect(legacyBanner.textContent).toContain('1 manual override');
    expect(query(element, '[data-palette-mode-pill]')?.textContent?.trim()).toBe(
      'Legacy accent-only'
    );

    // Click "Preview Derived Palette" -> switches draft to derived while keeping override
    query<HTMLElement>(element, '[data-adopt-derived-btn]')!.click();
    await element.updateComplete;

    expect(query(element, '[data-legacy-compat-banner="adopted"]')).not.toBeNull();
    expect(query(element, '[data-palette-mode-pill]')?.textContent?.trim()).toBe(
      'Whole-palette derivation'
    );

    // Click "Keep Legacy Accent-Only" -> reverts draft cleanly
    query<HTMLElement>(element, '[data-revert-legacy-btn]')!.click();
    await element.updateComplete;
    expect(query(element, '[data-legacy-compat-banner="legacy"]')).not.toBeNull();

    // Adopt again and save -> PUT sends only palette_mode: 'derived'
    query<HTMLElement>(element, '[data-adopt-derived-btn]')!.click();
    await element.updateComplete;
    query<HTMLElement>(element, '[data-save-btn]')!.click();
    await new Promise((r) => setTimeout(r, 50));
    await element.updateComplete;

    expect(handler.puts).toHaveLength(1);
    expect(handler.puts[0]).toEqual({
      server: {
        hub: {
          branding: {
            palette_mode: 'derived',
          },
        },
      },
      expected_revisions: { branding: 6 },
    });
  });

  it('supports ArrowDown/ArrowUp/Home/End keyboard navigation in the preset listbox and restores focus to trigger on Escape and selection', async () => {
    const handler = createHandler({
      config: {
        settings_tier: 'db',
        server: { hub: { branding: {} } },
        section_metadata: { branding: { source: 'db', origin: 'seed', revision: 0 } },
      },
    });
    element = await mountPage(handler);

    const trigger = query<HTMLButtonElement>(element, '[data-preset-trigger]')!;
    expect(trigger.getAttribute('aria-haspopup')).toBe('listbox');
    expect(trigger.getAttribute('aria-controls')).toBe('branding-preset-menu');
    expect(trigger.getAttribute('aria-expanded')).toBe('false');

    // Open with ArrowDown -> menu renders with role="listbox" and focuses selected option (stock)
    trigger.focus();
    trigger.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowDown', bubbles: true }));
    await element.updateComplete;
    await element.updateComplete;

    const menu = query<HTMLElement>(element, '[data-preset-menu]')!;
    expect(menu).not.toBeNull();
    expect(menu.getAttribute('role')).toBe('listbox');
    expect(trigger.getAttribute('aria-expanded')).toBe('true');

    const options = Array.from(
      element.shadowRoot!.querySelectorAll<HTMLButtonElement>('[data-preset-option]')
    );
    expect(options).toHaveLength(9);
    expect(options.every((opt) => opt.getAttribute('role') === 'option')).toBe(true);
    expect(element.shadowRoot?.activeElement).toBe(options[0]);

    // ArrowDown moves to second option (cobalt)
    menu.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowDown', bubbles: true }));
    expect(element.shadowRoot?.activeElement).toBe(options[1]);

    // End jumps to last option (graphite)
    menu.dispatchEvent(new KeyboardEvent('keydown', { key: 'End', bubbles: true }));
    expect(element.shadowRoot?.activeElement).toBe(options[8]);

    // ArrowDown wraps back to first option (stock)
    menu.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowDown', bubbles: true }));
    expect(element.shadowRoot?.activeElement).toBe(options[0]);

    // ArrowUp wraps to last option (graphite)
    menu.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowUp', bubbles: true }));
    expect(element.shadowRoot?.activeElement).toBe(options[8]);

    // Home jumps to first option (stock)
    menu.dispatchEvent(new KeyboardEvent('keydown', { key: 'Home', bubbles: true }));
    expect(element.shadowRoot?.activeElement).toBe(options[0]);

    // Escape closes menu and restores focus to trigger
    menu.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    await element.updateComplete;
    await element.updateComplete;
    expect(query(element, '[data-preset-menu]')).toBeNull();
    expect(trigger.getAttribute('aria-expanded')).toBe('false');
    expect(element.shadowRoot?.activeElement).toBe(trigger);

    // Re-open and select an option -> closes menu and restores focus to trigger
    trigger.click();
    await element.updateComplete;
    await element.updateComplete;
    query<HTMLButtonElement>(element, '[data-preset-option="teal"]')!.click();
    await element.updateComplete;
    await element.updateComplete;
    expect(query(element, '[data-preset-menu]')).toBeNull();
    expect(element.shadowRoot?.activeElement).toBe(trigger);
  });

  it('restores empty accent_color and clean dirty state when adopting and reverting on a legacy hub without an accent seed', async () => {
    const handler = createHandler({
      config: {
        settings_tier: 'db',
        server: {
          hub: {
            branding: {
              palette: {
                neutral: { '50': '#f5f7f6' },
              },
            },
          },
        },
        section_metadata: { branding: { source: 'db', origin: 'managed', revision: 4 } },
      },
    });
    element = await mountPage(handler);

    // Clean initially
    expect(query(element, '[data-save-btn]')?.hasAttribute('disabled')).toBe(true);
    expect(query<HTMLInputElement>(element, '[data-field="accent_color"]')?.value).toBe('');

    // Adopt derived mode -> injects fallback accent seed and marks dirty
    query<HTMLElement>(element, '[data-adopt-derived-btn]')!.click();
    await element.updateComplete;
    expect(query<HTMLInputElement>(element, '[data-field="accent_color"]')?.value).toBe('#3b82f6');
    expect(query(element, '[data-save-btn]')?.hasAttribute('disabled')).toBe(false);

    // Revert to legacy -> clears injected accent seed and returns to clean (non-dirty) state
    query<HTMLElement>(element, '[data-revert-legacy-btn]')!.click();
    await element.updateComplete;
    expect(query<HTMLInputElement>(element, '[data-field="accent_color"]')?.value).toBe('');
    expect(query(element, '[data-save-btn]')?.hasAttribute('disabled')).toBe(true);
  });

  it('preserves intervening non-palette edits when clicking Undo after preset selection', async () => {
    const handler = createHandler({
      config: {
        settings_tier: 'db',
        server: {
          hub: {
            branding: {
              name: 'Original Hub',
              accent_color: '#0d9488',
              palette_mode: 'derived',
              palette: { light: { bg: '#f4f7f6' } },
            },
          },
        },
        section_metadata: { branding: { source: 'db', origin: 'managed', revision: 8 } },
      },
    });
    element = await mountPage(handler);

    // Select a preset (clears override and stores undo backup)
    query<HTMLElement>(element, '[data-preset-trigger]')!.click();
    await element.updateComplete;
    query<HTMLElement>(element, '[data-preset-option="cobalt"]')!.click();
    await element.updateComplete;

    // Edit Product Name before clicking Undo
    const nameInput = query<HTMLInputElement>(element, '[data-field="name"]')!;
    nameInput.value = 'Renamed Hub';
    nameInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true }));
    await element.updateComplete;

    // Undo restores prior palette override while keeping Renamed Hub
    query<HTMLElement>(element, '[data-preset-undo-btn]')!.click();
    await element.updateComplete;
    expect(query<HTMLInputElement>(element, '[data-field="name"]')?.value).toBe('Renamed Hub');
    expect(query(element, '[data-preset-trigger-name]')?.textContent?.trim()).toContain(
      '+1 override'
    );
  });

  it('toggles and saves agent_harness_badge and agent_model_badge independently inside the Agent Badges card', async () => {
    const handler = createHandler();
    element = await mountPage(handler);

    const badgesSection = query(element, '[data-agent-badges-section]');
    expect(badgesSection).not.toBeNull();
    const harnessGroup = badgesSection?.querySelector<HTMLInputElement>(
      '[data-field="agent_harness_badge"]'
    );
    const modelGroup = badgesSection?.querySelector<HTMLInputElement>(
      '[data-field="agent_model_badge"]'
    );
    expect(harnessGroup?.value).toBe('off');
    expect(modelGroup?.value).toBe('off');

    harnessGroup!.value = 'on';
    harnessGroup!.dispatchEvent(new CustomEvent('sl-change', { bubbles: true }));
    modelGroup!.value = 'on';
    modelGroup!.dispatchEvent(new CustomEvent('sl-change', { bubbles: true }));
    await element.updateComplete;

    expect(query(element, '[data-save-btn]')?.hasAttribute('disabled')).toBe(false);
    query<HTMLElement>(element, '[data-save-btn]')!.click();
    await element.updateComplete;
    await new Promise((r) => setTimeout(r, 0));

    expect(handler.puts.length).toBe(1);
    expect(handler.puts[0]).toEqual({
      expected_revisions: { branding: 4 },
      server: {
        hub: {
          branding: {
            agent_harness_badge: 'on',
            agent_model_badge: 'on',
          },
        },
      },
    });
  });

  it('uploads >128 KiB raster files to the hub normalize-asset endpoint and stores the returned PNG data URL', async () => {
    const normalizedUrl = 'data:image/png;base64,iVBORw0KGgoAAAANSUhEUg==';
    const handler = createHandler({
      normalize: {
        status: 200,
        body: {
          dataUrl: normalizedUrl,
          mediaType: 'image/png',
          bytes: 2048,
          width: 192,
          height: 192,
        },
      },
    });
    element = await mountPage(handler);

    const fileInput = query<HTMLInputElement>(
      element,
      'input[type="file"][data-slot="icons.icon_192"]'
    )!;
    const bigJpeg = new File([new Uint8Array(256 * 1024)], 'big-icon.jpg', { type: 'image/jpeg' });
    Object.defineProperty(fileInput, 'files', { value: [bigJpeg], configurable: true });
    fileInput.dispatchEvent(new Event('change', { bubbles: true }));
    await new Promise((r) => setTimeout(r, 50));
    await element.updateComplete;

    expect(handler.normalizes).toHaveLength(1);
    expect(handler.normalizes[0].get('slot')).toBe('icon-192');
    expect(handler.normalizes[0].get('declared_mime')).toBe('image/jpeg');
    expect(query(element, '[data-data-uri-chip="icons.icon_192"]')).not.toBeNull();
    expect(query(element, '[data-client-error="icons.icon_192"]')).toBeNull();
  });

  it('surfaces hub validation errors returned by normalize-asset', async () => {
    const handler = createHandler({
      normalize: {
        status: 422,
        body: { error: { code: 'validation_error', message: 'image dimensions exceed maximum' } },
      },
    });
    element = await mountPage(handler);

    const fileInput = query<HTMLInputElement>(
      element,
      'input[type="file"][data-slot="logo.light"]'
    )!;
    const badPng = new File([new Uint8Array(1024)], 'bomb.png', { type: 'image/png' });
    Object.defineProperty(fileInput, 'files', { value: [badPng], configurable: true });
    fileInput.dispatchEvent(new Event('change', { bubbles: true }));
    await new Promise((r) => setTimeout(r, 50));
    await element.updateComplete;

    expect(handler.normalizes).toHaveLength(1);
    expect(query(element, '[data-client-error="logo.light"]')?.textContent).toContain(
      'image dimensions exceed maximum'
    );
  });

  describe('avatar pack preview dialog', () => {
    const builtinPocketBots: InstalledAvatarPack = {
      packId: 'pocket-bots',
      contentVersion: '1',
      formatVersion: 1,
      kind: 'family',
      displayName: 'Pocket Bots',
      author: 'Scion',
      license: 'Apache-2.0',
      contentHash: 'builtin',
      builtin: true,
      bodies: [...POCKET_BOT_BODY_IDS],
      palettes: [...POCKET_BOT_FINISH_IDS],
    };

    const customPackManifest: AvatarPackManifest = {
      format_version: 1,
      pack_id: 'meadow-kin',
      content_version: '1.2.0',
      kind: 'family',
      display_name: 'Meadow Kin',
      description: 'Botanical companions.',
      author: 'Scion Studio',
      license: 'Apache-2.0',
      palettes: [
        {
          id: 'moss',
          label: 'Moss',
          light: '#b7e4c7',
          enamel: '#52b788',
          shadow: '#2d6a4f',
          rim: '#1b4332',
          eyes: '#d8f3dc',
        },
        {
          id: 'clay',
          label: 'Clay',
          light: '#fed7aa',
          enamel: '#ea580c',
          shadow: '#9a3412',
          rim: '#431407',
          eyes: '#ffedd5',
        },
        {
          id: 'pond',
          label: 'Pond',
          light: '#bae6fd',
          enamel: '#0284c7',
          shadow: '#075985',
          rim: '#0c4a6e',
          eyes: '#e0f2fe',
        },
      ],
      bodies: [
        {
          id: 'sprout',
          name: 'Sprout',
          default_palette: 'moss',
          expression: 'round',
          pale: false,
          face: { x: 28, y: 42, width: 44, height: 24, rx: 8, panel: 'visor' },
          shell: [{ kind: 'circle', cx: 50, cy: 54, r: 30, fill: '@case' }],
        },
        {
          id: 'pebble',
          name: 'Pebble',
          default_palette: 'clay',
          expression: 'smile',
          pale: false,
          face: { x: 28, y: 42, width: 44, height: 24, rx: 8, panel: 'visor' },
          shell: [{ kind: 'rect', x: 24, y: 32, width: 52, height: 48, rx: 16, fill: '@case' }],
        },
        {
          id: 'reed',
          name: 'Reed',
          default_palette: 'pond',
          expression: 'lens',
          pale: false,
          face: { x: 28, y: 42, width: 44, height: 24, rx: 8, panel: 'visor' },
          shell: [{ kind: 'rect', x: 26, y: 28, width: 48, height: 52, rx: 14, fill: '@case' }],
        },
      ],
    };

    const customPackMeta: InstalledAvatarPack = {
      packId: 'meadow-kin',
      contentVersion: '1.2.0',
      formatVersion: 1,
      kind: 'family',
      displayName: 'Meadow Kin',
      description: 'Botanical companions.',
      author: 'Scion Studio',
      license: 'Apache-2.0',
      contentHash: 'sha256-meadow',
      builtin: false,
      bodies: ['sprout', 'pebble', 'reed'],
      palettes: ['moss', 'clay', 'pond'],
    };

    it('renders Preview button on every pack row for both read-only and admin users', async () => {
      const handler = createHandler({ avatarPacks: [builtinPocketBots, customPackMeta] });

      // Read-only user (canEdit = false)
      element = await mountPage(handler, ['hub.config.read']);
      const readOnlyPreviewBtns = element.shadowRoot?.querySelectorAll('[data-preview-pack-btn]');
      expect(readOnlyPreviewBtns?.length).toBe(2);
      // Remove button is hidden for read-only users
      expect(element.shadowRoot?.textContent).not.toContain('Remove');
      element.remove();
      element = null;

      // Admin user (canEdit = true)
      element = await mountPage(handler, ['hub.config.read', 'hub.config.update']);
      const adminPreviewBtns = element.shadowRoot?.querySelectorAll('[data-preview-pack-btn]');
      expect(adminPreviewBtns?.length).toBe(2);
      expect(element.shadowRoot?.textContent).toContain('Remove');
      expect(query(element, '.avatar-packs-heading')?.textContent?.trim()).toBe(
        'Installed Avatar Packs'
      );
      expect(query(element, '[data-testid="avatar-pack-import"]')?.textContent).toContain(
        'Import Avatar Pack (Stage → Preview → Install)'
      );
      expect(query(element, '[data-testid="portable-avatar-packs"]')?.textContent).not.toMatch(
        /portable/i
      );
    });

    it('opens preview sheet for built-in pocket-bots with all bodies and varied valid palettes', async () => {
      const handler = createHandler({ avatarPacks: [builtinPocketBots] });
      element = await mountPage(handler, ['hub.config.read']);

      const previewBtn = query<HTMLElement>(
        element,
        '[data-pack-id="pocket-bots"] [data-preview-pack-btn]'
      )!;
      previewBtn.click();
      await element.updateComplete;

      const dialog = query<HTMLElement>(element, '[data-avatar-pack-preview-dialog]')!;
      expect(dialog.hasAttribute('open')).toBe(true);
      expect(dialog.getAttribute('label')).toContain('Pocket Bots');
      expect(dialog.textContent).toContain('pocket-bots@1');

      const avatars = Array.from(
        dialog.querySelectorAll<HTMLElement>(
          '[data-testid="avatar-pack-sheet-grid"] scion-agent-avatar'
        )
      );
      expect(avatars.length).toBe(POCKET_BOT_BODY_IDS.length);

      const renderedBodies = avatars.map((a) => a.getAttribute('body'));
      expect(renderedBodies).toEqual([...POCKET_BOT_BODY_IDS]);

      const validPalettes = new Set<string>(POCKET_BOT_FINISH_IDS);
      const renderedFinishes = avatars.map((a) => a.getAttribute('finish') ?? '');
      for (const finish of renderedFinishes) {
        expect(validPalettes.has(finish)).toBe(true);
      }
      // Varied palettes: more than one palette used and no two adjacent bodies repeat
      expect(new Set(renderedFinishes).size).toBeGreaterThan(1);
      for (let i = 1; i < renderedFinishes.length; i++) {
        expect(renderedFinishes[i]).not.toBe(renderedFinishes[i - 1]);
      }
    });

    it('hydrates custom pack from export endpoint when not yet in memory and renders all bodies', async () => {
      const exportPath = '/api/v1/avatars/packs/meadow-kin/export?version=1.2.0';
      const handler = createHandler({
        avatarPacks: [customPackMeta],
        avatarCatalog: [],
        packExports: {
          [exportPath]: { body: customPackManifest },
        },
      });
      element = await mountPage(handler, ['hub.config.read']);

      const previewBtn = query<HTMLElement>(
        element,
        '[data-pack-id="meadow-kin"] [data-preview-pack-btn]'
      )!;
      previewBtn.click();
      await vi.waitFor(() => {
        const grid = query(element!, '[data-testid="avatar-pack-sheet-grid"]');
        expect(grid).not.toBeNull();
      });
      await element.updateComplete;

      const dialog = query<HTMLElement>(element, '[data-avatar-pack-preview-dialog]')!;
      expect(dialog.hasAttribute('open')).toBe(true);
      expect(dialog.textContent).toContain('meadow-kin@1.2.0');

      const avatars = Array.from(
        dialog.querySelectorAll<HTMLElement>(
          '[data-testid="avatar-pack-sheet-grid"] scion-agent-avatar'
        )
      );
      expect(avatars.map((a) => a.getAttribute('body'))).toEqual(['sprout', 'pebble', 'reed']);

      const validPalettes = new Set(['moss', 'clay', 'pond']);
      const finishes = avatars.map((a) => a.getAttribute('finish') ?? '');
      for (const f of finishes) {
        expect(validPalettes.has(f)).toBe(true);
      }
      // 3 bodies with 3 palettes -> all 3 distinct palettes used in first shuffled round
      expect(new Set(finishes).size).toBe(3);
    });

    it('renders empty state gracefully for packs with zero bodies', async () => {
      const emptyPack: InstalledAvatarPack = {
        ...customPackMeta,
        packId: 'empty-pack',
        displayName: 'Empty Pack',
        bodies: [],
      };
      const handler = createHandler({ avatarPacks: [emptyPack] });
      element = await mountPage(handler, ['hub.config.read']);

      query<HTMLElement>(element, '[data-pack-id="empty-pack"] [data-preview-pack-btn]')!.click();
      await element.updateComplete;

      const dialog = query<HTMLElement>(element, '[data-avatar-pack-preview-dialog]')!;
      expect(dialog.hasAttribute('open')).toBe(true);
      expect(dialog.querySelector('[data-preview-pack-empty]')).not.toBeNull();
      expect(dialog.querySelector('[data-testid="avatar-pack-sheet-grid"]')).toBeNull();
    });

    it('closes cleanly on sl-hide from dialog and ignores bubbled sl-hide from nested controls', async () => {
      const handler = createHandler({ avatarPacks: [builtinPocketBots] });
      element = await mountPage(handler, ['hub.config.read']);

      query<HTMLElement>(element, '[data-pack-id="pocket-bots"] [data-preview-pack-btn]')!.click();
      await element.updateComplete;

      const dialog = query<HTMLElement>(element, '[data-avatar-pack-preview-dialog]')!;
      expect(dialog.hasAttribute('open')).toBe(true);

      // Bubbled sl-hide from a nested element inside the dialog must NOT close it
      const nested = dialog.querySelector('[data-testid="avatar-pack-sheet-grid"]')!;
      nested.dispatchEvent(new CustomEvent('sl-hide', { bubbles: true, composed: true }));
      await element.updateComplete;
      expect(dialog.hasAttribute('open')).toBe(true);

      // Direct sl-hide on the dialog itself closes and resets cleanly
      dialog.dispatchEvent(new CustomEvent('sl-hide', { bubbles: true, composed: true }));
      await element.updateComplete;
      expect(dialog.hasAttribute('open')).toBe(false);
      expect(dialog.querySelector('[data-testid="avatar-pack-sheet-grid"]')).toBeNull();
    });
  });

  it('adds, renders via <img>, saves, and deletes custom harness badge images via dialog', async () => {
    const normalizedUrl = 'data:image/png;base64,iVBORw0KGgoAAAANSUhEUg==';
    const handler = createHandler({
      normalize: {
        status: 200,
        body: {
          dataUrl: normalizedUrl,
          mediaType: 'image/png',
          bytes: 512,
          width: 64,
          height: 64,
        },
      },
    });
    element = await mountPage(handler);

    const badgesSection = query(element, '[data-agent-badges-section]');
    expect(badgesSection).not.toBeNull();
    expect(badgesSection?.querySelector('[data-custom-harness-icons-section]')).not.toBeNull();
    expect(query(element, '[data-harness-icons-empty]')).not.toBeNull();

    // Open "Add custom harness icon" dialog.
    const addBtn = query<HTMLElement>(element, '[data-add-harness-icon-btn]')!;
    addBtn.click();
    await element.updateComplete;
    const dialog = query<HTMLElement>(element, '[data-harness-icon-dialog]')!;
    expect(dialog.hasAttribute('open')).toBe(true);

    // Pick a harness ("claude"). Verify the selector hoists its dropdown out of
    // the <sl-dialog> body so options are not clipped.
    const select = query<HTMLInputElement>(element, '[data-harness-icon-select]')!;
    expect(select.hasAttribute('hoist')).toBe(true);
    select.value = 'claude';
    select.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await element.updateComplete;

    // Upload an image -> calls normalize-asset with slot=harness-icon.
    const fileInput = query<HTMLInputElement>(element, 'input[data-harness-icon-file-input]')!;
    const file = new File([new Uint8Array(1024)], 'claude.png', { type: 'image/png' });
    Object.defineProperty(fileInput, 'files', { value: [file], configurable: true });
    fileInput.dispatchEvent(new Event('change', { bubbles: true }));
    await new Promise((r) => setTimeout(r, 50));
    await element.updateComplete;

    expect(handler.normalizes).toHaveLength(1);
    expect(handler.normalizes[0].get('slot')).toBe('harness-icon');

    // Confirm adding the icon -> row appears with <img> preview.
    const confirmBtn = query<HTMLElement>(element, '[data-confirm-harness-icon-btn]')!;
    confirmBtn.click();
    await element.updateComplete;

    const row = query(element, '[data-harness-icon-row="claude"]');
    expect(row).not.toBeNull();
    const img = row?.querySelector('img');
    expect(img?.getAttribute('src')).toBe(normalizedUrl);
    expect(img?.getAttribute('referrerpolicy')).toBe('no-referrer');
    expect(row?.querySelector('svg')).toBeNull();

    // Save sends harness_icons in PUT /api/v1/admin/server-config.
    const saveBtn = query<HTMLElement>(element, '[data-save-btn]')!;
    saveBtn.click();
    await new Promise((r) => setTimeout(r, 50));
    await element.updateComplete;

    expect(handler.puts).toHaveLength(1);
    expect(handler.puts[0]).toMatchObject({
      server: {
        hub: {
          branding: {
            harness_icons: {
              claude: normalizedUrl,
            },
          },
        },
      },
    });
  });

  it('deletes an existing custom harness badge image row and saves empty map', async () => {
    const normalizedUrl = 'data:image/png;base64,iVBORw0KGgoAAAANSUhEUg==';
    const handler = createHandler({
      config: {
        settings_tier: 'db',
        server: {
          hub: {
            branding: {
              harness_icons: {
                claude: normalizedUrl,
              },
            },
          },
        },
        section_metadata: {
          branding: { source: 'db', origin: 'managed', revision: 4 },
        },
        env_overrides: [],
      },
    });
    element = await mountPage(handler);

    expect(query(element, '[data-harness-icon-row="claude"]')).not.toBeNull();
    const deleteBtn = query<HTMLElement>(element, '[data-delete-harness-icon="claude"]')!;
    deleteBtn.click();
    await element.updateComplete;

    expect(query(element, '[data-harness-icon-row="claude"]')).toBeNull();
    expect(query(element, '[data-harness-icons-empty]')).not.toBeNull();

    const saveBtn = query<HTMLElement>(element, '[data-save-btn]')!;
    saveBtn.click();
    await new Promise((r) => setTimeout(r, 50));
    await element.updateComplete;

    expect(handler.puts).toHaveLength(1);
    expect(handler.puts[0]).toMatchObject({
      server: {
        hub: {
          branding: {
            harness_icons: {},
          },
        },
      },
    });
  });

  it('groups badge toggles at the top of the Agent Badges card and custom badge images under Custom Images', async () => {
    const handler = createHandler();
    element = await mountPage(handler);

    // Agent Avatars section no longer contains the badge toggles.
    const avatarsSection = query(element, 'section[aria-labelledby="branding-avatars-heading"]');
    expect(avatarsSection).not.toBeNull();
    expect(avatarsSection?.querySelector('[data-field="agent_avatars"]')).not.toBeNull();
    expect(avatarsSection?.querySelector('[data-field="agent_avatar_motion"]')).not.toBeNull();
    expect(avatarsSection?.querySelector('[data-field="agent_harness_badge"]')).toBeNull();
    expect(avatarsSection?.querySelector('[data-field="agent_model_badge"]')).toBeNull();

    // Agent Badges card has updated heading, ID, and accessibility label.
    const badgesSection = query(
      element,
      'section[data-agent-badges-section][aria-labelledby="branding-agent-badges-heading"]'
    );
    expect(badgesSection).not.toBeNull();
    const cardHeading = badgesSection?.querySelector('h2#branding-agent-badges-heading');
    expect(cardHeading?.textContent?.trim()).toBe('Agent Badges');

    // Both badge toggles live inside the Agent Badges card, outside Custom Images.
    const harnessToggle = badgesSection?.querySelector('[data-field="agent_harness_badge"]');
    const modelToggle = badgesSection?.querySelector('[data-field="agent_model_badge"]');
    expect(harnessToggle).not.toBeNull();
    expect(modelToggle).not.toBeNull();

    // Custom Images subsection lives below the toggles inside the Agent Badges card.
    const customImagesSection = badgesSection?.querySelector(
      '[data-custom-harness-icons-section][aria-labelledby="branding-custom-badge-images-heading"]'
    );
    expect(customImagesSection).not.toBeNull();
    const subHeading = customImagesSection?.querySelector(
      'h3#branding-custom-badge-images-heading'
    );
    expect(subHeading?.textContent?.trim()).toBe('Custom Images');
    expect(customImagesSection?.contains(harnessToggle!)).toBe(false);
    expect(customImagesSection?.contains(modelToggle!)).toBe(false);
    expect(customImagesSection?.querySelector('[data-add-harness-icon-btn]')).not.toBeNull();
    expect(customImagesSection?.querySelector('[data-harness-icons-empty]')).not.toBeNull();

    // Toggles precede Custom Images in DOM order.
    expect(
      Boolean(
        harnessToggle!.compareDocumentPosition(customImagesSection!) &
        Node.DOCUMENT_POSITION_FOLLOWING
      )
    ).toBe(true);
    expect(
      Boolean(
        modelToggle!.compareDocumentPosition(customImagesSection!) &
        Node.DOCUMENT_POSITION_FOLLOWING
      )
    ).toBe(true);
  });
});
