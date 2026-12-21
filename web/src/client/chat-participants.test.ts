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

import { describe, it, expect, vi, afterEach } from 'vitest';

vi.mock('./api.js', async (importOriginal) => {
  const actual = await importOriginal<typeof import('./api.js')>();
  return {
    ...actual,
    apiFetch: vi.fn(),
  };
});

import { apiFetch } from './api.js';
import {
  addConversationAgentParticipant,
  removeConversationAgentParticipant,
} from './chat-participants.js';

const apiFetchMock = vi.mocked(apiFetch);

afterEach(() => {
  vi.clearAllMocks();
});

describe('removeConversationAgentParticipant', () => {
  it('calls DELETE with encoded conversationId and agentId and returns ok on 204', async () => {
    apiFetchMock.mockResolvedValueOnce(new Response(null, { status: 204 }));

    const result = await removeConversationAgentParticipant('conv/1?a', 'agent/2#b');

    expect(result).toEqual({ ok: true });
    expect(apiFetchMock).toHaveBeenCalledWith(
      '/api/v1/conversations/conv%2F1%3Fa/participants/agent/agent%2F2%23b',
      { method: 'DELETE', suppressAccessDeniedToast: true }
    );
  });

  it('returns error details on non-ok responses', async () => {
    apiFetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ error: { message: 'participant not found' } }), {
        status: 404,
        headers: { 'Content-Type': 'application/json' },
      })
    );

    const result = await removeConversationAgentParticipant('conv-1', 'agent-1');

    expect(result).toEqual({
      ok: false,
      status: 404,
      errorMessage: 'participant not found',
    });
  });
});

describe('addConversationAgentParticipant', () => {
  it('calls POST with encoded conversationId and agent payload and returns ok on 201', async () => {
    apiFetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ id: 'p1', principalKind: 'agent', principalId: 'agent-2' }), {
        status: 201,
        headers: { 'Content-Type': 'application/json' },
      })
    );

    const result = await addConversationAgentParticipant('conv/1?a', 'agent-2');

    expect(result).toEqual({ ok: true });
    expect(apiFetchMock).toHaveBeenCalledWith('/api/v1/conversations/conv%2F1%3Fa/participants', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ principalKind: 'agent', principalId: 'agent-2' }),
      suppressAccessDeniedToast: true,
    });
  });

  it('returns error details on non-ok responses', async () => {
    apiFetchMock.mockResolvedValueOnce(
      new Response(JSON.stringify({ error: { message: 'participant already exists' } }), {
        status: 409,
        headers: { 'Content-Type': 'application/json' },
      })
    );

    const result = await addConversationAgentParticipant('conv-1', 'agent-1');

    expect(result).toEqual({
      ok: false,
      status: 409,
      errorMessage: 'participant already exists',
    });
  });
});
