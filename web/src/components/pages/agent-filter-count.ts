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

import type { AgentListWindow } from '../../client/agent-list-window.js';
import type { Agent } from '../../shared/types.js';
import { formatFilterResultCount } from '../shared/filter-box/filter-count.js';

export interface UnfilteredTotalStats {
  total: number;
  totalApproximate?: boolean | undefined;
  agents?: ReadonlyArray<readonly [string, string]> | undefined;
}

export interface CompleteLoadInput {
  /** Raw server `?q=` sent in the request (`''` when unfiltered). */
  serverQ: string;
  /** Phase-stripped refusal key (`''` when unfiltered or phase-only). */
  loadedQ: string;
  /** Adopted local agent rows after epoch seeding. */
  agents: ReadonlyArray<Pick<Agent, 'id'>>;
  /** True when the response came from sorted-mode `complete: true` (or complete-set adoption). */
  sortedComplete: boolean;
  /** Response `stats` block when present (sorted mode with `stats=1`). */
  stats?: UnfilteredTotalStats | undefined;
  /** True when an SSE resync happened while this request was in flight. */
  sawResync?: boolean | undefined;
}

export interface PagedLoadInput {
  /** Raw server `?q=` sent in the request (`''` when unfiltered). */
  serverQ: string;
  /** Phase-stripped refusal key (`''` when unfiltered or phase-only). */
  loadedQ: string;
  /** Response `totalCount` (phase-filtered when a phase filter is active). */
  totalCount: number | null;
  /** Response `totalCountApproximate`. */
  totalCountApproximate: boolean;
  /** Response `stats` block when present (phase-independent). */
  stats?: UnfilteredTotalStats | undefined;
  /** True when an SSE resync happened while this request was in flight. */
  sawResync?: boolean | undefined;
}

export interface DrainLoadInput {
  /** Server `?q=` used for the drain (`''` when unfiltered). */
  drainQ: string;
  /** Adopted local agent rows from the drain. */
  agents: ReadonlyArray<Pick<Agent, 'id'>>;
  complete: boolean;
  capped: boolean;
  error: unknown;
}

/**
 * Shared unfiltered-total tracker for `AgentListWindow`-backed pages
 * (`<scion-page-agents>` and `<scion-page-project-detail>`).
 *
 * Maintains the unfiltered denominator across complete loads, paged loads,
 * drains, and live SSE `agent-created` / `agents-changed` events. Tracks known
 * live agent IDs whenever the hub provides the full population (complete loads,
 * complete drains, or non-approximate `stats.agents`) so live create/delete
 * adjustments stay idempotent by agent ID — ignoring duplicate `deleted`
 * events and agents created+deleted within a single store flush.
 */
export class UnfilteredAgentTotalTracker {
  private _unfilteredTotal: number | null = null;
  private _unfilteredTotalApproximate = false;
  private _agentsIsUnfiltered = false;
  private _invalidated = false;
  private knownIds: Set<string> | null = null;
  private createdIds = new Set<string>();
  private deletedIds = new Set<string>();

  get unfilteredTotal(): number | null {
    return this._unfilteredTotal;
  }

  get unfilteredTotalApproximate(): boolean {
    return this._unfilteredTotalApproximate;
  }

  get agentsIsUnfiltered(): boolean {
    return this._agentsIsUnfiltered;
  }

  get invalidated(): boolean {
    return this._invalidated;
  }

  reset(): void {
    this._unfilteredTotal = null;
    this._unfilteredTotalApproximate = false;
    this._agentsIsUnfiltered = false;
    this._invalidated = false;
    this.knownIds = null;
    this.createdIds.clear();
    this.deletedIds.clear();
  }

  /**
   * Drops the cached unfiltered total when live SSE continuity is broken,
   * the tab regains visibility, a load errors, or an explicit refresh cannot
   * confirm the unfiltered fleet. The display falls back honestly to
   * `"N matching"` until a subsequent confirming server load clears it.
   */
  invalidate(): void {
    this._unfilteredTotal = null;
    this._unfilteredTotalApproximate = false;
    this._agentsIsUnfiltered = false;
    this._invalidated = true;
    this.knownIds = null;
    this.createdIds.clear();
    this.deletedIds.clear();
  }

