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
import { formatFilterResultCount } from '../shared/filter-box/filter-count.js';

export interface AgentWindowFilterCountInput {
  window: Pick<
    AgentListWindow,
    'state' | 'total' | 'totalApproximate' | 'display' | 'incompleteReason'
  >;
  /** Length of the page's live held agent array (`this.agents`). */
  agentsLength: number;
  /**
   * True iff `this.agents` holds the complete unfiltered set for this scope
   * (no non-phase server filter applied to the held set).
   */
  holdsCompleteUnfilteredSet: boolean;
}

/**
 * Computes and formats the active filter match count for an `AgentListWindow`-backed
 * page (`<scion-page-agents>` and `<scion-page-project-detail>`).
 *
 * - Complete unfiltered sets (the client holds every agent in scope): `"N of M agents"`,
 *   with both numbers computed directly from the client's live held set.
 * - Paged sets or server-filtered subsets: `"N matching"` (or `"N+ matching"` when
 *   approximate or incomplete), with no denominator.
 */
export function formatAgentWindowFilterCount(input: AgentWindowFilterCountInput): string {
  const { window: win } = input;
  if (win.state === 'paged') {
    const hasServerTotal = typeof win.total === 'number';
    const matched = hasServerTotal ? win.total : win.display.length;
    const matchedApproximate = hasServerTotal ? win.totalApproximate : true;
    return formatFilterResultCount({
      active: true,
      matched,
      matchedApproximate,
      total: null,
      singular: 'agent',
      plural: 'agents',
    });
  }

  const matched = win.display.length;
  const matchedApproximate = win.incompleteReason !== null;
  let total: number | null = null;
  let totalApproximate = false;
  if (input.holdsCompleteUnfilteredSet) {
    if (win.incompleteReason === null) {
      total = input.agentsLength;
    } else if (win.incompleteReason === 'capped') {
      total = input.agentsLength;
      totalApproximate = true;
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
