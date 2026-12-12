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
 * Agent State Display Definitions
 *
 * Consolidated mapping of agent phases and activities to their visual
 * representation: emoji, Bootstrap icon, color variant, label, and
 * animation. Edit this file to change how any agent state appears
 * across the web UI.
 */

import { html } from 'lit';
import type { TemplateResult } from 'lit';
import { ifDefined } from 'lit/directives/if-defined.js';

import { getAgentDisplayStatus, isKnownSuspendReason, isRetainedSuspendActivity } from './types.js';
import type { Agent, AgentActivity, AgentSuspendReason } from './types.js';
import {
  PHASE_DISPLAY,
  ACTIVITY_DISPLAY,
  getStateDisplay,
  stateLabel,
  type StatusVariant,
  type StateDisplay,
} from './agent-state-display-core.js';

export {
  PHASE_DISPLAY,
  ACTIVITY_DISPLAY,
  getStateDisplay,
  stateLabel,
  type StatusVariant,
  type StateDisplay,
};

/**
 * One-line system explanations for key agent activity states shown in
 * status badge tooltips (ptone/scion#8723).
 */
export const ACTIVITY_TOOLTIPS: Partial<Record<AgentActivity, string>> = {
  completed: "Finished its most recent task. It isn't done forever and can take new work.",
  idle: 'Done with any known work. Similar to completed, but not tied to a specific task.',
  blocked: 'Active and expecting to hear back from another agent, a person, or a system.',
  stalled: "The system hasn't heard from the agent recently.",
};

/**
 * One-line explanation for an agent activity state, or `undefined` when no
 * explanation is defined for that state. Matched case-insensitively.
 */
export function activityTooltip(status?: string | null): string | undefined {
  if (!status) {
    return undefined;
  }
  const key = status.toLowerCase();
  if (key in ACTIVITY_TOOLTIPS) {
    return ACTIVITY_TOOLTIPS[key as AgentActivity];
  }
  return undefined;
}

/**
 * The agent's own reported status message formatted for a tooltip
 * (`"Agent says: ..."`), for agent-signaled states (`completed`, `idle`,
 * `blocked`), or `undefined` when unavailable or not applicable.
 *
 * For `completed`, `sciontool status task_completed` writes `taskSummary`
 * rather than `message`, so `taskSummary` takes precedence over `message`.
 */
export function agentReportedStatusHint(
  agent: Pick<Agent, 'detail' | 'message' | 'taskSummary'> | undefined | null,
  status?: string | null
): string | undefined {
  if (!agent || !status) {
    return undefined;
  }
  const key = status.toLowerCase();
  let raw: string | undefined;
  if (key === 'completed') {
    raw = agent.detail?.taskSummary || agent.taskSummary || agent.detail?.message || agent.message;
  } else if (key === 'idle' || key === 'blocked') {
    raw = agent.detail?.message || agent.message;
  } else {
    return undefined;
  }
  const trimmed = raw?.trim();
  return trimmed ? `Agent says: ${trimmed}` : undefined;
}

// ---------------------------------------------------------------------------
// Provisioned, not started (ptone/scion#2929)
// ---------------------------------------------------------------------------

/** Status label for a provision-only agent; the same wording as the CLI. */
export const PROVISIONED_ONLY_LABEL = 'created (not started)';

/**
 * Whether to show `agent` as provisioned but not started. The hub computes
 * `provisionedOnly`; the phase check hides a stale flag as soon as an SSE
 * delta moves the agent out of `created` (a start is under way).
 */
export function isProvisionedOnly(agent: Pick<Agent, 'phase' | 'provisionedOnly'>): boolean {
  return agent.provisionedOnly === true && agent.phase === 'created';
}

/**
 * Hint set by the Hub stall detector when an agent never reported any harness
 * hook event after start (ptone/scion#4556).
 * Keep in sync with state.StalledNoHookActivityHint in pkg/agent/state/state.go.
 */
