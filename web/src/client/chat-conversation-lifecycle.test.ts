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
  bulkConversationLifecycle,
  countBulkStatuses,
  deleteConversation,
  dmDeleteConfirmMessage,
  executeBulkConversationLifecycle,
  explainBulkReason,
  LAST_THREAD_ERROR_MESSAGE,
  lookupDMConversationMeta,
  unarchiveConversation,
  validateInactiveDays,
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

  describe('bulk lifecycle helpers', () => {
    it('validates inactivity days strictly in 1..36500', () => {
      expect(validateInactiveDays('1')).toEqual({ valid: true, days: 1 });
      expect(validateInactiveDays('90')).toEqual({ valid: true, days: 90 });
      expect(validateInactiveDays(36500)).toEqual({ valid: true, days: 36500 });
      expect(validateInactiveDays('0').valid).toBe(false);
      expect(validateInactiveDays('-5').valid).toBe(false);
      expect(validateInactiveDays('36501').valid).toBe(false);
      expect(validateInactiveDays('12.5').valid).toBe(false);
      expect(validateInactiveDays('').valid).toBe(false);
    });

    it('explains known bulk skip/error reasons', () => {
      expect(explainBulkReason('last_thread')).toBe(LAST_THREAD_ERROR_MESSAGE);
      expect(explainBulkReason('became_active')).toContain('active');
      expect(explainBulkReason('forbidden')).toContain('Permission');
      expect(explainBulkReason('not_found')).toContain('no longer exists');
      expect(explainBulkReason(null)).toBe('');
    });

    it('counts bulk statuses including actionable total', () => {
      const counts = countBulkStatuses([
        {
          conversationId: 'c1',
          kind: 'direct',
          key: 'k1',
          displayName: 'a',
          lastActivityAt: '2026-01-01T00:00:00Z',
          status: 'would_archive',
        },
        {
          conversationId: 'c2',
          kind: 'group',
          key: 'k2',
          displayName: 'general',
          lastActivityAt: '2026-01-01T00:00:00Z',
          status: 'skipped',
          reason: 'last_thread',
        },
      ]);
      expect(counts.wouldArchive).toBe(1);
      expect(counts.actionable).toBe(1);
      expect(counts.skipped).toBe(1);
    });

    it('sends camelCase request body and omits inapplicable fields', async () => {
      apiFetchMock.mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            dryRun: true,
            action: 'archive',
            inactiveBefore: '2026-08-31T00:00:00Z',
            items: [],
            truncated: false,
          }),
          { status: 200 }
        )
      );
      const res = await bulkConversationLifecycle({
        action: 'archive',
        inactiveDays: 45,
        kinds: ['group'],
        peerKind: 'any',
        projectId: 'proj-1',
        includeArchived: true,
        dryRun: true,
      });
      expect(res.ok).toBe(true);
      const sent = JSON.parse(apiFetchMock.mock.calls[0][1]?.body as string);
      expect(sent).toEqual({
        action: 'archive',
        inactiveDays: 45,
        kinds: ['group'],
        projectId: 'proj-1',
        dryRun: true,
      });
    });

    it('pages while truncated, deduplicates persistent skips, and stops when mutated=0', async () => {
      apiFetchMock
        .mockResolvedValueOnce(
          new Response(
            JSON.stringify({
              dryRun: false,
              action: 'archive',
              inactiveBefore: '2026-08-31T00:00:00Z',
              items: [
                {
                  conversationId: 'c1',
                  kind: 'group',
                  key: 't1',
                  displayName: 'old-1',
                  lastActivityAt: '2026-01-01T00:00:00Z',
                  status: 'archived',
                },
              ],
              truncated: true,
            }),
            { status: 200 }
          )
        )
        .mockResolvedValueOnce(
          new Response(
            JSON.stringify({
              dryRun: false,
              action: 'archive',
              inactiveBefore: '2026-08-31T00:00:00Z',
              items: [
                {
                  conversationId: 'c2',
                  kind: 'group',
                  key: 't2',
                  displayName: 'general',
                  lastActivityAt: '2026-01-02T00:00:00Z',
                  status: 'skipped',
                  reason: 'last_thread',
                },
              ],
              truncated: true,
            }),
            { status: 200 }
          )
        );

      const result = await executeBulkConversationLifecycle({
        action: 'archive',
        inactiveBefore: '2026-08-31T00:00:00Z',
        kinds: ['group'],
        projectId: 'proj-1',
        limit: 1,
      });

      expect(result.ok).toBe(true);
      expect(result.pagesFetched).toBe(2);
      expect(result.truncated).toBe(true);
      expect(result.items.map((i) => `${i.conversationId}:${i.status}`)).toEqual([
        'c1:archived',
        'c2:skipped',
      ]);
    });
  });
});
