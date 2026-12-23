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
 * Client-side state manager with view-scoped SSE subscriptions
 *
 * The StateManager uses view-scoped subscriptions: the subscription scope
 * follows navigation, not individual entities. A paginated list of 200 agents
 * uses one project-level subscription, not 200 agent-level subscriptions.
 * Pagination is a rendering concern; the full state map is maintained in memory.
 *
 * See web-frontend-design.md §4.4 and §12.2.
 */

import { isAgentRunning } from '../shared/types.js';
import { SSEClient } from './sse-client.js';
import type { SSEUpdateEvent } from './sse-client.js';
import { shouldApplyAcceptedDeletion } from '../shared/agent-deletion.js';
import { resetReadinessMarks } from './readiness-marks.js';
import type {
  Agent,
  AgentDetail,
  DeletionInfo,
  ExposedPort,
  Project,
  RuntimeBroker,
} from '../shared/types.js';

/** Activities that should not be overwritten by working/empty transitions while running */
// harness_error is not in this set: the Hub already keeps it against
// end-of-turn working, so a working delta for it is the Hub's real clear
// (for example OpenCode's follow-up model step) and must apply.
const STICKY_ACTIVITIES = new Set(['waiting_for_input', 'completed', 'limits_exceeded']);

/**
 * Sticky-activity suppression applies only while both the prior state and the
 * incoming state stay in the running phase (or an untyped test fixture without
 * a phase). Leaving `running` (e.g. `running` -> `suspended` with `activity: ''`)
 * or resuming from `suspended` (`suspended` -> `starting`/`running` with
 * `activity: ''` or `'working'`) must clear or replace the prior activity.
 */
function phaseAllowsSticky(phase: string | undefined): boolean {
  return phase === undefined || phase === 'running';
}

/**
 * Two agent objects are shallow-equal iff every field matches by reference,
 * except `detail`, `exposedPorts` and `deletion`, which are freshly
 * reconstructed on every merge and so are compared by value instead (§7).
 *
 * Every other array/object field (`labels`, `_capabilities`,
 * `appliedConfig`, `ancestry`, ...) is still reference-compared: a delta
 * that replaces one of those with a new-but-identical value is a false
 * negative here (treated as changed when it did not need to be), never a
 * false positive (a real change is never mistaken for a no-op), since
 * `state.agents` always stores freshly-built objects, never mutates one in
 * place.
 */
function agentsShallowEqual(a: Agent, b: Agent): boolean {
  const aKeys = Object.keys(a);
  const bKeys = Object.keys(b);
  if (aKeys.length !== bKeys.length) return false;
  const ar = a as unknown as Record<string, unknown>;
  const br = b as unknown as Record<string, unknown>;
  for (const key of aKeys) {
    if (!Object.prototype.hasOwnProperty.call(b, key)) return false;
    if (key === 'detail') {
      if (!agentDetailEqual(a.detail, b.detail)) return false;
      continue;
    }
    if (key === 'exposedPorts') {
      if (!exposedPortsEqual(a.exposedPorts, b.exposedPorts)) return false;
      continue;
    }
    if (key === 'deletion') {
      if (!deletionEqual(a.deletion, b.deletion)) return false;
      continue;
    }
    if (ar[key] !== br[key]) {
      return false;
    }
  }
  return true;
}

/**
 * Shallow value comparison for a flat, scalar-only object. Matching key
 * *counts* is not enough: `{message: undefined}` and `{currentTurns:
 * undefined}` both have one key, and indexing a missing property reads as
 * `undefined` on either side, so a count-only check would call them equal.
 * Checking `hasOwnProperty` on `b` for every one of `a`'s keys (the same
 * guard `agentsShallowEqual` uses) rules that out.
 */
function shallowObjectEqual<T extends object>(a: T, b: T): boolean {
  const aKeys = Object.keys(a) as (keyof T)[];
  const bKeys = Object.keys(b) as (keyof T)[];
  if (aKeys.length !== bKeys.length) return false;
  for (const key of aKeys) {
    if (!Object.prototype.hasOwnProperty.call(b, key)) return false;
    if (a[key] !== b[key]) return false;
  }
  return true;
}

/**
 * Value comparison for `Agent.deletion`, whose fields are all scalars. Every
 * SSE delta carries a fresh object, and the hub republishes an unchanged
 * view (for example, once per broker stop report), so comparing by
 * reference would turn each republish into a re-render. `null` and
 * `undefined` stay distinct from an object, so `deletion: null` still
 * registers as a change and clears the view.
 */
function deletionEqual(
  a: DeletionInfo | null | undefined,
  b: DeletionInfo | null | undefined
): boolean {
  if (a === b) return true;
  if (!a || !b) return false;
  return shallowObjectEqual(a, b);
}

/** Value comparison for `AgentDetail`, whose fields are all scalars. */
function agentDetailEqual(a: AgentDetail | undefined, b: AgentDetail | undefined): boolean {
  if (a === b) return true;
  if (!a || !b) return false;
  return shallowObjectEqual(a, b);
}

/**
 * Value comparison for `ExposedPort[]`: a ports SSE event always builds a
 * fresh array (`portsData.ports ?? []`), so comparing by reference never
 * matches, even when the port list is byte-for-byte identical.
 */
function exposedPortsEqual(a: ExposedPort[] | undefined, b: ExposedPort[] | undefined): boolean {
  if (a === b) return true;
  if (!a || !b) return false;
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    const ai = a[i];
    const bi = b[i];
    // Arrays from JSON never have holes, so ai/bi are only undefined here
    // past a shorter length, already ruled out above. Handled explicitly: a
    // hole in only one array is a difference, not a reason to stop
    // comparing the rest; a hole in both is equal at this index.
    if (ai === undefined && bi === undefined) continue;
    if (ai === undefined || bi === undefined) return false;
    if (!shallowObjectEqual(ai, bi)) return false;
  }
  return true;
}

/**
 * Promote `AgentDetail` fields (`message`, `currentTurns`,
 * `currentModelCalls`, `startedAt`) from a delta's nested `detail` onto the
 * delta's own top level, leaving `detail` itself untouched. `message` is
 * copied whenever it is an own key of `detail`, `''` included, so a cleared
 * message clears the top-level copy too. A no-op (returns
 * `delta` unchanged) when `delta.detail` is absent. Called once per delta,
 * inside `mergeAgentDelta` and `foldCompactedDelta` (§7).
 */
function promoteDetailFields(delta: Partial<Agent>): Partial<Agent> {
  const detail = delta.detail;
  if (!detail) return delta;
  const promoted: Partial<Agent> = { ...delta };
  // An own `message` key is copied even when it is '' (ptone/scion#4415):
  // the hub sends an explicit empty message when the agent's status message
  // clears, and the top-level copy must clear with it.
  if (Object.prototype.hasOwnProperty.call(detail, 'message')) {
    (promoted as Record<string, unknown>).message = detail.message;
  }
  if (detail.currentTurns !== undefined) {
    (promoted as Record<string, unknown>).currentTurns = detail.currentTurns;
  }
  if (detail.currentModelCalls !== undefined) {
    (promoted as Record<string, unknown>).currentModelCalls = detail.currentModelCalls;
  }
  if (detail.startedAt) {
    (promoted as Record<string, unknown>).startedAt = detail.startedAt;
  }
  return promoted;
}

/**
 * Merge a delta into a base `Agent`: sticky-activity preservation, detail
 * field promotion, and capability preservation when the delta omits them
 * (§7). The one place every delta — live, or replayed from a compacted
 * buffer/epoch entry — actually gets applied; buffered and epoch deltas are
 * equal to sequential application precisely because they reduce to a call
 * here (see `CompactedDelta`'s doc comment for how that reduction stays
 * exact without keeping every raw delta around).
 *
 * `skipPromote` is for `applyCompactedDelta` only: a `CompactedDelta`'s
 * `fields` already has every delta's detail fields promoted, one at a time,
 * as it was folded in (`foldCompactedDelta`). Promoting again here, from
 * `fields.detail` (the *last* raw detail object in the run), would
 * overwrite an already-correct, later top-level field with a stale one.
 */
function mergeAgentDelta(
  base: Agent,
  rawDelta: Partial<Agent>,
  agentId: string,
  options?: { skipPromote?: boolean; skipDeletionCanForceDeleteInherit?: boolean }
): Agent {
  let delta: Partial<Agent> = { ...rawDelta };

  // Preserve sticky activities while staying in the running phase: if the
  // incoming activity is working/empty and both base and target phases allow
  // stickiness, keep the existing value. Leaving or entering a non-running
  // phase (such as suspend or resume) lets '' / 'working' clear it.
  const incomingActivity = delta.activity as string | undefined;
  const effectiveNextPhase = Object.prototype.hasOwnProperty.call(delta, 'phase')
    ? delta.phase
    : base.phase;
  if (
    incomingActivity !== undefined &&
    (incomingActivity === 'working' || incomingActivity === '') &&
    phaseAllowsSticky(base.phase) &&
    phaseAllowsSticky(effectiveNextPhase) &&
    base.activity &&
    STICKY_ACTIVITIES.has(base.activity)
  ) {
    delete delta.activity;
  }
  // Promote detail fields from SSE detail to top-level agent
  if (!options?.skipPromote) {
    delta = promoteDetailFields(delta);
  }
  // Ensure id is always set
  const updated = { ...base, ...delta, id: agentId };
  // Preserve _capabilities from existing state when the delta doesn't
  // provide valid capabilities (SSE status deltas typically omit them).
  if (!delta._capabilities && base._capabilities) {
    updated._capabilities = base._capabilities;
  }
  // Preserve deletion.canForceDelete when an SSE status delta omits it:
  // SSE payloads never carry per-caller permission bits, and held rows
  // republish on hold and across held -> deleting -> held retry ticks.
  if (
    !options?.skipDeletionCanForceDeleteInherit &&
    delta.deletion &&
    delta.deletion.canForceDelete === undefined &&
    base.deletion?.canForceDelete !== undefined
  ) {
    updated.deletion = { ...delta.deletion, canForceDelete: base.deletion.canForceDelete };
  }
  return updated;
}

