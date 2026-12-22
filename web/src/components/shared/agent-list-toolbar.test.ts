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
 * Agent list single-row toolbar tests (ptone/scion#12509):
 * - Status selector set: All, Running, Suspended, Waiting (Stopping, Stopped, Error removed)
 * - Single-row control order on list, card (grid), and graph views on both pages
 * - Display menu contents per view and unified Reset defaults (columns, expansion, compactness, colored icons)
 * - Saved status filter migration for removed phases falling back to All
 */

import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import type { Agent, PageData } from '../../shared/types.js';
import type { ScionPageAgents } from '../pages/agents.js';
import type { ScionPageProjectDetail } from '../pages/project-detail.js';
import {
  AGENT_COLUMNS_STORAGE_KEY,
  PROJECT_AGENT_COLUMNS_STORAGE_KEY,
} from '../../shared/agent-columns.js';
import { stateManager } from '../../client/state.js';
import {
  getActiveStatusSegment,
  migrateSavedAgentPhaseFilter,
  statusSegmentQueryUpdates,
} from './agent-list-toolbar.js';

vi.mock('../../client/navigation.js', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../client/navigation.js')>();
  return {
    ...actual,
    navigateTo: vi.fn(),
    replaceSearch: vi.fn(),
  };
});

class FakeEventSource {
  static CONNECTING = 0;
  static OPEN = 1;
  static CLOSED = 2;
  readyState = 1;
  set onopen(fn: ((ev: Event) => void) | null) {
    if (fn) queueMicrotask(() => fn(new Event('open')));
  }
  addEventListener(type: string, listener: EventListenerOrEventListenerObject): void {
    if (type === 'open') {
      queueMicrotask(() => {
        if (typeof listener === 'function') listener(new Event('open'));
        else listener.handleEvent(new Event('open'));
      });
    }
  }
  removeEventListener(): void {}
  close(): void {
    this.readyState = 2;
  }
}

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function requestUrl(input: RequestInfo | URL): string {
  if (typeof input === 'string') return input;
  if (input instanceof URL) return input.pathname + input.search;
  return input.url;
}

function makeAgent(overrides: Partial<Agent> = {}): Agent {
  return {
    id: 'agent-1',
    name: 'worker-alpha',
    slug: 'worker-alpha',
    projectId: 'proj-1',
    project: 'Alpha',
    template: 'developer',
    runtimeBrokerId: 'broker-1',
    runtimeBrokerName: 'local-docker',
    phase: 'running',
    activity: 'working',
    suspendPolicy: 'auto',
    updated: '2026-11-27T21:00:00Z',
    taskSummary: 'Toolbar cleanup',
    _capabilities: { actions: ['read', 'update', 'lifecycle', 'delete', 'attach'] },
    ...overrides,
  };
}

function statusLabels(root: ShadowRoot): string[] {
  return Array.from(root.querySelectorAll('.status-toggle button')).map(
    (b) => b.textContent?.trim() ?? ''
  );
}

function toolbarControlOrder(root: ShadowRoot): string[] {
  const bar = root.querySelector('[data-testid="agent-list-toolbar"]');
  if (!bar) return [];
  return Array.from(bar.children).map((el) => {
    if (el.classList.contains('status-toggle')) return 'status';
    if (el.tagName.toLowerCase() === 'scion-filter-box') return 'filter';
    if (el.classList.contains('toolbar-sort')) return 'sort';
    if (el.tagName.toLowerCase() === 'scion-view-toggle') return 'view';
    if (el.classList.contains('agent-options')) return 'display';
    if (el.classList.contains('toolbar-stop-all')) return 'stop-all';
    return el.tagName.toLowerCase();
  });
}

async function openDisplayMenu(
  el: HTMLElement & { updateComplete: Promise<boolean> }
): Promise<Element> {
  el.shadowRoot!.querySelector('.agent-options')!.dispatchEvent(new CustomEvent('sl-show'));
  await el.updateComplete;
  return el.shadowRoot!.querySelector('.agent-options sl-menu')!;
}

function dispatchMenuSelect(menu: Element, value: string): void {
  menu.dispatchEvent(
    new CustomEvent('sl-select', {
      detail: { item: { value } },
      bubbles: true,
      composed: true,
    })
  );
}

