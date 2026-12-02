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
 * Display labels, banner copy, and action-gating helpers for deletion views.
 * Kept separate from the core state helpers in `agent-deletion.ts` so the
 * entry chunk (`main.ts` -> `state.ts`) does not bundle UI copy used only by
 * lazy page/badge chunks.
 */

import type { DeletionInfo } from './types.js';

const FAILURE_TEXT: Record<string, string> = {
  runtime_error: 'runtime error',
  runtime_unavailable: 'runtime unavailable',
  conflict: 'conflict',
  placement_conflict: 'inconsistent placement',
  in_doubt: 'outcome unknown',
  revoke_failed: 'could not revoke credentials',
  finalize_failed: 'could not finalize',
};

/**
 * Badge text for an effective deletion view: `Deleting…`, `Delete held`,
 * `Delete interrupted` for `abandoned`, or `Delete failed: <error or code text>`.
 * The generic view (no code or error) reads `Delete failed`.
 */
export function deletionBadgeLabel(d: DeletionInfo): string {
  if (d.state === 'deleting') return 'Deleting…';
  if (d.state === 'held') return 'Delete held';
  if (d.code === 'abandoned') return 'Delete interrupted';
  const detail = d.error || (d.code ? (FAILURE_TEXT[d.code] ?? d.code.replace(/_/g, ' ')) : '');
  return detail ? `Delete failed: ${detail}` : 'Delete failed';
}

/** Codes the hub stores only while a row is finalizing (design §2.3). */
const FINALIZING_CODES = new Set(['revoke_failed', 'finalize_failed']);

/**
 * Whether a deletion view blocks starting the agent (design §2.1
 * `deleteBlocksStart`): a `held` row, an `in_doubt` failure (a cross-node
 * teardown may still run), or a finalizing row (teardown has already run).
 * Start then returns 409 `delete_in_progress`, and Force is the way out.
 */
export function deletionBlocksStart(d: DeletionInfo | null | undefined): boolean {
  if (!d) return false;
  if (d.state === 'held') return true;
  if (d.state !== 'failed') return false;
  return d.code === 'in_doubt' || d.stage === 'finalizing' || FINALIZING_CODES.has(d.code ?? '');
}

/** Short hint for a start-blocking failure, for dense rows. */
export const DELETION_START_BLOCKED_HINT = 'Start is blocked; Force delete finishes it.';

/**
 * Whether Force delete may be offered on a failed deletion view
 * (ptone/scion#4844). Placement refusals (`placement_conflict`) cannot be
 * overridden with force, so offering Force delete is misleading.
 */
export function deletionAllowsForce(d: DeletionInfo | null | undefined): boolean {
  if (!d || d.state !== 'failed') return false;
  return d.code !== 'placement_conflict';
}

/**
 * The failure banner's text for a failed view: `title` is the badge label
 * (`Delete failed: <error>`, `Delete interrupted`, ...), `detail` explains
 * what happened and what Retry and Force do. For an `in_doubt` or
 * finalizing row the detail says that starting is blocked and that Force
 * is the way out (design §8 phase 2, D3).
 */
export function deletionBannerText(d: DeletionInfo): { title: string; detail: string } {
  const title = deletionBadgeLabel(d);
  let detail: string;
  if (d.state === 'held') {
    detail = d.error
      ? `${d.error}. The hub will retry automatically once trajectory capture finishes.`
      : 'Delete is held awaiting trajectory capture harvest. The hub will retry automatically once capture finishes.';
  } else if (d.code === 'in_doubt') {
    detail =
      "The broker hasn't confirmed that the agent's container was removed. " +
      'Starting this agent is blocked until it does. Force delete is the way out: ' +
      'it finishes removing the agent without that confirmation.';
  } else if (deletionBlocksStart(d)) {
    detail =
      "The agent's container was already torn down, so starting this agent is blocked. " +
      'Retry the delete, or use Force delete to finish removing it.';
  } else if (d.code === 'placement_conflict') {
    detail =
      "The agent's saved Runtime Broker placement is inconsistent, so automatic runtime teardown cannot be verified. " +
      'Force delete cannot override placement checks.';
  } else if (d.code === 'abandoned') {
    detail =
      'The hub stopped working on this delete before it finished. Retry it, or force delete.';
  } else if (!d.code) {
    // The generic view: the failure kind is shown to admins only, so it
    // may be one that blocks start.
    detail =
      'Retry the delete, or force delete to remove the agent anyway. ' +
      'If starting this agent is refused, Force delete finishes removing it.';
  } else {
    detail = 'Retry the delete, or force delete to remove the agent anyway.';
  }
  return { title, detail };
}
