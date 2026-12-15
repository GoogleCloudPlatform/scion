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

import { readdirSync, readFileSync, statSync } from 'node:fs';
import { join, resolve } from 'node:path';
import { describe, it, expect, afterEach, vi } from 'vitest';
import { setServerFlags } from '../../utils/feature-flags.js';
import { clearSourceExtensionsForTests, registerSourceKind } from './source-extensions.js';
import './trigger-event-list.js';
import type { ScionTriggerEventList } from './trigger-event-list.js';
import type { ScionTriggerMatchTrace } from './trigger-match-trace.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('scion-trigger-event-list', () => {
  afterEach(() => {
    clearSourceExtensionsForTests();
    setServerFlags({});
    vi.restoreAllMocks();
    document.body.innerHTML = '';
  });

  it('paginates events and opens event detail with payload and fires', async () => {
    const ev1 = {
      id: 'ev-1',
      projectId: 'proj-1',
      source: { kind: 'webhook', id: 'ep-1' },
      type: 'webhook.received',
      subject: 'webhook:ep-1',
      dedupKey: 'deliv-1',
      occurredAt: '2026-11-20T10:00:00Z',
      receivedAt: '2026-11-20T10:00:00Z',
      attributes: { endpoint_name: 'ci-deploys' },
      payloadBytes: 42,
      status: 'processed',
      matchCount: 1,
      fireCount: 1,
      createdAt: '2026-11-20T10:00:00Z',
    };
    const ev2 = { ...ev1, id: 'ev-2', dedupKey: 'deliv-2' };

    const fetchMock = vi.fn().mockImplementation((url: string) => {
      if (url.includes('/trigger-events/ev-1')) {
        return Promise.resolve(
          jsonResponse({
            ...ev1,
            headers: { 'X-Scion-Delivery': 'deliv-1' },
            payload: { service: 'payments' },
          })
        );
      }
      if (url.includes('/trigger-fires?eventId=ev-1')) {
        return Promise.resolve(
          jsonResponse({
            fires: [
              {
                id: 'fire-1',
                triggerId: 'tr-1',
                eventId: 'ev-1',
                projectId: 'proj-1',
                status: 'fired',
                resultRef: 'msg-1',
                startedAt: '2026-11-20T10:00:01Z',
              },
            ],
            totalCount: 1,
          })
        );
      }
      if (url.includes('cursor=cur-1')) {
        return Promise.resolve(jsonResponse({ events: [ev2], totalCount: 2 }));
      }
      return Promise.resolve(jsonResponse({ events: [ev1], nextCursor: 'cur-1', totalCount: 2 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-trigger-event-list') as ScionTriggerEventList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    expect(el.shadowRoot?.querySelectorAll('[data-event-row]')).toHaveLength(1);

    // Load more
    (el.shadowRoot?.querySelector('[data-load-more-events]') as HTMLElement).click();
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;
    expect(el.shadowRoot?.querySelectorAll('[data-event-row]')).toHaveLength(2);

    // Open detail
    await el.openEventDetail('ev-1');
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-event-payload]')?.textContent).toContain(
      '"service": "payments"'
    );
    expect(el.shadowRoot?.textContent).toContain('Fires Produced (1)');
  });

  it('highlights Explain when matchCount is 0 and renders simulate candidates and rules-changed banner', async () => {
    setServerFlags({ 'hub.triggers': true });

    const evNoMatch = {
      id: 'ev-zero',
      projectId: 'proj-1',
      source: { kind: 'webhook', id: 'ep-1' },
      type: 'webhook.received',
      subject: 'webhook:ep-1',
      dedupKey: 'deliv-zero',
      occurredAt: '2026-11-20T10:00:00Z',
      receivedAt: '2026-11-20T10:00:00Z',
      payloadBytes: 10,
      status: 'processed',
      matchCount: 0,
      fireCount: 0,
      createdAt: '2026-11-20T10:00:00Z',
    };
    const evMatched = {
      ...evNoMatch,
      id: 'ev-hit',
      dedupKey: 'deliv-hit',
      matchCount: 2,
      fireCount: 2,
    };

    let capturedBody = '';
    const fetchMock = vi.fn().mockImplementation((url: string, init?: RequestInit) => {
      if (url.includes('/triggers/simulate')) {
        capturedBody = typeof init?.body === 'string' ? init.body : '';
        return Promise.resolve(
          jsonResponse({
            event: {
              id: 'ev-zero',
              type: 'webhook.received',
              source: { kind: 'webhook', id: 'ep-1' },
              synthetic: false,
            },
            candidates: [
              {
                trigger: { id: 'tr-1', name: 'Prod gate', revision: 2, status: 'active' },
                types: { match: true },
                elements: [{ i: 0, dialect: 'cel', class: 'false', duration_ms: 1 }],
                unexecuted: [1],
                matched_through: '0/2',
                decided_dialect: 'cel',
                outcome: 'no_match',
                reason: 'element_false',
              },
            ],
            notes: ['rules changed since this event; trace reflects current rules'],
            budgetUsedMs: 3,
          })
        );
      }
      if (url.includes('/trigger-events/ev-zero')) {
        return Promise.resolve(jsonResponse(evNoMatch));
      }
      if (url.includes('/trigger-fires?eventId=ev-zero')) {
        return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
      }
      return Promise.resolve(jsonResponse({ events: [evNoMatch, evMatched], totalCount: 2 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-trigger-event-list') as ScionTriggerEventList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-event-row]')).toHaveLength(2);
    });

    // No-match row Explain button is highlighted; matched row is not
    const zeroBtn = el.shadowRoot?.querySelector('[data-explain-event="ev-zero"]') as HTMLElement;
    const hitBtn = el.shadowRoot?.querySelector('[data-explain-event="ev-hit"]') as HTMLElement;
    expect(zeroBtn).toBeTruthy();
    expect(zeroBtn.hasAttribute('data-explain-highlighted')).toBe(true);
    expect(zeroBtn.getAttribute('variant')).toBe('primary');
    expect(hitBtn).toBeTruthy();
    expect(hitBtn.hasAttribute('data-explain-highlighted')).toBe(false);
    expect(hitBtn.getAttribute('variant')).toBe('default');

    // Click Explain on the zero-match row
    zeroBtn.click();
    await vi.waitFor(async () => {
      await el.updateComplete;
      expect(el.shadowRoot?.querySelector('scion-trigger-match-trace')).toBeTruthy();
    });

    expect(JSON.parse(capturedBody)).toEqual({ eventId: 'ev-zero' });

    const detailBtn = el.shadowRoot?.querySelector('[data-detail-explain-btn]') as HTMLElement;
    expect(detailBtn.hasAttribute('data-explain-highlighted')).toBe(true);
    expect(detailBtn.getAttribute('variant')).toBe('primary');

    const trace = el.shadowRoot?.querySelector(
      'scion-trigger-match-trace'
    ) as ScionTriggerMatchTrace;
    await trace.updateComplete;
    expect(trace.shadowRoot?.querySelector('[data-rules-changed-banner]')?.textContent).toContain(
      'rules changed since this event'
    );
    expect(trace.shadowRoot?.textContent).toContain('Prod gate');
    expect(trace.shadowRoot?.textContent).toContain('No match');
    expect(trace.shadowRoot?.textContent).toContain('Rule false');
  });

  it('hides Explain buttons and skips simulate requests when hub.triggers is off', async () => {
    setServerFlags({ 'hub.triggers': false });

    const ev = {
      id: 'ev-off',
      projectId: 'proj-1',
      source: { kind: 'webhook', id: 'ep-1' },
      type: 'webhook.received',
      subject: 'webhook:ep-1',
      dedupKey: 'deliv-off',
      occurredAt: '2026-11-20T10:00:00Z',
      receivedAt: '2026-11-20T10:00:00Z',
      payloadBytes: 10,
      status: 'processed',
      matchCount: 0,
      fireCount: 0,
      createdAt: '2026-11-20T10:00:00Z',
    };

    const fetchMock = vi.fn().mockImplementation((url: string) => {
      if (url.includes('/trigger-events/ev-off')) {
        return Promise.resolve(jsonResponse(ev));
      }
      if (url.includes('/trigger-fires?eventId=ev-off')) {
        return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
      }
      return Promise.resolve(jsonResponse({ events: [ev], totalCount: 1 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-trigger-event-list') as ScionTriggerEventList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-event-row]')).toHaveLength(1);
    });

    expect(el.shadowRoot?.querySelector('[data-explain-event]')).toBeNull();

    await el.openEventDetail('ev-off', { explain: true });
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-detail-explain-btn]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-event-explain-section]')).toBeNull();

    // Direct call is also guarded
    await el.explainEvent('ev-off');
    const simulateCalls = fetchMock.mock.calls.filter(([u]) =>
      String(u).includes('/triggers/simulate')
    );
    expect(simulateCalls).toHaveLength(0);
  });

  it('shows an error alert when simulate fetch fails', async () => {
    setServerFlags({ 'hub.triggers': true });

    const ev = {
      id: 'ev-err',
      projectId: 'proj-1',
      source: { kind: 'webhook', id: 'ep-1' },
      type: 'webhook.received',
      subject: '',
      dedupKey: 'deliv-err',
      occurredAt: '2026-11-20T10:00:00Z',
      receivedAt: '2026-11-20T10:00:00Z',
      payloadBytes: 10,
      status: 'processed',
      matchCount: 0,
      fireCount: 0,
      createdAt: '2026-11-20T10:00:00Z',
    };

    const fetchMock = vi.fn().mockImplementation((url: string) => {
      if (url.includes('/triggers/simulate')) {
        return Promise.resolve(jsonResponse({ error: { message: 'simulate unavailable' } }, 503));
      }
      if (url.includes('/trigger-events/ev-err')) {
        return Promise.resolve(jsonResponse(ev));
      }
      if (url.includes('/trigger-fires?eventId=ev-err')) {
        return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
      }
      return Promise.resolve(jsonResponse({ events: [ev], totalCount: 1 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-trigger-event-list') as ScionTriggerEventList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await el.openEventDetail('ev-err');
    await el.explainEvent('ev-err');
    await el.updateComplete;

    const errEl = el.shadowRoot?.querySelector('[data-explain-error]');
    expect(errEl).toBeTruthy();
    expect(errEl?.textContent).toContain('simulate unavailable');
  });

  it('ignores stale simulate responses when switching between events', async () => {
    setServerFlags({ 'hub.triggers': true });

    const evA = {
      id: 'ev-a',
      projectId: 'proj-1',
      source: { kind: 'webhook', id: 'ep-1' },
      type: 'webhook.received',
      subject: '',
      dedupKey: 'deliv-a',
      occurredAt: '2026-11-20T10:00:00Z',
      receivedAt: '2026-11-20T10:00:00Z',
      payloadBytes: 10,
      status: 'processed',
      matchCount: 0,
      fireCount: 0,
      createdAt: '2026-11-20T10:00:00Z',
    };
    const evB = { ...evA, id: 'ev-b', dedupKey: 'deliv-b' };

    let resolveSimA!: (res: Response) => void;
    const simAPromise = new Promise<Response>((resolve) => {
      resolveSimA = resolve;
    });

    const fetchMock = vi.fn().mockImplementation((url: string, init?: RequestInit) => {
      if (url.includes('/triggers/simulate')) {
        const body = JSON.parse(typeof init?.body === 'string' ? init.body : '{}') as {
          eventId?: string;
        };
        if (body.eventId === 'ev-a') {
          return simAPromise;
        }
        return Promise.resolve(
          jsonResponse({
            event: {
              id: 'ev-b',
              type: 'webhook.received',
              source: { kind: 'webhook', id: 'ep-1' },
              synthetic: false,
            },
            candidates: [
              {
                trigger: { id: 'tr-b', name: 'Trigger B', revision: 1, status: 'active' },
                types: { match: true },
                elements: [],
                matched_through: '0/0',
                outcome: 'matched',
              },
            ],
            budgetUsedMs: 1,
          })
        );
      }
      if (url.includes('/trigger-events/ev-a')) return Promise.resolve(jsonResponse(evA));
      if (url.includes('/trigger-events/ev-b')) return Promise.resolve(jsonResponse(evB));
      if (url.includes('/trigger-fires')) {
        return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
      }
      return Promise.resolve(jsonResponse({ events: [evA, evB], totalCount: 2 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-trigger-event-list') as ScionTriggerEventList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);

    // Open event A and start slow simulate
    await el.openEventDetail('ev-a');
    const simACall = el.explainEvent('ev-a');

    // Switch to event B and finish fast simulate
    await el.openEventDetail('ev-b');
    await el.explainEvent('ev-b');
    await el.updateComplete;

    // Now resolve the stale event A simulate response
    resolveSimA(
      jsonResponse({
        event: {
          id: 'ev-a',
          type: 'webhook.received',
          source: { kind: 'webhook', id: 'ep-1' },
          synthetic: false,
        },
        candidates: [
          {
            trigger: { id: 'tr-a', name: 'Stale Trigger A', revision: 1, status: 'active' },
            types: { match: false },
            elements: [],
            matched_through: '0/0',
            outcome: 'no_match',
            reason: 'types',
          },
        ],
        budgetUsedMs: 2,
      })
    );
    await simACall;
    await el.updateComplete;

    const trace = el.shadowRoot?.querySelector(
      'scion-trigger-match-trace'
    ) as ScionTriggerMatchTrace;
    expect(trace).toBeTruthy();
    await trace.updateComplete;
    expect(trace.shadowRoot?.textContent).toContain('Trigger B');
    expect(trace.shadowRoot?.textContent).not.toContain('Stale Trigger A');
  });

  it('drops stale simulate responses that resolve after the detail dialog closes', async () => {
    setServerFlags({ 'hub.triggers': true });

    const ev = {
      id: 'ev-close',
      projectId: 'proj-1',
      source: { kind: 'webhook', id: 'ep-1' },
      type: 'webhook.received',
      subject: '',
      dedupKey: 'deliv-close',
      occurredAt: '2026-11-20T10:00:00Z',
      receivedAt: '2026-11-20T10:00:00Z',
      payloadBytes: 10,
      status: 'processed',
      matchCount: 0,
      fireCount: 0,
      createdAt: '2026-11-20T10:00:00Z',
    };

    let resolveSim!: (res: Response) => void;
    const simPromise = new Promise<Response>((resolve) => {
      resolveSim = resolve;
    });

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/triggers/simulate')) return simPromise;
        if (url.includes('/trigger-events/ev-close')) return Promise.resolve(jsonResponse(ev));
        if (url.includes('/trigger-fires')) {
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        }
        return Promise.resolve(jsonResponse({ events: [ev], totalCount: 1 }));
      })
    );

    const el = document.createElement('scion-trigger-event-list') as ScionTriggerEventList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await el.openEventDetail('ev-close', { explain: true });
    await el.updateComplete;

    const dialog = el.shadowRoot?.querySelector('[data-event-detail-dialog]') as HTMLElement;
    dialog.dispatchEvent(new Event('sl-after-hide'));
    await el.updateComplete;

    resolveSim(
      jsonResponse({
        event: {
          id: 'ev-close',
          type: 'webhook.received',
          source: { kind: 'webhook', id: 'ep-1' },
          synthetic: false,
        },
        candidates: [
          {
            trigger: { id: 'tr-stale', name: 'STALE_AFTER_CLOSE', revision: 1, status: 'active' },
            types: { match: true },
            elements: [],
            matched_through: '0/0',
            outcome: 'matched',
          },
        ],
        budgetUsedMs: 1,
      })
    );
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('scion-trigger-match-trace')).toBeNull();
    expect(el.shadowRoot?.textContent).not.toContain('STALE_AFTER_CLOSE');
    expect((el as unknown as { explainResult: unknown }).explainResult).toBeNull();
    expect((el as unknown as { explainLoading: boolean }).explainLoading).toBe(false);
  });

  it('drops stale event detail fetches when switching from event A to event B', async () => {
    setServerFlags({ 'hub.triggers': true });

    const mk = (id: string) => ({
      id,
      projectId: 'proj-1',
      source: { kind: 'webhook', id: 'ep-1' },
      type: 'webhook.received',
      subject: '',
      dedupKey: `deliv-${id}`,
      occurredAt: '2026-11-20T10:00:00Z',
      receivedAt: '2026-11-20T10:00:00Z',
      payloadBytes: 10,
      status: 'processed',
      matchCount: 1,
      fireCount: 0,
      createdAt: '2026-11-20T10:00:00Z',
    });

    let resolveDetailA!: (res: Response) => void;
    const detailAPromise = new Promise<Response>((resolve) => {
      resolveDetailA = resolve;
    });

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        if (url.includes('/trigger-events/ev-a')) return detailAPromise;
        if (url.includes('/trigger-events/ev-b')) return Promise.resolve(jsonResponse(mk('ev-b')));
        if (url.includes('/trigger-fires')) {
          return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
        }
        return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
      })
    );

    const el = document.createElement('scion-trigger-event-list') as ScionTriggerEventList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);

    const pendingA = el.openEventDetail('ev-a');
    await el.openEventDetail('ev-b');
    resolveDetailA(jsonResponse(mk('ev-a')));
    await pendingA;
    await el.updateComplete;

    expect((el as unknown as { detailEvent: { id: string } | null }).detailEvent?.id).toBe('ev-b');
  });

  it('filters events by source kind via initialSourceKind and Source kind select', async () => {
    registerSourceKind('github', { label: 'GitHub', sourceIdMode: 'none' });

    const fetchedUrls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        fetchedUrls.push(url);
        return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
      })
    );

    const el = document.createElement('scion-trigger-event-list') as ScionTriggerEventList;
    el.projectId = 'proj-1';
    el.endpoints = [
      {
        id: 'ep-1',
        projectId: 'proj-1',
        name: 'ci-hook',
        provider: 'generic',
        status: 'active',
        createdAt: '2026-11-20T10:00:00Z',
        updatedAt: '2026-11-20T10:00:00Z',
      },
    ];
    el.initialSourceKind = 'github';
    document.body.appendChild(el);
    await el.updateComplete;
    await vi.waitFor(() => {
      expect(fetchedUrls.length).toBeGreaterThan(0);
    });

    // Every initial request carries source=github (never an unfiltered request).
    expect(
      fetchedUrls.every(
        (u) => new URL(u, 'http://localhost').searchParams.get('source') === 'github'
      )
    ).toBe(true);

    const filterBox = el.shadowRoot?.querySelector('scion-filter-box') as HTMLElement & {
      view: string;
      value: string;
      shadowRoot: ShadowRoot | null;
      updateComplete: Promise<boolean>;
    };
    expect(filterBox).toBeTruthy();
    expect(filterBox.view).toBe('trigger_events');
    expect(filterBox.value).toBe('source:github');

    const commitFilter = async (raw: string): Promise<void> => {
      await filterBox.updateComplete;
      const input = filterBox.shadowRoot?.querySelector('input') as HTMLInputElement;
      input.value = raw;
      input.dispatchEvent(new Event('input', { bubbles: true }));
      input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
      await filterBox.updateComplete;
      await el.updateComplete;
    };

    // Filtering by a webhook endpoint name maps to ?sourceId=ep-1 without ?source=.
    fetchedUrls.length = 0;
    await commitFilter('source:ci-hook');
    await vi.waitFor(() => {
      expect(fetchedUrls.length).toBe(1);
    });
    const afterEpParams = new URL(fetchedUrls[0], 'http://localhost').searchParams;
    expect(afterEpParams.get('sourceId')).toBe('ep-1');
    expect(afterEpParams.get('source')).toBeNull();

    // Switching source back to github maps to ?source=github without ?sourceId=.
    fetchedUrls.length = 0;
    await commitFilter('source:github');
    await vi.waitFor(() => {
      expect(fetchedUrls.length).toBe(1);
    });
    const afterKindParams = new URL(fetchedUrls[0], 'http://localhost').searchParams;
    expect(afterKindParams.get('source')).toBe('github');
    expect(afterKindParams.get('sourceId')).toBeNull();

    // Clearing the filter omits both source and sourceId params.
    fetchedUrls.length = 0;
    await commitFilter('');
    await vi.waitFor(() => {
      expect(fetchedUrls.length).toBe(1);
    });
    const afterClear = new URL(fetchedUrls[0], 'http://localhost').searchParams;
    expect(afterClear.get('source')).toBeNull();
    expect(afterClear.get('sourceId')).toBeNull();
  });

  it('seeds unregistered initialSourceKind into the filter box and sends ?source=', async () => {
    const fetchedUrls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        fetchedUrls.push(url);
        return Promise.resolve(jsonResponse({ events: [], totalCount: 0 }));
      })
    );

    const el = document.createElement('scion-trigger-event-list') as ScionTriggerEventList;
    el.projectId = 'proj-1';
    el.initialSourceKind = 'custom-src';
    document.body.appendChild(el);
    await el.updateComplete;
    await vi.waitFor(() => {
      expect(fetchedUrls.length).toBeGreaterThan(0);
    });

    const filterBox = el.shadowRoot?.querySelector('scion-filter-box') as HTMLElement & {
      value: string;
    };
    expect(filterBox.value).toBe('source:custom-src');
    expect(new URL(fetchedUrls[0], 'http://localhost').searchParams.get('source')).toBe(
      'custom-src'
    );
  });

  it('filters loaded events client-side with is:matched and renders shared validation messages', async () => {
    const evMatched = {
      id: 'ev-m',
      projectId: 'proj-1',
      source: { kind: 'webhook', id: 'ep-1' },
      type: 'webhook.received',
      subject: 'deploy/prod',
      dedupKey: 'd1',
      occurredAt: '2026-12-03T10:00:00Z',
      receivedAt: '2026-12-03T10:00:00Z',
      payloadBytes: 10,
      status: 'processed',
      matchCount: 2,
      fireCount: 1,
      createdAt: '2026-12-03T10:00:00Z',
    };
    const evUnmatched = {
      ...evMatched,
      id: 'ev-u',
      type: 'custom.ping',
      subject: 'health',
      matchCount: 0,
      fireCount: 0,
    };

    const fetchMock = vi
      .fn()
      .mockResolvedValue(jsonResponse({ events: [evMatched, evUnmatched], totalCount: 2 }));
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-trigger-event-list') as ScionTriggerEventList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-event-row]')).toHaveLength(2);
    });

    const filterBox = el.shadowRoot?.querySelector('scion-filter-box') as HTMLElement & {
      shadowRoot: ShadowRoot | null;
      updateComplete: Promise<boolean>;
    };
    await filterBox.updateComplete;
    const input = filterBox.shadowRoot?.querySelector('input') as HTMLInputElement;

    // Client-side is:matched filters without refetching
    const callsBefore = fetchMock.mock.calls.length;
    input.value = 'is:matched';
    input.dispatchEvent(new Event('input', { bubbles: true }));
    input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    await filterBox.updateComplete;
    await el.updateComplete;

    expect(fetchMock.mock.calls.length).toBe(callsBefore);
    expect(el.shadowRoot?.querySelectorAll('[data-event-row]')).toHaveLength(1);
    expect(el.shadowRoot?.querySelector('[data-event-row="ev-m"]')).toBeTruthy();

    // Unknown key renders the shared non-blocking warning
    input.value = 'bogus:123';
    input.dispatchEvent(new Event('input', { bubbles: true }));
    await filterBox.updateComplete;
    const warn = filterBox.shadowRoot?.querySelector('.feedback.warning');
    expect(warn?.textContent).toContain("Unknown key 'bogus'");

    // Invalid enum value renders the shared inline error
    input.value = 'status:notastatus';
    input.dispatchEvent(new Event('input', { bubbles: true }));
    await filterBox.updateComplete;
    const err = filterBox.shadowRoot?.querySelector('.feedback.error');
    expect(err?.textContent).toContain('invalid value "notastatus" for status');
  });

  it('shows history icon link when matches/fires > 0, hides when 0, and dispatches view-event-fires without opening detail', async () => {
    const baseEvent = {
      projectId: 'proj-1',
      source: { kind: 'webhook', id: 'ep-1' },
      type: 'webhook.received',
      subject: 'webhook:ep-1',
      occurredAt: '2026-11-20T10:00:00Z',
      receivedAt: '2026-11-20T10:00:00Z',
      payloadBytes: 10,
      status: 'processed',
      createdAt: '2026-11-20T10:00:00Z',
    };
    const evZero = { ...baseEvent, id: 'ev-zero', dedupKey: 'd-0', matchCount: 0, fireCount: 0 };
    const evMatchedNoFire = {
      ...baseEvent,
      id: 'ev-match-only',
      dedupKey: 'd-1',
      matchCount: 2,
      fireCount: 0,
    };
    const evFired = {
      ...baseEvent,
      id: 'ev-fired',
      dedupKey: 'd-2',
      matchCount: 1,
      fireCount: 1,
    };

    const requestedUrls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        requestedUrls.push(url);
        return Promise.resolve(
          jsonResponse({ events: [evZero, evMatchedNoFire, evFired], totalCount: 3 })
        );
      })
    );

    const el = document.createElement('scion-trigger-event-list') as ScionTriggerEventList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-event-row]')).toHaveLength(3);
    });

    // Hidden when Matches / Fires is 0 / 0
    expect(el.shadowRoot?.querySelector('[data-view-event-fires="ev-zero"]')).toBeNull();

    // Shown when matchCount > 0 (even if fireCount === 0, e.g. failed/waiting fires)
    const matchOnlyLink = el.shadowRoot?.querySelector(
      '[data-view-event-fires="ev-match-only"]'
    ) as HTMLAnchorElement | null;
    expect(matchOnlyLink).toBeTruthy();
    expect(matchOnlyLink?.getAttribute('href')).toBe(
      '/projects/proj-1/triggers?tab=history&eventId=ev-match-only'
    );
    expect(matchOnlyLink?.querySelector('sl-icon')?.getAttribute('name')).toBe('clock-history');

    // Shown when fireCount > 0
    const firedLink = el.shadowRoot?.querySelector(
      '[data-view-event-fires="ev-fired"]'
    ) as HTMLAnchorElement | null;
    expect(firedLink).toBeTruthy();
    expect(firedLink?.getAttribute('href')).toBe(
      '/projects/proj-1/triggers?tab=history&eventId=ev-fired'
    );

    // Clicking dispatches view-event-fires and does NOT open the row's event detail dialog
    const viewEvents: string[] = [];
    const navClicks: string[] = [];
    const onView = (e: Event) => {
      e.preventDefault();
      viewEvents.push((e as CustomEvent<{ eventId: string }>).detail.eventId);
    };
    const onNav = (e: Event) => {
      navClicks.push((e as CustomEvent<{ path: string }>).detail.path);
    };
    el.addEventListener('view-event-fires', onView);
    document.addEventListener('nav-click', onNav);
    try {
      firedLink?.click();
      await el.updateComplete;
      expect(viewEvents).toEqual(['ev-fired']);
      expect(navClicks).toEqual([]);
      expect(el.shadowRoot?.querySelector('[data-event-detail-dialog]')?.hasAttribute('open')).toBe(
        false
      );
      expect(requestedUrls.some((u) => u.includes('/trigger-events/ev-fired'))).toBe(false);

      // When no parent handles view-event-fires, falls back to navigateTo (nav-click)
      el.removeEventListener('view-event-fires', onView);
      matchOnlyLink?.click();
      expect(navClicks).toEqual(['/projects/proj-1/triggers?tab=history&eventId=ev-match-only']);
    } finally {
      el.removeEventListener('view-event-fires', onView);
      document.removeEventListener('nav-click', onNav);
    }
  });

  it('omits Why nothing fired block when noMatch is absent (byte-identical render)', async () => {
    setServerFlags({ 'hub.triggers': true });

    const ev = {
      id: 'ev-plain',
      projectId: 'proj-1',
      source: { kind: 'webhook', id: 'ep-1' },
      type: 'webhook.received',
      subject: 'webhook:ep-1',
      dedupKey: 'deliv-plain',
      occurredAt: '2026-11-20T10:00:00Z',
      receivedAt: '2026-11-20T10:00:00Z',
      payloadBytes: 10,
      status: 'processed',
      matchCount: 0,
      fireCount: 0,
      createdAt: '2026-11-20T10:00:00Z',
    };

    const fetchMock = vi.fn().mockImplementation((url: string) => {
      if (url.includes('/trigger-events/ev-plain')) {
        return Promise.resolve(jsonResponse(ev));
      }
      if (url.includes('/trigger-fires?eventId=ev-plain')) {
        return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
      }
      return Promise.resolve(jsonResponse({ events: [ev], totalCount: 1 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-trigger-event-list') as ScionTriggerEventList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-event-row]')).toHaveLength(1);
    });

    await el.openEventDetail('ev-plain');
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-event-nomatch-section]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-nomatch-explain-btn]')).toBeNull();
    expect(el.shadowRoot?.textContent).not.toContain('Why nothing fired');
    expect(el.shadowRoot?.textContent).not.toContain('Explain against current rules');
  });

  it('renders Why nothing fired candidates with resolved link, plain id, rev, reason, rejected_by, truncated and hiddenCount', async () => {
    setServerFlags({ 'hub.triggers': true });

    const ev = {
      id: 'ev-nm-1',
      projectId: 'proj-1',
      source: { kind: 'webhook', id: 'ep-1' },
      type: 'webhook.received',
      subject: 'webhook:ep-1',
      dedupKey: 'deliv-nm-1',
      occurredAt: '2026-11-20T10:00:00Z',
      receivedAt: '2026-11-20T10:00:00Z',
      payloadBytes: 12,
      status: 'processed',
      matchCount: 0,
      fireCount: 0,
      createdAt: '2026-11-20T10:00:00Z',
      noMatch: {
        v: 1,
        evaluated: 7,
        truncated: true,
        candidates: [
          {
            trigger_id: 'tr-resolved',
            revision: 4,
            outcome: 'no_match',
            reason: 'element_false',
            types: { match: true },
            rejected_by: { i: 2, class: 'false', reason: 'eval_failed' },
          },
          {
            trigger_id: 'tr-unresolved',
            revision: 1,
            outcome: 'skipped',
            reason: 'agent_messages_excluded',
            types: { match: true },
          },
        ],
        hiddenCount: 2,
      },
    };

    const fetchMock = vi.fn().mockImplementation((url: string) => {
      if (url.includes('/trigger-events/ev-nm-1')) {
        return Promise.resolve(jsonResponse(ev));
      }
      if (url.includes('/trigger-fires?eventId=ev-nm-1')) {
        return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
      }
      return Promise.resolve(jsonResponse({ events: [ev], totalCount: 1 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-trigger-event-list') as ScionTriggerEventList;
    el.projectId = 'proj-1';
    el.triggers = [
      {
        id: 'tr-resolved',
        projectId: 'proj-1',
        name: 'Deploy gate',
        source: { kind: 'webhook', id: 'ep-1' },
        match: { rules: [] },
        subject: {},
        status: 'active',
        revision: 4,
        authorizationRevision: 1,
        fireCount: 0,
        errorCount: 0,
        createdAt: '2026-11-20T09:00:00Z',
        updatedAt: '2026-11-20T09:00:00Z',
      },
    ];
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-event-row]')).toHaveLength(1);
    });

    await el.openEventDetail('ev-nm-1');
    await el.updateComplete;

    const section = el.shadowRoot?.querySelector('[data-event-nomatch-section]');
    expect(section).toBeTruthy();
    expect(section?.textContent).toContain('Why nothing fired');
    expect(section?.querySelector('[data-nomatch-summary]')?.textContent?.trim()).toBe(
      'Evaluated 7 candidates (showing top 2)'
    );

    // Candidate 0: resolved trigger renders as a safe link to ?tab=rules
    const row0 = section?.querySelector('[data-nomatch-candidate="tr-resolved"]');
    expect(row0).toBeTruthy();
    const link = row0?.querySelector(
      '[data-nomatch-trigger-link="tr-resolved"]'
    ) as HTMLAnchorElement | null;
    expect(link).toBeTruthy();
    expect(link?.getAttribute('href')).toBe('/projects/proj-1/triggers?tab=rules');
    expect(link?.textContent?.trim()).toBe('tr-resolved');
    expect(row0?.querySelector('[data-nomatch-rev]')?.textContent?.trim()).toBe('rev 4');
    expect(row0?.textContent).toContain('No match');
    expect(row0?.textContent).toContain('Rule false');
    expect(
      row0?.querySelector('[data-nomatch-rejected-by]')?.textContent?.replace(/\s+/g, ' ').trim()
    ).toBe('rejected at element #2 (False, Evaluation failed)');

    // Candidate 1: unresolved trigger renders as plain text, not a link
    const row1 = section?.querySelector('[data-nomatch-candidate="tr-unresolved"]');
    expect(row1).toBeTruthy();
    expect(row1?.querySelector('a')).toBeNull();
    expect(row1?.querySelector('[data-nomatch-trigger-id]')?.textContent?.trim()).toBe(
      'tr-unresolved'
    );
    expect(row1?.querySelector('[data-nomatch-rev]')?.textContent?.trim()).toBe('rev 1');
    expect(row1?.textContent).toContain('Skipped');
    expect(row1?.textContent).toContain('Agent messages excluded');
    expect(row1?.querySelector('[data-nomatch-rejected-by]')).toBeNull();

    // Hidden count
    expect(section?.querySelector('[data-nomatch-hidden]')?.textContent?.trim()).toBe(
      '2 additional candidates hidden'
    );

    // Clicking the resolved trigger link dispatches inspect-trigger and closes the dialog
    const inspected: string[] = [];
    el.addEventListener('inspect-trigger', (e: Event) => {
      e.preventDefault();
      inspected.push((e as CustomEvent<{ triggerId: string }>).detail.triggerId);
    });
    link?.click();
    await el.updateComplete;
    expect(inspected).toEqual(['tr-resolved']);
    expect(el.shadowRoot?.querySelector('[data-event-detail-dialog]')?.hasAttribute('open')).toBe(
      false
    );
  });

  it('renders sampled line when noMatch.sampled is true', async () => {
    setServerFlags({ 'hub.triggers': true });

    const ev = {
      id: 'ev-sampled',
      projectId: 'proj-1',
      source: { kind: 'webhook', id: 'ep-1' },
      type: 'webhook.received',
      subject: 'webhook:ep-1',
      dedupKey: 'deliv-sampled',
      occurredAt: '2026-11-20T10:00:00Z',
      receivedAt: '2026-11-20T10:00:00Z',
      payloadBytes: 12,
      status: 'processed',
      matchCount: 0,
      fireCount: 0,
      createdAt: '2026-11-20T10:00:00Z',
      noMatch: {
        v: 1,
        evaluated: 9,
        sampled: true,
      },
    };

    const fetchMock = vi.fn().mockImplementation((url: string) => {
      if (url.includes('/trigger-events/ev-sampled')) {
        return Promise.resolve(jsonResponse(ev));
      }
      if (url.includes('/trigger-fires?eventId=ev-sampled')) {
        return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
      }
      return Promise.resolve(jsonResponse({ events: [ev], totalCount: 1 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-trigger-event-list') as ScionTriggerEventList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-event-row]')).toHaveLength(1);
    });

    await el.openEventDetail('ev-sampled');
    await el.updateComplete;

    const section = el.shadowRoot?.querySelector('[data-event-nomatch-section]');
    expect(section).toBeTruthy();
    expect(section?.querySelector('[data-nomatch-sampled]')?.textContent?.trim()).toBe(
      'sampled: rate limit reached after 9 evaluated candidates'
    );
    expect(section?.querySelector('[data-nomatch-candidate]')).toBeNull();
    expect(section?.querySelector('[data-nomatch-hidden]')).toBeNull();
  });

  it('wires Explain against current rules button to simulate endpoint with delivery-time note', async () => {
    setServerFlags({ 'hub.triggers': true });

    const ev = {
      id: 'ev-exp',
      projectId: 'proj-1',
      source: { kind: 'webhook', id: 'ep-1' },
      type: 'webhook.received',
      subject: 'webhook:ep-1',
      dedupKey: 'deliv-exp',
      occurredAt: '2026-11-20T10:00:00Z',
      receivedAt: '2026-11-20T10:00:00Z',
      payloadBytes: 12,
      status: 'processed',
      matchCount: 0,
      fireCount: 0,
      createdAt: '2026-11-20T10:00:00Z',
      noMatch: {
        v: 1,
        evaluated: 1,
        candidates: [
          {
            trigger_id: 'tr-1',
            revision: 2,
            outcome: 'no_match',
            reason: 'types',
            types: { match: false },
          },
        ],
      },
    };

    let simulateBody = '';
    const fetchMock = vi.fn().mockImplementation((url: string, init?: RequestInit) => {
      if (url.includes('/triggers/simulate')) {
        simulateBody = typeof init?.body === 'string' ? init.body : '';
        return Promise.resolve(
          jsonResponse({
            event: {
              id: 'ev-exp',
              type: 'webhook.received',
              source: { kind: 'webhook', id: 'ep-1' },
              synthetic: false,
            },
            candidates: [
              {
                trigger: { id: 'tr-1', name: 'Live rule', revision: 5, status: 'active' },
                types: { match: true },
                elements: [{ i: 0, dialect: 'cel', class: 'matched', duration_ms: 1 }],
                unexecuted: [],
                matched_through: '1/1',
                decided_dialect: 'cel',
                outcome: 'matched',
              },
            ],
            notes: [],
            budgetUsedMs: 2,
          })
        );
      }
      if (url.includes('/trigger-events/ev-exp')) {
        return Promise.resolve(jsonResponse(ev));
      }
      if (url.includes('/trigger-fires?eventId=ev-exp')) {
        return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
      }
      return Promise.resolve(jsonResponse({ events: [ev], totalCount: 1 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-trigger-event-list') as ScionTriggerEventList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-event-row]')).toHaveLength(1);
    });

    await el.openEventDetail('ev-exp');
    await el.updateComplete;

    const note = el.shadowRoot?.querySelector('[data-nomatch-explain-note]');
    expect(note?.textContent?.trim()).toBe(
      'evaluated against current rules; the block above is as evaluated at delivery time'
    );

    const btn = el.shadowRoot?.querySelector('[data-nomatch-explain-btn]') as HTMLElement;
    expect(btn).toBeTruthy();
    expect(btn.textContent).toContain('Explain against current rules');

    btn.click();
    await vi.waitFor(async () => {
      await el.updateComplete;
      expect(el.shadowRoot?.querySelector('scion-trigger-match-trace')).toBeTruthy();
    });
    expect(JSON.parse(simulateBody)).toEqual({ eventId: 'ev-exp' });
  });

  it('maps unknown noMatch tokens to unknown without leaking raw text', async () => {
    setServerFlags({ 'hub.triggers': true });

    const ev = {
      id: 'ev-unk',
      projectId: 'proj-1',
      source: { kind: 'webhook', id: 'ep-1' },
      type: 'webhook.received',
      subject: 'webhook:ep-1',
      dedupKey: 'deliv-unk',
      occurredAt: '2026-11-20T10:00:00Z',
      receivedAt: '2026-11-20T10:00:00Z',
      payloadBytes: 12,
      status: 'processed',
      matchCount: 0,
      fireCount: 0,
      createdAt: '2026-11-20T10:00:00Z',
      noMatch: {
        v: 1,
        evaluated: 1,
        candidates: [
          {
            trigger_id: 'tr-unk',
            revision: 1,
            outcome: 'evil_outcome_token',
            reason: 'evil_reason_token',
            types: { match: true },
            rejected_by: { i: 0, class: 'evil_class_token', reason: 'evil_rej_reason' },
          },
        ],
      },
    };

    const fetchMock = vi.fn().mockImplementation((url: string) => {
      if (url.includes('/trigger-events/ev-unk')) {
        return Promise.resolve(jsonResponse(ev));
      }
      if (url.includes('/trigger-fires?eventId=ev-unk')) {
        return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
      }
      return Promise.resolve(jsonResponse({ events: [ev], totalCount: 1 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const el = document.createElement('scion-trigger-event-list') as ScionTriggerEventList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-event-row]')).toHaveLength(1);
    });

    await el.openEventDetail('ev-unk');
    await el.updateComplete;

    const section = el.shadowRoot?.querySelector('[data-event-nomatch-section]');
    expect(section).toBeTruthy();
    const htmlStr = section?.innerHTML ?? '';
    expect(htmlStr).not.toContain('evil_outcome_token');
    expect(htmlStr).not.toContain('evil_reason_token');
    expect(htmlStr).not.toContain('evil_class_token');
    expect(htmlStr).not.toContain('evil_rej_reason');
    expect(section?.querySelector('[data-token-kind="nomatch-outcome"]')?.textContent?.trim()).toBe(
      'unknown'
    );
    expect(section?.querySelector('[data-token-kind="nomatch-reason"]')?.textContent?.trim()).toBe(
      'unknown'
    );
    expect(
      section?.querySelector('[data-nomatch-rejected-by]')?.textContent?.replace(/\s+/g, ' ').trim()
    ).toBe('rejected at element #0 (unknown, unknown)');
  });

  it('contains zero trigger_no_match_trace flag text across web/src', () => {
    const srcRoot = resolve(import.meta.dirname, '..', '..');
    const hits: string[] = [];
    const walk = (dir: string) => {
      for (const entry of readdirSync(dir)) {
        const full = join(dir, entry);
        const st = statSync(full);
        if (st.isDirectory()) {
          walk(full);
        } else if (!entry.endsWith('.test.ts') && /\.(ts|tsx|js|mjs|css|html)$/.test(entry)) {
          const text = readFileSync(full, 'utf8');
          if (text.includes('trigger_no_match_trace')) {
            hits.push(full);
          }
        }
      }
    };
    walk(srcRoot);
    expect(hits).toEqual([]);
  });

  it('renders a TEST badge on events with attributes.test="true" and omits it on normal events', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(
        jsonResponse({
          events: [
            {
              id: 'ev-test-1',
              projectId: 'proj-1',
              source: { kind: 'webhook', id: 'ep-1' },
              type: 'webhook.received',
              subject: 'webhook:ep-1',
              dedupKey: 'test-1234',
              attributes: { test: 'true', test_by: 'user:u1', remote_ip: 'internal' },
              payloadBytes: 12,
              status: 'processed',
              matchCount: 1,
              fireCount: 1,
              occurredAt: '2026-12-14T16:00:00Z',
              receivedAt: '2026-12-14T16:00:00Z',
              createdAt: '2026-12-14T16:00:00Z',
            },
            {
              id: 'ev-real-2',
              projectId: 'proj-1',
              source: { kind: 'webhook', id: 'ep-1' },
              type: 'webhook.deploy',
              subject: 'webhook:ep-1',
              dedupKey: 'real-5678',
              attributes: {},
              payloadBytes: 12,
              status: 'processed',
              matchCount: 0,
              fireCount: 0,
              occurredAt: '2026-12-14T16:00:00Z',
              receivedAt: '2026-12-14T16:00:00Z',
              createdAt: '2026-12-14T16:00:00Z',
            },
          ],
          totalCount: 2,
        })
      )
    );

    const el = document.createElement('scion-trigger-event-list') as ScionTriggerEventList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await vi.waitFor(async () => {
      await el.updateComplete;
      expect(el.shadowRoot?.querySelector('[data-event-row="ev-test-1"]')).not.toBeNull();
    });

    const testBadge = el.shadowRoot?.querySelector('[data-test-event-badge="ev-test-1"]');
    expect(testBadge).not.toBeNull();
    expect(testBadge?.textContent?.trim()).toBe('TEST');
    expect(el.shadowRoot?.querySelector('[data-test-event-badge="ev-real-2"]')).toBeNull();
  });
});
