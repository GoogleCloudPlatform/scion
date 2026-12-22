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
 * Shared single-row toolbar renderer and styles for the hub-wide agents page
 * (`agents.ts`) and the project agents view (`project-detail.ts`).
 *
 * Left to right:
 * 1. Status segmented control (`All`, `Running`, `Suspended`, `Waiting`)
 * 2. `"Filter agents…"` filter box
 * 3. Card-view `Sort` dropdown (grid view only)
 * 4. Grid / list / graph view selector
 * 5. `Display` menu (hidden in graph view; folds columns + expand + compact + colored icons + unified Reset defaults)
 * 6. `Stop All` button (rightmost, when permitted and running agents exist)
 */

import { css, html, nothing, type TemplateResult } from 'lit';
import type { AgentSortField, SortDir } from '../../shared/agent-sort.js';
import type { ColumnDef } from '../../shared/agent-columns.js';
import type { ValueSuggestionProvider } from '../../shared/filter-query/index.js';
import { syncSingleSelectMenuChecked, type SlCheckboxMenuItem } from '../../utils/menu-checkbox.js';
import type {
  AgentDisplayColumnOptions,
  AgentDisplayExpandOptions,
  AgentListControls,
} from './agent-list-controls.js';
import type { FilterCommitDetail, FilterInputDetail } from './filter-box/filter-box.js';
import type { ViewMode } from './view-toggle.js';

export const AGENT_STATUS_SEGMENTS = ['all', 'running', 'suspended', 'waiting'] as const;
export type AgentStatusSegment = (typeof AGENT_STATUS_SEGMENTS)[number];

/**
 * Migrates a legacy persisted status phase from localStorage (`scion-filter-*-phase*`).
 * Removed toolbar phases (`stopping`, `stopped`, `error`) and unknown values fall back
 * to `null` (`All`) rather than restoring a stuck or empty selector.
 */
export function migrateSavedAgentPhaseFilter(
  storedPhase: string | null
): 'running' | 'suspended' | null {
  if (storedPhase === 'running' || storedPhase === 'suspended') {
    return storedPhase;
  }
  return null;
}

/**
 * Computes the active segment of the 4-button status selector from the current
 * query's single-value `phase` and `activity` terms.
 * Returns `null` when a non-toolbar phase (e.g. `phase:stopped`) is active in the text box.
 */
export function getActiveStatusSegment(
  activePhase: string | null,
  waiting: boolean
): AgentStatusSegment | null {
  if (waiting) return 'waiting';
  if (activePhase === 'running') return 'running';
  if (activePhase === 'suspended') return 'suspended';
  if (activePhase === '') return 'all';
  return null;
}

/**
 * Computes the atomic `[key, value]` chip updates to apply when a status segment is clicked.
 */
export function statusSegmentQueryUpdates(
  segment: AgentStatusSegment,
  currentlyWaiting: boolean
): Array<[string, string]> {
  switch (segment) {
    case 'all':
      return currentlyWaiting
        ? [
            ['phase', ''],
            ['activity', ''],
          ]
        : [['phase', '']];
    case 'running':
      return currentlyWaiting
        ? [
            ['activity', ''],
            ['phase', 'running'],
          ]
        : [['phase', 'running']];
    case 'suspended':
      return currentlyWaiting
        ? [
            ['activity', ''],
            ['phase', 'suspended'],
          ]
        : [['phase', 'suspended']];
    case 'waiting':
      if (currentlyWaiting) {
        return [['activity', '']];
      }
      return [
        ['phase', ''],
        ['activity', 'waiting_for_input'],
      ];
  }
}

export interface AgentListToolbarOptions<TCol extends string> {
  readonly viewName: 'agents' | 'project_agents';
  readonly viewMode: ViewMode;
  readonly viewStorageKey: string;
  readonly activePhase: string | null;
  readonly waiting: boolean;
  readonly onSelectStatus: (segment: AgentStatusSegment) => void;
  readonly filterQueryText: string;
  readonly filterNotice: string;
  readonly valueSuggestions: ValueSuggestionProvider;
  readonly resultCount: string;
  readonly resultCountCommit: number;
  readonly resultCountLoading: boolean;
  readonly onFilterInput: (e: CustomEvent<FilterInputDetail>) => void;
  readonly onFilterCommit: (e: CustomEvent<FilterCommitDetail>) => void;
  readonly sortField: AgentSortField;
  readonly sortDir: SortDir;
  readonly onToggleSort: (field: AgentSortField) => void;
  readonly onViewChange: (e: CustomEvent<{ view: ViewMode }>) => void;
  readonly controls: AgentListControls;
  readonly columns: AgentDisplayColumnOptions<TCol> & {
    readonly columns: readonly ColumnDef<TCol>[];
  };
  readonly expand?: AgentDisplayExpandOptions;
  readonly showStopAll: boolean;
  readonly stopAllLoading: boolean;
  readonly onStopAll: () => void;
}

