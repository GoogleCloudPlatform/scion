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
 * Reusable inline agent tree/graph view component.
 *
 * Renders a list of agents as a parent/child lineage forest. The caller is
 * responsible for fetching and filtering agents; this component only handles
 * rendering, pan/zoom, hover-highlighting, and collapse/expand. Designed to
 * slot into the same content area as the grid/list views on the agents page
 * and project-detail page.
 *
 * Supports two flow directions via the `orientation` property/toolbar toggle:
 * 'vertical' (default, roots on top) and 'horizontal' (roots on the left,
 * depth increases to the right). Changing it dispatches an
 * `orientation-change` CustomEvent so host pages can persist the choice.
 *
 * Keyboard shortcuts (ignored while typing in inputs/dialogs/dropdowns or
 * when a modifier key is held): `t` transposes the orientation, `f` fits the graph
 * to the viewport, `+`/`=` zooms in, `-` zooms out.
 */

import { LitElement, html, css, svg, nothing } from 'lit';
import { repeat } from 'lit/directives/repeat.js';
import { customElement, property, state, query } from 'lit/decorators.js';
import type { Agent } from '../../shared/types.js';
import {
  getAgentDisplayStatus,
  can,
  canMessageAgent,
  isTerminalAvailable,
} from '../../shared/types.js';
import {
  agentStatusBadge,
  getStateDisplay,
  type StatusVariant,
} from '../../shared/agent-state-display.js';
import {
  accumulateWheelZoom,
  flushWheelZoom,
  type PendingWheelZoom,
} from '../../shared/graph-zoom.js';
import {
  buildLineageForest,
  computeStableLayout,
  descendantCounts,
  parentIdOf,
  rootUserOf,
  topologySignature,
  userKey,
  NODE_W,
  NODE_H,
  type ForestLayout,
  type Orientation,
  type PositionedNode,
  type PositionedEdge,
  type PositionedUser,
} from '../../shared/lineage.js';
import './status-badge.js';
import { DeletionLeaseController } from './deletion-badge.js';
import { getMessageModeDisplay, getDenialMessage } from '../../shared/message-mode.js';
import type { MessageMode } from '../../shared/types.js';
import './quick-message-dialog.js';
import './avatars/agent-avatar.js';
import { resolveAgentAvatarState, resolveRenderableAvatar } from './avatars/resolve.js';
import { agentBadges } from './agent-badges.js';
import {
  agentHarnessBadgeEnabled,
  agentModelBadgeEnabled,
  BRANDING_UPDATED_EVENT,
} from '../../client/branding.js';
import { terminalHref } from '../../client/open-terminal.js';
import {
  READINESS_MARKS,
  markReady,
  readinessLoadEpoch,
  readinessMarkPending,
} from '../../client/readiness-marks.js';

/**
 * Report whether a same-project parent/child edge is messageable under the
 * Hub's same-project mode matrix. Because parent and child are always direct
 * neighbours in the same creation tree:
 * - none or owner on either side -> false
 * - project/hub ↔ project/hub -> true
 * - direct ↔ direct -> true
 * - tree ↔ {tree, direct, project, hub} -> true
 */
export function modesCompatibleForParentChild(
  parentMode: MessageMode | undefined,
  childMode: MessageMode | undefined
): boolean {
  const pm: MessageMode = parentMode || 'project';
  const cm: MessageMode = childMode || 'project';
  if (pm === 'none' || cm === 'none' || pm === 'owner' || cm === 'owner') {
    return false;
  }
  if ((pm === 'project' || pm === 'hub') && (cm === 'project' || cm === 'hub')) {
    return true;
  }
  if (pm === 'direct' && cm === 'direct') {
    return true;
  }
  if (pm === 'tree' || cm === 'tree') {
    const other = cm === 'tree' ? pm : cm;
    return other === 'tree' || other === 'direct' || other === 'project' || other === 'hub';
  }
  return false;
}

/**
 * Determine edge visual style based on parent/child message mode compatibility.
 */
function getEdgeStyle(
  parentMode: MessageMode | undefined,
  childMode: MessageMode | undefined
): { stroke: string; dashArray: string; markerClass: string } {
  const pm: MessageMode = parentMode || 'project';
  const cm: MessageMode = childMode || 'project';

  // Either endpoint sealed
  if (pm === 'none' || cm === 'none') {
    return { stroke: 'var(--sl-color-danger-400)', dashArray: '3,3', markerClass: 'sealed' };
  }
  if (!modesCompatibleForParentChild(pm, cm)) {
    // Mode mismatch (non-messageable)
    return { stroke: 'var(--sl-color-neutral-400)', dashArray: '5,5', markerClass: '' };
  }
  // Direct↔direct or tree↔{tree, direct, project, hub} (messageable scoped edge)
  if (pm === 'direct' || cm === 'direct' || pm === 'tree' || cm === 'tree') {
    return { stroke: 'var(--sl-color-primary-600)', dashArray: '', markerClass: 'lit' };
  }
  // Hub/project compatibility: hub joins the project communication cell.
  if (pm === 'hub' || cm === 'hub') {
    return { stroke: 'var(--sl-color-success-600)', dashArray: '', markerClass: 'lit' };
  }
  return { stroke: 'var(--sl-color-neutral-400)', dashArray: '', markerClass: '' };
}

const VARIANT_COLOR: Record<StatusVariant, string> = {
  success: 'var(--sl-color-success-600)',
  warning: 'var(--sl-color-warning-600)',
  danger: 'var(--sl-color-danger-600)',
  primary: 'var(--sl-color-primary-600)',
  neutral: 'var(--sl-color-neutral-400)',
};

const MIN_SCALE = 0.25;
const MAX_SCALE = 2.5;
/** How long {@link ScionAgentTreeView.revealAgent} highlights the node it brought into view. */
const HIGHLIGHT_MS = 2000;
/** Rendered size, in CSS px, a jump to an agent zooms the agent's name to. */
const JUMP_NAME_PX = 16;
/**
 * How long {@link ScionAgentTreeView.revealAgent} waits for the canvas to
 * have a size before it gives up, so a much later render cannot move the
 * viewport.
 */
const PENDING_REVEAL_MS = 1000;

/**
 * The zoom at which a name label whose font size is `fontSize` (a computed
 * CSS value such as `"15.2px"`) renders at about {@link JUMP_NAME_PX},
 * within the zoom limits. Returns `fallback` for a size that is not a
 * positive px value.
 */
export function jumpScale(fontSize: string, fallback: number): number {
  const px = fontSize.trim().endsWith('px') ? parseFloat(fontSize) : NaN;
  if (!Number.isFinite(px) || px <= 0) return fallback;
  return Math.min(MAX_SCALE, Math.max(MIN_SCALE, JUMP_NAME_PX / px));
}

/**
 * Whether `sel` holds a non-empty range selection. Uses `type`, not
 * `isCollapsed`: for a selection inside a shadow root, Chromium retargets
 * `window.getSelection()` to the host and reports `isCollapsed === true`
 * even though `type === 'Range'` and the text is non-empty, so
 * `isCollapsed` cannot detect a selection of the graph's own text.
 */
function hasRangeSelection(sel: Selection | null): boolean {
  return !!sel && sel.type === 'Range';
}

/**
 * Inline agent lineage graph component. Accepts an `agents` property (the
 * already-filtered list from the parent page) and renders it as an
 * interactive pan/zoom forest. All rendering state (hover, collapse,
 * pan/zoom, showUsers) is internal.
 */