export const STALLED_NO_HOOK_ACTIVITY_HINT =
  'no harness activity since start; check harness credentials/task';

/**
 * The badge tooltip for a harness_error status (including when retained on a
 * suspended agent): the reason the harness reported (detail.message), or
 * undefined for any other status.
 */
export function harnessErrorHint(
  agent: Pick<Agent, 'activity' | 'detail' | 'message'>,
  status: string
): string | undefined {
  const act = agent.activity?.toLowerCase();
  const isHarnessFailure =
    status === 'harness_error' ||
    status === 'quota_exhausted' ||
    status === 'degenerate_output' ||
    (status === 'suspended' &&
      (act === 'harness_error' || act === 'quota_exhausted' || act === 'degenerate_output'));
  if (!isHarnessFailure) {
    return undefined;
  }
  return agent.detail?.message || agent.message || undefined;
}

/**
 * The badge tooltip for a stalled status when the Hub recorded the
 * no-hook-activity-since-start hint, or undefined for any other status or
 * stale pre-stall message.
 */
export function stalledHint(
  agent: Pick<Agent, 'detail' | 'message'>,
  status: string
): string | undefined {
  if (status !== 'stalled') {
    return undefined;
  }
  const msg = agent.detail?.message || agent.message;
  return msg === STALLED_NO_HOOK_ACTIVITY_HINT ? msg : undefined;
}

interface AgentStatusBadgeOptions {
  /** Badge status; defaults to getAgentDisplayStatus(agent). */
  status?: string;
  /** Badge label; defaults to stateLabel(status). */
  label?: string;
  size?: 'small' | 'medium' | 'large';
  /** A data-testid for the badge, for UI automation. */
  testId?: string;
}

/** The agent fields the suspended display reads. */
export interface SuspendedDisplayFields {
  phase?: string | undefined;
  activity?: string | undefined;
  suspendReason?: string | undefined;
}

const SUSPEND_REASON_LABELS: Record<AgentSuspendReason, string> = {
  user: 'user',
  self: 'self',
  idle: 'idle',
  stalled: 'stalled',
  budget_exhausted: 'token budget exhausted',
};

/**
 * Human-readable display label for a known suspend reason, or `undefined`
 * when `reason` is missing or unknown.
 */
export function suspendReasonLabel(reason: string | undefined): string | undefined {
  return isKnownSuspendReason(reason) ? SUSPEND_REASON_LABELS[reason] : undefined;
}

/**
 * Status label for a suspended agent, matching `scion list`: the retained
 * pre-suspend activity after a middle dot, then the recorded suspend reason
 * in parentheses, e.g. `"suspended · completed (idle)"`, `"suspended · idle"`,
 * `"suspended (user)"` or `"suspended (token budget exhausted)"`. Returns
 * `undefined` when the agent is not suspended, or is suspended with neither a
 * retained activity nor a known reason (plain `"suspended"`).
 */
export function suspendedStatusLabel(agent: SuspendedDisplayFields): string | undefined {
  if (agent.phase !== 'suspended') return undefined;
  const retained = isRetainedSuspendActivity(agent.activity);
  const reason = suspendReasonLabel(agent.suspendReason);
  if (!retained && !reason) return undefined;
  let label = stateLabel('suspended');
  if (retained) label += ` · ${stateLabel(agent.activity!.toLowerCase())}`;
  if (reason) label += ` (${reason})`;
  return label;
}

/**
 * A one-line explanation of a suspended agent's suspend reason, for a
 * tooltip, or `undefined` when the agent is not suspended or has no known
 * reason. Auto-wake of an agent the hub suspended needs the hub's
 * lifecycle.idle_suspend experiment; the idle policy only runs with it, so
 * an idle suspension always wakes, and a stalled one wakes where it is on.
 */