/**
 * O(1)-per-ID summary of an ordered run of raw deltas for an ID that has no
 * real base yet — buffered (§7) or recorded into an open seed epoch (§8).
 * `applyCompactedDelta(base, acc, id)` always equals replaying the original
 * deltas one at a time through `mergeAgentDelta`, for *any* `base` supplied
 * later, which is why folding deltas into this instead of keeping the raw
 * list is safe: a long-lived off-page agent emits status events
 * indefinitely while still unknown to `state.agents` (that is what
 * `dirty.unknown` exists for), so an append-only list would grow without
 * bound.
 *
 * `fields` covers every field except `activity`. Each delta is promoted
 * via `promoteDetailFields` before folding, so `applyCompactedDelta`
 * replays `fields` with `skipPromote`. Promoting again would re-derive
 * top-level fields from the last raw `detail` and overwrite later values.
 * The one exception is `_capabilities`:
 * `mergeAgentDelta` keeps the base's truthy value when a delta's own is
 * falsy (`null`/absent), so folding must apply that same rule against the
 * accumulator's current value, not just overwrite it — see
 * `foldCompactedDelta`/`composeCompactedDeltas`. Every other field never
 * depends on what `base` turns out to be, so folding it eagerly, in
 * arrival order, is exact — including an explicit `undefined` on a field
 * other than `activity`, which plain object spread already clears to
 * `undefined` at every step, live or compacted, with no special handling.
 *
 * `activity` is the one field whose resolved value *can* depend on
 * `base.activity`'s stickiness — but only up to the first delta in the run
 * that sets it to something other than `working` or `''` ("unlocking"):
 * that includes an explicit `activity: undefined`, since `mergeAgentDelta`
 * never suppresses a missing/`undefined` incoming activity either, so it
 * always clears straight through to `undefined`, independent of the base,
 * same as any other concrete unlocking value. `mergeAgentDelta`'s
 * suppression check only ever fires for an incoming `working`/`''`, and
 * only when the *current* activity is sticky, so once an unlocking delta
 * sets a value (`undefined` included), every later step's suppression
 * check uses that value (or whatever has replaced it since) — never
 * `base.activity` again. From that point on the result is base-independent
 * and can be resolved immediately. Before the first unlock, `pending` holds
 * the most recent `working`/`''` activity seen so far, or `undefined` if no
 * delta has touched `activity` at all yet (in which case `base.activity`
 * must pass through untouched — see `applyCompactedDelta`). After the
 * first unlock, `value` holds the current resolved activity (`undefined`
 * included), updated the same way on every subsequent delta, now using
 * `value` itself (not `base.activity`) as the thing a `working`/`''` delta
 * might be suppressed by.
 */
interface StickyStateEntry {
  phaseAllows: boolean;
  activity: { fromBase: true } | { fromBase: false; value: unknown };
}

type StickyStateTable = [StickyStateEntry, StickyStateEntry, StickyStateEntry, StickyStateEntry];

interface CompactedDelta {
  fields: Partial<Agent>;
  /**
   * True when an explicit `deletion: null` was folded in and no subsequent
   * delta supplied an explicit `deletion.canForceDelete`, so applying this
   * run to a base must not inherit `base.deletion.canForceDelete`.
   */
  deletionCleared: boolean;
  /**
   * 4-entry transition table indexed by `(phaseAllowsSticky(base.phase) ? 2 : 0) |
   * (baseActSticky ? 1 : 0)`, making `CompactedDelta` an exact monoid for
   * phase-aware sticky-activity suppression under both forward folding and
   * associative composition (`composeCompactedDeltas`).
   */
  table: StickyStateTable;
}

function emptyCompactedDelta(): CompactedDelta {
  return {
    fields: {},
    deletionCleared: false,
    table: [
      { phaseAllows: false, activity: { fromBase: true } },
      { phaseAllows: false, activity: { fromBase: true } },
      { phaseAllows: true, activity: { fromBase: true } },
      { phaseAllows: true, activity: { fromBase: true } },
    ],
  };
}

/**
 * Fold `a`'s accumulated `_capabilities` back in when `b`'s own value is
 * falsy (absent/`undefined`/`null`) — the same base-fallback
 * `mergeAgentDelta` applies, extended to the accumulator so a falsy value
 * partway through a run can't clobber a truthy one already folded in.
 */
function inheritFalsyCapabilities(fields: Partial<Agent>, prevFields: Partial<Agent>): void {
  if (!fields._capabilities && prevFields._capabilities) {
    fields._capabilities = prevFields._capabilities;
  }
}

/**
 * Carry `prevFields.deletion.canForceDelete` across a non-null `deletion`
 * delta that omits it, matching `mergeAgentDelta`'s carry-over rule.
 */
function inheritDeletionCanForceDelete(fields: Partial<Agent>, prevFields: Partial<Agent>): void {
  if (
    fields.deletion &&
    fields.deletion.canForceDelete === undefined &&
    prevFields.deletion?.canForceDelete !== undefined
  ) {
    fields.deletion = { ...fields.deletion, canForceDelete: prevFields.deletion.canForceDelete };
  }
}

/** Fold one more raw delta, in arrival order, into a compacted accumulator (§7, §8). */
function foldCompactedDelta(acc: CompactedDelta, rawDelta: Partial<Agent>): CompactedDelta {
  const promoted = promoteDetailFields(rawDelta);
  const hasPhase = Object.prototype.hasOwnProperty.call(promoted, 'phase');
  const hasActivity = Object.prototype.hasOwnProperty.call(promoted, 'activity');
  const incoming = (promoted as Record<string, unknown>).activity;
  const rest: Partial<Agent> = { ...promoted };
  delete rest.activity;
  const fields = { ...acc.fields, ...rest };
  inheritFalsyCapabilities(fields, acc.fields);
  inheritDeletionCanForceDelete(fields, acc.fields);
  let deletionCleared = acc.deletionCleared;
  if (Object.prototype.hasOwnProperty.call(rest, 'deletion')) {
    if (rest.deletion === null) {
      deletionCleared = true;
    } else if (rest.deletion && rest.deletion.canForceDelete !== undefined) {
      deletionCleared = false;
    }
  }

  const nextTable = acc.table.map((st, idx): StickyStateEntry => {
    const baseActSticky = Boolean(idx & 1);
    const nextPhaseAllows = hasPhase ? phaseAllowsSticky(promoted.phase) : st.phaseAllows;
    let nextActivity = st.activity;
    if (hasActivity) {
      const curActSticky = st.activity.fromBase
        ? baseActSticky
        : typeof st.activity.value === 'string' && STICKY_ACTIVITIES.has(st.activity.value);
      const suppress =
        (incoming === 'working' || incoming === '') &&
        st.phaseAllows &&
        nextPhaseAllows &&
        curActSticky;
      nextActivity = suppress ? st.activity : { fromBase: false, value: incoming };
    }
    return { phaseAllows: nextPhaseAllows, activity: nextActivity };
  }) as StickyStateTable;

  return { fields, deletionCleared, table: nextTable };
}

/**
 * Compose two compacted accumulators as if every one of `b`'s raw deltas
 * had arrived after every one of `a`'s: `applyCompactedDelta(base,
 * composeCompactedDeltas(a, b), id)` equals applying `a`'s own run to
 * `base` and then `b`'s run to the result, for any `base`. Lets a delta be
 * inserted *before* an already-compacted run — `recordSeedEpochDeltaFirst`
 * — without needing the original raw deltas back.
 */
function composeCompactedDeltas(a: CompactedDelta, b: CompactedDelta): CompactedDelta {
  const fields = { ...a.fields, ...b.fields };
  inheritFalsyCapabilities(fields, a.fields);
  if (!b.deletionCleared) {
    inheritDeletionCanForceDelete(fields, a.fields);
  }
  const deletionCleared =
    b.deletionCleared ||
    (a.deletionCleared && !(b.fields.deletion && b.fields.deletion.canForceDelete !== undefined));

  const nextTable = a.table.map((afterA, idx): StickyStateEntry => {
    const baseActSticky = Boolean(idx & 1);
    const actStickyAfterA = afterA.activity.fromBase
      ? baseActSticky
      : typeof afterA.activity.value === 'string' && STICKY_ACTIVITIES.has(afterA.activity.value);
    const midIdx = ((afterA.phaseAllows ? 2 : 0) | (actStickyAfterA ? 1 : 0)) as 0 | 1 | 2 | 3;
    const afterB = b.table[midIdx];
    return {
      phaseAllows: afterB.phaseAllows,
      activity: afterB.activity.fromBase ? afterA.activity : afterB.activity,
    };
  }) as StickyStateTable;

  return { fields, deletionCleared, table: nextTable };
}

/** Apply a compacted accumulator to a real base, through `mergeAgentDelta` (§7, §8). */
function applyCompactedDelta(base: Agent, acc: CompactedDelta, agentId: string): Agent {
  const idx = ((phaseAllowsSticky(base.phase) ? 2 : 0) |
    (base.activity && STICKY_ACTIVITIES.has(base.activity) ? 1 : 0)) as 0 | 1 | 2 | 3;
  const resolved = acc.table[idx];
  // `fields` was already promoted per delta as it was folded in (see
  // CompactedDelta's doc comment) — promoting again here from the last raw
  // `detail` object would overwrite an already-correct later top-level
  // field with a stale one.
  const updated = mergeAgentDelta(base, acc.fields, agentId, {
    skipPromote: true,
    skipDeletionCanForceDeleteInherit: acc.deletionCleared,
  });
  if (!resolved.activity.fromBase) {
    // A resolved `undefined` (an explicit `activity: undefined` delta) must
    // still become an *own key* set to `undefined` — the same shape
    // `{...base, ...delta}` produces live — for `agentsShallowEqual`.
    (updated as unknown as Record<string, unknown>).activity = resolved.activity.value;
  }
  return updated;
}

