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

/**
 * Tests for <scion-scheduled-event-list>'s create-dialog zone label
 * (tz-refactor task 11, review round 4, R4-1), and its fire-time cell,
 * whose tooltip shows the absolute instant in the display zone
 * (tz-refactor task 19).
 */

import { describe, it, expect, afterEach, vi } from 'vitest';
import { setPreferredTimeZone } from '../../utils/time.js';

await import('./scheduled-event-list.js');
type ScionScheduledEventList = import('./scheduled-event-list.js').ScionScheduledEventList;

// eslint-disable-next-line @typescript-eslint/no-explicit-any
type AnyEl = any;

describe('scion-scheduled-event-list create dialog zone label (review R4-1)', () => {
  afterEach(() => {
    document.body.innerHTML = '';
    setPreferredTimeZone('');
  });

  it('updates the "Times in" help text when the effective zone changes after mount', async () => {
    // No projectId, so connectedCallback's loadEvents() returns immediately
    // without issuing a fetch (and `loading` never flips to `false`) —
    // `compact` mode renders the dialog regardless of the loading state,
    // unlike the full-page layout, which gates it behind `!loading`.
    const el = document.createElement('scion-scheduled-event-list') as ScionScheduledEventList;
    el.compact = true;
    document.body.appendChild(el);
    await el.updateComplete;

    const comp = el as AnyEl;
    comp.dialogOpen = true;
    comp.dialogTimingMode = 'at';
    await comp.updateComplete;

    const dateInput = () => el.shadowRoot!.querySelector('sl-input[label="Date & Time"]')!;
    expect(dateInput().getAttribute('help-text')).toBe('Times in: UTC');

    setPreferredTimeZone('Asia/Tokyo');
    await comp.updateComplete;

    expect(dateInput().getAttribute('help-text')).toBe('Times in: Asia/Tokyo');
  });
});

describe('scion-scheduled-event-list fire time in the display zone', () => {
  afterEach(() => {
    document.body.innerHTML = '';
    setPreferredTimeZone('');
    vi.useRealTimers();
  });

  async function mountWith(events: Record<string, unknown>[]): Promise<AnyEl> {
    const el = document.createElement('scion-scheduled-event-list') as AnyEl;
    document.body.appendChild(el);
    await el.updateComplete;
    el.updateTab('pending', { loading: false, loaded: true, events });
    await el.updateComplete;
    return el;
  }

  it('labels a pending fire time with the absolute instant in the preferred zone', async () => {
    // Browser zone is pinned to UTC; 15:00Z is midnight in Asia/Tokyo.
    vi.useFakeTimers({ toFake: ['Date'] });
    vi.setSystemTime(new Date('2026-10-01T12:00:00Z'));
    setPreferredTimeZone('Asia/Tokyo');
    const el = await mountWith([
      {
        id: 'e1',
        projectId: 'p1',
        eventType: 'message',
        fireAt: '2026-10-01T15:00:00Z',
        payload: '{"agentName":"worker"}',
        status: 'pending',
        createdAt: '2026-10-01T11:00:00Z',
        createdBy: 'u1',
      },
    ]);

    const cell = el.shadowRoot!.querySelector('tbody tr td:nth-child(3) span');
    expect(cell?.textContent?.trim()).toBe('in 3 hours');
    expect(cell?.getAttribute('title')).toBe('Oct 2, 2026, 00:00 (Asia/Tokyo)');
  });

  it('shows days for a far fire time and "now" for an overdue one', async () => {
    vi.useFakeTimers({ toFake: ['Date'] });
    vi.setSystemTime(new Date('2026-10-01T12:00:00Z'));
    const event = (id: string, fireAt: string) => ({
      id,
      projectId: 'p1',
      eventType: 'message',
      fireAt,
      payload: '{"agentName":"worker"}',
      status: 'pending',
      createdAt: '2026-10-01T11:00:00Z',
      createdBy: 'u1',
    });
    const el = await mountWith([
      event('far', '2026-10-04T12:00:00Z'),
      event('late', '2026-10-01T11:00:00Z'),
    ]);

    const cells = Array.from(
      el.shadowRoot!.querySelectorAll('tbody tr td:nth-child(3) span') as NodeListOf<Element>
    ).map((c) => c.textContent?.trim());
    expect(cells).toEqual(['in 3 days', 'now']);
  });
});