describe('agent-list-toolbar helpers', () => {
  it('migrates kept phases and falls back to null (All) for removed or unknown phases', () => {
    expect(migrateSavedAgentPhaseFilter('running')).toBe('running');
    expect(migrateSavedAgentPhaseFilter('suspended')).toBe('suspended');
    expect(migrateSavedAgentPhaseFilter('stopping')).toBeNull();
    expect(migrateSavedAgentPhaseFilter('stopped')).toBeNull();
    expect(migrateSavedAgentPhaseFilter('error')).toBeNull();
    expect(migrateSavedAgentPhaseFilter('unknown')).toBeNull();
    expect(migrateSavedAgentPhaseFilter(null)).toBeNull();
  });

  it('computes active status segment including null for text-only removed phases', () => {
    expect(getActiveStatusSegment('', false)).toBe('all');
    expect(getActiveStatusSegment('running', false)).toBe('running');
    expect(getActiveStatusSegment('suspended', false)).toBe('suspended');
    expect(getActiveStatusSegment('', true)).toBe('waiting');
    expect(getActiveStatusSegment('stopped', false)).toBeNull();
    expect(getActiveStatusSegment('stopping', false)).toBeNull();
    expect(getActiveStatusSegment('error', false)).toBeNull();
    expect(getActiveStatusSegment(null, false)).toBeNull();
  });

  it('computes mutually exclusive query updates for status segments', () => {
    expect(statusSegmentQueryUpdates('running', false)).toEqual([['phase', 'running']]);
    expect(statusSegmentQueryUpdates('running', true)).toEqual([
      ['activity', ''],
      ['phase', 'running'],
    ]);
    expect(statusSegmentQueryUpdates('waiting', false)).toEqual([
      ['phase', ''],
      ['activity', 'waiting_for_input'],
    ]);
    expect(statusSegmentQueryUpdates('waiting', true)).toEqual([['activity', '']]);
    expect(statusSegmentQueryUpdates('all', true)).toEqual([
      ['phase', ''],
      ['activity', ''],
    ]);
  });
});