/** Subscription scope matches view context */
export type ViewScope =
  | { type: 'dashboard' }
  | { type: 'profile'; userId?: string }
  | { type: 'project'; projectId: string }
  | { type: 'agent-detail'; projectId: string; agentId: string }
  | { type: 'brokers-list' }
  | { type: 'broker-detail'; brokerId: string }
  | { type: 'chat'; spaceIds: string[]; userId: string }
  /**
   * Hub-wide agent feed. Carries agent events from every project the session
   * may read and nothing else: no notifications, no chat, no broker events.
   */
  | { type: 'agent-feed' };

/**
 * Resource a scope-level capability set was computed for.
 *
 * The Hub computes these per resource kind, so a cached set is only a valid
 * answer for the same kind it was computed for.
 */
export type ScopeResource = 'agent' | 'project';

/** Full in-memory state for the current scope */
export interface AppState {
  agents: Map<string, Agent>;
  projects: Map<string, Project>;
  brokers: Map<string, RuntimeBroker>;
  deletedProjectIds: Set<string>;
  deletedAgentIds: Set<string>;
  connected: boolean;
  scope: ViewScope | null;
  /**
   * Scope-level capabilities from the list page's REST response, keyed by
   * the resource they were computed for.
   *
   * Keyed rather than a single slot because agent-scope and project-scope
   * capabilities are different vocabularies computed by different calls
   * (`ComputeScopeCapabilities(..., "agent")` vs `..., "project"`). The Agents
   * and Projects pages declare the same `dashboard` scope, so `setScope`
   * early-returns on a navigation between them and never clears this. With one
   * shared slot the second page read the first page's capabilities and
   * rendered its "New …" button from the wrong answer.
   */
  scopeCapabilities: Map<ScopeResource, import('../shared/types.js').Capabilities>;
}

/** Events dispatched by StateManager */
export type StateEventType =
  | 'agents-updated'
  | 'agents-changed'
  | 'agents-resync'
  | 'dashboard-counts'
  | 'projects-updated'
  | 'brokers-updated'
  | 'connected'
  | 'disconnected'
  | 'sse-paused'
  | 'scope-changed'
  | 'notification-created'
  | 'inbox-changed'
  | 'chat-message-received'
  | 'chat-topic-updated'
  | 'chat-thread-group-updated'
  | 'chat-participant-updated'
  | 'chat-presence-updated'
  | 'chat-typing-received'
  | 'chat-read-state-updated'
  | 'chat-message-edited'
  | 'chat-message-deleted'
  | 'chat-message-reactions'
  | 'chat-dm-promoted'
  | 'chat-dm-lifecycle'
  | 'chat-scheduled-updated'
  | 'chat-stars-updated'
  | 'chat-send-progress'
  | 'decision-updated'
  | 'message-action-updated'
  | 'voice-memory-updated'
  | 'agent-created'
  | 'voice-proactive-wake';

/**
 * Per-ID summary of a delta for an agent not yet known to `state.agents`
 * (§7). Carries only the fields a member index or off-page chip needs;
 * `pendingAgentDeltas` holds the full buffered delta separately.
 */
export interface UnknownAgentDelta {
  phase?: string;
  activity?: string;
  lastActivityEvent?: string;
}

/** Payload of the coalesced `agents-changed` event (§7). */
export interface AgentsChangedDetail {
  upserted: string[];
  deleted: string[];
  unknown: Map<string, UnknownAgentDelta>;
  generation: number;
}

/** Opaque token returned by `beginSeedEpoch`, passed to `seedAgents`/`endSeedEpoch`. */
export type SeedEpochToken = symbol;

export class StateManager extends EventTarget {
  private state: AppState = {
    agents: new Map(),
    projects: new Map(),
    brokers: new Map(),
    deletedProjectIds: new Set(),
    deletedAgentIds: new Set(),
    connected: false,
    scope: null,
    scopeCapabilities: new Map(),
  };

  /**
   * Buffer for status deltas that arrived before the agent's "created" event.
   * When a clone fails quickly, the hub may publish the "status" SSE event
   * (with phase=error) before the "created" event. Without buffering, the
   * status delta would be dropped and the UI would never reflect the error.
   *
   * Each ID's deltas are folded into one `CompactedDelta`, in arrival
   * order, and applied via `applyCompactedDelta` when "created" supplies a
   * base — see that function's doc comment for why folding stays equal to
   * replaying every original delta.
   */
  private pendingAgentDeltas = new Map<string, CompactedDelta>();

  /** Timers that drop a `pendingAgentDeltas` entry 30s after it was last touched (§7). */
  private pendingAgentDeltaTimers = new Map<string, ReturnType<typeof setTimeout>>();

  /** How long an unclaimed buffered delta survives before it is dropped. */
  private static readonly PENDING_DELTA_TTL_MS = 30_000;

  /**
   * Coalescing state accumulated since the last flush (§7). `setScope`
   * discards this outright on an actual scope change; it is never drained
   * into a final flush first.
   */
  private dirty: {
    upserted: Set<string>;
    deleted: Set<string>;
    unknown: Map<string, UnknownAgentDelta>;
  } = {
    upserted: new Set(),
    deleted: new Set(),
    unknown: new Map(),
  };

  /** IDs that received a `created` event since the last flush (§7). */
  private pendingCreatedIds = new Set<string>();

  /** IDs among {@link pendingCreatedIds} whose `created` marked a restore. */
  private pendingRestoredIds = new Set<string>();

  private flushScheduled = false;
  private flushRafHandle: number | null = null;
  private flushTimeoutHandle: ReturnType<typeof setTimeout> | null = null;

  /**
   * Bumped by `setScope` on an actual scope change. Distinguishes deltas,
   * in-flight flush timers and SSE waits that belong to the current scope
   * from ones left over from a previous one (§7, §8).
   */
  private generation = 0;

  /**
   * Whether a live stream was disconnected (or torn down for a user-subject
   * switch) since the last `connected` in this generation (§7).
   */
  private sawDisconnectThisGeneration = false;

  /**
   * The scope generation that is actually live, or `null` if none is.
   * `state.connected` alone is not enough: `setScope` → `SSEClient.connect()`
   * → `disconnect()` (sse-client.ts:326-346) closes the old connection
   * without dispatching `disconnected`, so `state.connected` stays `true`
   * from the previous scope's connection until the new one's `connected`
   * fires. `sseConnected` must not resolve during that gap.
   */
  private connectedGeneration: number | null = null;

  private sseConnectWaiters: Array<{
    generation: number;
    resolve: () => void;
    reject: (err: Error) => void;
  }> = [];

  /**
   * Open seed epochs, keyed by the token handed to the caller (§7, §8).
   * Each epoch's per-ID deltas are folded into a `CompactedDelta`, applied
   * via `applyCompactedDelta` at seed time — see `recordSeedEpochDelta`'s
   * doc comment.
   */
  private seedEpochs = new Map<SeedEpochToken, { deltas: Map<string, CompactedDelta> }>();

  /**
   * "State holds the complete dashboard-scope membership" (§6.3).
   *
   * `full` also promises full `Agent` objects; `compact` promises only
   * membership (and whatever fields the compact projection carries). A
   * consumer that reads full fields from state must check
   * `isAgentSetComplete('full')` specifically — `isAgentSetComplete('compact')`
   * is also true when the flag is `full`, but a `compact` flag alone never
   * promises full fields (R10).
   *
   * Only `setScope` clears this, and only on an actual scope change. Resync,
   * label commits and partial seeds never clear it.
   */
  private completeFlag: 'full' | 'compact' | null = null;
  private completeProjects = false;

  /** Never count a filtered response, single project seed or partial agent page. */
  get dashboardCounts(): { projects?: number; agents?: number; running?: number } {
    if (this.state.scope?.type !== 'dashboard') return {};
    const counts = this.completeProjects ? { projects: this.state.projects.size } : {};
    if (!this.completeFlag) return counts;
    let running = 0;
    for (const agent of this.state.agents.values()) {
      if (isAgentRunning(agent)) running++;
    }
    return { ...counts, agents: this.state.agents.size, running };
  }

  private sseClient = new SSEClient('/events', { kind: 'view' });
  private ssePaused = false;

  /**
   * Current user's ID, set once by the app bootstrap. DM messages, member
   * thread messages and the user's own read-state changes are published on
   * the subscriber-scoped subject `user.<id>.chat.>`, so the client needs
   * to know who it is before it can subscribe to them on every page.
   */
  private currentUserId = '';

  constructor() {
    super();

    // Wire SSE client events to state management
    this.sseClient.addEventListener('update', ((event: CustomEvent<SSEUpdateEvent>) => {
      this.handleUpdate(event.detail);
    }) as EventListener);

    this.sseClient.addEventListener('connected', () => {
      this.state.connected = true;
      this.connectedGeneration = this.generation;
      this.resolveSseConnectWaiters();
      // agents-resync (§7): one per outage, even though `connected` can
      // fire twice per connection (onopen, then the server's own event) and
      // even though setScope's own reconnect goes through this same handler.
      // The first connect after setScope never sets sawDisconnectThisGeneration,
      // so it is not mistaken for a resync.
      if (this.sawDisconnectThisGeneration) {
        this.sawDisconnectThisGeneration = false;
        this.notify('agents-resync');
      }
      this.notify('connected');
    });

    this.sseClient.addEventListener('disconnected', () => {
      this.state.connected = false;
      this.connectedGeneration = null;
      this.sawDisconnectThisGeneration = true;
      this.notify('disconnected');
    });

    this.sseClient.addEventListener('paused', (event) => {
      this.ssePaused = event.detail.paused;
      this.notify('sse-paused');
    });

    this.sseClient.addEventListener('poll-resync', () => {
      this.notify('agents-resync');
    });
  }