describe('scion-scheduled-event-list create dialog wake option (ptone/scion#7734)', () => {
  afterEach(() => {
    document.body.innerHTML = '';
    vi.unstubAllGlobals();
  });

  async function createWith(wake: boolean): Promise<Record<string, unknown>> {
    const posts: Record<string, unknown>[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn((_url: string, init?: RequestInit): Promise<Response> => {
        if (init?.method === 'POST') {
          posts.push(JSON.parse(init.body as string) as Record<string, unknown>);
          return Promise.resolve(
            new Response('{}', { status: 201, headers: { 'Content-Type': 'application/json' } })
          );
        }
        return Promise.resolve(
          new Response(JSON.stringify({ events: [] }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      })
    );
    const el = document.createElement('scion-scheduled-event-list') as AnyEl;
    el.projectId = 'p1';
    el.compact = true;
    document.body.appendChild(el);
    await el.updateComplete;

    el.openCreateDialog();
    await el.updateComplete;
    const box = Array.from(el.shadowRoot!.querySelectorAll('label.checkbox-label')).find((l) =>
      (l as HTMLElement).textContent?.includes('Wake agent')
    ) as HTMLElement | undefined;
    expect(box, 'the dialog offers a Wake agent option').toBeDefined();
    expect((box!.querySelector('input') as HTMLInputElement).checked).toBe(false);

    el.dialogAgent = 'worker';
    el.dialogMessage = 'recheck';
    el.dialogWake = wake;
    await el.handleCreate(new Event('submit'));
    expect(posts).toHaveLength(1);
    return posts[0];
  }

  it('sends wake: true when the option is checked', async () => {
    expect((await createWith(true)).wake).toBe(true);
  });

  it('sends wake: false by default', async () => {
    expect((await createWith(false)).wake).toBe(false);
  });
});

describe('scion-scheduled-event-list detail dialog wake and interrupt (ptone/scion#7791)', () => {
  afterEach(() => {
    document.body.innerHTML = '';
    vi.unstubAllGlobals();
  });

  async function mountWith(events: Record<string, unknown>[]): Promise<AnyEl> {
    const el = document.createElement('scion-scheduled-event-list') as AnyEl;
    document.body.appendChild(el);
    await el.updateComplete;
    el.updateTab('pending', { loading: false, loaded: true, events });
    await el.updateComplete;
    return el;
  }

  function detailRowText(dialog: Element | null, label: string): string | undefined {
    if (!dialog) return undefined;
    const row = Array.from(dialog.querySelectorAll('.detail-row')).find(
      (r) => r.querySelector('strong')?.textContent?.trim() === label
    );
    return row?.textContent?.replace(label, '').trim();
  }

  it('opens event detail on row click showing Wake: Yes and Interrupt: Yes when true', async () => {
    const el = await mountWith([
      {
        id: 'evt-wake',
        projectId: 'p1',
        eventType: 'message',
        fireAt: '2026-10-01T15:00:00Z',
        payload: '{"agentName":"worker","message":"recheck","wake":true,"interrupt":true}',
        status: 'pending',
        createdAt: '2026-10-01T11:00:00Z',
        createdBy: 'alice@example.com',
      },
    ]);

    const row = el.shadowRoot!.querySelector('tbody tr') as HTMLElement;
    row.click();
    await el.updateComplete;

    const dialog = el.shadowRoot!.querySelector('sl-dialog[label="Scheduled Event"]');
    expect(dialog).not.toBeNull();
    expect(dialog?.hasAttribute('open')).toBe(true);
    expect(detailRowText(dialog, 'Target Agent:')).toBe('worker');
    expect(detailRowText(dialog, 'Message:')).toBe('recheck');
    expect(detailRowText(dialog, 'Wake:')).toBe('Yes');
    expect(detailRowText(dialog, 'Interrupt:')).toBe('Yes');
  });

  it('shows Wake: No and Interrupt: No when omitted from message payload', async () => {
    const el = await mountWith([
      {
        id: 'evt-default',
        projectId: 'p1',
        eventType: 'message',
        fireAt: '2026-10-01T15:00:00Z',
        payload: '{"agentName":"worker","message":"plain"}',
        status: 'pending',
        createdAt: '2026-10-01T11:00:00Z',
        createdBy: 'alice@example.com',
      },
    ]);

    const row = el.shadowRoot!.querySelector('tbody tr') as HTMLElement;
    row.click();
    await el.updateComplete;

    const dialog = el.shadowRoot!.querySelector('sl-dialog[label="Scheduled Event"]');
    expect(dialog).not.toBeNull();
    expect(detailRowText(dialog, 'Wake:')).toBe('No');
    expect(detailRowText(dialog, 'Interrupt:')).toBe('No');
  });

  it('omits Wake and Interrupt rows for non-message events', async () => {
    const el = await mountWith([
      {
        id: 'evt-dispatch',
        projectId: 'p1',
        eventType: 'dispatch_agent',
        fireAt: '2026-10-01T15:00:00Z',
        payload: '{"agentName":"worker","template":"default","task":"build"}',
        status: 'pending',
        createdAt: '2026-10-01T11:00:00Z',
        createdBy: 'alice@example.com',
      },
    ]);

    const row = el.shadowRoot!.querySelector('tbody tr') as HTMLElement;
    row.click();
    await el.updateComplete;

    const dialog = el.shadowRoot!.querySelector('sl-dialog[label="Scheduled Event"]');
    expect(dialog).not.toBeNull();
    expect(detailRowText(dialog, 'Wake:')).toBeUndefined();
    expect(detailRowText(dialog, 'Interrupt:')).toBeUndefined();
  });

  it('does not open detail dialog when clicking the row cancel action', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          new Response(JSON.stringify({ events: [] }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        )
      )
    );
    const el = await mountWith([
      {
        id: 'evt-cancel',
        projectId: 'p1',
        eventType: 'message',
        fireAt: '2026-10-01T15:00:00Z',
        payload: '{"agentName":"worker","message":"recheck","wake":true}',
        status: 'pending',
        createdAt: '2026-10-01T11:00:00Z',
        createdBy: 'alice@example.com',
      },
    ]);

    const cancelBtn = el.shadowRoot!.querySelector(
      'tbody tr sl-icon-button[label="Cancel"]'
    ) as HTMLElement;
    expect(cancelBtn).not.toBeNull();
    cancelBtn.click();
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('sl-dialog[label="Scheduled Event"]')).toBeNull();
  });
});

