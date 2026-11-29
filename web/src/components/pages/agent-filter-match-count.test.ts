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
    harnessConfig: 'gemini',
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

function latestEventSource(): FakeEventSource {
  const es = eventSources[eventSources.length - 1];
  if (!es) throw new Error('Expected EventSource instance');
  return es;
}

async function flushRender(el: { updateComplete: Promise<boolean> }): Promise<void> {
  await new Promise((r) => setTimeout(r, 25));
  await el.updateComplete;
  await new Promise((r) => setTimeout(r, 15));
  await el.updateComplete;
}

function readResultCount(host: HTMLElement): string {
  const box = host.shadowRoot?.querySelector('scion-filter-box') as ScionFilterBox | null;
  if (!box) return '';
  return box.shadowRoot?.querySelector('.result-count')?.textContent?.trim() ?? '';
}

function readAnnouncement(host: HTMLElement): string {
  const box = host.shadowRoot?.querySelector('scion-filter-box') as ScionFilterBox | null;
  if (!box) return '';
  return box.shadowRoot?.querySelector('.result-count-announcement')?.textContent?.trim() ?? '';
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

function parseQ(q: string): { phases: string[]; harnesses: string[]; text: string[] } {
  const phases: string[] = [];
  const harnesses: string[] = [];
  const text: string[] = [];
  for (const tok of q.split(/\s+/).filter(Boolean)) {
    const m = /^(\w+):(.*)$/.exec(tok);
    if (m && m[1] === 'phase') phases.push(...m[2].split(','));
    else if (m && m[1] === 'harness') harnesses.push(...m[2].split(','));
    else text.push(tok.toLowerCase());
  }
  return { phases, harnesses, text };
}

function createHubMock(
  initialAgents: Agent[],
  options?: {
    totalCountApproximate?: boolean;
    afterRead?: () => Promise<void>;
    betweenStatsAndPage?: () => Promise<void>;
    project?: Project;
  }
): {
  state: {
    agents: Agent[];
    totalCountApproximate: boolean;
    afterRead: (() => Promise<void>) | null;
    betweenStatsAndPage: (() => Promise<void>) | null;
  };
  fetchMock: ReturnType<typeof vi.fn>;
} {
  const state = {
    agents: [...initialAgents],
    totalCountApproximate: options?.totalCountApproximate ?? false,
    afterRead: options?.afterRead ?? null,
    betweenStatsAndPage: options?.betweenStatsAndPage ?? null,
  };

  const project: Project = options?.project ?? {
    id: 'proj-1',
    name: 'Alpha',
    slug: 'alpha',
    created: '2026-01-01T00:00:00Z',
    updated: '2026-01-01T00:00:00Z',
    agentCount: initialAgents.length,
    _capabilities: { actions: ['create'] },
  };

  const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
    const urlStr =
      typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
    const url = new URL(urlStr, 'http://localhost');
    const path = url.pathname;
    const p = url.searchParams;

    if (/^\/api\/v1\/(agents|projects\/[^/]+\/agents)$/.test(path)) {
      const q = parseQ(p.get('q') ?? '');
      const projectId = path.startsWith('/api/v1/projects/') ? path.split('/')[4] : null;
      const scope = (a: Agent): boolean => (projectId ? a.projectId === projectId : true);
      const unphased = (a: Agent): boolean =>
        scope(a) &&
        (q.harnesses.length === 0 || q.harnesses.includes(a.harnessConfig ?? '')) &&
        (q.text.length === 0 ||
          q.text.every(
            (t) => a.name.toLowerCase().includes(t) || a.slug.toLowerCase().includes(t)
          ));
      const phased = (a: Agent): boolean =>
        unphased(a) && (q.phases.length === 0 || q.phases.includes(a.phase ?? ''));

      if (!p.has('sort')) {
        const rows = state.agents.filter(phased);
        const limit = Number(p.get('limit')) || 200;
        const off = Number(p.get('cursor')) || 0;
        const page = rows.slice(off, off + limit);
        const nextCursor = off + limit < rows.length ? String(off + limit) : undefined;
        if (state.afterRead) await state.afterRead();
        return new Response(
          JSON.stringify({
            agents: page,
            ...(nextCursor ? { nextCursor } : {}),
            totalCount: rows.length,
            _capabilities: { actions: ['create'] },
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        );
      }

      let stats: Record<string, unknown> | undefined;
      if (p.get('stats') === '1') {
        const s = state.agents.filter(unphased);
        stats = {
          total: s.length,
          running: s.filter((a) => a.phase === 'running').length,
          agents: s.length <= 2000 ? s.map((a) => [a.id, a.phase ?? 'stopped']) : undefined,
          ...(state.totalCountApproximate ? { totalApproximate: true } : {}),
        };
      }
      if (state.betweenStatsAndPage) await state.betweenStatsAndPage();

      const fit = Number(p.get('fit')) || 0;
      const cand = state.agents.filter(unphased);
      const ids = p.get('ids');
      let body: Record<string, unknown>;
      if (!ids && fit > 0 && !p.has('cursor') && cand.length <= fit) {
        body = {
          agents: cand,
          totalCount: cand.length,
          complete: true,
        };
      } else {
        let rows = state.agents.filter(phased);
        if (ids) {
          const idSet = new Set(ids.split(','));
          rows = rows.filter((a) => idSet.has(a.id));
        }
        const limit = Number(p.get('limit')) || 50;
        const off = Number(p.get('cursor')) || 0;
        const page = rows.slice(off, off + limit);
        const nextCursor = off + limit < rows.length ? String(off + limit) : undefined;
        body = {
          agents: page,
          totalCount: rows.length,
          ...(state.totalCountApproximate ? { totalCountApproximate: true } : {}),
          ...(nextCursor ? { nextCursor } : {}),
          ...(fit > 0 ? { complete: false } : {}),
        };
      }
      if (state.afterRead) await state.afterRead();
      return new Response(
        JSON.stringify({
          ...body,
          stats,
          _capabilities: { actions: ['create'] },
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      );
    }

    if (/^\/api\/v1\/projects\/[^/]+$/.test(path)) {
      const id = path.split('/')[4];
      return new Response(JSON.stringify({ ...project, id }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    }

    return new Response(JSON.stringify({}), {
      status: 200,
      headers: { 'Content-Type': 'application/json' },
    });
  });

  vi.stubGlobal('fetch', fetchMock);
  return { state, fetchMock };
}

describe('Filter match count across agent views (simplified stateless design, ptone/scion#9926)', () => {
  beforeEach(() => {
    localStorage.clear();
    window.history.replaceState(null, '', '/agents');
    resetServerFlagStateForTests();
    stubEventSource();
    stateManager.setScope({ type: 'agent-detail', projectId: 'reset', agentId: '__test_reset__' });
    stateManager.setScope({ type: 'dashboard' });
  });

  afterEach(() => {
    document.body.innerHTML = '';
    vi.unstubAllGlobals();
    localStorage.clear();
    window.history.replaceState(null, '', '/agents');
    resetServerFlagStateForTests();
  });

  it('<scion-page-agents> complete set: N of M matches live list under SSE create, delete, soft-delete, restore, and phase change', async () => {
    const initial: Agent[] = [
      mkAgent({ id: 'a1', name: 'Alpha One', phase: 'running', harnessConfig: 'claude' }),
      mkAgent({ id: 'a2', name: 'Alpha Two', phase: 'running', harnessConfig: 'gemini' }),
      mkAgent({ id: 'a3', name: 'Beta One', phase: 'stopped', harnessConfig: 'claude' }),
      mkAgent({ id: 'a4', name: 'Gamma One', phase: 'error', harnessConfig: 'codex' }),
    ];
    const hub = createHubMock(initial);

    const el = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(el);
    await flushRender(el);

    // Hidden when unfiltered.
    expect(readResultCount(el)).toBe('');
    expect(readAnnouncement(el)).toBe('');

    // Typing without committing does not show count or announce.
    typeFilter(el, 'phase:stopped', 'none');
    await flushRender(el);
    expect(readResultCount(el)).toBe('');
    expect(readAnnouncement(el)).toBe('');

    // Clicking Running selector commits phase:running locally on complete set.
    const runningBtn = Array.from(
      el.shadowRoot?.querySelectorAll('.scope-toggle button') ?? []
    ).find((b) => b.textContent?.trim() === 'Running') as HTMLButtonElement;
    runningBtn.click();
    await flushRender(el);

    expect(readResultCount(el)).toBe('2 of 4 agents');
    expect(readAnnouncement(el)).toBe('2 of 4 agents');
    expect(el.shadowRoot?.querySelectorAll('.agent-card').length).toBe(2);

    const es = latestEventSource();

    // Live SSE create (non-matching stopped agent): M grows 4 -> 5, N stays 2; silent to screen reader.
    const a5 = mkAgent({ id: 'a5', name: 'Delta', phase: 'stopped' });
    hub.state.agents.push(a5);
    es.emitUpdate('project.proj-1.agent.created', { agentId: a5.id, ...a5 });
    await flushRender(el);
    expect(readResultCount(el)).toBe('2 of 5 agents');
    expect(readAnnouncement(el)).toBe('2 of 4 agents');

    // Live SSE create (matching running agent): N 2 -> 3, M 5 -> 6; list shows 3 cards.
    const a6 = mkAgent({ id: 'a6', name: 'Epsilon', phase: 'running' });
    hub.state.agents.push(a6);
    es.emitUpdate('project.proj-1.agent.created', { agentId: a6.id, ...a6 });
    await flushRender(el);
    expect(readResultCount(el)).toBe('3 of 6 agents');
    expect(el.shadowRoot?.querySelectorAll('.agent-card').length).toBe(3);
    expect(readAnnouncement(el)).toBe('2 of 4 agents');

    // Live SSE phase change (a1 running -> stopped): N 3 -> 2, M stays 6; still silent.
    es.emitUpdate('project.proj-1.agent.status', { agentId: 'a1', phase: 'stopped' });
    await flushRender(el);
    expect(readResultCount(el)).toBe('2 of 6 agents');
    expect(el.shadowRoot?.querySelectorAll('.agent-card').length).toBe(2);
    expect(readAnnouncement(el)).toBe('2 of 4 agents');

    // Live SSE soft-delete (emits deleted): a2 removed -> N 2 -> 1, M 6 -> 5.
    es.emitUpdate('project.proj-1.agent.deleted', { agentId: 'a2' });
    await flushRender(el);
    expect(readResultCount(el)).toBe('1 of 5 agents');
    expect(el.shadowRoot?.querySelectorAll('.agent-card').length).toBe(1);

    // Live SSE restore (hub emits created with restoredAt): a2 restored -> N 1 -> 2, M 5 -> 6.
    es.emitUpdate('project.proj-1.agent.created', {
      agentId: 'a2',
      restoredAt: '2026-01-01T00:01:00Z',
      ...initial[1],
    });
    await flushRender(el);
    expect(readResultCount(el)).toBe('2 of 6 agents');
    expect(el.shadowRoot?.querySelectorAll('.agent-card').length).toBe(2);
    // Screen reader still has not been spammed by any of those 5 live events.
    expect(readAnnouncement(el)).toBe('2 of 4 agents');

    // Clearing filter via All selector: count hidden, list shows all 6 agents (matches M = 6).
    const allBtn = Array.from(el.shadowRoot?.querySelectorAll('.scope-toggle button') ?? []).find(
      (b) => b.textContent?.trim() === 'All'
    ) as HTMLButtonElement;
    allBtn.click();
    await flushRender(el);
    expect(readResultCount(el)).toBe('');
    expect(readAnnouncement(el)).toBe('');
    expect(el.shadowRoot?.querySelectorAll('.agent-card').length).toBe(6);

    // Committing a text query via Enter AFTER a selector click (filterCommitSeq > 0) still announces.
    typeFilter(el, 'harness:claude', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('2 matching');
    expect(readAnnouncement(el)).toBe('2 matching');
  });

  it('<scion-page-agents> complete set with non-phase server filter shows "N matching" (no denominator) and handles zero matches', async () => {
    const initial: Agent[] = [
      mkAgent({ id: 'a1', name: 'Alpha One', phase: 'running', harnessConfig: 'claude' }),
      mkAgent({ id: 'a2', name: 'Alpha Two', phase: 'running', harnessConfig: 'gemini' }),
      mkAgent({ id: 'a3', name: 'Beta One', phase: 'stopped', harnessConfig: 'claude' }),
      mkAgent({ id: 'a4', name: 'Gamma One', phase: 'error', harnessConfig: 'codex' }),
    ];
    createHubMock(initial);

    const el = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(el);
    await flushRender(el);

    typeFilter(el, 'harness:claude', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('2 matching');
    expect(readAnnouncement(el)).toBe('2 matching');

    // Zero matches.
    typeFilter(el, 'no-such-agent-zzz', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('0 matching');
    expect(readAnnouncement(el)).toBe('0 matching');
  });

  it('<scion-page-agents> deep-linked phase:running on complete fleet shows "N of M agents" with hub stats, and "N matching" if stats absent', async () => {
    const initial: Agent[] = [
      mkAgent({ id: 'a1', phase: 'running' }),
      mkAgent({ id: 'a2', phase: 'running' }),
      mkAgent({ id: 'a3', phase: 'stopped' }),
      mkAgent({ id: 'a4', phase: 'error' }),
    ];
    createHubMock(initial);
    window.history.replaceState(null, '', '/agents?q=phase%3Arunning');

    const el = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(el);
    await flushRender(el);

    expect(readResultCount(el)).toBe('2 of 4 agents');
    expect(readAnnouncement(el)).toBe(''); // no unsolicited announcement on initial load
    el.remove();

    // Hypothetical complete response returning only running rows without stats: never "2 of 2".
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          new Response(
            JSON.stringify({
              agents: [initial[0], initial[1]],
              totalCount: 2,
              complete: true,
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        )
      )
    );
    stateManager.setScope({ type: 'agent-detail', projectId: 'reset2', agentId: '__reset2__' });
    stateManager.setScope({ type: 'dashboard' });

    const el2 = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(el2);
    await flushRender(el2);
    expect(readResultCount(el2)).toBe('2 matching');
  });

  it('<scion-page-agents> 1,200 paged fleet (r4 repros A–D): always "N matching", never "of M"', async () => {
    const fleet = Array.from({ length: 1200 }, (_, i) =>
      mkAgent({
        id: `agent-${i + 1}`,
        name: `Agent ${i + 1}`,
        phase: i % 3 === 0 ? 'stopped' : 'running',
        harnessConfig: i % 2 === 0 ? 'claude' : 'gemini',
      })
    );
    let fired = false;
    const hub = createHubMock(fleet, {
      afterRead: async () => {
        if (fired) return;
        fired = true;
        // Scenario A: create in flight before response lands.
        const extra = mkAgent({ id: 'agent-5000', name: 'Agent 5000', harnessConfig: 'gemini' });
        hub.state.agents.push(extra);
        latestEventSource().emitUpdate('project.proj-1.agent.created', {
          agentId: extra.id,
          ...extra,
        });
        await Promise.resolve();
      },
    });

    const el = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(el);
    await flushRender(el);
    hub.state.afterRead = null;

    // Unfiltered paged: hidden.
    expect(readResultCount(el)).toBe('');

    // Commit harness:claude -> 600 matching (never "600 of 1,200" or "600 of 1,201").
    typeFilter(el, 'harness:claude', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('600 matching');
    expect(readAnnouncement(el)).toBe('600 matching');

    // Commit phase:running on paged fleet -> server totalCount matching, never "of M".
    typeFilter(el, 'phase:running', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('801 matching');
    expect(readAnnouncement(el)).toBe('801 matching');

    // Approximate totalCount on paged fleet -> "N+ matching".
    hub.state.totalCountApproximate = true;
    typeFilter(el, 'harness:claude', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('600+ matching');
    expect(readAnnouncement(el)).toBe('600+ matching');
  });

  it('<scion-page-project-detail> complete set: N of M matches live list (create, delete, other-project create ignored, phase change, grid/list/graph)', async () => {
    const initial: Agent[] = [
      mkAgent({ id: 'p1', projectId: 'proj-1', phase: 'running', harnessConfig: 'claude' }),
      mkAgent({ id: 'p2', projectId: 'proj-1', phase: 'running', harnessConfig: 'gemini' }),
      mkAgent({ id: 'p3', projectId: 'proj-1', phase: 'stopped', harnessConfig: 'claude' }),
    ];
    const hub = createHubMock(initial);
    window.history.replaceState(null, '', '/projects/proj-1');

    const el = document.createElement('scion-page-project-detail') as ScionPageProjectDetail;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await flushRender(el);

    expect(readResultCount(el)).toBe('');

    // Click Running selector.
    const runningBtn = Array.from(
      el.shadowRoot?.querySelectorAll('.scope-toggle button') ?? []
    ).find((b) => b.textContent?.trim() === 'Running') as HTMLButtonElement;
    runningBtn.click();
    await flushRender(el);
    expect(readResultCount(el)).toBe('2 of 3 agents');
    expect(readAnnouncement(el)).toBe('2 of 3 agents');

    const es = latestEventSource();

    // Create in THIS project (non-matching): 2 of 4 agents; silent to screen reader.
    const p4 = mkAgent({ id: 'p4', projectId: 'proj-1', phase: 'stopped' });
    hub.state.agents.push(p4);
    es.emitUpdate('project.proj-1.agent.created', { agentId: p4.id, ...p4 });
    await flushRender(el);
    expect(readResultCount(el)).toBe('2 of 4 agents');
    expect(readAnnouncement(el)).toBe('2 of 3 agents');

    // Create in OTHER project: ignored.
    const other = mkAgent({ id: 'other-1', projectId: 'proj-2', phase: 'running' });
    es.emitUpdate('project.proj-2.agent.created', { agentId: other.id, ...other });
    await flushRender(el);
    expect(readResultCount(el)).toBe('2 of 4 agents');

    // Delete in this project: 1 of 3 agents.
    es.emitUpdate('project.proj-1.agent.deleted', { agentId: 'p1' });
    await flushRender(el);
    expect(readResultCount(el)).toBe('1 of 3 agents');

    // Switch to list and graph views: count remains exact.
    const toggle = el.shadowRoot?.querySelector('scion-view-toggle');
    toggle?.dispatchEvent(new CustomEvent('view-change', { detail: { view: 'list' } }));
    await flushRender(el);
    expect(readResultCount(el)).toBe('1 of 3 agents');

    toggle?.dispatchEvent(new CustomEvent('view-change', { detail: { view: 'graph' } }));
    await flushRender(el);
    expect(readResultCount(el)).toBe('1 of 3 agents');

    // Committing a query via Enter AFTER a selector click (filterCommitSeq > 0) still announces.
    typeFilter(el, 'harness:claude', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('1 matching');
    expect(readAnnouncement(el)).toBe('1 matching');
  });

  it('<scion-page-project-detail> paged 600-agent project: "N matching" and "N+ matching" with no denominator', async () => {
    const fleet = Array.from({ length: 600 }, (_, i) =>
      mkAgent({
        id: `pa-${i + 1}`,
        projectId: 'proj-1',
        name: `Agent ${i + 1}`,
        phase: i % 2 === 0 ? 'running' : 'stopped',
        harnessConfig: i % 3 === 0 ? 'claude' : 'gemini',
      })
    );
    const hub = createHubMock(fleet);
    window.history.replaceState(null, '', '/projects/proj-1');

    const el = document.createElement('scion-page-project-detail') as ScionPageProjectDetail;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await flushRender(el);

    expect(readResultCount(el)).toBe('');

    typeFilter(el, 'harness:claude', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('200 matching');
    expect(readAnnouncement(el)).toBe('200 matching');

    hub.state.totalCountApproximate = true;
    typeFilter(el, 'phase:running', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('300+ matching');
    expect(readAnnouncement(el)).toBe('300+ matching');
  });

  it('<scion-page-agent-graph> excludes lineage ancestors from N, tracks live SSE, and announces only on commit', async () => {
    const agents: Agent[] = [
      mkAgent({ id: 'root', name: 'Root', phase: 'running', ancestry: ['user-1'] }),
      mkAgent({ id: 'child-err', name: 'Child Err', phase: 'error', ancestry: ['user-1', 'root'] }),
      mkAgent({ id: 'leaf-ok', name: 'Leaf OK', phase: 'running', ancestry: ['user-1', 'root'] }),
    ];
    const hub = createHubMock(agents);
    window.history.replaceState(null, '', '/agents/graph');

    const el = document.createElement('scion-page-agent-graph') as AgentGraphPage;
    document.body.appendChild(el);
    await flushRender(el);

    expect(readResultCount(el)).toBe('');

    typeFilter(el, 'phase:error', 'enter');
    await flushRender(el);
    // Root is rendered as a lineage context ancestor, but only child-err matches (1 of 3).
    expect(readResultCount(el)).toBe('1 of 3 agents');
    expect(readAnnouncement(el)).toBe('1 of 3 agents');

    // Live SSE create updates visible count to 1 of 4 without re-announcing.
    const extra = mkAgent({ id: 'leaf-2', name: 'Leaf 2', phase: 'running', ancestry: ['user-1'] });
    hub.state.agents.push(extra);
    latestEventSource().emitUpdate('project.proj-1.agent.created', { agentId: extra.id, ...extra });
    await flushRender(el);
    expect(readResultCount(el)).toBe('1 of 4 agents');
    expect(readAnnouncement(el)).toBe('1 of 3 agents');

    // Clear filter via tree-view clear-filter (onClearFilter) hides count and clears announcement.
    const treeView = el.shadowRoot?.querySelector('scion-agent-tree-view');
    expect(treeView).toBeTruthy();
    treeView?.dispatchEvent(new CustomEvent('clear-filter', { bubbles: true, composed: true }));
    await flushRender(el);
    expect(readResultCount(el)).toBe('');
    expect(readAnnouncement(el)).toBe('');

    // Re-committing via Enter after onClearFilter (filterCommitSeq > 0) announces again.
    typeFilter(el, 'phase:running', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('3 of 4 agents');
    expect(readAnnouncement(el)).toBe('3 of 4 agents');
  });

  it('<scion-page-agents> supports grid/list/graph views, hydrated complete set, and drain loads', async () => {
    const initial: Agent[] = [
      mkAgent({ id: 'h1', name: 'Hydrated 1', phase: 'running' }),
      mkAgent({ id: 'h2', name: 'Hydrated 2', phase: 'stopped' }),
      mkAgent({ id: 'h3', name: 'Hydrated 3', phase: 'error' }),
    ];
    // Pre-populate stateManager as if returning from another dashboard page.
    stateManager.seedAgents(initial);
    stateManager.seedScopeCapabilities('agent', { actions: ['create'] });
    stateManager.markAgentSetComplete('full');
    createHubMock(initial);

    const el = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(el);
    await flushRender(el);

    // Click Running selector on hydrated complete set (adoptCompleteSet path).
    const runningBtn = Array.from(
      el.shadowRoot?.querySelectorAll('.scope-toggle button') ?? []
    ).find((b) => b.textContent?.trim() === 'Running') as HTMLButtonElement;
    runningBtn.click();
    await flushRender(el);
    expect(readResultCount(el)).toBe('1 of 3 agents');
    expect(readAnnouncement(el)).toBe('1 of 3 agents');

    // Switch to list and graph views: count stays exact.
    const toggle = el.shadowRoot?.querySelector('scion-view-toggle');
    toggle?.dispatchEvent(new CustomEvent('view-change', { detail: { view: 'list' } }));
    await flushRender(el);
    expect(readResultCount(el)).toBe('1 of 3 agents');

    toggle?.dispatchEvent(new CustomEvent('view-change', { detail: { view: 'graph' } }));
    await flushRender(el);
    expect(readResultCount(el)).toBe('1 of 3 agents');
    el.remove();

    // Drain path on /agents (graph view forces a complete-set drain when not hydrated).
    localStorage.setItem('scion-view-agents', 'graph');
    stateManager.setScope({ type: 'agent-detail', projectId: 'reset-d', agentId: '__reset_d__' });
    stateManager.setScope({ type: 'dashboard' });
    window.history.replaceState(null, '', '/agents?q=phase%3Arunning');
    const elDrain = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(elDrain);
    await flushRender(elDrain);
    expect(readResultCount(elDrain)).toBe('1 of 3 agents');
    elDrain.remove();

    // Server-filtered drain on /agents (non-phase query in graph view): must show "N matching", never "N of N".
    const drainFleet: Agent[] = [
      mkAgent({ id: 'd1', name: 'Drain 1', phase: 'running', harnessConfig: 'claude' }),
      mkAgent({ id: 'd2', name: 'Drain 2', phase: 'stopped', harnessConfig: 'claude' }),
      mkAgent({ id: 'd3', name: 'Drain 3', phase: 'running', harnessConfig: 'gemini' }),
    ];
    createHubMock(drainFleet);
    stateManager.setScope({ type: 'agent-detail', projectId: 'reset-d2', agentId: '__reset_d2__' });
    stateManager.setScope({ type: 'dashboard' });
    window.history.replaceState(null, '', '/agents?q=harness%3Aclaude');
    const elServerDrain = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(elServerDrain);
    await flushRender(elServerDrain);
    expect(readResultCount(elServerDrain)).toBe('2 matching');
  });

  it('<scion-page-agents> hides interim count while label-commit load is in flight', async () => {
    const initial: Agent[] = [
      mkAgent({ id: 'l1', name: 'Load 1', phase: 'running', harnessConfig: 'claude' }),
      mkAgent({ id: 'l2', name: 'Load 2', phase: 'stopped', harnessConfig: 'claude' }),
      mkAgent({ id: 'l3', name: 'Load 3', phase: 'running', harnessConfig: 'gemini' }),
    ];
    let holdFetch: (() => void) | null = null;
    const hub = createHubMock(initial);

    const el = document.createElement('scion-page-agents') as ScionPageAgents;
    document.body.appendChild(el);
    await flushRender(el);

    // Hold the next fetch so loadAgents('label-commit') stays in loading=true.
    hub.state.afterRead = (): Promise<void> =>
      new Promise<void>((resolve) => {
        holdFetch = resolve;
      });
    typeFilter(el, 'harness:claude', 'enter');
    await flushRender(el);

    expect(readResultCount(el)).toBe('');
    expect(readAnnouncement(el)).toBe('');

    hub.state.afterRead = null;
    holdFetch?.();
    await flushRender(el);
    expect(readResultCount(el)).toBe('2 matching');
    expect(readAnnouncement(el)).toBe('2 matching');
  });

  it('<scion-page-project-detail> deep-linked phase:running (with/without stats), pendingFilterFetch hiding, and projectId reset', async () => {
    const p1Agents: Agent[] = [
      mkAgent({ id: 'p1-1', projectId: 'proj-1', phase: 'running', harnessConfig: 'claude' }),
      mkAgent({ id: 'p1-2', projectId: 'proj-1', phase: 'stopped', harnessConfig: 'gemini' }),
    ];
    const p2Agents: Agent[] = [
      mkAgent({ id: 'p2-1', projectId: 'proj-2', phase: 'running', harnessConfig: 'claude' }),
    ];

    let holdFilterFetch: (() => void) | null = null;
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const urlStr =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        const url = new URL(urlStr, 'http://localhost');
        const path = url.pathname;
        const q = url.searchParams.get('q') ?? '';
        if (path === '/api/v1/projects/proj-1/agents') {
          if (q.includes('harness:claude')) {
            await new Promise<void>((resolve) => {
              holdFilterFetch = resolve;
            });
            return new Response(
              JSON.stringify({
                agents: [p1Agents[0]],
                totalCount: 1,
                complete: true,
                stats: { total: 1, running: 1 },
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            );
          }
          return new Response(
            JSON.stringify({
              agents: p1Agents,
              totalCount: p1Agents.length,
              complete: true,
              stats: { total: p1Agents.length, running: 1 },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          );
        }
        if (path === '/api/v1/projects/proj-2/agents') {
          // Complete response without stats for phase:running -> must not show "1 of 1".
          return new Response(
            JSON.stringify({
              agents: p2Agents,
              totalCount: 1,
              complete: true,
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          );
        }
        if (/^\/api\/v1\/projects\/[^/]+$/.test(path)) {
          const id = path.split('/')[4];
          return new Response(
            JSON.stringify({
              id,
              name: id,
              slug: id,
              created: '2026-01-01T00:00:00Z',
              updated: '2026-01-01T00:00:00Z',
              _capabilities: { actions: ['create'] },
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          );
        }
        return new Response(JSON.stringify({}), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        });
      })
    );

    window.history.replaceState(null, '', '/projects/proj-1?q=phase%3Arunning');
    const el = document.createElement('scion-page-project-detail') as ScionPageProjectDetail;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await flushRender(el);

    expect(readResultCount(el)).toBe('1 of 2 agents');
    expect(readAnnouncement(el)).toBe('');

    // Commit harness:claude while fetch is held -> count hidden during pendingFilterFetch.
    typeFilter(el, 'harness:claude', 'enter');
    await flushRender(el);
    expect(readResultCount(el)).toBe('');
    expect(readAnnouncement(el)).toBe('');

    // Release fetch -> settles to "1 matching" and announces once.
    holdFilterFetch?.();
    await flushRender(el);
    expect(readResultCount(el)).toBe('1 matching');
    expect(readAnnouncement(el)).toBe('1 matching');

    // Deep-link to proj-2 with phase:running and no stats -> "1 matching", never "1 of 1".
    el.remove();
    window.history.replaceState(null, '', '/projects/proj-2?q=phase%3Arunning');
    const el2 = document.createElement('scion-page-project-detail') as ScionPageProjectDetail;
    el2.projectId = 'proj-2';
    document.body.appendChild(el2);
    await flushRender(el2);
    expect(readResultCount(el2)).toBe('1 matching');
    el2.remove();

    // Drain path on /projects/proj-1 (graph view forces complete-set drain).
    localStorage.setItem('scion-view-project-agents', 'graph');
    createHubMock(p1Agents);
    window.history.replaceState(null, '', '/projects/proj-1?q=phase%3Arunning');
    const el3 = document.createElement('scion-page-project-detail') as ScionPageProjectDetail;
    el3.projectId = 'proj-1';
    document.body.appendChild(el3);
    await flushRender(el3);
    expect(readResultCount(el3)).toBe('1 of 2 agents');

    // Changing projectId on an existing element resets agentsIsUnfiltered so stale denominator is never shown.
    el3.projectId = 'proj-2';
    await el3.updateComplete;
    el3.requestUpdate();
    await el3.updateComplete;
    expect(readResultCount(el3)).toBe('1 matching');
  });

  it('<scion-page-agent-graph> hides count and defers announcement while scope reload is loading', async () => {
    const p1Agents: Agent[] = [
      mkAgent({
        id: 'g1',
        name: 'G1',
        projectId: 'proj-1',
        projectSlug: 'alpha',
        phase: 'running',
      }),
      mkAgent({
        id: 'g2',
        name: 'G2',
        projectId: 'proj-1',
        projectSlug: 'alpha',
        phase: 'stopped',
      }),
    ];
    const allAgents: Agent[] = [
      ...p1Agents,
      mkAgent({ id: 'g3', name: 'G3', projectId: 'proj-2', projectSlug: 'beta', phase: 'running' }),
    ];

    let holdUnscopedDrain: (() => void) | null = null;
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const urlStr =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        const url = new URL(urlStr, 'http://localhost');
        if (url.pathname === '/api/v1/agents') {
          if (url.searchParams.has('fit')) {
            // Probe returns complete: false so the graph drains the scoped project instead of marking the store complete.
            return new Response(JSON.stringify({ agents: [p1Agents[0]], complete: false }), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            });
          }
          if (url.searchParams.get('projectId')) {
            return new Response(JSON.stringify({ agents: p1Agents, totalCount: p1Agents.length }), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            });
          }
          // Unscoped drain after clearing project:alpha — hold until released.
          await new Promise<void>((resolve) => {
            holdUnscopedDrain = resolve;
          });
          return new Response(JSON.stringify({ agents: allAgents, totalCount: allAgents.length }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          });
        }
        return new Response(JSON.stringify({}), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        });
      })
    );

    window.history.replaceState(null, '', '/agents/graph?q=project%3Aalpha');
    const el = document.createElement('scion-page-agent-graph') as AgentGraphPage;
    document.body.appendChild(el);
    await flushRender(el);

    expect(readResultCount(el)).toBe('2 of 2 agents');
    expect(readAnnouncement(el)).toBe('');

    // Switching from project:alpha to phase:running triggers an unscoped drain (loading=true while memberScope is still 'proj-1').
    typeFilter(el, 'phase:running', 'enter');
    await flushRender(el);

    expect(readResultCount(el)).toBe('');
    expect(readAnnouncement(el)).toBe('');

    // Release the drain: count settles and deferred commit announcement fires once.
    holdUnscopedDrain?.();
    await flushRender(el);
    expect(readResultCount(el)).toBe('2 of 3 agents');
    expect(readAnnouncement(el)).toBe('2 of 3 agents');
  });

  it('<scion-page-agent-graph> formats capped drain as "N+ of M+ agents"', async () => {
    let page = 0;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL): Promise<Response> => {
        const urlStr =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        const url = new URL(urlStr, 'http://localhost');
        if (url.pathname === '/api/v1/agents') {
          page++;
          const agents = [
            mkAgent({ id: `cap-${page}-1`, name: `Cap ${page} 1`, phase: 'running' }),
            mkAgent({ id: `cap-${page}-2`, name: `Cap ${page} 2`, phase: 'stopped' }),
          ];
          return Promise.resolve(
            new Response(
              JSON.stringify({
                agents,
                nextCursor: String(page),
                totalCount: 100,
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

    window.history.replaceState(null, '', '/agents/graph?q=phase%3Arunning');
    const el = document.createElement('scion-page-agent-graph') as AgentGraphPage;
    document.body.appendChild(el);
    await flushRender(el);

    // 4 capped pages * 2 agents = 8 loaded agents (4 running).
    expect(readResultCount(el)).toBe('4+ of 8+ agents');
  });
});