@customElement('scion-agent-tree-view')
export class ScionAgentTreeView extends LitElement {
  /**
   * The agent list to render — filtering is the parent's responsibility.
   * When this changes the layout is recalculated but pan/zoom state is
   * preserved (so SSE updates don't reset your viewport).
   *
   * Treat as immutable: assign a new array to update it. The id→agent memo
   * (`getAgentById`) and the layout cache (#2388) key off this array's
   * *identity*, not its contents — mutating elements in place and calling
   * `requestUpdate()` would render stale objects instead of picking up the
   * change. Every current host (agents.ts, project-detail.ts, agent-graph.ts)
   * already assigns a fresh array on every update.
   */
  @property({ attribute: false })
  agents: Agent[] = [];

  /**
   * Optional agent ID to center on when the view first renders with agents.
   * Used by the standalone /agents/graph page for deep linking.
   */
  @property({ type: String })
  focusId = '';

  /**
   * Flow direction of the lineage forest. Host pages may set it (e.g. from a
   * URL param); the toolbar toggle and the `t` shortcut update it in place
   * and dispatch `orientation-change` so hosts can stay in sync.
   */
  @property({ type: String })
  orientation: Orientation = 'vertical';

  /**
   * Identifies which subset of the host's underlying agent data `agents`
   * currently represents (e.g. a project or phase filter value). Leave at
   * the default `''` if the host does no client-side filtering. Changing it
   * tells `computeStableLayout` that a shrink/growth of `agents` is the user
   * picking a different view of the same data, not a delete — so it gets a
   * fresh, re-fit, compacted layout instead of the stable-but-not-recompacted
   * delete path.
   */
  @property({ type: String })
  filterKey = '';

  /**
   * Mark nodes whose parent agent is not in `agents` with an "ancestor not
   * loaded" tab. Hosts set it only while `agents` is known to be an
   * incomplete set (the standalone graph's capped or failed load); on a
   * complete set a missing parent was deleted or is filtered out, so it is
   * left unmarked.
   */
  @property({ attribute: false })
  markMissingAncestors = false;

  /**
   * Agent IDs shown only as lineage context (ancestors of matching agents that
   * do not themselves match the active filter). Rendered dimmed with an
   * accessible description while remaining focusable and clickable.
   */
  @property({ attribute: false })
  contextIds?: ReadonlySet<string>;

  /**
   * When true and `agents` is empty, renders a filtered empty state with a
   * "Clear filter" button that dispatches a `clear-filter` event.
   */
  @property({ type: Boolean })
  filteredEmpty = false;

  @state() private showUsers = false;
  @state() private hoverId: string | null = null;
  @state() private collapsedIds: ReadonlySet<string> = new Set();
  @state() private scale = 1;
  @state() private panX = 0;
  @state() private panY = 0;
  @state() private quickMessageAgentId = '';
  @state() private quickMessageAgentName = '';
  @state() private quickMessageOpen = false;
  /** Node briefly highlighted by {@link revealAgent}. */
  @state() private highlightId: string | null = null;

  @query('.canvas') private canvasEl?: HTMLDivElement;

  /**
   * Re-renders when a node's delete lease lapses (it flips to interrupted)
   * or a failed view expires (ptone/scion#2483 phase 2), like the pages.
   */
  private readonly deletionLease = new DeletionLeaseController(this, () => this.agents);

  private boundOnWheel = (e: WheelEvent) => this.onWheel(e);
  private boundOnKeyDown = (e: KeyboardEvent) => this.onKeyDown(e);
  private boundOnSelectStart = (e: Event): void => this.onSelectStart(e);
  /** Whether a range selection (see hasRangeSelection) already existed when the current pan began. */
  private hadSelectionAtPanStart = false;
  /** Canvas-content size of the last computed layout (for keyboard "fit"). */
  private contentW = 0;
  private contentH = 0;
  private dragging = false;
  private dragStartX = 0;
  private dragStartY = 0;
  private dragPanX = 0;
  private dragPanY = 0;
  /** True once the initial fit-to-view / center-on-focus has fired. */
  private didAutoFit = false;
  /** Coalesced wheel-zoom accumulator flushed once per animation frame. */
  private pendingWheelZoom: PendingWheelZoom | null = null;
  private wheelZoomFrame = 0;
  /** Node {@link revealAgent} still has to center on, once it is laid out. */
  private pendingRevealId: string | null = null;
  private pendingRevealFrame = 0;
  private pendingRevealTimer: ReturnType<typeof setTimeout> | undefined;
  private highlightTimer: ReturnType<typeof setTimeout> | undefined;

  /**
   * Cached forest layout, reused whenever the topology signature (section
   * #2388) matches: status-only agent updates, pan, zoom and hover never
   * rebuild the forest or recompute node/edge geometry. Node status and
   * actions still come from the live `agents` array via `agentById` on every
   * render — only positions and edge endpoints are cached. The other fields
   * besides `layout` are the exact inputs it was computed from, which
   * `computeStableLayout` (see its doc comment) needs on the next cache miss.
   */
  private layoutCache: {
    signature: string;
    agents: Agent[];
    collapsedIds: ReadonlySet<string>;
    showUsers: boolean;
    orientation: Orientation;
    filterKey: string;
    hiddenCounts: Map<string, number>;
    layout: ForestLayout;
  } | null = null;

  /** Memoized id → agent lookup, rebuilt only when the `agents` array identity changes. */
  private agentByIdCache: { agents: Agent[]; map: Map<string, Agent> } | null = null;

  /** Replaces per-edge/per-node linear `agents.find`/`.some` scans with an O(1) lookup. */
  private getAgentById(agents: Agent[]): Map<string, Agent> {
    if (!this.agentByIdCache || this.agentByIdCache.agents !== agents) {
      this.agentByIdCache = { agents, map: new Map(agents.map((a) => [a.id, a])) };
    }
    return this.agentByIdCache.map;
  }

  /**
   * Memoizes topologySignature's own inputs by identity, so a render that
   * changes none of them (pan/zoom/hover, or a status-only agent swap) skips
   * even the cheap sort-and-stringify work, not just the layout it gates.
   * Safe because every input is always replaced wholesale rather than
   * mutated: `agents` per the property doc above, `collapsedIds` in
   * `toggleCollapse` (always a new Set).
   */
  private signatureCache: {
    agents: Agent[];
    collapsedIds: ReadonlySet<string>;
    showUsers: boolean;
    orientation: Orientation;
    signature: string;
  } | null = null;

  private getSignature(
    agents: Agent[],
    collapsedIds: ReadonlySet<string>,
    showUsers: boolean,
    orientation: Orientation
  ): string {
    const cache = this.signatureCache;
    if (
      cache &&
      cache.agents === agents &&
      cache.collapsedIds === collapsedIds &&
      cache.showUsers === showUsers &&
      cache.orientation === orientation
    ) {
      return cache.signature;
    }
    const signature = topologySignature(agents, collapsedIds, showUsers, orientation);
    this.signatureCache = { agents, collapsedIds, showUsers, orientation, signature };
    return signature;
  }

  /**
   * The set of distinct project IDs represented in an agent list — the
   * "scope" the auto-fit heuristic keys on, rather than a single agent.
   */
  private static projectIdSet(agents: Agent[]): Set<string> {
    return new Set(agents.map((a) => a.projectId));
  }

  /**
   * True when a project newly enters the represented scope — worth re-fitting
   * for, since the forest just grew into territory the current viewport may
   * not cover. A project *leaving* the scope (e.g. its last agent was
   * deleted) is deliberately not treated as a scope change: re-fitting then
   * would reset pan/zoom for a graph that only shrank, which is a jarring
   * resize when deleting the last agent of a project in a cross-project
   * graph. Reordering alone never counts either way.
   */
  private static scopeExpanded(oldAgents: Agent[], newAgents: Agent[]): boolean {
    const oldSet = ScionAgentTreeView.projectIdSet(oldAgents);
    const newSet = ScionAgentTreeView.projectIdSet(newAgents);
    for (const id of newSet) {
      if (!oldSet.has(id)) return true;
    }
    return false;
  }

