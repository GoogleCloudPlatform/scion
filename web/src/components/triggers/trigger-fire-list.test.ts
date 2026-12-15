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

  it('filters fires by event:, renders a removable chip, and restores the full list when cleared', async () => {
    const targetEventUuid = '44444444-4444-4444-8444-444444444444';
    const otherEventUuid = '55555555-5555-4555-8555-555555555555';
    const fireForEv1 = {
      id: 'f-ev1',
      triggerId: 'tr-1',
      eventId: targetEventUuid,
      projectId: 'proj-1',
      actionType: 'message',
      status: 'fired',
      startedAt: '2026-11-20T10:00:00Z',
    };
    const fireForEv2 = {
      id: 'f-ev2',
      triggerId: 'tr-1',
      eventId: otherEventUuid,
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
        const fires = eventId === targetEventUuid ? [fireForEv1] : [fireForEv1, fireForEv2];
        return Promise.resolve(jsonResponse({ fires, totalCount: fires.length }));
      })
    );

    const el = document.createElement('scion-trigger-fire-list') as ScionTriggerFireList;
    el.projectId = 'proj-1';
    el.initialQuery = `event:${targetEventUuid}`;
    const queryChanges: string[] = [];
    el.addEventListener('filter-query-change', (e) => {
      queryChanges.push((e as CustomEvent<{ value: string }>).detail.value);
    });
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-fire-row]')).toHaveLength(1);
    });

    expect(
      fetchedUrls.every(
        (u) => new URL(u, 'http://localhost').searchParams.get('eventId') === targetEventUuid
      )
    ).toBe(true);
    expect(el.shadowRoot?.querySelector('[data-fire-row="f-ev1"]')).toBeTruthy();
    expect(el.shadowRoot?.querySelector('[data-fire-row="f-ev2"]')).toBeNull();

    const chip = el.shadowRoot?.querySelector(
      `[data-event-filter-chip="${targetEventUuid}"]`
    ) as HTMLElement | null;
    expect(chip).toBeTruthy();
    expect(chip?.getAttribute('title')).toBe(targetEventUuid);
    expect(chip?.querySelector('code')?.textContent?.trim()).toBe(targetEventUuid.slice(0, 8));

    // Remove the chip -> clears event:, dispatches filter-query-change, reloads full list
    fetchedUrls.length = 0;
    const clearBtn = el.shadowRoot?.querySelector(
      '[data-clear-event-chip]'
    ) as HTMLButtonElement | null;
    clearBtn?.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-fire-row]')).toHaveLength(2);
    });

    expect(queryChanges).toEqual(['']);
    expect(el.shadowRoot?.querySelector('[data-event-filter-chip]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-active-filter-chips]')).toBeNull();
    expect(
      fetchedUrls.some((u) => new URL(u, 'http://localhost').searchParams.get('eventId') === null)
    ).toBe(true);
  });

  it('renders an error alert while keeping the removable event chip when filtered fetch fails', async () => {
    const badEventUuid = '66666666-6666-4666-8666-666666666666';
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
                eventId: '77777777-7777-4777-8777-777777777777',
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
    el.initialQuery = `event:${badEventUuid}`;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('sl-alert[variant="danger"]')?.textContent).toContain(
        'event filter failed'
      );
    });

    const chip = el.shadowRoot?.querySelector(`[data-event-filter-chip="${badEventUuid}"]`);
    expect(chip).toBeTruthy();

    // Clearing the chip recovers by fetching the full list
    failNext = false;
    const clearBtn = el.shadowRoot?.querySelector(
      '[data-clear-event-chip]'
    ) as HTMLButtonElement | null;
    clearBtn?.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-fire-row="f-ok"]')).toBeTruthy();
    });
    expect(el.shadowRoot?.querySelector('sl-alert[variant="danger"]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-event-filter-chip]')).toBeNull();
  });

  it('reloads and recovers when clearing a client-only event chip after a failed filtered fetch', async () => {
    const shortEventId = 'ev-short-123';
    let fetchCount = 0;
    let failNext = true;
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation(() => {
        fetchCount++;
        if (failNext) {
          return Promise.resolve(
            jsonResponse({ error: { message: 'filtered fetch failed' } }, 500)
          );
        }
        return Promise.resolve(
          jsonResponse({
            fires: [
              {
                id: 'f-recovered',
                triggerId: 'tr-1',
                eventId: '88888888-8888-4888-8888-888888888888',
                projectId: 'proj-1',
                status: 'failed',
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
    // Non-UUID event: is client-only so serverKey stays 'status=failed' before and after chip clear;
    // only the error-recovery branch triggers the reload.
    el.initialQuery = `event:${shortEventId} status:failed`;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('sl-alert[variant="danger"]')?.textContent).toContain(
        'filtered fetch failed'
      );
    });
    const callsBeforeClear = fetchCount;

    const chip = el.shadowRoot?.querySelector(
      `[data-event-filter-chip="${shortEventId}"]`
    ) as HTMLElement | null;
    expect(chip).toBeTruthy();
    expect(chip?.getAttribute('title')).toBe(shortEventId);

    failNext = false;
    const clearBtn = el.shadowRoot?.querySelector(
      '[data-clear-event-chip]'
    ) as HTMLButtonElement | null;
    clearBtn?.click();

    await vi.waitFor(() => {
      expect(fetchCount).toBe(callsBeforeClear + 1);
      expect(el.shadowRoot?.querySelector('[data-fire-row="f-recovered"]')).toBeTruthy();
    });
    expect(el.shadowRoot?.querySelector('sl-alert[variant="danger"]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-event-filter-chip]')).toBeNull();
  });

  it('filters fires via shared filter-box, renders removable event chip, and shows validation feedback', async () => {
    const eventUuid = '11111111-1111-4111-8111-111111111111';
    const triggerUuid = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';
    const fires = [
      {
        id: 'f-1',
        triggerId: triggerUuid,
        eventId: eventUuid,
        projectId: 'proj-1',
        actionType: 'exec',
        status: 'failed',
        error: 'command exited with timeout',
        decidedDialect: 'cel',
        matchedThrough: 'rule[0]',
        execSummary: { outcome: 'timed_out', exitCode: 124, durationMs: 5000, outputBytes: 0 },
        startedAt: '2026-12-03T10:00:00Z',
      },
      {
        id: 'f-2',
        triggerId: triggerUuid,
        eventId: '22222222-2222-4222-8222-222222222222',
        projectId: 'proj-1',
        actionType: 'message',
        status: 'fired',
        resultRef: 'msg-42',
        decidedDialect: 'system_one',
        startedAt: '2026-12-03T09:00:00Z',
      },
    ];

    const fetchedUrls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn().mockImplementation((url: string) => {
        fetchedUrls.push(url);
        return Promise.resolve(jsonResponse({ fires, totalCount: fires.length }));
      })
    );

    const el = document.createElement('scion-trigger-fire-list') as ScionTriggerFireList;
    el.projectId = 'proj-1';
    el.triggers = [
      {
        id: triggerUuid,
        projectId: 'proj-1',
        name: 'deploy-bot',
        source: { kind: 'webhook', id: 'ep-1' },
        match: { rules: [{ dialect: 'cel', expr: 'true' }] },
        subject: {},
        status: 'active',
        authorizationRevision: 1,
        fireCount: 2,
        errorCount: 1,
        createdAt: '2026-12-01T00:00:00Z',
        updatedAt: '2026-12-01T00:00:00Z',
      },
    ];
    el.initialQuery = `event:${eventUuid} status:failed`;
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(fetchedUrls.length).toBe(1);
    });
    await el.updateComplete;

    // Initial fetch maps event: and status: to server params
    const initialParams = new URL(fetchedUrls[0], 'http://localhost').searchParams;
    expect(initialParams.get('eventId')).toBe(eventUuid);
    expect(initialParams.get('status')).toBe('failed');

    // Removable event chip is rendered from the query with decorative aria-hidden icon (N5)
    const chip = el.shadowRoot?.querySelector(`[data-event-filter-chip="${eventUuid}"]`);
    expect(chip).toBeTruthy();
    expect(chip?.querySelector('sl-icon[name="funnel"]')?.getAttribute('aria-hidden')).toBe('true');

    // Clicking the chip clear button removes event: while preserving status:failed and refetches
    fetchedUrls.length = 0;
    const clearBtn = el.shadowRoot?.querySelector('[data-clear-event-chip]') as HTMLButtonElement;
    clearBtn.click();
    await vi.waitFor(() => {
      expect(fetchedUrls.length).toBe(1);
    });
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('[data-event-filter-chip]')).toBeNull();
    const afterChipParams = new URL(fetchedUrls[0], 'http://localhost').searchParams;
    expect(afterChipParams.get('eventId')).toBeNull();
    expect(afterChipParams.get('status')).toBe('failed');

    // Shared filter-box renders unknown-key warning and invalid-enum error
    const filterBox = el.shadowRoot?.querySelector('scion-filter-box') as HTMLElement & {
      shadowRoot: ShadowRoot | null;
      updateComplete: Promise<boolean>;
    };
    await filterBox.updateComplete;
    const input = filterBox.shadowRoot?.querySelector('input') as HTMLInputElement;

    input.value = 'unknownkey:abc';
    input.dispatchEvent(new Event('input', { bubbles: true }));
    await filterBox.updateComplete;
    expect(filterBox.shadowRoot?.querySelector('.feedback.warning')?.textContent).toContain(
      "Unknown key 'unknownkey'"
    );

    input.value = 'status:bogus';
    input.dispatchEvent(new Event('input', { bubbles: true }));
    await filterBox.updateComplete;
    expect(filterBox.shadowRoot?.querySelector('.feedback.error')?.textContent).toContain(
      'invalid value "bogus" for status'
    );

    // Extended free text matches execSummary.outcome without refetching
    fetchedUrls.length = 0;
    input.value = 'timed_out';
    input.dispatchEvent(new Event('input', { bubbles: true }));
    input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    await filterBox.updateComplete;
    await el.updateComplete;
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-fire-row]')).toHaveLength(1);
    });
    expect(el.shadowRoot?.querySelector('[data-fire-row="f-1"]')).toBeTruthy();

    // Clearing the event chip when excluded text cannot be represented in pure-text mode surfaces notice (N4)
    el.initialQuery = `event:${eventUuid} -foo`;
    await el.updateComplete;
    await filterBox.updateComplete;
    const clearChipForNotice = el.shadowRoot?.querySelector(
      '[data-clear-event-chip]'
    ) as HTMLButtonElement;
    expect(clearChipForNotice).toBeTruthy();
    clearChipForNotice.click();
    await el.updateComplete;
    await filterBox.updateComplete;
    expect((filterBox as unknown as { notice: string }).notice).not.toBe('');
  });

  it('renders a TEST badge on fires with test=true and omits it on normal fires', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(
        jsonResponse({
          fires: [
            {
              id: 'fire-test-1',
              triggerId: 'tr-1',
              eventId: 'ev-test-1111',
              projectId: 'proj-1',
              actionType: 'message',
              status: 'fired',
              test: true,
              startedAt: '2026-12-14T16:00:00Z',
            },
            {
              id: 'fire-real-2',
              triggerId: 'tr-1',
              eventId: 'ev-real-2222',
              projectId: 'proj-1',
              actionType: 'message',
              status: 'fired',
              test: false,
              startedAt: '2026-12-14T16:00:00Z',
            },
          ],
          totalCount: 2,
        })
      )
    );

    const el = document.createElement('scion-trigger-fire-list') as ScionTriggerFireList;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await vi.waitFor(async () => {
      await el.updateComplete;
      expect(el.shadowRoot?.querySelector('[data-fire-row="fire-test-1"]')).not.toBeNull();
    });

    const badge = el.shadowRoot?.querySelector('[data-test-fire-badge="fire-test-1"]');
    expect(badge).not.toBeNull();
    expect(badge?.textContent?.trim()).toBe('TEST');
    expect(el.shadowRoot?.querySelector('[data-test-fire-badge="fire-real-2"]')).toBeNull();
  });
});