  onCompleteLoad(input: CompleteLoadInput): void {
    if (input.sawResync) {
      this.invalidate();
      return;
    }
    // In sorted mode with `stats=1`, the hub decides `complete` on the
    // phase-independent candidate set and returns the whole unphased readable
    // set even when `serverQ` has `phase:` terms (`loadedQ === ''`). When
    // `stats` is absent (legacy or hypothetical filtered-complete response),
    // only an empty `serverQ` is guaranteed unfiltered.
    const isUnfilteredSet =
      input.serverQ === '' ||
      (input.loadedQ === '' && input.sortedComplete && input.stats !== undefined);
    if (isUnfilteredSet) {
      this._agentsIsUnfiltered = true;
      this._unfilteredTotal = input.agents.length;
      this._unfilteredTotalApproximate = false;
      this._invalidated = false;
      this.knownIds = new Set(input.agents.map((a) => a.id));
      this.createdIds.clear();
      this.deletedIds.clear();
    } else {
      this._agentsIsUnfiltered = false;
    }
  }

  onPagedLoad(input: PagedLoadInput): void {
    if (input.sawResync) {
      this.invalidate();
      return;
    }
    this._agentsIsUnfiltered = false;
    if (input.serverQ === '') {
      this._unfilteredTotal = input.totalCount;
      this._unfilteredTotalApproximate = input.totalCountApproximate;
      this._invalidated = false;
      this.seedKnownIdsFromStats(input.stats, input.totalCountApproximate);
    } else if (input.loadedQ === '' && input.stats !== undefined) {
      // Phase-only paged load: `stats.total` is the phase-independent unfiltered total.
      this._unfilteredTotal = input.stats.total;
      this._unfilteredTotalApproximate = Boolean(input.stats.totalApproximate);
      this._invalidated = false;
      this.seedKnownIdsFromStats(input.stats, Boolean(input.stats.totalApproximate));
    }
  }

  onDrainLoad(input: DrainLoadInput): void {
    if (input.error) {
      this.invalidate();
      return;
    }
    if (input.drainQ === '') {
      if (input.complete && !input.capped) {
        this._agentsIsUnfiltered = true;
        this._unfilteredTotal = input.agents.length;
        this._unfilteredTotalApproximate = false;
        this._invalidated = false;
        this.knownIds = new Set(input.agents.map((a) => a.id));
        this.createdIds.clear();
        this.deletedIds.clear();
      } else if (input.capped) {
        this._agentsIsUnfiltered = true;
        this._unfilteredTotal = input.agents.length;
        this._unfilteredTotalApproximate = true;
        this._invalidated = false;
        this.knownIds = null;
        this.createdIds.clear();
        this.deletedIds.clear();
      } else {
        this.invalidate();
      }
    } else {
      this._agentsIsUnfiltered = false;
    }
  }

  onMerged(
    agents: ReadonlyArray<Pick<Agent, 'id'>>,
    incompleteReason: 'capped' | 'failed' | null
  ): void {
    if (incompleteReason === 'failed') {
      this.invalidate();
      return;
    }
    if (!this._agentsIsUnfiltered) return;
    if (incompleteReason === null) {
      this._unfilteredTotal = agents.length;
      this._unfilteredTotalApproximate = false;
      this._invalidated = false;
      this.knownIds = new Set(agents.map((a) => a.id));
      this.createdIds.clear();
      this.deletedIds.clear();
    } else if (incompleteReason === 'capped') {
      this._unfilteredTotal = agents.length;
      this._unfilteredTotalApproximate = true;
      this._invalidated = false;
      this.knownIds = null;
    }
  }

  onCreated(agentId: string): boolean {
    if (this._unfilteredTotal === null || this._agentsIsUnfiltered) {
      return false;
    }
    if (this.knownIds !== null) {
      if (this.knownIds.has(agentId)) return false;
      this.knownIds.add(agentId);
      this._unfilteredTotal += 1;
      return true;
    }
    if (this.createdIds.has(agentId)) return false;
    this.createdIds.add(agentId);
    this.deletedIds.delete(agentId);
    this._unfilteredTotal += 1;
    return true;
  }

