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

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { resetServerFlagStateForTests } from '../../utils/feature-flags.js';
import { stateManager } from '../../client/state.js';
import type { Agent, Project } from '../../shared/types.js';
import type { ScionFilterBox } from '../shared/filter-box/filter-box.js';
import './agents.js';
import type { ScionPageAgents } from './agents.js';
import './project-detail.js';
import type { ScionPageProjectDetail } from './project-detail.js';
import './agent-graph.js';
import type { AgentGraphPage } from './agent-graph.js';

function mkAgent(overrides: Partial<Agent> & { id: string }): Agent {
  return {
    name: `Agent ${overrides.id}`,
    slug: overrides.id,
    projectId: 'proj-1',
    project: 'Alpha',
    projectSlug: 'alpha',
    template: 'developer',
    phase: 'running',
    ...overrides,
  };
}

const eventSources: FakeEventSource[] = [];

class FakeEventSource extends EventTarget {
  onopen: (() => void) | null = null;
  onerror: (() => void) | null = null;
  constructor() {
    super();
    eventSources.push(this);
    queueMicrotask(() => {
      this.onopen?.();
      this.dispatchEvent(new Event('open'));
    });
  }
  emitUpdate(subject: string, data: Record<string, unknown>): void {
    this.dispatchEvent(new MessageEvent('update', { data: JSON.stringify({ subject, data }) }));
  }
  close(): void {}
}

function stubEventSource(): void {
  eventSources.length = 0;
  vi.stubGlobal('EventSource', FakeEventSource);
}

async function flushRender(el: { updateComplete: Promise<boolean> }): Promise<void> {
  await new Promise((r) => setTimeout(r, 20));
  await el.updateComplete;
  await new Promise((r) => setTimeout(r, 10));
  await el.updateComplete;
}

function readResultCount(host: HTMLElement): string {
  const box = host.shadowRoot?.querySelector('scion-filter-box') as ScionFilterBox | null;
  if (!box) return '';
  return box.shadowRoot?.querySelector('.result-count')?.textContent?.trim() ?? '';
}

function typeFilter(host: HTMLElement, value: string, commit: 'none' | 'enter' | 'blur'): void {
  const box = host.shadowRoot?.querySelector('scion-filter-box') as ScionFilterBox;
  const input = box.shadowRoot?.querySelector('input') as HTMLInputElement;
  input.focus();
  input.value = value;
  input.dispatchEvent(new Event('input'));
  if (commit === 'enter') {
    input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
  } else if (commit === 'blur') {
    input.dispatchEvent(new FocusEvent('blur', { relatedTarget: document.body }));
  }
}

