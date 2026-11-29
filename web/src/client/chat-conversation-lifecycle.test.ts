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

// @vitest-environment happy-dom

import { describe, it, expect, vi, beforeEach } from 'vitest';
import { apiFetch } from './api.js';
import {
  archiveConversation,
  deleteConversation,
  dmDeleteConfirmMessage,
  LAST_THREAD_ERROR_MESSAGE,
  lookupDMConversationMeta,
  unarchiveConversation,
} from './chat-conversation-lifecycle.js';

vi.mock('./api.js', async () => {
  const actual = await vi.importActual<typeof import('./api.js')>('./api.js');
  return {
    ...actual,
    apiFetch: vi.fn(),
  };
});

const apiFetchMock = vi.mocked(apiFetch);

describe('chat-conversation-lifecycle', () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  describe('dmDeleteConfirmMessage', () => {
    it('uses agent DM both-sides wording', () => {
      expect(dmDeleteConfirmMessage('builder-bot', 'agent')).toBe(
        "Delete your conversation with builder-bot? It's removed for everyone in it. This can't be undone."
      );
    });

    it('names the peer in user-to-user DM wording', () => {
      expect(dmDeleteConfirmMessage('Alice', 'user')).toBe(
        "Delete your conversation with Alice? It's also removed for Alice. This can't be undone."
      );
    });
  });

  describe('archiveConversation', () => {
    it('calls POST /api/v1/conversations/{id}/archive and returns archivedAt', async () => {
      apiFetchMock.mockResolvedValue(
        new Response(
          JSON.stringify({ conversation: { id: 'c1', archivedAt: '2026-11-29T00:00:00Z' } }),
          { status: 200 }
        )
      );
      const res = await archiveConversation('c1');
      expect(apiFetchMock).toHaveBeenCalledWith('/api/v1/conversations/c1/archive', {
        method: 'POST',
      });
      expect(res).toEqual({ ok: true, status: 200, archivedAt: '2026-11-29T00:00:00Z' });
    });

    it('maps 409 last_thread to user-facing message', async () => {
      apiFetchMock.mockResolvedValue(
        new Response(
          JSON.stringify({ error: { code: 'last_thread', message: 'cannot archive' } }),
          { status: 409 }
        )
      );
      const res = await archiveConversation('c1');
      expect(res.ok).toBe(false);
      expect(res.errorCode).toBe('last_thread');
      expect(res.errorMessage).toBe(LAST_THREAD_ERROR_MESSAGE);
    });
  });

  describe('unarchiveConversation', () => {
    it('calls POST /api/v1/conversations/{id}/unarchive', async () => {
      apiFetchMock.mockResolvedValue(new Response('{}', { status: 200 }));
      const res = await unarchiveConversation('c1');
      expect(apiFetchMock).toHaveBeenCalledWith('/api/v1/conversations/c1/unarchive', {
        method: 'POST',
      });
      expect(res).toEqual({ ok: true, status: 200 });
    });
  });

  describe('deleteConversation', () => {
    it('calls DELETE /api/v1/conversations/{id}', async () => {
      apiFetchMock.mockResolvedValue(new Response(null, { status: 204 }));
      const res = await deleteConversation('c1');
      expect(apiFetchMock).toHaveBeenCalledWith('/api/v1/conversations/c1', {
        method: 'DELETE',
      });
      expect(res).toEqual({ ok: true, status: 204 });
    });

    it('treats 404 as already deleted', async () => {
      apiFetchMock.mockResolvedValue(new Response('not found', { status: 404 }));
      const res = await deleteConversation('c1');
      expect(res).toEqual({ ok: true, status: 404, alreadyDeleted: true });
    });

    it('maps 409 last_thread to user-facing message', async () => {
      apiFetchMock.mockResolvedValue(
        new Response(JSON.stringify({ error: { code: 'last_thread', message: 'cannot delete' } }), {
          status: 409,
        })
      );
      const res = await deleteConversation('c1');
      expect(res.ok).toBe(false);
      expect(res.errorCode).toBe('last_thread');
      expect(res.errorMessage).toBe(LAST_THREAD_ERROR_MESSAGE);
    });
  });

  describe('lookupDMConversationMeta', () => {
    it('returns archived entry from memory without fetching', async () => {
      const meta = await lookupDMConversationMeta('dm:user:u1:user:u2', {
        archivedDMs: [
          {
            conversationKey: 'dm:user:u1:user:u2',
            conversationId: 'conv-arch',
            peerId: 'u2',
            peerKind: 'user',
            archivedAt: '2026-11-28T00:00:00Z',
          },
        ],
      });
      expect(meta).toEqual({ conversationId: 'conv-arch', archivedAt: '2026-11-28T00:00:00Z' });
      expect(apiFetchMock).not.toHaveBeenCalled();
    });

    it('falls back to GET /api/v1/chat/dms?archived=include when not in memory', async () => {
      apiFetchMock.mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            dms: [
              {
                conversationKey: 'dm:user:u1:user:u2',
                conversationId: 'conv-remote',
                peerId: 'u2',
                peerKind: 'user',
                archivedAt: '2026-11-28T00:00:00Z',
              },
            ],
          }),
          { status: 200 }
        )
      );
      const meta = await lookupDMConversationMeta('dm:user:u1:user:u2', {
        activeDMs: [],
        archivedDMs: [],
        archivedDMsLoaded: false,
      });
      expect(apiFetchMock).toHaveBeenCalledWith('/api/v1/chat/dms?archived=include');
      expect(meta).toEqual({ conversationId: 'conv-remote', archivedAt: '2026-11-28T00:00:00Z' });
    });

    it('skips network fetch when archivedDMsLoaded is true and key is absent', async () => {
      const meta = await lookupDMConversationMeta('dm:user:u1:user:u9', {
        activeDMs: [],
        archivedDMs: [],
        archivedDMsLoaded: true,
      });
      expect(meta).toBeNull();
      expect(apiFetchMock).not.toHaveBeenCalled();
    });
  });
});