describe('Hub-wide agents page toolbar (scion-page-agents)', () => {
  beforeAll(async () => {
    await import('../pages/agents.js');
  });

  beforeEach(() => {
    localStorage.clear();
    window.history.pushState({}, '', '/agents');
    vi.stubGlobal('EventSource', FakeEventSource);
    stateManager.setScope({ type: 'project', projectId: 'reset' });
    stateManager.setScope({ type: 'dashboard' });

    const agents = [
      makeAgent({ id: 'a-run', name: 'runner', phase: 'running', activity: 'working' }),
      makeAgent({ id: 'a-wait', name: 'waiter', phase: 'running', activity: 'waiting_for_input' }),
      makeAgent({ id: 'a-susp', name: 'sleeper', phase: 'suspended', activity: 'idle' }),
      makeAgent({ id: 'a-stop', name: 'stopper', phase: 'stopped', activity: 'idle' }),
    ];
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          jsonResponse({
            agents,
            totalCount: agents.length,
            complete: true,
            stats: { total: agents.length, running: 2 },
            _capabilities: { actions: ['read', 'create', 'stop_all'] },
          })
        )
      )
    );
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    document.body.innerHTML = '';
    localStorage.clear();
  });

  async function mountAgents(view: 'list' | 'grid' | 'graph' = 'list'): Promise<ScionPageAgents> {
    localStorage.setItem('scion-view-agents', view);
    const el = document.createElement('scion-page-agents') as ScionPageAgents;
    el.pageData = {
      path: '/agents',
      title: 'Agents',
      user: { id: 'u1', email: 'dev@example.com', name: 'Dev', role: 'admin' },
    } as PageData;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="agent-list-toolbar"]')).not.toBeNull();
      expect(el.shadowRoot?.querySelector('.agents-initial-loading')).toBeNull();
    });
    return el;
  }

  it('renders single-row toolbar in exact order across list, card, and graph views', async () => {
    const listEl = await mountAgents('list');
    expect(statusLabels(listEl.shadowRoot!)).toEqual(['All', 'Running', 'Suspended', 'Waiting']);
    expect(toolbarControlOrder(listEl.shadowRoot!)).toEqual([
      'status',
      'filter',
      'view',
      'display',
      'stop-all',
    ]);
    // Header actions should not duplicate view toggle, Display, or Stop All
    expect(listEl.shadowRoot!.querySelector('.header-actions scion-view-toggle')).toBeNull();
    expect(listEl.shadowRoot!.querySelector('.header-actions .agent-options')).toBeNull();
    listEl.remove();

    const gridEl = await mountAgents('grid');
    expect(toolbarControlOrder(gridEl.shadowRoot!)).toEqual([
      'status',
      'filter',
      'sort',
      'view',
      'display',
      'stop-all',
    ]);
    gridEl.remove();

    const graphEl = await mountAgents('graph');
    expect(toolbarControlOrder(graphEl.shadowRoot!)).toEqual([
      'status',
      'filter',
      'view',
      'stop-all',
    ]);
  });

  it('switches between All, Running, Suspended, and Waiting in the single segmented set', async () => {
    const el = await mountAgents('list');
    const root = el.shadowRoot!;
    const btn = (label: string): HTMLButtonElement =>
      Array.from(root.querySelectorAll<HTMLButtonElement>('.status-toggle button')).find(
        (b) => b.textContent?.trim() === label
      )!;
    const box = (): HTMLElement & { value: string } =>
      root.querySelector('scion-filter-box') as HTMLElement & { value: string };

    expect(btn('All').getAttribute('aria-pressed')).toBe('true');

    btn('Suspended').click();
    await el.updateComplete;
    expect(box().value).toBe('phase:suspended');
    expect(btn('Suspended').getAttribute('aria-pressed')).toBe('true');
    expect(btn('All').getAttribute('aria-pressed')).toBe('false');

    // Clicking Waiting clears phase:suspended and sets activity:waiting_for_input
    btn('Waiting').click();
    await el.updateComplete;
    expect(box().value).toBe('activity:waiting_for_input');
    expect(btn('Waiting').getAttribute('aria-pressed')).toBe('true');
    expect(btn('Suspended').getAttribute('aria-pressed')).toBe('false');

    // Clicking Waiting again toggles back to All
    btn('Waiting').click();
    await el.updateComplete;
    expect(box().value).toBe('');
    expect(btn('All').getAttribute('aria-pressed')).toBe('true');
  });

  it('folds Columns into Display in list view, omits them in card view, and resets all display settings together', async () => {
    const el = await mountAgents('list');
    const root = el.shadowRoot!;
    expect(root.querySelector('.agent-options sl-menu')).toBeNull();
    const menu = await openDisplayMenu(el);

    expect(root.querySelector('[data-testid="display-toggle-compact"]')).not.toBeNull();
    expect(root.querySelector('[data-testid="display-toggle-colors"]')).not.toBeNull();
    expect(root.querySelector('[data-testid="display-toggle-expanded"]')).toBeNull();
    expect(root.querySelector('[data-testid="column-toggle-task"]')).not.toBeNull();
    expect(
      root.querySelector('[data-testid="display-reset-defaults"]')?.hasAttribute('disabled')
    ).toBe(true);

    // Change compact, colors, and columns
    dispatchMenuSelect(menu, 'compact');
    dispatchMenuSelect(menu, 'colors');
    dispatchMenuSelect(menu, 'column:task');
    await el.updateComplete;

    expect(localStorage.getItem('scion-agent-compact')).toBe('false');
    expect(localStorage.getItem('scion-agent-colors')).toBe('false');
    expect(localStorage.getItem(AGENT_COLUMNS_STORAGE_KEY)).toBe(JSON.stringify({ hidden: [] }));
    expect(
      root.querySelector('[data-testid="display-reset-defaults"]')?.hasAttribute('disabled')
    ).toBe(false);

    // One Reset defaults restores all settings
    dispatchMenuSelect(menu, '__reset__');
    await el.updateComplete;

    expect(localStorage.getItem('scion-agent-compact')).toBeNull();
    expect(localStorage.getItem('scion-agent-colors')).toBeNull();
    expect(localStorage.getItem(AGENT_COLUMNS_STORAGE_KEY)).toBeNull();
    expect(
      root.querySelector('[data-testid="display-toggle-compact"]')?.hasAttribute('checked')
    ).toBe(true);
    expect(
      root.querySelector('[data-testid="display-toggle-colors"]')?.hasAttribute('checked')
    ).toBe(true);
    expect(root.querySelector('[data-testid="column-toggle-task"]')?.hasAttribute('checked')).toBe(
      false
    );
    expect(
      root.querySelector('[data-testid="display-reset-defaults"]')?.hasAttribute('disabled')
    ).toBe(true);
    el.remove();

    // Card view omits compact and columns, and keeps Reset defaults consistent with all display settings
    localStorage.setItem('scion-agent-compact', 'false');
    const gridEl = await mountAgents('grid');
    const gridMenu = await openDisplayMenu(gridEl);
    expect(gridEl.shadowRoot!.querySelector('[data-testid="display-toggle-compact"]')).toBeNull();
    expect(gridEl.shadowRoot!.querySelector('[data-testid="column-toggle-task"]')).toBeNull();
    expect(
      gridEl.shadowRoot!.querySelector('[data-testid="display-toggle-colors"]')
    ).not.toBeNull();
    const gridReset = gridEl.shadowRoot!.querySelector('[data-testid="display-reset-defaults"]');
    expect(gridReset?.hasAttribute('disabled')).toBe(false);
    dispatchMenuSelect(gridMenu, '__reset__');
    await gridEl.updateComplete;
    expect(localStorage.getItem('scion-agent-compact')).toBeNull();
    expect(gridReset?.hasAttribute('disabled')).toBe(true);
  });

  it.each(['stopped', 'stopping', 'error'])(
    'migrates a removed saved phase (%s) to All and clears storage',
    async (removedPhase) => {
      localStorage.setItem('scion-filter-agents-phase', removedPhase);
      const el = await mountAgents('list');
      expect(localStorage.getItem('scion-filter-agents-phase')).toBeNull();
      const box = el.shadowRoot!.querySelector('scion-filter-box') as HTMLElement & {
        value: string;
      };
      expect(box.value).toBe('');
      const active = el.shadowRoot!.querySelector('.status-toggle button.active');
      expect(active?.textContent?.trim()).toBe('All');
    }
  );
});