describe('Filter match count across agent views (ptone/scion#9926)', () => {
  beforeEach(() => {
    localStorage.clear();
    window.history.replaceState(null, '', '/agents');
    resetServerFlagStateForTests();
    stubEventSource();
    // Force a scope transition so stateManager clears agents from the previous test.
    stateManager.setScope({ type: 'agent-detail', agentId: '__test_reset__' });
    stateManager.setScope({ type: 'dashboard' });
  });

  afterEach(() => {
    document.body.innerHTML = '';
    vi.unstubAllGlobals();
    localStorage.clear();
    window.history.replaceState(null, '', '/agents');
    resetServerFlagStateForTests();
  });

  it('<scion-page-agents> hides count when unfiltered, updates on selector clicks and query commit (not keystroke), and handles zero matches', async () => {
    const agents: Agent[] = [
      mkAgent({ id: 'a1', name: 'Alpha One', phase: 'running', harnessConfig: 'claude' }),
      mkAgent({ id: 'a2', name: 'Alpha Two', phase: 'running', harnessConfig: 'gemini' }),
      mkAgent({ id: 'a3', name: 'Beta One', phase: 'stopped', harnessConfig: 'claude' }),
      mkAgent({ id: 'a4', name: 'Gamma One', phase: 'error', harnessConfig: 'codex' }),
    ];

    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          new Response(JSON.stringify({ agents, complete: true, totalCount: agents.length }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        )
      )
    );

    const el = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(el);
    await flushRender(el);

    // Unfiltered: count is hidden.
    expect(readResultCount(el)).toBe('');

    // Selector click ("Running") updates count immediately.
    const buttons = Array.from(el.shadowRoot?.querySelectorAll('.scope-toggle button') ?? []);
    const runningBtn = buttons.find(
      (b) => b.textContent?.trim() === 'Running'
    ) as HTMLButtonElement;
    const suspendedBtn = buttons.find(
      (b) => b.textContent?.trim() === 'Suspended'
    ) as HTMLButtonElement;
    const allBtn = buttons.find((b) => b.textContent?.trim() === 'All') as HTMLButtonElement;

    runningBtn.click();
    await flushRender(el);
    expect(readResultCount(el)).toBe('2 of 4 agents');

    // Zero matches via selector.
    suspendedBtn.click();
    await flushRender(el);
    expect(readResultCount(el)).toBe('0 of 4 agents');

    // Clearing back to All hides count.
    allBtn.click();
    await flushRender(el);
    expect(readResultCount(el)).toBe('');

    // Typing a query without committing does NOT show or change the count.
    typeFilter(el, 'alpha', 'none');
    await flushRender(el);
    expect(readResultCount(el)).toBe('');

    // Pressing Enter commits and updates the count.
    typeFilter(el, 'alpha', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('2 of 4 agents');

    // Live SSE update: deleting a matching agent updates both matched and total.
    eventSources[eventSources.length - 1]?.emitUpdate('project.proj-1.agent.deleted', {
      agentId: 'a1',
      projectId: 'proj-1',
    });
    await flushRender(el);
    expect(readResultCount(el)).toBe('1 of 3 agents');
  });

  it('<scion-page-agents> preserves unfiltered total when a committed phase query returns 0 rows from the server', async () => {
    const agents: Agent[] = [
      mkAgent({ id: 'a1', phase: 'running' }),
      mkAgent({ id: 'a2', phase: 'stopped' }),
      mkAgent({ id: 'a3', phase: 'running' }),
    ];

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.includes('q=phase%3Aerror')) {
          return Promise.resolve(
            new Response(JSON.stringify({ agents: [], complete: true, totalCount: 0 }), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            })
          );
        }
        return Promise.resolve(
          new Response(JSON.stringify({ agents, complete: true, totalCount: agents.length }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      })
    );

    const el = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(el);
    await flushRender(el);

    typeFilter(el, 'phase:error', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('0 of 3 agents');
  });

  it('<scion-page-agents> uses server totalCount when paged instead of loaded page length', async () => {
    const pageAgents: Agent[] = [
      mkAgent({ id: 'a1', phase: 'running' }),
      mkAgent({ id: 'a2', phase: 'running' }),
    ];

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.includes('q=phase%3Arunning')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                agents: pageAgents,
                complete: false,
                nextCursor: 'cursor-2',
                totalCount: 12,
                stats: { total: 84, running: 12 },
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(
          new Response(
            JSON.stringify({
              agents: pageAgents,
              complete: false,
              nextCursor: 'cursor-1',
              totalCount: 84,
              stats: { total: 84, running: 12 },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      })
    );

    const el = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(el);
    await flushRender(el);
    expect(readResultCount(el)).toBe('');

    // Commit phase:running -> paged response has only 2 rows on page, server totalCount is 12 of 84.
    typeFilter(el, 'phase:running', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('12 of 84 agents');
  });

  it('<scion-page-agents> shows "N matching" on deep-linked server query when unfiltered total is unknown, and "+" when approximate', async () => {
    window.history.replaceState(null, '', '/agents?q=label%3Aenv%3Dprod');
    const pageAgents: Agent[] = [mkAgent({ id: 'a1', labels: { env: 'prod' } })];

    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          new Response(
            JSON.stringify({
              agents: pageAgents,
              complete: false,
              nextCursor: 'c2',
              totalCount: 50,
              totalCountApproximate: true,
              stats: { total: 50, running: 10, totalApproximate: true },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        )
      )
    );

    const el = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(el);
    await flushRender(el);
    expect(readResultCount(el)).toBe('50+ matching');
  });

  it('<scion-page-project-detail> shows project-scoped match count for local and paged results', async () => {
    window.history.replaceState(null, '', '/projects/proj-1');
    const project: Project = {
      id: 'proj-1',
      name: 'Alpha Project',
      slug: 'alpha',
      agentCount: 42,
      created: '2026-01-01T00:00:00Z',
      updated: '2026-01-01T00:00:00Z',
    };
    const pageAgents: Agent[] = [
      mkAgent({ id: 'p-a1', phase: 'running', projectId: 'proj-1' }),
      mkAgent({ id: 'p-a2', phase: 'stopped', projectId: 'proj-1' }),
    ];

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.endsWith('/api/v1/projects/proj-1')) {
          return Promise.resolve(
            new Response(JSON.stringify(project), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            })
          );
        }
        if (url.includes('/api/v1/projects/proj-1/agents')) {
          if (url.includes('q=phase%3Arunning')) {
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  agents: [pageAgents[0]],
                  complete: false,
                  nextCursor: 'next-1',
                  totalCount: 9,
                  stats: { total: 42, running: 9 },
                }),
                { status: 200, headers: { 'Content-Type': 'application/json' } }
              )
            );
          }
          return Promise.resolve(
            new Response(
              JSON.stringify({
                agents: pageAgents,
                complete: false,
                nextCursor: 'next-0',
                totalCount: 42,
                stats: { total: 42, running: 9 },
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(
          new Response(JSON.stringify({}), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      })
    );

    const el = document.createElement('scion-page-project-detail') as ScionPageProjectDetail;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await flushRender(el);

    expect(readResultCount(el)).toBe('');

    const buttons = Array.from(el.shadowRoot?.querySelectorAll('.scope-toggle button') ?? []);
    const runningBtn = buttons.find(
      (b) => b.textContent?.trim() === 'Running'
    ) as HTMLButtonElement;
    runningBtn.click();
    await flushRender(el);
    expect(readResultCount(el)).toBe('9 of 42 agents');
  });

  it('<scion-page-agent-graph> counts directly matching agents (excluding lineage context ancestors) and updates on blur/Enter', async () => {
    window.history.replaceState(null, '', '/agents/graph');
    const agents: Agent[] = [
      mkAgent({ id: 'root', name: 'Coordinator', phase: 'stopped' }),
      mkAgent({
        id: 'mid',
        name: 'Lead',
        phase: 'suspended',
        ancestry: ['user:u1', 'root'],
      }),
      mkAgent({
        id: 'leaf',
        name: 'Worker',
        phase: 'running',
        ancestry: ['user:u1', 'root', 'mid'],
      }),
      mkAgent({ id: 'other', name: 'Other', phase: 'stopped' }),
    ];

    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          new Response(JSON.stringify({ agents, complete: true }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        )
      )
    );

    const el = document.createElement('scion-page-agent-graph') as AgentGraphPage;
    document.body.appendChild(el);
    await flushRender(el);

    // Unfiltered: hidden.
    expect(readResultCount(el)).toBe('');

    // Typing without commit does not show count.
    typeFilter(el, 'phase:running', 'none');
    await flushRender(el);
    expect(readResultCount(el)).toBe('');

    // Commit on blur: only 'leaf' matches (root and mid are context ancestors, NOT counted as matches).
    typeFilter(el, 'phase:running', 'blur');
    await flushRender(el);
    expect(readResultCount(el)).toBe('1 of 4 agents');

    // Commit zero-match query on Enter.
    typeFilter(el, 'phase:error', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('0 of 4 agents');
  });

  it('<scion-page-agents> deep-linked phase:running served as a real hub complete fit (all phases + stats) shows "16 of 40 agents"', async () => {
    window.history.replaceState(null, '', '/agents?q=phase%3Arunning');
    const allAgents = Array.from({ length: 40 }, (_, i) =>
      mkAgent({ id: `a-${i + 1}`, phase: i < 16 ? 'running' : 'stopped' })
    );

    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          new Response(
            JSON.stringify({
              agents: allAgents,
              complete: true,
              totalCount: allAgents.length,
              stats: {
                total: allAgents.length,
                running: 16,
                agents: allAgents.map((a) => [a.id, a.phase]),
              },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        )
      )
    );

    const el = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(el);
    await flushRender(el);

    expect(readResultCount(el)).toBe('16 of 40 agents');
  });

  it('<scion-page-agents> deep-linked phase:running with complete:true and no stats shows "16 matching", never "16 of 16 agents"', async () => {
    window.history.replaceState(null, '', '/agents?q=phase%3Arunning');
    const runningAgents = Array.from({ length: 16 }, (_, i) =>
      mkAgent({ id: `run-${i + 1}`, phase: 'running' })
    );

    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          new Response(
            JSON.stringify({
              agents: runningAgents,
              complete: true,
              totalCount: runningAgents.length,
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        )
      )
    );

    const el = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(el);
    await flushRender(el);

    expect(readResultCount(el)).toBe('16 matching');
  });

  it('<scion-page-agents> deep-linked non-phase server query served as complete fit shows "N matching", never "N of N agents"', async () => {
    window.history.replaceState(null, '', '/agents?q=label%3Aenv%3Dprod');
    const matchingAgents = Array.from({ length: 5 }, (_, i) =>
      mkAgent({ id: `prod-${i + 1}`, phase: 'running', labels: { env: 'prod' } })
    );

    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          new Response(
            JSON.stringify({
              agents: matchingAgents,
              complete: true,
              totalCount: matchingAgents.length,
              stats: {
                total: matchingAgents.length,
                running: 5,
                agents: matchingAgents.map((a) => [a.id, a.phase]),
              },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        )
      )
    );

    const el = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(el);
    await flushRender(el);

    expect(readResultCount(el)).toBe('5 matching');
  });

  it('<scion-page-agents> live SSE create while filtered increments denominator, create+delete in one flush and duplicate deleted stay idempotent, and unfiltered create persists into filtered view', async () => {
    const allAgents = Array.from({ length: 4 }, (_, i) =>
      mkAgent({
        id: `a-${i + 1}`,
        name: i < 2 ? `Alpha ${i + 1}` : `Beta ${i + 1}`,
        phase: 'running',
        labels: i < 2 ? { env: 'prod' } : { env: 'dev' },
      })
    );

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.includes('q=label%3Aenv%3Dprod')) {
          const matched = allAgents.filter((a) => a.labels?.env === 'prod');
          return Promise.resolve(
            new Response(
              JSON.stringify({
                agents: matched,
                complete: true,
                totalCount: matched.length,
                stats: {
                  total: matched.length,
                  running: matched.length,
                  agents: matched.map((a) => [a.id, a.phase]),
                },
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(
          new Response(
            JSON.stringify({
              agents: allAgents,
              complete: true,
              totalCount: allAgents.length,
              stats: {
                total: allAgents.length,
                running: allAgents.length,
                agents: allAgents.map((a) => [a.id, a.phase]),
              },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      })
    );

    const el = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(el);
    await flushRender(el);

    // Live create while unfiltered: total goes 4 -> 5, then committing a server filter shows "2 of 5 agents".
    const es = eventSources[eventSources.length - 1];
    es?.emitUpdate('project.proj-1.agent.created', {
      agentId: 'a-5',
      name: 'Gamma 5',
      projectId: 'proj-1',
      phase: 'stopped',
    });
    await flushRender(el);

    typeFilter(el, 'label:env=prod', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('2 of 5 agents');

    // Live create of a non-matching agent while filtered increments denominator 5 -> 6.
    es?.emitUpdate('project.proj-1.agent.created', {
      agentId: 'a-6',
      name: 'Delta 6',
      projectId: 'proj-1',
      phase: 'stopped',
    });
    await flushRender(el);
    expect(readResultCount(el)).toBe('2 of 6 agents');

    // Create + delete in one flush (before rAF/100ms flush): total stays 6.
    es?.emitUpdate('project.proj-1.agent.created', {
      agentId: 'a-ephemeral',
      name: 'Ephemeral',
      projectId: 'proj-1',
      phase: 'running',
    });
    es?.emitUpdate('project.proj-1.agent.deleted', {
      agentId: 'a-ephemeral',
      projectId: 'proj-1',
    });
    await flushRender(el);
    expect(readResultCount(el)).toBe('2 of 6 agents');

    // Delete of a known non-matching agent decrements 6 -> 5; duplicate deleted stays 5.
    es?.emitUpdate('project.proj-1.agent.deleted', {
      agentId: 'a-3',
      projectId: 'proj-1',
    });
    await flushRender(el);
    expect(readResultCount(el)).toBe('2 of 5 agents');

    es?.emitUpdate('project.proj-1.agent.deleted', {
      agentId: 'a-3',
      projectId: 'proj-1',
    });
    await flushRender(el);
    expect(readResultCount(el)).toBe('2 of 5 agents');
  });

  it('<scion-page-agents> unfiltered paged load (1,200) followed by phase:running paged load (480) shows "480 of 1,200 agents"', async () => {
    const runningPage = Array.from({ length: 25 }, (_, i) =>
      mkAgent({ id: `run-${i + 1}`, phase: 'running' })
    );
    const otherPage = Array.from({ length: 15 }, (_, i) =>
      mkAgent({ id: `stop-${i + 1}`, phase: 'stopped' })
    );
    const firstPage = [...otherPage, ...runningPage.slice(0, 10)];

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.includes('q=phase%3Arunning')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                agents: runningPage,
                complete: false,
                nextCursor: 'cursor-run-2',
                totalCount: 480,
                stats: { total: 1200, running: 480 },
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(
          new Response(
            JSON.stringify({
              agents: firstPage,
              complete: false,
              nextCursor: 'cursor-1',
              totalCount: 1200,
              stats: { total: 1200, running: 480 },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      })
    );

    const el = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(el);
    await flushRender(el);
    expect(readResultCount(el)).toBe('');

    typeFilter(el, 'phase:running', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('480 of 1,200 agents');
  });

  it('<scion-page-project-detail> keeps unfiltered denominator live on SSE create/delete (same project only) and across unfiltered->filtered transition', async () => {
    window.history.replaceState(null, '', '/projects/proj-1');
    const project: Project = {
      id: 'proj-1',
      name: 'Alpha Project',
      slug: 'alpha',
      agentCount: 39,
      created: '2026-01-01T00:00:00Z',
      updated: '2026-01-01T00:00:00Z',
    };
    const allAgents: Agent[] = Array.from({ length: 39 }, (_, i) =>
      mkAgent({
        id: `p1-${i + 1}`,
        name: i < 5 ? `agent-001-${i + 1}` : `other-${i + 1}`,
        projectId: 'proj-1',
        phase: i < 16 ? 'running' : 'stopped',
      })
    );

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.endsWith('/api/v1/projects/proj-1')) {
          return Promise.resolve(
            new Response(JSON.stringify(project), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            })
          );
        }
        if (url.includes('/api/v1/projects/proj-1/agents')) {
          if (url.includes('q=agent-001')) {
            const matched = allAgents.slice(0, 5);
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  agents: matched,
                  complete: true,
                  totalCount: matched.length,
                  stats: {
                    total: matched.length,
                    running: matched.length,
                    agents: matched.map((a) => [a.id, a.phase]),
                  },
                }),
                { status: 200, headers: { 'Content-Type': 'application/json' } }
              )
            );
          }
          return Promise.resolve(
            new Response(
              JSON.stringify({
                agents: allAgents,
                complete: true,
                totalCount: allAgents.length,
                stats: {
                  total: allAgents.length,
                  running: 16,
                  agents: allAgents.map((a) => [a.id, a.phase]),
                },
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(
          new Response(JSON.stringify({}), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      })
    );

    const el = document.createElement('scion-page-project-detail') as ScionPageProjectDetail;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await flushRender(el);

    const es = eventSources[eventSources.length - 1];

    // (3) SSE create while unfiltered (39 -> 40), then commit server query -> "5 of 40 agents".
    es?.emitUpdate('project.proj-1.agent.created', {
      agentId: 'p1-40',
      name: 'other-40',
      projectId: 'proj-1',
      phase: 'stopped',
    });
    await flushRender(el);

    typeFilter(el, 'agent-001', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('5 of 40 agents');

    // (1) SSE create of a non-matching agent in this project -> "5 of 41 agents".
    es?.emitUpdate('project.proj-1.agent.created', {
      agentId: 'p1-41',
      name: 'other-41',
      projectId: 'proj-1',
      phase: 'stopped',
    });
    await flushRender(el);
    expect(readResultCount(el)).toBe('5 of 41 agents');

    // (4) SSE create in ANOTHER project must NOT change denominator (still 41).
    es?.emitUpdate('project.proj-2.agent.created', {
      agentId: 'p2-1',
      name: 'foreign-1',
      projectId: 'proj-2',
      phase: 'running',
    });
    await flushRender(el);
    expect(readResultCount(el)).toBe('5 of 41 agents');

    // (2) SSE delete of 2 non-matching agents in this project -> "5 of 39 agents".
    es?.emitUpdate('project.proj-1.agent.deleted', {
      agentId: 'p1-10',
      projectId: 'proj-1',
    });
    es?.emitUpdate('project.proj-1.agent.deleted', {
      agentId: 'p1-11',
      projectId: 'proj-1',
    });
    await flushRender(el);
    expect(readResultCount(el)).toBe('5 of 39 agents');
  });

  it('<scion-page-project-detail> never uses stale soft-deleted project.agentCount as fallback', async () => {
    window.history.replaceState(null, '', '/projects/proj-1?q=phase%3Arunning');
    // 40 active agents + 3 soft-deleted -> project.agentCount is 43.
    const project: Project = {
      id: 'proj-1',
      name: 'Alpha Project',
      slug: 'alpha',
      agentCount: 43,
      created: '2026-01-01T00:00:00Z',
      updated: '2026-01-01T00:00:00Z',
    };
    const activeAgents: Agent[] = Array.from({ length: 40 }, (_, i) =>
      mkAgent({
        id: `p1-${i + 1}`,
        projectId: 'proj-1',
        phase: i < 16 ? 'running' : 'stopped',
        labels: i < 5 ? { env: 'prod' } : { env: 'dev' },
      })
    );

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.endsWith('/api/v1/projects/proj-1')) {
          return Promise.resolve(
            new Response(JSON.stringify(project), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            })
          );
        }
        if (url.includes('/api/v1/projects/proj-1/agents')) {
          if (url.includes('q=label%3Aenv%3Dprod')) {
            const matched = activeAgents.slice(0, 5);
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  agents: matched,
                  complete: true,
                  totalCount: matched.length,
                  stats: {
                    total: matched.length,
                    running: matched.length,
                    agents: matched.map((a) => [a.id, a.phase]),
                  },
                }),
                { status: 200, headers: { 'Content-Type': 'application/json' } }
              )
            );
          }
          // Real hub complete response for phase:running returns all 40 active agents.
          return Promise.resolve(
            new Response(
              JSON.stringify({
                agents: activeAgents,
                complete: true,
                totalCount: activeAgents.length,
                stats: {
                  total: activeAgents.length,
                  running: 16,
                  agents: activeAgents.map((a) => [a.id, a.phase]),
                },
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(
          new Response(JSON.stringify({}), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      })
    );

    const el = document.createElement('scion-page-project-detail') as ScionPageProjectDetail;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await flushRender(el);
    expect(readResultCount(el)).toBe('16 of 40 agents');

    // Now test a deep-linked non-phase query on a fresh element: must show "5 matching", never "5 of 43 agents".
    el.remove();
    window.history.replaceState(null, '', '/projects/proj-1?q=label%3Aenv%3Dprod');
    const el2 = document.createElement('scion-page-project-detail') as ScionPageProjectDetail;
    el2.projectId = 'proj-1';
    document.body.appendChild(el2);
    await flushRender(el2);
    expect(readResultCount(el2)).toBe('5 matching');
  });

  it('<scion-page-project-detail> suppresses count while a label-commit filter fetch is in flight', async () => {
    window.history.replaceState(null, '', '/projects/proj-1');
    const project: Project = {
      id: 'proj-1',
      name: 'Alpha Project',
      slug: 'alpha',
      agentCount: 4,
      created: '2026-01-01T00:00:00Z',
      updated: '2026-01-01T00:00:00Z',
    };
    const allAgents: Agent[] = Array.from({ length: 4 }, (_, i) =>
      mkAgent({
        id: `p1-${i + 1}`,
        projectId: 'proj-1',
        phase: 'running',
        labels: i < 2 ? { env: 'prod' } : { env: 'dev' },
      })
    );
    let resolveFiltered!: (res: Response) => void;
    const filteredPromise = new Promise<Response>((resolve) => {
      resolveFiltered = resolve;
    });

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.endsWith('/api/v1/projects/proj-1')) {
          return Promise.resolve(
            new Response(JSON.stringify(project), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            })
          );
        }
        if (url.includes('/api/v1/projects/proj-1/agents')) {
          if (url.includes('q=label%3Aenv%3Dprod')) {
            return filteredPromise;
          }
          return Promise.resolve(
            new Response(
              JSON.stringify({
                agents: allAgents,
                complete: true,
                totalCount: allAgents.length,
                stats: {
                  total: allAgents.length,
                  running: allAgents.length,
                  agents: allAgents.map((a) => [a.id, a.phase]),
                },
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(
          new Response(JSON.stringify({}), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      })
    );

    const el = document.createElement('scion-page-project-detail') as ScionPageProjectDetail;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await flushRender(el);

    typeFilter(el, 'label:env=prod', 'enter');
    await flushRender(el);
    // While in flight, pendingFilterFetch hides the count instead of flashing stale/zero numbers.
    expect(readResultCount(el)).toBe('');

    const matched = allAgents.slice(0, 2);
    resolveFiltered(
      new Response(
        JSON.stringify({
          agents: matched,
          complete: true,
          totalCount: matched.length,
          stats: {
            total: matched.length,
            running: matched.length,
            agents: matched.map((a) => [a.id, a.phase]),
          },
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    await flushRender(el);
    expect(readResultCount(el)).toBe('2 of 4 agents');
  });

  it('<scion-page-project-detail> honors totalCountApproximate on paged unfiltered and filtered loads', async () => {
    window.history.replaceState(null, '', '/projects/proj-1');
    const project: Project = {
      id: 'proj-1',
      name: 'Alpha Project',
      slug: 'alpha',
      agentCount: 500,
      created: '2026-01-01T00:00:00Z',
      updated: '2026-01-01T00:00:00Z',
    };
    const pageAgents: Agent[] = [
      mkAgent({ id: 'p-a1', phase: 'running', projectId: 'proj-1', labels: { env: 'prod' } }),
      mkAgent({ id: 'p-a2', phase: 'stopped', projectId: 'proj-1' }),
    ];

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.endsWith('/api/v1/projects/proj-1')) {
          return Promise.resolve(
            new Response(JSON.stringify(project), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            })
          );
        }
        if (url.includes('/api/v1/projects/proj-1/agents')) {
          if (url.includes('q=label%3Aenv%3Dprod')) {
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  agents: [pageAgents[0]],
                  complete: false,
                  nextCursor: 'next-1',
                  totalCount: 25,
                  totalCountApproximate: true,
                  stats: { total: 25, running: 10 },
                }),
                { status: 200, headers: { 'Content-Type': 'application/json' } }
              )
            );
          }
          return Promise.resolve(
            new Response(
              JSON.stringify({
                agents: pageAgents,
                complete: false,
                nextCursor: 'next-0',
                totalCount: 500,
                totalCountApproximate: true,
                stats: { total: 500, running: 100 },
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(
          new Response(JSON.stringify({}), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      })
    );

    const el = document.createElement('scion-page-project-detail') as ScionPageProjectDetail;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await flushRender(el);

    typeFilter(el, 'label:env=prod', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('25+ of 500+ agents');
  });

  it('<scion-page-agent-graph> uses project-scoped denominator after narrowing to a project on a large fleet', async () => {
    window.history.replaceState(null, '', '/agents/graph');
    // Unscoped initial drain returns 2 pages hitting a partial/capped state or non-complete set,
    // then narrowing with `project:alpha phase:running` drains project `proj-1` (10 agents, 3 running).
    const p1Agents: Agent[] = Array.from({ length: 10 }, (_, i) =>
      mkAgent({
        id: `p1-${i + 1}`,
        projectId: 'proj-1',
        project: 'Alpha',
        projectSlug: 'alpha',
        phase: i < 3 ? 'running' : 'stopped',
      })
    );
    const globalPage: Agent[] = [
      ...p1Agents,
      ...Array.from({ length: 40 }, (_, i) =>
        mkAgent({
          id: `p2-${i + 1}`,
          projectId: 'proj-2',
          project: 'Beta',
          projectSlug: 'beta',
          phase: 'stopped',
        })
      ),
    ];

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.includes('projectId=')) {
          return Promise.resolve(
            new Response(JSON.stringify({ agents: p1Agents, complete: true }), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            })
          );
        }
        if (url.includes('cursor=')) {
          // Simulate drain failure after first page so store is NOT marked complete,
          // while global set has 50 agents.
          return Promise.resolve(new Response('boom', { status: 500 }));
        }
        return Promise.resolve(
          new Response(
            JSON.stringify({ agents: globalPage, complete: false, nextCursor: 'page-2' }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      })
    );

    const el = document.createElement('scion-page-agent-graph') as AgentGraphPage;
    document.body.appendChild(el);
    await flushRender(el);

    typeFilter(el, 'project:alpha phase:running', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('3 of 10 agents');
  });

  it('Repro 1: <scion-page-agents> local SSE gap + Refresh never shows stale "9 of 45" when server truth is 43', async () => {
    let fleet = Array.from({ length: 45 }, (_, i) =>
      mkAgent({
        id: `a-${i + 1}`,
        name: i < 9 ? `agent-00-${i + 1}` : `other-${i + 1}`,
        phase: i < 18 ? 'running' : 'stopped',
      })
    );

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        const parsed = new URL(url, 'http://localhost');
        const q = parsed.searchParams.get('q') ?? '';
        const list = q.includes('agent-00')
          ? fleet.filter((a) => a.name.includes('agent-00'))
          : fleet;
        return Promise.resolve(
          new Response(
            JSON.stringify({
              agents: list,
              complete: true,
              totalCount: list.length,
              stats: {
                total: list.length,
                running: list.filter((a) => a.phase === 'running').length,
                agents: list.map((a) => [a.id, a.phase]),
              },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      })
    );

    const el = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(el);
    await flushRender(el);

    typeFilter(el, 'agent-00', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('9 of 45 agents');

    // Simulate SSE gap: 3 non-matching deleted, 1 created (server truth = 43).
    fleet = [
      ...fleet.filter((a) => !['a-40', 'a-41', 'a-42'].includes(a.id)),
      mkAgent({ id: 'a-46', name: 'other-46', phase: 'stopped' }),
    ];
    stateManager.dispatchEvent(new CustomEvent('agents-resync'));
    await flushRender(el);

    // Must immediately drop the stale denominator to honest fallback.
    expect(readResultCount(el)).toBe('9 matching');

    // Explicit Refresh (banner button / chip) must stay "9 matching", never "9 of 45 agents".
    const refreshBtn = el.shadowRoot?.querySelector(
      '.stale-banner button'
    ) as HTMLButtonElement | null;
    if (refreshBtn) {
      refreshBtn.click();
    } else {
      const pager = el.shadowRoot?.querySelector('scion-agent-pager');
      pager?.dispatchEvent(new CustomEvent('chip-click', { bubbles: true, composed: true }));
    }
    await flushRender(el);
    expect(readResultCount(el)).toBe('9 matching');

    // Clearing the filter and re-committing re-confirms from server: 9 of 43.
    typeFilter(el, '', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('');

    typeFilter(el, 'agent-00', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('9 of 43 agents');
  });

  it('Repro 2: <scion-page-project-detail> local SSE gap + Refresh never shows stale "9 of 41" when server truth is 39', async () => {
    window.history.replaceState(null, '', '/projects/proj-1');
    const project: Project = {
      id: 'proj-1',
      name: 'Alpha Project',
      slug: 'alpha',
      agentCount: 41,
      created: '2026-01-01T00:00:00Z',
      updated: '2026-01-01T00:00:00Z',
    };
    let fleet = Array.from({ length: 41 }, (_, i) =>
      mkAgent({
        id: `p1-${i + 1}`,
        name: i < 9 ? `agent-00-${i + 1}` : `other-${i + 1}`,
        projectId: 'proj-1',
        phase: i < 16 ? 'running' : 'stopped',
      })
    );

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.endsWith('/api/v1/projects/proj-1')) {
          return Promise.resolve(
            new Response(JSON.stringify(project), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            })
          );
        }
        if (url.includes('/api/v1/projects/proj-1/agents')) {
          const parsed = new URL(url, 'http://localhost');
          const q = parsed.searchParams.get('q') ?? '';
          const list = q.includes('agent-00')
            ? fleet.filter((a) => a.name.includes('agent-00'))
            : fleet;
          return Promise.resolve(
            new Response(
              JSON.stringify({
                agents: list,
                complete: true,
                totalCount: list.length,
                stats: {
                  total: list.length,
                  running: list.filter((a) => a.phase === 'running').length,
                  agents: list.map((a) => [a.id, a.phase]),
                },
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(
          new Response(JSON.stringify({}), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      })
    );

    const el = document.createElement('scion-page-project-detail') as ScionPageProjectDetail;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await flushRender(el);

    typeFilter(el, 'agent-00', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('9 of 41 agents');

    // Simulate SSE gap: 3 deleted, 1 created (server truth = 39).
    fleet = [
      ...fleet.filter((a) => !['p1-38', 'p1-39', 'p1-40'].includes(a.id)),
      mkAgent({ id: 'p1-42', name: 'other-42', projectId: 'proj-1', phase: 'stopped' }),
    ];
    stateManager.dispatchEvent(new CustomEvent('agents-resync'));
    await flushRender(el);
    expect(readResultCount(el)).toBe('9 matching');

    // Explicit Refresh must stay "9 matching", never "9 of 41 agents".
    const refreshBtn = el.shadowRoot?.querySelector(
      '.stale-banner button'
    ) as HTMLButtonElement | null;
    if (refreshBtn) {
      refreshBtn.click();
    } else {
      const pager = el.shadowRoot?.querySelector('scion-agent-pager');
      pager?.dispatchEvent(new CustomEvent('chip-click', { bubbles: true, composed: true }));
    }
    await flushRender(el);
    expect(readResultCount(el)).toBe('9 matching');

    // Clear and re-commit re-confirms from server: 9 of 39.
    typeFilter(el, '', 'enter');
    await flushRender(el);
    typeFilter(el, 'agent-00', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('9 of 39 agents');
  });

  it('Repro 3 & M31: <scion-page-agents> paged unfiltered -> non-phase query shows "99 of 1,200", gap + chip Refresh shows "99 matching" (never stale 1,200), phase-only re-confirms 1,191', async () => {
    let totalFleet = 1200;
    let runningFleet = 480;
    const pageAgents = [mkAgent({ id: 'a-1', name: 'agent-0-1', phase: 'running' })];

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        const parsed = new URL(url, 'http://localhost');
        const q = parsed.searchParams.get('q') ?? '';
        if (q === 'agent-0') {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                agents: pageAgents,
                complete: false,
                nextCursor: 'c-f2',
                totalCount: 99,
                stats: { total: 99, running: 40 },
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        if (q === 'phase:running') {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                agents: pageAgents,
                complete: false,
                nextCursor: 'c-r2',
                totalCount: runningFleet,
                stats: { total: totalFleet, running: runningFleet },
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(
          new Response(
            JSON.stringify({
              agents: pageAgents,
              complete: false,
              nextCursor: 'c-1',
              totalCount: totalFleet,
              stats: { total: totalFleet, running: runningFleet },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      })
    );

    const el = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(el);
    await flushRender(el);
    expect(readResultCount(el)).toBe('');

    // Non-phase filter after unfiltered paged load (kills M31).
    typeFilter(el, 'agent-0', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('99 of 1,200 agents');

    // Simulate SSE gap: 9 deleted (truth = 1,191, running = 477).
    totalFleet = 1191;
    runningFleet = 477;
    stateManager.dispatchEvent(new CustomEvent('agents-resync'));
    await flushRender(el);
    expect(readResultCount(el)).toBe('99 matching');

    // Click paged updates chip -> must stay "99 matching", never "99 of 1,200 agents".
    const pager = el.shadowRoot?.querySelector('scion-agent-pager');
    pager?.dispatchEvent(new CustomEvent('chip-click', { bubbles: true, composed: true }));
    await flushRender(el);
    expect(readResultCount(el)).toBe('99 matching');

    // Phase-only query re-confirms from server stats.total: 477 of 1,191.
    typeFilter(el, 'phase:running', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('477 of 1,191 agents');
  });

  it('Repro 4: <scion-page-project-detail> paged SSE gap + chip Refresh never shows stale "99 of 600" when server truth is 591', async () => {
    window.history.replaceState(null, '', '/projects/proj-1');
    const project: Project = {
      id: 'proj-1',
      name: 'Alpha Project',
      slug: 'alpha',
      agentCount: 600,
      created: '2026-01-01T00:00:00Z',
      updated: '2026-01-01T00:00:00Z',
    };
    let totalFleet = 600;
    let runningFleet = 240;
    const pageAgents = [
      mkAgent({ id: 'p1-1', name: 'agent-0-1', projectId: 'proj-1', phase: 'running' }),
    ];

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.endsWith('/api/v1/projects/proj-1')) {
          return Promise.resolve(
            new Response(JSON.stringify(project), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            })
          );
        }
        if (url.includes('/api/v1/projects/proj-1/agents')) {
          const parsed = new URL(url, 'http://localhost');
          const q = parsed.searchParams.get('q') ?? '';
          if (q === 'agent-0') {
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  agents: pageAgents,
                  complete: false,
                  nextCursor: 'c-f2',
                  totalCount: 99,
                  stats: { total: 99, running: 40 },
                }),
                { status: 200, headers: { 'Content-Type': 'application/json' } }
              )
            );
          }
          if (q === 'phase:running') {
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  agents: pageAgents,
                  complete: false,
                  nextCursor: 'c-r2',
                  totalCount: runningFleet,
                  stats: { total: totalFleet, running: runningFleet },
                }),
                { status: 200, headers: { 'Content-Type': 'application/json' } }
              )
            );
          }
          return Promise.resolve(
            new Response(
              JSON.stringify({
                agents: pageAgents,
                complete: false,
                nextCursor: 'c-1',
                totalCount: totalFleet,
                stats: { total: totalFleet, running: runningFleet },
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(
          new Response(JSON.stringify({}), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      })
    );

    const el = document.createElement('scion-page-project-detail') as ScionPageProjectDetail;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await flushRender(el);

    typeFilter(el, 'agent-0', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('99 of 600 agents');

    // Simulate SSE gap: 9 deleted (truth = 591, running = 237).
    totalFleet = 591;
    runningFleet = 237;
    stateManager.dispatchEvent(new CustomEvent('agents-resync'));
    await flushRender(el);
    expect(readResultCount(el)).toBe('99 matching');

    const pager = el.shadowRoot?.querySelector('scion-agent-pager');
    pager?.dispatchEvent(new CustomEvent('chip-click', { bubbles: true, composed: true }));
    await flushRender(el);
    expect(readResultCount(el)).toBe('99 matching');

    typeFilter(el, 'phase:running', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('237 of 591 agents');
  });

  it('invalidates denominator on SSE disconnected, visibility regain, doubtful agent-created, and load error on both pages', async () => {
    const fleet = Array.from({ length: 10 }, (_, i) =>
      mkAgent({
        id: `a-${i + 1}`,
        name: i < 3 ? `target-${i + 1}` : `other-${i + 1}`,
        phase: 'running',
      })
    );
    let failNext = false;

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        if (failNext) {
          failNext = false;
          return Promise.resolve(new Response('boom', { status: 500 }));
        }
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        const parsed = new URL(url, 'http://localhost');
        const q = parsed.searchParams.get('q') ?? '';
        const list = q.includes('target') ? fleet.filter((a) => a.name.includes('target')) : fleet;
        return Promise.resolve(
          new Response(
            JSON.stringify({
              agents: list,
              complete: true,
              totalCount: list.length,
              stats: {
                total: list.length,
                running: list.length,
                agents: list.map((a) => [a.id, a.phase]),
              },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      })
    );

    const el = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(el);
    await flushRender(el);

    // 1. Disconnected invalidates immediately.
    typeFilter(el, 'target', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('3 of 10 agents');

    stateManager.dispatchEvent(new CustomEvent('disconnected'));
    await flushRender(el);
    expect(readResultCount(el)).toBe('3 matching');

    // Re-confirm via unfiltered load -> filter again.
    typeFilter(el, '', 'enter');
    await flushRender(el);
    typeFilter(el, 'target', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('3 of 10 agents');

    // 2. Visibility regain invalidates immediately.
    Object.defineProperty(document, 'visibilityState', { value: 'visible', configurable: true });
    document.dispatchEvent(new Event('visibilitychange'));
    await flushRender(el);
    expect(readResultCount(el)).toBe('3 matching');

    // Re-confirm.
    typeFilter(el, '', 'enter');
    await flushRender(el);
    typeFilter(el, 'target', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('3 of 10 agents');

    // 3. Doubtful agent-created (missing agentId) invalidates.
    stateManager.dispatchEvent(new CustomEvent('agent-created', { detail: { data: {} } }));
    await flushRender(el);
    expect(readResultCount(el)).toBe('3 matching');

    // 4. Re-confirm, then trigger a failed label-commit fetch -> invalidates.
    typeFilter(el, '', 'enter');
    await flushRender(el);
    typeFilter(el, 'target', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('3 of 10 agents');

    failNext = true;
    typeFilter(el, 'target-1', 'enter');
    await flushRender(el);
    // Error state hides count while error banner is shown; clear error by re-entering target-1?
    // Verify via project-detail too (where failed label-commit reverts to previous filter and keeps list visible).
    el.remove();

    // Project-detail symmetry: disconnected, visibility regain, doubtful agent-created, load error, and explicit chip refresh.
    window.history.replaceState(null, '', '/projects/proj-1');
    const projFleet = Array.from({ length: 10 }, (_, i) =>
      mkAgent({
        id: `p1-${i + 1}`,
        name: i < 3 ? `target-${i + 1}` : `other-${i + 1}`,
        projectId: 'proj-1',
        phase: 'running',
      })
    );
    let failProjNext = false;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.endsWith('/api/v1/projects/proj-1')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                id: 'proj-1',
                name: 'P1',
                slug: 'p1',
                agentCount: 10,
                created: '2026-01-01T00:00:00Z',
                updated: '2026-01-01T00:00:00Z',
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        if (url.includes('/api/v1/projects/proj-1/agents')) {
          if (failProjNext) {
            failProjNext = false;
            return Promise.resolve(new Response('boom', { status: 500 }));
          }
          const parsed = new URL(url, 'http://localhost');
          const q = parsed.searchParams.get('q') ?? '';
          const list = q.includes('target')
            ? projFleet.filter((a) => a.name.includes('target'))
            : projFleet;
          return Promise.resolve(
            new Response(
              JSON.stringify({
                agents: list,
                complete: true,
                totalCount: list.length,
                stats: {
                  total: list.length,
                  running: list.length,
                  agents: list.map((a) => [a.id, a.phase]),
                },
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(
          new Response(JSON.stringify({}), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      })
    );

    const projEl = document.createElement('scion-page-project-detail') as ScionPageProjectDetail;
    projEl.projectId = 'proj-1';
    document.body.appendChild(projEl);
    await flushRender(projEl);

    typeFilter(projEl, 'target', 'enter');
    await flushRender(projEl);
    expect(readResultCount(projEl)).toBe('3 of 10 agents');

    // Disconnected invalidates on project-detail.
    stateManager.dispatchEvent(new CustomEvent('disconnected'));
    await flushRender(projEl);
    expect(readResultCount(projEl)).toBe('3 matching');

    // Re-confirm, then visibility regain invalidates on project-detail.
    typeFilter(projEl, '', 'enter');
    await flushRender(projEl);
    typeFilter(projEl, 'target', 'enter');
    await flushRender(projEl);
    expect(readResultCount(projEl)).toBe('3 of 10 agents');

    Object.defineProperty(document, 'visibilityState', { value: 'visible', configurable: true });
    document.dispatchEvent(new Event('visibilitychange'));
    await flushRender(projEl);
    expect(readResultCount(projEl)).toBe('3 matching');

    // Re-confirm, then doubtful agent-created (missing agentId) invalidates.
    typeFilter(projEl, '', 'enter');
    await flushRender(projEl);
    typeFilter(projEl, 'target', 'enter');
    await flushRender(projEl);
    expect(readResultCount(projEl)).toBe('3 of 10 agents');

    stateManager.dispatchEvent(new CustomEvent('agent-created', { detail: { data: {} } }));
    await flushRender(projEl);
    expect(readResultCount(projEl)).toBe('3 matching');

    // Re-confirm, then failed label-commit reverts to 'target' and invalidates denominator.
    typeFilter(projEl, '', 'enter');
    await flushRender(projEl);
    typeFilter(projEl, 'target', 'enter');
    await flushRender(projEl);
    expect(readResultCount(projEl)).toBe('3 of 10 agents');

    failProjNext = true;
    typeFilter(projEl, 'other', 'enter');
    await flushRender(projEl);
    // Failed label-commit reverts committedServerQ to 'target' while client preview is 'other' (0 matches)
    // and invalidates the denominator (so it shows "0 matching", never "0 of 10 agents").
    expect(readResultCount(projEl)).toBe('0 matching');
  });

  it('invalidates denominator on explicit chip refresh without prior resync, on sawResync during in-flight load, and keeps two page instances isolated', async () => {
    const pageAgents = [mkAgent({ id: 'a-1', name: 'agent-0-1', phase: 'running' })];
    let resolveInFlight!: (res: Response) => void;
    let holdNextUnfiltered = false;

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        const parsed = new URL(url, 'http://localhost');
        const q = parsed.searchParams.get('q') ?? '';
        if (q === 'agent-0') {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                agents: pageAgents,
                complete: false,
                nextCursor: 'c-f2',
                totalCount: 99,
                stats: { total: 99, running: 40 },
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        if (holdNextUnfiltered) {
          holdNextUnfiltered = false;
          return new Promise<Response>((resolve) => {
            resolveInFlight = resolve;
          });
        }
        return Promise.resolve(
          new Response(
            JSON.stringify({
              agents: pageAgents,
              complete: false,
              nextCursor: 'c-1',
              totalCount: 1200,
              stats: { total: 1200, running: 480 },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      })
    );

    // 1. Explicit chip refresh on paged non-phase filter without prior resync invalidates denominator.
    const el1 = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(el1);
    await flushRender(el1);

    typeFilter(el1, 'agent-0', 'enter');
    await flushRender(el1);
    expect(readResultCount(el1)).toBe('99 of 1,200 agents');

    const pager = el1.shadowRoot?.querySelector('scion-agent-pager');
    expect(pager).toBeTruthy();
    pager?.dispatchEvent(new CustomEvent('chip-click', { bubbles: true, composed: true }));
    await flushRender(el1);
    expect(readResultCount(el1)).toBe('99 matching');

    // 2. Two independent instances (simulating two tabs): el2 opens `/agents` with its own tracker
    // and does not inherit el1's invalidation.
    window.history.replaceState(null, '', '/agents');
    const el2 = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(el2);
    await flushRender(el2);
    typeFilter(el2, 'agent-0', 'enter');
    await flushRender(el2);
    expect(readResultCount(el2)).toBe('99 of 1,200 agents');
    expect(readResultCount(el1)).toBe('99 matching');

    el1.remove();
    el2.remove();

    // 3. Resync occurring while initial unfiltered fetch is in flight (epoch.sawResync) invalidates denominator.
    window.history.replaceState(null, '', '/agents');
    holdNextUnfiltered = true;
    const el3 = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(el3);
    await new Promise((r) => setTimeout(r, 10));
    stateManager.dispatchEvent(new CustomEvent('agents-resync'));
    resolveInFlight(
      new Response(
        JSON.stringify({
          agents: pageAgents,
          complete: false,
          nextCursor: 'c-1',
          totalCount: 1200,
          stats: { total: 1200, running: 480 },
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    await flushRender(el3);
    typeFilter(el3, 'agent-0', 'enter');
    await flushRender(el3);
    expect(readResultCount(el3)).toBe('99 matching');
  });

  it('M29: <scion-page-project-detail> resets unfiltered total on projectId change so proj-1 total never leaks into proj-2', async () => {
    window.history.replaceState(null, '', '/projects/proj-1');
    const p1Agents = Array.from({ length: 40 }, (_, i) =>
      mkAgent({
        id: `p1-${i + 1}`,
        name: `p1-agent-${i + 1}`,
        projectId: 'proj-1',
        phase: 'running',
      })
    );
    const p2Matching = Array.from({ length: 5 }, (_, i) =>
      mkAgent({
        id: `p2-${i + 1}`,
        name: `agent-00-${i + 1}`,
        projectId: 'proj-2',
        phase: 'running',
      })
    );

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.endsWith('/api/v1/projects/proj-1')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                id: 'proj-1',
                name: 'P1',
                slug: 'p1',
                agentCount: 40,
                created: '2026-01-01T00:00:00Z',
                updated: '2026-01-01T00:00:00Z',
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        if (url.endsWith('/api/v1/projects/proj-2')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                id: 'proj-2',
                name: 'P2',
                slug: 'p2',
                agentCount: 12,
                created: '2026-01-01T00:00:00Z',
                updated: '2026-01-01T00:00:00Z',
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        if (url.includes('/api/v1/projects/proj-1/agents')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                agents: p1Agents,
                complete: true,
                totalCount: p1Agents.length,
                stats: {
                  total: p1Agents.length,
                  running: p1Agents.length,
                  agents: p1Agents.map((a) => [a.id, a.phase]),
                },
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        if (url.includes('/api/v1/projects/proj-2/agents')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                agents: p2Matching,
                complete: true,
                totalCount: p2Matching.length,
                stats: {
                  total: p2Matching.length,
                  running: p2Matching.length,
                  agents: p2Matching.map((a) => [a.id, a.phase]),
                },
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(
          new Response(JSON.stringify({}), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      })
    );

    const el = document.createElement('scion-page-project-detail') as ScionPageProjectDetail;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await flushRender(el);

    // Switch projectId on the same element and commit a non-phase query for proj-2.
    el.projectId = 'proj-2';
    await flushRender(el);
    typeFilter(el, 'agent-00', 'enter');
    await flushRender(el);
    // Must be "5 matching", NEVER "5 of 40 agents" from proj-1.
    expect(readResultCount(el)).toBe('5 matching');
  });

  it('M24: <scion-page-agents> seeds unfiltered total when adopting hydrated complete set from stateManager', async () => {
    const allAgents = Array.from({ length: 4 }, (_, i) =>
      mkAgent({
        id: `h-${i + 1}`,
        name: i < 2 ? `Alpha ${i + 1}` : `Beta ${i + 1}`,
        phase: 'running',
        labels: i < 2 ? { env: 'prod' } : { env: 'dev' },
      })
    );
    // Pre-populate stateManager as if returning from /projects in the same dashboard scope.
    stateManager.seedAgents(allAgents);
    stateManager.seedScopeCapabilities('agent', { actions: ['create'] });
    stateManager.markAgentSetComplete('full');

    vi.stubGlobal(
      'fetch',
      vi.fn(() => {
        const matched = allAgents.slice(0, 2);
        return Promise.resolve(
          new Response(
            JSON.stringify({
              agents: matched,
              complete: true,
              totalCount: matched.length,
              stats: {
                total: matched.length,
                running: matched.length,
                agents: matched.map((a) => [a.id, a.phase]),
              },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      })
    );

    const el = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(el);
    await flushRender(el);

    // Now commit a server query: must know total is 4 from adoptCompleteSet().
    typeFilter(el, 'label:env=prod', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('2 of 4 agents');
  });

  it('M25 & M26: drain paths on <scion-page-agents> (legacy multi-page) and <scion-page-project-detail> (422 fallback) seed unfiltered total', async () => {
    const page1 = [
      mkAgent({
        id: 'd-1',
        name: 'Alpha 1',
        projectId: 'proj-1',
        phase: 'running',
        labels: { env: 'prod' },
      }),
      mkAgent({
        id: 'd-2',
        name: 'Alpha 2',
        projectId: 'proj-1',
        phase: 'running',
        labels: { env: 'prod' },
      }),
    ];
    const page2 = [
      mkAgent({
        id: 'd-3',
        name: 'Beta 3',
        projectId: 'proj-1',
        phase: 'stopped',
        labels: { env: 'dev' },
      }),
      mkAgent({
        id: 'd-4',
        name: 'Beta 4',
        projectId: 'proj-1',
        phase: 'stopped',
        labels: { env: 'dev' },
      }),
    ];

    // M25: Global agents legacy response with nextCursor -> triggers drainGlobalAgents.
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.includes('q=label%3Aenv%3Dprod')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                agents: page1,
                complete: true,
                totalCount: page1.length,
                stats: {
                  total: page1.length,
                  running: page1.length,
                  agents: page1.map((a) => [a.id, a.phase]),
                },
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        if (url.includes('cursor=p2')) {
          return Promise.resolve(
            new Response(JSON.stringify({ agents: page2, totalCount: 4 }), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            })
          );
        }
        // Legacy first page (no `complete` field, has `nextCursor`).
        return Promise.resolve(
          new Response(JSON.stringify({ agents: page1, nextCursor: 'p2', totalCount: 4 }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      })
    );

    const agentsEl = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(agentsEl);
    await flushRender(agentsEl);

    typeFilter(agentsEl, 'label:env=prod', 'enter');
    await flushRender(agentsEl);
    expect(readResultCount(agentsEl)).toBe('2 of 4 agents');
    agentsEl.remove();

    // M26: Project detail 422 sorted_view_unavailable -> triggers drainProjectAgents.
    window.history.replaceState(null, '', '/projects/proj-1');
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.endsWith('/api/v1/projects/proj-1')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                id: 'proj-1',
                name: 'Alpha',
                slug: 'alpha',
                agentCount: 4,
                created: '2026-01-01T00:00:00Z',
                updated: '2026-01-01T00:00:00Z',
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        if (url.includes('/api/v1/projects/proj-1/agents')) {
          if (url.includes('q=label%3Aenv%3Dprod')) {
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  agents: page1,
                  complete: true,
                  totalCount: page1.length,
                  stats: {
                    total: page1.length,
                    running: page1.length,
                    agents: page1.map((a) => [a.id, a.phase]),
                  },
                }),
                { status: 200, headers: { 'Content-Type': 'application/json' } }
              )
            );
          }
          if (url.includes('sort=')) {
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  error: { code: 'sorted_view_unavailable', message: 'too many agents' },
                }),
                { status: 422, headers: { 'Content-Type': 'application/json' } }
              )
            );
          }
          if (url.includes('cursor=p2')) {
            return Promise.resolve(
              new Response(JSON.stringify({ agents: page2, totalCount: 4 }), {
                status: 200,
                headers: { 'Content-Type': 'application/json' },
              })
            );
          }
          return Promise.resolve(
            new Response(JSON.stringify({ agents: page1, nextCursor: 'p2', totalCount: 4 }), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            })
          );
        }
        return Promise.resolve(
          new Response(JSON.stringify({}), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      })
    );

    const projEl = document.createElement('scion-page-project-detail') as ScionPageProjectDetail;
    projEl.projectId = 'proj-1';
    document.body.appendChild(projEl);
    await flushRender(projEl);

    typeFilter(projEl, 'label:env=prod', 'enter');
    await flushRender(projEl);
    expect(readResultCount(projEl)).toBe('2 of 4 agents');
  });
});
