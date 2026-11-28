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

import { describe, expect, it } from 'vitest';
import {
  UnfilteredAgentTotalTracker,
  formatAgentWindowFilterCount,
  type AgentWindowFilterCountInput,
} from './agent-filter-count.js';

function makeIds(n: number, prefix = 'a'): Array<{ id: string }> {
  return Array.from({ length: n }, (_, i) => ({ id: `${prefix}-${i + 1}` }));
}

function makeWindow(
  overrides: Partial<AgentWindowFilterCountInput['window']> = {}
): AgentWindowFilterCountInput['window'] {
  return {
    state: 'small',
    total: null,
    totalApproximate: false,
    display: [],
    incompleteReason: null,
    stats: { total: 0, running: 0 },
    memberIndex: {
      countOnly: false,
      size: 0,
      approximate: false,
    } as AgentWindowFilterCountInput['window']['memberIndex'],
    ...overrides,
  };
}

describe('UnfilteredAgentTotalTracker', () => {
  it('tracks unfiltered complete loads and phase-only sorted complete loads with stats', () => {
    const tracker = new UnfilteredAgentTotalTracker();
    const agents = makeIds(40);

    // Real hub shape for phase-only complete load: complete: true, all 40 agents, stats present.
    tracker.onCompleteLoad({
      serverQ: 'phase:running',
      loadedQ: '',
      agents,
      sortedComplete: true,
      stats: { total: 40, running: 16 },
    });
    expect(tracker.agentsIsUnfiltered).toBe(true);
    expect(tracker.unfilteredTotal).toBe(40);
    expect(tracker.unfilteredTotalApproximate).toBe(false);
  });

  it('does not treat a phase-only complete load without stats as unfiltered', () => {
    const tracker = new UnfilteredAgentTotalTracker();
    tracker.onCompleteLoad({
      serverQ: 'phase:running',
      loadedQ: '',
      agents: makeIds(16),
      sortedComplete: true,
    });
    expect(tracker.agentsIsUnfiltered).toBe(false);
    expect(tracker.unfilteredTotal).toBeNull();
  });

  it('keeps unfilteredTotal live on create and delete while filtered, idempotently by agent id', () => {
    const tracker = new UnfilteredAgentTotalTracker();
    tracker.onCompleteLoad({
      serverQ: '',
      loadedQ: '',
      agents: makeIds(40),
      sortedComplete: true,
      stats: { total: 40, running: 16 },
    });

    // Switch to a server-filtered complete load.
    tracker.onCompleteLoad({
      serverQ: 'agent-001',
      loadedQ: 'agent-001',
      agents: makeIds(5),
      sortedComplete: true,
      stats: { total: 5, running: 2 },
    });
    expect(tracker.agentsIsUnfiltered).toBe(false);
    expect(tracker.unfilteredTotal).toBe(40);

    // Live create of a new agent increments +1; duplicate create for same ID is a no-op.
    expect(tracker.onCreated('a-41')).toBe(true);
    expect(tracker.unfilteredTotal).toBe(41);
    expect(tracker.onCreated('a-41')).toBe(false);
    expect(tracker.unfilteredTotal).toBe(41);

    // Delete of two known agents decrements -2.
    expect(tracker.onDeleted(['a-10', 'a-11'])).toBe(true);
    expect(tracker.unfilteredTotal).toBe(39);

    // Duplicate deleted event for an already-deleted agent is a no-op.
    expect(tracker.onDeleted(['a-10'])).toBe(false);
    expect(tracker.unfilteredTotal).toBe(39);

    // Create + delete in one flush (onCreated never fired for 'ephemeral-1'): ignored.
    expect(tracker.onDeleted(['ephemeral-1'])).toBe(false);
    expect(tracker.unfilteredTotal).toBe(39);

    // Restore of a previously deleted agent re-adds it (+1).
    expect(tracker.onCreated('a-10')).toBe(true);
    expect(tracker.unfilteredTotal).toBe(40);
  });

  it('tracks paged unfiltered and phase-only loads, including approximate counts and idempotent deletes without stats.agents', () => {
    const tracker = new UnfilteredAgentTotalTracker();
    // Phase-only paged load (e.g. deep-link /agents?q=phase:running on 1,200 agents).
    tracker.onPagedLoad({
      serverQ: 'phase:running',
      loadedQ: '',
      totalCount: 480,
      totalCountApproximate: false,
      stats: {
        total: 1200,
        running: 480,
        agents: makeIds(1200).map((a) => [a.id, 'running'] as const),
      },
    });
    expect(tracker.agentsIsUnfiltered).toBe(false);
    expect(tracker.unfilteredTotal).toBe(1200);
    expect(tracker.unfilteredTotalApproximate).toBe(false);

    // Create + delete in one flush is ignored because stats.agents seeded knownIds.
    expect(tracker.onDeleted(['never-counted'])).toBe(false);
    expect(tracker.unfilteredTotal).toBe(1200);

    // Approximate paged load without stats.agents (> 2,000 agents).
    tracker.onPagedLoad({
      serverQ: '',
      loadedQ: '',
      totalCount: 2000,
      totalCountApproximate: true,
      stats: { total: 2000, running: 500, totalApproximate: true },
    });
    expect(tracker.unfilteredTotal).toBe(2000);
    expect(tracker.unfilteredTotalApproximate).toBe(true);

    // Duplicate delete is still idempotent even without stats.agents.
    expect(tracker.onDeleted(['x-1'])).toBe(true);
    expect(tracker.unfilteredTotal).toBe(1999);
    expect(tracker.onDeleted(['x-1'])).toBe(false);
    expect(tracker.unfilteredTotal).toBe(1999);
  });

  it('updates unfilteredTotal on capped drain and unfiltered merge', () => {
    const tracker = new UnfilteredAgentTotalTracker();
    tracker.onDrainLoad({
      drainQ: '',
      agents: makeIds(2000),
      complete: false,
      capped: true,
      error: null,
    });
    expect(tracker.agentsIsUnfiltered).toBe(true);
    expect(tracker.unfilteredTotal).toBe(2000);
    expect(tracker.unfilteredTotalApproximate).toBe(true);

    tracker.onMerged(makeIds(2001), 'capped');
    expect(tracker.unfilteredTotal).toBe(2001);
    expect(tracker.unfilteredTotalApproximate).toBe(true);

    tracker.onMerged(makeIds(41), null);
    expect(tracker.unfilteredTotal).toBe(41);
    expect(tracker.unfilteredTotalApproximate).toBe(false);
  });
});