describe('scion-scheduled-event-list tabs and on-demand pagination (ptone/scion#9082)', () => {
  afterEach(() => {
    document.body.innerHTML = '';
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  function json(body: unknown, status = 200): Response {
    return new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    });
  }

  async function settle(el: { updateComplete: Promise<unknown> }): Promise<void> {
    await el.updateComplete;
    await new Promise((r) => setTimeout(r, 50));
    await el.updateComplete;
  }

  function eventRow(id: string, agentName: string, status = 'pending'): Record<string, unknown> {
    return {
      id,
      projectId: 'p1',
      eventType: 'message',
      fireAt: '2026-10-01T15:00:00Z',
      ...(status !== 'pending' && status !== 'firing' ? { firedAt: '2026-10-01T15:00:05Z' } : {}),
      payload: JSON.stringify({ agentName }),
      status,
      createdAt: '2026-10-01T11:00:00Z',
      createdBy: 'u1',
    };
  }

  it('loads one page of 25 on mount and appends on Load more click', async () => {
    const mod = await import('./scheduled-event-list.js');
    expect((mod as AnyEl).SCHEDULED_EVENT_PAGE_SIZE).toBe(25);
    const urls: string[] = [];
    const pages: Record<string, Record<string, unknown>[]> = {
      '': [eventRow('e1', 'agent-page-1')],
      cur2: [eventRow('e2', 'agent-page-2')],
      cur3: [eventRow('e3', 'agent-page-3')],
    };
    const cursors = Object.keys(pages);
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const raw =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        urls.push(raw);
        const u = new URL(raw, 'http://x');
        const cursor = u.searchParams.get('cursor') ?? '';
        const next = cursors[cursors.indexOf(cursor) + 1];
        return Promise.resolve(
          json({
            events: pages[cursor] ?? [],
            totalCount: 3,
            ...(next ? { nextCursor: next } : {}),
          })
        );
      })
    );

    const el = document.createElement('scion-scheduled-event-list') as AnyEl;
    el.projectId = 'p1';
    document.body.appendChild(el);
    await settle(el);

    // Only page 1 is fetched on mount.
    expect(urls).toHaveLength(1);
    expect(urls[0]).toContain('group=pending');
    expect(urls[0]).toContain('sort=fire_at_asc');
    expect(urls[0]).toContain('limit=25');
    expect(el.shadowRoot!.textContent).toContain('agent-page-1');
    expect(el.shadowRoot!.textContent).not.toContain('agent-page-2');
    expect(el.shadowRoot!.textContent).toContain('Showing 1 of 3');

    const loadMoreBtn = () =>
      el.shadowRoot!.querySelector('sl-button.load-more-btn') as HTMLElement | null;
    expect(loadMoreBtn()).not.toBeNull();

    // Click Load more -> page 2.
    loadMoreBtn()!.click();
    await settle(el);
    expect(urls).toHaveLength(2);
    expect(urls[1]).toContain('cursor=cur2');
    expect(el.shadowRoot!.textContent).toContain('agent-page-1');
    expect(el.shadowRoot!.textContent).toContain('agent-page-2');
    expect(el.shadowRoot!.textContent).toContain('Showing 2 of 3');
    expect(loadMoreBtn()).not.toBeNull();

    // Click Load more -> page 3 (final page, button disappears).
    loadMoreBtn()!.click();
    await settle(el);
    expect(urls).toHaveLength(3);
    expect(urls[2]).toContain('cursor=cur3');
    expect(el.shadowRoot!.textContent).toContain('agent-page-3');
    expect(loadMoreBtn()).toBeNull();
  });

  it('preserves loaded rows and shows an inline error when Load more fails', async () => {
    let failPage2 = true;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const raw =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        const cursor = new URL(raw, 'http://x').searchParams.get('cursor') ?? '';
        if (!cursor) {
          return Promise.resolve(
            json({ events: [eventRow('e1', 'agent-page-1')], totalCount: 2, nextCursor: 'cur2' })
          );
        }
        if (failPage2) {
          return Promise.resolve(
            json({ error: { code: 'internal', message: 'events page 2 failed' } }, 500)
          );
        }
        return Promise.resolve(json({ events: [eventRow('e2', 'agent-page-2')], totalCount: 2 }));
      })
    );

    const el = document.createElement('scion-scheduled-event-list') as AnyEl;
    el.projectId = 'p1';
    document.body.appendChild(el);
    await settle(el);

    const loadMoreBtn = () =>
      el.shadowRoot!.querySelector('sl-button.load-more-btn') as HTMLElement | null;
    loadMoreBtn()!.click();
    await settle(el);

    // Loaded rows from page 1 are preserved and inline error is displayed.
    expect(el.shadowRoot!.textContent).toContain('agent-page-1');
    expect(el.shadowRoot!.querySelector('.load-more-error')?.textContent).toContain(
      'events page 2 failed'
    );
    expect(loadMoreBtn()).not.toBeNull();

    // Retrying Load more succeeds and clears the error.
    failPage2 = false;
    loadMoreBtn()!.click();
    await settle(el);
    expect(el.shadowRoot!.textContent).toContain('agent-page-1');
    expect(el.shadowRoot!.textContent).toContain('agent-page-2');
    expect(el.shadowRoot!.querySelector('.load-more-error')).toBeNull();
  });

  it('loads Past tab with completed_desc on tab switch and stops sl-tab-show bubbling', async () => {
    const urls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const raw =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        urls.push(raw);
        const group = new URL(raw, 'http://x').searchParams.get('group');
        if (group === 'past') {
          return Promise.resolve(
            json({ events: [eventRow('e-past', 'past-agent', 'fired')], totalCount: 1 })
          );
        }
        return Promise.resolve(
          json({ events: [eventRow('e-pend', 'pending-agent', 'pending')], totalCount: 1 })
        );
      })
    );

    const parent = document.createElement('div');
    let parentSawTabShow = false;
    parent.addEventListener('sl-tab-show', () => {
      parentSawTabShow = true;
    });
    const el = document.createElement('scion-scheduled-event-list') as AnyEl;
    el.projectId = 'p1';
    parent.appendChild(el);
    document.body.appendChild(parent);
    await settle(el);

    expect(urls).toHaveLength(1);
    expect(urls[0]).toContain('group=pending');

    const tabGroup = el.shadowRoot!.querySelector('sl-tab-group.events-tab-group')!;
    // A nested element's sl-tab-show must neither switch tabs nor have its propagation stopped.
    const nestedChild = document.createElement('div');
    tabGroup.appendChild(nestedChild);
    nestedChild.dispatchEvent(
      new CustomEvent('sl-tab-show', {
        detail: { name: 'past' },
        bubbles: true,
        composed: true,
      })
    );
    await settle(el);
    expect(parentSawTabShow).toBe(true);
    expect(urls).toHaveLength(1);
    nestedChild.remove();
    parentSawTabShow = false;

    tabGroup.dispatchEvent(
      new CustomEvent('sl-tab-show', {
        detail: { name: 'past' },
        bubbles: true,
        composed: true,
      })
    );
    await settle(el);

    expect(parentSawTabShow).toBe(false);
    expect(urls).toHaveLength(2);
    expect(urls[1]).toContain('group=past');
    expect(urls[1]).toContain('sort=completed_desc');
    expect(urls[1]).toContain('limit=25');
    expect(el.shadowRoot!.textContent).toContain('past-agent');
  });

  it('refreshes active tab on Cancel and marks Past tab stale', async () => {
    let pendingListCount = 0;
    const urls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const raw =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        urls.push(`${init?.method ?? 'GET'} ${raw}`);
        if (init?.method === 'DELETE') {
          return Promise.resolve(new Response(null, { status: 204 }));
        }
        const group = new URL(raw, 'http://x').searchParams.get('group');
        if (group === 'pending') {
          pendingListCount++;
          return Promise.resolve(
            json({
              events: pendingListCount === 1 ? [eventRow('evt-1', 'to-cancel', 'pending')] : [],
              totalCount: pendingListCount === 1 ? 1 : 0,
            })
          );
        }
        return Promise.resolve(
          json({ events: [eventRow('evt-1', 'to-cancel', 'cancelled')], totalCount: 1 })
        );
      })
    );

    const el = document.createElement('scion-scheduled-event-list') as AnyEl;
    el.projectId = 'p1';
    document.body.appendChild(el);
    await settle(el);

    // Pre-mark past tab as loaded, then cancel a pending event.
    el.updateTab('past', { loaded: true });
    const cancelBtn = el.shadowRoot!.querySelector(
      'sl-tab-panel[name="pending"] sl-icon-button[label="Cancel"]'
    ) as HTMLElement;
    expect(cancelBtn).not.toBeNull();
    cancelBtn.click();
    await settle(el);

    expect(urls.some((u) => u.startsWith('DELETE '))).toBe(true);
    expect(pendingListCount).toBe(2);
    expect(el.tabs.past.loaded).toBe(false);
  });
});

