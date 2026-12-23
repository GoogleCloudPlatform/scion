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

import { describe, expect, it, vi } from 'vitest';
import {
  SOURCE_EXPIRED_COPY,
  SOURCE_EXPERIMENT_DISABLED_COPY,
  SOURCE_FORBIDDEN_COPY,
  SOURCE_LOOKUP_FAILED_COPY,
  SOURCE_UNAUTHORIZED_COPY,
  SOURCE_UNAVAILABLE_COPY,
  fetchDelegateSource,
  type DelegateSourceFetcher,
} from './voice-source-api.js';

function jsonResponse(status: number, body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('fetchDelegateSource (S7 contract)', () => {
  it('returns the full reply payload on 200 OK', async () => {
    const payload = {
      messageId: '11111111-1111-4111-8111-111111111111',
      kind: 'reply',
      delegateId: '22222222-2222-4222-8222-222222222222',
      conversationId: '33333333-3333-4333-8333-333333333333',
      agentId: '44444444-4444-4444-8444-444444444444',
      agentSlug: 'designer',
      speaker: 'designer',
      recipient: 'you',
      projectSlug: 'alpha',
      body: 'I expect the report to be ready by three.',
      recordedAt: '2026-12-22T22:10:00Z',
      mentions: ['by three'],
      heard: 'played',
      replyState: 'acknowledged',
      verifiedLink: true,
      parentStatus: 'verified',
      replyToMessageId: '66666666-6666-4666-8666-666666666666',
    };
    const fetcher = vi.fn<DelegateSourceFetcher>().mockResolvedValue(jsonResponse(200, payload));

    const result = await fetchDelegateSource(payload.messageId, { fetcher });
    expect(fetcher).toHaveBeenCalledWith(
      `/api/v1/delegate/sources/${payload.messageId}`,
      expect.objectContaining({
        method: 'GET',
        authErrors: 'caller',
        suppressAccessDeniedToast: true,
      })
    );
    expect(result).toEqual({ ok: true, source: payload });
  });

  it('strips parent fields defensively when verifiedLink is not true (missing-parent invariant)', async () => {
    const payload = {
      messageId: '11111111-1111-4111-8111-111111111112',
      kind: 'reply',
      delegateId: 'd1',
      conversationId: 'c1',
      agentId: 'a1',
      agentSlug: 'designer',
      speaker: 'designer',
      recipient: 'you',
      body: 'Status update: waiting on review.',
      recordedAt: '2026-12-20T18:00:00Z',
      heard: 'expired_unheard',
      replyState: 'revoked',
      revoked: true,
      verifiedLink: false,
      parentStatus: 'missing_parent',
      replyToMessageId: 'should-be-stripped',
      parent: {
        messageId: 'should-be-stripped',
        dispatchedAt: '',
        recipientSlug: 'x',
        accepted: true,
      },
    };
    const fetcher = vi.fn<DelegateSourceFetcher>().mockResolvedValue(jsonResponse(200, payload));

    const result = await fetchDelegateSource(payload.messageId, { fetcher });
    expect(result.ok).toBe(true);
    if (result.ok) {
      expect(result.source.revoked).toBe(true);
      expect(result.source.parentStatus).toBe('missing_parent');
      expect(result.source.replyToMessageId).toBeUndefined();
      expect(result.source.parent).toBeUndefined();
    }
  });

  it('maps 404 source_unavailable (revoked/missing/IDOR) to unavailable with clean copy and no body', async () => {
    const fetcher = vi.fn<DelegateSourceFetcher>().mockResolvedValue(
      jsonResponse(404, {
        error: { code: 'source_unavailable', message: 'Source is not available' },
      })
    );
    const result = await fetchDelegateSource('msg_revoked', { fetcher });
    expect(result).toEqual({
      ok: false,
      kind: 'unavailable',
      message: SOURCE_UNAVAILABLE_COPY,
    });
  });

  it('maps 404 experiment_disabled to experiment_disabled', async () => {
    const fetcher = vi
      .fn<DelegateSourceFetcher>()
      .mockResolvedValue(
        jsonResponse(404, { error: { code: 'experiment_disabled', message: 'disabled' } })
      );
    const result = await fetchDelegateSource('msg_1', { fetcher });
    expect(result).toEqual({
      ok: false,
      kind: 'experiment_disabled',
      message: SOURCE_EXPERIMENT_DISABLED_COPY,
    });
  });

  it('maps 410 source_expired to expired with clean 7-day copy and no body', async () => {
    const fetcher = vi
      .fn<DelegateSourceFetcher>()
      .mockResolvedValue(
        jsonResponse(410, { error: { code: 'source_expired', message: 'expired' } })
      );
    const result = await fetchDelegateSource('msg_old', { fetcher });
    expect(result).toEqual({
      ok: false,
      kind: 'expired',
      message: SOURCE_EXPIRED_COPY,
    });
  });

  it('maps 401, 403, 503, and network errors to clean copy without throwing', async () => {
    const r401 = await fetchDelegateSource('m1', {
      fetcher: vi.fn<DelegateSourceFetcher>().mockResolvedValue(jsonResponse(401, {})),
    });
    expect(r401).toEqual({ ok: false, kind: 'unauthorized', message: SOURCE_UNAUTHORIZED_COPY });

    const r403 = await fetchDelegateSource('m1', {
      fetcher: vi.fn<DelegateSourceFetcher>().mockResolvedValue(jsonResponse(403, {})),
    });
    expect(r403).toEqual({ ok: false, kind: 'forbidden', message: SOURCE_FORBIDDEN_COPY });

    const r503 = await fetchDelegateSource('m1', {
      fetcher: vi
        .fn<DelegateSourceFetcher>()
        .mockResolvedValue(jsonResponse(503, { error: { code: 'lookup_failed' } })),
    });
    expect(r503).toEqual({ ok: false, kind: 'lookup_failed', message: SOURCE_LOOKUP_FAILED_COPY });

    const netErr = await fetchDelegateSource('m1', {
      fetcher: vi.fn<DelegateSourceFetcher>().mockRejectedValue(new TypeError('Failed to fetch')),
    });
    expect(netErr).toEqual({
      ok: false,
      kind: 'lookup_failed',
      message: SOURCE_LOOKUP_FAILED_COPY,
    });
  });

  it('rejects empty message IDs without issuing a request', async () => {
    const fetcher = vi.fn<DelegateSourceFetcher>();
    const result = await fetchDelegateSource('   ', { fetcher });
    expect(fetcher).not.toHaveBeenCalled();
    expect(result).toEqual({
      ok: false,
      kind: 'unavailable',
      message: SOURCE_UNAVAILABLE_COPY,
    });
  });
});
