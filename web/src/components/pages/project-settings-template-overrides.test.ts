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
 * ptone/scion#7880: Project Settings editor for per-template overrides
 * (`templateOverrides`), gated behind `hub.project_template_overrides`.
 */

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';
import { requestUrl } from '../../client/__fixtures__/request-url.js';
import {
  FEATURE_FLAGS_CHANGED_EVENT,
  PROJECT_TEMPLATE_OVERRIDES_FLAG,
} from '../../utils/feature-flags.js';
import type { TemplateOverrideRow } from '../../shared/template-overrides.js';
import type { ScionPageProjectSettings } from './project-settings.js';

function setTemplateOverridesFlag(on: boolean): void {
  window.__SCION_FEATURES__ = {
    ...(window.__SCION_FEATURES__ ?? {}),
    [PROJECT_TEMPLATE_OVERRIDES_FLAG]: on,
  };
  window.dispatchEvent(new Event(FEATURE_FLAGS_CHANGED_EVENT));
}

const PROJECT_RESPONSE = {
  id: 'proj-1',
  name: 'Test Project',
  slug: 'test-project',
  _capabilities: { actions: ['update', 'manage'] },
};

const TEMPLATES = [
  {
    id: 'tmpl-dev',
    name: 'developer',
    slug: 'developer',
    displayName: 'Developer',
    harness: 'claude',
    status: 'active',
    scope: 'global',
  },
  {
    id: 'tmpl-coord',
    name: 'coordinator',
    slug: 'coordinator',
    displayName: 'Coordinator',
    harness: 'claude',
    status: 'active',
    scope: 'project',
  },
];

const HARNESS_CONFIGS = [
  { id: 'hc-1', name: 'antigravity', slug: 'antigravity', harness: 'antigravity', scope: 'global' },
  { id: 'hc-2', name: 'claude', slug: 'claude', harness: 'claude', scope: 'global' },
  { id: 'hc-3', name: 'shell', slug: 'shell', harness: 'shell', scope: 'global' },
];

interface FetchOpts {
  settings?: Record<string, unknown>;
  puts?: Array<Record<string, unknown>>;
  putResponse?: { status: number; body: unknown };
}

function stubFetch(opts: FetchOpts = {}): void {
  const json = (body: unknown, status = 200): Promise<Response> =>
    Promise.resolve(
      new Response(JSON.stringify(body), {
        status,
        headers: { 'Content-Type': 'application/json' },
      })
    );
  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(requestUrl(input), 'http://hub.example.com');
      const path = url.pathname;
      if (init?.method === 'PUT' && path.endsWith('/settings') && typeof init.body === 'string') {
        const body = JSON.parse(init.body) as Record<string, unknown>;
        opts.puts?.push(body);
        if (opts.putResponse) return json(opts.putResponse.body, opts.putResponse.status);
        return json({ ...body, revision: ((opts.settings?.revision as number) ?? 1) + 1 });
      }
      if (path.endsWith('/templates')) return json({ templates: TEMPLATES });
      if (path.endsWith('/harness-configs')) return json({ harnessConfigs: HARNESS_CONFIGS });
      if (path.includes('/runtime-brokers')) return json({ brokers: [] });
      if (path.endsWith('/gcp-service-accounts')) return json({ items: [] });
      if (/\/api\/v1\/projects\/[^/]+$/.test(path)) return json(PROJECT_RESPONSE);
      if (path.endsWith('/settings/resolved')) {
        return json({ projectId: 'proj-1', project: opts.settings ?? {}, settings: {} });
      }
      if (path.endsWith('/settings')) return json(opts.settings ?? {});
      return json({});
    })
  );
}

interface Internals {
  handleSaveConfig: () => Promise<void>;
  settingsError: string | null;
  settingsSuccess: string | null;
  settingsConflict: { message: string } | null;
  settingsLoading: boolean;
  templateOverrideRows: TemplateOverrideRow[];
  addTemplateOverrideRow: () => void;
  updateTemplateOverrideRow: (
    key: number,
    patch: Partial<Omit<TemplateOverrideRow, 'key'>>
  ) => void;
  removeTemplateOverrideRow: (key: number) => void;
  updateComplete: Promise<unknown>;
}

async function mountPage(opts: FetchOpts = {}): Promise<ScionPageProjectSettings & Internals> {
  stubFetch(opts);
  const el = document.createElement('scion-page-project-settings') as ScionPageProjectSettings &
    Internals;
  el.pageData = { path: '/projects/proj-1/settings', title: 'Project Settings' };
  document.body.appendChild(el);
  await vi.waitFor(() => {
    expect(el.settingsLoading).toBe(false);
  });
  await el.updateComplete;
  return el;
}

