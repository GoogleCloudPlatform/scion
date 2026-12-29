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
 * The one agent-delete flow shared by every page that deletes an agent
 * (agents, agent-detail, project-detail), for the
 * backend-driven delete lifecycle (ptone/scion#2483 phase 2, §2.4).
 *
 * It owns the confirm, the DELETE, the reading of every answer the hub can
 * give (204, 202 `{agentId, deletion}`, 502/503 with the force fallback,
 * 409 and other errors, a network failure), and the force variant. On 202
 * it records the hub's `deletion` view in the state manager, so the page
 * shows "Deleting…" at once and the SSE `deleted` removes the agent later.
 * It returns a typed {@link AgentDeleteOutcome}; each page keeps only its
 * presentation (row removal, redirect, toast, inline error).
 */

import { apiFetch } from './api.js';
import { formatBudgetRefusalMessage } from '../shared/agent-launch-labels.js';
import { stateManager } from './state.js';
import { showConfirm } from '../components/shared/confirm-dialog.js';
import { readAcceptedDeletion, START_BLOCKED_BY_DELETE_MESSAGE } from '../shared/agent-deletion.js';
import type { DeletionInfo } from '../shared/types.js';

/** What happened to a delete request, for the page to present. */
export type AgentDeleteOutcome =
  /** The user declined the confirm; nothing was sent. */
  | { kind: 'cancelled' }
  /** 204: the agent is gone. */
  | { kind: 'deleted'; forced: boolean }
  /**
   * 202: the hub is still deleting. `deletion` (if the body carried one)
   * has already been applied to the state manager.
   */
  | { kind: 'accepted'; forced: boolean; deletion: DeletionInfo | null }
  /**
   * The delete did not happen: an HTTP error (`status` set; `code` is the
   * hub's error code when it sent one) or a network failure (`status`
   * null). Also returned when the user declines the 502/503 force offer,
   * carrying the original error.
   */
  | { kind: 'failed'; forced: boolean; status: number | null; code: string; message: string };

export interface AgentDeleteOptions {
  agentId: string;
  /** Name for the confirm dialogs; defaults to "this agent". */
  agentName?: string | undefined;
  /**
   * Ask "Are you sure…?" before a normal delete (default true). The click
   * event's Alt key skips it, as before. Ignored when `force` is set, which
   * always asks its own confirm.
   */
  confirm?: boolean | undefined;
  /** The triggering click, for the Alt-key bypass. */
  event?: MouseEvent | undefined;
  /**
   * Send `?force=true` directly (the failure/held banner's Force), after a
   * force confirm. The hub then completes the delete despite broker errors or
   * trajectory capture custody hold.
   */
  force?: boolean | undefined;
  /**
   * True when force-deleting an agent under trajectory capture custody hold
   * (`deletion.state === 'held'`); uses the custody-hold confirm wording.
   */
  held?: boolean | undefined;
  /**
   * When a normal DELETE answers 502 or 503, offer a force delete (default
   * true). Pass false to report the failure without offering force.
   */
  forceFallback?: boolean | undefined;
  /**
   * Called with `true` once the user has confirmed and the request starts,
   * and with `false` when it settles (pages show a spinner in between).
   */
  onBusy?: ((busy: boolean) => void) | undefined;
}

/** The per-click part of {@link AgentDeleteOptions} a page passes through. */
export type AgentDeleteRequest = Pick<AgentDeleteOptions, 'event' | 'confirm' | 'force' | 'held'>;

/** Confirm for the 502/503 force fallback (unchanged wording). */
export const FORCE_FALLBACK_CONFIRM_MESSAGE =
  'Delete failed — the broker may be unreachable. Force delete this agent? This will remove the hub record without notifying the broker.';

/** Confirm for the failure banner's Force button. */
export function forceDeleteConfirmMessage(agentName: string): string {
  return (
    `Force delete agent "${agentName}"? The hub finishes the delete even if the broker ` +
    'cannot be reached or has not confirmed the teardown, so a container may be left ' +
    'behind on the broker.'
  );
}

/** Confirm for force-deleting an agent held awaiting trajectory capture harvest. */
export function forceDeleteHeldConfirmMessage(agentName: string): string {
  return (
    `Force delete held agent "${agentName}"? This bypasses the trajectory capture custody ` +
    'hold, may discard unharvested trajectory or usage data, and records an audit entry.'
  );
}

/** Live descendant agent listed in a 409 `agent_has_live_descendants` refusal. */
export interface LiveDescendantSummary {
  id: string;
  name: string;
  slug: string;
  phase?: string;
}

/** Confirm for force-deleting an agent whose removal would break live descendants' chains. */
export function liveDescendantsForceConfirmMessage(
  agentName: string,
  descendants: LiveDescendantSummary[],
  truncated = false
): string {
  const lines = descendants.map((d) => {
    const label = d.slug || d.name || d.id;
    return d.phase ? `• ${label} (${d.phase})` : `• ${label}`;
  });
  if (truncated) {
    lines.push('• …and additional live descendants');
  }
  const header =
    lines.length === 0
      ? `Deleting agent "${agentName}" will break the authority chain of live descendant agents.`
      : truncated
        ? `Deleting agent "${agentName}" will break the authority chain for at least ${descendants.length} live descendant agents:`
        : descendants.length === 1
          ? `Deleting agent "${agentName}" will break the authority chain for 1 live descendant agent:`
          : `Deleting agent "${agentName}" will break the authority chain for ${descendants.length} live descendant agents:`;

  const parts = [header];
  if (lines.length > 0) {
    parts.push(lines.join('\n'));
  }
  parts.push(
    `These agents will lose Hub access when their credentials expire. Force delete "${agentName}" anyway?`
  );
  return parts.join('\n\n');
}

const FORCE_CONFIRM_OPTIONS = {
  title: 'Force Delete',
  confirmText: 'Force Delete',
  focusCancel: true,
  variant: 'danger',
} as const;

interface ParsedDeleteError {
  code: string;
  message: string;
  details?: Record<string, unknown>;
  descendants?: LiveDescendantSummary[];
  truncated?: boolean;
}

function parseDescendants(raw: unknown): LiveDescendantSummary[] {
  if (!Array.isArray(raw)) return [];
  const out: LiveDescendantSummary[] = [];
  for (const item of raw) {
    if (!item || typeof item !== 'object') continue;
    const rec = item as Record<string, unknown>;
    const id = typeof rec['id'] === 'string' ? rec['id'] : '';
    const name = typeof rec['name'] === 'string' ? rec['name'] : '';
    const slug = typeof rec['slug'] === 'string' ? rec['slug'] : '';
    const phase = typeof rec['phase'] === 'string' ? rec['phase'] : undefined;
    if (id || name || slug) {
      out.push(phase ? { id, name, slug, phase } : { id, name, slug });
    }
  }
  return out;
}

/**
 * Error code and message from a failed response. The message matches
 * `extractApiError` exactly; this also returns the code, which
 * `lifecycleActionErrorMessage` needs, from a single body read.
 */
async function readError(res: Response, fallback: string): Promise<ParsedDeleteError> {
  try {
    const data = (await res.json()) as {
      error?:
        | {
            code?: string;
            message?: string;
            details?: { guidance?: string; descendants?: unknown; truncated?: unknown };
          }
        | string;
      message?: string;
    } | null;
    // Same message precedence as `extractApiError` (api.ts): the envelope's
    // `error.message` (+ guidance), else a top-level `message`, else a string
    // `error`; the code comes from the envelope when there is one.
    const envelope = data && typeof data.error === 'object' && data.error ? data.error : null;
    const code = envelope?.code ?? '';
    const rawDetails =
      envelope?.details && typeof envelope.details === 'object'
        ? (envelope.details as Record<string, unknown>)
        : undefined;
    const descendants = parseDescendants(envelope?.details?.descendants);
    const truncated = envelope?.details?.truncated === true;
    const extra: Pick<ParsedDeleteError, 'details' | 'descendants' | 'truncated'> = {};
    if (rawDetails) extra.details = rawDetails;
    if (descendants.length > 0) extra.descendants = descendants;
    if (truncated) extra.truncated = true;
    if (envelope?.message) {
      let message = envelope.message;
      if (envelope.details?.guidance) message += ` — ${envelope.details.guidance}`;
      return { code, message, ...extra };
    }
    if (data && typeof data.message === 'string') return { code, message: data.message, ...extra };
    if (data && typeof data.error === 'string') return { code, message: data.error, ...extra };
    return { code, message: fallback, ...extra };
  } catch {
    // Not JSON.
  }
  return { code: '', message: fallback };
}

async function sendDelete(agentId: string, forced: boolean): Promise<Response> {
  return apiFetch(`/api/v1/agents/${agentId}${forced ? '?force=true' : ''}`, {
    method: 'DELETE',
  });
}

/** Read a successful answer: 202 records the accepted view, else deleted. */
async function successOutcome(
  agentId: string,
  response: Response,
  forced: boolean
): Promise<AgentDeleteOutcome> {
  if (response.status === 202) {
    const deletion = await readAcceptedDeletion(response);
    stateManager.applyDeleteAccepted(agentId, deletion);
    return { kind: 'accepted', forced, deletion };
  }
  return { kind: 'deleted', forced };
}

/**
 * Run one agent delete (see the module doc). Never throws: every failure,
 * including a network error, is a `failed` outcome.
 */
export async function runAgentDelete(opts: AgentDeleteOptions): Promise<AgentDeleteOutcome> {
  const { agentId } = opts;
  const name = opts.agentName || 'this agent';
  const forced = opts.force === true;

  if (forced) {
    const confirmMsg = opts.held
      ? forceDeleteHeldConfirmMessage(name)
      : forceDeleteConfirmMessage(name);
    if (!(await showConfirm(confirmMsg, FORCE_CONFIRM_OPTIONS))) {
      return { kind: 'cancelled' };
    }
  } else if (
    opts.confirm !== false &&
    !opts.event?.altKey &&
    !(await showConfirm(`Are you sure you want to delete agent "${name}"?`, {
      confirmText: 'Delete',
      focusCancel: true,
    }))
  ) {
    return { kind: 'cancelled' };
  }

  opts.onBusy?.(true);
  let forcing = forced;
  try {
    const response = await sendDelete(agentId, forced);
    if (response.ok) return await successOutcome(agentId, response, forced);

    if (
      !forced &&
      opts.forceFallback !== false &&
      (response.status === 502 || response.status === 503) &&
      (await showConfirm(FORCE_FALLBACK_CONFIRM_MESSAGE, FORCE_CONFIRM_OPTIONS))
    ) {
      forcing = true;
      const forceResponse = await sendDelete(agentId, true);
      if (forceResponse.ok) return await successOutcome(agentId, forceResponse, true);
      const err = await readError(forceResponse, 'Failed to force delete agent');
      return {
        kind: 'failed',
        forced: true,
        status: forceResponse.status,
        code: err.code,
        message: err.message,
      };
    }

    const err = await readError(
      response,
      forced ? 'Failed to force delete agent' : 'Failed to delete agent'
    );

    if (
      !forced &&
      opts.forceFallback !== false &&
      response.status === 409 &&
      err.code === 'agent_has_live_descendants'
    ) {
      const confirmMsg = liveDescendantsForceConfirmMessage(
        name,
        err.descendants ?? [],
        err.truncated
      );
      if (
        await showConfirm(confirmMsg, {
          ...FORCE_CONFIRM_OPTIONS,
          title: 'Delete Agent with Live Descendants',
        })
      ) {
        forcing = true;
        const forceResponse = await sendDelete(agentId, true);
        if (forceResponse.ok) return await successOutcome(agentId, forceResponse, true);
        const forceErr = await readError(forceResponse, 'Failed to force delete agent');
        return {
          kind: 'failed',
          forced: true,
          status: forceResponse.status,
          code: forceErr.code,
          message: forceErr.message,
        };
      }
      return { kind: 'cancelled' };
    }

    return {
      kind: 'failed',
      forced,
      status: response.status,
      code: err.code,
      message: err.message,
    };
  } catch (err) {
    console.error('Failed to delete agent:', err);
    return {
      kind: 'failed',
      forced: forcing,
      status: null,
      code: '',
      message:
        err instanceof Error
          ? err.message
          : forcing
            ? 'Failed to force delete agent'
            : 'Failed to delete agent',
    };
  } finally {
    opts.onBusy?.(false);
  }
}

/**
 * Toast text when the hub refuses to suspend a never-suspend agent without
 * `force: true` (409 `agent_never_suspend`).
 */
export const AGENT_NEVER_SUSPEND_MESSAGE =
  'This agent has Never suspend enabled and cannot be suspended without forcing it. Reload to see the current policy.';

/**
 * Toast text when the hub refuses a forced suspend because the caller is not
 * an allowlisted human principal (403 `force_suspend_forbidden`).
 */
export const FORCE_SUSPEND_FORBIDDEN_MESSAGE =
  'Only human users with lifecycle permission may force-suspend a Never suspend agent.';

/**
 * The toast text for a failed lifecycle action (start, resume, restart,
 * ...). Known conflict and authorization codes get clear explanations instead
 * of raw API/CLI phrasing.
 */
export async function lifecycleActionErrorMessage(
  response: Response,
  fallback: string
): Promise<string> {
  const err = await readError(response, fallback);
  if (response.status === 409 && err.code === 'delete_in_progress') {
    return START_BLOCKED_BY_DELETE_MESSAGE;
  }
  if (response.status === 409 && err.code === 'agent_never_suspend') {
    return AGENT_NEVER_SUSPEND_MESSAGE;
  }
  if (response.status === 403 && err.code === 'force_suspend_forbidden') {
    return FORCE_SUSPEND_FORBIDDEN_MESSAGE;
  }
  if (
    (response.status === 429 && err.code === 'budget_exhausted') ||
    (response.status === 403 && err.code === 'budget_unmeasured')
  ) {
    return formatBudgetRefusalMessage(response.status, err.code, err.details, err.message);
  }
  return err.message;
}
