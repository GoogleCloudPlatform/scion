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

import { describe, it, expect, vi, beforeAll, beforeEach } from 'vitest';

vi.mock('../../../client/main.js', () => import('../../../client/__fixtures__/main-stub.js'));

const apiFetch = vi.fn<(path: string, init?: { signal?: AbortSignal }) => Promise<Response>>();
vi.mock('../../../client/api.js', () => ({
  apiFetch: (path: string, init?: { signal?: AbortSignal }) => apiFetch(path, init),
  extractApiError: vi.fn(() => 'error'),
}));

/* eslint-disable @typescript-eslint/no-explicit-any */

let mod: typeof import('./chat-search.js');

beforeAll(async () => {
  mod = await import('./chat-search.js');
});

beforeEach(() => {
  apiFetch.mockReset();
});

describe('formatSearchSender', () => {
  it('prefers trimmed senderName over raw sender', () => {
    expect(
      mod.formatSearchSender({
        senderName: '  Alice Renamed  ',
        sender: 'user:alice@example.com',
      })
    ).toBe('Alice Renamed');
  });

  it('falls back to raw sender when senderName is absent or blank', () => {
    expect(mod.formatSearchSender({ sender: 'user:deleted@example.com' })).toBe(
      'user:deleted@example.com'
    );
    expect(mod.formatSearchSender({ senderName: '   ', sender: 'agent:worker-1' })).toBe(
      'agent:worker-1'
    );
  });

  it('returns empty string when both are missing', () => {
    expect(mod.formatSearchSender({})).toBe('');
  });
});

describe('scion-chat-search senderName rendering', () => {
  beforeAll(async () => {
    await import('./chat-search.js');
  });

  it('renders resolved senderName and falls back to sender when senderName is absent', async () => {
    apiFetch.mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          results: [
            {
              messageId: 'msg-1',
              conversationKey: 'topic-1',
              threadName: '#general',
              senderName: 'Alice Renamed',
              sender: 'user:alice@example.com',
              content: 'hello world',
              snippet: 'hello <mark>world</mark>',
              timestamp: '2026-12-07T12:00:00Z',
              projectId: 'proj-1',
            },
            {
              messageId: 'msg-2',
              conversationKey: 'topic-1',
              threadName: '#general',
              sender: 'user:deleted@example.com',
              content: 'hello again',
              snippet: 'hello <mark>again</mark>',
              timestamp: '2026-12-07T12:01:00Z',
              projectId: 'proj-1',
            },
          ],
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );

    const el = document.createElement('scion-chat-search') as any;
    document.body.appendChild(el);
    try {
      el.searchActive = true;
      el.query = 'hello';
      await el.performSearch();
      await el.updateComplete;

      const senders = Array.from(el.shadowRoot?.querySelectorAll('.result-sender') ?? []).map(
        (node) => (node as HTMLElement).textContent?.trim()
      );

      expect(senders).toEqual(['Alice Renamed', 'user:deleted@example.com']);
    } finally {
      el.remove();
    }
  });
});