  static override styles = css`
    :host {
      display: block;
      --scion-graph-context-opacity: 0.45;
    }

    .toolbar {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      margin-bottom: 0.5rem;
      flex-wrap: wrap;
    }

    /* Segmented vertical/horizontal control, same visual language as
       <scion-view-toggle>. */
    .orientation-toggle {
      display: inline-flex;
      border: 1px solid var(--sl-color-neutral-300);
      border-radius: var(--sl-border-radius-medium, 6px);
      overflow: hidden;
    }

    .orientation-toggle button {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      width: 2rem;
      height: 2rem;
      border: none;
      padding: 0;
      background: var(--sl-color-neutral-0);
      color: var(--sl-color-neutral-600);
      cursor: pointer;
      transition: all 150ms ease;
    }

    .orientation-toggle button:not(:last-child) {
      border-right: 1px solid var(--sl-color-neutral-300);
    }

    .orientation-toggle button:hover:not(.active) {
      background: var(--sl-color-neutral-100);
    }

    .orientation-toggle button.active {
      background: var(--sl-color-primary-600);
      color: var(--sl-color-neutral-0);
    }

    .orientation-toggle sl-icon {
      font-size: 0.875rem;
    }

    /* Bootstrap Icons has no left→right tree glyph; rotate the top-down one
       so the root lands on the left. */
    .orientation-toggle sl-icon.rotated {
      transform: rotate(-90deg);
    }

    .canvas {
      position: relative;
      overflow: hidden;
      border: 1px solid var(--sl-color-neutral-200);
      border-radius: var(--sl-border-radius-medium, 6px);
      background-color: var(--sl-color-neutral-0);
      background-image: radial-gradient(var(--sl-color-neutral-200) 1px, transparent 1px);
      background-size: 22px 22px;
      height: 70vh;
      min-height: 340px;
      cursor: grab;
      touch-action: none;
    }

    .canvas.dragging {
      -webkit-user-select: none;
      user-select: none;
      cursor: grabbing;
    }

    .stage {
      position: absolute;
      top: 0;
      left: 0;
      transform-origin: 0 0;
    }

    .stage svg {
      position: absolute;
      top: 0;
      left: 0;
      overflow: visible;
      pointer-events: none;
    }

    .edge {
      stroke: var(--sl-color-neutral-400);
      stroke-width: 1.6;
      fill: none;
      transition:
        opacity 0.2s ease,
        stroke 0.2s ease;
      marker-end: url(#arrow-neutral);
    }

    .edge.context {
      opacity: var(--scion-graph-context-opacity, 0.45);
    }

    .edge.dim {
      opacity: 0.15;
    }

    .edge.lit {
      stroke: var(--sl-color-primary-600);
      stroke-width: 2.2;
      marker-end: url(#arrow-lit);
    }

    /*
     * Agent node wrapper — provides absolute positioning in the stage and a
     * stacking context for the collapse chip (which is a sibling of the <a>,
     * not a child, to satisfy the HTML spec: interactive content must not be
     * nested). Hover on the wrapper raises the whole card above its neighbours.
     */
    .node-wrapper {
      position: absolute;
    }

    .node-wrapper:hover {
      z-index: 2;
    }

    .node {
      position: relative; /* establishes stacking context for z-index */
      box-sizing: border-box;
      width: 224px;
      height: 112px;
      padding: 32px 10px 12px 10px;
      border: 1px solid var(--sl-color-neutral-300);
      border-left-width: 4px;
      border-radius: var(--sl-border-radius-medium, 6px);
      background: var(--sl-color-neutral-0);
      text-decoration: none;
      color: inherit;
      display: flex;
      flex-direction: column;
      justify-content: flex-start;
      gap: 4px;
      transition:
        opacity 0.2s ease,
        box-shadow 0.15s ease,
        transform 0.15s ease;
      animation: node-in 0.35s ease backwards;
    }

    @keyframes node-in {
      from {
        opacity: 0;
        transform: translateY(-8px) scale(0.96);
      }
    }

    .node:hover {
      box-shadow: var(--sl-shadow-medium, 0 3px 10px rgba(0, 0, 0, 0.18));
      transform: translateY(-1px) scale(1.02);
    }

    .node.context {
      opacity: var(--scion-graph-context-opacity, 0.45);
    }

    .node.context:hover,
    .node.context:focus-visible {
      opacity: 1;
    }

    .node.dim {
      opacity: 0.3;
    }

    /* Deep-linked node (?focus=<agent-id>): persistent ring so the agent the
       user jumped here for stands out. */
    .node.focus {
      border-color: var(--sl-color-primary-500);
      box-shadow: 0 0 0 3px var(--sl-color-primary-200);
    }

    /* Node just brought into view by revealAgent(): a short-lived ring. No
       animation, since changing .node's animation would replay node-in. */
    .node.jump-highlight {
      border-color: var(--sl-color-primary-600);
      box-shadow: 0 0 0 4px var(--sl-color-primary-300);
    }

    .node .node-avatar {
      position: absolute;
      top: 8px;
      left: 10px;
    }

    .node .mode-icon {
      position: absolute;
      top: 8px;
      right: 10px;
      display: inline-flex;
      align-items: center;
      font-size: 0.875rem;
    }

    .node .name {
      font-weight: 600;
      font-size: 0.9rem;
      line-height: 1.25;
      white-space: nowrap;
      overflow: hidden;
      text-overflow: ellipsis;
    }

    /*
     * Agent badges: the vendor mark and size chip sit before the name on the
     * name line. Because the mode icon lives on the top row with the avatar,
     * the name row uses the full card width.
     */
    .node .name-row {
      display: flex;
      align-items: center;
      gap: 4px;
      min-width: 0;
    }

    .node .name-row .name {
      min-width: 0;
    }

    .node:hover .name {
      text-decoration: underline;
    }

    /* A node whose parent agent is not loaded: a tab above the card. */
    .node .ancestor-missing {
      position: absolute;
      top: -9px;
      left: 8px;
      padding: 0 6px;
      font-size: 0.65rem;
      line-height: 16px;
      white-space: nowrap;
      border: 1px dashed var(--sl-color-neutral-400);
      border-radius: var(--scion-radius);
      background: var(--sl-color-neutral-50);
      color: var(--sl-color-neutral-700);
    }

    /* Status badge plus the compact deletion badge (graph shows the
       deletion state, never lifecycle actions). */
    .node .badges {
      display: flex;
      align-items: center;
      gap: 4px;
      min-width: 0;
      max-width: 100%;
      overflow: hidden;
    }

    .node .badges scion-deletion-badge {
      flex-shrink: 0;
    }

    .node .meta {
      font-size: 0.72rem;
      line-height: 1.25;
      color: var(--sl-color-neutral-600);
      white-space: nowrap;
      overflow: hidden;
      text-overflow: ellipsis;
      flex-shrink: 0;
    }

    .node scion-status-badge {
      align-self: flex-start;
      flex: 0 1 auto;
      min-width: 0;
      max-width: 100%;
    }

    /*
     * Collapse/expand chip — positioned relative to .node-wrapper (the nearest
     * positioned ancestor), not the <a> it used to live inside. The wrapper is
     * position:absolute, so bottom:-9px still hangs 9 px below the card.
     */
    .collapse-chip {
      position: absolute;
      bottom: -9px;
      left: 50%;
      transform: translateX(-50%);
      min-width: 18px;
      height: 18px;
      padding: 0 4px;
      box-sizing: border-box;
      border: 1px solid var(--sl-color-neutral-300);
      border-radius: 999px;
      background: var(--sl-color-neutral-0);
      color: var(--sl-color-neutral-600);
      font-size: 0.625rem;
      line-height: 1;
      display: inline-flex;
      align-items: center;
      justify-content: center;
      cursor: pointer;
      z-index: 1;
    }

    .collapse-chip:hover {
      border-color: var(--sl-color-primary-500);
      color: var(--sl-color-primary-600);
    }

    /* Horizontal orientation: children grow to the right, so the chip hangs
       off the parent card's right-edge-center instead of bottom-center. */
    .collapse-chip.horizontal {
      bottom: auto;
      left: auto;
      right: -9px;
      top: 50%;
      transform: translateY(-50%);
    }

    /*
     * Terminal icon button — lower-right corner of the agent card.
     * Hidden by default; revealed on hover or keyboard focus-within so
     * the button is reachable without a pointer device.
     */
    .terminal-btn {
      position: absolute;
      bottom: 4px;
      right: 4px;
      z-index: 1;
      opacity: 0;
      transition: opacity 0.15s ease;
      font-size: 1rem;
      color: var(--sl-color-neutral-600);
    }

    .node-wrapper:hover .terminal-btn:not([disabled]),
    .node-wrapper:focus-within .terminal-btn:not([disabled]) {
      opacity: 1;
    }

    .node-wrapper:hover .terminal-btn[disabled],
    .node-wrapper:focus-within .terminal-btn[disabled] {
      opacity: 0.4;
    }

    .terminal-btn:hover {
      color: var(--sl-color-primary-600);
    }

    .terminal-btn[disabled] {
      pointer-events: none;
    }

    /*
     * Message icon button — lower-right corner, left of the terminal button.
     * Same hover-reveal pattern as .terminal-btn.
     */
    .message-btn {
      position: absolute;
      bottom: 4px;
      right: 28px;
      z-index: 1;
      opacity: 0;
      transition: opacity 0.15s ease;
      font-size: 1rem;
      color: var(--sl-color-neutral-600);
    }

    .node-wrapper:hover .message-btn,
    .node-wrapper:focus-within .message-btn {
      opacity: 1;
    }

    .message-btn:hover {
      color: var(--sl-color-primary-600);
    }

    /*
     * User (human) nodes are placed directly in the stage (no wrapper div),
     * so they keep position:absolute and use inline left/top for placement.
     */
    .node.user {
      position: absolute;
      border-style: dashed;
      border-left-style: solid;
      border-left-color: var(--sl-color-neutral-400);
      background: var(--sl-color-neutral-50);
      cursor: default;
      justify-content: center;
    }

    .node.user .name {
      display: flex;
      align-items: center;
      gap: 6px;
    }

    .node.user .name sl-icon {
      font-size: 1rem;
      flex: none;
      color: var(--sl-color-neutral-600);
    }

    .zoom-controls {
      position: absolute;
      right: 10px;
      bottom: 10px;
      display: flex;
      gap: 4px;
      z-index: 3;
    }

    .empty-state {
      display: flex;
      flex-direction: column;
      align-items: center;
      gap: 0.75rem;
      padding: 3rem 1rem;
      color: var(--sl-color-neutral-600);
      text-align: center;
    }
  `;