  /** Whether live SSE updates are paused due to the per-user stream cap. */
  get isSsePaused(): boolean {
    return this.ssePaused;
  }

  /** Reopen the SSE stream when live updates were paused due to the per-user cap. */
  resumeSseFromPause(): void {
    if (!this.state.scope) return;
    const subjects = this.subjectsForScope(this.state.scope);
    if (subjects.length === 0) return;
    const kind = this.state.scope.type === 'agent-feed' ? 'agent-feed' : 'view';
    this.connectedGeneration = null;
    this.sawDisconnectThisGeneration = true;
    this.sseClient.setKind(kind);
    this.sseClient.connect(subjects);
  }

  /** The signed-in user's id, or '' before it is known. */
  getCurrentUserId(): string {
    return this.currentUserId;
  }

  /**
   * Record the signed-in user so scoped subscriptions can include the
   * per-user notification subject. Called by the app bootstrap once the
   * session user is known.
   *
   * If a scope is already active the SSE connection is reopened, because the
   * subject list computed without a user ID is missing that subscription and
   * the notification tray would never refresh.
   */
  setCurrentUserId(userId: string): void {
    if (this.currentUserId === userId) return;
    this.currentUserId = userId;
    if (this.state.scope) {
      const subjects = this.subjectsForScope(this.state.scope);
      const current = this.sseClient.currentSubjects;
      const unchanged =
        subjects.length === current.length && subjects.every((s, i) => s === current[i]);
      if (subjects.length > 0 && !unchanged) {
        // `sseClient.connect()` tears the previous connection down without a
        // `disconnected` event, so `connectedGeneration` must be reset by hand
        // (same as `setScope`) so `sseConnected()` waits for the new stream.
        // If a stream was already live in this generation, also mark a
        // disconnect so the replacement stream's `connected` event emits
        // `agents-resync` and consumers catch up on events missed in the gap.
        if (this.connectedGeneration === this.generation) {
          this.sawDisconnectThisGeneration = true;
        }
        this.connectedGeneration = null;
        this.sseClient.connect(subjects);
      }
    }
  }

  /**
   * Set the view scope. Closes any existing SSE connection and opens
   * a new one with subjects matching the view context.
   * Called by the router on navigation.
   */
  setScope(scope: ViewScope): void {
    // Skip if scope is unchanged
    if (this.state.scope && this.scopeEquals(this.state.scope, scope)) {
      return;
    }

    this.state.scope = scope;
    // A scope change starts a new load for the readiness marks.
    resetReadinessMarks();

    // Clear state from previous scope
    this.state.agents.clear();
    this.state.projects.clear();
    this.state.brokers.clear();
    this.state.deletedProjectIds.clear();
    this.state.deletedAgentIds.clear();
    this.state.scopeCapabilities.clear();
    for (const timer of this.pendingAgentDeltaTimers.values()) {
      clearTimeout(timer);
    }
    this.pendingAgentDeltaTimers.clear();
    this.pendingAgentDeltas.clear();

    // §7: an actual scope change discards the dirty set outright (no final
    // flush), bumps the generation, invalidates seed-epoch tokens and clears
    // the completeness flag. Nothing here is drained first.
    this.cancelScheduledFlush();
    this.dirty.upserted.clear();
    this.dirty.deleted.clear();
    this.dirty.unknown.clear();
    this.pendingCreatedIds.clear();
    this.pendingRestoredIds.clear();
    this.seedEpochs.clear();
    this.completeFlag = null;
    this.completeProjects = false;
    this.generation++;
    this.sawDisconnectThisGeneration = false;
    // `sseClient.connect()` below tears the previous connection down
    // without a `disconnected` event, so `connectedGeneration` must be
    // reset by hand. `state.connected`/`isConnected` is deliberately left
    // alone: chat-thread.ts:1536 seeds its reconnect catch-up from it, and
    // `sseConnected` never reads it (see its own JSDoc).
    this.connectedGeneration = null;
    this.rejectStaleSseConnectWaiters();

    const subjects = this.subjectsForScope(scope);
    if (subjects.length > 0) {
      const kind = scope.type === 'agent-feed' ? 'agent-feed' : 'view';
      this.sseClient.setKind(kind);
      this.sseClient.connect(subjects);
    }

    this.notify('scope-changed');
  }

  /**
   * Map view scope to event subject patterns.
   * Matches the subscription tiers defined in §12.2.
   * Per-user notification subscriptions (`user.<id>.notification`) are added
   * below so the notification tray shares the single SSE connection rather
   * than opening its own (avoids exhausting the browser's 6-connection-per-origin
   * HTTP/1.1 limit).
   */
  private subjectsForScope(scope: ViewScope): string[] {
    // The agent feed is a dedicated connection for agent rows only; it must
    // not duplicate the notification subscription the view connection holds.
    if (scope.type === 'agent-feed') return ['project.*.agent.>'];
    const subs = ((): string[] => {
      switch (scope.type) {
        case 'dashboard':
          return ['project.>'];

        case 'profile': {
          const profileSubs = ['project.>'];
          const profileUid = scope.userId || this.currentUserId;
          if (profileUid) {
            profileSubs.push(`user.${profileUid}.chat.>`);
          }
          return profileSubs;
        }

        case 'project':
          return [`project.${scope.projectId}.>`];

        case 'agent-detail':
          return [`project.${scope.projectId}.>`, `agent.${scope.agentId}.>`];

        case 'brokers-list':
          return ['broker.>'];

        case 'broker-detail':
          return ['broker.>'];

        case 'chat': {
          const chatSubs: string[] = [];
          for (const spaceId of scope.spaceIds) {
            chatSubs.push(`project.${spaceId}.chat.>`);
            // Also subscribe to project-level agent events for the members sidebar
            chatSubs.push(`project.${spaceId}.agent.>`);
          }
          chatSubs.push(`user.${scope.userId}.chat.>`);
          return chatSubs;
        }
      }
    })();

    // DM messages and read-state changes arrive on the caller's own chat
    // subject, which the server authorizes against the session user. It is
    // added in every scope, not just chat: a DM must still raise a popup and
    // move the unread badge while the user is looking at the agent list.
    // The same subject also carries DM typing, edit and delete events; pages
    // without a chat view have no listener for those and ignore them.
    //
    // The subscriber-scoped notification subject carries all bell rows
    // addressed to this user. The chat subject's `chat.>` does not cover it:
    // `notification` is not under `chat`. It is added in every scope so the
    // bell receives updates live.
    const userId =
      this.currentUserId ||
      (scope.type === 'chat' ? scope.userId : '') ||
      (scope.type === 'profile' ? scope.userId || '' : '');
    if (userId) {
      for (const s of [
        'chat.>',
        'notification',
        'inbox',
        'send-progress',
        'voice.memory',
        'voice.proactive',
      ]) {
        const sub = `user.${userId}.${s}`;
        if (!subs.includes(sub)) subs.push(sub);
      }
    }
    return subs;
  }

  private scopeEquals(a: ViewScope, b: ViewScope): boolean {
    if (a.type !== b.type) return false;
    if (a.type === 'dashboard' && b.type === 'dashboard') return true;
    if (a.type === 'profile' && b.type === 'profile') {
      return (a.userId || '') === (b.userId || '');
    }
    if (a.type === 'agent-feed' && b.type === 'agent-feed') return true;
    if (a.type === 'brokers-list' && b.type === 'brokers-list') return true;
    if (a.type === 'broker-detail' && b.type === 'broker-detail') return a.brokerId === b.brokerId;
    if (a.type === 'project' && b.type === 'project') return a.projectId === b.projectId;
    if (a.type === 'agent-detail' && b.type === 'agent-detail') {
      return a.projectId === b.projectId && a.agentId === b.agentId;
    }
    if (a.type === 'chat' && b.type === 'chat') {
      return (
        a.userId === b.userId &&
        a.spaceIds.length === b.spaceIds.length &&
        a.spaceIds.every((id, i) => id === b.spaceIds[i])
      );
    }
    return false;
  }

