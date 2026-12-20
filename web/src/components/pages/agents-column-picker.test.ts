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
 * Hub-wide agents list column picker tests (ptone/scion#9577, ptone/scion#12178):
 * - Always shown in list view (no experiment gate); Task hidden by default
 * - Hides/shows toggled columns from both <thead> and <tbody>, keeps Name and Actions always shown
 * - Persists to localStorage under `scion-columns-agents` and restores on mount (including saved preferences showing Task)
 * - Ignores invalid / unknown / pinned stored keys gracefully
 * - Reset to defaults restores default columns (excluding Task) and clears storage
 */

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';

import type { Agent, PageData } from '../../shared/types.js';
import type { ScionPageAgents } from './agents.js';
import { AGENT_COLUMNS_STORAGE_KEY } from '../../shared/agent-columns.js';
import { stateManager } from '../../client/state.js';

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
  addEventListener(): void {}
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

function makeAgent(overrides: Partial<Agent> = {}): Agent {
  return {
    id: 'agent-1',
    name: 'worker-alpha',
    slug: 'worker-alpha',
    projectId: 'proj-1',
    project: 'Alpha',
    template: 'developer',
    phase: 'running',
    activity: 'working',
    suspendPolicy: 'auto',
    updated: '2026-11-27T21:00:00Z',
    taskSummary: 'Implementing column picker',
    _capabilities: { actions: ['read', 'update', 'lifecycle', 'delete', 'attach'] },
    ...overrides,
  };
}

function headerLabels(el: ScionPageAgents): string[] {
  return Array.from(el.shadowRoot!.querySelectorAll('table thead th')).map((th) =>
    (th.textContent ?? '').replace(/[▲▼]/g, '').trim()
  );
}

describe('Hub-wide agents list column picker (scion-page-agents)', () => {
  beforeAll(async () => {
    await import('./agents.js');
  });

  beforeEach(() => {
    localStorage.clear();
    localStorage.setItem('scion-view-agents', 'list');
    vi.stubGlobal('EventSource', FakeEventSource);
    stateManager.setScope({ type: 'project', projectId: 'reset' });
    stateManager.setScope({ type: 'dashboard' });

    const agent = makeAgent();
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          jsonResponse({
            agents: [agent],
            totalCount: 1,
            complete: true,
            stats: { total: 1, running: 1 },
            _capabilities: { actions: ['read', 'create'] },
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

  async function mountAgentsPage(): Promise<ScionPageAgents> {
    const el = document.createElement('scion-page-agents') as ScionPageAgents;
    el.pageData = {
      path: '/agents',
      title: 'Agents',
      user: { id: 'u1', email: 'dev@example.com', name: 'Dev', role: 'admin' },
    } as PageData;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('table tbody tr')).not.toBeNull();
    });
    return el;
  }

  it('renders the picker in list view by default with Task hidden and Name/Actions pinned and disabled', async () => {
    const el = await mountAgentsPage();

    const trigger = el.shadowRoot?.querySelector('[data-testid="columns-picker-trigger"]');
    expect(trigger).not.toBeNull();
    expect(trigger?.textContent?.trim()).toBe('Columns');
    expect(headerLabels(el)).toEqual([
      'Name',
      'Project',
      'Template',
      'Status',
      'Traits',
      'Updated',
      'Actions',
    ]);
    expect(el.shadowRoot!.querySelectorAll('table tbody tr td').length).toBe(7);

    const nameToggle = el.shadowRoot?.querySelector('[data-testid="column-toggle-name"]');
    expect(nameToggle?.hasAttribute('disabled')).toBe(true);
    expect(nameToggle?.hasAttribute('checked')).toBe(true);
    const actionsToggle = el.shadowRoot?.querySelector('[data-testid="column-toggle-actions"]');
    expect(actionsToggle?.hasAttribute('disabled')).toBe(true);
    expect(actionsToggle?.hasAttribute('checked')).toBe(true);
    const taskToggle = el.shadowRoot?.querySelector('[data-testid="column-toggle-task"]');
    expect(taskToggle?.hasAttribute('checked')).toBe(false);
    const resetItem = el.shadowRoot?.querySelector('[data-testid="column-toggle-reset"]');
    expect(resetItem?.hasAttribute('disabled')).toBe(true);
  });

  it('toggles columns in header and body, persists to localStorage, keeps Name and Actions pinned, and resets', async () => {
    const el = await mountAgentsPage();

    const menu = el.shadowRoot!.querySelector('.columns-picker sl-menu')!;
    // Hide Template (Task is already hidden by default)
    menu.dispatchEvent(
      new CustomEvent('sl-select', {
        detail: { item: { value: 'template' } },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;

    expect(headerLabels(el)).toEqual(['Name', 'Project', 'Status', 'Traits', 'Updated', 'Actions']);
    expect(el.shadowRoot!.querySelectorAll('table tbody tr td').length).toBe(6);
    expect(localStorage.getItem(AGENT_COLUMNS_STORAGE_KEY)).toBe(
      JSON.stringify({ hidden: ['template', 'task'] })
    );
    expect(
      el.shadowRoot?.querySelector('[data-testid="columns-picker-trigger"]')?.textContent?.trim()
    ).toBe('Columns (4/6)');

    // Turn Task ON and Template back ON -> all 8 columns visible, persisted as {"hidden":[]}
    menu.dispatchEvent(
      new CustomEvent('sl-select', {
        detail: { item: { value: 'task' } },
        bubbles: true,
        composed: true,
      })
    );
    menu.dispatchEvent(
      new CustomEvent('sl-select', {
        detail: { item: { value: 'template' } },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;

    expect(headerLabels(el)).toEqual([
      'Name',
      'Project',
      'Template',
      'Status',
      'Traits',
      'Updated',
      'Task',
      'Actions',
    ]);
    expect(el.shadowRoot!.querySelectorAll('table tbody tr td').length).toBe(8);
    expect(localStorage.getItem(AGENT_COLUMNS_STORAGE_KEY)).toBe(JSON.stringify({ hidden: [] }));
    expect(
      el.shadowRoot?.querySelector('[data-testid="columns-picker-trigger"]')?.textContent?.trim()
    ).toBe('Columns (6/6)');

    // Attempting to toggle Name or Actions leaves them visible
    menu.dispatchEvent(
      new CustomEvent('sl-select', {
        detail: { item: { value: 'name' } },
        bubbles: true,
        composed: true,
      })
    );
    menu.dispatchEvent(
      new CustomEvent('sl-select', {
        detail: { item: { value: 'actions' } },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    expect(headerLabels(el)).toContain('Name');
    expect(headerLabels(el)).toContain('Actions');

    // Reset restores default columns (excluding Task) and clears localStorage
    menu.dispatchEvent(
      new CustomEvent('sl-select', {
        detail: { item: { value: '__reset__' } },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    expect(headerLabels(el)).toEqual([
      'Name',
      'Project',
      'Template',
      'Status',
      'Traits',
      'Updated',
      'Actions',
    ]);
    expect(localStorage.getItem(AGENT_COLUMNS_STORAGE_KEY)).toBeNull();
  });

  it('restores persisted preferences on mount (including Task) and ignores unknown or pinned keys', async () => {
    localStorage.setItem(
      AGENT_COLUMNS_STORAGE_KEY,
      JSON.stringify({ hidden: ['name', 'actions', 'unknown_col', 'traits', 'updated'] })
    );
    const el = await mountAgentsPage();

    expect(headerLabels(el)).toEqual(['Name', 'Project', 'Template', 'Status', 'Task', 'Actions']);
    expect(el.shadowRoot!.querySelector('[data-testid="traits-col-header"]')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-testid="traits-cell"]')).toBeNull();
  });

  it('keeps the failed-deletion banner visible when the Status column is hidden', async () => {
    const failedAgent = makeAgent({
      deletion: {
        state: 'failed',
        code: 'broker_error',
        error: 'container busy',
        soft: false,
        startedAt: '2026-11-27T21:00:00Z',
        expiresAt: '2099-01-01T00:00:00Z',
      },
    });
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          jsonResponse({
            agents: [failedAgent],
            totalCount: 1,
            complete: true,
            stats: { total: 1, running: 1 },
            _capabilities: { actions: ['read', 'create'] },
          })
        )
      )
    );
    const el = await mountAgentsPage();

    expect(el.shadowRoot!.querySelectorAll('scion-deletion-banner').length).toBe(1);

    const menu = el.shadowRoot!.querySelector('.columns-picker sl-menu')!;
    menu.dispatchEvent(
      new CustomEvent('sl-select', {
        detail: { item: { value: 'status' } },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;

    expect(headerLabels(el)).not.toContain('Status');
    const banners = el.shadowRoot!.querySelectorAll('scion-deletion-banner');
    expect(banners.length).toBe(1);
    expect(banners[0].closest('td')?.querySelector('.name-cell')).not.toBeNull();
  });

  it('does not render the picker in grid view', async () => {
    localStorage.setItem('scion-view-agents', 'grid');
    const el = document.createElement('scion-page-agents') as ScionPageAgents;
    el.pageData = {
      path: '/agents',
      title: 'Agents',
      user: { id: 'u1', email: 'dev@example.com', name: 'Dev', role: 'admin' },
    } as PageData;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('.agent-card')).not.toBeNull();
    });
    expect(el.shadowRoot?.querySelector('[data-testid="columns-picker-trigger"]')).toBeNull();
  });
});