  private readonly boundOnBrandingUpdated = (): void => {
    this.requestUpdate();
  };

  override connectedCallback(): void {
    super.connectedCallback();
    // Register listeners before reading optional storage so a restricted-storage
    // environment (sandboxed iframe, strict privacy mode) can never disable
    // pan/zoom or keyboard controls.
    // Wheel needs passive:false so we can preventDefault (prevent page zoom/scroll).
    this.addEventListener('wheel', this.boundOnWheel, { passive: false });
    window.addEventListener('keydown', this.boundOnKeyDown);
    window.addEventListener(BRANDING_UPDATED_EVENT, this.boundOnBrandingUpdated);
    try {
      this.showUsers = localStorage.getItem('scion-graph-show-users') === 'true';
    } catch {
      this.showUsers = false;
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.removeEventListener('wheel', this.boundOnWheel);
    window.removeEventListener('keydown', this.boundOnKeyDown);
    window.removeEventListener(BRANDING_UPDATED_EVENT, this.boundOnBrandingUpdated);
    this.endPan();
    cancelAnimationFrame(this.wheelZoomFrame);
    this.wheelZoomFrame = 0;
    this.pendingWheelZoom = null;
    cancelAnimationFrame(this.pendingRevealFrame);
    this.dropPendingReveal();
    clearTimeout(this.highlightTimer);
    this.highlightId = null;
  }

  override updated(changedProperties: Map<PropertyKey, unknown>): void {
    super.updated(changedProperties);
    if (this.pendingRevealId === null) return;
    // Scheduled after render's own auto-fit frame, so a fit that is still
    // pending cannot override the centering.
    cancelAnimationFrame(this.pendingRevealFrame);
    this.pendingRevealFrame = requestAnimationFrame(() => this.applyPendingReveal());
  }

  /**
   * Brings one agent into view: expands any collapsed ancestors so its node
   * is laid out, centers the viewport on it at the zoom that renders its
   * name at about 16px (see {@link jumpScale}) and highlights it briefly.
   * Keyboard focus is left alone (see {@link focusAgentNode}).
   *
   * The centering waits for the canvas to have a size, for a short while
   * only, and the highlight starts once the node is centered.
   *
   * @returns false, doing nothing, if the agent is not in `agents`.
   */
  revealAgent(agentId: string): boolean {
    const byId = new Map(this.agents.map((a) => [a.id, a]));
    const target = byId.get(agentId);
    if (!target) return false;
    const expanded = new Set(this.collapsedIds);
    const seen = new Set<string>([agentId]);
    let parentId = parentIdOf(target);
    while (parentId && byId.has(parentId) && !seen.has(parentId)) {
      seen.add(parentId);
      expanded.delete(parentId);
      parentId = parentIdOf(byId.get(parentId)!);
    }
    if (expanded.size !== this.collapsedIds.size) this.collapsedIds = expanded;
    this.pendingRevealId = agentId;
    clearTimeout(this.pendingRevealTimer);
    this.pendingRevealTimer = setTimeout(() => {
      this.pendingRevealId = null;
    }, PENDING_REVEAL_MS);
    this.requestUpdate();
    return true;
  }

  /**
   * Moves keyboard focus to one agent's node, without scrolling.
   *
   * @returns false, doing nothing, if the node is not rendered.
   */
  focusAgentNode(agentId: string): boolean {
    const link = this.nodeLink(agentId);
    if (!link) return false;
    link.focus({ preventScroll: true });
    return true;
  }

  private applyPendingReveal(): void {
    const id = this.pendingRevealId;
    if (id === null) return;
    const node = this.layoutCache?.layout.nodes.find((n) => n.agent.id === id);
    if (!node) {
      // No longer in the graph (filtered out or deleted meanwhile).
      this.dropPendingReveal();
      return;
    }
    // Keep the request pending while the canvas has no size (hidden or
    // mid-transition); the next render retries it.
    if (!this.centerOn(node, this.jumpScaleFor(id))) return;
    this.dropPendingReveal();
    this.highlightId = id;
    clearTimeout(this.highlightTimer);
    this.highlightTimer = setTimeout(() => {
      this.highlightId = null;
    }, HIGHLIGHT_MS);
  }

  /**
   * The zoom a jump to `agentId` uses, from its rendered name label's font
   * size; the current zoom while the label is not rendered.
   */
  private jumpScaleFor(agentId: string): number {
    const name = this.nodeLink(agentId)?.querySelector<HTMLElement>('.name');
    if (!name) return this.scale;
    return jumpScale(getComputedStyle(name).fontSize, this.scale);
  }

  /** One agent's rendered node link, or null while it is not rendered. */
  private nodeLink(agentId: string): HTMLElement | null {
    return this.renderRoot.querySelector<HTMLElement>(
      `.node-wrapper a.node[data-agent-id="${CSS.escape(agentId)}"]`
    );
  }

  private dropPendingReveal(): void {
    this.pendingRevealId = null;
    clearTimeout(this.pendingRevealTimer);
  }

  override willUpdate(changedProperties: Map<PropertyKey, unknown>): void {
    super.willUpdate(changedProperties);
    // Flipping the flow direction swaps the canvas aspect ratio; re-fit so
    // the whole forest stays visible.
    if (
      changedProperties.has('orientation') &&
      changedProperties.get('orientation') !== undefined
    ) {
      this.didAutoFit = false;
    }
    // A filter change is the user picking a different view, not a delete —
    // re-fit for it, the same as a fresh, uncached render would.
    if (changedProperties.has('filterKey') && changedProperties.get('filterKey') !== undefined) {
      this.didAutoFit = false;
    }
    if (changedProperties.has('agents')) {
      const oldAgents = changedProperties.get('agents') as Agent[] | undefined;
      // Re-fit on first arrival or when a project *enters* scope. A project
      // *leaving* scope does not re-fit: that's what an agent delete does to
      // a cross-project graph, and resetting the viewport then would be the
      // same jarring reset for the whole canvas instead of one node.
      if (
        !oldAgents ||
        oldAgents.length === 0 ||
        this.agents.length === 0 ||
        ScionAgentTreeView.scopeExpanded(oldAgents, this.agents)
      ) {
        this.didAutoFit = false;
      }
    }
  }

  // --- Pan & zoom -----------------------------------------------------------

  private onWheel(e: WheelEvent): void {
    const canvas = this.canvasEl;
    if (!canvas) return;
    const path = e.composedPath();
    if (!path.includes(canvas)) return;
    e.preventDefault();
    const next = accumulateWheelZoom(this.pendingWheelZoom, e);
    if (next === this.pendingWheelZoom) return;
    this.pendingWheelZoom = next;
    if (!this.wheelZoomFrame) {
      this.wheelZoomFrame = requestAnimationFrame(() => this.flushPendingWheelZoom());
    }
  }

  private flushPendingWheelZoom(): void {
    this.wheelZoomFrame = 0;
    const zoom = flushWheelZoom(this.pendingWheelZoom);
    this.pendingWheelZoom = null;
    if (zoom) {
      this.zoomAround(zoom.clientX, zoom.clientY, zoom.factor);
    }
  }

  private zoomAround(clientX: number, clientY: number, factor: number): void {
    const canvas = this.canvasEl;
    if (!canvas) return;
    const next = Math.min(MAX_SCALE, Math.max(MIN_SCALE, this.scale * factor));
    const applied = next / this.scale;
    if (applied === 1) return;
    const rect = canvas.getBoundingClientRect();
    const cx = clientX - rect.left;
    const cy = clientY - rect.top;
    this.panX = cx - applied * (cx - this.panX);
    this.panY = cy - applied * (cy - this.panY);
    this.scale = next;
  }

  private zoomButtons(factor: number): void {
    const canvas = this.canvasEl;
    if (!canvas) return;
    const rect = canvas.getBoundingClientRect();
    this.zoomAround(rect.left + rect.width / 2, rect.top + rect.height / 2, factor);
  }

  private fitToView(contentW: number, contentH: number): void {
    const canvas = this.canvasEl;
    if (!canvas) return;
    const rect = canvas.getBoundingClientRect();
    if (rect.width === 0 || rect.height === 0) return;
    const scale = Math.min(rect.width / contentW, rect.height / contentH, 1);
    this.scale = Math.max(MIN_SCALE, scale);
    this.panX = (rect.width - contentW * this.scale) / 2;
    this.panY = Math.max((rect.height - contentH * this.scale) / 2, 8);
  }

  /**
   * Centers the viewport on one node at `scale`. Returns false, changing
   * nothing, while the canvas has no size.
   */
  private centerOn(n: PositionedNode, scale: number): boolean {
    const canvas = this.canvasEl;
    if (!canvas) return false;
    const rect = canvas.getBoundingClientRect();
    if (rect.width === 0 || rect.height === 0) return false;
    this.scale = scale;
    this.panX = rect.width / 2 - (n.px + NODE_W / 2) * scale;
    this.panY = rect.height / 2 - (n.py + NODE_H / 2) * scale;
    return true;
  }

  private onPointerDown(e: PointerEvent): void {
    // Only the primary button pans (ptone/scion#2941): a right click opens the
    // context menu and a middle click may autoscroll, neither should drag the
    // graph. On macOS Ctrl+click is a right click but reports button 0, so a
    // mouse press with Ctrl held does not pan either. Touch and pen contacts
    // report button 0 (and are not checked for Ctrl), so they still pan.
    if (e.button !== 0 || (e.pointerType === 'mouse' && e.ctrlKey)) return;
    // Only pan from the background — keep node and control clicks working.
    for (const el of e.composedPath()) {
      if (el === this.canvasEl) break;
      const tag = (el as HTMLElement).tagName;
      if (tag === 'A' || tag === 'BUTTON' || tag === 'SL-BUTTON' || tag === 'SL-ICON-BUTTON')
        return;
    }
    e.preventDefault();
    this.dragging = true;
    this.dragStartX = e.clientX;
    this.dragStartY = e.clientY;
    this.dragPanX = this.panX;
    this.dragPanY = this.panY;
    // preventDefault on pointerdown does not reliably stop text selection in
    // Chromium, and a selection can begin before the .dragging class
    // (user-select: none) applies (ptone/scion#765). Suppress selectstart
    // for the duration of the gesture instead. selectstart is not composed,
    // so one fired on text in this component's shadow root (node and user
    // labels) never reaches document: the render root needs its own capture
    // listener. Text inside a nested component's shadow root is not covered,
    // but no such text is pannable today (badges sit inside node links,
    // which never pan). The document listener still catches a selection
    // starting outside the component.
    this.hadSelectionAtPanStart = hasRangeSelection(window.getSelection());
    this.renderRoot.addEventListener('selectstart', this.boundOnSelectStart, true);
    document.addEventListener('selectstart', this.boundOnSelectStart, true);
    this.canvasEl?.setPointerCapture(e.pointerId);
    this.canvasEl?.classList.add('dragging');
  }

  private onPointerMove(e: PointerEvent): void {
    if (!this.dragging) return;
    this.panX = this.dragPanX + (e.clientX - this.dragStartX);
    this.panY = this.dragPanY + (e.clientY - this.dragStartY);
  }

  private onPointerUp(e: PointerEvent): void {
    if (this.dragging) {
      // Drop any selection that slipped through during the pan; leave one
      // that already existed before it.
      const sel = window.getSelection();
      if (sel && hasRangeSelection(sel) && !this.hadSelectionAtPanStart) sel.removeAllRanges();
    }
    this.endPan();
    this.canvasEl?.releasePointerCapture(e.pointerId);
  }

  /**
   * Ends the pan if pointer capture is lost without a pointerup/pointercancel
   * (e.g. the browser drops capture), so the selectstart
   * suppression cannot outlive the gesture. Idempotent after onPointerUp.
   */
  private onLostPointerCapture(): void {
    this.endPan();
  }

  /** Ends a pan gesture: stops suppressing selection and drops the dragging style. */
  private endPan(): void {
    this.dragging = false;
    this.hadSelectionAtPanStart = false;
    this.renderRoot.removeEventListener('selectstart', this.boundOnSelectStart, true);
    document.removeEventListener('selectstart', this.boundOnSelectStart, true);
    this.canvasEl?.classList.remove('dragging');
  }

  /** Prevents text selection from starting while a pan is in progress. */
  private onSelectStart(e: Event): void {
    if (this.dragging) e.preventDefault();
  }

  private onShowUsersChange(e: Event): void {
    this.showUsers = (e.target as HTMLInputElement & { checked: boolean }).checked;
    try {
      localStorage.setItem('scion-graph-show-users', String(this.showUsers));
    } catch {
      // Storage unavailable (e.g. sandboxed iframe or privacy-restricted context).
    }
    // Toggling user nodes changes the canvas dimensions significantly; re-fit
    // so newly added user nodes (or freed space after hiding them) are visible.
    this.didAutoFit = false;
  }

  private setOrientation(orientation: Orientation): void {
    if (this.orientation === orientation) return;
    this.orientation = orientation;
    this.dispatchEvent(
      new CustomEvent('orientation-change', {
        detail: { orientation },
        bubbles: true,
        composed: true,
      })
    );
  }

  // --- Keyboard shortcuts ---------------------------------------------------

  /**
   * True when the keydown originated from a text-entry or overlay context
   * (inputs, textareas, selects, contenteditable, or anything inside a
   * Shoelace dialog/dropdown/input) — shortcuts must never fire while the
   * user is typing in the project filter or the quick-message dialog.
   */
  private isTextEntryTarget(e: KeyboardEvent): boolean {
    for (const el of e.composedPath()) {
      if (!(el instanceof HTMLElement)) continue;
      const tag = el.tagName;
      if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || el.isContentEditable) {
        return true;
      }
      if (
        tag === 'SL-INPUT' ||
        tag === 'SL-TEXTAREA' ||
        tag === 'SL-SELECT' ||
        tag === 'SL-DIALOG' ||
        tag === 'SL-DROPDOWN'
      ) {
        return true;
      }
    }
    return false;
  }