  /**
   * Handle delta updates from SSE.
   * The server sends events with structure: { subject: string, data: unknown }
   * Subject format follows the event schema in §12.3.
   */
  private handleUpdate(update: SSEUpdateEvent): void {
    const { subject, data } = update;
    const parts = subject.split('.');

    // User-scoped notifications, send-progress, inbox, and voice.memory invalidations.
    // Kept outside user.{userId}.chat.> so older web bundles never treat them
    // as chat-message refresh hints.
    if (parts[0] === 'user') {
      const ev: StateEventType | null =
        parts.length === 3
          ? parts[2] === 'notification'
            ? 'notification-created'
            : parts[2] === 'send-progress'
              ? 'chat-send-progress'
              : parts[2] === 'inbox'
                ? 'inbox-changed'
                : null
          : parts.length === 4 && parts[2] === 'voice' && parts[3] === 'memory'
            ? 'voice-memory-updated'
            : null;
      if (ev) {
        this.notifyWithData(ev, data);
        return;
      }
    }

    // User-scoped Voice Mode proactive wake hints: user.{userId}.voice.proactive.
    if (
      parts[0] === 'user' &&
      parts.length === 4 &&
      parts[2] === 'voice' &&
      parts[3] === 'proactive'
    ) {
      this.notifyWithData('voice-proactive-wake', data);
      return;
    }

    // User-scoped chat events: user.{userId}.chat.{dm|typing|scheduled|stars|decision.updated|message.edited|message.deleted}
    if (parts[0] === 'user' && parts.length >= 4 && parts[2] === 'chat') {
      // Human-to-human DMs have no project, so their typing events arrive on
      // the user-scoped subject rather than project.{id}.chat.typing.
      if (parts[3] === 'dm' && parts.length >= 5 && parts[4] === 'promoted') {
        this.notifyWithData('chat-dm-promoted', data);
      } else if (parts[3] === 'dm' && parts.length >= 5 && parts[4] === 'lifecycle') {
        this.notifyWithData('chat-dm-lifecycle', data);
      } else if (parts[3] === 'scheduled') {
        // The user's own scheduled messages (sender-only; never a message).
        this.notifyWithData('chat-scheduled-updated', data);
      } else if (parts[3] === 'stars') {
        // The user's own starred messages changed: a content-free
        // invalidation (owner-only; never a message). Refetch over REST.
        this.notifyWithData('chat-stars-updated', data);
      } else if (parts[3] === 'typing') {
        this.notifyWithData('chat-typing-received', data);
      } else if (parts[3] === 'read-state') {
        // A DM peer advanced their read watermark — drives the "seen" tick.
        this.notifyWithData('chat-read-state-updated', data);
      } else if (parts[3] === 'decision') {
        // user.{userId}.chat.decision.updated: a DM decision changed state.
        if (parts[4] === 'updated') this.notifyWithData('decision-updated', data);
      } else if (parts[3] === 'message' && parts.length >= 5) {
        // Phase-3: user-scoped message.edited / message.deleted / message.reactions for DMs.
        const subType = parts[4];
        if (subType === 'edited') {
          this.notifyWithData('chat-message-edited', data);
        } else if (subType === 'deleted') {
          this.notifyWithData('chat-message-deleted', data);
        } else if (subType === 'reactions') {
          this.notifyWithData('chat-message-reactions', data);
        }
      } else if (parts.length >= 5 && parts[4] === 'updated') {
        // user.{userId}.chat.<kind>.updated: a kind-agnostic message-action card updated.
        this.notifyWithData('message-action-updated', {
          ...(data as Record<string, unknown>),
          kind: parts[3],
        });
      } else {
        // Defense in depth: hub-minted reaction/notice rows never render as
        // chat bubbles and must not dispatch chat-message-received.
        const msgType = (data as Record<string, unknown> | null)?.type;
        if (msgType === 'reaction' || msgType === 'reaction-notice') {
          return;
        }
        // Marked as addressed to this user: only conversations the user
        // takes part in are published on their own subject.
        this.notifyWithData('chat-message-received', {
          ...(data as Record<string, unknown>),
          deliveredToUser: true,
        });
      }
      return;
    }

    // Broker-scoped events: broker.{brokerId}.{eventType}
    if (parts[0] === 'broker' && parts.length >= 3) {
      const brokerId = parts[1];
      const eventType = parts[2];
      this.handleBrokerEvent(brokerId, eventType, data);
      return;
    }

    // Agent-scoped events: agent.{agentId}.{eventType}
    if (parts[0] === 'agent' && parts.length >= 3) {
      const agentId = parts[1];
      const eventType = parts[2];
      this.handleAgentEvent(agentId, eventType, data);
      return;
    }

    // Project-scoped events
    if (parts[0] === 'project' && parts.length >= 3) {
      const projectId = parts[1];

      // Project agent events: project.{projectId}.agent.{eventType}
      if (parts[2] === 'agent' && parts.length >= 4) {
        const eventType = parts[3];
        const agentData = data as Record<string, unknown>;
        const agentId = agentData.agentId as string;
        if (agentId) {
          this.handleAgentEvent(agentId, eventType, data);
        }
        return;
      }

      // Project broker events: project.{projectId}.broker.{eventType}
      if (parts[2] === 'broker') {
        // Broker events don't affect agent/project state maps currently
        return;
      }

      // Chat events: project.{projectId}.chat.{eventType}[.{subType}]
      if (parts[2] === 'chat' && parts.length >= 4) {
        const chatEventType = parts[3];
        // Include projectId and the SSE payload so consumers can filter by conversation
        const chatDetail = { projectId, ...(data as Record<string, unknown>) };
        if (chatEventType === 'message' && parts.length >= 5) {
          // Phase-3: message.edited / message.deleted / message.reactions
          const subType = parts[4];
          if (subType === 'edited') {
            this.notifyWithData('chat-message-edited', chatDetail);
          } else if (subType === 'deleted') {
            this.notifyWithData('chat-message-deleted', chatDetail);
          } else if (subType === 'reactions') {
            this.notifyWithData('chat-message-reactions', chatDetail);
          }
          return;
        }
        if (chatEventType === 'decision') {
          // project.{projectId}.chat.decision.updated: a thread decision changed state.
          if (parts[4] === 'updated') this.notifyWithData('decision-updated', chatDetail);
          return;
        }
        if (chatEventType === 'message') {
          // Defense in depth: drop hub-minted reaction/notice rows on message events.
          const msgType = (data as Record<string, unknown> | null)?.type;
          if (msgType === 'reaction' || msgType === 'reaction-notice') {
            return;
          }
          this.notifyWithData('chat-message-received', chatDetail);
        } else if (chatEventType === 'topic') {
          this.notifyWithData('chat-topic-updated', chatDetail);
        } else if (chatEventType === 'thread_group') {
          // Project thread groups (ptone/scion#4424): {action, group}.
          this.notifyWithData('chat-thread-group-updated', chatDetail);
        } else if (chatEventType === 'participant') {
          // Group conversation participant changes: {conversationId, projectId, topicKey?, principalKind, principalId, action}.
          this.notifyWithData('chat-participant-updated', chatDetail);
        } else if (chatEventType === 'presence') {
          this.notifyWithData('chat-presence-updated', chatDetail);
        } else if (chatEventType === 'typing') {
          this.notifyWithData('chat-typing-received', chatDetail);
        } else if (parts.length >= 5 && parts[4] === 'updated') {
          // project.{projectId}.chat.<kind>.updated: a kind-agnostic message-action card updated.
          this.notifyWithData('message-action-updated', {
            ...chatDetail,
            kind: chatEventType,
          });
        }
        return;
      }

      // User-targeted message events: project.{projectId}.user.{userId}.
      // Nothing consumes these any more; stop them reaching the project
      // metadata handler below.
      if (parts[2] === 'user') {
        return;
      }

      // Project metadata events: project.{projectId}.updated or project.*.summary
      this.handleProjectEvent(projectId, parts[2], data);
    }
  }

