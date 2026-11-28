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

  it('seeds exact total and knownIds on complete uncapped drain and invalidates on drain or merge error (kills M5)', () => {
    const tracker = new UnfilteredAgentTotalTracker();
    tracker.onDrainLoad({
      drainQ: '',
      agents: makeIds(25),
      complete: true,
      capped: false,
      error: null,
    });
    expect(tracker.agentsIsUnfiltered).toBe(true);
    expect(tracker.unfilteredTotal).toBe(25);
    expect(tracker.unfilteredTotalApproximate).toBe(false);
    expect(tracker.invalidated).toBe(false);

    // Switch to filtered drain, confirm knownIds was seeded from the complete drain.
    tracker.onDrainLoad({
      drainQ: 'agent-0',
      agents: makeIds(5),
      complete: true,
      capped: false,
      error: null,
    });
    expect(tracker.agentsIsUnfiltered).toBe(false);
    expect(tracker.onDeleted(['unknown-id'])).toBe(false);
    expect(tracker.unfilteredTotal).toBe(25);
    expect(tracker.onDeleted(['a-1'])).toBe(true);
    expect(tracker.unfilteredTotal).toBe(24);

    // Drain error invalidates cached total even on a filtered drain (kills N13).
    tracker.onDrainLoad({
      drainQ: 'agent-0',
      agents: makeIds(5),
      complete: false,
      capped: false,
      error: new Error('network error'),
    });
    expect(tracker.unfilteredTotal).toBeNull();
    expect(tracker.agentsIsUnfiltered).toBe(false);
    expect(tracker.invalidated).toBe(true);

    // Complete load with sawResync invalidates instead of trusting the snapshot (kills N11).
    tracker.onCompleteLoad({
      serverQ: '',
      loadedQ: '',
      agents: makeIds(20),
      sortedComplete: true,
      stats: { total: 20, running: 5 },
      sawResync: true,
    });
    expect(tracker.unfilteredTotal).toBeNull();
    expect(tracker.agentsIsUnfiltered).toBe(false);
    expect(tracker.invalidated).toBe(true);

    // Failed merge also invalidates.
    tracker.onCompleteLoad({
      serverQ: '',
      loadedQ: '',
      agents: makeIds(20),
      sortedComplete: true,
      stats: { total: 20, running: 5 },
    });
    expect(tracker.invalidated).toBe(false);
    tracker.onMerged(makeIds(20), 'failed');
    expect(tracker.unfilteredTotal).toBeNull();
    expect(tracker.agentsIsUnfiltered).toBe(false);
    expect(tracker.invalidated).toBe(true);
  });

  it('deduplicates onCreated in approximate mode and ignores stats.agents when approximate (kills M10, M14)', () => {
    const tracker = new UnfilteredAgentTotalTracker();
    // Even if stats.agents is present, approximate=true must NOT seed knownIds.
    tracker.onPagedLoad({
      serverQ: '',
      loadedQ: '',
      totalCount: 2000,
      totalCountApproximate: true,
      stats: {
        total: 2000,
        running: 500,
        totalApproximate: false,
        agents: makeIds(5).map((a) => [a.id, 'running'] as const),
      },
    });
    expect(tracker.unfilteredTotal).toBe(2000);
    expect(tracker.unfilteredTotalApproximate).toBe(true);

    // Because knownIds is null (not seeded from the 5-item stats.agents), deleting an
    // unseen ID decrements the lower bound once and deduplicates repeats.
    expect(tracker.onDeleted(['unseen-999'])).toBe(true);
    expect(tracker.unfilteredTotal).toBe(1999);
    expect(tracker.onDeleted(['unseen-999'])).toBe(false);
    expect(tracker.unfilteredTotal).toBe(1999);

    // Duplicate onCreated in approximate mode must be deduplicated via createdIds.
    expect(tracker.onCreated('new-1')).toBe(true);
    expect(tracker.unfilteredTotal).toBe(2000);
    expect(tracker.onCreated('new-1')).toBe(false);
    expect(tracker.unfilteredTotal).toBe(2000);
  });

  it('invalidate() clears cached total, knownIds, and agentsIsUnfiltered until next confirming load', () => {
    const tracker = new UnfilteredAgentTotalTracker();
    tracker.onCompleteLoad({
      serverQ: '',
      loadedQ: '',
      agents: makeIds(40),
      sortedComplete: true,
      stats: { total: 40, running: 16 },
    });
    expect(tracker.unfilteredTotal).toBe(40);
    expect(tracker.agentsIsUnfiltered).toBe(true);
    expect(tracker.invalidated).toBe(false);

    tracker.invalidate();
    expect(tracker.unfilteredTotal).toBeNull();
    expect(tracker.unfilteredTotalApproximate).toBe(false);
    expect(tracker.agentsIsUnfiltered).toBe(false);
    expect(tracker.invalidated).toBe(true);

    // SSE deltas while invalidated are no-ops.
    expect(tracker.onCreated('a-41')).toBe(false);
    expect(tracker.onDeleted(['a-1'])).toBe(false);
    expect(tracker.unfilteredTotal).toBeNull();

    // A non-phase filtered load does NOT re-confirm.
    tracker.onCompleteLoad({
      serverQ: 'agent-00',
      loadedQ: 'agent-00',
      agents: makeIds(9),
      sortedComplete: true,
      stats: { total: 9, running: 3 },
    });
    expect(tracker.unfilteredTotal).toBeNull();
    expect(tracker.invalidated).toBe(true);

    // A confirming load (phase-only with stats) clears invalidated and restores server total.
    tracker.onCompleteLoad({
      serverQ: 'phase:running',
      loadedQ: '',
      agents: makeIds(38),
      sortedComplete: true,
      stats: { total: 38, running: 12 },
    });
    expect(tracker.unfilteredTotal).toBe(38);
    expect(tracker.agentsIsUnfiltered).toBe(true);
    expect(tracker.invalidated).toBe(false);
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

  it('falls back to "N matching" on phase-only paged views when invalidated', () => {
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
      invalidated: true,
    });
    expect(out).toBe('480 matching');
  });

  it('does not use agentsLength as total when local unfiltered set failed mid-drain (kills M17)', () => {
    const out = formatAgentWindowFilterCount({
      window: makeWindow({
        state: 'capped',
        display: makeIds(15) as AgentWindowFilterCountInput['window']['display'],
        incompleteReason: 'failed',
      }),
      agentsLength: 40,
      agentsIsUnfiltered: true,
      phaseOnlyServerFilter: true,
      unfilteredTotal: null,
      unfilteredTotalApproximate: false,
    });
    expect(out).toBe('15+ matching');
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
