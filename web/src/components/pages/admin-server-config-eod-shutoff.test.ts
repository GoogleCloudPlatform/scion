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
 * Automatic End-of-Day Agent Shut-off controls on `/admin/operations-settings`
 * (`server.hub.auto_shutoff_*`, lifecycle section).
 */
import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';
import { registrySchemaResponse } from './__fixtures__/settings-registry.js';
import type { TimezoneChangeDetail } from '../shared/timezone-picker.js';
import {
  AUTO_SHUTOFF_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
} from '../../utils/feature-flags.js';
import './admin-operations-settings.js';

interface ProjectFixture {
  id: string;
  name: string;
  slug: string;
}

interface ProjectsPageFixture {
  status?: number;
  projects?: ProjectFixture[];
  nextCursor?: string;
}

interface FetchMockOptions {
  projectsPages?: ProjectsPageFixture[];
  projectsStatus?: number;
  onProjectsRequest?: (url: string, callIndex: number) => ProjectsPageFixture | null;
  onPut?: (body: Record<string, unknown>) => { status: number; body: Record<string, unknown> };
  waitForProjects?: boolean;
}

function makeConfig(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    schema_version: '1',
    default_template: 'gemini',
    image_registry: 'ghcr.io/test',
    settings_tier: 'db',
    layer0_editable: false,
    section_metadata: {
      lifecycle: { source: 'db', revision: 3, origin: 'managed' },
    },
    server: {
      hub: {
        port: 9810,
        stalled_threshold: '5m',
        soft_delete_retention: '72h',
        auto_suspend_stalled: false,
        auto_suspend_idle: false,
        auto_shutoff_enabled: false,
        auto_shutoff_time: '',
        auto_shutoff_timezone: '',
        auto_shutoff_exempt_projects: [],
      },
      broker: { enabled: false },
    },
    ...overrides,
  };
}

function jsonResponse(body: unknown, status = 200): Promise<Response> {
  return Promise.resolve(
    new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    })
  );
}

function makeFetchHandler(
  config: Record<string, unknown>,
  opts: FetchMockOptions = {}
): {
  handler: (url: string | URL | Request, init?: RequestInit) => Promise<Response>;
  projectUrls: string[];
  putBodies: Array<Record<string, unknown>>;
} {
  const projectUrls: string[] = [];
  const putBodies: Array<Record<string, unknown>> = [];
  const pages: ProjectsPageFixture[] = opts.projectsPages ?? [
    {
      projects: [
        { id: 'proj-beta', name: 'Beta Service', slug: 'beta-service' },
        { id: 'proj-alpha', name: 'Alpha Platform', slug: 'alpha-platform' },
      ],
    },
  ];
  let projectsCallCount = 0;

  const handler = (url: string | URL | Request, init?: RequestInit): Promise<Response> => {
    const rawUrl = typeof url === 'string' ? url : url instanceof URL ? url.toString() : url.url;

    if (rawUrl.includes('/api/v1/auth/admin-status')) {
      return jsonResponse({
        isAdmin: true,
        isSuperAdmin: true,
        permissions: ['hub.config.read', 'hub.config.update', 'hub.experiments.update'],
      });
    }

    if (
      init?.method === 'PUT' &&
      rawUrl.includes('/api/v1/admin/server-config') &&
      !rawUrl.includes('/schema')
    ) {
      const parsed = JSON.parse(init.body as string) as Record<string, unknown>;
      putBodies.push(parsed);
      if (opts.onPut) {
        const res = opts.onPut(parsed);
        return jsonResponse(res.body, res.status);
      }
      return jsonResponse({ config, reload: { applied: ['lifecycle'], applied_keys: [] } });
    }

    if (rawUrl.includes('/api/v1/admin/server-config/schema')) {
      return jsonResponse(registrySchemaResponse());
    }
    if (rawUrl.includes('/api/v1/admin/server-config')) {
      return jsonResponse(config);
    }
    if (rawUrl.includes('/api/v1/projects')) {
      projectUrls.push(rawUrl);
      const callIdx = projectsCallCount++;
      if (opts.onProjectsRequest) {
        const custom = opts.onProjectsRequest(rawUrl, callIdx);
        if (custom) {
          if (custom.status && custom.status >= 400) {
            return jsonResponse({ error: { code: 'forbidden', message: 'denied' } }, custom.status);
          }
          return jsonResponse({
            projects: custom.projects ?? [],
            ...(custom.nextCursor ? { nextCursor: custom.nextCursor } : {}),
          });
        }
      }
      if (opts.projectsStatus && opts.projectsStatus >= 400) {
        return jsonResponse(
          { error: { code: 'forbidden', message: 'forbidden' } },
          opts.projectsStatus
        );
      }
      const parsedUrl = new URL(rawUrl, 'http://localhost');
      const cursor = parsedUrl.searchParams.get('cursor');
      const page = !cursor ? pages[0] : pages[Number(cursor.replace(/^page-/, ''))];
      if (!page) return jsonResponse({ projects: [] });
      if (page.status && page.status >= 400) {
        return jsonResponse({ error: { message: 'page failed' } }, page.status);
      }
      return jsonResponse({
        projects: page.projects ?? [],
        ...(page.nextCursor ? { nextCursor: page.nextCursor } : {}),
      });
    }
    if (rawUrl.includes('/api/v1/admin/maintenance/update-status')) {
      return jsonResponse({
        current: { version: 'v0.4.0-test', commit: 'abc1234', buildTime: '' },
        channel: { effective: 'nightly', configured: 'nightly', source: 'default' },
      });
    }
    if (rawUrl.includes('/api/v1/admin/experiments')) {
      return jsonResponse({ experiments: [], revision: 1 });
    }
    if (rawUrl.includes('/api/v1/admin/chat-retention')) {
      return jsonResponse({ enabled: false, retention_days: 90, revision: 1 });
    }
    if (rawUrl.includes('/api/v1/admin/decision-retention')) {
      return jsonResponse({ enabled: false, retention_days: 90, revision: 1 });
    }
    return jsonResponse([]);
  };

  return { handler, projectUrls, putBodies };
}

