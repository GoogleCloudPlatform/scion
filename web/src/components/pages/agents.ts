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
 * Agents list page component
 *
 * Displays all agents across all projects with their status
 */

import { LitElement, html, css, nothing } from 'lit';
import { syncSingleSelectMenuChecked, type SlCheckboxMenuItem } from '../../utils/menu-checkbox.js';
import type { TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { repeat } from 'lit/directives/repeat.js';

import type {
  PageData,
  Agent,
  AgentPhase,
  Capabilities,
  AgentLifecycleAction,
} from '../../shared/types.js';
import {
  can,
  canLifecycle,
  canMessageAgent,
  isTerminalAvailable,
  isAgentRunning,
  RESUME_BEST_EFFORT_CONFIRM_MESSAGE,
  lifecycleActionRequestInit,
} from '../../shared/types.js';

import type { AgentSortField, SortDir } from '../../shared/agent-sort.js';
import {
  AGENT_COLUMNS,
  defaultVisibleAgentColumns,
  loadVisibleAgentColumns,
  saveVisibleAgentColumns,
  toggleAgentColumn,
  type AgentColumnDef,
  type AgentColumnId,
} from '../../shared/agent-columns.js';
import { renderColumnPicker } from '../shared/column-picker.js';
import { agentStatusBadge } from '../../shared/agent-state-display.js';
import { getMessageModeDisplay } from '../../shared/message-mode.js';
import {
  isNeverSuspendActive,
  neverSuspendBadge,
  neverSuspendBadgeStyles,
  resolveSuspendAction,
  showSuspendAction,
} from '../../shared/never-suspend.js';
import { apiFetch, extractApiError } from '../../client/api.js';
import { showPendingSecretsStartHint } from '../../client/pending-secrets.js';
import { stateManager } from '../../client/state.js';
import type { AgentsChangedDetail } from '../../client/state.js';
import { mergeChanged, dropTombstonedPairs } from '../../client/agent-merge.js';
import { AgentListWindow } from '../../client/agent-list-window.js';
import type {
  AgentListTrigger,
  AgentListView,
  AgentListViewState,
  PagedPageParams,
  PagedPageResult,
} from '../../client/agent-list-window.js';
import {
  AgentDrainRunner,
  DRAIN_PAGE_LIMIT,
  type DrainFirstPage,
} from '../../client/agent-drain.js';
import { AgentSeedEpoch } from '../../client/agent-seed-epoch.js';
import { AGENT_PAGER_PAGE_SIZES } from '../shared/agent-pager.js';
import type { AgentPagerPageSize } from '../shared/agent-pager.js';
import '../shared/agent-pager.js';
import { formatNumber } from '../../utils/format-number.js';
import { listPageStyles } from '../shared/resource-styles.js';
import type { ViewMode } from '../shared/view-toggle.js';
import '../shared/status-badge.js';
import { DeletionLeaseController } from '../shared/deletion-badge.js';
import '../shared/deletion-banner.js';
import { runAgentDelete, lifecycleActionErrorMessage } from '../../client/agent-delete.js';
import type { AgentDeleteRequest } from '../../client/agent-delete.js';
import '../shared/message-mode-badge.js';
import { agentBadges } from '../shared/agent-badges.js';
import {
  AGENT_BADGES_FLAG,
  FEATURE_FLAGS_CHANGED_EVENT,
  agentsColumnPickerEnabled,
  isFeatureEnabled,
  neverSuspendEnabled,
} from '../../utils/feature-flags.js';
import { replaceSearch } from '../../client/navigation.js';
import '../shared/filter-box/filter-box.js';
import type { FilterCommitDetail, FilterInputDetail } from '../shared/filter-box/filter-box.js';
import { UnfilteredAgentTotalTracker, formatAgentWindowFilterCount } from './agent-filter-count.js';
import {
  buildAgentValueSuggestions,
  canLiveAddAgent,
  canonical,
  drainServerQuery,
  getActiveSingleKeyValue,
  getViewSchema,
  hasClientOnlyKeys,
  hasNonPhaseServerPredicate,
  hasServerOnlyAgentTerms,
  knownKeysFor,
  matchAgentQuery,
  nonPhasePredicateForQuery,
  nonPhaseServerPredicateForQuery,
  parse as parseFilterQuery,
  phasePredicateForQuery,
  refusalKeyForQuery,
  serverSubset,
  setSingleKeyInQueryWithNotice,
  validate as validateFilterQuery,
  type AgentFilterContext,
  type Query as FilterQuery,
  type ViewSchema,
} from '../../shared/filter-query/index.js';
import {
  collectMissingAncestorIds,
  expandGraphMatchesWithAncestors,
  fetchMissingGraphAncestors,
  isEmptyGraphQuery,
  type GraphFilterResult,
} from './agent-graph-filter.js';
import '../shared/messageability-indicator.js';
import '../shared/view-toggle.js';
import '../shared/agent-tree-view.js';
import type { ScionAgentTreeView } from '../shared/agent-tree-view.js';
import { GraphPaletteController } from '../shared/palette/graph-palette-controller.js';
import '../shared/quick-message-dialog.js';
import { getDenialMessage, MESSAGE_MODE_DISPLAY } from '../../shared/message-mode.js';
import type { DeletionInfo } from '../../shared/types.js';
import { showToast } from '../../utils/toast.js';
import { stopAllNotices, type StopAllResult } from '../../utils/stop-all.js';
import { showConfirm } from '../shared/confirm-dialog.js';
import { terminalHref } from '../../client/open-terminal.js';
import { formatRelative } from '../../utils/time.js';

/** The fit value of the global page's sorted first request: the largest set loaded in one request. */
const GLOBAL_AGENTS_FIT = 500;

const AGENTS_FILTER_SCHEMA: ViewSchema = getViewSchema('agents') ?? {
  view: 'agents',
  keys: [],
  textHelp: '',
};

const PAGER_PAGE_SIZE_STORAGE_KEY = 'scion-pagesize-agents';

/** The global endpoint's response: legacy fields, plus the sorted-mode fields when `sort` was sent. */
interface GlobalAgentsResponse {
  agents?: Agent[];
  nextCursor?: string;
  totalCount?: number;
  /** `totalCount` is a lower bound. */
  totalCountApproximate?: boolean;
  /** Only when `fit` was sent: whether the whole set fit in this response. */
  complete?: boolean;
  /**
   * Only with `stats=1`. `agents` is omitted when `total` is above 2,000
   * (count-only); `totalApproximate` marks `total` and `running` as lower
   * bounds.
   */
  stats?: {
    total: number;
    running: number;
    agents?: Array<[string, string]>;
    totalApproximate?: boolean;
  };
  _capabilities?: Capabilities;
}

/** The window's layout for a page view mode: the `graph` mode is the agent tree. */
function listViewOf(mode: ViewMode): AgentListView {
  return mode === 'graph' ? 'tree' : mode;
}

@customElement('scion-page-agents')
export class ScionPageAgents extends LitElement {
  /**
   * Page data from SSR
   */
  @property({ type: Object })
  pageData: PageData | null = null;

  /**
   * Loading state
   */
  @state()
  private loading = true;

  /**
   * Agents list
   */
  @state()
  private agents: Agent[] = [];

  /**
   * Error message if loading failed
   */
  @state()
  private error: string | null = null;

  /**
   * Loading state for actions
   */
  @state()
  private actionLoading: Record<string, boolean> = {};

  /**
   * Loading state for stop-all action
   */
  @state()
  private stopAllLoading = false;

  /**
   * Scope-level capabilities from the agents list response
   */
  @state()
  private scopeCapabilities: Capabilities | undefined;

  /**
   * Current view mode (grid or list)
   */
  @state()
  private viewMode: ViewMode = 'grid';

  /**
   * One lease timer for this page's deleting agents (ptone/scion#2483 N4).
   * While paged, `this.agents` is empty and the rows are the window's page.
   */
  private readonly deletionLease = new DeletionLeaseController(this, () =>
    this.agentWindow.state === 'paged' ? this.agentWindow.items : this.agents
  );

  /** "Jump to agent" over the graph, offering the agents its tree view shows. */
  readonly graphPalette = new GraphPaletteController(this, {
    treeView: (): ScionAgentTreeView | null =>
      this.renderRoot.querySelector('scion-agent-tree-view'),
  });

  /**
   * Filter scope: 'all' (no filter), 'mine' (created by me), 'shared' (in shared projects)
   */
  /** Unified filter query text. */
  @state()
  private filterQueryText = '';

  @state()
  private filterNotice = '';

  /** Last valid parsed filter query for instant client-side evaluation. */
  private filterQuery: FilterQuery | null = null;

  /**
   * Snapshot of the filter query that matches `committedServerQ` (updated only
   * on initial load, commit, or chip click — never on per-keystroke typing).
   * Used for paged-state SSE add/leave membership checks.
   */
  private committedFilterQuery: FilterQuery | null = null;

  /** Canonical server `?q=` string committed to hub requests. */
  private committedServerQ = '';
  /** The server `?q=` that the currently adopted local set (`this.agents`) was fetched with. */
  private loadedServerQ = '';
  private committedHasClientOnly = false;
  private totalTracker = new UnfilteredAgentTotalTracker();

  private get filterContext(): AgentFilterContext {
    return {
      currentUserId: this.pageData?.user?.id,
      currentUserEmail: this.pageData?.user?.email,
    };
  }

  private readonly agentValueSuggestions = buildAgentValueSuggestions(
    () => (this.agentWindow.state === 'paged' ? this.agentWindow.items : this.agents),
    () => this.filterContext
  );

  @state()
  private sortField: AgentSortField = 'updated';

  @state()
  private sortDir: SortDir = 'desc';

  /** Visible columns for the hub-wide agents table, lazily loaded under `scion-columns-agents` when enabled. */
  @state()
  private visibleColumns: Set<AgentColumnId> = defaultVisibleAgentColumns();

  private visibleColumnsLoaded = false;

  @state()
  private quickMessageAgentId = '';

  @state()
  private quickMessageAgentName = '';

  @state()
  private quickMessageOpen = false;

  /**
   * Whether an agents load (a fit request or a drain) is in flight.
   * Ref-counted, so an older load finishing cannot clear it while a newer
   * one is still running. Disables pager navigation and the chip while
   * paged, and shows "Loading agents…" in place of rows that need the
   * complete set.
   */
  @state()
  private agentsLoading = false;

  private agentsLoadingCount = 0;

  /** Page size of the grid and list pager, persisted under `scion-pagesize-agents`. */
  @state()
  private pagerPageSize: AgentPagerPageSize = 25;

  /** Forces a re-render when the window changes outside a `@state` setter. */
  @state()
  private windowTick = 0;

  /**
   * The agent window behind the grid, list and graph views: small, paged,
   * held or capped. The local states read `this.agents` live through
   * `getHeldAgents`. While paged, an agent joins the member index only
   * when the page was loaded for scope `all` (today's add rule).
   */
  private agentWindow = new AgentListWindow({
    viewState: this.windowViewState(),
    getProjectId: (): string => '',
    isAddable: (agent: Agent): boolean => {
      return canLiveAddAgent(this.committedFilterQuery, agent, this.filterContext);
    },
    fetchPage: (params: PagedPageParams): Promise<PagedPageResult> => this.fetchAgentsPage(params),
    getAgent: (id: string): Agent | undefined => stateManager.getAgent(id),
    getHeldAgents: (): Agent[] => this.agents,
  });

  /** Runs the complete-set drains (complete-needing view states, the held or capped chip). */
  private drainRunner = new AgentDrainRunner();

  private agentsAbortController: AbortController | null = null;
  private agentsLoadGen = 0;
  /** Bumped on every view-state change, so a load can tell the view changed while it was in flight. */
  private viewEpoch = 0;
  /** Only the latest `loadAgents` call clears `loading` or sets `error`. */
  private loadAgentsSeq = 0;

  static override styles = [
    listPageStyles,
    neverSuspendBadgeStyles,
    css`
      .agent-header {
        display: flex;
        align-items: flex-start;
        justify-content: space-between;
        margin-bottom: 0.75rem;
        gap: 0.5rem;
        /* Cards are minmax(320px, 1fr), so the header has ~270px to work with
           and the badges claim most of it. Wrapping lets them drop to their own
           line instead of squeezing the name into a few characters. */
        flex-wrap: wrap;
      }

      /* The name column must be allowed to shrink for the wrapping in
         .resource-name to take effect — min-width:auto on this flex item
         would otherwise hold the header open at the full name width. It is
         the only div in the header; the siblings are badge elements.

         flex:1 matters as much as min-width:0. With only min-width:0 the
         column sizes to its content and, because the badges never shrink,
         absorbs the entire overflow — collapsing to a few characters and
         wrapping the meta lines into a narrow ribbon. Growing into the space
         the badges leave keeps names on as few lines as possible. */
      .agent-header > div {
        /* Full-width basis, so the badges always wrap to their own row rather
           than sometimes fitting beside the name and sometimes not. A per-card
           decision left the grid looking ragged — one card with its status
           badge on the title row, the next with it underneath.

           This also removes the crushing problem at its root: the name column
           is never asked to share the row, so it cannot be squeezed down to a
           few characters. Long names still wrap inside .resource-name, which
           keeps its own min-width:0. */
        flex: 1 1 100%;
        min-width: 0;
      }

      /* The badges keep their intrinsic size so the name absorbs the
         shrinking rather than squeezing the status indicators. */
      .agent-header > scion-status-badge,
      .agent-header > .never-suspend-badge,
      .agent-header > scion-message-mode-badge,
      .agent-header > scion-messageability-indicator {
        flex-shrink: 0;
      }

      .traits-pills {
        display: inline-flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.25rem;
      }

      .trait-msg-group {
        display: inline-flex;
        align-items: center;
        gap: 0.25rem;
      }

      .trait-pill {
        display: inline-flex;
        align-items: center;
        align-self: center;
        gap: 0.25rem;
        flex-shrink: 0;
        padding: 0.0625rem 0.4375rem;
        border-radius: 9999px;
        font-size: 0.6875rem;
        font-weight: 500;
        line-height: 1.25;
        white-space: nowrap;
      }

      .trait-pill sl-icon {
        font-size: 0.72rem;
        flex-shrink: 0;
      }

      .trait-pill--messaging {
        background: var(--scion-badge-warning-bg);
        color: var(--scion-badge-warning-text);
      }

      .trait-pill--lifecycle {
        background: var(--scion-badge-primary-bg);
        color: var(--scion-badge-primary-text);
      }

      .agent-meta {
        font-size: 0.813rem;
        color: var(--scion-text-muted, #64748b);
        margin-top: 0.25rem;
        display: flex;
        flex-direction: column;
        gap: 0.125rem;
      }

      .agent-meta sl-icon {
        font-size: 0.875rem;
        vertical-align: -0.125em;
        opacity: 0.7;
      }

      .agent-meta .broker-link {
        display: inline-flex;
        align-items: center;
        gap: 0.25rem;
        color: var(--scion-text-muted, #64748b);
        text-decoration: none;
      }

      .agent-meta .broker-link:hover {
        color: var(--scion-primary, #3b82f6);
      }

      .agent-meta a {
        color: inherit;
        text-decoration: none;
      }

      .agent-meta a:hover {
        text-decoration: underline;
      }

      .reincarnated-meta {
        font-size: 0.75rem;
        color: var(--scion-text-muted);
        margin-top: 0.125rem;
      }

      .agent-task {
        font-size: 0.875rem;
        color: var(--scion-text, #1e293b);
        margin-top: 0.75rem;
        padding: 0.75rem;
        background: var(--scion-bg-subtle, #f1f5f9);
        border-radius: var(--scion-radius, 0.5rem);
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
      }

      .agent-actions {
        display: flex;
        gap: 0.5rem;
        margin-top: 1rem;
        padding-top: 1rem;
        border-top: 1px solid var(--scion-border, #e2e8f0);
      }

      /* Card-specific: no hover transform for agent cards (they have action buttons) */
      .agent-card {
        background: var(--scion-surface, #ffffff);
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius-lg, 0.75rem);
        padding: 1.5rem;
        transition: all var(--scion-transition-fast, 150ms ease);
      }

      .agent-card:hover {
        border-color: var(--scion-primary, #3b82f6);
        box-shadow: var(--scion-shadow-md, 0 4px 6px -1px rgba(0, 0, 0, 0.1));
      }

      .agent-card scion-deletion-banner {
        margin-top: 0.75rem;
      }

      td scion-deletion-banner {
        margin-top: 0.25rem;
      }

      /* Table-specific: inline action buttons */
      .table-actions {
        display: flex;
        gap: 0.375rem;
        justify-content: flex-end;
      }

      /* Color-coded hover effects for action buttons (skip disabled) */
      .action-btn-danger:not([disabled])::part(base):hover {
        background: var(--scion-action-hover-danger-bg, rgba(239, 68, 68, 0.1));
        border-color: var(--scion-danger-400, #f87171);
        color: var(--scion-danger-600, #dc2626);
      }

      .action-btn-warning:not([disabled])::part(base):hover {
        background: var(--scion-action-hover-warning-bg, rgba(245, 158, 11, 0.1));
        border-color: var(--scion-warning-400, #fbbf24);
        color: var(--scion-warning-600, #d97706);
      }

      .action-btn-success:not([disabled])::part(base):hover {
        background: var(--scion-action-hover-success-bg, rgba(34, 197, 94, 0.1));
        border-color: var(--scion-success-400, #4ade80);
        color: var(--scion-success-600, #16a34a);
      }

      .action-btn-primary:not([disabled])::part(base):hover {
        background: var(--scion-action-hover-primary-bg, rgba(59, 130, 246, 0.1));
        border-color: var(--scion-primary-400, #60a5fa);
        color: var(--scion-primary-600, #2563eb);
      }

      /* On a narrow phone the buttons wrap onto a second row rather than
         run past the screen edge. overflow: hidden only clips the active
         button's background to the rounded corners; the buttons wrap, so
         none is cut off. */
      .scope-toggle {
        display: inline-flex;
        flex-wrap: wrap;
        max-width: 100%;
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius, 0.5rem);
        overflow: hidden;
      }

      .scope-toggle button {
        display: inline-flex;
        align-items: center;
        gap: 0.25rem;
        height: 2rem;
        border: none;
        background: var(--scion-surface, #ffffff);
        color: var(--scion-text-muted, #64748b);
        cursor: pointer;
        padding: 0 0.625rem;
        font-size: 0.8125rem;
        font-family: inherit;
        transition: all 150ms ease;
        white-space: nowrap;
      }

      .scope-toggle button:not(:last-child) {
        border-right: 1px solid var(--scion-border, #e2e8f0);
      }

      .scope-toggle button:hover:not(.active) {
        background: var(--scion-bg-subtle, #f1f5f9);
      }

      .scope-toggle button.active {
        background: var(--scion-primary, #3b82f6);
        color: var(--scion-primary-text, #ffffff);
      }

      .scope-toggle button sl-icon {
        font-size: 0.875rem;
      }

      /* Tighter buttons on narrow phones, so the status filter wraps less.
         It may still wrap to a second row there. */
      @media (max-width: 400px) {
        .scope-toggle button {
          padding: 0 0.4375rem;
        }
      }

      .project-link {
        color: inherit;
        text-decoration: none;
      }

      .project-link:hover {
        text-decoration: underline;
      }

      .filter-bar {
        display: flex;
        align-items: center;
        gap: 0.75rem;
        margin-bottom: 1rem;
        flex-wrap: wrap;
      }

      .filter-bar .label {
        font-size: 0.8125rem;
        color: var(--scion-text-muted, #64748b);
        font-weight: 500;
      }

      th.sortable {
        cursor: pointer;
        user-select: none;
      }

      th.sortable:hover {
        color: var(--scion-text, #1e293b);
      }

      .sort-indicator {
        display: inline-block;
        margin-left: 0.25rem;
        font-size: 0.625rem;
        vertical-align: middle;
        opacity: 0.4;
      }

      th.sorted .sort-indicator {
        opacity: 1;
      }

      .agent-counts {
        color: var(--scion-text-muted, #64748b);
        font-size: 0.875rem;
        margin-bottom: 0.5rem;
      }

      .agent-window-banner {
        display: flex;
        align-items: center;
        gap: 0.75rem;
        padding: 0.5rem 0;
        color: var(--scion-text-muted, #64748b);
        font-size: 0.875rem;
      }

      .agent-window-banner sl-tag {
        cursor: pointer;
      }
    `,
  ];

  private boundOnAgentsChanged = this.onAgentsChanged.bind(this);

  private boundOnAgentsResync = (): void => {
    this.totalTracker.invalidate();
    this.agentWindow.markResync();
    this.requestUpdate();
    this.cancelGraphAncestorsFetch();
    this.attemptedGraphAncestorIds.clear();
    if (this.viewMode === 'graph') {
      this.graphContextVersion++;
    }
  };

  private boundOnDisconnected = (): void => {
    this.totalTracker.invalidate();
    this.requestUpdate();
  };

  private boundOnVisibilityChange = (): void => {
    if (typeof document !== 'undefined' && document.visibilityState === 'visible') {
      this.totalTracker.invalidate();
      this.requestUpdate();
    }
  };

  /**
   * A live create while a server-only filter (`is:mine`, `is:shared`, external
   * `owner:<email>`) is active cannot be decided on the client: it is not added.
   * A paged window shows the chip, and a held or capped set is marked as
   * possibly stale.
   */
  private boundOnAgentCreated = (e: Event): void => {
    const detail = (e as CustomEvent<{ data?: { agentId?: string } }>).detail?.data;
    if (!detail?.agentId) {
      this.totalTracker.invalidate();
      this.requestUpdate();
    } else if (this.totalTracker.onCreated(detail.agentId)) {
      this.requestUpdate();
    }
    if (hasServerOnlyAgentTerms(this.committedFilterQuery, this.filterContext)) {
      this.agentWindow.markMembershipChanged();
    }
  };

  private boundOnWindowChange = (): void => {
    this.windowTick++;
  };

  private readonly boundOnFeatureFlagsChanged = (): void => {
    this.requestUpdate();
  };

  override connectedCallback(): void {
    super.connectedCallback();
    if (typeof window !== 'undefined') {
      window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
    }

    // Read persisted view mode
    const stored = localStorage.getItem('scion-view-agents') as ViewMode | null;
    if (stored === 'grid' || stored === 'list' || stored === 'graph') {
      this.viewMode = stored;
    }

    // Read ?q= from URL, migrating any legacy persisted scope/phase/mode keys once.
    const urlParams = new URLSearchParams(window.location.search);
    const urlQ = urlParams.get('q');
    const storedScope = this.pageData?.user ? localStorage.getItem('scion-scope-agents') : null;
    if (storedScope !== null) {
      localStorage.removeItem('scion-scope-agents');
    }
    const storedPhase = localStorage.getItem('scion-filter-agents-phase');
    if (storedPhase !== null) {
      localStorage.removeItem('scion-filter-agents-phase');
    }
    const storedMode = localStorage.getItem('scion-filter-agents-mode');
    if (storedMode !== null) {
      localStorage.removeItem('scion-filter-agents-mode');
    }
    if (urlQ !== null) {
      this.filterQueryText = urlQ;
    } else {
      const migrated: string[] = [];
      if (storedScope === 'mine' || storedScope === 'shared') {
        migrated.push(`is:${storedScope}`);
      }
      if (
        storedPhase === 'running' ||
        storedPhase === 'stopping' ||
        storedPhase === 'stopped' ||
        storedPhase === 'suspended' ||
        storedPhase === 'error'
      ) {
        migrated.push(`phase:${storedPhase}`);
      }
      if (
        storedMode &&
        (storedMode === 'can_message' ||
          storedMode === 'cannot_message' ||
          Object.hasOwn(MESSAGE_MODE_DISPLAY, storedMode))
      ) {
        migrated.push(`mode:${storedMode}`);
      }
      if (migrated.length > 0) {
        this.filterQueryText = migrated.join(' ');
        this.syncQueryToUrl(this.filterQueryText);
      }
    }
    this.applyInitialFilterQuery(this.filterQueryText);

    // Read persisted sort
    const storedSort = localStorage.getItem('scion-sort-agents');
    if (storedSort) {
      try {
        const parsed = JSON.parse(storedSort) as { field?: unknown; dir?: unknown } | null;
        if (
          parsed &&
          (parsed.field === 'name' ||
            parsed.field === 'status' ||
            parsed.field === 'created' ||
            parsed.field === 'updated') &&
          (parsed.dir === 'asc' || parsed.dir === 'desc')
        ) {
          this.sortField = parsed.field;
          this.sortDir = parsed.dir;
        }
      } catch {
        /* ignore invalid stored sort */
      }
    }

    const storedPageSize = Number(localStorage.getItem(PAGER_PAGE_SIZE_STORAGE_KEY));
    if (AGENT_PAGER_PAGE_SIZES.includes(storedPageSize as AgentPagerPageSize)) {
      this.pagerPageSize = storedPageSize as AgentPagerPageSize;
    }
    // Sync the window with the persisted view state before the first load.
    this.agentWindow.setViewState(this.windowViewState());

    // Set SSE scope to dashboard (all project summaries).
    // This must happen before checking the store because setScope clears
    // state maps when the scope changes (e.g. from agent-detail to dashboard).
    stateManager.setScope({ type: 'dashboard' });

    // Reuse the agents already in the store, avoiding the initial fetch, when
    // this page loaded the complete set earlier in the same dashboard scope
    // (returning from home, projects or the graph); after a scope change the
    // maps were just cleared above. Skip it when a scope filter is active.
    // Also require scope capabilities — without them the "New Agent" button
    // won't render, so we must fetch from the API to get them. And require
    // the state store to hold the complete dashboard set with full objects:
    // otherwise state may hold only a label, mine or shared subset, a
    // single page, or compact objects, which must not render as "all".
    const hydratedAgents = stateManager.getAgents();
    const hydratedCaps = stateManager.getScopeCapabilities('agent');
    if (
      hydratedAgents.length > 0 &&
      hydratedCaps &&
      this.committedServerQ === '' &&
      stateManager.isAgentSetComplete('full')
    ) {
      this.agents = hydratedAgents;
      this.scopeCapabilities = hydratedCaps;
      this.loading = false;
      stateManager.seedAgents(this.agents);
      this.adoptCompleteSet();
    } else {
      void this.loadAgents('page-load');
    }

    // Listen for real-time agent updates
    stateManager.addEventListener('agents-changed', this.boundOnAgentsChanged);
    stateManager.addEventListener('agents-resync', this.boundOnAgentsResync);
    stateManager.addEventListener('disconnected', this.boundOnDisconnected);
    stateManager.addEventListener('agent-created', this.boundOnAgentCreated);
    if (typeof document !== 'undefined') {
      document.addEventListener('visibilitychange', this.boundOnVisibilityChange);
    }
    this.agentWindow.addEventListener('change', this.boundOnWindowChange);
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    if (typeof window !== 'undefined') {
      window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
    }
    stateManager.removeEventListener('agents-changed', this.boundOnAgentsChanged);
    stateManager.removeEventListener('agents-resync', this.boundOnAgentsResync);
    stateManager.removeEventListener('disconnected', this.boundOnDisconnected);
    stateManager.removeEventListener('agent-created', this.boundOnAgentCreated);
    if (typeof document !== 'undefined') {
      document.removeEventListener('visibilitychange', this.boundOnVisibilityChange);
    }
    this.agentWindow.removeEventListener('change', this.boundOnWindowChange);
    this.cancelAgentsLoad();
    this.cancelGraphAncestorsFetch();
  }

  override updated(changed: Map<string, unknown>): void {
    super.updated(changed);
    this.maybeFetchMissingGraphAncestors();
  }

  /** The window's view state from the page's persisted fields and active filter query. */
  private windowViewState(): AgentListViewState {
    const fq = this.filterQuery;
    const cfq = this.committedFilterQuery;
    const ctx = this.filterContext;
    return {
      sortField: this.sortField,
      sortDir: this.sortDir,
      pageSize: this.pagerPageSize,
      view: listViewOf(this.viewMode),
      hasClientOnlyFilter: this.committedHasClientOnly,
      filterPredicate: fq ? (a: Agent) => matchAgentQuery(fq, a, ctx) : null,
      previewDiffersFromCommitted: false,
      committedFilterPredicate: cfq ? (a: Agent) => matchAgentQuery(cfq, a, ctx) : null,
      committedNonPhasePredicate: nonPhasePredicateForQuery(cfq, ctx),
      committedPhasePredicate: phasePredicateForQuery(cfq),
      localStatsPredicate: nonPhaseServerPredicateForQuery(cfq, AGENTS_FILTER_SCHEMA, ctx),
      serverQuery: this.committedServerQ,
    };
  }

  private applyInitialFilterQuery(raw: string): void {
    const parsed = parseFilterQuery(raw, knownKeysFor(AGENTS_FILTER_SCHEMA));
    if (!parsed.error && parsed.query) {
      const v = validateFilterQuery(parsed.query, AGENTS_FILTER_SCHEMA, raw);
      if (!v.error) {
        this.filterQuery = parsed.query;
        this.committedFilterQuery = parsed.query;
        this.committedServerQ = serverSubset(parsed.query, AGENTS_FILTER_SCHEMA);
        this.committedHasClientOnly = hasClientOnlyKeys(parsed.query, AGENTS_FILTER_SCHEMA);
        return;
      }
    }
    this.filterQuery = null;
    this.committedFilterQuery = null;
    this.committedServerQ = '';
    this.committedHasClientOnly = false;
  }

  private syncQueryToUrl(raw: string): void {
    const params = new URLSearchParams(window.location.search);
    const trimmed = raw.trim();
    if (trimmed) {
      params.set('q', trimmed);
    } else {
      params.delete('q');
    }
    replaceSearch(params);
  }

  private handleFilterInput(e: CustomEvent<FilterInputDetail>): void {
    this.filterNotice = '';
    this.filterQueryText = e.detail.value;
  }

  private handleFilterCommit(e: CustomEvent<FilterCommitDetail>): void {
    this.filterNotice = '';
    this.filterQueryText = e.detail.value;
    this.filterQuery = e.detail.query;
    this.syncQueryToUrl(e.detail.value);
    const fq = e.detail.query;
    const nextQ = e.detail.serverQ;
    const nextHasClientOnly = hasClientOnlyKeys(fq, AGENTS_FILTER_SCHEMA);
    const serverChanged = nextQ !== this.committedServerQ;
    const clientOnlyChanged = nextHasClientOnly !== this.committedHasClientOnly;
    this.committedServerQ = nextQ;
    this.committedFilterQuery = fq;
    this.committedHasClientOnly = nextHasClientOnly;
    const ctx = this.filterContext;
    const pred = (a: Agent): boolean => matchAgentQuery(fq, a, ctx);
    this.agentWindow.setViewState({
      filterPredicate: pred,
      previewDiffersFromCommitted: false,
      committedFilterPredicate: pred,
      committedNonPhasePredicate: nonPhasePredicateForQuery(fq, ctx),
      committedPhasePredicate: phasePredicateForQuery(fq),
      localStatsPredicate: nonPhaseServerPredicateForQuery(fq, AGENTS_FILTER_SCHEMA, ctx),
      serverQuery: nextQ,
      hasClientOnlyFilter: nextHasClientOnly,
    });
    if (serverChanged) {
      void this.loadAgents('label-commit');
    } else if (clientOnlyChanged) {
      this.onAgentViewStateChanged();
    }
  }

  private setChipInQuery(key: string, value: string): void {
    const edit = setSingleKeyInQueryWithNotice(
      this.filterQueryText,
      key,
      value,
      AGENTS_FILTER_SCHEMA
    );
    const next = edit.value;
    this.filterNotice = edit.notice ?? '';
    if (next === this.filterQueryText) return;
    this.filterQueryText = next;
    this.syncQueryToUrl(next);
    const parsed = parseFilterQuery(next, knownKeysFor(AGENTS_FILTER_SCHEMA));
    if (!parsed.error && parsed.query) {
      const v = validateFilterQuery(parsed.query, AGENTS_FILTER_SCHEMA, next);
      if (!v.error) {
        const fq = parsed.query;
        const nextQ = serverSubset(fq, AGENTS_FILTER_SCHEMA);
        const nextHasClientOnly = hasClientOnlyKeys(fq, AGENTS_FILTER_SCHEMA);
        const serverChanged = nextQ !== this.committedServerQ;
        const clientOnlyChanged = nextHasClientOnly !== this.committedHasClientOnly;
        this.filterQuery = fq;
        this.committedFilterQuery = fq;
        this.committedServerQ = nextQ;
        this.committedHasClientOnly = nextHasClientOnly;
        const ctx = this.filterContext;
        const pred = (a: Agent): boolean => matchAgentQuery(fq, a, ctx);
        this.agentWindow.setViewState({
          filterPredicate: pred,
          previewDiffersFromCommitted: false,
          committedFilterPredicate: pred,
          committedNonPhasePredicate: nonPhasePredicateForQuery(fq, ctx),
          committedPhasePredicate: phasePredicateForQuery(fq),
          localStatsPredicate: nonPhaseServerPredicateForQuery(fq, AGENTS_FILTER_SCHEMA, ctx),
          serverQuery: nextQ,
          hasClientOnlyFilter: nextHasClientOnly,
        });
        const nextLoadedQ = refusalKeyForQuery(fq, AGENTS_FILTER_SCHEMA);
        if (
          key === 'phase' &&
          (this.loadedServerQ === '' || this.loadedServerQ === nextLoadedQ) &&
          !hasServerOnlyAgentTerms(fq, ctx)
        ) {
          this.onAgentViewStateChanged();
        } else if (serverChanged) {
          void this.loadAgents('label-commit');
        } else if (clientOnlyChanged) {
          this.onAgentViewStateChanged();
        }
      }
    }
  }

  /**
   * Adopt the state store's complete set (`this.agents`) with no request:
   * small, or held when it is larger than one legacy page, so a lifecycle
   * refresh then costs nothing (the phase changes arrive live).
   */
  private adoptCompleteSet(): void {
    if (this.loadedServerQ === '') {
      this.totalTracker.onCompleteLoad({
        serverQ: '',
        loadedQ: '',
        agents: this.agents,
        sortedComplete: true,
      });
    }
    this.agentWindow.adoptDrain({
      complete: true,
      capped: false,
      error: null,
      requests: Math.max(1, Math.ceil(this.agents.length / DRAIN_PAGE_LIMIT)),
    });
  }

  /**
   * Live updates: one `agents-changed` flush merged
   * through `mergeChanged`, replacing the old `onAgentsUpdated` per-event
   * full rebuild over `stateManager.getAgents()`.
   */
  private onAgentsChanged(e: Event): void {
    // `notifyWithData` wraps the payload as `{state, data}` (state.ts); the
    // `AgentsChangedDetail` itself is `detail.data`.
    const detail = (e as CustomEvent<{ data: AgentsChangedDetail }>).detail.data;
    // Paged: the window applies the change to its page and member index.
    this.agentWindow.applyChanges(detail);
    if (this.totalTracker.onDeleted(detail.deleted)) {
      this.requestUpdate();
    }
    if (this.agentWindow.state === 'paged') return;
    const merged = mergeChanged(this.agents, detail, {
      getAgent: (id) => stateManager.getAgent(id),
      // Today's add rule: global page, scope `all` only — a
      // scope filter's server-side response is the source of truth for
      // membership, so a brand-new SSE agent is not added under a filter.
      // An ID already held keeps getting its updates regardless.
      shouldAdd: (agent): boolean => {
        if (!hasNonPhaseServerPredicate(this.committedFilterQuery, AGENTS_FILTER_SCHEMA)) {
          return true;
        }
        return canLiveAddAgent(this.committedFilterQuery, agent, this.filterContext);
      },
      scopeCapabilities: this.scopeCapabilities,
    });
    if (merged !== this.agents) {
      this.agents = merged;
      this.totalTracker.onMerged(merged, this.agentWindow.incompleteReason);
    } else if (this.hasGraphContextChange(detail)) {
      this.graphContextVersion++;
    }
  }

  /**
   * A page load, a scope change or a label commit: shows the loading state,
   * and a failed first request sets `error` (today's error path, including
   * a label 400).
   */
  private async loadAgents(trigger: 'page-load' | 'label-commit' = 'page-load'): Promise<void> {
    const seq = ++this.loadAgentsSeq;
    this.loading = true;
    this.error = null;

    try {
      await this.loadAgentsForView(trigger);
    } catch (err) {
      if (seq !== this.loadAgentsSeq) return;
      this.totalTracker.invalidate();
      console.error('Failed to load agents:', err);
      this.error = err instanceof Error ? err.message : 'Failed to load agents';
    } finally {
      if (seq === this.loadAgentsSeq) this.loading = false;
    }
  }

  /** A lifecycle-action or stop-all refresh, or the chip: keeps the current data on failure. */
  private backgroundRefresh(trigger: AgentListTrigger = 'lifecycle-refresh'): void {
    this.loadAgentsForView(trigger).catch((err) => {
      console.warn('Background refresh failed:', err);
    });
  }

  /**
   * A view-state change (view, sort, phase, mode or page size): one request
   * only if the planner says so. A sorted first request still in flight
   * that no longer fits the view state is superseded first: a page load or
   * label commit is sent again for the new view state.
   */
  private onAgentViewStateChanged(): void {
    this.viewEpoch++;
    const superseded = this.agentWindow.supersededRequest(this.committedServerQ);
    if (superseded) {
      this.cancelAgentsLoad();
      if (superseded === 'page-load' || superseded === 'label-commit') {
        void this.loadAgents(superseded);
        return;
      }
    }
    this.backgroundRefresh('view-change');
  }

  private beginLoadingIndicator(): void {
    this.agentsLoadingCount++;
    this.agentsLoading = true;
  }

  private endLoadingIndicator(): void {
    this.agentsLoadingCount = Math.max(0, this.agentsLoadingCount - 1);
    this.agentsLoading = this.agentsLoadingCount > 0;
  }

  /**
   * Starts a new agents load: supersedes (and aborts) any load or drain
   * still in flight. Returns the generation to check after every `await`
   * and the signal for `apiFetch`.
   */
  private beginAgentsLoad(): { gen: number; signal: AbortSignal } {
    this.cancelAgentsLoad();
    const controller = new AbortController();
    this.agentsAbortController = controller;
    return { gen: ++this.agentsLoadGen, signal: controller.signal };
  }

  /** Aborts every agents request in flight: the first request, a drain and the window's page fetch. */
  private cancelAgentsLoad(): void {
    this.agentsAbortController?.abort();
    this.agentsAbortController = null;
    this.drainRunner.abort();
    this.agentsLoadGen++;
    this.agentWindow.cancelPageFetch();
    this.agentWindow.endSortedRequest();
  }

  private isStaleAgentsLoad(gen: number): boolean {
    return gen !== this.agentsLoadGen;
  }

  /**
   * The page's single request-choosing function. Every trigger calls it
   * once, and the window's planner picks the one request it needs: a
   * sorted fit request, a drain (complete-needing view states), a paged
   * refresh (the paged chip), or nothing. Rejects when the first request
   * fails; resolves without changes when superseded. When the view state
   * changed while the request was in flight and the adopted result no
   * longer fits it, plans again for the current view state.
   */
  private async loadAgentsForView(trigger: AgentListTrigger): Promise<void> {
    const plan = this.agentWindow.planRequest(trigger, this.committedServerQ);
    if (plan === 'none') return;
    if (trigger === 'chip' || trigger === 'lifecycle-refresh') {
      this.totalTracker.invalidate();
    }
    if (plan === 'page') {
      await this.agentWindow.refresh();
      return;
    }
    const viewEpoch = this.viewEpoch;
    let adopted: boolean;
    this.beginLoadingIndicator();
    try {
      adopted = plan === 'fit' ? await this.loadFitAgents(trigger) : await this.drainGlobalAgents();
    } catch (err) {
      this.totalTracker.invalidate();
      // The stored cursors were minted under the previous view state.
      if (trigger === 'view-change' && this.agentWindow.state === 'paged') {
        this.agentWindow.invalidateCursors();
      }
      throw err;
    } finally {
      this.endLoadingIndicator();
    }
    if (
      adopted &&
      viewEpoch !== this.viewEpoch &&
      this.agentWindow.planRequest('view-change', this.committedServerQ) !== 'none'
    ) {
      // A view change, so a failure keeps the adopted rows, as a
      // background view-change refresh does, and never becomes the page
      // error of the load that just succeeded.
      try {
        await this.loadAgentsForView('view-change');
      } catch (err) {
        console.warn('View refresh failed:', err);
      }
    }
  }

  /**
   * The sorted first request: complete (small, the response is the whole
   * set) or paged. Resolves `true` when a result was adopted, `false` when
   * superseded.
   */
  private async loadFitAgents(trigger: AgentListTrigger): Promise<boolean> {
    const { gen, signal } = this.beginAgentsLoad();
    const serverQ = this.committedServerQ;
    const ticket = this.agentWindow.beginSortedRequest(trigger, serverQ);
    const params = new URLSearchParams();
    params.set('sort', this.serverSortField);
    params.set('dir', this.sortDir);
    params.set('limit', String(this.pagerPageSize));
    params.set('fit', String(GLOBAL_AGENTS_FIT));
    params.set('stats', '1');
    if (serverQ) params.set('q', serverQ);

    // Opened before the request is sent, so a live change that lands while
    // it is in flight survives the (older) response.
    const epoch = new AgentSeedEpoch();
    try {
      let response: Response;
      try {
        response = await apiFetch(`/api/v1/agents?${params.toString()}`, { signal });
      } catch (err) {
        if (this.isStaleAgentsLoad(gen) || this.isAbortError(err)) return false;
        throw err;
      }
      if (this.isStaleAgentsLoad(gen)) return false;
      if (!response.ok) {
        throw new Error(
          await extractApiError(response, `HTTP ${response.status}: ${response.statusText}`)
        );
      }
      const body = (await response.json()) as GlobalAgentsResponse | Agent[];
      if (this.isStaleAgentsLoad(gen)) return false;
      const data: GlobalAgentsResponse = Array.isArray(body) ? { agents: body } : body;

      const legacy = data.complete === undefined;
      if (legacy && data.nextCursor) {
        this.agentWindow.endSortedRequest(ticket);
        return await this.drainGlobalAgents(gen, {
          firstPage: {
            agents: data.agents || [],
            nextCursor: data.nextCursor,
            capabilities: Array.isArray(body) ? undefined : data._capabilities,
          },
          epoch,
        });
      }
      const complete = data.complete === true || legacy;

      this.adoptScopeCapabilities(Array.isArray(body) ? undefined : data._capabilities);
      // Seeding drops any agent already deleted live: a REST response can
      // race an SSE `deleted`.
      if (complete) {
        const fq = this.committedFilterQuery;
        const loadedQ = refusalKeyForQuery(fq, AGENTS_FILTER_SCHEMA);
        this.loadedServerQ = loadedQ;
        this.agents = epoch.seed(data.agents || [], {
          partial: false,
          isMember: (agent) => canLiveAddAgent(fq, agent, this.filterContext),
        }).agents;
        this.totalTracker.onCompleteLoad({
          serverQ,
          loadedQ,
          agents: this.agents,
          sortedComplete: data.complete === true,
          stats: data.stats,
          sawResync: epoch.sawResync,
        });
        this.agentWindow.setSmall(epoch.sawResync);
        this.markCompleteSet(loadedQ);
      } else {
        // Paged: `this.agents` stays empty; stats and Stop-all read the
        // member index through the window.
        this.agents = [];
        this.totalTracker.onPagedLoad({
          serverQ,
          loadedQ: refusalKeyForQuery(this.committedFilterQuery, AGENTS_FILTER_SCHEMA),
          totalCount: data.totalCount ?? null,
          totalCountApproximate: Boolean(data.totalCountApproximate),
          stats: data.stats,
          sawResync: epoch.sawResync,
        });
        this.agentWindow.setPaged(this.seedPage(epoch, data), ticket.key);
      }
      return true;
    } finally {
      epoch.close();
      this.agentWindow.endSortedRequest(ticket);
    }
  }

  /**
   * The complete-set drain of a complete-needing view state, or the held
   * or capped chip. Ends in small (one page), held, or capped. Rejects when
   * the first page fails; resolves `true` when a result was adopted.
   */
  private async drainGlobalAgents(
    carriedGen?: number,
    carry?: { firstPage: DrainFirstPage; epoch: AgentSeedEpoch }
  ): Promise<boolean> {
    const gen = carriedGen ?? this.beginAgentsLoad().gen;
    const fq = this.committedFilterQuery;
    const drainQ = drainServerQuery(fq, AGENTS_FILTER_SCHEMA);
    const params = new URLSearchParams();
    if (drainQ) params.set('q', drainQ);
    const qs = params.toString();
    const result = await this.drainRunner.run({
      url: qs ? `/api/v1/agents?${qs}` : '/api/v1/agents',
      view: 'full',
      ...(!hasServerOnlyAgentTerms(fq, this.filterContext)
        ? {
            isMember: (agent: Agent): boolean => canLiveAddAgent(fq, agent, this.filterContext),
          }
        : {}),
      ...(carry ?? {}),
    });
    if (!result || this.isStaleAgentsLoad(gen)) return false; // superseded.
    if (result.firstPageFailed) {
      throw new Error(result.error?.message ?? 'Failed to load agents');
    }
    this.loadedServerQ = drainQ;
    this.agents = result.agents;
    this.totalTracker.onDrainLoad({
      drainQ,
      agents: result.agents,
      complete: result.complete,
      capped: result.capped,
      error: result.error,
    });
    this.adoptScopeCapabilities(result.capabilities);
    this.agentWindow.adoptDrain(result);
    if (result.complete && !result.capped && !result.error) {
      this.markCompleteSet(drainQ);
    }
    return true;
  }

  /** Today's scope capabilities handling for a first response. */
  private adoptScopeCapabilities(caps: Capabilities | undefined): void {
    this.scopeCapabilities = caps;
    if (caps) stateManager.seedScopeCapabilities('agent', caps);
  }

  /**
   * After a complete load: the state store holds the complete dashboard
   * set when it was loaded with no committed server query.
   */
  private markCompleteSet(serverQ = ''): void {
    if (serverQ === '') {
      stateManager.markAgentSetComplete('full');
    }
  }

  /** The server sort of a sorted request: `created`, or `updated` for every other sort field. */
  private get serverSortField(): 'updated' | 'created' {
    return this.sortField === 'created' ? 'created' : 'updated';
  }

  /** `true` iff `err` is the `AbortError` of an intentionally superseded request. */
  private isAbortError(err: unknown): boolean {
    return err instanceof Error && err.name === 'AbortError';
  }

  /** The window's own paged navigation and paged-chip fetches. */
  private async fetchAgentsPage(params: PagedPageParams): Promise<PagedPageResult> {
    const qs = new URLSearchParams();
    qs.set('sort', this.serverSortField);
    qs.set('dir', this.sortDir);
    qs.set('limit', String(params.limit));
    if (params.cursor) qs.set('cursor', params.cursor);
    if (params.ids?.length) qs.set('ids', params.ids.join(','));
    if (params.wantStats) qs.set('stats', '1');
    if (this.committedServerQ) qs.set('q', this.committedServerQ);

    const epoch = new AgentSeedEpoch();
    try {
      const response = await apiFetch(`/api/v1/agents?${qs.toString()}`, {
        signal: params.signal,
      });
      if (!response.ok) {
        this.totalTracker.invalidate();
        throw new Error(await extractApiError(response, 'Failed to load agents'));
      }
      const data = (await response.json()) as GlobalAgentsResponse;
      if (params.wantStats) {
        this.totalTracker.onPagedLoad({
          serverQ: this.committedServerQ,
          loadedQ: refusalKeyForQuery(this.committedFilterQuery, AGENTS_FILTER_SCHEMA),
          totalCount: data.totalCount ?? null,
          totalCountApproximate: Boolean(data.totalCountApproximate),
          stats: data.stats,
          sawResync: epoch.sawResync,
        });
      } else if (epoch.sawResync) {
        this.totalTracker.invalidate();
      }
      return this.seedPage(epoch, data);
    } catch (err) {
      if (!this.isAbortError(err)) {
        this.totalTracker.invalidate();
      }
      throw err;
    } finally {
      epoch.close();
    }
  }

  /**
   * Seed one sorted page under its epoch and build the window's page
   * result. Rows of agents already deleted live are left out, and their
   * IDs are dropped from `stats.agents` too, so a deleted agent never
   * re-enters the member index. A left-out row whose agent the store no
   * longer holds is counted for the backfill chip (`AgentSeedResult.dropped`):
   * the page is short by at least that many rows. The live
   * changes and any resync since the request was sent go to the window to
   * replay.
   */
  private seedPage(epoch: AgentSeedEpoch, data: GlobalAgentsResponse): PagedPageResult {
    // A full-view page: each object replaces the stored one, so a field
    // the server no longer sends does not linger.
    const seeded = epoch.seed(data.agents || [], { partial: false });
    let stats = data.stats;
    if (stats?.agents) {
      const agents = dropTombstonedPairs(stats.agents, stateManager.getDeletedAgentIds());
      if (agents !== stats.agents) stats = { ...stats, agents };
    }
    return {
      agents: seeded.agents,
      nextCursor: data.nextCursor,
      totalCount: data.totalCount ?? seeded.agents.length,
      totalCountApproximate: data.totalCountApproximate,
      stats,
      liveChanged: epoch.changedIds,
      liveUnknown: epoch.unknownChanges,
      liveDeleted: epoch.deletedChanges,
      droppedRows: seeded.dropped.length,
      liveResync: epoch.sawResync,
    };
  }

  /**
   * Apply an optimistic lifecycle patch: merged into H in the local
   * states, replacing on-page rows while paged. `deletedIds` leave H at
   * once; while paged they leave with the follow-up refresh or live delete.
   */
  private applyOptimisticAgents(patch: Agent[], deletedIds: string[] = []): void {
    if (!this.agentWindow.isLocal) {
      this.agentWindow.applyLocalUpdate(patch);
      return;
    }
    const byId = new Map(patch.map((a) => [a.id, a]));
    this.agents = mergeChanged(
      this.agents,
      {
        upserted: patch.map((a) => a.id),
        deleted: deletedIds,
        unknown: new Map(),
        generation: stateManager.scopeGeneration,
      },
      {
        getAgent: (id) => byId.get(id),
        shouldAdd: () => false,
        scopeCapabilities: this.scopeCapabilities,
      }
    );
  }

  /** The agent with `id` as currently shown: H, the current page, then the state store. */
  private findShownAgent(id: string): Agent | undefined {
    return (
      this.agents.find((a) => a.id === id) ??
      this.agentWindow.items.find((a) => a.id === id) ??
      stateManager.getAgent(id)
    );
  }

  /**
   * Delete through the shared helper (ptone/scion#2483 phase 2): the row's
   * Delete button (`event` for the Alt-key bypass), and the failure
   * banner's Retry (no confirm) and Force. On 204 the row goes now; on 202
   * the helper has applied "Deleting…" and the SSE `deleted` removes it.
   */
  private async deleteAgent(agentId: string, opts: AgentDeleteRequest = {}): Promise<void> {
    const outcome = await runAgentDelete({
      agentId,
      agentName: this.findShownAgent(agentId)?.name,
      ...opts,
      onBusy: (busy): void => {
        this.actionLoading = { ...this.actionLoading, [agentId]: busy };
      },
    });
    if (outcome.kind === 'deleted') {
      // Drops the row from the held set now; on a paged page the background
      // refresh drops it (GoogleCloudPlatform/scion#2451).
      this.applyOptimisticAgents([], [agentId]);
      this.backgroundRefresh();
    } else if (outcome.kind === 'failed') {
      showToast(outcome.message);
    }
  }

  private async handleAgentAction(
    agentId: string,
    action: AgentLifecycleAction,
    event?: MouseEvent
  ): Promise<void> {
    const shown = this.findShownAgent(agentId);
    if (action === 'suspend' && shown) {
      const resolved = await resolveSuspendAction(shown);
      if (!resolved) return;
      action = resolved;
    }

    if (action === 'force-resume') {
      if (
        !(await showConfirm(RESUME_BEST_EFFORT_CONFIRM_MESSAGE, {
          title: 'Resume (best effort)',
          confirmText: 'Resume',
          variant: 'primary',
        }))
      ) {
        return;
      }
    }

    if (action === 'delete') {
      await this.deleteAgent(agentId, { event });
      return;
    }

    // Apply optimistic phase update immediately
    const optimisticPhase: Record<string, string> = {
      start: 'starting',
      stop: 'stopping',
      suspend: 'stopping',
      'force-suspend': 'stopping',
      resume: 'starting',
      'force-resume': 'starting',
    };
    if (shown) {
      this.applyOptimisticAgents([{ ...shown, phase: optimisticPhase[action] as Agent['phase'] }]);
    }

    const actionUrls: Record<string, string> = {
      start: `/api/v1/agents/${agentId}/start`,
      stop: `/api/v1/agents/${agentId}/stop`,
      suspend: `/api/v1/agents/${agentId}/suspend`,
      'force-suspend': `/api/v1/agents/${agentId}/suspend`,
      resume: `/api/v1/agents/${agentId}/start`,
      'force-resume': `/api/v1/agents/${agentId}/start`,
    };

    try {
      const response = await apiFetch(actionUrls[action], lifecycleActionRequestInit(action));

      if (!response.ok) {
        throw new Error(await lifecycleActionErrorMessage(response, `Failed to ${action} agent`));
      }
      if (actionUrls[action].endsWith('/start')) void showPendingSecretsStartHint();

      this.backgroundRefresh();
    } catch (err) {
      console.error(`Failed to ${action} agent:`, err);
      showToast(err instanceof Error ? err.message : `Failed to ${action} agent`);
      // Roll back optimistic update on failure
      this.backgroundRefresh();
    }
  }

  /**
   * Stop-all visibility: a running agent in H in the local states (today's
   * check), the member index while paged, or the snapshot running count in
   * count-only mode.
   */
  private hasRunningAgents(): boolean {
    return this.agentWindow.stats.running > 0;
  }

  private async handleStopAll(): Promise<void> {
    if (!(await showConfirm('Are you sure you want to stop all running agents?'))) {
      return;
    }

    // Optimistic: mark all running agents shown as "stopping"
    const shownAgents = this.agentWindow.isLocal ? this.agents : this.agentWindow.items;
    this.applyOptimisticAgents(
      shownAgents
        .filter((a) => isAgentRunning(a))
        .map((a) => ({ ...a, phase: 'stopping' as const }))
    );
    this.stopAllLoading = true;

    try {
      const response = await apiFetch('/api/v1/agents/stop-all', {
        method: 'POST',
      });

      if (!response.ok) {
        throw new Error(await extractApiError(response, 'Failed to stop all agents'));
      }

      const result = (await response.json()) as StopAllResult;
      for (const notice of stopAllNotices(result)) {
        showToast(notice.message, notice.variant);
      }

      this.backgroundRefresh();
    } catch (err) {
      console.error('Failed to stop all agents:', err);
      showToast(err instanceof Error ? err.message : 'Failed to stop all agents');
      this.backgroundRefresh();
    } finally {
      this.stopAllLoading = false;
    }
  }

  private onViewChange(e: CustomEvent<{ view: ViewMode }>): void {
    this.viewMode = e.detail.view;
    this.agentWindow.setViewState({ view: listViewOf(this.viewMode) });
    this.onAgentViewStateChanged();
  }

  private formatRelativeTime(isoString: string): string {
    const ms = new Date(isoString).getTime();
    if (Number.isNaN(ms)) return '—';
    // A future instant is clock skew between hub and browser.
    if (ms > Date.now()) return 'just now';
    return formatRelative(isoString, { style: 'narrow' });
  }

  private toggleSort(field: AgentSortField): void {
    if (this.sortField === field) {
      this.sortDir = this.sortDir === 'asc' ? 'desc' : 'asc';
    } else {
      this.sortField = field;
      this.sortDir = field === 'name' ? 'asc' : 'desc';
    }
    localStorage.setItem(
      'scion-sort-agents',
      JSON.stringify({ field: this.sortField, dir: this.sortDir })
    );
    this.agentWindow.setViewState({ sortField: this.sortField, sortDir: this.sortDir });
    this.onAgentViewStateChanged();
  }

  private sortIndicator(field: AgentSortField): string {
    return this.sortField === field ? (this.sortDir === 'asc' ? '▲' : '▼') : '▲';
  }

  override willUpdate(changed: Map<string, unknown>): void {
    super.willUpdate(changed);
    if (agentsColumnPickerEnabled() && !this.visibleColumnsLoaded) {
      this.visibleColumnsLoaded = true;
      this.visibleColumns = loadVisibleAgentColumns();
    }
  }

  private onToggleColumn(id: AgentColumnId): void {
    this.visibleColumnsLoaded = true;
    this.visibleColumns = toggleAgentColumn(this.visibleColumns, id);
    saveVisibleAgentColumns(this.visibleColumns);
  }

  private resetVisibleColumns(): void {
    this.visibleColumnsLoaded = true;
    this.visibleColumns = defaultVisibleAgentColumns();
    saveVisibleAgentColumns(this.visibleColumns);
  }

  private renderColumnPicker(): TemplateResult {
    return renderColumnPicker({
      columns: AGENT_COLUMNS,
      visible: this.visibleColumns,
      onToggle: (id) => this.onToggleColumn(id),
      onReset: () => this.resetVisibleColumns(),
    });
  }

  override render() {
    return html`
      <div class="header">
        <h1>Agents</h1>
        <div class="header-actions">
          ${this.pageData?.user
            ? (() => {
                const activeScope = getActiveSingleKeyValue(
                  this.filterQueryText,
                  'is',
                  AGENTS_FILTER_SCHEMA
                );
                const onScopeClick = (scope: 'all' | 'mine' | 'shared'): void => {
                  this.setChipInQuery('is', scope === 'all' ? '' : scope);
                };
                return html`
                  <div class="scope-toggle">
                    <button
                      class=${activeScope === '' ? 'active' : ''}
                      title="All agents"
                      @click=${() => onScopeClick('all')}
                    >
                      All
                    </button>
                    <button
                      class=${activeScope === 'mine' ? 'active' : ''}
                      title="Agents I created"
                      @click=${() => onScopeClick('mine')}
                    >
                      <sl-icon name="person"></sl-icon>
                      Mine
                    </button>
                    <button
                      class=${activeScope === 'shared' ? 'active' : ''}
                      title="Agents in shared projects"
                      @click=${() => onScopeClick('shared')}
                    >
                      <sl-icon name="people"></sl-icon>
                      Shared
                    </button>
                  </div>
                `;
              })()
            : nothing}
          <scion-view-toggle
            .view=${this.viewMode}
            storageKey="scion-view-agents"
            @view-change=${this.onViewChange}
          ></scion-view-toggle>
          ${can(this.scopeCapabilities, 'stop_all') && this.hasRunningAgents()
            ? html`
                <sl-button
                  variant="danger"
                  size="small"
                  outline
                  ?loading=${this.stopAllLoading}
                  ?disabled=${this.stopAllLoading}
                  @click=${() => this.handleStopAll()}
                >
                  <sl-icon slot="prefix" name="stop-circle"></sl-icon>
                  Stop All
                </sl-button>
              `
            : nothing}
          ${can(this.scopeCapabilities, 'create')
            ? html`
                <a href="/agents/new" style="text-decoration: none;">
                  <sl-button variant="primary" size="small">
                    <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                    New Agent
                  </sl-button>
                </a>
              `
            : nothing}
        </div>
      </div>

      ${this.renderFilterBar()}
      ${this.loading ? this.renderLoading() : this.error ? this.renderError() : this.renderAgents()}

      <scion-quick-message-dialog
        agentId=${this.quickMessageAgentId}
        agentName=${this.quickMessageAgentName}
        ?open=${this.quickMessageOpen}
        @sl-request-close=${() => {
          this.quickMessageOpen = false;
        }}
      ></scion-quick-message-dialog>
    `;
  }

  private renderLoading() {
    return html`
      <div class="loading-state">
        <sl-spinner></sl-spinner>
        <p>Loading agents...</p>
      </div>
    `;
  }

  private renderError() {
    return html`
      <div class="error-state">
        <sl-icon name="exclamation-triangle"></sl-icon>
        <h2>Failed to Load Agents</h2>
        <p>There was a problem connecting to the API.</p>
        <div class="error-details">${this.error}</div>
        <sl-button variant="primary" @click=${(): Promise<void> => this.loadAgents('page-load')}>
          <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
          Retry
        </sl-button>
      </div>
    `;
  }

  private renderFilterBar() {
    const activePhase = getActiveSingleKeyValue(
      this.filterQueryText,
      'phase',
      AGENTS_FILTER_SCHEMA
    );
    const onPhaseClick = (phase: AgentPhase | ''): void => {
      this.setChipInQuery('phase', phase);
    };

    return html`
      <div class="filter-bar">
        <span class="label">Status:</span>
        <div class="scope-toggle">
          <button class=${activePhase === '' ? 'active' : ''} @click=${() => onPhaseClick('')}>
            All
          </button>
          <button
            class=${activePhase === 'running' ? 'active' : ''}
            @click=${() => onPhaseClick('running')}
          >
            Running
          </button>
          <button
            class=${activePhase === 'stopping' ? 'active' : ''}
            @click=${(): void => onPhaseClick('stopping')}
          >
            Stopping
          </button>
          <button
            class=${activePhase === 'stopped' ? 'active' : ''}
            @click=${() => onPhaseClick('stopped')}
          >
            Stopped
          </button>
          <button
            class=${activePhase === 'suspended' ? 'active' : ''}
            @click=${() => onPhaseClick('suspended')}
          >
            Suspended
          </button>
          <button
            class=${activePhase === 'error' ? 'active' : ''}
            @click=${() => onPhaseClick('error')}
          >
            Error
          </button>
        </div>
        <scion-filter-box
          view="agents"
          .value=${this.filterQueryText}
          .notice=${this.filterNotice}
          .valueSuggestions=${this.agentValueSuggestions}
          .resultCount=${this.getFilterResultCount()}
          placeholder="Filter agents… (try phase:running,error -label:tmp)"
          @filter-input=${this.handleFilterInput}
          @filter-commit=${this.handleFilterCommit}
        ></scion-filter-box>
        ${this.viewMode === 'grid'
          ? html`
              <sl-dropdown>
                <sl-button slot="trigger" size="small" outline>
                  <sl-icon
                    slot="prefix"
                    name=${this.sortDir === 'asc' ? 'sort-alpha-down' : 'sort-alpha-down-alt'}
                  ></sl-icon>
                  Sort: ${this.sortField}
                </sl-button>
                <sl-menu
                  @sl-select=${(e: CustomEvent<{ item: SlCheckboxMenuItem }>) => {
                    const value = e.detail.item.value as AgentSortField;
                    this.toggleSort(value);
                    syncSingleSelectMenuChecked(e.detail.item, this.sortField === value);
                  }}
                >
                  <sl-menu-item type="checkbox" value="name" ?checked=${this.sortField === 'name'}
                    >Name</sl-menu-item
                  >
                  <sl-menu-item
                    type="checkbox"
                    value="status"
                    ?checked=${this.sortField === 'status'}
                    >Status</sl-menu-item
                  >
                  <sl-menu-item
                    type="checkbox"
                    value="created"
                    ?checked=${this.sortField === 'created'}
                    >Created</sl-menu-item
                  >
                  <sl-menu-item
                    type="checkbox"
                    value="updated"
                    ?checked=${this.sortField === 'updated'}
                    >Updated</sl-menu-item
                  >
                </sl-menu>
              </sl-dropdown>
            `
          : nothing}
        ${this.viewMode === 'list' && agentsColumnPickerEnabled()
          ? this.renderColumnPicker()
          : nothing}
      </div>
    `;
  }

  /** Whether a filter query is currently active. */
  private get hasActiveFilter(): boolean {
    return this.filterQueryText.trim() !== '' || this.committedServerQ !== '';
  }

  private get hasCommittedFilter(): boolean {
    return (
      this.committedServerQ !== '' ||
      (this.committedFilterQuery !== null && !isEmptyGraphQuery(this.committedFilterQuery))
    );
  }

  private getFilterResultCount(): string {
    if (!this.hasCommittedFilter || this.loading || Boolean(this.error)) {
      return '';
    }
    return formatAgentWindowFilterCount({
      window: this.agentWindow,
      agentsLength: this.agents.length,
      agentsIsUnfiltered: this.totalTracker.agentsIsUnfiltered,
      phaseOnlyServerFilter: !hasNonPhaseServerPredicate(
        this.committedFilterQuery,
        AGENTS_FILTER_SCHEMA
      ),
      unfilteredTotal: this.totalTracker.unfilteredTotal,
      unfilteredTotalApproximate: this.totalTracker.unfilteredTotalApproximate,
      invalidated: this.totalTracker.invalidated,
    });
  }

  private renderNoMatchingAgents(): TemplateResult {
    return html`
      <div class="empty-state">
        <sl-icon name="funnel"></sl-icon>
        <h2>No Matching Agents</h2>
        <p>No agents match the current filter. Try changing or clearing the filter.</p>
      </div>
    `;
  }

  /** Bumped when store-resolved graph context ancestors are seeded or change via SSE. */
  @state()
  private graphContextVersion = 0;

  /** Ancestor IDs already requested via `?ids=` in this scope/session (avoids retry loops). */
  private attemptedGraphAncestorIds = new Set<string>();

  /** In-flight ancestor fetch controllers, aborted on disconnect or resync. */
  private graphAncestorAborts = new Set<AbortController>();

  /** Memoised graph filter result (matches ∪ ancestors + contextIds). */
  private graphFilterCache: {
    agents: Agent[];
    matched: Agent[];
    hasActiveFilter: boolean;
    contextVersion: number;
    result: GraphFilterResult;
  } | null = null;

  private getFilteredGraph(matched: Agent[], hasActiveFilter: boolean): GraphFilterResult {
    if (
      this.graphFilterCache &&
      this.graphFilterCache.agents === this.agents &&
      this.graphFilterCache.matched === matched &&
      this.graphFilterCache.hasActiveFilter === hasActiveFilter &&
      this.graphFilterCache.contextVersion === this.graphContextVersion
    ) {
      return this.graphFilterCache.result;
    }
    const result = expandGraphMatchesWithAncestors(this.agents, matched, hasActiveFilter, (id) =>
      stateManager.getAgent(id)
    );
    this.graphFilterCache = {
      agents: this.agents,
      matched,
      hasActiveFilter,
      contextVersion: this.graphContextVersion,
      result,
    };
    return result;
  }

  private hasGraphContextChange(detail: AgentsChangedDetail): boolean {
    if (this.viewMode !== 'graph' || !this.graphFilterCache) return false;
    const contextIds = this.graphFilterCache.result.contextIds;
    if (contextIds.size === 0 && this.attemptedGraphAncestorIds.size === 0) return false;
    for (const id of detail.upserted) {
      if (contextIds.has(id) || this.attemptedGraphAncestorIds.has(id)) return true;
    }
    for (const id of detail.deleted) {
      if (contextIds.has(id)) return true;
    }
    return false;
  }

  private cancelGraphAncestorsFetch(): void {
    for (const controller of this.graphAncestorAborts) {
      controller.abort();
    }
    this.graphAncestorAborts.clear();
  }

  private maybeFetchMissingGraphAncestors(): void {
    if (this.viewMode !== 'graph' || !this.hasActiveFilter || this.agentWindow.state === 'paged') {
      return;
    }
    const matched = this.agentWindow.display;
    if (matched.length === 0) return;

    const deleted = stateManager.getDeletedAgentIds();
    const skip =
      deleted.size > 0
        ? new Set<string>([...this.attemptedGraphAncestorIds, ...deleted])
        : this.attemptedGraphAncestorIds;
    const missing = collectMissingAncestorIds(
      this.agents,
      matched,
      (id) => stateManager.getAgent(id),
      skip
    );
    if (missing.length === 0) return;

    for (const id of missing) {
      this.attemptedGraphAncestorIds.add(id);
    }

    const controller = new AbortController();
    this.graphAncestorAborts.add(controller);
    void fetchMissingGraphAncestors('/api/v1/agents', missing, { signal: controller.signal })
      .then((seededCount) => {
        if (seededCount > 0 && this.isConnected && !controller.signal.aborted) {
          this.graphContextVersion++;
        }
      })
      .catch((err) => {
        if (controller.signal.aborted || this.isAbortError(err)) {
          for (const id of missing) {
            this.attemptedGraphAncestorIds.delete(id);
          }
        }
      })
      .finally(() => {
        this.graphAncestorAborts.delete(controller);
      });
  }

  /**
   * The agent views. The empty states read `T`: the member index total
   * while paged (the count-only snapshot above 2,000), otherwise
   * `this.agents.length`, as today.
   */
  private renderAgents() {
    const win = this.agentWindow;
    if (win.stats.total === 0 && win.display.length === 0) {
      // An incomplete or stale set still says so above the empty state.
      return html`${this.renderWindowBanner()}${this.hasActiveFilter
        ? this.renderNoMatchingAgents()
        : this.renderEmptyState()}`;
    }

    if (win.state === 'paged' && !win.isSortedEligible()) {
      // The drain this view state needs is in flight, or failed; the server
      // page is not shown in the wrong order meanwhile.
      return this.agentsLoading
        ? html`<div class="empty-state"><p>Loading agents…</p></div>`
        : html`<div class="empty-state">
            <p>Could not load every agent for this view.</p>
            <sl-button size="small" @click=${(): void => this.onAgentViewStateChanged()}
              >Retry</sl-button
            >
          </div>`;
    }

    const filtered = win.display;
    if (filtered.length === 0 && this.hasActiveFilter) {
      // A capped, failed or stale set still says so above the empty state:
      // agents beyond what was loaded may match the filter.
      return html`${this.renderWindowBanner()}${this.renderNoMatchingAgents()}`;
    }

    if (this.viewMode === 'graph') {
      const graphFiltered = this.getFilteredGraph(filtered, this.hasActiveFilter);
      return html`${this.renderWindowBanner()}<scion-agent-tree-view
          .agents=${graphFiltered.agents}
          .contextIds=${graphFiltered.contextIds}
          filterKey=${this.filterQuery ? canonical(this.filterQuery) : this.filterQueryText}
        ></scion-agent-tree-view>`;
    }
    const items = win.items;
    return html`
      ${this.renderWindowBanner()} ${this.renderCountOnlyCounts()}
      ${this.viewMode === 'grid' ? this.renderGrid(items) : this.renderTable(items)}
      ${this.renderAgentPager(items.length)}
    `;
  }

  /**
   * Count-only mode (more than 2,000 agents): the counts are the last
   * refresh's snapshot and are not adjusted live.
   */
  private renderCountOnlyCounts(): TemplateResult | typeof nothing {
    const win = this.agentWindow;
    if (win.state !== 'paged' || !win.memberIndex.countOnly) return nothing;
    const { total, running } = win.stats;
    const mark = win.memberIndex.approximate ? '+' : '';
    const counts = `${formatNumber(total)}${mark} agents · ${formatNumber(running)}${mark} running`;
    return html`<div class="agent-counts">${counts}, as of last refresh</div>`;
  }

  /** The window's capped, failed or stale banner, with a Refresh that is the chip trigger. */
  private renderWindowBanner(): TemplateResult | typeof nothing {
    const banner = this.agentWindow.banner;
    if (!banner) return nothing;
    return html`<div class="agent-window-banner">
      <span>${banner.text}</span>
      <sl-tag variant="primary" pill @click=${(): void => this.onChip()}>
        <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
        Refresh
      </sl-tag>
    </div>`;
  }

  /** The chip or banner Refresh, ignored while a load is in flight. */
  private onChip(): void {
    if (this.agentsLoading || this.agentWindow.loading) return;
    this.backgroundRefresh('chip');
  }

  /** The pager under the grid and list views. Its chip is the chip trigger. */
  private renderAgentPager(rowsOnPage: number): TemplateResult {
    const win = this.agentWindow;
    return html`<scion-agent-pager
      .storageKey=${PAGER_PAGE_SIZE_STORAGE_KEY}
      .pageIndex=${win.pageIndex}
      .rangeStart=${win.rangeStart}
      .rowsOnPage=${rowsOnPage}
      .total=${win.total}
      .approximate=${win.totalApproximate}
      .pageSize=${this.pagerPageSize}
      .hasNext=${win.hasNext}
      .hasPrev=${win.hasPrev}
      .loading=${win.loading || (win.state === 'paged' && this.agentsLoading)}
      .error=${win.error}
      .showChip=${win.updatesAvailable}
      .chipText=${win.memberIndex.countOnly && win.state === 'paged'
        ? 'counts may have changed · Refresh'
        : 'may have changed · Refresh'}
      @prev=${(): void => this.onPagerNav(() => win.prev())}
      @next=${(): void => this.onPagerNav(() => win.next())}
      @chip-click=${(): void => this.onPagerNav(() => this.loadAgentsForView('chip'))}
      @page-size-change=${(e: CustomEvent<{ pageSize: AgentPagerPageSize }>): void =>
        this.onPagerSizeChange(e.detail.pageSize)}
    ></scion-agent-pager>`;
  }

  /**
   * Prev, Next and chip clicks are refused while the window's own fetch
   * or, while paged, a page-level load is in flight, so a cursor minted
   * under an older view state is never replayed.
   */
  private onPagerNav(action: () => Promise<void>): void {
    const win = this.agentWindow;
    if (win.loading || (win.state === 'paged' && this.agentsLoading)) return;
    action().catch((err) => {
      console.warn('Failed to load agents:', err);
    });
  }

  private onPagerSizeChange(size: AgentPagerPageSize): void {
    this.pagerPageSize = size;
    this.agentWindow.setViewState({ pageSize: size });
    this.onAgentViewStateChanged();
  }

  private renderEmptyState() {
    return html`
      <div class="empty-state">
        <sl-icon name="cpu"></sl-icon>
        <h2>No Agents Found</h2>
        <p>
          Agents are AI-powered workers that can help you with coding
          tasks.${can(this.scopeCapabilities, 'create')
            ? ' Create your first agent to get started.'
            : ''}
        </p>
        ${can(this.scopeCapabilities, 'create')
          ? html`
              <a href="/agents/new" style="text-decoration: none;">
                <sl-button variant="primary">
                  <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                  Create Agent
                </sl-button>
              </a>
            `
          : nothing}
      </div>
    `;
  }

  private renderGrid(items: Agent[]): TemplateResult {
    // Read once per list render, not per row (web.agent_badges, ptone/scion#5503).
    const badgesOn = isFeatureEnabled(AGENT_BADGES_FLAG);
    return html`
      <div class="resource-grid">
        ${repeat(
          items,
          (agent) => agent.id,
          (agent) => this.renderAgentCard(agent, badgesOn)
        )}
      </div>
    `;
  }

  private renderActionButtons(agent: Agent) {
    const isLoading = this.actionLoading[agent.id] || false;
    // While the hub is deleting, hide every lifecycle action and Delete.
    const deleting = this.deletionLease.isDeleting(agent);
    const lifecycleOk = canLifecycle(agent._capabilities) && !deleting;

    return html`
      ${agent.messageMode === 'none'
        ? nothing
        : agent._messageability?.canMessage === false
          ? html`
              <sl-tooltip content="${getDenialMessage(agent._messageability.reason, agent.name)}">
                <span style="display: inline-flex">
                  <sl-button
                    class="action-btn-primary"
                    variant="default"
                    size="small"
                    outline
                    disabled
                    aria-label="Message"
                  >
                    <sl-icon slot="prefix" name="chat-dots"></sl-icon>
                  </sl-button>
                </span>
              </sl-tooltip>
            `
          : canMessageAgent(agent._capabilities)
            ? html`
                <sl-tooltip content="Message">
                  <span style="display: inline-flex">
                    <sl-button
                      class="action-btn-primary"
                      variant="default"
                      size="small"
                      outline
                      @click=${() => {
                        this.quickMessageAgentId = agent.id;
                        this.quickMessageAgentName = agent.name;
                        this.quickMessageOpen = true;
                      }}
                      aria-label="Message"
                    >
                      <sl-icon slot="prefix" name="chat-dots"></sl-icon>
                    </sl-button>
                  </span>
                </sl-tooltip>
              `
            : nothing}
      ${can(agent._capabilities, 'attach')
        ? html`
            <sl-tooltip content="Terminal">
              <span style="display: inline-flex">
                <sl-button
                  class="action-btn-primary"
                  variant="primary"
                  size="small"
                  href=${terminalHref(agent.id)}
                  ?disabled=${!isTerminalAvailable(agent)}
                  aria-label="Terminal"
                >
                  <sl-icon slot="prefix" name="terminal"></sl-icon>
                </sl-button>
              </span>
            </sl-tooltip>
          `
        : nothing}
      ${isAgentRunning(agent)
        ? lifecycleOk
          ? html`
              ${showSuspendAction(agent)
                ? html`
                    <sl-tooltip
                      content=${isNeverSuspendActive(agent) ? 'Force suspend' : 'Suspend'}
                    >
                      <sl-button
                        class="action-btn-warning"
                        variant="warning"
                        size="small"
                        outline
                        ?loading=${isLoading}
                        ?disabled=${isLoading}
                        @click=${() => this.handleAgentAction(agent.id, 'suspend')}
                        aria-label=${isNeverSuspendActive(agent) ? 'Force suspend' : 'Suspend'}
                      >
                        <sl-icon slot="prefix" name="pause-circle"></sl-icon>
                      </sl-button>
                    </sl-tooltip>
                  `
                : nothing}
              <sl-tooltip content="Stop">
                <sl-button
                  class="action-btn-danger"
                  variant="danger"
                  size="small"
                  outline
                  ?loading=${isLoading}
                  ?disabled=${isLoading}
                  @click=${() => this.handleAgentAction(agent.id, 'stop')}
                  aria-label="Stop"
                >
                  <sl-icon slot="prefix" name="stop-circle"></sl-icon>
                </sl-button>
              </sl-tooltip>
            `
          : nothing
        : agent.phase === 'suspended'
          ? lifecycleOk
            ? html`
                <sl-tooltip content="Resume">
                  <sl-button
                    class="action-btn-success"
                    variant="success"
                    size="small"
                    outline
                    ?loading=${isLoading}
                    ?disabled=${isLoading}
                    @click=${() => this.handleAgentAction(agent.id, 'resume')}
                    aria-label="Resume"
                  >
                    <sl-icon slot="prefix" name="play-circle"></sl-icon>
                  </sl-button>
                </sl-tooltip>
              `
            : nothing
          : lifecycleOk
            ? html`
                ${agent.phase === 'error'
                  ? html`
                      <sl-tooltip content="Resume (best effort)">
                        <sl-button
                          size="small"
                          outline
                          ?loading=${isLoading}
                          ?disabled=${isLoading}
                          @click=${() => this.handleAgentAction(agent.id, 'force-resume')}
                          aria-label="Resume (best effort)"
                        >
                          <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
                        </sl-button>
                      </sl-tooltip>
                    `
                  : nothing}
                <sl-tooltip content="Start">
                  <sl-button
                    class="action-btn-success"
                    variant="success"
                    size="small"
                    outline
                    ?loading=${isLoading}
                    ?disabled=${isLoading}
                    @click=${() => this.handleAgentAction(agent.id, 'start')}
                    aria-label="Start"
                  >
                    <sl-icon slot="prefix" name="play-circle"></sl-icon>
                  </sl-button>
                </sl-tooltip>
              `
            : nothing}
      ${can(agent._capabilities, 'delete') && !deleting
        ? html`
            <sl-tooltip content="Delete">
              <sl-button
                class="action-btn-danger"
                variant="default"
                size="small"
                outline
                ?loading=${isLoading}
                ?disabled=${isLoading}
                @click=${(e: MouseEvent) => this.handleAgentAction(agent.id, 'delete', e)}
                aria-label="Delete"
              >
                <sl-icon slot="prefix" name="trash"></sl-icon>
              </sl-button>
            </sl-tooltip>
          `
        : nothing}
    `;
  }

  /**
   * The badge shows only a live delete; a failed one (abandoned included)
   * shows the failure banner instead (ptone/scion#2483 phase 2).
   */
  private deletingView(agent: Agent): DeletionInfo | null {
    const view = this.deletionLease.view(agent);
    return view?.state === 'deleting' ? view : null;
  }

  /**
   * Failure banner with Retry and Force. Cards get the full form; table
   * rows the compact one, which fits the status cell.
   */
  private renderDeletionBanner(agent: Agent, compact: boolean): TemplateResult | typeof nothing {
    const view = this.deletionLease.view(agent);
    if (view?.state !== 'failed') return nothing;
    return html`<scion-deletion-banner
      class="deletion-banner"
      .deletion=${view}
      agent-name=${agent.name}
      ?can-delete=${can(agent._capabilities, 'delete')}
      ?busy=${this.actionLoading[agent.id] || false}
      ?compact=${compact}
      @deletion-retry=${(): void => void this.deleteAgent(agent.id, { confirm: false })}
      @deletion-force=${(): void => void this.deleteAgent(agent.id, { force: true })}
    ></scion-deletion-banner>`;
  }

  private renderAgentCard(agent: Agent, badgesOn: boolean) {
    return html`
      <div class="agent-card">
        <div class="agent-header">
          <div>
            <h3 class="resource-name">
              ${badgesOn ? agentBadges(agent) : html`<sl-icon name="cpu"></sl-icon>`}
              <a href="/agents/${agent.id}" style="color: inherit; text-decoration: none;">
                ${agent.name}
              </a>
            </h3>
            <div class="agent-meta">
              ${agent.project
                ? html`<div>
                    <sl-icon name="folder"></sl-icon>
                    <a
                      href="/projects/${agent.projectId}"
                      @click=${(e: MouseEvent) => e.stopPropagation()}
                      >${agent.project}</a
                    >
                  </div>`
                : ''}
              <div><sl-icon name="code-square"></sl-icon> ${agent.template}</div>
              ${agent.runtimeBrokerId
                ? html`<div>
                    <a href="/brokers/${agent.runtimeBrokerId}" class="broker-link">
                      <sl-icon name="hdd-rack"></sl-icon>
                      ${agent.runtimeBrokerName || agent.runtimeBrokerId}
                    </a>
                  </div>`
                : ''}
              ${agent.lastReincarnatedAt && !agent.lastReincarnatedAt.startsWith('0001')
                ? html`<div data-testid="agent-card-reincarnated">
                    <sl-icon name="arrow-repeat"></sl-icon>
                    Reincarnated ${this.formatRelativeTime(agent.lastReincarnatedAt)}
                  </div>`
                : nothing}
            </div>
          </div>
          ${agentStatusBadge(agent, { size: 'small' })}
          ${neverSuspendBadge(agent, { compact: true })}
          <scion-deletion-badge
            .deletion=${this.deletingView(agent)}
            size="small"
          ></scion-deletion-badge>
          <scion-message-mode-badge
            mode=${agent.messageMode || 'project'}
            size="small"
            ?showLabel=${false}
          ></scion-message-mode-badge>
          ${agent._messageability
            ? html`
                <scion-messageability-indicator
                  .messageability=${agent._messageability}
                  size="small"
                ></scion-messageability-indicator>
              `
            : nothing}
        </div>

        ${this.renderDeletionBanner(agent, false)}
        ${agent.taskSummary ? html` <div class="agent-task">${agent.taskSummary}</div> ` : ''}
        ${agent.labels && Object.keys(agent.labels).length > 0
          ? html`<div class="agent-labels" style="margin-top: 0.5em;">
              ${Object.entries(agent.labels).map(
                ([k, v]) =>
                  html`<sl-tag size="small" variant="neutral" style="margin: 0.15em;"
                    >${k}: ${v}</sl-tag
                  >`
              )}
            </div>`
          : ''}

        <div class="agent-actions">${this.renderActionButtons(agent)}</div>
      </div>
    `;
  }

  private renderTable(items: Agent[]): TemplateResult {
    // Read once per list render, not per row (web.agent_badges, ptone/scion#5503).
    const badgesOn = isFeatureEnabled(AGENT_BADGES_FLAG);
    const neverSuspendOn = neverSuspendEnabled();
    const columnPickerOn = agentsColumnPickerEnabled();
    const activeColumns = columnPickerOn
      ? AGENT_COLUMNS.filter((col) => this.visibleColumns.has(col.id))
      : AGENT_COLUMNS;
    return html`
      <div class="resource-table-container">
        <table>
          <thead>
            <tr>
              ${activeColumns.map((col) => this.renderTableHeaderCell(col))}
            </tr>
          </thead>
          <tbody>
            ${repeat(
              items,
              (agent) => agent.id,
              (agent) => this.renderAgentRow(agent, badgesOn, neverSuspendOn, activeColumns)
            )}
          </tbody>
        </table>
      </div>
    `;
  }

  private renderTableHeaderCell(col: AgentColumnDef): TemplateResult {
    switch (col.id) {
      case 'name':
        return html`
          <th
            class="sortable ${this.sortField === 'name' ? 'sorted' : ''}"
            @click=${() => this.toggleSort('name')}
          >
            Name <span class="sort-indicator">${this.sortIndicator('name')}</span>
          </th>
        `;
      case 'project':
        return html`<th>Project</th>`;
      case 'template':
        return html`<th class="hide-mobile">Template</th>`;
      case 'status':
        return html`
          <th
            class="status-col sortable ${this.sortField === 'status' ? 'sorted' : ''}"
            @click=${() => this.toggleSort('status')}
          >
            Status <span class="sort-indicator">${this.sortIndicator('status')}</span>
          </th>
        `;
      case 'traits':
        return html`<th class="hide-mobile" data-testid="traits-col-header">Traits</th>`;
      case 'updated':
        return html`
          <th
            class="hide-mobile sortable ${this.sortField === 'updated' ? 'sorted' : ''}"
            @click=${() => this.toggleSort('updated')}
          >
            Updated <span class="sort-indicator">${this.sortIndicator('updated')}</span>
          </th>
        `;
      case 'task':
        return html`<th class="hide-mobile">Task</th>`;
      case 'actions':
        return html`<th style="text-align: right">Actions</th>`;
    }
  }

  /**
   * Traits holds only per-agent settings that change lifecycle or messaging
   * behaviour (plus the reachability exception).
   */
  private renderTraitsCell(agent: Agent, neverSuspendOn: boolean): TemplateResult | typeof nothing {
    const mode = agent.messageMode;
    const hasNonDefaultMode = Boolean(mode && mode !== 'project');
    const hasNeverSuspend = neverSuspendOn && isNeverSuspendActive(agent);
    const msg = agent._messageability;
    const hasReachabilityException = Boolean(msg && !(msg.canMessage && msg.canReachViewer));

    if (!hasNonDefaultMode && !hasNeverSuspend && !hasReachabilityException) {
      return nothing;
    }

    const modeDisplay = hasNonDefaultMode ? getMessageModeDisplay(mode) : null;
    const modeTooltip = modeDisplay
      ? `Messaging: ${modeDisplay.label} — ${modeDisplay.description}`
      : '';
    const lifecycleTooltip =
      'Lifecycle: Never suspend — skipped by automatic idle/stalled and bulk suspends';

    const reachabilityEl = hasReachabilityException
      ? html`
          <scion-messageability-indicator
            .messageability=${msg}
            agentName=${agent.name}
            size="small"
          ></scion-messageability-indicator>
        `
      : nothing;

    return html`
      <span class="traits-pills">
        ${modeDisplay
          ? html`<span class="trait-msg-group">
              <span
                class="trait-pill trait-pill--messaging"
                data-testid="trait-message-mode"
                title=${modeTooltip}
                aria-label=${modeTooltip}
              >
                <sl-icon name="chat-dots" aria-hidden="true"></sl-icon>
                ${modeDisplay.label}
              </span>
              ${reachabilityEl}
            </span>`
          : reachabilityEl}
        ${hasNeverSuspend
          ? html`<span
              class="trait-pill trait-pill--lifecycle"
              data-testid="never-suspend-badge"
              title=${lifecycleTooltip}
              aria-label=${lifecycleTooltip}
            >
              <sl-icon name="power" aria-hidden="true"></sl-icon>
              Never suspend
            </span>`
          : nothing}
      </span>
    `;
  }

  private renderAgentRow(
    agent: Agent,
    badgesOn: boolean,
    neverSuspendOn: boolean,
    activeColumns: readonly AgentColumnDef[]
  ): TemplateResult {
    const statusVisible = activeColumns.some((col) => col.id === 'status');
    return html`
      <tr>
        ${activeColumns.map((col) =>
          this.renderAgentRowCell(col, agent, badgesOn, neverSuspendOn, statusVisible)
        )}
      </tr>
    `;
  }

  private renderAgentRowCell(
    col: AgentColumnDef,
    agent: Agent,
    badgesOn: boolean,
    neverSuspendOn: boolean,
    statusVisible: boolean
  ): TemplateResult {
    switch (col.id) {
      case 'name':
        return html`
          <td>
            <span class="name-cell">
              ${badgesOn ? agentBadges(agent) : html`<sl-icon name="cpu"></sl-icon>`}
              <a href="/agents/${agent.id}">${agent.name}</a>
            </span>
            ${statusVisible ? nothing : this.renderDeletionBanner(agent, true)}
          </td>
        `;
      case 'project':
        return html`
          <td>
            ${agent.project
              ? html`<a href="/projects/${agent.projectId}" class="project-link"
                  >${agent.project}</a
                >`
              : '\u2014'}
          </td>
        `;
      case 'template':
        return html`<td class="hide-mobile">${agent.template}</td>`;
      case 'status':
        return html`
          <td>
            ${agentStatusBadge(agent, { size: 'small' })}
            <scion-deletion-badge
              .deletion=${this.deletingView(agent)}
              size="small"
            ></scion-deletion-badge>
            ${this.renderDeletionBanner(agent, true)}
          </td>
        `;
      case 'traits':
        return html`
          <td class="hide-mobile" data-testid="traits-cell">
            ${this.renderTraitsCell(agent, neverSuspendOn)}
          </td>
        `;
      case 'updated':
        return html`
          <td class="hide-mobile">
            ${(agent.lastActivityEvent && !agent.lastActivityEvent.startsWith('0001')) ||
            agent.updated
              ? this.formatRelativeTime(
                  (agent.lastActivityEvent && !agent.lastActivityEvent.startsWith('0001')
                    ? agent.lastActivityEvent
                    : agent.updated)!
                )
              : '\u2014'}
            ${agent.lastReincarnatedAt && !agent.lastReincarnatedAt.startsWith('0001')
              ? html`<div class="reincarnated-meta" data-testid="agent-row-reincarnated">
                  Reincarnated ${this.formatRelativeTime(agent.lastReincarnatedAt)}
                </div>`
              : nothing}
          </td>
        `;
      case 'task':
        return html`
          <td class="hide-mobile">
            <span class="task-cell">${agent.taskSummary || '\u2014'}</span>
          </td>
        `;
      case 'actions':
        return html`
          <td class="actions-cell">
            <span class="table-actions"> ${this.renderActionButtons(agent)} </span>
          </td>
        `;
    }
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-agents': ScionPageAgents;
  }
}