  private handleAgentEvent(agentId: string, eventType: string, data: unknown): void {
    // `agent.{id}.message` carries a chat message payload, not an agent
    // delta. Message views read the agent messages stream instead.
    if (eventType === 'message') {
      return;
    }

    if (eventType === 'deleted') {
      this.state.agents.delete(agentId);
      this.state.deletedAgentIds.add(agentId);
      this.clearPendingAgentDelta(agentId);
      // Drop pre-delete deltas from open seed epochs so a later restore in
      // the same epoch does not fold post-restore state on top of them.
      for (const epoch of this.seedEpochs.values()) {
        epoch.deltas.delete(agentId);
      }
      this.dirty.upserted.delete(agentId);
      this.dirty.unknown.delete(agentId);
      this.pendingCreatedIds.delete(agentId);
      this.pendingRestoredIds.delete(agentId);
      this.dirty.deleted.add(agentId);
      this.scheduleFlush();
      return;
    }

    if (eventType === 'ports') {
      // Ports carry only exposedPorts, and there is nothing sensible to
      // buffer for an agent state does not know about yet — unlike a status
      // delta, a stale port list is never a race worth preserving.
      const portsData = data as { ports: ExposedPort[] };
      const existing = this.state.agents.get(agentId);
      if (!existing) {
        return;
      }
      const exposedPorts = portsData.ports ?? [];
      // Record into any open seed epoch regardless of whether this changes
      // live state: a REST row a later seedAgents replays against can carry
      // an older exposedPorts than live state even when this particular
      // delta was a no-op against it.
      this.recordSeedEpochDelta(agentId, { exposedPorts });
      const updated = { ...existing, exposedPorts } as Agent;
      if (agentsShallowEqual(existing, updated)) {
        return;
      }
      this.state.agents.set(agentId, updated);
      this.dirty.upserted.add(agentId);
      this.scheduleFlush();
      return;
    }

    // A `created` for a tombstoned ID is stale unless it is marked as a
    // restore. The hub never publishes an unmarked `created` for a deleted
    // or delete-claimed agent (ptone/scion#2972), but an older `created`
    // can still be delivered after the `deleted` that removed the agent
    // (e.g. replayed by a lagging hub instance after an SSE reconnect).
    // Drop it like any other late delta, so it cannot re-add the agent
    // (ptone/scion#2886). A new agent with the same *name* has a new ID
    // and is unaffected.
    //
    // A restore of a soft-deleted agent reuses its ID, and its `created`
    // carries `restoredAt` (ptone/scion#2951): that one clears the
    // tombstone and re-adds the agent. Known limit: a stale *restore*
    // `created` replayed after a later `deleted` would still re-add it;
    // closing that needs SSE replay ordering (Last-Event-ID), out of scope.
    if (eventType === 'created' && this.state.deletedAgentIds.has(agentId)) {
      const restoredAt = (data as { restoredAt?: unknown } | null)?.restoredAt;
      if (typeof restoredAt !== 'string' || restoredAt === '') {
        return;
      }
      this.state.deletedAgentIds.delete(agentId);
      this.dirty.deleted.delete(agentId);
    }
    let restored = false;
    if (eventType === 'created' && data && typeof data === 'object' && 'restoredAt' in data) {
      const restoredAt = (data as { restoredAt?: unknown }).restoredAt;
      restored = typeof restoredAt === 'string' && restoredAt !== '';
      // Event metadata, not an agent field.
      const rest = { ...(data as Record<string, unknown>) };
      delete rest.restoredAt;
      data = rest;
    }

    const existing = this.state.agents.get(agentId);
    if (!existing && eventType !== 'created') {
      // A status delta racing a delete for the same ID (the hub can publish
      // both concurrently) must not resurrect a tombstoned ID as "unknown".
      // Drop it outright: no buffer, no dirty.unknown, no flush. Without
      // this, one `agents-changed` could report the same ID in both
      // `deleted` and `unknown`, and a P1c member index reading `unknown`
      // as "something new happened off-page" would count a phantom agent.
      if (this.state.deletedAgentIds.has(agentId)) {
        return;
      }
      // Agent not yet in state. Buffer the delta so it can be applied when
      // the "created" event arrives (a status update, e.g. clone error, can
      // arrive before "created" due to concurrent SSE publishing), and
      // record it in dirty.unknown so it surfaces at the next flush (§7).
      const delta = data as Partial<Agent>;
      this.bufferAgentDelta(agentId, delta);
      this.recordUnknownDirty(agentId, delta);
      // Also record it into any open seed epoch. A REST snapshot seeded
      // mid-epoch for this same ID must not clobber this delta — see
      // seedAgents, which applies it through applyCompactedDelta once the
      // snapshot gives it a base to merge against.
      this.recordSeedEpochDelta(agentId, delta);
      this.scheduleFlush();
      return;
    }
    const base = existing || ({} as Agent);

    // For "created" events, apply any deltas buffered while the ID was
    // unknown on top — still AFTER the created snapshot, so a buffered
    // status update (like phase=error) takes precedence, exactly as
    // before. `pending` is already a `CompactedDelta`, so one
    // `applyCompactedDelta` call reproduces replaying every original
    // buffered delta in order (see that function's doc comment).
    let updated = mergeAgentDelta(base, data as Partial<Agent>, agentId);
    let pending: CompactedDelta | undefined;
    if (eventType === 'created') {
      pending = this.pendingAgentDeltas.get(agentId);
      this.clearPendingAgentDelta(agentId);
      if (pending) {
        updated = applyCompactedDelta(updated, pending, agentId);
      }
    }

    // Record into any open seed epoch regardless of whether this merge
    // changed live state: a REST snapshot a later `seedAgents` replays
    // against can be older than live state even when this particular delta
    // was a no-op against it, and a delta skipped here would be a gap
    // `seedAgents` could never close.
    if (pending) {
      // `pending` holds the full compacted run buffered while the agent was
      // unknown, including any deltas that arrived before an open epoch began.
      // Compose this event's own raw delta *before* `pending` so a later
      // seed-time replay sees the same order live application just used:
      // created, then every buffered delta.
      this.recordSeedEpochDeltaFirst(agentId, data as Partial<Agent>, pending);
    } else {
      this.recordSeedEpochDelta(agentId, data as Partial<Agent>);
    }

    // §7: a merge that changes nothing (by value; `detail`/`exposedPorts`
    // compared field-by-field) is a no-op — no mutation, no dirty entry, no
    // flush. A "created" event still signals agent-created below even when
    // its content happens to match what state already holds.
    const changed = !existing || !agentsShallowEqual(existing, updated);
    if (changed) {
      this.state.agents.set(agentId, updated);
      this.dirty.upserted.add(agentId);
      this.dirty.unknown.delete(agentId);
    }
    if (eventType === 'created') {
      // A legitimate SSE creation for this ID. Signalled separately from
      // agents-changed so consumers that suppress re-adding a
      // server-omitted agent (see chat.ts loop guard) know the suppression
      // no longer applies to this ID.
      this.pendingCreatedIds.add(agentId);
      if (restored) this.pendingRestoredIds.add(agentId);
    }
    if (changed || eventType === 'created') {
      this.scheduleFlush();
    }
  }

  /**
   * Buffer a delta for an agent not yet known to state, refreshing its 30s
   * TTL (§7). Folded into a `CompactedDelta` as it arrives and applied, once
   * "created" supplies a base, via `applyCompactedDelta` — see that type's
   * doc comment for why folding stays O(1) per ID without losing anything a
   * raw, unbounded list of every delta would have kept.
   *
   * The same raw delta is also recorded into every currently open seed
   * epoch (`recordSeedEpochDelta`, called by `handleAgentEvent` right after
   * this), so each epoch accumulates its own copy of whatever is buffered
   * here. The expiry timer below must keep those copies in sync: without
   * it, a drain whose epoch is still open 30s later would replay, at seed
   * time, a delta `pendingAgentDeltas` has already dropped — live state and
   * the seeded state would disagree about an ID that was never resolved by
   * a "created" or "deleted" event (see the timer callback below).
   *
   * This timer is meant to outlive only the *unknown* phase for `agentId`:
   * `seedAgents` clears it (via `clearPendingAgentDelta`) as soon as any
   * seed — tokened or not — makes the ID known, exactly like `created`/
   * `deleted` do, so it should never actually fire once `state.agents` has
   * the ID. The callback still guards its epoch purge with that check,
   * because epoch entries recorded after the ID became known share the
   * same per-ID slot as the original buffered entry, and must not be wiped
   * just because this now-stale timer still happened to be live.
   */
  private bufferAgentDelta(agentId: string, delta: Partial<Agent>): void {
    const prev = this.pendingAgentDeltas.get(agentId) ?? emptyCompactedDelta();
    this.pendingAgentDeltas.set(agentId, foldCompactedDelta(prev, delta));

    const prevTimer = this.pendingAgentDeltaTimers.get(agentId);
    if (prevTimer !== undefined) {
      clearTimeout(prevTimer);
    }
    const timer = setTimeout(() => {
      this.pendingAgentDeltas.delete(agentId);
      this.pendingAgentDeltaTimers.delete(agentId);
      // Defense in depth only; see this function's doc comment for why
      // reaching this with a known `agentId` is unexpected.
      if (this.state.agents.has(agentId)) return;
      // Drop this ID's recorded entry from every still-open seed epoch too
      // (§7): see this function's doc comment for why.
      for (const epoch of this.seedEpochs.values()) {
        epoch.deltas.delete(agentId);
      }
    }, StateManager.PENDING_DELTA_TTL_MS);
    this.pendingAgentDeltaTimers.set(agentId, timer);
  }

  /** Drop a buffered delta and its expiry timer, e.g. once "created" or "deleted" resolves it. */
  private clearPendingAgentDelta(agentId: string): void {
    this.pendingAgentDeltas.delete(agentId);
    const timer = this.pendingAgentDeltaTimers.get(agentId);
    if (timer !== undefined) {
      clearTimeout(timer);
      this.pendingAgentDeltaTimers.delete(agentId);
    }
  }

  /** Record (last-value-wins, per field) the delta for an ID still unknown to state.agents. */
  private recordUnknownDirty(agentId: string, delta: Partial<Agent>): void {
    const existing = this.dirty.unknown.get(agentId) ?? {};
    const next: UnknownAgentDelta = { ...existing };
    if (delta.phase !== undefined) next.phase = delta.phase;
    if (delta.activity !== undefined) next.activity = delta.activity;
    if (delta.lastActivityEvent !== undefined) next.lastActivityEvent = delta.lastActivityEvent;
    this.dirty.unknown.set(agentId, next);
  }

  /**
   * Record a delta into every open seed epoch (§7, §8), folded into that
   * ID's `CompactedDelta` in arrival order. `seedAgents` applies the result
   * via `applyCompactedDelta` once the REST snapshot provides a base — the
   * same relationship `pendingAgentDeltas` has to a `created` event's base.
   * An epoch's entries live for one drain only (`seedAgents`/`endSeedEpoch`
   * closes it), so unlike `pendingAgentDeltas` there is no long-lived growth
   * concern here to fold for memory's sake — folding is still required for
   * correctness, since `CompactedDelta` is how any multi-delta run is kept
   * equal to sequential application at all.
   *
   * Called regardless of whether the delta changed `state.agents`: a REST
   * snapshot can be older than live state even when a given delta was a
   * no-op against it, and a skipped delta would be a gap `seedAgents` can
   * never close later.
   *
   * Called from two places: the known-agent/created merge path (this
   * event's own raw delta — `handleAgentEvent` uses
   * `recordSeedEpochDeltaFirst` instead when a `created` event also drains
   * a non-empty `pendingAgentDeltas` entry for the same ID), and the
   * unknown-ID buffering branch, with the same raw delta
   * `bufferAgentDelta` buffers.
   */
  private recordSeedEpochDelta(agentId: string, delta: Partial<Agent>): void {
    if (this.seedEpochs.size === 0) return;
    for (const epoch of this.seedEpochs.values()) {
      const prev = epoch.deltas.get(agentId) ?? emptyCompactedDelta();
      epoch.deltas.set(agentId, foldCompactedDelta(prev, delta));
    }
  }