type PageElement = HTMLElement & {
  updateComplete: Promise<boolean>;
  loading: boolean;
  availableProjectsLoaded: boolean;
  activeTab: string;
  pageData?: { user?: { id: string } };
  hubStalledThreshold: string;
  hubSoftDeleteRetention: string;
  hubAutoShutoffEnabled: boolean;
  hubAutoShutoffTime: string;
  hubAutoShutoffTimezone: string;
  hubAutoShutoffExemptProjects: string[];
  buildSavePayload: () => Record<string, unknown>;
  handleSave: () => Promise<void>;
  loadConfig: () => Promise<void>;
};

let element: PageElement | null = null;

async function createPage(
  config: Record<string, unknown>,
  opts: FetchMockOptions = {}
): Promise<{
  el: PageElement;
  projectUrls: string[];
  putBodies: Array<Record<string, unknown>>;
}> {
  const mock = makeFetchHandler(config, opts);
  vi.stubGlobal('fetch', vi.fn(mock.handler));
  const el = document.createElement(
    'scion-page-admin-operations-settings'
  ) as unknown as PageElement;
  el.pageData = { user: { id: 'admin-1' } };
  document.body.appendChild(el);
  element = el;
  await vi.waitFor(() => {
    expect(el.loading).toBe(false);
  });
  if (opts.waitForProjects !== false) {
    await vi.waitFor(() => {
      expect(el.availableProjectsLoaded).toBe(true);
    });
  }
  await el.updateComplete;
  return { el, projectUrls: mock.projectUrls, putBodies: mock.putBodies };
}

function norm(s: string | null | undefined): string {
  return (s ?? '').replace(/\s+/g, ' ').trim();
}

function getActionButton(el: PageElement, text: string): HTMLElement {
  const buttons = Array.from(el.shadowRoot!.querySelectorAll('sl-button'));
  const btn = buttons.find((b) => b.textContent?.trim() === text);
  if (!btn) throw new Error(`${text} button not found`);
  return btn as HTMLElement;
}

function getSaveButton(el: PageElement): HTMLElement {
  return getActionButton(el, 'Save & Reload');
}

function getSwitch(el: PageElement): HTMLElement & { checked: boolean } {
  const sw = el.shadowRoot!.querySelector(
    'sl-switch[data-field="server.hub.auto_shutoff_enabled"]'
  );
  if (!sw) throw new Error('auto_shutoff_enabled switch not found');
  return sw as HTMLElement & { checked: boolean };
}

function getTimeInput(el: PageElement): HTMLElement & { value: string } {
  const input = el.shadowRoot!.querySelector('sl-input[data-field="server.hub.auto_shutoff_time"]');
  if (!input) throw new Error('auto_shutoff_time input not found');
  return input as HTMLElement & { value: string };
}

function getTimezonePicker(el: PageElement): HTMLElement & { value: string } {
  const picker = el.shadowRoot!.querySelector(
    'scion-timezone-picker[data-field="server.hub.auto_shutoff_timezone"]'
  );
  if (!picker) throw new Error('auto_shutoff_timezone picker not found');
  return picker as HTMLElement & { value: string };
}

function getExemptPicker(el: PageElement): HTMLElement & { value: string } {
  const sel = el.shadowRoot!.querySelector('sl-select[data-exempt-project-picker]');
  if (!sel) throw new Error('auto_shutoff_exempt_projects picker not found');
  return sel as HTMLElement & { value: string };
}

function getExemptTags(el: PageElement): HTMLElement[] {
  return Array.from(el.shadowRoot!.querySelectorAll('sl-tag[data-exempt-project]'));
}

async function selectExemptProject(el: PageElement, projectId: string): Promise<void> {
  const picker = getExemptPicker(el);
  picker.value = projectId;
  picker.dispatchEvent(new Event('sl-change'));
  await el.updateComplete;
}