  private onKeyDown(e: KeyboardEvent): void {
    if (!this.isConnected) return;
    if (e.metaKey || e.ctrlKey || e.altKey) return;
    if (this.isTextEntryTarget(e)) return;
    switch (e.key) {
      case 't':
      case 'T':
        this.setOrientation(this.orientation === 'vertical' ? 'horizontal' : 'vertical');
        break;
      case 'f':
      case 'F':
        if (this.contentW > 0 && this.contentH > 0) {
          this.fitToView(this.contentW, this.contentH);
        }
        break;
      case '+':
      case '=':
        this.zoomButtons(1.25);
        break;
      case '-':
        this.zoomButtons(1 / 1.25);
        break;
      default:
        return;
    }
    e.preventDefault();
  }

  // --- Hover lineage highlight ---------------------------------------------

  /**
   * Keys related to the hovered node, or null when nothing is hovered.
   * Hovering an agent lights itself, its agent ancestors, its descendants,
   * and its originating user. Hovering a user lights every agent whose
   * lineage starts with that user. Everything else is dimmed.
   */
  private relatedIds(agents: Agent[]): Set<string> | null {
    if (!this.hoverId) return null;

    if (this.hoverId.startsWith('user:')) {
      const uid = this.hoverId.slice('user:'.length);
      const related = new Set<string>([this.hoverId]);
      for (const a of agents) {
        if (rootUserOf(a) === uid) related.add(a.id);
      }
      return related;
    }

    const byId = this.getAgentById(agents);
    const hovered = byId.get(this.hoverId);
    if (!hovered) return null;

    const related = new Set<string>([this.hoverId]);
    const rootUser = rootUserOf(hovered);
    if (rootUser) related.add(userKey(rootUser));
    // Walk up the ancestor chain.
    let cur: Agent | undefined = hovered;
    while (cur) {
      const pid = parentIdOf(cur);
      const parent = pid ? byId.get(pid) : undefined;
      if (!parent || related.has(parent.id)) break;
      related.add(parent.id);
      cur = parent;
    }
    // Walk down with BFS.
    const childrenOf = new Map<string, string[]>();
    for (const a of agents) {
      const pid = parentIdOf(a);
      if (!pid) continue;
      const siblings = childrenOf.get(pid);
      if (siblings) {
        siblings.push(a.id);
      } else {
        childrenOf.set(pid, [a.id]);
      }
    }
    const queue = [hovered.id];
    for (let head = 0; head < queue.length; head++) {
      for (const childId of childrenOf.get(queue[head]) ?? []) {
        if (!related.has(childId)) {
          related.add(childId);
          queue.push(childId);
        }
      }
    }
    return related;
  }