  /**
   * Like `recordSeedEpochDelta`, but composes `delta` *before* `pending`
   * (`composeCompactedDeltas` — see its doc comment). Used only by
   * `handleAgentEvent`'s created branch when draining a non-empty
   * `pendingAgentDeltas` entry: `pending` holds the complete compacted run
   * buffered while the agent was unknown (including deltas that arrived
   * before an open epoch began), so composing `delta` before `pending`
   * matches the exact order live application just used — created, then each
   * buffered delta.
   */
  private recordSeedEpochDeltaFirst(
    agentId: string,
    delta: Partial<Agent>,
    pending: CompactedDelta
  ): void {
    if (this.seedEpochs.size === 0) return;
    const combined = composeCompactedDeltas(
      foldCompactedDelta(emptyCompactedDelta(), delta),
      pending
    );
    for (const epoch of this.seedEpochs.values()) {
      epoch.deltas.set(agentId, combined);
    }
  }

  private handleProjectEvent(projectId: string, eventType: string, data: unknown): void {
    if (eventType === 'deleted') {
      this.state.projects.delete(projectId);
      this.state.deletedProjectIds.add(projectId);
    } else if (eventType === 'summary') {
      // Dashboard summary event: project.*.summary
      const summaryData = data as Partial<Project> & { projectId?: string };
      const id = summaryData.projectId || projectId;
      const existing = this.state.projects.get(id) || ({} as Project);
      const updated = { ...existing, ...summaryData, id };
      if (!summaryData._capabilities && existing._capabilities) {
        updated._capabilities = existing._capabilities;
      }
      this.state.projects.set(id, updated);
    } else {
      // Project lifecycle events: created, updated
      const projectData = data as Partial<Project> & { projectId?: string };
      const id = projectData.projectId || projectId;
      // A project re-created with a previously deleted ID is live again:
      // clear its tombstone, as the agent path does for a restore, so
      // consumers that skip deleted IDs (the projects page merge) keep it
      // (ptone/scion#5332). Only `created` clears it: an `updated` can be a
      // late delta for the deleted project.
      if (eventType === 'created') {
        this.state.deletedProjectIds.delete(id);
      }
      const existing = this.state.projects.get(id) || ({} as Project);
      const updated = { ...existing, ...projectData, id };
      if (!projectData._capabilities && existing._capabilities) {
        updated._capabilities = existing._capabilities;
      }
      this.state.projects.set(id, updated);
    }
    this.notify('projects-updated');
  }

  private handleBrokerEvent(brokerId: string, eventType: string, data: unknown): void {
    if (eventType === 'deleted') {
      this.state.brokers.delete(brokerId);
    } else {
      // Merge delta into existing broker state
      const existing = this.state.brokers.get(brokerId) || ({} as RuntimeBroker);
      const delta = data as Partial<RuntimeBroker>;
      // Map brokerId field from event payload to id
      const id = ((delta as Record<string, unknown>).brokerId as string) || brokerId;
      const updated = { ...existing, ...delta, id };
      this.state.brokers.set(id, updated);
    }
    this.notify('brokers-updated');
  }

  private notify(event: StateEventType): void {
    this.dispatchEvent(new CustomEvent(event, { detail: this.state }));
  }

  /** Dispatch an event with additional SSE payload data for consumer filtering. */
  private notifyWithData(event: StateEventType, data: unknown): void {
    this.dispatchEvent(new CustomEvent(event, { detail: { state: this.state, data } }));
  }

  /**
   * Schedule a coalesced flush: one per `requestAnimationFrame`, or after
   * 100ms if no frame arrives (a hidden tab throttles rAF) (§7). Whichever
   * fires first performs the flush and cancels the other.
   */
  private scheduleFlush(): void {
    if (this.flushScheduled) return;
    this.flushScheduled = true;

    if (typeof requestAnimationFrame === 'function') {
      this.flushRafHandle = requestAnimationFrame(() => this.flush());
    }
    this.flushTimeoutHandle = setTimeout(() => this.flush(), 100);
  }

  /** Cancel any pending flush timers without running the flush (used by setScope). */
  private cancelScheduledFlush(): void {
    this.flushScheduled = false;
    if (this.flushRafHandle !== null) {
      if (typeof cancelAnimationFrame === 'function') {
        cancelAnimationFrame(this.flushRafHandle);
      }
      this.flushRafHandle = null;
    }
    if (this.flushTimeoutHandle !== null) {
      clearTimeout(this.flushTimeoutHandle);
      this.flushTimeoutHandle = null;
    }
  }

  /**
   * Emit the coalesced notifications for everything dirtied since the last
   * flush, in order: `agent-created` per created ID, `agents-changed`, then
   * the legacy `agents-updated` once for the whole flush (§7). The
   * `agent-created` of an agent restored with its old ID carries
   * `restored: true`.
   */
  private flush(): void {
    if (!this.flushScheduled) return;
    this.cancelScheduledFlush();

    const createdIds = Array.from(this.pendingCreatedIds);
    const restoredIds = new Set(this.pendingRestoredIds);
    const upserted = Array.from(this.dirty.upserted);
    const deleted = Array.from(this.dirty.deleted);
    const unknown = new Map(this.dirty.unknown);

    this.pendingCreatedIds.clear();
    this.pendingRestoredIds.clear();
    this.dirty.upserted.clear();
    this.dirty.deleted.clear();
    this.dirty.unknown.clear();

    for (const agentId of createdIds) {
      this.notifyWithData(
        'agent-created',
        restoredIds.has(agentId) ? { agentId, restored: true } : { agentId }
      );
    }

    const changed: AgentsChangedDetail = {
      upserted,
      deleted,
      unknown,
      generation: this.generation,
    };
    this.notifyWithData('agents-changed', changed);

    this.notify('agents-updated');
  }

  /**
   * Seed the agents map with objects from a REST API response. Called after
   * a fetch so that SSE delta merging has baseline data. Does not trigger
   * notifications — the calling component already holds the data from its
   * own fetch.
   *
   * `token`, from `beginSeedEpoch`, re-applies the deltas recorded for each
   * ID while the epoch was open, so a delta that landed after this REST
   * snapshot was taken is not clobbered by it (§7, §8). Each ID's recorded
   * deltas are a `CompactedDelta`, applied through `applyCompactedDelta` —
   * sticky activity, detail promotion, capability preservation — with this
   * REST snapshot as the base (see that function's doc comment for why this
   * is exact, including for a sticky activity recorded mid-epoch against a
   * stale, non-sticky REST row). That covers deltas recorded while the ID
   * was already known **and** deltas recorded while it was still unknown to
   * `state.agents`: those never had a base to merge against before, and
   * this snapshot is the first one they get, the same relationship a
   * `created` event has to its own buffered `pendingAgentDeltas` entry.
   * Every seeded ID's `pendingAgentDeltas` entry (and its 30s expiry timer)
   * is cleared unconditionally, for every seed, tokened or not — see
   * `bufferAgentDelta`'s doc comment for why. A token invalidated by a
   * scope change (or never opened, or already ended) makes this call a
   * complete no-op: the snapshot may belong to a scope state no longer
   * holds.
   *
   * A token is single-use: this call ends the epoch itself once every
   * agent is seeded, so a caller's own `endSeedEpoch` afterward (per the
   * §8 pseudocode) is a harmless no-op. Do not call
   * `seedAgents` more than once with the same token expecting the epoch to
   * still be open.
   *
   * `partial: true` merges each object into the existing one instead of
   * replacing it, so a compact-view seed cannot strip full fields a fuller
   * seed already recorded (§6.3).
   *
   * Every seed skips tombstoned IDs (`deletedAgentIds`): a `deleted` event
   * is always fresher than a REST snapshot that still lists the agent.
   */
  seedAgents(agents: Agent[], options?: { token?: SeedEpochToken; partial?: boolean }): void {
    const token = options?.token;
    if (token !== undefined && !this.seedEpochs.has(token)) {
      return;
    }
    const recordedDeltas = token !== undefined ? this.seedEpochs.get(token)?.deltas : undefined;
    const partial = options?.partial ?? false;

    for (const agent of agents) {
      if (this.state.deletedAgentIds.has(agent.id)) {
        continue;
      }
      let toStore: Agent = agent;
      if (partial) {
        const existing = this.state.agents.get(agent.id);
        toStore = existing ? { ...existing, ...agent, id: agent.id } : agent;
      }
      const recorded = recordedDeltas?.get(agent.id);
      if (recorded) {
        toStore = applyCompactedDelta(toStore, recorded, agent.id);
      }
      // Unconditional, not just when `recorded` was found — see
      // `bufferAgentDelta`'s doc comment for why.
      this.clearPendingAgentDelta(agent.id);
      this.state.agents.set(agent.id, toStore);
    }

    if (token !== undefined) {
      this.endSeedEpoch(token);
    }
  }

  /**
   * `agent` as `seedAgents` with `token` would apply the deltas recorded
   * for it so far, without storing it: for showing REST rows read while
   * the epoch is open. Returns `agent` itself when none were recorded.
   */
  withSeedEpochDeltas(token: SeedEpochToken, agent: Agent): Agent {
    const recorded = this.seedEpochs.get(token)?.deltas.get(agent.id);
    return recorded ? applyCompactedDelta(agent, recorded, agent.id) : agent;
  }

  /**
   * Start recording per-ID deltas applied while a REST fetch is in flight,
   * so `seedAgents` can re-apply anything fresher than the response it is
   * about to seed (§7, §8). Returns a token to pass to `seedAgents` and
   * `endSeedEpoch`.
   *
   * `seedAgents` ends the epoch itself once called with this token. But a
   * drain that aborts or fails before calling `seedAgents` at all (a
   * picker change, a fetch error) never reaches that — callers MUST call
   * `endSeedEpoch(token)` in a `finally` (or
   * equivalent) on every path, not only the success path, or the epoch
   * leaks: every later delta for the rest of the page lifetime keeps
   * getting recorded into it for nothing.
   */
  beginSeedEpoch(): SeedEpochToken {
    const token: SeedEpochToken = Symbol('seed-epoch');
    this.seedEpochs.set(token, { deltas: new Map() });
    return token;
  }