describe('Admin Operations Settings — Automatic End-of-Day Agent Shut-off', () => {
  beforeAll(async () => {
    const mock = makeFetchHandler(makeConfig());
    vi.stubGlobal('fetch', vi.fn(mock.handler));
    await import('./admin-operations-settings.js');
  });

  beforeEach(() => {
    resetServerFlagStateForTests();
    setFeatureFlag(AUTO_SHUTOFF_FLAG, true);
  });

  afterEach(() => {
    element?.remove();
    element = null;
    resetServerFlagStateForTests();
    vi.restoreAllMocks();
  });

  it('renders all 4 EOD shut-off controls with stop-only help text, plain switch, and accessible labels', async () => {
    const { el } = await createPage(
      makeConfig({
        server: {
          hub: {
            port: 9810,
            auto_shutoff_enabled: true,
            auto_shutoff_time: '17:00',
            auto_shutoff_timezone: 'America/Edmonton',
            auto_shutoff_exempt_projects: ['proj-alpha'],
          },
        },
      })
    );

    const subsection = el.shadowRoot!.querySelector('[data-testid="auto-shutoff-subsection"]');
    expect(subsection).not.toBeNull();
    const hintText = norm(
      el.shadowRoot!.querySelector('[data-testid="auto-shutoff-hint"]')?.textContent
    );
    expect(hintText).toMatch(/stop-only|stops running agents/i);
    expect(hintText).toMatch(/never auto-starts|never.*auto-wakes/i);
    expect(hintText).toMatch(/exempt projects/i);

    // Plain switch matching auto_suspend_stalled / auto_suspend_idle (no Use default button).
    const sw = getSwitch(el);
    expect(sw.hasAttribute('checked')).toBe(true);
    expect(
      el.shadowRoot!.querySelector(
        'sl-button[data-tristate-default="server.hub.auto_shutoff_enabled"]'
      )
    ).toBeNull();

    const timeInput = getTimeInput(el);
    expect(timeInput.value).toBe('17:00');
    expect(timeInput.getAttribute('placeholder')).toBe('17:00');
    // Shoelace 2.x accessibility: inner input is named via the label attribute.
    expect(timeInput.getAttribute('label')).toBeTruthy();

    const tzPicker = getTimezonePicker(el);
    expect(tzPicker.value).toBe('America/Edmonton');
    expect(tzPicker.getAttribute('label')).toBeTruthy();
    // Visually hides the inner label to avoid duplicate visible label next to outer <label>.
    expect(tzPicker.hasAttribute('hide-label')).toBe(true);

    const picker = getExemptPicker(el);
    expect(picker.getAttribute('label')).toBeTruthy();
    expect(picker.hasAttribute('multiple')).toBe(false);
    const tags = getExemptTags(el);
    expect(tags.map((t) => t.getAttribute('data-exempt-project'))).toEqual(['proj-alpha']);
    expect(norm(tags[0].textContent)).toBe('Alpha Platform (alpha-platform)');
  });

  it('paginates /api/v1/projects, renders friendly project labels, and marks missing stored IDs as not found after clean load', async () => {
    const { el, projectUrls } = await createPage(
      makeConfig({
        server: {
          hub: {
            port: 9810,
            auto_shutoff_enabled: true,
            auto_shutoff_time: '18:00',
            auto_shutoff_timezone: 'UTC',
            auto_shutoff_exempt_projects: ['proj-gamma', 'proj-deleted-99'],
          },
        },
      }),
      {
        projectsPages: [
          {
            projects: [
              { id: 'proj-beta', name: 'Beta Service', slug: 'beta-service' },
              { id: 'proj-alpha', name: 'Alpha Platform', slug: 'alpha-platform' },
            ],
            nextCursor: 'page-1',
          },
          {
            projects: [{ id: 'proj-gamma', name: 'Gamma Core', slug: 'gamma-core' }],
          },
        ],
      }
    );

    expect(projectUrls.filter((u) => u.includes('limit=200'))).toEqual([
      '/api/v1/projects?limit=200',
      '/api/v1/projects?limit=200&cursor=page-1',
    ]);

    const picker = getExemptPicker(el);
    const options = Array.from(picker.querySelectorAll('sl-option'));
    // proj-gamma is already exempted so only unselected available projects appear in the add dropdown.
    expect(options.map((o) => o.getAttribute('value'))).toEqual(['proj-alpha', 'proj-beta']);
    expect(norm(options[0].textContent)).toBe('Alpha Platform (alpha-platform)');

    const tags = getExemptTags(el);
    expect(tags.map((t) => t.getAttribute('data-exempt-project'))).toEqual([
      'proj-gamma',
      'proj-deleted-99',
    ]);
    expect(norm(tags[0].textContent)).toBe('Gamma Core (gamma-core)');
    expect(tags[1].getAttribute('data-unknown-exempt-project')).toBe('proj-deleted-99');
    expect(norm(tags[1].textContent)).toBe('proj-deleted-99 (not found)');
  });

  it('keeps exempt project tags neutral without warning flash while projects are still loading', async () => {
    const { el } = await createPage(
      makeConfig({
        server: {
          hub: {
            port: 9810,
            auto_shutoff_enabled: true,
            auto_shutoff_time: '18:00',
            auto_shutoff_timezone: 'UTC',
            auto_shutoff_exempt_projects: ['proj-deleted-99'],
          },
        },
      })
    );

    el.availableProjectsLoaded = false;
    await el.updateComplete;

    const tags = getExemptTags(el);
    expect(tags).toHaveLength(1);
    expect(tags[0].getAttribute('variant')).toBe('neutral');
    expect(tags[0].hasAttribute('data-unknown-exempt-project')).toBe(false);
    expect(norm(tags[0].textContent)).toBe('proj-deleted-99');
  });

  it('handles mid-pagination HTTP error without false 2,000-project truncation or deleted mislabel and supports retry', async () => {
    let failSecondPage = true;
    const { el } = await createPage(
      makeConfig({
        server: {
          hub: {
            port: 9810,
            auto_shutoff_enabled: true,
            auto_shutoff_time: '17:00',
            auto_shutoff_timezone: 'UTC',
            auto_shutoff_exempt_projects: ['proj-gamma'],
          },
        },
      }),
      {
        onProjectsRequest: (url) => {
          if (!url.includes('limit=200')) return null;
          if (!url.includes('cursor=')) {
            return {
              projects: [{ id: 'proj-alpha', name: 'Alpha Platform', slug: 'alpha-platform' }],
              nextCursor: 'page-1',
            };
          }
          if (failSecondPage) {
            return { status: 500 };
          }
          return {
            projects: [{ id: 'proj-gamma', name: 'Gamma Core', slug: 'gamma-core' }],
          };
        },
      }
    );

    const hint = norm(
      el.shadowRoot!.querySelector('[data-testid="exempt-projects-hint"]')?.textContent
    );
    expect(hint).not.toContain('2,000');

    const warning = el.shadowRoot!.querySelector('[data-testid="exempt-projects-load-warning"]');
    expect(warning).not.toBeNull();
    expect(norm(warning?.textContent)).toContain('HTTP 500');

    // Stored ID from page 2 must NOT be mislabelled as deleted or not found.
    const tagsBefore = getExemptTags(el);
    expect(tagsBefore).toHaveLength(1);
    expect(norm(tagsBefore[0].textContent)).toBe('proj-gamma (project list unavailable)');
    expect(norm(tagsBefore[0].textContent)).not.toMatch(/deleted|not found/i);

    // Clicking Retry once page 2 recovers clears warning and resolves the friendly label.
    failSecondPage = false;
    const retryBtn = el.shadowRoot!.querySelector(
      'sl-button[data-action="retry-load-projects"]'
    ) as HTMLElement;
    expect(retryBtn).not.toBeNull();
    retryBtn.click();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('[data-testid="exempt-projects-load-warning"]')
      ).toBeNull();
    });
    await el.updateComplete;
    expect(norm(getExemptTags(el)[0].textContent)).toBe('Gamma Core (gamma-core)');
  });

  it('suppresses global scion:access-denied toast on 403 from /api/v1/projects and preserves stored exemptions', async () => {
    const accessDeniedSpy = vi.fn();
    window.addEventListener('scion:access-denied', accessDeniedSpy);
    try {
      const { el } = await createPage(
        makeConfig({
          server: {
            hub: {
              port: 9810,
              auto_shutoff_enabled: true,
              auto_shutoff_time: '17:00',
              auto_shutoff_timezone: 'UTC',
              auto_shutoff_exempt_projects: ['proj-kept'],
            },
          },
        }),
        {
          onProjectsRequest: (url) => {
            if (!url.includes('limit=200')) return { projects: [] };
            return { status: 403 };
          },
        }
      );

      expect(accessDeniedSpy).not.toHaveBeenCalled();
      const warning = el.shadowRoot!.querySelector('[data-testid="exempt-projects-load-warning"]');
      expect(norm(warning?.textContent)).toMatch(/permission/i);
      const tags = getExemptTags(el);
      expect(tags.map((t) => t.getAttribute('data-exempt-project'))).toEqual(['proj-kept']);
      expect(norm(tags[0].textContent)).toBe('proj-kept (project list unavailable)');
      expect(el.hubAutoShutoffExemptProjects).toEqual(['proj-kept']);
    } finally {
      window.removeEventListener('scion:access-denied', accessDeniedSpy);
    }
  });

  it('preserves carried-forward space-containing exempt IDs on unrelated saves and removes them cleanly via chip', async () => {
    const { el, putBodies } = await createPage(
      makeConfig({
        server: {
          hub: {
            port: 9810,
            stalled_threshold: '5m',
            auto_shutoff_enabled: true,
            auto_shutoff_time: '17:00',
            auto_shutoff_timezone: 'UTC',
            auto_shutoff_exempt_projects: ['proj with spaces', 'proj-alpha'],
          },
        },
      })
    );

    const tags = getExemptTags(el);
    expect(tags.map((t) => t.getAttribute('data-exempt-project'))).toEqual([
      'proj with spaces',
      'proj-alpha',
    ]);

    // Unrelated save leaves carried-forward list untouched and omitted.
    el.hubStalledThreshold = '9m';
    await el.updateComplete;
    await el.handleSave();
    expect(putBodies).toHaveLength(1);
    const hub1 = (putBodies[0].server as { hub: Record<string, unknown> }).hub;
    expect(hub1.stalled_threshold).toBe('9m');
    expect(hub1).not.toHaveProperty('auto_shutoff_exempt_projects');

    // Removing the space-containing chip sends only the remaining valid ID.
    const badTag = getExemptTags(el).find(
      (t) => t.getAttribute('data-exempt-project') === 'proj with spaces'
    )!;
    badTag.dispatchEvent(new Event('sl-remove'));
    await el.updateComplete;
    expect(el.hubAutoShutoffExemptProjects).toEqual(['proj-alpha']);

    await el.handleSave();
    expect(putBodies).toHaveLength(2);
    const hub2 = (putBodies[1].server as { hub: Record<string, unknown> }).hub;
    expect(hub2.auto_shutoff_exempt_projects).toEqual(['proj-alpha']);
  });

  it.each(['db', 'file'] as const)(
    'sends exact PUT payload when editing all 4 EOD shut-off fields (settings_tier=%s)',
    async (tier) => {
      const { el, putBodies } = await createPage(
        makeConfig({
          settings_tier: tier,
          section_metadata: { lifecycle: { source: 'db', revision: 7, origin: 'managed' } },
        })
      );

      const sw = getSwitch(el);
      sw.checked = true;
      sw.dispatchEvent(new Event('sl-change'));

      const timeInput = getTimeInput(el);
      timeInput.value = '17:30';
      timeInput.dispatchEvent(new Event('sl-input'));

      const tzPicker = getTimezonePicker(el);
      tzPicker.dispatchEvent(
        new CustomEvent<TimezoneChangeDetail>('timezone-change', {
          detail: { timezone: 'America/Edmonton' },
          bubbles: true,
          composed: true,
        })
      );

      await selectExemptProject(el, 'proj-alpha');
      await selectExemptProject(el, 'proj-beta');

      expect(getSaveButton(el).hasAttribute('disabled')).toBe(false);

      await el.handleSave();
      expect(putBodies).toHaveLength(1);
      const hub = (putBodies[0].server as { hub: Record<string, unknown> }).hub;
      expect(hub.auto_shutoff_enabled).toBe(true);
      expect(hub.auto_shutoff_time).toBe('17:30');
      expect(hub.auto_shutoff_timezone).toBe('America/Edmonton');
      expect(hub.auto_shutoff_exempt_projects).toEqual(['proj-alpha', 'proj-beta']);

      if (tier === 'db') {
        expect(putBodies[0].expected_revisions).toEqual({ lifecycle: 7 });
      }
    }
  );

  it.each(['db', 'file'] as const)(
    'omits untouched auto_shutoff_* fields on unrelated lifecycle saves and renders carried-forward invalid values as warnings without blocking Save (settings_tier=%s)',
    async (tier) => {
      const { el, putBodies } = await createPage(
        makeConfig({
          settings_tier: tier,
          server: {
            hub: {
              port: 9810,
              stalled_threshold: '5m',
              auto_shutoff_enabled: true,
              auto_shutoff_time: '',
              auto_shutoff_timezone: 'Not/A_Zone',
              auto_shutoff_exempt_projects: ['proj-deleted'],
            },
          },
        })
      );

      // Untouched carried-forward invalid EOD config renders as .hint.field-warning (not .field-error) and does not block Save.
      const timeWarn = el.shadowRoot!.querySelector(
        '[data-client-warning="server.hub.auto_shutoff_time"]'
      );
      const tzWarn = el.shadowRoot!.querySelector(
        '[data-client-warning="server.hub.auto_shutoff_timezone"]'
      );
      expect(timeWarn?.classList.contains('field-warning')).toBe(true);
      expect(tzWarn?.classList.contains('field-warning')).toBe(true);
      expect(
        el.shadowRoot!.querySelector('[data-client-error="server.hub.auto_shutoff_time"]')
      ).toBeNull();
      expect(getSaveButton(el).hasAttribute('disabled')).toBe(false);

      el.hubStalledThreshold = '12m';
      await el.updateComplete;
      await el.handleSave();

      expect(putBodies).toHaveLength(1);
      const hub = (putBodies[0].server as { hub: Record<string, unknown> }).hub;
      expect(hub.stalled_threshold).toBe('12m');
      expect(hub).not.toHaveProperty('auto_shutoff_enabled');
      expect(hub).not.toHaveProperty('auto_shutoff_time');
      expect(hub).not.toHaveProperty('auto_shutoff_timezone');
      expect(hub).not.toHaveProperty('auto_shutoff_exempt_projects');
    }
  );

  it.each(['db', 'file'] as const)(
    'clears exempt projects to [] via Clear all while omitting untouched sibling EOD fields (settings_tier=%s)',
    async (tier) => {
      const { el, putBodies } = await createPage(
        makeConfig({
          settings_tier: tier,
          server: {
            hub: {
              port: 9810,
              auto_shutoff_enabled: true,
              auto_shutoff_time: '17:00',
              auto_shutoff_timezone: 'UTC',
              auto_shutoff_exempt_projects: ['proj-alpha', 'proj-beta'],
            },
          },
        })
      );

      const clearBtn = el.shadowRoot!.querySelector(
        'sl-button[data-action="clear-exempt-projects"]'
      ) as HTMLElement;
      expect(clearBtn).not.toBeNull();
      clearBtn.click();
      await el.updateComplete;

      expect(getExemptTags(el)).toHaveLength(0);

      await el.handleSave();
      expect(putBodies).toHaveLength(1);
      const hub = (putBodies[0].server as { hub: Record<string, unknown> }).hub;
      expect(hub.auto_shutoff_exempt_projects).toEqual([]);
      expect(hub).not.toHaveProperty('auto_shutoff_enabled');
      expect(hub).not.toHaveProperty('auto_shutoff_time');
      expect(hub).not.toHaveProperty('auto_shutoff_timezone');
    }
  );

  it.each(['db', 'file'] as const)(
    'disabling EOD shut-off allows clearing time and timezone to empty strings (settings_tier=%s)',
    async (tier) => {
      const { el, putBodies } = await createPage(
        makeConfig({
          settings_tier: tier,
          server: {
            hub: {
              port: 9810,
              auto_shutoff_enabled: true,
              auto_shutoff_time: '17:00',
              auto_shutoff_timezone: 'America/Edmonton',
              auto_shutoff_exempt_projects: [],
            },
          },
        })
      );

      const sw = getSwitch(el);
      sw.checked = false;
      sw.dispatchEvent(new Event('sl-change'));

      const timeInput = getTimeInput(el);
      timeInput.value = '';
      timeInput.dispatchEvent(new Event('sl-clear'));

      const tzPicker = getTimezonePicker(el);
      tzPicker.dispatchEvent(
        new CustomEvent<TimezoneChangeDetail>('timezone-change', {
          detail: { timezone: '' },
          bubbles: true,
          composed: true,
        })
      );
      await el.updateComplete;

      expect(getSaveButton(el).hasAttribute('disabled')).toBe(false);
      await el.handleSave();
      expect(putBodies).toHaveLength(1);
      const hub = (putBodies[0].server as { hub: Record<string, unknown> }).hub;
      expect(hub.auto_shutoff_enabled).toBe(false);
      expect(hub.auto_shutoff_time).toBe('');
      expect(hub.auto_shutoff_timezone).toBe('');
    }
  );

  it('Reset reloads server config, restores sl-input .value, and clears dirty state', async () => {
    const { el } = await createPage(
      makeConfig({
        settings_tier: 'db',
        server: {
          hub: {
            port: 9810,
            auto_shutoff_enabled: true,
            auto_shutoff_time: '17:00',
            auto_shutoff_timezone: 'UTC',
            auto_shutoff_exempt_projects: ['proj-alpha'],
          },
        },
      })
    );

    const timeInput = getTimeInput(el);
    timeInput.value = '21:15';
    timeInput.dispatchEvent(new Event('sl-input'));
    await selectExemptProject(el, 'proj-beta');
    expect(el.buildSavePayload().server).toBeDefined();

    // Reset reloads from server and re-baselines dirty tracking.
    getActionButton(el, 'Reset').click();
    await vi.waitFor(() => {
      expect(el.loading).toBe(false);
      expect(el.hubAutoShutoffTime).toBe('17:00');
    });
    await el.updateComplete;

    expect(getTimeInput(el).value).toBe('17:00');
    expect(el.hubAutoShutoffExemptProjects).toEqual(['proj-alpha']);
    expect(el.buildSavePayload().server).toBeUndefined();
  });

  it('renders env-override badges, running-value lines, and superseded badges for all 4 auto_shutoff_* keys', async () => {
    const keys = [
      'server.hub.auto_shutoff_enabled',
      'server.hub.auto_shutoff_time',
      'server.hub.auto_shutoff_timezone',
      'server.hub.auto_shutoff_exempt_projects',
    ];
    const { el } = await createPage(
      makeConfig({
        settings_tier: 'db',
        env_overrides: keys,
        running_values: {
          'server.hub.auto_shutoff_enabled': { value: true, source: 'flag' },
          'server.hub.auto_shutoff_time': { value: '19:00', source: 'flag' },
          'server.hub.auto_shutoff_timezone': { value: 'UTC', source: 'flag' },
          'server.hub.auto_shutoff_exempt_projects': { value: ['proj-alpha'], source: 'flag' },
        },
        superseded_keys: {
          lifecycle: [
            { key: 'server.hub.auto_shutoff_enabled', source: 'seed_env' },
            { key: 'server.hub.auto_shutoff_time', source: 'yaml' },
            { key: 'server.hub.auto_shutoff_timezone', source: 'yaml' },
            { key: 'server.hub.auto_shutoff_exempt_projects', source: 'seed_env' },
          ],
        },
        server: {
          hub: {
            port: 9810,
            auto_shutoff_enabled: true,
            auto_shutoff_time: '17:00',
            auto_shutoff_timezone: 'America/Edmonton',
            auto_shutoff_exempt_projects: ['proj-beta'],
          },
        },
      })
    );

    const subsection = el.shadowRoot!.querySelector('[data-testid="auto-shutoff-subsection"]')!;
    expect(subsection.querySelectorAll('.env-badge')).toHaveLength(4);
    expect(subsection.querySelectorAll('.running-value-in-effect')).toHaveLength(4);
    expect(subsection.querySelectorAll('.superseded-badge')).toHaveLength(4);
    expect(norm(subsection.textContent)).toContain('19:00');
    const supersededPanel = norm(el.shadowRoot!.querySelector('.superseded-panel')?.textContent);
    expect(supersededPanel).toContain('Automatic End-of-Day Shut-off');
    expect(supersededPanel).toContain('End-of-Day Shut-off Time');
    expect(supersededPanel).toContain('End-of-Day Shut-off Timezone');
    expect(supersededPanel).toContain('End-of-Day Shut-off Exempt Projects');
  });

  it('shows .field-error inline client validation and disables Save when enabling without time/timezone or with invalid values', async () => {
    const { el } = await createPage(makeConfig({ settings_tier: 'db' }));

    // Enable without time or timezone.
    const sw = getSwitch(el);
    sw.checked = true;
    sw.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;

    const timeErr = el.shadowRoot!.querySelector(
      '[data-client-error="server.hub.auto_shutoff_time"]'
    );
    const tzErr = el.shadowRoot!.querySelector(
      '[data-client-error="server.hub.auto_shutoff_timezone"]'
    );
    expect(timeErr?.classList.contains('field-error')).toBe(true);
    expect(tzErr?.classList.contains('field-error')).toBe(true);
    expect(norm(timeErr?.textContent)).toMatch(/required/i);
    expect(norm(tzErr?.textContent)).toMatch(/required/i);
    expect(getSaveButton(el).hasAttribute('disabled')).toBe(true);

    // Enter invalid 24h time ("5:00") and non-portable timezone ("Local").
    const timeInput = getTimeInput(el);
    timeInput.value = '5:00';
    timeInput.dispatchEvent(new Event('sl-input'));

    const tzPicker = getTimezonePicker(el);
    tzPicker.dispatchEvent(
      new CustomEvent<TimezoneChangeDetail>('timezone-change', {
        detail: { timezone: 'Local' },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;

    expect(
      norm(
        el.shadowRoot!.querySelector('[data-client-error="server.hub.auto_shutoff_time"]')
          ?.textContent
      )
    ).toContain('HH:MM');
    expect(
      norm(
        el.shadowRoot!.querySelector('[data-client-error="server.hub.auto_shutoff_timezone"]')
          ?.textContent
      )
    ).toContain('Local');
    expect(getSaveButton(el).hasAttribute('disabled')).toBe(true);

    // Fix both to valid values -> errors disappear and Save unlocks.
    timeInput.value = '17:00';
    timeInput.dispatchEvent(new Event('sl-input'));
    tzPicker.dispatchEvent(
      new CustomEvent<TimezoneChangeDetail>('timezone-change', {
        detail: { timezone: 'America/Edmonton' },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;

    expect(
      el.shadowRoot!.querySelector('[data-client-error="server.hub.auto_shutoff_time"]')
    ).toBeNull();
    expect(
      el.shadowRoot!.querySelector('[data-client-error="server.hub.auto_shutoff_timezone"]')
    ).toBeNull();
    expect(getSaveButton(el).hasAttribute('disabled')).toBe(false);
  });

  it('displays nested writeSettingsValidation HTTP 422 field errors including indexed auto_shutoff_exempt_projects.0', async () => {
    const { el } = await createPage(makeConfig({ settings_tier: 'db' }), {
      onPut: () => ({
        status: 422,
        body: {
          error: {
            code: 'validation_error',
            message:
              'server.hub.auto_shutoff_time: auto_shutoff_time is required when auto_shutoff_enabled is true',
            details: {
              field: 'server.hub.auto_shutoff_time',
              errors: [
                {
                  section: 'lifecycle',
                  field: 'server.hub.auto_shutoff_time',
                  path: 'auto_shutoff_time',
                  message: 'auto_shutoff_time is required when auto_shutoff_enabled is true',
                },
                {
                  section: 'lifecycle',
                  field: 'server.hub.auto_shutoff_timezone',
                  path: 'auto_shutoff_timezone',
                  message: 'auto_shutoff_timezone is required when auto_shutoff_enabled is true',
                },
                {
                  section: 'lifecycle',
                  field: 'server.hub.auto_shutoff_exempt_projects.0',
                  path: 'auto_shutoff_exempt_projects.0',
                  message:
                    'auto_shutoff_exempt_projects entries must not contain leading or trailing whitespace',
                },
              ],
            },
          },
        },
      }),
    });

    el.hubAutoShutoffEnabled = true;
    await el.updateComplete;
    await el.handleSave();
    await el.updateComplete;

    const timeServerErr = el.shadowRoot!.querySelector(
      '[data-field-error="server.hub.auto_shutoff_time"]'
    );
    const tzServerErr = el.shadowRoot!.querySelector(
      '[data-field-error="server.hub.auto_shutoff_timezone"]'
    );
    const exemptServerErr = el.shadowRoot!.querySelector(
      '[data-field-error="server.hub.auto_shutoff_exempt_projects"]'
    );
    expect(norm(timeServerErr?.textContent)).toContain(
      'auto_shutoff_time is required when auto_shutoff_enabled is true'
    );
    expect(norm(tzServerErr?.textContent)).toContain(
      'auto_shutoff_timezone is required when auto_shutoff_enabled is true'
    );
    expect(norm(exemptServerErr?.textContent)).toContain(
      'auto_shutoff_exempt_projects entries must not contain leading or trailing whitespace'
    );
  });

  describe('experiment gating (hub.auto_shutoff)', () => {
    it('hides controls and skips paginated project loading when hub.auto_shutoff is off and setting is disabled', async () => {
      setFeatureFlag(AUTO_SHUTOFF_FLAG, false);
      const { el, projectUrls } = await createPage(makeConfig({ settings_tier: 'db' }), {
        waitForProjects: false,
      });

      expect(el.shadowRoot!.querySelector('[data-testid="auto-shutoff-subsection"]')).toBeNull();
      expect(el.shadowRoot!.querySelector('[data-auto-shutoff-mismatch]')).toBeNull();
      expect(projectUrls.filter((u) => u.includes('limit=200'))).toEqual([]);
      expect(el.availableProjectsLoaded).toBe(false);
    });

    it('shows mismatch warning banner with Experiments tab switch and direct disable button (no /admin/experiments 404 link)', async () => {
      setFeatureFlag(AUTO_SHUTOFF_FLAG, false);
      let storedEnabled = true;
      const liveConfig = (): Record<string, unknown> =>
        makeConfig({
          settings_tier: 'db',
          server: {
            hub: {
              port: 9810,
              auto_shutoff_enabled: storedEnabled,
              auto_shutoff_time: '17:00',
              auto_shutoff_timezone: 'America/Edmonton',
              auto_shutoff_exempt_projects: ['proj-alpha'],
            },
          },
        });
      const mock = makeFetchHandler(liveConfig(), {
        onPut: (body) => {
          const hub = (body.server as Record<string, unknown> | undefined)?.hub as
            | Record<string, unknown>
            | undefined;
          if (hub && hub.auto_shutoff_enabled === false) {
            storedEnabled = false;
          }
          return {
            status: 200,
            body: { config: liveConfig(), reload: { applied: ['lifecycle'], applied_keys: [] } },
          };
        },
      });
      const dynamicHandler = (
        url: string | URL | Request,
        init?: RequestInit
      ): Promise<Response> => {
        const rawUrl =
          typeof url === 'string' ? url : url instanceof URL ? url.toString() : url.url;
        if (
          (!init?.method || init.method === 'GET') &&
          rawUrl.includes('/api/v1/admin/server-config') &&
          !rawUrl.includes('/schema')
        ) {
          return jsonResponse(liveConfig());
        }
        return mock.handler(url, init);
      };
      vi.stubGlobal('fetch', vi.fn(dynamicHandler));
      const el = document.createElement(
        'scion-page-admin-operations-settings'
      ) as unknown as PageElement;
      el.pageData = { user: { id: 'admin-1' } };
      document.body.appendChild(el);
      element = el;
      await vi.waitFor(() => {
        expect(el.loading).toBe(false);
        expect(el.shadowRoot!.querySelector('[data-open-experiments-tab]')).not.toBeNull();
      });
      await el.updateComplete;

      expect(el.shadowRoot!.querySelector('[data-testid="auto-shutoff-subsection"]')).toBeNull();
      const banner = el.shadowRoot!.querySelector('[data-auto-shutoff-mismatch]');
      expect(banner).not.toBeNull();
      expect(norm(banner?.textContent)).toContain('server.hub.auto_shutoff_enabled');
      expect(norm(banner?.textContent)).toContain(AUTO_SHUTOFF_FLAG);
      // Must NOT link to nonexistent /admin/experiments SPA route.
      expect(banner!.querySelector('a[href="/admin/experiments"]')).toBeNull();
      expect(mock.projectUrls.filter((u) => u.includes('limit=200'))).toEqual([]);
      expect(el.availableProjectsLoaded).toBe(false);

      // Clicking "Open Experiments tab" switches activeTab to 'experiments'.
      const openTabBtn = banner!.querySelector('[data-open-experiments-tab]') as HTMLElement;
      expect(openTabBtn).not.toBeNull();
      openTabBtn.click();
      await el.updateComplete;
      expect(el.activeTab).toBe('experiments');

      // Switch back to lifecycle tab and click "Disable automatic shut-off".
      el.activeTab = 'lifecycle';
      await el.updateComplete;
      const disableBtn = el.shadowRoot!.querySelector('[data-disable-auto-shutoff]') as HTMLElement;
      expect(disableBtn).not.toBeNull();
      disableBtn.click();
      await vi.waitFor(() => {
        expect(mock.putBodies).toHaveLength(1);
        expect(el.shadowRoot!.querySelector('[data-auto-shutoff-mismatch]')).toBeNull();
      });

      const sentHub = (mock.putBodies[0].server as Record<string, unknown>).hub as Record<
        string,
        unknown
      >;
      expect(sentHub).toEqual({ auto_shutoff_enabled: false });
    });

    it('resets unsaved EOD edits when hub.auto_shutoff toggles off so unrelated saves do not leak auto_shutoff_* or trigger bogus mismatch banner', async () => {
      const { el, putBodies } = await createPage(makeConfig({ settings_tier: 'db' }));

      // Make unsaved edits while experiment is ON.
      const sw = getSwitch(el);
      sw.checked = true;
      sw.dispatchEvent(new Event('sl-change'));
      const timeInput = getTimeInput(el);
      timeInput.value = '18:00';
      timeInput.dispatchEvent(new Event('sl-input'));
      const tzPicker = getTimezonePicker(el);
      tzPicker.dispatchEvent(
        new CustomEvent<TimezoneChangeDetail>('timezone-change', {
          detail: { timezone: 'UTC' },
          bubbles: true,
          composed: true,
        })
      );
      await selectExemptProject(el, 'proj-alpha');
      await el.updateComplete;
      expect(el.hubAutoShutoffEnabled).toBe(true);

      // Toggle experiment OFF mid-session before saving.
      setFeatureFlag(AUTO_SHUTOFF_FLAG, false);
      await el.updateComplete;

      // Unsaved edits must be reset, controls hidden, and NO bogus mismatch
      // banner shown (stored auto_shutoff_enabled is still false).
      expect(el.hubAutoShutoffEnabled).toBe(false);
      expect(el.hubAutoShutoffTime).toBe('');
      expect(el.hubAutoShutoffTimezone).toBe('');
      expect(el.hubAutoShutoffExemptProjects).toEqual([]);
      expect(el.shadowRoot!.querySelector('[data-testid="auto-shutoff-subsection"]')).toBeNull();
      expect(el.shadowRoot!.querySelector('[data-auto-shutoff-mismatch]')).toBeNull();

      // Saving an unrelated lifecycle field must NOT leak any auto_shutoff_* keys.
      el.hubStalledThreshold = '10m';
      await el.updateComplete;
      await el.handleSave();

      expect(putBodies).toHaveLength(1);
      const sentHub = (putBodies[0].server as Record<string, unknown>).hub as Record<
        string,
        unknown
      >;
      expect(sentHub.stalled_threshold).toBe('10m');
      expect(sentHub).not.toHaveProperty('auto_shutoff_enabled');
      expect(sentHub).not.toHaveProperty('auto_shutoff_time');
      expect(sentHub).not.toHaveProperty('auto_shutoff_timezone');
      expect(sentHub).not.toHaveProperty('auto_shutoff_exempt_projects');
    });

    it('reveals controls and loads /api/v1/projects when hub.auto_shutoff toggles on dynamically', async () => {
      setFeatureFlag(AUTO_SHUTOFF_FLAG, false);
      const { el, projectUrls } = await createPage(makeConfig({ settings_tier: 'db' }), {
        waitForProjects: false,
      });

      expect(el.shadowRoot!.querySelector('[data-testid="auto-shutoff-subsection"]')).toBeNull();
      expect(projectUrls.filter((u) => u.includes('limit=200'))).toEqual([]);

      setFeatureFlag(AUTO_SHUTOFF_FLAG, true);
      await vi.waitFor(() => {
        expect(el.availableProjectsLoaded).toBe(true);
      });
      await el.updateComplete;

      expect(
        el.shadowRoot!.querySelector('[data-testid="auto-shutoff-subsection"]')
      ).not.toBeNull();
      expect(projectUrls.filter((u) => u.includes('limit=200'))).toEqual([
        '/api/v1/projects?limit=200',
      ]);
    });
  });
});