export function renderAgentListToolbar<TCol extends string>(
  opts: AgentListToolbarOptions<TCol>
): TemplateResult {
  const activeSegment = getActiveStatusSegment(opts.activePhase, opts.waiting);

  return html`
    <div class="filter-bar" data-testid="agent-list-toolbar">
      <div class="scope-toggle status-toggle" role="group" aria-label="Filter by status">
        <button
          type="button"
          aria-pressed=${String(activeSegment === 'all')}
          class=${activeSegment === 'all' ? 'active' : ''}
          @click=${(): void => opts.onSelectStatus('all')}
        >
          All
        </button>
        <button
          type="button"
          aria-pressed=${String(activeSegment === 'running')}
          class=${activeSegment === 'running' ? 'active' : ''}
          @click=${(): void => opts.onSelectStatus('running')}
        >
          Running
        </button>
        <button
          type="button"
          aria-pressed=${String(activeSegment === 'suspended')}
          class=${activeSegment === 'suspended' ? 'active' : ''}
          @click=${(): void => opts.onSelectStatus('suspended')}
        >
          Suspended
        </button>
        <button
          type="button"
          aria-pressed=${String(activeSegment === 'waiting')}
          class=${activeSegment === 'waiting' ? 'active' : ''}
          title="Filter agents waiting for input from a user or parent agent"
          @click=${(): void => opts.onSelectStatus('waiting')}
        >
          Waiting
        </button>
      </div>
      <scion-filter-box
        view=${opts.viewName}
        .value=${opts.filterQueryText}
        .notice=${opts.filterNotice}
        .valueSuggestions=${opts.valueSuggestions}
        .resultCount=${opts.resultCount}
        .resultCountCommit=${opts.resultCountCommit}
        .resultCountLoading=${opts.resultCountLoading}
        placeholder="Filter agents…"
        @filter-input=${opts.onFilterInput}
        @filter-commit=${opts.onFilterCommit}
      ></scion-filter-box>
      ${opts.viewMode === 'grid'
        ? html`
            <sl-dropdown class="toolbar-sort">
              <sl-button slot="trigger" size="small" outline>
                <sl-icon
                  slot="prefix"
                  name=${opts.sortDir === 'asc' ? 'sort-alpha-down' : 'sort-alpha-down-alt'}
                ></sl-icon>
                Sort: ${opts.sortField}
              </sl-button>
              <sl-menu
                @sl-select=${(e: CustomEvent<{ item: SlCheckboxMenuItem }>): void => {
                  const value = e.detail.item.value as AgentSortField;
                  opts.onToggleSort(value);
                  syncSingleSelectMenuChecked(e.detail.item, opts.sortField === value);
                }}
              >
                <sl-menu-item type="checkbox" value="name" ?checked=${opts.sortField === 'name'}
                  >Name</sl-menu-item
                >
                <sl-menu-item type="checkbox" value="status" ?checked=${opts.sortField === 'status'}
                  >Status</sl-menu-item
                >
                <sl-menu-item
                  type="checkbox"
                  value="created"
                  ?checked=${opts.sortField === 'created'}
                  >Created</sl-menu-item
                >
                <sl-menu-item
                  type="checkbox"
                  value="updated"
                  ?checked=${opts.sortField === 'updated'}
                  >Updated</sl-menu-item
                >
              </sl-menu>
            </sl-dropdown>
          `
        : nothing}
      <scion-view-toggle
        class="toolbar-view-toggle"
        .view=${opts.viewMode}
        storageKey=${opts.viewStorageKey}
        @view-change=${opts.onViewChange}
      ></scion-view-toggle>
      ${opts.viewMode !== 'graph'
        ? opts.controls.renderOptions({
            list: opts.viewMode === 'list',
            columns: opts.columns,
            expand: opts.expand,
          })
        : nothing}
      ${opts.showStopAll
        ? html`
            <sl-button
              class="toolbar-stop-all"
              variant="danger"
              size="small"
              outline
              ?loading=${opts.stopAllLoading}
              ?disabled=${opts.stopAllLoading}
              @click=${(): void => opts.onStopAll()}
            >
              <sl-icon slot="prefix" name="stop-circle"></sl-icon>
              Stop All
            </sl-button>
          `
        : nothing}
    </div>
  `;
}

export const agentListToolbarStyles = css`
  .filter-bar {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    margin-bottom: 1rem;
    flex-wrap: wrap;
  }

  .filter-bar .status-toggle,
  .filter-bar .toolbar-sort,
  .filter-bar .toolbar-view-toggle,
  .filter-bar .agent-options,
  .filter-bar .toolbar-stop-all {
    flex-shrink: 0;
  }

  .filter-bar scion-filter-box {
    flex: 1 1 12rem;
    min-width: 10rem;
    max-width: none;
  }
`;