// A slower, older load must not overwrite a newer one or keep walking pages (O2).
describe('scion-scheduled-event-list overlapping loads', () => {
  afterEach(() => {
    document.body.innerHTML = '';
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  function jsonResponse(body: unknown, status = 200): Response {
    return new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    });
  }

  function eventRow(id: string, agentName: string): Record<string, unknown> {
    return {
      id,
      projectId: 'p1',
      eventType: 'message',
      fireAt: '2026-10-01T15:00:00Z',
      payload: JSON.stringify({ agentName }),
      status: 'pending',
      createdAt: '2026-10-01T11:00:00Z',
      createdBy: 'u1',
    };
  }

  async function settle(el: { updateComplete: Promise<unknown> }): Promise<void> {
    await el.updateComplete;
    await new Promise((r) => setTimeout(r, 50));
    await el.updateComplete;
  }

  function deferredFetch(): {
    calls: { method: string; url: string; resolve: (r: Response) => void }[];
  } {
    const calls: { method: string; url: string; resolve: (r: Response) => void }[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn(
        (input: RequestInfo | URL, init?: RequestInit) =>
          new Promise<Response>((resolve) => {
            const url =
              typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
            calls.push({ method: init?.method ?? 'GET', url, resolve });
          })
      )
    );
    return { calls };
  }

  async function startTwoLoads(): Promise<{
    el: AnyEl;
    calls: ReturnType<typeof deferredFetch>['calls'];
    loadB: Promise<void>;
  }> {
    await import('./scheduled-event-list.js');
    const { calls } = deferredFetch();
    const el = document.createElement('scion-scheduled-event-list') as AnyEl;
    el.projectId = 'p1';
    document.body.appendChild(el); // load A
    await el.updateComplete;
    const loadB = el.loadEvents() as Promise<void>;
    await new Promise((r) => setTimeout(r, 0));
    expect(calls).toHaveLength(2);
    return { el, calls, loadB };
  }

  it('keeps the newer result when the older load resolves last', async () => {
    const { el, calls, loadB } = await startTwoLoads();
    calls[1]!.resolve(jsonResponse({ events: [eventRow('b', 'newer-event-agent')] }));
    await loadB;
    await settle(el);
    calls[0]!.resolve(jsonResponse({ events: [eventRow('a', 'older-event-agent')] }));
    await settle(el);

    const text = el.shadowRoot!.textContent ?? '';
    expect(text).toContain('newer-event-agent');
    expect(text).not.toContain('older-event-agent');
    expect(el.tabs.pending.loading).toBe(false);
  });

  it('ignores an older load that fails after the newer one succeeded', async () => {
    const { el, calls, loadB } = await startTwoLoads();
    calls[1]!.resolve(jsonResponse({ events: [eventRow('b', 'newer-event-agent')] }));
    await loadB;
    await settle(el);
    calls[0]!.resolve(jsonResponse({ error: { code: 'internal', message: 'boom' } }, 500));
    await settle(el);

    expect(el.shadowRoot!.textContent ?? '').toContain('newer-event-agent');
    expect(el.shadowRoot!.querySelector('.error-details')).toBeNull();
    expect(el.tabs.pending.loading).toBe(false);
  });

  it('stops fetching further pages of a superseded multi-page load', async () => {
    const { el, calls, loadB } = await startTwoLoads();
    calls[1]!.resolve(jsonResponse({ events: [eventRow('b', 'newer-event-agent')] }));
    await loadB;
    await settle(el);
    calls[0]!.resolve(
      jsonResponse({ events: [eventRow('a', 'older-event-agent')], nextCursor: 'stale-page-2' })
    );
    await settle(el);

    expect(calls).toHaveLength(2);
    expect(el.shadowRoot!.textContent ?? '').toContain('newer-event-agent');
    expect(el.shadowRoot!.textContent ?? '').not.toContain('older-event-agent');
    expect(el.shadowRoot!.querySelector('.error-details')).toBeNull();
  });
});