describe('formatAgentWindowFilterCount', () => {
  it('uses stats.total for phase-only paged views even when unfilteredTotal is null', () => {
    const out = formatAgentWindowFilterCount({
      window: makeWindow({
        state: 'paged',
        total: 480,
        totalApproximate: false,
        stats: { total: 1200, running: 480 },
        memberIndex: {
          countOnly: false,
          size: 1200,
          approximate: false,
        } as AgentWindowFilterCountInput['window']['memberIndex'],
      }),
      agentsLength: 0,
      agentsIsUnfiltered: false,
      phaseOnlyServerFilter: true,
      unfilteredTotal: null,
      unfilteredTotalApproximate: false,
    });
    expect(out).toBe('480 of 1,200 agents');
  });

  it('marks both matched and total approximate when local unfiltered set is capped', () => {
    const out = formatAgentWindowFilterCount({
      window: makeWindow({
        state: 'capped',
        display: makeIds(15) as AgentWindowFilterCountInput['window']['display'],
        incompleteReason: 'capped',
      }),
      agentsLength: 2000,
      agentsIsUnfiltered: true,
      phaseOnlyServerFilter: true,
      unfilteredTotal: 2000,
      unfilteredTotalApproximate: true,
    });
    expect(out).toBe('15+ of 2,000+ agents');
  });

  it('falls back to "N matching" when local set is filtered and unfilteredTotal is null', () => {
    const out = formatAgentWindowFilterCount({
      window: makeWindow({
        state: 'small',
        display: makeIds(5) as AgentWindowFilterCountInput['window']['display'],
        incompleteReason: null,
      }),
      agentsLength: 5,
      agentsIsUnfiltered: false,
      phaseOnlyServerFilter: false,
      unfilteredTotal: null,
      unfilteredTotalApproximate: false,
    });
    expect(out).toBe('5 matching');
  });
});