describe('Project agents toolbar (scion-page-project-detail)', () => {
  beforeAll(async () => {
    await import('../pages/project-detail.js');
  });

  beforeEach(() => {
    localStorage.clear();
    window.history.pushState({}, '', '/projects/proj-1');
    vi.stubGlobal('EventSource', FakeEventSource);
    stateManager.setScope({ type: 'project', projectId: 'proj-1' });

    const agents = [
      makeAgent({ id: 'a-run', name: 'runner', phase: 'running', activity: 'working' }),
      makeAgent({ id: 'a-susp', name: 'sleeper', phase: 'suspended', activity: 'idle' }),
    ];
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL): Promise<Response> => {
        const url = requestUrl(input);
        if (url.includes('/api/v1/projects/proj-1/agents')) {
          return Promise.resolve(
            jsonResponse({
              agents,
              totalCount: agents.length,
              complete: true,
              stats: { total: agents.length, running: 1 },
              _capabilities: { actions: ['read', 'create', 'stop_all'] },
            })
          );
        }
        if (url.endsWith('/api/v1/projects/proj-1')) {
          return Promise.resolve(
            jsonResponse({
              id: 'proj-1',
              name: 'Alpha',
              slug: 'alpha',
              status: 'active',
              _capabilities: { actions: ['read', 'update'] },
            })
          );
        }
        return Promise.resolve(jsonResponse({}));
      })
    );
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    document.body.innerHTML = '';
    localStorage.clear();
  });

  async function mountProject(
    view: 'list' | 'grid' | 'graph' = 'list'
  ): Promise<ScionPageProjectDetail> {
    localStorage.setItem('scion-view-project-agents', view);
    const el = document.createElement('scion-page-project-detail') as ScionPageProjectDetail;
    el.pageData = {
      path: '/projects/proj-1',
      title: 'Alpha',
      user: { id: 'u1', email: 'dev@example.com', name: 'Dev', role: 'admin' },
    } as PageData;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="agent-list-toolbar"]')).not.toBeNull();
      expect(el.shadowRoot?.querySelector('.agents-initial-loading')).toBeNull();
    });
    return el;
  }

  it('matches the single-row toolbar layout on list, card, and graph views', async () => {
    const listEl = await mountProject('list');
    expect(statusLabels(listEl.shadowRoot!)).toEqual(['All', 'Running', 'Suspended', 'Waiting']);
    expect(toolbarControlOrder(listEl.shadowRoot!)).toEqual([
      'status',
      'filter',
      'view',
      'display',
      'stop-all',
    ]);
    // Standalone header controls and expand button are removed
    expect(listEl.shadowRoot!.querySelector('.section-header .agent-view-actions')).toBeNull();
    expect(listEl.shadowRoot!.querySelector('.agents-expand-toggle')).toBeNull();
    listEl.remove();

    const gridEl = await mountProject('grid');
    expect(toolbarControlOrder(gridEl.shadowRoot!)).toEqual([
      'status',
      'filter',
      'sort',
      'view',
      'display',
      'stop-all',
    ]);
    gridEl.remove();

    const graphEl = await mountProject('graph');
    expect(toolbarControlOrder(graphEl.shadowRoot!)).toEqual([
      'status',
      'filter',
      'view',
      'stop-all',
    ]);
  });

  it('folds Columns and Expand agents into Display and resets all four settings together', async () => {
    const el = await mountProject('list');
    const root = el.shadowRoot!;
    expect(root.querySelector('.agent-options sl-menu')).toBeNull();
    const menu = await openDisplayMenu(el);

    expect(root.querySelector('[data-testid="display-toggle-compact"]')).not.toBeNull();
    expect(root.querySelector('[data-testid="display-toggle-colors"]')).not.toBeNull();
    expect(root.querySelector('[data-testid="display-toggle-expanded"]')).not.toBeNull();
    expect(root.querySelector('[data-testid="column-toggle-broker"]')).not.toBeNull();
    expect(
      root.querySelector('[data-testid="display-reset-defaults"]')?.hasAttribute('disabled')
    ).toBe(true);

    // Toggle all four display settings away from defaults
    dispatchMenuSelect(menu, 'compact');
    dispatchMenuSelect(menu, 'colors');
    dispatchMenuSelect(menu, 'expanded');
    dispatchMenuSelect(menu, 'column:broker');
    await el.updateComplete;

    expect(localStorage.getItem('scion-agent-compact')).toBe('false');
    expect(localStorage.getItem('scion-agent-colors')).toBe('false');
    expect(localStorage.getItem('scion-project-agents-expanded')).toBe('true');
    expect(localStorage.getItem(PROJECT_AGENT_COLUMNS_STORAGE_KEY)).toBe(
      JSON.stringify({ hidden: ['task'] })
    );
    expect(
      root.querySelector('.agent-table-container')?.classList.contains('agents-collapsed')
    ).toBe(false);
    expect(
      root.querySelector('[data-testid="display-reset-defaults"]')?.hasAttribute('disabled')
    ).toBe(false);

    // Single Reset defaults restores columns, expansion, compactness, and colored icons
    dispatchMenuSelect(menu, '__reset__');
    await el.updateComplete;

    expect(localStorage.getItem('scion-agent-compact')).toBeNull();
    expect(localStorage.getItem('scion-agent-colors')).toBeNull();
    expect(localStorage.getItem('scion-project-agents-expanded')).toBeNull();
    expect(localStorage.getItem(PROJECT_AGENT_COLUMNS_STORAGE_KEY)).toBeNull();
    expect(
      root.querySelector('.agent-table-container')?.classList.contains('agents-collapsed')
    ).toBe(true);
    expect(
      root.querySelector('[data-testid="display-toggle-expanded"]')?.hasAttribute('checked')
    ).toBe(false);
    expect(
      root.querySelector('[data-testid="display-reset-defaults"]')?.hasAttribute('disabled')
    ).toBe(true);
    el.remove();

    // Card view keeps Colored icons + Expand agents + Reset defaults, omits Compact + Columns
    const gridEl = await mountProject('grid');
    await openDisplayMenu(gridEl);
    expect(gridEl.shadowRoot!.querySelector('[data-testid="display-toggle-compact"]')).toBeNull();
    expect(gridEl.shadowRoot!.querySelector('[data-testid="column-toggle-broker"]')).toBeNull();
    expect(
      gridEl.shadowRoot!.querySelector('[data-testid="display-toggle-colors"]')
    ).not.toBeNull();
    expect(
      gridEl.shadowRoot!.querySelector('[data-testid="display-toggle-expanded"]')
    ).not.toBeNull();
  });

  it.each(['stopped', 'stopping', 'error'])(
    'migrates a removed saved project phase (%s) to All and clears storage',
    async (removedPhase) => {
      localStorage.setItem('scion-filter-project-agents-phase-proj-1', removedPhase);
      const el = await mountProject('list');
      expect(localStorage.getItem('scion-filter-project-agents-phase-proj-1')).toBeNull();
      const box = el.shadowRoot!.querySelector('scion-filter-box') as HTMLElement & {
        value: string;
      };
      expect(box.value).toBe('');
      const active = el.shadowRoot!.querySelector('.status-toggle button.active');
      expect(active?.textContent?.trim()).toBe('All');
    }
  );
});
