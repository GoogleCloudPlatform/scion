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

import { describe, it, expect, afterEach, vi } from 'vitest';
import './trigger-fire-list.js';
import type { ScionTriggerFireList } from './trigger-fire-list.js';
import type { TriggerDefinition } from './types.js';
import { clearSourceExtensionsForTests, registerEventColumns } from './source-extensions.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('scion-trigger-fire-list', () => {
  afterEach(() => {
    clearSourceExtensionsForTests();
    vi.restoreAllMocks();
    document.body.innerHTML = '';
  });

  it('renders waiting, expired, coalescing, deferred, and fired statuses generically with timestamps', async () => {
    const fires = [
      {
        id: 'f-wait',
        triggerId: 'tr-1',
        eventId: 'ev-1',
        projectId: 'proj-1',
        actionType: 'message',
        status: 'waiting',
        waitUntil: '2026-11-21T10:00:00Z',
        startedAt: '2026-11-20T10:00:00Z',
      },
      {
        id: 'f-exp',
        triggerId: 'tr-1',
        eventId: 'ev-2',
        projectId: 'proj-1',
        actionType: 'message',
        status: 'expired',
        error: 'offline queue ttl expired',
        startedAt: '2026-11-20T09:00:00Z',
      },
      {
        id: 'f-coal',
        triggerId: 'tr-2',
        eventId: 'ev-3',
        projectId: 'proj-1',
        actionType: 'dispatch_agent',
        status: 'coalescing',
        notBefore: '2026-11-20T10:05:00Z',
        startedAt: '2026-11-20T10:04:00Z',
      },
      {
        id: 'f-def',
        triggerId: 'tr-2',
        eventId: 'ev-4',
        projectId: 'proj-1',
        actionType: 'dispatch_agent',
        status: 'deferred',
        notBefore: '2026-11-20T10:10:00Z',
        deferredAt: '2026-11-20T10:02:00Z',
        startedAt: '2026-11-20T10:01:00Z',
      },
      {
        id: 'f-fired',
        triggerId: 'tr-2',
        eventId: 'ev-5',
        projectId: 'proj-1',
        actionType: 'dispatch_agent',
        status: 'fired',
        resultRef: 'agent-uuid-1234',
        startedAt: '2026-11-20T08:00:00Z',
      },
    ];

    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(jsonResponse({ fires, totalCount: fires.length }))
    );

    const el = document.createElement('scion-trigger-fire-list') as ScionTriggerFireList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-fire-status="waiting"]')).toBeTruthy();
    expect(el.shadowRoot?.querySelector('[data-fire-wait-until="f-wait"]')).toBeTruthy();
    expect(el.shadowRoot?.querySelector('[data-fire-status="expired"]')).toBeTruthy();
    expect(el.shadowRoot?.querySelector('[data-fire-status="coalescing"]')).toBeTruthy();
    expect(el.shadowRoot?.querySelector('[data-fire-not-before="f-coal"]')).toBeTruthy();
    expect(el.shadowRoot?.querySelector('[data-fire-status="deferred"]')).toBeTruthy();
    expect(el.shadowRoot?.querySelector('[data-fire-deferred-at="f-def"]')).toBeTruthy();
    expect(el.shadowRoot?.querySelector('[data-fire-not-before="f-def"]')).toBeTruthy();

    const agentLink = el.shadowRoot?.querySelector(
      '[data-fire-agent-link="agent-uuid-1234"]'
    ) as HTMLAnchorElement;
    expect(agentLink).toBeTruthy();
    expect(agentLink.getAttribute('href')).toBe('/agents/agent-uuid-1234');
  });

  it('ignores stale out-of-order responses when filters change rapidly (O3)', async () => {
    let resolveFirst!: (res: Response) => void;
    let callCount = 0;
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation(() => {
        callCount++;
        if (callCount === 1) {
          return new Promise<Response>((resolve) => {
            resolveFirst = resolve;
          });
        }
        return Promise.resolve(
          jsonResponse({
            fires: [
              {
                id: 'f-fresh',
                triggerId: 'tr-2',
                eventId: 'ev-2',
                projectId: 'proj-1',
                status: 'fired',
                startedAt: '2026-11-20T10:00:00Z',
              },
            ],
            totalCount: 1,
          })
        );
      })
    );

    const el = document.createElement('scion-trigger-fire-list') as ScionTriggerFireList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await el.updateComplete;

    // Trigger a second load before the first resolves.
    const secondLoad = el.loadFires(false);
    await secondLoad;
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-fire-row="f-fresh"]')).toBeTruthy();

    // Now resolve the first (stale) request — it must NOT overwrite f-fresh.
    resolveFirst(
      jsonResponse({
        fires: [
          {
            id: 'f-stale',
            triggerId: 'tr-1',
            eventId: 'ev-1',
            projectId: 'proj-1',
            status: 'failed',
            startedAt: '2026-11-20T09:00:00Z',
          },
        ],
        totalCount: 1,
      })
    );
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('[data-fire-row="f-fresh"]')).toBeTruthy();
    expect(el.shadowRoot?.querySelector('[data-fire-row="f-stale"]')).toBeNull();
  });

  it('renders notify agent-sink rows as notification without an event link while preserving status and reason', async () => {
    const fires = [
      {
        id: 'f-notify-ok',
        triggerId: 'tr-1',
        eventId: 'bucket-uuid-no-event-row-1',
        projectId: 'proj-1',
        actionType: 'notify',
        actionIndex: -1,
        status: 'fired',
        resultRef: 'msg-123',
        startedAt: '2026-11-28T10:00:00Z',
      },
      {
        id: 'f-notify-fail',
        triggerId: 'tr-1',
        eventId: 'bucket-uuid-no-event-row-2',
        projectId: 'proj-1',
        actionType: 'notify',
        actionIndex: -1,
        status: 'refused',
        error: 'author no longer permitted to message agent ops-agent',
        startedAt: '2026-11-28T09:50:00Z',
      },
      {
        id: 'f-normal',
        triggerId: 'tr-1',
        eventId: 'ev-real-1234',
        projectId: 'proj-1',
        actionType: 'message',
        actionIndex: 0,
        status: 'failed',
        error: 'target offline',
        startedAt: '2026-11-28T09:40:00Z',
      },
    ];

    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(jsonResponse({ fires, totalCount: fires.length }))
    );

    const el = document.createElement('scion-trigger-fire-list') as ScionTriggerFireList;
    el.projectId = 'proj-1';
    const inspected: string[] = [];
    el.addEventListener('inspect-event', (e) => {
      inspected.push((e as CustomEvent<{ eventId: string }>).detail.eventId);
    });
    document.body.appendChild(el);
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    // Notify rows render as "notification (agent sink)", never "notify #0".
    const notifyLabelOk = el.shadowRoot?.querySelector('[data-fire-action-label="f-notify-ok"]');
    expect(notifyLabelOk?.textContent?.trim()).toBe('notification (agent sink)');
    expect(el.shadowRoot?.textContent).not.toContain('notify #0');

    // Notify rows have no event link / inspect button and never trigger event lookups.
    const notifyRowOk = el.shadowRoot?.querySelector('[data-fire-row="f-notify-ok"]');
    expect(notifyRowOk?.querySelector('[data-inspect-event]')).toBeNull();
    expect(notifyRowOk?.querySelector('[data-fire-no-event="f-notify-ok"]')).toBeTruthy();

    const notifyRowFail = el.shadowRoot?.querySelector('[data-fire-row="f-notify-fail"]');
    expect(notifyRowFail?.querySelector('[data-inspect-event]')).toBeNull();
    expect(notifyRowFail?.querySelector('[data-fire-status="refused"]')).toBeTruthy();
    expect(
      notifyRowFail?.querySelector('[data-fire-error="f-notify-fail"]')?.textContent
    ).toContain('author no longer permitted to message agent ops-agent');

    // Normal action row still renders actionIndex + 1 and clickable event link.
    const normalLabel = el.shadowRoot?.querySelector('[data-fire-action-label="f-normal"]');
    expect(normalLabel?.textContent?.trim()).toBe('message #1');
    const normalEventBtn = el.shadowRoot?.querySelector(
      '[data-inspect-event="ev-real-1234"]'
    ) as HTMLButtonElement;
    expect(normalEventBtn).toBeTruthy();
    normalEventBtn.click();
    expect(inspected).toEqual(['ev-real-1234']);
  });

  it('aborts in-flight event fetches on project switch and ignores stale responses (#10168)', async () => {
    registerEventColumns('demo-source', {
      columns: () => [
        {
          id: 'repo',
          header: 'Repo',
          render: (ev): string => ev.attributes?.['repo'] ?? '—',
        },
      ],
    });

    const triggers: TriggerDefinition[] = [
      {
        id: 'tr-1',
        projectId: 'proj-a',
        name: 'Demo Rule',
        source: { kind: 'demo-source', id: '' },
        match: { types: ['push'], rules: [] },
        actions: [{ type: 'message', agentId: 'ag-1', message: 'hi' }],
        subject: { mode: 'new' },
        status: 'active',
        createdAt: '2026-11-28T00:00:00Z',
        updatedAt: '2026-11-28T00:00:00Z',
      },
    ];

    let projAEventSignal: AbortSignal | undefined;
    let resolveProjAEvent!: (res: Response) => void;

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((input: string | URL | Request, init?: RequestInit) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        if (url.includes('/projects/proj-a/trigger-fires')) {
          return Promise.resolve(
            jsonResponse({
              fires: [
                {
                  id: 'f-a',
                  triggerId: 'tr-1',
                  eventId: 'ev-shared',
                  projectId: 'proj-a',
                  actionType: 'message',
                  status: 'fired',
                  startedAt: '2026-11-28T10:00:00Z',
                },
              ],
              totalCount: 1,
            })
          );
        }
        if (url.includes('/projects/proj-a/trigger-events/ev-shared')) {
          projAEventSignal = init?.signal ?? undefined;
          return new Promise<Response>((resolve) => {
            resolveProjAEvent = resolve;
          });
        }
        if (url.includes('/projects/proj-b/trigger-fires')) {
          return Promise.resolve(
            jsonResponse({
              fires: [
                {
                  id: 'f-b',
                  triggerId: 'tr-1',
                  eventId: 'ev-shared',
                  projectId: 'proj-b',
                  actionType: 'message',
                  status: 'fired',
                  startedAt: '2026-11-28T10:05:00Z',
                },
              ],
              totalCount: 1,
            })
          );
        }
        if (url.includes('/projects/proj-b/trigger-events/ev-shared')) {
          return Promise.resolve(
            jsonResponse({
              id: 'ev-shared',
              projectId: 'proj-b',
              type: 'push',
              source: { kind: 'demo-source', id: '' },
              status: 'processed',
              receivedAt: '2026-11-28T10:05:00Z',
              matchCount: 1,
              fireCount: 1,
              attributes: { repo: 'org/proj-b' },
            })
          );
        }
        return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
      })
    );

    const el = document.createElement('scion-trigger-fire-list') as ScionTriggerFireList;
    el.projectId = 'proj-a';
    el.triggers = triggers;
    el.active = true;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-fire-row="f-a"]')).toBeTruthy();
      expect(resolveProjAEvent).toBeDefined();
    });
    expect(projAEventSignal).toBeDefined();
    expect(projAEventSignal?.aborted).toBe(false);

    // Switch project while proj-a event fetch is still in flight.
    el.projectId = 'proj-b';

    await vi.waitFor(() => {
      const cell = el.shadowRoot?.querySelector('[data-fire-row="f-b"] [data-ext-col-cell="repo"]');
      expect(cell?.textContent?.trim()).toBe('org/proj-b');
    });
    expect(projAEventSignal?.aborted).toBe(true);

    // Resolve the stale proj-a event response — it must NOT overwrite proj-b's view.
    resolveProjAEvent(
      jsonResponse({
        id: 'ev-shared',
        projectId: 'proj-a',
        type: 'push',
        source: { kind: 'demo-source', id: '' },
        status: 'processed',
        receivedAt: '2026-11-28T10:00:00Z',
        matchCount: 1,
        fireCount: 1,
        attributes: { repo: 'org/stale-proj-a' },
      })
    );
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;

    const cell = el.shadowRoot?.querySelector('[data-fire-row="f-b"] [data-ext-col-cell="repo"]');
    expect(cell?.textContent?.trim()).toBe('org/proj-b');
  });

  it('aborts in-flight event fetches on tab leave and re-fetches cleanly on return (#10168)', async () => {
    registerEventColumns('demo-source', {
      columns: () => [
        {
          id: 'repo',
          header: 'Repo',
          render: (ev): string => ev.attributes?.['repo'] ?? '—',
        },
      ],
    });

    const triggers: TriggerDefinition[] = [
      {
        id: 'tr-1',
        projectId: 'proj-1',
        name: 'Demo Rule',
        source: { kind: 'demo-source', id: '' },
        match: { types: ['push'], rules: [] },
        actions: [{ type: 'message', agentId: 'ag-1', message: 'hi' }],
        subject: { mode: 'new' },
        status: 'active',
        createdAt: '2026-11-28T00:00:00Z',
        updatedAt: '2026-11-28T00:00:00Z',
      },
    ];

    let eventFetchCount = 0;
    let firstSignal: AbortSignal | undefined;
    let secondSignal: AbortSignal | undefined;
    let resolveFirstEvent!: (res: Response) => void;

    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((input: string | URL | Request, init?: RequestInit) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        if (url.includes('/trigger-fires')) {
          return Promise.resolve(
            jsonResponse({
              fires: [
                {
                  id: 'f-1',
                  triggerId: 'tr-1',
                  eventId: 'ev-1',
                  projectId: 'proj-1',
                  actionType: 'message',
                  status: 'fired',
                  startedAt: '2026-11-28T10:00:00Z',
                },
              ],
              totalCount: 1,
            })
          );
        }
        if (url.includes('/trigger-events/ev-1')) {
          eventFetchCount++;
          if (eventFetchCount === 1) {
            firstSignal = init?.signal ?? undefined;
            return new Promise<Response>((resolve) => {
              resolveFirstEvent = resolve;
            });
          }
          secondSignal = init?.signal ?? undefined;
          return Promise.resolve(
            jsonResponse({
              id: 'ev-1',
              projectId: 'proj-1',
              type: 'push',
              source: { kind: 'demo-source', id: '' },
              status: 'processed',
              receivedAt: '2026-11-28T10:00:00Z',
              matchCount: 1,
              fireCount: 1,
              attributes: { repo: 'org/fresh-after-return' },
            })
          );
        }
        return Promise.resolve(jsonResponse({ fires: [], totalCount: 0 }));
      })
    );

    const el = document.createElement('scion-trigger-fire-list') as ScionTriggerFireList;
    el.projectId = 'proj-1';
    el.triggers = triggers;
    el.active = true;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-fire-row="f-1"]')).toBeTruthy();
      expect(resolveFirstEvent).toBeDefined();
    });
    expect(firstSignal).toBeDefined();
    expect(firstSignal?.aborted).toBe(false);

    // Leave the History tab while the event fetch is in flight.
    el.active = false;
    await el.updateComplete;
    expect(firstSignal?.aborted).toBe(true);

    // Stale response resolving after tab leave must not populate the view or cache.
    resolveFirstEvent(
      jsonResponse({
        id: 'ev-1',
        projectId: 'proj-1',
        type: 'push',
        source: { kind: 'demo-source', id: '' },
        status: 'processed',
        receivedAt: '2026-11-28T10:00:00Z',
        matchCount: 1,
        fireCount: 1,
        attributes: { repo: 'org/stale-after-leave' },
      })
    );
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;
    expect(
      el.shadowRoot
        ?.querySelector('[data-fire-row="f-1"] [data-ext-col-cell="repo"]')
        ?.textContent?.trim()
    ).toBe('—');

    // Return to the History tab — should fetch fresh with a new non-aborted signal.
    el.active = true;
    await vi.waitFor(() => {
      const cell = el.shadowRoot?.querySelector('[data-fire-row="f-1"] [data-ext-col-cell="repo"]');
      expect(cell?.textContent?.trim()).toBe('org/fresh-after-return');
    });
    expect(eventFetchCount).toBe(2);
    expect(secondSignal).toBeDefined();
    expect(secondSignal?.aborted).toBe(false);
  });

  it('filters fires by eventId, renders a removable chip, and restores the full list when cleared', async () => {
    const fireForEv1 = {
      id: 'f-ev1',
      triggerId: 'tr-1',
      eventId: 'ev-target-123456',
      projectId: 'proj-1',
      actionType: 'message',
      status: 'fired',
      startedAt: '2026-11-20T10:00:00Z',
    };
    const fireForEv2 = {
      id: 'f-ev2',
      triggerId: 'tr-1',
      eventId: 'ev-other',
      projectId: 'proj-1',
      actionType: 'message',
      status: 'fired',
      startedAt: '2026-11-20T09:00:00Z',
    };

    const fetchedUrls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        fetchedUrls.push(url);
        const parsed = new URL(url, 'http://localhost');
        const eventId = parsed.searchParams.get('eventId');
        const fires = eventId === 'ev-target-123456' ? [fireForEv1] : [fireForEv1, fireForEv2];
        return Promise.resolve(jsonResponse({ fires, totalCount: fires.length }));
      })
    );

    const el = document.createElement('scion-trigger-fire-list') as ScionTriggerFireList;
    el.projectId = 'proj-1';
    el.eventId = 'ev-target-123456';
    const cleared: number[] = [];
    el.addEventListener('clear-event-filter', () => cleared.push(1));
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-fire-row]')).toHaveLength(1);
    });

    expect(
      fetchedUrls.every(
        (u) => new URL(u, 'http://localhost').searchParams.get('eventId') === 'ev-target-123456'
      )
    ).toBe(true);
    expect(el.shadowRoot?.querySelector('[data-fire-row="f-ev1"]')).toBeTruthy();
    expect(el.shadowRoot?.querySelector('[data-fire-row="f-ev2"]')).toBeNull();

    const chip = el.shadowRoot?.querySelector(
      '[data-filter-event-chip="ev-target-123456"]'
    ) as HTMLElement | null;
    expect(chip).toBeTruthy();
    expect(chip?.hasAttribute('removable')).toBe(true);
    expect(chip?.getAttribute('title')).toBe('Event: ev-target-123456');

    // Remove the chip -> clears eventId, dispatches clear-event-filter, reloads full list
    fetchedUrls.length = 0;
    chip?.dispatchEvent(new CustomEvent('sl-remove', { bubbles: true }));
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-fire-row]')).toHaveLength(2);
    });

    expect(cleared).toHaveLength(1);
    expect(el.eventId).toBe('');
    expect(el.shadowRoot?.querySelector('[data-filter-event-chip]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-active-fire-filters]')).toBeNull();
    expect(
      fetchedUrls.some((u) => new URL(u, 'http://localhost').searchParams.get('eventId') === null)
    ).toBe(true);
  });

  it('renders an error alert while keeping the removable event chip when filtered fetch fails', async () => {
    let failNext = true;
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation(() => {
        if (failNext) {
          return Promise.resolve(jsonResponse({ error: { message: 'event filter failed' } }, 500));
        }
        return Promise.resolve(
          jsonResponse({
            fires: [
              {
                id: 'f-ok',
                triggerId: 'tr-1',
                eventId: 'ev-ok',
                projectId: 'proj-1',
                status: 'fired',
                startedAt: '2026-11-20T10:00:00Z',
              },
            ],
            totalCount: 1,
          })
        );
      })
    );

    const el = document.createElement('scion-trigger-fire-list') as ScionTriggerFireList;
    el.projectId = 'proj-1';
    el.eventId = 'ev-bad';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('sl-alert[variant="danger"]')?.textContent).toContain(
        'event filter failed'
      );
    });

    const chip = el.shadowRoot?.querySelector('[data-filter-event-chip="ev-bad"]');
    expect(chip).toBeTruthy();

    // Clearing the chip recovers by fetching the full list
    failNext = false;
    chip?.dispatchEvent(new CustomEvent('sl-remove', { bubbles: true }));
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-fire-row="f-ok"]')).toBeTruthy();
    });
    expect(el.shadowRoot?.querySelector('sl-alert[variant="danger"]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-filter-event-chip]')).toBeNull();
  });
});
