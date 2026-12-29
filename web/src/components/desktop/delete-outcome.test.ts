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

import { describe, it, expect } from 'vitest';
import {
  classifyDeleteResponse,
  deleteOutcomeMessage,
  isConfirmedDelete,
  lostReplyOutcome,
  masksDesktop,
  offersDeleteRetry,
  type DeleteOutcomeKind,
} from './delete-outcome.js';

const json = (status: number, body: unknown): Response =>
  new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });

const hubError = (status: number, code: string): Response =>
  json(status, { error: { code, message: 'raw hub detail broker-xyz' } });

describe('classifyDeleteResponse', () => {
  // Reply shapes are the ones pkg/hub/desktops deleteDesktop writes.
  it('a validated terminal reply that finished the delete is "deleted"', async () => {
    const res = json(200, {
      id: 'desk-1',
      status: 'deleted',
      capacity_released: true,
      already_deleted: false,
    });
    expect((await classifyDeleteResponse(res, 'desk-1')).kind).toBe('deleted');
  });

  it('a validated already-completed reply is "already_deleted"', async () => {
    const res = json(200, {
      id: 'desk-1',
      status: 'deleted',
      capacity_released: false,
      already_deleted: true,
    });
    expect((await classifyDeleteResponse(res, 'desk-1')).kind).toBe('already_deleted');
  });

  it.each([
    ['mismatched id', { id: 'desk-2', status: 'deleted', already_deleted: false }],
    ['non-terminal status', { id: 'desk-1', status: 'deleting', already_deleted: false }],
    ['missing already_deleted', { id: 'desk-1', status: 'deleted' }],
    ['empty object', {}],
    ['array', []],
    ['null', null],
  ])('a 2xx with %s is invalid_response, never deleted', async (_label, body) => {
    expect((await classifyDeleteResponse(json(200, body), 'desk-1')).kind).toBe('invalid_response');
  });

  it('a 2xx whose body is not JSON or is cut off is invalid_response', async () => {
    expect(
      (await classifyDeleteResponse(new Response('<html>ok</html>', { status: 200 }), 'desk-1'))
        .kind
    ).toBe('invalid_response');
    const truncated = new Response(
      new ReadableStream({
        start(controller) {
          controller.error(new Error('connection reset mid-body'));
        },
      }),
      { status: 200 }
    );
    expect((await classifyDeleteResponse(truncated, 'desk-1')).kind).toBe('invalid_response');
  });

  it.each([
    [404, 'not_found'],
    [404, ''],
    [410, 'gone'],
    [410, ''],
  ])('a generic %i (%s) is not_confirmed, never deleted', async (status, code) => {
    const res = code ? hubError(status, code) : new Response('', { status });
    expect((await classifyDeleteResponse(res, 'desk-1')).kind).toBe('not_confirmed');
  });

  it.each([401, 403])('%i is access_lost', async (status) => {
    expect((await classifyDeleteResponse(hubError(status, 'owner_required'), 'desk-1')).kind).toBe(
      'access_lost'
    );
  });

  it.each(['broker_teardown_failed', 'broker_absence_unconfirmed'])(
    'a 503 %s is pending_cleanup',
    async (code) => {
      expect((await classifyDeleteResponse(hubError(503, code), 'desk-1')).kind).toBe(
        'pending_cleanup'
      );
    }
  );

  it('any other error is failed', async () => {
    expect((await classifyDeleteResponse(hubError(500, 'store_error'), 'desk-1')).kind).toBe(
      'failed'
    );
    expect((await classifyDeleteResponse(new Response('', { status: 502 }), 'desk-1')).kind).toBe(
      'failed'
    );
  });

  it('lostReplyOutcome is lost_reply', () => {
    expect(lostReplyOutcome().kind).toBe('lost_reply');
  });
});

describe('delete outcome policy and copy', () => {
  const all: DeleteOutcomeKind[] = [
    'deleted',
    'already_deleted',
    'pending_cleanup',
    'access_lost',
    'not_confirmed',
    'invalid_response',
    'lost_reply',
    'failed',
  ];

  it('only validated terminal replies are confirmed deletes', () => {
    expect(all.filter(isConfirmedDelete)).toEqual(['deleted', 'already_deleted']);
  });

  it('access loss and generic 404/410 mask; neither offers a retry', () => {
    expect(all.filter(masksDesktop)).toEqual(['access_lost', 'not_confirmed']);
    expect(all.filter(offersDeleteRetry)).toEqual([
      'pending_cleanup',
      'invalid_response',
      'lost_reply',
      'failed',
    ]);
  });

  it('only confirmed outcomes announce removal', () => {
    const announcesRemoval = /^Deleted desktop|was already deleted/;
    for (const kind of all) {
      const msg = deleteOutcomeMessage(kind, 'QA Box');
      expect(announcesRemoval.test(msg), `${kind}: ${msg}`).toBe(isConfirmedDelete(kind));
    }
  });

  it('masking outcomes never name the desktop', () => {
    expect(deleteOutcomeMessage('access_lost', 'Secret Box')).not.toContain('Secret Box');
    expect(deleteOutcomeMessage('not_confirmed', 'Secret Box')).not.toContain('Secret Box');
  });

  it('no outcome claims capacity was returned or released', () => {
    for (const kind of all) {
      expect(deleteOutcomeMessage(kind, 'QA Box')).not.toMatch(/capacity|released|freed/i);
    }
  });
});