describe('project-settings: templateOverrides editor (ptone/scion#7880)', () => {
  beforeAll(async () => {
    await import('./project-settings.js');
  });

  beforeEach(() => {
    delete window.__SCION_FEATURES__;
  });

  afterEach(() => {
    document.body.innerHTML = '';
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    delete window.__SCION_FEATURES__;
  });

  it('hides the Template Overrides section and omits templateOverrides on PUT when experiment is off', async () => {
    setTemplateOverridesFlag(false);
    const puts: Array<Record<string, unknown>> = [];
    const el = await mountPage({
      settings: { revision: 3, defaultModel: 'medium' },
      puts,
    });

    expect(
      el.shadowRoot?.querySelector('[data-testid="project-template-overrides-section"]')
    ).toBeNull();

    await el.handleSaveConfig();
    expect(puts).toHaveLength(1);
    expect(puts[0]).not.toHaveProperty('templateOverrides');
    expect(puts[0].expected_revision).toBe(3);
  });

  it('renders stored overrides, flags unknown catalog slugs, and omits templateOverrides when untouched', async () => {
    setTemplateOverridesFlag(true);
    const puts: Array<Record<string, unknown>> = [];
    const el = await mountPage({
      settings: {
        revision: 4,
        templateOverrides: {
          developer: { harnessConfig: 'antigravity', model: 'large', thinkingLevel: 60 },
          'removed-tmpl': { model: 'small' },
        },
      },
      puts,
    });

    const section = el.shadowRoot?.querySelector(
      '[data-testid="project-template-overrides-section"]'
    );
    expect(section).not.toBeNull();
    expect(el.templateOverrideRows).toHaveLength(2);

    const missingBadges = el.shadowRoot?.querySelectorAll('.template-override-missing-badge');
    expect(missingBadges?.length).toBe(1);

    // Saving without modifying templateOverrides omits the key from PUT.
    await el.handleSaveConfig();
    expect(puts).toHaveLength(1);
    expect(puts[0]).not.toHaveProperty('templateOverrides');
  });

  it('adds, edits, saves with expected_revision CAS, and clears overrides with {}', async () => {
    setTemplateOverridesFlag(true);
    const puts: Array<Record<string, unknown>> = [];
    const el = await mountPage({
      settings: { revision: 7 },
      puts,
    });

    el.addTemplateOverrideRow();
    await el.updateComplete;
    expect(el.templateOverrideRows).toHaveLength(1);
    const key = el.templateOverrideRows[0].key;
    el.updateTemplateOverrideRow(key, {
      slug: 'developer',
      harnessConfig: 'antigravity',
      modelSelection: 'large',
      thinkingLevelText: '80',
    });
    await el.updateComplete;

    await el.handleSaveConfig();
    expect(puts).toHaveLength(1);
    expect(puts[0].expected_revision).toBe(7);
    expect(puts[0].templateOverrides).toEqual({
      developer: { harnessConfig: 'antigravity', model: 'large', thinkingLevel: 80 },
    });

    // Removing the last row sends templateOverrides: {} to clear all overrides.
    el.removeTemplateOverrideRow(el.templateOverrideRows[0].key);
    await el.updateComplete;
    await el.handleSaveConfig();
    expect(puts).toHaveLength(2);
    expect(puts[1].expected_revision).toBe(8);
    expect(puts[1].templateOverrides).toEqual({});
  });

  it('blocks save on client-side validation errors (e.g. shell harness or invalid thinkingLevel)', async () => {
    setTemplateOverridesFlag(true);
    const puts: Array<Record<string, unknown>> = [];
    const el = await mountPage({ settings: { revision: 1 }, puts });

    el.addTemplateOverrideRow();
    const key = el.templateOverrideRows[0].key;
    el.updateTemplateOverrideRow(key, {
      slug: 'developer',
      harnessConfig: 'shell',
    });
    await el.updateComplete;

    await el.handleSaveConfig();
    expect(puts).toHaveLength(0);
    expect(el.settingsError).toContain('invalid template override');
  });

  it('surfaces 409 CAS conflict banner on concurrent save', async () => {
    setTemplateOverridesFlag(true);
    const puts: Array<Record<string, unknown>> = [];
    const el = await mountPage({
      settings: { revision: 2 },
      puts,
      putResponse: {
        status: 409,
        body: {
          error: {
            code: 'revision_conflict',
            message: 'Project settings were modified concurrently',
            details: {
              conflicted: [{ section: 'project', expected_revision: 2, current_revision: 3 }],
            },
          },
        },
      },
    });

    el.addTemplateOverrideRow();
    el.updateTemplateOverrideRow(el.templateOverrideRows[0].key, {
      slug: 'developer',
      modelSelection: 'large',
    });
    await el.handleSaveConfig();
    expect(el.settingsConflict).not.toBeNull();
  });
});