export function suspendReasonHint(agent: SuspendedDisplayFields): string | undefined {
  if (agent.phase !== 'suspended') return undefined;
  switch (agent.suspendReason) {
    case 'user':
      return 'Suspended by a user. Only a resume brings it back.';
    case 'self':
      return 'Suspended by the agent itself. Only a resume brings it back.';
    case 'idle':
      return 'Suspended by the hub because it was idle. New work for it wakes it automatically.';
    case 'stalled':
      return 'Suspended by the hub because it stalled. Where the hub has auto-wake on, new work for it wakes it.';
    case 'budget_exhausted':
      return 'Suspended by the hub because its token budget was exhausted. Only an explicit resume brings it back after raising the cap, adding an override, or waiting for the budget window to reset.';
    default:
      return undefined;
  }
}

/** The non-empty hints, one per line, or undefined when there are none. */
function joinHints(...hints: (string | undefined)[]): string | undefined {
  const lines = hints.filter((h): h is string => !!h);
  return lines.length ? lines.join('\n') : undefined;
}

/**
 * Build the accessible tooltip text for an agent status badge, combining
 * any one-line state explanation, the agent's own reported status message
 * when available, and any diagnostic or suspend-reason hint.
 */
export function agentStatusTooltip(
  agent: Pick<
    Agent,
    | 'name'
    | 'phase'
    | 'activity'
    | 'suspendReason'
    | 'provisionedOnly'
    | 'projectSlug'
    | 'detail'
    | 'message'
    | 'taskSummary'
  >,
  status?: string
): string | undefined {
  if (isProvisionedOnly(agent)) {
    const projectSlug = agent.projectSlug?.trim();
    const startCmd = projectSlug
      ? `scion start ${agent.name} --project ${projectSlug}`
      : `scion start ${agent.name}`;
    return `Not started yet. Use Start, or run: ${startCmd}`;
  }
  const displayStatus = getAgentDisplayStatus(agent as Agent);
  const effectiveStatus = status ?? displayStatus;
  const isDisplayStatus = effectiveStatus === displayStatus;
  return joinHints(
    activityTooltip(effectiveStatus),
    agentReportedStatusHint(agent, effectiveStatus),
    harnessErrorHint(agent, effectiveStatus) ?? stalledHint(agent, effectiveStatus),
    isDisplayStatus ? suspendReasonHint(agent) : undefined
  );
}

/**
 * Resolve the status badge key for a lightweight agent member record
 * (phase + activity), mirroring `getAgentDisplayStatus` (`shared/types.ts`).
 * Returns `''` when neither phase nor a known running activity is present.
 */
export function agentMemberBadgeStatus(
  member: { phase?: string; activity?: string } | undefined
): string {
  if (!member) return '';
  const activity = (member.activity || '').toLowerCase();
  if (member.phase === 'running' && Object.hasOwn(ACTIVITY_DISPLAY, activity)) {
    return activity;
  }
  return member.phase || '';
}

/**
 * An agent status badge. Use it for every agent status badge: it shows a
 * provision-only agent as "created (not started)" with a start hint, a
 * suspended agent as "suspended · <activity> (<reason>)" (see
 * suspendedStatusLabel) with the reason explained in its tooltip, and
 * accessible tooltips for key states (completed, idle, waiting on others,
 * stalled) including the agent's own reported status where available.
 */
export function agentStatusBadge(
  agent: Agent,
  { status = getAgentDisplayStatus(agent), label, size, testId }: AgentStatusBadgeOptions = {}
): TemplateResult {
  const po = isProvisionedOnly(agent);
  const isDisplayStatus = status === getAgentDisplayStatus(agent);
  const hint = agentStatusTooltip(agent, status);
  const defaultLabel = isDisplayStatus
    ? (suspendedStatusLabel(agent) ?? stateLabel(status))
    : stateLabel(status);
  return html`<scion-status-badge
    status=${status}
    label=${po ? PROVISIONED_ONLY_LABEL : (label ?? defaultLabel)}
    tooltip=${ifDefined(hint)}
    size=${ifDefined(size)}
    data-testid=${ifDefined(testId)}
  ></scion-status-badge>`;
}