describe('scion-scheduled-event-list exec authoring and detail (ptone/scion#7886)', () => {
  afterEach(async () => {
    document.body.innerHTML = '';
    const ff = await import('../../utils/feature-flags.js');
    delete window.__SCION_FEATURES__;
    ff.resetServerFlagStateForTests();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  async function settle(el: { updateComplete: Promise<unknown> }): Promise<void> {
    await el.updateComplete;
    await new Promise((r) => setTimeout(r, 50));
    await el.updateComplete;
  }

  function json(body: unknown, status = 200): Response {
    return new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    });
  }

  it('hides the event type selector when hub.exec_schedules is off and shows it when on', async () => {
    const { setFeatureFlag } = await import('../../utils/feature-flags.js');
    setFeatureFlag('hub.exec_schedules', false);
    vi.stubGlobal(
      'fetch',
      vi.fn(() => Promise.resolve(json({ events: [] })))
    );

    const el = document.createElement('scion-scheduled-event-list') as AnyEl;
    el.projectId = 'p1';
    el.compact = true;
    document.body.appendChild(el);
    await settle(el);

    el.openCreateDialog();
    await settle(el);

    expect(el.shadowRoot!.querySelector('sl-select.event-type-select')).toBeNull();
    expect(el.shadowRoot!.querySelector('sl-textarea[label="Message"]')).not.toBeNull();

    setFeatureFlag('hub.exec_schedules', true);
    await settle(el);

    const typeSelect = el.shadowRoot!.querySelector('sl-select.event-type-select');
    expect(typeSelect).not.toBeNull();
    const values = Array.from(typeSelect!.querySelectorAll('sl-option')).map((o) =>
      o.getAttribute('value')
    );
    expect(values).toEqual(['message', 'exec']);
  });

  it('authors an exec event via agent picker and argv editor, validates bounds, and surfaces hub 400s', async () => {
    const { setFeatureFlag } = await import('../../utils/feature-flags.js');
    setFeatureFlag('hub.exec_schedules', true);

    const posts: Record<string, unknown>[] = [];
    let postFailMessage: string | null = null;

    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const raw =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        const u = new URL(raw, 'http://x');
        if (init?.method === 'POST' && u.pathname === '/api/v1/projects/p1/scheduled-events') {
          posts.push(JSON.parse(init.body as string) as Record<string, unknown>);
          if (postFailMessage) {
            return Promise.resolve(
              json({ error: { code: 'invalid_input', message: postFailMessage } }, 400)
            );
          }
          return Promise.resolve(json({ id: 'evt-new' }, 201));
        }
        if (u.pathname === '/api/v1/projects/p1/agents') {
          return Promise.resolve(
            json({
              agents: [
                {
                  id: 'agent-ok',
                  name: 'worker-ok',
                  phase: 'running',
                  _capabilities: { actions: ['read', 'attach'] },
                },
                {
                  id: 'agent-no-attach',
                  name: 'worker-locked',
                  phase: 'running',
                  _capabilities: { actions: ['read'] },
                },
              ],
            })
          );
        }
        return Promise.resolve(json({ events: [] }));
      })
    );

    const el = document.createElement('scion-scheduled-event-list') as AnyEl;
    el.projectId = 'p1';
    el.compact = true;
    document.body.appendChild(el);
    await settle(el);

    el.openCreateDialog();
    await settle(el);

    const typeSelect = el.shadowRoot!.querySelector(
      'sl-select.event-type-select'
    ) as HTMLElement & {
      value: string;
    };
    typeSelect.value = 'exec';
    typeSelect.dispatchEvent(new Event('sl-change'));
    await settle(el);

    // Message fields are hidden when exec is selected.
    expect(el.shadowRoot!.querySelector('sl-textarea[label="Message"]')).toBeNull();

    const agentSelect = el.shadowRoot!.querySelector(
      'sl-select.exec-agent-select'
    ) as HTMLElement & {
      value: string;
    };
    expect(agentSelect).not.toBeNull();
    const lockedOpt = agentSelect.querySelector('sl-option[value="agent-no-attach"]');
    expect(lockedOpt?.hasAttribute('disabled')).toBe(true);

    agentSelect.value = 'agent-ok';
    agentSelect.dispatchEvent(new Event('sl-change'));
    await settle(el);

    // Submitting with empty argv[0] is blocked client-side before POST.
    await el.handleCreate(new Event('submit'));
    await settle(el);
    expect(posts).toHaveLength(0);
    expect(el.shadowRoot!.querySelector('.dialog-error')?.textContent).toMatch(/argv\[0\]/i);

    // Add two more argument rows, remove the middle one, keep explicit empty final arg.
    const addBtn = () => el.shadowRoot!.querySelector('sl-button.exec-argv-add') as HTMLElement;
    addBtn().click();
    await settle(el);
    addBtn().click();
    await settle(el);
    expect(el.shadowRoot!.querySelectorAll('.exec-argv-input')).toHaveLength(3);

    const setArg = (idx: number, val: string) => {
      const input = el.shadowRoot!.querySelector(
        `sl-input.exec-argv-input[data-arg-index="${idx}"]`
      ) as HTMLInputElement;
      input.value = val;
      input.dispatchEvent(new Event('sl-input'));
    };
    setArg(0, '/usr/bin/git');
    setArg(1, 'remove-me');
    setArg(2, '');
    await settle(el);

    const removeButtons = el.shadowRoot!.querySelectorAll('sl-icon-button.exec-argv-remove');
    (removeButtons[1] as HTMLElement).click();
    await settle(el);
    expect(el.shadowRoot!.querySelectorAll('.exec-argv-input')).toHaveLength(2);

    const timeoutInput = el.shadowRoot!.querySelector(
      'sl-input.exec-timeout-input'
    ) as HTMLInputElement;
    timeoutInput.value = '120';
    timeoutInput.dispatchEvent(new Event('sl-input'));
    await settle(el);

    // Hub 400 surfaces cleanly in dialogError and keeps dialog open.
    postFailMessage = 'hub rejected fireIn';
    await el.handleCreate(new Event('submit'));
    await settle(el);
    expect(posts).toHaveLength(1);
    expect(el.shadowRoot!.querySelector('.dialog-error')?.textContent).toContain(
      'hub rejected fireIn'
    );
    expect(el.dialogOpen).toBe(true);

    // Retry succeeds and sends clean exec body with no message/interrupt fields (and wake omitted when unchecked).
    postFailMessage = null;
    await el.handleCreate(new Event('submit'));
    await settle(el);
    expect(posts).toHaveLength(2);
    expect(posts[1]).toEqual({
      eventType: 'exec',
      agentId: 'agent-ok',
      command: ['/usr/bin/git', ''],
      timeoutSeconds: 120,
      fireIn: '30m',
    });
    expect(el.dialogOpen).toBe(false);

    // Checking Wake agent on an exec event sends wake: true.
    el.openCreateDialog();
    el.handleEventTypeChange('exec');
    await settle(el);
    const wakeLabel = Array.from(el.shadowRoot!.querySelectorAll('label.checkbox-label')).find(
      (l) => l.textContent?.includes('Wake agent')
    );
    expect(wakeLabel, 'exec create dialog offers Wake agent').toBeDefined();
    el.dialogExecAgentId = 'agent-ok';
    el.dialogExecCommand = ['/bin/true'];
    el.dialogWake = true;
    await el.handleCreate(new Event('submit'));
    await settle(el);
    expect(posts).toHaveLength(3);
    expect(posts[2]).toEqual({
      eventType: 'exec',
      agentId: 'agent-ok',
      command: ['/bin/true'],
      wake: true,
      fireIn: '30m',
    });
  });

  it('renders revealed and redacted exec event details with execSummary, no-output note, and no output view', async () => {
    const sentinel = 'REDACTED-EVENT-SECRET-99';
    const el = document.createElement('scion-scheduled-event-list') as AnyEl;
    document.body.appendChild(el);
    await el.updateComplete;
    el.updateTab('pending', {
      loading: false,
      loaded: true,
      events: [
        {
          id: 'evt-revealed',
          projectId: 'p1',
          eventType: 'exec',
          fireAt: '2026-10-01T15:00:00Z',
          firedAt: '2026-10-01T15:00:01Z',
          payload: JSON.stringify({
            agentId: 'a-1',
            agentName: 'worker',
            command: ['pytest', '-q'],
            timeoutSeconds: 90,
            wake: true,
          }),
          status: 'fired',
          createdAt: '2026-10-01T11:00:00Z',
          createdBy: 'alice@example.com',
          execSummary: {
            outcome: 'nonzero',
            exitCode: 2,
            durationMs: 1500,
            outputBytes: 4096,
            startedAt: '2026-10-01T15:00:01Z',
            finishedAt: '2026-10-01T15:00:02.5Z',
          },
        },
        {
          id: 'evt-redacted',
          projectId: 'p1',
          eventType: 'exec',
          fireAt: '2026-10-01T16:00:00Z',
          payload: JSON.stringify({
            agentId: 'a-2',
            agentName: 'secret-worker',
            timeoutSeconds: 60,
            commandRedacted: true,
            argc: 4,
            commandSha256: 'abcd1234ef56',
            command: ['sh', '-c', sentinel],
          }),
          status: 'skipped',
          error: 'agent not running (phase=stopped)',
          createdAt: '2026-10-01T11:00:00Z',
          createdBy: 'bob@example.com',
        },
      ],
    });
    await el.updateComplete;

    const rows = el.shadowRoot!.querySelectorAll('tbody tr');
    (rows[0] as HTMLElement).click();
    await el.updateComplete;

    const readDetailRow = (d: Element | null, label: string): string | undefined => {
      if (!d) return undefined;
      const row = Array.from(d.querySelectorAll('.detail-row')).find(
        (r) => r.querySelector('strong')?.textContent?.trim() === label
      );
      return row?.textContent?.replace(label, '').trim();
    };

    let dialog = el.shadowRoot!.querySelector('sl-dialog[label="Scheduled Event"]')!;
    let text = dialog.textContent ?? '';
    expect(text).toContain('pytest');
    expect(text).toContain('-q');
    expect(text).toContain('90s');
    expect(readDetailRow(dialog, 'Wake:')).toBe('Yes');
    expect(text).toContain('nonzero');
    expect(text).toContain('2');
    expect(text).toContain('1.5s');
    expect(text).toContain("Command output isn't stored; check the agent's own logs.");
    expect(dialog.querySelector('.exec-redacted-notice')).toBeNull();
    // D2: no output view or raw output bytes dump panel
    expect(dialog.querySelector('pre, textarea, scion-log-viewer')).toBeNull();

    (rows[1] as HTMLElement).click();
    await el.updateComplete;

    dialog = el.shadowRoot!.querySelector('sl-dialog[label="Scheduled Event"]')!;
    text = dialog.textContent ?? '';
    expect(dialog.querySelector('.exec-redacted-notice')).not.toBeNull();
    expect(readDetailRow(dialog, 'Wake:')).toBe('No');
    expect(text).toContain('4 args');
    expect(text).toContain('sha256: abcd1234ef56');
    expect(text).toContain("Command output isn't stored; check the agent's own logs.");
    expect(text).not.toContain(sentinel);
  });
});