  /**
   * Close a seed epoch. Idempotent, and a no-op for a token already
   * invalidated by a scope change or already ended (including by
   * `seedAgents` itself). Call this in a `finally` around whatever the
   * epoch guards (see `beginSeedEpoch`).
   */
  endSeedEpoch(token: SeedEpochToken): void {
    this.seedEpochs.delete(token);
  }

  /**
   * Mark that state holds the complete dashboard-scope membership. Upgrades
   * `compact` to `full`; never downgrades `full` to `compact` (§6.3).
   *
   * `compact` means only membership (and whatever fields the compact
   * projection carries) is known — not full `Agent` objects. A consumer
   * that reads full fields from state must check `isAgentSetComplete('full')`
   * specifically before doing so (R10).
   */
  markAgentSetComplete(view: 'full' | 'compact'): void {
    if (view === 'full') {
      this.completeFlag = 'full';
    } else if (this.completeFlag !== 'full') {
      this.completeFlag = 'compact';
    }
    this.notify('dashboard-counts');
  }

  /**
   * True iff the completeness flag is set and satisfies `need`: `compact` is
   * satisfied by either flag value, `full` only by a `full` flag (§6.3, R10).
   *
   * A `true` result for `'compact'` does not promise full `Agent` fields —
   * a consumer that reads full fields from state must call this with
   * `'full'` specifically (R10).
   */
  isAgentSetComplete(need: 'full' | 'compact'): boolean {
    if (this.completeFlag === null) return false;
    return need === 'compact' || this.completeFlag === 'full';
  }

  /** The scope generation, bumped by `setScope` on every actual scope change (§7, §8). */
  get scopeGeneration(): number {
    return this.generation;
  }

  /**
   * Resolves once the SSE connection is live in scope generation
   * `generation`: at once if it already is (`connectedGeneration ===
   * generation` — a `connected` has fired for this generation, with no
   * `disconnected` or `setScope` after it), otherwise on the next
   * `connected` of that generation. Rejects immediately if `generation` is
   * already stale, and rejects if the generation changes while waiting
   * (§7, §8).
   *
   * Deliberately does not use `state.connected`/`isConnected`: those answer
   * "is some connection open", which stays stale-true across the gap
   * between `setScope` and the new generation's own `connected` —
   * `sseClient.connect()` tears the old connection down without a
   * `disconnected` event.
   */
  sseConnected(generation: number): Promise<void> {
    if (generation !== this.generation) {
      return Promise.reject(new Error('scope generation changed'));
    }
    if (this.connectedGeneration === generation) {
      return Promise.resolve();
    }
    return new Promise<void>((resolve, reject) => {
      this.sseConnectWaiters.push({ generation, resolve, reject });
    });
  }

  /** Resolve every waiter registered for the current generation. */
  private resolveSseConnectWaiters(): void {
    const gen = this.generation;
    const waiters = this.sseConnectWaiters;
    this.sseConnectWaiters = waiters.filter((w) => w.generation !== gen);
    for (const w of waiters) {
      if (w.generation === gen) {
        w.resolve();
      }
    }
  }

  /** Reject every waiter whose generation no longer matches the current one. */
  private rejectStaleSseConnectWaiters(): void {
    const gen = this.generation;
    const waiters = this.sseConnectWaiters;
    this.sseConnectWaiters = waiters.filter((w) => w.generation === gen);
    for (const w of waiters) {
      if (w.generation !== gen) {
        w.reject(new Error('scope generation changed'));
      }
    }
  }

  /** Reject every pending waiter outright, regardless of generation. */
  private rejectAllSseConnectWaiters(reason: string): void {
    const waiters = this.sseConnectWaiters;
    this.sseConnectWaiters = [];
    for (const w of waiters) {
      w.reject(new Error(reason));
    }
  }

  /**
   * Apply the `deletion` view from a DELETE 202 response (ptone/scion#2483
   * phase 1b) so every view shows "Deleting…" at once. The agent is *not*
   * removed: the SSE `deleted` event removes it later, in place, for every
   * browser alike.
   *
   * Routed through the same merge as an SSE status delta, so held lists,
   * the paged window and agent-detail all pick it up from the next flush.
   * Skipped for an unknown or tombstoned ID, and when the SSE view already
   * holds the same or a newer claim (a renewal or failure that beat the
   * response). Returns whether the view was applied.
   */
  applyDeleteAccepted(id: string, deletion: DeletionInfo | null | undefined): boolean {
    if (!deletion) return false;
    const existing = this.state.agents.get(id);
    // Tombstone check is defensive: tombstoned IDs are never in state.agents.
    if (!existing || this.state.deletedAgentIds.has(id)) return false;
    if (!shouldApplyAcceptedDeletion(existing.deletion, deletion)) return false;
    this.handleAgentEvent(id, 'status', { deletion });
    return true;
  }

  /**
   * Remove a stale agent from the shared map, e.g. one an authoritative
   * members fetch no longer returns because the client missed its SSE
   * `deleted` event (backgrounded tab, dropped connection). Does not
   * notify — the caller already owns the UI update from its own fetch,
   * and notifying here would re-trigger SSE merge consumers that read
   * from this map, re-adding the entry they're removing.
   */
  removeAgent(id: string): void {
    this.state.agents.delete(id);
    this.clearPendingAgentDelta(id);
  }

  /**
   * Seed the projects map with full objects from a REST API response.
   * Only an unfiltered dashboard list can establish a sidebar total.
   */
  seedProjects(projects: Project[], complete = false): void {
    for (const project of projects) {
      this.state.projects.set(project.id, project);
    }
    if (complete && this.state.scope?.type === 'dashboard') {
      this.completeProjects = projects.length === this.state.projects.size;
      this.notify('dashboard-counts');
    }
  }

  /**
   * Seed scope-level capabilities for one resource kind, so a later visit to
   * the same page can use them without re-fetching.
   *
   * `resource` is required: a capability set answers "what may I do with
   * <resource>", and storing it unkeyed let one page's answer be read as
   * another's.
   */
  seedScopeCapabilities(
    resource: ScopeResource,
    caps: import('../shared/types.js').Capabilities
  ): void {
    this.state.scopeCapabilities.set(resource, caps);
  }

  /**
   * Seed the brokers map with full objects from a REST API response.
   * Does not trigger notifications.
   */
  seedBrokers(brokers: RuntimeBroker[]): void {
    for (const broker of brokers) {
      this.state.brokers.set(broker.id, broker);
    }
  }

  /** Expose the SSE client for debug instrumentation */
  get sseClientInstance(): SSEClient {
    return this.sseClient;
  }

  /** Current subscription subjects from the SSE client */
  get currentSubjects(): string[] {
    return this.sseClient.currentSubjects;
  }

  /** Snapshot of current state for debug display */
  getStateSnapshot(): {
    agentCount: number;
    projectCount: number;
    brokerCount: number;
    agentIds: string[];
    projectIds: string[];
    brokerIds: string[];
    deletedProjectIds: string[];
    deletedAgentIds: string[];
  } {
    return {
      agentCount: this.state.agents.size,
      projectCount: this.state.projects.size,
      brokerCount: this.state.brokers.size,
      agentIds: Array.from(this.state.agents.keys()),
      projectIds: Array.from(this.state.projects.keys()),
      brokerIds: Array.from(this.state.brokers.keys()),
      deletedProjectIds: Array.from(this.state.deletedProjectIds),
      deletedAgentIds: Array.from(this.state.deletedAgentIds),
    };
  }

  /** Disconnect the SSE connection. Called on page unload. */
  disconnect(): void {
    this.sseClient.disconnect();
    this.state.connected = false;
    this.connectedGeneration = null;
    // A hard teardown is not a generation change, so
    // rejectStaleSseConnectWaiters would never fire for it — any caller
    // still awaiting sseConnected would otherwise hang forever.
    this.rejectAllSseConnectWaiters('disconnected');
  }

  // --- Getters ---
  // The full state map is maintained regardless of pagination.
  // Components render the slice they need.

  getAgents(): Agent[] {
    return Array.from(this.state.agents.values());
  }

  getAgent(id: string): Agent | undefined {
    return this.state.agents.get(id);
  }

  getProjects(): Project[] {
    return Array.from(this.state.projects.values());
  }

  getProject(id: string): Project | undefined {
    return this.state.projects.get(id);
  }

  getBrokers(): RuntimeBroker[] {
    return Array.from(this.state.brokers.values());
  }

  getBroker(id: string): RuntimeBroker | undefined {
    return this.state.brokers.get(id);
  }

  /**
   * Drop a project this session can no longer read (the user left it,
   * ptone/scion#7494) from the cached project list. It is tombstoned like a
   * `deleted` event, so list merges (the projects page) drop its row, and
   * `projects-updated` is sent.
   */
  forgetProject(projectId: string): void {
    this.state.projects.delete(projectId);
    this.state.deletedProjectIds.add(projectId);
    this.notify('projects-updated');
  }

  getDeletedProjectIds(): Set<string> {
    return this.state.deletedProjectIds;
  }

  getDeletedAgentIds(): Set<string> {
    return this.state.deletedAgentIds;
  }

  /**
   * Scope-level capabilities previously seeded for `resource`, or undefined
   * when none were. Never returns another resource's capabilities.
   */
  getScopeCapabilities(
    resource: ScopeResource
  ): import('../shared/types.js').Capabilities | undefined {
    return this.state.scopeCapabilities.get(resource);
  }

  get isConnected(): boolean {
    return this.state.connected;
  }

  get currentScope(): ViewScope | null {
    return this.state.scope;
  }
}

/** Singleton instance — accessed via import */
export const stateManager = new StateManager();
