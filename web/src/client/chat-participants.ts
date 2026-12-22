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

import { apiFetch, parseApiError } from './api.js';

export type AddParticipantResult =
  | { ok: true }
  | { ok: false; status: number; errorMessage: string };

export type RemoveParticipantResult =
  | { ok: true }
  | { ok: false; status: number; errorMessage: string };

/**
 * Add an agent participant to a group conversation via
 * `POST /api/v1/conversations/{id}/participants`.
 */
export async function addConversationAgentParticipant(
  conversationId: string,
  agentId: string
): Promise<AddParticipantResult> {
  const res = await apiFetch(
    `/api/v1/conversations/${encodeURIComponent(conversationId)}/participants`,
    {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ principalKind: 'agent', principalId: agentId }),
      suppressAccessDeniedToast: true,
    }
  );
  if (res.ok) {
    return { ok: true };
  }
  const parsed = await parseApiError(res, 'Failed to add participant');
  return { ok: false, status: res.status, errorMessage: parsed.message };
}

/**
 * Remove an agent participant from a group conversation via
 * `DELETE /api/v1/conversations/{id}/participants/agent/{agentId}`.
 */
export async function removeConversationAgentParticipant(
  conversationId: string,
  agentId: string
): Promise<RemoveParticipantResult> {
  const res = await apiFetch(
    `/api/v1/conversations/${encodeURIComponent(conversationId)}/participants/agent/${encodeURIComponent(agentId)}`,
    { method: 'DELETE', suppressAccessDeniedToast: true }
  );
  if (res.ok) {
    return { ok: true };
  }
  const parsed = await parseApiError(res, 'Failed to remove participant');
  return { ok: false, status: res.status, errorMessage: parsed.message };
}