describe('scion-scheduled-event-list waiting status and retry metadata (ptone/scion#12075)', () => {
  afterEach(() => {
    document.body.innerHTML = '';
    setPreferredTimeZone('');
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it('renders Waiting badge, retry count, next-retry time, failureReason, and enables Cancel on waiting rows', async () => {
    vi.useFakeTimers({ toFake: ['Date'] });
    vi.setSystemTime(new Date('2026-10-01T12:00:00Z'));

    const deletedUrls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string, init?: RequestInit): Promise<Response> => {
        if (init?.method === 'DELETE') {
          deletedUrls.push(url);
          return Promise.resolve(new Response(null, { status: 204 }));
        }
        return Promise.resolve(
          new Response(JSON.stringify({ events: [], totalCount: 0 }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      })
    );

    const el = document.createElement('scion-scheduled-event-list') as AnyEl;
    el.projectId = 'p1';
    document.body.appendChild(el);
    await el.updateComplete;

    el.updateTab('pending', {
      loading: false,
      loaded: true,
      events: [
        {
          id: 'evt-wait-1',
          projectId: 'p1',
          eventType: 'message',
          fireAt: '2026-10-01T11:55:00Z',
          payload: JSON.stringify({ agentName: 'worker-1', message: 'wake up', wake: true }),
          status: 'waiting',
          createdAt: '2026-10-01T11:50:00Z',
          createdBy: 'u1',
          retryCount: 3,
          nextRetryAt: '2026-10-01T12:04:00Z',
          retryDeadlineAt: '2026-10-01T12:25:00Z',
          failureReason: 'broker_capacity',
          error: 'failed to wake agent worker-1: quota_exceeded: broker at capacity',
        },
      ],
    });
    await el.updateComplete;

    const row = el.shadowRoot!.querySelector('tbody tr') as HTMLElement;
    const badge = row.querySelector('.badge');
    expect(badge?.classList.contains('sensitive')).toBe(true);
    expect(badge?.textContent?.trim()).toBe('Waiting (retry 3)');
    expect(row.textContent).toContain('broker_capacity');
    expect(row.textContent).toContain('next retry in 4 minutes');

    const cancelBtn = row.querySelector('sl-icon-button[label="Cancel"]') as HTMLElement | null;
    expect(cancelBtn).not.toBeNull();
    cancelBtn!.click();
    await vi.waitFor(() => {
      expect(deletedUrls).toEqual(['/api/v1/projects/p1/scheduled-events/evt-wait-1']);
    });
  });

  it('displays retry metadata in detail dialog for waiting and failed events', async () => {
    vi.useFakeTimers({ toFake: ['Date'] });
    vi.setSystemTime(new Date('2026-10-01T12:00:00Z'));

    const el = document.createElement('scion-scheduled-event-list') as AnyEl;
    document.body.appendChild(el);
    await el.updateComplete;

    el.updateTab('pending', {
      loading: false,
      loaded: true,
      events: [
        {
          id: 'evt-wait-detail',
          projectId: 'p1',
          eventType: 'message',
          fireAt: '2026-10-01T11:55:00Z',
          payload: JSON.stringify({ agentName: 'worker-1', message: 'wake up', wake: true }),
          status: 'waiting',
          createdAt: '2026-10-01T11:50:00Z',
          createdBy: 'u1',
          retryCount: 2,
          nextRetryAt: '2026-10-01T12:02:00Z',
          retryDeadlineAt: '2026-10-01T12:25:00Z',
          failureReason: 'broker_capacity',
        },
        {
          id: 'evt-fail-detail',
          projectId: 'p1',
          eventType: 'message',
          fireAt: '2026-10-01T11:00:00Z',
          firedAt: '2026-10-01T11:30:00Z',
          payload: JSON.stringify({ agentName: 'worker-1', message: 'wake up', wake: true }),
          status: 'failed',
          createdAt: '2026-10-01T10:55:00Z',
          createdBy: 'u1',
          retryCount: 6,
          retryDeadlineAt: '2026-10-01T11:30:00Z',
          failureReason: 'broker_capacity',
        },
      ],
    });
    await el.updateComplete;

    const rows = el.shadowRoot!.querySelectorAll('tbody tr');
    (rows[0] as HTMLElement).click();
    await el.updateComplete;

    let dialog = el.shadowRoot!.querySelector('sl-dialog[label="Scheduled Event"]')!;
    let text = dialog.textContent ?? '';
    expect(text).toContain('Retries:');
    expect(text).toContain('2');
    expect(text).toContain('Next Retry:');
    expect(text).toContain('Retry Until:');
    expect(text).toContain('broker_capacity');

    (rows[1] as HTMLElement).click();
    await el.updateComplete;

    dialog = el.shadowRoot!.querySelector('sl-dialog[label="Scheduled Event"]')!;
    text = dialog.textContent ?? '';
    expect(text).toContain('Retries:');
    expect(text).toContain('6');
    expect(text).not.toContain('Next Retry:');
    expect(text).toContain('broker_capacity');
  });
});