  // --- Rendering ------------------------------------------------------------

  private renderToolbar() {
    return html`
      <div class="toolbar">
        <sl-switch size="small" ?checked=${this.showUsers} @sl-change=${this.onShowUsersChange}
          >Show users</sl-switch
        >
        <div class="orientation-toggle" role="group" aria-label="Graph orientation">
          <button
            class=${this.orientation === 'vertical' ? 'active' : ''}
            title="Vertical layout (T)"
            @click=${() => this.setOrientation('vertical')}
          >
            <sl-icon name="diagram-3"></sl-icon>
          </button>
          <button
            class=${this.orientation === 'horizontal' ? 'active' : ''}
            title="Horizontal layout (T)"
            @click=${() => this.setOrientation('horizontal')}
          >
            <sl-icon name="diagram-3" class="rotated"></sl-icon>
          </button>
        </div>
      </div>
    `;
  }

  override render() {
    const agents = this.agents;
    // Read once per render, not per node (ptone/scion#5503, #12252, #12434).
    const badgesOn = agentHarnessBadgeEnabled() || agentModelBadgeEnabled();
    if (agents.length === 0) {
      // An empty graph is ready once its empty state is on screen.
      if (readinessMarkPending(READINESS_MARKS.graph)) {
        const epoch = readinessLoadEpoch();
        requestAnimationFrame(() => markReady(READINESS_MARKS.graph, 'graph', epoch));
      }
      return html`
        ${this.renderToolbar()}
        <div class="empty-state">
          <sl-icon name="diagram-3"></sl-icon>
          <p>
            ${this.filteredEmpty ? 'No agents match the current filter.' : 'No agents to display.'}
          </p>
          ${this.filteredEmpty
            ? html`
                <sl-button
                  size="small"
                  @click=${() =>
                    this.dispatchEvent(
                      new CustomEvent('clear-filter', { bubbles: true, composed: true })
                    )}
                  >Clear filter</sl-button
                >
              `
            : nothing}
        </div>
      `;
    }

    // Layout cache (#2388): rebuild the forest and recompute geometry only
    // when the topology signature changes (membership, structure, name,
    // collapse, showUsers or orientation). Status-only updates, pan, zoom
    // and hover reuse the cached forest and layout untouched.
    const signature = this.getSignature(
      agents,
      this.collapsedIds,
      this.showUsers,
      this.orientation
    );
    let hiddenCounts: Map<string, number>;
    let layout: ForestLayout;
    if (this.layoutCache && this.layoutCache.signature === signature) {
      ({ hiddenCounts, layout } = this.layoutCache);
      // filterKey isn't part of the topology signature: it can change with no
      // effect on this render's own topology (e.g. a status filter that
      // happens to match the same agents), which would otherwise leave the
      // cache holding a stale filterKey for the next comparison and make a
      // later real delete take the fresh-layout path instead of staying put.
      this.layoutCache.filterKey = this.filterKey;
    } else {
      // Descendant counts always come from a fresh forest build — cheap, and
      // needed to get an accurate collapse-chip count regardless of which
      // path below produces the positions.
      hiddenCounts = descendantCounts(buildLineageForest(agents));
      // See computeStableLayout's doc comment for what it reuses and when it
      // falls back to a full fresh layout.
      layout = computeStableLayout(
        agents,
        this.collapsedIds,
        this.showUsers,
        this.orientation,
        this.filterKey,
        this.layoutCache
          ? {
              agents: this.layoutCache.agents,
              collapsedIds: this.layoutCache.collapsedIds,
              showUsers: this.layoutCache.showUsers,
              orientation: this.layoutCache.orientation,
              filterKey: this.layoutCache.filterKey,
              layout: this.layoutCache.layout,
            }
          : null
      );
      this.layoutCache = {
        signature,
        agents,
        collapsedIds: this.collapsedIds,
        showUsers: this.showUsers,
        orientation: this.orientation,
        filterKey: this.filterKey,
        hiddenCounts,
        layout,
      };
    }
    const { nodes, edges, users, width, height } = layout;
    this.contentW = width;
    this.contentH = height;
    const related = this.relatedIds(agents);
    // Node status/actions always render from the live agents array, even
    // when the layout above came from cache: a cached PositionedNode may
    // still reference the Agent object from whenever its geometry was last
    // computed (e.g. before a status-only SSE update replaced it).
    const agentById = this.getAgentById(agents);

    // First render with content: center on the deep-linked agent if there is
    // one (and it survived filtering), at the same zoom as a jump to it,
    // otherwise fit the forest.
    // Only commit didAutoFit = true once the canvas has a non-zero size
    // (it can be 0 when the component is hidden or mid-CSS-transition), so
    // the fit retries on the next render rather than getting permanently
    // skipped.
    if (!this.didAutoFit) {
      const focus = this.focusId ? nodes.find((n) => n.agent.id === this.focusId) : undefined;
      const capturedW = width;
      const capturedH = height;
      const readinessEpoch = readinessLoadEpoch();
      requestAnimationFrame(() => {
        const canvas = this.canvasEl;
        if (canvas) {
          const rect = canvas.getBoundingClientRect();
          if (rect.width === 0 || rect.height === 0) {
            // Canvas not visible yet — leave didAutoFit = false so the next
            // render will retry.
            return;
          }
        }
        this.didAutoFit = true;
        if (focus) {
          this.centerOn(focus, this.jumpScaleFor(focus.agent.id));
        } else {
          this.fitToView(capturedW, capturedH);
        }
        // Laid out and fitted: the graph readiness mark (once per load).
        markReady(READINESS_MARKS.graph, 'graph', readinessEpoch);
      });
    }

    return html`
      ${this.renderToolbar()}
      <div
        class="canvas"
        @pointerdown=${this.onPointerDown}
        @pointermove=${this.onPointerMove}
        @pointerup=${this.onPointerUp}
        @pointercancel=${this.onPointerUp}
        @lostpointercapture=${this.onLostPointerCapture}
        @pointerleave=${() => (this.hoverId = null)}
      >
        <div
          class="stage"
          style="transform: translate(${this.panX}px, ${this.panY}px) scale(${this.scale})"
        >
          <svg width=${width} height=${height} aria-hidden="true">
            ${this.renderEdgeMarkers()}
            ${repeat(
              edges,
              (e) => e.childId,
              (e) => this.renderEdge(e, related, agentById)
            )}
          </svg>
          ${repeat(
            users,
            (u) => u.id,
            (u) => this.renderUserNode(u, agents, edges, related)
          )}
          ${repeat(
            nodes,
            (n) => n.agent.id,
            (n) => this.renderNode(n, related, hiddenCounts, agentById, badgesOn)
          )}
        </div>
        <div class="zoom-controls">
          <sl-button
            size="small"
            @click=${() => this.zoomButtons(1.25)}
            title="Zoom in (+) — hold Alt/Option while scrolling for fine zoom"
            >+</sl-button
          >
          <sl-button
            size="small"
            @click=${() => this.zoomButtons(1 / 1.25)}
            title="Zoom out (−) — hold Alt/Option while scrolling for fine zoom"
            >−</sl-button
          >
          <sl-button
            size="small"
            @click=${() => this.fitToView(width, height)}
            title="Fit to view (F)"
            >Fit</sl-button
          >
        </div>
      </div>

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

  /**
   * Arrowhead markers for the spawn direction (parent → child).
   */
  private renderEdgeMarkers() {
    const marker = (id: string, color: string) => svg`
      <marker
        id=${id}
        viewBox="0 0 8 8"
        markerWidth="8"
        markerHeight="8"
        refX="0.5"
        refY="4"
        orient="auto"
        markerUnits="userSpaceOnUse"
      >
        <path d="M 0 0.5 L 7 4 L 0 7.5 Z" fill=${color} />
      </marker>
    `;
    return svg`<defs>
      ${marker('arrow-neutral', 'var(--sl-color-neutral-400)')}
      ${marker('arrow-lit', 'var(--sl-color-primary-600)')}
      ${marker('arrow-sealed', 'var(--sl-color-danger-400)')}
    </defs>`;
  }

  private renderEdge(
    e: PositionedEdge,
    related: Set<string> | null,
    agentById: Map<string, Agent>
  ) {
    const lit = related !== null && related.has(e.parentId) && related.has(e.childId);
    const dim = related !== null && !lit;
    const isContext = !lit && (this.contextIds?.has(e.childId) ?? false);

    // Look up agents for mode-aware edge styling. A user-node endpoint
    // (e.g. "user:<id>") is never a key in agentById, so this resolves to
    // undefined for those edges, same as the old agents.find.
    const parentAgent = agentById.get(e.parentId);
    const childAgent = agentById.get(e.childId);
    const edgeStyle =
      parentAgent && childAgent
        ? getEdgeStyle(parentAgent.messageMode, childAgent.messageMode)
        : null;

    // Build marker-end reference based on mode styling + hover state
    let markerEnd = 'url(#arrow-neutral)';
    if (lit) {
      markerEnd = 'url(#arrow-lit)';
    } else if (edgeStyle?.markerClass === 'sealed') {
      markerEnd = 'url(#arrow-sealed)';
    } else if (edgeStyle?.markerClass === 'lit') {
      markerEnd = 'url(#arrow-lit)';
    }

    // Build tooltip for mode-mismatch edges
    const hasMismatch = edgeStyle && edgeStyle.dashArray !== '';
    const titleText =
      hasMismatch && parentAgent && childAgent
        ? `Messaging denied: ${parentAgent.name} (${parentAgent.messageMode || 'project'}) ↔ ${childAgent.name} (${childAgent.messageMode || 'project'})`
        : '';

    return svg`<path
      class="edge ${lit ? 'lit' : ''} ${isContext ? 'context' : ''} ${dim ? 'dim' : ''}"
      d=${this.edgePath(e)}
      stroke=${edgeStyle && !lit ? edgeStyle.stroke : nothing}
      stroke-dasharray=${edgeStyle?.dashArray || nothing}
      marker-end=${markerEnd}
    >${titleText ? svg`<title>${titleText}</title>` : nothing}</path>`;
  }

  /**
   * Cubic sweep between the layout's edge anchors, finished with a short
   * straight run-in so the arrowhead always points along the flow axis.
   * Vertical: parent bottom-center → child top-center; horizontal: parent
   * right-edge-center → child left-edge-center. The stroke stops at the
   * arrowhead's BASE — the marker (refX near 0) extends past the path end so
   * the stroke can never poke out beyond the triangle's tip, which lands
   * exactly on the card's edge: touching, but never hidden under the card.
   */
  private edgePath(e: PositionedEdge): string {
    if (this.orientation === 'horizontal') {
      const midX = (e.x1 + e.x2) / 2;
      const xEnd = e.x2 - 6.5;
      const xApproach = xEnd - 4;
      return `M ${e.x1} ${e.y1} C ${midX} ${e.y1}, ${midX} ${e.y2}, ${xApproach} ${e.y2} L ${xEnd} ${e.y2}`;
    }
    const midY = (e.y1 + e.y2) / 2;
    const yEnd = e.y2 - 6.5;
    const yApproach = yEnd - 4;
    return `M ${e.x1} ${e.y1} C ${e.x1} ${midY}, ${e.x2} ${midY}, ${e.x2} ${yApproach} L ${e.x2} ${yEnd}`;
  }

  private toggleCollapse(agentId: string, e: Event): void {
    e.preventDefault();
    e.stopPropagation();
    const next = new Set(this.collapsedIds);
    if (!next.delete(agentId)) next.add(agentId);
    this.collapsedIds = next;
  }

  private renderNode(
    n: PositionedNode,
    related: Set<string> | null,
    hiddenCounts: Map<string, number>,
    agentById: Map<string, Agent>,
    badgesOn: boolean
  ) {
    // Resolve the live agent object by ID rather than trusting n.agent: when
    // the layout came from cache (#2388), n.agent may still be the object
    // from whenever the geometry was last computed. Status, capabilities and
    // messageability must always reflect the current render.
    const agent = agentById.get(n.agent.id) ?? n.agent;
    const status = getAgentDisplayStatus(agent);
    const color = VARIANT_COLOR[getStateDisplay(status).variant];
    const modeDisplay = getMessageModeDisplay(agent.messageMode);
    const creator = agent.creatorName || agent.appliedConfig?.creatorName || agent.createdBy || '';
    const parentId = parentIdOf(agent);
    const isRoot = !parentId || !agentById.has(parentId);
    // On an incomplete set, a direct parent that is an agent (ancestry
    // longer than the root user) but is not loaded: the node renders as a
    // root and says so.
    const ancestorMissing =
      this.markMissingAncestors && isRoot && (agent.ancestry?.length ?? 0) > 1;
    const dim = related !== null && !related.has(agent.id);
    const isContext = this.contextIds?.has(agent.id) ?? false;
    const descendants = hiddenCounts.get(agent.id) ?? 0;
    const collapsed = this.collapsedIds.has(agent.id);
    // The <button> (collapse chip) must NOT be nested inside the <a> (node
    // link) — interactive content cannot be nested per the HTML spec and
    // causes accessibility and browser-behaviour problems. Instead, both are
    // children of a positioned wrapper div so the chip can still be
    // absolutely positioned relative to the card via the wrapper.
    return html`
      <div
        class="node-wrapper"
        style="left: ${n.px}px; top: ${n.py}px;"
        @pointerenter=${() => (this.hoverId = agent.id)}
        @pointerleave=${() => (this.hoverId = null)}
      >
        <a
          class="node ${isContext ? 'context' : ''} ${dim ? 'dim' : ''} ${agent.id === this.focusId
            ? 'focus'
            : ''} ${agent.id === this.highlightId ? 'jump-highlight' : ''}"
          data-agent-id=${agent.id}
          aria-description=${isContext ? 'shown as context; does not match filter' : nothing}
          href="/agents/${agent.id}"
          style="border-left-color: ${color}"
          title=${`${agent.name}${agent.template ? ` — ${agent.template}` : ''}${isRoot && creator ? `\ncreated by ${creator}` : ''}`}
        >
          ${ancestorMissing
            ? html`<span
                class="ancestor-missing"
                role="img"
                aria-label="Ancestor not loaded"
                title="Ancestor not loaded"
                ><sl-icon name="diagram-3"></sl-icon> ancestor not loaded</span
              >`
            : nothing}
          ${(() => {
            const resolvedAvatar = resolveRenderableAvatar(agent.avatar);
            return resolvedAvatar
              ? html`<scion-agent-avatar
                  class="node-avatar"
                  family=${resolvedAvatar.family}
                  version=${resolvedAvatar.version ?? ''}
                  body=${resolvedAvatar.body}
                  finish=${resolvedAvatar.finish}
                  .manifest=${resolvedAvatar.manifest ?? null}
                  placement="graph"
                  size="20"
                  state=${resolveAgentAvatarState(agent)}
                  .animated=${false}
                  phase-seed=${agent.id}
                ></scion-agent-avatar>`
              : nothing;
          })()}
          <span class="mode-icon" style="color: var(--sl-color-${modeDisplay.color}-600);">
            <sl-icon name=${modeDisplay.icon}></sl-icon>
          </span>
          ${badgesOn
            ? html`<span class="name-row"
                >${agentBadges(agent)}<span class="name">${agent.name}</span></span
              >`
            : html`<span class="name">${agent.name}</span>`}
          <span class="badges">
            ${agentStatusBadge(agent, { status, size: 'small' })}
            <scion-deletion-badge
              .deletion=${this.deletionLease.view(agent)}
              size="small"
              compact
            ></scion-deletion-badge>
          </span>
          ${agent.template ? html`<span class="meta">${agent.template}</span>` : nothing}
        </a>
        ${agent.messageMode === 'none'
          ? nothing
          : agent._messageability?.canMessage === false
            ? html`
                <sl-tooltip content="${getDenialMessage(agent._messageability.reason, agent.name)}">
                  <sl-icon-button
                    class="message-btn"
                    name="chat-dots"
                    label="Message"
                    disabled
                    style="opacity: 0.4;"
                  ></sl-icon-button>
                </sl-tooltip>
              `
            : canMessageAgent(agent._capabilities)
              ? html`
                  <sl-icon-button
                    class="message-btn"
                    name="chat-dots"
                    label="Message"
                    @click=${(e: Event) => {
                      e.preventDefault();
                      e.stopPropagation();
                      this.quickMessageAgentId = agent.id;
                      this.quickMessageAgentName = agent.name;
                      this.quickMessageOpen = true;
                    }}
                  ></sl-icon-button>
                `
              : nothing}
        ${can(agent._capabilities, 'attach')
          ? html`
              <sl-icon-button
                class="terminal-btn"
                name="terminal"
                label="Terminal"
                href=${isTerminalAvailable(agent) ? terminalHref(agent.id) : nothing}
                ?disabled=${!isTerminalAvailable(agent)}
              ></sl-icon-button>
            `
          : nothing}
        ${descendants > 0
          ? html`
              <button
                class="collapse-chip ${this.orientation === 'horizontal' ? 'horizontal' : ''}"
                title=${collapsed
                  ? `Expand ${descendants} hidden agent${descendants === 1 ? '' : 's'}`
                  : 'Collapse subtree'}
                @click=${(e: Event) => this.toggleCollapse(agent.id, e)}
              >
                ${collapsed ? `+${descendants}` : '−'}
              </button>
            `
          : nothing}
      </div>
    `;
  }

  private renderUserNode(
    u: PositionedUser,
    agents: Agent[],
    edges: PositionedEdge[],
    related: Set<string> | null
  ) {
    const key = userKey(u.id);
    let label = '';
    for (const a of agents) {
      if (a.ancestry?.length !== 1 || a.ancestry[0] !== u.id) continue;
      label = a.creatorName || a.appliedConfig?.creatorName || a.createdBy || '';
      if (label) break;
    }
    if (!label) label = u.id.slice(0, 8);
    const started = edges.filter((e) => e.parentId === key).length;
    const dim = related !== null && !related.has(key);
    return html`
      <div
        class="node user ${dim ? 'dim' : ''}"
        style="left: ${u.px}px; top: ${u.py}px"
        title=${`${label}\nstarted ${started} agent${started === 1 ? '' : 's'}`}
        @pointerenter=${() => (this.hoverId = key)}
        @pointerleave=${() => (this.hoverId = null)}
      >
        <span class="name"><sl-icon name="person-circle"></sl-icon> ${label}</span>
        <span class="meta">user</span>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-agent-tree-view': ScionAgentTreeView;
  }
}