  onDeleted(agentIds: readonly string[]): boolean {
    if (this._unfilteredTotal === null || this._agentsIsUnfiltered || agentIds.length === 0) {
      return false;
    }
    let delta = 0;
    for (const id of agentIds) {
      if (this.knownIds !== null) {
        if (this.knownIds.delete(id)) {
          delta += 1;
        }
      } else {
        if (this.deletedIds.has(id)) continue;
        this.deletedIds.add(id);
        this.createdIds.delete(id);
        delta += 1;
      }
    }
    if (delta === 0) return false;
    this._unfilteredTotal = Math.max(0, this._unfilteredTotal - delta);
    return true;
  }

  private seedKnownIdsFromStats(
    stats: UnfilteredTotalStats | undefined,
    approximate: boolean
  ): void {
    if (!approximate && stats && !stats.totalApproximate && stats.agents) {
      this.knownIds = new Set(stats.agents.map(([id]) => id));
    } else {
      this.knownIds = null;
    }
    this.createdIds.clear();
    this.deletedIds.clear();
  }
}

export interface AgentWindowFilterCountInput {
  window: Pick<
    AgentListWindow,
    | 'state'
    | 'total'
    | 'totalApproximate'
    | 'display'
    | 'incompleteReason'
    | 'stats'
    | 'memberIndex'
  >;
  /** Length of the page's local `agents` array (used when `agentsIsUnfiltered` is true). */
  agentsLength: number;
  /** True only when the local `agents` array holds the unphased unfiltered set. */
  agentsIsUnfiltered: boolean;
  /** True when the committed query has no non-phase server predicates (so `stats.total` is the phase-independent total). */
  phaseOnlyServerFilter: boolean;
  /** Cached unfiltered total from an earlier unfiltered/phase-only load, or `null` when unknown. */
  unfilteredTotal: number | null;
  /** True when `unfilteredTotal` is a lower bound (`+`). */
  unfilteredTotalApproximate: boolean;
  /** True when the tracker has been invalidated (SSE gap, disconnect, visibility regain, error, or non-confirming refresh). */
  invalidated?: boolean | undefined;
}

/**
 * Computes and formats the active filter match count for an `AgentListWindow`-backed
 * page (`<scion-page-agents>` and `<scion-page-project-detail>`).
 *
 * Never trusts `stateManager.isAgentSetComplete()` or `project.agentCount` as a
 * denominator.
 */
export function formatAgentWindowFilterCount(input: AgentWindowFilterCountInput): string {
  const { window: win } = input;
  let matched: number;
  let matchedApproximate: boolean;
  let total: number | null = null;
  let totalApproximate = false;

  if (win.state === 'paged') {
    matched = typeof win.total === 'number' ? win.total : 0;
    matchedApproximate = win.totalApproximate;
    if (!input.invalidated) {
      if (input.phaseOnlyServerFilter && (win.memberIndex.countOnly || win.memberIndex.size > 0)) {
        total = win.stats.total;
        totalApproximate = win.memberIndex.approximate;
      } else if (input.unfilteredTotal !== null) {
        total = input.unfilteredTotal;
        totalApproximate = input.unfilteredTotalApproximate;
      }
    }
  } else {
    matched = win.display.length;
    matchedApproximate = win.incompleteReason !== null;
    if (!input.invalidated) {
      if (input.agentsIsUnfiltered) {
        if (win.incompleteReason === null) {
          total = input.agentsLength;
        } else if (win.incompleteReason === 'capped') {
          total = input.agentsLength;
          totalApproximate = true;
        }
      } else if (input.unfilteredTotal !== null) {
        total = input.unfilteredTotal;
        totalApproximate = input.unfilteredTotalApproximate;
      }
    }
  }

  return formatFilterResultCount({
    active: true,
    matched,
    matchedApproximate,
    total,
    totalApproximate,
    singular: 'agent',
    plural: 'agents',
  });
}
