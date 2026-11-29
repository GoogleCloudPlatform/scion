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
import type { Agent } from '../../shared/types.js';
import { formatAgentWindowFilterCount } from './agent-filter-count.js';

function fakeWindow(overrides: {
  state?: 'small' | 'held' | 'capped' | 'paged';
  total?: number | { loaded: number; capped: true };
  totalApproximate?: boolean;
  displayLength?: number;
  incompleteReason?: 'capped' | 'failed' | null;
}): {
  state: 'small' | 'held' | 'capped' | 'paged';
  total: number | { loaded: number; capped: true };
  totalApproximate: boolean;
  display: Agent[];
  incompleteReason: 'capped' | 'failed' | null;
} {
  return {
    state: overrides.state ?? 'small',
    total: overrides.total ?? overrides.displayLength ?? 0,
    totalApproximate: overrides.totalApproximate ?? false,
    display: Array.from({ length: overrides.displayLength ?? 0 }, (_, i) => ({
      id: `a${i}`,
    })) as Agent[],
    incompleteReason: overrides.incompleteReason ?? null,
  };
}

describe('formatAgentWindowFilterCount', () => {
  it('formats complete unfiltered local sets as "N of M agents" from the live held set', () => {
    expect(
      formatAgentWindowFilterCount({
        window: fakeWindow({ state: 'small', displayLength: 12 }),
        agentsLength: 45,
        holdsCompleteUnfilteredSet: true,
      })
    ).toBe('12 of 45 agents');

    expect(
      formatAgentWindowFilterCount({
        window: fakeWindow({ state: 'held', displayLength: 0 }),
        agentsLength: 1,
        holdsCompleteUnfilteredSet: true,
      })
    ).toBe('0 of 1 agent');
  });

  it('formats capped unfiltered drains as "N+ of M+ agents" and failed drains as "N+ matching"', () => {
    expect(
      formatAgentWindowFilterCount({
        window: fakeWindow({
          state: 'capped',
          displayLength: 120,
          incompleteReason: 'capped',
        }),
        agentsLength: 2000,
        holdsCompleteUnfilteredSet: true,
      })
    ).toBe('120+ of 2,000+ agents');

    expect(
      formatAgentWindowFilterCount({
        window: fakeWindow({
          state: 'capped',
          displayLength: 80,
          incompleteReason: 'failed',
        }),
        agentsLength: 300,
        holdsCompleteUnfilteredSet: true,
      })
    ).toBe('80+ matching');
  });

  it('formats server-filtered local sets without a denominator', () => {
    expect(
      formatAgentWindowFilterCount({
        window: fakeWindow({ state: 'small', displayLength: 9 }),
        agentsLength: 9,
        holdsCompleteUnfilteredSet: false,
      })
    ).toBe('9 matching');

    expect(
      formatAgentWindowFilterCount({
        window: fakeWindow({
          state: 'capped',
          displayLength: 40,
          incompleteReason: 'capped',
        }),
        agentsLength: 40,
        holdsCompleteUnfilteredSet: false,
      })
    ).toBe('40+ matching');
  });

  it('formats paged sets as "N matching" or "N+ matching" with no denominator', () => {
    expect(
      formatAgentWindowFilterCount({
        window: fakeWindow({
          state: 'paged',
          total: 600,
          totalApproximate: false,
          displayLength: 50,
        }),
        agentsLength: 0,
        holdsCompleteUnfilteredSet: false,
      })
    ).toBe('600 matching');

    expect(
      formatAgentWindowFilterCount({
        window: fakeWindow({
          state: 'paged',
          total: 2000,
          totalApproximate: true,
          displayLength: 50,
        }),
        agentsLength: 0,
        holdsCompleteUnfilteredSet: false,
      })
    ).toBe('2,000+ matching');

    expect(
      formatAgentWindowFilterCount({
        window: fakeWindow({
          state: 'paged',
          total: 0,
          totalApproximate: false,
          displayLength: 0,
        }),
        agentsLength: 0,
        holdsCompleteUnfilteredSet: false,
      })
    ).toBe('0 matching');

    // Defensive fallback when paged window has no numeric server total: lower bound from loaded rows.
    expect(
      formatAgentWindowFilterCount({
        window: fakeWindow({
          state: 'paged',
          total: { loaded: 50, capped: true },
          totalApproximate: false,
          displayLength: 50,
        }),
        agentsLength: 0,
        holdsCompleteUnfilteredSet: false,
      })
    ).toBe('50+ matching');
  });
});
